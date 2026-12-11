# EDS Data Collection System — Go Edition

A Go rewrite of the EDS web application (see [`../webapp`](../webapp/README.md) for the
Django version). It stores EDS analysis records (component name, VHX image + remark,
EDS image + remark, general remark), requires login for everything, and keeps a full
change history.

It compiles to a **single binary**: templates, CSS and the database driver are built in
(pure-Go SQLite, no cgo), so there's nothing else to install on the server.

## Quick start

Requires Go 1.26 or newer.

```bash
cd go-implementation
go run ./cmd/eds
```

Then open http://127.0.0.1:8080 and sign in with one of the seed accounts below.

To build a binary instead:

```bash
go build -o eds ./cmd/eds
./eds
```

## Seed data (initial login)

On the **first start**, when the database has no user accounts, the app creates
these accounts so that someone can log in:

| Username  | Password        | Role          | Name                 |
|-----------|-----------------|---------------|----------------------|
| `admin`   | `EdsAdmin#2026` | Administrator | System Administrator |
| `analyst` | `EdsUser#2026`  | Normal user   | Lab Analyst          |

It also adds **3 sample records** with generated VHX/EDS images (*Connector housing A12*,
*PCB solder joint J7*, *Heat sink fin*) so the screens aren't empty. You can delete them.

- **Each seed account has to choose a new password the first time it logs in.** Until
  then, every page sends it to *Change password*, and the old password can't be reused.
- Seeding runs only on an empty database. Restarting never re-creates or resets the
  accounts, so changed passwords and deleted sample records stay that way.
- To start with no seed data, set `EDS_SEED=0` on the first start.
- The seed list is in [`internal/store/seed.go`](internal/store/seed.go). If you change it,
  update this table.

> **Production:** sign in as `admin`, set a new password, create real accounts from
> *User accounts*, then deactivate or delete `analyst`. The passwords above are public
> (they're in this README), so never leave them in place.

## Roles

| Capability | Normal user | Administrator |
|---|:-:|:-:|
| Sign in / change own password | ✅ | ✅ |
| Create, view, search, edit, delete EDS records | ✅ | ✅ |
| See per-record change history | ✅ | ✅ |
| Create / edit / deactivate / delete user accounts, reset passwords | ❌ | ✅ |
| Global activity log (filter by user, action, component) | ❌ | ✅ |

There is **no self-registration**. Only an administrator can create accounts.
Administrators can't demote, deactivate or delete themselves.

## History / audit trail

Every record change writes a `record_history` row in the same database transaction:

- **create**: who created it and the initial values
- **update**: only the fields that changed, old → new (image changes are logged as
  uploaded / replaced / removed). Saving without changes logs nothing.
- **delete**: who deleted it and the last values

History stays readable after a record or user is deleted, because the component name,
record id and username are copied onto each entry. Database triggers make the table
append-only. Logins, failed logins, lockouts and account changes also go to
`logs/eds_web.log`.

## Import data from the desktop app

```bash
go run ./cmd/eds import-legacy ../data/eds.db
```

This imports records and their images. Desktop user accounts are **not** imported,
because they used unsalted SHA-256 hashes; recreate them from the *User accounts* page.
`created_by` is matched to a web user with the same username if one exists.

## Configuration (environment variables)

| Variable | Default | Purpose |
|---|---|---|
| `EDS_ADDR` | `127.0.0.1:8080` | Listen address (`0.0.0.0:8080` to accept other machines) |
| `EDS_DB_PATH` | `data/eds_web.db` | SQLite database file |
| `EDS_MEDIA_DIR` | `media` | Where uploaded images are stored |
| `EDS_LOG_DIR` | `logs` | Log directory (`eds_web.log`) |
| `EDS_SEED` | `1` | `0` = don't create seed accounts or sample records on first start |
| `EDS_SECURE_COOKIES` | `0` | Set to `1` when served over HTTPS (Secure cookies + HSTS) |
| `EDS_SESSION_TIMEOUT_SECONDS` | `3600` | Sign out after this much inactivity |
| `EDS_LOGIN_MAX_ATTEMPTS` | `5` | Failed logins per username before lockout (per IP: 4×) |
| `EDS_LOGIN_LOCKOUT_SECONDS` | `900` | Lockout duration |

Relative paths are relative to the directory you start the app from. Sessions also end
when the browser closes. Images are limited to 10 MB and are served only to logged-in
users, never as public files.

For HTTPS, put the app behind a reverse proxy (nginx, Caddy, IIS) and set
`EDS_SECURE_COOKIES=1`.

## Security

| Threat | Protection |
|---|---|
| Brute-force login | Lockout after 5 failed attempts per username (20 per IP) for 15 min, checked **before** the password is verified. Unknown usernames take as long as real ones. |
| Password storage | bcrypt (cost 12). Rules: at least 8 characters, not common, not all digits, not too similar to the username, name or email. |
| Default credentials | Seed accounts must change their password at first login. |
| SQL injection | Every query is parameterised; search text is escaped for `LIKE`. |
| CSRF | Token in every form, checked against a cookie, plus an `Origin` check. All state changes (create/update/delete/logout) are POST-only. |
| XSS | `html/template` context-aware escaping; JS uses `textContent`. |
| Clickjacking / sniffing | `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff`, `Referrer-Policy: same-origin` |
| Session theft | Random 256-bit tokens, stored only as SHA-256 hashes; HttpOnly + SameSite cookies; Secure when `EDS_SECURE_COOKIES=1`; sessions end when a password is changed or an account is deactivated. |
| Open redirect | Only same-site relative `next` URLs are followed after login. |
| Malicious uploads | Real image content is decoded and checked, extensions are whitelisted (no SVG), 10 MB limit, random file names, served only to logged-in users. |
| Header injection | Download file names are sanitised. |

> The lockout counters live in memory, so they reset on restart. Run a single instance.

## Tests

```bash
go test ./...
```

The tests cover login enforcement on every page, seed accounts and the forced
password change, admin-only account management, normal-user restrictions, record CRUD
(images, validation, file cleanup), history for create/update/delete, CSRF, brute-force
lockout, SQL injection, XSS escaping, header injection, open redirects and the legacy import.

## Layout

```
go-implementation/
├── cmd/eds/              main: configuration, seeding, server, import-legacy command
└── internal/
    ├── store/            SQLite schema, users, sessions, records, history,
    │                     image storage, seed data, legacy import
    └── web/              routes, middleware (auth, CSRF, headers), handlers,
        ├── templates/    Bootstrap 5 UI (sidebar layout, light/dark theme)
        └── static/css/   app styles
```
