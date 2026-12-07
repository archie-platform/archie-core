#!/usr/bin/env bash
# install.sh - installs Archie for the current user.
#
#   curl -fsSL https://offloaded.dev/install.sh | bash
#
# Downloads a release from its GitHub release, checks it against the published
# SHA-256, installs `archie` to ${XDG_BIN_HOME:-~/.local/bin}, writes a
# bootstrap config.toml, starts the bundled PostgreSQL and installs one systemd
# user unit.
# Config: ${XDG_CONFIG_HOME:-~/.config}/archie   Data: ${XDG_DATA_HOME:-~/.local/share}/archie

set -euo pipefail

MODULE="github.com/archie-platform/archie-core"
SOURCE_GIT="https://github.com/archie-platform/archie-core.git"
# Where releases come from: the GitHub repository the release workflow publishes
# to. A fork or a mirror sets ARCHIE_RELEASE_REPO.
ARCHIE_RELEASE_REPO="${ARCHIE_RELEASE_REPO:-archie-platform/archie-core}"
ARCHIE_CHANNEL="${ARCHIE_CHANNEL:-latest}"

XDG_CONFIG_HOME="${XDG_CONFIG_HOME:-${HOME}/.config}"
XDG_DATA_HOME="${XDG_DATA_HOME:-${HOME}/.local/share}"
XDG_BIN_HOME="${XDG_BIN_HOME:-${HOME}/.local/bin}"

ARCHIE_BIN_DIR="${XDG_BIN_HOME}"
INSTANCE=archie
LISTEN_PORT=8484
INSTALL_SYSTEMD=true
ENABLE_LINGER=true
AUTO_START=true
FROM_SOURCE=false
VERSION=""

usage() {
  cat <<EOF
Usage: install.sh [options]
   or: curl -fsSL https://offloaded.dev/install.sh | bash -s -- [options]

Environment:
  ARCHIE_RELEASE_REPO  GitHub repository releases come from (default ${ARCHIE_RELEASE_REPO})
  ARCHIE_CHANNEL       latest (default) or a tag such as v1.2.3

Options:
  --version VERSION  Install an exact version rather than the latest
  --from-source      Build from a checkout (this one, or a fresh clone) instead
  --instance NAME    Install a second instance as NAME; its dirs are <xdg>/NAME
                     and its unit is archie-NAME
  --port PORT        Listen on 127.0.0.1:PORT (default ${LISTEN_PORT})
  --no-systemd       Skip the systemd user unit
  --no-start         Install and enable, but do not start
  --no-linger        Do not enable systemd user linger
  --help             Print this message
EOF
}

die() { echo "Error: $*" >&2; exit 1; }

while [ $# -gt 0 ]; do
  case "$1" in
    --version) VERSION="${2:?--version needs a value}"; shift 2 ;;
    --from-source) FROM_SOURCE=true; shift ;;
    --instance) INSTANCE="${2:?--instance needs a value}"; shift 2 ;;
    --port) LISTEN_PORT="${2:?--port needs a value}"; shift 2 ;;
    --no-systemd) INSTALL_SYSTEMD=false; AUTO_START=false; shift ;;
    --no-start) AUTO_START=false; shift ;;
    --no-linger) ENABLE_LINGER=false; shift ;;
    --help | -h) usage; exit 0 ;;
    *) die "unknown option $1 (--help for usage)" ;;
  esac
done

[ "${INSTANCE}" != "" ] || die "an instance needs a name"
ARCHIE_CONFIG_DIR="${XDG_CONFIG_HOME}/${INSTANCE}"
ARCHIE_DATA_DIR="${XDG_DATA_HOME}/${INSTANCE}"
ARCHIE_CONFIG="${ARCHIE_CONFIG_DIR}/config.toml"
ADMIN_TOKEN_FILE="${ARCHIE_CONFIG_DIR}/admin-token"
# unit maps the binary to this instance's unit: unchanged for the default
# instance, suffixed with the name after archie- otherwise.
unit() {
  if [ "${INSTANCE}" = archie ]; then echo "archie"; else echo "archie-${INSTANCE#archie-}"; fi
}
U_ARCHIE="$(unit)"

need() {
  for cmd in "$@"; do
    command -v "$cmd" &>/dev/null || { echo "Error: '$cmd' is required but not installed." >&2; exit 1; }
  done
}

# fetch_release downloads the release binary and its published checksum into
# TMP, and fails when the two disagree.
fetch_release() {
  local tag="${ARCHIE_CHANNEL}"
  [ -n "${VERSION}" ] && tag="v${VERSION#v}"
  if [ "${tag}" = latest ]; then
    tag="$(curl -fsSL "https://api.github.com/repos/${ARCHIE_RELEASE_REPO}/releases/latest" | jq -er .tag_name)" ||
      die "cannot read the latest release of ${ARCHIE_RELEASE_REPO}"
  fi
  local asset="archie-${tag}-linux-amd64"
  local base="https://github.com/${ARCHIE_RELEASE_REPO}/releases/download/${tag}"
  echo "==> Downloading Archie ${tag}..."
  curl -fsSL -o "${TMP}/${asset}" "${base}/${asset}" || die "no ${asset} on release ${tag}"
  curl -fsSL -o "${TMP}/${asset}.sha256" "${base}/${asset}.sha256" || die "release ${tag} publishes no checksum"
  ( cd "${TMP}" && sha256sum -c --quiet "${asset}.sha256" ) || die "${asset} does not match its checksum"
  install -m755 "${TMP}/${asset}" "${ARCHIE_BIN_DIR}/archie"
}

# 1. Prerequisites
echo "==> Checking prerequisites..."
if [ "$(uname -s)" != "Linux" ]; then
  die "the installer supports Linux only. Detected: $(uname -s)"
fi
if [ "${FROM_SOURCE}" = true ]; then
  need git go
else
  [ "$(uname -m)" = x86_64 ] || die "releases are built for x86_64 only; use --from-source"
fi
need jq sha256sum
if command -v docker &>/dev/null; then
  echo "  [OK] $(docker --version)"
else
  echo "  [WARN] Docker not found. The bundled PostgreSQL and sandboxed agents need it."
fi

mkdir -p "${ARCHIE_CONFIG_DIR}" "${ARCHIE_DATA_DIR}" "${ARCHIE_BIN_DIR}"
umask 077

TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT

# 2. The binary
if [ "${FROM_SOURCE}" = true ]; then
  SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" && pwd)"
  if [ -f "${SCRIPT_DIR}/go.mod" ] && grep -q "${MODULE}" "${SCRIPT_DIR}/go.mod"; then
    SRC_DIR="${SCRIPT_DIR}"
  else
    SRC_DIR="${TMP}/src"
    git clone --quiet --depth=1 "${SOURCE_GIT}" "${SRC_DIR}"
  fi
  echo "==> Building from ${SRC_DIR}..."
  # Selects (and under the default GOTOOLCHAIN=auto, downloads) the toolchain
  # go.mod requires, so a missing one fails here rather than mid-build.
  required="$(sed -n 's/^go //p' "${SRC_DIR}/go.mod")"
  if ! out="$(cd "${SRC_DIR}" && go list -m 2>&1)"; then
    die "Archie needs Go ${required}, which is not available: ${out}
Install Go ${required} from https://go.dev/dl, or allow the download with GOTOOLCHAIN=auto and network access to proxy.golang.org."
  fi
  ( cd "${SRC_DIR}" && go build -trimpath \
      -ldflags "-X ${MODULE}/internal/platform/buildinfo.Version=dev" \
      -o "${ARCHIE_BIN_DIR}/archie" ./cmd/archie )
else
  fetch_release
fi
echo "  Installed ${ARCHIE_BIN_DIR}/archie"

# 3. PostgreSQL. The bundled database has no network at all: archie reaches it
# through its Unix socket, mounted at PG_SOCKET_DIR, so it publishes no port and
# cannot collide with another PostgreSQL. The cluster superuser owns the schema
# and runs migrations; archie_app is the runtime role and holds no DDL rights.
PG_SOCKET_DIR="${ARCHIE_DATA_DIR}/postgres"
PG_COMPOSE="${ARCHIE_DATA_DIR}/postgres.yml"
# The cluster superuser's password and the runtime role's live here and are
# passed to Compose with --env-file, so neither appears in the Compose file.
PG_ENV_FILE="${ARCHIE_CONFIG_DIR}/postgres.env"
BUNDLED_DATABASE=false

start_postgres() {
  if ! command -v docker &>/dev/null; then
    echo "  [WARN] Docker not found: the bundled PostgreSQL needs it. Install Docker, or set [database] url and owner_url to a PostgreSQL 18 server of your own." >&2
    AUTO_START=false
    return
  fi
  echo "==> Starting the bundled PostgreSQL 18..."
  mkdir -p "${PG_SOCKET_DIR}"
  if [ ! -f "${PG_ENV_FILE}" ]; then
    {
      printf "POSTGRES_PASSWORD='%s'\n" "$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')"
      printf "ARCHIE_APP_PASSWORD='%s'\n" "$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')"
    } >"${PG_ENV_FILE}"
    chmod 600 "${PG_ENV_FILE}"
  fi
  cat >"${PG_COMPOSE}" <<EOF
services:
  postgres:
    image: postgres:18
    network_mode: none
    environment:
      POSTGRES_USER: archie_owner
      POSTGRES_PASSWORD: \${POSTGRES_PASSWORD:?}
      POSTGRES_DB: archie
      ARCHIE_APP_PASSWORD: \${ARCHIE_APP_PASSWORD:?}
      POSTGRES_INITDB_ARGS: --auth-local=scram-sha-256
      PGDATA: /var/lib/postgresql/data/pgdata
    volumes:
      - pg_data:/var/lib/postgresql/data
      # :z relabels the directory for SELinux hosts.
      - ${PG_SOCKET_DIR}:/var/run/postgresql:z
      - ${ARCHIE_DATA_DIR}/initdb:/docker-entrypoint-initdb.d:ro
    restart: unless-stopped
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U archie_owner -d archie"]
      interval: 5s
      timeout: 5s
      retries: 10
volumes:
  pg_data:
EOF
  # Runs once, on an empty data directory. The owner runs migrations; archie_app
  # is the runtime role.
  mkdir -p "${ARCHIE_DATA_DIR}/initdb"
  cat >"${ARCHIE_DATA_DIR}/initdb/01-roles.sh" <<'ROLES'
#!/bin/sh
set -eu
psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$POSTGRES_DB" \
  -v app_password="$ARCHIE_APP_PASSWORD" <<'SQL'
CREATE ROLE archie_app LOGIN PASSWORD :'app_password';
GRANT CONNECT ON DATABASE archie TO archie_app;
SQL
ROLES
  chmod 755 "${ARCHIE_DATA_DIR}/initdb/01-roles.sh"
  if ! docker compose -p "${INSTANCE}" --env-file "${PG_ENV_FILE}" -f "${PG_COMPOSE}" up -d --wait; then
    echo "  [WARN] The bundled PostgreSQL did not start, so archie is installed but not started." >&2
    echo "         Check: docker compose -p ${INSTANCE} --env-file ${PG_ENV_FILE} -f ${PG_COMPOSE} logs" >&2
    AUTO_START=false
    return
  fi
  BUNDLED_DATABASE=true
}

# 4. Configuration. Only what archie needs before it can reach its database is
# written here; every other setting is the control plane's, edited on the
# dashboard. The admin token is shown once and stored only as its hash.
write_config() {
  echo "==> Writing ${ARCHIE_CONFIG}"
  local owner_pw app_pw identity hash
  if [ -f "${ADMIN_TOKEN_FILE}" ]; then
    hash="$(sha256sum "${ADMIN_TOKEN_FILE}" | cut -d' ' -f1)"
  else
    od -An -N32 -tx1 /dev/urandom | tr -d ' \n' >"${ADMIN_TOKEN_FILE}"
    hash="$(sha256sum "${ADMIN_TOKEN_FILE}" | cut -d' ' -f1)"
  fi
  # The age identity seals the credentials Archie keeps. It is made here and
  # never leaves the host; back it up, or those credentials die with it.
  identity="$("${ARCHIE_BIN_DIR}/archie" -new-age-identity)"
  {
    printf 'listen = "127.0.0.1:%s"\n' "${LISTEN_PORT}"
    printf 'state_dir = "%s"\n' "${ARCHIE_DATA_DIR}"
    printf 'admin_token_sha256 = "%s"\n' "${hash}"
    printf 'age_identity = "%s"\n' "${identity}"
    printf '\n[database]\n'
    if [ "${BUNDLED_DATABASE}" = true ]; then
      owner_pw="$(sed -n "s/^POSTGRES_PASSWORD='\([^']*\)'$/\1/p" "${PG_ENV_FILE}")"
      app_pw="$(sed -n "s/^ARCHIE_APP_PASSWORD='\([^']*\)'$/\1/p" "${PG_ENV_FILE}")"
      printf 'url = "postgres://archie_app:%s@/archie?host=%s"\n' "${app_pw}" "${PG_SOCKET_DIR}"
      printf 'owner_url = "postgres://archie_owner:%s@/archie?host=%s"\n' "${owner_pw}" "${PG_SOCKET_DIR}"
    else
      printf '# Set these to a PostgreSQL 18 server archie may use.\n'
      printf '# url = "postgres://archie_app:PASSWORD@127.0.0.1:5432/archie?sslmode=disable"\n'
      printf '# owner_url = "postgres://archie_owner:PASSWORD@127.0.0.1:5432/archie?sslmode=disable"\n'
    fi
  } >"${ARCHIE_CONFIG}"
  chmod 600 "${ARCHIE_CONFIG}"
  unset identity owner_pw app_pw
}

if [ -f "${ARCHIE_CONFIG}" ]; then
  echo "  [SKIP] ${ARCHIE_CONFIG} already exists. Edit it to change the answers."
else
  start_postgres
  write_config
fi

# Extensions run in an unprivileged user namespace. Ubuntu 23.10+ forbids those
# unless an AppArmor profile allows them, and only root can add one, so print
# the profile that allows it for this binary alone.
if [ "$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null)" = 1 ]; then
  echo "  [WARN] This host restricts user namespaces, so extensions will not start until you run:" >&2
  cat >&2 <<EOF
    sudo tee /etc/apparmor.d/archie >/dev/null <<'PROFILE'
    abi <abi/4.0>,
    include <tunables/global>
    profile archie ${ARCHIE_BIN_DIR}/archie flags=(unconfined) {
      userns,
    }
    PROFILE
    sudo apparmor_parser -r /etc/apparmor.d/archie
EOF
fi

# 5. Systemd user unit and linger. Type=simple: archie does not send sd_notify,
# so a notify unit would wait for a readiness message that never comes.
SERVICE_INSTALLED=false
if [ "${INSTALL_SYSTEMD}" = true ] && command -v systemctl &>/dev/null && [ -d "${XDG_CONFIG_HOME}" ]; then
  SYSTEMD_USER_DIR="${XDG_CONFIG_HOME}/systemd/user"
  echo "==> Installing ${U_ARCHIE}.service..."
  mkdir -p "${SYSTEMD_USER_DIR}"
  cat >"${SYSTEMD_USER_DIR}/${U_ARCHIE}.service" <<EOF
[Unit]
Description=Archie
After=network.target
# Give up after 5 failures in 5 minutes rather than restarting forever. A
# genuinely broken install otherwise loops every RestartSec indefinitely,
# burying the real error in the journal instead of surfacing a failed unit.
StartLimitIntervalSec=300
StartLimitBurst=5

[Service]
Type=simple
ExecStart=${ARCHIE_BIN_DIR}/archie -config ${ARCHIE_CONFIG}
Environment=ARCHIE_INSTANCE=${INSTANCE}
Restart=on-failure
RestartSec=5s

[Install]
WantedBy=default.target
EOF
  systemctl --user daemon-reload || true
  SERVICE_INSTALLED=true
  echo "  Installed ${SYSTEMD_USER_DIR}/${U_ARCHIE}.service"

  if [ "${ENABLE_LINGER}" = true ] && [ "${INSTANCE}" = archie ] && command -v loginctl &>/dev/null; then
    # Linger keeps systemd --user running without an active login, so the unit
    # survives a logout and starts at boot.
    if [ "$(loginctl show-user "${USER}" -p Linger --value 2>/dev/null || echo no)" != "yes" ]; then
      echo "==> Enabling systemd user linger for ${USER} (may prompt for your password)..."
      sudo -v 2>/dev/null || true
      loginctl enable-linger "${USER}" || echo "  [WARN] Could not enable linger; archie stops when you log out." >&2
    fi
  fi

  if [ "${AUTO_START}" = true ]; then
    echo "==> Starting ${U_ARCHIE}..."
    systemctl --user enable "${U_ARCHIE}.service" || true
    if systemctl --user restart "${U_ARCHIE}.service"; then
      sleep 2
      if systemctl --user is-active --quiet "${U_ARCHIE}.service"; then
        echo "  [OK] ${U_ARCHIE} is running"
      else
        echo "  [WARN] ${U_ARCHIE} did not stay running: journalctl --user -u ${U_ARCHIE} -n 50" >&2
      fi
    else
      echo "  [WARN] ${U_ARCHIE} failed to start: journalctl --user -u ${U_ARCHIE} -n 50" >&2
    fi
  else
    systemctl --user enable "${U_ARCHIE}.service" || true
    echo "  Installed but not started. Start it with: systemctl --user start ${U_ARCHIE}"
  fi
fi

# 6. What the operator needs next
echo
echo "Archie is installed."
echo "  Config       : ${ARCHIE_CONFIG}"
echo "  Admin token  : ${ADMIN_TOKEN_FILE}   (shown once here, stored only as its hash)"
echo "  Data         : ${ARCHIE_DATA_DIR}"
echo "  Dashboard    : http://127.0.0.1:${LISTEN_PORT}"
if [ "${SERVICE_INSTALLED}" = false ]; then
  echo "  Start it     : ${ARCHIE_BIN_DIR}/archie -config ${ARCHIE_CONFIG}"
fi
echo
echo "Open the dashboard to create the owner account. It binds loopback only: tunnel"
echo "with 'ssh -L ${LISTEN_PORT}:127.0.0.1:${LISTEN_PORT} <server>' or see"
echo "deployments/README.md to expose it behind a token."
echo
echo "Back up ${ARCHIE_CONFIG} age_identity and ${ADMIN_TOKEN_FILE}: losing the"
echo "identity loses every sealed credential."
