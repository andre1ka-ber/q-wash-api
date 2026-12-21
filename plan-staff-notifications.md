# Plan: new-booking notifications for the cabinet and worker apps

Status: **implemented 2026-12-21** (migration, endpoints, `webpush-go`, doc links approved), except step 8: not checked in a real browser or on a device.
Spans `q-wash-api`, `q-wash-shared`, `q-wash-cabinet`, `q-wash-worker`.

Design (approved): Claude Design "Car Wash Web Apps",
<https://claude.ai/artifact/SLDfYx6RFfMkuLoEdvESWL> — `StaffNotifications`,
`MStaffNotifications`, `StaffSettings`, `MStaffSettings`, `WorkerNotifications`,
`MWorkerToast`, `MWorkerNotifications`, `MWorkerPushOff`.

## Goal

Cabinet (`staff`) and worker (`worker`) learn about new online bookings: in the app
(bell, panel, toast, sound) and by push when the app is closed.

## Who is notified

"Online" means source `app` or `qr`. Manual walk-ins and overflow bookings are silent.

| Event | Kind | Cabinet | Worker |
|---|---|---|---|
| Booking created, waiting for confirmation | `booking_request` | yes | no |
| Booking created, confirmed automatically | `booking_new` | yes | yes |
| Pending booking confirmed by staff | `booking_new` | no push (the request item shows "Подтверждена") | yes |

`admin`, `display` and `customer` accounts get nothing. Cancellations are out of scope.

## Out of scope

Cancellation and no-show alerts, per-event settings, read state synced between
devices, any change to customer (FCM) pushes, a worker SSE stream.

## API (`q-wash-api`)

### Migration `000037_staff_notifications` (needs approval)

- `staff_notifications`: `id`, `washing_point_id` → washing_points, `queue_id` → queue,
  `kind` (`booking_request` | `booking_new`), `created_at`. Unique `(queue_id, kind)`.
  Index `(washing_point_id, created_at DESC)`.
- `web_push_subscriptions`: `id`, `user_id` → users, `endpoint` unique, `p256dh`, `auth`,
  `created_at`, `updated_at`.

A separate feed table is used because `notifications` is per customer and unique per
`(queue_id, kind)`, and because queue rows do not record when they were confirmed.

### Endpoints (additive, needs approval)

| Method | Path | Roles | Purpose |
|---|---|---|---|
| GET | `/washing-points/{id}/notifications` | staff, worker of that point | Latest 50 items, newest first. `worker` sees only `booking_new`. Each item: id, kind, created_at, booking id, booking status, ticket, car name, service name, start time, box, source. No phone, no client name. |
| GET | `/me/push-subscriptions/key` | staff, worker | VAPID public key; `404 push_disabled` if not configured. |
| PUT | `/me/push-subscriptions` | staff, worker | `{endpoint, p256dh, auth}`, upsert for the caller. |
| DELETE | `/me/push-subscriptions` | staff, worker | `{endpoint}`, own rows only. |

### Sending

- Extend the `queue.StageNotifier` hook so a new online booking (both `pending` and
  confirmed) and a confirmation record a feed row, then push in the background.
  It never blocks or fails a booking.
- Recipients are resolved at send time from `users` (role and `washing_point_id`).
- Transport: standard Web Push with VAPID, through a new dependency
  `github.com/SherClockHolmes/webpush-go` (needs approval).
  Alternative: FCM for web, which reuses `internal/platform/push` but adds the Firebase
  JS SDK to both web apps and a `web` platform to `device_tokens`. Not recommended.
- Subscriptions answered with `404`/`410` are deleted.
- Config: `VAPID_PUBLIC_KEY`, `VAPID_PRIVATE_KEY`, `VAPID_SUBJECT`. If unset, push is
  disabled and logged once; the feed still works.

### Security

- The server POSTs to a client-supplied `endpoint`, so accept only `https` URLs whose
  host is on an allowlist of browser push services. This prevents SSRF.
- Delete a user's subscriptions wherever their refresh tokens are revoked (password
  reset or change, account removal from a point).
- The push payload is ticket, car, service, time and box only, because it shows on the
  lock screen.

## Shared (`q-wash-shared`)

- API client and types for the feed and subscriptions.
- `useStaffNotifications`: query, unread set (localStorage, per device), toast for items
  that appear after the first load.
- Web Push helpers: support detection, permission, subscribe, unsubscribe on logout,
  iOS "not installed to Home Screen" detection.
- Bell, panel, toast, push/sound toggles, and a short sound (no new dependency).

## Web apps

- **Cabinet:** feed the existing `PendingBookingsProvider` / `PendingParts` from the new
  endpoint so the panel also shows automatically confirmed bookings. Keep confirm,
  reject and "confirm all". Refetch on the existing SSE events, poll every 30 s.
  Add the device card to Настройки.
- **Worker:** bell in the header, panel, toast, toggles, push-off state. Poll every 15 s
  (the worker role cannot use the board SSE stream).
- **Both:** add `public/push-sw.js` (`push` and `notificationclick` handlers) loaded with
  `workbox.importScripts`, so the generated service worker and its no-API-caching rule
  stay as they are. Notifications are tagged by booking id to avoid duplicates.

"Звук" applies only while the app is open. The sound of a system push is set by the
device.

## Steps

1. API: migration, models, repositories.
2. API: feed endpoint, with RBAC integration tests (other point, wrong role, worker
   filtering).
3. API: record events from booking create and confirm, with tests for the table above
   (manual and overflow silent, no duplicates).
4. API: subscription endpoints, Web Push sender, config, endpoint allowlist, cleanup on
   revocation, tests with a fake sender.
5. Shared: client, hook, components, push helpers, tests.
6. Cabinet, then worker, with Vitest tests.
7. Docs: `API.md`, `openapi.yaml`, `DATA_MODEL.md`, `.env.example`, each `PROGRESS.md`,
   platform `docs/techstack.md`, `docs/links.md`, `docs/edge-cases.md`.
8. Manual check on real devices: Android Chrome, an installed iPhone web app, desktop.

Deploy order: API first (the changes are additive), then the web apps.

## Needs from you

1. Approval of migration `000037`, the four endpoints and `webpush-go`.
2. Approval to add documentation links to `docs/links.md` (no listed source covers Web
   Push): `https://pkg.go.dev/github.com/SherClockHolmes/webpush-go`,
   `https://developer.mozilla.org/en-US/docs/Web/API/Push_API`,
   `https://www.rfc-editor.org/rfc/rfc8030`, `https://www.rfc-editor.org/rfc/rfc8292`.
3. Setting the three `VAPID_*` values on the server (I will not touch deploy config).

## Risks and unverified points

- iOS web push requires the app to be added to the Home Screen; the exact minimum iOS
  version and the push-service hosts for the allowlist are to be checked against the
  approved docs before coding.
- Delivery cannot be verified without real devices over HTTPS.
- The in-process send has no retry: a restart at the wrong moment loses that push, but
  the item stays in the feed.