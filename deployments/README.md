# Deploying Archie

There is one binary, `archie`. Each directory here deploys it a different way.

- **[`archie/`](./archie/)**: a Compose stack for one host. `archie`, its
  bundled PostgreSQL, the dashboard image and an nginx edge that routes between
  them. `deploy.sh` builds and copies it to a host over ssh.
- **[`helm/archie/`](./helm/archie/)**: the Kubernetes chart. One StatefulSet
  plus migrate and bootstrap jobs, with probes wired to `/startupz`, `/healthz`
  and `/readyz`.

## Configuration

The binary reads one file, `${XDG_CONFIG_HOME:-~/.config}/archie/config.toml`,
and it holds only what it needs before it can reach its database: the listen
address, the database URLs, the admin token's hash, the age identity and the
state directory. Every other setting lives in the control plane and is edited
on the dashboard. `internal/app/archie/config.go` is the authoritative list of
keys; [`archie/deploy.sh`](./archie/deploy.sh) shows a config it writes for a
real host.

The install script writes that file for a first install:

```bash
curl -fsSL https://offloaded.dev/install.sh | bash
```

It checks the release against its published SHA-256, installs `archie` into
`~/.local/bin`, generates the admin token and the age identity, starts the
bundled PostgreSQL, and installs one systemd user unit. Re-run it with
`--help` for the options, or read [`../RELEASING.md`](../RELEASING.md) for how a
release is built and verified.

## Exposing it

`archie` binds loopback by default. Two supported ways to reach it:

- **SSH tunnel**: `ssh -L 8484:127.0.0.1:8484 server`, then open
  <http://127.0.0.1:8484>.
- **A reverse proxy**: [`archie/edge.conf`](./archie/edge.conf) is the nginx
  route table the Compose edge uses, sending `/api`, `/oauth2` and `/hooks` to
  the backend and everything else to the dashboard.

The dashboard is its own image from the archie-frontend repository. A backend
release and a dashboard release are pinned as a pair: check the Compose file or
the chart values for the combination that ships together.
