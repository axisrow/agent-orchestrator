package scheduler

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
)

func bootRequest() BootRequest {
	return BootRequest{
		SID: "S-1-5-21-11-22-33-1001", StandardUserVerified: true,
		Home: `C:\Users\AO Worker`, Executable: `C:\Program Files\AO\ao.exe`,
		Path: `C:\Windows\System32;C:\Program Files\Git\cmd`, Port: 3012,
	}
}

func TestPlanBootOptInAndIsolation(t *testing.T) {
	for _, key := range []string{"HOME", "PATH", "AO_DATA_DIR", "AO_RUN_FILE", "AO_PORT", "AO_TELEMETRY_TOKEN", "GITHUB_TOKEN"} {
		t.Setenv(key, "interactive-only")
	}
	var queried string
	probe := func(_ context.Context, name string) (bool, error) {
		queried = name
		return true, nil
	}
	if plan, err := PlanBoot(t.Context(), nil, probe); plan != nil || err != nil || queried != "" {
		t.Fatalf("ordinary use probed %q or returned %v, %v", queried, plan, err)
	}
	req := bootRequest()
	build := func() *BootPlan {
		t.Helper()
		p, err := PlanBoot(t.Context(), &req, probe)
		if err != nil || p == nil || queried != p.Name || !strings.HasPrefix(p.Name, "agent-orchestrator-serve-boot-") {
			t.Fatalf("probe %q, plan %+v, error %v", queried, p, err)
		}
		return p
	}
	p := build()
	if p.Trigger != "BootTrigger" || p.UserID != req.SID || p.LogonType != "S4U" || p.RunLevel != "LeastPrivilege" ||
		p.MultipleInstancesPolicy != "IgnoreNew" || p.ExecutionTimeLimit != "PT0S" || p.RestartInterval != "PT1M" || p.RestartCount != 3 {
		t.Fatalf("unexpected scheduler settings: %+v", p)
	}
	data := `C:\Users\AO Worker\.ao\boot\S-1-5-21-11-22-33-1001`
	if !slices.Equal(p.Args, []string{req.Executable, "serve", "--foreground", "--port", "3012"}) ||
		!maps.Equal(p.Env, map[string]string{"HOME": req.Home, "PATH": req.Path, "AO_PORT": "3012", "AO_DATA_DIR": data, "AO_RUN_FILE": data + `\running.json`}) {
		t.Fatalf("unexpected launch: %+v", p)
	}
	req.Port++
	if build().Name != p.Name {
		t.Fatal("port change permitted a duplicate supervisor")
	}
	req.SID = "S-1-5-21-11-22-33-1002"
	other := build()
	if other.Name == p.Name || other.Env["AO_RUN_FILE"] == p.Env["AO_RUN_FILE"] || other.Env["AO_DATA_DIR"] == data {
		t.Fatal("accounts share a task or state")
	}
}

func TestPlanBootRejectsUnsafeInputBeforeLookup(t *testing.T) {
	for label, change := range map[string]func(*BootRequest){
		"unverified":    func(r *BootRequest) { r.StandardUserVerified = false },
		"system":        func(r *BootRequest) { r.SID = "S-1-5-18" },
		"administrator": func(r *BootRequest) { r.SID = "S-1-5-21-11-22-33-500" },
		"alias":         func(r *BootRequest) { r.SID = "S-1-5-21-11-22-33-01001" },
		"injected":      func(r *BootRequest) { r.Executable += "\" --extra\r\n" },
		"relative":      func(r *BootRequest) { r.Home = `C:\Users\..\Other` },
		"ambient":       func(r *BootRequest) { r.Path = "%PATH%" },
		"implicit cwd":  func(r *BootRequest) { r.Path += ";" },
		"network":       func(r *BootRequest) { r.Path = `\\host\share` },
		"default port":  func(r *BootRequest) { r.Port = 0 },
		"overflow":      func(r *BootRequest) { r.Port = 65536 },
	} {
		t.Run(label, func(t *testing.T) {
			req := bootRequest()
			change(&req)
			p, err := PlanBoot(t.Context(), &req, func(context.Context, string) (bool, error) {
				t.Fatal("unexpected lookup")
				return true, nil
			})
			if p != nil || err == nil {
				t.Fatalf("got %+v, %v", p, err)
			}
		})
	}
}

func TestLocalPathDriveLetter(t *testing.T) {
	for _, drive := range "AZaz" {
		if !localPath(string(drive) + `:\Tools`) {
			t.Errorf("rejected valid drive %q", drive)
		}
	}
	for _, drive := range "@[`{" {
		if localPath(string(drive) + `:\Tools`) {
			t.Errorf("accepted invalid drive %q", drive)
		}
	}
}

func TestPlanBootPreservesForeignOrUnknownTask(t *testing.T) {
	req := bootRequest()
	if p, err := PlanBoot(t.Context(), &req, nil); p != nil || err == nil {
		t.Fatalf("missing task probe returned %+v, %v", p, err)
	}
	denied := errors.New("access denied")
	for _, lookupErr := range []error{nil, denied} {
		p, err := PlanBoot(t.Context(), &req, func(context.Context, string) (bool, error) {
			return lookupErr != nil, lookupErr
		})
		if p != nil || err == nil || !strings.Contains(err.Error(), "agent-orchestrator-serve-boot-") || (lookupErr != nil && !errors.Is(err, denied)) {
			t.Fatalf("got %+v, %v", p, err)
		}
	}
}
