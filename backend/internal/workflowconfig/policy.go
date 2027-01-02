package workflowconfig

import (
	"errors"
	"regexp"
	"strings"
)

// Scope is the independently verified project/owner and repository identity.
// RepositoryID is provider-issued and immutable within Provider and Host;
// callers must not substitute a mutable repository name or local path.
type Scope struct {
	OwnerID      string
	ProjectID    string
	Provider     string
	Host         string
	RepositoryID string
}

// Subject names the exact PR revision replay must not cross.
type Subject struct {
	Scope        Scope
	PR           uint64
	Head         string
	Base         string
	TargetBranch string
}

// Current is an authoritative observation from a trusted caller, not from a
// workflow file. Every revision must be positive, monotonic and freshly
// read together. OverrideRevision is the PR policy slot's generation even
// when absent: deletion or re-creation must advance it to prevent ABA.
type Current struct {
	Subject          Subject
	ProjectRevision  uint64
	OverrideRevision uint64
	RegistryRevision uint64
}

// ProjectPolicy is the trusted project's default graph record.
type ProjectPolicy struct {
	Scope    Scope
	Revision uint64
	Graph    Config
}

// OverrideState distinguishes verified absence from lookup failure.
type OverrideState uint8

// Override states represent unknown, verified absence, or an active override.
const (
	OverrideUnknown OverrideState = iota
	OverrideAbsent
	OverrideActive
)

// OverrideSlot is the result of an authorized, current PR policy lookup.
// Active records must be bound to the exact PR subject, current project
// policy and owner. An absent record must be explicitly confirmed by the
// trusted lookup, never synthesized from an error or missing observation.
type OverrideSlot struct {
	Subject          Subject
	ProjectRevision  uint64
	RegistryRevision uint64
	Revision         uint64
	State            OverrideState
	AuthorizedOwner  string
	Graph            Config
}

// PolicyBinding is a comparable identity, not an authorization receipt.
// It binds the whole effective graph and registry generation to the exact
// PR and trusted monotonic policy generations.
type PolicyBinding struct {
	Current
	GraphHash string
}

// NodeBinding additionally binds one check by both ID and kind so repeated
// checks of the same kind cannot accidentally reuse another node's evidence.
type NodeBinding struct {
	PolicyBinding
	NodeID string
	Kind   Kind
}

// Effective is a validated immutable-by-API graph snapshot. Resolve anew from
// fresh trusted observations before relying on any evidence.
type Effective struct {
	graph   Config
	binding PolicyBinding
}

var objectIDPattern = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

func validScope(s Scope) bool {
	return s.OwnerID != "" && s.ProjectID != "" && s.Provider != "" &&
		s.Host != "" && s.RepositoryID != ""
}

func validSubject(s Subject) bool {
	return validScope(s.Scope) && s.PR != 0 && len(s.Head) == len(s.Base) &&
		objectIDPattern.MatchString(s.Head) && objectIDPattern.MatchString(s.Base) &&
		strings.Trim(s.Head, "0") != "" && strings.Trim(s.Base, "0") != "" &&
		s.TargetBranch != "" && strings.TrimSpace(s.TargetBranch) == s.TargetBranch
}

// Resolve selects an explicitly authorized per-PR graph or the project
// default only after verified absence of an override. The caller must
// establish authorization, canonical scope identity, fresh observations
// and monotonic generations from trusted storage. This pure helper does
// not establish those facts, read external state, or authorize dispatch.
func Resolve(current Current, project ProjectPolicy, slot OverrideSlot, registry Registry) (Effective, error) {
	if !validSubject(current.Subject) || current.ProjectRevision == 0 ||
		current.OverrideRevision == 0 || current.RegistryRevision == 0 {
		return Effective{}, errors.New("workflow policy: invalid current subject or revision")
	}
	if project.Scope != current.Subject.Scope || project.Revision != current.ProjectRevision {
		return Effective{}, errors.New("workflow policy: stale or foreign project")
	}
	if slot.Subject != current.Subject || slot.Revision != current.OverrideRevision ||
		slot.ProjectRevision != current.ProjectRevision || slot.RegistryRevision != current.RegistryRevision {
		return Effective{}, errors.New("workflow policy: stale or foreign override lookup")
	}
	// Validate the default even when overridden: broken project policy
	// should not gain a separate path to execution.
	graph, err := canonical(project.Graph, registry)
	if err != nil {
		return Effective{}, err
	}
	switch slot.State {
	case OverrideAbsent:
		if slot.AuthorizedOwner != "" || slot.Graph.SchemaVersion != 0 || len(slot.Graph.Nodes) != 0 {
			return Effective{}, errors.New("workflow policy: contradictory absent override")
		}
	case OverrideActive:
		if slot.AuthorizedOwner != current.Subject.Scope.OwnerID {
			return Effective{}, errors.New("workflow policy: foreign override authorization")
		}
		graph, err = canonical(slot.Graph, registry)
		if err != nil {
			return Effective{}, err
		}
	default:
		return Effective{}, errors.New("workflow policy: override lookup unavailable")
	}
	digest, err := Hash(graph, registry)
	if err != nil {
		return Effective{}, err
	}
	return Effective{graph: graph, binding: PolicyBinding{Current: current, GraphHash: digest}}, nil
}

// Binding returns the exact effective policy identity.
func (e Effective) Binding() PolicyBinding { return e.binding }

// BindingForNode returns the exact node check identity, if present. It
// does not prove that the check ran, was independent, passed, or used an
// authorized agent; the separate receipt verifier must establish that.
func (e Effective) BindingForNode(id string) (NodeBinding, bool) {
	for _, node := range e.graph.Nodes {
		if node.ID == id {
			return NodeBinding{PolicyBinding: e.binding, NodeID: node.ID, Kind: node.Kind}, true
		}
	}
	return NodeBinding{}, false
}

// MatchesNodeBinding compares only identity; it is deliberately not a QA,
// review, provider, or authority verifier.
func (e Effective) MatchesNodeBinding(receipt NodeBinding) bool {
	expected, ok := e.BindingForNode(receipt.NodeID)
	return ok && receipt == expected
}
