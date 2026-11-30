// Vault and OpenBao as an Archie package. A reference resolves to the one field
// it names in a KV mount, over the Vault API, on KV version 1 or 2. The mount
// and the version are installation settings, so a reference is a path inside
// the mount and the field to read. Every call goes through fetch, and the token
// is read with secret() for the one request that needs it: it never enters the
// script, a state value, an output or a log line.

declare function setting(key: string): string | null;
declare function secret(ref: string): string;
declare function fetch(req: {
  url: string;
  method?: string;
  headers?: Record<string, string>;
  body?: string;
}): { status: number; body: string };

type Row = Record<string, any>;

interface Config {
  base: string;
  mount: string;
  version: string;
}

interface Ref {
  path: string;
  field: string;
}

interface Input {
  key: string;
  version?: number;
}

const READ = "read";
const TOKEN = "vault.token";
const KV_V1 = "1";
const KV_V2 = "2";
// A path segment and a field name. A reference reaches one secret under the
// mount, never a wildcard and never a step up out of it.
const NAME = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/;

// ---- settings ----

function config(): Config {
  const base = String(setting("base_url") || "").trim().replace(/\/+$/, "");
  if (!base) throw new Error("the base URL setting is empty");
  const mount = String(setting("mount") || "").trim().replace(/^\/+/, "").replace(/\/+$/, "");
  if (!mount) throw new Error("the mount setting is empty");
  for (const segment of mount.split("/")) {
    if (!NAME.test(segment)) throw new Error(`the mount setting ${mount} isn't a mount path`);
  }
  const version = String(setting("kv_version") || "").trim();
  if (version !== KV_V1 && version !== KV_V2) throw new Error("the KV version setting must be 1 or 2");
  return { base: base, mount: mount, version: version };
}

// ---- the reference ----

// reference splits a key such as app/config/password into the path inside the
// mount and the field to read.
function reference(key: string): Ref {
  const at = key.lastIndexOf("/");
  const path = at > 0 ? key.slice(0, at) : "";
  const field = at > 0 ? key.slice(at + 1) : "";
  if (!path || !field) {
    throw new Error(`reference ${key} needs a path inside the mount and a field, such as app/config/password`);
  }
  for (const segment of path.split("/")) {
    if (!NAME.test(segment)) throw new Error(`reference ${key} doesn't name a secret path`);
  }
  if (!NAME.test(field)) throw new Error(`reference ${key} doesn't name a field`);
  return { path: path, field: field };
}

// ---- the API ----

function url(cfg: Config, ref: Ref, version: number | undefined): string {
  const path = ref.path.split("/").map(encodeURIComponent).join("/");
  // A KV version 2 read goes through data/, so a version can be asked for; a
  // KV version 1 mount answers the path itself.
  const readPath = cfg.version === KV_V2 ? `${cfg.mount}/data/${path}` : `${cfg.mount}/${path}`;
  return `${cfg.base}/v1/${readPath}${version === undefined ? "" : `?version=${version}`}`;
}

// fields returns the secret's own fields: a KV version 2 answer nests them under
// data.data, and repeats them under metadata.
function fields(cfg: Config, ref: Ref, body: any): Row {
  const outer = body && body.data;
  if (!outer || typeof outer !== "object") throw new Error(`vault holds no secret at ${cfg.mount}/${ref.path}`);
  if (cfg.version !== KV_V2) return outer;
  // A version that was deleted or destroyed keeps its metadata and loses its
  // data, so it reads as missing rather than empty.
  const inner = outer.data;
  if (!inner || typeof inner !== "object") throw new Error(`vault holds no secret at ${cfg.mount}/${ref.path}`);
  return inner;
}

function secretValue(cfg: Config, i: Input): string {
  const ref = reference(String(i.key || ""));
  const version = i.version;
  if (version !== undefined) {
    if (!Number.isInteger(version) || version < 1) throw new Error("a version must be a positive whole number");
    if (cfg.version !== KV_V2) throw new Error(`the mount ${cfg.mount} is KV version 1, which keeps no secret versions`);
  }
  const res = fetch({
    url: url(cfg, ref, version),
    method: "GET",
    headers: { Accept: "application/json", "X-Vault-Token": secret(TOKEN) },
  });
  // Nothing falls back to another store: a read that fails is the answer.
  if (res.status === 404) throw new Error(`vault holds no secret at ${cfg.mount}/${ref.path}`);
  if (res.status < 200 || res.status > 299) {
    throw new Error(`vault answered ${res.status} for ${cfg.mount}/${ref.path}`);
  }
  let body: any = null;
  try {
    body = res.body ? JSON.parse(res.body) : null;
  } catch (e) {
    throw new Error(`vault answered ${cfg.mount}/${ref.path} with a body that isn't JSON`);
  }
  const data = fields(cfg, ref, body);
  const value = data[ref.field];
  if (value === undefined || value === null || value === "") {
    throw new Error(`vault holds no ${ref.field} under ${cfg.mount}/${ref.path}`);
  }
  if (typeof value !== "string") throw new Error(`${ref.field} under ${cfg.mount}/${ref.path} isn't a string`);
  return value;
}

// ---- entry points ----

function run(req: { operation: string; input: Input }) {
  switch (req.operation) {
    case READ:
      return { output: secretValue(config(), req.input) };
    default:
      throw new Error("no operation " + req.operation);
  }
}
