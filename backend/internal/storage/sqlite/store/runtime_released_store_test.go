package store_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// The released launch is written only by its narrow write, only while it is
// the session's current launch, and a full-row update leaves it in place.
func TestSessionRuntimeReleaseNamesTheCurrentLaunchOnly(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "released")
	rec := sampleRecord("released")
	rec.Metadata.RuntimeLaunchID = "launch-1"
	session, err := s.CreateSession(ctx, rec)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	if ok, err := s.SetSessionRuntimeReleased(ctx, session.ID, "launch-0"); err != nil || ok {
		t.Fatalf("release of a launch that is not current: ok=%v err=%v", ok, err)
	}
	if ok, err := s.SetSessionRuntimeReleased(ctx, session.ID, "launch-1"); err != nil || !ok {
		t.Fatalf("release the current launch: ok=%v err=%v", ok, err)
	}
	got, _, err := s.GetSession(ctx, session.ID)
	if err != nil || got.Metadata.RuntimeReleasedLaunchID != "launch-1" {
		t.Fatalf("released launch = %q err=%v, want launch-1", got.Metadata.RuntimeReleasedLaunchID, err)
	}

	got.Metadata.RuntimeReleasedLaunchID = ""
	got.DisplayName = "renamed"
	if err := s.UpdateSession(ctx, got); err != nil {
		t.Fatalf("update session: %v", err)
	}
	after, _, _ := s.GetSession(ctx, session.ID)
	if after.Metadata.RuntimeReleasedLaunchID != "launch-1" {
		t.Fatalf("a full-row update cleared the release: %q", after.Metadata.RuntimeReleasedLaunchID)
	}
}

func TestRetainUnconfirmedSpawnOwnerPersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if s != nil {
			if err := s.Close(); err != nil {
				t.Errorf("close store: %v", err)
			}
		}
	})
	seedProject(t, s, "preserve")
	seed := sampleRecord("preserve")
	seed.Metadata = domain.SessionMetadata{}
	seed.Activity.State = domain.ActivityIdle
	seed.Mode = domain.SessionModeTUI
	seed.IssueID = "github:mer/demo#1"
	created, err := s.CreateSession(ctx, seed)
	if err != nil {
		t.Fatal(err)
	}
	owner := domain.SessionMetadata{Branch: "ao/task", WorkspacePath: "/ws/owned", WorkspaceRepoPath: "/repo",
		RuntimeHandleID: "handle-A", RuntimeLaunchID: "launch-A"}
	if retained, err := s.RetainUnconfirmedSpawnOwner(ctx, created, owner); err != nil || !retained {
		t.Fatalf("retain possible owner: retained=%v err=%v", retained, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = nil
	s, err = sqlite.OpenPreMigrated(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, found, err := s.GetSession(ctx, created.ID)
	if err != nil || !found {
		t.Fatalf("reopened owner: found=%v err=%v", found, err)
	}
	if !got.CreatedAt.Equal(created.CreatedAt) || got.IsTerminated || got.RuntimeReleased() ||
		got.Metadata.RuntimeHandleID != owner.RuntimeHandleID || got.Metadata.RuntimeLaunchID != owner.RuntimeLaunchID ||
		got.Metadata.WorkspacePath != owner.WorkspacePath || got.Metadata.WorkspaceRepoPath != owner.WorkspaceRepoPath ||
		got.Metadata.Branch != owner.Branch || !got.LaunchClaimed() || got.IssueID != seed.IssueID ||
		got.Activity != created.Activity || !got.FirstSignalAt.Equal(created.FirstSignalAt) ||
		got.AutomationLaunchCompleted || got.ClientRequestCommitted {
		t.Fatalf("retention changed lifecycle or lost ownership: %+v", got)
	}
	if removed, err := s.DeleteSession(ctx, got.ID); err != nil || removed {
		t.Fatalf("reopened possible owner was seed-deletable: removed=%v err=%v", removed, err)
	}
}

func TestRetainUnconfirmedSpawnOwnerRejectsChangedOwner(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	seedProject(t, s, "preserve")
	owner := domain.SessionMetadata{Branch: "ao/task", WorkspacePath: "/ws/owned", WorkspaceRepoPath: "/repo",
		RuntimeHandleID: "handle-A", RuntimeLaunchID: "launch-A"}
	for _, tc := range []struct {
		name       string
		mutate     func(*domain.SessionRecord)
		staleBirth bool
		incomplete bool
	}{
		{name: "another row birth", staleBirth: true},
		{name: "missing launch", incomplete: true},
		{name: "terminated", mutate: func(r *domain.SessionRecord) { r.IsTerminated = true }},
		{name: "exited", mutate: func(r *domain.SessionRecord) { r.Activity.State = domain.ActivityExited }},
		{name: "chat owner", mutate: func(r *domain.SessionRecord) { r.Mode = domain.SessionModeChat }},
		{name: "foreign handle", mutate: func(r *domain.SessionRecord) { r.Metadata.RuntimeHandleID = "handle-B" }},
		{name: "foreign launch", mutate: func(r *domain.SessionRecord) { r.Metadata.RuntimeLaunchID = "launch-B" }},
		{name: "foreign workspace", mutate: func(r *domain.SessionRecord) { r.Metadata.WorkspacePath = "/ws/foreign" }},
		{name: "foreign repository", mutate: func(r *domain.SessionRecord) { r.Metadata.WorkspaceRepoPath = "/repo/foreign" }},
		{name: "foreign branch", mutate: func(r *domain.SessionRecord) { r.Metadata.Branch = "other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seed := sampleRecord("preserve")
			seed.Metadata = domain.SessionMetadata{}
			seed.Mode = domain.SessionModeTUI
			seed.Activity.State = domain.ActivityIdle
			if tc.mutate != nil {
				tc.mutate(&seed)
			}
			created, err := s.CreateSession(ctx, seed)
			if err != nil {
				t.Fatal(err)
			}
			before, found, err := s.GetSession(ctx, created.ID)
			if err != nil || !found {
				t.Fatalf("get seed: found=%v err=%v", found, err)
			}
			request := created
			metadata := owner
			if tc.staleBirth {
				request.CreatedAt = request.CreatedAt.Add(-time.Second)
			}
			if tc.incomplete {
				metadata.RuntimeLaunchID = ""
			}
			// Use a TUI, nonterminated request even for rows whose current
			// durable owner changed, so the SQL predicate (not just validation)
			// must reject the stale request.
			request.Mode = domain.SessionModeTUI
			request.IsTerminated = false
			if retained, err := s.RetainUnconfirmedSpawnOwner(ctx, request, metadata); err != nil || retained {
				t.Fatalf("retention accepted foreign/invalid owner: retained=%v err=%v", retained, err)
			}
			after, found, err := s.GetSession(ctx, created.ID)
			if err != nil || !found || !reflect.DeepEqual(before, after) {
				t.Fatalf("rejected retention mutated row: before=%+v after=%+v found=%v err=%v", before, after, found, err)
			}
		})
	}
}
