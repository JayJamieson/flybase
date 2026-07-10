# Operator admin console

A server-rendered web UI for operators, served on a **private listener**
(`ADMIN_ADDR`, default `:8082`) by the ingress/control-plane binary. It is
deliberately **not** declared as a Fly service, so no public IP maps to it — it
is reachable only over the org's private network.

## Access

```sh
fly proxy 8082:8082 -a pbplatform
# then open http://localhost:8082 and sign in with PLATFORM_ADMIN_TOKEN
```

Auth is a session cookie: you paste `PLATFORM_ADMIN_TOKEN` once and get an
HttpOnly session (12 h, in-memory — a control-plane restart logs you out). If
the token is unset the console cannot be logged into (fail closed), matching the
JSON `/api` plane. Network reachability (the `fly proxy` hop) is the primary
control; the login is defense-in-depth.

The cookie is intentionally **not** `Secure`, because the console is reached
over plain `http://localhost` through the proxy tunnel.

## What it does

- **Tenants** — list, create (with optional owner), and per-tenant:
  start / stop / restart, enable / disable, upgrade image, delete (+ force
  delete), view superuser credentials, and image freshness.
- **Users** — list with instance counts; disable / enable (cascades to a
  user's instances).
- **Database** — a per-tenant deep-link to the instance's own PocketBase
  dashboard (`/_/`). That is the canonical place to edit collections, schema,
  and records; schema edits there generate migrations on the tenant volume.
- **Hooks & templates** — view / edit / upload / delete `pb_hooks/*.pb.js` and
  `views/*.html`, then **Sync** the set to the instance.

## Hooks & templates: the sync + drift model

The **control-plane registry is the editable source of truth** for a tenant's
hooks and templates (this is what survives Machine recreation). Editing a file
in the console stores it in the registry; it does **not** touch the instance
until you press **Sync**, which pushes the full set over Flycast to the
supervisor's admin listener (waking a stopped Machine if needed) and records the
sync time. `platform_*` files are operator-baked into the image and are never
managed here.

Because a tenant can also change files out-of-band (an `--automigrate` write, or
editing via the PocketBase dashboard), the console can **cross-check** what is
actually running against the stored set:

- The detail page shows **Last synced** (or "never").
- **Check instance ↔ registry** calls the instance's `GET /admin/hooks`
  (filename → sha256) and compares it to the registry, reporting each file as
  *in sync*, *differs*, *missing on instance*, or *only on instance*.
- If anything drifted, a **Sync now to align** button pushes the registry set to
  the instance. Alignment is push-only (registry → instance) and is always an
  explicit click, so an instance-side edit is never silently clobbered — you see
  the drift first.

### Requires an up-to-date tenant image

The drift check depends on the supervisor's `GET /admin/hooks` read endpoint,
which is only present in tenant images built after this feature. For tenants
running an older image the check degrades gracefully: it reports
"this instance predates drift checks — upgrade its image to enable", and the
**Upgrade** action on the same page updates the Machine in place. Editing and
Sync work regardless of image age; only the cross-check needs the new endpoint.

Rollout: rebuild + push the tenant image, bump `TENANT_IMAGE` on the control
plane, then **Upgrade** existing tenants (or `pbctl upgrade <name>`).

## Configuration

| Env | Default | Meaning |
|-----|---------|---------|
| `ADMIN_ADDR` | `:8082` | private admin-console listen address; empty disables the console |
| `PLATFORM_ADMIN_TOKEN` | (unset) | login secret; unset ⇒ console (and JSON admin API) disabled |

The console shares the ingress process, registry, and provisioner — it performs
actions through the same control-plane logic as the JSON `/api` plane, not a
separate code path.
