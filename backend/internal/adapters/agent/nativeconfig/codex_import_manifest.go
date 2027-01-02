package nativeconfig

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Codex import manifests are deliberately offline. The descriptors below are
// projections from a future trusted, rooted reader, not user request fields.
// This package does not scan files, read transcripts, register a session, or
// start a provider. Lexical path checks cannot prove filesystem ownership.
const (
	maxCodexManifestInputs = 128
	maxCodexManifestBytes  = 32 * 1024 * 1024
	maxCodexManagedIDs     = 10000
)

var (
	errCodexImportScope     = errors.New("codex import scope unverified")
	errCodexImportInput     = errors.New("codex import input unverified")
	errCodexImportOwned     = errors.New("codex import thread already managed")
	errCodexImportAmbiguous = errors.New("codex import segments ambiguous")
)

const codexManifestUUID = `[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`

var codexManifestID = regexp.MustCompile("^" + codexManifestUUID + "$")
var codexManifestFile = regexp.MustCompile(`^rollout-(\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2})-(` + codexManifestUUID + `)(?:_(` + codexManifestUUID + `))?\.jsonl(?:\.zst)?$`)

// CodexImportScope identifies an explicitly approved physical root and an
// already registered project. A trusted reader must separately prove root
// containment and a complete current AO-managed Codex-ID inventory. The
// conservative first slice accepts exact project-root CWD only, not linked
// worktrees or other clones. No implicit home, project creation, or fallback.
type CodexImportScope struct {
	ProviderRoot      string
	ProjectRoot       string
	ProjectID         string
	ThreadID          string
	RootsVerified     bool
	OwnershipComplete bool
	InventoryComplete bool
	ManagedNativeIDs  []string
}

// CodexImportMetadata is the parsed identity of a session_meta record.
// Primary must have been positively established (not subagent/unknown).
type CodexImportMetadata struct {
	ThreadID string
	CWD      string
	Primary  bool
}

// CodexImportInput describes an exact regular file observed by a trusted
// reader within the explicit provider root. RelativePath uses slash-separated
// provider-relative components, never a caller-selected absolute path.
// SHA256 hashes the bounded exact stored bytes, not a filename/mtime proxy.
// Later segments may omit metadata; any present metadata must agree.
type CodexImportInput struct {
	RelativePath string
	Size         int64
	SHA256       string
	RootVerified bool
	Regular      bool
	Metadata     *CodexImportMetadata
}

// CodexImportManifest is a passive identity preview, not authorization or a
// durable receipt. Inputs and paths remain internal; no transcript text is
// included. The eventual import boundary must independently verify a fresh
// trusted snapshot and commit identity+dedup atomically.
type CodexImportManifest struct {
	ThreadID    string
	ProjectID   string
	Fingerprint string
	Segments    []string
}

type manifestSegment struct {
	input      CodexImportInput
	stamp      string
	suffix     string
	compressed bool
}

// BuildCodexImportManifest evaluates supplied synthetic/trusted descriptors
// without filesystem access. It refuses incomplete, malformed or ambiguous
// evidence. It prefers a plain file over its exact .zst sibling; both inputs
// are included in the fingerprint so replacement cannot silently pass.
func BuildCodexImportManifest(scope CodexImportScope, inputs []CodexImportInput) (CodexImportManifest, error) {
	if !scope.RootsVerified || !scope.OwnershipComplete || !scope.InventoryComplete ||
		!canonicalImportRoot(scope.ProviderRoot) || !canonicalImportRoot(scope.ProjectRoot) ||
		!validImportID(scope.ProjectID) || !validCodexImportID(scope.ThreadID) ||
		strings.ToLower(scope.ThreadID) != scope.ThreadID || len(scope.ManagedNativeIDs) > maxCodexManagedIDs {
		return CodexImportManifest{}, errCodexImportScope
	}
	for _, owned := range scope.ManagedNativeIDs {
		if !validCodexImportID(owned) {
			return CodexImportManifest{}, errCodexImportScope
		}
		if strings.EqualFold(owned, scope.ThreadID) {
			return CodexImportManifest{}, errCodexImportOwned
		}
	}
	if len(inputs) == 0 || len(inputs) > maxCodexManifestInputs {
		return CodexImportManifest{}, errCodexImportInput
	}

	seenPath := make(map[string]bool)
	groups := make(map[string]manifestSegment)
	all := make([]CodexImportInput, 0, len(inputs))
	var total int64
	for _, in := range inputs {
		if !in.RootVerified || !in.Regular || in.Size <= 0 ||
			in.Size > maxCodexManifestBytes-total || !validImportDigest(in.SHA256) ||
			!safeCodexImportPath(in.RelativePath) {
			return CodexImportManifest{}, errCodexImportInput
		}
		total += in.Size
		// Case-aliased evidence is ambiguous even on a case-sensitive
		// filesystem; we never silently fold two physical files together.
		folded := strings.ToLower(in.RelativePath)
		if seenPath[folded] {
			return CodexImportManifest{}, errCodexImportAmbiguous
		}
		seenPath[folded] = true
		name := path.Base(in.RelativePath)
		match := codexManifestFile.FindStringSubmatch(name)
		if match == nil || CodexRolloutThread(name) != scope.ThreadID ||
			!strings.EqualFold(match[2], scope.ThreadID) || (match[3] != "" && !validCodexImportID(match[3])) {
			return CodexImportManifest{}, errCodexImportInput
		}
		if _, err := time.Parse("2006-01-02T15-04-05", match[1]); err != nil {
			return CodexImportManifest{}, errCodexImportInput
		}
		if in.Metadata != nil && (!in.Metadata.Primary ||
			!strings.EqualFold(in.Metadata.ThreadID, scope.ThreadID) ||
			in.Metadata.CWD != scope.ProjectRoot) {
			return CodexImportManifest{}, errCodexImportInput
		}
		// Bind physical sibling spelling exactly; path aliases must not
		// authorize a different file.
		logical := strings.TrimSuffix(in.RelativePath, ".zst")
		seg := manifestSegment{input: in, stamp: match[1], suffix: strings.ToLower(match[3]),
			compressed: strings.HasSuffix(in.RelativePath, ".zst")}
		if prev, ok := groups[logical]; ok {
			if prev.compressed == seg.compressed {
				return CodexImportManifest{}, errCodexImportAmbiguous
			}
			if prev.compressed {
				groups[logical] = seg
			}
		} else {
			groups[logical] = seg
		}
		all = append(all, in)
	}
	selected := make([]manifestSegment, 0, len(groups))
	for _, seg := range groups {
		selected = append(selected, seg)
	}
	slices.SortFunc(selected, func(a, b manifestSegment) int { return strings.Compare(a.stamp, b.stamp) })
	// A continuation without its original rollout is not a complete import
	// identity. Distinct segments with the same timestamp do not supply a
	// proven order. There is deliberately no best-effort tie-breaker.
	if len(selected) == 0 || selected[0].suffix != "" || selected[0].input.Metadata == nil {
		return CodexImportManifest{}, errCodexImportInput
	}
	seenSegment := make(map[string]bool)
	paths := make([]string, 0, len(selected))
	for i, seg := range selected {
		if i > 0 && (seg.suffix == "" || seenSegment[seg.suffix] || selected[i-1].stamp == seg.stamp) {
			return CodexImportManifest{}, errCodexImportAmbiguous
		}
		seenSegment[seg.suffix] = true
		paths = append(paths, seg.input.RelativePath)
	}

	slices.SortFunc(all, func(a, b CodexImportInput) int { return strings.Compare(a.RelativePath, b.RelativePath) })
	// JSON structs and sorted arrays provide a stable, unambiguous encoding.
	// Encode only selection-relevant scope, not unrelated managed IDs. Every
	// recheck still demands complete ownership evidence for this thread.
	encoded, err := json.Marshal(struct {
		ProviderRoot, ProjectRoot, ProjectID, ThreadID string
		Inputs                                         []CodexImportInput
		Segments                                       []string
	}{scope.ProviderRoot, scope.ProjectRoot, scope.ProjectID, scope.ThreadID, all, paths})
	if err != nil {
		return CodexImportManifest{}, errCodexImportInput
	}
	digest := sha256.Sum256(append([]byte("ao-codex-import-manifest-v1\x00"), encoded...))
	return CodexImportManifest{ThreadID: scope.ThreadID, ProjectID: scope.ProjectID,
		Fingerprint: hex.EncodeToString(digest[:]), Segments: paths}, nil
}

// VerifyCodexImportManifest recomputes the identity after a fresh trusted read.
// A matching result is only evidence that the supplied bounded inputs agree;
// it cannot substitute for atomic ownership/dedup at the future write boundary.
func VerifyCodexImportManifest(expected CodexImportManifest, scope CodexImportScope, current []CodexImportInput) bool {
	actual, err := BuildCodexImportManifest(scope, current)
	return err == nil && expected.Fingerprint == actual.Fingerprint &&
		expected.ThreadID == actual.ThreadID && expected.ProjectID == actual.ProjectID &&
		slices.Equal(expected.Segments, actual.Segments)
}

func canonicalImportRoot(p string) bool {
	return validImportID(p) && filepath.IsAbs(p) && filepath.Clean(p) == p &&
		filepath.Dir(p) != p
}

func validImportID(s string) bool {
	return s != "" && len(s) <= 1024 && utf8.ValidString(s) && strings.TrimSpace(s) == s &&
		!strings.ContainsFunc(s, unicode.IsControl)
}

func validCodexImportID(s string) bool {
	return codexManifestID.MatchString(s) && s != "00000000-0000-0000-0000-000000000000"
}

func validImportDigest(s string) bool {
	if len(s) != sha256.Size*2 || s != strings.ToLower(s) {
		return false
	}
	digest, err := hex.DecodeString(s)
	return err == nil && !slices.Equal(digest, make([]byte, sha256.Size))
}

func safeCodexImportPath(p string) bool {
	if !validImportID(p) || !fs.ValidPath(p) || strings.ContainsAny(p, "\\:*?") {
		return false
	}
	parts := strings.Split(p, "/")
	if len(parts) < 2 || parts[0] != "sessions" {
		return false
	}
	for _, part := range parts {
		if strings.EqualFold(part, "subagents") || strings.EqualFold(part, "archived_sessions") {
			return false
		}
	}
	return true
}
