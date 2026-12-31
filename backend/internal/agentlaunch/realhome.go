package agentlaunch

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
)

var errQAHomeNotIsolated = errors.New("refusing QA Preview daemon startup: isolated HOME evidence is absent or mismatched")

// RealUserHome resolves the OS account's home from the user database (getpwuid)
// rather than the environment, so a daemon started with a foreign HOME cannot
// pass the mistake on: every value derived from this one describes the real
// account even when $HOME already points at another session's sandbox
// (issue #248). Empty when the platform cannot resolve the account, which
// leaves every caller's environment untouched.
func RealUserHome() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	home := strings.TrimSpace(u.HomeDir)
	if home == "" || !filepath.IsAbs(home) {
		return ""
	}
	return home
}

// RepairForeignHome replaces this process's HOME with RealUserHome when the two
// disagree, unless the existing QA Preview launch contract proves HOME is an
// isolated directory. A no-op when the real home cannot be resolved, except
// that QA Preview fails closed without that identity evidence.
func RepairForeignHome() (previous string, repaired bool, err error) {
	accountHome := RealUserHome()
	current, _ := os.LookupEnv("HOME")
	qaHome, _ := os.LookupEnv("AO_QA_PREVIEW_HOME")
	shouldRepair, err := shouldRepairForeignHome(current, qaHome, accountHome)
	if err != nil {
		return "", false, err
	}
	if !shouldRepair {
		return "", false, nil
	}
	if err := os.Setenv("HOME", accountHome); err != nil {
		return "", false, fmt.Errorf("repair daemon HOME: %w", err)
	}
	return current, true, nil
}

func shouldRepairForeignHome(currentHome, qaHome, accountHome string) (bool, error) {
	if qaHome != "" {
		// The marker is only a claim; the effective and account homes are
		// independently resolved and compared before allowing the override.
		if !qaPreviewHomeIsolated(currentHome, accountHome, qaHome) {
			return false, errQAHomeNotIsolated
		}
		return false, nil
	}
	if accountHome == "" || strings.TrimSpace(currentHome) == accountHome {
		return false, nil
	}
	return true, nil
}

func qaPreviewHomeIsolated(effectiveHome, accountHome, explicitHome string) bool {
	if !filepath.IsAbs(effectiveHome) || !filepath.IsAbs(accountHome) || !filepath.IsAbs(explicitHome) {
		return false
	}
	isolated, err := filepath.EvalSymlinks(explicitHome)
	if err != nil {
		return false
	}
	effective, err := filepath.EvalSymlinks(effectiveHome)
	if err != nil || effective != isolated {
		return false
	}
	account, err := filepath.EvalSymlinks(accountHome)
	if err != nil {
		return false
	}
	info, err := os.Stat(isolated)
	if err != nil || !info.IsDir() {
		return false
	}
	return pathIsOutside(account, isolated) && pathIsOutside(isolated, account)
}

func pathIsOutside(base, target string) bool {
	relative, err := filepath.Rel(base, target)
	if err != nil || relative == "." || filepath.IsAbs(relative) {
		return false
	}
	return relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// StampSessionHome pins the environment's HOME to the OS account's real home
// unless it already carries one, so a session can never inherit a HOME from
// whatever process happened to launch it. The tmux server keeps the HOME of the
// daemon that started it and panes only export what this map carries, so the
// stamp must not trust even a repaired daemon process (issue #248). An explicit
// project value wins; case-insensitive so a Windows value under a different
// case is neither overridden nor duplicated.
func StampSessionHome(env map[string]string) {
	if env == nil || hasEnvKey(env, "HOME") {
		return
	}
	if home := RealUserHome(); home != "" {
		env["HOME"] = home
	}
}

func hasEnvKey(env map[string]string, key string) bool {
	for existing := range env {
		if strings.EqualFold(existing, key) {
			return true
		}
	}
	return false
}
