// Semaphore as an Archie package. Each job template an operator declares in the
// templates setting is launched through the run_template operation, judged on
// the effect and host resolve returns for it. A launch carries Archie's
// idempotency key in the task message, so a retry or a restart finds the task
// it already started instead of launching another. Everything outside goes
// through fetch, and the token is read with secret() for the one request that
// needs it: it is never put in state, an event, an output or a log line.

declare function setting(key: string): string | null;
declare function secret(ref: string): string;
declare function schedule(every: string): void;
declare function fetch(req: {
  url: string;
  method?: string;
  headers?: Record<string, string>;
  body?: string;
}): { status: number; body: string };

type Row = Record<string, any>;

interface Template {
  action: string;
  template_id: number;
  description?: string;
  effect?: {
    reversibility?: string;
    summary?: string;
    privilege_change?: boolean;
    secret_access?: boolean;
  };
  target?: { kind?: string; environment?: string; disposable?: boolean };
  vars?: Record<string, string>;
  host_var?: string;
}

const POLL_EVERY = "30s";
const MESSAGE_PREFIX = "archie ";
const OUTPUT_LINES = 60;
const RECENT_TASKS = 200;
// The script never sleeps, so run reads the task a few times and reports an
// unknown outcome for one that is still going. A repeat of the call with the
// same key reads it again.
const STATUS_READS = 5;
const FINAL = ["success", "error", "stopped", "rejected"];
const REVERSIBILITY = ["undone_automatically", "recoverable", "irreversible"];
const ACTION = /^[a-z][a-z0-9_]{0,62}$/;
const HOST = /^[A-Za-z0-9][A-Za-z0-9._-]{0,252}$/;

// ---- settings ----

function projectPath(): string {
  const id = Number(setting("project_id"));
  if (!Number.isInteger(id) || id <= 0) throw new Error("the project setting must be a positive number");
  return `/api/project/${id}`;
}

function templates(): Record<string, Template> {
  let list: Template[];
  try {
    list = JSON.parse(setting("templates") || "");
  } catch (e) {
    throw new Error("the templates setting is not JSON");
  }
  if (!Array.isArray(list)) throw new Error("the templates setting must be a list");
  const out: Record<string, Template> = {};
  for (const t of list) {
    if (!t || !ACTION.test(String(t.action)) || !Number.isInteger(t.template_id) || t.template_id <= 0) {
      throw new Error(`template ${JSON.stringify(t && t.action)} needs a lowercase action name and a template_id`);
    }
    if (out[t.action]) throw new Error(`template ${t.action} is declared twice`);
    const rev = t.effect && t.effect.reversibility;
    if (!rev || REVERSIBILITY.indexOf(rev) < 0) {
      throw new Error(`template ${t.action}: reversibility must be undone_automatically, recoverable or irreversible`);
    }
    if (t.host_var && t.vars && t.vars[t.host_var] !== undefined) {
      throw new Error(`template ${t.action}: host_var ${t.host_var} is also one of its vars`);
    }
    out[t.action] = t;
  }
  return out;
}

function templateNamed(name: string): Template {
  const t = templates()[name];
  if (!t) throw new Error(`no template declared as ${name}`);
  return t;
}

// ---- requests ----

function request(method: string, path: string, body?: unknown): any {
  const base = (setting("base_url") || "").replace(/\/+$/, "");
  if (!base) throw new Error("the base URL setting is empty");
  const res = fetch({
    url: base + path,
    method,
    headers: {
      Accept: "application/json",
      "Content-Type": "application/json",
      Authorization: "Bearer " + secret("api.token"),
    },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (res.status < 200 || res.status > 299) {
    throw new Error(`semaphore answered ${res.status} for ${method} ${path.split("?")[0]}`);
  }
  try {
    return res.body ? JSON.parse(res.body) : null;
  } catch (e) {
    throw new Error(`semaphore answered ${method} ${path.split("?")[0]} with a body that is not JSON`);
  }
}

// ---- validation ----

interface Input {
  template: string;
  host: string;
  vars?: Record<string, string>;
}

// checked refuses an input the template does not declare: a host that could
// widen a limit, a variable it does not take, or a declared variable left out.
function checked(i: Input): { t: Template; vars: Record<string, string> } {
  const t = templateNamed(i.template);
  if (!HOST.test(i.host) || i.host === "all") throw new Error(`host ${i.host} must name one inventory host`);
  const vars = i.vars || {};
  const declared = t.vars || {};
  for (const name of Object.keys(vars)) {
    if (declared[name] === undefined) throw new Error(`${name} isn't a variable of ${t.action}`);
  }
  for (const name of Object.keys(declared)) {
    if (!vars[name]) throw new Error(`input needs ${name}`);
  }
  return { t, vars };
}

// confined refuses a template that would run against more than the host it is
// given. Semaphore drops a task's limit unless the template allows overriding
// it, so the playbook would run against the whole inventory.
function confined(t: Template) {
  const tpl = request("GET", `${projectPath()}/templates/${t.template_id}`);
  const allowed = !!(tpl && tpl.task_params && tpl.task_params.allow_override_limit);
  if (!allowed && !t.host_var) {
    throw new Error(
      `template ${t.action}: Semaphore template ${t.template_id} ignores a task's limit, so it would run against every host; allow overriding the limit or set host_var`,
    );
  }
}

// fill puts this action's values into a declared summary's {host} and {var}
// placeholders, so the owner asked reads what this one does.
function fill(summary: string, host: string, vars: Record<string, string>): string {
  let out = summary.split("{host}").join(host);
  for (const name of Object.keys(vars)) out = out.split("{" + name + "}").join(vars[name]);
  return out;
}

// ---- tasks ----

function messageFor(key: string): string {
  return MESSAGE_PREFIX + key;
}

function recent(): Row[] {
  return request("GET", `${projectPath()}/tasks/last?count=${RECENT_TASKS}`) || [];
}

// findTask looks through the project's recent tasks for the one this key
// started.
function findTask(templateId: number, key: string): Row | null {
  const message = messageFor(key);
  for (const tk of recent()) {
    if (tk.template_id === templateId && tk.message === message) return tk;
  }
  return null;
}

function launch(t: Template, host: string, vars: Record<string, string>, key: string): Row {
  const env: Record<string, string> = {};
  for (const name of Object.keys(vars).sort()) env[name] = vars[name];
  if (t.host_var) env[t.host_var] = host;
  return request("POST", `${projectPath()}/tasks`, {
    template_id: t.template_id,
    environment: JSON.stringify(env),
    message: messageFor(key),
    params: { limit: [host] },
  });
}

// outputTail is the end of the task's log.
function outputTail(id: number): string {
  const lines: Row[] = request("GET", `${projectPath()}/tasks/${id}/output`) || [];
  return lines
    .slice(Math.max(0, lines.length - OUTPUT_LINES))
    .map((l) => String(l.output || ""))
    .join("\n");
}

function run_template(i: Input, key: string) {
  const { t, vars } = checked(i);
  confined(t);
  let tk = findTask(t.template_id, key);
  if (!tk) {
    try {
      tk = launch(t, i.host, vars, key);
    } catch (e) {
      // The request may have reached Semaphore before it failed.
      return unknown(`launching template ${t.template_id} could not be confirmed: ${e}`);
    }
  }
  const id = tk.id;
  let status = String(tk.status || "");
  let last = "";
  for (let n = 0; n < STATUS_READS && FINAL.indexOf(status) < 0; n++) {
    try {
      status = String(request("GET", `${projectPath()}/tasks/${id}`).status || "");
    } catch (e) {
      last = String(e);
    }
  }
  if (FINAL.indexOf(status) < 0) {
    return pending(`task ${id} launched, last seen ${status || last || "unknown"}`, { task_id: id, status });
  }
  const tail = outputTail(id);
  if (status !== "success") throw new Error(`task ${id} ended ${status}: ${tail}`);
  return { output: JSON.stringify({ task_id: id, status, output: tail }) };
}

function pending(why: string, fields: Row = {}) {
  return { output: JSON.stringify({ ...fields, note: why }), pending: true };
}

function unknown(why: string, fields: Row = {}) {
  return { output: JSON.stringify({ ...fields, note: why }), outcome_unknown: true };
}

function task_status(i: { template: string; key: string }) {
  const t = templateNamed(i.template);
  const tk = findTask(t.template_id, i.key);
  if (!tk) return { output: "" };
  const status = String(request("GET", `${projectPath()}/tasks/${tk.id}`).status || "");
  const output = FINAL.indexOf(status) >= 0 ? outputTail(tk.id) : "";
  return { output: JSON.stringify({ task_id: tk.id, status, output }) };
}

// ---- events ----

// tick reports the tasks Archie launched that have finished, so a task that
// outlived its run call is still heard. The cursor is the lowest task id not
// yet final, below which everything was reported; an event repeated above it
// has the same source event id and is stored once.
function tick(state: { floor?: number } | null) {
  schedule(POLL_EVERY);
  const mine = recent().filter((tk) => typeof tk.message === "string" && tk.message.indexOf(MESSAGE_PREFIX) === 0);
  // The first tick only sets the cursor, so tasks from before it are not replayed.
  const floor = state && typeof state.floor === "number" ? state.floor : Infinity;
  const events: any[] = [];
  let open = Infinity;
  let top = 0;
  for (const tk of mine) {
    top = Math.max(top, tk.id);
    if (FINAL.indexOf(tk.status) < 0) {
      open = Math.min(open, tk.id);
      continue;
    }
    if (tk.id < floor) continue;
    let output = "";
    try {
      output = outputTail(tk.id);
    } catch {
      // A log read failure must not drop the completion event.
    }
    const key = String(tk.message).slice(MESSAGE_PREFIX.length);
    events.push({
      type: "task.finished",
      source_event_id: `${tk.id}:${tk.status}`,
      link_key: key,
      fields: { task_id: tk.id, template_id: tk.template_id, status: tk.status, key, output },
    });
  }
  return { events, state: { floor: Math.min(open, top + 1) } };
}

// ---- entry points ----

function resolve(req: { operation: string; input: Input }) {
  if (req.operation !== "run_template") throw new Error("no action " + req.operation);
  const { t, vars } = checked(req.input);
  confined(t);
  const e = t.effect || {};
  const target = t.target || {};
  return {
    target: { kind: target.kind || "host", id: req.input.host, environment: target.environment || "", disposable: !!target.disposable },
    effect: {
      reversibility: e.reversibility,
      summary: fill(e.summary || `runs ${t.action}`, req.input.host, vars),
      // A template that does not say it is harmless is judged as if it were not.
      privilege_change: e.privilege_change !== false,
      secret_access: e.secret_access !== false,
    },
  };
}

function run(req: { operation: string; input: any; idempotency_key?: string }) {
  switch (req.operation) {
    case "run_template":
      if (!req.idempotency_key) throw new Error("run_template needs an idempotency key");
      return run_template(req.input, req.idempotency_key);
    case "task_status":
      return task_status(req.input);
    default:
      throw new Error("no operation " + req.operation);
  }
}
