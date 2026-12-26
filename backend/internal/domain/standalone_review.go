package domain

import (
	"errors"
	"regexp"
	"strings"
)

var githubSlug = regexp.MustCompile(`^[a-z0-9-]+/[a-z0-9_.-]+$`)

// ParseStandaloneReviewURL restricts checkout to canonical HTTPS github.com PR links.
func ParseStandaloneReviewURL(raw string) (ChangeRequestReference, error) {
	raw = strings.TrimSuffix(raw, "/")
	ref, err := ParseChangeRequestURL(raw)
	if err != nil || ref.Host != "github.com" || !githubSlug.MatchString(ref.Repository) || !strings.EqualFold(raw, ref.URL) {
		return ChangeRequestReference{}, errors.New("expected https://github.com/owner/repository/pull/number")
	}
	return ref, nil
}
