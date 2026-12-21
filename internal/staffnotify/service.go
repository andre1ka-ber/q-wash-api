package staffnotify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"q-wash-api/internal/platform/clock"
	"q-wash-api/internal/platform/webpush"
	"q-wash-api/internal/queue"
	"q-wash-api/internal/user"
)

// Summarizer supplies the ticket, car and service names of bookings, as the
// cabinet's day view shows them.
type Summarizer interface {
	BookingSummaries(ctx context.Context, washingPointID uuid.UUID, rows []queue.Queue) (map[uuid.UUID]queue.BookingSummary, error)
}

type Service struct {
	repo      *Repository
	summaries Summarizer
	sender    webpush.Sender // nil: web push is not configured
}

func NewService(repo *Repository, summaries Summarizer, sender webpush.Sender) *Service {
	return &Service{repo: repo, summaries: summaries, sender: sender}
}

// NotifyStaff implements queue.StaffNotifier. The feed row is written before
// returning, so it is there when the board event makes the apps refetch; the
// pushes go out in the background. Errors are logged, never returned: a
// booking must not fail because of a notification.
//
// Only online bookings count: walk-ins are added by the staff themselves.
func (s *Service) NotifyStaff(ctx context.Context, q *queue.Queue, event queue.StaffEvent) {
	if q.IsOverflow || q.Source == queue.SourceManual {
		return
	}
	kind, roles := KindNew, []user.Role{user.RoleStaff, user.RoleWorker}
	switch event {
	case queue.StaffEventRequested:
		kind, roles = KindRequest, []user.Role{user.RoleStaff}
	case queue.StaffEventConfirmed:
		// The cabinet made this decision itself.
		roles = []user.Role{user.RoleWorker}
	}

	booking := *q
	bg := context.WithoutCancel(ctx)
	created, err := s.repo.CreateOnce(bg, &Event{WashingPointID: booking.WashingPointID, QueueID: booking.ID, Kind: kind})
	if err != nil {
		slog.ErrorContext(bg, "staff notification not recorded", "queue_id", booking.ID, "kind", kind, "err", err)
		return
	}
	if !created || s.sender == nil {
		return
	}
	go func() {
		bg, cancel := context.WithTimeout(bg, 30*time.Second)
		defer cancel()
		if err := s.push(bg, &booking, kind, roles); err != nil {
			slog.ErrorContext(bg, "staff push failed", "queue_id", booking.ID, "kind", kind, "err", err)
		}
	}()
}

// pushPayload is what the apps' service worker shows. It appears on lock
// screens, so it carries no client name or phone.
type pushPayload struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Tag   string `json:"tag"`
}

func (s *Service) push(ctx context.Context, q *queue.Queue, kind Kind, roles []user.Role) error {
	subs, err := s.repo.Recipients(ctx, q.WashingPointID, roles)
	if err != nil || len(subs) == 0 {
		return err
	}
	summaries, err := s.summaries.BookingSummaries(ctx, q.WashingPointID, []queue.Queue{*q})
	if err != nil {
		return err
	}
	payload, err := json.Marshal(payloadFor(q, kind, summaries[q.ID]))
	if err != nil {
		return err
	}
	for _, sub := range subs {
		err := s.sender.Send(ctx, webpush.Subscription{Endpoint: sub.Endpoint, P256dh: sub.P256dh, Auth: sub.Auth}, payload)
		switch {
		case errors.Is(err, webpush.ErrGone):
			if err := s.repo.Delete(ctx, sub.ID); err != nil {
				slog.ErrorContext(ctx, "dead push subscription not removed", "subscription_id", sub.ID, "err", err)
			}
		case err != nil:
			slog.ErrorContext(ctx, "staff push not delivered", "subscription_id", sub.ID, "err", err)
		}
	}
	return nil
}

func payloadFor(q *queue.Queue, kind Kind, sum queue.BookingSummary) pushPayload {
	title := "Новая запись"
	if kind == KindRequest {
		title = "Запись ждёт подтверждения"
	}
	var what []string
	for _, part := range []string{sum.Ticket, sum.CarName, sum.ServiceName} {
		if part != "" {
			what = append(what, part)
		}
	}
	when := fmt.Sprintf("%s · Бокс %d", q.ScheduledStartAt.In(clock.BusinessLocation).Format("02.01, 15:04"), q.BoxNumber)
	return pushPayload{Title: title, Body: strings.Join(what, " · ") + "\n" + when, Tag: q.ID.String()}
}
