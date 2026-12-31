package agentlaunch

import (
	"os"
	"path/filepath"
	"testing"
)

// The foreign sandbox spelling from issue #248: a daemon restarted from a
// shell that pointed HOME at another session's per-session directory.
const foreignSandboxHome = "/private/tmp/ao228-home"

func TestRealUserHome_IgnoresEnvironment(t *testing.T) {
	t.Setenv("HOME", foreignSandboxHome)
	home := RealUserHome()
	if home == "" {
		t.Skip("platform cannot resolve the account home (pure-Go user database)")
	}
	if home == foreignSandboxHome {
		t.Fatalf("RealUserHome returned the environment value %q; it must come from the user database", home)
	}
	if !filepath.IsAbs(home) {
		t.Fatalf("RealUserHome = %q, want an absolute path", home)
	}
}

func TestRepairForeignHome_ResetsForeignSandbox(t *testing.T) {
	if RealUserHome() == "" {
		t.Skip("platform cannot resolve the account home (pure-Go user database)")
	}
	t.Setenv("HOME", foreignSandboxHome)
	t.Setenv("AO_QA_PREVIEW_HOME", "")
	previous, repaired, err := RepairForeignHome()
	if err != nil {
		t.Fatal(err)
	}
	if !repaired {
		t.Fatalf("RepairForeignHome reported no repair for HOME=%q", foreignSandboxHome)
	}
	if previous != foreignSandboxHome {
		t.Fatalf("previous HOME = %q, want %q", previous, foreignSandboxHome)
	}
	if current := os.Getenv("HOME"); current == foreignSandboxHome {
		t.Fatalf("process HOME still %q after repair", current)
	}
}

func TestRepairForeignHome_KeepsAccountHome(t *testing.T) {
	accountHome := RealUserHome()
	if accountHome == "" {
		t.Skip("platform cannot resolve the account home (pure-Go user database)")
	}
	t.Setenv("HOME", accountHome)
	t.Setenv("AO_QA_PREVIEW_HOME", "")
	if _, repaired, err := RepairForeignHome(); err != nil {
		t.Fatal(err)
	} else if repaired {
		t.Fatalf("RepairForeignHome repaired a HOME already at the account home %q", accountHome)
	}
}

func TestRepairForeignHome_FillsMissingHome(t *testing.T) {
	if RealUserHome() == "" {
		t.Skip("platform cannot resolve the account home (pure-Go user database)")
	}
	t.Setenv("HOME", "")
	t.Setenv("AO_QA_PREVIEW_HOME", "")
	previous, repaired, err := RepairForeignHome()
	if err != nil {
		t.Fatal(err)
	}
	if !repaired {
		t.Fatal("RepairForeignHome did not fill an absent HOME")
	}
	if previous != "" {
		t.Fatalf("previous HOME = %q, want empty for an absent variable", previous)
	}
	if os.Getenv("HOME") != RealUserHome() {
		t.Fatalf("process HOME = %q, want %q", os.Getenv("HOME"), RealUserHome())
	}
}

func TestShouldRepairForeignHomeRequiresIsolatedQAIdentity(t *testing.T) {
	root := t.TempDir()
	account := filepath.Join(root, "account")
	qa := filepath.Join(root, "qa")
	nested := filepath.Join(account, "nested")
	for _, dir := range []string{account, qa, nested} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(root, "account-alias")
	if err := os.Symlink(account, alias); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name, current, explicit, account string
		wantRepair                       bool
		wantErr                          bool
	}{
		{name: "valid isolated preview", current: qa, explicit: qa, account: account},
		{name: "ordinary foreign HOME keeps the #248 repair", current: qa, account: account, wantRepair: true},
		{name: "preview marker does not match HOME", current: account, explicit: qa, account: account, wantErr: true},
		{name: "malformed preview marker fails closed", current: qa, explicit: " ", account: account, wantErr: true},
		{name: "nested preview home fails closed", current: nested, explicit: nested, account: account, wantErr: true},
		{name: "symlink alias fails closed", current: alias, explicit: alias, account: account, wantErr: true},
		{name: "missing OS identity home fails closed", current: qa, explicit: qa, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repair, err := shouldRepairForeignHome(tt.current, tt.explicit, tt.account)
			if (err != nil) != tt.wantErr || repair != tt.wantRepair {
				t.Fatalf("shouldRepairForeignHome() = (%t, %v), want repair=%t error=%t", repair, err, tt.wantRepair, tt.wantErr)
			}
		})
	}
}

func TestStampSessionHome(t *testing.T) {
	accountHome := RealUserHome()
	env := map[string]string{"AO_SESSION_ID": "s-1"}
	StampSessionHome(env)
	if accountHome != "" && env["HOME"] != accountHome {
		t.Fatalf("stamped HOME = %q, want the account home %q", env["HOME"], accountHome)
	}

	env = map[string]string{"HOME": "/proj/home"}
	StampSessionHome(env)
	if env["HOME"] != "/proj/home" {
		t.Fatalf("explicit project HOME = %q, want it preserved", env["HOME"])
	}

	// A Windows-style differently-cased key must not be overridden or duplicated.
	env = map[string]string{"home": "/proj/home"}
	StampSessionHome(env)
	homeKeys := make([]string, 0, 2)
	for key := range env {
		if key == "HOME" || key == "home" {
			homeKeys = append(homeKeys, key)
		}
	}
	if len(homeKeys) != 1 || env["home"] != "/proj/home" {
		t.Fatalf("differently-cased HOME handling = %#v, want the single explicit value", env)
	}

	StampSessionHome(nil) // must not panic
}
