// ServiceNow as an Archie package. It hears change approvals and incident
// updates, answers CMDB ownership and change calendar questions, and raises
// and updates incidents and change requests. Everything outside goes through
// fetch, and the credential is read with secret() for the one request that
// needs it: it is never put in state, an event, an output or a log line.

declare function setting(key: string): string | null;
declare function secret(ref: string): string;
declare function now(): string;
declare function schedule(every: string): void;
declare function fetch(req: {
  url: string;
  method?: string;
  headers?: Record<string, string>;
  body?: string;
}): { status: number; body: string };

type Row = Record<string, any>;

interface Finding {
  text: string;
  evidence?: string;
  strength?: string;
}
interface Verdict {
  guard: string;
  ceiling: number;
  findings?: Finding[];
  blind_spots?: string[];
}
interface PlannedAction {
  operation: string;
  input?: unknown;
  digest?: string;
  target?: string;
}
interface Evidence {
  findings?: Finding[];
  verdicts?: Verdict[];
  actions?: PlannedAction[];
}

// Marks the records Archie created, so polling reads only those.
const ORIGIN = "archie";
const POLL_EVERY = "30s";
const MAX_RECORDS = 100;
const DESCRIPTION_CAP = 3900;
const DEFAULT_DATA_CLASS_FIELD = "u_data_class";
const DEFAULT_SUBMIT_STATE = "-3";
const CANCELED_STATE = "4";
const IDENTITY_PREFIX = "servicenow:";

// ---- requests ----

function base(): string {
  const url = (setting("instance_url") || "").replace(/\/+$/, "");
  if (!url) throw new Error("the instance URL setting is empty");
  return url;
}

const B64 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";

function base64(text: string): string {
  const bytes = unescape(encodeURIComponent(text));
  let out = "";
  for (let i = 0; i < bytes.length; i += 3) {
    const a = bytes.charCodeAt(i);
    const b = i + 1 < bytes.length ? bytes.charCodeAt(i + 1) : NaN;
    const c = i + 2 < bytes.length ? bytes.charCodeAt(i + 2) : NaN;
    out += B64[a >> 2] + B64[((a & 3) << 4) | ((isNaN(b) ? 0 : b) >> 4)];
    out += isNaN(b) ? "=" : B64[((b & 15) << 2) | ((isNaN(c) ? 0 : c) >> 6)];
    out += isNaN(c) ? "=" : B64[c & 63];
  }
  return out;
}

// request calls the Table API as the integration user. The header lives only
// in this call's arguments.
function request(method: string, path: string, body?: unknown): any {
  const res = fetch({
    url: base() + path,
    method,
    headers: {
      Accept: "application/json",
      "Content-Type": "application/json",
      Authorization: "Basic " + base64(secret("api.username") + ":" + secret("api.password")),
    },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  let parsed: any = null;
  try {
    parsed = res.body ? JSON.parse(res.body) : null;
  } catch (e) {
    throw new Error(`servicenow answered ${res.status} with a body that is not JSON`);
  }
  if (res.status < 200 || res.status > 299) {
    const detail = parsed && parsed.error ? `${parsed.error.message || ""} ${parsed.error.detail || ""}`.trim() : "";
    throw new Error(`servicenow answered ${res.status} for ${method} ${path.split("?")[0]}: ${detail}`);
  }
  return parsed;
}

// q quotes a value for an encoded query, where ^ separates conditions.
function q(value: string): string {
  if (/[\^\n\r]/.test(value)) throw new Error("a query value can't contain ^ or a line break");
  return value;
}

function list(table: string, query: string, fields: string[], limit = MAX_RECORDS): Row[] {
  const path =
    `/api/now/table/${table}?sysparm_query=${encodeURIComponent(query)}` +
    `&sysparm_fields=${fields.join(",")}&sysparm_limit=${limit}` +
    "&sysparm_exclude_reference_link=true&sysparm_display_value=false";
  const body = request("GET", path);
  return (body && body.result) || [];
}

// ref reads a reference column, which comes back as the sys_id, or as an
// object with the sys_id in value.
function ref(v: any): string {
  if (!v) return "";
  return typeof v === "string" ? v : v.value || "";
}

// ---- time ----

// ServiceNow writes UTC as "2026-11-29 01:02:03" with no zone.
function fromServiceNow(value: string | undefined): string {
  if (!value) return "";
  const t = new Date(value.replace(" ", "T") + (value.includes("T") ? "" : "Z"));
  return isNaN(t.getTime()) ? "" : t.toISOString();
}

function toServiceNow(iso: string): string {
  const t = new Date(iso);
  if (isNaN(t.getTime())) throw new Error("not a time: " + iso);
  return t.toISOString().slice(0, 19).replace("T", " ");
}

// ---- events ----

// eventOf turns a change request or incident row into at most one event. The
// webhook and the poll both come through here, so a decision heard twice has
// one source event id and is stored once.
function eventOf(table: string, row: Row) {
  const number = String(row.number || "");
  const sys_id = ref(row.sys_id);
  if (!number || !sys_id) throw new Error(`a ${table} record has no number or sys_id`);
  const updated = fromServiceNow(row.sys_updated_on);
  if (table === "change_request") {
    const approval = String(row.approval || "");
    if (approval !== "approved" && approval !== "rejected") return null;
    return {
      type: approval === "approved" ? "change.approved" : "change.rejected",
      source_event_id: `${number}:${approval}`,
      link_key: number,
      occurred_at: updated || undefined,
      fields: {
        number,
        sys_id,
        approval,
        state: String(row.state || ""),
        short_description: String(row.short_description || ""),
        updated_at: updated,
      },
    };
  }
  if (table === "incident") {
    const mod = String(row.sys_mod_count || "");
    return {
      type: "incident.updated",
      source_event_id: `${number}:${mod || updated}`,
      link_key: number,
      occurred_at: updated || undefined,
      fields: {
        number,
        sys_id,
        state: String(row.state || ""),
        priority: String(row.priority || ""),
        short_description: String(row.short_description || ""),
        mod_count: mod,
        updated_at: updated,
      },
    };
  }
  throw new Error("unsupported table " + table);
}

// intake parses a business rule's POST of {"table": ..., "record": {...}}. Core
// has already checked the shared token.
function intake(req: { payload: string }) {
  let msg: { table?: string; record?: Row };
  try {
    msg = JSON.parse(req.payload);
  } catch (e) {
    throw new Error("not a ServiceNow notification");
  }
  if (!msg || !msg.table || !msg.record) throw new Error("notification names no table or record");
  const event = eventOf(msg.table, msg.record);
  return event ? [event] : [];
}

const POLL_FIELDS = ["number", "sys_id", "approval", "state", "priority", "short_description", "sys_mod_count", "sys_updated_on"];

// tick polls what Archie raised, as the fallback for a webhook that is down or
// not configured. The cursor is the newest sys_updated_on seen.
function tick(state: { cursor?: string } | null) {
  schedule(POLL_EVERY);
  const cursor = (state && state.cursor) || toServiceNow(now());
  const where = `correlation_display=${ORIGIN}^sys_updated_on>=${q(cursor)}^ORDERBYsys_updated_on`;
  const events: any[] = [];
  let next = cursor;
  for (const table of ["change_request", "incident"]) {
    for (const row of list(table, where, POLL_FIELDS)) {
      const event = eventOf(table, row);
      if (event) events.push(event);
      const at = String(row.sys_updated_on || "");
      if (at > next) next = at;
    }
  }
  return { events, state: { cursor: next } };
}

// ---- deliveries ----

function describe(e: Evidence): string {
  const out: string[] = [];
  if (e.findings && e.findings.length) {
    out.push("Findings:");
    for (const f of e.findings) {
      out.push(`- ${f.text}` + (f.strength ? ` (${f.strength})` : "") + (f.evidence ? `\n  Evidence: ${f.evidence}` : ""));
    }
  }
  if (e.verdicts && e.verdicts.length) {
    out.push("Verdicts:");
    for (const v of e.verdicts) {
      out.push(`- ${v.guard}: ceiling ${v.ceiling}`);
      for (const f of v.findings || []) out.push(`  - ${f.text}`);
      for (const b of v.blind_spots || []) out.push(`  - blind spot: ${b}`);
    }
  }
  if (e.actions && e.actions.length) {
    out.push("Actions, exactly as they will run:");
    for (const a of e.actions) {
      out.push(`- ${a.operation}` + (a.target ? ` on ${a.target}` : "") + `: ${JSON.stringify(a.input === undefined ? {} : a.input)}` + (a.digest ? ` [digest ${a.digest}]` : ""));
    }
  }
  return out.join("\n");
}

function compose(head: string, e: Evidence): string {
  const text = [head, describe(e)].filter((s) => s).join("\n\n");
  return text.length > DESCRIPTION_CAP ? text.slice(0, DESCRIPTION_CAP) + "\n[truncated]" : text;
}

function ciSysId(name: string | undefined): string | undefined {
  if (!name) return undefined;
  const rows = list("cmdb_ci", `name=${q(name)}`, ["sys_id"], 1);
  if (!rows.length) throw new Error(`no configuration item named ${name}`);
  return ref(rows[0].sys_id);
}

// findBy returns the record Archie already made under this idempotency key, so
// a retried delivery never makes a second one.
function findBy(table: string, key: string): Row | null {
  const rows = list(table, `correlation_id=${q(key)}^correlation_display=${ORIGIN}`, ["number", "sys_id", "state"], 1);
  return rows.length ? rows[0] : null;
}

function requireKey(key: string | undefined, op: string): string {
  if (!key) throw new Error(`${op} needs an idempotency key`);
  return key;
}

function createIncident(input: Row, key: string) {
  const existing = findBy("incident", key);
  if (existing) return String(existing.number);
  const ci = ciSysId(input.cmdb_ci);
  const body: Row = {
    short_description: input.short_description,
    description: compose(input.description || "", input),
    correlation_id: key,
    correlation_display: ORIGIN,
  };
  if (input.urgency) body.urgency = input.urgency;
  if (input.impact) body.impact = input.impact;
  if (ci) body.cmdb_ci = ci;
  return String(request("POST", "/api/now/table/incident", body).result.number);
}

// journalHas says whether a work note carrying the marker was already added.
function journalHas(sysId: string, marker: string): boolean {
  return list("sys_journal_field", `element_id=${q(sysId)}^element=work_notes^valueLIKE${q(marker)}`, ["sys_id"], 1).length > 0;
}

function updateIncident(input: Row, key: string) {
  const rows = list("incident", `number=${q(input.number)}`, ["number", "sys_id"], 1);
  if (!rows.length) throw new Error(`no incident ${input.number}`);
  const sysId = ref(rows[0].sys_id);
  const marker = `[archie:${key}]`;
  const body: Row = {};
  const note = compose(input.work_note || "", input);
  if (note && !journalHas(sysId, marker)) body.work_notes = `${note}\n${marker}`;
  if (input.state) body.state = input.state;
  if (input.close_notes) body.close_notes = input.close_notes;
  if (Object.keys(body).length) request("PATCH", `/api/now/table/incident/${sysId}`, body);
  return String(rows[0].number);
}

function raiseChange(input: Row, key: string) {
  const existing = findBy("change_request", key);
  if (existing) return String(existing.number);
  const ci = ciSysId(input.cmdb_ci);
  const body: Row = {
    type: "normal",
    short_description: input.short_description,
    description: compose(input.description || "", input),
    correlation_id: key,
    correlation_display: ORIGIN,
    state: setting("submit_state") || DEFAULT_SUBMIT_STATE,
  };
  if (ci) body.cmdb_ci = ci;
  return String(request("POST", "/api/now/table/change_request", body).result.number);
}

function withdrawChange(input: Row, key: string) {
  const existing = findBy("change_request", input.key);
  if (!existing) throw new Error(`no change request was raised under ${input.key}`);
  if (String(existing.state) !== CANCELED_STATE) {
    request("PATCH", `/api/now/table/change_request/${ref(existing.sys_id)}`, {
      state: CANCELED_STATE,
      work_notes: `Withdrawn by Archie: ${input.reason}\n[archie:${key}]`,
    });
  }
  return String(existing.number);
}

// ---- lookups ----

function identity(userSysId: string): { identity: string; name: string } | null {
  if (!userSysId) return null;
  const rows = list("sys_user", `sys_id=${q(userSysId)}`, ["user_name", "name"], 1);
  if (!rows.length || !rows[0].user_name) return null;
  return { identity: IDENTITY_PREFIX + rows[0].user_name, name: String(rows[0].name || "") };
}

// delegate is the person the owner has delegated approvals to right now.
function delegateOf(ownerSysId: string): string {
  const at = toServiceNow(now());
  const rows = list(
    "sys_user_delegate",
    `user=${q(ownerSysId)}^approvals=true^starts<=${q(at)}^ends>=${q(at)}`,
    ["delegate"],
    1,
  );
  const who = rows.length ? identity(ref(rows[0].delegate)) : null;
  return who ? who.identity : "";
}

function groupName(sysId: string): string {
  if (!sysId) return "";
  const rows = list("sys_user_group", `sys_id=${q(sysId)}`, ["name"], 1);
  return rows.length ? String(rows[0].name || "") : "";
}

// ownership reads the server, then its application, then the application's
// owner. The owner asked is the application's owned_by, never the server's.
function ownership(name: string) {
  const dataField = setting("data_class_field") || DEFAULT_DATA_CLASS_FIELD;
  if (!/^[a-z][a-z0-9_]*$/.test(dataField)) throw new Error("the data class field setting is not a column name");
  const ciFields = ["sys_id", "name", "used_for", "owned_by", "support_group", dataField];

  const servers = list("cmdb_ci_server", `name=${q(name)}^ORfqdn=${q(name)}^ORhost_name=${q(name)}`, ciFields, 1);
  const server = servers.length ? servers[0] : null;
  let app: Row | null = null;
  if (server) {
    const links = list("cmdb_rel_ci", `child=${q(ref(server.sys_id))}^parent.sys_class_nameLIKEcmdb_ci_appl^ORDERBYparent.name`, ["parent"], 1);
    if (links.length) app = list("cmdb_ci_appl", `sys_id=${q(ref(links[0].parent))}`, ciFields, 1)[0] || null;
  } else {
    const apps = list("cmdb_ci_appl", `name=${q(name)}`, ciFields, 1);
    app = apps.length ? apps[0] : null;
  }
  if (!server && !app) return null;

  const owner = app ? identity(ref(app.owned_by)) : null;
  return {
    server: server ? String(server.name) : "",
    application: app ? String(app.name) : "",
    owner: owner ? owner.identity : "",
    owner_name: owner ? owner.name : "",
    delegate: app && owner ? delegateOf(ref(app.owned_by)) : "",
    support_group: groupName(ref(app ? app.support_group : server && server.support_group)),
    environment: String((server && server.used_for) || (app && app.used_for) || ""),
    data_class: String((server && server[dataField]) || (app && app[dataField]) || ""),
  };
}

function blackouts(after: string | undefined) {
  const from = toServiceNow(after || now());
  const spans = list(
    "cmn_schedule_span",
    `schedule.type=blackout^end_date_time>=${q(from)}^ORDERBYstart_date_time`,
    ["name", "start_date_time", "end_date_time", "schedule"],
  );
  return {
    blackouts: spans.map((s) => ({
      from: fromServiceNow(s.start_date_time),
      to: fromServiceNow(s.end_date_time),
      reason: String(s.name || ""),
    })),
  };
}

// ---- entry points ----

function resolve(req: { operation: string; input: Row }) {
  const i = req.input;
  switch (req.operation) {
    case "create_incident":
      return { target: { kind: "incident", environment: "" }, effect: { reversibility: "recoverable", summary: `creates incident "${i.short_description}"` } };
    case "update_incident":
      return { target: { kind: "incident", id: i.number }, effect: { reversibility: "recoverable", summary: `updates incident ${i.number}` } };
    case "change_request":
      return { target: { kind: "change_request" }, effect: { reversibility: "recoverable", summary: `raises change request "${i.short_description}" for approval` } };
    case "change_request_withdraw":
      return { target: { kind: "change_request", id: i.key }, effect: { reversibility: "recoverable", summary: `withdraws the change request raised as ${i.key}` } };
    default:
      throw new Error("no action " + req.operation);
  }
}

function run(req: { operation: string; input: Row; idempotency_key?: string }) {
  const i = req.input;
  switch (req.operation) {
    case "create_incident":
      return { output: createIncident(i, requireKey(req.idempotency_key, req.operation)) };
    case "update_incident":
      return { output: updateIncident(i, requireKey(req.idempotency_key, req.operation)) };
    case "change_request":
      return { output: raiseChange(i, requireKey(req.idempotency_key, req.operation)) };
    case "change_request_withdraw":
      return { output: withdrawChange(i, requireKey(req.idempotency_key, req.operation)) };
    case "ownership": {
      const found = ownership(i.name);
      return { output: found ? JSON.stringify(found) : "" };
    }
    case "target_facts": {
      const found = i.id ? ownership(i.id) : null;
      return {
        output: JSON.stringify({
          found: !!found,
          owner_identity: found ? found.owner : "",
          data_class: found ? found.data_class : "",
          count: found ? 1 : 0,
        }),
      };
    }
    case "change_blackouts":
      return { output: JSON.stringify(blackouts(i.after)) };
    default:
      throw new Error("no operation " + req.operation);
  }
}
