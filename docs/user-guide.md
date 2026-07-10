# flybase user guide

`flybase` is the command-line tool for running your own PocketBase instances on
the platform. You register once, then create and manage instances that are
yours alone.

## Install and point it at the server

Build the CLI (or use a provided binary):

```sh
go build -o flybase ./cmd/flybase
```

Tell it which server to talk to. This is the platform's public URL:

```sh
export FLYBASE_URL=https://pbplatform.fly.dev
```

## The two passwords (read this first)

This is the detail people trip on. There are two separate passwords, and
they are not the same thing:

1. Your flybase account password. Set when you `register`. Used only to log
   in to the CLI and get a token. You never type it again after login.
2. Your instance's PocketBase admin password. Set with `-password` when you
   `create` an instance. Used to log in to that instance's PocketBase dashboard.

What is shared across everything is the email: the PocketBase superuser for
every instance you create uses the email address you registered with. So to
log in to any of your instances' dashboards you use:

- email: the address you registered with, and
- password: the `-password` you gave when you created that instance.

Tip: you can reuse the same password for both if you like, but you set them
separately.

## Register and log in

```sh
flybase register you@example.com          # prompts for a password (min 8 chars)
```

`register` creates your account and caches an access token at
`~/.config/flybase/token`, so subsequent commands just work. To log in again
from another machine:

```sh
flybase login you@example.com
flybase logout                            # forget and revoke the cached token
```

You can also supply the password non-interactively with `-password`, or point at
an existing token with `FLYBASE_TOKEN` instead of the cache file.

## Create an instance

```sh
flybase create myapp -password 'my-instance-password' -wait
```

- `myapp` is the instance name. Names are lowercase letters, digits, and hyphens
  (1 to 30 characters).
- `-password` sets the PocketBase admin password for this instance (min 8
  chars). If you omit it, one is generated for you.
- `-wait` blocks until the instance is healthy and prints its URLs and the admin
  login. Without `-wait` the command returns immediately while the instance
  provisions in the background (poll with `flybase get myapp`).

Recommended: always pass `-password` and `-wait`. If you omit `-password`,
the generated password is shown only in the `-wait` response and cannot be
retrieved later through the CLI, so you would need an administrator to reset it.
Choosing your own password avoids that.

The response includes your instance URLs:

- Dashboard: `https://pbplatform.fly.dev/myapp/_/`
- API: `https://pbplatform.fly.dev/myapp/api/`

Log in to the dashboard with your registered email and the instance
password.

## Manage instances

```sh
flybase ls                                # your instances
flybase get myapp                         # one instance's status and URLs
flybase stop myapp                        # stop the machine (saves nothing to do)
flybase start myapp                       # start it
flybase restart myapp                     # restart it
flybase rm myapp                          # destroy it (data and volume are gone)
```

You can create up to 5 instances. Ask an administrator if you need more.

## How instances behave

- They sleep when idle. An instance with no traffic stops automatically to
  save resources. The next request wakes it, so the first request after a while
  can take a couple of seconds. This is normal.
- `rm` is permanent. Deleting an instance destroys its database and volume.
  There is no undo. Stop it instead if you only want it offline for a while.
- Disabled instances. An administrator can disable an instance (for example
  for policy reasons). A disabled instance returns `403 Forbidden` with a short
  message and will not start until it is re-enabled. Your data is preserved.

## JavaScript hooks (extensions)

You can extend your instance with PocketBase JS hooks (`*.pb.js` files). You
upload hooks to the platform, then sync them to the running instance, where
PocketBase reloads them.

```sh
flybase hooks push myapp ./my_hook.pb.js  # upload (or replace) a hook
flybase hooks push myapp ./page.html       # upload a template (stored as views/page.html)
flybase hooks ls myapp                     # list your hooks and templates
flybase hooks sync myapp                   # apply the current set to the instance
flybase hooks sync myapp -restart          # apply and restart (e.g. after schema changes)
flybase hooks rm myapp my_hook.pb.js       # remove a hook
flybase hooks rm myapp views/page.html     # remove a template
```

You can also ship HTML rendered server-side with PocketBase's `$template`
helper. A `*.html` file is stored under `views/` (referenced from a hook as
`${__hooks}/views/<file>.html`); render it with `$template.loadFiles(...)` and
return `e.html(...)` from a route. See
[js-extensions.md](js-extensions.md#rendering-templates-server-side-html).

Notes:

- Hook filenames must end in `.pb.js`; templates must be a single-level
  `views/*.html`. The `platform_` prefix is reserved in both.
- `push` stores the hook; nothing changes on the running instance until you
  `sync`. `sync` pushes your whole current set and removes hooks you deleted.
- Hooks run inside your instance and can define routes, validation, scheduled
  jobs, and more. See the PocketBase JS docs at
  https://pocketbase.io/docs/js-overview/.

## Host a web frontend

Each instance can serve a static web frontend (a built SPA: HTML, JS, CSS,
images) from the same URL as its API. PocketBase serves whatever you upload to
its `pb_public` directory, so your app and its backend share an origin with no
CORS setup.

```sh
flybase deploy myapp ./dist        # upload a build directory (default ./)
```

`deploy` replaces the whole frontend with the contents of the directory, so it
always matches your latest build. The frontend is served at your instance URL
(`https://.../myapp/`) and the PocketBase API stays at `/myapp/api/`.

Notes:

- Point your app's API calls at the same origin. Relative URLs like
  `/api/collections/...` work because the frontend and API are served together.
- Base path (path-style URLs). While instances are served under a path
  (`/myapp/`), build your SPA with that base path set (for example Vite
  `base: '/myapp/'`) so it loads its assets correctly. Frameworks call this
  `base`, `basePath`, or `paths.base`.
- Re-deploy after re-creating an instance. The uploaded frontend is not
  stored by the platform; your build is the source of truth. If you `rm` and
  recreate an instance, run `deploy` again.
- Limits. 10 MB per file, 50 MB per deploy.

## Quick reference

| Command | What it does |
|---|---|
| `flybase register <email>` | create an account, cache a token |
| `flybase login <email>` | log in on another machine |
| `flybase logout` | revoke and forget the token |
| `flybase create <name> -password <pw> [-wait]` | create an instance |
| `flybase ls` | list your instances |
| `flybase get <name>` | show one instance |
| `flybase start\|stop\|restart <name>` | machine control |
| `flybase image <name>` | show running vs latest platform image |
| `flybase upgrade <name>` | update the instance to the latest image (in place) |
| `flybase rm <name>` | destroy an instance |
| `flybase hooks push\|ls\|rm\|sync <name> ...` | manage JS hooks |
| `flybase deploy <name> [dir]` | upload a static frontend |

Environment: `FLYBASE_URL` (server), `FLYBASE_TOKEN` (override the cached token).
