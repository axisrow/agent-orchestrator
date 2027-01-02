package tariff

import (
	"testing"
	"time"
)

func TestAdmission(t *testing.T) {
	zone, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	at := func(h, m, s int) time.Time { return time.Date(2026, 12, 31, h, m, s, 0, zone) }
	key := Scope{"GLM", "owner", "monthly", "model"}
	w := Window{Zone: zone, StartMinute: 840, EndMinute: 1080}
	p := Snapshot{Scope: key, Windows: map[Scope]Window{key: w}, QuotaAvailable: true, QuotaValidUntil: at(48, 0, 0)}
	check := func(now time.Time, want Decision) {
		t.Helper()
		if got := p.Evaluate(now.UTC()); got != want {
			t.Errorf("%v: got %+v want %+v", now, got, want)
		}
	}
	hold := Decision{WindowHold, at(18, 0, 0).UTC()}
	check(at(13, 59, 59), Decision{})
	check(at(14, 0, 0), hold)
	check(at(17, 59, 59), hold)
	check(at(18, 0, 0), Decision{})
	p.Scope.Provider = "unrelated"
	check(at(14, 0, 0), Decision{})
	p.Scope = key
	p.PlanExpires = at(15, 0, 0)
	check(at(14, 0, 0), Decision{Reason: WindowHold})
	check(at(15, 0, 0), Decision{Reason: PlanExpired})
	p.PlanExpires = time.Time{}
	w.EffectiveFrom = at(15, 0, 0)
	w.EffectiveUntil = at(16, 0, 0)
	p.Windows[key] = w
	check(at(14, 0, 0), Decision{})
	check(at(15, 0, 0), Decision{WindowHold, at(16, 0, 0).UTC()})
	check(at(16, 0, 0), Decision{})
	p.Windows[key] = Window{Zone: zone, StartMinute: 1380, EndMinute: 60}
	check(at(24, 0, 0), Decision{WindowHold, at(25, 0, 0).UTC()})
	check(at(25, 0, 0), Decision{})
	p.QuotaAvailable = false
	check(at(12, 0, 0), Decision{Reason: QuotaUnavailable})
	p.QuotaAvailable = true
	p.QuotaValidUntil = at(12, 0, 0)
	check(at(12, 0, 0), Decision{Reason: QuotaUnavailable})
}
