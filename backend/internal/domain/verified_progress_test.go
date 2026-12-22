package domain

import (
	"testing"
	"time"
)

func TestVerifiedProgressOnlyConfirmedEventsMoveIt(t *testing.T) {
	base := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	var p VerifiedProgress
	if !p.Empty() || !p.At.IsZero() {
		t.Fatalf("fresh state = %+v, want empty with zero time", p)
	}
	if p.Record("", base.Add(5*time.Minute)) != p || p.Record("run-1", time.Time{}) != p {
		t.Fatalf("an empty id or unknown time changed the state: %+v", p)
	}
	p = p.Record("run-1", base)
	if p.Empty() || p.LastID != "run-1" || !p.At.Equal(base) {
		t.Fatalf("after the first result = %+v", p)
	}
	for _, at := range []time.Time{base.Add(time.Second), base.Add(time.Hour)} {
		if p = p.Record("run-1", at); !p.At.Equal(base) {
			t.Fatalf("repeat of run-1 at %v moved the time to %v", at, p.At)
		}
	}
	p = p.Record("run-2", base.Add(30*time.Minute))
	if p.LastID != "run-2" || !p.At.Equal(base.Add(30*time.Minute)) {
		t.Fatalf("a new result did not move the state: %+v", p)
	}
	if p = p.Record("run-0", base.Add(time.Second)); p.LastID != "run-2" || !p.At.Equal(base.Add(30*time.Minute)) {
		t.Fatalf("a late id moved the state backwards: %+v", p)
	}
	if p = p.Record("run-3", base.Add(30*time.Minute)); p.LastID != "run-3" || !p.At.Equal(base.Add(30*time.Minute)) {
		t.Fatalf("a result at the same instant was dropped: %+v", p)
	}
}

func TestVerifiedProgressRecordKeepsOldValueUnchanged(t *testing.T) {
	base := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	p := VerifiedProgress{}.Record("run-1", base)
	q := p.Record("run-2", base.Add(time.Minute))
	if p.LastID != "run-1" || !p.At.Equal(base) {
		t.Fatalf("Record mutated the receiver: %+v", p)
	}
	if q.LastID != "run-2" || !q.At.Equal(base.Add(time.Minute)) {
		t.Fatalf("Record lost the new state: %+v", q)
	}
}
