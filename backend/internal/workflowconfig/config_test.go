package workflowconfig

import (
	"slices"
	"strings"
	"testing"
)

const validConfig = `{
  "schemaVersion": 1,
  "nodes": [
    {"id":"scm","kind":"scm_readiness","needs":[]},
    {"id":"review","kind":"independent_review","needs":["scm"]},
    {"id":"qa","kind":"independent_qa","needs":["scm","review"]}
  ]
}`

func TestParseCanonicalHash(t *testing.T) {
	cfg, err := Parse([]byte(validConfig), nil)
	if err != nil {
		t.Fatalf("parse valid config: %v", err)
	}
	const want = `{"schemaVersion":1,"nodes":[{"id":"qa","kind":"independent_qa","needs":["review","scm"]},{"id":"review","kind":"independent_review","needs":["scm"]},{"id":"scm","kind":"scm_readiness","needs":[]}]}`
	const wantHash = "sha256:03263e98dd7894f2ee92b2fd733c7d206cca83beb0fe9f68f4ef8c78d7aff510"
	other, err := Parse([]byte(`{"nodes":[{"kind":"independent_qa","needs":["review","scm"],"id":"qa"},{"needs":[],"id":"scm","kind":"scm_readiness"},{"id":"review","needs":["scm"],"kind":"independent_review"}],"schemaVersion":1}`), nil)
	if err != nil {
		t.Fatalf("parse reordered config: %v", err)
	}
	for _, graph := range []Config{cfg, other} {
		canonical, err := CanonicalJSON(graph, nil)
		if err != nil || string(canonical) != want {
			t.Fatalf("canonical = %s, err=%v", canonical, err)
		}
		digest, err := Hash(graph, nil)
		if err != nil || digest != wantHash {
			t.Fatalf("hash = %s, err=%v", digest, err)
		}
	}
	changed := strings.Replace(validConfig, `"needs":["scm","review"]`, `"needs":["review"]`, 1)
	changedCfg, err := Parse([]byte(changed), nil)
	if err != nil {
		t.Fatalf("parse changed dependency: %v", err)
	}
	if digest, err := Hash(changedCfg, nil); err != nil || digest == "" || digest == wantHash {
		t.Fatalf("semantic change must change digest: %s %v", digest, err)
	}
}

func TestParseRejectsInvalidConfig(t *testing.T) {
	replace := func(old, replacement string) string {
		return strings.Replace(validConfig, old, replacement, 1)
	}
	tests := []struct {
		name, input, reason string
	}{
		{"empty", "", "invalid document size"},
		{"over budget", strings.Repeat(" ", maxConfigBytes+1), "invalid document size"},
		{"duplicate root key", replace(`"schemaVersion": 1,`, `"schemaVersion": 1,"schemaVersion": 1,`), "duplicate field"},
		{"duplicate node key", replace(`"id":"scm",`, `"id":"scm","id":"scm",`), "duplicate field"},
		{"unknown root key", replace(`"schemaVersion": 1,`, `"schemaVersion": 1,"mode":"local",`), "unknown field"},
		{"untrusted registry", replace(`"schemaVersion": 1,`, `"schemaVersion": 1,"registry":["security_audit"],`), "unknown field"},
		{"untrusted agent", replace(`"id":"scm",`, `"id":"scm","agent":"external",`), "unknown field"},
		{"unknown node key", replace(`"id":"scm",`, `"id":"scm","skip":true,`), "unknown field"},
		{"extension key", replace(`"id":"scm",`, `"id":"scm","x-exec":"fake",`), "unknown field"},
		{"case folded key", replace(`"schemaVersion"`, `"SchemaVersion"`), "unknown field"},
		{"wrong version", replace(`"schemaVersion": 1`, `"schemaVersion": 2`), "schemaVersion must be 1"},
		{"fractional version", replace(`"schemaVersion": 1`, `"schemaVersion": 1.0`), "schemaVersion must be 1"},
		{"trailing another document", validConfig + " {}", "trailing data"},
		{"trailing malformed document", validConfig + " {", "trailing data"},
		{"trailing garbage", validConfig + " no", "trailing data"},
		{"null dependency list", replace(`"needs":[]`, `"needs":null`), "expected"},
		{"missing dependency list", replace(`,"needs":[]`, ""), "missing field"},
		{"missing node kind field", replace(`"kind":"scm_readiness",`, ""), "missing field"},
		{"unknown kind", replace(`"scm_readiness"`, `"pass_everything"`), "unknown check kind"},
		{"duplicate cannot replace mandatory kind", replace(`"independent_review"`, `"scm_readiness"`), "missing mandatory check kind"},
		{"duplicate ID", replace(`"id":"review"`, `"id":"scm"`), "duplicate node id"},
		{"invalid ID", replace(`"id":"scm"`, `"id":"bad/target"`), "invalid node id"},
		{"missing mandatory node", replace(`    {"id":"scm","kind":"scm_readiness","needs":[]},`+"\n", ""), "three mandatory"},
		{"excess nodes", replace(`"nodes": [`, `"nodes": [`+strings.Repeat(`{"id":"extra","kind":"scm_readiness","needs":[]},`, maxNodes)), "too many entries"},
		{"missing dependency", replace(`"needs":["scm"]`, `"needs":["not-present"]`), "missing dependency"},
		{"duplicate dependency", replace(`"needs":["scm","review"]`, `"needs":["scm","scm"]`), "duplicate dependency"},
		{"self dependency", replace(`"needs":["scm"]`, `"needs":["review"]`), "self dependency"},
		{"cycle", replace(`"needs":[]`, `"needs":["qa"]`), "dependency cycle"},
		{"nonstring dependency", replace(`"needs":["scm"]`, `"needs":[false]`), "expected string"},
		{"not JSON", "schemaVersion: 1\nnodes: []", "workflow config"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tc.input), nil)
			if err == nil || !strings.Contains(err.Error(), tc.reason) || cfg.SchemaVersion != 0 || len(cfg.Nodes) != 0 {
				t.Fatalf("invalid config must return no graph: cfg=%+v err=%v, expected %q", cfg, err, tc.reason)
			}
		})
	}
}

func TestCanonicalRevalidatesWithoutMutatingCaller(t *testing.T) {
	cfg := Config{SchemaVersion: SchemaVersion, Nodes: []Node{
		{ID: "scm", Kind: SCMReadiness},
		{ID: "review", Kind: IndependentReview, Needs: []string{"scm"}},
		{ID: "qa", Kind: IndependentQA, Needs: []string{"scm", "review"}},
	}}
	digest, err := Hash(cfg, nil)
	if err != nil || digest == "" {
		t.Fatalf("hash programmatic configuration: %s %v", digest, err)
	}
	if cfg.Nodes[0].ID != "scm" || !slices.Equal(cfg.Nodes[2].Needs, []string{"scm", "review"}) || cfg.Nodes[0].Needs != nil {
		t.Fatalf("canonicalization mutated its input: %+v", cfg)
	}
	cfg.Nodes[2].Kind = SCMReadiness
	if digest, err := Hash(cfg, nil); err == nil || digest != "" {
		t.Fatalf("programmatic bypass must not get digest: %q %v", digest, err)
	}
}

func TestRegisteredAdditionalKinds(t *testing.T) {
	registry := Registry{"security_audit", "license_review"}
	extra := strings.Replace(validConfig, `"nodes": [`, `"nodes": [
    {"id":"security","kind":"security_audit","needs":["review"]},
    {"id":"license","kind":"license_review","needs":["scm"]},
    {"id":"qa-secondary","kind":"independent_qa","needs":["security"]},`, 1)
	cfg, err := Parse([]byte(extra), registry)
	if err != nil || len(cfg.Nodes) != 6 {
		t.Fatalf("registered additional checks: %+v %v", cfg, err)
	}
	digest, err := Hash(cfg, registry)
	if err != nil || digest == "" {
		t.Fatalf("extended digest: %s %v", digest, err)
	}
	reordered := Config{SchemaVersion: cfg.SchemaVersion, Nodes: slices.Clone(cfg.Nodes)}
	slices.Reverse(reordered.Nodes)
	if other, err := Hash(reordered, Registry{"license_review", "security_audit"}); err != nil || other != digest {
		t.Fatalf("graph and registry order must not alter digest: %s %v", other, err)
	}
	baseline, err := Parse([]byte(validConfig), nil)
	if err != nil {
		t.Fatal(err)
	}
	if baseDigest, err := Hash(baseline, nil); err != nil || baseDigest == digest {
		t.Fatalf("extra nodes must change digest: %s %v", baseDigest, err)
	}
	for _, denied := range []Registry{nil, {"security_audit"}, {"security_audit", "license_review", "bad/command"}} {
		if got, err := Parse([]byte(extra), denied); err == nil || len(got.Nodes) != 0 {
			t.Fatalf("unregistered or invalid registry accepted: %+v %v", got, err)
		}
		if got, err := Hash(cfg, denied); err == nil || got != "" {
			t.Fatalf("programmatic bypass accepted: %s %v", got, err)
		}
	}
	for _, kind := range []Kind{SCMReadiness, IndependentReview, IndependentQA} {
		missing := Config{SchemaVersion: SchemaVersion}
		for _, node := range cfg.Nodes {
			if node.Kind != kind {
				missing.Nodes = append(missing.Nodes, node)
			}
		}
		if _, err := Hash(missing, registry); err == nil || !strings.Contains(err.Error(), "missing mandatory") {
			t.Fatalf("missing %s accepted: %v", kind, err)
		}
	}
	cyclic := strings.Replace(extra, `"needs":["review"]`, `"needs":["qa-secondary"]`, 1)
	if _, err := Parse([]byte(cyclic), registry); err == nil || !strings.Contains(err.Error(), "dependency cycle") {
		t.Fatalf("optional-node cycle accepted: %v", err)
	}
}
