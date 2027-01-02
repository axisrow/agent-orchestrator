package qa

import (
	"fmt"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

const (
	prURL  = "https://github.com/example/repo/pull/7"
	oldSHA = "1111111111111111111111111111111111111111"
	newSHA = "2222222222222222222222222222222222222222"
)

func openPR(sha string) domain.PullRequest {
	return domain.PullRequest{URL: prURL, Number: 7, HeadSHA: sha}
}

func approval(sha string) domain.ReviewRun {
	return domain.ReviewRun{PRURL: prURL, TargetSHA: sha, Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved}
}

func pass(sha string, status domain.ReviewRunStatus, verdict domain.QAVerdict) domain.QARun {
	return domain.QARun{ID: "qa-1", PRURL: prURL, TargetSHA: sha, Status: status, Verdict: verdict, CreatedAt: time.Unix(1, 0)}
}

func describe(run *domain.QARun) string {
	if run == nil {
		return "-"
	}
	return run.TargetSHA[:4] + ":" + string(run.Status) + ":" + string(run.Verdict)
}

func summary(state PRQAState) string {
	return fmt.Sprintf("sha=%s can=%t auto=%t reason=%q run=%s stale=%s",
		state.TargetSHA[:4], state.CanStart, state.AutoStart, state.Reason, describe(state.Run), describe(state.StaleRun))
}

func summaries(states []PRQAState) string {
	out := ""
	for _, state := range states {
		out += "\n " + summary(state)
	}
	return out
}

func TestPlan(t *testing.T) {
	changesRequested := domain.ReviewRun{PRURL: prURL, TargetSHA: newSHA, Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested}
	otherPRApproval := domain.ReviewRun{PRURL: "https://github.com/example/repo/pull/8", TargetSHA: newSHA, Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved}
	cases := []struct {
		name    string
		mode    Mode
		pr      domain.PullRequest
		reviews []domain.ReviewRun
		runs    []domain.QARun
		want    string
	}{
		{
			name: "no approval starts nothing in auto", mode: ModeAuto, pr: openPR(newSHA),
			want: `sha=2222 can=false auto=false reason="not_approved" run=- stale=-`,
		},
		{
			name: "no approval shows no button in manual", mode: ModeManual, pr: openPR(newSHA),
			want: `sha=2222 can=false auto=false reason="not_approved" run=- stale=-`,
		},
		{
			name: "changes requested is not an approval", mode: ModeAuto, pr: openPR(newSHA), reviews: []domain.ReviewRun{changesRequested},
			want: `sha=2222 can=false auto=false reason="not_approved" run=- stale=-`,
		},
		{
			name: "approval of another PR does not count", mode: ModeAuto, pr: openPR(newSHA), reviews: []domain.ReviewRun{otherPRApproval},
			want: `sha=2222 can=false auto=false reason="not_approved" run=- stale=-`,
		},
		{
			name: "approval of an earlier commit does not reach the new head", mode: ModeAuto, pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(oldSHA)},
			want:    `sha=2222 can=false auto=false reason="not_approved" run=- stale=-`,
		},
		{
			name: "approved head starts once in auto", mode: ModeAuto, pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(newSHA)},
			want:    `sha=2222 can=true auto=true reason="" run=- stale=-`,
		},
		{
			name: "approved head shows the button and starts nothing in manual", mode: ModeManual, pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(newSHA)},
			want:    `sha=2222 can=true auto=false reason="" run=- stale=-`,
		},
		{
			name: "off starts nothing", mode: ModeOff, pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(newSHA)},
			want:    `sha=2222 can=false auto=false reason="disabled" run=- stale=-`,
		},
		{
			name: "running pass blocks a repeated event in auto", mode: ModeAuto, pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(newSHA)},
			runs:    []domain.QARun{pass(newSHA, domain.ReviewRunRunning, "")},
			want:    `sha=2222 can=false auto=false reason="run_exists" run=2222:running: stale=-`,
		},
		{
			name: "running pass blocks a second click in manual", mode: ModeManual, pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(newSHA)},
			runs:    []domain.QARun{pass(newSHA, domain.ReviewRunRunning, "")},
			want:    `sha=2222 can=false auto=false reason="run_exists" run=2222:running: stale=-`,
		},
		{
			name: "verdict on the same head is final in auto", mode: ModeAuto, pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(newSHA)},
			runs:    []domain.QARun{pass(newSHA, domain.ReviewRunComplete, domain.QAVerdictFailed)},
			want:    `sha=2222 can=false auto=false reason="run_exists" run=2222:complete:failed stale=-`,
		},
		{
			name: "delivered verdict on the same head is final in manual", mode: ModeManual, pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(newSHA)},
			runs:    []domain.QARun{pass(newSHA, domain.ReviewRunDelivered, domain.QAVerdictPassed)},
			want:    `sha=2222 can=false auto=false reason="run_exists" run=2222:delivered:passed stale=-`,
		},
		{
			name: "failed pass releases the head for another attempt", mode: ModeManual, pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(newSHA)},
			runs:    []domain.QARun{pass(newSHA, domain.ReviewRunFailed, "")},
			want:    `sha=2222 can=true auto=false reason="" run=2222:failed: stale=-`,
		},
		{
			name: "failed pass is not repeated by the daemon", mode: ModeAuto, pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(newSHA)},
			runs:    []domain.QARun{pass(newSHA, domain.ReviewRunFailed, "")},
			want:    `sha=2222 can=true auto=false reason="" run=2222:failed: stale=-`,
		},
		{
			name: "cancelled pass releases the head for another attempt", mode: ModeManual, pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(newSHA)},
			runs:    []domain.QARun{pass(newSHA, domain.ReviewRunCancelled, "")},
			want:    `sha=2222 can=true auto=false reason="" run=2222:cancelled: stale=-`,
		},
		{
			name: "blocked pass may be repeated by hand", mode: ModeManual, pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(newSHA)},
			runs:    []domain.QARun{pass(newSHA, domain.ReviewRunComplete, domain.QAVerdictBlocked)},
			want:    `sha=2222 can=true auto=false reason="" run=2222:complete:blocked stale=-`,
		},
		{
			name: "blocked pass is not repeated by the daemon", mode: ModeAuto, pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(newSHA)},
			runs:    []domain.QARun{pass(newSHA, domain.ReviewRunDelivered, domain.QAVerdictBlocked)},
			want:    `sha=2222 can=true auto=false reason="" run=2222:delivered:blocked stale=-`,
		},
		{
			name: "passed verdict is final in manual", mode: ModeManual, pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(newSHA)},
			runs:    []domain.QARun{pass(newSHA, domain.ReviewRunComplete, domain.QAVerdictPassed)},
			want:    `sha=2222 can=false auto=false reason="run_exists" run=2222:complete:passed stale=-`,
		},
		{
			name: "empty mode keeps the gate closed on an approved head", mode: Mode(""), pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(newSHA)},
			want:    `sha=2222 can=false auto=false reason="disabled" run=- stale=-`,
		},
		{
			name: "unknown mode keeps the gate closed even where a retry would be due", mode: Mode("yolo"), pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(newSHA)},
			runs:    []domain.QARun{pass(newSHA, domain.ReviewRunComplete, domain.QAVerdictBlocked)},
			want:    `sha=2222 can=false auto=false reason="disabled" run=2222:complete:blocked stale=-`,
		},
		{
			name: "blocked pass on the old head stays stale and is not inherited", mode: ModeAuto, pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(newSHA)},
			runs:    []domain.QARun{pass(oldSHA, domain.ReviewRunComplete, domain.QAVerdictBlocked)},
			want:    `sha=2222 can=true auto=true reason="" run=- stale=1111:complete:blocked`,
		},
		{
			name: "new head inherits neither the old verdict nor the old approval", mode: ModeAuto, pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(oldSHA)},
			runs:    []domain.QARun{pass(oldSHA, domain.ReviewRunComplete, domain.QAVerdictFailed)},
			want:    `sha=2222 can=false auto=false reason="not_approved" run=- stale=1111:complete:failed`,
		},
		{
			name: "new approved head starts fresh and keeps the old pass as stale", mode: ModeAuto, pr: openPR(newSHA),
			reviews: []domain.ReviewRun{approval(newSHA)},
			runs:    []domain.QARun{pass(oldSHA, domain.ReviewRunComplete, domain.QAVerdictPassed)},
			want:    `sha=2222 can=true auto=true reason="" run=- stale=1111:complete:passed`,
		},
		{
			name: "merged PR never starts", mode: ModeAuto,
			pr:      domain.PullRequest{URL: prURL, Number: 7, HeadSHA: newSHA, Merged: true},
			reviews: []domain.ReviewRun{approval(newSHA)},
			want:    `sha=2222 can=false auto=false reason="not_approved" run=- stale=-`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			states := Plan(tc.mode, []domain.PullRequest{tc.pr}, tc.reviews, tc.runs)
			if len(states) != 1 || summary(states[0]) != tc.want {
				t.Fatalf("Plan() = %d state(s) %s\nwant: %s", len(states), summaries(states), tc.want)
			}
		})
	}
}

// A replay (a repeated review event or a daemon restart) reads the same
// durable facts, so once the pass it started is recorded it starts no second.
func TestReplayAfterStartStartsNoSecondPass(t *testing.T) {
	prs := []domain.PullRequest{openPR(newSHA)}
	reviews := []domain.ReviewRun{approval(newSHA)}

	before := Plan(ModeAuto, prs, reviews, nil)[0]
	recorded := pass(newSHA, domain.ReviewRunRunning, "")
	after := Plan(ModeAuto, prs, reviews, []domain.QARun{recorded})[0]
	restarted := Plan(ModeAuto, prs, reviews, []domain.QARun{recorded})[0]

	if !before.AutoStart || after.AutoStart || restarted.AutoStart {
		t.Fatalf("auto start before=%t after=%t restarted=%t, want true false false", before.AutoStart, after.AutoStart, restarted.AutoStart)
	}
	if after.Run == nil || after.Run.ID != recorded.ID {
		t.Fatalf("replay run = %v, want the recorded pass %q", after.Run, recorded.ID)
	}
}

func TestPlanRequiresCompletedApproval(t *testing.T) {
	for _, tt := range []struct {
		status    domain.ReviewRunStatus
		wantStart bool
	}{
		{domain.ReviewRunFailed, false},
		{domain.ReviewRunCancelled, false},
		{domain.ReviewRunRunning, false},
		{"", false},
		{domain.ReviewRunComplete, true},
		{domain.ReviewRunDelivered, true},
	} {
		t.Run("status="+string(tt.status), func(t *testing.T) {
			run := approval(newSHA)
			run.Status = tt.status
			got := Plan(ModeAuto, []domain.PullRequest{openPR(newSHA)}, []domain.ReviewRun{run}, nil)[0]
			if got.CanStart != tt.wantStart || got.AutoStart != tt.wantStart || (!tt.wantStart && got.Reason != QAReasonNotApproved) {
				t.Fatalf("want start=%t, got %s", tt.wantStart, summary(got))
			}
		})
	}
}
