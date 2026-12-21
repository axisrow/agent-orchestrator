package domain

import "time"

// QAVerdict is the outcome a QA pass reports. The empty verdict marks a pass
// that has not produced an outcome yet.
type QAVerdict string

// QA verdicts.
const (
	QAVerdictNone    QAVerdict = ""
	QAVerdictPassed  QAVerdict = "passed"
	QAVerdictFailed  QAVerdict = "failed"
	QAVerdictBlocked QAVerdict = "blocked"
)

// QAScenario is one user scenario a QA pass walked: the user's action, what
// was expected, what actually happened, and the evidence for it.
type QAScenario struct {
	Title    string    `json:"title"`
	Action   string    `json:"action"`
	Expected string    `json:"expected"`
	Actual   string    `json:"actual"`
	Evidence string    `json:"evidence"`
	Outcome  QAVerdict `json:"outcome"`
}

// QARun is one QA acceptance pass against a worker's PR head commit. It is
// bound to the PR and commit and carries the same status lifecycle as a
// ReviewRun, under its own verdict.
type QARun struct {
	ID            string              `json:"id"`
	SessionID     SessionID           `json:"sessionId"`
	PRURL         string              `json:"prUrl"`
	TargetSHA     string              `json:"targetSha"`
	TriggerSource ReviewTriggerSource `json:"triggerSource"`
	Status        ReviewRunStatus     `json:"status"`
	Verdict       QAVerdict           `json:"verdict"`
	Scenarios     []QAScenario        `json:"scenarios"`
	CreatedAt     time.Time           `json:"createdAt"`
	EndedAt       *time.Time          `json:"endedAt,omitempty"`
}
