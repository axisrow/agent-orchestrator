package harnessendpoint

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/zalando/go-keyring"

	"github.com/aoagents/agent-orchestrator/backend/pkg/agentcreds"
)

// Storage failures never expose vault errors, identifiers or filesystem paths.
var (
	ErrUnavailable           = errors.New("the host's endpoint profile is unavailable")
	ErrCredential            = errors.New("cannot access the credential in this host's system keychain")
	ErrCredentialMissing     = errors.New("the session key is not kept across daemon restarts. Enter the API key again")
	ErrHostCredentialMissing = errors.New("the selected host-environment credential is missing")
)

type record struct {
	Profile
	HostID         string `json:"hostId"`
	AgentID        string `json:"agentId"`
	CredentialID   string `json:"credentialId,omitempty"`
	CredentialMode string `json:"credentialMode"`
}

// The vault lookup itself includes the origin. Editing or copying the
// non-secret manifest cannot redirect a saved credential.
func (r record) service() string {
	u, _ := url.Parse(r.BaseURL)
	binding := strings.Join([]string{r.HostID, r.AgentID, strings.ToLower(u.Scheme), strings.ToLower(u.Hostname()), effectivePort(u)}, "\x00")
	return fmt.Sprintf("SuperAO.endpoint.%x", sha256.Sum256([]byte(binding)))
}

// Store is shared by the daemon's settings and launch paths.
type Store struct {
	client       *http.Client
	root, hostID string
	mu           sync.Mutex
	session      map[string]string
	get          func(string, string) (string, error)
	set          func(string, string, string) error
	remove       func(string, string) error
	publish      func(string, []byte) error
}

// ForDataDir creates the host-local store. The daemon owns the data-dir lock.
func ForDataDir(dir, hostID string) *Store {
	if dir == "" || hostID == "" {
		return nil
	}
	return &Store{root: filepath.Join(dir, "harness-endpoints"), hostID: hostID, session: map[string]string{}, get: keyring.Get, set: keyring.Set, remove: keyring.Delete, publish: WriteFileAtomic}
}

func (s *Store) path(agent string) string { return filepath.Join(s.root, agent, "endpoint.json") }

func (s *Store) load(spec Spec) (record, bool, error) {
	path := s.path(spec.AgentID)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return record{}, false, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > 65536 {
		return record{}, false, ErrUnavailable
	}
	data, err := os.ReadFile(path)
	var r record
	if err != nil || json.Unmarshal(data, &r) != nil || r.HostID != s.hostID || r.AgentID != spec.AgentID {
		return record{}, false, ErrUnavailable
	}
	if r.CredentialMode == "" {
		r.CredentialMode = CredentialModeKeychain
	}
	if !storageModes[r.CredentialMode] || (r.CredentialMode != CredentialModeHostEnv && uuid.Validate(r.CredentialID) != nil) {
		return record{}, false, ErrUnavailable
	}
	r.Profile, err = normalize(spec, r.Profile)
	if err != nil {
		return record{}, false, ErrUnavailable
	}
	return r, true, nil
}

// status reports metadata only; a keychain probe never runs here, so an
// unlocked vault is assumed for keychain profiles until a launch needs the key.
func (s *Store) status(spec Spec, r record, found bool) Status {
	if !found {
		r = record{Profile: Profile{AuthStyle: spec.DefaultAuthStyle, Models: []string{}}, CredentialMode: CredentialModeKeychain}
	}
	held := false
	switch {
	case !found, r.CredentialMode == CredentialModeHostEnv:
	case r.CredentialMode == CredentialModeSession:
		_, held = s.session[bindingKey(r)]
	case r.CredentialMode == CredentialModeKeychain:
		held = true
	}
	return Status{Profile: r.Profile, Configured: found, HasAPIKey: found && r.CredentialMode != CredentialModeHostEnv, CredentialMode: r.CredentialMode, CredentialHeld: held, AuthStyles: spec.AuthStyles(), DefaultAuthStyle: spec.DefaultAuthStyle, SupportsModel: spec.ModelEnv != ""}
}

// Status reads metadata only. Opening Settings never unlocks a keychain.
func (s *Store) Status(agent string) (Status, error) {
	spec, ok := Lookup(agent)
	if !ok {
		return Status{}, ErrUnsupported
	}
	if s == nil {
		return Status{}, ErrUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, found, err := s.load(spec)
	return s.status(spec, r, found), err
}

// Save publishes one manifest. A keychain profile stages the key in the OS
// vault before pointing the manifest at it, a session profile holds it in
// memory only, and a hostEnv profile stores no key at all. Switching the
// storage mode always requires the key again, so no secret moves between
// stores. Failed writes only discard the staged key and never modify the
// live credential.
func (s *Store) Save(ctx context.Context, agent string, in Input) (Status, error) {
	spec, ok := Lookup(agent)
	if !ok {
		return Status{}, ErrUnsupported
	}
	if s == nil {
		return Status{}, ErrUnavailable
	}
	mode, err := storageMode(in.StorageMode)
	if err != nil {
		return Status{}, err
	}
	if mode == CredentialModeHostEnv && in.APIKey != "" {
		return Status{}, &ValidationError{"This mode stores no key. Clear the field or choose a storage mode."}
	}
	p, err := normalize(spec, in.Profile)
	if err != nil {
		return Status{}, err
	}
	if in.APIKey != "" && !validKey(in.APIKey) {
		return Status{}, &ValidationError{"Enter a valid single-line API key."}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Status{}, err
	}
	old, found, err := s.load(spec)
	if err != nil {
		return Status{}, err
	}
	next := record{Profile: p, HostID: s.hostID, AgentID: agent, CredentialMode: mode}
	key := in.APIKey
	switch {
	case mode == CredentialModeHostEnv:
		next.CredentialID = ""
	case key != "":
		next.CredentialID = uuid.NewString()
	default:
		if !found || old.CredentialMode != mode {
			return Status{}, &ValidationError{"Enter an API key."}
		}
		if !sameOrigin(old.BaseURL, p.BaseURL) {
			return Status{}, errKeyForNewOrigin()
		}
		next.CredentialID = old.CredentialID
		if mode == CredentialModeSession {
			key = s.session[bindingKey(old)]
			if !validKey(key) {
				return Status{}, &ValidationError{"Enter an API key."}
			}
		} else {
			key, err = s.get(old.service(), old.CredentialID)
			if err != nil || !validKey(key) {
				return Status{}, ErrCredential
			}
		}
	}
	if key != "" && (strings.Contains(p.BaseURL, key) || slices.ContainsFunc(p.Models, func(id string) bool { return strings.Contains(id, key) })) {
		return Status{}, &ValidationError{"Keep credentials out of URLs and model IDs."}
	}
	if err := ctx.Err(); err != nil {
		return Status{}, err
	}
	path := s.path(agent)
	data, err := json.Marshal(next)
	if err != nil || os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return Status{}, ErrUnavailable
	}
	staged := in.APIKey != "" && mode != CredentialModeHostEnv
	if mode == CredentialModeKeychain && staged {
		if err := s.set(next.service(), next.CredentialID, in.APIKey); err != nil {
			s.discard(next)
			return Status{}, ErrCredential
		}
		if stored, err := s.get(next.service(), next.CredentialID); err != nil || stored != in.APIKey {
			s.discard(next)
			return Status{}, ErrCredential
		}
	} else if mode == CredentialModeSession && staged {
		s.session[bindingKey(next)] = in.APIKey
	}
	if ctx.Err() != nil || s.publish(path, data) != nil {
		if staged {
			s.discard(next)
		}
		return Status{}, ErrUnavailable
	}
	if found && (next.CredentialID != old.CredentialID || mode != old.CredentialMode) {
		s.discard(old)
	}
	return s.status(spec, next, true), nil
}

// bindingKey identifies a session-held key exactly like the vault lookup
// identifies a keychain item: by the origin binding and the immutable item
// id. Editing the manifest cannot redirect the key to another origin.
func bindingKey(r record) string {
	return r.service() + "\x00" + r.CredentialID
}

func (s *Store) discard(r record) {
	switch r.CredentialMode {
	case CredentialModeHostEnv:
		return
	case CredentialModeSession:
		delete(s.session, bindingKey(r))
		return
	}
	if err := s.remove(r.service(), r.CredentialID); err != nil && !errors.Is(err, keyring.ErrNotFound) {
		slog.Warn("could not retire unreferenced endpoint credential", "agent", r.AgentID)
	}
}

// Delete returns future launches to the native configuration. No Claude
// settings, accounts, role pins or project files are rewritten.
func (s *Store) Delete(agent string) (Status, error) {
	spec, ok := Lookup(agent)
	if !ok {
		return Status{}, ErrUnsupported
	}
	if s == nil {
		return Status{}, ErrUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old, found, err := s.load(spec)
	if err != nil {
		return Status{}, err
	}
	if found {
		if err := os.Remove(s.path(agent)); err != nil {
			return Status{}, ErrUnavailable
		}
		s.discard(old)
	}
	return s.status(spec, record{}, false), nil
}

func decimal(n *int) string {
	if n == nil {
		return ""
	}
	return strconv.Itoa(*n)
}

// UsesHostDefault distinguishes a host default from a role pin, a bound
// account, a project provider or a cloud credential. Never combine providers.
func UsesHostDefault(pin, projectID string, entries []agentcreds.GatewayEntry, env map[string]string) bool {
	if pin != "" || env["CLAUDE_SECURESTORAGE_CONFIG_DIR"] != "" {
		return false
	}
	if env["CLAUDE_CONFIG_DIR"] != "" || env["HOME"] != "" || env["USERPROFILE"] != "" {
		// An explicit reference to the host's ordinary config directory is
		// equivalent to leaving it unset. An alternate directory or selected
		// account (which also sets the secure-storage directory) still wins.
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return false
		}
		if dir := env["CLAUDE_CONFIG_DIR"]; dir != "" && (!filepath.IsAbs(dir) || filepath.Clean(dir) != filepath.Join(home, ".claude")) {
			return false
		}
		for _, key := range []string{"HOME", "USERPROFILE"} {
			if override := env[key]; override != "" && filepath.Clean(override) != filepath.Clean(home) {
				return false
			}
		}
	}
	for _, k := range []string{"ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY"} {
		if env[k] != "" {
			return false
		}
	}
	for _, entry := range entries {
		if entry.Scope == agentcreds.GatewayScopeProject && entry.ProjectID == projectID && (entry.BaseURL != "" || entry.Token != "" || entry.Model != "") {
			return false
		}
	}
	return true
}

// Env resolves one coherent launch. The other authentication mechanisms are
// explicitly shadowed, including credentials inherited by a child process. A
// hostEnv profile leaves the harness's key variables untouched so the key
// comes from this host's own environment, while still blanking the switches
// and competing credentials that would route away from the endpoint.
func (s *Store) Env(ctx context.Context, agent, model, effort string) (map[string]string, error) {
	spec, ok := Lookup(agent)
	if s == nil || !ok {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, found, err := s.load(spec)
	if err != nil || !found {
		return nil, err
	}
	if model != "" {
		if !slices.Contains(r.Models, model) {
			return nil, &ValidationError{"Choose a model from the active provider profile."}
		}
		r.Model = model
	}
	if effort != "" {
		if !slices.Contains(EffortLevels, effort) {
			return nil, &ValidationError{"Unsupported effort level."}
		}
		r.Effort = effort
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	env := map[string]string{spec.BaseURLEnv: r.BaseURL, spec.ModelEnv: r.Model}
	if r.CredentialMode != CredentialModeHostEnv {
		var key string
		if r.CredentialMode == CredentialModeSession {
			key = s.session[bindingKey(r)]
			if !validKey(key) {
				return nil, ErrCredentialMissing
			}
		} else {
			key, err = s.get(r.service(), r.CredentialID)
			if err != nil || !validKey(key) {
				return nil, ErrCredential
			}
		}
		for _, name := range spec.KeyEnv {
			env[name] = ""
		}
		env[spec.KeyEnv[r.AuthStyle]] = key
	} else {
		// The key comes from this host's environment, but only through the
		// variable the chosen auth style names: the competing one is blanked,
		// so no launch has two candidate key sources or a style mismatch.
		// Verify the selected inherited source before launching; never fall
		// back to the harness's unrelated native login.
		if !validKey(os.Getenv(spec.KeyEnv[r.AuthStyle])) {
			return nil, ErrHostCredentialMissing
		}
		for style, name := range spec.KeyEnv {
			if style != r.AuthStyle {
				env[name] = ""
			}
		}
	}
	for _, name := range spec.ClearEnv {
		env[name] = ""
	}
	if agent == "claude-code" {
		env["ANTHROPIC_DEFAULT_HAIKU_MODEL"] = r.Haiku
		env["ANTHROPIC_DEFAULT_SONNET_MODEL"] = r.Sonnet
		env["ANTHROPIC_DEFAULT_OPUS_MODEL"] = r.Opus
		env["CLAUDE_CODE_SUBAGENT_MODEL"] = r.Subagent
		env["CLAUDE_CODE_MAX_CONTEXT_TOKENS"] = decimal(r.MaxContextTokens)
		env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"] = decimal(r.AutoCompactWindow)
		env["CLAUDE_CODE_EFFORT_LEVEL"] = r.Effort
	}
	return env, nil
}

// WriteFileAtomic writes data owner-only via a same-directory temp file and
// rename, so a reader sees the previous or the next complete profile.
func WriteFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".endpoint-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // no-op once renamed
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
