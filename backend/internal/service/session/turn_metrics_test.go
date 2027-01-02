package session

import (
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func metricsTurn(state domain.TurnState, startedAt, completedAt *time.Time, failureCode domain.ConversationFailureCode) domain.ConversationTurn {
	return domain.ConversationTurn{
		ID:          "turn-1",
		State:       state,
		FailureCode: failureCode,
		StartedAt:   startedAt,
		CompletedAt: completedAt,
	}
}

func at(base time.Time, offset time.Duration) *time.Time {
	t := base.Add(offset)
	return &t
}

// The fixture ground truth: six turns covering every counted signal — states,
// failure codes with an unclassified bucket, three timed turns, one terminal
// turn with missing timestamps, and one running turn silent past the threshold.
func TestReduceTurnMetricsCountsFixtureGroundTruth(t *testing.T) {
	base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	now := base.Add(40 * time.Minute)
	turns := []domain.ConversationTurn{
		metricsTurn(domain.TurnStateCompleted, at(base, time.Minute), at(base, 6*time.Minute), ""),
		metricsTurn(domain.TurnStateFailed, at(base, 7*time.Minute), at(base, 8*time.Minute), domain.ConversationFailureProviderKeyMissing),
		metricsTurn(domain.TurnStateFailed, at(base, 9*time.Minute), at(base, 10*time.Minute), ""),
		metricsTurn(domain.TurnStateRunning, at(base, 20*time.Minute), nil, ""),
		metricsTurn(domain.TurnStateQueued, nil, nil, ""),
		metricsTurn(domain.TurnStateRecovered, nil, at(base, 15*time.Minute), ""),
	}
	m := ReduceTurnMetrics(turns, nil, now, 10*time.Minute)
	if m.Turns != 6 || m.TurnsByState[domain.TurnStateCompleted] != 1 || m.TurnsByState[domain.TurnStateRunning] != 1 || m.TurnsByState[domain.TurnStateQueued] != 1 || m.TurnsByState[domain.TurnStateRecovered] != 1 {
		t.Fatalf("state counts wrong: turns=%d byState=%v", m.Turns, m.TurnsByState)
	}
	if m.FailuresByCode[string(domain.ConversationFailureProviderKeyMissing)] != 1 || m.FailuresByCode["unclassified"] != 1 || len(m.FailuresByCode) != 2 {
		t.Fatalf("FailuresByCode=%v, want one coded failure and one unclassified", m.FailuresByCode)
	}
	if m.TimedTurns != 3 || m.TotalWallMS != int64(7*time.Minute/time.Millisecond) {
		t.Fatalf("timed=%d wallMS=%d, want three timed turns totalling 420000ms", m.TimedTurns, m.TotalWallMS)
	}
	if m.TurnsMissingTiming != 1 {
		t.Fatalf("TurnsMissingTiming=%d, want the recovered turn's missing start to count as unknown", m.TurnsMissingTiming)
	}
	if m.StalledRunning != 1 || m.MaxRunningSilenceMS != int64(20*time.Minute/time.Millisecond) {
		t.Fatalf("stalled=%d silenceMS=%d, want one stalled running turn silent 1200000ms", m.StalledRunning, m.MaxRunningSilenceMS)
	}
	if m.UsageEvents != 0 || len(m.UsageByMeasurement) != 0 {
		t.Fatalf("usage=%d byMeasurement=%v, want no usage facts from turns alone", m.UsageEvents, m.UsageByMeasurement)
	}
}

// Usage facts dedup across transcript replay, restart and resume by their
// source event key, and a nil token counter stays an explicit missing
// measurement instead of collapsing into a zero.
func TestReduceTurnMetricsDedupsUsageAndKeepsUnknownExplicit(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	at := now.Add(-5 * time.Minute)
	input := int64(100)
	cached := int64(20)
	output := int64(30)
	events := []domain.ModelUsageEvent{
		{
			MeasurementKind: domain.UsageMeasurementNativeReported,
			Tokens:          domain.UsageTokenMetrics{InputTokens: &input, CachedInputTokens: &cached, OutputTokens: &output},
			SourceEventKey:  "evt-1",
			CreatedAt:       at,
		},
		{
			MeasurementKind: domain.UsageMeasurementNativeReported,
			Tokens:          domain.UsageTokenMetrics{InputTokens: &input, CachedInputTokens: &cached, OutputTokens: &output},
			SourceEventKey:  "evt-1",
			CreatedAt:       at,
		},
		{MeasurementKind: domain.UsageMeasurementUnknown},
	}
	m := ReduceTurnMetrics(nil, events, now, 0)
	if m.UsageEvents != 2 || m.UsageDuplicates != 1 {
		t.Fatalf("events=%d duplicates=%d, want the replayed evt-1 dropped once", m.UsageEvents, m.UsageDuplicates)
	}
	if m.UsageByMeasurement[domain.UsageMeasurementNativeReported] != 1 || m.UsageByMeasurement[domain.UsageMeasurementUnknown] != 1 {
		t.Fatalf("byMeasurement=%v, want one native and one unknown", m.UsageByMeasurement)
	}
	if m.InputTokens != 100 || m.CachedInputTokens != 20 || m.OutputTokens != 30 {
		t.Fatalf("tokens=(%d,%d,%d), want only the metered event summed", m.InputTokens, m.CachedInputTokens, m.OutputTokens)
	}
	if m.EventsMissingInputTokens != 1 || m.EventsMissingCachedTokens != 1 || m.EventsMissingOutputTokens != 1 {
		t.Fatalf("missing=(%d,%d,%d), want the unknown event's nil counters reported per metric", m.EventsMissingInputTokens, m.EventsMissingCachedTokens, m.EventsMissingOutputTokens)
	}
	if m.EventsMissingTimestamp != 1 || !m.UsageSpanStart.Equal(at) || !m.UsageSpanEnd.Equal(at) {
		t.Fatalf("missingTs=%d span=(%v,%v), want the undated event excluded and the timed one as the span", m.EventsMissingTimestamp, m.UsageSpanStart, m.UsageSpanEnd)
	}
}

func TestReduceTurnMetricsConflictingReplays(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	input, output := int64(10), int64(7)
	original := domain.ModelUsageEvent{
		SourceEventKey: "evt", CreatedAt: now, ModelID: "a", ProviderID: domain.UsageProviderOpenAI,
		MeasurementKind: domain.UsageMeasurementNativeReported,
		Tokens:          domain.UsageTokenMetrics{InputTokens: &input, OutputTokens: &output},
	}
	partial := original
	partial.Tokens.OutputTokens = nil
	keyless := domain.ModelUsageEvent{Tokens: domain.UsageTokenMetrics{OutputTokens: &output}}
	events := []domain.ModelUsageEvent{original, keyless, partial, original, keyless}
	m := ReduceTurnMetrics(nil, events, now, 0)
	if m.UsageEvents != 3 || m.UsageDuplicates != 2 || m.InputTokens != 10 ||
		m.OutputTokens != 14 || m.EventsMissingOutputTokens != 1 || events[0].Tokens.OutputTokens == nil {
		t.Fatalf("want one partial replay group and two independent keyless events, got %+v", m)
	}

	for _, field := range []string{"provider", "model", "measurement"} {
		other := original
		switch field {
		case "provider":
			other.ProviderID = domain.UsageProviderAnthropic
		case "model":
			other.ModelID = "b"
		case "measurement":
			other.MeasurementKind = domain.UsageMeasurementAOEstimated
		}
		m = ReduceTurnMetrics(nil, []domain.ModelUsageEvent{original, other, original}, now, 0)
		if m.UsageByMeasurement[domain.UsageMeasurementUnknown] != 1 ||
			m.EventsMissingInputTokens != 1 || m.EventsMissingOutputTokens != 1 || !m.UsageSpanStart.Equal(now) {
			t.Errorf("%s conflict should keep only the agreed timestamp, got %+v", field, m)
		}
	}
}

// A zero threshold falls back to the shipped default, so a caller without a
// tuned policy still gets the same stall line as the live read.
func TestReduceTurnMetricsDefaultsStallThreshold(t *testing.T) {
	started := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	turns := []domain.ConversationTurn{metricsTurn(domain.TurnStateRunning, &started, nil, "")}
	m := ReduceTurnMetrics(turns, nil, started.Add(11*time.Minute), 0)
	if m.StalledRunning != 1 {
		t.Fatalf("stalled=%d, want the default threshold to flag an 11m silent turn", m.StalledRunning)
	}
	m = ReduceTurnMetrics(turns, nil, started.Add(9*time.Minute), 0)
	if m.StalledRunning != 0 {
		t.Fatalf("stalled=%d, want a 9m silent turn inside the default threshold to stay live", m.StalledRunning)
	}
}

// Empty input reduces to a ready-to-read zero summary, not nil maps.
func TestReduceTurnMetricsEmptyInput(t *testing.T) {
	m := ReduceTurnMetrics(nil, nil, time.Now(), time.Minute)
	if m.Turns != 0 || m.UsageEvents != 0 || m.TurnsByState == nil || m.FailuresByCode == nil || m.UsageByMeasurement == nil {
		t.Fatalf("metrics=%+v, want zero counts and non-nil maps", m)
	}
}

// A metric absent from every counted event renders unknown, never a zero;
// a zero one event actually measured prints as the real zero it is.
func TestRenderTurnMetricsTokenFieldMissingEverywhere(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	measuredZero := int64(0)
	cached := int64(7)
	output := int64(9)
	allMissingInput := []domain.ModelUsageEvent{
		{MeasurementKind: domain.UsageMeasurementNativeReported, SourceEventKey: "evt-1", CreatedAt: now},
		{MeasurementKind: domain.UsageMeasurementNativeReported, SourceEventKey: "evt-2", CreatedAt: now},
		{MeasurementKind: domain.UsageMeasurementNativeReported, SourceEventKey: "evt-3", CreatedAt: now},
	}
	report := RenderTurnMetrics(ReduceTurnMetrics(nil, allMissingInput, now, 0))
	if !strings.Contains(report, "tokens: input unknown (3 missing), cached input unknown (3 missing), output unknown (3 missing)") {
		t.Fatalf("report=%q, want every never-measured metric rendered unknown", report)
	}

	oneMeasured := []domain.ModelUsageEvent{
		{
			MeasurementKind: domain.UsageMeasurementNativeReported,
			Tokens:          domain.UsageTokenMetrics{InputTokens: &measuredZero},
			SourceEventKey:  "evt-1", CreatedAt: now,
		},
		{
			MeasurementKind: domain.UsageMeasurementNativeReported,
			Tokens:          domain.UsageTokenMetrics{CachedInputTokens: &cached, OutputTokens: &output},
			SourceEventKey:  "evt-2", CreatedAt: now,
		},
	}
	report = RenderTurnMetrics(ReduceTurnMetrics(nil, oneMeasured, now, 0))
	if !strings.Contains(report, "tokens: input 0 (1 missing), cached input 7 (1 missing), output 9 (1 missing)") {
		t.Fatalf("report=%q, want a measured zero as a real zero and partial sums with missing counts", report)
	}
	if strings.Contains(report, "input unknown") {
		t.Fatalf("report=%q, want the measured zero not demoted to unknown", report)
	}
}

// A session whose turns carry no timing renders wall as unknown, not 0s.
func TestRenderTurnMetricsWallUnknownWithoutTimedTurns(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	undated := now.Add(-time.Minute)
	turns := []domain.ConversationTurn{
		{ID: "turn-1", State: domain.TurnStateCompleted, CompletedAt: &undated},
		{ID: "turn-2", State: domain.TurnStateQueued},
	}
	report := RenderTurnMetrics(ReduceTurnMetrics(turns, nil, now, 0))
	if !strings.Contains(report, "wall: unknown across 0 timed turns, 1 terminal turns missing timestamps") {
		t.Fatalf("report=%q, want wall unknown when no turn is timed", report)
	}
	if strings.Contains(report, "wall: 0s") {
		t.Fatalf("report=%q, want no fabricated 0s wall", report)
	}
}
