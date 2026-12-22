package domain

import "time"

// VerifiedProgress is the last confirmed result unit of a worker, separate
// from CPU, terminal output and spinners. Only an explicit Record of a result
// moves it; a live process and fresh output have no way to touch it, so a
// headless reader can tell progress from busyness.
type VerifiedProgress struct {
	LastID string
	At     time.Time
}

// Empty reports whether nothing has been verified yet. Unknown stays unknown:
// it is not a zero time and not "no progress since start".
func (p VerifiedProgress) Empty() bool {
	return p.LastID == "" || p.At.IsZero()
}

// Record confirms the result unit id at now and returns the new state. A
// repeat of an already confirmed id is a no-op, so replayed events never move
// the last-verified time. An empty id or an unknown time is not a result and
// changes nothing.
func (p VerifiedProgress) Record(id string, at time.Time) VerifiedProgress {
	if id == "" || at.IsZero() {
		return p
	}
	if id == p.LastID {
		return p
	}
	return VerifiedProgress{LastID: id, At: at}
}
