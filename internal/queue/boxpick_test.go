package queue

import (
	"testing"
	"time"
)

func TestPickBestFitBox(t *testing.T) {
	day := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	at := func(h, m int) time.Time { return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	book := func(box int, from, to time.Time) Queue {
		return Queue{BoxNumber: box, ScheduledStartAt: from, ScheduledEndAt: to}
	}
	open, closeAt := at(8, 0), at(20, 0)

	tests := []struct {
		name  string
		start time.Time
		end   time.Time
		boxes []int
		busy  []Queue
		want  int
		ok    bool
	}{
		{name: "empty point takes the lowest box", start: at(10, 0), end: at(11, 0), boxes: []int{1, 2, 3}, want: 1, ok: true},
		{name: "joins the box it fits against over an empty one", start: at(11, 0), end: at(12, 0), boxes: []int{1, 2},
			busy: []Queue{book(2, at(10, 0), at(11, 0))}, want: 2, ok: true},
		{name: "smaller gap wins between two used boxes", start: at(12, 0), end: at(13, 0), boxes: []int{1, 2},
			busy: []Queue{book(1, at(9, 0), at(10, 0)), book(2, at(11, 30), at(12, 0))}, want: 2, ok: true},
		{name: "gap after counts too", start: at(10, 0), end: at(11, 0), boxes: []int{1, 2},
			busy: []Queue{book(1, at(13, 0), at(14, 0)), book(2, at(11, 15), at(12, 0))}, want: 2, ok: true},
		{name: "tie goes to the lowest box", start: at(10, 0), end: at(11, 0), boxes: []int{1, 2},
			busy: []Queue{book(1, at(11, 0), at(12, 0)), book(2, at(11, 0), at(12, 0))}, want: 1, ok: true},
		{name: "occupied box is skipped", start: at(10, 0), end: at(11, 0), boxes: []int{1, 2},
			busy: []Queue{book(1, at(10, 30), at(11, 30))}, want: 2, ok: true},
		{name: "closed box is not a candidate", start: at(10, 0), end: at(11, 0), boxes: []int{2},
			busy: []Queue{book(1, at(9, 0), at(10, 0))}, want: 2, ok: true},
		{name: "overflow rows in box 0 never matter", start: at(10, 0), end: at(11, 0), boxes: []int{1},
			busy: []Queue{book(0, at(10, 0), at(11, 0))}, want: 1, ok: true},
		{name: "every box busy", start: at(10, 0), end: at(11, 0), boxes: []int{1, 2},
			busy: []Queue{book(1, at(10, 0), at(11, 0)), book(2, at(9, 30), at(10, 30))}, ok: false},
		{name: "no open boxes", start: at(10, 0), end: at(11, 0), ok: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := pickBestFitBox(tt.start, tt.end, open, closeAt, tt.boxes, tt.busy)
			if ok != tt.ok || got != tt.want {
				t.Fatalf("got box %d ok=%v, want box %d ok=%v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestPickBestFitBoxIgnoresBookingsOutsideTheWindow(t *testing.T) {
	day := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	at := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	// Afternoon window 14-20 after a break; box 1 was busy all morning, box 2
	// is empty. Both have the whole window as idle time, so box 1 wins the tie
	// rather than being pulled toward the morning booking.
	busy := []Queue{{BoxNumber: 1, ScheduledStartAt: at(9), ScheduledEndAt: at(12)}}
	got, ok := pickBestFitBox(at(15), at(16), at(14), at(20), []int{1, 2}, busy)
	if !ok || got != 1 {
		t.Fatalf("got box %d ok=%v, want box 1", got, ok)
	}
}
