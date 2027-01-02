package store_test

import (
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

func TestRunQuotaJournal(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s, err := sqlite.Open(dir)
	mustNoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	now := time.Unix(1700000000, 0).UTC()
	seed := func(key string, input int64) (domain.SessionID, int64) {
		t.Helper()
		sess := seedUsageSession(t, s, domain.HarnessCodex)
		binding := mustUpsertUsageBinding(t, s, sess, now, domain.UsageBindingRecord{
			NativeRootID: key, InitialModelID: "gpt-5", State: domain.UsageBindingActive,
		})
		src := mustInsertUsageSource(t, s, now, domain.UsageSourceRecord{
			BindingID: binding.ID, Kind: domain.UsageSourceCodexRollout, NativeSessionID: key,
			ArtifactPath: filepath.Join(dir, key+".jsonl"), FileIdentity: key, State: domain.UsageSourcePending,
		})
		measured := usageEvent(key, canonicalUsageTokens(input, 10, input-10, 5))
		estimate := usageEvent(key+"-estimate", canonicalUsageTokens(99, 0, 99, 1))
		estimate.MeasurementKind = domain.UsageMeasurementAOEstimated
		mustNoError(t, s.ApplyUsageChunk(ctx, src.ID, 0, src.UpdatedAt, domain.SourceCursorState{
			ByteOffset: 100, State: domain.UsageSourceActive, UpdatedAt: now,
		}, []domain.ModelUsageEvent{measured, estimate}))
		return sess.ID, binding.ID
	}
	first, binding1 := seed("first", 40)
	second, binding2 := seed("second", 70)
	mustNoError(t, s.Close())

	open := func() *sql.DB {
		t.Helper()
		db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "ao.db")+"?_pragma=foreign_keys(1)")
		mustNoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	db := open()
	q := gen.New(db)
	event := func(binding int64, key string) int64 {
		t.Helper()
		row, err := q.GetModelUsageEventByKey(ctx, gen.GetModelUsageEventByKeyParams{BindingID: binding, SourceEventKey: key})
		mustNoError(t, err)
		return row.ID
	}
	id1, id2 := event(binding1, "first"), event(binding2, "second")
	str := func(v string) sql.NullString { return sql.NullString{String: v, Valid: true} }
	num := func(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }
	changed := func(want int64) func(int64, error) {
		return func(n int64, err error) {
			t.Helper()
			mustNoError(t, err)
			if n != want {
				t.Fatalf("changed %d rows, want %d", n, want)
			}
		}
	}
	one := gen.StartJournalRunParams{
		RunID: "one", SessionID: string(first), TaskID: str("task"), ProjectID: str("usage"),
		HeadSha: str("0123456789abcdef0123456789abcdef01234567"),
		Role:    "worker", Harness: string(domain.HarnessCodex), Provider: str("fixture"), AccountID: str("account"),
		ConfiguredModel: str("configured"), ConfiguredEffort: str("high"), StartedMs: 11,
	}
	two := one
	two.RunID, two.SessionID, two.ConfiguredEffort = "two", string(second), str("low")
	changed(1)(q.StartJournalRun(ctx, one))
	changed(1)(q.StartJournalRun(ctx, two))
	before := gen.RecordJournalQuotaSampleParams{
		SampleID: "before", Provider: one.Provider, AccountID: one.AccountID, WindowID: str("weekly"),
		ObservedMs: 10, ResetMs: num(100), SourceKind: "fixture", Freshness: "fresh", UsedBps: num(300),
	}
	changed(1)(q.RecordJournalQuotaSample(ctx, before))
	receipt := gen.RecordJournalRunTokensParams{RunID: "one", ID: id1}
	changed(0)(q.RecordJournalRunTokens(ctx, gen.RecordJournalRunTokensParams{RunID: "one", ID: id2}))
	changed(0)(q.RecordJournalRunTokens(ctx, gen.RecordJournalRunTokensParams{RunID: "one", ID: event(binding1, "first-estimate")}))
	changed(1)(q.RecordJournalRunTokens(ctx, gen.RecordJournalRunTokensParams{RunID: "two", ID: id2}))
	tx, err := db.BeginTx(ctx, nil)
	mustNoError(t, err)
	defer func() { _ = tx.Rollback() }()
	w := q.WithTx(tx)
	changed(1)(w.RecordJournalRunTokens(ctx, receipt))
	finish := gen.FinishJournalRunParams{
		RunID: "one", FinishedMs: num(19), ResultCode: str("done"), CheckpointID: str("checkpoint"),
		ActualModel: str("gpt-5"), ActualEffort: str("medium"),
	}
	changed(1)(w.FinishJournalRun(ctx, finish))
	mustNoError(t, tx.Commit())
	mustNoError(t, db.Close())

	// Reopen the file with no live connections, then replay even a conflicting outcome.
	q = gen.New(open())
	changed(0)(q.StartJournalRun(ctx, one))
	changed(0)(q.RecordJournalRunTokens(ctx, receipt))
	finish.ResultCode = str("failed")
	changed(0)(q.FinishJournalRun(ctx, finish))
	changed(0)(q.RecordJournalQuotaSample(ctx, before))
	run, err := q.GetJournalRun(ctx, "one")
	mustNoError(t, err)
	if run.HeadSha != one.HeadSha || run.TaskID != one.TaskID || run.ConfiguredModel != one.ConfiguredModel || run.ActualModel != str("gpt-5") ||
		run.ActualEffort != str("medium") || run.ConfiguredEffort != str("high") || run.StartedMs != 11 || run.FinishedMs != num(19) ||
		run.ResultCode != str("done") || run.CheckpointID != str("checkpoint") {
		t.Fatalf("persisted run = %+v", run)
	}
	pending, err := q.GetJournalRun(ctx, "two")
	mustNoError(t, err)
	if pending.FinishedMs.Valid || pending.ResultCode.Valid || pending.ConfiguredEffort != str("low") {
		t.Fatalf("unfinished run = %+v", pending)
	}
	for runID, want := range map[string]int64{"one": 40, "two": 70} {
		rows, err := q.ListJournalRunTokens(ctx, runID)
		mustNoError(t, err)
		if len(rows) != 1 || rows[0].InputTokens != num(want) || rows[0].CachedInputTokens != num(10) || rows[0].OutputTokens != num(5) {
			t.Fatalf("%s receipts = %+v", runID, rows)
		}
	}

	// A measured zero must stay distinct from an incomparable or missing observation.
	after := before
	after.SampleID, after.ObservedMs, after.UsedBps = "after", 20, num(400)
	reset := after
	reset.SampleID, reset.ResetMs = "reset", num(200)
	switched := after
	switched.SampleID, switched.AccountID = "switch", str("other")
	missing := after
	missing.SampleID, missing.UsedBps = "missing", sql.NullInt64{}
	stale := after
	stale.SampleID, stale.Freshness = "stale", "stale"
	unchanged := after
	unchanged.SampleID, unchanged.UsedBps = "unchanged", before.UsedBps
	for _, tc := range []struct {
		sample gen.RecordJournalQuotaSampleParams
		delta  any
	}{
		{after, int64(100)}, {unchanged, int64(0)},
		{reset, nil}, {switched, nil}, {missing, nil}, {stale, nil},
	} {
		changed(1)(q.RecordJournalQuotaSample(ctx, tc.sample))
		interval, err := q.GetJournalQuotaInterval(ctx, gen.GetJournalQuotaIntervalParams{SampleID: "before", SampleID_2: tc.sample.SampleID})
		mustNoError(t, err)
		if interval.SharedDeltaBps != tc.delta || interval.Attribution != "shared" || interval.IndividualPercentage != "unknown" {
			t.Fatalf("%s interval = %+v, want shared delta %v", tc.sample.SampleID, interval, tc.delta)
		}
	}
	participants, err := q.ListJournalIntervalRuns(ctx, gen.ListJournalIntervalRunsParams{SampleID: "before", SampleID_2: "after"})
	mustNoError(t, err)
	if !slices.Equal(participants, []string{"one", "two"}) {
		t.Fatalf("participants = %v", participants)
	}
}
