# flybase

Multi-tenant [PocketBase](https://pocketbase.io) on [Fly.io](https://fly.io): a
combined ingress + control-plane Go service that provisions each tenant as its
own internal-only Fly App (one Machine + one volume) and routes browser traffic
to it. Idle tenants scale to zero and wake on the first request.

This is a proof of concept.

## Install the CLI

The control plane serves a landing page at its root with a quick start, and
hosts the install scripts. Prebuilt binaries for macOS/Linux/Windows
(amd64 + arm64) are published on
[GitHub Releases](https://github.com/JayJamieson/flybase/releases) by the
`release` workflow on each `v*` tag.

```sh
# macOS / Linux
curl -fsSL https://pbplatform.fly.dev/install.sh | sh
# Windows (PowerShell)
irm https://pbplatform.fly.dev/install.ps1 | iex
```

(Swap `pbplatform.fly.dev` for your control-plane host. Or build locally with
`go build -o flybase ./cmd/flybase`.)

## How it works

```
pbctl (admin)  ──JSON──▶  ingress + control plane (public .fly.dev)
flybase (user) ──JSON──▶   ├── admin API   /api/*      (platform token)
                           ├── public API  /public/*   (per-user tokens)
                           ├── ingress      /{name}/... ── reverse proxy ─▶ pb-<name>
                           └── flyclient (flaps) ─────── provisions ──────▶ pb-<name>

browser ──▶ ingress ── over <app>.flycast ─▶ PocketBase in pb-<name>
```

- Provisioning. The control plane uses the fly-go flaps client to create a
  tenant app on its own private network, allocate a Flycast IPv6 on the default
  network, create a 1 GB volume, launch a Machine, and poll it healthy.
- Browser traffic. `GET /<name>/...` resolves against the registry; the
  ingress strips `/<name>` and reverse-proxies over `<app>.flycast`, which wakes
  a stopped Machine. PocketBase has no base-path setting, so the ingress does
  the stripping.
- Isolation. Each tenant sits on its own network and cannot reach the
  control plane or other tenants. There is no tenant-to-control-plane call:
  liveness comes from the control plane's health poll, and hook updates are
  pushed to the tenant's supervisor over Flycast.

## Configuration (ingress)

| Env | Default | Purpose |
|-----|---------|---------|
| `FLY_API_TOKEN` | – | flaps/Machines API token (required to provision) |
| `TENANT_IMAGE` | – | container image every tenant runs (required to provision) |
| `FLY_ORG` | `personal` | org that owns tenant apps |
| `PRIMARY_REGION` | `iad` | default region for tenant Machines/volumes |
| `FLY_APP_NAME` | `pbplatform` | this app's name (host fallback for tenant URLs) |
| `REGISTRY_PATH` | `/data/registry.db` | SQLite registry path |
| `PUBLIC_ADDR` | `:8080` | single public ingress + control-plane listener |
| `PLATFORM_ADMIN_TOKEN` | – | gates the admin API; unset ⇒ admin API disabled (fail-closed) |
| `ROUTER_MODE` | `path` | `path` or `subdomain` |
| `BASE_DOMAIN` | – | required when `ROUTER_MODE=subdomain` |
| `DEBUG` | – | `true`/`1` surfaces error detail (e.g. `last_error`) in API responses |

Without `FLY_API_TOKEN`/`TENANT_IMAGE` the ingress still serves routing and
list/get, but create/delete return `503`. Tenants are network-isolated and
never call back, so there is no internal listener.

## Two CLIs

- `pbctl`, operator/admin CLI. Reads `FLYBASE_ADMIN_TOKEN`; manages every
  tenant (`create`/`list`/`get`/`creds`/`start`/`stop`/`restart`/`delete`,
  `delete -force`, hooks, `deploy`).
- `flybase`, end-user CLI. `register`/`login` cache a token under
  `~/.config/flybase/`; then `create`/`ls`/`get`/`rm`/`start`/`stop`/`restart`,
  `hooks push|ls|rm|sync`, and `deploy` (push a static frontend), scoped to the
  caller's own instances. Full end-user docs:
  [docs/user-guide.md](docs/user-guide.md).

## Local development

```sh
go build ./...
go test ./...

# run the control plane locally (set an admin token, or the admin API is disabled)
REGISTRY_PATH=/tmp/reg.db PUBLIC_ADDR=:8080 PLATFORM_ADMIN_TOKEN=dev DEBUG=1 go run ./cmd/ingress

# admin CLI
FLYBASE_URL=http://localhost:8080 FLYBASE_ADMIN_TOKEN=dev go run ./cmd/pbctl list

# user CLI
FLYBASE_URL=http://localhost:8080 go run ./cmd/flybase register you@example.com -password hunter2hunter
```

## Deploying

See [docs/deployment.md](docs/deployment.md) for the full walkthrough (tenant
image holding app, ingress deploy, secrets, first tenant, upgrades).

Each tenant gets a superuser. User-created instances use the user's own email
plus a chosen password; admin-created ones default to `admin@<name>.local` with
a generated password.
