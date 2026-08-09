# remshel

The **holistic terminal service**: a Go daemon behind the holistic Caddy proxy plus a dashboard
plugin built on the **`@holisdk/ui`** SDK (consumed, never vendored). It runs a browser terminal
on a login shell that belongs to the signed-in user, and it shows **hosted sessions** — programs
other holistic services run — to whoever holds the rights those services name.

```
Browser ── the instance's own origin (Caddy, same-origin) ─┐
  ├─ /                        → holistic SPA (bundles this plugin)
  ├─ /api/*                   → holistic backend
  └─ /api/services/remshel/*  → remsheld (Go, loopback)
```

- **Single sign-on:** the daemon validates the same holistic session (HS256 JWT in the
  `h_access` cookie, secret `/etc/holistic/jwt-secret`) — no separate login.
- **Roles = Linux (single source of truth):** admin = membership in the `sudo` group.
- **Least privilege:** the daemon runs as an unprivileged system user and is sandboxed by
  systemd. It performs no privilege escalation.

## Prerequisites

The [holistic](https://github.com/sxty9/holistic) repo must be present **as a sibling**
(`../holistic`) with the dashboard installed — it provides the `@holisdk/ui` SDK and the
SPA that bundles this plugin.

```
git clone git@github.com:sxty9/holistic.git
git clone git@github.com:sxty9/holistic-service-template.git remshel
```

## Quickstart

```bash
cd remshel
./service init mytool        # rename the placeholder 'remshel' → 'mytool' everywhere
sudo ./service setup         # build, wire systemd + Caddy, declare rights, rebuild the SPA
```

After `setup`, the service appears in the holistic sidebar. Other commands: `service build`,
`service start|stop|restart`, `service status`, `service update`, `service uninstall [--purge]`.

## The rights interface (privleg)

Admins can do everything. To offer a **non-admin** user a fine-grained right, the service
*declares* it in `permissions/remshel.json`; `privleg` then toggles it per user. Each right
is backed 1:1 by a Linux group named `hp_*`; `setup` creates the group and the service enforces
the right with `isAdmin || group ∈ user.groups`.

```jsonc
{
  "service": "remshel", "version": 1,
  "categories": [{
    "id": "demo", "label": "Demo",
    "permissions": [{
      "id": "access", "label": "Access privileged data",
      "group": "hp_remshel_demo", "default": false
    }]
  }]
}
```

The group must match `^hp_[a-z0-9][a-z0-9_-]{0,27}$`; each group backs exactly one right.
Pick `default` so a host *without* privleg is unchanged: `default:false` = admin-only until
granted; `default:true` = granted to everyone until revoked. Enforcement is the same either
way. The example wires this end to end:

remshel's own right is the exception the standard allows for: a **shell**-type right with no
backing group, because the single source of truth for "may this person have a shell" is their
Linux login shell — the field `privleg` toggles. See `permissions/remshel.json`.

Backend enforcement is in `backend/internal/api/api.go`; the UI mirrors it in `ui/index.tsx`.

## Hosted sessions

A **hosted session** is a session remshel SHOWS but does not RUN: a program another holistic
service is running — an agent working through a task, a build, a migration — that people watch
while it works and that some of them write into. It is the same terminal, the same recording
and the same scrollback as a login shell; what differs is who owns it and who may reach it.

```
the running program ── provider service ──WS──▶ remsheld ──WS──▶ browser terminal
                                          ◀── typed lines ──────
```

| Method | Path | Caller | Purpose |
|---|---|---|---|
| POST | `hosted` | provider | open a session; answers with its id |
| GET | `hosted/{id}/feed` | provider | WebSocket: output in, typed lines out |
| GET | `pty?session={id}` | person | watch it live — the terminal endpoint remshel already had |
| GET | `hosted/{id}` | person | is it running, may I write, who has written |
| GET | `hosted/{id}/transcript` | person | one window of the record, live or long finished |

- **Two rights, not two levels of one.** The provider names the group that grants watching and
  the group that grants writing when it opens the session; remshel enforces both as
  `isAdmin || group ∈ user.groups`. Holding the first says nothing about the second, and
  read-only is a property of the connection — a viewer without the speak right can send
  whatever it likes and none of it reaches the program.
- **No second viewer.** A browser attaches through `GET pty`, the one terminal endpoint, with
  the SDK's `Terminal` component and no session-specific UI. The id is the whole request: which
  service is behind it, and where it runs, never travels.
- **Watching outlives the session.** Everything is recorded, and the record is read in windows
  through the same route while the session runs and after it has finished.
- **A window, not a valve.** A viewer that stops keeping up is dropped and replayed on its next
  attach; nothing a viewer does, and no failure on the watching side, reaches the program.

A provider authenticates as a SERVICE, with a shared secret rather than a user session
(`Authorization: Bearer …`, and no `Origin` header — a provider is not a browser). `setup`
mints it and makes it readable by `SERVICE_PROVIDER_GROUP`; that group membership is the whole
of which services may host a session here. Configure none and the surface stays shut, which the
daemon reports at startup rather than leaving it open.

## Local development

```bash
# Backend
cd backend && go build ./... && go vet ./...

# UI plugin in the holistic dashboard (holistic as a sibling repo)
ln -sfn "$PWD/ui" ../holistic/frontend/external/remshel
( cd ../holistic/frontend && pnpm --filter @holistic/app dev )   # http://localhost:5173
```

UI imports are restricted to `@holisdk/ui` + `react` (enforced by holistic's
`eslint.services.cjs` at SPA build time).

## Layout

```
service                     single-file CLI: init / setup / build / lifecycle
sbin/remshel-login          the narrow sudo wrapper: drops into a user's OWN login shell
permissions/remshel.json    rights manifest (drop-in for privleg)
backend/                    Go daemon (remsheld)
  cmd/remsheld/             entry point — binds a loopback port
  internal/auth/            shared-JWT validation + groups/admin + CSRF; provider secret
  internal/shell/           shells on PTYs, sessions, hosted sessions, recording
  internal/api/             HTTP routes under /api/services/remshel/
ui/                         @holisdk/ui plugin (linked into holistic/frontend/external/<id>)
```

### Going further: privileged actions

This template escalates nothing. If your service must perform OS-level writes, follow the
holistic pattern: a narrow `/usr/local/sbin` wrapper allow-listed in `sudoers.d`, invoked via
`sudo -n`, with `NoNewPrivileges=false` in the unit (see `sxty9/hostek` for a worked example).

## License

MIT — see [LICENSE](LICENSE).
