// Package sshcatalog owns the local daemon's secret-free verified SSH host
// directory. It does not open a transport or authorize a new SSH key.
package sshcatalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const (
	fileName = "ssh-hosts.json"
	maxHosts = 256
	maxBytes = 1 << 20
)

var (
	// ErrInvalid reports a malformed catalog request or entry.
	ErrInvalid = errors.New("invalid SSH catalog entry")
	// ErrUnverified reports missing or mismatched SSH identity evidence.
	ErrUnverified = errors.New("SSH host identity verification failed")
	// ErrConflict reports a target or host identity already registered elsewhere.
	ErrConflict = errors.New("SSH host identity or target already registered")
	// ErrUnknown reports an unknown host selector.
	ErrUnknown = errors.New("unknown SSH host")
	// ErrAmbiguous reports a label that names multiple hosts.
	ErrAmbiguous = errors.New("ambiguous SSH host label")
	// ErrStorage reports unavailable or invalid catalog storage.
	ErrStorage         = errors.New("SSH catalog storage unavailable")
	hostIDPattern      = regexp.MustCompile(`^h_[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)
	userPattern        = regexp.MustCompile(`(?i)^[a-z_][a-z0-9_-]{0,31}$`)
	dnsLabelPattern    = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	numericHostPattern = regexp.MustCompile(`^[0-9.]+$`)
)

// Target is the literal SSH destination. Only the fixed transport profile is persisted; credentials, commands and environment are never persisted.
type Target struct {
	Host    string `json:"host"`
	Port    int    `json:"port"`
	User    string `json:"user"`
	Profile string `json:"profile,omitempty"`
}

// Entry is one durably pinned, secret-free SSH host record.
type Entry struct {
	HostID string `json:"hostId"`
	Target
	Label        string `json:"label,omitempty"`
	AutoOSFamily string `json:"autoOSFamily,omitempty"` // Positive Auto-origin pin; absent for explicit legacy profiles.
}

// Identity is the minimal identity evidence from the existing snapshot.
type Identity struct {
	HostID     string
	APIVersion int
	OSFamily   string // Optional coarse CLI build family; pinned only on explicit Auto verification.
	Projection *SnapshotProjection
}

// ProjectSummary is a project identity and display name from the verified snapshot.
type ProjectSummary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// SessionSummary identifies an active session and its project in the verified snapshot.
type SessionSummary struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	SessionState
}

// SnapshotProjection contains only the existing verified SSH read-only fields.
// No endpoint, manual worker, prompt, path or secret is included.
type SnapshotProjection struct {
	Projects []ProjectSummary `json:"projects"`
	Sessions []SessionSummary `json:"sessions"`
}

// Snapshot binds the read-only projection to the verified host identity and API version.
type Snapshot struct {
	HostID     string `json:"hostId"`
	APIVersion int    `json:"apiVersion"`
	SnapshotProjection
}

// Verify must run the existing strict SSH snapshot verification for the exact
// target and expected identity (empty only on first connection). It must reject
// any unavailable/untrusted SSH key, fallback, or unsupported transport profile.
// This package never accepts an asserted host ID from the caller alone.
type Verify func(ctx context.Context, target Target, expectedHostID string) (Identity, error)

type diskCatalog struct {
	Version int     `json:"version"`
	Hosts   []Entry `json:"hosts"`
}

// Catalog has exactly one owner: the local daemon for a data directory.
// CLI/Desktop callers use that daemon, not this file directly. Its methods
// serialize mutations, and memory is updated only after an atomic save.
// Remote verification is serialized only per canonical endpoint, never under mu.
type Catalog struct {
	mu     sync.Mutex
	path   string
	verify Verify
	hosts  []Entry
	gates  map[Target]*targetGate
}

// A gate is retained while an endpoint has an active or waiting operation.
// Remove advances the endpoint epoch and records identity removal revisions
// until all existing waiters and active operations have finished.
type targetGate struct {
	done            chan struct{}
	refs            int
	epoch           uint64
	removalRevision uint64
	removed         map[string]uint64
}

type catalogOperation struct {
	key             Target
	gate            *targetGate
	epoch           uint64
	removalRevision uint64
}

func validTarget(t Target) bool {
	if (t.Host == "127.0.0.1" && t.Profile != "") || (t.Host != "127.0.0.1" && t.Profile != "pilot" && t.Profile != "windows-pilot") {
		return false
	}
	if t.Port < 1 || t.Port > 65535 || !userPattern.MatchString(t.User) || len(t.Host) > 253 {
		return false
	}
	if addr, err := netip.ParseAddr(t.Host); err == nil {
		return addr.Is4()
	}
	if numericHostPattern.MatchString(t.Host) {
		return false
	}
	for _, part := range strings.Split(t.Host, ".") {
		if !dnsLabelPattern.MatchString(part) {
			return false
		}
	}
	return true
}

// DNS names are case-insensitive; preserve the exact address supplied to SSH,
// but refuse registering the same destination under case-only aliases.
func sameTarget(a, b Target) bool {
	return strings.EqualFold(a.Host, b.Host) && a.Port == b.Port && a.User == b.User
}

// Use the same identity as sameTarget; a different profile or DNS casing
// cannot start a second verification against the same SSH endpoint.
func endpointKey(t Target) Target {
	t.Host = strings.ToLower(t.Host)
	t.Profile = ""
	return t
}

// beginLocked consumes the caller's lock, waiting for this endpoint only.
// A waiter never holds the catalog lock and cancellation never starts SSH.
func (c *Catalog) beginLocked(ctx context.Context, target Target) (catalogOperation, error) {
	if ctx.Err() != nil {
		c.mu.Unlock()
		return catalogOperation{}, ErrUnverified
	}
	key := endpointKey(target)
	if c.gates == nil {
		c.gates = make(map[Target]*targetGate)
	}
	gate := c.gates[key]
	if gate == nil {
		gate = &targetGate{}
		c.gates[key] = gate
	}
	gate.refs++
	op := catalogOperation{key: key, gate: gate, epoch: gate.epoch, removalRevision: gate.removalRevision}
	for gate.done != nil {
		done := gate.done
		c.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
		}
		c.mu.Lock()
		if !op.validLocked(ctx, "") {
			c.dropGateLocked(op)
			c.mu.Unlock()
			return catalogOperation{}, ErrUnverified
		}
	}
	gate.done = make(chan struct{})
	c.mu.Unlock()
	return op, nil
}

func (op catalogOperation) validLocked(ctx context.Context, hostID string) bool {
	return ctx.Err() == nil && op.gate.epoch == op.epoch && op.gate.removed[hostID] <= op.removalRevision
}

func (c *Catalog) dropGateLocked(op catalogOperation) {
	op.gate.refs--
	if op.gate.refs == 0 {
		delete(c.gates, op.key)
	}
}

func (c *Catalog) finish(op catalogOperation) {
	c.mu.Lock()
	defer c.mu.Unlock()
	close(op.gate.done)
	op.gate.done = nil
	c.dropGateLocked(op)
}

func (c *Catalog) targetIndex(target Target) int {
	for i, e := range c.hosts {
		if sameTarget(e.Target, target) {
			return i
		}
	}
	return -1
}

func validLabel(s string) bool {
	if len(s) > 128 || !utf8.ValidString(s) || strings.TrimSpace(s) != s {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

// ValidHostID reports whether the value is a canonical AO host identity.
func ValidHostID(id string) bool { return hostIDPattern.MatchString(id) }

func validEntry(e Entry) bool {
	return hostIDPattern.MatchString(e.HostID) && validTarget(e.Target) && validLabel(e.Label) && validExpectedOSFamily(e.Target, e.AutoOSFamily)
}

// Open validates existing owner-local state and fails closed on malformed,
// overlarge, incompatible, ambiguous, or non-regular storage. Missing file is
// the only condition treated as an empty catalog. The daemon owns DataDir.
func Open(dataDir string, verify Verify) (*Catalog, error) {
	if verify == nil || !filepath.IsAbs(dataDir) {
		return nil, ErrInvalid
	}
	c := &Catalog{path: filepath.Join(dataDir, fileName), verify: verify, hosts: []Entry{}}
	info, err := os.Lstat(c.path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes || (runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0) {
		return nil, ErrStorage
	}
	f, err := os.Open(c.path)
	if err != nil {
		return nil, ErrStorage
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || len(data) > maxBytes {
		return nil, ErrStorage
	}
	var disk diskCatalog
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&disk) != nil || dec.Decode(new(any)) != io.EOF || disk.Version != 1 || disk.Hosts == nil || len(disk.Hosts) > maxHosts {
		return nil, ErrStorage
	}
	for i, e := range disk.Hosts {
		if !validEntry(e) {
			return nil, ErrStorage
		}
		for _, other := range disk.Hosts[:i] {
			if e.HostID == other.HostID || sameTarget(e.Target, other.Target) {
				return nil, ErrStorage
			}
		}
	}
	c.hosts = disk.Hosts
	return c, nil
}

// List returns a copy of the registered hosts without contacting them.
func (c *Catalog) List() []Entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.hosts)
}

func (c *Catalog) resolve(selector string) (int, error) {
	for i, e := range c.hosts {
		if e.HostID == selector {
			return i, nil
		}
	}
	// An immutable host ID is never a label lookup. A removed host's ID
	// must not select or contact another host with a matching display label.
	if ValidHostID(selector) {
		return -1, ErrUnknown
	}
	index := -1
	for i, e := range c.hosts {
		if e.Label != "" && strings.EqualFold(e.Label, selector) {
			if index >= 0 {
				return -1, ErrAmbiguous
			}
			index = i
		}
	}
	if index < 0 {
		return -1, ErrUnknown
	}
	return index, nil
}

// Get resolves one registered host by exact identity or unambiguous label without a remote call.
func (c *Catalog) Get(selector string) (Entry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	i, err := c.resolve(selector)
	if err != nil {
		return Entry{}, err
	}
	return c.hosts[i], nil
}

func (c *Catalog) check(ctx context.Context, target Target, expected string) (Identity, error) {
	if ctx.Err() != nil {
		return Identity{}, ErrUnverified
	}
	id, err := c.verify(ctx, target, expected)
	if err != nil || ctx.Err() != nil || id.APIVersion != 1 || !hostIDPattern.MatchString(id.HostID) || (expected != "" && id.HostID != expected) {
		return Identity{}, ErrUnverified
	}
	return id, nil
}

// Register performs an explicit verification before any state is written. An
// existing target is pinned to its first proven identity; a known identity at
// a new destination is rejected until the owner explicitly removes it.
func (c *Catalog) Register(ctx context.Context, target Target, label string) (Entry, error) {
	return c.RegisterExpected(ctx, target, &label, "")
}

// RegisterExpected lets a client bind its observed identity to the daemon's
// own strict verification. A claimed ID alone is never accepted. An omitted
// label preserves the existing record rather than overwriting another client.
func (c *Catalog) RegisterExpected(ctx context.Context, target Target, label *string, expectedHostID string) (Entry, error) {
	return c.registerExpectedFamily(ctx, target, label, expectedHostID, "")
}

// Auto discovery's extra evidence is valid only on its exact resolved target.
// The existing explicit/manual callers need not supply a family.
func validExpectedOSFamily(target Target, expected string) bool {
	return expected == "" || expected == "unix" && target.Profile == "pilot" || expected == "windows" && target.Profile == "windows-pilot"
}

func (c *Catalog) registerExpectedFamily(ctx context.Context, target Target, label *string, expectedHostID, expectedFamily string) (Entry, error) {
	if !validExpectedOSFamily(target, expectedFamily) || (expectedFamily != "" && expectedHostID == "") {
		return Entry{}, ErrInvalid
	}
	if !validTarget(target) || (label != nil && !validLabel(*label)) || (expectedHostID != "" && !hostIDPattern.MatchString(expectedHostID)) {
		return Entry{}, ErrInvalid
	}
	c.mu.Lock()
	op, err := c.beginLocked(ctx, target)
	if err != nil {
		return Entry{}, err
	}
	defer c.finish(op)
	c.mu.Lock()
	if !op.validLocked(ctx, expectedHostID) {
		c.mu.Unlock()
		return Entry{}, ErrUnverified
	}
	var previous *Entry
	expected := expectedHostID
	requiredFamily := expectedFamily
	index := c.targetIndex(target)
	if index >= 0 {
		current := c.hosts[index]
		if current.Target != target || (expectedHostID != "" && current.HostID != expectedHostID) {
			c.mu.Unlock()
			return Entry{}, ErrConflict
		}
		previous = &current
		expected = current.HostID
		// An explicit/manual call cannot downgrade a stored Auto pin.
		if current.AutoOSFamily != "" {
			if expectedFamily != "" && expectedFamily != current.AutoOSFamily {
				c.mu.Unlock()
				return Entry{}, ErrConflict
			}
			requiredFamily = current.AutoOSFamily
		}
	} else if len(c.hosts) >= maxHosts {
		c.mu.Unlock()
		return Entry{}, ErrStorage
	}
	c.mu.Unlock()
	id, err := c.check(ctx, target, expected)
	if err != nil {
		return Entry{}, err
	}
	if requiredFamily != "" && id.OSFamily != requiredFamily {
		return Entry{}, ErrUnverified
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !op.validLocked(ctx, id.HostID) {
		return Entry{}, ErrUnverified
	}
	// Other endpoints may have changed the slice or registered this identity.
	// Re-resolve the exact original target before the single atomic save.
	index = c.targetIndex(target)
	if previous != nil {
		if index < 0 || c.hosts[index] != *previous {
			return Entry{}, ErrConflict
		}
	} else if index >= 0 {
		return Entry{}, ErrConflict
	} else if len(c.hosts) >= maxHosts {
		return Entry{}, ErrStorage
	}

	for i, e := range c.hosts {
		if i != index && e.HostID == id.HostID {
			return Entry{}, ErrConflict
		}
	}
	entry := Entry{HostID: id.HostID, Target: target, AutoOSFamily: requiredFamily}
	if label != nil {
		entry.Label = *label
	} else if index >= 0 {
		entry.Label = c.hosts[index].Label
	}
	next := slices.Clone(c.hosts)
	if index >= 0 {
		if next[index] == entry {
			return entry, nil
		}
		next[index] = entry
	} else {
		next = append(next, entry)
	}
	if err := c.save(next); err != nil {
		return Entry{}, err
	}
	c.hosts = next
	return entry, nil
}

// Refresh verifies the selected pinned identity with no fallback and makes no
// storage change. Offline/untrusted is an error, never a successful snapshot.
func (c *Catalog) Refresh(ctx context.Context, selector string) (Entry, error) {
	return c.refresh(ctx, selector, nil)
}

// selectedOperation captures the identity/target under the same lock as its
// gate entry. It revalidates after a same-endpoint wait, before contacting SSH.
func (c *Catalog) selectedOperation(ctx context.Context, selector string, expectedTarget *Target) (Entry, catalogOperation, error) {
	c.mu.Lock()
	i, err := c.resolve(selector)
	if err != nil {
		c.mu.Unlock()
		return Entry{}, catalogOperation{}, err
	}
	e := c.hosts[i]
	if expectedTarget != nil && e.Target != *expectedTarget {
		c.mu.Unlock()
		return Entry{}, catalogOperation{}, ErrConflict
	}
	op, err := c.beginLocked(ctx, e.Target)
	if err != nil {
		return Entry{}, catalogOperation{}, err
	}
	c.mu.Lock()
	valid := c.selectedStillLocked(ctx, op, selector, e)
	c.mu.Unlock()
	if !valid {
		c.finish(op)
		return Entry{}, catalogOperation{}, ErrUnverified
	}
	return e, op, nil
}

func (c *Catalog) selectedStillLocked(ctx context.Context, op catalogOperation, selector string, e Entry) bool {
	if !op.validLocked(ctx, e.HostID) {
		return false
	}
	i, err := c.resolve(selector)
	return err == nil && c.hosts[i] == e
}

func (c *Catalog) refresh(ctx context.Context, selector string, expectedTarget *Target) (Entry, error) {
	return c.refreshFamily(ctx, selector, expectedTarget, "")
}

func (c *Catalog) refreshFamily(ctx context.Context, selector string, expectedTarget *Target, expectedFamily string) (Entry, error) {
	if expectedFamily != "" && (expectedTarget == nil || !validExpectedOSFamily(*expectedTarget, expectedFamily) || !ValidHostID(selector)) {
		return Entry{}, ErrInvalid
	}
	e, op, err := c.selectedOperation(ctx, selector, expectedTarget)
	if err != nil {
		return Entry{}, err
	}
	defer c.finish(op)
	requiredFamily := e.AutoOSFamily
	if expectedFamily != "" {
		if requiredFamily != "" && requiredFamily != expectedFamily {
			return Entry{}, ErrConflict
		}
		requiredFamily = expectedFamily
	}
	id, err := c.check(ctx, e.Target, e.HostID)
	if err != nil {
		return Entry{}, err
	}
	if requiredFamily != "" && id.OSFamily != requiredFamily {
		return Entry{}, ErrUnverified
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.selectedStillLocked(ctx, op, selector, e) {
		return Entry{}, ErrUnverified
	}
	// An explicit Auto refresh may strengthen an existing manual entry.
	// Ordinary refreshes never infer Auto provenance from the snapshot.
	// Use the original selected operation so Forget cannot recreate a row.
	if e.AutoOSFamily == "" && expectedFamily != "" {
		i, err := c.resolve(selector)
		if err != nil {
			return Entry{}, err
		}
		e.AutoOSFamily = expectedFamily
		next := slices.Clone(c.hosts)
		next[i] = e
		if err := c.save(next); err != nil {
			return Entry{}, err
		}
		c.hosts = next
	}
	return e, nil
}

// ReadSnapshot returns only the verified project/session projection from the
// selected pinned host. It does not update the catalog or contact another host.
func (c *Catalog) ReadSnapshot(ctx context.Context, selector string) (Snapshot, error) {
	e, op, err := c.selectedOperation(ctx, selector, nil)
	if err != nil {
		return Snapshot{}, err
	}
	defer c.finish(op)
	id, err := c.check(ctx, e.Target, e.HostID)
	if err != nil || (e.AutoOSFamily != "" && id.OSFamily != e.AutoOSFamily) || id.Projection == nil || id.Projection.Projects == nil || id.Projection.Sessions == nil {
		return Snapshot{}, ErrUnverified
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.selectedStillLocked(ctx, op, selector, e) {
		return Snapshot{}, ErrUnverified
	}
	return Snapshot{HostID: id.HostID, APIVersion: id.APIVersion, SnapshotProjection: SnapshotProjection{Projects: slices.Clone(id.Projection.Projects), Sessions: slices.Clone(id.Projection.Sessions)}}, nil
}

// Remove is an explicit local unregistration by immutable host ID. It never
// contacts the remote host. Disconnect alone is not a removal.
func (c *Catalog) Remove(hostID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, e := range c.hosts {
		if e.HostID != hostID {
			continue
		}
		next := slices.Delete(slices.Clone(c.hosts), i, i+1)
		if err := c.save(next); err != nil {
			return err
		}
		c.hosts = next
		// Removal must not wait on SSH, but all older proofs of this endpoint
		// or this host identity must fail before returning or persisting.
		if gate := c.gates[endpointKey(e.Target)]; gate != nil {
			gate.epoch++
		}
		for _, gate := range c.gates {
			gate.removalRevision++
			if gate.removed == nil {
				gate.removed = make(map[string]uint64)
			}
			gate.removed[hostID] = gate.removalRevision
		}
		return nil
	}
	return ErrUnknown
}

func (c *Catalog) save(hosts []Entry) error {
	if hosts == nil {
		hosts = []Entry{}
	}
	data, err := json.Marshal(diskCatalog{Version: 1, Hosts: hosts})
	if err != nil || len(data) > maxBytes {
		return ErrStorage
	}
	// Never overwrite an unexpected file type or a broadly readable catalog.
	if info, err := os.Lstat(c.path); err == nil {
		if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0) {
			return ErrStorage
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return ErrStorage
	}
	f, err := os.CreateTemp(filepath.Dir(c.path), ".ssh-hosts-*")
	if err != nil {
		return ErrStorage
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return ErrStorage
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return ErrStorage
	}
	if err := f.Close(); err != nil {
		return ErrStorage
	}
	if err := os.Rename(f.Name(), c.path); err != nil {
		return ErrStorage
	}
	return nil
}
