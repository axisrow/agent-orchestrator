// Package hostcall checks that an address answers as the user's expected
// Orchestrator machine (ADR 0003). It holds no credential and follows no
// redirect.
package hostcall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Host is a machine to call: its ID, its name and its address.
type Host struct {
	HostID string `json:"hostId"`
	Label  string `json:"label"`
	URL    string `json:"url"`
}

var (
	// ErrOtherMachine means the address answers as another machine.
	ErrOtherMachine = errors.New("the address reaches another machine")
	// ErrIncompatible means the daemon speaks another API version.
	ErrIncompatible = errors.New("incompatible Orchestrator version")
)

// UnreachableError is a daemon that did not answer.
type UnreachableError struct {
	// Offline is set when the daemon's tunnel reports it down.
	Offline bool
	Err     error
}

func (e *UnreachableError) Error() string {
	if e.Offline {
		return "offline"
	}
	return e.Err.Error()
}

func (e *UnreachableError) Unwrap() error { return e.Err }

// statusOriginDown is what a Cloudflare tunnel answers when the daemon behind it is down.
const statusOriginDown = 530

// NewClient copies base with timeout and with redirects refused.
func NewClient(base *http.Client, timeout time.Duration) *http.Client {
	client := *base
	client.Timeout = timeout
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

// CheckIdentity refuses an address that does not answer as h. Only an
// identity that names another machine means another machine; any other
// answer, a down tunnel's included, means the daemon did not answer.
func CheckIdentity(ctx context.Context, client *http.Client, h Host) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base(h)+"/api/v1/identity", http.NoBody)
	if err != nil {
		return err
	}
	resp, err := client.Do(req) // #nosec G704 -- the caller holds this address for this machine.
	if err != nil {
		return &UnreachableError{Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return &UnreachableError{Offline: resp.StatusCode == statusOriginDown, Err: fmt.Errorf("daemon answered HTTP %d", resp.StatusCode)}
	}
	var identity struct {
		HostID     string `json:"hostId"`
		APIVersion int    `json:"apiVersion"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&identity) != nil || identity.HostID != h.HostID {
		return ErrOtherMachine
	}
	if identity.APIVersion != 1 {
		return ErrIncompatible
	}
	return nil
}

func base(h Host) string { return strings.TrimRight(h.URL, "/") }
