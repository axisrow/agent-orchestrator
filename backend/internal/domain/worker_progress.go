package domain

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// ProgressPrefix reserves versioned checkpoint notes in the durable report log.
const ProgressPrefix = "ao-progress/v1 "

const workerBudget = 45 * time.Minute

// ProgressStage pairs a criterion with its deadline relative to plan registration.
type ProgressStage struct {
	Criterion string `json:"criterion"`
	// Offset from the original plan, never from a reconnect or a heartbeat.
	BySeconds int64 `json:"bySeconds"`
}

// ProgressEvent represents one plan, confirmation, wait, failure or overdue notice.
type ProgressEvent struct {
	Plan       []ProgressStage `json:"plan,omitempty"`
	Stage      string          `json:"stage,omitempty"`
	Result     string          `json:"result,omitempty"`
	WaitingFor string          `json:"waitingFor,omitempty"`
	CheckAt    *time.Time      `json:"checkAt,omitempty"`
	Failure    string          `json:"failure,omitempty"`
	Overdue    string          `json:"overdue,omitempty"`
	// VerifiedAt is stamped only by the daemon when CreatedAt was pinned for ordering.
	VerifiedAt *time.Time `json:"verifiedAt,omitempty"`
}

// Note encodes the event as a versioned checkpoint report.
func (e ProgressEvent) Note() string {
	data, _ := json.Marshal(e)
	return ProgressPrefix + string(data)
}

// ProgressNotice uses the criterion once, keeping the notice smaller than its plan.
func ProgressNotice(stage string) string {
	return ProgressEvent{Overdue: stage}.Note()
}

// WorkerProgress reconstructs a single worker plan from durable checkpoints.
type WorkerProgress struct {
	State            string     `json:"state"`
	Stage            string     `json:"stage,omitempty"`
	Deadline         *time.Time `json:"deadline,omitempty"`
	RemainingSeconds *int64     `json:"remainingSeconds,omitempty"`
	LastResult       string     `json:"lastResult,omitempty"`
	VerifiedAt       *time.Time `json:"verifiedAt,omitempty"`
	WaitingFor       string     `json:"waitingFor,omitempty"`
	CheckAt          *time.Time `json:"checkAt,omitempty"`
	Failure          string     `json:"failure,omitempty"`
	WorkerCPU        *float64   `json:"workerCpuPercent"`
	ChildrenCPU      *float64   `json:"childrenCpuPercent"`
	plan             []ProgressStage
	index            int
	budget           TimeBudget
	lastCheckpointAt time.Time
	verified         VerifiedProgress
	seen             map[string]bool
	notified         bool
}

// ReplayProgress consumes ordered checkpoint facts for a single session.
// Only the explicit confirmation of the current criterion advances the plan.
func ReplayProgress(rows []ReportRecord) WorkerProgress {
	var p WorkerProgress
	for _, row := range rows {
		if row.State != ReportCheckpoint || !strings.HasPrefix(row.Note, ProgressPrefix) {
			continue
		}
		var e ProgressEvent
		if json.Unmarshal([]byte(strings.TrimPrefix(row.Note, ProgressPrefix)), &e) == nil {
			_ = p.Apply(e, row.CreatedAt)
		}
	}
	return p
}

// ErrProgress indicates an invalid plan or an event inconsistent with the current stage.
var ErrProgress = errors.New("expected a single plan with unique increasing checkpoints within 45m, or a fresh event for the current stage")

// Apply validates an event against the current plan before updating progress.
func (p *WorkerProgress) Apply(e ProgressEvent, at time.Time) error {
	if at.IsZero() {
		return ErrProgress
	}
	actions := 0
	for _, present := range []bool{len(e.Plan) > 0, e.Result != "", e.WaitingFor != "" || e.CheckAt != nil, e.Failure != "", e.Overdue != ""} {
		if present {
			actions++
		}
	}
	if actions != 1 {
		return ErrProgress
	}
	if len(e.Plan) > 0 {
		if len(p.plan) > 0 || e.Stage != "" {
			return ErrProgress
		}
		names := map[string]bool{}
		var previous int64
		for _, stage := range e.Plan {
			if strings.TrimSpace(stage.Criterion) == "" || names[stage.Criterion] || stage.BySeconds <= previous || stage.BySeconds > int64(workerBudget/time.Second) {
				return ErrProgress
			}
			if err := ValidateReportContent(ReportCheckpoint, ProgressNotice(stage.Criterion), "", nil); err != nil {
				return err
			}
			names[stage.Criterion] = true
			previous = stage.BySeconds
		}
		p.plan = e.Plan
		p.budget = TimeBudget{StartedAt: at, Budget: workerBudget}
		p.lastCheckpointAt = at
		p.seen = map[string]bool{}
		p.advance()
		return nil
	}
	// Older notices also stored the same criterion in Stage.
	if e.Overdue != "" && e.Stage == "" {
		e.Stage = e.Overdue
	}
	if p.Stage == "" || p.Failure != "" || e.Stage != p.Stage || at.Before(p.budget.StartedAt) {
		return ErrProgress
	}
	switch {
	case strings.TrimSpace(e.Result) != "":
		verifiedAt := at
		if e.VerifiedAt != nil {
			if e.VerifiedAt.Before(p.budget.StartedAt) || e.VerifiedAt.After(at) {
				return ErrProgress
			}
			verifiedAt = *e.VerifiedAt
		}
		next := p.verified.Record(e.Result, verifiedAt)
		if p.seen[e.Result] || next == p.verified {
			return ErrProgress
		}
		p.seen[e.Result] = true
		p.verified = next
		p.LastResult, p.VerifiedAt = next.LastID, &next.At
		p.index++
		p.WaitingFor, p.CheckAt = "", nil
		if p.index == len(p.plan) {
			p.Stage, p.Deadline = "", nil
		} else {
			p.advance()
		}
	case strings.TrimSpace(e.Failure) != "":
		p.Failure = e.Failure
		p.WaitingFor, p.CheckAt = "", nil
	case strings.TrimSpace(e.WaitingFor) != "" && e.CheckAt != nil && e.CheckAt.After(at):
		p.WaitingFor, p.CheckAt = e.WaitingFor, e.CheckAt
	case e.Overdue == p.Stage && !at.Before(*p.Deadline):
		p.notified = true
	default:
		return ErrProgress
	}
	if at.After(p.lastCheckpointAt) {
		p.lastCheckpointAt = at
	}
	// Freeze terminal budgets at the latest accepted checkpoint, not a
	// rolled-back wall clock. Keep the actual evidence timestamp unchanged.
	if p.Failure != "" || p.Stage == "" {
		p.budget.FinishedAt = p.lastCheckpointAt
	}
	return nil
}

func (p *WorkerProgress) advance() {
	stage := p.plan[p.index]
	deadline := p.budget.StartedAt.Add(time.Duration(stage.BySeconds) * time.Second)
	p.Stage, p.Deadline, p.notified = stage.Criterion, &deadline, false
}

// At also returns whether this stage needs its one durable overdue report.
func (p WorkerProgress) At(now time.Time) (WorkerProgress, bool) {
	p.State = "unknown"
	if len(p.plan) == 0 {
		return p, false
	}
	// A clock rollback cannot restore budget already spent at a durable checkpoint.
	budgetTime := now
	if budgetTime.Before(p.lastCheckpointAt) {
		budgetTime = p.lastCheckpointAt
	}
	remaining := int64(p.budget.At(budgetTime).Remaining / time.Second)
	p.RemainingSeconds = &remaining
	// A wait expires independently of the stage deadline. Its expiry alone
	// does not prove that work has resumed.
	expiredWait := p.CheckAt != nil && !now.Before(*p.CheckAt)
	if expiredWait {
		p.WaitingFor, p.CheckAt = "", nil
	}
	switch {
	case p.Failure != "":
		p.State = "failed"
	case p.Stage == "":
		p.State = "completed"
	case p.notified || !now.Before(*p.Deadline):
		// A recorded deadline breach survives clock rollback until the stage changes.
		p.State = "overdue"
		return p, !p.notified
	case p.CheckAt != nil:
		p.State = "waiting"
	case !expiredWait && !p.verified.Empty():
		p.State = "working"
	}
	return p, false
}
