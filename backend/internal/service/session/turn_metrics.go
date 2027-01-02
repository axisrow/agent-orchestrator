package session

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// TurnMetrics is a read-time operational summary of one session's durable
// turn signals and usage measurements (issue #676). It reduces facts that
// already exist — conversation turns from the durable timeline and normalized
// ModelUsageEvents from the usage collector — into counts a reader can trust
// without opening the transcript. Nothing here is stored: the summary is
// derived on every read, and unknown stays explicit rather than becoming a
// guessed zero.
type TurnMetrics struct {
	Turns        int
	TurnsByState map[domain.TurnState]int
	// FailuresByCode groups failed turns by their durable failure code.
	// A failure without a code lands under "unclassified" instead of being
	// dropped; error message text is never kept here.
	FailuresByCode map[string]int
	// TimedTurns is how many turns carry both a start and a completion
	// timestamp; TotalWallMS sums their durations. Terminal turns missing
	// either timestamp count in TurnsMissingTiming — a measurement the record
	// does not have, reported as unknown rather than inferred.
	TimedTurns         int
	TotalWallMS        int64
	TurnsMissingTiming int
	// StalledRunning counts turns still running whose durable start is at
	// least stallAfter old, and MaxRunningSilenceMS reports the oldest
	// running turn's silence. This is the durable-row lower bound only: it
	// sees neither conversation writes nor native hook facts, so
	// deriveTurnStall stays the live authority for the current turn, and a
	// count here is a hint to look, never proof on its own.
	StalledRunning      int
	MaxRunningSilenceMS int64
	// Usage accounting over ModelUsageEvents, deduplicated by SourceEventKey
	// so transcript replay, daemon restart and resume do not double-count.
	// Token sums include only metered metrics; a nil counter is a missing
	// measurement and lands in the matching EventsMissing* count. An event
	// with no stored timestamp lands in EventsMissingTimestamp and stays out
	// of the span, because placing it would fabricate a time; both span
	// bounds stay zero while no timed event exists.
	UsageEvents               int
	UsageDuplicates           int
	UsageByMeasurement        map[domain.UsageMeasurementKind]int
	InputTokens               int64
	CachedInputTokens         int64
	OutputTokens              int64
	EventsMissingInputTokens  int
	EventsMissingCachedTokens int
	EventsMissingOutputTokens int
	EventsMissingTimestamp    int
	UsageSpanStart            time.Time
	UsageSpanEnd              time.Time
}

// ReduceTurnMetrics turns the durable turn rows and usage events of one
// session into its operational summary. Turns arrive in timeline order from
// the existing conversation read; events in any order, deduplicated here.
// A zero or negative stallAfter falls back to DefaultTurnStallAfter.
func ReduceTurnMetrics(turns []domain.ConversationTurn, events []domain.ModelUsageEvent, now time.Time, stallAfter time.Duration) TurnMetrics {
	if stallAfter <= 0 {
		stallAfter = DefaultTurnStallAfter
	}
	m := TurnMetrics{
		TurnsByState:       map[domain.TurnState]int{},
		FailuresByCode:     map[string]int{},
		UsageByMeasurement: map[domain.UsageMeasurementKind]int{},
	}
	for _, turn := range turns {
		m.Turns++
		m.TurnsByState[turn.State]++
		if turn.State == domain.TurnStateFailed {
			code := string(turn.FailureCode)
			if code == "" {
				code = "unclassified"
			}
			m.FailuresByCode[code]++
		}
		if turn.StartedAt != nil && turn.CompletedAt != nil {
			m.TimedTurns++
			m.TotalWallMS += turn.CompletedAt.Sub(*turn.StartedAt).Milliseconds()
		} else if turn.State.Terminal() {
			m.TurnsMissingTiming++
		}
		if turn.State == domain.TurnStateRunning && turn.StartedAt != nil {
			silence := now.Sub(*turn.StartedAt)
			if silence < 0 {
				silence = 0
			}
			if silence >= stallAfter {
				m.StalledRunning++
			}
			if ms := silence.Milliseconds(); ms > m.MaxRunningSilenceMS {
				m.MaxRunningSilenceMS = ms
			}
		}
	}
	// Replay checks in storage are scoped to a single binding. Group indexes
	// across bindings before summing so insertion order cannot pick a winner.
	first := make(map[string]int)
	replays := make(map[int][]int)
	for i := range events {
		key := events[i].SourceEventKey
		if key == "" {
			continue
		}
		if j, ok := first[key]; ok {
			replays[j] = append(replays[j], i)
			m.UsageDuplicates++
		} else {
			first[key] = i
		}
	}
	for i, event := range events {
		if j, ok := first[event.SourceEventKey]; ok && j != i {
			continue
		}
		for _, j := range replays[i] {
			mergeUsageReplay(&event, events[j])
		}
		m.UsageEvents++
		kind := event.MeasurementKind
		if kind == "" {
			kind = domain.UsageMeasurementUnknown
		}
		m.UsageByMeasurement[kind]++
		if event.Tokens.InputTokens != nil {
			m.InputTokens += *event.Tokens.InputTokens
		} else {
			m.EventsMissingInputTokens++
		}
		if event.Tokens.CachedInputTokens != nil {
			m.CachedInputTokens += *event.Tokens.CachedInputTokens
		} else {
			m.EventsMissingCachedTokens++
		}
		if event.Tokens.OutputTokens != nil {
			m.OutputTokens += *event.Tokens.OutputTokens
		} else {
			m.EventsMissingOutputTokens++
		}
		if event.CreatedAt.IsZero() {
			m.EventsMissingTimestamp++
			continue
		}
		if m.UsageSpanStart.IsZero() || event.CreatedAt.Before(m.UsageSpanStart) {
			m.UsageSpanStart = event.CreatedAt
		}
		if event.CreatedAt.After(m.UsageSpanEnd) {
			m.UsageSpanEnd = event.CreatedAt
		}
	}
	return m
}

// mergeUsageReplay keeps only facts shared by every copy of a keyed event.
// A different provider, model or measurement kind makes even numerically
// equal counters ambiguous. The timestamp can be verified independently.
func mergeUsageReplay(event *domain.ModelUsageEvent, replay domain.ModelUsageEvent) {
	if !event.CreatedAt.Equal(replay.CreatedAt) {
		event.CreatedAt = time.Time{}
	}
	if event.ProviderID != replay.ProviderID || event.ModelID != replay.ModelID || event.MeasurementKind != replay.MeasurementKind {
		event.MeasurementKind = domain.UsageMeasurementUnknown
		event.Tokens = domain.UsageTokenMetrics{}
		return
	}
	event.Tokens.InputTokens = agreedTokens(event.Tokens.InputTokens, replay.Tokens.InputTokens)
	event.Tokens.CachedInputTokens = agreedTokens(event.Tokens.CachedInputTokens, replay.Tokens.CachedInputTokens)
	event.Tokens.OutputTokens = agreedTokens(event.Tokens.OutputTokens, replay.Tokens.OutputTokens)
}

func agreedTokens(a, b *int64) *int64 {
	if a == nil || b == nil || *a != *b {
		return nil
	}
	return a
}

// RenderTurnMetrics formats the summary as a local report consumer prints it.
// The contract a reader depends on: unknown stays unknown and never renders as
// a zero — a session with no observed usage events reports unknown tokens, and
// every missing measurement keeps its own count beside any partial sum. The
// output is deterministic: counts print in sorted key order.
func RenderTurnMetrics(m TurnMetrics) string {
	lines := make([]string, 0, 8)
	states := make([]string, 0, len(m.TurnsByState))
	for state, count := range m.TurnsByState {
		if count > 0 {
			states = append(states, fmt.Sprintf("%s=%d", state, count))
		}
	}
	sort.Strings(states)
	lines = append(lines, fmt.Sprintf("turns: %d", m.Turns))
	if len(states) > 0 {
		lines = append(lines, "states: "+strings.Join(states, ", "))
	}
	wall := fmt.Sprintf("wall: %s across %d timed turns",
		time.Duration(m.TotalWallMS)*time.Millisecond, m.TimedTurns)
	if m.TimedTurns == 0 {
		wall = "wall: unknown across 0 timed turns"
	}
	lines = append(lines,
		fmt.Sprintf("%s, %d terminal turns missing timestamps", wall, m.TurnsMissingTiming),
		fmt.Sprintf(
			"stalled running: %d, oldest silence %s",
			m.StalledRunning, time.Duration(m.MaxRunningSilenceMS)*time.Millisecond,
		),
	)
	codes := make([]string, 0, len(m.FailuresByCode))
	for code, count := range m.FailuresByCode {
		codes = append(codes, fmt.Sprintf("%s=%d", code, count))
	}
	sort.Strings(codes)
	if len(codes) == 0 {
		lines = append(lines, "failures: none")
	} else {
		lines = append(lines, "failures: "+strings.Join(codes, ", "))
	}
	if m.UsageEvents == 0 {
		lines = append(lines,
			"usage events: none observed",
			"tokens: unknown",
			"usage span: unknown",
		)
		return strings.Join(lines, "\n")
	}
	lines = append(lines, fmt.Sprintf(
		"usage events: %d counted, %d duplicates removed",
		m.UsageEvents, m.UsageDuplicates,
	))
	kinds := make([]string, 0, len(m.UsageByMeasurement))
	for kind, count := range m.UsageByMeasurement {
		if count > 0 {
			kinds = append(kinds, fmt.Sprintf("%s=%d", kind, count))
		}
	}
	sort.Strings(kinds)
	lines = append(lines,
		"measurement kinds: "+strings.Join(kinds, ", "),
		"tokens: "+strings.Join([]string{
			tokenSegment("input", m.InputTokens, m.EventsMissingInputTokens, m.UsageEvents),
			tokenSegment("cached input", m.CachedInputTokens, m.EventsMissingCachedTokens, m.UsageEvents),
			tokenSegment("output", m.OutputTokens, m.EventsMissingOutputTokens, m.UsageEvents),
		}, ", "),
	)
	if m.UsageSpanStart.IsZero() {
		lines = append(lines, fmt.Sprintf(
			"usage span: unknown (%d events missing timestamp)", m.EventsMissingTimestamp,
		))
	} else {
		lines = append(lines, fmt.Sprintf(
			"usage span: %s..%s (%d events missing timestamp)",
			m.UsageSpanStart.UTC().Format(time.RFC3339), m.UsageSpanEnd.UTC().Format(time.RFC3339),
			m.EventsMissingTimestamp,
		))
	}
	return strings.Join(lines, "\n")
}

// tokenSegment renders one token metric. A metric absent from every counted
// event is unknown, never a zero; a zero some event actually measured prints
// as the real zero it is, and a partial sum keeps its missing count beside it.
func tokenSegment(name string, sum int64, missing, counted int) string {
	if missing >= counted {
		return fmt.Sprintf("%s unknown (%d missing)", name, missing)
	}
	return fmt.Sprintf("%s %d (%d missing)", name, sum, missing)
}
