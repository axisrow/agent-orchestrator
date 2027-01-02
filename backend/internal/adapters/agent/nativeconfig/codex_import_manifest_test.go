package nativeconfig

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const (
	importThread  = "019f9f7c-53c0-7f10-8d56-a8a979dd7001"
	importSegment = "019f9f7c-53c0-7f10-8d56-a8a979dd7002"
	importNext    = "019f9f7c-53c0-7f10-8d56-a8a979dd7003"
	importForeign = "019f9f7c-53c0-7f10-8d56-a8a979dd7004"
)

func syntheticImportRoot(name string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join("C:\\fixture", name)
	}
	return filepath.Join("/fixture", name)
}

func digestInput(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func importFixture() (CodexImportScope, []CodexImportInput) {
	scope := CodexImportScope{
		ProviderRoot: syntheticImportRoot("codex"), ProjectRoot: syntheticImportRoot("project"),
		ProjectID: "project-fixture", ThreadID: importThread,
		RootsVerified: true, OwnershipComplete: true, InventoryComplete: true,
	}
	first := CodexImportInput{
		RelativePath: "sessions/2026/08/04/rollout-2026-08-04T00-00-00-" + importThread + ".jsonl",
		Size:         64, SHA256: digestInput("original synthetic bytes"), RootVerified: true, Regular: true,
		Metadata: &CodexImportMetadata{ThreadID: importThread, CWD: scope.ProjectRoot, Primary: true},
	}
	second := CodexImportInput{
		RelativePath: "sessions/2026/08/05/rollout-2026-08-05T00-00-00-" + importThread + "_" + importSegment + ".jsonl",
		Size:         64, SHA256: digestInput("continued synthetic bytes"), RootVerified: true, Regular: true,
	}
	shadow := second
	shadow.RelativePath += ".zst"
	shadow.SHA256 = digestInput("compressed synthetic bytes")
	return scope, []CodexImportInput{first, second, shadow}
}

func TestCodexImportManifestSegmentOrderAndDuplicate(t *testing.T) {
	scope, inputs := importFixture()
	m, err := BuildCodexImportManifest(scope, []CodexImportInput{inputs[2], inputs[1], inputs[0]})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{inputs[0].RelativePath, inputs[1].RelativePath}
	if !slices.Equal(m.Segments, want) || m.ThreadID != scope.ThreadID || m.ProjectID != scope.ProjectID || !validImportDigest(m.Fingerprint) {
		t.Fatalf("unexpected identity preview: %+v", m)
	}
	if !VerifyCodexImportManifest(m, scope, inputs) {
		t.Fatal("input discovery order changed the identity")
	}
	// A compressed-only continuation is a supported exact segment.
	compressed, err := BuildCodexImportManifest(scope, []CodexImportInput{inputs[0], inputs[2]})
	if err != nil || !slices.Equal(compressed.Segments, []string{inputs[0].RelativePath, inputs[2].RelativePath}) {
		t.Fatalf("compressed continuation: %+v %v", compressed, err)
	}
	if compressed.Fingerprint == m.Fingerprint {
		t.Fatal("changed input inventory did not change fingerprint")
	}
}

func TestCodexImportManifestRefusesUnprovenScope(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*CodexImportScope)
		want   error
	}{
		{"unverified roots", func(s *CodexImportScope) { s.RootsVerified = false }, errCodexImportScope},
		{"incomplete ownership", func(s *CodexImportScope) { s.OwnershipComplete = false }, errCodexImportScope},
		{"incomplete inventory", func(s *CodexImportScope) { s.InventoryComplete = false }, errCodexImportScope},
		{"ambient home", func(s *CodexImportScope) { s.ProviderRoot = "" }, errCodexImportScope},
		{"relative root", func(s *CodexImportScope) { s.ProviderRoot = "fixture/codex" }, errCodexImportScope},
		{"unclean root", func(s *CodexImportScope) { s.ProviderRoot += string(filepath.Separator) + ".." }, errCodexImportScope},
		{"missing project", func(s *CodexImportScope) { s.ProjectID = "" }, errCodexImportScope},
		{"malformed native ID", func(s *CodexImportScope) { s.ThreadID = "other" }, errCodexImportScope},
		{"zero native ID", func(s *CodexImportScope) { s.ThreadID = "00000000-0000-0000-0000-000000000000" }, errCodexImportScope},
		{"already managed", func(s *CodexImportScope) { s.ManagedNativeIDs = []string{importForeign, importThread} }, errCodexImportOwned},
		{"managed case alias", func(s *CodexImportScope) { s.ManagedNativeIDs = []string{strings.ToUpper(importThread)} }, errCodexImportOwned},
		{"unverified owned identity", func(s *CodexImportScope) { s.ManagedNativeIDs = []string{"unknown"} }, errCodexImportScope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope, inputs := importFixture()
			tc.mutate(&scope)
			m, err := BuildCodexImportManifest(scope, inputs)
			if !errors.Is(err, tc.want) || m.Fingerprint != "" || len(m.Segments) != 0 {
				t.Fatalf("unproven scope accepted: %+v %v", m, err)
			}
		})
	}
}

func TestCodexImportManifestRefusesUnprovenInputs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func([]CodexImportInput) []CodexImportInput
	}{
		{"missing original", func(in []CodexImportInput) []CodexImportInput { return in[1:] }},
		{"no meta", func(in []CodexImportInput) []CodexImportInput { in[0].Metadata = nil; return in }},
		{"subagent meta", func(in []CodexImportInput) []CodexImportInput { in[0].Metadata.Primary = false; return in }},
		{"foreign meta", func(in []CodexImportInput) []CodexImportInput { in[0].Metadata.ThreadID = importForeign; return in }},
		{"foreign project", func(in []CodexImportInput) []CodexImportInput {
			in[0].Metadata.CWD = syntheticImportRoot("other")
			return in
		}},
		{"foreign filename", func(in []CodexImportInput) []CodexImportInput {
			in[0].RelativePath = strings.ReplaceAll(in[0].RelativePath, importThread, importForeign)
			return in
		}},
		{"archived", func(in []CodexImportInput) []CodexImportInput {
			in[0].RelativePath = strings.Replace(in[0].RelativePath, "sessions/", "archived_sessions/", 1)
			return in
		}},
		{"subagent path", func(in []CodexImportInput) []CodexImportInput {
			in[0].RelativePath = strings.Replace(in[0].RelativePath, "sessions/", "sessions/subagents/", 1)
			return in
		}},
		{"traversal", func(in []CodexImportInput) []CodexImportInput {
			in[0].RelativePath = strings.Replace(in[0].RelativePath, "sessions/", "sessions/../", 1)
			return in
		}},
		{"absolute path", func(in []CodexImportInput) []CodexImportInput {
			in[0].RelativePath = "/" + in[0].RelativePath
			return in
		}},
		{"unverified root containment", func(in []CodexImportInput) []CodexImportInput { in[0].RootVerified = false; return in }},
		{"nonregular", func(in []CodexImportInput) []CodexImportInput { in[0].Regular = false; return in }},
		{"missing digest", func(in []CodexImportInput) []CodexImportInput { in[0].SHA256 = ""; return in }},
		{"zero digest", func(in []CodexImportInput) []CodexImportInput { in[0].SHA256 = strings.Repeat("0", 64); return in }},
		{"empty bytes", func(in []CodexImportInput) []CodexImportInput { in[0].Size = 0; return in }},
		{"oversize input", func(in []CodexImportInput) []CodexImportInput { in[0].Size = maxCodexManifestBytes + 1; return in }},
		{"aggregate cap", func(in []CodexImportInput) []CodexImportInput { in[0].Size = maxCodexManifestBytes; return in }},
		{"input count cap", func(in []CodexImportInput) []CodexImportInput {
			return make([]CodexImportInput, maxCodexManifestInputs+1)
		}},
		{"duplicate path", func(in []CodexImportInput) []CodexImportInput { return append(in, in[0]) }},
		{"same timestamp distinct segment", func(in []CodexImportInput) []CodexImportInput {
			next := in[1]
			next.RelativePath = strings.ReplaceAll(next.RelativePath, importSegment, importNext)
			return append(in, next)
		}},
		{"reused segment identity", func(in []CodexImportInput) []CodexImportInput {
			next := in[1]
			next.RelativePath = strings.ReplaceAll(next.RelativePath, "2026-08-05T", "2026-08-06T")
			return append(in, next)
		}},
		{"invalid timestamp", func(in []CodexImportInput) []CodexImportInput {
			in[0].RelativePath = strings.ReplaceAll(in[0].RelativePath, "2026-08-04T", "2026-99-04T")
			return in
		}},
		{"contradictory later metadata", func(in []CodexImportInput) []CodexImportInput {
			in[1].Metadata = &CodexImportMetadata{ThreadID: importForeign, CWD: in[0].Metadata.CWD, Primary: true}
			return in
		}},
		{"duplicate compressed alias", func(in []CodexImportInput) []CodexImportInput { return append(in, in[2]) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope, inputs := importFixture()
			m, err := BuildCodexImportManifest(scope, tc.mutate(inputs))
			if err == nil || m.Fingerprint != "" || len(m.Segments) != 0 {
				t.Fatalf("unproven input accepted: %+v %v", m, err)
			}
		})
	}
}

func TestCodexImportManifestRecheckRejectsMutation(t *testing.T) {
	scope, inputs := importFixture()
	manifest, err := BuildCodexImportManifest(scope, inputs)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*CodexImportScope, []CodexImportInput) []CodexImportInput
	}{
		{"bytes changed", func(_ *CodexImportScope, in []CodexImportInput) []CodexImportInput {
			in[0].SHA256 = digestInput("changed")
			return in
		}},
		{"shadow changed", func(_ *CodexImportScope, in []CodexImportInput) []CodexImportInput {
			in[2].SHA256 = digestInput("changed shadow")
			return in
		}},
		{"size changed", func(_ *CodexImportScope, in []CodexImportInput) []CodexImportInput { in[0].Size++; return in }},
		{"removed input", func(_ *CodexImportScope, in []CodexImportInput) []CodexImportInput { return in[:2] }},
		{"added segment", func(_ *CodexImportScope, in []CodexImportInput) []CodexImportInput {
			next := in[1]
			next.RelativePath = strings.ReplaceAll(next.RelativePath, importSegment, importNext)
			next.RelativePath = strings.ReplaceAll(next.RelativePath, "2026-08-05T", "2026-08-06T")
			return append(in, next)
		}},
		{"changed root", func(s *CodexImportScope, in []CodexImportInput) []CodexImportInput {
			s.ProviderRoot = syntheticImportRoot("other-codex")
			return in
		}},
		{"changed project", func(s *CodexImportScope, in []CodexImportInput) []CodexImportInput {
			s.ProjectID = "different"
			return in
		}},
		{"now already managed", func(s *CodexImportScope, in []CodexImportInput) []CodexImportInput {
			s.ManagedNativeIDs = []string{importThread}
			return in
		}},
		{"current inventory incomplete", func(s *CodexImportScope, in []CodexImportInput) []CodexImportInput {
			s.InventoryComplete = false
			return in
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			currentScope, current := importFixture()
			current = tc.mutate(&currentScope, current)
			if VerifyCodexImportManifest(manifest, currentScope, current) {
				t.Fatal("stale manifest verified")
			}
		})
	}
	manifest.Segments = append(manifest.Segments, "foreign")
	if VerifyCodexImportManifest(manifest, scope, inputs) {
		t.Fatal("altered selection verified")
	}
}
