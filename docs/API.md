# API Contract

Base path: `/api/v1`. JSON in/out. Auth via `Authorization: Bearer <access_token>` unless marked public.

Status: skeleton — filled in as each phase lands. Request/response bodies get exact field lists once the corresponding phase is implemented.

This is the prose companion to the machine-readable spec: [`openapi.yaml`](openapi.yaml) (OpenAPI 3.0.3), served at runtime as `GET /openapi.yaml` with an interactive Swagger UI at `GET /docs` (404 when `APP_ENV=production`; the spec itself is always served). The two are meant to agree; if they ever drift, this file's "why" (rationale, edge cases, non-obvious defaults) still belongs here even after everything is implemented — the spec captures shapes and status codes, not reasoning.

## Auth — implemented (Phase 3)

| method | path | notes |
|---|---|---|
| POST | `/auth/otp/request` | body: `{phone_number}` (E.164, e.g. `+15551234567`). 202 `{status:"otp_sent"}`. Rate-limited: 429 `otp_cooldown` if an unconsumed code for that phone was issued within the last `OTP_COOLDOWN` (default 60s), or the phone has had `OTP_MAX_PER_PHONE_HOUR` (5) codes in the last hour or `OTP_MAX_PER_PHONE_DAY` (10) in the last 24 hours, or the API has sent `OTP_MAX_PER_DAY` (1000) codes within a day (same code `otp_cooldown`; `0` turns a cap off). If `REVIEW_PHONE` is configured, that one number gets 202 without any SMS or stored code (store-review login). |
| POST | `/auth/otp/verify` | body: `{phone_number, code}` (code: 6 digits). Finds-or-creates the user (default role `customer`), returns a token pair. Errors: 400 `otp_invalid`/`otp_expired`, 429 `otp_locked` after `OTP_MAX_ATTEMPTS` (default 5) wrong tries on the same code. For the configured `REVIEW_PHONE`, the fixed `REVIEW_OTP` is accepted instead (reusable, always a `customer`); wrong tries count toward `OTP_MAX_ATTEMPTS`, then `otp_locked` for `OTP_COOLDOWN`. |
| POST | `/auth/login` | body: `{username, password}`. Username/password path for **staff, worker, display and admin** accounts, not the customer flow, which stays phone+OTP. 400 `invalid_credentials` if either field is missing; 401 `invalid_credentials` for a wrong password *or* an unknown username (deliberately the same code/message for both, to avoid confirming which usernames exist); 403 `forbidden` if the credentials are correct but the account's role is `customer`. Returns the same token-pair shape as OTP verify/refresh. |
| POST | `/auth/refresh` | body: `{refresh_token}`. Rotates: old token is revoked, a new pair is issued. 400 `refresh_token_required` if missing; 401 `invalid_refresh_token` if unknown/expired/already-revoked — distinct codes so a client can tell "you forgot to send it" from "the token you sent isn't valid." |
| POST | `/auth/logout` | auth required. body (optional): `{refresh_token}` — revokes that one, or every active refresh token for the user if omitted. 204 No Content. Idempotent. |
| PATCH | `/auth/password` | auth required (staff/worker/admin — 403 `forbidden` for a customer, which has no password login at all). body: `{current_password, new_password}`. Self-service password change — distinct from the admin/staff-triggered reset below, which regenerates a random one-time password instead of letting the caller pick one. 400 `invalid_password` if either field is missing or `new_password` fails the policy (≥8 chars, a digit, both an uppercase and lowercase letter); 401 `invalid_credentials` if `current_password` is wrong. On success: all of the caller's *other* refresh tokens are revoked (other sessions/devices must log in again) and a fresh token pair is returned for this one, so the caller isn't logged out by its own request. |

Token pair response shape (returned by verify/login/refresh):
```json
{
  "access_token": "...", "access_token_expires_at": "...",
  "refresh_token": "...", "refresh_token_expires_at": "...",
  "user": { "id": "...", "phone_number": "...", "name": null, "role": "customer", "washing_point_id": null, "last_login_at": "..." }
}
```

`washing_point_id` is set only for `staff`/`worker` accounts (which point they're scoped to); omitted (`null`) for `customer`/`admin`. Added so staff-facing apps (e.g. `q-wash-cabinet`) can discover their own point without a point-picker UI. `phone_number` is omitted for `staff`/`worker`/`admin` accounts — only customers have one (see `docs/DATA_MODEL.md`'s `User` entry).

There is no API endpoint to set an arbitrary username for a user — same as role promotion, that's a direct-DB operation by design (see `docs/DATA_MODEL.md`). Every washing point's staff/worker accounts are auto-provisioned on creation instead (see "Washing point credentials" below); their password can be changed by the account itself via `PATCH /auth/password` above (knows the current password) or reset to a new random one via the credential-reset endpoint (their own point's staff, or admin — doesn't need to know the old password, e.g. for a forgotten one). `cmd/seed` separately sets dev-only credentials for the seeded admin account.
Access tokens are JWTs (HS256, 15m default TTL for customers, 5m for `staff`/`worker`/`admin` — see "Session lifetime" below) carrying `uid`/`role` claims, verified statelessly (no DB hit) by `auth.RequireAuth` middleware. Refresh tokens are opaque random strings, stored HMAC-hashed, never JWTs — so individual sessions can be revoked. Role-gated routes (Phase 4+) use `auth.RequireRole("staff", "admin")` chained after `RequireAuth`.

### Abuse limits — implemented (`plan-security-hardening.md` phase 2)

In-memory and per API process (several replicas each count separately). Every rejection is 429 with the standard error envelope; per-IP ones carry `Retry-After`. Defaults are env-configurable (`RATE_LIMIT_*`); `0` turns a limit off.

| endpoint | limit | env var (default) | error |
|---|---|---|---|
| `POST /auth/login` | per client IP | `RATE_LIMIT_LOGIN_PER_MINUTE` (10 / minute) | `too_many_requests` |
| `POST /auth/login` | consecutive wrong passwords per username (case-insensitive, existing or not) → locked, even for the right password | `RATE_LIMIT_LOGIN_MAX_FAILURES` (5), `RATE_LIMIT_LOGIN_LOCKOUT` (15m) | `login_locked` |
| `POST /auth/otp/request` | per client IP, on top of the per-phone `otp_cooldown` | `RATE_LIMIT_OTP_REQUEST_PER_HOUR` (5 / hour) | `too_many_requests` |
| `POST /auth/otp/request` | codes per phone, last hour and last 24 hours (stored codes, survives restarts) | `OTP_MAX_PER_PHONE_HOUR` (5), `OTP_MAX_PER_PHONE_DAY` (10) | `otp_cooldown` |
| `POST /auth/otp/request` | codes across all phones per day (SMS cost budget, per process) | `OTP_MAX_PER_DAY` (1000) | `otp_cooldown` |
| `POST /auth/otp/verify` | per client IP, on top of the per-code `OTP_MAX_ATTEMPTS` | `RATE_LIMIT_OTP_VERIFY_PER_HOUR` (20 / hour) | `too_many_requests` |
| `POST /auth/passkeys/login/options`, `.../verify` | per client IP, a separate budget for each | `RATE_LIMIT_PASSKEY_LOGIN_PER_MINUTE` (20 / minute) | `too_many_requests` |
| `GET /q/{token}`, `GET /qr-codes/scan/{token}` | per client IP, one shared budget | `RATE_LIMIT_QR_SCAN_PER_MINUTE` (60 / minute) | `too_many_requests` |
| `POST /connection-requests/apply` | per client IP (unchanged) | fixed 10 / hour | `too_many_requests` |
| `GET /washing-points/{id}/availability` | per client IP | `RATE_LIMIT_AVAILABILITY_PER_MINUTE` (120 / minute) | `too_many_requests` |
| `PATCH /auth/password` and resetting your own login | wrong current passwords per user, one budget for both; locked even for the right password | `RATE_LIMIT_PASSWORD_MAX_FAILURES` (5), `RATE_LIMIT_PASSWORD_LOCKOUT` (15m) | `too_many_requests` |
| `POST /queue` | bookings the user created in the last hour, canceled ones included (manual bookings excluded; cancel is never limited) | `RATE_LIMIT_BOOKINGS_PER_HOUR` (10) | `too_many_requests` |
| `GET /queue/{id}/events`, `GET .../board/events` | streams open at once per user, one budget for both | `RATE_LIMIT_STREAMS_PER_USER` (10) | `too_many_requests` |

Notes:
- The per-phone caps mean someone who knows a number can use up its quota and block that customer's login for up to 24 hours; the daily budget does the same for everyone once spent (logged as `auth.otp_budget_exhausted`).
- OTP attempts are counted atomically: parallel guesses cannot exceed `OTP_MAX_ATTEMPTS`, and a code logs in once.
- A successful login resets that username's failure count. A lockout expires by itself; it also means someone who knows a username can lock that account out for the lockout period (a trade-off against online password guessing — the lock cannot be used to learn whether a username exists, since unknown names lock too).
- Customers on one mobile carrier's shared (NAT) address share a per-IP budget. If real users get `too_many_requests` on OTP, raise `RATE_LIMIT_OTP_REQUEST_PER_HOUR` rather than turning it off.
- **Client IP:** with `TRUST_PROXY_HEADERS=true` the IP is the **rightmost** entry of `X-Forwarded-For` (the one the single trusted reverse proxy appended), falling back to `X-Real-IP`; otherwise it is the TCP peer. Default: on outside production, **off in production** — so a production deploy behind a reverse proxy must set `TRUST_PROXY_HEADERS=true`, or all users share the proxy's bucket (the API logs a startup warning). Only one proxy hop is supported. See `docs/edge-cases.md` in the platform repo.
- Login also performs a dummy password hash comparison for an unknown username (or one with no password), so response time does not reveal which usernames exist.

### Session lifetime and audit log — implemented (`plan-security-hardening.md` phase 3)

- **Access-token life:** `JWT_ACCESS_TTL` (default 15m) for customers, `JWT_STAFF_ACCESS_TTL` (default 5m) for `staff`/`worker`/`admin`. A token's role and washing point are trusted until it expires (no DB check per request), so a demoted or removed staff member keeps access for at most that long. Clients refresh on 401 as before; the response's `access_token_expires_at` is authoritative.
- **Refresh rotation is atomic:** if the same refresh token is presented twice at once, exactly one request gets a new pair and the other gets 401 `invalid_refresh_token`. Presenting an already-revoked token is also 401 and is logged as `auth.refresh_reuse`; it does **not** revoke the user's other sessions (a revoked token may be stale from a logout, rotation or password change, so it is not proof of theft).
- **Audit events** are `slog` records with message `audit` and an `event` attribute, plus client `ip` and `request_id`: `auth.login`, `auth.login_failed` (with submitted `username` and error `code`, e.g. `login_locked`), `auth.otp_requested`, `auth.otp_request_failed`, `auth.otp_login`, `auth.otp_verify_failed` (phone masked to the last 4 digits), `auth.refresh_failed`, `auth.refresh_reuse`, `auth.password_changed`, `auth.password_change_failed`, `auth.passkey_login`, `auth.passkey_login_failed`, `auth.passkey_registered`, `auth.passkey_register_failed`, `auth.passkey_deleted`, `credentials.reset` (actor, target user, washing point). Failures log at WARN. Passwords, OTP codes and tokens are never logged.

### Passkeys — implemented

Customers can sign in with a passkey (WebAuthn, discoverable credential) instead of an SMS code; SMS login keeps working. All endpoints answer 404 `passkeys_disabled` unless the four `PASSKEY_*` settings are set.

| method | path | auth | notes |
|---|---|---|---|
| POST | `/auth/passkeys/login/options` | public | no body. 200 `{challenge_id, public_key}`; `public_key` is a WebAuthn `PublicKeyCredentialRequestOptions` in its JSON form (base64url). No phone number is asked. |
| POST | `/auth/passkeys/login/verify` | public | body `{challenge_id, credential}`; `credential` is the authenticator's `PublicKeyCredential` in JSON form. 200 token pair, same shape as OTP verify. 400 `passkey_challenge_invalid` (unknown, used or older than 5 minutes), `passkey_unknown` (deleted or never registered), `passkey_invalid` (origin, signature, user verification or sign-counter check failed); 403 `forbidden` if the account is no longer a `customer`. |
| POST | `/auth/passkeys/register/options` | customer | no body. 200 `{challenge_id, public_key}` (`PublicKeyCredentialCreationOptions`; existing passkeys are excluded). 409 `passkey_limit` at 10 passkeys. |
| POST | `/auth/passkeys/register/verify` | customer | body `{challenge_id, credential}`. 201 the new passkey. 400 `passkey_challenge_invalid`, `passkey_invalid`; 409 `passkey_exists`, `passkey_limit`. |
| GET | `/auth/passkeys` | customer | 200 array, oldest first: `{id, credential_id, platform, provider, created_at, last_used_at}`. `platform` is the creating client's `X-Client-Platform` bucket; `provider` (e.g. `iCloud Keychain`) and `last_used_at` are omitted when unknown or never used. |
| DELETE | `/auth/passkeys/{id}` | customer, own | 204. 404 `passkey_not_found`, also for another customer's passkey. Sessions already open stay valid; the key stays in the phone's password manager. |

A challenge is consumed by the first verify attempt, successful or not. User verification (face, fingerprint or device code) is required.

Outside `/api/v1`, public, for the passkey domain (`PASSKEY_RP_ID`): `GET /.well-known/apple-app-site-association` and `GET /.well-known/assetlinks.json`. That domain must serve both over HTTPS with no redirect.

## Users — implemented (Phase 3)

| method | path | role | notes |
|---|---|---|---|
| GET | `/me` | any authenticated | current user profile |
| PATCH | `/me` | any authenticated | body: `{name}`, required, 1-255 chars |

## Washing points — implemented (Phases 4 & 7)

| method | path | role | notes |
|---|---|---|---|
| GET | `/washing-points` | public | `{items: [...]}`, points with status `active` or `paused` (`pending_review` points are hidden; admins see them via `/admin/washing-points`), ordered by name |
| GET | `/washing-points/{id}` | public | detail; 404 `washing_point_not_found` |
| POST | `/washing-points` | admin | body: `{name, address, latitude, longitude, boxes_count?, open_time?, close_time?, owner_id?, status?, description?, amenities?}`. Defaults: `boxes_count=2`, `open_time="08:00"`, `close_time="20:00"`, `status="active"` (accepts any valid status if given, e.g. to create directly into `pending_review`). Admin-only (403 for staff) — creating a point directly bypasses the connection-request onboarding flow, so it's reserved for admin; staff go through `POST /connection-requests` + approval instead. Response includes a one-time `credentials` object — see "Washing point credentials" below. |
| PATCH | `/washing-points/{id}` | staff, admin | any subset of the create fields (`owner_id`/`description`/`amenities` included) plus `status` (`active`/`paused`/`pending_review`, 400 `invalid_status` otherwise); re-validates the resulting record (e.g. `close_time > open_time`). `owner_id: ""` clears it. Staff may only act on their own point (`User.washing_point_id`) — 404 `washing_point_not_found` for any other point, same as a nonexistent id. Admin has no such restriction. **`status` and `owner_id` are admin-only**: a staff body containing either field gets 403 `forbidden` and nothing is applied (otherwise a point's staff could approve it out of `pending_review` or reassign its owner). Staff may still edit name, address, coordinates, hours, `boxes_count`, `description`, `amenities`. |
| DELETE | `/washing-points/{id}` | staff, admin | sets `status=paused` (no row deletion); 204. Same own-point-only restriction on staff as PATCH. |
| GET | `/washing-points/{id}/availability` | public | query: `service_id` (uuid) or `service_ids` (comma-separated distinct uuids, max 8 — slots are sized for the SUM of the services' queue minutes), `date` (`YYYY-MM-DD`, interpreted as a calendar day in the business timezone, see below). Returns `{items: [{start, end, available_boxes}, ...]}`, RFC3339 timestamps (absolute instants — clients should convert to local time for display, not string-match), stepped every 15 minutes across that date's resolved schedule window(s) (see "Per-weekday schedule" below) — two disjoint windows on a day with a break, none on a closed day. A slot appears only if the service's `duration_minutes` fits before the window's close and at least one box is free (and open — see "Boxes" below) for the whole `[start, end)`; `available_boxes` lists which specific box numbers those are, so the client can offer a box choice rather than the server picking one. A box closed via `PATCH .../boxes/{boxId}` never appears in `available_boxes`, treated as booked for the whole day rather than changing the sweep-line algorithm itself. 400 `invalid_service_id`/`invalid_date`; 400 `service_not_at_washing_point` if the service belongs to a different washing point; 404 if the washing point or service doesn't exist. Algorithm: `internal/queue/availability.go` (`ComputeAvailableSlotsWithBoxes`/`ComputeAvailableSlotsForDay`, unit tested in `availability_test.go`). |

Scheduling has no per-point timezone field yet (single washing point, single market) — schedule rows' `open_time`/`close_time`/`break_start`/`break_end` are `HH:MM` strings interpreted in a fixed `Asia/Dushanbe` (UTC+5, no DST) constant (`businessLocation` in `internal/queue/handler.go`), matching the app's current market (Tajikistan). All `queue`/`availability` timestamps on the wire are still real RFC3339 instants (Postgres `timestamptz`), just anchored to that timezone rather than UTC when derived from a schedule row. Revisit (per-point timezone field) when scaling to multiple points/regions.

### Per-weekday schedule — implemented (`docs/PLAN_WEB_APPS.md` phase 5)

As of phase 5, `GET .../availability` and `POST /queue`'s operating-hours
check read **only** `internal/schedule`'s per-weekday rows — the legacy
`open_time`/`close_time` fields on `WashingPoint` itself (still present on
the `POST`/`PATCH /washing-points` bodies above, unchanged) are no longer
consulted by any booking logic; they're kept only as the initial values a
newly created point's schedule is seeded from (see below), and are
otherwise informational. Editing them via `PATCH /washing-points/{id}`
does **not** change the schedule — use `PUT .../schedule` for that. Every
washing point created via `POST /washing-points` or connection-request
approval is automatically seeded with a bookable default (every day,
`open_time`–`close_time` from the create body, no break) so it's never
left unbookable; a washing point with genuinely zero schedule rows (should
never happen through normal use) is treated as closed every day, not as
falling back to any default hours.

| method | path | role | notes |
|---|---|---|---|
| GET | `/washing-points/{id}/schedule` | public | `{items: [...]}`, exactly 7 rows ordered by `weekday` (`0`=Monday..`6`=Sunday) |
| PUT | `/washing-points/{id}/schedule` | staff, admin | body: `{items: [{weekday, is_open, open_time?, close_time?, break_start?, break_end?}, ...]}`, exactly 7 rows, one per weekday, atomically replacing the full week (not a per-row upsert). `open_time`/`close_time` required when `is_open` is `true`; `break_start`/`break_end` are optional but must both be present or both absent, and must fall within `open_time`–`close_time`. Staff may only replace their own point's schedule — 404 `washing_point_not_found` otherwise, same as every other staff-gated resource. |

Schedule row shape:
```json
{"weekday": 0, "is_open": true, "open_time": "08:00", "close_time": "20:00", "break_start": null, "break_end": null}
```
`break_start`/`break_end` (and `open_time`/`close_time` on a closed day) are
omitted from the JSON body when unset, rather than sent as `null`.

Validation errors: 400 `invalid_schedule` (not exactly 7 rows),
`invalid_weekday` (outside 0–6), `duplicate_weekday`, `invalid_hours`
(missing/malformed/inverted `open_time`/`close_time` on an open day),
`invalid_break` (only one of `break_start`/`break_end` set, malformed,
inverted, or outside `open_time`–`close_time`).

Validation errors: `invalid_name`, `invalid_address`, `invalid_latitude` (±90), `invalid_longitude` (±180), `invalid_boxes_count` (1–100), `invalid_open_time`/`invalid_close_time` (`HH:MM` 24h), `invalid_hours` (`close_time` must be after `open_time`), `invalid_owner_id` (uuid parse), `invalid_status` — all 400.

Response (`GET`/`POST`/`PATCH /washing-points...`): `owner_id`, `description` and `amenities` are omitted from the JSON body when unset (`null`/empty), rather than sent as `null`/`[]`.

### Washing point credentials — implemented

Every washing point gets a `staff` and a `worker` login (`internal/user`'s
`ProvisionPointAccounts`), created atomically with the point row (whichever
of `POST /washing-points` or connection-request approval created it) —
customers use phone+OTP, but staff/worker/admin all authenticate via
`POST /auth/login`, so a new point needs accounts to actually be usable by
anyone. Username is derived from the point's name (lowercased, ASCII,
hyphenated; a numeric `-2`/`-3`/... suffix on collision — checked
network-wide, not just within that point); the worker account's username
is the same base plus `-worker`. Password is a random 16-character string
(no `0/O/1/l/I`, chosen to be readable off a screen).

Both `POST /washing-points` and the connection-request approval response
(`PATCH /connection-requests/{id}` with `status: "approved"`, see below)
include a one-time `credentials` object:
```json
{"credentials": {
  "staff":  {"username": "pegasus-detailing", "password": "..."},
  "worker": {"username": "pegasus-detailing-worker", "password": "..."}
}}
```
This is the **only** moment either password is ever visible in plaintext —
only the bcrypt hash is stored, and no endpoint anywhere returns it again.
If it's lost, use the reset endpoint below to issue a new one.

| method | path | role | notes |
|---|---|---|---|
| GET | `/washing-points/{id}/credentials` | staff, admin | `{staff: {username} \| null, worker: {username} \| null, display: {username} \| null}` — a role the point has no account for is `null` (not a 404), so a client can offer to create it. Usernames only, no passwords, for display (q-wash-admin's edit-point drawer, q-wash-cabinet's "Безопасность" tab). Staff may only read their own point's — 404 `washing_point_not_found` for any other, same as `PATCH`/`DELETE /washing-points/{id}`; admin has no such restriction. Never public, unlike `GET .../photos`/`.../schedule`. |
| POST | `/washing-points/{id}/credentials/{role}` | staff, admin | `{role}` is `staff`, `worker` or `display`. Creates the login a point is missing (a point that predates auto-provisioning; the `display` login is never auto-provisioned). Username is derived like at creation. 201 `{username, password}` once, same one-time-visibility as creation. 409 `credentials_exist` if the account is already there (use reset), 400 `invalid_role`. Same own-point-only restriction on staff as the `GET` above. |
| POST | `/washing-points/{id}/credentials/{role}/reset` | staff, admin | `{role}` is `staff`, `worker` or `display`. Resetting the caller's **own** account needs body `{current_password}`, else 403 `current_password_required`. Regenerates that account's password and revokes all of its existing refresh tokens (any active session must log in again with the new password). Returns `{username, password}` once, same shape/one-time-visibility as creation. Same own-point-only restriction on staff as the `GET` above. 400 `invalid_role` for any other `{role}`; 404 `user_not_found` if the point has no such account (create it with the `POST` above). For a logged-in account changing its *own* password (knows the current one), see `PATCH /auth/password` in the Auth section above instead — this endpoint is for a forgotten password or an admin taking action on someone else's account. |

### Boxes — implemented (`docs/PLAN_WEB_APPS.md` phase 6)

Backs the cabinet app's "Боксы" tab. `WashingPoint.boxes_count` stays the
capacity number `GET .../availability`/`POST /queue` validate `box_number`
against; a `Box` row is metadata (a display `label`) plus an `is_open` flag
layered on top of one of those numbered slots — closing one drops it out of
`available_boxes` (see above) without lowering `boxes_count` itself. Every
washing point created via `POST /washing-points` or connection-request
approval is automatically seeded with `boxes_count` open boxes, numbered
`1..boxes_count`, same "never left with nothing to list" reasoning as the
schedule auto-seed above.

| method | path | role | notes |
|---|---|---|---|
| GET | `/washing-points/{id}/boxes` | public | `{items: [...]}`, ordered by `number` |
| POST | `/washing-points/{id}/boxes` | staff, admin | body: `{label?}`. `number` is always server-assigned (one past the current highest for that point, `1` if none) — never client-chosen, so there's no way to open a gap or collide. Starts `is_open: true`. |
| PATCH | `/washing-points/{id}/boxes/{boxId}` | staff, admin | body: `{label?, is_open?}`. `number` can't be changed after creation. |
| DELETE | `/washing-points/{id}/boxes/{boxId}` | staff, admin | 204, hard delete. Does **not** change `boxes_count` — that's a separate field on the washing point itself (`PATCH /washing-points/{id}`), so deleting a box doesn't silently shrink capacity or vice versa. |

Staff may only act on their own washing point — 404
`washing_point_not_found`/`box_not_found` for another point's boxes or a
nonexistent id, same ownership-hiding pattern as photos/schedule; a box id
addressed through a different point's URL prefix than the one it actually
belongs to also 404s. Validation errors: 400 `invalid_label` (>255 chars).

Box response:
```json
{"id": "...", "number": 1, "label": "Detailing lift", "is_open": true}
```
`label` is omitted from the JSON body when unset, rather than sent as `null`.

`POST /queue`'s `box_number` is additionally checked against the matching
`Box` row (if one exists) as of this phase: 409 `box_closed` if it's closed.
A `box_number` with no matching row at all (e.g. an older point never
backfilled) fails open — not rejected on that basis.

## Photos — implemented (`docs/PLAN_WEB_APPS.md` phase 4)

Backs the cabinet app's "photos & description" tab. Files are stored via
`internal/platform/storage.Storage` — the only implementation today is a
dev-only `LocalDisk` (writes to `UPLOADS_DIR`, served back at
`UPLOADS_BASE_URL`, default `/uploads`; not multi-instance safe), swappable
for S3/GCS later with no change to any caller.

| method | path | role | notes |
|---|---|---|---|
| GET | `/washing-points/{id}/photos` | public | `{items: [...]}`, ordered by `sort_order` then `created_at` |
| POST | `/washing-points/{id}/photos` | staff, admin | `multipart/form-data`: a `file` field (required, ≤10MB) and an optional `is_cover` field (`"true"` to request cover status). The uploaded bytes are content-sniffed server-side (never trusting the client's declared content type or filename extension) and only JPEG/PNG/GIF/WebP are accepted — `image/svg+xml` is deliberately rejected, since an SVG can embed `<script>` and would be a stored-XSS vector if served back as-is. The first photo for a point is always the cover regardless of `is_cover`; a later `is_cover: true` unsets any existing cover first, so exactly one stays true. |
| PATCH | `/washing-points/{id}/photos/{photoId}` | staff, admin | body: `{is_cover?, sort_order?}`. `is_cover: true` promotes it (unsetting the previous cover); there's no way to unset the sole cover directly — promote another one instead. |
| DELETE | `/washing-points/{id}/photos/{photoId}` | staff, admin | 204. The underlying file is best-effort deleted (a storage error there doesn't fail the request — the DB row is the source of truth). If the deleted photo was the cover and others remain, the oldest remaining one is auto-promoted. |

Staff may only act on their own washing point (`User.washing_point_id`) —
404 `washing_point_not_found`/`photo_not_found` for another point's photos
or a nonexistent id, same ownership-hiding pattern as every other
staff-gated resource; a photo id addressed through a *different* point's
URL prefix than the one it actually belongs to also 404s. Validation
errors: 400 `invalid_file` (missing/unparseable `file` field),
`invalid_content_type` (not one of the four accepted image types),
`invalid_sort_order` (negative); 413 `file_too_large` (>10MB).

Photo response:
```json
{"id": "...", "url": "/uploads/...", "is_cover": true, "sort_order": 0}
```

### Booking photos (worker app)

Photos a technician attaches to one booking while it is being washed. Same storage, content
sniffing and 10MB limit as the gallery above.

| method | path | role | notes |
|---|---|---|---|
| GET | `/queue/{id}/photos` | staff, worker, admin | `{items: [{id, url}]}`, oldest first |
| POST | `/queue/{id}/photos` | staff, worker, admin | `multipart/form-data` with a `file` field. 409 `booking_not_washing` unless the booking's status is `washing`; 409 `photo_limit_reached` at 10 photos per booking |
| DELETE | `/queue/{id}/photos/{photoId}` | staff, worker, admin | 204; file best-effort deleted. 404 `photo_not_found` if the photo belongs to another booking |

Staff/worker act only on bookings of their own washing point (404 `queue_not_found` otherwise); rows
are deleted with the booking (`ON DELETE CASCADE`).

## Services — implemented (Phase 5)

| method | path | role | notes |
|---|---|---|---|
| GET | `/washing-points/{id}/services` | public | `{items: [...]}`, each with nested `price_options` |
| GET | `/services/{id}` | public | detail; 404 `service_not_found` |
| POST | `/washing-points/{id}/services` | staff, admin | body: `{name, description?, duration_minutes, queue_minutes?, picture_url?, price_options: [{name, price_cents, is_default?}, ...]}`. `queue_minutes` (optional, > 0, else 400 `invalid_queue_minutes`) is how long a booking blocks a box; unset = `duration_minutes`. `price_options` non-empty is required; if none is marked `is_default`, the first is auto-promoted; more than one marked default is 400 `multiple_default_price_options`. |
| PATCH | `/services/{id}` | staff, admin | partial update of the service's own fields (not price options); `queue_minutes: 0` clears the override |
| DELETE | `/services/{id}` | staff, admin | sets `is_active=false`; 204 |
| POST | `/services/{id}/price-options` | staff, admin | body: `{name, price_cents, is_default?}`. If `is_default: true`, any existing default for that service is unset first. |
| PATCH | `/price-options/{id}` | staff, admin | partial update. Explicitly setting `is_default: false` on the current sole default is rejected — 400 `cannot_unset_default`; mark another one default instead. |
| DELETE | `/price-options/{id}` | staff, admin | 409 `last_price_option` if it's the service's only option; 409 `price_option_in_use` if any `queue` row references it. If the deleted option was the default and others remain, the oldest remaining one is auto-promoted to default. |

Every row above is also scoped to the caller's own washing point for staff
(resolved from the service, or the price option's parent service, back to
its `washing_point_id`) — 404 `service_not_found`/`price_option_not_found`
for another point's resource, same as a nonexistent id. Admin has no such
restriction.

Validation errors mirror washing points' style: `invalid_name`, `invalid_duration`, `invalid_description` (>2000 chars), `invalid_picture_url` (>500 chars), `price_options_required`, `invalid_price_option_name`, `invalid_price_cents` (0–100000000) — all 400. `duration_minutes` and `queue_minutes` are at most 1440.

## Cars — implemented (Phase 6)

| method | path | role | notes |
|---|---|---|---|
| GET | `/me/cars` | any authenticated | `{items: [...]}`, only the caller's own cars |
| POST | `/me/cars` | any authenticated | body: `{name}` |
| PATCH | `/cars/{id}` | owner | body: `{name}`; ownership enforced — a non-owner (or nonexistent id) both 404 `car_not_found`, never 403, so existence isn't leaked |
| DELETE | `/cars/{id}` | owner | 409 `car_in_use` if any `queue` row references it; otherwise a real row delete (cars have no `is_active` field) |

## Queue — implemented (Phases 8 & 9; pause/resume, broadened cancel, live-boxes, date filter added `docs/PLAN_WEB_APPS.md` phase 7; lobby-display board added phase 8)

Two role groups gate this section, not one: `requireStaff` (staff, admin
only — the network-wide board and, implicitly, everything management-side
elsewhere in this doc) and `requireQueueOps` (staff, **worker**, admin —
the per-point live surface a shift technician actually needs: the board,
status, pause/resume, and live-boxes). A `worker` account can do
everything marked `staff, worker, admin` below and nothing marked plainly
`staff, admin`.

| method | path | role | notes |
|---|---|---|---|
| GET | `/queue` | staff, admin | network-wide counterpart to `GET /washing-points/{id}/queue` — same live-board shape (`queue`/`waiting`/`washing` bookings), but not scoped to a path-level `{id}`, and **not** date-filtered (unlike the per-point endpoint below). `admin` may pass `?washing_point_id=` to scope it or omit it for every point at once; `staff` are always forced to their own `washing_point_id` regardless of the query param — `worker` cannot reach this endpoint at all (not in `requireStaff`). 400 `invalid_washing_point_id` for a malformed uuid. |
| POST | `/queue` | any authenticated | body: `{car_id, items: [{service_id, price_option_id}, ...], box_number?, scheduled_start_at, notes?}` (1–8 distinct services of one washing point; the booking blocks the box for the sum of their queue minutes; the legacy single `service_id` + `price_option_id` pair is still accepted and means one item). Responses carry `items` too; `service_id`/`price_option_id` mirror the first one. `box_number` is optional: omitted (or `0`), the server picks the box — among the open boxes free for the whole booking, the one that leaves the least idle time before plus after it (gap to the neighbouring bookings in that box, or to the operating window's edge; lowest number on a tie) — and returns it. A value in `1..boxes_count` (see `available_boxes`) is still validated and used as given, which older app versions rely on. No box free gives 409 `slot_unavailable`. `scheduled_start_at` is RFC3339 and must be in the future. `washing_point_id` is *not* in the body — derived from `service_id`. Not role-restricted to "customer": any authenticated user (including staff) can book for themselves, matching how cars are ownership- not role-scoped. A user may have at most one active (`pending`/`queue`/`waiting`/`washing`) booking of their own at a time — 409 `active_booking_exists` otherwise; cancel or wait for it to complete first. Staff-entered manual bookings do not count. |
| GET | `/queue/{id}` | owner, staff, admin | detail; anyone else 404s `queue_not_found` (never 403 — doesn't confirm the id exists). For staff, "anyone else" includes another washing point's staff — scoped to the booking's own point, same as every other staff-gated queue endpoint below. |
| GET | `/queue/{id}/events` | owner | `text/event-stream`. Pushes the booking (same shape as `GET /queue/{id}`) immediately, then again whenever anything changes for its washing point (a booking created/canceled/advanced there), until the booking reaches `ready`/`canceled` or the client disconnects. A `: ping` comment is sent every 25s to keep the connection alive through proxies. Same ownership rule as `GET /queue/{id}` (404, not 403, for a non-owner). |
| PATCH | `/queue/{id}/cancel` | owner, **staff, worker, admin** | only while status is `pending`/`queue`/`waiting`; 409 `cannot_cancel` otherwise, including re-canceling. As of phase 7, not owner-only any more — staff/worker/admin at the booking's own washing point may also cancel it (the worker app's "Снять" no-show action), scoped the same way every other staff-gated queue endpoint is (404 `queue_not_found`, not 403, for a different point's staff). |
| PATCH | `/queue/{id}/confirm` | staff, admin | Confirms a `pending` booking (online booking at a point with `require_confirmation`) → `queue`; pushes the customer `booking_confirmed`. Own point only (404 `queue_not_found` otherwise); 409 `not_pending` for any other status, 409 `status_changed` if it changed concurrently. |
| PATCH | `/queue/{id}/reject` | staff, admin | Same access/errors; cancels a `pending` booking (status `canceled`, slot freed) and pushes `booking_rejected`. |
| PATCH | `/queue/{id}/status` | staff, worker, admin | body: `{status}`, one of `queue`/`waiting`/`washing`/`ready`/`no_show` (never `canceled` — that's `/cancel`; 400 `invalid_status` otherwise). Forward one step at a time, plus `no_show` from `queue`/`waiting`, plus `queue` to restore a `no_show`/`canceled` booking (409 `slot_unavailable` if its slot was taken, 409 `active_booking_exists` if the customer has another active booking). 409 `invalid_status_transition` on anything else, including any move from `ready`. 409 `status_changed` if the booking was changed by someone else between the read and the write (e.g. a customer cancel racing a worker's start): reload and retry — the same applies to `/cancel`, `/pause` and `/resume`. Scoped to the caller's own washing point — 404 `queue_not_found` otherwise. |
| PATCH | `/queue/{id}/pause` | staff, worker, admin | toggles `paused_at` to now, without moving `status`. Only while `status = washing` — 409 `cannot_pause` if not washing or already paused. Same own-point scoping as `/status`. |
| PATCH | `/queue/{id}/resume` | staff, worker, admin | clears `paused_at`. Only while `status = washing` **and** currently paused — 409 `cannot_resume` otherwise. Same own-point scoping as `/status`. |
| GET | `/washing-points/{id}/queue` | staff, worker, admin | live board: bookings with status `queue`/`waiting`/`washing`, ordered by `scheduled_start_at`, **further scoped to one calendar day** as of phase 7 (`?date=YYYY-MM-DD`, defaulting to today in the business timezone when omitted — this narrowed the default from "every live booking regardless of date" to "today's"; no shipped app called this endpoint before phase 7, so nothing regressed). 400 `invalid_date` for a malformed value. A distinct, display-oriented shape (not the full `Booking` object) — see below. Scoped to the caller's own washing point — 404 `washing_point_not_found` for another point. |
| GET | `/washing-points/{id}/queue/day` | staff, worker, admin | cabinet "Очередь" day view: every booking that calendar day (`?date=YYYY-MM-DD`, default today), **all statuses** (incl. `ready`/`canceled`/`no_show`), with full staff-only detail — `ticket`, `car_name`, `plate`, `client_name`, `client_phone`, `service_name`, `price_option_name`, `price_cents`, `source`, `is_overflow`. `client_name` is omitted unless the client booked at this point through the app or QR, or never signed in and was first booked here. Includes overflow rows (see `queue/manual`). Own point only (404 `washing_point_not_found`). |
| POST | `/washing-points/{id}/queue/manual` | staff, worker, admin | "Добавить вручную": book a walk-in. Body `{items: [{service_id, price_option_id}, ...] (or the legacy single `service_id` + `price_option_id`), box_number, scheduled_start_at, client_phone (the only required client field), car_name?, plate?, client_name?}`. `client_phone` may omit the country code — normalized to E.164, bare local numbers get `+992`. Finds-or-creates the client as a `customer` by phone; if `car_name`/`plate` is given, their car matching both is reused (never renamed or re-plated), else a new one is created; otherwise the booking has no car (`car_id` = zero UUID). The start must be within the last 24 hours or the next 60 days (400 `invalid_scheduled_start_at`). Manual bookings do not take the client's one-active-booking slot; a client with an active booking **at this point** gets 409 `active_booking_exists`. Status `queue`, `source: manual`. 409 `slot_unavailable` / `active_booking_exists` / `phone_not_customer`; also `outside_operating_hours`, `box_closed`, `invalid_price_option`. Returns the day-item shape. **Overflow:** `overflow: true` books into the point's virtual out-of-queue box instead (`box_number` ignored, stored as `0`, `is_overflow: true`, ticket prefix `O-`): no box/capacity/overlap check, so `scheduled_start_at` is only the client's expected arrival (still must fall inside operating hours; the same per-point active-booking check applies). Overflow bookings are invisible to customers: never in `availability`, `cars_ahead`, `boxes/live`, `board`, or the network `GET /queue`; they do appear in `queue/day`, the point's `queue` list and reports (cars/revenue, not box utilization). Status flow (`waiting` → `washing` → `ready`, pause/resume, photos) works in place via the usual endpoints; there is no move-to-box. |
| GET | `/washing-points/{id}/queue/overflow-slots` | staff, worker, admin | slot picker for an overflow booking: `service_id`/`service_ids` and `date` as in `availability`, but **every** slot of the day's operating windows is returned, taken or not (`available_boxes` is always `[]`). Own point only. |
| GET | `/washing-points/{id}/boxes/live` | staff, worker, admin | the worker app's box-cards screen: each of the point's boxes (see "Boxes" above) joined with whichever booking currently occupies it (`current`, `status=washing`) or, if free, the earliest still-upcoming one assigned to that box number (`next`) — unlike the board above, **not** date-filtered, since "what's happening right now" can span midnight. Scoped to the caller's own washing point — 404 `washing_point_not_found` for another point. |
| GET | `/washing-points/{id}/board` | staff, admin, display | `docs/PLAN_WEB_APPS.md` phase 8 — the lobby-display kiosk's one summary endpoint. **Not** in `requireQueueOps` — `worker` cannot reach this one. The kiosk logs in with the point's `display` account, which can call only this endpoint, its `/events` stream, `GET /me` and `POST /auth/logout`; every other authenticated route answers it 403. Boxes joined with today's currently-washing booking (`current`, `nil` = free) plus a flat, `scheduled_start_at`-ordered waiting list (`queue`/`waiting` bookings) across every box for the rest of today — date-filtered same as the queue board above, unlike `boxes/live`. No ticket-number field exists anywhere in the data model (see "Open assumptions" in `PLAN_WEB_APPS.md`); customer identity is `car_name` + `customer_phone_last4`, same convention as the other board endpoints, decided with the user for this endpoint even though it's the one screen visible to a room of other customers. Scoped to the caller's own washing point — 404 `washing_point_not_found` for another point. |
| GET | `/washing-points/{id}/board/events` | staff, admin | Phase D (`q-wash-display/PLAN.md`) — `text/event-stream` push variant of the board above, same response shape, same role gate. Pushes an initial snapshot immediately, then again whenever anything changes for this washing point: a booking created/canceled/status-advanced/paused/resumed (reuses the same event-bus publishes `/queue/{id}/events` already relies on), or a box opened/closed via `PATCH /washing-points/{id}/boxes/{boxId}` (a new publish call site added alongside this endpoint — box open/close never published before). A `: ping` comment is sent every 25s, same as `/queue/{id}/events`. Native browser `EventSource` cannot attach the `Authorization` header this route requires, same as every other route — a web client needs a `fetch()` + stream reader instead (see `q-wash-shared`). |
| GET | `/washing-points/{id}/reports` | staff, admin | `docs/PLAN_WEB_APPS.md` phase 10 — the cabinet "Отчёты" tab. `?period=today\|week\|month` (default `today`; 400 `invalid_period` for anything else). `today` is the calendar day, `week` the trailing 7 calendar days including today, `month` is month-to-date (the 1st through today, not a full calendar month) — all in the business timezone. Revenue/cars/avg-receipt/box-utilization, each compared against the immediately-preceding period of the same length (`*_delta_pct`/`_delta`/`_delta_pp`, `null` when there's no prior-period data to compare against, e.g. a brand-new point). Only `status = ready` bookings count as revenue — `queue`/`waiting`/`washing`/`canceled` bookings in the period are invisible to this endpoint. Box-utilization is booked-minutes ÷ (currently-open box count × the point's open/close hours × days in the period) — an approximation, since box open/closed state isn't tracked historically, only its current value. Scoped to the caller's own washing point — 404 `washing_point_not_found` for another point. |
| GET | `/me/queue` | any authenticated | paginated (`?page=&page_size=`, see Conventions below), all statuses, most-recently-scheduled first. Only the caller's own bookings — no role can see another user's history through this endpoint. |

Create validation errors (400 unless noted): `invalid_car_id`/`invalid_service_id`/`invalid_price_option_id` (uuid parse), `invalid_box_number` (outside `1..boxes_count`), `invalid_scheduled_start_at` (not RFC3339, or not in the future), `invalid_notes` (>2000 chars), `service_inactive`/`washing_point_inactive`, `invalid_price_option` (doesn't belong to the service), `outside_operating_hours` (as of phase 5, checked against the requested date's resolved per-weekday schedule window — see "Per-weekday schedule" above — not the legacy flat columns; a closed day or a request straddling a break both hit this code), 404 `car_not_found` (not owned or doesn't exist) / `service_not_found` / `washing_point_not_found`, 409 `slot_unavailable` (the requested box isn't free for some instant in the requested interval) / `box_closed` (the requested box exists and is closed, see "Boxes" above) / `active_booking_exists` (the caller already has a `queue`/`waiting`/`washing` booking, at this or any other washing point).

Booking response:
```json
{
  "id": "...", "status": "queue", "user_id": "...", "car_id": "...",
  "service_id": "...", "price_option_id": "...", "washing_point_id": "...",
  "box_number": 1, "scheduled_start_at": "...", "scheduled_end_at": "...",
  "notes": null, "canceled_at": null, "paused_at": null, "created_at": "...", "cars_ahead": 0
}
```
`cars_ahead` is the count of other bookings at the same washing point with
status `queue`/`waiting`/`washing` and an earlier `scheduled_start_at` —
enough for a "N cars ahead of you" UI without exposing whose bookings they
are. It's `0` once the booking itself reaches `ready`/`canceled`.
`paused_at` is omitted from the JSON body when unset, rather than sent as
`null`; only ever set while `status = washing`.

Race safety for `POST /queue`: the create transaction takes a row lock (`SELECT ... FOR UPDATE`) on the washing point for its duration, so two concurrent booking attempts for the same washing point are fully serialized — the second transaction only proceeds (and re-reads busy bookings for the requested box) after the first commits. The DB's `EXCLUDE` constraint on `queue` (see DATA_MODEL.md) is a last-resort backstop translated into the same `slot_unavailable` 409 if it ever fires despite the lock. The one-active-booking-per-user rule has its own DB-level backstop the same way: a partial `UNIQUE` index (`queue_one_active_booking_per_user`, see DATA_MODEL.md) catches the race the row lock doesn't cover — two of the *same* user's requests landing concurrently for *different* washing points — translated into the same `active_booking_exists` 409.

Queue board response (`GET /washing-points/{id}/queue`) — a separate, display-oriented shape, not the `Booking` object above. Built for a shared/public-facing screen (e.g. `pegasus-board`), so it deliberately omits `user_id`/`car_id`/full booking detail and never exposes a full phone number:
```json
{
  "id": "...", "status": "washing", "box_number": 1,
  "scheduled_start_at": "...", "scheduled_end_at": "...", "paused_at": null,
  "customer_phone_last4": "0003", "car_name": "Demo Car"
}
```
`customer_phone_last4` and `car_name` are batch-fetched (not per-row queries) from the booking's `user_id`/`car_id`. `paused_at` is omitted when unset, same as the booking response above.

Live-boxes response (`GET /washing-points/{id}/boxes/live`):
```json
{
  "items": [
    {"number": 1, "label": null, "is_open": true, "current": {
      "id": "...", "status": "washing", "service_name": "Full wash",
      "scheduled_start_at": "...", "scheduled_end_at": "...", "paused_at": null,
      "customer_phone_last4": "0003", "car_name": "Demo Car"
    }},
    {"number": 2, "label": null, "is_open": true}
  ]
}
```
A box with neither an occupying booking nor an upcoming one (like box 2
above) has neither `current` nor `next` in its item. `service_name`/
`customer_phone_last4`/`car_name` are batch-fetched the same way the queue
board's are.

Display-board response (`GET /washing-points/{id}/board`):
```json
{
  "boxes_active": 1, "boxes_total": 3,
  "boxes": [
    {"number": 1, "is_open": true, "current": {
      "status": "washing", "service_name": "Full wash",
      "scheduled_start_at": "...", "scheduled_end_at": "...", "paused_at": null,
      "customer_phone_last4": "0003", "car_name": "Demo Car"
    }},
    {"number": 2, "label": "Детейлинг · подъёмник", "is_open": true},
    {"number": 3, "label": "Ручная мойка", "is_open": true}
  ],
  "waiting": [
    {"id": "...", "status": "queue", "box_number": 2, "service_name": "Express wash",
     "scheduled_start_at": "...", "customer_phone_last4": "0004", "car_name": "Demo Car 2"}
  ]
}
```
`boxes_active`/`boxes_total` back the header's "в работе N из M боксов"
stat — `boxes_active` counts boxes with a `current` booking (regardless of
`is_open`, since a box already mid-wash when closed should still count as
active), `boxes_total` is every box regardless of open/closed state.
`waiting`'s items have no `next`/`current` box concept of their own — it's
a flat, cross-box list, unlike `boxes/live`'s per-box `next`. No average
wait time — nothing in the API computes one (deferred, see
`PLAN_WEB_APPS.md`'s "Open assumptions").

Reports response (`GET /washing-points/{id}/reports?period=week`):
```json
{
  "period": "week", "range_label": "19 – 25 сентября 2026",
  "kpis": {
    "revenue_cents": 1234500, "revenue_delta_pct": 12,
    "cars": 87, "cars_delta": 9,
    "avg_receipt_cents": 14189, "avg_receipt_delta_pct": 2,
    "box_utilization_pct": 68, "box_utilization_delta_pp": -1
  },
  "bars": [
    {"timestamp": "2026-09-19T00:00:00+05:00", "revenue_cents": 145000, "highlighted": false},
    {"timestamp": "2026-09-25T00:00:00+05:00", "revenue_cents": 198000, "highlighted": true}
  ],
  "services": [
    {"service_id": "...", "name": "Ароматическая мойка", "count": 12, "revenue_cents": 153600, "share_pct": 18}
  ],
  "boxes": [
    {"number": 1, "label": "Бокс 1", "cars": 34, "revenue_cents": 462000, "load_pct": 78}
  ]
}
```
Every `*_delta*` field is `null`, not `0`, when the immediately-preceding
period of the same length has no data to compare against — a real "no
signal yet", not a misleading flat 0%. `bars` is one entry per hour for
`period=today` (bounded to the point's open/close hours' actual clock
range, but always 24 entries — hours outside it are just `0`) or one per
calendar day otherwise; `timestamp` is each bucket's start, RFC3339 in the
business timezone — the frontend formats its own hour/weekday/day-of-month
label from it, same convention `q-wash-cabinet`'s QR code page already
uses for `scans_by_day`. `services`/`boxes` are sorted by
`revenue_cents` descending / by box `number` respectively, and only
include `status = ready` bookings.

## Admin — implemented (`docs/PLAN_WEB_APPS.md` phase 3)

Admin-only, same reasoning as the owners/connection-requests section below —
this is the network-wide admin app's own surface, not something staff at a
single point have any use for.

| method | path | role | notes |
|---|---|---|---|
| GET | `/admin/washing-points` | admin | `{items: [...]}`, ordered by name (same order as the public list). Richer than the public `GET /washing-points`: adds `owner_id`/`owner_name`, `services_count` (active services only, batch-counted), `accounts_count` (staff/worker login accounts scoped to the point, batch-counted), and `cover_url` (the point's cover photo, batch-fetched same way; omitted when the point has no photos yet). `services_count` and `boxes_count` are two different numbers — `boxes_count` is the point's box *capacity*, not a count of `Box` rows (the `Box` entity doesn't exist yet, `docs/PLAN_WEB_APPS.md` phase 6). |
| GET | `/admin/stats` | admin | network-wide dashboard numbers: `{points_total, points_active, points_added_30d, bookings_today, canceled_today, bookings_yesterday, average_utilization, average_utilization_yesterday}` (the `*_yesterday` pair is the same two numbers for the previous calendar day, using the points' current opening hours; `points_added_30d` = points created in the last 30 days — all three exist so q-wash-admin can show delta chips without extra requests). "Today" is a calendar day in the `Asia/Dushanbe` business timezone (same constant `GET /washing-points/{id}/availability` uses). `average_utilization` is booked box-minutes today ÷ available box-minutes today (`boxes_count × open-hours`, summed over active points only) — a coarse ratio (0–1, can slightly exceed 1 if a booking straddles the day boundary and both halves land in the same day's window) until per-weekday schedules and per-box open/closed state (phases 5/6) make it exact. |
| GET | `/admin/settings` | admin | the platform rules edited in the admin "Настройки" screen: `{booking_horizon_days, no_show_auto_cancel_min, client_cancel_cutoff_min, sms_confirmation, new_point_moderation, updated_at}`. Defaults keep the pre-settings behavior: horizon 7 days, no-show sweep off (0), cancel cutoff off (0), SMS ticket off, moderation on. |
| PATCH | `/admin/settings` | admin | partial update of any of the above; ranges: horizon 1–60, `no_show_auto_cancel_min` 0–240, `client_cancel_cutoff_min` 0–1440 (0 = off) → 400 `invalid_<field>`; an empty body → 400 `empty_update`. Applies at once (read per use). **Effects:** `booking_horizon_days` — `POST /queue` (customer bookings only) is rejected with 400 `too_far_ahead` when the start is after the end of the day N days from today (Asia/Dushanbe); staff manual bookings are not limited. `client_cancel_cutoff_min` — a *customer* canceling their own `pending`/`queue` booking less than N minutes before its start gets 409 `cancel_too_late`; staff/worker/admin and customers already marked `waiting` (arrived) are never blocked. `no_show_auto_cancel_min` — a background sweep (every minute) moves app/QR bookings still in `queue` (never marked arrived) to `no_show` N minutes after their scheduled start; walk-ins, overflow and `pending` bookings are skipped, and staff can restore a no-show as usual. `sms_confirmation` — when on, a customer booking that settles in the queue (created without confirmation, or confirmed by staff) sends one SMS ticket (`notifications.kind = ticket_sms`, best-effort; free-text SMS must be allowed by the SMS provider account). `new_point_moderation` — when off, a point created by approving a connection request is `active` at once instead of `pending_review`. |
| GET | `/admin/analytics?period=today\|7\|30` | admin | operations analytics for the admin "Аналитика" screen: `{period, from, to, current, previous, series, top_points}`. `current`/`previous` (the window of the same length right before) each hold `{bookings, canceled, revenue_cents, new_customers, cancel_share}`. Bookings are counted by scheduled start, `canceled` = canceled + no-show. Revenue = price of every service on `ready` bookings at the price options' *current* price (no price snapshot is stored). `series` = bookings per bucket (today: 2h buckets 08–22, edges absorb out-of-hours; 7: per day; 30: four 7-day weeks + last two days); `top_points` = up to 5 points by revenue. Invalid `period` → 400 `invalid_period`. |
| GET | `/admin/analytics/platform?period=today\|7\|30` | admin | platform usage for the admin "Аналитика → Платформа" view: `{period, kpis, series, health, washes, devices, versions, channels}`. `kpis`: customers total/new/active (a customer is active with a non-canceled booking in the window) and staff/worker accounts total/active (logged in during the window), plus the previous window for deltas. `washes`: per non-pending point the last staff/worker login, role and platform of the latest tracked login, `sessions_7d`, `active_days_7d`, `bookings_7d` and `health` (`ok` login ≤3 days ago, `warn` 3–7, `bad` older/never). `devices`/`versions`: customers' latest tracked login (see *Client headers* below). `channels`: bookings by `source`. Same `invalid_period` 400. |

`GET /queue` (see the Queue section above) also gained a `?washing_point_id=`
filter usable only by `admin` — the network-wide live-queue view this
dashboard's per-point drill-down uses; staff/worker calling the same route
are always forced to their own point regardless of the query param.

## Notifications — implemented (Phase 10)

| method | path | role | notes |
|---|---|---|---|
| GET | `/me/notifications` | any authenticated | paginated, own records only, most recently created first |
| POST | `/notifications` | staff, admin | body: `{user_id, queue_id?, text, send_at?}`. `send_at` defaults to now (RFC3339 if given). **Staff must give `queue_id`** (400 `queue_id_required` otherwise; only admin may omit it), and may only reference a booking at their own washing point — 404 `queue_not_found` otherwise (checked after `queue_user_mismatch`, before sending). Otherwise a staff member could send free text to any user id. |

`POST /notifications` sends immediately through the same `sms.Sender` stub used for OTP (`status` becomes `sent`/`failed`, `sent_at` set) when `send_at` is now or in the past; a future `send_at` just creates the row as `status: "pending"` and leaves it there — **there is no background worker in this MVP** to sweep due notifications, so a scheduled-for-later notification will never actually send until a future phase adds one. The HTTP request always succeeds once the record is created, regardless of delivery outcome — delivery success/failure is a property of the record (`status`), not of the API call.

Validation: 400 `invalid_user_id`/`invalid_queue_id` (uuid parse), `invalid_text` (empty or >2000 chars), `invalid_send_at` (not RFC3339), `queue_user_mismatch` (`queue_id` doesn't belong to `user_id`); 404 `user_not_found`/`queue_not_found`.

### Manual booking confirmation — implemented

`washing_points.require_confirmation` (bool, default `false`; returned by every washing-point response, settable via `POST`/`PATCH /washing-points` by the point's staff or admin). When `true`, `POST /queue` creates the booking as `status: "pending"` instead of `queue`; staff-created walk-ins (`POST .../queue/manual`, incl. overflow) are never pending. A `pending` booking:

- **holds its box slot** (the overlap `EXCLUDE` only exempts `canceled`/`no_show`) and counts as the customer's one active booking (`active_booking_exists`);
- is listed in `GET .../queue/day` (cabinet) but **not** in `GET /queue`, `GET .../queue`, `.../board`, `.../boxes/live`, and not in `cars_ahead`; no reminder/late pushes;
- is left only via `PATCH /queue/{id}/confirm` (→ `queue`), `PATCH /queue/{id}/reject` (→ `canceled`) or the customer's own `/cancel`; `PATCH /queue/{id}/status` never touches it (409 `invalid_status_transition`);
- has no timeout — it stays pending until staff or the customer act. Turning the setting off does not touch existing pending bookings.

A rejected booking is stored as `canceled`; only the push distinguishes it. Push kinds `booking_confirmed` («Запись подтверждена») and `booking_rejected` («Запись отклонена») use the same `data` shape as the stage pushes below, sent at most once per booking.

### Push notifications for booking stages — implemented

The customer app receives a Firebase Cloud Messaging push at each stage of a booking. The app registers its FCM token; the API sends to every token the booking's owner has registered.

| method | path | role | notes |
|---|---|---|---|
| PUT | `/me/devices` | any authenticated | body `{token, platform}` (`platform`: `android`\|`ios`). Idempotent upsert: a token already registered (same phone again, or another account signing in on it) is moved to the caller. 204. 400 `invalid_token` (blank / >4096 chars), `invalid_platform`. |
| DELETE | `/me/devices/{token}` | any authenticated | Removes the caller's own token (call on logout). 204 even if unknown or not the caller's (idempotent; never removes someone else's). |

Stages (plus `booking_confirmed`/`booking_rejected`, see above; each sent **at most once per booking**, recorded in `notifications` with `channel: "push"`):

| kind | when | text (Russian) |
|---|---|---|
| `reminder_1h` | from 1 hour before `scheduled_start_at` until the start, while the booking is `queue`/`waiting`; skipped if the booking was created less than 1 hour before its start | «Скоро мойка — Через час · 14:00, <точка>» |
| `late_5m` | from 5 minutes after the scheduled start (up to 2 hours after), while still `queue`/`waiting` | «Вас ждут — … подъезжайте к боксу N» |
| `started` | the moment the booking's status becomes `washing` | «Мойка началась» |
| `finished` | the moment the status becomes `ready` | «Машина готова — Можно забирать» |

Push payload `data`: `{"type": "booking_stage", "kind": "<kind>", "queue_id": "<uuid>"}`. Times in the text are Asia/Dushanbe. A cancel/no-show/started booking is never sent `reminder_1h`/`late_5m`. A customer with no registered device (e.g. a walk-in created by staff) is skipped silently. Delivery is best-effort and never fails the status change; tokens FCM reports as unregistered are deleted. `started`/`finished` are sent from `PATCH /queue/{id}/status` in the background; `reminder_1h`/`late_5m` come from an in-process scheduler (`internal/notification.Scheduler`, ticks every minute; the unique `(queue_id, kind)` index stops several API instances double-sending).

Configuration: `FCM_PROJECT_ID` and either `FCM_SERVICE_ACCOUNT_FILE` (path) or `FCM_SERVICE_ACCOUNT_JSON` (inline) — when unset, push is disabled and a no-op sender only logs. Never commit the key.

## Staff notifications — implemented

New **online** bookings (source `app`/`qr`) are reported to the washing point's cabinet (`staff`) and worker (`worker`) accounts: a feed the apps read, and Web Push. Walk-ins and overflow bookings are silent.

| event | feed `kind` | pushed to |
|---|---|---|
| booking created as `pending` | `booking_request` | staff |
| booking created straight into `queue` | `booking_new` | staff, worker |
| `pending` booking confirmed | `booking_new` | worker |

| method | path | role | notes |
|---|---|---|---|
| GET | `/washing-points/{id}/notifications` | staff, worker of that point | `{items: [...]}`, newest 50. `worker` gets only `booking_new`. Item: `id`, `kind`, `created_at`, `queue_id`, `booking_status` (current), `ticket`, `car_name`, `service_name`, `scheduled_start_at`, `box_number`, `source`. No client name or phone. 404 `washing_point_not_found` for another point. |
| GET | `/me/push-subscriptions/key` | staff, worker | `{public_key}` (VAPID). 404 `push_disabled` when not configured. |
| PUT | `/me/push-subscriptions` | staff, worker | `{endpoint, p256dh, auth}`. Upsert by endpoint (moves it to the caller); at most 10 per account. 204. 400 `invalid_endpoint` (not `https` on a supported push service: Google, Apple, Mozilla, Windows), `invalid_keys`. |
| DELETE | `/me/push-subscriptions` | staff, worker | `{endpoint}`; own rows only, always 204. |

Push payload: `{"title", "body", "tag"}`, `tag` being the booking id. The body is ticket, car, service, date, time and box; it shows on lock screens, so it has no client data. Recipients are resolved when sending. Subscriptions the push service answers 404/410 are deleted, and so are all of a user's subscriptions whenever all their sessions are revoked (password change or reset, logout everywhere), so a client must register again after signing in. Delivery is best-effort, with no retry.

Configuration: `VAPID_PUBLIC_KEY`, `VAPID_PRIVATE_KEY`, `VAPID_SUBJECT` (`mailto:` or `https:`). When any is unset, push is disabled and the feed still works.

## Owners & connection requests — implemented (`docs/PLAN_WEB_APPS.md` phase 2)

Both admin-only (not staff) — this is the network-wide admin app's surface;
staff are scoped to one point (`User.washing_point_id`) and have no
business managing another point's owner or the onboarding queue.

| method | path | role | notes |
|---|---|---|---|
| GET | `/owners` | admin | `{items: [...]}`, ordered by name |
| GET | `/owners/{id}` | admin | detail; 404 `owner_not_found` |
| POST | `/owners` | admin | body: `{name, contact_name?, contact_phone?, contact_email?}` |
| PATCH | `/owners/{id}` | admin | any subset of the create fields |
| GET | `/connection-requests` | admin | `{items: [...]}`, newest first. Optional `?status=new\|approved\|rejected` filter (400 `invalid_status` otherwise) |
| GET | `/connection-requests/{id}` | admin | detail; 404 `connection_request_not_found` |
| POST | `/connection-requests` | admin | body: `{business_name, contact_name, contact_phone, address, boxes_count, note?}`. Admin-created; the public landing form uses `POST /connection-requests/apply` below. |
| POST | `/connection-requests/apply` | **public** | landing-page form (`q-wash-web`). Only `contact_phone` (9–15 digits; `+ - ( )` and spaces allowed) and a name are required — `business_name` or `contact_name`, at least one (`business_name` falls back to `contact_name`). Optional: `address`, `boxes_count` (1–100), `note`, honeypot `website` (leave empty). Always `202 {"status":"received"}`, never echoes data/ids. A filled honeypot or an already-pending (`status=new`) request from the same `contact_phone` is accepted but not stored. Rate limited in-memory per client IP: 10/hour → 429 `too_many_requests` + `Retry-After`. Admin fills the gaps later via `PATCH` below. |
| PATCH | `/connection-requests/{id}` | admin | body: any subset of `{business_name, contact_name, contact_phone, address, boxes_count, note}` and/or `status: "approved"\|"rejected"` (at least one; empty string clears `contact_name`/`address`/`note`). Edits apply first, so `{status:"approved", address, boxes_count}` completes and approves in one call. 409 `connection_request_already_reviewed` if not still `new`; 409 `connection_request_incomplete` when approving without `address` and `boxes_count` (public applications arrive without them). |

Approving (`status: "approved"`) creates an `Owner` (reusing one whose
`contact_phone` matches the request's, if any) and a `WashingPoint` with
`status = pending_review` and placeholder `latitude`/`longitude` of `0,0` —
the request doesn't collect coordinates, so an admin must set them via
`PATCH /washing-points/{id}` before the point can go live. Rejecting just
sets `status = rejected`; neither action is reversible through this
endpoint. The approve response also includes the new point's one-time
`credentials` object — see "Washing point credentials" above; same
provisioning call `POST /washing-points` uses.

Admin `POST /connection-requests` still requires every field; `contact_name`, `address` and `boxes_count` are optional only on public applications (omitted from responses while unset).

Validation: 400 `invalid_name` (owners); `invalid_business_name`/
`invalid_contact_name`/`invalid_contact_phone`/`invalid_address`/
`invalid_boxes_count`/`invalid_note` (connection requests).

## QR codes — implemented

Three role surfaces on one `/qr-codes*` prefix (`internal/qrcode`): the
admin pool (generate/list/assign/unassign/disable), a staff-scoped "my
code" view, and a public, unauthenticated scan endpoint.

| method | path | role | notes |
|---|---|---|---|
| POST | `/qr-codes/generate` | admin | body: `{count (1-500), batch_label}`. Returns `{items: [...]}`, newly created `free` codes, sequential `seq` |
| GET | `/qr-codes` | admin | `{items: [...], stats: {total, free, assigned, disabled}}`. Optional `?status=free\|assigned\|disabled` and `?search=` (matches the QW-#### code or the raw token, case-insensitive) |
| GET | `/qr-codes/{id}` | admin | detail incl. `stats`; 404 `qr_code_not_found` |
| POST | `/qr-codes/{id}/assign` | admin | body: `{washing_point_id}`. Frees whatever code the target point already had (one code per point); 409 `qr_code_disabled` if the target code is disabled |
| POST | `/qr-codes/{id}/unassign` | admin | returns the code to `free` |
| POST | `/qr-codes/{id}/disable` | admin | terminal — also releases the code from its point if it was assigned; a disabled code can't be reassigned (409 `qr_code_disabled`) |
| GET | `/qr-codes/mine` | staff | the caller's own washing point's code + `stats`; 400 `no_washing_point` if the account has none (e.g. admin); 404 `qr_code_not_found` if the point has no code assigned yet |
| POST | `/qr-codes/mine/request-replacement` | staff | 409 `qr_code_not_assigned` unless the caller's code is currently `assigned` |
| GET | `/qr-codes/scan/{token}` | public, no auth | records a scan, always 200 with an HTML page (dark theme, "open in app" placeholder deep link) — an unknown/disabled token still gets a generic page, never a 404/500, to avoid leaking pool state to whoever is scanning |
| GET | `/q/{token}` (root, **not** under `/api/v1`) | public, no auth | short alias for the above, same handler — what's actually printed/encoded on a sticker, since a shorter URL keeps the rendered QR at a lower, visually cleaner version |

Detail/response shape (list items omit `stats`):
```json
{
  "id": "...", "code": "QW-0031", "token": "...", "status": "assigned",
  "batch_label": "...", "washing_point_id": "...", "washing_point_name": "...",
  "assigned_at": "...", "disabled_at": null, "replacement_requested_at": null,
  "created_at": "...",
  "stats": { "scans_today": 3, "scans_7d": 21, "scans_by_day": [{"date":"2026-09-18","count":3}, ...], "bookings_via_qr": 2 }
}
```
`bookings_via_qr` is a best-effort heuristic (see `docs/DATA_MODEL.md`'s
`QrScan` entity) — not exact attribution, and 0 for an unassigned code.

## Conventions

- Errors: `{"error": {"code": "string", "message": "string"}}`, HTTP status matches the error class (400 validation, 401/403 auth, 404 not found, 409 conflict e.g. slot no longer available, 422 business-rule violation, 413 `request_too_large` for a JSON body over 1 MiB — photo uploads have their own 10 MiB limit, see Photos).
- Response headers: every response carries `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY` and `Referrer-Policy: no-referrer`; with `APP_ENV=production` also `Strict-Transport-Security: max-age=31536000`. Files under `/uploads/` additionally get `Content-Security-Policy: default-src 'none'; sandbox`.
- Pagination: `?page=&page_size=` (both optional, 1-indexed; implemented in `httputil.ParsePagination`/`WritePaginated`, currently used by `GET /me/queue`). Defaults: `page=1`, `page_size=20`; `page_size` is clamped to 100. Invalid values (non-numeric, zero, negative) fall back to the default rather than erroring — pagination params are a convenience, not worth rejecting a request over. Response wraps the list as `{"items": [...], "page": N, "page_size": N, "total": N}`.
- Timestamps: RFC3339, real absolute instants. Most are UTC (Postgres `timestamptz` defaults); `queue.scheduled_start_at`/`scheduled_end_at` and `availability` slot `start`/`end` are anchored to the `Asia/Dushanbe` business timezone instead when derived from a washing point's `open_time`/`close_time` (see the Washing Points section) — clients should parse and convert to local time for display rather than assume a `Z` suffix.


## Client headers (login tracking)

Every client may send `X-Client-Platform` (`android` | `ios` | `web`) and `X-App-Version` (e.g. `2.4.1`, max 32 chars of `[0-9A-Za-z.+_-]`) on its requests. On a successful login (`POST /auth/login`, OTP verify, passkey verify) the API stores one `login_events` row (user, role, washing point, platform, version, time) and the same platform/version on the user (`last_platform`, `last_app_version`) — that feeds `GET /admin/analytics/platform`. Without the headers the platform is guessed from the User-Agent (`web` for a browser, else `other`). The raw User-Agent and the IP are never stored. Both headers are allowed by CORS.
