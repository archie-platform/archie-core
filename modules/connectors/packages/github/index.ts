// GitHub as an Archie package. An issue delivery arrives as an event; a
// comment, a set of labels and closing go out as judged actions on the issue
// they name. Core verifies the delivery's signature before intake sees it, and
// the token is read with secret() for the one request that needs it: it is
// never put in state, an event, an output or a log line.

declare function setting(key: string): string | null;
declare function secret(ref: string): string;
declare function fetch(req: {
  url: string;
  method?: string;
  headers?: Record<string, string>;
  body?: string;
}): { status: number; body: string };

type Row = Record<string, any>;

interface Issue {
  owner: string;
  repo: string;
  number: number;
}

// The issue actions that are worth an event. GitHub sends many other event
// kinds to the same endpoint, and a pull request or a comment is not one of
// these.
const EVENT_ACTIONS: Record<string, string> = {
  opened: "issue.opened",
  reopened: "issue.reopened",
  closed: "issue.closed",
};
const OWNER = /^[A-Za-z0-9][A-Za-z0-9-]{0,38}$/;
const REPO = /^[A-Za-z0-9._-]{1,100}$/;
const COMMENT_LIMIT = 60000;
const COMMENT_PAGE = 100;

// ---- requests ----

function apiUrl(): string {
  const base = (setting("api_url") || "").replace(/\/+$/, "");
  if (!base) throw new Error("the API URL setting is empty");
  if (!/^https?:\/\//.test(base)) throw new Error("the API URL setting must start with https://");
  return base;
}

function request(method: string, path: string, body?: unknown): any {
  const res = fetch({
    url: apiUrl() + path,
    method,
    headers: {
      Accept: "application/vnd.github+json",
      "X-GitHub-Api-Version": "2022-11-28",
      ...(body === undefined ? {} : { "Content-Type": "application/json" }),
      Authorization: "Bearer " + secret("api.token"),
    },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (res.status < 200 || res.status > 299) {
    throw new Error(`github answered ${res.status} for ${method} ${path.split("?")[0]}`);
  }
  try {
    return res.body ? JSON.parse(res.body) : null;
  } catch (e) {
    throw new Error(`github answered ${method} ${path.split("?")[0]} with a body that is not JSON`);
  }
}

// issuePath checks what an action names and returns the issue's endpoint. Every
// action goes through it, so a malformed input never reaches the API.
function issuePath(i: Issue): string {
  if (!OWNER.test(String(i.owner || ""))) throw new Error(`owner ${JSON.stringify(i.owner)} isn't a GitHub account name`);
  if (!REPO.test(String(i.repo || ""))) throw new Error(`repo ${JSON.stringify(i.repo)} isn't a repository name`);
  const number = Number(i.number);
  if (!Number.isInteger(number) || number <= 0) throw new Error("the issue number must be a positive whole number");
  return `/repos/${i.owner}/${i.repo}/issues/${number}`;
}

function targetOf(i: Issue) {
  issuePath(i);
  return { kind: "issue", id: `${i.owner}/${i.repo}#${Number(i.number)}` };
}

// ---- actions ----

// markerFor is how a repeated call finds the comment it already posted: it is
// an HTML comment, so it is hidden in the rendered issue.
function markerFor(key: string): string {
  return `<!-- archie:${key} -->`;
}

function alreadyCommented(path: string, key: string): boolean {
  const marker = markerFor(key);
  const comments: Row[] = request("GET", `${path}/comments?per_page=${COMMENT_PAGE}`) || [];
  return comments.some((c) => String(c.body || "").indexOf(marker) >= 0);
}

function comment_issue(i: Issue & { body: string }, key: string) {
  const path = issuePath(i);
  const body = String(i.body || "").trim();
  if (!body) throw new Error("a comment needs a body");
  if (body.length > COMMENT_LIMIT) throw new Error(`a comment is at most ${COMMENT_LIMIT} characters`);
  // shortcut: only the newest comments are read, so a retry whose comment has
  // been pushed past one page posts again. Page them when an issue gets busier.
  if (alreadyCommented(path, key)) return { output: JSON.stringify({ commented: false, id: 0 }) };
  const res = request("POST", `${path}/comments`, { body: `${body}\n\n${markerFor(key)}` });
  return { output: JSON.stringify({ commented: true, id: (res && res.id) || 0, url: String((res && res.html_url) || "") }) };
}

function add_labels(i: Issue & { labels: string[] }) {
  const path = issuePath(i);
  const labels: string[] = (i.labels || []).map((l) => String(l).trim()).filter((l) => l !== "");
  if (!labels.length) throw new Error("add_labels needs at least one label");
  const res = request("POST", `${path}/labels`, { labels }) || [];
  return { output: JSON.stringify({ labels: res.map((l: Row) => String(l.name || "")) }) };
}

function close_issue(i: Issue) {
  const res = request("PATCH", issuePath(i), { state: "closed" });
  return { output: JSON.stringify({ state: String((res && res.state) || "closed") }) };
}

// ---- events ----

// intake turns an issue delivery into one event. GitHub posts every event kind
// to one endpoint, so a delivery that carries a pull request or a comment, or
// an action these events don't cover, is not one of them and yields nothing:
// refusing it would fail every other delivery a repository sends.
function intake(req: { payload: string }) {
  let body: Row;
  try {
    body = JSON.parse(req.payload);
  } catch (e) {
    throw new Error("not a GitHub delivery");
  }
  if (!body || typeof body !== "object") throw new Error("not a GitHub delivery");
  const action = String(body.action || "");
  const type = EVENT_ACTIONS[action];
  const withdraws = action === "closed" || action === "unassigned";
  const issue = body.issue as Row | undefined;
  if ((!type && !withdraws) || !issue || body.pull_request || body.comment) return [];
  const repo = body.repository as Row | undefined;
  const owner = String((repo && repo.owner && repo.owner.login) || "");
  const name = String((repo && repo.name) || "");
  const number = Number(issue.number);
  if (!OWNER.test(owner) || !REPO.test(name) || !Number.isInteger(number) || number <= 0) {
    throw new Error("the delivery names no repository or issue number");
  }
  const labels = (issue.labels || [])
    .map((l: any) => String((l && l.name) || l || ""))
    .filter((l: string) => l !== "");
  const updated = String(issue.updated_at || "");
  const linkKey = `${owner}/${name}#${number}`;
  const fields: Row = {
    owner,
    repo: name,
    number,
    title: String(issue.title || ""),
    body: String(issue.body || ""),
    author: String((issue.user && issue.user.login) || ""),
    labels,
    url: String(issue.html_url || ""),
  };
  const out: Row[] = [];
  if (type) {
    out.push({
      type,
      // The same delivery repeated by a retry, and the same state of an issue
      // heard twice, carry one id and are stored once.
      source_event_id: `${linkKey}:${action}:${updated}`,
      link_key: linkKey,
      occurred_at: updated || undefined,
      fields,
    });
  }
  if (withdraws) {
    out.push({
      type: "issue.withdrawn",
      source_event_id: `${linkKey}:withdrawn:${action}:${updated}`,
      link_key: linkKey,
      occurred_at: updated || undefined,
      fields: { ...fields, reason: action },
    });
  }
  return out;
}

// ---- entry points ----

function resolve(req: { operation: string; input: Issue & { labels?: string[] } }) {
  const target = targetOf(req.input);
  const summaries: Record<string, string> = {
    comment_issue: `comments on ${target.id}`,
    add_labels: `adds ${(req.input.labels || []).join(", ")} to ${target.id}`,
    close_issue: `closes ${target.id}`,
  };
  const summary = summaries[req.operation];
  if (!summary) throw new Error("no action " + req.operation);
  return { target, effect: { summary, privilege_change: false, secret_access: true } };
}

function run(req: { operation: string; input: any; idempotency_key?: string }) {
  switch (req.operation) {
    case "comment_issue":
      if (!req.idempotency_key) throw new Error("comment_issue needs an idempotency key");
      return comment_issue(req.input, req.idempotency_key);
    case "add_labels":
      return add_labels(req.input);
    case "close_issue":
      return close_issue(req.input);
    default:
      throw new Error("no operation " + req.operation);
  }
}
