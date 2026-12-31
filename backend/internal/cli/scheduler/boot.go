// Package scheduler plans Windows Task Scheduler supervision without registering tasks.
package scheduler

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"
)

// BootRequest is only for an explicitly authorized unattended installation.
// A future Windows preflight must resolve the account SID, check group membership
// and ACLs, verify the profile and tool paths, and positively confirm task absence.
// An unreadable task is never evidence of absence (upstream #13410).
type BootRequest struct {
	SID                    string
	StandardUserVerified   bool
	Home, Executable, Path string
	Port                   int
}

// BootPlan keeps the daemon argv and wrapper environment separate from scheduler
// settings. No value is a shell command. S4U cannot use network or encrypted
// files, so real installations still need a capability check under this identity.
type BootPlan struct {
	Name, Trigger, UserID, LogonType, RunLevel                   string
	MultipleInstancesPolicy, ExecutionTimeLimit, RestartInterval string
	RestartCount                                                 int
	Args                                                         []string
	Env                                                          map[string]string
}

// PlanBoot returns no plan for ordinary per-user operation. The upstream
// LogonTrigger/InteractiveToken task belongs to a separate namespace.
// Only probe the proposed task name, never replace an existing registration.
func PlanBoot(ctx context.Context, req *BootRequest, taskAbsent func(context.Context, string) (bool, error)) (*BootPlan, error) {
	if req == nil {
		return nil, nil
	}
	if !req.StandardUserVerified || !accountSID(req.SID) {
		return nil, fmt.Errorf("boot supervision requires a verified standard user SID")
	}
	if req.Port < 1 || req.Port > 65535 {
		return nil, fmt.Errorf("boot supervision requires an explicit port in 1-65535")
	}
	if !localPath(req.Home) || !localPath(req.Executable) || !strings.HasSuffix(strings.ToLower(req.Executable), `\ao.exe`) {
		return nil, fmt.Errorf("boot supervision requires a local profile and absolute ao.exe path")
	}
	for dir := range strings.SplitSeq(req.Path, ";") {
		if !localPath(dir) {
			return nil, fmt.Errorf("boot PATH requires explicit local directories")
		}
	}

	// One boot instance per account. A port change must not create another
	// supervisor over the same state. Keep the upstream service name prefix.
	sum := sha256.Sum256([]byte(req.SID))
	name := fmt.Sprintf("agent-orchestrator-serve-boot-%x", sum[:8])
	if taskAbsent == nil {
		return nil, fmt.Errorf("cannot verify scheduled task %s", name)
	}
	absent, err := taskAbsent(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("cannot verify scheduled task %s: %w", name, err)
	}
	if !absent {
		return nil, fmt.Errorf("scheduled task %s already exists, leaving it untouched", name)
	}
	port := strconv.Itoa(req.Port)
	data := req.Home + `\.ao\boot\` + req.SID
	return &BootPlan{
		Name: name, Trigger: "BootTrigger", UserID: req.SID, LogonType: "S4U", RunLevel: "LeastPrivilege",
		MultipleInstancesPolicy: "IgnoreNew", ExecutionTimeLimit: "PT0S", RestartInterval: "PT1M", RestartCount: 3,
		Args: []string{req.Executable, "serve", "--foreground", "--port", port},
		Env: map[string]string{
			"HOME": req.Home, "PATH": req.Path, "AO_PORT": port,
			"AO_DATA_DIR": data, "AO_RUN_FILE": data + `\running.json`,
		},
	}, nil
}

// Accept canonical local/domain account SIDs only. Exclude built-in accounts,
// including RID 500 even if Administrator was renamed. Syntax cannot prove role.
func accountSID(sid string) bool {
	tail, ok := strings.CutPrefix(sid, "S-1-5-21-")
	parts := strings.Split(tail, "-")
	if !ok || len(parts) != 4 {
		return false
	}
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 32)
		if err != nil || strconv.FormatUint(n, 10) != part || (i == 3 && n < 1000) {
			return false
		}
	}
	return true
}

// Require drive-rooted paths with no relative segments or wrapper expansion.
func localPath(path string) bool {
	if len(path) < 4 || path[1:3] != `:\` {
		return false
	}
	drive := path[0]
	if !(drive >= 'A' && drive <= 'Z' || drive >= 'a' && drive <= 'z') {
		return false
	}
	if strings.ContainsAny(path[3:], "\x00\r\n\t\"%!:;/<>|?*") {
		return false
	}
	for part := range strings.SplitSeq(path[3:], `\`) {
		if part == "" || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return false
		}
	}
	return true
}
