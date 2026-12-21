package queue

import (
	"context"

	"github.com/google/uuid"

	"q-wash-api/internal/platform/clock"
)

// BookingSummary is what a notification about a booking shows.
type BookingSummary struct {
	Ticket      string
	CarName     string
	ServiceName string
}

// BookingSummaries returns the summary of each of rows (all of one washing
// point). Tickets number a box's bookings within their day, so each day is
// read in full.
func (h *Handler) BookingSummaries(ctx context.Context, washingPointID uuid.UUID, rows []Queue) (map[uuid.UUID]BookingSummary, error) {
	wanted := make(map[uuid.UUID]bool, len(rows))
	for _, q := range rows {
		wanted[q.ID] = true
	}
	out := make(map[uuid.UUID]BookingSummary, len(rows))
	for _, q := range rows {
		if _, done := out[q.ID]; done {
			continue
		}
		dayStart, dayEnd := clock.DayBounds(q.ScheduledStartAt.In(clock.BusinessLocation))
		dayRows, err := h.repo.FindByWashingPointAndRange(ctx, washingPointID, dayStart, dayEnd)
		if err != nil {
			return nil, err
		}
		items, err := h.toDayItems(ctx, washingPointID, dayRows)
		if err != nil {
			return nil, err
		}
		for i, row := range dayRows {
			if wanted[row.ID] {
				out[row.ID] = BookingSummary{Ticket: items[i].Ticket, CarName: items[i].CarName, ServiceName: items[i].ServiceName}
			}
		}
	}
	return out, nil
}
