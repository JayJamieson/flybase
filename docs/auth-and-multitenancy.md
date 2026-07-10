# Auth, users, quotas, and per-tenant hooks

Turns flybase from a single-operator PoC into a two-plane platform:

- Admin plane, you (the operator), holding one platform token, provision
  and manage every tenant on behalf of users, plus start/stop any app.
- Public plane, end users register with email+password, get a token scoped
  to *only their own* instances, create up to a quota, sync hooks, and restart.

Tenants run arbitrary user JavaScript (RCE), so this design is paired with
network isolation (see `docs/networking-hardening.md`) and an all-push
control-plane→tenant model so an isolated tenant never needs to call back in.

## Two token types

| Plane | Credential | Carried as | Scope |
|-------|-----------|------------|-------|
| Admin | `PLATFORM_ADMIN_TOKEN` (one secret, operator only) | `Authorization: Bearer <token>` | everything, all tenants |
| User | per-user token `flyu_<random>` | `Authorization: Bearer <token>` | that user's own instances only |

- Admin token: a single long random secret set on the control plane
  (`fly secrets set PLATFORM_ADMIN_TOKEN=...`). Verified with a constant-time
  compare. This is all the `pbctl` admin CLI needs.
- User token: opaque (not JWT) so it is trivially revocable and needs no
  signing key. Format `flyu_` + base64url(32 random bytes); we store only its
  SHA-256 in `api_tokens`. On each request we hash the bearer token and look up
  the user. Logout / revoke = delete the row.

Password hashing: bcrypt (`golang.org/x/crypto/bcrypt`, pure Go, keeps
`CGO_ENABLED=0`), cost 12.

## Registry schema additions

```sql
CREATE TABLE users (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    email          TEXT UNIQUE NOT NULL,
    password_hash  TEXT NOT NULL,
    instance_limit INTEGER NOT NULL DEFAULT 5,   -- per-user quota, overridable by admin
    created_at     INTEGER NOT NULL
);

CREATE TABLE api_tokens (
    token_hash   TEXT PRIMARY KEY,               -- sha256(raw token)
    user_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at   INTEGER NOT NULL,
    last_used_at INTEGER NOT NULL DEFAULT 0
);

-- tenants gains an owner (NULL = platform-owned, created by admin with no user)
ALTER TABLE tenants ADD COLUMN owner_user_id INTEGER REFERENCES users(id);
-- and a preshared token the control plane uses to push to the tenant supervisor
ALTER TABLE tenants ADD COLUMN admin_token TEXT NOT NULL DEFAULT '';

CREATE TABLE tenant_hooks (
    tenant     TEXT NOT NULL,
    filename   TEXT NOT NULL,                     -- must match ^[a-zA-Z0-9._-]+\.pb\.js$
    content    TEXT NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (tenant, filename)
);
```

## Quota

Default 5 instances per user (`users.instance_limit`, admin-overridable).
On a user create, count that user's non-deleted tenants; reject with `409` (or
`402`) if `>= limit`. Admin-created instances assigned to a user also count.

## HTTP API

### Public plane (user token), `/public/...`

| Method & path | Auth | Action |
|---|---|---|
| `POST /public/register` | none | `{email,password}` → creates user, returns `{token}` |
| `POST /public/login` | none | `{email,password}` → returns a fresh `{token}` |
| `POST /public/logout` | user | revoke the presented token |
| `POST /public/instances` | user | `{name}` → provision (quota-checked), owner = caller. Returns PB login |
| `GET /public/instances` | user | list caller's instances |
| `GET /public/instances/{name}` | user | status (ownership-checked) |
| `DELETE /public/instances/{name}` | user | destroy own instance |
| `POST /public/instances/{name}/start` | user | start own Machine |
| `POST /public/instances/{name}/stop` | user | stop own Machine |
| `POST /public/instances/{name}/restart` | user | restart own Machine |
| `GET /public/instances/{name}/hooks` | user | list hook files |
| `PUT /public/instances/{name}/hooks/{file}` | user | upload/replace a `*.pb.js` (size-capped, name-validated, `platform_` prefix reserved) |
| `DELETE /public/instances/{name}/hooks/{file}` | user | delete a hook |
| `POST /public/instances/{name}/hooks/sync` | user | push all stored hooks to the running instance and reload; `?restart=true` for a hard restart |

Ownership is enforced by matching `tenant.owner_user_id` to the caller; a
mismatch returns 404 (not 403) so users can't probe others' instance names.

### Admin plane (platform token), `/api/...`

Existing endpoints, now behind admin auth, plus:

| Method & path | Action |
|---|---|
| `POST /api/tenants` | provision; optional `{"owner_email":"..."}` assigns the owning user |
| `GET/DELETE /api/tenants[/{name}]` | list/get/delete any tenant (`?force=true` drops a stuck record) |
| `GET /api/tenants/{name}/credentials` | any tenant's PB login |
| `POST /api/tenants/{name}/start` \| `/stop` \| `/restart` | machine control for any tenant |
| `POST /api/tenants/{name}/disable` \| `/enable` | block/allow access to one tenant at the ingress |
| `GET /api/users` | list users with instance counts and disabled state |
| `GET /api/users/{email}/instances` | list a user's instances |
| `POST /api/users/{email}/disable` \| `/enable` | disable/enable a user and all their instances |

A disabled tenant is refused at the ingress with `403 Forbidden` and is not
woken by browser traffic. Disabling a user also blocks new instance creation.

### Internal plane (6PN / flycast), unchanged surface

The tenant→control-plane `POST /internal/register` is dropped under network
isolation (an isolated tenant can't reach it). Liveness is established solely by
the control plane polling `<app>.flycast/api/health`, which already exists.

## PocketBase superuser identity for user instances

Recommendation: seed the tenant's PB superuser with the user's own email
and a password they choose at create time (fallback: generated). One identity to
remember, and it matches who owns the app. Admin-created instances fall back to
the generated `admin@<name>.local` unless an owner email is supplied.

## Hook sync (all-push, isolation-safe)

Because tenants are network-isolated, the tenant never pulls from the control
plane. Instead:

1. Hooks are stored in `tenant_hooks` (control plane = source of truth) and
   persist on the tenant volume at `/pb/pb_data/pb_hooks`, so a cold start
   loads them with no callout.
2. The supervisor runs a tiny admin listener on internal port `8091`,
   exposed as a second Flycast service port, protected by a per-tenant
   preshared token (`SUPERVISOR_ADMIN_TOKEN`, stored in `tenants.admin_token`).
3. `hooks/sync` makes the control plane:
   - start the Machine if stopped (`flaps.Start`, or just hit flycast to wake it),
   - `PUT http://<app>.flycast:8091/admin/hooks` with the full hook set + token,
   - the supervisor writes/removes files in the volume hooksDir; PB
     `--hooksWatch` (UNIX, works on Alpine) reloads automatically,
   - if `?restart=true`, the control plane issues `flaps.Restart` for a clean
     full restart (needed when a change requires re-running migrations).

This is the same direction as the ingress proxy and health poll
(control-plane→tenant over flycast), so it keeps working under network
isolation. `flyclient` gains `StartTenant`, `StopTenant`, `RestartTenant`, and
`PushHooks`.

## CLIs

- `cmd/pbctl` (admin), unchanged commands, now reads `FLYBASE_ADMIN_TOKEN`
  and sends the bearer header. New: `start`, `stop`, `restart <name>`,
  `users`, `set-limit <email> <n>`, and `-owner <email>` on `create`.
- `cmd/flybase` (new, public), `register`, `login` (caches token under
  `~/.config/flybase/token`), `create`, `ls`, `rm`, `start|stop|restart`,
  `hooks push <name> <file>`, `hooks ls|rm`, `hooks sync <name> [--restart]`.

## Rollout order

1. Schema + auth middleware (users, api_tokens, admin token, bcrypt), no
   behavior change for existing tenants; admin endpoints gated.
2. Public plane: register/login, ownership-scoped instance CRUD, quota.
3. Machine control: `flyclient` Start/Stop/Restart + admin & user endpoints.
4. Hooks: `tenant_hooks`, supervisor admin listener + second flycast port,
   push/sync, boot-load from volume, `--hooksDir`/`--hooksWatch` flags.
5. Network isolation (see `docs/networking-hardening.md`), the prerequisite
   before accepting untrusted user JS; drop the tenant→control-plane register.
6. `cmd/flybase` public CLI.

Steps 1–4 are independently shippable; step 5 is the security gate that must
land before the platform is opened to untrusted users.
