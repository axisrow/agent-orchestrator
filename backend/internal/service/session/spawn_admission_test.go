package session

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

const admissionPR = "https://github.com/acme/repo/pull/7"

func newAdmissionService(t *testing.T, owner *domain.SessionRecord, claimer *fakePRClaimer, scm scmProvider) (*Service, *fakeCommander, *fakeStore) {
	t.Helper()
	st := newFakeStore()
	st.projects["mer"] = domain.ProjectRecord{ID: "mer", RepoOriginURL: "https://github.com/acme/repo"}
	if owner != nil {
		st.sessions[owner.ID] = *owner
		st.prOwners[admissionPR] = owner.ID
	}
	cmd := &fakeCommander{}
	return NewWithDeps(Deps{Manager: cmd, Store: st, PRClaimer: claimer, SCM: scm}), cmd, st
}

func openAdmissionPR() fakeSCM {
	return fakeSCM{obs: ports.SCMObservation{Fetched: true, Provider: "github", Host: "github.com", Repo: "acme/repo", PR: ports.SCMPRObservation{URL: admissionPR, Number: 7}}}
}

func refusal(err error) *apierr.Error {
	var apiErr *apierr.Error
	errors.As(err, &apiErr)
	return apiErr
}

func mergeSpawnClaim(cfg ports.SpawnConfig, project string, claim *ports.SpawnClaim) ports.SpawnConfig {
	cfg.ProjectID = domain.ProjectID(project)
	cfg.Claim = claim
	return cfg
}

// seedRowCommander stands where the manager does for a spawn against the real
// store: it creates the seed row, runs admission on it and removes the row
// when admission fails.
type seedRowCommander struct {
	fakeCommander
	store interface {
		CreateSession(context.Context, domain.SessionRecord) (domain.SessionRecord, error)
		DeleteSession(context.Context, domain.SessionID) (bool, error)
	}
	now time.Time
}

// identityCommander records the config each sequential spawn handed to the
// manager, so tests can assert what reached buildPrompt.
type identityCommander struct {
	seedRowCommander
	last ports.SpawnConfig
}

func (c *identityCommander) Spawn(ctx context.Context, cfg ports.SpawnConfig) (domain.SessionRecord, int, int, error) {
	c.last = cfg
	return c.seedRowCommander.Spawn(ctx, cfg)
}

func (c *seedRowCommander) Spawn(ctx context.Context, cfg ports.SpawnConfig) (domain.SessionRecord, int, int, error) {
	rec, err := c.store.CreateSession(ctx, domain.SessionRecord{ProjectID: cfg.ProjectID, Kind: cfg.Kind, Harness: cfg.Harness, IssueID: cfg.IssueID, ReviewOnly: cfg.ReviewOnly, Metadata: domain.SessionMetadata{TaskRole: cfg.TaskRole}, CreatedAt: c.now, UpdatedAt: c.now})
	if err != nil {
		return domain.SessionRecord{}, 0, 0, err
	}
	if cfg.Admit == nil {
		return rec, len(cfg.Prompt), 0, nil
	}
	if err := cfg.Admit(ctx, rec); err != nil {
		_, deleteErr := c.store.DeleteSession(ctx, rec.ID)
		return domain.SessionRecord{}, 0, 0, errors.Join(err, deleteErr)
	}
	return rec, len(cfg.Prompt), 0, nil
}

// Against the real store, concurrent spawns of one PR admit exactly one. The
// claim transaction is the reservation, so every other request is refused with
// the owner and leaves no session behind.
func TestSpawnClaimAdmitsOneOfConcurrentSpawns(t *testing.T) {
	st := sqlitetest.MustOpen(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertProject(ctx, domain.ProjectRecord{ID: "mer", Path: "/tmp/mer", RepoOriginURL: "https://github.com/acme/repo", RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	svc := NewWithDeps(Deps{Manager: &seedRowCommander{store: st, now: now}, Store: st, SCM: openAdmissionPR()})

	const requests = 8
	errs := make(chan error, requests)
	var wg sync.WaitGroup
	for range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _, err := svc.Spawn(ctx, mergeSpawnClaim(ports.SpawnConfig{Kind: domain.KindWorker, Harness: domain.HarnessCodex}, "mer", &ports.SpawnClaim{PR: "7", NoTakeover: true}))
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)

	sessions, err := st.ListSessions(ctx, "mer")
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions left = %d (err %v), want exactly the one that was admitted", len(sessions), err)
	}
	owner, found, err := st.PROwner(ctx, admissionPR)
	if err != nil || !found || owner != sessions[0].ID {
		t.Fatalf("PR owner = %q, %v, %v; want the remaining session %q", owner, found, err, sessions[0].ID)
	}
	admitted := 0
	for err := range errs {
		if err == nil {
			admitted++
			continue
		}
		if got := refusal(err); got == nil || got.Code != "SPAWN_PR_ALREADY_OWNED" || got.Details["ownerSessionId"] != string(owner) {
			t.Fatalf("refusal = %+v, err = %v", got, err)
		}
	}
	if admitted != 1 {
		t.Fatalf("admitted %d of %d concurrent spawns, want 1", admitted, requests)
	}
}

// A spawn that names a PR is refused before anything is created while another
// live session holds it. A review-only holder never yields, not even to an
// allowed takeover, and no owner is messaged or changed.
func TestSpawnClaimRefusesBeforeLaunch(t *testing.T) {
	worker := func(state domain.ActivityState) *domain.SessionRecord {
		return &domain.SessionRecord{ID: "mer-2", ProjectID: "mer", Kind: domain.KindWorker, Activity: domain.Activity{State: state}}
	}
	reviewer := &domain.SessionRecord{ID: "rev-1", ProjectID: "mer", Kind: domain.KindWorker, ReviewOnly: true, Activity: domain.Activity{State: domain.ActivityIdle}}

	for _, tc := range []struct {
		name       string
		owner      *domain.SessionRecord
		noTakeover bool
		wantCode   string
		wantRoute  string
	}{
		{"review-only holder", reviewer, true, "SPAWN_PR_ROLE_CONFLICT", "role-conflict"},
		{"review-only holder, takeover allowed", reviewer, false, "SPAWN_PR_ROLE_CONFLICT", "role-conflict"},
		{"idle owner", worker(domain.ActivityIdle), true, "SPAWN_PR_ALREADY_OWNED", "deliver"},
		{"busy owner", worker(domain.ActivityActive), true, "SPAWN_PR_ALREADY_OWNED", "queue"},
		{"owner waiting for the user", worker(domain.ActivityBlocked), true, "SPAWN_PR_ALREADY_OWNED", "unblock"},
		{"owner agent exited", worker(domain.ActivityExited), true, "SPAWN_PR_ALREADY_OWNED", "resume"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, cmd, _ := newAdmissionService(t, tc.owner, &fakePRClaimer{}, openAdmissionPR())
			_, _, _, err := svc.Spawn(context.Background(), ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, Claim: &ports.SpawnClaim{PR: "7", NoTakeover: tc.noTakeover}})
			got := refusal(err)
			if got == nil || got.Code != tc.wantCode || got.Details["route"] != tc.wantRoute || got.Details["ownerSessionId"] != string(tc.owner.ID) || got.Details["pr"] != admissionPR {
				t.Fatalf("refusal = %+v, err = %v", got, err)
			}
			if cmd.spawnCalls != 0 {
				t.Fatalf("spawned %d session(s) for a PR another session holds", cmd.spawnCalls)
			}
			if len(cmd.sent) != 0 || !reviewer.ReviewOnly {
				t.Fatalf("refusal messaged or changed the owner: sent=%v reviewOnly=%v", cmd.sent, reviewer.ReviewOnly)
			}
		})
	}

	ended := &domain.SessionRecord{ID: "mer-3", ProjectID: "mer", Kind: domain.KindWorker, IsTerminated: true}
	for _, tc := range []struct {
		name       string
		owner      *domain.SessionRecord
		noTakeover bool
	}{
		{"takeover allowed", worker(domain.ActivityIdle), false},
		{"owner ended", ended, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claimer := &fakePRClaimer{out: errorFreeClaimOutcome{ports.ClaimOutcome{PreviousOwner: tc.owner.ID, OwnerTerminated: tc.owner.IsTerminated}}}
			svc, cmd, _ := newAdmissionService(t, tc.owner, claimer, openAdmissionPR())
			claim := &ports.SpawnClaim{PR: "7", NoTakeover: tc.noTakeover}
			if _, _, _, err := svc.Spawn(context.Background(), ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, Claim: claim}); err != nil {
				t.Fatalf("spawn: %v", err)
			}
			if cmd.spawnCalls != 1 || claim.URL != admissionPR || len(claim.TakenOverFrom) != 1 || claim.TakenOverFrom[0] != tc.owner.ID || claim.DonorTerminated != tc.owner.IsTerminated {
				t.Fatalf("spawns=%d claim=%+v, want one spawn taking over from %s", cmd.spawnCalls, claim, tc.owner.ID)
			}
		})
	}
}

// The claim made on the seed row is the reservation. A request that arrives
// after it meets the owner before anything is created, and one that loses the
// PR in the claim itself is refused the same way.
func TestSpawnClaimReservesOncePerPR(t *testing.T) {
	claimer := &fakePRClaimer{}
	svc, cmd, st := newAdmissionService(t, nil, claimer, openAdmissionPR())
	cfg := ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, Claim: &ports.SpawnClaim{PR: "7", NoTakeover: true}}
	if _, _, _, err := svc.Spawn(context.Background(), cfg); err != nil {
		t.Fatalf("first spawn: %v", err)
	}
	if !claimer.called || claimer.gotPR.SessionID != "mer-9" || claimer.gotPR.URL != admissionPR || cfg.Claim.URL != admissionPR {
		t.Fatalf("reservation = %+v claim=%+v, want the seed row owning %s", claimer.gotPR, cfg.Claim, admissionPR)
	}

	st.prOwners[admissionPR] = "mer-9"
	st.sessions["mer-9"] = domain.SessionRecord{ID: "mer-9", ProjectID: "mer", Kind: domain.KindWorker, Activity: domain.Activity{State: domain.ActivityIdle}}
	second := &ports.SpawnClaim{PR: admissionPR, NoTakeover: true}
	_, _, _, err := svc.Spawn(context.Background(), ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, Claim: second})
	if got := refusal(err); got == nil || got.Code != "SPAWN_PR_ALREADY_OWNED" || got.Details["ownerSessionId"] != "mer-9" {
		t.Fatalf("second request = %+v, err = %v", got, err)
	}
	if cmd.spawnCalls != 1 {
		t.Fatalf("spawns = %d, want only the first", cmd.spawnCalls)
	}

	for _, tc := range []struct {
		owner    *domain.SessionRecord
		wantCode string
	}{
		{&domain.SessionRecord{ID: "mer-2", ProjectID: "mer", Kind: domain.KindWorker}, "SPAWN_PR_ALREADY_OWNED"},
		{&domain.SessionRecord{ID: "rev-1", ProjectID: "mer", Kind: domain.KindWorker, ReviewOnly: true}, "SPAWN_PR_ROLE_CONFLICT"},
	} {
		svc, _, _ := newAdmissionService(t, tc.owner, &fakePRClaimer{err: ports.PRClaimedByActiveSessionError{Owner: tc.owner.ID}}, openAdmissionPR())
		_, _, _, err := svc.Spawn(context.Background(), ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, Claim: &ports.SpawnClaim{PR: "7", NoTakeover: true}})
		if got := refusal(err); got == nil || got.Code != tc.wantCode || got.Details["ownerSessionId"] != string(tc.owner.ID) {
			t.Fatalf("request that lost the claim = %+v, err = %v", got, err)
		}
	}
}

// A PR is identified by its repository, never by the bare number.
func TestSpawnClaimIsScopedToTheCanonicalRepository(t *testing.T) {
	owner := &domain.SessionRecord{ID: "mer-2", ProjectID: "mer", Kind: domain.KindWorker}
	worker := ports.SpawnConfig{Kind: domain.KindWorker, Harness: domain.HarnessCodex}

	svc, cmd, st := newAdmissionService(t, owner, &fakePRClaimer{}, openAdmissionPR())
	st.projects["other"] = domain.ProjectRecord{ID: "other", RepoOriginURL: "https://github.com/other/repo"}
	other := &ports.SpawnClaim{PR: "7", NoTakeover: true}
	if _, _, _, err := svc.Spawn(context.Background(), mergeSpawnClaim(worker, "other", other)); err != nil {
		t.Fatalf("same number in another repository: %v", err)
	}
	if cmd.spawnCalls != 1 || other.URL != "https://github.com/other/repo/pull/7" {
		t.Fatalf("spawns=%d claim=%+v, want other/repo#7 spawned", cmd.spawnCalls, other)
	}

	st.projects["mer"] = domain.ProjectRecord{ID: "mer", RepoOriginURL: "https://github.com/acme/repo", Config: domain.ProjectConfig{CanonicalRepoURL: "https://github.com/acme/canonical"}}
	canonical := &ports.SpawnClaim{PR: "7", NoTakeover: true}
	if _, _, _, err := svc.Spawn(context.Background(), mergeSpawnClaim(worker, "mer", canonical)); err != nil {
		t.Fatalf("bare number in the canonical repository: %v", err)
	}
	if canonical.URL != "https://github.com/acme/canonical/pull/7" {
		t.Fatalf("bare number resolved to %q, want the canonical repository", canonical.URL)
	}

	foreign := &ports.SpawnClaim{PR: "https://github.com/other/repo/pull/7", NoTakeover: true}
	before := cmd.spawnCalls
	_, _, _, err := svc.Spawn(context.Background(), mergeSpawnClaim(worker, "mer", foreign))
	if !errors.Is(err, ErrProjectMismatch) || cmd.spawnCalls != before {
		t.Fatalf("PR outside the project = %v (spawns %d), want ErrProjectMismatch before launch", err, cmd.spawnCalls)
	}
}

// A spawn that cannot prove the PR is free holds instead of launching blind.
func TestSpawnClaimHoldsWhenOwnershipCannotBeChecked(t *testing.T) {
	worker := ports.SpawnConfig{Kind: domain.KindWorker, Harness: domain.HarnessCodex, Claim: &ports.SpawnClaim{PR: "7", NoTakeover: true}}

	svc, cmd, _ := newAdmissionService(t, nil, &fakePRClaimer{}, fakeSCM{fetchErr: errors.New("gh: connection reset")})
	_, _, _, err := svc.Spawn(context.Background(), mergeSpawnClaim(worker, "mer", worker.Claim))
	if !errors.Is(err, ErrSCMUnavailable) || cmd.spawnCalls != 1 {
		t.Fatalf("provider down = %v (spawns %d), want ErrSCMUnavailable from the reservation", err, cmd.spawnCalls)
	}

	svc, cmd, _ = newAdmissionService(t, nil, &fakePRClaimer{}, nil)
	_, _, _, err = svc.Spawn(context.Background(), mergeSpawnClaim(worker, "mer", worker.Claim))
	if !errors.Is(err, ErrSCMUnavailable) || cmd.spawnCalls != 0 {
		t.Fatalf("no provider = %v (spawns %d), want a hold before launch", err, cmd.spawnCalls)
	}

	svc, cmd, st := newAdmissionService(t, nil, &fakePRClaimer{}, openAdmissionPR())
	st.prOwners[admissionPR] = "ghost"
	_, _, _, err = svc.Spawn(context.Background(), mergeSpawnClaim(worker, "mer", worker.Claim))
	if err == nil || cmd.spawnCalls != 0 {
		t.Fatalf("unreadable owner = %v (spawns %d), want a hold before launch", err, cmd.spawnCalls)
	}

	svc, cmd, _ = newAdmissionService(t, nil, &fakePRClaimer{}, openAdmissionPR())
	orchestrator := mergeSpawnClaim(worker, "mer", &ports.SpawnClaim{PR: "7"})
	orchestrator.Kind = domain.KindOrchestrator
	if _, _, _, err := svc.Spawn(context.Background(), orchestrator); !errors.Is(err, ErrSessionNotClaimable) || cmd.spawnCalls != 0 {
		t.Fatalf("orchestrator claim = %v (spawns %d)", err, cmd.spawnCalls)
	}

	svc, cmd, _ = newAdmissionService(t, nil, &fakePRClaimer{}, openAdmissionPR())
	_, _, _, err = svc.Spawn(context.Background(), mergeSpawnClaim(worker, "", worker.Claim))
	if got := refusal(err); got == nil || got.Code != "STANDALONE_PROJECT_FEATURE_UNSUPPORTED" || cmd.spawnCalls != 0 {
		t.Fatalf("standalone claim = %v (spawns %d)", err, cmd.spawnCalls)
	}
}

// newRoutingService builds a session service for #713 routing guard tests:
// hostID is this daemon's stable identity, role the environment it serves.
func newRoutingService(t *testing.T, role domain.HostRole, hostID string) (*Service, *fakeCommander, *fakeStore) {
	t.Helper()
	st := newFakeStore()
	st.projects["mer"] = domain.ProjectRecord{ID: "mer", RepoOriginURL: "https://github.com/acme/repo"}
	cmd := &fakeCommander{}
	return NewWithDeps(Deps{Manager: cmd, Store: st, HostRole: role, HostID: hostID}), cmd, st
}

// A spawn addressed to another host is refused before anything exists, and a
// retry of the refused request cannot create a duplicate because nothing was
// ever stored to replay.
func TestSpawnRouteRefusesForeignHostBeforeAnythingExists(t *testing.T) {
	svc, cmd, st := newRoutingService(t, domain.HostRoleWorking, "h_working")
	cfg := ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, TargetHostID: "h_qa-stand"}
	for i := range 2 {
		_, _, _, err := svc.Spawn(context.Background(), cfg)
		if got := refusal(err); got == nil || got.Code != "HOST_IDENTITY_MISMATCH" || got.Details["targetHostId"] != "h_qa-stand" {
			t.Fatalf("retry %d: refusal = %+v, err = %v", i+1, got, err)
		}
	}
	if cmd.spawnCalls != 0 || len(st.sessions) != 0 {
		t.Fatalf("misaddressed spawn left side effects: spawns=%d sessions=%d", cmd.spawnCalls, len(st.sessions))
	}

	_, _, _, err := svc.Spawn(context.Background(), mergeSpawnClaim(cfg, "mer", &ports.SpawnClaim{PR: "7"}))
	if got := refusal(err); got == nil || got.Code != "HOST_IDENTITY_MISMATCH" || cmd.spawnCalls != 0 {
		t.Fatalf("claim spawn = %+v (spawns %d), identity must gate before the PR reservation", got, err)
	}
}

// A QA-only host refuses implementation work — explicitly or by the
// implementation default — before the session row, workspace or agent, and
// accepts an explicitly assigned QA task.
func TestManualClaudeCannotBeExactHeadQA(t *testing.T) {
	svc, cmd, st := newRoutingService(t, domain.HostRoleQAOnly, "h_qa")
	_, _, _, err := svc.Spawn(context.Background(), ports.SpawnConfig{
		ManualClaude: true, ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
		RequestedMode: domain.SessionModeTUI, TaskRole: domain.TaskRoleQA, TargetHostID: "h_qa",
		QATargetSHA: "0123456789012345678901234567890123456789", ReviewOnly: true, AutoReviewOff: true,
	})
	var got *apierr.Error
	if !errors.As(err, &got) || got.Code != "MANUAL_TASK_REFUSED" {
		t.Fatalf("combined manual/exact-head QA must be refused: %v", err)
	}
	if cmd.spawnCalls != 0 || len(st.sessions) != 0 {
		t.Fatalf("refusal created a session: %d spawns, %d sessions", cmd.spawnCalls, len(st.sessions))
	}
}

func TestQAOnlyHostRejectsImplementationBeforeLaunch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		taskRole domain.TaskRole
		wantCode string
	}{
		{"default is implementation", "", "HOST_ROLE_REJECTED"},
		{"explicit implementation", domain.TaskRoleImplementation, "HOST_ROLE_REJECTED"},
		{"unknown role", "deploy", "TASK_ROLE_INVALID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, cmd, st := newRoutingService(t, domain.HostRoleQAOnly, "h_qa")
			_, _, _, err := svc.Spawn(context.Background(), ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, TaskRole: tc.taskRole})
			if got := refusal(err); got == nil || got.Code != tc.wantCode {
				t.Fatalf("refusal = %+v, err = %v, want %s", got, err, tc.wantCode)
			}
			if cmd.spawnCalls != 0 || len(st.sessions) != 0 {
				t.Fatalf("QA-only host started work: spawns=%d sessions=%d", cmd.spawnCalls, len(st.sessions))
			}
		})
	}

	svc, cmd, _ := newRoutingService(t, domain.HostRoleQAOnly, "h_qa")
	spawned, _, _, err := svc.Spawn(context.Background(), ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, TaskRole: domain.TaskRoleQA})
	if err != nil || cmd.spawnCalls != 1 || spawned.ID != "mer-9" {
		t.Fatalf("QA task on QA-only host: spawned=%s err=%v spawns=%d, want it accepted", spawned.ID, err, cmd.spawnCalls)
	}
}

// Two synthetic profiles: the working host takes implementation and QA work
// addressed to it, the QA stand takes only the QA assignment, and each host
// refuses work addressed to the other. No infra, no agents — the fake
// commander counts what would have launched.
func TestTwoProfilesRouteByRoleAndIdentity(t *testing.T) {
	working, workingCmd, _ := newRoutingService(t, domain.HostRoleWorking, "h_working")
	qa, qaCmd, _ := newRoutingService(t, domain.HostRoleQAOnly, "h_qa")
	devTask := func(host string) ports.SpawnConfig {
		return ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, TargetHostID: host}
	}
	qaTask := func(host string) ports.SpawnConfig {
		return ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, TargetHostID: host, TaskRole: domain.TaskRoleQA}
	}

	if _, _, _, err := working.Spawn(context.Background(), devTask("h_working")); err != nil {
		t.Fatalf("dev task on working host: %v", err)
	}
	_, _, _, misaddressed := qa.Spawn(context.Background(), devTask("h_working"))
	if got := refusal(misaddressed); got == nil || got.Code != "HOST_IDENTITY_MISMATCH" || qaCmd.spawnCalls != 0 {
		t.Fatalf("dev task at QA stand = %+v (spawns %d), want identity refusal", got, qaCmd.spawnCalls)
	}
	if _, _, _, err := qa.Spawn(context.Background(), qaTask("h_qa")); err != nil {
		t.Fatalf("QA task on QA-only host: %v", err)
	}
	if _, _, _, err := working.Spawn(context.Background(), qaTask("h_working")); err != nil {
		t.Fatalf("QA task on working host: %v", err)
	}
	if workingCmd.spawnCalls != 2 || qaCmd.spawnCalls != 1 {
		t.Fatalf("launches: working=%d qa=%d, want 2 and 1", workingCmd.spawnCalls, qaCmd.spawnCalls)
	}
}

// newIssueAdmissionService wires the admission service against a store whose
// project "mer" tracks github.com/acme/repo and whose only non-admission
// session is the given issue holder.
func newIssueAdmissionService(t *testing.T, holder *domain.SessionRecord, scratch bool) (*Service, *fakeCommander) {
	t.Helper()
	st := newFakeStore()
	project := domain.ProjectRecord{ID: "mer", RepoOriginURL: "https://github.com/acme/repo"}
	if scratch {
		project.Kind = domain.ProjectKindScratch
	}
	st.projects["mer"] = project
	if holder != nil {
		st.sessions[holder.ID] = *holder
	}
	cmd := &fakeCommander{}
	return NewWithDeps(Deps{Manager: cmd, Store: st}), cmd
}

// An issue-only spawn is refused before anything is created while a live
// session of the project holds the same canonical repo+issue, however either
// side spells it. The refusal names the holder; nothing is spawned.
func TestSpawnIssueOnlyRefusesDuplicateHolder(t *testing.T) {
	holder := func(issueID string) *domain.SessionRecord {
		return &domain.SessionRecord{ID: "mer-2", ProjectID: "mer", Kind: domain.KindWorker, IssueID: domain.IssueID(issueID), Activity: domain.Activity{State: domain.ActivityIdle}}
	}
	for _, tc := range []struct {
		name       string
		holderID   string
		spawnIssue string
	}{
		{"bare number for a canonical holder", "github:acme/repo#12", "12"},
		{"issue URL for a canonical holder", "github:acme/repo#12", "https://github.com/acme/repo/issues/12"},
		{"owner/repo ref for a canonical holder", "github:acme/repo#12", "acme/repo#12"},
		{"canonical ref for a legacy bare-number holder", "12", "https://github.com/acme/repo/issues/12"},
		{"identical unparseable refs", "ISS-1", "ISS-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, cmd := newIssueAdmissionService(t, holder(tc.holderID), false)
			_, _, _, err := svc.Spawn(context.Background(), ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, IssueID: domain.IssueID(tc.spawnIssue)})
			got := refusal(err)
			if got == nil || got.Code != "SPAWN_ISSUE_ALREADY_OWNED" || got.Details["ownerSessionId"] != "mer-2" || got.Details["issue"] == nil {
				t.Fatalf("refusal = %+v, err = %v", got, err)
			}
			if cmd.spawnCalls != 0 {
				t.Fatalf("spawned %d session(s) for an issue another session holds", cmd.spawnCalls)
			}
		})
	}
}

// A holder that is not a live duplicate does not block: a terminated session,
// another issue, the same number in another repository, a different
// unparseable ref, orchestrator spawns and scratch projects all spawn.
func TestSpawnIssueOnlyAdmitsWhenTheIssueIsFree(t *testing.T) {
	for _, tc := range []struct {
		name       string
		holder     *domain.SessionRecord
		scratch    bool
		kind       domain.SessionKind
		spawnIssue string
	}{
		{"terminated holder", &domain.SessionRecord{ID: "mer-2", ProjectID: "mer", Kind: domain.KindWorker, IssueID: "github:acme/repo#12", IsTerminated: true}, false, domain.KindWorker, "12"},
		{"another issue", &domain.SessionRecord{ID: "mer-2", ProjectID: "mer", Kind: domain.KindWorker, IssueID: "github:acme/repo#12"}, false, domain.KindWorker, "13"},
		{"same number in another repository", &domain.SessionRecord{ID: "mer-2", ProjectID: "mer", Kind: domain.KindWorker, IssueID: "github:acme/repo#12"}, false, domain.KindWorker, "https://github.com/other/repo/issues/12"},
		{"different unparseable ref", &domain.SessionRecord{ID: "mer-2", ProjectID: "mer", Kind: domain.KindWorker, IssueID: "ISS-1"}, false, domain.KindWorker, "ISS-2"},
		{"orchestrator spawn", &domain.SessionRecord{ID: "mer-2", ProjectID: "mer", Kind: domain.KindWorker, IssueID: "github:acme/repo#12"}, false, domain.KindOrchestrator, "12"},
		{"scratch project", &domain.SessionRecord{ID: "mer-2", ProjectID: "mer", Kind: domain.KindWorker, IssueID: "ISS-1"}, true, domain.KindWorker, "ISS-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, cmd := newIssueAdmissionService(t, tc.holder, tc.scratch)
			if _, _, _, err := svc.Spawn(context.Background(), ports.SpawnConfig{ProjectID: "mer", Kind: tc.kind, Harness: domain.HarnessCodex, IssueID: domain.IssueID(tc.spawnIssue)}); err != nil {
				t.Fatalf("spawn: %v", err)
			}
			if cmd.spawnCalls != 1 {
				t.Fatalf("spawns = %d, want the spawn admitted", cmd.spawnCalls)
			}
		})
	}
}

// Independent scopes never block development admission: a reviewer or QA
// session holding the issue, a review-only or QA spawn on a held issue, and
// an orchestrator holder all spawn. Only two development sessions of one
// issue are a duplicate (TestSpawnIssueOnlyRefusesDuplicateHolder).
func TestSpawnIssueAllowsIndependentScopes(t *testing.T) {
	idle := domain.Activity{State: domain.ActivityIdle}
	for _, tc := range []struct {
		name       string
		holder     *domain.SessionRecord
		reviewOnly bool
		taskRole   domain.TaskRole
	}{
		{"reviewer holder, development spawn", &domain.SessionRecord{ID: "rev-1", ProjectID: "mer", Kind: domain.KindWorker, ReviewOnly: true, IssueID: "github:acme/repo#12", Activity: idle}, false, ""},
		{"QA holder, development spawn", &domain.SessionRecord{ID: "qa-1", ProjectID: "mer", Kind: domain.KindWorker, IssueID: "github:acme/repo#12", Metadata: domain.SessionMetadata{TaskRole: domain.TaskRoleQA}}, false, ""},
		{"orchestrator holder, development spawn", &domain.SessionRecord{ID: "orch-1", ProjectID: "mer", Kind: domain.KindOrchestrator, IssueID: "github:acme/repo#12"}, false, ""},
		{"development holder, review-only spawn", &domain.SessionRecord{ID: "mer-2", ProjectID: "mer", Kind: domain.KindWorker, IssueID: "github:acme/repo#12", Activity: idle}, true, ""},
		{"development holder, QA spawn", &domain.SessionRecord{ID: "mer-2", ProjectID: "mer", Kind: domain.KindWorker, IssueID: "github:acme/repo#12", Activity: idle}, false, domain.TaskRoleQA},
		{"reviewer holder, QA spawn", &domain.SessionRecord{ID: "rev-1", ProjectID: "mer", Kind: domain.KindWorker, ReviewOnly: true, IssueID: "github:acme/repo#12"}, false, domain.TaskRoleQA},
		{"reviewer holder, review-only spawn", &domain.SessionRecord{ID: "rev-1", ProjectID: "mer", Kind: domain.KindWorker, ReviewOnly: true, IssueID: "github:acme/repo#12"}, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, cmd := newIssueAdmissionService(t, tc.holder, false)
			cfg := ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, IssueID: domain.IssueID("12"), ReviewOnly: tc.reviewOnly, TaskRole: tc.taskRole}
			if _, _, _, err := svc.Spawn(context.Background(), cfg); err != nil {
				t.Fatalf("spawn: %v", err)
			}
			if cmd.spawnCalls != 1 {
				t.Fatalf("spawns = %d, want the independent scope admitted", cmd.spawnCalls)
			}
		})
	}
}

// Against the real store, concurrent issue-only spawns of one issue admit
// exactly one: the per-issue admission lock makes the holder check and the
// seed row's issue id atomic within the daemon, and every loser is refused
// with the holder before it creates anything.
func TestSpawnIssueOnlyAdmitsOneOfConcurrentSpawns(t *testing.T) {
	st := sqlitetest.MustOpen(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertProject(ctx, domain.ProjectRecord{ID: "mer", Path: "/tmp/mer", RepoOriginURL: "https://github.com/acme/repo", RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	svc := NewWithDeps(Deps{Manager: &seedRowCommander{store: st, now: now}, Store: st})

	const requests = 8
	start := make(chan struct{})
	errs := make(chan error, requests)
	var wg sync.WaitGroup
	for i := range requests {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			issue := "12"
			if i%2 == 1 {
				issue = "https://github.com/acme/repo/issues/12"
			}
			_, _, _, err := svc.Spawn(ctx, ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, IssueID: domain.IssueID(issue)})
			errs <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)

	sessions, err := st.ListSessions(ctx, "mer")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("sessions left = %d, want exactly the one that was admitted", len(sessions))
	}
	owner := string(sessions[0].ID)
	admitted := 0
	for err := range errs {
		if err == nil {
			admitted++
			continue
		}
		if got := refusal(err); got == nil || got.Code != "SPAWN_ISSUE_ALREADY_OWNED" || got.Details["ownerSessionId"] != owner {
			t.Fatalf("refusal = %+v, err = %v", got, err)
		}
	}
	if admitted != 1 {
		t.Fatalf("admitted %d of %d concurrent issue spawns, want 1", admitted, requests)
	}
}

// A holder survives a daemon restart: a fresh service reading the same store
// still refuses the duplicate without any in-memory admission state.
func TestSpawnIssueOnlyHolderSurvivesRestart(t *testing.T) {
	st := sqlitetest.MustOpen(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertProject(ctx, domain.ProjectRecord{ID: "mer", Path: "/tmp/mer", RepoOriginURL: "https://github.com/acme/repo", RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	holder, err := st.CreateSession(ctx, domain.SessionRecord{ProjectID: "mer", Kind: domain.KindWorker, IssueID: "github:acme/repo#12", CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewWithDeps(Deps{Manager: &seedRowCommander{store: st, now: now}, Store: st})
	_, _, _, err = svc.Spawn(ctx, ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, IssueID: domain.IssueID("12")})
	got := refusal(err)
	if got == nil || got.Code != "SPAWN_ISSUE_ALREADY_OWNED" || got.Details["ownerSessionId"] != string(holder.ID) {
		t.Fatalf("refusal = %+v, err = %v", got, err)
	}
	sessions, err := st.ListSessions(ctx, "mer")
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions left = %d (err %v), want only the holder", len(sessions), err)
	}
}

// A spawn that also claims a PR is the PR admission's business: it may hold an
// issue another session holds, because the PR claim is the reservation.
func TestSpawnIssueAndClaimGoesThroughPRAdmission(t *testing.T) {
	holder := &domain.SessionRecord{ID: "mer-2", ProjectID: "mer", Kind: domain.KindWorker, IssueID: "github:acme/repo#12", Activity: domain.Activity{State: domain.ActivityIdle}}
	st := newFakeStore()
	st.projects["mer"] = domain.ProjectRecord{ID: "mer", RepoOriginURL: "https://github.com/acme/repo"}
	st.sessions["mer-2"] = *holder
	cmd := &fakeCommander{}
	svc := NewWithDeps(Deps{Manager: cmd, Store: st, SCM: openAdmissionPR(), PRClaimer: &fakePRClaimer{}})
	claim := &ports.SpawnClaim{PR: "7", NoTakeover: true}
	if _, _, _, err := svc.Spawn(context.Background(), ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, IssueID: domain.IssueID("12"), Claim: claim}); err != nil {
		t.Fatalf("spawn: %v", err)
	}
	if cmd.spawnCalls != 1 || claim.URL != admissionPR {
		t.Fatalf("spawns=%d claim=%+v, want the spawn admitted with the PR claimed", cmd.spawnCalls, claim)
	}
}

// Task identity survives for every admitted scope: reviewer, QA (review-only)
// and orchestrator spawns with an issue reach the manager with the issue id
// and any prefetched context intact, so buildTaskPrompt keeps composing the
// task from the issue and AO_ISSUE_ID stays on the row. Nothing strips the
// issue id at spawn time.
func TestSpawnIssueIdentityPreservedForIndependentScopes(t *testing.T) {
	st := sqlitetest.MustOpen(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertProject(ctx, domain.ProjectRecord{ID: "mer", Path: "/tmp/mer", RepoOriginURL: "https://github.com/acme/repo", RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	cmd := &identityCommander{seedRowCommander: seedRowCommander{store: st, now: now}}
	svc := NewWithDeps(Deps{Manager: cmd, Store: st})
	for _, tc := range []struct {
		name    string
		cfg     ports.SpawnConfig
		context string
	}{
		{"reviewer without prefetched context", ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, IssueID: domain.IssueID("12"), ReviewOnly: true}, ""},
		{"reviewer with prefetched context", ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, IssueID: domain.IssueID("12"), ReviewOnly: true, IssueContext: "Issue 12 facts"}, "Issue 12 facts"},
		{"QA pass with prefetched context", ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, IssueID: domain.IssueID("12"), ReviewOnly: true, TaskRole: domain.TaskRoleQA, IssueContext: "Issue 12 facts"}, "Issue 12 facts"},
		{"public QA shape without prefetched context", ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, IssueID: domain.IssueID("12"), TaskRole: domain.TaskRoleQA}, ""},
		{"orchestrator without prefetched context", ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindOrchestrator, IssueID: domain.IssueID("12")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := svc.Spawn(context.Background(), tc.cfg); err != nil {
				t.Fatalf("spawn: %v", err)
			}
			if cmd.last.IssueID != domain.IssueID("12") || cmd.last.IssueContext != tc.context {
				t.Fatalf("manager got issue=%q context=%q, want identity preserved", cmd.last.IssueID, cmd.last.IssueContext)
			}
		})
	}
}

// A review-only row keeps its issue marker across a restart and still never
// blocks development: the scope lives on the persisted row, so the fresh
// service admits the authorized development and the same-scope duplicate
// after it is refused with the development holder.
func TestSpawnReviewOnlyMarkerDoesNotBlockDevelopmentAfterRestart(t *testing.T) {
	st := sqlitetest.MustOpen(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertProject(ctx, domain.ProjectRecord{ID: "mer", Path: "/tmp/mer", RepoOriginURL: "https://github.com/acme/repo", RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	svc := NewWithDeps(Deps{Manager: &seedRowCommander{store: st, now: now}, Store: st})
	if _, _, _, err := svc.Spawn(ctx, ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, IssueID: domain.IssueID("12"), ReviewOnly: true}); err != nil {
		t.Fatalf("reviewer spawn: %v", err)
	}
	fresh := NewWithDeps(Deps{Manager: &seedRowCommander{store: st, now: now}, Store: st})
	dev, _, _, err := fresh.Spawn(ctx, ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, IssueID: domain.IssueID("12")})
	if err != nil {
		t.Fatalf("authorized development refused by a review-only row: %v", err)
	}
	_, _, _, err = fresh.Spawn(ctx, ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, IssueID: domain.IssueID("12")})
	if got := refusal(err); got == nil || got.Code != "SPAWN_ISSUE_ALREADY_OWNED" || got.Details["ownerSessionId"] != string(dev.ID) {
		t.Fatalf("same-scope duplicate = %+v, err = %v, want the development holder", got, err)
	}
}

// The public QA shape (taskRole qa, reviewOnly false, with an issue id, with
// or without a claim) stays admitted, its task role survives a restart on the
// persisted row, and it never blocks later authorized development.
func TestSpawnQARolePersistedAcrossRestartAndDoesNotBlockDevelopment(t *testing.T) {
	st := sqlitetest.MustOpen(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertProject(ctx, domain.ProjectRecord{ID: "mer", Path: "/tmp/mer", RepoOriginURL: "https://github.com/acme/repo", RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	svc := NewWithDeps(Deps{Manager: &seedRowCommander{store: st, now: now}, Store: st})
	qa, _, _, err := svc.Spawn(ctx, ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, IssueID: domain.IssueID("12"), TaskRole: domain.TaskRoleQA})
	if err != nil {
		t.Fatalf("QA spawn: %v", err)
	}
	row, ok, err := st.GetSession(ctx, qa.ID)
	if err != nil || !ok || row.Metadata.TaskRole != domain.TaskRoleQA {
		t.Fatalf("QA row taskRole = %q (%v %v), want the persisted qa stamp", row.Metadata.TaskRole, ok, err)
	}
	claimed := &ports.SpawnClaim{PR: "7"}
	claimSvc := NewWithDeps(Deps{Manager: &seedRowCommander{store: st, now: now}, Store: st, SCM: openAdmissionPR(), PRClaimer: &fakePRClaimer{}})
	if _, _, _, err := claimSvc.Spawn(ctx, ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, IssueID: domain.IssueID("12"), TaskRole: domain.TaskRoleQA, Claim: claimed}); err != nil {
		t.Fatalf("QA claim spawn: %v", err)
	}
	if claimed.URL != admissionPR {
		t.Fatalf("claim = %+v, want the PR claimed", claimed)
	}
	fresh := NewWithDeps(Deps{Manager: &seedRowCommander{store: st, now: now}, Store: st})
	dev, _, _, err := fresh.Spawn(ctx, ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, IssueID: domain.IssueID("12")})
	if err != nil {
		t.Fatalf("authorized development refused by QA rows: %v", err)
	}
	_, _, _, err = fresh.Spawn(ctx, ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, IssueID: domain.IssueID("12")})
	if got := refusal(err); got == nil || got.Code != "SPAWN_ISSUE_ALREADY_OWNED" || got.Details["ownerSessionId"] != string(dev.ID) {
		t.Fatalf("same-scope duplicate = %+v, err = %v, want the development holder", got, err)
	}
}

// Concurrent QA and development spawns of one issue are independent scopes:
// every QA task admits without taking the lock or a marker, exactly one
// development task admits, and the rows end with a single durable marker.
func TestSpawnIssueConcurrentIndependentScopes(t *testing.T) {
	st := sqlitetest.MustOpen(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertProject(ctx, domain.ProjectRecord{ID: "mer", Path: "/tmp/mer", RepoOriginURL: "https://github.com/acme/repo", RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	svc := NewWithDeps(Deps{Manager: &seedRowCommander{store: st, now: now}, Store: st})

	const perScope = 4
	start := make(chan struct{})
	results := make(chan struct {
		qa  bool
		err error
	}, perScope*2)
	var wg sync.WaitGroup
	for i := range perScope * 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			cfg := ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, IssueID: domain.IssueID("12")}
			if i >= perScope {
				cfg.TaskRole = domain.TaskRoleQA
			}
			_, _, _, err := svc.Spawn(ctx, cfg)
			results <- struct {
				qa  bool
				err error
			}{i >= perScope, err}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)

	qaAdmitted, devRefused := 0, 0
	var owner domain.SessionID
	for r := range results {
		if r.err == nil {
			if r.qa {
				qaAdmitted++
			}
			continue
		}
		got := refusal(r.err)
		if got == nil || got.Code != "SPAWN_ISSUE_ALREADY_OWNED" {
			t.Fatalf("refusal = %+v, err = %v", got, r.err)
		}
		if r.qa {
			t.Fatalf("QA task refused: %v", r.err)
		}
		devRefused++
		if holder := domain.SessionID(got.Details["ownerSessionId"].(string)); holder == "" {
			t.Fatalf("refusal without holder: %v", r.err)
		} else if owner == "" {
			owner = holder
		} else if owner != holder {
			t.Fatalf("two development winners: %s and %s", owner, holder)
		}
	}
	if qaAdmitted != perScope || devRefused != perScope-1 {
		t.Fatalf("qaAdmitted=%d devRefused=%d, want %d and %d", qaAdmitted, devRefused, perScope, perScope-1)
	}
	sessions, err := st.ListSessions(ctx, "mer")
	if err != nil || len(sessions) != perScope+1 {
		t.Fatalf("sessions = %d (err %v), want one development holder and the QA tasks", len(sessions), err)
	}
	for _, sess := range sessions {
		if sess.IssueID != "12" {
			t.Fatalf("session %s lost its issue marker %q, want identity preserved", sess.ID, sess.IssueID)
		}
	}
}
