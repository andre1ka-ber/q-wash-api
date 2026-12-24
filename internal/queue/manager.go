package queue

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"q-wash-api/internal/apperror"
	"q-wash-api/internal/box"
	"q-wash-api/internal/car"
	"q-wash-api/internal/platform/clock"
	"q-wash-api/internal/platform/eventbus"
	"q-wash-api/internal/platformsettings"
	"q-wash-api/internal/schedule"
	"q-wash-api/internal/service"
	"q-wash-api/internal/user"
	"q-wash-api/internal/washingpoint"
)

// Manager holds the business rules for creating and transitioning
// bookings — the parts that go beyond plain CRUD: validating ownership and
// cross-references, box availability, and the forward-only status machine.
type Manager struct {
	db           *gorm.DB
	repo         *Repository
	carRepo      *car.Repository
	serviceRepo  *service.Repository
	wpRepo       *washingpoint.Repository
	scheduleRepo *schedule.Repository
	boxRepo      *box.Repository
	bus          *eventbus.Bus
	notifier     StageNotifier
	staff        StaffNotifier
	settings     platformsettings.Provider
	// bookingsPerHour caps the bookings a user creates for themselves; 0 means
	// no cap.
	bookingsPerHour int
}

// SetBookingsPerHour caps how many bookings a user may create per hour,
// canceled ones included, so book-and-cancel churn cannot disrupt a point.
func (m *Manager) SetBookingsPerHour(n int) { m.bookingsPerHour = n }

func (m *Manager) checkBookingRate(ctx context.Context, userID uuid.UUID) error {
	if m.bookingsPerHour <= 0 {
		return nil
	}
	created, err := m.repo.CountOwnCreatedSince(ctx, userID, time.Now().Add(-time.Hour))
	if err != nil {
		return err
	}
	if created >= int64(m.bookingsPerHour) {
		return apperror.TooManyRequests("too_many_requests", "too many bookings, try again later")
	}
	return nil
}

// StageNotifier is told after a booking's status changes so the customer can
// be notified (started/finished). It's an interface, set after construction,
// because the notification package depends on queue, not the other way round.
// Implementations must not block or fail the status change.
type StageNotifier interface {
	NotifyStatus(ctx context.Context, q *Queue)
	// NotifyDecision tells the customer whether staff confirmed or
	// rejected their pending booking.
	NotifyDecision(ctx context.Context, q *Queue, confirmed bool)
	// NotifyBooked is called once a booking is settled in the queue
	// (created without needing confirmation, or confirmed by staff) so the
	// SMS ticket can go out when the platform setting is on.
	NotifyBooked(ctx context.Context, q *Queue)
}

// SetStageNotifier wires the optional notifier; without one, status changes
// notify nobody.
func (m *Manager) SetStageNotifier(n StageNotifier) { m.notifier = n }

// StaffEvent is what happened to an online booking that the washing point's
// own accounts should hear about.
type StaffEvent int

const (
	StaffEventRequested StaffEvent = iota // created, waiting for confirmation
	StaffEventBooked                      // created straight into the queue
	StaffEventConfirmed                   // a pending booking was confirmed
)

// StaffNotifier tells the cabinet and worker apps about bookings. Like
// StageNotifier, implementations must not fail the booking.
type StaffNotifier interface {
	NotifyStaff(ctx context.Context, q *Queue, event StaffEvent)
}

// SetStaffNotifier wires the optional staff notifier.
func (m *Manager) SetStaffNotifier(n StaffNotifier) { m.staff = n }

// SetSettings wires the platform rules (booking horizon, cancel cutoff,
// no-show sweep). Without it none of those rules apply.
func (m *Manager) SetSettings(p platformsettings.Provider) { m.settings = p }

func (m *Manager) currentSettings(ctx context.Context) (platformsettings.Settings, bool, error) {
	if m.settings == nil {
		return platformsettings.Settings{}, false, nil
	}
	s, err := m.settings.Get(ctx)
	return s, err == nil, err
}

func NewManager(db *gorm.DB, repo *Repository, carRepo *car.Repository, serviceRepo *service.Repository, wpRepo *washingpoint.Repository, scheduleRepo *schedule.Repository, boxRepo *box.Repository, bus *eventbus.Bus) *Manager {
	return &Manager{db: db, repo: repo, carRepo: carRepo, serviceRepo: serviceRepo, wpRepo: wpRepo, scheduleRepo: scheduleRepo, boxRepo: boxRepo, bus: bus}
}

// maxBookingItems caps how many services one booking can combine.
const maxBookingItems = 8

// BookingItem is one requested service with its chosen price option.
type BookingItem struct {
	ServiceID     uuid.UUID
	PriceOptionID uuid.UUID
}

type CreateBookingInput struct {
	UserID           uuid.UUID
	CarID            uuid.UUID
	Items            []BookingItem
	BoxNumber        int
	ScheduledStartAt time.Time
	Notes            *string
}

// bookingPlan is everything CreateBooking and CreateManualBooking resolve
// before touching the DB inside the washing-point lock: the validated
// service/point and the operating-hours window the new booking must fit.
type bookingPlan struct {
	wp       *washingpoint.WashingPoint
	items    []QueueItem
	end      time.Time
	dayOpen  time.Time
	dayClose time.Time
	// window is the operating window (a break splits the day) the booking falls in.
	windowStart time.Time
	windowEnd   time.Time
	// openBoxes is set when the server picks the box (see pickBestFitBox).
	openBoxes []int
}

// planBooking validates the parts of a booking request that don't depend
// on who owns it: service/price-option/washing-point relationships, box
// range/closed state, and operating hours. requireFuture is true for
// customer bookings (start must be after now) and false for staff
// walk-ins, which start "now" by definition. expectWashingPoint, when
// non-nil, additionally requires the service to belong to that point.
//
// autoBox skips the box range check too and instead lists the open boxes in
// the plan, for insertLocked to choose from.
//
// overflow skips every box check (range, closed): an overflow booking sits
// in the virtual out-of-queue box, not a numbered one. Operating hours and
// service validation still apply.
func (m *Manager) planBooking(ctx context.Context, items []BookingItem, boxNumber int, start time.Time, requireFuture, overflow, autoBox bool, expectWashingPoint *uuid.UUID) (*bookingPlan, error) {
	if len(items) == 0 {
		return nil, apperror.BadRequest("invalid_items", "at least one service is required")
	}
	if len(items) > maxBookingItems {
		return nil, apperror.BadRequest("invalid_items", fmt.Sprintf("at most %d services per booking", maxBookingItems))
	}

	var washingPointID uuid.UUID
	var totalMinutes int
	planItems := make([]QueueItem, 0, len(items))
	seen := make(map[uuid.UUID]bool, len(items))
	for _, it := range items {
		if seen[it.ServiceID] {
			return nil, apperror.BadRequest("duplicate_service", "a service can be added to a booking only once")
		}
		seen[it.ServiceID] = true

		svc, err := m.serviceRepo.FindByID(ctx, it.ServiceID)
		if err != nil {
			return nil, err
		}
		if expectWashingPoint != nil && svc.WashingPointID != *expectWashingPoint {
			return nil, apperror.NotFound("service_not_found", "service not found")
		}
		if washingPointID == uuid.Nil {
			washingPointID = svc.WashingPointID
		} else if svc.WashingPointID != washingPointID {
			return nil, apperror.BadRequest("service_not_at_washing_point", "all services must belong to the same washing point")
		}
		if !svc.IsActive {
			return nil, apperror.BadRequest("service_inactive", "service is not currently available")
		}

		hasPriceOption := false
		for _, po := range svc.PriceOptions {
			if po.ID == it.PriceOptionID {
				hasPriceOption = true
				break
			}
		}
		if !hasPriceOption {
			return nil, apperror.BadRequest("invalid_price_option", "price option does not belong to this service")
		}
		totalMinutes += svc.EffectiveQueueMinutes()
		planItems = append(planItems, QueueItem{ServiceID: it.ServiceID, PriceOptionID: it.PriceOptionID})
	}

	wp, err := m.wpRepo.FindByID(ctx, washingPointID)
	if err != nil {
		return nil, err
	}
	if wp.Status != washingpoint.StatusActive {
		return nil, apperror.BadRequest("washing_point_inactive", "washing point is not currently available")
	}

	var openBoxes []int
	if autoBox {
		boxes, err := m.boxRepo.ListByWashingPoint(ctx, wp.ID)
		if err != nil {
			return nil, err
		}
		closed := make(map[int]bool, len(boxes))
		for _, b := range boxes {
			closed[b.Number] = !b.IsOpen
		}
		for n := 1; n <= wp.BoxesCount; n++ {
			if !closed[n] {
				openBoxes = append(openBoxes, n)
			}
		}
	} else if !overflow {
		if boxNumber < 1 || boxNumber > wp.BoxesCount {
			return nil, apperror.BadRequest("invalid_box_number", fmt.Sprintf("box_number must be between 1 and %d", wp.BoxesCount))
		}
		requestedBox, err := m.boxRepo.FindByNumber(ctx, wp.ID, boxNumber)
		if err != nil {
			return nil, err
		}
		if requestedBox != nil && !requestedBox.IsOpen {
			return nil, apperror.Conflict("box_closed", "the requested box is currently closed")
		}
	}

	if requireFuture && !start.After(time.Now()) {
		return nil, apperror.BadRequest("invalid_scheduled_start_at", "scheduled_start_at must be in the future")
	}

	end := start.Add(time.Duration(totalMinutes) * time.Minute)

	weekday := weekdayIndex(start.In(clock.BusinessLocation))
	scheduleRow, err := m.scheduleRepo.FindByWeekday(ctx, wp.ID, weekday)
	if err != nil {
		return nil, err
	}
	daySchedule, err := resolveDaySchedule(start, scheduleRow)
	if err != nil {
		return nil, apperror.Internal(err)
	}
	if !daySchedule.Contains(start, end) {
		return nil, apperror.BadRequest("outside_operating_hours", "requested time is outside the washing point's operating hours")
	}
	plan := &bookingPlan{wp: wp, items: planItems, end: end, dayOpen: daySchedule.Open, dayClose: daySchedule.Close, openBoxes: openBoxes}
	for _, w := range daySchedule.Windows() {
		if !start.Before(w.Start) && !end.After(w.End) {
			plan.windowStart, plan.windowEnd = w.Start, w.End
		}
	}
	return plan, nil
}

// insertLocked locks the washing point row, re-reads the day's busy
// intervals inside the lock, verifies the box is free, and inserts q —
// beforeInsert (if set) runs inside the same transaction after the
// availability check, so any rows it creates (walk-in user/car) roll back
// with the booking. That lock serializes concurrent booking attempts for
// the same washing point — without it, two transactions could both read
// "box 1 is free" before either commits and both try to claim it. The DB's
// EXCLUDE constraint (see migrations) is still there as a last-resort
// backstop if that ever happened anyway.
func (m *Manager) insertLocked(ctx context.Context, plan *bookingPlan, q *Queue, beforeInsert func(tx *gorm.DB, q *Queue) error) error {
	return m.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var locked washingpoint.WashingPoint
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&locked, "id = ?", plan.wp.ID).Error; err != nil {
			return apperror.Internal(err)
		}

		txRepo := m.repo.WithTx(tx)
		busy, err := txRepo.FindActiveBookingsInRange(ctx, plan.wp.ID, plan.dayOpen, plan.dayClose)
		if err != nil {
			return err
		}
		if q.BoxNumber == 0 && !q.IsOverflow {
			box, ok := pickBestFitBox(q.ScheduledStartAt, q.ScheduledEndAt, plan.windowStart, plan.windowEnd, plan.openBoxes, busy)
			if !ok {
				return apperror.Conflict("slot_unavailable", "no box is available for the requested time")
			}
			q.BoxNumber = box
		} else if !q.IsOverflow {
			if err := verifyBoxAvailable(q.BoxNumber, q.ScheduledStartAt, q.ScheduledEndAt, busy); err != nil {
				return err
			}
		}
		if beforeInsert != nil {
			if err := beforeInsert(tx, q); err != nil {
				return err
			}
		}
		return txRepo.Create(ctx, q)
	})
}

// CreateBooking validates the request against the caller's own car, the
// service/price-option/washing-point relationships, and operating hours,
// then assigns a box and inserts the row inside a transaction that locks
// the washing point row for its duration (see insertLocked).
func (m *Manager) CreateBooking(ctx context.Context, in CreateBookingInput) (*Queue, error) {
	if _, err := m.carRepo.FindOwnedByID(ctx, in.CarID, in.UserID); err != nil {
		return nil, err
	}

	// Fast path for the common case — the DB's queue_one_active_booking_per_user
	// partial unique index (see Repository.Create) is the actual source of
	// truth and catches the race this check can't (two of the user's own
	// requests landing concurrently).
	hasActive, err := m.repo.HasActiveForUser(ctx, in.UserID)
	if err != nil {
		return nil, err
	}
	if hasActive {
		return nil, apperror.Conflict("active_booking_exists", "you already have an active booking")
	}

	// Counted from stored bookings; the one-active-booking index keeps parallel
	// requests from slipping several past this check.
	if err := m.checkBookingRate(ctx, in.UserID); err != nil {
		return nil, err
	}

	if err := m.checkHorizon(ctx, in.ScheduledStartAt); err != nil {
		return nil, err
	}

	plan, err := m.planBooking(ctx, in.Items, in.BoxNumber, in.ScheduledStartAt, true, false, in.BoxNumber == 0, nil)
	if err != nil {
		return nil, err
	}

	status := StatusQueue
	if plan.wp.RequireConfirmation {
		status = StatusPending
	}
	q := &Queue{
		Status:           status,
		Source:           SourceApp,
		UserID:           in.UserID,
		CarID:            &in.CarID,
		ServiceID:        plan.items[0].ServiceID,
		PriceOptionID:    plan.items[0].PriceOptionID,
		Items:            plan.items,
		WashingPointID:   plan.wp.ID,
		BoxNumber:        in.BoxNumber, // 0 until insertLocked picks one
		ScheduledStartAt: in.ScheduledStartAt,
		ScheduledEndAt:   plan.end,
		Notes:            in.Notes,
	}
	if err := m.insertLocked(ctx, plan, q, nil); err != nil {
		return nil, err
	}
	// Before Publish: the apps refetch their feed on the board event.
	if m.staff != nil {
		event := StaffEventBooked
		if q.Status == StatusPending {
			event = StaffEventRequested
		}
		m.staff.NotifyStaff(ctx, q, event)
	}
	m.bus.Publish(plan.wp.ID)
	if q.Status == StatusQueue && m.notifier != nil {
		m.notifier.NotifyBooked(ctx, q)
	}
	return q, nil
}

// manualBookingPast is how far back staff may date a walk-in.
const manualBookingPast = 24 * time.Hour

type CreateManualBookingInput struct {
	WashingPointID uuid.UUID
	Items          []BookingItem
	BoxNumber      int
	// Overflow books into the point's virtual out-of-queue box instead of
	// BoxNumber (ignored when set); ScheduledStartAt is then only the
	// client's expected arrival and no capacity/conflict check applies.
	Overflow         bool
	ScheduledStartAt time.Time
	CarName          string
	Plate            string
	Phone            string
	ClientName       string
}

// CreateManualBooking is the cabinet's "Добавить вручную": a staff-created
// walk-in booking. The client is found-or-created by phone as a regular
// customer user, and their car (if any) is found or created — inside
// the booking's transaction so a lost slot race leaves nothing behind.
// Car name/plate are optional; an existing car matching both is reused and
// never rewritten. The start must be within the last 24 hours or the next
// platformsettings.MaxHorizonDays days. An existing account with a non-customer role (staff/worker/admin) is
// rejected rather than booked against. Always starts in StatusQueue.
// With in.Overflow the booking goes into the virtual out-of-queue box
// (BoxNumber 0, IsOverflow) and skips box availability checks.
func (m *Manager) CreateManualBooking(ctx context.Context, in CreateManualBookingInput) (*Queue, error) {
	now := time.Now()
	if in.ScheduledStartAt.Before(now.Add(-manualBookingPast)) || in.ScheduledStartAt.After(now.AddDate(0, 0, platformsettings.MaxHorizonDays)) {
		return nil, apperror.BadRequest("invalid_scheduled_start_at", fmt.Sprintf("scheduled_start_at must be within the last 24 hours or the next %d days", platformsettings.MaxHorizonDays))
	}

	plan, err := m.planBooking(ctx, in.Items, in.BoxNumber, in.ScheduledStartAt, false, in.Overflow, false, &in.WashingPointID)
	if err != nil {
		return nil, err
	}

	boxNumber := in.BoxNumber
	if in.Overflow {
		boxNumber = 0
	}
	q := &Queue{
		Status:           StatusQueue,
		Source:           SourceManual,
		IsOverflow:       in.Overflow,
		ServiceID:        plan.items[0].ServiceID,
		PriceOptionID:    plan.items[0].PriceOptionID,
		Items:            plan.items,
		WashingPointID:   plan.wp.ID,
		BoxNumber:        boxNumber,
		ScheduledStartAt: in.ScheduledStartAt,
		ScheduledEndAt:   plan.end,
	}
	err = m.insertLocked(ctx, plan, q, func(tx *gorm.DB, q *Queue) error {
		userRepo := user.NewRepository(tx)
		u, err := userRepo.FindByPhone(ctx, in.Phone)
		if err != nil {
			var appErr *apperror.Error
			if !errors.As(err, &appErr) || appErr.Code != "user_not_found" {
				return err
			}
			u = &user.User{PhoneNumber: &in.Phone, Role: user.RoleCustomer}
			if in.ClientName != "" {
				name := in.ClientName
				u.Name = &name
			}
			if err := userRepo.Create(ctx, u); err != nil {
				return err
			}
		} else if u.Role != user.RoleCustomer {
			return apperror.Conflict("phone_not_customer", "this phone number belongs to a staff account")
		}

		hasActive, err := m.repo.WithTx(tx).HasActiveForUserAtPoint(ctx, u.ID, plan.wp.ID)
		if err != nil {
			return err
		}
		if hasActive {
			return apperror.Conflict("active_booking_exists", "this client already has an active booking at this washing point")
		}

		if in.CarName != "" || in.Plate != "" {
			c, err := car.NewRepository(tx).FindOrCreateForUser(ctx, u.ID, in.CarName, in.Plate)
			if err != nil {
				return err
			}
			q.CarID = &c.ID
		}
		q.UserID = u.ID
		return nil
	})
	if err != nil {
		return nil, err
	}
	m.bus.Publish(plan.wp.ID)
	return q, nil
}

// verifyBoxAvailable rejects boxNumber if any busy interval occupying that
// same box overlaps [start, end). The box itself was already range-checked
// against wp.BoxesCount before the transaction started; this only checks
// occupancy, which needs the freshly re-read busy set from inside the
// washing-point row lock.
func verifyBoxAvailable(boxNumber int, start, end time.Time, busy []Queue) error {
	for _, b := range busy {
		if b.BoxNumber == boxNumber && b.ScheduledStartAt.Before(end) && b.ScheduledEndAt.After(start) {
			return apperror.Conflict("slot_unavailable", "the requested box is not available for the requested time")
		}
	}
	return nil
}

// CancelBooking only allowed before washing starts. Who may call this is
// decided by the caller (queue.Handler.cancel) before reaching here — the
// booking's owner, or staff/worker/admin at its washing point (broadened
// from owner-only per docs/PLAN_WEB_APPS.md phase 7, for the worker app's
// "Снять" no-show action), same layering as UpdateStatus below.
func (m *Manager) CancelBooking(ctx context.Context, id uuid.UUID) (*Queue, error) {
	q, err := m.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if q.Status != StatusPending && q.Status != StatusQueue && q.Status != StatusWaiting {
		return nil, apperror.Conflict("cannot_cancel", "booking can only be canceled before washing starts")
	}

	now := time.Now()
	from := q.Status
	q.Status = StatusCanceled
	q.CanceledAt = &now
	if err := m.repo.UpdateStatus(ctx, q, from); err != nil {
		return nil, err
	}
	m.bus.Publish(q.WashingPointID)
	return q, nil
}

// ConfirmBooking moves a pending booking to queue; RejectBooking cancels it.
// Who may call these (staff/admin of the booking's point) is decided by the
// caller (queue.Handler.confirm/reject), same layering as CancelBooking.
// Both 409 not_pending for any other status, and the customer is pushed the
// decision (best-effort).
func (m *Manager) ConfirmBooking(ctx context.Context, id uuid.UUID) (*Queue, error) {
	return m.decide(ctx, id, true)
}

func (m *Manager) RejectBooking(ctx context.Context, id uuid.UUID) (*Queue, error) {
	return m.decide(ctx, id, false)
}

func (m *Manager) decide(ctx context.Context, id uuid.UUID, confirm bool) (*Queue, error) {
	q, err := m.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if q.Status != StatusPending {
		return nil, apperror.Conflict("not_pending", "booking is not awaiting confirmation")
	}
	if confirm {
		q.Status = StatusQueue
	} else {
		now := time.Now()
		q.Status = StatusCanceled
		q.CanceledAt = &now
	}
	// from=pending makes a racing customer cancel / second decision lose with
	// 409 status_changed instead of overwriting the other.
	if err := m.repo.UpdateStatus(ctx, q, StatusPending); err != nil {
		return nil, err
	}
	if confirm && m.staff != nil {
		m.staff.NotifyStaff(ctx, q, StaffEventConfirmed)
	}
	m.bus.Publish(q.WashingPointID)
	if m.notifier != nil {
		m.notifier.NotifyDecision(ctx, q, confirm)
		if confirm {
			m.notifier.NotifyBooked(ctx, q)
		}
	}
	return q, nil
}

// Pause and Resume toggle PausedAt without moving Status — only valid
// while Status is StatusWashing (docs/PLAN_WEB_APPS.md phase 7). Ownership
// (staff/worker/admin at the booking's washing point) is checked by the
// caller, same layering as CancelBooking/UpdateStatus.
func (m *Manager) Pause(ctx context.Context, id uuid.UUID) (*Queue, error) {
	q, err := m.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if q.Status != StatusWashing {
		return nil, apperror.Conflict("cannot_pause", "booking can only be paused while washing")
	}
	if q.PausedAt != nil {
		return nil, apperror.Conflict("cannot_pause", "booking is already paused")
	}
	now := time.Now()
	q.PausedAt = &now
	if err := m.repo.UpdatePausedAt(ctx, q); err != nil {
		return nil, err
	}
	m.bus.Publish(q.WashingPointID)
	return q, nil
}

func (m *Manager) Resume(ctx context.Context, id uuid.UUID) (*Queue, error) {
	q, err := m.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if q.Status != StatusWashing {
		return nil, apperror.Conflict("cannot_resume", "booking can only be resumed while washing")
	}
	if q.PausedAt == nil {
		return nil, apperror.Conflict("cannot_resume", "booking is not paused")
	}
	q.PausedAt = nil
	if err := m.repo.UpdatePausedAt(ctx, q); err != nil {
		return nil, err
	}
	m.bus.Publish(q.WashingPointID)
	return q, nil
}

// staffStatusTransitions is the staff-driven state machine (pending is not
// part of it: use ConfirmBooking/RejectBooking): forward one
// step at a time (queue -> waiting -> washing -> ready), plus no_show from
// queue/waiting, plus restoring a no_show or canceled booking to queue
// (the cabinet's "Вернуть в очередь" — re-checked against the box's
// occupancy by the DB constraint, 409 slot_unavailable if the slot has
// been taken since). Canceling itself is a separate action
// (CancelBooking), not reachable here.
var staffStatusTransitions = map[Status][]Status{
	StatusQueue:    {StatusWaiting, StatusNoShow},
	StatusWaiting:  {StatusWashing, StatusNoShow},
	StatusWashing:  {StatusReady},
	StatusNoShow:   {StatusQueue},
	StatusCanceled: {StatusQueue},
}

func (m *Manager) UpdateStatus(ctx context.Context, id uuid.UUID, newStatus Status) (*Queue, error) {
	q, err := m.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}

	if !slices.Contains(staffStatusTransitions[q.Status], newStatus) {
		return nil, apperror.Conflict("invalid_status_transition", fmt.Sprintf("cannot transition from %q to %q", q.Status, newStatus))
	}

	from := q.Status
	q.Status = newStatus
	if newStatus == StatusQueue {
		q.CanceledAt = nil
	}
	if err := m.repo.UpdateStatus(ctx, q, from); err != nil {
		return nil, err
	}
	m.bus.Publish(q.WashingPointID)
	if m.notifier != nil {
		m.notifier.NotifyStatus(ctx, q)
	}
	return q, nil
}
