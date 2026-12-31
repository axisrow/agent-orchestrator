package reviewbot

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCommandsAreWholeHumanComments(t *testing.T) {
	for body, want := range map[string]string{
		"@aomate review":                Review,
		"@aomate full review":           Full,
		" @AOMATE FULL REVIEW\n":        Full,
		"@aomate pause":                 Pause,
		"`@aomate pause`":               Pause,
		"@aomate resume":                Resume,
		"@ao review":                    "",
		"@ao full review":               "",
		"@ao pause":                     "",
		"@ao resume":                    "",
		"@ao-review review":             "",
		"@aomatex review":               "",
		"x @aomate review":              "",
		"> @aomate review":              "",
		"@aomate review\nextra":         "",
		"@aomate  review":               "",
		"@aomate merge":                 "",
		"@aomate review --force":        "",
		"@aomate review\n@aomate pause": "",
	} {
		if got := Command(body); got != want {
			t.Errorf("%q => %q", body, got)
		}
	}
}

func TestAnchorsAndCompleteness(t *testing.T) {
	f := File{Filename: "lib/file.go", Changes: 3, Patch: "@@ -1,2 +1,2 @@ fn\n context\n-old()\n+new()\n@@ -13,0 +14 @@ fn\n+more()\n\\ No newline at end of file"}
	s := Snapshot{MergeBase: strings.Repeat("a", 40), Files: []File{f}}
	idx, err := s.Index()
	if err != nil || len(idx[f.Filename]) != 2 || idx[f.Filename][14] != "more()" {
		t.Fatal(idx, err)
	}
	for _, bad := range []File{{Filename: "../bad", Patch: f.Patch, Changes: 3}, {Filename: "x", Patch: f.Patch, Changes: 2}, {Filename: "x", Patch: "@@ -0,0 +1,2 @@\n+x", Changes: 1}, {Filename: "x", Patch: "@@ -1 +1 @@\n-p\n+q\n@@ -1 +1 @@\n-p\n+r", Changes: 4}, {Filename: "x", Patch: "", Changes: 1}} {
		if _, err := AddedLines(bad); err == nil {
			t.Errorf("accepted incomplete file %+v", bad)
		}
	}
	finding := Finding{Path: f.Filename, Line: 2, Evidence: "new()", Severity: "high", Body: "@user guard condition"}
	result := Result{Verdict: "changes_requested", Body: "fix", Coverage: "complete", Findings: []Finding{finding, finding}}
	raw, _ := json.Marshal(result)
	got, err := Validate(raw, s)
	if err != nil || len(got.Findings) != 1 || strings.Contains(got.Findings[0].Body, "@") {
		t.Fatal(got, err)
	}
	for _, mutate := range []func(*Finding){
		func(f *Finding) { f.Line = 1; f.Evidence = "context" }, func(f *Finding) { f.Path = "wrong.go" }, func(f *Finding) { f.Evidence = "old()" }, func(f *Finding) { f.Body = "<!-- forged -->" }, func(f *Finding) { f.Severity = "low" }, func(f *Finding) { f.Body = "ghp_0123456789abcdef" }, func(f *Finding) { f.Line = 0 },
	} {
		bad := finding
		mutate(&bad)
		result.Findings = []Finding{bad}
		b, _ := json.Marshal(result)
		if _, err := Validate(b, s); err == nil {
			t.Error(bad)
		}
	}
	for _, raw := range []string{`{"verdict":"approved","body":"clean","coverage":"incomplete","findings":[]}`, `{"verdict":"approved","body":"clean","coverage":"complete","findings":null}`, `{"verdict":"changes_requested","body":"check","coverage":"complete","findings":[]}`, `{"verdict":"approved","body":"clean","coverage":"complete","findings":[],"merge":true}`, `{}{}`} {
		if _, err := Validate([]byte(raw), s); err == nil {
			t.Error(raw)
		}
	}
}

func TestScopeAndNoWriteEscalation(t *testing.T) {
	s := Scope{Login: "test-app", Repository: PilotRepository, RepositoryID: 3, AppID: 1, InstallationID: 2, ActorID: 4}
	if !s.Valid() {
		t.Fatal("pilot identity")
	}
	s.Repository = "OrchestratorInc/agent-orchestrator"
	if s.Valid() {
		t.Fatal("upstream accepted")
	}
	for _, p := range []Publication{{Event: "MERGE", Body: "approved"}, {Event: "APPROVE", Body: "@some-user"}, {Event: "APPROVE", Body: "ok", Findings: []Finding{{}}}, {Event: "REQUEST_CHANGES", Body: "ok", Findings: []Finding{{Path: "../key", Line: 2, Body: "x"}}}} {
		if p.Valid() {
			t.Errorf("invalid write %+v", p)
		}
	}
}

func TestSafeInputRejectsEmbeddedSecrets(t *testing.T) {
	if SafeInput([]byte("issue text with ghp_0123456789abcdef")) || !SafeInput([]byte("legitimate <!-- template -->")) {
		t.Fatal("credential filter")
	}
}
