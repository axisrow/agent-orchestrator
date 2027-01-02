package domain

import (
	"errors"
	"regexp"
	"strings"
	"unicode"
)

var githubSlug = regexp.MustCompile(`^[a-z0-9-]+/[a-z0-9_.-]+$`)

// ParseStandaloneReviewURL restricts checkout to canonical HTTPS github.com PR links.
func ParseStandaloneReviewURL(raw string) (ChangeRequestReference, error) {
	raw = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), "/")
	ref, err := ParseChangeRequestURL(raw)
	if err != nil || ref.Host != "github.com" || !githubSlug.MatchString(ref.Repository) || !strings.EqualFold(raw, ref.URL) {
		return ChangeRequestReference{}, errors.New("expected https://github.com/owner/repository/pull/number")
	}
	return ref, nil
}

// ValidateStandaloneReviewPreferences permits only literal native model/effort
// preferences, never launch flags or provider settings.
func ValidateStandaloneReviewPreferences(model, effort string) error {
	if strings.HasPrefix(model, "-") || len(model) > 256 || strings.IndexFunc(model, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return errors.New("invalid standalone reviewer model")
	}
	switch effort {
	case "", "low", "medium", "high", "xhigh", "max":
		return nil
	default:
		return errors.New("invalid standalone reviewer effort")
	}
}
