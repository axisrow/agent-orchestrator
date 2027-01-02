package domain

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const reportDeliveryPrefix = `<ao-report-delivery id="`

// reportDeliveryScanHead bounds the wrapped-marker scan below: AO-authored
// markers must open the submitted prompt. Agent harnesses may wrap a multi-line
// paste in their own envelope (claude 2.1.31x submits long pastes as
// `<pasted_content id="..."> ... </pasted_content>`, fork issue #279), pushing
// the AO marker past the first byte while leaving it at the head of the text.
// A marker deeper than the head is quoted prompt content and cannot
// manufacture a delivery identity.
const reportDeliveryScanHead = 1024

// WrapReportDelivery marks an AO-authored report batch so provider prompt
// hooks can correlate semantic acceptance with its durable delivery identity.
func WrapReportDelivery(id, message string) string {
	return fmt.Sprintf("%s%s\">\n%s\n</ao-report-delivery>", reportDeliveryPrefix, id, message)
}

// ReportDeliveryID returns the durable identity from an AO report envelope.
// Delivery ids are generated internally and deliberately restricted so a
// malformed prompt cannot manufacture markup or an unbounded correlation key.
func ReportDeliveryID(message string) (string, bool) {
	return deliveryID(message, reportDeliveryPrefix)
}

// Only a harness paste header may precede the delivery marker. Other
// leading text makes the marker part of the user's prompt.
var pasteHeader = regexp.MustCompile(`^<pasted_content(?:\s+id="[^"<>]+")?\s*>`)

func deliveryID(message string, prefixes ...string) (string, bool) {
	message = strings.TrimSpace(message)
	head := message[:min(len(message), reportDeliveryScanHead)]
	if header := pasteHeader.FindString(head); header != "" {
		head = strings.TrimSpace(head[len(header):])
	}
	var rest string
	for _, prefix := range prefixes {
		if tail, ok := strings.CutPrefix(head, prefix); ok {
			rest = tail
			break
		}
	}
	end := strings.Index(rest, `">`)
	if end <= 0 || end > 128 {
		return "", false
	}
	id := rest[:end]
	for _, r := range id {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') &&
			(r < '0' || r > '9') && r != ':' && r != '-' && r != '_' {
			return "", false
		}
	}
	return id, true
}

// IsAOCoordinationPrompt reports whether a submitted prompt opens with an
// AO-authored coordination marker: a report or session delivery id, a handoff
// request, or the source-handoff continuation notice. Provider prompt hooks
// use it to classify the prompt's checkpoint origin, so a harness paste
// envelope wrapped around the marker (fork issue #279) must not hide it.
func IsAOCoordinationPrompt(message string) bool {
	if _, ok := CoordinationDeliveryID(message); ok {
		return true
	}
	head := strings.TrimSpace(message)
	if len(head) > reportDeliveryScanHead {
		head = head[:reportDeliveryScanHead]
	}
	return strings.Contains(head, "<ao-handoff-request") ||
		strings.HasPrefix(head, "AO transferred the previous agent's context in hidden system instructions.")
}

const (
	// MaxReportTextCharacters is the hard limit for free-form messages and structured notes.
	MaxReportTextCharacters = 1000
	// ReportSettlementWindow is the fixed window opened by a done report. It
	// survives only as the row's durable settlement_deadline fact; delivery
	// itself is immediate under pull semantics (fork issue #242).
	ReportSettlementWindow = 5 * time.Minute
)

// ReportState is an optional worker-originated coordination claim.
type ReportState string

// Supported report states.
const (
	ReportCheckpoint ReportState = "checkpoint"
	ReportNeedsInput ReportState = "needs_input"
	ReportStuck      ReportState = "stuck"
	ReportDone       ReportState = "done"
	ReportBlocked    ReportState = "blocked"
	ReportWaiting    ReportState = "waiting"
)

// Valid reports whether s is a supported structured state.
func (s ReportState) Valid() bool {
	switch s {
	case ReportCheckpoint, ReportNeedsInput, ReportStuck, ReportDone, ReportBlocked, ReportWaiting:
		return true
	default:
		return false
	}
}

// ReportOutputKind identifies a durable output reference attached to a report.
type ReportOutputKind string

// Supported report output kinds.
const (
	ReportOutputArtifact   ReportOutputKind = "artifact"
	ReportOutputPRCreated  ReportOutputKind = "pr_created"
	ReportOutputPRReviewed ReportOutputKind = "pr_reviewed"
)

// Valid reports whether k is a supported output kind.
func (k ReportOutputKind) Valid() bool {
	switch k {
	case ReportOutputArtifact, ReportOutputPRCreated, ReportOutputPRReviewed:
		return true
	default:
		return false
	}
}

// ReportOutput is an ordered reference to work produced by a worker.
type ReportOutput struct {
	Kind      ReportOutputKind
	Reference string
	Label     string
}

// ReportDeliveryState is the durable outbox lifecycle of a report.
type ReportDeliveryState string

// Report delivery states.
const (
	// ReportPending is the mailbox's unread state: the report sits in the
	// recipient's ledger until a safe-point drain delivers it (fork issue
	// #242). Nothing is in flight while unread — there is nothing to retry.
	ReportPending      ReportDeliveryState = "pending"
	ReportClaimed      ReportDeliveryState = "claimed"
	ReportAcknowledged ReportDeliveryState = "acknowledged"
	// ReportStale is terminal: a report that expired unread or whose delivery
	// failed for good. It stays readable in projections but the drain never
	// claims it again.
	ReportStale ReportDeliveryState = "stale"
)

// ReportSupersededReason is the durable retirement reason recorded on a
// worker's undelivered reports when a new prompt reaches the session: the
// reports describe the previous task, and delivering them after a fresh
// instruction would present stale work as current status (fork issue #240).
const ReportSupersededReason = "superseded by a newer prompt to this session"

// ReportTerminatedReason is the durable retirement reason recorded on a
// session's undelivered reports when the session terminates (fork issue
// #279): a source that will never turn again must not leave its reports
// cycling through the recipient's drain until the ledger expiry.
const ReportTerminatedReason = "source session terminated before delivery"

// ReportRecord is the durable report and outbox persistence shape. State and
// outputs are independent, and neither changes authoritative session state.
type ReportRecord struct {
	RecipientSessionID SessionID
	ID                 string
	SessionID          SessionID
	ProjectID          ProjectID
	// SessionDisplayName is resolved at delivery time for presentation. It is
	// intentionally not persisted with the durable report row.
	SessionDisplayName string
	State              ReportState
	Note               string
	Message            string
	Outputs            []ReportOutput
	CreatedAt          time.Time
	DeliveryState      ReportDeliveryState
	AvailableAt        time.Time
	SettlementDeadline time.Time
	WaitCondition      string
	WaitUntil          time.Time
	RepeatCount        int64
	ClaimToken         string
	ClaimedAt          time.Time
	DeliveryAttempts   int64
	AcknowledgedAt     time.Time
	// EmittedAt is a push-era legacy marker (the last moment the owning
	// batch's content became visible). Pull semantics deliver at safe points
	// and no longer stamp it; the column stays for schema stability.
	EmittedAt       time.Time
	LastError       string
	DeliveryBatchID string
}

// ErrInvalidReport reports an invalid report or delivery transition input.
var ErrInvalidReport = errors.New("invalid report")

// ErrReportExists signals a replay of a durable report ID.
var ErrReportExists = errors.New("report already exists")

// ValidReportRequestID permits an omitted key for legacy callers.
func ValidReportRequestID(id string) bool {
	return id == "" || (len(id) <= 128 && strings.TrimSpace(id) == id)
}

// ParseReportWait validates the HTTP and CLI duration before computing a deadline.
func ParseReportWait(state ReportState, condition, raw string) (time.Duration, error) {
	var d time.Duration
	if raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil || state != ReportWaiting {
			return 0, ErrInvalidReport
		}
		d = parsed
	}
	return d, ValidateReportWait(state, condition, d)
}

// ValidateReportWait accepts only observable predicates, never shell commands.
// The recipient checks the target. Submission does not contact the SCM.
func ValidateReportWait(state ReportState, condition string, duration time.Duration) error {
	if state != ReportWaiting {
		if condition != "" || duration != 0 {
			return ErrInvalidReport
		}
		return nil
	}
	kind, target, _ := strings.Cut(condition, "=")
	if (kind != "checks-passed" && kind != "merged") || duration < time.Minute || duration > 24*time.Hour {
		return ErrInvalidReport
	}
	if _, err := ParseChangeRequestURL(target); err != nil {
		return ErrInvalidReport
	}
	return nil
}

// Validate checks content, ownership, output, and delivery-state invariants.
func (r ReportRecord) Validate() error {
	if r.ID == "" || r.SessionID == "" || r.ProjectID == "" || r.CreatedAt.IsZero() || r.AvailableAt.IsZero() || r.RepeatCount < 1 {
		return ErrInvalidReport
	}
	if err := ValidateReportContent(r.State, r.Note, r.Message, r.Outputs); err != nil {
		return err
	}
	var wait time.Duration
	if !r.WaitUntil.IsZero() {
		wait = r.WaitUntil.Sub(r.CreatedAt)
	}
	if err := ValidateReportWait(r.State, r.WaitCondition, wait); err != nil || (r.State != ReportWaiting && !r.WaitUntil.IsZero()) {
		return ErrInvalidReport
	}
	if r.State == ReportDone {
		if r.SettlementDeadline.IsZero() {
			return ErrInvalidReport
		}
	} else if !r.SettlementDeadline.IsZero() {
		return ErrInvalidReport
	}
	switch r.DeliveryState {
	case ReportPending:
		if r.ClaimToken != "" || !r.ClaimedAt.IsZero() || !r.AcknowledgedAt.IsZero() {
			return ErrInvalidReport
		}
	case ReportClaimed:
		if r.ClaimToken == "" || r.ClaimedAt.IsZero() || !r.AcknowledgedAt.IsZero() {
			return ErrInvalidReport
		}
	case ReportAcknowledged:
		if r.ClaimToken == "" || r.ClaimedAt.IsZero() || r.AcknowledgedAt.IsZero() {
			return ErrInvalidReport
		}
	case ReportStale:
		if r.ClaimToken != "" || !r.ClaimedAt.IsZero() || !r.AcknowledgedAt.IsZero() {
			return ErrInvalidReport
		}
	default:
		return ErrInvalidReport
	}
	if r.DeliveryAttempts < 0 {
		return ErrInvalidReport
	}
	return nil
}

// ValidateReportContent checks the authoritative report payload contract.
func ValidateReportContent(state ReportState, note, message string, outputs []ReportOutput) error {
	if message != "" {
		if state != "" || note != "" || strings.TrimSpace(message) == "" || utf8.RuneCountInString(message) > MaxReportTextCharacters {
			return ErrInvalidReport
		}
		// A free-form message may carry artifact outputs only: this is the
		// CLI spill path, where the full text lives in a session artifact and
		// the report links to it. PR outputs stay state/note-only.
		for _, output := range outputs {
			if output.Kind != ReportOutputArtifact || strings.TrimSpace(output.Reference) == "" {
				return ErrInvalidReport
			}
		}
		return nil
	}
	if state == "" {
		if note != "" || len(outputs) == 0 {
			return ErrInvalidReport
		}
	} else if !state.Valid() || strings.TrimSpace(note) == "" || utf8.RuneCountInString(note) > MaxReportTextCharacters {
		return ErrInvalidReport
	}
	for _, output := range outputs {
		if !output.Kind.Valid() || strings.TrimSpace(output.Reference) == "" {
			return ErrInvalidReport
		}
		if output.Kind == ReportOutputPRCreated || output.Kind == ReportOutputPRReviewed {
			if _, err := ParseChangeRequestURL(output.Reference); err != nil {
				return ErrInvalidReport
			}
		}
	}
	return nil
}

// WrapSessionDelivery preserves AO session-origin direction as coordination in
// terminal prompt hooks, without labeling it as a human prompt or worker report.
func WrapSessionDelivery(id, message string) string {
	return fmt.Sprintf("<ao-session-delivery id=%q>\n%s\n</ao-session-delivery>", id, message)
}

// CoordinationDeliveryID recognizes both durable reports and session sends.
func CoordinationDeliveryID(message string) (string, bool) {
	return deliveryID(message, reportDeliveryPrefix, `<ao-session-delivery id="`)
}
