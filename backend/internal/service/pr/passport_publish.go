package pr

import (
	"context"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// PassportPublisher addresses a single structured check per canonical PR and
// exact head. Put must be an atomic upsert for that pair, including concurrent
// retries. Lookup reads a provider receipt, never user-editable PR text.
type PassportPublisher interface {
	Lookup(ctx context.Context, url, head string) (domain.PassportSummary, bool, error)
	Put(ctx context.Context, url string, summary domain.PassportSummary) error
}

// PublishPassport prepares the same sanitized summary as the CLI. No live
// publisher, HTTP write route or credentials are installed by this feature.
func (s *ActionService) PublishPassport(ctx context.Context, id, url, expectedHead string, publisher PassportPublisher) error {
	if publisher == nil {
		return ErrUnsupported
	}
	number, err := parsePRNumber(id)
	if err != nil {
		return err
	}
	report, err := s.Passport(ctx, id, url)
	if err != nil {
		return err
	}
	if !strings.EqualFold(report.HeadSHA, expectedHead) {
		return ErrPRHeadChanged
	}
	summary, err := report.Summary(number)
	if err != nil {
		return err
	}
	// A prior request may have committed before its response was lost.
	// An unavailable receipt is not evidence of absence.
	previous, found, err := publisher.Lookup(ctx, report.URL, summary.HeadSHA)
	if err != nil {
		return err
	}
	if found && previous == summary {
		return nil
	}
	return publisher.Put(ctx, report.URL, summary)
}
