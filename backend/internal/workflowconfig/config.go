// Package workflowconfig validates static, read-only gate descriptions.
// The configuration is not an authorization, a scheduler, or an executable
// workflow. Its trusted owner, scope, revision, and dispatch policy live
// outside the file.
package workflowconfig

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
)

const (
	// SchemaVersion is the only supported static graph schema.
	SchemaVersion  = 1
	maxConfigBytes = 64 * 1024
	maxNodes       = 32
)

// Kind identifies an existing read-only evidence check.
type Kind string

const (
	// SCMReadiness verifies current provider readiness.
	SCMReadiness Kind = "scm_readiness"
	// IndependentReview verifies current independently authorized approval.
	IndependentReview Kind = "independent_review"
	// IndependentQA verifies current independently authorized QA PASS.
	IndependentQA Kind = "independent_qa"
)

var (
	nodeIDPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	kindPattern   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
)

// Registry lists additional check kinds supplied by trusted runtime code, not
// by the configuration document. Nil permits only the mandatory baseline.
// A registered kind is a descriptive capability, not an agent authorization.
// The caller must use the same trusted registry for validation and hashing,
// and bind its revision and actual role authority separately at dispatch.
type Registry []Kind

func allowedKinds(registry Registry) (map[Kind]bool, error) {
	if len(registry) > maxNodes {
		return nil, errors.New("workflow config: too many registered check kinds")
	}
	allowed := map[Kind]bool{SCMReadiness: true, IndependentReview: true, IndependentQA: true}
	for _, kind := range registry {
		if !kindPattern.MatchString(string(kind)) {
			return nil, errors.New("workflow config: invalid registered check kind")
		}
		allowed[kind] = true
	}
	return allowed, nil
}

// Config describes the mandatory baseline and additional registered checks.
// All three baseline kinds must appear. Dependencies constrain ordering only;
// no node can execute code, identify an agent, or grant authority.
type Config struct {
	SchemaVersion int    `json:"schemaVersion"`
	Nodes         []Node `json:"nodes"`
}

// Node names one registered check and its prerequisite node IDs.
type Node struct {
	ID    string   `json:"id"`
	Kind  Kind     `json:"kind"`
	Needs []string `json:"needs"`
}

// Parse accepts exactly one bounded JSON document with explicit, uniquely
// named fields. A normal json.Unmarshal alone accepts duplicate keys and
// case-folded field names; neither is appropriate for a policy description.
func Parse(data []byte, registry Registry) (Config, error) {
	if len(data) == 0 || len(data) > maxConfigBytes {
		return Config{}, errors.New("workflow config: invalid document size")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var cfg Config
	if err := readObject(d, "config", []string{"schemaVersion", "nodes"}, func(key string) error {
		switch key {
		case "schemaVersion":
			token, err := d.Token()
			if err != nil {
				return err
			}
			if token != json.Number("1") {
				return errors.New("schemaVersion must be 1")
			}
			cfg.SchemaVersion = SchemaVersion
			return nil
		case "nodes":
			return readArray(d, "nodes", maxNodes, func() error {
				node, err := readNode(d)
				if err == nil {
					cfg.Nodes = append(cfg.Nodes, node)
				}
				return err
			})
		default:
			return fmt.Errorf("unknown config field %q", key)
		}
	}); err != nil {
		return Config{}, fmt.Errorf("workflow config: %w", err)
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return Config{}, errors.New("workflow config: trailing data")
	}
	return canonical(cfg, registry)
}

func readObject(d *json.Decoder, path string, fields []string, read func(string) error) error {
	if err := expectDelim(d, '{'); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	seen := make(map[string]bool, len(fields))
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok || !slices.Contains(fields, key) {
			return fmt.Errorf("%s: unknown field %q", path, key)
		}
		if seen[key] {
			return fmt.Errorf("%s: duplicate field %q", path, key)
		}
		seen[key] = true
		if err := read(key); err != nil {
			return fmt.Errorf("%s.%s: %w", path, key, err)
		}
	}
	if err := expectDelim(d, '}'); err != nil {
		return err
	}
	for _, key := range fields {
		if !seen[key] {
			return fmt.Errorf("%s: missing field %q", path, key)
		}
	}
	return nil
}

func readArray(d *json.Decoder, path string, limit int, item func() error) error {
	if err := expectDelim(d, '['); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	for n := 0; d.More(); n++ {
		if n >= limit {
			return fmt.Errorf("%s: too many entries", path)
		}
		if err := item(); err != nil {
			return fmt.Errorf("%s[%d]: %w", path, n, err)
		}
	}
	return expectDelim(d, ']')
}

func expectDelim(d *json.Decoder, want json.Delim) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	if token != want {
		return fmt.Errorf("expected %q", want)
	}
	return nil
}

func readString(d *json.Decoder) (string, error) {
	token, err := d.Token()
	if err != nil {
		return "", err
	}
	value, ok := token.(string)
	if !ok {
		return "", errors.New("expected string")
	}
	return value, nil
}

func readNode(d *json.Decoder) (Node, error) {
	node := Node{Needs: []string{}}
	err := readObject(d, "node", []string{"id", "kind", "needs"}, func(key string) error {
		switch key {
		case "id":
			var err error
			node.ID, err = readString(d)
			return err
		case "kind":
			value, err := readString(d)
			node.Kind = Kind(value)
			return err
		case "needs":
			return readArray(d, "needs", maxNodes, func() error {
				value, err := readString(d)
				if err == nil {
					node.Needs = append(node.Needs, value)
				}
				return err
			})
		default:
			return fmt.Errorf("unknown node field %q", key)
		}
	})
	return node, err
}

// CanonicalJSON revalidates even programmatically constructed descriptions.
// The normalized copy sorts node IDs and each dependency set without mutating
// the caller. Additional kinds must be present in the trusted registry.
func CanonicalJSON(cfg Config, registry Registry) ([]byte, error) {
	normalized, err := canonical(cfg, registry)
	if err != nil {
		return nil, err
	}
	return json.Marshal(normalized)
}

// Hash identifies the canonical graph semantics, not an approval or a
// revision. Dispatch must also bind the trusted owner's monotonic policy
// revision and exact evidence subject outside this package.
func Hash(cfg Config, registry Registry) (string, error) {
	data, err := CanonicalJSON(cfg, registry)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func canonical(cfg Config, registry Registry) (Config, error) {
	if cfg.SchemaVersion != SchemaVersion {
		return Config{}, errors.New("workflow config: unsupported schema version")
	}
	if len(cfg.Nodes) < 3 || len(cfg.Nodes) > maxNodes {
		return Config{}, errors.New("workflow config: three mandatory check kinds and bounded additional nodes required")
	}
	allowed, err := allowedKinds(registry)
	if err != nil {
		return Config{}, err
	}
	out := Config{SchemaVersion: cfg.SchemaVersion, Nodes: slices.Clone(cfg.Nodes)}
	slices.SortFunc(out.Nodes, func(a, b Node) int {
		return cmp.Compare(a.ID, b.ID)
	})
	byID := make(map[string]Node, maxNodes)
	seenKinds := make(map[Kind]bool, maxNodes)
	for i := range out.Nodes {
		node := &out.Nodes[i]
		if !nodeIDPattern.MatchString(node.ID) {
			return Config{}, fmt.Errorf("workflow config: invalid node id %q", node.ID)
		}
		if _, exists := byID[node.ID]; exists {
			return Config{}, fmt.Errorf("workflow config: duplicate node id %q", node.ID)
		}
		if !allowed[node.Kind] {
			return Config{}, fmt.Errorf("workflow config: unknown check kind %q", node.Kind)
		}
		seenKinds[node.Kind] = true
		if len(node.Needs) > maxNodes {
			return Config{}, fmt.Errorf("workflow config: too many dependencies for %q", node.ID)
		}
		node.Needs = append([]string{}, node.Needs...)
		slices.Sort(node.Needs)
		for j, dep := range node.Needs {
			if dep == node.ID {
				return Config{}, fmt.Errorf("workflow config: self dependency %q", node.ID)
			}
			if j > 0 && node.Needs[j-1] == dep {
				return Config{}, fmt.Errorf("workflow config: duplicate dependency %q on %q", dep, node.ID)
			}
		}
		byID[node.ID] = *node
	}
	for _, kind := range []Kind{SCMReadiness, IndependentReview, IndependentQA} {
		if !seenKinds[kind] {
			return Config{}, fmt.Errorf("workflow config: missing mandatory check kind %q", kind)
		}
	}
	for _, node := range out.Nodes {
		for _, dep := range node.Needs {
			if _, exists := byID[dep]; !exists {
				return Config{}, fmt.Errorf("workflow config: missing dependency %q on %q", dep, node.ID)
			}
		}
	}
	// The same three-colour dependency traversal used by batch intake:
	// visiting a grey node is a cycle, and a black node has been checked.
	state := make(map[string]uint8, len(byID))
	var visit func(string) error
	visit = func(id string) error {
		switch state[id] {
		case 1:
			return fmt.Errorf("workflow config: dependency cycle at %q", id)
		case 2:
			return nil
		}
		state[id] = 1
		for _, dep := range byID[id].Needs {
			if err := visit(dep); err != nil {
				return err
			}
		}
		state[id] = 2
		return nil
	}
	for _, node := range out.Nodes {
		if err := visit(node.ID); err != nil {
			return Config{}, err
		}
	}
	return out, nil
}
