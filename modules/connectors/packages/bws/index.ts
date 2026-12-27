// Bitwarden Secrets Manager as an Archie package. A reference names a secret
// key in the configured organization. Each read exchanges the machine account
// access token for a session token at the identity endpoint, lists the
// organization's secrets to match the decrypted key name, fetches that single
// secret's encrypted value, and decrypts it in the host through crypto.decrypt
// so neither the access token key nor the organization symmetric key ever
// enters the script.

declare function setting(key: string): string | null;
declare function secret(ref: string): string;
declare function fetch(req: {
  url: string;
  method?: string;
  headers?: Record<string, string>;
  body?: string;
}): { status: number; body: string };
declare const crypto: {
  decrypt(ref: string, ciphertext: string, envelope?: string): string;
};

interface Config {
  base: string;
  organizationId: string;
}

interface Input {
  key: string;
}

interface Session {
  accessToken: string;
  encryptedPayload: string;
}

const READ = "read";
const TOKEN = "bws.access_token";
const UUID = /^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$/;

// ---- settings ----

function config(): Config {
  const base = String(setting("base_url") || "").trim().replace(/\/+$/, "");
  if (!base) throw new Error("the base URL setting is empty");
  const organizationId = String(setting("organization_id") || "").trim();
  if (!UUID.test(organizationId)) {
    throw new Error("the organization_id setting must be a UUID");
  }
  return { base: base, organizationId: organizationId };
}

// ---- access token ----

function parseAccessToken(raw: string): { clientId: string; clientSecret: string } {
  const trimmed = String(raw || "").trim();
  const colon = trimmed.indexOf(":");
  if (colon < 0 || colon === trimmed.length - 1) {
    throw new Error("the bws access token is missing its encryption key");
  }
  const parts = trimmed.slice(0, colon).split(".");
  if (parts.length !== 3 || parts[0] !== "0" || !UUID.test(parts[1]) || !parts[2]) {
    throw new Error("the bws access token must be version 0.<client_id>.<client_secret>:<key>");
  }
  return { clientId: parts[1], clientSecret: parts[2] };
}

// ---- the API ----

function exchange(cfg: Config): Session {
  const { clientId, clientSecret } = parseAccessToken(secret(TOKEN));
  const form =
    "grant_type=client_credentials" +
    "&client_id=" + encodeURIComponent(clientId) +
    "&client_secret=" + encodeURIComponent(clientSecret) +
    "&scope=api.secrets";
  const res = fetch({
    url: `${cfg.base}/identity/connect/token`,
    method: "POST",
    headers: {
      Accept: "application/json",
      "Content-Type": "application/x-www-form-urlencoded",
    },
    body: form,
  });
  if (res.status < 200 || res.status > 299) {
    throw new Error(`bitwarden identity answered ${res.status}`);
  }
  let body: any = null;
  try {
    body = res.body ? JSON.parse(res.body) : null;
  } catch (e) {
    throw new Error("bitwarden identity answered with a body that isn't JSON");
  }
  if (!body || typeof body.access_token !== "string" || !body.access_token) {
    throw new Error("bitwarden identity returned no access_token");
  }
  if (typeof body.encrypted_payload !== "string" || !body.encrypted_payload) {
    throw new Error("bitwarden identity returned no encrypted_payload");
  }
  return { accessToken: body.access_token, encryptedPayload: body.encrypted_payload };
}

function apiGet(cfg: Config, session: Session, path: string): any {
  const res = fetch({
    url: `${cfg.base}/api${path}`,
    method: "GET",
    headers: {
      Accept: "application/json",
      Authorization: "Bearer " + session.accessToken,
    },
  });
  if (res.status < 200 || res.status > 299) {
    throw new Error(`bitwarden answered ${res.status} for ${path}`);
  }
  try {
    return res.body ? JSON.parse(res.body) : null;
  } catch (e) {
    throw new Error(`bitwarden answered ${path} with a body that isn't JSON`);
  }
}

function secretValue(cfg: Config, i: Input): string {
  const name = String(i.key || "");
  if (!name) throw new Error("reference key is empty");
  const session = exchange(cfg);
  const listed = apiGet(cfg, session, `/organizations/${encodeURIComponent(cfg.organizationId)}/secrets`);
  const rows: any[] = Array.isArray(listed && listed.secrets) ? listed.secrets : [];
  let matchId = "";
  for (const row of rows) {
    if (!row || typeof row.id !== "string" || typeof row.key !== "string") continue;
    const decryptedKey = crypto.decrypt(TOKEN, row.key, session.encryptedPayload);
    if (decryptedKey === name) {
      matchId = row.id;
      break;
    }
  }
  if (!matchId) {
    throw new Error(`bitwarden holds no secret named ${name}`);
  }
  const detail = apiGet(cfg, session, `/secrets/${encodeURIComponent(matchId)}`);
  if (!detail || typeof detail.value !== "string" || !detail.value) {
    throw new Error(`bitwarden secret ${name} holds no value`);
  }
  const value = crypto.decrypt(TOKEN, detail.value, session.encryptedPayload);
  if (!value) {
    throw new Error(`bitwarden secret ${name} is empty`);
  }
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
