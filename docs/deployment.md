# Deploying flybase

This walks through a full deploy from an empty Fly org: the tenant image, the
control plane, secrets, and the first tenant.

## What you deploy

| App | Purpose | Created |
|-----|---------|---------|
| `pb-tenant-image` | Holding app that only stores the tenant container image in its Fly registry namespace. Never runs. | Once, by hand |
| `pbplatform` | The control plane + ingress. Public, keeps one machine warm. | Once, by hand |
| `pb-<name>` | One per tenant: a Machine + volume running PocketBase. Internal-only, on its own private network. | Automatically, by the control plane |

## Prerequisites

- `flyctl` installed and logged in (`fly auth login`).
- A Fly organization. Note its slug (`fly orgs list`); this doc uses `myorg`.
- The tenant image and the control plane must live in the same org.

## 1. Build and push the tenant image

The image holds the stock PocketBase binary, the supervisor, and the baked
platform hooks/migrations. Create the holding app first (a Fly app must exist
before a build can push to its registry), then build from the repo root so
the Docker build context includes `go.mod` and `./cmd/tenant-supervisor`.

```sh
fly apps create pb-tenant-image --org myorg

fly deploy . \
  --config deploy/tenant/fly.toml \
  --dockerfile deploy/tenant/Dockerfile \
  --build-only --push \
  -a pb-tenant-image
```

The build prints the image reference on success, for example
`registry.fly.io/pb-tenant-image:deployment-01HXYZ...`. Save it; it becomes the
`TENANT_IMAGE` secret in the next step.

## 2. Create and configure the control plane

```sh
# a) create the app (name must match deploy/ingress/fly.toml)
fly apps create pbplatform --org myorg

# b) create the registry volume for the SQLite database (same region as the app)
fly volumes create cp_data --region iad --size 1 -a pbplatform

# c) create an org-scoped API token so the control plane can create tenant
#    apps/machines/volumes, and a random admin token for the admin API
FLY_ORG_TOKEN=$(fly tokens create org myorg)
ADMIN_TOKEN=$(openssl rand -base64 32)

fly secrets set \
  FLY_API_TOKEN="$FLY_ORG_TOKEN" \
  PLATFORM_ADMIN_TOKEN="$ADMIN_TOKEN" \
  TENANT_IMAGE="registry.fly.io/pb-tenant-image:deployment-01HXYZ..." \
  FLY_ORG="myorg" \
  PRIMARY_REGION="iad" \
  -a pbplatform

# d) deploy
fly deploy -c deploy/ingress/fly.toml --dockerfile deploy/ingress/Dockerfile
```

Keep `ADMIN_TOKEN` somewhere safe; it is the only credential for the admin API.
If `PLATFORM_ADMIN_TOKEN` is unset the admin API is disabled (fail-closed), so
provisioning will not work until it is set.

Optional env (set as secrets or in `deploy/ingress/fly.toml`):

- `DEBUG=1` returns error detail (such as `last_error`) in API responses instead
  of only in the Fly logs.
- `ROUTER_MODE=subdomain` and `BASE_DOMAIN=example.com` for the subdomain
  (requires a custom domain and wildcard cert; not needed for the path ).

## 3. Verify

```sh
export FLYBASE_URL=https://pbplatform.fly.dev
export FLYBASE_ADMIN_TOKEN="$ADMIN_TOKEN"

curl -s $FLYBASE_URL/healthz            # -> ok
pbctl list                              # -> []  (empty, authenticated)
pbctl list                              # without the token env -> 401/503
```

Build the CLIs locally with `go build -o pbctl ./cmd/pbctl` and
`go build -o flybase ./cmd/flybase`, or run them with `go run`.

## 4. Provision the first tenant (admin)

```sh
pbctl create alice -wait
```

This creates `pb-alice` on its own network, waits for PocketBase to report
healthy, and returns the URLs plus the generated superuser login. Retrieve the
login again at any time:

```sh
pbctl creds alice
```

Log in at `https://pbplatform.fly.dev/alice/_/`. Machine control:

```sh
pbctl stop alice
pbctl start alice
pbctl restart alice
pbctl delete alice            # destroys the app, machine, and volume
pbctl delete alice -force     # also removes the record if the Fly teardown fails
```

User and access administration:

```sh
pbctl users                   # list users with instance counts and disabled state
pbctl user-apps alice@x.com   # list a user's instances
pbctl disable alice           # block access to one instance (ingress returns 403)
pbctl enable alice
pbctl disable-user alice@x.com  # disable a user and all their instances, block new creates
pbctl enable-user alice@x.com
```

A disabled instance is refused at the ingress with `403 Forbidden` and a short
message; the Machine is not deleted and stays stopped (nothing wakes it). Data
and hooks are preserved, so enabling restores access as-is.

## 5. End-user flow (public)

End users manage their own instances with the `flybase` CLI. No admin token.

```sh
export FLYBASE_URL=https://pbplatform.fly.dev

flybase register you@example.com          # prompts for a password, caches a token
flybase create myapp -password <pbpass>   # PB superuser = your email + this password
flybase ls
flybase start myapp   |  flybase stop myapp  |  flybase restart myapp
flybase rm myapp
```

Each user may create up to 5 instances (adjust per user later with an admin
endpoint). The PocketBase App URL is set automatically to the instance's public
URL, so email and OAuth links work. Full end-user documentation is in
[user-guide.md](user-guide.md); note in particular that an instance's PocketBase
admin login is the user's registered email plus the `-password` given at create
time (a separate password from their flybase account).

## 6. JS hooks

Hooks are stored in the control plane and pushed to the running tenant, where
PocketBase reloads them.

```sh
# as the owning user
flybase hooks push myapp ./my_hook.pb.js
flybase hooks ls myapp
flybase hooks sync myapp                  # apply to the running instance
flybase hooks sync myapp -restart         # apply and restart (e.g. after schema changes)
flybase hooks rm myapp my_hook.pb.js
```

Filenames must match `*.pb.js`; the `platform_` prefix is reserved for
operator-baked hooks shipped in the image.

## 7. Shipping a new platform version

A new version = a new tenant image (new `PB_VERSION`, updated supervisor, or
changed baked hooks/templates). Shipping it is two moves: publish the image +
repoint the control plane (operator), then roll existing tenants forward
(in place, per instance).

### 7a. Build the image and redeploy the control plane (`scripts/deploy.sh`)

```sh
ORG=myorg scripts/deploy.sh
```

The script builds and pushes the tenant image, parses the
`registry.fly.io/...` reference flyctl prints, stages it as the `TENANT_IMAGE`
secret on the control plane, and redeploys the control plane. After it runs,
new tenants launch on the new image immediately. Env overrides:
`TENANT_APP` (default `pb-tenant-image`), `CP_APP` (default `pbplatform`),
`SKIP_CP=1` (build + print the ref only; deploy the control plane yourself).

This is the one manual/operator step. It does not touch running tenants.

### 7b. Upgrade existing tenants (in place)

Existing tenants keep their current image until upgraded. The control plane can
swap a tenant's Machine image in place — the volume (user data + tenant hooks)
survives and the supervisor re-seeds baked platform files from the new image on
boot:

```sh
flybase image myapp       # owner: show running image vs the latest available
flybase upgrade myapp     # owner: update this instance to the latest image

pbctl image alice         # operator: same, for any tenant
pbctl upgrade alice       # operator: upgrade any tenant
```

`image` reports `{current, target, outdated}`; `upgrade` is a no-op when the
tenant already runs the target image, and otherwise wakes the Machine and waits
for it to restart on the new image. To upgrade the whole fleet, loop `pbctl`
over `pbctl list`. Recreating a tenant (destroy + re-provision) is still an
option and also lands it on the current image.

## 8. Releases and the CLI install experience

The control plane serves a landing page at its root (`/`) — an overview plus
register / first-instance quick starts — and hosts the CLI install scripts
at `/install.sh` and `/install.ps1`. Both are embedded in the ingress binary
(`internal/controlplane/web/`), so they ship with every control-plane deploy;
the landing page substitutes the request host into its example commands. In
subdomain mode the landing page is only served on the platform host — a tenant
subdomain's `/` is proxied to the tenant.

End users install with:

```sh
curl -fsSL https://<control-plane-host>/install.sh | sh      # macOS / Linux
irm https://<control-plane-host>/install.ps1 | iex           # Windows
```

The scripts download the right `flybase-<os>-<arch>` binary from GitHub
Releases, verify it against the release `checksums.txt`, and install it onto the
user's PATH (`FLYBASE_VERSION`, `FLYBASE_INSTALL_DIR`, `FLYBASE_REPO` override
the defaults).

Cutting a release. The `.github/workflows/release.yml` workflow triggers on
a `v*` tag, cross-compiles `flybase` and `pbctl` for macOS/Linux/Windows
(amd64 + arm64), and publishes them plus `checksums.txt` to a GitHub Release
(the tag is baked into `flybase version` via ldflags):

```sh
git tag v0.1.0 && git push origin v0.1.0
```

Released binaries also bake in the default control-plane URL so the CLI
works with no configuration after install (precedence: `-url` flag → `$FLYBASE_URL`
→ baked default → `http://localhost:8080`). The workflow reads it from the
`FLYBASE_DEFAULT_URL` Actions variable, defaulting to the subdomain-era
control-plane host `https://api-flybase.jaythedeveloper.tech`; set the variable
to override it for a different deployment. Dev/source builds
(`go build ./cmd/flybase`) leave it empty and fall back to localhost. Both the
`flybase` and `pbctl` CLIs bake in the same default and print tenant URLs exactly
as the control plane returns them, so they follow whatever routing mode
(subdomain vs path) the control plane is running.

> Note: the install scripts and release workflow are a hand-maintained baseline
> (the pattern GoReleaser itself uses). If release tooling grows, `binstaller`
> or GoReleaser + a Homebrew/Scoop/winget tap are the natural next step.

## Notes

- A volume lives in one region on one host, which pins the tenant Machine there.
  Choose the region at create time; moving a tenant means snapshot then restore
  to a new volume.
- Rotate the admin token by setting a new `PLATFORM_ADMIN_TOKEN` secret; the old
  one stops working on the next deploy/restart.
- Rotate the Fly API token by issuing a new org token and updating the
  `FLY_API_TOKEN` secret.
- Cost is dominated by storage: stopped Machines bill only for rootfs, idle
  tenant volumes are cheap, and the always-on control plane is a couple of
  dollars a month. See SPEC.md §(i).
