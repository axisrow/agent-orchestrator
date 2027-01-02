package persistenthost

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/processalive"
)

func TestMain(m *testing.M) {
	if len(os.Args) >= 6 && os.Args[1] == "chat-host" {
		protocol := ProtocolRaw
		fingerprint := ""
		separator := 5
		if len(os.Args) > 5 && (os.Args[5] == string(ProtocolACP) || os.Args[5] == string(ProtocolCodexPool)) {
			protocol = Protocol(os.Args[5])
			if len(os.Args) > 6 {
				fingerprint = os.Args[6]
			}
			separator = 7
		}
		if len(os.Args) <= separator || os.Args[separator] != "--" {
			os.Exit(2)
		}
		err := Run(context.Background(), Config{
			SessionID: os.Args[2], DataDir: os.Args[3], Workdir: os.Args[4],
			Env: os.Environ(), Argv: os.Args[separator+1:], Protocol: protocol,
			OwnershipFingerprint: fingerprint,
		})
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestProviderHelper(t *testing.T) {
	if os.Getenv("AO_CHAT_HOST_PROVIDER_HELPER") != "1" {
		return
	}
	if os.Getenv("AO_CHAT_HOST_ACP_HELPER") == "1" {
		runACPProviderHelper()
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	var lateUnsubscribe int64
	var unsubscribedButLoaded bool
	resumeAttempts := map[string]int{}
	pendingResumes := map[string]int64{}
	pendingStopUnsubs := map[string]int64{}
	for scanner.Scan() {
		var frame struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
			Params struct {
				ThreadID string `json:"threadId"`
			} `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &frame) != nil {
			continue
		}
		if frame.Method == "thread/resume" {
			thread := frame.Params.ThreadID
			if thread == "resume-stop-pending-ok" || thread == "resume-stop-pending-fail" {
				resumeAttempts[thread]++
				if resumeAttempts[thread] == 1 {
					pendingResumes[thread] = frame.ID
				} else {
					_, _ = fmt.Fprintf(os.Stdout, `{"id":%d,"result":{"thread":{"id":%q}}}`+"\n", frame.ID, thread)
				}
				continue
			}

			switch thread {
			case "resume-repeat", "resume-initial-fail", "resume-overlap-ok", "resume-overlap-fail", "resume-close-ok", "resume-close-fail":
				resumeAttempts[thread]++
				attempt := resumeAttempts[thread]
				if (thread == "resume-close-ok" || thread == "resume-close-fail") && attempt == 2 {
					pendingResumes[thread] = frame.ID
					_, _ = fmt.Fprintf(os.Stdout, `{"method":"thread/closed","params":{"threadId":%q}}`+"\n", thread)
					continue
				}

				if (thread == "resume-overlap-ok" || thread == "resume-overlap-fail") && attempt == 1 {
					pendingResumes[thread] = frame.ID
					continue
				}
				if (thread == "resume-initial-fail" && attempt == 1) || ((thread == "resume-repeat" || thread == "resume-overlap-ok" || thread == "resume-overlap-fail") && attempt == 2) {
					_, _ = fmt.Fprintf(os.Stdout, `{"id":%d,"error":{"code":-32600,"message":"fixture refused resume"}}`+"\n", frame.ID)
				} else {
					_, _ = fmt.Fprintf(os.Stdout, `{"id":%d,"result":{"thread":{"id":%q}}}`+"\n", frame.ID, thread)
				}
				continue
			}
		}
		if frame.Method == "model/list" {
			for thread, id := range pendingStopUnsubs {
				_, _ = fmt.Fprintf(os.Stdout, `{"id":%d,"result":{"status":"unsubscribed"}}`+"\n", id)
				_, _ = fmt.Fprintf(os.Stdout, `{"method":"thread/closed","params":{"threadId":%q}}`+"\n", thread)
				delete(pendingStopUnsubs, thread)
			}
			for thread, id := range pendingResumes {
				if thread == "resume-overlap-fail" || thread == "resume-close-fail" || thread == "resume-stop-pending-fail" {
					_, _ = fmt.Fprintf(os.Stdout, `{"id":%d,"error":{"code":-32600,"message":"fixture refused resume"}}`+"\n", id)
				} else {
					_, _ = fmt.Fprintf(os.Stdout, `{"id":%d,"result":{"thread":{"id":%q}}}`+"\n", id, thread)
				}
				delete(pendingResumes, thread)
			}
		}
		if frame.Method == "thread/unsubscribe" {
			if (frame.Params.ThreadID == "resume-stop-pending-ok" || frame.Params.ThreadID == "resume-stop-pending-fail") && pendingResumes[frame.Params.ThreadID] != 0 {
				// Refuse the unsafe ordering: this refers only to the earlier
				// unloaded state, not the resume that remains pending.
				_, _ = fmt.Fprintf(os.Stdout, `{"id":%d,"result":{"status":"notLoaded"}}`+"\n", frame.ID)
				continue
			}

			if frame.Params.ThreadID == "resume-stop-pending-ok" {
				// Late resume was successful; only a subsequent real provider
				// acknowledgement and close (triggered by model/list) can prove stop.
				pendingStopUnsubs[frame.Params.ThreadID] = frame.ID
				continue
			}

			if frame.Params.ThreadID == "not-subscribed" {
				unsubscribedButLoaded = true
				_, _ = fmt.Fprintf(os.Stdout, `{"id":%d,"result":{"status":"notSubscribed"}}`+"\n", frame.ID)
				continue
			}

			if frame.Params.ThreadID == "late" {
				lateUnsubscribe = frame.ID
				continue
			}
			if frame.Params.ThreadID == "stalled" {
				continue
			}
			_, _ = fmt.Fprintf(os.Stdout, `{"id":%d,"result":{"status":"unsubscribed"}}`+"\n", frame.ID)
			_, _ = fmt.Fprintf(os.Stdout, `{"method":"thread/closed","params":{"threadId":%q}}`+"\n", frame.Params.ThreadID)
			continue
		}
		if frame.Method == "thread/name/set" && frame.Params.ThreadID == "a" {
			_, _ = fmt.Fprintf(os.Stdout, `{"id":%d,"result":{}}`+"\n", frame.ID)
			_, _ = fmt.Fprintln(os.Stdout, `{"id":701,"method":"item/commandExecution/requestApproval","params":{"threadId":"a","turnId":"turn-a"}}`)
			continue
		}
		if frame.Method == "" && frame.ID == 701 {
			_, _ = fmt.Fprintln(os.Stdout, `{"method":"approval/received","params":{"threadId":"a"}}`)
			continue
		}
		if frame.Method == "thread/name/set" && frame.Params.ThreadID == "b" {
			if unsubscribedButLoaded {
				_, _ = fmt.Fprintln(os.Stdout, `{"method":"thread/closed","params":{"threadId":"not-subscribed"}}`)
				unsubscribedButLoaded = false
			}

			if lateUnsubscribe != 0 {
				// Both confirmation orderings are valid; here close arrives before ACK.
				_, _ = fmt.Fprintln(os.Stdout, `{"method":"thread/closed","params":{"threadId":"late"}}`)
				_, _ = fmt.Fprintf(os.Stdout, `{"id":%d,"result":{"status":"unsubscribed"}}`+"\n", lateUnsubscribe)
				lateUnsubscribe = 0
			}

			_, _ = fmt.Fprintln(os.Stdout, `{"method":"turn/completed","params":{"threadId":"stalled","turn":{"id":"stale-turn"}}}`)
			_, _ = fmt.Fprintf(os.Stdout, `{"id":%d,"result":{}}`+"\n", frame.ID)
			continue
		}
		if frame.Method == "turn/start" && frame.Params.ThreadID == "b" {
			_, _ = fmt.Fprintf(os.Stdout, `{"id":%d,"result":{}}`+"\n", frame.ID)
			_, _ = fmt.Fprintln(os.Stdout, `{"method":"turn/completed","params":{"threadId":"b","turn":{"id":"b-turn"}}}`)
			continue
		}
		if frame.Method == "account/read" {
			_, _ = fmt.Fprintf(os.Stdout, `{"id":%d,"result":{}}`+"\n", frame.ID)
			_, _ = fmt.Fprintln(os.Stdout, `{"method":"account/updated","params":{}}`)
			continue
		}
		if frame.Method == "emit-later" {
			time.Sleep(50 * time.Millisecond)
			_, _ = fmt.Fprintln(os.Stdout, `{"method":"turn/completed","params":{"turn":{"id":"survived"}}}`)
			continue
		}
		if frame.Method == "request-approval" {
			_, _ = fmt.Fprintln(os.Stdout, `{"id":700,"method":"item/commandExecution/requestApproval","params":{"turnId":"turn-live"}}`)
			continue
		}
		if frame.Method == "" && frame.ID == 700 {
			_, _ = fmt.Fprintln(os.Stdout, `{"method":"approval/received","params":{"turnId":"turn-live"}}`)
			continue
		}
		_, _ = fmt.Fprintf(os.Stdout, `{"id":%d,"result":{"pid":%d}}`+"\n", frame.ID, os.Getpid())
	}
	if os.Getenv("AO_CHAT_HOST_DELAY_EXIT") == "1" {
		time.Sleep(300 * time.Millisecond)
	}
	os.Exit(0)
}

func runACPProviderHelper() {
	scanner := bufio.NewScanner(os.Stdin)
	var parkedPromptID json.RawMessage
	for scanner.Scan() {
		var frame struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(scanner.Bytes(), &frame) != nil {
			continue
		}
		if frame.Method == "" && string(frame.ID) == `"permission-ledger"` && len(parkedPromptID) > 0 {
			_, _ = fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp-session-live","update":{"agent_message_chunk":{"content":{"type":"text","text":"approved"}}}}}`)
			_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`+"\n", parkedPromptID)
			parkedPromptID = nil
			continue
		}
		switch frame.Method {
		case "initialize":
			_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{}}},"authMethods":[]}}`+"\n", frame.ID)
		case "session/new":
			_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"acp-session-live"}}`+"\n", frame.ID)
		case "session/prompt":
			_, _ = fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp-session-live","update":{"agent_message_chunk":{"content":{"type":"text","text":"before restart"}}}}}`)
			if os.Getenv("AO_CHAT_HOST_ACP_PERMISSION") == "1" {
				parkedPromptID = append(json.RawMessage(nil), frame.ID...)
				_, _ = fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","id":"permission-ledger","method":"session/request_permission","params":{"sessionId":"acp-session-live","options":[{"optionId":"allow","name":"Allow","kind":"allow_once"}]}}`)
				continue
			}
			time.Sleep(100 * time.Millisecond)
			_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","providerPid":%d}}`+"\n", frame.ID, os.Getpid())
		case "pid":
			_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"pid":%d}}`+"\n", frame.ID, os.Getpid())
		}
	}
}

func TestACPHostReplaysAcceptedInteractionAfterAttachmentDies(t *testing.T) {
	dataDir := t.TempDir()
	cfg := Config{
		SessionID: "acp-command-ledger", DataDir: dataDir, Workdir: t.TempDir(), Protocol: ProtocolACP,
		Env: append(os.Environ(),
			"AO_CHAT_HOST_PROVIDER_HELPER=1",
			"AO_CHAT_HOST_ACP_HELPER=1",
			"AO_CHAT_HOST_ACP_PERMISSION=1",
		),
		Argv: []string{os.Args[0], "-test.run=TestProviderHelper"},
	}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	d := awaitDescriptor(t, dataDir, cfg.SessionID)
	t.Cleanup(func() {
		_ = Shutdown(context.Background(), dataDir, cfg.SessionID)
		<-done
	})

	first := awaitAttach(t, d)
	reader := bufio.NewReader(first.Stdout)
	sendFrame(t, first, `{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"sessionId":"acp-session-live","prompt":[]}}`)
	_ = readFrame(t, reader) // prompt update
	permission := readFrame(t, reader)
	requestID := frameMetaString(t, permission, ACPRequestIDMetaKey)
	if requestID == "" {
		t.Fatalf("permission has no stable request id: %s", permission)
	}

	conn := first.Stdin.(net.Conn)
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	sendFrame(t, first, fmt.Sprintf(
		`{"jsonrpc":"2.0","id":99,"method":"_ao/persistent_interaction_command","params":{"requestId":%q,"kind":"approval","decision":{"id":"allow"}}}`,
		requestID,
	))
	accepted := readFrame(t, reader)
	if !bytes.Contains(accepted, []byte(`"id":99`)) || !bytes.Contains(accepted, []byte(`"eventId"`)) {
		t.Fatalf("command acceptance = %s", accepted)
	}
	_ = first.Stdin.Close() // daemon dies before its SDK answers the provider request

	second := awaitAttach(t, d)
	secondReader := bufio.NewReader(second.Stdout)
	replayedUpdate := readFrame(t, secondReader)
	if !bytes.Contains(replayedUpdate, []byte(`"session/update"`)) {
		t.Fatalf("first replay = %s, want prompt update", replayedUpdate)
	}
	replayedPermission := readFrame(t, secondReader)
	if !bytes.Contains(replayedPermission, []byte(`"session/request_permission"`)) {
		t.Fatalf("second replay = %s, want pending permission", replayedPermission)
	}
	replayedCommand := readFrame(t, secondReader)
	if !bytes.Contains(replayedCommand, []byte(`"_ao/persistent_interaction_command"`)) ||
		!bytes.Contains(replayedCommand, []byte(requestID)) {
		t.Fatalf("third replay = %s, want accepted command", replayedCommand)
	}
	_ = second.Stdin.Close()
}

func TestACPHostPreservesPromptCorrelationAndJournal(t *testing.T) {
	dataDir := t.TempDir()
	cfg := Config{
		SessionID: "acp-live", DataDir: dataDir, Workdir: t.TempDir(), Protocol: ProtocolACP,
		Env:  append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1", "AO_CHAT_HOST_ACP_HELPER=1"),
		Argv: []string{os.Args[0], "-test.run=TestProviderHelper"},
	}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	d := awaitDescriptor(t, dataDir, cfg.SessionID)
	if d.Protocol != ProtocolACP {
		t.Fatalf("descriptor protocol = %q", d.Protocol)
	}
	first, err := attach(context.Background(), d, false)
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(first.Stdout)
	sendFrame(t, first, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	_ = readFrame(t, reader)
	sendFrame(t, first, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","mcpServers":[]}}`)
	_ = readFrame(t, reader)
	pid := requestProviderPID(t, first, 3, "pid")
	sendFrame(t, first, `{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"acp-session-live","prompt":[]}}`)
	update := readFrame(t, reader)
	if !bytes.Contains(update, []byte(`"session/update"`)) || !bytes.Contains(update, []byte(ACPEventIDMetaKey)) {
		t.Fatalf("live update = %s", update)
	}
	_ = first.Stdin.Close()

	second := awaitAttach(t, d)
	if second.ACPState == nil || second.ACPState.SessionID != "acp-session-live" ||
		len(second.ACPState.InitializeResult) == 0 ||
		(!second.ACPState.ActivePrompt && second.ACPState.PendingResultEventID == "") {
		t.Fatalf("reconnect state = %+v", second.ACPState)
	}
	secondReader := bufio.NewReader(second.Stdout)
	replayedUpdate := readFrame(t, secondReader)
	if !bytes.Contains(replayedUpdate, []byte(`"session/update"`)) {
		t.Fatalf("replayed update = %s", replayedUpdate)
	}
	completion := readFrame(t, secondReader)
	if !bytes.Contains(completion, []byte(ACPPromptResultMethod)) ||
		!bytes.Contains(completion, []byte(fmt.Sprintf(`"providerPid":%d`, pid))) {
		t.Fatalf("replayed completion = %s", completion)
	}
	var completed struct {
		Params struct {
			EventID string `json:"eventId"`
		} `json:"params"`
	}
	if err := json.Unmarshal(completion, &completed); err != nil || completed.Params.EventID == "" {
		t.Fatalf("completion event identity: %q: %v", completion, err)
	}
	sendFrame(t, second, fmt.Sprintf(
		`{"jsonrpc":"2.0","method":"_ao/persistent_prompt_ack","params":{"eventId":%q}}`,
		completed.Params.EventID,
	))
	if got := requestProviderPID(t, second, 1, "pid"); got != pid {
		t.Fatalf("provider pid changed across daemon attachment: %d -> %d", pid, got)
	}
	_ = second.Stdin.Close()

	third := awaitAttach(t, d)
	if third.ACPState == nil || third.ACPState.PendingResultEventID != "" || third.ACPState.ActivePrompt {
		t.Fatalf("acknowledged state = %+v", third.ACPState)
	}
	if got := requestProviderPID(t, third, 1, "pid"); got != pid {
		t.Fatalf("provider pid changed after acknowledged replay: %d -> %d", pid, got)
	}
	_ = third.Stdin.Close()
	if err := Shutdown(context.Background(), dataDir, cfg.SessionID); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func sendFrame(t *testing.T, transport *Transport, frame string) {
	t.Helper()
	if _, err := fmt.Fprintln(transport.Stdin, frame); err != nil {
		t.Fatalf("send frame: %v", err)
	}
}

func readFrame(t *testing.T, reader *bufio.Reader) []byte {
	t.Helper()
	line, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	return line
}

func TestShutdownReleasesHostBeforeFreshReplacement(t *testing.T) {
	cfg := Config{SessionID: "replace", DataDir: t.TempDir(), Workdir: t.TempDir(),
		Env:  append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1", "AO_CHAT_HOST_DELAY_EXIT=1"),
		Argv: []string{os.Args[0], "-test.run=TestProviderHelper"}}
	first, err := ConnectOrStart(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Shutdown(context.Background(), cfg.DataDir, cfg.SessionID) })
	oldPID := requestProviderPID(t, first, 1, "pid")
	_ = first.Stdin.Close()
	if err := Shutdown(context.Background(), cfg.DataDir, cfg.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := readDescriptor(cfg.DataDir, cfg.SessionID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("shutdown returned before host released descriptor: %v", err)
	}
	next, err := ConnectOrStart(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Stdin.Close() }()
	if next.Reconnected || requestProviderPID(t, next, 1, "pid") == oldPID {
		t.Fatal("fresh replacement reconnected to the retired provider")
	}
}

func TestHostReconnectsSameProviderAndReplaysDetachedOutput(t *testing.T) {
	dataDir := t.TempDir()
	workdir := t.TempDir()
	cfg := Config{
		SessionID: "project-7",
		DataDir:   dataDir,
		Workdir:   workdir,
		Env:       append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1"),
		Argv:      []string{os.Args[0], "-test.run=TestProviderHelper"},
	}
	hostDone := make(chan error, 1)
	go func() { hostDone <- Run(context.Background(), cfg) }()

	d := awaitDescriptor(t, dataDir, cfg.SessionID)
	first, err := attach(context.Background(), d, false)
	if err != nil {
		t.Fatalf("first attach: %v", err)
	}
	if _, err := attach(context.Background(), d, true); !errors.Is(err, ErrAttached) {
		t.Fatalf("concurrent attach error = %v, want ErrAttached", err)
	}
	pid := requestProviderPID(t, first, 7, "pid")
	if _, err := fmt.Fprintln(first.Stdin, `{"id":8,"method":"emit-later"}`); err != nil {
		t.Fatalf("send delayed frame: %v", err)
	}
	if err := first.Stdin.Close(); err != nil {
		t.Fatalf("detach: %v", err)
	}

	var second *Transport
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		second, err = attach(context.Background(), d, true)
		if err == nil {
			break
		}
		if !errors.Is(err, ErrAttached) {
			t.Fatalf("reattach: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if second == nil {
		t.Fatal("host never released first controller")
		return
	}
	if !second.Reconnected || second.NextRequestID != 8 {
		t.Fatalf("reattach metadata = reconnected:%v next:%d", second.Reconnected, second.NextRequestID)
	}

	_ = second.Stdin.(interface{ SetReadDeadline(time.Time) error }).SetReadDeadline(time.Now().Add(3 * time.Second))
	line, err := bufio.NewReader(second.Stdout).ReadBytes('\n')
	if err != nil || !json.Valid(line) {
		t.Fatalf("replayed output = %q err=%v", line, err)
	}
	var replay struct {
		Method string `json:"method"`
	}
	_ = json.Unmarshal(line, &replay)
	if replay.Method != "turn/completed" {
		t.Fatalf("replayed method = %q", replay.Method)
	}
	if got := requestProviderPID(t, second, 9, "pid-again"); got != pid {
		t.Fatalf("provider pid changed across daemon detach: %d -> %d", pid, got)
	}
	_ = second.Stdin.Close()
	if err := Shutdown(context.Background(), dataDir, cfg.SessionID); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	select {
	case err := <-hostDone:
		if err != nil {
			t.Fatalf("host exit: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("host did not exit after explicit shutdown")
	}
}

func TestConnectOrStartLaunchesDetachedHost(t *testing.T) {
	dataDir := t.TempDir()
	cfg := Config{
		SessionID: "detached", DataDir: dataDir, Workdir: t.TempDir(),
		Env:  append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1"),
		Argv: []string{os.Args[0], "-test.run=TestProviderHelper"},
	}
	transport, err := ConnectOrStart(context.Background(), cfg)
	if err != nil {
		t.Fatalf("ConnectOrStart: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown(context.Background(), dataDir, cfg.SessionID) })
	if transport.Reconnected {
		t.Fatal("new detached host reported reconnect")
	}
	d, err := readDescriptor(dataDir, cfg.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if d.PID == os.Getpid() {
		t.Fatalf("host pid = test pid %d; process was not detached", d.PID)
	}
	if pid := requestProviderPID(t, transport, 1, "pid"); pid == os.Getpid() || pid == d.PID {
		t.Fatalf("provider pid %d was not a distinct child of detached host %d", pid, d.PID)
	}
	_ = transport.Stdin.Close()
	if err := Shutdown(context.Background(), dataDir, cfg.SessionID); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	path, _ := descriptorPath(dataDir, cfg.SessionID)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("detached host did not remove its descriptor after shutdown")
}

func TestHostReplaysUnansweredServerRequestAfterDetach(t *testing.T) {
	dataDir := t.TempDir()
	cfg := Config{SessionID: "approval", DataDir: dataDir, Workdir: t.TempDir(),
		Env:  append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1"),
		Argv: []string{os.Args[0], "-test.run=TestProviderHelper"}}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	d := awaitDescriptor(t, dataDir, cfg.SessionID)
	first, err := attach(context.Background(), d, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(first.Stdin, `{"id":5,"method":"request-approval"}`); err != nil {
		t.Fatal(err)
	}
	firstReader := bufio.NewReader(first.Stdout)
	line, err := firstReader.ReadBytes('\n')
	if err != nil || !bytes.Contains(line, []byte(`"id":700`)) {
		t.Fatalf("first server request = %q err=%v", line, err)
	}
	_ = first.Stdin.Close()

	second := awaitAttach(t, d)
	secondReader := bufio.NewReader(second.Stdout)
	line, err = secondReader.ReadBytes('\n')
	if err != nil || !bytes.Contains(line, []byte(`"id":700`)) {
		t.Fatalf("replayed server request = %q err=%v", line, err)
	}
	if _, err := fmt.Fprintln(second.Stdin, `{"id":700,"result":{"decision":"accept"}}`); err != nil {
		t.Fatal(err)
	}
	line, err = secondReader.ReadBytes('\n')
	if err != nil || !bytes.Contains(line, []byte(`"method":"approval/received"`)) {
		t.Fatalf("provider did not continue after replayed approval = %q err=%v", line, err)
	}
	_ = second.Stdin.Close()
	if err := Shutdown(context.Background(), dataDir, cfg.SessionID); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestAttachRejectsBadCapabilityAndVersion(t *testing.T) {
	dataDir := t.TempDir()
	workdir := t.TempDir()
	cfg := Config{SessionID: "project-8", DataDir: dataDir, Workdir: workdir,
		Env:  append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1"),
		Argv: []string{os.Args[0], "-test.run=TestProviderHelper"}}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	d := awaitDescriptor(t, dataDir, cfg.SessionID)
	bad := d
	bad.Token = "wrong"
	if _, err := attach(context.Background(), bad, true); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("bad token error = %v", err)
	}
	bad = d
	bad.Version++
	if _, err := attach(context.Background(), bad, true); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("bad version error = %v", err)
	}
	if err := Shutdown(context.Background(), dataDir, cfg.SessionID); err != nil {
		t.Fatal(err)
	}
	<-done
}

func TestAttachHonorsContextAfterDial(t *testing.T) {
	address, accepted := silentHandshakePeer(t)
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, attachErr := attach(ctx, Descriptor{
			Version: ProtocolVersion,
			Address: address,
			Token:   "token",
		}, true)
		result <- attachErr
	}()

	serverConn := awaitSilentHandshake(t, accepted)
	defer func() { _ = serverConn.Close() }()
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("attach error = %v, want context canceled", err)
		}
	case <-time.After(3 * time.Second):
		_ = serverConn.Close()
		<-result
		t.Fatal("attach ignored its context after connecting")
	}
}

func TestConnectOrStartTimesOutSilentLiveHost(t *testing.T) {
	address, accepted := silentHandshakePeer(t)
	dataDir := t.TempDir()
	const sessionID = "silent-connect"
	workdir := t.TempDir()
	cfg := Config{
		SessionID: sessionID,
		DataDir:   dataDir,
		Workdir:   workdir,
		Argv:      []string{os.Args[0], "-test.run=TestProviderHelper"},
	}
	if err := writeDescriptor(dataDir, Descriptor{
		Version: ProtocolVersion, SessionID: sessionID, OwnershipFingerprint: cfg.OwnershipFingerprint,
		Address: address, Token: "token", PID: os.Getpid(),
	}); err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	go func() {
		_, err := ConnectOrStart(context.Background(), cfg)
		result <- err
	}()

	serverConn := awaitSilentHandshake(t, accepted)
	defer func() { _ = serverConn.Close() }()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrOwnershipInconclusive) {
			t.Fatalf("connect error = %v, want deadline exceeded ownership-inconclusive error", err)
		}
	case <-time.After(2 * time.Second):
		_ = serverConn.Close()
		<-result
		t.Fatal("connect to silent live host exceeded the handshake limit")
	}
}

func TestConnectOrStartRejectsChangedProviderOwner(t *testing.T) {
	dataDir := t.TempDir()
	cfg := Config{SessionID: "launch-fingerprint", DataDir: dataDir, Workdir: t.TempDir(),
		Env:  append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1"),
		Argv: []string{os.Args[0], "-test.run=TestProviderHelper"}, Protocol: ProtocolACP, OwnershipFingerprint: "owner"}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	_ = awaitDescriptor(t, dataDir, cfg.SessionID)
	t.Cleanup(func() {
		_ = Shutdown(context.Background(), dataDir, cfg.SessionID)
		<-done
	})

	changed := cfg
	changed.OwnershipFingerprint = "different-owner"
	if _, err := ConnectOrStart(context.Background(), changed); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("changed launch error = %v, want ErrIncompatible", err)
	}
}

func TestConnectOrStartPreparesOnlyWhenLaunchingProvider(t *testing.T) {
	t.Run("live host", func(t *testing.T) {
		dataDir := t.TempDir()
		cfg := Config{
			SessionID: "prepare-live", DataDir: dataDir, Workdir: t.TempDir(),
			Env:  append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1"),
			Argv: []string{os.Args[0], "-test.run=TestProviderHelper"},
		}
		done := make(chan error, 1)
		go func() { done <- Run(context.Background(), cfg) }()
		_ = awaitDescriptor(t, dataDir, cfg.SessionID)
		t.Cleanup(func() {
			_ = Shutdown(context.Background(), dataDir, cfg.SessionID)
			<-done
		})
		cfg.ReconnectOnly = true
		prepareCalls := 0
		cfg.Prepare = func(context.Context) (PreparedProvider, error) {
			prepareCalls++
			return PreparedProvider{}, errors.New("must not prepare a live host")
		}
		transport, err := ConnectOrStart(context.Background(), cfg)
		if err != nil {
			t.Fatalf("ConnectOrStart: %v", err)
		}
		_ = transport.Stdin.Close()
		if prepareCalls != 0 {
			t.Fatalf("live host preparation calls = %d", prepareCalls)
		}
	})

	t.Run("new host", func(t *testing.T) {
		dataDir := t.TempDir()
		cfg := Config{
			SessionID: "prepare-new", DataDir: dataDir, Workdir: t.TempDir(),
			Env: os.Environ(), Argv: []string{os.Args[0], "-test.run=TestProviderHelper"},
		}
		prepareCalls := 0
		cfg.Prepare = func(context.Context) (PreparedProvider, error) {
			prepareCalls++
			return PreparedProvider{
				Env: append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1"), Argv: cfg.Argv,
			}, nil
		}
		transport, err := ConnectOrStart(context.Background(), cfg)
		if err != nil {
			t.Fatalf("ConnectOrStart: %v", err)
		}
		_ = transport.Stdin.Close()
		t.Cleanup(func() { _ = Shutdown(context.Background(), dataDir, cfg.SessionID) })
		if prepareCalls != 1 {
			t.Fatalf("new host preparation calls = %d, want 1", prepareCalls)
		}
	})
}

func TestValidateDescriptorAllowsLegacyRawHostOnly(t *testing.T) {
	cfg := Config{Workdir: t.TempDir(), Argv: []string{"provider"}}
	if err := validateDescriptor(cfg, Descriptor{Protocol: ProtocolRaw}); err != nil {
		t.Fatalf("legacy raw descriptor: %v", err)
	}
	cfg.Protocol = ProtocolACP
	if err := validateDescriptor(cfg, Descriptor{Protocol: ProtocolACP, OwnershipFingerprint: "owner"}); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("legacy ACP descriptor error = %v, want ErrIncompatible", err)
	}
}

func TestShutdownHonorsContextAfterDial(t *testing.T) {
	address, accepted := silentHandshakePeer(t)
	dataDir := t.TempDir()
	const sessionID = "silent-shutdown"
	if err := writeDescriptor(dataDir, Descriptor{
		Version:   ProtocolVersion,
		SessionID: sessionID,
		Address:   address,
		Token:     "token",
		PID:       os.Getpid(),
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- Shutdown(ctx, dataDir, sessionID) }()

	serverConn := awaitSilentHandshake(t, accepted)
	defer func() { _ = serverConn.Close() }()
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("shutdown error = %v, want context canceled", err)
		}
	case <-time.After(3 * time.Second):
		_ = serverConn.Close()
		<-result
		t.Fatal("shutdown ignored its context after connecting")
	}
}

func TestShutdownPreservesUnknownOwnerButAcceptsConclusiveDeath(t *testing.T) {
	dataDir := t.TempDir()
	if err := Shutdown(context.Background(), dataDir, "missing"); err != nil {
		t.Fatalf("missing host: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	for _, tc := range []struct {
		name    string
		version int
		pid     int
		want    error
	}{
		{"dead", ProtocolVersion, 2147483647, nil},
		{"incompatible", ProtocolVersion + 1, os.Getpid(), ErrIncompatible},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := writeDescriptor(dataDir, Descriptor{
				Version: tc.version, SessionID: tc.name, Address: address, PID: tc.pid, Token: "test",
			}); err != nil {
				t.Fatal(err)
			}
			if err := Shutdown(context.Background(), dataDir, tc.name); !errors.Is(err, tc.want) {
				t.Fatalf("shutdown = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestShutdownTimesOutSilentLiveHost(t *testing.T) {
	address, accepted := silentHandshakePeer(t)
	dataDir := t.TempDir()
	const sessionID = "silent-shutdown-timeout"
	if err := writeDescriptor(dataDir, Descriptor{
		Version:   ProtocolVersion,
		SessionID: sessionID,
		Address:   address,
		Token:     "token",
		PID:       os.Getpid(),
	}); err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	go func() { result <- Shutdown(context.Background(), dataDir, sessionID) }()

	serverConn := awaitSilentHandshake(t, accepted)
	defer func() { _ = serverConn.Close() }()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("shutdown error = %v, want context deadline exceeded", err)
		}
	case <-time.After(2 * time.Second):
		_ = serverConn.Close()
		<-result
		t.Fatal("shutdown of silent live host exceeded the handshake limit")
	}
}

func TestAttachedTransportOutlivesHandshakeContext(t *testing.T) {
	dataDir := t.TempDir()
	cfg := Config{SessionID: "context-detached", DataDir: dataDir, Workdir: t.TempDir(),
		Env:  append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1"),
		Argv: []string{os.Args[0], "-test.run=TestProviderHelper"}}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	d := awaitDescriptor(t, dataDir, cfg.SessionID)

	ctx, cancel := context.WithCancel(context.Background())
	transport, err := attach(ctx, d, true)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if pid := requestProviderPID(t, transport, 1, "still-connected"); pid <= 0 {
		t.Fatalf("provider pid after handshake cancellation = %d", pid)
	}

	_ = transport.Stdin.Close()
	if err := Shutdown(context.Background(), dataDir, cfg.SessionID); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type silentHandshake struct {
	conn net.Conn
	err  error
}

func silentHandshakePeer(t *testing.T) (string, <-chan silentHandshake) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	accepted := make(chan silentHandshake, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr == nil {
			_, acceptErr = bufio.NewReader(conn).ReadBytes('\n')
		}
		accepted <- silentHandshake{conn: conn, err: acceptErr}
	}()
	return listener.Addr().String(), accepted
}

func awaitSilentHandshake(t *testing.T, accepted <-chan silentHandshake) net.Conn {
	t.Helper()
	select {
	case result := <-accepted:
		if result.err != nil {
			t.Fatalf("accept silent handshake: %v", result.err)
		}
		return result.conn
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for silent handshake")
		return nil
	}
}

func TestReconcileKeepsDurableSessionAndStopsOrphan(t *testing.T) {
	dataDir := t.TempDir()
	workdir := t.TempDir()
	start := func(sessionID string) <-chan error {
		done := make(chan error, 1)
		cfg := Config{SessionID: sessionID, DataDir: dataDir, Workdir: workdir,
			Env:  append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1"),
			Argv: []string{os.Args[0], "-test.run=TestProviderHelper"}}
		go func() { done <- Run(context.Background(), cfg) }()
		_ = awaitDescriptor(t, dataDir, sessionID)
		return done
	}
	keepDone := start("keep")
	orphanDone := start("orphan")

	if err := Reconcile(context.Background(), dataDir, map[string]struct{}{"keep": {}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	select {
	case err := <-orphanDone:
		if err != nil {
			t.Fatalf("orphan host exit: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("orphan host survived reconciliation")
	}

	d := awaitDescriptor(t, dataDir, "keep")
	transport, err := attach(context.Background(), d, true)
	if err != nil {
		t.Fatalf("kept host is not attachable: %v", err)
	}
	_ = transport.Stdin.Close()
	if err := Shutdown(context.Background(), dataDir, "keep"); err != nil {
		t.Fatalf("shutdown kept host: %v", err)
	}
	<-keepDone
}

func TestHostLaunchLockFencesConcurrentProvider(t *testing.T) {
	dataDir := t.TempDir()
	cfg := Config{SessionID: "fenced", DataDir: dataDir, Workdir: t.TempDir(),
		Env:  append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1"),
		Argv: []string{os.Args[0], "-test.run=TestProviderHelper"}}
	firstDone := make(chan error, 1)
	go func() { firstDone <- Run(context.Background(), cfg) }()
	d := awaitDescriptor(t, dataDir, cfg.SessionID)
	if err := Run(context.Background(), cfg); !errors.Is(err, ErrHostExists) {
		t.Fatalf("second Run error = %v, want ErrHostExists", err)
	}
	if err := Shutdown(context.Background(), dataDir, cfg.SessionID); err != nil {
		t.Fatal(err)
	}
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if processalive := d.PID; processalive <= 0 {
		t.Fatalf("host descriptor pid = %d", processalive)
	}
}

func TestAcquireHostLockReclaimsDeadOwner(t *testing.T) {
	dataDir := t.TempDir()
	sessionID := "stale-lock"
	dir, err := hostDir(dataDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path, err := lockPath(dataDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("2147483647\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	release, err := acquireHostLock(dataDir, sessionID)
	if err != nil {
		t.Fatalf("acquire stale host lock: %v", err)
	}
	release()
}

func TestConnectOrStartWaitsForOldControllerToDetach(t *testing.T) {
	dataDir := t.TempDir()
	cfg := Config{SessionID: "overlap", DataDir: dataDir, Workdir: t.TempDir(),
		Env:  append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1"),
		Argv: []string{os.Args[0], "-test.run=TestProviderHelper"}}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	d := awaitDescriptor(t, dataDir, cfg.SessionID)
	old, err := attach(context.Background(), d, false)
	if err != nil {
		t.Fatal(err)
	}
	connected := make(chan *Transport, 1)
	connectErr := make(chan error, 1)
	go func() {
		transport, err := ConnectOrStart(context.Background(), cfg)
		if err != nil {
			connectErr <- err
			return
		}
		connected <- transport
	}()
	select {
	case <-connected:
		t.Fatal("replacement attached while old controller still owned the host")
	case err := <-connectErr:
		t.Fatalf("replacement failed during expected overlap: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	_ = old.Stdin.Close()
	var replacement *Transport
	select {
	case replacement = <-connected:
	case err := <-connectErr:
		t.Fatalf("replacement attach: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("replacement did not attach after old controller detached")
	}
	_ = replacement.Stdin.Close()
	if err := Shutdown(context.Background(), dataDir, cfg.SessionID); err != nil {
		t.Fatal(err)
	}
	<-done
}

func awaitDescriptor(t *testing.T, dataDir, sessionID string) Descriptor {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		d, err := readDescriptor(dataDir, sessionID)
		if err == nil {
			return d
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("chat host descriptor not published")
	return Descriptor{}
}

func awaitAttach(t *testing.T, d Descriptor) *Transport {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		transport, err := attach(context.Background(), d, true)
		if err == nil {
			return transport
		}
		if !errors.Is(err, ErrAttached) {
			t.Fatalf("attach: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("host never released detached controller")
	return nil
}

func requestProviderPID(t *testing.T, transport *Transport, id int64, method string) int {
	t.Helper()
	if _, err := fmt.Fprintf(transport.Stdin, `{"id":%d,"method":%q}`+"\n", id, method); err != nil {
		t.Fatalf("provider request: %v", err)
	}
	line, err := bufio.NewReader(transport.Stdout).ReadBytes('\n')
	if err != nil {
		t.Fatalf("provider response: %v", err)
	}
	var response struct {
		ID     int64 `json:"id"`
		Result struct {
			PID int `json:"pid"`
		} `json:"result"`
	}
	if err := json.Unmarshal(line, &response); err != nil {
		t.Fatalf("decode provider response %q: %v", line, err)
	}
	if response.ID != id || response.Result.PID <= 0 {
		t.Fatalf("provider response = id:%d pid:%s", response.ID, strconv.Itoa(response.Result.PID))
	}
	return response.Result.PID
}

func TestReconnectOnlyNeverPreparesOrStartsMissingHost(t *testing.T) {
	cfg := Config{SessionID: "missing", DataDir: t.TempDir(), Workdir: t.TempDir(), ReconnectOnly: true}
	cfg.Prepare = func(context.Context) (PreparedProvider, error) {
		t.Fatal("health check prepared a provider launch")
		return PreparedProvider{}, nil
	}
	if _, err := ConnectOrStart(context.Background(), cfg); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("error = %v, want stopped host", err)
	}
	if _, err := readDescriptor(cfg.DataDir, cfg.SessionID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("health check wrote a descriptor: %v", err)
	}
}

func TestConnectOrStartReportsMissingWorkdir(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone")
	cfg := Config{
		SessionID: "missing-dir", DataDir: t.TempDir(), Workdir: missing, Argv: []string{"provider"},
		Prepare: func(context.Context) (PreparedProvider, error) {
			t.Fatal("Prepare ran for invalid workdir")
			return PreparedProvider{}, nil
		},
	}
	_, err := ConnectOrStart(context.Background(), cfg)
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), missing) || strings.Contains(err.Error(), "fork/exec") {
		t.Fatalf("missing workdir error = %v, want os.ErrNotExist naming %q without fork/exec", err, missing)
	}
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Workdir = file
	_, err = ConnectOrStart(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("file workdir error = %v, want not a directory", err)
	}
}

func TestDetachedHostStopsWhenItLosesItsDescriptor(t *testing.T) {
	interval := detachedCheckInterval
	detachedCheckInterval = 50 * time.Millisecond
	t.Cleanup(func() { detachedCheckInterval = interval })
	for name, lose := range map[string]func(t *testing.T, cfg Config){
		"descriptor deleted": func(t *testing.T, cfg Config) {
			path, _ := descriptorPath(cfg.DataDir, cfg.SessionID)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		},
		"data dir deleted": func(t *testing.T, cfg Config) {
			if err := os.RemoveAll(cfg.DataDir); err != nil {
				t.Fatal(err)
			}
		},
		"descriptor replaced": func(t *testing.T, cfg Config) {
			lock, _ := lockPath(cfg.DataDir, cfg.SessionID)
			if err := os.WriteFile(lock, []byte("2147483647\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := writeDescriptor(cfg.DataDir, Descriptor{SessionID: cfg.SessionID, Address: "127.0.0.1:1", Token: "new-owner"}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if d, err := readDescriptor(cfg.DataDir, cfg.SessionID); err != nil || d.Token != "new-owner" {
					t.Errorf("new owner's descriptor = %+v, %v", d, err)
				}
				if _, err := os.Stat(lock); err != nil {
					t.Errorf("new owner's lock: %v", err)
				}
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "data dir deleted" && runtime.GOOS == "windows" {
				t.Skip("the host's open log blocks deleting its directory")
			}
			cfg := Config{
				SessionID: "lost", DataDir: filepath.Join(t.TempDir(), "data"), Workdir: t.TempDir(),
				Env:  append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1"),
				Argv: []string{os.Args[0], "-test.run=TestProviderHelper"},
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = Run(ctx, cfg)
			}()
			t.Cleanup(func() {
				cancel()
				<-done
			})
			transport := awaitAttach(t, awaitDescriptor(t, cfg.DataDir, cfg.SessionID))
			pid := requestProviderPID(t, transport, 1, "pid")
			_ = transport.Stdin.Close()
			lose(t, cfg)
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("host kept running")
			}
			if processalive.Alive(pid) {
				t.Fatalf("provider %d outlived its host", pid)
			}
		})
	}
}

func TestDetachedLimitCountsOnlyDetachedTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dataDir := t.TempDir()
		if err := writeDescriptor(dataDir, Descriptor{SessionID: "s", Address: "a", Token: "token"}); err != nil {
			t.Fatal(err)
		}
		h := &host{token: "token", shutdown: make(chan struct{})}
		go h.watchDetached(t.Context(), dataDir, "s", time.Minute)
		setClient := func(conn net.Conn) {
			h.mu.Lock()
			h.client = conn
			h.mu.Unlock()
		}
		wait := func(d time.Duration, wantStopped bool) {
			t.Helper()
			time.Sleep(d)
			synctest.Wait()
			select {
			case <-h.shutdown:
				if !wantStopped {
					t.Fatal("host stopped early")
				}
			default:
				if wantStopped {
					t.Fatal("host kept running")
				}
			}
		}
		wait(detachedLimit-time.Minute, false)
		conn, _ := net.Pipe()
		setClient(conn)
		path, _ := descriptorPath(dataDir, "s")
		missing := path + ".gone"
		if err := os.Rename(path, missing); err != nil {
			t.Fatal(err)
		}
		wait(2*detachedLimit, false)
		if err := os.Rename(missing, path); err != nil {
			t.Fatal(err)
		}
		setClient(nil)
		wait(detachedLimit-time.Minute, false)
		wait(2*time.Minute, true)
	})
}

func TestSharedCodexIsolatesApprovalReplayAndThreadShutdown(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	dir, work := t.TempDir(), t.TempDir()
	cfg := Config{ShareCodex: true, PoolContext: "normal", DataDir: dir, Workdir: work, Env: append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1", "CODEX_HOME="+t.TempDir()), Argv: []string{os.Args[0], "-test.run=TestProviderHelper"}}
	open := func(id string) *Transport {
		t.Helper()
		sessionConfig := cfg
		sessionConfig.SessionID = id
		tr, err := ConnectOrStart(ctx, sessionConfig)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tr.Stdin.Close(); _ = Shutdown(context.Background(), dir, id) })
		if !tr.SharedCodex {
			t.Fatal("dedicated server")
		}
		_ = tr.Stdin.(net.Conn).SetReadDeadline(time.Now().Add(5 * time.Second))
		return tr
	}
	a, b := open("chat-a"), open("chat-b")
	var sharedHost int
	for _, id := range []string{"chat-a", "chat-b"} {
		if pid, owned := HostPID(dir, id); owned || pid != 0 {
			t.Fatalf("shared provider masquerades as exclusive per-session PID: %d", pid)
		}
		pid, shared := SharedHostPID(dir, id)
		if !shared || pid <= 0 || (sharedHost > 0 && sharedHost != pid) {
			t.Fatalf("aggregate shared host mismatch %d, %v", pid, shared)
		}
		sharedHost = pid
	}

	read := func(tr *Transport, contains string) {
		t.Helper()
		got := readFrame(t, tr.Stdout.(*bufio.Reader))
		if !bytes.Contains(got, []byte(contains)) {
			t.Fatalf("got %s, want %s", got, contains)
		}
	}
	sendFrame(t, a, `{"id":1,"method":"thread/resume","params":{"threadId":"a"}}`)
	sendFrame(t, b, `{"id":1,"method":"thread/resume","params":{"threadId":"b"}}`)
	read(a, `"id":1`)
	read(b, `"id":1`)
	pid := requestProviderPID(t, a, 2, "model/list")
	if pid != requestProviderPID(t, b, 2, "model/list") {
		t.Fatal("compatible chats have distinct providers")
	}
	sendFrame(t, a, `{"id":3,"method":"account/read"}`)
	read(a, `"id":3`)
	read(a, "account/updated")
	read(b, "account/updated")
	sendFrame(t, a, `{"id":4,"method":"thread/name/set","params":{"threadId":"a"}}`)
	read(a, `"id":4`)
	read(a, "requestApproval")
	_ = a.Stdin.Close()
	sendFrame(t, b, `{"id":3,"method":"thread/resume","params":{"threadId":"a"}}`)
	read(b, "already has an active writer")
	sendFrame(t, b, `{"id":4,"method":"turn/start","params":{"threadId":"unknown"}}`)
	read(b, "not owned")
	sendFrame(t, b, `{"id":5,"method":"config/mcpServer/reload"}`)
	read(b, "independent Codex host")
	sendFrame(t, b, `{"id":701,"result":{"decision":"accept"}}`)
	if _, err := b.Stdout.(*bufio.Reader).ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("foreign approval response allowed: %v", err)
	}
	b = open("chat-b")
	a = open("chat-a")
	if !a.Reconnected || !b.Reconnected {
		t.Fatal("did not reattach")
	}
	read(a, "requestApproval")
	sendFrame(t, a, `{"id":701,"result":{"decision":"decline"}}`)
	read(a, "approval/received")
	if err := Shutdown(ctx, dir, "chat-a"); err != nil {
		t.Fatal(err)
	}
	sendFrame(t, b, `{"id":6,"method":"turn/start","params":{"threadId":"b"}}`)
	read(b, `"id":6`)
	read(b, "b-turn")
	if pid != requestProviderPID(t, b, 7, "model/list") {
		t.Fatal("stopping A killed B")
	}
	// Confirmed unsubscribe permits a new controller of the thread, on the same
	// compatible provider; the former owner can no longer receive or replay it.
	reassigned := open("chat-reassigned")
	sendFrame(t, reassigned, `{"id":1,"method":"thread/resume","params":{"threadId":"a"}}`)
	read(reassigned, `"result"`)
	if pid != requestProviderPID(t, reassigned, 2, "model/list") {
		t.Fatal("confirmed thread reattach did not reuse provider")
	}
	cfg.Env = append(cfg.Env, "CODEX_HOME="+t.TempDir())
	c := open("chat-c")
	if pid == requestProviderPID(t, c, 1, "model/list") {
		t.Fatal("different account shared provider")
	}
	cfg.PoolContext = "different-security-context"
	d := open("chat-d")
	if requestProviderPID(t, c, 2, "model/list") == requestProviderPID(t, d, 2, "model/list") {
		t.Fatal("different security context shared provider")
	}
}

func TestPooledCodexUnconfirmedDetachCannotPoisonOtherThread(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	cfg := Config{ShareCodex: true, PoolContext: "normal", DataDir: dir, Workdir: t.TempDir(), Env: append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1"), Argv: []string{os.Args[0], "-test.run=TestProviderHelper"}}
	open := func(id string) *Transport {
		t.Helper()
		sessionConfig := cfg
		sessionConfig.SessionID = id
		tr, err := ConnectOrStart(ctx, sessionConfig)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tr.Stdin.Close(); _ = Shutdown(context.Background(), dir, id) })
		_ = tr.Stdin.(net.Conn).SetReadDeadline(time.Now().Add(8 * time.Second))
		return tr
	}
	a, b := open("blocked"), open("healthy")
	sendFrame(t, a, `{"id":1,"method":"thread/resume","params":{"threadId":"stalled"}}`)
	_ = readFrame(t, a.Stdout.(*bufio.Reader))
	sendFrame(t, b, `{"id":1,"method":"thread/resume","params":{"threadId":"b"}}`)
	_ = readFrame(t, b.Stdout.(*bufio.Reader))
	pid := requestProviderPID(t, b, 2, "model/list")
	stopped := make(chan error, 1)
	go func() { stopped <- Shutdown(ctx, dir, "blocked") }()
	// The fake provider never acknowledges unsubscribe for stalled. A different
	// connected session still gets a real response without waiting for drain.
	_ = b.Stdin.(net.Conn).SetReadDeadline(time.Now().Add(time.Second))
	if pid != requestProviderPID(t, b, 3, "model/list") {
		t.Fatal("healthy provider changed during stalled drain")
	}
	_ = b.Stdin.(net.Conn).SetReadDeadline(time.Now().Add(8 * time.Second))
	if err := <-stopped; !errors.Is(err, ErrOwnershipInconclusive) {
		t.Fatalf("unconfirmed stop must not report success: %v", err)
	}
	if d, err := readDescriptor(dir, "blocked"); err != nil || !d.StopUnconfirmed {
		t.Fatalf("unconfirmed stop released ownership descriptor or failed to mark it: %v", err)
	}
	cfg.SessionID = "blocked"
	if tr, err := ConnectOrStart(ctx, cfg); !errors.Is(err, ErrOwnershipInconclusive) {
		if tr != nil {
			_ = tr.Stdin.Close()
		}
		t.Fatalf("new controller could replace unconfirmed stopped session: %v", err)
	}

	sendFrame(t, b, `{"id":4,"method":"thread/resume","params":{"threadId":"stalled"}}`)
	if got := readFrame(t, b.Stdout.(*bufio.Reader)); !bytes.Contains(got, []byte("already has an active writer")) {
		t.Fatalf("unconfirmed thread became available: %s", got)
	}
	sendFrame(t, b, `{"id":5,"method":"thread/name/set","params":{"threadId":"b"}}`)
	if got := readFrame(t, b.Stdout.(*bufio.Reader)); !bytes.Contains(got, []byte(`"id":5`)) {
		t.Fatalf("stale retired turn crossed sessions: %s", got)
	}
	late := open("late-owner")
	sendFrame(t, late, `{"id":1,"method":"thread/resume","params":{"threadId":"late"}}`)
	_ = readFrame(t, late.Stdout.(*bufio.Reader))
	if err := Shutdown(ctx, dir, "late-owner"); !errors.Is(err, ErrOwnershipInconclusive) {
		t.Fatalf("expected unconfirmed late stop: %v", err)
	}
	_ = b.Stdin.(net.Conn).SetReadDeadline(time.Now().Add(5 * time.Second))
	sendFrame(t, b, `{"id":6,"method":"thread/name/set","params":{"threadId":"b"}}`)
	_ = readFrame(t, b.Stdout.(*bufio.Reader))
	// The provider finally reports both unsubscribe ACK and closure. Only
	// now may the old receipt disappear and a new controller claim the thread.
	deadline := time.Now().Add(time.Second)
	for {
		_, descErr := readDescriptor(dir, "late-owner")
		path, _ := lockPath(dir, "late-owner")
		_, lockErr := os.Stat(path)
		if errors.Is(descErr, os.ErrNotExist) && errors.Is(lockErr, os.ErrNotExist) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("confirmed late stop retained ownership: %v, %v", descErr, lockErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	sendFrame(t, b, `{"id":7,"method":"thread/resume","params":{"threadId":"late"}}`)
	if got := readFrame(t, b.Stdout.(*bufio.Reader)); !bytes.Contains(got, []byte(`"result"`)) {
		t.Fatalf("confirmed late stop did not permit new owner: %s", got)
	}
	if pid != requestProviderPID(t, b, 8, "model/list") {
		t.Fatal("late stop killed healthy provider")
	}
	notSubscribed := open("not-subscribed-owner")
	sendFrame(t, notSubscribed, `{"id":1,"method":"thread/resume","params":{"threadId":"not-subscribed"}}`)
	_ = readFrame(t, notSubscribed.Stdout.(*bufio.Reader))
	if err := Shutdown(ctx, dir, "not-subscribed-owner"); !errors.Is(err, ErrOwnershipInconclusive) {
		t.Fatalf("NotSubscribed without provider closure is not stop proof: %v", err)
	}
	if d, err := readDescriptor(dir, "not-subscribed-owner"); err != nil || !d.StopUnconfirmed {
		t.Fatalf("NotSubscribed released still-loaded thread: %v", err)
	}
	_ = b.Stdin.(net.Conn).SetReadDeadline(time.Now().Add(5 * time.Second))
	sendFrame(t, b, `{"id":9,"method":"thread/name/set","params":{"threadId":"b"}}`)
	_ = readFrame(t, b.Stdout.(*bufio.Reader))
	deadline = time.Now().Add(time.Second)
	for {
		_, descErr := readDescriptor(dir, "not-subscribed-owner")
		path, _ := lockPath(dir, "not-subscribed-owner")
		_, lockErr := os.Stat(path)
		if errors.Is(descErr, os.ErrNotExist) && errors.Is(lockErr, os.ErrNotExist) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("NotSubscribed followed by actual close retained ownership: %v, %v", descErr, lockErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	sendFrame(t, b, `{"id":10,"method":"thread/resume","params":{"threadId":"not-subscribed"}}`)
	if got := readFrame(t, b.Stdout.(*bufio.Reader)); !bytes.Contains(got, []byte(`"result"`)) {
		t.Fatalf("closed loaded thread did not permit new owner: %s", got)
	}
	if pid != requestProviderPID(t, b, 11, "model/list") {
		t.Fatal("NotSubscribed cleanup killed healthy provider")
	}
}

func TestPooledCodexResumeErrorKeepsProvenOrPendingOwnership(t *testing.T) {
	for _, tc := range []struct {
		name, thread                  string
		overlap, initialFail, allFail bool
	}{
		{name: "confirmed retry fails", thread: "resume-repeat"},
		{name: "initial rejection releases claim", thread: "resume-initial-fail", initialFail: true},
		{name: "overlap retains pending then success", thread: "resume-overlap-ok", overlap: true},
		{name: "overlap retains pending then all fail", thread: "resume-overlap-fail", overlap: true, allFail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			dir := t.TempDir()
			cfg := Config{ShareCodex: true, PoolContext: "normal", DataDir: dir, Workdir: t.TempDir(), Env: append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1"), Argv: []string{os.Args[0], "-test.run=TestProviderHelper"}}
			open := func(id string) *Transport {
				t.Helper()
				sessionConfig := cfg
				sessionConfig.SessionID = id
				tr, err := ConnectOrStart(ctx, sessionConfig)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = tr.Stdin.Close(); _ = Shutdown(context.Background(), dir, id) })
				_ = tr.Stdin.(net.Conn).SetReadDeadline(time.Now().Add(5 * time.Second))
				return tr
			}
			a, b := open("resume-a"), open("resume-b")
			send := func(tr *Transport, id int, method string) {
				t.Helper()
				sendFrame(t, tr, fmt.Sprintf(`{"id":%d,"method":%q,"params":{"threadId":%q}}`, id, method, tc.thread))
			}
			expect := func(tr *Transport, id int, contains string) {
				t.Helper()
				got := readFrame(t, tr.Stdout.(*bufio.Reader))
				var response struct {
					ID int `json:"id"`
				}
				if json.Unmarshal(got, &response) != nil || response.ID != id || !bytes.Contains(got, []byte(contains)) {
					t.Fatalf("id %d expected %s, got %s", id, contains, got)
				}
			}
			send(a, 1, "thread/resume")
			if tc.initialFail {
				expect(a, 1, "fixture refused resume")
				send(b, 1, "thread/resume")
				expect(b, 1, `"result"`)
				return
			}
			if !tc.overlap {
				expect(a, 1, `"result"`)
			}
			send(a, 2, "thread/resume")
			expect(a, 2, "fixture refused resume")
			send(b, 1, "thread/resume")
			expect(b, 1, "already has an active writer")
			if tc.overlap {
				send(a, 9, "thread/name/set")
				expect(a, 9, "not owned or confirmed")

				sendFrame(t, a, `{"id":3,"method":"model/list"}`)
				if tc.allFail {
					expect(a, 1, "fixture refused resume")
				} else {
					expect(a, 1, `"result"`)
				}
				expect(a, 3, `"result"`)
			}
			send(b, 2, "thread/resume")
			if tc.allFail {
				expect(b, 2, `"result"`)
				return
			}
			expect(b, 2, "already has an active writer")
			send(a, 4, "thread/name/set")
			expect(a, 4, `"result"`)
		})
	}
}

func TestPooledCodexCloseKeepsInFlightResumeClaim(t *testing.T) {
	for _, tc := range []struct {
		thread string
		fail   bool
	}{{"resume-close-ok", false}, {"resume-close-fail", true}} {
		t.Run(tc.thread, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			dir := t.TempDir()
			cfg := Config{ShareCodex: true, PoolContext: "normal", DataDir: dir, Workdir: t.TempDir(), Env: append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1"), Argv: []string{os.Args[0], "-test.run=TestProviderHelper"}}
			open := func(id string) *Transport {
				t.Helper()
				sessionConfig := cfg
				sessionConfig.SessionID = id
				tr, err := ConnectOrStart(ctx, sessionConfig)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = tr.Stdin.Close(); _ = Shutdown(context.Background(), dir, id) })
				_ = tr.Stdin.(net.Conn).SetReadDeadline(time.Now().Add(5 * time.Second))
				return tr
			}
			a, b := open("resume-a"), open("resume-b")
			resume := func(tr *Transport, id int) {
				t.Helper()
				sendFrame(t, tr, fmt.Sprintf(`{"id":%d,"method":"thread/resume","params":{"threadId":%q}}`, id, tc.thread))
			}
			expect := func(tr *Transport, contains string) {
				t.Helper()
				got := readFrame(t, tr.Stdout.(*bufio.Reader))
				if !bytes.Contains(got, []byte(contains)) {
					t.Fatalf("expected %s, got %s", contains, got)
				}
			}
			resume(a, 1)
			expect(a, `"result"`)
			resume(a, 2)
			expect(a, "thread/closed")
			// The old load ended, but the provider has received a still-unanswered
			// resume on the same thread. A sibling cannot steal that pending claim.
			resume(b, 1)
			expect(b, "already has an active writer")
			sendFrame(t, a, `{"id":3,"method":"model/list"}`)
			if tc.fail {
				expect(a, "fixture refused resume")
			} else {
				expect(a, `"result"`)
			}
			expect(a, `"result"`)
			resume(b, 2)
			if tc.fail {
				expect(b, `"result"`)
			} else {
				expect(b, "already has an active writer")
			}
		})
	}
}

func TestPooledCodexStoppedPendingResumeCannotReportSuccess(t *testing.T) {
	for _, thread := range []string{"resume-stop-pending-ok", "resume-stop-pending-fail"} {
		t.Run(thread, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			dir := t.TempDir()
			cfg := Config{ShareCodex: true, PoolContext: "normal", DataDir: dir, Workdir: t.TempDir(), Env: append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1"), Argv: []string{os.Args[0], "-test.run=TestProviderHelper"}}
			open := func(id string) *Transport {
				t.Helper()
				sessionConfig := cfg
				sessionConfig.SessionID = id
				tr, err := ConnectOrStart(ctx, sessionConfig)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = tr.Stdin.Close(); _ = Shutdown(context.Background(), dir, id) })
				_ = tr.Stdin.(net.Conn).SetReadDeadline(time.Now().Add(8 * time.Second))
				return tr
			}
			a, b := open("resume-stop-a"), open("resume-stop-b")
			pid := requestProviderPID(t, b, 1, "model/list")
			sendFrame(t, a, fmt.Sprintf(`{"id":1,"method":"thread/resume","params":{"threadId":%q}}`, thread))
			sendFrame(t, a, `{"id":2,"method":"account/read"}`)
			_ = readFrame(t, a.Stdout.(*bufio.Reader))
			_ = readFrame(t, a.Stdout.(*bufio.Reader))
			_ = readFrame(t, b.Stdout.(*bufio.Reader))
			// Provider accepted the pending resume before account/read, but has not
			// answered. An unsubscribe now would merely report the earlier notLoaded.
			if err := Shutdown(ctx, dir, "resume-stop-a"); !errors.Is(err, ErrOwnershipInconclusive) {
				t.Fatalf("stop reported success while resume was still pending: %v", err)
			}
			if d, err := readDescriptor(dir, "resume-stop-a"); err != nil || !d.StopUnconfirmed {
				t.Fatalf("lost ownership while resume pending: %v", err)
			}
			sendFrame(t, b, fmt.Sprintf(`{"id":2,"method":"thread/resume","params":{"threadId":%q}}`, thread))
			if got := readFrame(t, b.Stdout.(*bufio.Reader)); !bytes.Contains(got, []byte("already has an active writer")) {
				t.Fatalf("other owner bypassed stopped pending claim: %s", got)
			}
			// The fake app-server finishes the earlier resume only now, on model/list.
			// Late success requires a new unload proof; explicit all-failed initial
			// resume releases only the provisional claim. The B process never changes.
			if requestProviderPID(t, b, 3, "model/list") != pid {
				t.Fatal("pending shutdown killed healthy sibling")
			}
			if thread == "resume-stop-pending-ok" {
				if _, err := readDescriptor(dir, "resume-stop-a"); err != nil {
					t.Fatalf("successful late resume released before new unsubscribe proof: %v", err)
				}
				sendFrame(t, b, fmt.Sprintf(`{"id":31,"method":"thread/resume","params":{"threadId":%q}}`, thread))
				if got := readFrame(t, b.Stdout.(*bufio.Reader)); !bytes.Contains(got, []byte("already has an active writer")) {
					t.Fatalf("sibling acquired thread before new unload proof: %s", got)
				}
				if requestProviderPID(t, b, 32, "model/list") != pid {
					t.Fatal("late unsubscribe killed healthy sibling")
				}
			}
			deadline := time.Now().Add(2 * time.Second)
			for {
				_, descErr := readDescriptor(dir, "resume-stop-a")
				path, _ := lockPath(dir, "resume-stop-a")
				_, lockErr := os.Stat(path)
				if errors.Is(descErr, os.ErrNotExist) && errors.Is(lockErr, os.ErrNotExist) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("settled resume retained stopped ownership: %v,%v", descErr, lockErr)
				}
				time.Sleep(10 * time.Millisecond)
			}
			sendFrame(t, b, fmt.Sprintf(`{"id":4,"method":"thread/resume","params":{"threadId":%q}}`, thread))
			if got := readFrame(t, b.Stdout.(*bufio.Reader)); !bytes.Contains(got, []byte(`"result"`)) {
				t.Fatalf("confirmed stop did not permit new owner: %s", got)
			}
			if requestProviderPID(t, b, 5, "model/list") != pid {
				t.Fatal("settled stop killed healthy sibling")
			}
		})
	}
}
