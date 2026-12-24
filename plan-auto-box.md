# Plan: the server picks the box for customer bookings

Status: **approved 2026-12-24**. API done (branch `feat/auto-box`); mobile app step not started.
Spans `q-wash-api` and `q-wash` (Flutter app). No web app changes.

## Goal

A customer picks services, car, day and time, and no longer picks a box. The server chooses
the box when the booking is created, from the boxes that are open and free for the whole
`[start, end)` of the booking.

## Decisions already made (from user)

- The customer still picks the day and time from the slot grid. Only the box step goes away.
- Box rule: **best fit / least gap**.
- API stays backward compatible: `box_number` becomes optional on `POST /queue`. App versions
  already in the stores keep working.

## Box rule

Among the point's open boxes (`1..boxes_count`, a box with no `Box` row counts as open) that
have no overlapping active booking, pick the box with the smallest idle gap around the new
booking:

- `gap_before` = start of the new booking minus the end of the previous booking in that box;
  with no earlier booking that day, minus the day window's open time.
- `gap_after` = start of the next booking in that box minus the end of the new booking; with
  no later booking, the day window's close time minus that end.
- Score = `gap_before + gap_after`; lowest wins; ties go to the lowest box number.

Effect: bookings pack into boxes that already have work, and a whole empty box is kept for a
long service. The day window is the resolved schedule window the booking falls in (the same
`dayOpen`/`dayClose` that `planBooking` already computes), so a break splits the day.
Overflow rows (box 0) are ignored, as everywhere else.

## Findings that shape the design

- `Manager.CreateBooking` passes the client's `box_number` into `planBooking` (range and
  `box_closed` checks) and `insertLocked` (`verifyBoxAvailable`). The washing point row is
  locked in `insertLocked` and the busy intervals are re-read there, so choosing the box
  inside that lock is race-safe, as the explicit choice is today.
- `GET .../availability` already lists a slot only if some open box is free, so a slot the
  customer sees can always be given a box, unless someone else books it first (409
  `slot_unavailable`, same as now).
- Staff manual bookings (`POST /washing-points/{id}/queue/manual`) keep an explicit box:
  cabinet and worker users choose it on purpose, and the design for them is unchanged.

## Scope

In (`q-wash-api`):
- `POST /queue`: `box_number` optional. Omitted or `0` means automatic; a value in
  `1..boxes_count` is still honoured and validated as today (so old apps work); anything
  else is still 400 `invalid_box_number`. The response carries the chosen `box_number`.
- `planBooking` skips the box checks when automatic; `insertLocked` picks the box with the
  rule above inside the lock, before the insert. A new pure function (e.g.
  `pickBestFitBox`) holds the rule and is unit tested without a database.
- When no box fits inside the lock, 409 `slot_unavailable`.
- `GET .../availability` unchanged. `available_boxes` stays for older apps.
- Tests: unit tests for the rule (empty point, one busy box, gaps on both sides, closed box,
  break splitting the day, ties); integration tests for `POST /queue` without `box_number`
  (two customers fill boxes best-fit, closed box skipped, explicit box still works, all
  boxes busy gives 409).
- Docs: `docs/API.md`, `docs/openapi.yaml`, `docs/edge-cases.md`, `PROGRESS.md`.

In (`q-wash`):
- Booking wizard step 3: remove the box chips, the `_box` state and the scroll-to-box logic.
  "Next" needs only a slot and a car. `QueueApi.createBooking` stops sending `box_number`.
- Remove the now unused box eyebrow string if nothing else uses it. Booking details still
  show "Бокс N" from the response.
- Widget tests updated; `flutter analyze` and `flutter test`.
- Needs a new store build to take effect for customers. Older builds keep sending a box.

Out:
- Migration, new dependency or new endpoint: none.
- Staff, worker, admin and display apps.
- Choosing the nearest free time automatically (the customer still picks the time).
- Re-assigning boxes of existing bookings.

## Open questions

1. A customer's pending booking (point with `require_confirmation`) takes its box at creation
   and keeps it if confirmed. Fine, or should staff be able to see "box assigned
   automatically"? Plan assumes no extra marker.
2. Should the customer app show the assigned box before booking? Not possible: the box is
   known only after the server books. Plan assumes it is shown only on the booking
   confirmation and details, as today.

## Order of work

1. Pure box-picking function and unit tests.
2. Wire into `CreateBooking`/`planBooking`/`insertLocked`; integration tests.
3. API docs, openapi, edge cases, PROGRESS.
4. Mobile wizard change and tests.
5. Deploy API first, then ship the app build.

## Risks

- Best fit can leave one box busy and others empty early in the day; intended, but cabinet
  users may notice that box 1 is used first. Worth a line in the docs.
- Customers lose the ability to choose a box they like (for example the one nearest the
  entrance). The user decided this; noted here only for the record.
