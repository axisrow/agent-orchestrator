package sshcatalog

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
)

// RoutePrefix is the daemon-only catalog API path, blocked on LAN/tunnel transport.
const RoutePrefix = "/internal/ssh-catalog"

// Handler is an internal local-daemon API, never a remote daemon route. AO's
// existing LAN/tunnel transport blocks /internal/ before reaching the router.
// This additional peer/Host/Origin check is defense in depth, not a new account
// authentication mechanism. Native clients have existing local daemon authority.
func Handler(c *Catalog) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		if !localRequest(r) {
			replyError(w, http.StatusNotFound, "NOT_FOUND")
			return
		}
		if c == nil {
			replyError(w, http.StatusServiceUnavailable, "SSH_CATALOG_UNAVAILABLE")
			return
		}
		if r.URL.RawQuery != "" {
			replyError(w, http.StatusBadRequest, "INVALID_REQUEST")
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET " + RoutePrefix + "/hosts":
			hosts := c.List()
			if hosts == nil {
				hosts = []Entry{}
			}
			reply(w, http.StatusOK, map[string]any{"hosts": hosts})
		case "POST " + RoutePrefix + "/register":
			var input struct {
				Target
				Label            *string `json:"label"`
				ExpectedHostID   string  `json:"expectedHostId"`
				ExpectedOSFamily string  `json:"expectedOSFamily"`
			}
			if !decodeRequest(w, r, &input) {
				return
			}
			entry, err := c.registerExpectedFamily(r.Context(), input.Target, input.Label, input.ExpectedHostID, input.ExpectedOSFamily)
			if err != nil {
				catalogError(w, err)
				return
			}
			reply(w, http.StatusOK, map[string]Entry{"host": entry})
		case "POST " + RoutePrefix + "/refresh":
			var input struct {
				Selector         string  `json:"selector"`
				ExpectedTarget   *Target `json:"expectedTarget"`
				ExpectedOSFamily string  `json:"expectedOSFamily"`
			}
			if !decodeRequest(w, r, &input) {
				return
			}
			entry, err := c.refreshFamily(r.Context(), input.Selector, input.ExpectedTarget, input.ExpectedOSFamily)
			if err != nil {
				catalogError(w, err)
				return
			}
			reply(w, http.StatusOK, map[string]Entry{"host": entry})
		case "POST " + RoutePrefix + "/snapshot":
			var input struct {
				Selector string `json:"selector"`
			}
			if !decodeRequest(w, r, &input) {
				return
			}
			snapshot, err := c.ReadSnapshot(r.Context(), input.Selector)
			if err != nil {
				catalogError(w, err)
				return
			}
			reply(w, http.StatusOK, snapshot)
		case "POST " + RoutePrefix + "/remove":
			var input struct {
				HostID string `json:"hostId"`
			}
			if !decodeRequest(w, r, &input) {
				return
			}
			if err := c.Remove(input.HostID); err != nil {
				catalogError(w, err)
				return
			}
			reply(w, http.StatusOK, map[string]bool{"removed": true})
		default:
			replyError(w, http.StatusNotFound, "NOT_FOUND")
		}
	})
}

func localRequest(r *http.Request) bool {
	for _, h := range []string{"Origin", "Authorization", "Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "Via"} {
		if len(r.Header.Values(h)) != 0 {
			return false
		}
	}
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	if ip := net.ParseIP(peer); ip == nil || !ip.IsLoopback() {
		return false
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
func decodeRequest(w http.ResponseWriter, r *http.Request, out any) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		replyError(w, http.StatusBadRequest, "INVALID_REQUEST")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	defer func() { _ = r.Body.Close() }()
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if dec.Decode(out) != nil || dec.Decode(new(any)) != io.EOF {
		replyError(w, http.StatusBadRequest, "INVALID_REQUEST")
		return false
	}
	return true
}
func catalogError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrInvalid):
		replyError(w, http.StatusBadRequest, "INVALID_REQUEST")
	case errors.Is(err, ErrConflict):
		replyError(w, http.StatusConflict, "HOST_CONFLICT")
	case errors.Is(err, ErrAmbiguous):
		replyError(w, http.StatusConflict, "AMBIGUOUS_HOST")
	case errors.Is(err, ErrUnknown):
		replyError(w, http.StatusNotFound, "UNKNOWN_HOST")
	case errors.Is(err, ErrUnverified):
		replyError(w, http.StatusServiceUnavailable, "SSH_HOST_UNVERIFIED")
	default:
		replyError(w, http.StatusServiceUnavailable, "SSH_CATALOG_UNAVAILABLE")
	}
}
func replyError(w http.ResponseWriter, status int, code string) {
	reply(w, status, map[string]string{"code": code})
}
func reply(w http.ResponseWriter, status int, body any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
