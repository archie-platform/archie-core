// Incus as an Archie package. It lists the containers an operator names, runs
// an allow-list of read-only commands inside them, takes container snapshots,
// and deletes cache directories confined to per-container paths.
//
// Every call goes through core's fetch host function, which holds the client
// certificate, pins the server's certificate when the installation names one,
// and refuses any host the installation didn't accept. Nothing
// inside a container is disposable: a delete is judged on its own effect, and
// it counts as recoverable only while a snapshot taken within the configured
// window exists.

declare function setting(key: string): string | null;
declare function now(): string;
declare function fetch(req: {
  url: string;
  method?: string;
  headers?: Record<string, string>;
  body?: string;
  client_cert?: string;
  server_cert?: string;
}): { status: number; headers: Record<string, string>; body: string };

type Row = Record<string, any>;

interface Container {
  project: string;
  name: string;
  environment: string;
  cache_paths: string[];
}

interface Command {
  name: string;
  argv: string[];
}

interface Config {
  endpoint: string;
  // serverCert is the server's own certificate in PEM, pinned when the
  // installation names one. Empty lets the host's trust store decide.
  serverCert: string;
  containers: Record<string, Container>;
  commands: Record<string, Command>;
  window: number;
}

interface Exec {
  exit: number;
  stdout: string;
  stderr: string;
}

const LIST_CONTAINERS = "list_containers";
const RUN_COMMAND = "run_command";
const SNAPSHOT_CONTAINER = "snapshot_container";
const DELETE_CACHE = "delete_cache";

// The granted secret holds the client certificate and its key, both PEM blocks
// in one value. Core presents it and the script never reads it.
const CLIENT_CERT = "client.pem";
const TARGET_KIND = "container";
const MAX_OUTPUT = 64 << 10;
const WAIT_SECONDS = 30;
const PLAIN_NAME = /^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$/;

// ---- settings ----

function ref(project: string, name: string): string {
  return project + "/" + name;
}

// clean resolves "." and ".." so a path can't climb out of its root.
function clean(path: string): string {
  const parts: string[] = [];
  for (const part of path.split("/")) {
    if (part === "" || part === ".") continue;
    if (part === "..") parts.pop();
    else parts.push(part);
  }
  return "/" + parts.join("/");
}

function hasControl(s: string): boolean {
  return /[\u0000-\u001f\u007f]/.test(s);
}

// cacheRoot is one directory a delete may remove something under. The
// directory itself is never removed.
function cacheRoot(path: string): string {
  if (!path.startsWith("/")) throw new Error(`cache path ${path} must be absolute`);
  if (hasControl(path)) throw new Error("cache path contains a control character");
  const root = clean(path);
  if (root === "/") throw new Error("a cache path can't be the root directory");
  return root;
}

// confine returns the cleaned path when it lies strictly under one of roots.
function confine(path: string, roots: string[]): string {
  if (!path.startsWith("/")) throw new Error(`path ${path} must be absolute`);
  if (hasControl(path)) throw new Error("path contains a control character");
  const inside = clean(path);
  for (const root of roots) {
    if (inside.startsWith(root + "/")) return inside;
  }
  throw new Error(`path ${inside} is outside the container's cache paths ${roots.join(", ")}`);
}

// window reads a duration such as 24h or 90m. Empty leaves every delete
// irreversible.
function window(raw: string): number {
  if (!raw) return 0;
  const parts = /^(\d+)([smhd])$/.exec(raw.trim());
  if (!parts) throw new Error(`the snapshot window ${raw} must be a duration such as 24h`);
  switch (parts[2]) {
    case "s":
      return parseInt(parts[1], 10);
    case "m":
      return parseInt(parts[1], 10) * 60;
    case "h":
      return parseInt(parts[1], 10) * 3600;
    default:
      return parseInt(parts[1], 10) * 86400;
  }
}

function settingList(key: string): Row[] {
  const raw = setting(key);
  if (!raw) return [];
  const parsed = JSON.parse(raw);
  if (!Array.isArray(parsed)) throw new Error(`the ${key} setting must be a JSON list`);
  return parsed as Row[];
}

function containerOf(raw: Row): Container {
  const project = String(raw.project || "");
  const name = String(raw.name || "");
  if (!PLAIN_NAME.test(project) || !PLAIN_NAME.test(name)) {
    throw new Error(`container ${name} in project ${project} needs a plain name`);
  }
  const roots: string[] = [];
  for (const path of (raw.cache_paths || []) as string[]) roots.push(cacheRoot(path));
  return { project: project, name: name, environment: String(raw.environment || ""), cache_paths: roots };
}

function commandOf(raw: Row): Command {
  const name = String(raw.name || "");
  const argv: string[] = [];
  for (const arg of (raw.argv || []) as string[]) argv.push(arg);
  if (!PLAIN_NAME.test(name)) throw new Error(`read-only command ${name} needs a plain name`);
  if (argv.length === 0 || argv[0].charAt(0) !== "/") {
    throw new Error(`read-only command ${name} needs an argv starting with an absolute program path`);
  }
  return { name: name, argv: argv };
}

// config reads the settings a call acts under. Settings are only readable once
// core has bound the host functions, so every handler reads them itself.
function config(): Config {
  const endpoint = String(setting("endpoint") || "").trim().replace(/\/+$/, "");
  if (!endpoint.startsWith("https://")) {
    throw new Error("the endpoint setting must be the Incus API URL over https, such as https://incus.example.com:8443");
  }
  const serverCert = String(setting("server_certificate") || "").trim();
  if (serverCert && serverCert.indexOf("-----BEGIN CERTIFICATE-----") !== 0) {
    throw new Error("the server_certificate setting must be a PEM certificate starting with -----BEGIN CERTIFICATE-----");
  }
  const cfg: Config = {
    endpoint: endpoint,
    serverCert: serverCert,
    containers: {},
    commands: {},
    window: window(String(setting("snapshot_window") || "")),
  };
  for (const raw of settingList("containers")) {
    const container = containerOf(raw);
    cfg.containers[ref(container.project, container.name)] = container;
  }
  if (Object.keys(cfg.containers).length === 0) throw new Error("the containers setting names no container");
  for (const raw of settingList("commands")) {
    const command = commandOf(raw);
    cfg.commands[command.name] = command;
  }
  return cfg;
}

function target(cfg: Config, i: Row): Container {
  const container = cfg.containers[ref(String(i.project || ""), String(i.container || ""))];
  if (!container) throw new Error(`container ${i.container} in project ${i.project} isn't configured`);
  return container;
}

// ---- the Incus API ----

// request is one call to the Incus API. Core presents the client certificate
// and pins the server's certificate when the installation names one, so neither
// is the script's to hold.
function request(cfg: Config, path: string, init?: { method?: string; headers?: Record<string, string>; body?: string }) {
  return fetch({ url: cfg.endpoint + path, client_cert: CLIENT_CERT, server_cert: cfg.serverCert, ...init });
}

function api(cfg: Config, path: string, method: string, body?: any): any {
  const res = request(cfg, path, {
    method: method,
    headers: { "Content-Type": "application/json" },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const text = res.body || "";
  let parsed: any = {};
  try {
    parsed = text ? JSON.parse(text) : {};
  } catch (err) {
    parsed = { error: text.slice(0, 200) };
  }
  if (res.status >= 400) {
    throw new Error(`${method} ${path} returned ${res.status}: ${parsed.error || text.slice(0, 200)}`);
  }
  return parsed;
}

// operation waits for an operation Incus started and returns it. A snapshot
// and an exec both answer with one.
function operation(cfg: Config, started: any): any {
  if (started.type === "sync") return started.metadata || {};
  if (!started.operation) throw new Error("Incus answered with neither an operation nor a result");
  const waited = api(cfg, started.operation + "/wait?timeout=" + WAIT_SECONDS, "GET");
  return waited.metadata || {};
}

// output reads and removes one file Incus recorded a command's output in.
// Leaving the file behind fills the server's disk, so a failed delete is
// ignored rather than reported as a failed command.
function output(cfg: Config, ct: Container, url: string | undefined): string {
  if (!url) return "";
  const path = url + (url.indexOf("?") < 0 ? "?" : "&") + "project=" + encodeURIComponent(ct.project);
  const res = request(cfg, path);
  if (res.status >= 400) throw new Error(`read the exec output ${url}: ${res.status}`);
  request(cfg, path, { method: "DELETE" });
  const text = res.body || "";
  return text.length > MAX_OUTPUT ? text.slice(0, MAX_OUTPUT) : text;
}

// exec runs argv inside the container with no shell. Incus records the output
// of a non-interactive command in operation log files, which keeps the whole
// call on the fetch host function instead of a websocket core doesn't hold.
function exec(cfg: Config, ct: Container, argv: string[]): Exec {
  const path = `/1.0/instances/${ct.name}/exec?project=${encodeURIComponent(ct.project)}`;
  const op = operation(cfg, api(cfg, path, "POST", {
    command: argv,
    environment: {},
    interactive: false,
    "wait-for-websocket": false,
    "record-output": true,
  }));
  const meta = op.metadata || {};
  const logs = meta.output || {};
  const stdout = output(cfg, ct, logs["1"]);
  const stderr = output(cfg, ct, logs["2"]);
  if (typeof meta.return !== "number") {
    throw new Error(`command ${argv[0]} in ${ref(ct.project, ct.name)} left no exit code: ${op.err || op.status || "no reason given"}`);
  }
  return { exit: meta.return, stdout: stdout, stderr: stderr };
}

function failure(what: string, res: Exec): string {
  const detail = res.stderr.trim() || res.stdout.trim() || "no output";
  return `${what}: exit ${res.exit}: ${detail.slice(0, 200)}`;
}

// ---- lookups ----

function list(cfg: Config, i: Row): Row[] {
  const project = String(i.project || "");
  let known = false;
  for (const name of Object.keys(cfg.containers)) {
    if (cfg.containers[name].project === project) known = true;
  }
  if (!known) throw new Error(`project ${project} has no configured container`);
  const res = api(cfg, `/1.0/instances?recursion=1&project=${encodeURIComponent(project)}`, "GET");
  const out: Row[] = [];
  for (const instance of (res.metadata || []) as Row[]) {
    if (instance.type !== "container") continue;
    if (!cfg.containers[ref(project, String(instance.name))]) continue;
    out.push({ name: instance.name, status: instance.status });
  }
  return out;
}

function runCommand(cfg: Config, i: Row): Row {
  const ct = target(cfg, i);
  const command = cfg.commands[String(i.command || "")];
  if (!command) throw new Error(`read-only command ${i.command} isn't in the allow-list`);
  const res = exec(cfg, ct, command.argv);
  return { exit_code: res.exit, output: res.stdout };
}

// ---- actions ----

// millis reads an RFC 3339 timestamp. The fraction is cut to milliseconds: the
// host clock and Incus both carry more digits than Date reads.
function millis(iso: string): number {
  return Date.parse(iso.replace(/(\.\d{3})\d+/, "$1"));
}

interface Snapshot {
  name: string;
  created: number;
}

function snapshots(cfg: Config, ct: Container): Snapshot[] {
  const path = `/1.0/instances/${ct.name}/snapshots?recursion=1&project=${encodeURIComponent(ct.project)}`;
  const out: Snapshot[] = [];
  for (const snapshot of (api(cfg, path, "GET").metadata || []) as Row[]) {
    out.push({ name: String(snapshot.name), created: millis(String(snapshot.created_at || "")) });
  }
  return out;
}

// recent says a snapshot of the container is young enough to restore what a
// delete removes now.
function recent(cfg: Config, ct: Container): boolean {
  if (cfg.window <= 0) return false;
  const cutoff = millis(now()) - cfg.window * 1000;
  for (const snapshot of snapshots(cfg, ct)) {
    if (snapshot.created >= cutoff) return true;
  }
  return false;
}

// snapshotName derives the name from the idempotency key, so a retry finds the
// snapshot it took instead of taking another. The key core passes holds
// characters Incus doesn't accept in a name, so it is hashed rather than
// copied.
function snapshotName(key: string): string {
  let low = 0x811c9dc5;
  let high = 0x01000193;
  for (let i = 0; i < key.length; i++) {
    const c = key.charCodeAt(i);
    low = Math.imul(low ^ c, 0x01000193) >>> 0;
    high = Math.imul(high ^ c, 0x85ebca6b) >>> 0;
  }
  return "archie-" + low.toString(16).padStart(8, "0") + high.toString(16).padStart(8, "0");
}

function takeSnapshot(cfg: Config, ct: Container, key: string): string {
  const name = snapshotName(key);
  const path = `/1.0/instances/${ct.name}/snapshots?project=${encodeURIComponent(ct.project)}`;
  const exists = () => snapshots(cfg, ct).some((snapshot) => snapshot.name === name);
  if (!exists()) {
    const op = operation(cfg, api(cfg, path, "POST", { name: name }));
    // The snapshot may have landed before the error came back.
    if (op.err && !exists()) throw new Error(`snapshot ${name} of ${ref(ct.project, ct.name)}: ${op.err}`);
  }
  return name;
}

// deleteCache resolves symlinks inside the container before removing, so a
// link under an allowed path can't lead outside it.
function deleteCache(cfg: Config, ct: Container, path: string): string {
  const id = ref(ct.project, ct.name);
  const allowed = confine(path, ct.cache_paths);
  const resolved = exec(cfg, ct, ["realpath", "-m", "--", allowed]);
  if (resolved.exit !== 0) throw failure(`resolve ${allowed} in ${id}`, resolved);
  const real = confine(resolved.stdout.trim(), ct.cache_paths);
  const removed = exec(cfg, ct, ["rm", "-rf", "--one-file-system", "--", real]);
  if (removed.exit !== 0) throw failure(`remove ${real} in ${id}`, removed);
  return real;
}

function requireKey(key: string | undefined, operation: string): string {
  if (!key) throw new Error(`${operation} needs an idempotency key`);
  return key;
}

// ---- entry points ----

function resolve(req: { operation: string; input: Row }) {
  const cfg = config();
  const i = req.input;
  switch (req.operation) {
    case SNAPSHOT_CONTAINER: {
      const ct = target(cfg, i);
      return {
        // Nothing inside a container is disposable (R17), so the delete never
        // leans on its target being regenerated.
        target: { kind: TARGET_KIND, id: ref(ct.project, ct.name), environment: ct.environment, disposable: false },
        effect: { reversibility: "recoverable", summary: `Takes a snapshot of ${ref(ct.project, ct.name)}; deleting the snapshot undoes it.` },
      };
    }
    case DELETE_CACHE: {
      const ct = target(cfg, i);
      const path = confine(String(i.path || ""), ct.cache_paths);
      const id = ref(ct.project, ct.name);
      if (recent(cfg, ct)) {
        return {
          target: { kind: TARGET_KIND, id: id, environment: ct.environment, disposable: false },
          effect: { reversibility: "recoverable", summary: `Deletes ${path} and everything under it inside ${id}; a snapshot taken recently can restore it.` },
        };
      }
      return {
        target: { kind: TARGET_KIND, id: id, environment: ct.environment, disposable: false },
        effect: { reversibility: "irreversible", summary: `Deletes ${path} and everything under it inside ${id}; no recent snapshot can restore it.` },
      };
    }
    default:
      throw new Error("no action " + req.operation);
  }
}

function run(req: { operation: string; input: Row; idempotency_key?: string }) {
  const cfg = config();
  const i = req.input;
  switch (req.operation) {
    case LIST_CONTAINERS:
      return { output: JSON.stringify({ containers: list(cfg, i) }) };
    case RUN_COMMAND:
      return { output: JSON.stringify(runCommand(cfg, i)) };
    case SNAPSHOT_CONTAINER:
      return { output: JSON.stringify({ snapshot: takeSnapshot(cfg, target(cfg, i), requireKey(req.idempotency_key, SNAPSHOT_CONTAINER)) }) };
    case DELETE_CACHE: {
      requireKey(req.idempotency_key, DELETE_CACHE);
      return { output: JSON.stringify({ deleted: deleteCache(cfg, target(cfg, i), String(i.path || "")) }) };
    }
    default:
      throw new Error("no operation " + req.operation);
  }
}
