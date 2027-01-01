package agentlaunch

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync/atomic"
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

// Only daemon startup can pin a Preview home. Never infer it from a
// session's mutable environment when preparing a child (#248).
var previewHome atomic.Pointer[string]

const previewProfile = "superao-qa-preview"

// Match the packaged and development paths set by frontend/src/main.ts.
// Either profile path still identifies a Preview if its marker was lost.
func isPreviewPath(path string) bool {
	dir := filepath.Dir(path)
	if filepath.Base(dir) == "dev" {
		dir = filepath.Dir(dir)
	}
	return filepath.Base(dir) == previewProfile && filepath.Base(filepath.Dir(dir)) == ".ao"
}

func previewPathsMatch(home, data, run string) bool {
	root := filepath.Join(home, ".ao", previewProfile)
	dir := filepath.Dir(data)
	if dir != root && dir != filepath.Join(root, "dev") {
		return false
	}
	if data != filepath.Join(dir, "data") || run != filepath.Join(dir, "running.json") {
		return false
	}
	// The profile can be absent on cold start. Reject existing redirects
	// before config or discovery can follow them into another profile.
	for _, path := range []string{filepath.Join(home, ".ao"), root, dir, data, run} {
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return false
		}
	}
	return true
}

// RepairForeignHome replaces this process's HOME with RealUserHome when the two
// disagree, unless the existing QA Preview launch contract proves HOME is an
// isolated directory. A no-op when the real home cannot be resolved, except
// that QA Preview fails closed without that identity evidence.
func RepairForeignHome() (previous string, repaired bool, err error) {
	previewHome.Store(nil)
	accountHome := RealUserHome()
	current, _ := os.LookupEnv("HOME")
	qaHome, _ := os.LookupEnv("AO_QA_PREVIEW_HOME")
	data, run := os.Getenv("AO_DATA_DIR"), os.Getenv("AO_RUN_FILE")
	if qaHome == "" && (isPreviewPath(data) || isPreviewPath(run)) {
		return "", false, errQAHomeNotIsolated
	}
	shouldRepair, err := shouldRepairForeignHome(current, qaHome, accountHome)
	if err != nil {
		return "", false, err
	}
	if qaHome != "" {
		if !previewPathsMatch(current, data, run) {
			return "", false, errQAHomeNotIsolated
		}
		previewHome.Store(&current)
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
	if relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return false
	}

	// Lexically different paths can refer to the same directory on a
	// case-insensitive volume (including macOS). Compare actual directory
	// identities along the entire target ancestry before accepting it.
	baseInfo, err := os.Stat(base)
	if err != nil || !baseInfo.IsDir() {
		return false
	}
	for path := target; ; path = filepath.Dir(path) {
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() || os.SameFile(baseInfo, info) {
			return false
		}
		if filepath.Dir(path) == path {
			return true
		}
	}
}

// StampSessionHome pins the validated Preview HOME even over project values.
// Ordinary sessions keep explicit values (case-insensitive for Windows) and
// otherwise use the account home, never a foreign daemon environment (#248).
func StampSessionHome(env map[string]string) {
	if env == nil {
		return
	}
	if home := previewHome.Load(); home != nil {
		for k := range env {
			if strings.EqualFold(k, "HOME") {
				delete(env, k)
			}
		}
		env["HOME"] = *home
		return
	}
	if hasEnvKey(env, "HOME") {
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
