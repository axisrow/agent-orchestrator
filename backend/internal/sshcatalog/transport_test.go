package sshcatalog

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func snapshotJSON(id string) []byte {
	return []byte(`{"hostId":"` + id + `","apiVersion":1,"projects":[{"id":"p","name":"Fixture"}],"sessions":[{"id":"s","projectId":"p","manual":{"worker":"s"}}],"endpointAgent":"claude-code"}`)
}

type invocation struct {
	path      string
	args, env []string
}

func TestLocalSnapshotExactInvocation(t *testing.T) {
	var calls []invocation
	runner := func(_ context.Context, path string, args, env []string) ([]byte, error) {
		calls = append(calls, invocation{path, slices.Clone(args), slices.Clone(env)})
		return snapshotJSON(one), nil
	}
	v := localSnapshotVerifier("linux", "/fixture/home path", "/fixture/agent", runner)
	for _, expected := range []string{"", one} {
		if id, err := v(context.Background(), local, expected); err != nil || (id.HostID != one || id.APIVersion != 1 || id.Projection == nil) {
			t.Fatalf("verify: %v", err)
		}
	}
	if len(calls) != 4 {
		t.Fatalf("expected two checks and two SSH invocations, got %d", len(calls))
	}
	wantEnv := []string{"HOME=/fixture/home path", "SSH_AUTH_SOCK=/fixture/agent", "PATH=/usr/bin:/bin"}
	wantKeygen := []string{"-F", "[127.0.0.1]:17843", "-f", "/fixture/home path/.ssh/known_hosts"}
	wantSSH := []string{"-F", "/dev/null", "-T", "-n", "-a", "-x", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "UpdateHostKeys=no", "-o", `UserKnownHostsFile="/fixture/home path/.ssh/known_hosts"`, "-o", "GlobalKnownHostsFile=/dev/null", "-o", "IdentityFile=none", "-o", "PreferredAuthentications=publickey", "-o", "ClearAllForwardings=yes", "-o", "ConnectTimeout=5", "-o", "VerifyHostKeyDNS=no", "-o", "PermitLocalCommand=no", "-o", "ProxyCommand=none", "-o", "ProxyJump=none", "-p", "17843", "-l", "fixture", "127.0.0.1", "ao remote-host snapshot"}
	for _, i := range []int{0, 2} {
		if calls[i].path != "/usr/bin/ssh-keygen" || !reflect.DeepEqual(calls[i].args, wantKeygen) || !reflect.DeepEqual(calls[i].env, wantEnv) {
			t.Fatalf("incorrect trust preflight: %+v", calls[i])
		}
	}
	if calls[1].path != "/usr/bin/ssh" || !reflect.DeepEqual(calls[1].args, wantSSH) || !reflect.DeepEqual(calls[1].env, wantEnv) {
		t.Fatal("wrong fixed read-only command/options")
	}
	wantSSH[len(wantSSH)-1] += " --expect-host " + one
	if calls[3].path != "/usr/bin/ssh" || !reflect.DeepEqual(calls[3].args, wantSSH) {
		t.Fatal("pinned host not passed to remote snapshot")
	}
}

func TestVerifierFailsClosedBeforeSSH(t *testing.T) {
	never := func(context.Context, string, []string, []string) ([]byte, error) {
		t.Fatal("unsafe request invoked executable")
		return nil, nil
	}
	for _, tc := range []struct {
		goos, home, agent string
		target            Target
		expected          string
	}{
		{"windows", "/fixture", "/agent", local, ""}, {"linux", "/fixture", "", local, ""}, {"linux", "relative", "/agent", local, ""}, {"linux", "/fixture\"bad", "/agent", local, ""}, {"linux", "/fixture", "/agent", Target{Host: other.Host, Port: other.Port, User: other.User}, ""}, {"linux", "/fixture", "/agent", local, "h_bad;cmd"}, {"linux", "/fixture", "/agent", Target{"127.0.0.1", 22, "-x", ""}, ""},
	} {
		if _, err := localSnapshotVerifier(tc.goos, tc.home, tc.agent, never)(context.Background(), tc.target, tc.expected); !errors.Is(err, ErrUnverified) {
			t.Fatal("unsafe input accepted")
		}
	}
	calls := 0
	v := localSnapshotVerifier("linux", "/fixture", "/agent", func(_ context.Context, path string, _, _ []string) ([]byte, error) {
		calls++
		if path != "/usr/bin/ssh-keygen" {
			t.Fatal("SSH after missing trust")
		}
		return nil, errors.New("synthetic stderr")
	})
	if _, err := v(context.Background(), local, ""); !errors.Is(err, ErrUnverified) || strings.Contains(err.Error(), "stderr") || calls != 1 {
		t.Fatal("trust failure leaked or retried")
	}
}

func TestSnapshotRefusalAndOutputBound(t *testing.T) {
	for _, raw := range [][]byte{snapshotJSON(two), []byte(`{"hostId":"` + one + `","apiVersion":2,"projects":[],"sessions":[]}`), []byte(`{"hostId":"` + one + `","apiVersion":1,"projects":[]}`), []byte(`{"hostId":"` + one + `","apiVersion":1,"projects":[{"id":"p","name":"bad\nname"}],"sessions":[]}`), append(snapshotJSON(one), []byte(` {}`)...)} {
		if _, err := parseSnapshotIdentity(raw, one); !errors.Is(err, ErrUnverified) {
			t.Fatal("invalid snapshot accepted")
		}
	}
	var buf boundedOutput
	if n, err := io.Copy(&buf, strings.NewReader(strings.Repeat("a", snapshotLimit))); err != nil || n != snapshotLimit {
		t.Fatal("bounded buffer rejected exact cap")
	}
	if _, err := io.Copy(&buf, strings.NewReader("x")); err == nil || !buf.overflow || buf.buf.Len() != snapshotLimit {
		t.Fatal("output cap bypassed")
	}
}

func TestFixedRemoteCatalogProfilesUseExactExistingWrapper(t *testing.T) {
	for _, tc := range []struct{ profile, command string }{{"pilot", "~/.local/bin/superao-qa remote-host snapshot"}, {"windows-pilot", `cmd.exe /d /c call "%USERPROFILE%\.local\bin\superao-qa.cmd" remote-host snapshot`}} {
		t.Run(tc.profile, func(t *testing.T) {
			dst := other
			dst.Profile = tc.profile
			var calls []invocation
			v := localSnapshotVerifier("darwin", "/fixture", "/agent", func(_ context.Context, path string, args, env []string) ([]byte, error) {
				calls = append(calls, invocation{path, slices.Clone(args), slices.Clone(env)})
				return snapshotJSON(one), nil
			})
			if _, err := v(context.Background(), dst, one); err != nil {
				t.Fatal(err)
			}
			if len(calls) != 2 || calls[1].args[len(calls[1].args)-1] != tc.command || !slices.Contains(calls[1].args, "StrictHostKeyChecking=yes") || !slices.Contains(calls[1].args, "IdentityFile=none") || !slices.Contains(calls[1].args, "ClearAllForwardings=yes") {
				t.Fatal("fixed profile or strict trust changed")
			}
			if _, err := v(context.Background(), dst, two); !errors.Is(err, ErrUnverified) || len(calls) != 4 || calls[3].args[len(calls[3].args)-1] != tc.command {
				t.Fatal("mismatched reply not rejected locally or fixed wrapper changed")
			}
		})
	}
}

func TestSnapshotWorkerStateProjection(t *testing.T) {
	raw := []byte(`{"hostId":"` + one + `","apiVersion":1,"projects":[{"id":"p","name":"P"}],"sessions":[
 {"id":"live","projectId":"p","statusReadiness":"ready","status":"working","provisionState":"ready","isTerminated":false,"turnStalled":false,"activity":{"state":"active","lastActivityAt":"2027-01-01T10:00:00Z","turnStalled":true,"raw":"PRIVATE"},"lastEventAt":"2027-01-01T10:01:00Z","manual":{"worker":"live"},"prompt":"PRIVATE"},
 {"id":"old","projectId":"p"},{"id":"invalid","projectId":"p","statusReadiness":"PRIVATE","status":"PRIVATE","isTerminated":"true","activity":{"state":"PRIVATE","lastActivityAt":"PRIVATE"},"lastEventAt":"PRIVATE"}]}`)
	id, err := parseSnapshotIdentity(raw, one)
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(id.Projection)
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Sessions []map[string]any }
	if err = json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Sessions) != 3 || strings.Contains(string(out), "PRIVATE") || strings.Contains(string(out), "manual") {
		t.Fatalf("unsafe projection %s", out)
	}
	live := got.Sessions[0]
	a, ok := live["activity"].(map[string]any)
	if live["statusReadiness"] != "ready" || live["status"] != "working" || live["isTerminated"] != false || !ok || a["turnStalled"] != true || a["lastActivityAt"] != "2027-01-01T10:00:00Z" || len(got.Sessions[1]) != 2 || len(got.Sessions[2]) != 2 {
		t.Fatalf("missing/invalid projection %s", out)
	}
	if _, err := parseSnapshotIdentity(raw, "h_00000000-0000-0000-0000-000000000000"); err == nil {
		t.Fatal("wrong host accepted")
	}
	duplicate := []byte(strings.Replace(string(raw), `"id":"old"`, `"id":"live"`, 1))
	if _, err := parseSnapshotIdentity(duplicate, one); err == nil {
		t.Fatal("duplicate session accepted")
	}

}

func TestSnapshotIdentityPreservesOnlyKnownOSFamily(t *testing.T) {
	for _, tc := range []struct{ field, want string }{
		{`,"osFamily":"unix"`, "unix"},
		{`,"osFamily":"windows"`, "windows"},
		{"", ""},
		{`,"osFamily":null`, ""},
		{`,"osFamily":"PRIVATE"`, ""},
		{`,"osFamily":{"value":"unix"}`, ""},
	} {
		raw := []byte(`{"hostId":"` + one + `","apiVersion":1,"projects":[],"sessions":[]` + tc.field + `}`)
		id, err := parseSnapshotIdentity(raw, one)
		if err != nil || id.OSFamily != tc.want {
			t.Fatalf("unexpected family %q err=%v, want %q", id.OSFamily, err, tc.want)
		}
	}
}
