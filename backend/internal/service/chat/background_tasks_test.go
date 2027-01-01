package chat_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	chatsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/chat"
)

type backgroundConversation struct {
	*fakeConversation
	tasks      []ports.ChatBackgroundTask
	err        error
	calls      int
	duringRead func()
}

func (c *backgroundConversation) BackgroundTasks(context.Context) ([]ports.ChatBackgroundTask, error) {
	c.calls++
	if c.duringRead != nil {
		c.duringRead()
	}
	return c.tasks, c.err
}

func TestBackgroundTasksSurviveTurnSettlementAndShareControllerCache(t *testing.T) {
	conv := &backgroundConversation{fakeConversation: newFakeConversation(), tasks: []ports.ChatBackgroundTask{{ID: "shell", Kind: "shell", State: "running"}}}
	h := newHarnessWithConversation(t, conv)
	for range 2 {
		reading, err := h.svc.BackgroundTasks(context.Background(), testSession)
		if err != nil || reading.Availability != "ready" || len(reading.Tasks) != 1 || reading.Tasks[0].ID != "shell" {
			t.Fatalf("reading=%+v err=%v", reading, err)
		}
	}
	if conv.calls != 1 {
		t.Fatalf("provider reads=%d; want shared cache", conv.calls)
	}
	h.advance(2 * time.Second)
	conv.tasks = nil
	reading, err := h.svc.BackgroundTasks(context.Background(), testSession)
	if err != nil || reading.Availability != "ready" || reading.Tasks == nil || len(reading.Tasks) != 0 {
		t.Fatalf("empty reading=%+v err=%v", reading, err)
	}
}

func TestBackgroundTasksUnavailableDoesNotWakeAController(t *testing.T) {
	h := newHarness(t)
	reading, err := h.svc.BackgroundTasks(context.Background(), testSession)
	if err != nil || reading.Availability != "unavailable" {
		t.Fatalf("unsupported=%+v err=%v", reading, err)
	}
	if err := h.svc.Stop(context.Background(), testSession); err != nil {
		t.Fatal(err)
	}
	reading, err = h.svc.BackgroundTasks(context.Background(), testSession)
	if err != nil || reading.Availability != "unavailable" {
		t.Fatalf("stopped=%+v err=%v", reading, err)
	}
}

func TestBackgroundTasksRejectControllerReplacementDuringRead(t *testing.T) {
	conv := &backgroundConversation{fakeConversation: newFakeConversation(), tasks: []ports.ChatBackgroundTask{{ID: "old", State: "running"}}}
	h := newHarnessWithConversation(t, conv)
	conv.duringRead = func() {
		rec, _, err := h.st.GetSession(context.Background(), testSession)
		if err != nil {
			t.Fatal(err)
		}
		rec.Metadata.ControllerGeneration = "new-generation"
		if err := h.st.UpdateSession(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
	}
	reading, err := h.svc.BackgroundTasks(context.Background(), testSession)
	if err != nil || reading.Availability != "unavailable" || len(reading.Tasks) != 0 {
		t.Fatalf("stale=%+v err=%v", reading, err)
	}
}

func TestBackgroundTasksRecentExpiryAndProviderErrors(t *testing.T) {
	conv := &backgroundConversation{fakeConversation: newFakeConversation()}
	h := newHarnessWithConversation(t, conv)
	ended := h.now()
	conv.tasks = []ports.ChatBackgroundTask{{ID: "agent", Kind: "agent", State: "completed", EndedAt: &ended}}
	reading, err := h.svc.BackgroundTasks(context.Background(), testSession)
	if err != nil || len(reading.Tasks) != 1 {
		t.Fatalf("recent=%+v err=%v", reading, err)
	}
	h.advance(31 * time.Second)
	reading, err = h.svc.BackgroundTasks(context.Background(), testSession)
	if err != nil || len(reading.Tasks) != 0 {
		t.Fatalf("expired=%+v err=%v", reading, err)
	}
	h.advance(2 * time.Second)
	conv.err = errors.New("provider disconnected")
	if _, err = h.svc.BackgroundTasks(context.Background(), testSession); err == nil {
		t.Fatal("provider failure became a zero")
	}
}

func TestBackgroundTasksPartialReadingIsNotCompleteOrUnavailable(t *testing.T) {
	conv := &backgroundConversation{fakeConversation: newFakeConversation(), err: ports.ErrBackgroundTasksPartial, tasks: []ports.ChatBackgroundTask{{ID: "job", Kind: "shell", State: "running"}}}
	h := newHarnessWithConversation(t, conv)
	for range 2 {
		reading, err := h.svc.BackgroundTasks(context.Background(), testSession)
		if err != nil || reading.Availability != "partial" || len(reading.Tasks) != 1 {
			t.Fatalf("reading=%+v err=%v", reading, err)
		}
	}
	if conv.calls != 1 {
		t.Fatal("partial reading bypassed controller cache")
	}
}

func TestBackgroundTasksFailedReadBacksOffLongerThanTimeout(t *testing.T) {
	conv := &backgroundConversation{fakeConversation: newFakeConversation(), err: errors.New("provider hung")}
	h := newHarnessWithConversation(t, conv)
	for range 3 {
		if _, err := h.svc.BackgroundTasks(context.Background(), testSession); err == nil {
			t.Fatal("provider failure became a reading")
		}
	}
	if conv.calls != 1 {
		t.Fatalf("failed reads in the same second made %d provider calls, want 1", conv.calls)
	}
	h.advance(3 * time.Second)
	if _, err := h.svc.BackgroundTasks(context.Background(), testSession); err == nil || conv.calls != 1 {
		t.Fatalf("failure cache expired before backoff: %v %d", err, conv.calls)
	}
	h.advance(2 * time.Second)
	conv.err = nil
	if reading, err := h.svc.BackgroundTasks(context.Background(), testSession); err != nil || reading.Availability != "ready" || conv.calls != 2 {
		t.Fatalf("reading after the failed sample expired=%+v err=%v calls=%d", reading, err, conv.calls)
	}
}

type backgroundSessionReader struct {
	chatsvc.SessionReader
	fail atomic.Bool
}

func (r *backgroundSessionReader) GetSession(ctx context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	if r.fail.Load() && id == testSession {
		return domain.SessionRecord{}, false, errors.New("lookup failed")
	}
	return r.SessionReader.GetSession(ctx, id)
}

func TestBackgroundTasksProjectBatchIsolatesSessionLookupFailure(t *testing.T) {
	st := openStore(t)
	healthyRecord, err := st.CreateSession(t.Context(), domain.SessionRecord{ProjectID: testProject, Kind: domain.KindWorker, Harness: domain.HarnessCodex, Mode: domain.SessionModeChat, CreatedAt: time.Now(), UpdatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	healthy := healthyRecord.ID
	reader := &backgroundSessionReader{SessionReader: st}
	svc := chatsvc.New(chatsvc.Options{NewID: uuid.NewString, Store: st, Reader: fullSnapshotReader(st), Sessions: reader, Drivers: fakeRegistry{driver: fakeDriver{start: func(cfg ports.ChatStartConfig) (ports.ChatConversation, error) {
		base := newFakeConversation()
		base.providerConversationID = string(cfg.SessionID)
		return &backgroundConversation{fakeConversation: base, tasks: []ports.ChatBackgroundTask{{ID: "live", Kind: "shell", State: "running"}}}, nil
	}}}, Log: slog.New(slog.DiscardHandler)})
	for _, id := range []domain.SessionID{testSession, healthy} {
		if _, err := svc.Start(t.Context(), chatsvc.StartConfig{SessionID: id, ProjectID: testProject, Harness: domain.HarnessCodex, WorkspacePath: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { reader.fail.Store(false); _ = svc.Stop(context.Background(), id) })
	}
	reader.fail.Store(true)
	readings, err := svc.ListBackgroundTasks(t.Context(), testProject)
	if err != nil || len(readings) != 1 || readings[0].SessionID != healthy || readings[0].Availability != "ready" || len(readings[0].Tasks) != 1 {
		t.Fatalf("readings=%+v err=%v", readings, err)
	}
}

// Holds the first provider read while another reader cancels or stops a task.
type blockingBackgroundConversation struct {
	*fakeConversation
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (c *blockingBackgroundConversation) BackgroundTasks(ctx context.Context) ([]ports.ChatBackgroundTask, error) {
	call := c.calls.Add(1)
	if call == 1 {
		close(c.entered)
		select {
		case <-c.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	state := "running"
	if call > 1 {
		state = "stopped"
	}
	now := time.Now()
	return []ports.ChatBackgroundTask{{ID: "shell", Kind: "shell", State: state, EndedAt: &now}}, nil
}
func TestBackgroundTasksSharedReadWaiterCanCancel(t *testing.T) {
	conv := &blockingBackgroundConversation{fakeConversation: newFakeConversation(), entered: make(chan struct{}), release: make(chan struct{})}
	h := newHarnessWithConversation(t, conv)
	done := make(chan error, 1)
	go func() { _, err := h.svc.BackgroundTasks(t.Context(), testSession); done <- err }()
	<-conv.entered
	ctx, cancel := context.WithCancel(t.Context())
	waiter := make(chan error, 1)
	go func() { _, err := h.svc.BackgroundTasks(ctx, testSession); waiter <- err }()
	cancel()
	select {
	case err := <-waiter:
		if !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	case <-time.After(time.Second):
		t.Error("canceled reader waited for provider")
	}
	if conv.calls.Load() != 1 {
		t.Error("concurrent readers duplicated the provider read")
	}
	close(conv.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestBackgroundTaskDescriptionsHideSensitiveOptionsMaya(t *testing.T) {
	cases := map[string]string{
		"auth":   `deploy --authorization Basic MARKER_TEST_ONLY`,
		"proxy":  `curl --proxy-user user:MARKER_TEST_ONLY https://host.invalid`,
		"cookie": `curl --cookie 'session=MARKER_TEST_ONLY' https://host.invalid`,
		"normal": `npm run dev`,
	}
	want := map[string]string{
		"auth":   `deploy --authorization [redacted]`,
		"proxy":  `curl --proxy-user [redacted]`,
		"cookie": `curl --cookie [redacted]`,
		"normal": `npm run dev`,
	}
	conv := &backgroundConversation{fakeConversation: newFakeConversation()}
	for id, description := range cases {
		conv.tasks = append(conv.tasks, ports.ChatBackgroundTask{ID: id, Kind: "shell", State: "running", Description: description})
	}
	h := newHarnessWithConversation(t, conv)
	for range 2 {
		reading, err := h.svc.BackgroundTasks(t.Context(), testSession)
		if err != nil || reading.Availability != "ready" || len(reading.Tasks) != len(cases) {
			t.Fatalf("unexpected reading: availability=%q count=%d err=%v", reading.Availability, len(reading.Tasks), err)
		}
		for _, task := range reading.Tasks {
			if got := task.Description; got != want[task.ID] || strings.Contains(got, "MARKER_TEST_ONLY") {
				t.Errorf("task %q got %q want %q", task.ID, got, want[task.ID])
			}
		}
	}
	if conv.calls != 1 {
		t.Fatalf("cached read unexpectedly called fake provider %d times", conv.calls)
	}
}
