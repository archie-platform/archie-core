#!/usr/bin/env bash
# Deploys the single binary's stack to a host over ssh: deploy.sh root@staging-host.
# The first run creates the secrets on the host; they never leave it. The
# dashboard image is built from an archie-frontend checkout beside this one, or
# from ARCHIE_FRONTEND.
#
# Both halves are built from a tree export of HEAD, never from the working tree:
# a checkout can be on another branch, half-rebased, or being written to by
# another agent while the build runs, and a deploy that reads the tree ships
# whatever is checked out at that moment while the version label names the
# commit. The export also makes the version honest, since it can no longer be
# dirty.
set -euo pipefail

target=${1:?usage: deploy.sh user@host [bind-address:port]}
bind=${2:-}
here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
frontend=${ARCHIE_FRONTEND:-$(cd "$repo/.." && pwd)/archie-frontend}
dir=/root/archie

build=$(mktemp -d)
trap 'rm -rf "$build"' EXIT
mkdir -p "$build/core" "$build/frontend"
git -C "$repo" archive HEAD | tar -x -C "$build/core"
git -C "$frontend" archive HEAD | tar -x -C "$build/frontend"

version=$(git -C "$repo" describe --tags --always)
frontend_version=$(git -C "$frontend" describe --tags --always)
frontend_image="archie-frontend:$frontend_version"
docker build -q --build-arg VERSION="$frontend_version" \
  --build-arg REVISION="$(git -C "$frontend" rev-parse HEAD)" \
  -t "$frontend_image" "$build/frontend" >/dev/null
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -C "$build/core" -trimpath \
  -ldflags "-X github.com/archie-platform/archie-core/internal/platform/buildinfo.Version=$version" \
  -o "$here/.build/archie" ./cmd/archie

ssh "$target" "mkdir -p $dir/bin $dir/initdb $dir/catalogue $dir/state && chown 65532:65532 $dir/state"
scp -q "$here/compose.yml" "$target:$dir/compose.yml"
scp -q "$here/edge.conf" "$target:$dir/edge.conf"
docker save "$frontend_image" | ssh "$target" docker load -q >/dev/null
scp -q "$here/initdb/01-roles.sh" "$target:$dir/initdb/01-roles.sh"
scp -q "$here/.build/archie" "$target:$dir/bin/archie.new"

ssh "$target" BIND="$bind" DIR="$dir" VERSION="$version" FRONTEND_IMAGE="$frontend_image" bash -s <<'REMOTE'
set -euo pipefail
cd "$DIR"
chmod 755 initdb/01-roles.sh
mv bin/archie.new bin/archie && chmod 755 bin/archie
if [ ! -f .env ]; then
  [ -n "$BIND" ] || { echo "first deploy needs a bind address, e.g. 10.0.0.1:8099" >&2; exit 1; }
  umask 077
  printf 'ARCHIE_OWNER_PASSWORD=%s\nARCHIE_APP_PASSWORD=%s\nARCHIE_BIND=%s\n' \
    "$(openssl rand -hex 24)" "$(openssl rand -hex 24)" "$BIND" > .env
fi
if [ ! -f config.toml ]; then
  set -a; . ./.env; set +a
  umask 077
  cat > config.toml <<CONFIG
listen = "0.0.0.0:8080"
[database]
url = "postgres://archie_app:${ARCHIE_APP_PASSWORD}@archie-db:5432/archie?sslmode=disable"
owner_url = "postgres://archie_owner:${ARCHIE_OWNER_PASSWORD}@archie-db:5432/archie?sslmode=disable"
CONFIG
  chown 65532:65532 config.toml
fi
# The admin token guards /api/. Only its hash goes in the config, as a
# top-level key, so it must come before the [database] table.
if ! grep -q '^admin_token_sha256' config.toml; then
  umask 077
  openssl rand -hex 32 | tr -d '\n' > admin-token
  hash=$(sha256sum admin-token | cut -d' ' -f1)
  sed -i "1i admin_token_sha256 = \"$hash\"" config.toml
  chown 65532:65532 config.toml
fi
# Fetched extension binaries and other state outside the database live in
# the mounted state directory, so they survive the container being recreated.
if ! grep -q '^state_dir' config.toml; then
  sed -i '1i state_dir = "/archie/state"' config.toml
fi
# The age identity seals the credentials Archie keeps. It is made here and
# never leaves the host; back it up, or credentials die with it.
if ! grep -q '^age_identity' config.toml; then
  umask 077
  identity=$(bin/archie -new-age-identity)
  sed -i "1i age_identity = \"$identity\"" config.toml
  unset identity
  chown 65532:65532 config.toml
fi
# The age secret engine resolves secret:// references from this key and the
# file sealed to it. Skipped, not fatal, where age isn't installed: the engine
# simply has nothing to read.
if [ ! -f state/age/identity.txt ] && command -v age-keygen >/dev/null; then
  umask 077
  mkdir -p state/age
  age-keygen -o state/age/identity.txt 2>/dev/null
  chown -R 65532:65532 state/age
  echo "age secret engine recipient: $(age-keygen -y state/age/identity.txt)"
fi
# The extension catalogue lives on the public registry, which a stage behind a
# host firewall may not reach from inside a container. Mirror it on the host
# and point the instance at the local copy; a host that cannot reach the
# upstream leaves the built-in source alone.
if [ ! -f mirror.key ]; then
  umask 077
  keygen=$(bin/archie catalogue keygen)
  printf '%s' "$(printf '%s\n' "$keygen" | sed -n 's/^private_key: //p')" > mirror.key
  printf '%s' "$(printf '%s\n' "$keygen" | sed -n 's/^public_key: //p')" > mirror.pub
  chmod 600 mirror.key
fi
if bin/archie catalogue mirror -sign-key-file mirror.key -to catalogue >/dev/null 2>&1; then
  chown -R 65532:65532 catalogue
  if ! grep -q '^\[catalogue\]' config.toml; then
    printf '\n[catalogue]\nlocation = "/archie/catalogue/catalogue.json"\npublic_key = "%s"\n' \
      "$(cat mirror.pub)" >> config.toml
    chown 65532:65532 config.toml
  fi
else
  echo "catalogue mirror skipped: the host cannot reach the upstream catalogue" >&2
fi
sed -i '/^ARCHIE_FRONTEND_IMAGE=/d' .env
echo "ARCHIE_FRONTEND_IMAGE=$FRONTEND_IMAGE" >> .env
docker compose --progress quiet up -d --remove-orphans
docker compose --progress quiet up -d --force-recreate --no-deps archie
# edge.conf is a bind mount, so a changed route table needs a restart.
docker compose --progress quiet restart edge
# The process that serves must be the build this deploy made. A binary replaced
# under a running container, or a build taken from another tree, both read as a
# version the deploy did not intend, and neither shows up until something else
# fails.
for _ in $(seq 1 20); do
  served=$(docker compose logs --no-color --since 5m archie 2>/dev/null |
    grep -o '"msg":"serving".*"version":"[^"]*"' | tail -1 | sed 's/.*"version":"\([^"]*\)".*/\1/')
  [ "$served" = "$VERSION" ] && break
  sleep 1
done
if [ "${served:-}" != "$VERSION" ]; then
  echo "serving ${served:-nothing}, expected $VERSION" >&2
  exit 1
fi
REMOTE
echo "deployed $version and dashboard $frontend_version to $target"
