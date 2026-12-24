package queue

import "time"

// pickBestFitBox chooses which box takes a new booking [start, end) inside the
// operating window [winStart, winEnd) it falls in. Candidates are openBoxes
// with no overlapping booking in busy. The winner leaves the least idle time
// around the booking: the gap back to the previous booking in that box (or to
// the window's start) plus the gap on to the next one (or to the window's
// end). That packs bookings into boxes already in use and keeps a whole empty
// box for a long service. Ties go to the lowest box number. ok is false when
// no box is free.
func pickBestFitBox(start, end, winStart, winEnd time.Time, openBoxes []int, busy []Queue) (box int, ok bool) {
	best := time.Duration(-1)
	for _, candidate := range openBoxes {
		before, after := start.Sub(winStart), winEnd.Sub(end)
		free := true
		for _, b := range busy {
			if b.BoxNumber != candidate {
				continue
			}
			if b.ScheduledStartAt.Before(end) && b.ScheduledEndAt.After(start) {
				free = false
				break
			}
			if !b.ScheduledEndAt.After(start) {
				if gap := start.Sub(b.ScheduledEndAt); gap < before {
					before = gap
				}
			} else if gap := b.ScheduledStartAt.Sub(end); gap < after {
				after = gap
			}
		}
		if !free {
			continue
		}
		if score := before + after; best < 0 || score < best {
			best, box, ok = score, candidate, true
		}
	}
	return box, ok
}
