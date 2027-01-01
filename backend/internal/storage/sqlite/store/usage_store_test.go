package store_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	session "github.com/aoagents/agent-orchestrator/backend/internal/service/session"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestUsageBindingAndSourceIdempotency(t *testing.T) {
	s, dataDir := newUsageTestStore(t)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	now := time.Unix(1700000000, 0).UTC()

	binding := mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
		NativeRootID:   "root-thread",
		InitialModelID: "gpt-5",
		ProviderHint:   "openai",
		State:          domain.UsageBindingDiscovering,
	})
	again := mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
		NativeRootID:   "root-thread",
		InitialModelID: "gpt-5.1",
		State:          domain.UsageBindingActive,
		UpdatedAt:      now.Add(time.Hour),
	})
	if again.ID != binding.ID {
		t.Fatalf("idempotent binding = %+v, want id %d", again, binding.ID)
	}
	if again.InitialModelID != "gpt-5.1" || again.State != domain.UsageBindingActive {
		t.Fatalf("refreshed binding = %+v", again)
	}
	if again.ProviderHint != "openai" {
		t.Fatalf("provider hint = %q, want retained openai", again.ProviderHint)
	}

	src := mustInsertUsageSource(t, s, now, domain.UsageSourceRecord{
		BindingID:       binding.ID,
		Kind:            domain.UsageSourceCodexRollout,
		NativeSessionID: "child-thread",
		ArtifactPath:    "/tmp/codex/rollout.jsonl",
		FileIdentity:    "dev:ino",
		State:           domain.UsageSourcePending,
	})
	srcAgain := mustInsertUsageSource(t, s, now.Add(time.Hour), domain.UsageSourceRecord{
		BindingID:       binding.ID,
		Kind:            domain.UsageSourceCodexRollout,
		NativeSessionID: "child-thread-updated",
		ArtifactPath:    "/tmp/codex/rollout.jsonl",
		FileIdentity:    "dev:ino:updated",
		ParserStateJSON: `{"version":1,"source_kind":"codex_rollout","codex":{}}`,
		State:           domain.UsageSourcePending,
	})
	if srcAgain.ID != src.ID || srcAgain.NativeSessionID != "child-thread-updated" ||
		srcAgain.FileIdentity != "dev:ino" || srcAgain.ParserStateJSON != "{}" {
		t.Fatalf("idempotent source = %+v", srcAgain)
	}

	watchable, err := s.ListWatchableUsageSources(ctx)
	mustNoError(t, err, "watchable sources")
	if len(watchable) != 1 || watchable[0].ID != src.ID {
		t.Fatalf("watchable sources = %+v, want source %d", watchable, src.ID)
	}

	bindings, err := s.ListUsageBindingsForSession(ctx, sess.ID)
	mustNoError(t, err, "bindings")
	sources, err := s.ListUsageSourcesForBinding(ctx, binding.ID)
	mustNoError(t, err, "sources")
	events, _, _ := usageEventTotals(t, dataDir, sess.ID)
	if len(bindings) != 1 || len(sources) != 1 || events != 0 {
		t.Fatalf("rows = bindings:%d sources:%d events:%d, want 1/1/0", len(bindings), len(sources), events)
	}
	pending, err := s.HasPendingUsageDiscovery(ctx)
	mustNoError(t, err, "check healthy discovery state")
	if pending {
		t.Fatal("healthy active binding requested discovery retry")
	}
	if _, err := s.UpdateUsageBindingState(
		ctx,
		binding.ID,
		domain.UsageBindingDiscovering,
		domain.UsageErrorSourceDiscoveryPending,
		now.Add(2*time.Hour),
	); err != nil {
		t.Fatalf("mark discovery pending: %v", err)
	}
	pending, err = s.HasPendingUsageDiscovery(ctx)
	mustNoError(t, err, "check pending discovery state")
	if !pending {
		t.Fatal("discovering binding did not request targeted retry")
	}
}

func TestListLatestRetiredCodexReplacementClaimsByPath(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	now := time.Unix(1700000000, 0).UTC()
	target := seedUsageSource(t, s, sess, now)
	if _, err := s.MarkUsageSourceState(
		ctx,
		target.ID,
		domain.UsageSourceComplete,
		domain.UsageErrorArtifactReplaced,
		nil,
		now,
	); err != nil {
		t.Fatalf("retire target source: %v", err)
	}
	watchable, err := s.ListWatchableUsageSources(ctx)
	mustNoError(t, err, "list watchable sources")
	for _, source := range watchable {
		if source.ID == target.ID {
			t.Fatalf("retired replacement claim remained watchable: %+v", source)
		}
	}
	mustInsertUsageSource(t, s, now, domain.UsageSourceRecord{
		BindingID:       target.BindingID,
		Kind:            domain.UsageSourceCodexRollout,
		NativeSessionID: "unrelated-thread",
		ArtifactPath:    "/tmp/codex/unrelated.jsonl",
		FileIdentity:    "dev:unrelated",
		State:           domain.UsageSourceComplete,
		LastErrorCode:   domain.UsageErrorArtifactReplaced,
	})

	assertClaims := func(wantIDs ...int64) {
		t.Helper()
		got, err := s.ListLatestRetiredCodexReplacementClaimsByPath(ctx, target.ArtifactPath)
		mustNoError(t, err, "list replacement claims")
		if len(got) != len(wantIDs) {
			t.Fatalf("replacement claims = %+v, want ids %v", got, wantIDs)
		}
		for i, wantID := range wantIDs {
			if got[i].ID != wantID || got[i].State != domain.UsageSourceComplete ||
				got[i].LastErrorCode != domain.UsageErrorArtifactReplaced {
				t.Fatalf("replacement claim[%d] = %+v, want retired source %d", i, got[i], wantID)
			}
		}
	}

	assertClaims(target.ID)
	sess.IsTerminated = true
	mustNoError(t, s.UpdateSession(ctx, sess), "terminate session")
	assertClaims()
	if _, err := s.UpdateUsageBindingState(
		ctx,
		target.BindingID,
		domain.UsageBindingFinalizing,
		"",
		now.Add(time.Second),
	); err != nil {
		t.Fatalf("finalize binding: %v", err)
	}
	assertClaims(target.ID)
	mustInsertUsageSource(t, s, now.Add(2*time.Second), domain.UsageSourceRecord{
		BindingID:       target.BindingID,
		Kind:            domain.UsageSourceCodexRollout,
		NativeSessionID: target.NativeSessionID,
		ArtifactPath:    target.ArtifactPath,
		FileIdentity:    "dev:new",
		Generation:      target.Generation + 1,
		State:           domain.UsageSourcePending,
	})
	assertClaims()
}

func TestUsageBindingUpsertDoesNotRegressSettledLifecycle(t *testing.T) {
	s := newTestStore(t)
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	now := time.Unix(1700000000, 0).UTC()
	binding := mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
		NativeRootID:  "root-thread",
		State:         domain.UsageBindingFinalizing,
		LastErrorCode: "finalizing-warning",
	})
	got := mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
		NativeRootID: "root-thread",
		State:        domain.UsageBindingActive,
		UpdatedAt:    now.Add(time.Second),
	})
	if got.ID != binding.ID || got.State != domain.UsageBindingFinalizing || got.LastErrorCode != "finalizing-warning" {
		t.Fatalf("stale upsert regressed binding: %+v", got)
	}
}

func TestFinalizeUsageBindingsForSessionLaunchIsGenerationAndRevisionFenced(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	sess.Metadata.RuntimeLaunchID = "launch-current"
	mustNoError(t, s.UpdateSession(ctx, sess))
	now := time.Unix(1700000000, 0).UTC()
	binding := mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
		NativeRootID: "root-thread",
		State:        domain.UsageBindingActive,
	})
	sess, found, err := s.GetSession(ctx, sess.ID)
	if err != nil || !found {
		t.Fatalf("reload session before finalization: %v %v", found, err)
	}
	expectedRevision := sess.Revision

	finalized, err := s.FinalizeUsageBindingsForSessionLaunch(
		ctx,
		sess.ID,
		"launch-stale",
		expectedRevision,
		now.Add(time.Second),
	)
	if err != nil || len(finalized) != 0 {
		t.Fatalf("stale finalization rows=%+v err=%v", finalized, err)
	}
	got, ok, err := s.GetUsageBinding(ctx, sess.ID, sess.Harness, binding.NativeRootID)
	if err != nil || !ok || got.State != domain.UsageBindingActive {
		t.Fatalf("binding after stale finalization=%+v ok=%v err=%v", got, ok, err)
	}

	finalized, err = s.FinalizeUsageBindingsForSessionLaunch(
		ctx,
		sess.ID,
		"launch-current",
		expectedRevision-1,
		now.Add(2*time.Second),
	)
	if err != nil || len(finalized) != 0 {
		t.Fatalf("stale-revision finalization rows=%+v err=%v", finalized, err)
	}
	got, ok, err = s.GetUsageBinding(ctx, sess.ID, sess.Harness, binding.NativeRootID)
	if err != nil || !ok || got.State != domain.UsageBindingActive {
		t.Fatalf("binding after stale-revision finalization=%+v ok=%v err=%v", got, ok, err)
	}
	// A no-op timestamp write still invalidates an observer's session snapshot.
	mustNoError(t, s.UpdateSession(ctx, sess))
	finalized, err = s.FinalizeUsageBindingsForSessionLaunch(ctx, sess.ID, "launch-current", expectedRevision, now)
	if err != nil || len(finalized) != 0 {
		t.Fatalf("unchanged timestamp admitted stale usage finalization: rows=%+v err=%v", finalized, err)
	}
	sess, ok, err = s.GetSession(ctx, sess.ID)
	if err != nil || !ok {
		t.Fatalf("reload session: %v %v", ok, err)
	}
	expectedRevision = sess.Revision

	finalized, err = s.FinalizeUsageBindingsForSessionLaunch(
		ctx,
		sess.ID,
		"launch-current",
		expectedRevision,
		now.Add(3*time.Second),
	)
	if err != nil || len(finalized) != 1 || finalized[0].State != domain.UsageBindingFinalizing {
		t.Fatalf("current finalization rows=%+v err=%v", finalized, err)
	}
	if _, err := s.UpdateUsageBindingState(ctx, binding.ID, domain.UsageBindingActive, "", now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	sess.IsTerminated = true
	mustNoError(t, s.UpdateSession(ctx, sess))
	finalized, err = s.FinalizeUsageBindingsForSessionLaunch(
		ctx,
		sess.ID,
		"launch-current",
		expectedRevision,
		now.Add(5*time.Second),
	)
	if err != nil || len(finalized) != 0 {
		t.Fatalf("terminated finalization rows=%+v err=%v", finalized, err)
	}
	got, ok, err = s.GetUsageBinding(ctx, sess.ID, sess.Harness, binding.NativeRootID)
	if err != nil || !ok || got.State != domain.UsageBindingActive {
		t.Fatalf("binding after terminated finalization=%+v ok=%v err=%v", got, ok, err)
	}
}

func TestInsertUsageSourceErrorRedactsArtifactPath(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	now := time.Unix(1700000000, 0).UTC()
	source := seedUsageSource(t, s, sess, now)
	secretPath := "/private/transcripts/customer-session.jsonl"

	_, err := s.InsertUsageSource(ctx, domain.UsageSourceRecord{
		BindingID:    source.BindingID,
		Kind:         domain.UsageSourceKind("invalid"),
		ArtifactPath: secretPath,
		State:        domain.UsageSourcePending,
		UpdatedAt:    now,
	})
	if err == nil {
		t.Fatal("expected invalid source insert to fail")
	}
	if strings.Contains(err.Error(), secretPath) {
		t.Fatalf("store error exposed artifact path: %v", err)
	}
}

func TestInsertUsageSourceRejectsNonObjectParserState(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	now := time.Unix(1700000000, 0).UTC()
	binding := mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
		NativeRootID: "root-thread",
		State:        domain.UsageBindingActive,
	})
	_, err := s.InsertUsageSource(ctx, domain.UsageSourceRecord{
		BindingID:       binding.ID,
		Kind:            domain.UsageSourceCodexRollout,
		ArtifactPath:    "/tmp/codex/rollout.jsonl",
		ParserStateJSON: `[]`,
		State:           domain.UsageSourcePending,
		UpdatedAt:       now,
	})
	if err == nil || !strings.Contains(err.Error(), "parser state") {
		t.Fatalf("insert error = %v, want parser state object error", err)
	}
}

func TestReplaceUsageSourceRollsBackRetirementWhenInsertFails(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	now := time.Unix(1700000000, 0).UTC()
	source := seedUsageSource(t, s, sess, now)

	_, err := s.ReplaceUsageSource(ctx, source.ID, domain.UsageErrorArtifactReplaced, domain.UsageSourceRecord{
		BindingID:       source.BindingID,
		Kind:            domain.UsageSourceKind("invalid"),
		NativeSessionID: source.NativeSessionID,
		ArtifactPath:    "/tmp/codex/replacement.jsonl",
		FileIdentity:    "replacement",
		Generation:      source.Generation + 1,
		State:           domain.UsageSourcePending,
		UpdatedAt:       now.Add(time.Second),
	}, now.Add(time.Second))
	if err == nil {
		t.Fatal("expected replacement insert to fail")
	}

	sources, err := s.ListUsageSourcesForBinding(ctx, source.BindingID)
	mustNoError(t, err)
	if len(sources) != 1 {
		t.Fatalf("sources = %+v, want only original source", sources)
	}
	if sources[0].ID != source.ID || sources[0].State != domain.UsageSourcePending || sources[0].LastErrorCode != "" {
		t.Fatalf("original source was retired despite rollback: %+v", sources[0])
	}
}

func TestUsageMutationsEmitSessionUpdatedCDC(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	now := time.Unix(1700000000, 0).UTC()
	base, err := s.LatestSeq(ctx)
	mustNoError(t, err)

	binding := mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
		NativeRootID: "root-thread",
		State:        domain.UsageBindingActive,
	})
	assertUsageSessionUpdatedEvents(t, s, base, sess, 1)

	base, err = s.LatestSeq(ctx)
	mustNoError(t, err)
	source := mustInsertUsageSource(t, s, now, domain.UsageSourceRecord{
		BindingID:       binding.ID,
		Kind:            domain.UsageSourceCodexRollout,
		NativeSessionID: "child-thread",
		ArtifactPath:    "/tmp/codex/rollout.jsonl",
		FileIdentity:    "dev:ino",
		State:           domain.UsageSourcePending,
	})
	assertUsageSessionUpdatedEvents(t, s, base, sess, 0)

	base, err = s.LatestSeq(ctx)
	mustNoError(t, err)
	err = s.ApplyUsageChunk(ctx, source.ID, 0, source.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 10,
		State:      domain.UsageSourceActive,
		UpdatedAt:  now,
	}, []domain.ModelUsageEvent{usageEvent(
		"event-1",
		canonicalUsageTokens(10, 0, 10, 2),
	)})
	mustNoError(t, err)
	// New totals invalidate usage once after the transaction commits.
	assertUsageSessionUpdatedEvents(t, s, base, sess, 1)

	base, err = s.LatestSeq(ctx)
	mustNoError(t, err)
	current, ok, err := s.GetUsageSourceForIngestion(ctx, source.ID)
	mustNoError(t, err)
	if !ok {
		t.Fatal("usage source disappeared")
	}
	err = s.ApplyUsageChunk(ctx, source.ID, 10, current.Source.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 20,
		State:      domain.UsageSourceActive,
		UpdatedAt:  now.Add(time.Second),
	}, nil)
	mustNoError(t, err)
	assertUsageSessionUpdatedEvents(t, s, base, sess, 0)
}

func assertUsageSessionUpdatedEvents(
	t *testing.T,
	s *sqlite.Store,
	after int64,
	session domain.SessionRecord,
	want int,
) {
	t.Helper()
	events, err := s.EventsAfter(context.Background(), after, 100)
	mustNoError(t, err)
	if len(events) != want {
		t.Fatalf("events = %+v, want %d", events, want)
	}
	for _, event := range events {
		if event.Type != cdc.EventSessionUpdated ||
			event.ProjectID != string(session.ProjectID) ||
			event.SessionID != string(session.ID) {
			t.Fatalf("decoded usage event = %+v", event)
		}
		var payload map[string]any
		mustNoError(t, json.Unmarshal(event.Payload, &payload))
		if payload["id"] != string(session.ID) || len(payload) != 1 {
			t.Fatalf("usage event payload = %v, want id-only payload", payload)
		}
	}
}

func TestApplyUsageChunkAtomicReplayAndTokenAggregates(t *testing.T) {
	s, dataDir := newUsageTestStore(t)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	now := time.Unix(1700000000, 0).UTC()
	source := seedUsageSource(t, s, sess, now)

	event := usageEvent("event-1", canonicalUsageTokens(100, 50, 50, 20))
	event.ProviderUsageJSON = codexProviderUsage(10, 3)

	err := s.ApplyUsageChunk(ctx, source.ID, 0, source.UpdatedAt, domain.SourceCursorState{
		ByteOffset:      100,
		State:           domain.UsageSourceActive,
		ParserStateJSON: `{"version":1,"source_kind":"codex_rollout","codex":{"baseline":{"input_tokens":100}}}`,
		UpdatedAt:       now,
	}, []domain.ModelUsageEvent{event})
	if err != nil {
		t.Fatalf("apply chunk: %v", err)
	}
	err = s.ApplyUsageChunk(ctx, source.ID, 100, now, domain.SourceCursorState{
		ByteOffset:      120,
		State:           domain.UsageSourceActive,
		ParserStateJSON: `{"version":1,"source_kind":"codex_rollout","codex":{"baseline":{"input_tokens":100},"model_id":"gpt-5.6"}}`,
		UpdatedAt:       now.Add(time.Second),
	}, []domain.ModelUsageEvent{event})
	if err != nil {
		t.Fatalf("apply duplicate chunk: %v", err)
	}
	events, input, output := usageEventTotals(t, dataDir, sess.ID)
	if events != 1 || input != 100 || output != 20 {
		t.Fatalf("persisted events = count:%d input:%d output:%d, want one replay-deduplicated 100/20", events, input, output)
	}

	ctxRow, ok, err := s.GetUsageSourceForIngestion(ctx, source.ID)
	if err != nil || !ok {
		t.Fatalf("get source context: ok=%v err=%v", ok, err)
	}
	if ctxRow.Source.ByteOffset != 120 || ctxRow.NativeRootID != "root-thread" ||
		!strings.Contains(ctxRow.Source.ParserStateJSON, `"model_id":"gpt-5.6"`) ||
		ctxRow.InitialModelID != "gpt-5" || ctxRow.BindingState != domain.UsageBindingActive {
		t.Fatalf("source context = %+v", ctxRow)
	}
}

func TestApplyUsageChunkPersistsProviderSplitsAndPassiveCosts(t *testing.T) {
	dataDir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dataDir)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessClaudeCode)
	now := time.Unix(1700000000, 0).UTC()
	binding := mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
		NativeRootID:   "root-thread",
		InitialModelID: " claude-sonnet ",
		ProviderHint:   " anthropic ",
		State:          domain.UsageBindingActive,
	})
	source := mustInsertUsageSource(t, s, now, domain.UsageSourceRecord{
		BindingID:       binding.ID,
		Kind:            domain.UsageSourceClaudeMain,
		NativeSessionID: "root-thread",
		ArtifactPath:    "/tmp/claude/transcript.jsonl",
		State:           domain.UsageSourcePending,
	})
	fiveMinutes, oneHour := int64(7), int64(3)
	inputCost, cachedInputCost, outputCost, totalCost := int64(24), int64(12), int64(14), int64(50)
	providerUsage := anthropicProviderUsage(5, 10, &fiveMinutes, &oneHour)
	event := domain.ModelUsageEvent{
		ProviderID:        domain.UsageProviderAnthropic,
		BillingProviderID: "source-provider", BillingProviderSource: domain.UsageBillingProviderObserved,
		ModelID:           " source-model ",
		MeasurementKind:   domain.UsageMeasurementNativeReported,
		Tokens:            canonicalUsageTokens(20, 5, 15, 4),
		ProviderUsageJSON: providerUsage,
		Costs: domain.UsageEventCosts{
			InputCostNanos:       &inputCost,
			CachedInputCostNanos: &cachedInputCost,
			OutputCostNanos:      &outputCost,
			EstimatedCostNanos:   &totalCost,
			PricingVersion:       "catalog-v1",
		},
		SourceEventKey: "event-cost",
	}
	if err := s.ApplyUsageChunk(ctx, source.ID, 0, source.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now,
	}, []domain.ModelUsageEvent{event}); err != nil {
		t.Fatalf("apply priced source event: %v", err)
	}

	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	var providerHint, billingProviderID, modelID, measurementKind, storedUsage, pricingVersion string
	var gotInput, gotCachedInput, gotOutput, gotTotal int64
	if err := raw.QueryRow(`
SELECT ub.provider_hint, mue.billing_provider_id, mue.model_id,
       mue.usage_measurement_kind, mue.provider_usage_json,
       mue.input_cost_nanos, mue.cached_input_cost_nanos,
       mue.output_cost_nanos, mue.estimated_cost_nanos, mue.pricing_version
FROM model_usage_events mue
JOIN usage_bindings ub ON ub.id = mue.binding_id
WHERE mue.source_event_key = 'event-cost'`).Scan(
		&providerHint, &billingProviderID, &modelID, &measurementKind, &storedUsage,
		&gotInput, &gotCachedInput, &gotOutput, &gotTotal, &pricingVersion,
	); err != nil {
		t.Fatalf("read persisted source/cost facts: %v", err)
	}
	if providerHint != "anthropic" || billingProviderID != "source-provider" || modelID != "source-model" ||
		measurementKind != string(domain.UsageMeasurementNativeReported) || storedUsage != providerUsage ||
		gotInput != 24 || gotCachedInput != 12 ||
		gotOutput != 14 || gotTotal != 50 || pricingVersion != "catalog-v1" {
		t.Fatalf("persisted facts = hint:%q billing:%q model:%q kind:%q usage:%s costs:%d/%d/%d/%d version:%q",
			providerHint, billingProviderID, modelID, measurementKind, storedUsage,
			gotInput, gotCachedInput, gotOutput, gotTotal, pricingVersion)
	}
	contextRow, ok, err := s.GetUsageSourceForIngestion(ctx, source.ID)
	if err != nil || !ok || contextRow.ProviderHint != "anthropic" || contextRow.InitialModelID != "claude-sonnet" {
		t.Fatalf("source context = %+v, ok=%v err=%v", contextRow, ok, err)
	}
}

// Break caught: provider backfill could miss source-exact case/alias variants,
// revisit the active version, include immutable zero totals, or process an
// unbounded/non-deterministic page.
func TestListUsageCostCandidatesReturnsStableCanonicalBatch(t *testing.T) {
	dataDir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dataDir)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	now := time.Unix(1700000000, 0).UTC()
	source := seedUsageSource(t, s, sess, now)
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	mustNoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	planRows, err := raw.Query(`EXPLAIN QUERY PLAN
SELECT id FROM model_usage_events
WHERE billing_provider_id IS NOT NULL
  AND CASE lower(trim(billing_provider_id))
        WHEN 'z.ai' THEN 'zai'
        ELSE lower(trim(billing_provider_id))
      END = ?
  AND estimated_cost_nanos IS NULL
  AND pricing_version <> ?
	AND id > ?
	ORDER BY id LIMIT 256`, "openai", "active", 0)
	mustNoError(t, err)
	defer func() { _ = planRows.Close() }()
	usesCanonicalIndex := false
	for planRows.Next() {
		var id, parent, unused int
		var detail string
		mustNoError(t, planRows.Scan(&id, &parent, &unused, &detail))
		usesCanonicalIndex = usesCanonicalIndex ||
			(strings.Contains(detail, "idx_model_usage_events_canonical_cost_candidates") && strings.Contains(detail, "id>?"))
	}
	mustNoError(t, planRows.Err())
	if !usesCanonicalIndex {
		t.Fatal("canonical provider candidate query did not use its expression index")
	}

	insert := func(key, billingProvider, version string, total any) int64 {
		t.Helper()
		result, insertErr := raw.Exec(`
INSERT INTO model_usage_events (
    binding_id, usage_source_id, provider_id, billing_provider_id, model_id,
    usage_measurement_kind, input_tokens, cached_input_tokens,
    uncached_input_tokens, output_tokens, pricing_version,
    estimated_cost_nanos, source_event_key
) VALUES (?, ?, 'openai', ?, 'gpt-test', 'native_reported', 3, 1, 2, 2, ?, ?, ?)`,
			source.BindingID, source.ID, billingProvider, version, total, key)
		mustNoError(t, insertErr)
		id, idErr := result.LastInsertId()
		mustNoError(t, idErr)
		return id
	}

	insert("immutable-zero", "openai", "old", int64(0))
	insert("already-attempted", "openai", "active", nil)
	firstWant := insert("candidate-000", " OpenAI ", "old", nil)
	for index := 1; index < 257; index++ {
		insert(fmt.Sprintf("candidate-%03d", index), " OpenAI ", "old", nil)
	}
	insert("other-provider", "anthropic", "old", nil)

	candidates, err := s.ListUsageCostCandidates(ctx, "openai", "active", 0)
	mustNoError(t, err)
	if len(candidates) != 256 {
		t.Fatalf("candidate count = %d, want exact batch of 256", len(candidates))
	}
	for index, candidate := range candidates {
		wantID := firstWant + int64(index)
		if candidate.ID != wantID || candidate.BillingProviderID != " OpenAI " || candidate.PricingVersion != "old" {
			t.Fatalf("candidate[%d] = %+v, want id %d source-exact provider and old version", index, candidate, wantID)
		}
	}
	remaining, err := s.ListUsageCostCandidates(ctx, "openai", "active", candidates[len(candidates)-1].ID)
	mustNoError(t, err)
	if len(remaining) != 1 || remaining[0].ID != firstWant+256 {
		t.Fatalf("keyset remainder = %+v, want final candidate id %d", remaining, firstWant+256)
	}

	insert("zai-alias", "Z.AI", "old", nil)
	zai, err := s.ListUsageCostCandidates(ctx, "zai", "active", 0)
	mustNoError(t, err)
	if len(zai) != 1 || zai[0].BillingProviderID != "Z.AI" {
		t.Fatalf("zai alias candidates = %+v", zai)
	}
}

// Break caught: per-row enrichment transactions would emit duplicate CDC
// invalidations for one binding, while a partial transaction could expose only
// some estimates from one bounded batch.
func TestApplyUsageCostUpdatesCommitsBatchAndTouchesEachBindingOnce(t *testing.T) {
	dataDir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dataDir)
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()
	firstSession := seedUsageSession(t, s, domain.HarnessCodex)
	firstSource := seedUsageSource(t, s, firstSession, now)
	secondSession := seedUsageSession(t, s, domain.HarnessCodex)
	secondSource := seedUsageSource(t, s, secondSession, now)

	for _, seeded := range []struct {
		source domain.UsageSourceRecord
		events []domain.ModelUsageEvent
	}{
		{source: firstSource, events: []domain.ModelUsageEvent{
			pricedCandidateEvent("first-a"), pricedCandidateEvent("first-b"),
		}},
		{source: secondSource, events: []domain.ModelUsageEvent{pricedCandidateEvent("second-a")}},
	} {
		mustNoError(t, s.ApplyUsageChunk(ctx, seeded.source.ID, 0, seeded.source.UpdatedAt, domain.SourceCursorState{
			ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now,
		}, seeded.events))
	}
	candidates, err := s.ListUsageCostCandidates(ctx, "openai", "catalog-v2", 0)
	mustNoError(t, err)
	if len(candidates) != 3 {
		t.Fatalf("candidates = %+v, want three", candidates)
	}
	updates := make([]domain.UsageCostUpdate, 0, len(candidates))
	for _, candidate := range candidates {
		input, cachedInput, output, total := int64(4), int64(2), int64(4), int64(10)
		updates = append(updates, domain.UsageCostUpdate{
			Candidate: candidate,
			Costs: domain.UsageEventCosts{
				InputCostNanos:       &input,
				CachedInputCostNanos: &cachedInput,
				OutputCostNanos:      &output,
				EstimatedCostNanos:   &total,
				PricingVersion:       "catalog-v2",
			},
		})
	}
	base, err := s.LatestSeq(ctx)
	mustNoError(t, err)
	applied, err := s.ApplyUsageCostUpdates(ctx, updates, now.Add(time.Minute))
	mustNoError(t, err)
	if applied != 3 {
		t.Fatalf("applied = %d, want 3", applied)
	}
	changes, err := s.EventsAfter(ctx, base, 100)
	mustNoError(t, err)
	if len(changes) != 2 {
		t.Fatalf("CDC changes = %+v, want one per affected binding", changes)
	}
	seenSessions := map[string]int{}
	for _, change := range changes {
		if change.Type != cdc.EventSessionUpdated {
			t.Fatalf("CDC change = %+v", change)
		}
		seenSessions[change.SessionID]++
	}
	if seenSessions[string(firstSession.ID)] != 1 || seenSessions[string(secondSession.ID)] != 1 {
		t.Fatalf("CDC sessions = %+v, want each affected session once", seenSessions)
	}

	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	mustNoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	rows, err := raw.Query(`
SELECT input_cost_nanos, cached_input_cost_nanos, output_cost_nanos,
       estimated_cost_nanos, pricing_version
FROM model_usage_events ORDER BY id`)
	mustNoError(t, err)
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var input, cachedInput, output, total int64
		var version string
		mustNoError(t, rows.Scan(&input, &cachedInput, &output, &total, &version))
		if input != 4 || cachedInput != 2 || output != 4 || total != 10 || version != "catalog-v2" {
			t.Fatalf("persisted estimate = %d/%d/%d/%d %q", input, cachedInput, output, total, version)
		}
		count++
	}
	mustNoError(t, rows.Err())
	if count != 3 {
		t.Fatalf("updated rows = %d, want 3", count)
	}
}

// Break caught: a stale backfill page could overwrite a concurrent catalog
// attempt, changed raw source facts, or an immutable known-zero total.
func TestApplyUsageCostUpdatesRefusesStaleFactsVersionAndKnownZero(t *testing.T) {
	dataDir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dataDir)
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	source := seedUsageSource(t, s, sess, now)
	events := []domain.ModelUsageEvent{
		pricedCandidateEvent("version-race"),
		pricedCandidateEvent("fact-race"),
		pricedCandidateEvent("known-zero"),
	}
	mustNoError(t, s.ApplyUsageChunk(ctx, source.ID, 0, source.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now,
	}, events))
	candidates, err := s.ListUsageCostCandidates(ctx, "openai", "catalog-v2", 0)
	mustNoError(t, err)
	if len(candidates) != 3 {
		t.Fatalf("candidates = %+v", candidates)
	}

	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	mustNoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	_, err = raw.Exec(`UPDATE model_usage_events SET pricing_version = 'raced' WHERE source_event_key = 'version-race'`)
	mustNoError(t, err)
	_, err = raw.Exec(`UPDATE model_usage_events SET model_id = 'changed-model' WHERE source_event_key = 'fact-race'`)
	mustNoError(t, err)
	_, err = raw.Exec(`UPDATE model_usage_events SET estimated_cost_nanos = 0, pricing_version = 'known' WHERE source_event_key = 'known-zero'`)
	mustNoError(t, err)

	total := int64(99)
	updates := make([]domain.UsageCostUpdate, 0, len(candidates))
	for _, candidate := range candidates {
		updates = append(updates, domain.UsageCostUpdate{
			Candidate: candidate,
			Costs: domain.UsageEventCosts{
				EstimatedCostNanos: &total, PricingVersion: "catalog-v2",
			},
		})
	}
	base, err := s.LatestSeq(ctx)
	mustNoError(t, err)
	applied, err := s.ApplyUsageCostUpdates(ctx, updates, now.Add(time.Minute))
	mustNoError(t, err)
	if applied != 0 {
		t.Fatalf("applied stale updates = %d, want 0", applied)
	}
	assertUsageSessionUpdatedEvents(t, s, base, sess, 0)

	var version string
	var zero int64
	mustNoError(t, raw.QueryRow(`SELECT pricing_version FROM model_usage_events WHERE source_event_key = 'version-race'`).Scan(&version))
	if version != "raced" {
		t.Fatalf("raced version = %q", version)
	}
	mustNoError(t, raw.QueryRow(`SELECT estimated_cost_nanos, pricing_version FROM model_usage_events WHERE source_event_key = 'known-zero'`).Scan(&zero, &version))
	if zero != 0 || version != "known" {
		t.Fatalf("known-zero row = %d %q", zero, version)
	}
}

// Break caught: legacy attribution must be selected source-by-source and the
// repair transaction may not advance or rewrite the durable parser cursor.
func TestApplyLegacyUsageRepairsUsesExactSourceFactsAndPreservesCursor(t *testing.T) {
	dataDir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dataDir)
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()
	sess := seedUsageSession(t, s, domain.HarnessClaudeCode)
	source := seedUsageSource(t, s, sess, now)
	event := anthropicUsageEvent("legacy-repair", 5, 10, 5, 4)
	event.ModelID = "claude-test"
	event.BillingProviderID = "anthropic"
	event.BillingProviderSource = domain.UsageBillingProviderObserved
	parserState := `{"version":1,"source_kind":"claude_main","claude":{"model_id":"claude-test"}}`
	mustNoError(t, s.ApplyUsageChunk(ctx, source.ID, 0, source.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 123, ParserStateJSON: parserState,
		State: domain.UsageSourceActive, UpdatedAt: now.Add(time.Second),
	}, []domain.ModelUsageEvent{event}))

	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	mustNoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	_, err = raw.Exec(`UPDATE model_usage_events
SET billing_provider_id = NULL, pricing_version = '', estimated_cost_nanos = NULL
WHERE source_event_key = 'legacy-repair'`)
	mustNoError(t, err)

	sources, err := s.ListLegacyUsageSources(ctx)
	mustNoError(t, err)
	if len(sources) != 1 || sources[0].Source.ID != source.ID ||
		sources[0].Source.ByteOffset != 123 || sources[0].Source.ParserStateJSON != parserState {
		t.Fatalf("legacy sources = %+v", sources)
	}
	candidates, err := s.ListLegacyUsageEvents(ctx, source.ID)
	mustNoError(t, err)
	if len(candidates) != 1 || candidates[0].SourceEventKey != "legacy-repair" ||
		candidates[0].ModelID != "claude-test" || !reflect.DeepEqual(candidates[0].Tokens, event.Tokens) {
		t.Fatalf("legacy candidates = %+v", candidates)
	}
	input, cachedInput, output, total := int64(4), int64(2), int64(4), int64(10)
	base, err := s.LatestSeq(ctx)
	mustNoError(t, err)
	applied, err := s.ApplyLegacyUsageRepairs(ctx, []domain.LegacyUsageRepair{{
		Candidate:               candidates[0],
		ExpectedFileIdentity:    sources[0].Source.FileIdentity,
		ExpectedByteOffset:      sources[0].Source.ByteOffset,
		ExpectedParserStateJSON: sources[0].Source.ParserStateJSON,
		ExpectedSourceUpdatedAt: sources[0].Source.UpdatedAt,
		BillingProviderID:       "anthropic",
		BillingProviderSource:   domain.UsageBillingProviderObserved,
		ProviderUsageJSON:       anthropicProviderUsage(5, 10, nil, nil),
		Costs: domain.UsageEventCosts{
			InputCostNanos:       &input,
			CachedInputCostNanos: &cachedInput,
			OutputCostNanos:      &output,
			EstimatedCostNanos:   &total,
			PricingVersion:       "catalog-v2",
		},
	}}, now.Add(2*time.Second))
	mustNoError(t, err)
	if applied != 1 {
		t.Fatalf("applied legacy repairs = %d, want 1", applied)
	}
	assertUsageSessionUpdatedEvents(t, s, base, sess, 1)

	var billingProvider, version string
	var gotTotal int64
	mustNoError(t, raw.QueryRow(`SELECT billing_provider_id, estimated_cost_nanos, pricing_version
FROM model_usage_events WHERE source_event_key = 'legacy-repair'`).Scan(
		&billingProvider, &gotTotal, &version))
	if billingProvider != "anthropic" || gotTotal != 10 || version != "catalog-v2" {
		t.Fatalf("repaired row = %q total=%d version=%q", billingProvider, gotTotal, version)
	}
	got, ok, err := s.GetUsageSourceForIngestion(ctx, source.ID)
	mustNoError(t, err)
	if !ok || got.Source.ByteOffset != 123 || got.Source.ParserStateJSON != parserState {
		t.Fatalf("repair changed source cursor/state: %+v ok=%v", got.Source, ok)
	}
}

// Break caught: a replay result from a stale/replaced source generation must
// not repair a row after any generic fact or the event's prior version changed.
func TestApplyLegacyUsageRepairsRefusesStaleSourceAndRawFacts(t *testing.T) {
	dataDir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dataDir)
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	source := seedUsageSource(t, s, sess, now)

	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	mustNoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	_, err = raw.Exec(`INSERT INTO model_usage_events (
binding_id, usage_source_id, provider_id, billing_provider_id, model_id,
usage_measurement_kind, input_tokens, cached_input_tokens,
uncached_input_tokens, output_tokens, pricing_version, source_event_key
) VALUES (?, ?, 'openai', NULL, 'gpt-test', 'native_reported', 9, 2, 7, 1, '', 'legacy-stale')`,
		source.BindingID, source.ID)
	mustNoError(t, err)
	candidates, err := s.ListLegacyUsageEvents(ctx, source.ID)
	mustNoError(t, err)
	if len(candidates) != 1 {
		t.Fatalf("legacy candidates = %+v", candidates)
	}
	_, err = raw.Exec(`UPDATE model_usage_events
SET input_tokens = 10, uncached_input_tokens = 8, pricing_version = 'raced'
WHERE source_event_key = 'legacy-stale'`)
	mustNoError(t, err)
	total := int64(99)
	base, err := s.LatestSeq(ctx)
	mustNoError(t, err)
	applied, err := s.ApplyLegacyUsageRepairs(ctx, []domain.LegacyUsageRepair{{
		Candidate:             candidates[0],
		BillingProviderID:     "openai",
		BillingProviderSource: domain.UsageBillingProviderObserved,
		Costs: domain.UsageEventCosts{
			EstimatedCostNanos: &total, PricingVersion: "catalog-v2",
		},
	}}, now.Add(time.Minute))
	mustNoError(t, err)
	if applied != 0 {
		t.Fatalf("applied stale legacy repairs = %d, want 0", applied)
	}
	assertUsageSessionUpdatedEvents(t, s, base, sess, 0)
	var billingProvider sql.NullString
	mustNoError(t, raw.QueryRow(`SELECT billing_provider_id FROM model_usage_events
WHERE source_event_key = 'legacy-stale'`).Scan(&billingProvider))
	if billingProvider.Valid {
		t.Fatalf("stale row billing provider = %q, want NULL", billingProvider.String)
	}
}

func TestApplyUsageChunkReplayComparesNewSourceFactsButNotCosts(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessClaudeCode)
	now := time.Unix(1700000000, 0).UTC()
	source := seedUsageSource(t, s, sess, now)
	fiveMinutes, oneHour := int64(7), int64(3)
	event := anthropicUsageEvent("event-1", 5, 10, 5, 4)
	event.BillingProviderID = "anthropic"
	event.BillingProviderSource = domain.UsageBillingProviderObserved
	event.ProviderUsageJSON = anthropicProviderUsage(5, 10, &fiveMinutes, &oneHour)
	if err := s.ApplyUsageChunk(ctx, source.ID, 0, source.UpdatedAt, domain.SourceCursorState{ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now}, []domain.ModelUsageEvent{event}); err != nil {
		t.Fatalf("seed event: %v", err)
	}

	differentCost := int64(99)
	replay := event
	replay.Costs.EstimatedCostNanos = &differentCost
	replay.Costs.PricingVersion = "later-version"
	if err := s.ApplyUsageChunk(ctx, source.ID, 10, now, domain.SourceCursorState{ByteOffset: 20, State: domain.UsageSourceActive, UpdatedAt: now.Add(time.Second)}, []domain.ModelUsageEvent{replay}); err != nil {
		t.Fatalf("cost-only replay conflict: %v", err)
	}

	providerConflict := event
	providerConflict.BillingProviderID = "zai"
	if err := s.ApplyUsageChunk(ctx, source.ID, 20, now.Add(time.Second), domain.SourceCursorState{ByteOffset: 30, State: domain.UsageSourceActive, UpdatedAt: now.Add(2 * time.Second)}, []domain.ModelUsageEvent{providerConflict}); !errors.Is(err, domain.ErrUsageSourceEventConflict) {
		t.Fatalf("provider replay err = %v, want source conflict", err)
	}
	otherFiveMinutes, otherOneHour := int64(6), int64(4)
	splitConflict := event
	splitConflict.ProviderUsageJSON = anthropicProviderUsage(5, 10, &otherFiveMinutes, &otherOneHour)
	if err := s.ApplyUsageChunk(ctx, source.ID, 20, now.Add(time.Second), domain.SourceCursorState{ByteOffset: 30, State: domain.UsageSourceActive, UpdatedAt: now.Add(2 * time.Second)}, []domain.ModelUsageEvent{splitConflict}); !errors.Is(err, domain.ErrUsageSourceEventConflict) {
		t.Fatalf("split replay err = %v, want source conflict", err)
	}

	// A stored NULL predates the capture, so a replay carrying the object is an
	// enrichment rather than a conflict.
	kindConflict := event
	kindConflict.MeasurementKind = domain.UsageMeasurementUnknown
	if err := s.ApplyUsageChunk(ctx, source.ID, 20, now.Add(time.Second), domain.SourceCursorState{ByteOffset: 30, State: domain.UsageSourceActive, UpdatedAt: now.Add(2 * time.Second)}, []domain.ModelUsageEvent{kindConflict}); !errors.Is(err, domain.ErrUsageSourceEventConflict) {
		t.Fatalf("measurement kind replay err = %v, want source conflict", err)
	}
}

func TestApplyUsageChunkLegacyNullProviderReplayUsesGenericTokenFacts(t *testing.T) {
	dataDir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dataDir)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	now := time.Unix(1700000000, 0).UTC()
	source := seedUsageSource(t, s, sess, now)
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if _, err := raw.Exec(`
INSERT INTO model_usage_events (
    binding_id, usage_source_id, provider_id, billing_provider_id, model_id,
    usage_measurement_kind, input_tokens, cached_input_tokens,
    uncached_input_tokens, output_tokens, provider_usage_json, source_event_key
) VALUES (?, ?, 'openai', NULL, 'gpt-5', 'native_reported', 20, 5, 15, 4, NULL, 'legacy-event')`, source.BindingID, source.ID); err != nil {
		t.Fatalf("seed legacy event: %v", err)
	}
	replay := usageEvent("legacy-event", canonicalUsageTokens(20, 5, 15, 4))
	replay.BillingProviderID = "openai"
	replay.BillingProviderSource = domain.UsageBillingProviderObserved
	if err := s.ApplyUsageChunk(ctx, source.ID, 0, source.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now,
	}, []domain.ModelUsageEvent{replay}); err != nil {
		t.Fatalf("legacy replay conflict: %v", err)
	}
}

func TestApplyUsageChunkRejectsBlankProviderOnNewEvent(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	now := time.Unix(1700000000, 0).UTC()
	source := seedUsageSource(t, s, sess, now)
	event := usageEvent("event-blank-provider", canonicalUsageTokens(1, 0, 1, 1))
	event.ProviderID = "  "
	if err := s.ApplyUsageChunk(ctx, source.ID, 0, source.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now,
	}, []domain.ModelUsageEvent{event}); err == nil {
		t.Fatal("blank provider event was persisted")
	}
	assertUsageSourceOffset(t, s, source.ID, 0)
}

func TestApplyUsageChunkRejectsConflictsAndPreservesCursor(t *testing.T) {
	s, dataDir := newUsageTestStore(t)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	now := time.Unix(1700000000, 0).UTC()
	source := seedUsageSource(t, s, sess, now)

	if err := s.ApplyUsageChunk(ctx, source.ID, 0, source.UpdatedAt, domain.SourceCursorState{ByteOffset: 50, State: domain.UsageSourceActive, UpdatedAt: now}, []domain.ModelUsageEvent{
		usageEvent("event-1", canonicalUsageTokens(10, 0, 10, 1)),
	}); err != nil {
		t.Fatalf("seed event: %v", err)
	}

	conflict := usageEvent("event-1", canonicalUsageTokens(11, 0, 11, 1))
	err := s.ApplyUsageChunk(ctx, source.ID, 50, now, domain.SourceCursorState{ByteOffset: 80, State: domain.UsageSourceActive, UpdatedAt: now}, []domain.ModelUsageEvent{
		usageEvent("event-2", canonicalUsageTokens(4, 0, 4, 1)),
		conflict,
	})
	if !errors.Is(err, domain.ErrUsageSourceEventConflict) {
		t.Fatalf("conflict err = %v, want ErrUsageSourceEventConflict", err)
	}
	assertUsageSourceOffset(t, s, source.ID, 50)
	events, input, output := usageEventTotals(t, dataDir, sess.ID)
	if events != 1 || input+output != 11 {
		t.Fatalf("rolled-back chunk persisted events = count:%d tokens:%d, want 1/11", events, input+output)
	}

	bad := usageEvent("event-2", canonicalUsageTokens(10, 11, 10, 1))
	if err := s.ApplyUsageChunk(ctx, source.ID, 50, now, domain.SourceCursorState{ByteOffset: 90, State: domain.UsageSourceActive, UpdatedAt: now}, []domain.ModelUsageEvent{bad}); err == nil {
		t.Fatal("expected invalid event insert to fail")
	}
	assertUsageSourceOffset(t, s, source.ID, 50)

	if err := s.ApplyUsageChunk(ctx, source.ID, 0, now, domain.SourceCursorState{ByteOffset: 60, State: domain.UsageSourceActive, UpdatedAt: now}, nil); !errors.Is(err, domain.ErrUsageSourceOffsetConflict) {
		t.Fatalf("offset err = %v, want ErrUsageSourceOffsetConflict", err)
	}
	assertUsageSourceOffset(t, s, source.ID, 50)
}

func TestApplyUsageChunkProviderUsageConflictsRollback(t *testing.T) {
	tests := []struct {
		name        string
		harness     domain.AgentHarness
		wantInput   int64
		wantOutput  int64
		baseEvent   func(string) domain.ModelUsageEvent
		conflicting func(string) domain.ModelUsageEvent
	}{
		{
			name: "OpenAI", harness: domain.HarnessCodex, wantInput: 10, wantOutput: 1,
			baseEvent: func(key string) domain.ModelUsageEvent {
				return usageEvent(key, canonicalUsageTokens(10, 0, 10, 1))
			},
			conflicting: func(key string) domain.ModelUsageEvent {
				event := usageEvent(key, canonicalUsageTokens(10, 0, 10, 1))
				event.ProviderUsageJSON = codexProviderUsage(0, 1)
				return event
			},
		},
		{
			name: "Anthropic", harness: domain.HarnessClaudeCode, wantInput: 20, wantOutput: 4,
			baseEvent: func(key string) domain.ModelUsageEvent {
				return anthropicUsageEvent(key, 10, 3, 7, 4)
			},
			conflicting: func(key string) domain.ModelUsageEvent {
				event := anthropicUsageEvent(key, 10, 3, 7, 4)
				event.ProviderUsageJSON = anthropicProviderUsage(10, 4, nil, nil)
				return event
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s, dataDir := newUsageTestStore(t)
			ctx := context.Background()
			sess := seedUsageSession(t, s, test.harness)
			now := time.Unix(1700000000, 0).UTC()
			source := seedUsageSource(t, s, sess, now)
			if err := s.ApplyUsageChunk(ctx, source.ID, 0, source.UpdatedAt, domain.SourceCursorState{
				ByteOffset: 50, State: domain.UsageSourceActive, UpdatedAt: now,
			}, []domain.ModelUsageEvent{test.baseEvent("event-1")}); err != nil {
				t.Fatalf("seed provider event: %v", err)
			}

			err := s.ApplyUsageChunk(ctx, source.ID, 50, now, domain.SourceCursorState{
				ByteOffset: 80, State: domain.UsageSourceActive, UpdatedAt: now.Add(time.Second),
			}, []domain.ModelUsageEvent{test.baseEvent("event-2"), test.conflicting("event-1")})
			if !errors.Is(err, domain.ErrUsageSourceEventConflict) {
				t.Fatalf("provider conflict err = %v, want ErrUsageSourceEventConflict", err)
			}
			assertUsageSourceOffset(t, s, source.ID, 50)
			events, input, output := usageEventTotals(t, dataDir, sess.ID)
			if events != 1 || input != test.wantInput || output != test.wantOutput {
				t.Fatalf("provider conflict persisted partial chunk = count:%d %d/%d, want 1/%d/%d",
					events, input, output, test.wantInput, test.wantOutput)
			}
		})
	}
}

// An event stored before the bounded object was captured has provider_usage_json
// NULL. Replaying its durable prefix must fill that in rather than either
// rejecting the event or inserting a duplicate.
func TestApplyUsageChunkProviderUsageEnrichmentAdvancesCursorWithoutDuplicate(t *testing.T) {
	tests := []struct {
		name       string
		harness    domain.AgentHarness
		wantInput  int64
		wantOutput int64
		richer     func() domain.ModelUsageEvent
	}{
		{
			name: "OpenAI", harness: domain.HarnessCodex, wantInput: 10, wantOutput: 1,
			richer: func() domain.ModelUsageEvent {
				event := usageEvent("event-1", canonicalUsageTokens(10, 0, 10, 1))
				event.ProviderUsageJSON = codexProviderUsage(0, 1)
				return event
			},
		},
		{
			name: "Anthropic", harness: domain.HarnessClaudeCode, wantInput: 20, wantOutput: 4,
			richer: func() domain.ModelUsageEvent {
				fiveM, oneH := int64(2), int64(1)
				event := anthropicUsageEvent("event-1", 10, 3, 7, 4)
				event.ProviderUsageJSON = anthropicProviderUsage(10, 3, &fiveM, &oneH)
				return event
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dataDir := t.TempDir()
			s := sqlitetest.MustOpenAt(t, dataDir)
			ctx := context.Background()
			sess := seedUsageSession(t, s, test.harness)
			now := time.Unix(1700000000, 0).UTC()
			source := seedUsageSource(t, s, sess, now)

			base := test.richer()
			base.ProviderUsageJSON = ""
			if err := s.ApplyUsageChunk(ctx, source.ID, 0, source.UpdatedAt, domain.SourceCursorState{
				ByteOffset: 50, State: domain.UsageSourceActive, UpdatedAt: now,
			}, []domain.ModelUsageEvent{base}); err != nil {
				t.Fatalf("seed provider event: %v", err)
			}
			if err := s.ApplyUsageChunk(ctx, source.ID, 50, now, domain.SourceCursorState{
				ByteOffset: 80, State: domain.UsageSourceActive, UpdatedAt: now.Add(time.Second),
			}, []domain.ModelUsageEvent{test.richer()}); err != nil {
				t.Fatalf("enrich provider event: %v", err)
			}
			assertUsageSourceOffset(t, s, source.ID, 80)
			events, input, output := usageEventTotals(t, dataDir, sess.ID)
			if events != 1 || input != test.wantInput || output != test.wantOutput {
				t.Fatalf("enrichment duplicated provider event = count:%d %d/%d, want 1/%d/%d",
					events, input, output, test.wantInput, test.wantOutput)
			}
			if stored := readStoredProviderUsage(t, dataDir, "event-1"); stored != test.richer().ProviderUsageJSON {
				t.Fatalf("stored provider usage = %q, want the replayed object", stored)
			}
		})
	}
}

func readStoredProviderUsage(t *testing.T, dataDir, sourceEventKey string) string {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	var stored sql.NullString
	if err := raw.QueryRow(
		`SELECT provider_usage_json FROM model_usage_events WHERE source_event_key = ?`, sourceEventKey,
	).Scan(&stored); err != nil {
		t.Fatalf("read stored provider usage: %v", err)
	}
	return stored.String
}

// newUsageTestStore pairs the store with its data directory so tests can read
// persisted rows back through raw SQL.
func newUsageTestStore(t *testing.T) (*sqlite.Store, string) {
	t.Helper()
	dataDir := t.TempDir()
	return sqlitetest.MustOpenAt(t, dataDir), dataDir
}

// usageEventRow is one persisted model_usage_events row. The aggregate read
// API was removed with its consumerless endpoints, so the write-pipeline tests
// pin what actually landed in the table through raw SQL.
type usageEventRow struct {
	key                   string
	modelID               string
	billingProviderID     sql.NullString
	billingProviderSource sql.NullString
	input, output         sql.NullInt64
	estimatedCost         sql.NullInt64
	inputCost             sql.NullInt64
	cachedInputCost       sql.NullInt64
	outputCost            sql.NullInt64
}

func usageEventRows(t *testing.T, dataDir string, sessionID domain.SessionID) []usageEventRow {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	rows, err := raw.Query(`
SELECT mue.source_event_key, mue.model_id, mue.billing_provider_id, mue.billing_provider_source,
       mue.input_tokens, mue.output_tokens, mue.estimated_cost_nanos,
       mue.input_cost_nanos, mue.cached_input_cost_nanos, mue.output_cost_nanos
FROM model_usage_events mue
JOIN usage_bindings ub ON ub.id = mue.binding_id
WHERE ub.session_id = ?`, sessionID)
	if err != nil {
		t.Fatalf("read usage events: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []usageEventRow
	for rows.Next() {
		var row usageEventRow
		if err := rows.Scan(&row.key, &row.modelID, &row.billingProviderID, &row.billingProviderSource,
			&row.input, &row.output, &row.estimatedCost, &row.inputCost, &row.cachedInputCost, &row.outputCost); err != nil {
			t.Fatalf("scan usage event: %v", err)
		}
		out = append(out, row)
	}
	mustNoError(t, rows.Err())
	return out
}

func usageEventTotals(t *testing.T, dataDir string, sessionID domain.SessionID) (events, input, output int64) {
	t.Helper()
	for _, row := range usageEventRows(t, dataDir, sessionID) {
		events++
		input += row.input.Int64
		output += row.output.Int64
	}
	return events, input, output
}

// usageSessionIncomplete reads the durable integrity flag raw; no rows means
// the session never recorded an integrity failure.
func usageSessionIncomplete(t *testing.T, dataDir string, sessionID domain.SessionID) bool {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	var incomplete int64
	if err := raw.QueryRow(
		`SELECT incomplete FROM usage_session_integrity WHERE session_id = ?`, sessionID,
	).Scan(&incomplete); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false
		}
		t.Fatalf("read usage integrity: %v", err)
	}
	return incomplete != 0
}

func TestUsageBindingWaitsForPersistedCodexChildren(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	now := time.Unix(1700000000, 0).UTC()
	const childID = "22222222-2222-4222-8222-222222222222"
	binding := mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
		NativeRootID: "11111111-1111-4111-8111-111111111111",
		State:        domain.UsageBindingActive,
	})
	mustInsertUsageSource(t, s, now, domain.UsageSourceRecord{
		BindingID:       binding.ID,
		Kind:            domain.UsageSourceCodexRollout,
		NativeSessionID: binding.NativeRootID,
		ArtifactPath:    "/tmp/codex/parent.jsonl",
		FileIdentity:    "parent",
		ParserStateJSON: `{"version":1,"source_kind":"codex_rollout","codex":{"baseline":{},"pending_spawn_call_ids":[],"discovered_child_ids":["` + childID + `"]}}`,
		State:           domain.UsageSourceComplete,
	})

	discovery, err := s.ListUsageDiscoveryBindings(ctx, 0, 8)
	if err != nil || len(discovery) != 1 || discovery[0].ID != binding.ID {
		t.Fatalf("startup discovery bindings = %+v, err=%v", discovery, err)
	}
	if _, err := s.UpdateUsageBindingState(ctx, binding.ID, domain.UsageBindingFinalizing, "", now); err != nil {
		t.Fatal(err)
	}
	completed, err := s.CompleteUsageBindingIfSettled(ctx, binding.ID, now)
	mustNoError(t, err)
	if completed {
		t.Fatal("binding completed before its persisted Codex child was registered")
	}
	got, ok, err := s.GetUsageBinding(ctx, sess.ID, sess.Harness, binding.NativeRootID)
	if err != nil || !ok || got.State != domain.UsageBindingFinalizing {
		t.Fatalf("binding while child missing = %+v, ok=%v err=%v", got, ok, err)
	}

	mustInsertUsageSource(t, s, now, domain.UsageSourceRecord{
		BindingID:       binding.ID,
		Kind:            domain.UsageSourceCodexRollout,
		NativeSessionID: childID,
		SubagentID:      childID,
		ArtifactPath:    "/tmp/codex/child.jsonl",
		FileIdentity:    "child",
		State:           domain.UsageSourceComplete,
	})
	completed, err = s.CompleteUsageBindingIfSettled(ctx, binding.ID, now)
	if err != nil || !completed {
		t.Fatalf("complete after child registration = %v, err=%v", completed, err)
	}
}

func TestUsageBindingIgnoresChildrenFromSupersededCodexGeneration(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	now := time.Unix(1700000000, 0).UTC()
	const (
		rootID  = "11111111-1111-4111-8111-111111111111"
		childID = "22222222-2222-4222-8222-222222222222"
	)
	binding := mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
		NativeRootID: rootID,
		State:        domain.UsageBindingFinalizing,
	})
	oldState := `{"version":1,"source_kind":"codex_rollout","codex":{"baseline":{},"pending_spawn_call_ids":[],"discovered_child_ids":["` + childID + `"]}}`
	emptyState := `{"version":1,"source_kind":"codex_rollout","codex":{"baseline":{},"pending_spawn_call_ids":[],"discovered_child_ids":[]}}`
	for generation, state := range []string{oldState, emptyState} {
		mustInsertUsageSource(t, s, now, domain.UsageSourceRecord{
			BindingID:       binding.ID,
			Kind:            domain.UsageSourceCodexRollout,
			NativeSessionID: rootID,
			ArtifactPath:    "/tmp/codex/root.jsonl",
			FileIdentity:    fmt.Sprintf("root-%d", generation),
			Generation:      int64(generation),
			ParserStateJSON: state,
			State:           domain.UsageSourceComplete,
		})
	}

	completed, err := s.CompleteUsageBindingIfSettled(ctx, binding.ID, now)
	if err != nil || !completed {
		sources, _ := s.ListUsageSourcesForBinding(ctx, binding.ID)
		got, _, _ := s.GetUsageBinding(ctx, sess.ID, sess.Harness, rootID)
		t.Fatalf("completion with superseded child edge = %v, err=%v, binding=%+v, sources=%+v", completed, err, got, sources)
	}
}

func TestUsageBindingValidatesCodexDiscoveryStateShapes(t *testing.T) {
	const childID = "22222222-2222-4222-8222-222222222222"
	tests := []struct {
		name          string
		state         string
		wantCompleted bool
	}{
		{name: "scalar discovered ids", state: `{"version":1,"source_kind":"codex_rollout","codex":{"discovered_child_ids":"` + childID + `"}}`, wantCompleted: true},
		{name: "object discovered ids", state: `{"version":1,"source_kind":"codex_rollout","codex":{"discovered_child_ids":{"child":"` + childID + `"}}}`, wantCompleted: true},
		{name: "future version", state: `{"version":2,"source_kind":"codex_rollout","codex":{"discovered_child_ids":["` + childID + `"]}}`, wantCompleted: true},
		{name: "wrong source kind", state: `{"version":1,"source_kind":"claude_main","codex":{"discovered_child_ids":["` + childID + `"]}}`, wantCompleted: true},
		{name: "non object codex payload", state: `{"version":1,"source_kind":"codex_rollout","codex":"not-an-object"}`, wantCompleted: true},
		{name: "noncanonical child", state: `{"version":1,"source_kind":"codex_rollout","codex":{"discovered_child_ids":["22222222-2222-4222-8222-22222222222A"]}}`, wantCompleted: true},
		{name: "mixed-type child array", state: `{"version":1,"source_kind":"codex_rollout","codex":{"discovered_child_ids":["` + childID + `",7]}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestStore(t)
			ctx := context.Background()
			sess := seedUsageSession(t, s, domain.HarnessCodex)
			now := time.Unix(1700000000, 0).UTC()
			binding := mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
				NativeRootID: "11111111-1111-4111-8111-111111111111",
				State:        domain.UsageBindingActive,
			})
			mustInsertUsageSource(t, s, now, domain.UsageSourceRecord{
				BindingID:       binding.ID,
				Kind:            domain.UsageSourceCodexRollout,
				NativeSessionID: binding.NativeRootID,
				ArtifactPath:    "/tmp/codex/root.jsonl",
				FileIdentity:    "root",
				ParserStateJSON: tt.state,
				State:           domain.UsageSourceComplete,
			})

			discovery, err := s.ListUsageDiscoveryBindings(ctx, 0, 8)
			mustNoError(t, err)
			if len(discovery) != 0 {
				t.Fatalf("invalid state invented discovery bindings: %+v", discovery)
			}
			if _, err := s.UpdateUsageBindingState(ctx, binding.ID, domain.UsageBindingFinalizing, "", now); err != nil {
				t.Fatal(err)
			}
			completed, err := s.CompleteUsageBindingIfSettled(ctx, binding.ID, now)
			mustNoError(t, err)
			if completed != tt.wantCompleted {
				t.Fatalf("completed = %v, want %v", completed, tt.wantCompleted)
			}
		})
	}
}

func TestUsageRowsCascadeWhenSeedSessionDeleted(t *testing.T) {
	s, dataDir := newUsageTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "usage")
	now := time.Unix(1700000000, 0).UTC()
	sess, err := s.CreateSession(ctx, domain.SessionRecord{
		ProjectID: "usage",
		Kind:      domain.KindWorker,
		Harness:   domain.HarnessCodex,
		Activity:  domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
		CreatedAt: now,
		UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("create seed session: %v", err)
	}
	source := seedUsageSource(t, s, sess, now)
	if err := s.ApplyUsageChunk(ctx, source.ID, 0, source.UpdatedAt, domain.SourceCursorState{ByteOffset: 10, State: domain.UsageSourceComplete, UpdatedAt: now}, []domain.ModelUsageEvent{
		usageEvent("event-1", canonicalUsageTokens(1, 0, 1, 1)),
	}); err != nil {
		t.Fatalf("apply event: %v", err)
	}

	deleted, err := s.DeleteSession(ctx, sess.ID)
	if err != nil || !deleted {
		t.Fatalf("delete seed session = %v, %v; want true nil", deleted, err)
	}
	bindings, err := s.ListUsageBindingsForSession(ctx, sess.ID)
	mustNoError(t, err, "bindings after delete")
	events, _, _ := usageEventTotals(t, dataDir, sess.ID)
	if len(bindings) != 0 || events != 0 {
		t.Fatalf("rows after delete = bindings:%d events:%d, want zero", len(bindings), events)
	}
}

func TestApplyUsageChunkPersistsPerEventCostCoverageFacts(t *testing.T) {
	s, dataDir := newUsageTestStore(t)
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	source := seedUsageSource(t, s, sess, now)
	value := func(n int64) *int64 { return &n }
	events := []domain.ModelUsageEvent{
		{
			ProviderID: domain.UsageProviderOpenAI, BillingProviderID: "openai",
			BillingProviderSource: domain.UsageBillingProviderObserved,
			ModelID:               "shared-model", SourceEventKey: "complete",
			MeasurementKind: domain.UsageMeasurementNativeReported,
			Tokens:          canonicalUsageTokens(10, 4, 6, 2),
			Costs: domain.UsageEventCosts{
				InputCostNanos: value(20), CachedInputCostNanos: value(10),
				OutputCostNanos: value(70), EstimatedCostNanos: value(100), PricingVersion: "openai-v1",
			},
		},
		{
			ProviderID: domain.UsageProviderOpenAI, BillingProviderID: "zai",
			BillingProviderSource: domain.UsageBillingProviderInferred,
			ModelID:               "shared-model", SourceEventKey: "partial",
			MeasurementKind: domain.UsageMeasurementNativeReported,
			Tokens:          canonicalUsageTokens(5, 0, 5, 1),
			Costs: domain.UsageEventCosts{
				InputCostNanos: value(30), OutputCostNanos: value(5),
				PricingVersion: "zai-v1",
			},
		},
	}
	if err := s.ApplyUsageChunk(ctx, source.ID, 0, source.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 10, State: domain.UsageSourceComplete, UpdatedAt: now,
	}, events); err != nil {
		t.Fatalf("apply cost events: %v", err)
	}

	// Every event keeps its own provider and coverage facts on its row; a row
	// with an observed total leaves its component costs unpriced-but-known.
	rows := usageEventRows(t, dataDir, sess.ID)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want both events persisted", len(rows))
	}
	byKey := make(map[string]usageEventRow, len(rows))
	for _, row := range rows {
		byKey[row.key] = row
	}
	complete, ok := byKey["complete"]
	if !ok {
		t.Fatalf("complete event missing: %+v", rows)
	}
	if complete.modelID != "shared-model" || complete.billingProviderID.String != "openai" ||
		complete.billingProviderSource.String != string(domain.UsageBillingProviderObserved) ||
		complete.input.Int64 != 10 || complete.output.Int64 != 2 ||
		!complete.estimatedCost.Valid || complete.estimatedCost.Int64 != 100 ||
		complete.inputCost.Int64 != 20 || complete.cachedInputCost.Int64 != 10 || complete.outputCost.Int64 != 70 {
		t.Fatalf("complete row = %+v", complete)
	}
	partial := byKey["partial"]
	if partial.billingProviderID.String != "zai" ||
		partial.billingProviderSource.String != string(domain.UsageBillingProviderInferred) ||
		partial.input.Int64 != 5 || partial.output.Int64 != 1 ||
		partial.estimatedCost.Valid || partial.inputCost.Int64 != 30 ||
		partial.cachedInputCost.Valid || partial.outputCost.Int64 != 5 {
		t.Fatalf("partial row = %+v", partial)
	}
}

func TestUsageIntegritySeparatesRetriesFromIntegrityFailures(t *testing.T) {
	s, dataDir := newUsageTestStore(t)
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()
	transientSession := seedUsageSession(t, s, domain.HarnessCodex)
	transientSource := seedUsageSource(t, s, transientSession, now)
	if err := s.ApplyUsageChunk(ctx, transientSource.ID, 0, transientSource.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 1,
		State:      domain.UsageSourceActive,
		UpdatedAt:  now,
	}, []domain.ModelUsageEvent{
		usageEvent("transient-event", canonicalUsageTokens(1, 0, 1, 0)),
	}); err != nil {
		t.Fatalf("seed transient usage: %v", err)
	}
	if _, err := s.MarkUsageSourceState(
		ctx,
		transientSource.ID,
		domain.UsageSourceError,
		domain.UsageErrorSourceReadFailed,
		nil,
		now,
	); err != nil {
		t.Fatalf("mark transient failure: %v", err)
	}

	incompleteSession := seedUsageSession(t, s, domain.HarnessCodex)
	incompleteSource := seedUsageSource(t, s, incompleteSession, now)
	if err := s.ApplyUsageChunk(ctx, incompleteSource.ID, 0, incompleteSource.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 1,
		State:      domain.UsageSourceActive,
		UpdatedAt:  now,
	}, []domain.ModelUsageEvent{
		usageEvent("incomplete-event", canonicalUsageTokens(1, 0, 1, 0)),
	}); err != nil {
		t.Fatalf("seed incomplete usage: %v", err)
	}
	if _, err := s.MarkUsageSourceState(
		ctx,
		incompleteSource.ID,
		domain.UsageSourceComplete,
		domain.UsageErrorSourceEventConflict,
		nil,
		now,
	); err != nil {
		t.Fatalf("mark integrity failure: %v", err)
	}

	if usageSessionIncomplete(t, dataDir, transientSession.ID) {
		t.Fatal("transient retry marked the session integrity-incomplete")
	}
	if !usageSessionIncomplete(t, dataDir, incompleteSession.ID) {
		t.Fatal("integrity failure did not mark the session incomplete")
	}
}

func TestUsageSessionAggregatesParentChildAndMultipleBindingsExactlyOnce(t *testing.T) {
	s, dataDir := newUsageTestStore(t)
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()
	sess := seedUsageSession(t, s, domain.HarnessCodex)

	newBinding := func(nativeRootID string) domain.UsageBindingRecord {
		t.Helper()
		return mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
			NativeRootID:   nativeRootID,
			InitialModelID: "gpt-5",
			State:          domain.UsageBindingActive,
		})
	}
	newSource := func(binding domain.UsageBindingRecord, nativeID, subagentID, path string) domain.UsageSourceRecord {
		t.Helper()
		return mustInsertUsageSource(t, s, now, domain.UsageSourceRecord{
			BindingID:       binding.ID,
			Kind:            domain.UsageSourceCodexRollout,
			NativeSessionID: nativeID,
			SubagentID:      subagentID,
			ArtifactPath:    path,
			FileIdentity:    nativeID,
			State:           domain.UsageSourceActive,
		})
	}
	apply := func(source domain.UsageSourceRecord, key string, input, output int64, observedAt time.Time) {
		t.Helper()
		err := s.ApplyUsageChunk(ctx, source.ID, 0, source.UpdatedAt, domain.SourceCursorState{
			ByteOffset: 10,
			State:      domain.UsageSourceComplete,
			UpdatedAt:  observedAt,
		}, []domain.ModelUsageEvent{usageEvent(key, canonicalUsageTokens(input, 0, input, output))})
		if err != nil {
			t.Fatalf("apply source %d: %v", source.ID, err)
		}
	}

	rootBinding := newBinding("root-thread")
	parent := newSource(rootBinding, "root-thread", "", "/tmp/codex/root.jsonl")
	child := newSource(rootBinding, "child-thread", "child-thread", "/tmp/codex/child.jsonl")
	secondBinding := newBinding("resumed-thread")
	resumed := newSource(secondBinding, "resumed-thread", "", "/tmp/codex/resumed.jsonl")
	apply(parent, "parent-event", 100, 20, now)
	apply(child, "child-event", 30, 5, now.Add(time.Second))
	apply(resumed, "resumed-event", 50, 10, now.Add(2*time.Second))
	for _, binding := range []domain.UsageBindingRecord{rootBinding, secondBinding} {
		if _, err := s.UpdateUsageBindingState(ctx, binding.ID, domain.UsageBindingComplete, "", now); err != nil {
			t.Fatalf("complete binding %d: %v", binding.ID, err)
		}
	}

	events, input, output := usageEventTotals(t, dataDir, sess.ID)
	if events != 3 || input != 180 || output != 35 {
		t.Fatalf("persisted events = count:%d input:%d output:%d, want parent, child, and resumed counted exactly once as 180/35",
			events, input, output)
	}
}

func seedUsageSession(t *testing.T, s *sqlite.Store, harness domain.AgentHarness) domain.SessionRecord {
	t.Helper()
	ctx := context.Background()
	seedProject(t, s, "usage")
	rec := sampleRecord("usage")
	rec.Harness = harness
	got, err := s.CreateSession(ctx, rec)
	mustNoError(t, err, "create usage session")
	return got
}

func seedUsageSource(t *testing.T, s *sqlite.Store, sess domain.SessionRecord, now time.Time) domain.UsageSourceRecord {
	t.Helper()
	initialModelID := "gpt-5"
	sourceKind := domain.UsageSourceCodexRollout
	artifactPath := "/tmp/codex/rollout.jsonl"
	if sess.Harness == domain.HarnessClaudeCode {
		initialModelID = "claude-x"
		sourceKind = domain.UsageSourceClaudeMain
		artifactPath = "/tmp/claude/transcript.jsonl"
	}
	binding := mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
		NativeRootID:   "root-thread",
		InitialModelID: initialModelID,
		State:          domain.UsageBindingActive,
	})
	return mustInsertUsageSource(t, s, now, domain.UsageSourceRecord{
		BindingID:       binding.ID,
		Kind:            sourceKind,
		NativeSessionID: "child-thread",
		ArtifactPath:    artifactPath,
		FileIdentity:    "dev:ino",
		State:           domain.UsageSourcePending,
	})
}

func mustUpsertUsageBinding(
	t *testing.T,
	s *sqlite.Store,
	session domain.SessionRecord,
	now time.Time,
	record domain.UsageBindingRecord,
) domain.UsageBindingRecord {
	t.Helper()
	record.SessionID = session.ID
	record.Harness = session.Harness
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = now
	}
	binding, err := s.UpsertUsageBinding(context.Background(), record)
	mustNoError(t, err)
	return binding
}

func mustInsertUsageSource(
	t *testing.T,
	s *sqlite.Store,
	now time.Time,
	record domain.UsageSourceRecord,
) domain.UsageSourceRecord {
	t.Helper()
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = now
	}
	source, err := s.InsertUsageSource(context.Background(), record)
	mustNoError(t, err)
	return source
}

func usageEvent(key string, tokens domain.UsageTokenMetrics) domain.ModelUsageEvent {
	return domain.ModelUsageEvent{
		ProviderID:        domain.UsageProviderOpenAI,
		ModelID:           "gpt-5",
		MeasurementKind:   domain.UsageMeasurementNativeReported,
		Tokens:            tokens,
		ProviderUsageJSON: codexProviderUsage(0, 0),
		SourceEventKey:    key,
	}
}

// codexProviderUsage is payload.info reduced to the per-event vector the store
// round-trips and pricing later reads.
func codexProviderUsage(cacheWrite, reasoning int64) string {
	return fmt.Sprintf(
		`{"last_token_usage":{"cache_write_input_tokens":%d,"reasoning_output_tokens":%d}}`,
		cacheWrite, reasoning,
	)
}

func anthropicProviderUsage(directInput, cacheCreationInput int64, fiveM, oneH *int64) string {
	usage := map[string]any{
		"input_tokens":                directInput,
		"cache_creation_input_tokens": cacheCreationInput,
	}
	if fiveM != nil && oneH != nil {
		usage["cache_creation"] = map[string]any{
			"ephemeral_5m_input_tokens": *fiveM, "ephemeral_1h_input_tokens": *oneH,
		}
	}
	encoded, err := json.Marshal(usage)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

func pricedCandidateEvent(key string) domain.ModelUsageEvent {
	event := usageEvent(key, canonicalUsageTokens(5, 1, 4, 3))
	event.BillingProviderID = "openai"
	event.BillingProviderSource = domain.UsageBillingProviderObserved
	event.ModelID = "gpt-test"
	event.Costs.PricingVersion = "catalog-v1"
	return event
}

func anthropicUsageEvent(key string, directInput, cacheCreationInput, cachedInput, output int64) domain.ModelUsageEvent {
	input := directInput + cacheCreationInput + cachedInput
	uncachedInput := directInput + cacheCreationInput
	return domain.ModelUsageEvent{
		ProviderID:        domain.UsageProviderAnthropic,
		ModelID:           "claude-x",
		MeasurementKind:   domain.UsageMeasurementNativeReported,
		Tokens:            canonicalUsageTokens(input, cachedInput, uncachedInput, output),
		ProviderUsageJSON: anthropicProviderUsage(directInput, cacheCreationInput, nil, nil),
		SourceEventKey:    key,
	}
}

func canonicalUsageTokens(input, cachedInput, uncachedInput, output int64) domain.UsageTokenMetrics {
	return domain.UsageTokenMetrics{
		InputTokens: &input, CachedInputTokens: &cachedInput, UncachedInputTokens: &uncachedInput,
		OutputTokens: &output,
	}
}

func assertUsageSourceOffset(t *testing.T, s *sqlite.Store, sourceID int64, want int64) {
	t.Helper()
	got, ok, err := s.GetUsageSourceForIngestion(context.Background(), sourceID)
	if err != nil || !ok {
		t.Fatalf("get usage source: ok=%v err=%v", ok, err)
	}
	if got.Source.ByteOffset != want {
		t.Fatalf("source offset = %d, want %d", got.Source.ByteOffset, want)
	}
}

func mustNoError(t testing.TB, err error, context ...string) {
	t.Helper()
	if err != nil {
		if len(context) > 0 {
			t.Fatalf("%s: %v", context[0], err)
		}
		t.Fatal(err)
	}
}

// Break caught: a physically replaced transcript re-emits the same logical event
// under the same stable key, so replay deduplicates against the row the retired
// generation left behind and the row keeps pointing at that generation. The
// legacy repairer skips a source retired as artifact_replaced and the
// replacement owns no row for the event, so an attribution that never landed
// could never land — the cost stayed NULL for the life of the row.
func TestApplyUsageChunkRehomesAnOpenDuplicateToTheReplacementSource(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessClaudeCode)
	now := time.Unix(1700000000, 0).UTC()
	retired := seedUsageSource(t, s, sess, now)

	// Unattributed on the original generation, exactly what the repairer exists
	// to finish.
	event := anthropicUsageEvent("replaced-event", 5, 10, 5, 4)
	mustNoError(t, s.ApplyUsageChunk(ctx, retired.ID, 0, retired.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now,
	}, []domain.ModelUsageEvent{event}), "seed unattributed event")

	replacement, err := s.ReplaceUsageSource(ctx, retired.ID, domain.UsageErrorArtifactReplaced, domain.UsageSourceRecord{
		BindingID:       retired.BindingID,
		Kind:            retired.Kind,
		NativeSessionID: retired.NativeSessionID,
		ArtifactPath:    retired.ArtifactPath,
		FileIdentity:    retired.FileIdentity + "-next",
		Generation:      retired.Generation + 1,
		State:           domain.UsageSourcePending,
		UpdatedAt:       now.Add(time.Second),
	}, now.Add(time.Second))
	mustNoError(t, err, "replace source")

	// The replacement replays a byte-identical logical event.
	mustNoError(t, s.ApplyUsageChunk(ctx, replacement.ID, 0, replacement.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now.Add(2 * time.Second),
	}, []domain.ModelUsageEvent{event}), "replay onto the replacement")

	assertHomedTo := func(want int64, why string) {
		t.Helper()
		candidates, err := s.ListLegacyUsageEvents(ctx, want)
		mustNoError(t, err, "list legacy events")
		if len(candidates) != 1 {
			t.Fatalf("%s: source %d owns %d open events, want 1", why, want, len(candidates))
		}
	}
	assertHomedTo(replacement.ID, "after replacement replay")

	sources, err := s.ListLegacyUsageSources(ctx)
	mustNoError(t, err, "list legacy sources")
	for _, candidate := range sources {
		if candidate.Source.ID == retired.ID {
			t.Fatal("the retired generation still owns the open event, where repair will never reach it")
		}
	}

	// Idempotent: replaying again neither duplicates the row nor moves it back.
	mustNoError(t, s.ApplyUsageChunk(ctx, replacement.ID, 10, now.Add(2*time.Second), domain.SourceCursorState{
		ByteOffset: 20, State: domain.UsageSourceActive, UpdatedAt: now.Add(3 * time.Second),
	}, []domain.ModelUsageEvent{event}), "replay twice")
	assertHomedTo(replacement.ID, "after a repeated replay")

	open, err := s.HasOpenUsageAttribution(ctx, replacement.ID)
	mustNoError(t, err, "check open attribution")
	if !open {
		t.Fatal("the rehomed row is not reported open, so ingestion will not ask for a repair pass")
	}
}

// An inferred attribution is open everywhere else, so it has to move too:
// stranded on a retired generation it keeps a guessed provider and the cost
// derived from it, where no observation can reach either.
func TestApplyUsageChunkRehomesAnInferredDuplicateToTheReplacementSource(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessClaudeCode)
	now := time.Unix(1700000000, 0).UTC()
	retired := seedUsageSource(t, s, sess, now)

	event := anthropicUsageEvent("inferred-event", 5, 10, 5, 4)
	event.BillingProviderID = "anthropic"
	event.BillingProviderSource = domain.UsageBillingProviderInferred
	mustNoError(t, s.ApplyUsageChunk(ctx, retired.ID, 0, retired.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now,
	}, []domain.ModelUsageEvent{event}), "seed inferred event")

	replacement, err := s.ReplaceUsageSource(ctx, retired.ID, domain.UsageErrorArtifactReplaced, domain.UsageSourceRecord{
		BindingID:       retired.BindingID,
		Kind:            retired.Kind,
		NativeSessionID: retired.NativeSessionID,
		ArtifactPath:    retired.ArtifactPath,
		FileIdentity:    retired.FileIdentity + "-next",
		Generation:      retired.Generation + 1,
		State:           domain.UsageSourcePending,
		UpdatedAt:       now.Add(time.Second),
	}, now.Add(time.Second))
	mustNoError(t, err, "replace source")

	mustNoError(t, s.ApplyUsageChunk(ctx, replacement.ID, 0, replacement.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now.Add(2 * time.Second),
	}, []domain.ModelUsageEvent{event}), "replay onto the replacement")

	candidates, err := s.ListLegacyUsageEvents(ctx, replacement.ID)
	mustNoError(t, err, "list legacy events")
	if len(candidates) != 1 || candidates[0].BillingProviderSource != domain.UsageBillingProviderInferred {
		t.Fatalf("replacement owns %d open events, want the inferred one: %+v", len(candidates), candidates)
	}
	stranded, err := s.ListLegacyUsageEvents(ctx, retired.ID)
	mustNoError(t, err, "list retired events")
	if len(stranded) != 0 {
		t.Fatalf("the retired generation kept %d open events", len(stranded))
	}
}

// Break caught: replay used to compare the inferred provider with the newly
// observed provider before rehoming the stable event, rejecting the evidence
// that should replace the inference and its provider-specific cost.
func TestApplyUsageChunkPromotesRehomedInferenceToObservedProvider(t *testing.T) {
	dataDir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dataDir)
	ctx := context.Background()
	sess := seedUsageSession(t, s, domain.HarnessClaudeCode)
	now := time.Unix(1700000000, 0).UTC()
	retired := seedUsageSource(t, s, sess, now)

	anthropicInputCost, anthropicCachedCost, anthropicOutputCost, anthropicTotal := int64(11), int64(3), int64(5), int64(19)
	inferred := anthropicUsageEvent("provider-promotion", 5, 10, 5, 4)
	inferred.BillingProviderID = "anthropic"
	inferred.BillingProviderSource = domain.UsageBillingProviderInferred
	inferred.Costs = domain.UsageEventCosts{
		InputCostNanos:       &anthropicInputCost,
		CachedInputCostNanos: &anthropicCachedCost,
		OutputCostNanos:      &anthropicOutputCost,
		EstimatedCostNanos:   &anthropicTotal,
		PricingVersion:       "anthropic-v1",
	}
	mustNoError(t, s.ApplyUsageChunk(ctx, retired.ID, 0, retired.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now,
	}, []domain.ModelUsageEvent{inferred}), "seed inferred Anthropic event")

	replacement, err := s.ReplaceUsageSource(ctx, retired.ID, domain.UsageErrorArtifactReplaced, domain.UsageSourceRecord{
		BindingID:       retired.BindingID,
		Kind:            retired.Kind,
		NativeSessionID: retired.NativeSessionID,
		ArtifactPath:    retired.ArtifactPath,
		FileIdentity:    retired.FileIdentity + "-next",
		Generation:      retired.Generation + 1,
		State:           domain.UsageSourcePending,
		UpdatedAt:       now.Add(time.Second),
	}, now.Add(time.Second))
	mustNoError(t, err, "replace source")

	zaiInputCost, zaiCachedCost, zaiOutputCost, zaiTotal := int64(23), int64(3), int64(5), int64(31)
	observed := inferred
	observed.BillingProviderID = "zai"
	observed.BillingProviderSource = domain.UsageBillingProviderObserved
	observed.Costs = domain.UsageEventCosts{
		InputCostNanos:       &zaiInputCost,
		CachedInputCostNanos: &zaiCachedCost,
		OutputCostNanos:      &zaiOutputCost,
		EstimatedCostNanos:   &zaiTotal,
		PricingVersion:       "zai-v2",
	}
	mustNoError(t, s.ApplyUsageChunk(ctx, replacement.ID, 0, replacement.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now.Add(2 * time.Second),
	}, []domain.ModelUsageEvent{observed}), "promote replayed event to observed Z.AI")

	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	mustNoError(t, err, "open raw sqlite")
	t.Cleanup(func() { _ = raw.Close() })
	var sourceID, inputCost, cachedCost, outputCost, total int64
	var provider, providerSource, version string
	mustNoError(t, raw.QueryRow(`
SELECT usage_source_id, billing_provider_id, billing_provider_source,
       input_cost_nanos, cached_input_cost_nanos, output_cost_nanos,
       estimated_cost_nanos, pricing_version
FROM model_usage_events
WHERE source_event_key = 'provider-promotion'`).Scan(
		&sourceID, &provider, &providerSource, &inputCost, &cachedCost, &outputCost, &total, &version,
	), "read promoted event")
	if sourceID != replacement.ID || provider != "zai" || providerSource != "observed" ||
		inputCost != zaiInputCost || cachedCost != zaiCachedCost || outputCost != zaiOutputCost ||
		total != zaiTotal || version != "zai-v2" {
		t.Fatalf("promoted event = source %d provider %q/%q costs %d/%d/%d/%d version %q; want source %d zai/observed costs %d/%d/%d/%d version zai-v2",
			sourceID, provider, providerSource, inputCost, cachedCost, outputCost, total, version,
			replacement.ID, zaiInputCost, zaiCachedCost, zaiOutputCost, zaiTotal)
	}
	open, err := s.HasOpenUsageAttribution(ctx, replacement.ID)
	mustNoError(t, err, "check promoted attribution")
	if open {
		t.Fatal("observed replacement remains open for attribution repair")
	}
}

func usageTestInt64(v int64) *int64 { return &v }

// usageTestDBFingerprint hashes the main database file and reads the raw
// connection's data_version, which only changes when some connection commits
// a write. Together they prove the report read leaves no trace.
func usageTestDBFingerprint(t *testing.T, dataDir string, raw *sql.DB) (string, int64) {
	t.Helper()
	blob, err := os.ReadFile(filepath.Join(dataDir, "ao.db"))
	mustNoError(t, err, "read database file")
	var version int64
	if err := raw.QueryRow(`PRAGMA data_version`).Scan(&version); err != nil {
		t.Fatalf("read data_version: %v", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(blob)), version
}

// The session usage report: two bindings from a resume, one replayed source
// event key across them, nil counters and an undated event kept unknown. The
// store read returns the durable rows in insertion order and provably writes
// nothing; the reducer deduplicates and reports the missing measurements.
func TestListUsageEventsForSessionFeedsTurnMetricsReadOnly(t *testing.T) {
	s, dataDir := newUsageTestStore(t)
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	t1 := now.Add(-2 * time.Minute)
	t2 := now.Add(-time.Minute)

	bindingA := mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
		NativeRootID: "root-a", InitialModelID: "gpt-5", State: domain.UsageBindingActive,
	})
	sourceA := mustInsertUsageSource(t, s, now, domain.UsageSourceRecord{
		BindingID: bindingA.ID, Kind: domain.UsageSourceCodexRollout,
		NativeSessionID: "child-a", ArtifactPath: "/tmp/codex/a.jsonl",
		FileIdentity: "dev:ino", State: domain.UsageSourcePending,
	})
	bindingB := mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
		NativeRootID: "root-b", InitialModelID: "gpt-5", State: domain.UsageBindingActive,
	})
	sourceB := mustInsertUsageSource(t, s, now, domain.UsageSourceRecord{
		BindingID: bindingB.ID, Kind: domain.UsageSourceCodexRollout,
		NativeSessionID: "child-b", ArtifactPath: "/tmp/codex/b.jsonl",
		FileIdentity: "dev:ino2", State: domain.UsageSourcePending,
	})

	first := usageEvent("evt-1", canonicalUsageTokens(100, 50, 50, 20))
	first.CreatedAt = t1
	partial := usageEvent("evt-2", domain.UsageTokenMetrics{
		CachedInputTokens: usageTestInt64(5), OutputTokens: usageTestInt64(10),
	})
	partial.CreatedAt = t2
	replayed := usageEvent("evt-1", canonicalUsageTokens(100, 50, 50, 20))
	replayed.CreatedAt = t1
	undated := usageEvent("evt-3", domain.UsageTokenMetrics{})
	undated.MeasurementKind = domain.UsageMeasurementUnknown
	mustNoError(t, s.ApplyUsageChunk(ctx, sourceA.ID, 0, sourceA.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now,
	}, []domain.ModelUsageEvent{first, partial}))
	mustNoError(t, s.ApplyUsageChunk(ctx, sourceB.ID, 0, sourceB.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now,
	}, []domain.ModelUsageEvent{replayed, undated}))

	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	mustNoError(t, err, "open raw sqlite")
	t.Cleanup(func() { _ = raw.Close() })

	events, err := s.ListUsageEventsForSession(ctx, sess.ID)
	mustNoError(t, err, "list usage events for session")
	if len(events) != 4 {
		t.Fatalf("events=%d, want the four durable rows including the cross-binding replay", len(events))
	}
	keys := make([]string, 0, len(events))
	for _, event := range events {
		keys = append(keys, event.SourceEventKey)
	}
	if !reflect.DeepEqual(keys, []string{"evt-1", "evt-2", "evt-1", "evt-3"}) {
		t.Fatalf("rows=%v, want insertion order across both bindings", keys)
	}
	replayRows, err := raw.QueryContext(ctx, `
SELECT binding_id FROM model_usage_events WHERE source_event_key = 'evt-1' ORDER BY id`)
	if err != nil {
		t.Fatalf("read replay bindings: %v", err)
	}
	defer func() { _ = replayRows.Close() }()
	var replayBindings []int64
	for replayRows.Next() {
		var id int64
		if err := replayRows.Scan(&id); err != nil {
			t.Fatalf("scan replay binding: %v", err)
		}
		replayBindings = append(replayBindings, id)
	}
	mustNoError(t, replayRows.Err(), "iterate replay bindings")
	if !reflect.DeepEqual(replayBindings, []int64{bindingA.ID, bindingB.ID}) {
		t.Fatalf("replay bindings=%v, want the same key once per binding", replayBindings)
	}
	if !events[0].CreatedAt.Equal(t1) || !events[1].CreatedAt.Equal(t2) {
		t.Fatalf("createdAt=(%v,%v), want the stored timestamps round-tripped", events[0].CreatedAt, events[1].CreatedAt)
	}
	if !events[2].CreatedAt.Equal(t1) || events[2].Tokens.InputTokens == nil {
		t.Fatalf("replayed row ts=%v input=%v, want the replayed row's own facts round-tripped", events[2].CreatedAt, events[2].Tokens.InputTokens)
	}
	if !events[3].CreatedAt.IsZero() {
		t.Fatalf("undated row ts=%v, want a NULL created_at back as the zero time", events[3].CreatedAt)
	}

	before, versionBefore := usageTestDBFingerprint(t, dataDir, raw)
	repeat, err := s.ListUsageEventsForSession(ctx, sess.ID)
	mustNoError(t, err, "repeat list usage events for session")
	after, versionAfter := usageTestDBFingerprint(t, dataDir, raw)
	if !reflect.DeepEqual(events, repeat) || before != after || versionBefore != versionAfter {
		t.Fatalf("read not stable or not read-only: equal=%v db=%s->%s dataVersion=%d->%d",
			reflect.DeepEqual(events, repeat), before[:12], after[:12], versionBefore, versionAfter)
	}

	turnStart := now.Add(-30 * time.Minute)
	completedAt := turnStart.Add(2 * time.Minute)
	runningStart := now.Add(-20 * time.Minute)
	turns := []domain.ConversationTurn{
		{ID: "c9bf9e57-6c1b-4c31-b33d-2b51f2e0a511", State: domain.TurnStateCompleted, StartedAt: &turnStart, CompletedAt: &completedAt},
		{ID: "9e107d9f-1b3c-4a7e-8b2f-6c5d4e3a2109", State: domain.TurnStateRunning, StartedAt: &runningStart},
	}
	metrics := session.ReduceTurnMetrics(turns, events, now, 0)
	if metrics.Turns != 2 || metrics.TimedTurns != 1 || metrics.TotalWallMS != 120000 ||
		metrics.StalledRunning != 1 || metrics.MaxRunningSilenceMS != 1200000 {
		t.Fatalf("turn metrics=%+v, want one timed turn and one stalled run", metrics)
	}
	if metrics.UsageEvents != 3 || metrics.UsageDuplicates != 1 {
		t.Fatalf("usage=%d duplicates=%d, want the cross-binding replay deduplicated once", metrics.UsageEvents, metrics.UsageDuplicates)
	}
	if metrics.InputTokens != 100 || metrics.CachedInputTokens != 55 || metrics.OutputTokens != 30 {
		t.Fatalf("tokens=(%d,%d,%d), want only metered counters summed", metrics.InputTokens, metrics.CachedInputTokens, metrics.OutputTokens)
	}
	if metrics.EventsMissingInputTokens != 2 || metrics.EventsMissingCachedTokens != 1 ||
		metrics.EventsMissingOutputTokens != 1 || metrics.EventsMissingTimestamp != 1 {
		t.Fatalf("missing=(input %d, cached %d, output %d, ts %d), want nil counters and the undated event explicit",
			metrics.EventsMissingInputTokens, metrics.EventsMissingCachedTokens, metrics.EventsMissingOutputTokens, metrics.EventsMissingTimestamp)
	}
	if !metrics.UsageSpanStart.Equal(t1) || !metrics.UsageSpanEnd.Equal(t2) {
		t.Fatalf("span=(%v,%v), want the timed events only", metrics.UsageSpanStart, metrics.UsageSpanEnd)
	}
	if metrics.UsageByMeasurement[domain.UsageMeasurementNativeReported] != 2 ||
		metrics.UsageByMeasurement[domain.UsageMeasurementUnknown] != 1 {
		t.Fatalf("byMeasurement=%v, want two native and one unknown", metrics.UsageByMeasurement)
	}
}

// Local acceptance for the usage report interface (fork #676): the exact chain
// a report consumer runs — synthetic store, read-only session query, reducer,
// renderer — over one fixture, with the rendered output asserted line for
// line. Unknown stays unknown (never a zero), the replayed event is
// deduplicated, the span bounds are the timed events' own timestamps, the
// running turn flags at exactly the default threshold, and the invocation is
// proven to write nothing.
func TestTurnUsageReportInterfaceReadOnlyAcceptance(t *testing.T) {
	s, dataDir := newUsageTestStore(t)
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	t1 := now.Add(-2 * time.Minute)
	t2 := now.Add(-time.Minute)

	bindingA := mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
		NativeRootID: "root-a", InitialModelID: "gpt-5", State: domain.UsageBindingActive,
	})
	sourceA := mustInsertUsageSource(t, s, now, domain.UsageSourceRecord{
		BindingID: bindingA.ID, Kind: domain.UsageSourceCodexRollout,
		NativeSessionID: "child-a", ArtifactPath: "/tmp/codex/a.jsonl",
		FileIdentity: "dev:ino", State: domain.UsageSourcePending,
	})
	bindingB := mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
		NativeRootID: "root-b", InitialModelID: "gpt-5", State: domain.UsageBindingActive,
	})
	sourceB := mustInsertUsageSource(t, s, now, domain.UsageSourceRecord{
		BindingID: bindingB.ID, Kind: domain.UsageSourceCodexRollout,
		NativeSessionID: "child-b", ArtifactPath: "/tmp/codex/b.jsonl",
		FileIdentity: "dev:ino2", State: domain.UsageSourcePending,
	})

	first := usageEvent("evt-1", canonicalUsageTokens(100, 50, 50, 20))
	first.CreatedAt = t1
	partial := usageEvent("evt-2", domain.UsageTokenMetrics{
		CachedInputTokens: usageTestInt64(5), OutputTokens: usageTestInt64(10),
	})
	partial.CreatedAt = t2
	replayed := usageEvent("evt-1", canonicalUsageTokens(100, 50, 50, 20))
	replayed.CreatedAt = t1
	undated := usageEvent("evt-3", domain.UsageTokenMetrics{})
	undated.MeasurementKind = domain.UsageMeasurementUnknown
	mustNoError(t, s.ApplyUsageChunk(ctx, sourceA.ID, 0, sourceA.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now,
	}, []domain.ModelUsageEvent{first, partial}))
	mustNoError(t, s.ApplyUsageChunk(ctx, sourceB.ID, 0, sourceB.UpdatedAt, domain.SourceCursorState{
		ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now,
	}, []domain.ModelUsageEvent{replayed, undated}))

	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	mustNoError(t, err, "open raw sqlite")
	t.Cleanup(func() { _ = raw.Close() })
	before, versionBefore := usageTestDBFingerprint(t, dataDir, raw)

	events, err := s.ListUsageEventsForSession(ctx, sess.ID)
	mustNoError(t, err, "list usage events for session")
	turnStart := now.Add(-32 * time.Minute)
	completedAt := turnStart.Add(2 * time.Minute)
	runningStart := now.Add(-10 * time.Minute)
	turns := []domain.ConversationTurn{
		{ID: "c9bf9e57-6c1b-4c31-b33d-2b51f2e0a511", State: domain.TurnStateCompleted, StartedAt: &turnStart, CompletedAt: &completedAt},
		{ID: "9e107d9f-1b3c-4a7e-8b2f-6c5d4e3a2109", State: domain.TurnStateRunning, StartedAt: &runningStart},
	}
	report := session.RenderTurnMetrics(session.ReduceTurnMetrics(turns, events, now, 0))
	t.Log("rendered report:\n" + report)

	want := strings.Join([]string{
		"turns: 2",
		"states: completed=1, running=1",
		"wall: 2m0s across 1 timed turns, 0 terminal turns missing timestamps",
		"stalled running: 1, oldest silence 10m0s",
		"failures: none",
		"usage events: 3 counted, 1 duplicates removed",
		"measurement kinds: native_reported=2, unknown=1",
		"tokens: input 100 (2 missing), cached input 55 (1 missing), output 30 (1 missing)",
		fmt.Sprintf("usage span: %s..%s (1 events missing timestamp)",
			t1.UTC().Format(time.RFC3339), t2.UTC().Format(time.RFC3339)),
	}, "\n")
	if report != want {
		t.Fatalf("report mismatch:\n got:\n%s\nwant:\n%s", report, want)
	}
	if strings.Contains(report, "input 0") {
		t.Fatal("report renders a zero where the store said unknown")
	}

	after, versionAfter := usageTestDBFingerprint(t, dataDir, raw)
	if before != after || versionBefore != versionAfter {
		t.Fatalf("report invocation wrote state: db=%s->%s dataVersion=%d->%d",
			before[:12], after[:12], versionBefore, versionAfter)
	}

	empty := session.RenderTurnMetrics(session.ReduceTurnMetrics(nil, nil, now, 0))
	wantEmpty := strings.Join([]string{
		"turns: 0",
		"wall: unknown across 0 timed turns, 0 terminal turns missing timestamps",
		"stalled running: 0, oldest silence 0s",
		"failures: none",
		"usage events: none observed",
		"tokens: unknown",
		"usage span: unknown",
	}, "\n")
	if empty != wantEmpty {
		t.Fatalf("empty report mismatch:\n got:\n%s\nwant:\n%s", empty, wantEmpty)
	}
}

func TestTurnUsageReportConflictingReplayAcrossBindings(t *testing.T) {
	s, _ := newUsageTestStore(t)
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()
	sess := seedUsageSession(t, s, domain.HarnessCodex)
	for i, input := range []int64{100, 130} {
		id := fmt.Sprintf("resume-%d", i)
		binding := mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
			NativeRootID: id, InitialModelID: "gpt-5", State: domain.UsageBindingActive,
		})
		source := mustInsertUsageSource(t, s, now, domain.UsageSourceRecord{
			BindingID: binding.ID, Kind: domain.UsageSourceCodexRollout, NativeSessionID: id,
			ArtifactPath: "/tmp/codex/" + id + ".jsonl", FileIdentity: id, State: domain.UsageSourcePending,
		})
		event := usageEvent("same-event", canonicalUsageTokens(input, 0, input, 7))
		event.CreatedAt = now.Add(time.Duration(i) * time.Minute)
		mustNoError(t, s.ApplyUsageChunk(ctx, source.ID, 0, source.UpdatedAt, domain.SourceCursorState{
			ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now,
		}, []domain.ModelUsageEvent{event}))
	}

	events, err := s.ListUsageEventsForSession(ctx, sess.ID)
	mustNoError(t, err)
	if len(events) != 2 {
		t.Fatalf("got %d rows, want both bindings", len(events))
	}
	report := session.RenderTurnMetrics(session.ReduceTurnMetrics(nil, events, now, 0))
	events[0], events[1] = events[1], events[0]
	reversed := session.RenderTurnMetrics(session.ReduceTurnMetrics(nil, events, now, 0))
	if report != reversed {
		t.Fatalf("report depends on replay order:\n%s\nreversed:\n%s", report, reversed)
	}
	want := strings.Join([]string{
		"usage events: 1 counted, 1 duplicates removed",
		"measurement kinds: native_reported=1",
		"tokens: input unknown (1 missing), cached input 0 (0 missing), output 7 (0 missing)",
		"usage span: unknown (1 events missing timestamp)",
	}, "\n")
	if !strings.HasSuffix(report, want) {
		t.Fatalf("report:\n%s\nwant usage:\n%s", report, want)
	}
}

// The session turn read scoping: only the session's own durable turns, oldest
// first, rolled-back work excluded, timestamps round-tripped into the reducer.
// The read provably writes nothing.
func TestListTurnsForSessionScopesAndFeedsReducerReadOnly(t *testing.T) {
	s, dataDir := newUsageTestStore(t)
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()
	seedProject(t, s, "usage")
	rec := sampleRecord("usage")
	rec.Mode = domain.SessionModeChat
	sess, err := s.CreateSession(ctx, rec)
	mustNoError(t, err, "create report session")
	otherRec := sampleRecord("usage")
	otherRec.Mode = domain.SessionModeChat
	other, err := s.CreateSession(ctx, otherRec)
	mustNoError(t, err, "create other session")
	conversation, err := s.CreateConversation(ctx, "conv-1", domain.ConversationScopeSession, "usage", sess.ID, now)
	mustNoError(t, err, "create conversation")
	otherConversation, err := s.CreateConversation(ctx, "conv-2", domain.ConversationScopeSession, "usage", other.ID, now)
	mustNoError(t, err, "create other conversation")
	mustNoError(t, s.ClaimChatControllerGeneration(ctx, sess.ID, "gen-1"), "claim controller generation")
	mustNoError(t, s.ClaimChatControllerGeneration(ctx, other.ID, "gen-2"), "claim other controller generation")

	appendTurn := func(conv string, session domain.SessionID, id, generation string, at time.Time) {
		t.Helper()
		created, err := s.AppendUserMessage(ctx, conv, session, generation, domain.ConversationMessage{
			ID: id + "-msg", Text: "prompt " + id, Origin: domain.MessageOriginHuman,
		}, id, at)
		if err != nil || !created {
			t.Fatalf("append %s: created=%v err=%v", id, created, err)
		}
	}
	completedStart := now.Add(-30 * time.Minute)
	completedEnd := now.Add(-28 * time.Minute)
	appendTurn(conversation.ID, sess.ID, "c9bf9e57-6c1b-4c31-b33d-2b51f2e0a511", "gen-1", completedStart.Add(-time.Minute))
	mustNoError(t, s.BindTurnToProvider(ctx, "c9bf9e57-6c1b-4c31-b33d-2b51f2e0a511", "provider-turn-1", completedStart), "bind turn-1")
	mustNoError(t, s.SettleTurn(ctx, conversation.ID, "provider-turn-1", domain.TurnStateCompleted, "", completedEnd), "settle turn-1")
	runningStart := now.Add(-20 * time.Minute)
	appendTurn(conversation.ID, sess.ID, "9e107d9f-1b3c-4a7e-8b2f-6c5d4e3a2109", "gen-1", runningStart)
	mustNoError(t, s.BindTurnToProvider(ctx, "9e107d9f-1b3c-4a7e-8b2f-6c5d4e3a2109", "provider-turn-2", runningStart), "bind turn-2")
	appendTurn(conversation.ID, sess.ID, "1f0a2b3c-4d5e-4f60-8a70-9b8c7d6e5040", "gen-1", now.Add(-5*time.Minute))
	appendTurn(conversation.ID, sess.ID, "4d4d4d4d-0000-4000-8000-000000000004", "gen-1", now.Add(-4*time.Minute))
	mustNoError(t, s.BindTurnToProvider(ctx, "4d4d4d4d-0000-4000-8000-000000000004", "provider-turn-4", now.Add(-4*time.Minute)), "bind turn-4")
	mustNoError(t, s.SettleTurn(ctx, conversation.ID, "provider-turn-4", domain.TurnStateCompleted, "", now.Add(-3*time.Minute)), "settle turn-4")
	if rolled, err := s.RollbackTurns(ctx, conversation.ID, "4d4d4d4d-0000-4000-8000-000000000004", now); err != nil || rolled == 0 {
		t.Fatalf("rollback turn-4: rolled=%d err=%v", rolled, err)
	}
	appendTurn(otherConversation.ID, other.ID, "turn-other", "gen-2", now.Add(-time.Minute))
	mustNoError(t, s.BindTurnToProvider(ctx, "turn-other", "provider-turn-other", now), "bind other turn")

	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	mustNoError(t, err, "open raw sqlite")
	t.Cleanup(func() { _ = raw.Close() })
	before, versionBefore := usageTestDBFingerprint(t, dataDir, raw)

	turns, err := s.ListTurnsForSession(ctx, sess.ID)
	mustNoError(t, err, "list turns for session")
	ids := make([]string, 0, len(turns))
	for _, turn := range turns {
		ids = append(ids, turn.ID)
	}
	if !reflect.DeepEqual(ids, []string{"c9bf9e57-6c1b-4c31-b33d-2b51f2e0a511", "9e107d9f-1b3c-4a7e-8b2f-6c5d4e3a2109", "1f0a2b3c-4d5e-4f60-8a70-9b8c7d6e5040"}) {
		t.Fatalf("ids=%v, want own turns oldest first without the rolled-back one", ids)
	}
	if turns[0].State != domain.TurnStateCompleted || turns[1].State != domain.TurnStateRunning || turns[2].State != domain.TurnStateQueued {
		t.Fatalf("states=%v, want the durable states round-tripped", ids)
	}
	if !turns[0].StartedAt.Equal(completedStart) || !turns[0].CompletedAt.Equal(completedEnd) {
		t.Fatalf("turn-1 timing=(%v,%v), want start and completion round-tripped", turns[0].StartedAt, turns[0].CompletedAt)
	}

	repeat, err := s.ListTurnsForSession(ctx, sess.ID)
	mustNoError(t, err, "repeat list turns for session")
	after, versionAfter := usageTestDBFingerprint(t, dataDir, raw)
	if !reflect.DeepEqual(turns, repeat) || before != after || versionBefore != versionAfter {
		t.Fatalf("read not stable or not read-only: equal=%v db=%s->%s dataVersion=%d->%d",
			reflect.DeepEqual(turns, repeat), before[:12], after[:12], versionBefore, versionAfter)
	}

	metrics := session.ReduceTurnMetrics(turns, nil, now, 0)
	if metrics.Turns != 3 || metrics.TurnsByState[domain.TurnStateCompleted] != 1 ||
		metrics.TurnsByState[domain.TurnStateRunning] != 1 || metrics.TurnsByState[domain.TurnStateQueued] != 1 {
		t.Fatalf("metrics=%+v, want one turn per state", metrics)
	}
	if metrics.TimedTurns != 1 || metrics.TotalWallMS != int64(2*time.Minute/time.Millisecond) ||
		metrics.TurnsMissingTiming != 0 || metrics.StalledRunning != 1 ||
		metrics.MaxRunningSilenceMS != int64(20*time.Minute/time.Millisecond) {
		t.Fatalf("timing metrics=%+v, want one timed turn, one stalled run, no missing timing", metrics)
	}
}
