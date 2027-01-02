package workflowconfig

import (
	"strings"
	"testing"
)

func policyFixture(t *testing.T, pr uint64) (Current, ProjectPolicy, OverrideSlot) {
	t.Helper()
	graph, err := Parse([]byte(validConfig), nil)
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{OwnerID: "owner", ProjectID: "project", Provider: "github", Host: "github.invalid", RepositoryID: "repo-123"}
	subject := Subject{Scope: scope, PR: pr, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), TargetBranch: "main"}
	current := Current{Subject: subject, ProjectRevision: 7, OverrideRevision: 2, RegistryRevision: 3}
	project := ProjectPolicy{Scope: scope, Revision: current.ProjectRevision, Graph: graph}
	slot := OverrideSlot{
		Subject: subject, ProjectRevision: current.ProjectRevision,
		RegistryRevision: current.RegistryRevision, Revision: current.OverrideRevision, State: OverrideAbsent,
	}
	return current, project, slot
}

func securityOverride(t *testing.T, slot OverrideSlot, registry Registry) OverrideSlot {
	t.Helper()
	input := strings.Replace(validConfig, `"nodes": [`, `"nodes": [{"id":"security","kind":"security_audit","needs":["review"]},`, 1)
	graph, err := Parse([]byte(input), registry)
	if err != nil {
		t.Fatal(err)
	}
	slot.State = OverrideActive
	slot.AuthorizedOwner = slot.Subject.Scope.OwnerID
	slot.Graph = graph
	return slot
}

func TestResolvePerPRPolicy(t *testing.T) {
	registry := Registry{"security_audit"}
	a, project, absentA := policyFixture(t, 12)
	b, _, absentB := policyFixture(t, 13)
	defaultA, err := Resolve(a, project, absentA, registry)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := defaultA.BindingForNode("security"); ok {
		t.Fatal("optional check unexpectedly active for PR A")
	}
	overrideB := securityOverride(t, absentB, registry)
	customB, err := Resolve(b, project, overrideB, registry)
	if err != nil {
		t.Fatal(err)
	}
	security, ok := customB.BindingForNode("security")
	if !ok || security.Kind != "security_audit" || !customB.MatchesNodeBinding(security) {
		t.Fatal("authorized PR B optional check missing or mismatched")
	}
	if defaultA.Binding().GraphHash == customB.Binding().GraphHash || defaultA.MatchesNodeBinding(security) {
		t.Fatal("PR B policy or receipt leaked to PR A")
	}
	if _, err := Resolve(a, project, overrideB, registry); err == nil {
		t.Fatal("foreign PR override accepted")
	}
	if _, err := Resolve(b, project, overrideB, nil); err == nil {
		t.Fatal("disabled additional check accepted")
	}
	qaA, _ := defaultA.BindingForNode("qa")
	qaB, _ := customB.BindingForNode("qa")
	if customB.MatchesNodeBinding(qaA) || defaultA.MatchesNodeBinding(qaB) {
		t.Fatal("foreign PR baseline evidence accepted")
	}
}

func TestResolveRejectsStaleAndForeignPolicy(t *testing.T) {
	registry := Registry{"security_audit"}
	for _, tc := range []struct {
		name   string
		mutate func(*Current, *ProjectPolicy, *OverrideSlot)
	}{
		{"unknown lookup", func(_ *Current, _ *ProjectPolicy, s *OverrideSlot) { s.State = OverrideUnknown }},
		{"unknown state", func(_ *Current, _ *ProjectPolicy, s *OverrideSlot) { s.State = OverrideState(99) }},
		{"foreign owner", func(_ *Current, _ *ProjectPolicy, s *OverrideSlot) { s.AuthorizedOwner = "other" }},
		{"foreign owner scope", func(_ *Current, p *ProjectPolicy, _ *OverrideSlot) { p.Scope.OwnerID = "other" }},
		{"foreign project", func(_ *Current, _ *ProjectPolicy, s *OverrideSlot) { s.Subject.Scope.ProjectID = "other" }},
		{"foreign repository", func(_ *Current, _ *ProjectPolicy, s *OverrideSlot) { s.Subject.Scope.RepositoryID = "repo-456" }},
		{"foreign provider", func(_ *Current, _ *ProjectPolicy, s *OverrideSlot) { s.Subject.Scope.Provider = "other" }},
		{"foreign host", func(_ *Current, _ *ProjectPolicy, s *OverrideSlot) { s.Subject.Scope.Host = "other.invalid" }},
		{"stale head", func(c *Current, _ *ProjectPolicy, _ *OverrideSlot) { c.Subject.Head = strings.Repeat("c", 40) }},
		{"stale base", func(c *Current, _ *ProjectPolicy, _ *OverrideSlot) { c.Subject.Base = strings.Repeat("c", 40) }},
		{"retarget", func(c *Current, _ *ProjectPolicy, _ *OverrideSlot) { c.Subject.TargetBranch = "release" }},
		{"missing target", func(c *Current, _ *ProjectPolicy, s *OverrideSlot) {
			c.Subject.TargetBranch = ""
			s.Subject = c.Subject
		}},
		{"untrimmed target", func(c *Current, _ *ProjectPolicy, s *OverrideSlot) {
			c.Subject.TargetBranch = " main"
			s.Subject = c.Subject
		}},
		{"mixed hash format", func(c *Current, _ *ProjectPolicy, s *OverrideSlot) {
			c.Subject.Head = strings.Repeat("a", 64)
			s.Subject = c.Subject
		}},
		{"null hash", func(c *Current, _ *ProjectPolicy, s *OverrideSlot) {
			c.Subject.Head = strings.Repeat("0", 40)
			s.Subject = c.Subject
		}},
		{"stale project revision", func(c *Current, _ *ProjectPolicy, _ *OverrideSlot) { c.ProjectRevision++ }},
		{"stale override generation", func(c *Current, _ *ProjectPolicy, _ *OverrideSlot) { c.OverrideRevision++ }},
		{"stale registry generation", func(c *Current, _ *ProjectPolicy, _ *OverrideSlot) { c.RegistryRevision++ }},
		{"zero revision", func(c *Current, _ *ProjectPolicy, s *OverrideSlot) { c.OverrideRevision = 0; s.Revision = 0 }},
		{"contradictory absence", func(_ *Current, _ *ProjectPolicy, s *OverrideSlot) { s.State = OverrideAbsent }},
		{"missing baseline", func(_ *Current, _ *ProjectPolicy, s *OverrideSlot) { s.Graph.Nodes = s.Graph.Nodes[:1] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current, project, slot := policyFixture(t, 13)
			slot = securityOverride(t, slot, registry)
			tc.mutate(&current, &project, &slot)
			if got, err := Resolve(current, project, slot, registry); err == nil || got.Binding() != (PolicyBinding{}) {
				t.Fatalf("invalid policy accepted: %+v %v", got.Binding(), err)
			}
		})
	}
}

func TestPolicyBindingFencesABAAndDistinctNodes(t *testing.T) {
	current, project, absent := policyFixture(t, 13)
	registry := Registry{"security_audit"}
	active := securityOverride(t, absent, registry)
	active.Graph.Nodes = append(active.Graph.Nodes, Node{ID: "qa-other", Kind: IndependentQA})
	first, err := Resolve(current, project, active, registry)
	if err != nil {
		t.Fatal(err)
	}
	old, ok := first.BindingForNode("qa")
	other, otherOK := first.BindingForNode("qa-other")
	if !ok || !otherOK || old == other || old.Kind != other.Kind || !first.MatchesNodeBinding(old) {
		t.Fatal("distinct QA node binding missing")
	}
	wrongKind := old
	wrongKind.Kind = IndependentReview
	if first.MatchesNodeBinding(wrongKind) {
		t.Fatal("wrong check kind matched")
	}
	current.OverrideRevision++
	absent.Revision = current.OverrideRevision
	middle, err := Resolve(current, project, absent, registry)
	if err != nil || middle.MatchesNodeBinding(old) {
		t.Fatalf("removed override must fence old evidence: %v", err)
	}
	current.OverrideRevision++
	active.Revision = current.OverrideRevision
	last, err := Resolve(current, project, active, registry)
	if err != nil || last.Binding().GraphHash != first.Binding().GraphHash || last.MatchesNodeBinding(old) {
		t.Fatalf("same graph reintroduced must fence old evidence: %v", err)
	}
	current.RegistryRevision++
	active.RegistryRevision = current.RegistryRevision
	next, err := Resolve(current, project, active, registry)
	fresh, _ := last.BindingForNode("qa")
	if err != nil || next.MatchesNodeBinding(fresh) {
		t.Fatalf("registry revision must fence old evidence: %v", err)
	}
}

func TestPolicyBindingFencesTargetBranch(t *testing.T) {
	current, project, slot := policyFixture(t, 13)
	first, err := Resolve(current, project, slot, nil)
	if err != nil {
		t.Fatal(err)
	}
	old, ok := first.BindingForNode("qa")
	if !ok || !first.MatchesNodeBinding(old) {
		t.Fatal("missing initial QA binding")
	}
	current.Subject.TargetBranch = "release/stable"
	slot.Subject = current.Subject
	retargeted, err := Resolve(current, project, slot, nil)
	if err != nil || retargeted.Binding().GraphHash != first.Binding().GraphHash || retargeted.MatchesNodeBinding(old) {
		t.Fatalf("same-head/base retarget must fence old evidence: %v", err)
	}
}
