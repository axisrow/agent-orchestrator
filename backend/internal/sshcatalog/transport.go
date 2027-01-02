package sshcatalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/aoagents/agent-orchestrator/backend/internal/process"
)

const snapshotLimit = 1 << 20
const sshTimeout = 12 * time.Second

type commandRunner func(context.Context, string, []string, []string) ([]byte, error)

// NewLocalSnapshotVerifier mirrors the existing Electron local-Docker SSH
// invocation, and uses the existing host-side ao remote-host snapshot command.
// The daemon's own already-authorized agent is required; no account or key
// transfer is attempted. The same existing fixed nonlocal pilot wrappers are selected by validated profile.
func NewLocalSnapshotVerifier() Verify {
	home, _ := os.UserHomeDir()
	return localSnapshotVerifier(runtime.GOOS, home, os.Getenv("SSH_AUTH_SOCK"), runBounded)
}

func localSnapshotVerifier(goos, home, agent string, run commandRunner) Verify {
	return func(ctx context.Context, target Target, expected string) (Identity, error) {
		if (goos != "darwin" && goos != "linux") || !validTarget(target) || !filepath.IsAbs(home) || strings.ContainsAny(home, "\"\\\r\n") || !filepath.IsAbs(agent) || run == nil || (expected != "" && !hostIDPattern.MatchString(expected)) {
			return Identity{}, ErrUnverified
		}
		ctx, cancel := context.WithTimeout(ctx, sshTimeout)
		defer cancel()
		if ctx.Err() != nil {
			return Identity{}, ErrUnverified
		}
		knownHosts := filepath.Join(home, ".ssh", "known_hosts")
		env := []string{"HOME=" + home, "SSH_AUTH_SOCK=" + agent, "PATH=/usr/bin:/bin"}
		address := target.Host
		if target.Port != 22 {
			address = "[" + target.Host + "]:" + strconv.Itoa(target.Port)
		}
		if _, err := run(ctx, "/usr/bin/ssh-keygen", []string{"-F", address, "-f", knownHosts}, env); err != nil || ctx.Err() != nil {
			return Identity{}, ErrUnverified
		}
		remote := "ao remote-host snapshot"
		switch target.Profile {
		case "pilot":
			remote = "~/.local/bin/superao-qa remote-host snapshot"
		case "windows-pilot":
			remote = `cmd.exe /d /c call "%USERPROFILE%\.local\bin\superao-qa.cmd" remote-host snapshot`
		}
		if expected != "" && target.Profile == "" {
			remote += " --expect-host " + expected
		} // Local wrapper supports the validated UUID. Fixed pilot wrappers must remain literal; parseSnapshotIdentity checks it locally.
		args := []string{"-F", "/dev/null", "-T", "-n", "-a", "-x",
			"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "UpdateHostKeys=no",
			"-o", `UserKnownHostsFile="` + knownHosts + `"`, "-o", "GlobalKnownHostsFile=/dev/null", "-o", "IdentityFile=none",
			"-o", "PreferredAuthentications=publickey", "-o", "ClearAllForwardings=yes", "-o", "ConnectTimeout=5",
			"-o", "VerifyHostKeyDNS=no", "-o", "PermitLocalCommand=no", "-o", "ProxyCommand=none", "-o", "ProxyJump=none",
			"-p", strconv.Itoa(target.Port), "-l", target.User, target.Host, remote}
		out, err := run(ctx, "/usr/bin/ssh", args, env)
		if err != nil || ctx.Err() != nil {
			return Identity{}, ErrUnverified
		}
		return parseSnapshotIdentity(out, expected)
	}
}

func runBounded(ctx context.Context, path string, args, env []string) ([]byte, error) {
	cmd := process.CommandContext(ctx, path, args...)
	cmd.Env = env
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second
	out := &boundedOutput{}
	cmd.Stdout = out
	if err := cmd.Run(); err != nil || out.overflow {
		return nil, ErrUnverified
	}
	return out.buf.Bytes(), nil
}

type boundedOutput struct {
	buf      bytes.Buffer
	overflow bool
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	if len(p) > snapshotLimit-b.buf.Len() {
		b.overflow = true
		return 0, errors.New("SSH snapshot output limit exceeded")
	}
	return b.buf.Write(p)
}

// parseSnapshotIdentity validates the existing snapshot envelope, just as the
// Desktop verifiedSnapshot does, and returns only identity and the safe
// read-only project/session projection. It never returns endpoint/task/manual
// data or retains arbitrary remote payload in the catalog.
func parseSnapshotIdentity(raw []byte, expected string) (Identity, error) {
	if len(raw) > snapshotLimit {
		return Identity{}, ErrUnverified
	}
	var snapshot struct {
		HostID     string            `json:"hostId"`
		APIVersion int               `json:"apiVersion"`
		OSFamily   json.RawMessage   `json:"osFamily"`
		Projects   []ProjectSummary  `json:"projects"`
		Sessions   []json.RawMessage `json:"sessions"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if dec.Decode(&snapshot) != nil || dec.Decode(new(any)) != io.EOF || !hostIDPattern.MatchString(snapshot.HostID) || snapshot.APIVersion != 1 || (expected != "" && snapshot.HostID != expected) || snapshot.Projects == nil || snapshot.Sessions == nil {
		return Identity{}, ErrUnverified
	}
	projectIDs := make(map[string]bool, len(snapshot.Projects))
	for _, p := range snapshot.Projects {
		if !snapshotField(p.ID) || !snapshotField(p.Name) || projectIDs[p.ID] {
			return Identity{}, ErrUnverified
		}
		projectIDs[p.ID] = true
	}
	sessions := make([]SessionSummary, 0, len(snapshot.Sessions))
	sessionIDs := make(map[string]bool, len(snapshot.Sessions))
	for _, raw := range snapshot.Sessions {
		var row struct {
			ID        string `json:"id"`
			ProjectID string `json:"projectId"`
		}
		if json.Unmarshal(raw, &row) != nil || !snapshotField(row.ID) || !snapshotField(row.ProjectID) || sessionIDs[row.ID] {
			return Identity{}, ErrUnverified
		}
		sessionIDs[row.ID] = true
		sessions = append(sessions, SessionSummary{ID: row.ID, ProjectID: row.ProjectID, SessionState: ProjectSessionState(raw)})
	}
	var family string
	if json.Unmarshal(snapshot.OSFamily, &family) != nil || (family != "unix" && family != "windows") {
		family = ""
	}
	return Identity{HostID: snapshot.HostID, APIVersion: snapshot.APIVersion, OSFamily: family, Projection: &SnapshotProjection{Projects: snapshot.Projects, Sessions: sessions}}, nil
}
func snapshotField(s string) bool {
	if strings.TrimSpace(s) == "" || len(s) > 512 {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}
