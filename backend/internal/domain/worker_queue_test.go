package domain

import (
	"encoding/json"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

// Offline, single-writer model for #512. A start is a simulated dispatch,
// never a call to Spawn. The ordered rows double as the morning report.
type queueStep struct {
	Issue, Account       string // Account is provider/account.
	Depends              []TaskDependency
	Status, Reason, Next string
	Started              time.Time
	PR                   PRFacts
	Evidence             string
	Checkpoint           time.Time
	Tried                []string
}

type accountWindow struct {
	Limit, Strikes, Ramp int
	Until                time.Time
	Reason               string
}

type queueReplay struct {
	Workers  int
	Accounts map[string]accountWindow
	Steps    []queueStep
	Heavy    []string // current holder, then FIFO waiters
}

func approvedReplay(workers int, limits map[string]int, approved ...queueStep) queueReplay {
	q := queueReplay{Workers: workers, Accounts: map[string]accountWindow{}}
	for key, limit := range limits {
		q.Accounts[key] = accountWindow{Limit: limit}
	}
	seen := map[string]bool{}
	for _, s := range approved {
		if s.Issue == "" || seen[s.Issue] {
			panic("invalid replay fixture: missing or duplicate issue")
		}
		seen[s.Issue] = true
		q.Steps = append(q.Steps, queueStep{Issue: s.Issue, Account: s.Account, Depends: slices.Clone(s.Depends)})
	}
	return q
}

// The replay receives a normalized signal and optional provider deadlines.
func (q *queueReplay) throttle(key, signal string, now time.Time, retryAfter time.Duration, reset time.Time, random *rand.Rand) {
	w, ok := q.Accounts[key]
	if !ok || (signal != "429" && signal != "Rate limited · retrying") {
		return
	}
	until := now.Add(retryAfter)
	if reset.After(until) {
		until = reset
	}
	if !until.After(now) {
		base := time.Minute << min(w.Strikes, 5)
		until = now.Add(base + time.Duration(random.Int64N(int64(base/4))))
	}
	if until.After(w.Until) {
		w.Until = until
	}
	w.Strikes++
	w.Ramp = w.Limit
	w.Reason = signal
	q.Accounts[key] = w
}

func (q *queueReplay) tick(now time.Time) []string {
	var starts []string
	merged := map[string]bool{}
	active := map[string]int{}
	available := q.Workers
	for i := range q.Steps {
		s := &q.Steps[i]
		if s.Started.IsZero() {
			continue
		}
		if s.Status == "done" || s.PR.Merged {
			s.Status, s.Reason, s.Next = "done", "PR merged", s.PR.URL
			merged[s.Issue] = true
			q.release(s.Issue)
		} else if s.Status != "blocked" && !now.Before(s.Started.Add(45*time.Minute)) {
			q.block(s, "time budget exhausted")
		} else if s.Status == "running" && !now.Before(s.Checkpoint) {
			q.block(s, "no verified progress")
		} else if s.Status != "blocked" {
			available--
			active[s.Account]++
		}
	}
	for i := range q.Steps {
		s := &q.Steps[i]
		if !s.Started.IsZero() {
			continue
		}
		s.Status, s.Next = "waiting", "recheck capacity"
		dep, ready := StartUnlessHeld(s.Depends, func(id string, c TaskCriterion) bool {
			return c == CriterionPRMerged && merged[id]
		}, func() {
			w := q.Accounts[s.Account]
			switch {
			case now.Before(w.Until):
				s.Reason, s.Next = w.Reason, w.Until.Format(time.RFC3339Nano)
			case active[s.Account] >= w.Limit:
				s.Reason = "account limit"
			case available <= 0:
				s.Reason = "host limit"
			default:
				starts = append(starts, s.Issue)
				s.Started, s.Status, s.Reason, s.Next = now, "running", "", "verify PR merge"
				s.Checkpoint = now.Add(15 * time.Minute)
				available--
				active[s.Account]++
				if w.Ramp > 0 {
					w.Ramp--
					if w.Ramp == 0 {
						w.Strikes = 0
					}
					// Space subsequent starts even across repeated ticks at the same instant.
					w.Until, w.Reason = now.Add(time.Minute), "gradual restart"
					q.Accounts[s.Account] = w
				}
			}
		})
		if !ready {
			s.Reason, s.Next = "dependency "+dep.TaskID, "verify "+string(dep.Requires)
		}
	}
	return starts
}

func (q *queueReplay) block(s *queueStep, reason string) {
	s.Status, s.Reason, s.Next = "blocked", reason, "inspect evidence before replanning"
	q.release(s.Issue)
}

// Synthetic evidence IDs represent independently verified artifacts, never CPU activity.
func (q *queueReplay) checkpoint(id string, now time.Time, evidence, failedHypothesis string) {
	for i := range q.Steps {
		s := &q.Steps[i]
		if s.Issue != id || s.Status != "running" {
			continue
		}
		if failedHypothesis != "" {
			if slices.Contains(s.Tried, failedHypothesis) {
				q.block(s, "repeated hypothesis")
				return
			}
			s.Tried = append(s.Tried, failedHypothesis)
		}
		if evidence != "" && evidence != s.Evidence && !now.After(s.Checkpoint) {
			s.Evidence = evidence
			s.Checkpoint = now.Add(15 * time.Minute)
		}
		return
	}
}

func (q *queueReplay) requestHeavy(id string) {
	for i := range q.Steps {
		s := &q.Steps[i]
		if s.Issue == id && s.Status == "running" && !slices.Contains(q.Heavy, id) {
			q.Heavy = append(q.Heavy, id)
			s.Status, s.Reason, s.Next = "waiting", "heavy slot", "wait for slot"
			q.promote()
			return
		}
	}
}

func (q *queueReplay) promote() {
	if len(q.Heavy) == 0 {
		return
	}
	for i := range q.Steps {
		s := &q.Steps[i]
		if s.Issue == q.Heavy[0] {
			s.Reason, s.Next = "heavy test", "collect result"
			return
		}
	}
}

func (q *queueReplay) release(id string) {
	if i := slices.Index(q.Heavy, id); i >= 0 {
		q.Heavy = slices.Delete(q.Heavy, i, i+1)
		q.promote()
	}
}

func (q *queueReplay) finishHeavy(now time.Time, id, outcome string) {
	if len(q.Heavy) == 0 || q.Heavy[0] != id {
		return
	}
	for i := range q.Steps {
		s := &q.Steps[i]
		if s.Issue != id {
			continue
		}
		if outcome == "passed" {
			s.Checkpoint = now.Add(15 * time.Minute)
			s.Status, s.Reason, s.Next = "running", "test passed", "verify PR merge"
		} else {
			s.Status, s.Reason, s.Next = "blocked", outcome, "inspect test report"
		}
		q.release(id)
		return
	}
}

func (q *queueReplay) checkTick(t *testing.T, now time.Time, want ...string) {
	t.Helper()
	if got := q.tick(now); !slices.Equal(got, want) {
		t.Fatalf("starts %v, want %v; report %+v", got, want, q.Steps)
	}
}

func restartReplay(t *testing.T, q queueReplay) queueReplay {
	t.Helper()
	b, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	var restored queueReplay
	if err = json.Unmarshal(b, &restored); err != nil {
		t.Fatal(err)
	}
	return restored
}

func TestWorkerQueueNightReplay(t *testing.T) {
	zone, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 22, 23, 0, 0, 0, zone)
	plan := []queueStep{
		{Issue: "A", Account: "p/1"},
		{Issue: "B", Account: "p/1", Depends: []TaskDependency{{TaskID: "A", Requires: CriterionPRMerged}}},
		{Issue: "C", Account: "p/1", Depends: []TaskDependency{{TaskID: "B", Requires: CriterionPRMerged}}},
		{Issue: "unapproved", Account: "p/1"},
	}
	q := approvedReplay(2, map[string]int{"p/1": 2}, plan[:3]...)
	plan[1].Depends[0].TaskID = "changed after approval"
	q.checkTick(t, now, "A")
	q.Steps[0].PR = PRFacts{URL: "https://example.invalid/pull/1", CI: "passing"}
	q.Steps[0].Status, q.Steps[0].Reason = "waiting", "review"
	now = now.Add(5 * time.Minute)
	q.checkTick(t, now)
	if len(q.Steps) != 3 || q.Steps[1].Reason != "dependency A" || q.Steps[0].Reason != "review" {
		t.Fatal(q.Steps)
	}
	q.Steps[0].PR.Merged = true
	q.checkTick(t, now, "B")
	q = restartReplay(t, q)
	q.checkTick(t, now)
	reset := now.Add(10 * time.Minute)
	q.throttle("p/1", "429", now, time.Minute, reset, nil)
	q.Steps[1].PR.Merged = true
	q = restartReplay(t, q)
	q.checkTick(t, reset.Add(-1))
	if q.Steps[0].Next != "https://example.invalid/pull/1" || q.Steps[1].Status != "done" || q.Steps[2].Reason != "429" {
		t.Fatal(q.Steps)
	}
	q.checkTick(t, reset, "C")
	q.checkTick(t, reset)
	q.Steps[2].PR.Merged = true
	q.checkTick(t, now.Add(9*time.Hour))
	for _, s := range q.Steps {
		if s.Status != "done" {
			t.Fatal(s)
		}
		t.Log(s.Issue, s.Started.In(zone), s.Status, s.Reason)
	}
}

func TestWorkerQueueHostReplay(t *testing.T) {
	now := time.Date(2026, 12, 22, 15, 0, 0, 0, time.FixedZone("Beijing", 8*3600))
	q := approvedReplay(4, map[string]int{"p/1": 5},
		queueStep{Issue: "gpu", Account: "p/1"}, queueStep{Issue: "gate", Account: "p/1"}, queueStep{Issue: "suite", Account: "p/1"},
		queueStep{Issue: "light", Account: "p/1"}, queueStep{Issue: "more", Account: "p/1"},
		queueStep{Issue: "dependent", Account: "p/1", Depends: []TaskDependency{{TaskID: "gpu", Requires: CriterionPRMerged}}})
	q.checkTick(t, now, "gpu", "gate", "suite", "light")
	for _, id := range []string{"gpu", "gate", "suite", "gate"} {
		q.requestHeavy(id)
	}
	q.checkTick(t, now)
	if !slices.Equal(q.Heavy, []string{"gpu", "gate", "suite"}) || q.Steps[0].Reason != "heavy test" || q.Steps[1].Reason != "heavy slot" || q.Steps[2].Reason != "heavy slot" || q.Steps[3].Status != "running" || q.Steps[4].Reason != "host limit" {
		t.Fatal(q)
	}
	now = now.Add(10 * time.Minute)
	q.finishHeavy(now, "gpu", "failed")
	q.checkTick(t, now, "more")
	if q.Steps[0].Status != "blocked" || q.Steps[1].Reason != "heavy test" || q.Steps[5].Reason != "dependency gpu" {
		t.Fatal(q)
	}
	q.finishHeavy(now, "gate", "cancelled")
	if q.Steps[2].Reason != "heavy test" {
		t.Fatal(q)
	}
	now = now.Add(6 * time.Minute)
	q.finishHeavy(now, "suite", "passed")
	q.checkTick(t, now)
	if len(q.Heavy) != 0 || q.Steps[2].Status != "running" {
		t.Fatal(q)
	}
}

func TestWorkerQueueAccountReplay(t *testing.T) {
	now := time.Unix(100, 0)
	q := approvedReplay(3, map[string]int{"p/1": 2, "p/2": 1},
		queueStep{Issue: "A", Account: "p/1"}, queueStep{Issue: "B", Account: "p/1"},
		queueStep{Issue: "C", Account: "p/1"}, queueStep{Issue: "D", Account: "p/1"},
		queueStep{Issue: "E", Account: "p/2", Depends: []TaskDependency{{TaskID: "A", Requires: CriterionPRMerged}}})
	q.checkTick(t, now, "A", "B")
	if q.Steps[2].Reason != "account limit" || q.Steps[3].Reason != "account limit" {
		t.Fatal(q)
	}
	q.throttle("p/1", "429", now, time.Minute, time.Time{}, nil)
	q.Steps[0].PR.Merged = true
	q.checkTick(t, now, "E")
	if q.Steps[1].Status != "running" || q.Steps[2].Reason != "429" {
		t.Fatal(q)
	}
	q.Steps[1].PR.Merged = true
	q.checkTick(t, now.Add(time.Minute-1))
	q.checkTick(t, now.Add(time.Minute), "C")
	q.checkTick(t, now.Add(time.Minute))
	q.checkTick(t, now.Add(2*time.Minute), "D")
	random := rand.New(rand.NewPCG(1, 2))
	for _, base := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		now = now.Add(time.Hour)
		q.throttle("p/1", "Rate limited · retrying", now, 0, time.Time{}, random)
		if wait := q.Accounts["p/1"].Until.Sub(now); wait < base || wait >= base+base/4 {
			t.Fatal(wait)
		}
	}
}

func TestWorkerQueueCheckpointReplay(t *testing.T) {
	now := time.Unix(100, 0)
	q := approvedReplay(3, map[string]int{"p/1": 3}, queueStep{Issue: "loop", Account: "p/1"}, queueStep{Issue: "quiet", Account: "p/1"}, queueStep{Issue: "profile", Account: "p/1"})
	q.checkTick(t, now, "loop", "quiet", "profile")
	q.checkpoint("loop", now, "failure.log", "missing fixture")
	q = restartReplay(t, q)
	q.checkpoint("loop", now, "failure.log", "missing fixture")
	if q.Steps[0].Reason != "repeated hypothesis" || q.Steps[0].Evidence != "failure.log" || q.Steps[0].Next == "" {
		t.Fatal(q)
	}
	for i, artifact := range []string{"trace1", "trace2", "trace3", "trace4"} {
		at := now.Add(time.Duration(i+1) * 10 * time.Minute)
		q.checkpoint("profile", at, artifact, "")
		q.checkTick(t, at)
		if q.Steps[2].Status != "running" {
			t.Fatal(q)
		}
	}
	q.checkTick(t, now.Add(45*time.Minute))
	if q.Steps[1].Reason != "no verified progress" || q.Steps[2].Reason != "time budget exhausted" || q.Steps[2].Evidence != "trace4" {
		t.Fatal(q)
	}
}
