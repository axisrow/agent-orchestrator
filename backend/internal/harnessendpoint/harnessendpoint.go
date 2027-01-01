// Package harnessendpoint adapts AO's per-harness endpoint registry (#8826)
// and manual model catalog (#10200) to host-local credentials.
package harnessendpoint

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// AuthStyle selects which of a harness's credential variables carries the key.
type AuthStyle string

const (
	// AuthBearer sends the key as an Authorization bearer token. Most
	// third-party gateways expect this form.
	AuthBearer AuthStyle = "bearer"
	// AuthAPIKey sends the key in the provider's API-key header.
	AuthAPIKey AuthStyle = "api-key"
)

// Spec names the environment variables one harness reads for a custom endpoint.
type Spec struct {
	AgentID string
	// BaseURLEnv receives the endpoint URL.
	BaseURLEnv string
	// KeyEnv maps each supported auth style to the variable carrying the key.
	KeyEnv map[AuthStyle]string
	// DefaultAuthStyle is used when a request leaves the style empty.
	DefaultAuthStyle AuthStyle
	// ModelEnv optionally receives a model override; empty means unsupported.
	ModelEnv string
	// ClearEnv are variables blanked while the endpoint is in use: competing
	// credentials the harness would prefer over KeyEnv, and switches that route
	// it away from BaseURLEnv. Without this a subscription token from a bound
	// account or the daemon's environment could reach the custom endpoint.
	ClearEnv []string
	// ModelsPath is the harness-specific catalog path below the user's base
	// URL. Listing is explicit and read-only; empty means no catalog.
	ModelsPath string
	// ModelsHeaders are fixed registry headers for the listing beside the key.
	// They never come from the user's endpoint profile.
	ModelsHeaders map[string]string
	// ReservedModelIDs are names the harness resolves as its own model
	// aliases, compared without case. One can never name an endpoint model:
	// the harness would pick its own model for it, so a save refuses it and
	// ModelList leaves it out, as the harness's launch does.
	ReservedModelIDs []string
}

// apiVersionSegment is the leading path segment the harness puts before every
// request path, such as "/v1" for ModelsPath "/v1/models", or "" when its
// requests start right under the base URL.
func (s Spec) apiVersionSegment() string {
	segment, rest, ok := strings.Cut(strings.TrimPrefix(s.ModelsPath, "/"), "/")
	if !ok || segment == "" || rest == "" {
		return ""
	}
	return "/" + segment
}

// reservedModel reports whether id is one of the harness's own model aliases.
func (s Spec) reservedModel(id string) bool {
	for _, reserved := range s.ReservedModelIDs {
		if strings.EqualFold(id, reserved) {
			return true
		}
	}
	return false
}

// AuthStyles returns the spec's supported auth styles in stable order.
func (s Spec) AuthStyles() []AuthStyle {
	out := make([]AuthStyle, 0, len(s.KeyEnv))
	for style := range s.KeyEnv {
		out = append(out, style)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// MaxModels caps the model IDs one endpoint keeps.
const MaxModels = 50

// EffortLevels is the Claude Code effort vocabulary, not a capability probe.
var EffortLevels = []string{"low", "medium", "high", "xhigh", "max"}

// specs is the reviewed registry. Variable names come from each harness's own
// documentation; clients can never supply variable names.
var specs = map[string]Spec{
	"claude-code": {
		AgentID:    "claude-code",
		BaseURLEnv: "ANTHROPIC_BASE_URL",
		KeyEnv: map[AuthStyle]string{ //nolint:gosec // G101: environment variable names, not credentials.
			AuthBearer: "ANTHROPIC_AUTH_TOKEN",
			AuthAPIKey: "ANTHROPIC_API_KEY",
		},
		ClearEnv: []string{ //nolint:gosec // G101: environment variable names, not credentials.
			"CLAUDE_CODE_OAUTH_TOKEN",
			"CLAUDE_CODE_USE_BEDROCK",
			"CLAUDE_CODE_USE_VERTEX",
			"CLAUDE_CODE_USE_FOUNDRY", "ANTHROPIC_CUSTOM_HEADERS", "CLAUDE_CODE_API_KEY_HELPER_TTL_MS",
		},
		DefaultAuthStyle: AuthBearer,
		ModelEnv:         "ANTHROPIC_MODEL",
		ModelsPath:       "/v1/models",
		ModelsHeaders:    map[string]string{"anthropic-version": "2023-06-01"},
		// Claude Code's model aliases, as its chat driver lists them.
		ReservedModelIDs: []string{"default", "sonnet", "opus", "haiku", "fable", "opus[1m]"},
	},
}

// Lookup returns the spec for agentID.
func Lookup(agentID string) (Spec, bool) {
	spec, ok := specs[agentID]
	return spec, ok
}

// ErrUnsupported reports a harness without a custom-endpoint spec.
var ErrUnsupported = errors.New("custom endpoint is not supported for this harness")

// ValidationError reports user-correctable input problems.
type ValidationError struct{ Message string }

func (e *ValidationError) Error() string { return e.Message }

// Profile is the complete, non-secret portion of a custom endpoint.
type Profile struct {
	BaseURL           string    `json:"baseUrl"`
	AuthStyle         AuthStyle `json:"authStyle" enum:"bearer,api-key"`
	Model             string    `json:"model"`
	Models            []string  `json:"models"`
	Haiku             string    `json:"haiku,omitempty"`
	Sonnet            string    `json:"sonnet,omitempty"`
	Opus              string    `json:"opus,omitempty"`
	Subagent          string    `json:"subagent,omitempty"`
	MaxContextTokens  *int      `json:"maxContextTokens,omitempty"`
	AutoCompactWindow *int      `json:"autoCompactWindow,omitempty"`
	Effort            string    `json:"effort,omitempty" enum:"low,medium,high,xhigh,max"`
}

// Credential storage modes. Keychain keeps the key in the host's OS vault,
// session keeps it only in this daemon's memory until the daemon restarts,
// and hostEnv stores nothing: the harness reads the key from the host's own
// environment at launch.
const (
	CredentialModeKeychain = "keychain"
	CredentialModeSession  = "session"
	CredentialModeHostEnv  = "hostEnv"
)

var storageModes = map[string]bool{CredentialModeKeychain: true, CredentialModeSession: true, CredentialModeHostEnv: true}

// storageMode validates the requested mode; empty requests the keychain.
func storageMode(mode string) (string, error) {
	if mode == "" {
		return CredentialModeKeychain, nil
	}
	if !storageModes[mode] {
		return "", &ValidationError{"Choose a supported credential storage mode."}
	}
	return mode, nil
}

// Input is used only for a write. Omission preserves a key at the same origin.
type Input struct {
	Profile
	StorageMode string `json:"storageMode,omitempty" enum:"keychain,session,hostEnv"`
	APIKey      string `json:"apiKey,omitempty" writeOnly:"true"`
}

// Status never includes credentials or vault identifiers. CredentialHeld says
// whether this daemon can currently supply the key: true for a keychain
// profile without probing the vault, live memory for a session profile, and
// always false for hostEnv.
type Status struct {
	Profile
	Configured       bool        `json:"configured"`
	HasAPIKey        bool        `json:"hasApiKey"`
	CredentialMode   string      `json:"credentialMode" enum:"keychain,session,hostEnv"`
	CredentialHeld   bool        `json:"credentialHeld"`
	AuthStyles       []AuthStyle `json:"authStyles"`
	DefaultAuthStyle AuthStyle   `json:"defaultAuthStyle"`
	SupportsModel    bool        `json:"supportsModel"`
}

var modelID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/@+-]*(?:\[1m\])?$`)

func normalizeTarget(spec Spec, in Profile) (Profile, error) {
	p := in
	p.BaseURL = strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
	u, err := url.Parse(p.BaseURL)
	if err != nil || len(p.BaseURL) > 2048 || u.Hostname() == "" || u.User != nil || u.Opaque != "" || strings.ContainsAny(p.BaseURL, "?#\\") ||
		u.RawPath != "" || strings.ContainsAny(u.Path, "\r\n\t") || !secureEndpoint(p.BaseURL) {
		return Profile{}, &ValidationError{"Use a valid HTTPS URL without credentials, query or fragment. HTTP is allowed only on loopback."}
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return Profile{}, &ValidationError{"Invalid endpoint port."}
		}
	}
	if version := spec.apiVersionSegment(); version != "" && strings.HasSuffix(u.Path, version) {
		// Preserve the fork's existing Claude error text and behavior.
		if spec.AgentID == "claude-code" && version == "/v1" {
			return Profile{}, &ValidationError{"Remove the trailing /v1. Claude Code adds it automatically."}
		}
		return Profile{}, &ValidationError{fmt.Sprintf("Remove %s from the end of the base URL. This harness adds it automatically.", version)}
	}
	if p.AuthStyle == "" {
		p.AuthStyle = spec.DefaultAuthStyle
	}
	if _, ok := spec.KeyEnv[p.AuthStyle]; !ok {
		return Profile{}, &ValidationError{"Unsupported authentication style."}
	}
	return p, nil
}

func normalize(spec Spec, in Profile) (Profile, error) {
	p, err := normalizeTarget(spec, in)
	if err != nil {
		return Profile{}, err
	}
	p.Model = strings.TrimSpace(p.Model)
	if len(p.Models) == 0 && p.Model != "" {
		p.Models = []string{p.Model}
	}
	p.Models, err = normalizeModels(spec, p.Models)
	if err != nil {
		return Profile{}, err
	}
	if len(p.Models) == 0 {
		return Profile{}, &ValidationError{"Enter at least one model ID."}
	}
	if p.Model == "" {
		p.Model = p.Models[0]
	}
	for _, id := range []string{p.Model, p.Haiku, p.Sonnet, p.Opus, p.Subagent} {
		if id != "" && !slices.Contains(p.Models, id) {
			return Profile{}, &ValidationError{"Default, tier and subagent models must be in the model list."}
		}
	}
	if p.Effort != "" && !slices.Contains(EffortLevels, p.Effort) {
		return Profile{}, &ValidationError{"Unsupported effort level."}
	}
	if n := p.MaxContextTokens; n != nil && (*n < 1 || *n > 10_000_000) {
		return Profile{}, &ValidationError{"Context must be between 1 and 10000000 tokens."}
	}
	if n := p.AutoCompactWindow; n != nil && (*n < 100000 || *n > 10_000_000 || p.MaxContextTokens != nil && *n > *p.MaxContextTokens) {
		return Profile{}, &ValidationError{"Compaction must be at least 100000 tokens and within the declared context."}
	}
	for _, id := range p.Models {
		if strings.HasSuffix(id, "[1m]") && ((p.MaxContextTokens != nil && *p.MaxContextTokens != 1000000) || (p.AutoCompactWindow != nil && *p.AutoCompactWindow > 1000000)) {
			return Profile{}, &ValidationError{"A [1m] model requires a compatible context and compaction limit."}
		}
	}
	return p, nil
}

func validKey(key string) bool {
	return key != "" && len(key) <= 2048 && strings.IndexFunc(key, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) < 0
}

// normalizeModels trims and de-duplicates IDs in the user's order.
func normalizeModels(spec Spec, in []string) ([]string, error) {
	if in == nil {
		return nil, nil
	}
	out := make([]string, 0, len(in))

	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		if !modelID.MatchString(id) {
			return nil, &ValidationError{Message: "A model ID must be one word, without spaces or commas."}
		}
		if len(id) > 256 {
			return nil, &ValidationError{Message: "A model ID must be at most 256 characters."}
		}
		if spec.reservedModel(id) {
			return nil, &ValidationError{Message: "Use concrete model IDs rather than Claude aliases."}
		}
		seen[id] = true
		out = append(out, id)
	}
	if len(out) > MaxModels {
		return nil, &ValidationError{Message: fmt.Sprintf("Add at most %d model IDs.", MaxModels)}
	}
	return out, nil
}

// errKeyForNewOrigin refuses to move a saved key to another scheme, host or
// port without the user entering it again.
func errKeyForNewOrigin() error {
	return &ValidationError{Message: "Enter the API key again to use it with a different host."}
}

// sameOrigin reports whether two base URLs reach the same scheme, host and
// port, where a key saved for one is safe to send to the other.
func sameOrigin(a, b string) bool {
	left, errA := url.Parse(strings.TrimSpace(a))
	right, errB := url.Parse(strings.TrimSpace(b))
	if errA != nil || errB != nil || left.Host == "" || right.Host == "" {
		return false
	}
	return strings.EqualFold(left.Scheme, right.Scheme) &&
		strings.EqualFold(left.Hostname(), right.Hostname()) &&
		effectivePort(left) == effectivePort(right)
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}

// secureEndpoint reports whether baseURL keeps a key off the network in
// cleartext: https anywhere, or http to a loopback host.
func secureEndpoint(baseURL string) bool {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	switch parsed.Scheme {
	case "https":
		return parsed.Host != ""
	case "http":
		return isLoopbackHost(parsed.Hostname())
	}
	return false
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
