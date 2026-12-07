---
type: operations
title: Deployment, releases and telemetry
description: The ways Archie reaches a host or a cluster, what a release publishes, and the health, metrics, trace and log surfaces an operator reads, including where the tooling still points at the deleted multi-service layout.
tags: [deployment, releases, docker, helm, compose, telemetry, metrics, health]
verified:
  - by: openwiki/0.9.0
    at: 2026-12-07T13:20:52.763Z
sources:
  - id: openwiki-source-4d1d392666be6dfdd7a91a2e
    resource: repo://.github/workflows/release.yml
  - id: openwiki-source-d7819baa37873862717f1fed
    resource: repo://deployments/archie/compose.yml
  - id: openwiki-source-21589ea8bad9fb6f34851037
    resource: repo://deployments/archie/deploy.sh
  - id: openwiki-source-d5c781058b85d6b9c8325781
    resource: repo://deployments/archie/initdb/01-roles.sh
  - id: openwiki-source-bd5c724f149c839fff1bfad2
    resource: repo://deployments/helm/archie/templates/job-bootstrap.yaml
  - id: openwiki-source-b8c553de39e2123a63413a47
    resource: repo://deployments/helm/archie/templates/job-migrate.yaml
  - id: openwiki-source-8b065e6643ec65ab5e69713b
    resource: repo://deployments/helm/archie/templates/statefulset.yaml
  - id: openwiki-source-f597837c057de36daa976370
    resource: repo://deployments/helm/archie/values.yaml
  - id: openwiki-source-87fffcf3e42a5290a0bf8462
    resource: repo://deployments/README.md
  - id: openwiki-source-b79fbbd921df689b4bbdc82f
    resource: repo://docker-compose.yml
  - id: openwiki-source-03ffc32a0ca502ab67c54b25
    resource: repo://install.sh
  - id: openwiki-source-7f0b7dbb8f4fcacfc20e4c57
    resource: repo://internal/app/archie/run.go
  - id: openwiki-source-317684f210311a978190ea67
    resource: repo://internal/platform/health/health.go
  - id: openwiki-source-fbdbfb483f1b856621b2e8cf
    resource: repo://internal/platform/telemetry/queue.go
  - id: openwiki-source-a29208f60ea815910c040351
    resource: repo://internal/platform/telemetry/registry.go
  - id: openwiki-source-e109f0b5040c8343521ab116
    resource: repo://internal/platform/telemetry/telemetry.go
  - id: openwiki-source-0855ef72525d11d38976a927
    resource: repo://release.json
  - id: openwiki-source-a040dd20ede532da30b5abc0
    resource: repo://RELEASING.md
  - id: openwiki-source-84bf33f849f2a7d08e3c094c
    resource: repo://Taskfile.yml
generated: { by: "pi", at: "2026-12-07T13:20:52.763Z" }
---

# Deployment, releases and telemetry

## The shapes that work today

| Path | What it is |
| --- | --- |
| `Dockerfile`, `Dockerfile.archie` | Build `./cmd/archie` into one image |
| `deployments/archie/compose.yml` | archie + postgres + the separately released frontend + an nginx edge, on one internal network |
| `docker-compose.yml` | the development PostgreSQL only, for `task dev` |
| `deployments/archie/deploy.sh` | Deploy that Compose stack to a host over ssh |
| `deployments/archie/compose.enterprise.yml` | The enterprise variant |
| `deployments/helm/archie/` | One StatefulSet plus migrate and bootstrap jobs |
| `.github/workflows/release.yml` | Tag-driven release: gate, image, release page |
| `install.sh` | Download the release, check its SHA-256, and install it for one user |

`deploy.sh` is worth reading because it shows the intended shape of a
first deployment: it builds the frontend image locally, builds `archie` with the
version stamped from `git describe`, copies the Compose file, the edge config,
the initdb role script and the binary to `/root/archie`, and then on the host:

- moves the new binary into place and makes it executable,
- generates `.env` on first run with the owner and app database passwords
  (`umask 077`, generated with `openssl rand`),
- writes `config.toml` with a runtime URL and an owner URL for the same database,
- generates the admin token, keeps it in a file the operator reads once, and puts
  only its SHA-256 in the config as `admin_token_sha256`.

Secrets therefore never leave the host, and the config file never holds the admin
token itself.

The Compose file pins the frontend by its own image tag, drops all capabilities,
sets `no-new-privileges`, runs read-only with a tmpfs `/tmp`, and puts the
database on an `internal` network with only the edge exposed. The `archie` service
mounts the binary, config, state directory and catalogue read-only where it can,
and gets the age identity through `AGE_IDENTITY` pointing at a file in the state
mount rather than in the Compose file.

## The Helm chart

The chart targets a restricted pod security profile by default:

- `runAsNonRoot: true` with `fsGroupChangePolicy: OnRootMismatch`, and no fixed
  `runAsUser`/`runAsGroup`/`fsGroup`, so OpenShift can allocate namespace IDs
  while vanilla Kubernetes uses the image's non-root UID.
- `readOnlyRootFilesystem: true`, `allowPrivilegeEscalation: false`, all
  capabilities dropped, `seccompProfile: RuntimeDefault`.
- `terminationGracePeriodSeconds: 45`, deliberately longer than the binary's
  30-second `shutdownGrace`, so active requests and run checkpoints drain on
  SIGTERM.
- Probes map onto the binary's own endpoints: `startupProbe` on `/startupz`,
  `livenessProbe` on `/healthz`, `readinessProbe` on `/readyz`. That mapping is
  why the gate reports "not ready" with a stage name rather than crashing: a pod
  waiting for owner setup is alive and correctly not ready.
- `job-migrate.yaml` and `job-bootstrap.yaml` run the one-shot subcommands, which
  is how a cluster deployment separates DDL from serving.

Config is generated by `configmap.yaml` from the `config:` block in
`values.yaml`, including `stateDir`, `shutdownGrace`, the catalogue source and
whether auto-updates are disabled, the sandbox settings and the age backup
recipients.

## Releases

`task release RELEASE=minor` refuses a dirty tree, a branch other than `main`
and an existing tag, then tags `vx.y.z`. Only the new tag is pushed, because the
local clone holds tags from earlier history that this repository never carries.

The tag push runs `release.yml`:

1. **Gate.** `task check TEST_FLAGS=-count=1` and `govulncheck`.
2. **Image.** `ghcr.io/archie-platform/archie:v<version>` with an SBOM and
   provenance, signed with cosign keyless signing.
3. **Release page.** The commit subjects since the previous tag, with a static
   `linux/amd64` binary and its SHA-256 attached.

Actions run the workflow from the tagged commit, so a fix to `release.yml` only
reaches a release if it is an ancestor of the tag. `RELEASING.md` says to cut a
new release rather than committing a fix on top of a tagged one.

Verifying an image is a documented cosign invocation against the repository's
workflow identity and the GitHub OIDC issuer, which is the point of keyless
signing: no long-lived key to distribute.

## The install path

`install.sh` is the one-command install, and it now matches what a release
actually publishes:

```
resolve the tag            ARCHIE_CHANNEL=latest, or --version
download                   archie-v<tag>-linux-amd64 and its .sha256
verify                     sha256sum -c, refusing on a mismatch
install                    ~/.local/bin/archie
config                     ~/.config/archie/config.toml, 0600
bundled database           docker compose, socket only, initdb creates archie_app
unit                       one archie.service, Type=simple
```

Four details in that sequence are deliberate:

- **The release comes from the GitHub release, not an OCI registry.** The
  workflow publishes a bare `linux/amd64` binary with its SHA-256, and no signed
  zip exists, so the OCI statement path the installer used to take could never
  have worked.
- **`Type=simple`, not `notify`.** The binary sends no `sd_notify`, so a notify
  unit would wait for a readiness message that never arrives.
- **The bundled PostgreSQL publishes no port.** `archie` reaches it through a
  Unix socket in the data directory, so it cannot collide with another server.
  An initdb script creates `archie_app` as the runtime role; the cluster
  superuser owns the schema and runs migrations.
- **The admin token is written to its own file and only its hash reaches the
  config**, so the token is shown once and the config is not a credential.

`task dist VERSION=1.2.3` builds the same single binary into `dist/`, reading the
name from `release.json`, which now names one unit. The release workflow builds
it directly rather than through `dist`, with the tag as the version.

Everything an operator deploys is single-binary: `Dockerfile.archie`,
`deployments/archie/`, the Helm chart and the release workflow all build
`./cmd/archie`.

### What was removed here

The six-service templates (`standalone.toml`, `single-forge-github.toml`,
`docker-nats-stack.toml`), the NATS callout config, `INSTRUCTIONS.md` and the
`archied` runbook went with the six services they configured. The `dev:legacy`
family and `image:agent` targets went with the commands and the Dockerfile they
called. `deployments/README.md` now describes `archie/` and `helm/`.

## What an operator reads

### Health

| Route | Meaning |
| --- | --- |
| `GET /healthz` | Liveness only. Always `ok` |
| `GET /startupz` | Startup checks, such as reaching the database |
| `GET /readyz` | Operational readiness: the database, connectors and the setup gate |

`/readyz` returns a JSON array of named checks, each with an error string when it
fails, and a failing check does not stop the others from running. The setup gate
is one of those checks, so a pod waiting for its owner names that and reports not
ready rather than appearing to have crashed.

A draining process fails its own `shutdown` readiness check, so it leaves a load
balancer before it stops accepting work.

### Metrics

`/metrics` is served on a separate `metrics_listen` address, exposing only that
one route, so an internal scrape port can be open without opening the API. It is
`prometheus/client_golang`'s exposition; this repository owns the families and
the counts behind them, not the text format.

What is exported:

- **HTTP**: a request counter by route and status, in-flight requests, and a
  duration sum and count. The middleware writes atomics so recording a request
  takes no lock; each family reads one at scrape time.
- **Queues**: claim attempts and claims per queue, plus the wait each item's
  claim observed. The queue families are `runs`, `events`, `schedules`,
  `deliveries`, `chat` and `turns`, and each module registers its own depth
  reader, so a queue whose depth read fails is reported as unavailable for that
  scrape rather than as zero.
- **Runs**: how many runs are executing, and the worker count.
- **Process**: the Go runtime and process collectors, uptime, and the database
  pool's own stats.

A queue depth reading is cached for 10 seconds and bounded at 5 seconds per pass,
so a database that stops answering does not turn a scrape into a hang.

### Traces and logs

Tracing is off unless `OTEL_EXPORTER_OTLP_ENDPOINT` is set. When it is, the
binary installs an OTLP/gRPC exporter with a batch span processor, a resource
carrying the service name, version and an instance ID built from host and PID,
and the W3C TraceContext and Baggage propagators. The shutdown function flushes
pending spans, and gives itself a 5-second timeout if the caller's context has
none.

Logs are JSON to stdout through a handler that adds `trace_id` and `span_id` when
the record is emitted with an active span. A `stampedKey` guard stops nested
trace handlers from emitting the same attributes twice. Every log line carries
`service` and `version`, and every module's logger is a child with a `module`
attribute, so a line can be traced back to the code that wrote it.

Logs go through the injected `*slog.Logger` with the `...Context` methods for
exactly this reason: a line written through the global `slog` would carry no
trace.

## What runs when the process starts

`archie` with no subcommand serves. `archie migrate`, `archie bootstrap` and
`archie rekey` are the one-shot commands a deployment calls separately, which is
what lets a cluster run migrations with DDL credentials in a job and serve with a
DML-only role, as
[Binary startup, config and the owner-setup gate](../architecture/binary-startup.md)
describes.

## Where to look

- [The quality gate and the test strategy](../quality/gate-and-tests.md) for the
  gate the release workflow runs before it publishes.
- [PostgreSQL, migrations and sealed secrets](../data/postgres.md) for what the
  migrate job is doing.
- [What is left of the six services](../architecture/legacy-services.md) for
  what still remains, and which open row holds each part.
