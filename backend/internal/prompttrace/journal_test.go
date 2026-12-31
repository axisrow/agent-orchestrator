package prompttrace

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTraceCorrelatesOpaqueIDsAcrossWritersAndPrunesExpiredDays(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	expired := filepath.Join(dir, now.AddDate(0, 0, -30).Format(time.DateOnly)+".jsonl")
	if err := os.WriteFile(expired, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	for i, phase := range []Phase{SessionSend, Attempt, Retry, Accepted, StopObserved} {
		e := Event{At: now.Add(time.Duration(i) * time.Second), Phase: phase, Session: "private-session", Delivery: "private-delivery"}
		if phase == SessionSend {
			e.SenderSession = "private-sender"
		}
		if phase == Accepted || phase == StopObserved {
			e.Runtime = "runtime"
			e.ProviderTurn = "provider-turn"
		}
		if phase == StopObserved {
			e.Delivery = ""
		}
		if err := New(dir).Record(e); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(expired); !os.IsNotExist(err) {
		t.Fatalf("expired trace was not pruned: %v", err)
	}
	path := filepath.Join(dir, now.Format(time.DateOnly)+".jsonl")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"private-session", "private-delivery", "provider-turn", "private-sender"} {
		if strings.Contains(string(body), private) {
			t.Fatalf("stored raw identifier %q", private)
		}
	}
	var events []Event
	scanner := bufio.NewScanner(strings.NewReader(string(body)))
	for scanner.Scan() {
		var e Event
		if err := json.Unmarshal(scanner.Bytes(), &e); err != nil {
			t.Fatal(err)
		}
		events = append(events, e)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if len(events) != 5 || events[0].SenderSession != fingerprint("private-sender") || events[0].Delivery == "" {
		t.Fatalf("missing session send: %+v", events)
	}
	for _, event := range events[1:4] {
		if event.Delivery != events[0].Delivery {
			t.Fatalf("unjoinable delivery: %+v", events)
		}
	}
	if events[3].ProviderTurn != events[4].ProviderTurn || events[4].Delivery != "" {
		t.Fatalf("falsely attributed stop: %+v", events)
	}
}
