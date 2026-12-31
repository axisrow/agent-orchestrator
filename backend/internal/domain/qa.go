package domain

import (
	"errors"
	"time"
)

// QAVerdict is the outcome a QA pass reports. The empty verdict marks a pass
// that has not produced an outcome yet.
type QAVerdict string

// QA verdicts.
const (
	QAVerdictNone QAVerdict = ""
	// QAVerdictPassed means every scenario did what the user expects.
	QAVerdictPassed QAVerdict = "passed"
	// QAVerdictFailed means a user step did not do what it should.
	QAVerdictFailed QAVerdict = "failed"
	// QAVerdictBlocked means the pass could not walk its scenarios: the test
	// stand was unavailable, the build was not ready, or the requirements were
	// unclear. It is not a success and says nothing about the commit.
	QAVerdictBlocked QAVerdict = "blocked"
)

// JudgesCommit reports whether the verdict says the commit does or does not
// work for the user. A blocked pass judges nothing, so it does not hold the
// commit against another attempt.
func (v QAVerdict) JudgesCommit() bool {
	return v == QAVerdictPassed || v == QAVerdictFailed
}

// ReportVerdict derives the verdict of a pass from its scenarios: any failed
// scenario fails the pass, otherwise any blocked one blocks it, otherwise the
// pass passed. A report without scenarios has no verdict.
func ReportVerdict(scenarios []QAScenario) QAVerdict {
	if len(scenarios) == 0 {
		return QAVerdictNone
	}
	verdict := QAVerdictPassed
	for _, scenario := range scenarios {
		switch scenario.Outcome {
		case QAVerdictFailed:
			return QAVerdictFailed
		case QAVerdictBlocked:
			verdict = QAVerdictBlocked
		}
	}
	return verdict
}

// QAScenario is one user scenario a QA pass walked: the user's action, what
// was expected, what actually happened, and the evidence for it.
type QAScenario struct {
	Title               string                  `json:"title"`
	Action              string                  `json:"action"`
	Expected            string                  `json:"expected"`
	Actual              string                  `json:"actual"`
	Evidence            string                  `json:"evidence"`
	Outcome             QAVerdict               `json:"outcome"`
	IntegrationRequired bool                    `json:"integrationRequired,omitempty"`
	Integration         QAIntegrationPreflight `json:"integration,omitempty"`
}

// QAComponentIdentity identifies one built component by its displayed version
// and immutable build identifier.
type QAComponentIdentity struct {
	Version string `json:"version"`
	Build   string `json:"build"`
}

// QAComponentPreflight records the expected and observed identity for one
// running component. Compatibility must be declared separately when identities
// differ.
type QAComponentPreflight struct {
	Expected               QAComponentIdentity `json:"expected"`
	Running                QAComponentIdentity `json:"running"`
	Compatibility          string              `json:"compatibility,omitempty"`
	CompatibilityEvidence  string              `json:"compatibilityEvidence,omitempty"`
}

// QAIntegrationPreflight binds component identity evidence to one isolated
// target. Evidence points to the receipt for the observed running identities.
type QAIntegrationPreflight struct {
	ExpectedTarget string                `json:"expectedTarget"`
	RunningTarget  string                `json:"runningTarget"`
	Evidence       string                `json:"evidence"`
	Desktop        QAComponentPreflight  `json:"desktop"`
	Daemon         QAComponentPreflight  `json:"daemon"`
	HostAdapter    QAComponentPreflight  `json:"hostAdapter"`
}

// QARun is one QA acceptance pass against a worker's PR head commit. It is
// bound to the PR and commit and carries the same status lifecycle as a
// ReviewRun, under its own verdict.
type QARun struct {
	ID        string    `json:"id"`
	SessionID SessionID `json:"sessionId"`
	PRURL     string    `json:"prUrl"`
	TargetSHA string    `json:"targetSha"`
	// QASessionID is the QA worker session started for the pass. Empty on a
	// running pass means its session was never recorded.
	QASessionID   SessionID           `json:"qaSessionId,omitempty"`
	TriggerSource ReviewTriggerSource `json:"triggerSource"`
	Status        ReviewRunStatus     `json:"status"`
	Verdict       QAVerdict           `json:"verdict"`
	Scenarios     []QAScenario        `json:"scenarios"`
	FailureReason string              `json:"failureReason,omitempty"`
	CreatedAt     time.Time           `json:"createdAt"`
	EndedAt       *time.Time          `json:"endedAt,omitempty"`
}

// ErrDuplicateQARun is returned by InsertQARun when another pass already
// holds the same PR head: it is running or has judged the commit.
var ErrDuplicateQARun = errors.New("domain: QA run already holds this PR head")
