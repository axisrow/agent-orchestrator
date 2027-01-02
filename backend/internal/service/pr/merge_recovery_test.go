package pr

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestActionServiceMerge_ReviewOutageRestart(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if store != nil {
			if err := store.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	now := time.Now().UTC().Truncate(time.Second)
	if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "demo", Path: t.TempDir(), RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	session, err := store.CreateSession(ctx, domain.SessionRecord{ProjectID: "demo", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	pr, scm := mergeableActionFixture()
	pr.SessionID = session.ID
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	seq, err := store.LatestSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}

	scm.reviewErr = errors.New("review endpoint unavailable")
	merged := &scm.observation.PR
	merged.Merged = true
	merged.MergeCommitSHA = strings.Repeat("c", 40)
	merged.MergedAtProvider = now
	req := MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA}
	service := func() *ActionService {
		return NewActionService(ActionDeps{Store: store, MergeWriter: store, Reader: scm, Merger: scm, RetryBackoff: time.Millisecond})
	}
	result, err := service().Merge(ctx, req)
	if err != nil || result.State != domain.PRStateMerged {
		t.Fatalf("recovery: state=%s err=%v", result.State, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = sqlite.Open(dir)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := service().Merge(ctx, req); !errors.Is(err, ErrPRNotMergeable) {
		t.Fatalf("replay: %v", err)
	}
	if scm.fetchCalls != 1 || scm.reviewCalls != 0 || scm.mergeCalls != 0 {
		t.Fatalf("fetch=%d reviews=%d merges=%d", scm.fetchCalls, scm.reviewCalls, scm.mergeCalls)
	}
	row, found, err := store.GetPR(ctx, pr.URL)
	if err != nil || !found || !row.Merged || row.HeadSHA != pr.HeadSHA || row.MergeCommitSHA != merged.MergeCommitSHA || !row.MergedAtProvider.Equal(merged.MergedAtProvider) {
		t.Fatalf("reopened PR=%+v found=%v err=%v", row, found, err)
	}
	events, err := store.EventsAfter(ctx, seq, 2)
	if err != nil || len(events) != 1 || events[0].Type != cdc.EventPRUpdated {
		t.Fatalf("want one durable PR update, got %v err=%v", events, err)
	}
	var update struct{ URL, State string }
	if err := json.Unmarshal(events[0].Payload, &update); err != nil || update.URL != pr.URL || update.State != "merged" {
		t.Fatalf("unexpected PR update: %+v err=%v", update, err)
	}
}
