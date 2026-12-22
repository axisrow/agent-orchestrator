package cli

import (
	"errors"
	"fmt"
	"io"
)

// These are daemon error codes, not text matches. Offer only commands shipped
// by this CLI; upstream's account and remote-host hints do not apply here.
var apiErrorHints = map[string]string{
	"SESSION_NOT_FOUND":    "list session ids with `ao session ls`",
	"PROJECT_NOT_FOUND":    "list project ids with `ao project ls`",
	"AUTOMATION_NOT_FOUND": "list automation ids with `ao automation list`",
}

func (e apiResponseError) errorHint() string { return apiErrorHints[e.ErrorBody.Code] }

func hintFor(err error) string {
	for ; err != nil; err = errors.Unwrap(err) {
		if h, ok := err.(interface{ errorHint() string }); ok {
			if hint := h.errorHint(); hint != "" {
				return hint
			}
		}
	}
	return ""
}

// WriteError renders the existing message, followed by a hint when available.
func WriteError(w io.Writer, err error) {
	if h := hintFor(err); h != "" {
		_, _ = fmt.Fprintf(w, "%s\nhint: %s\n", err, h)
		return
	}
	_, _ = fmt.Fprintln(w, err)
}
