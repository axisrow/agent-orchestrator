// Package prompttrace records delivery evidence without storing prompt contents.
package prompttrace

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const retentionDays = 30

// Phase identifies an observed delivery boundary.
type Phase string

// The phases distinguish write attempts from confirmed provider activity.
const (
	// SessionSend links a cooperative automation sender to its delivery.
	// Only Attempt and Accepted establish the later write and hook boundaries.
	SessionSend  Phase = "session_send"
	Attempt      Phase = "attempt"
	Retry        Phase = "retry"
	Accepted     Phase = "accepted"
	StopObserved Phase = "stop_observed"
)

// Event contains only metadata, never prompt contents.
type Event struct {
	At            time.Time `json:"at"`
	Phase         Phase     `json:"phase"`
	Session       string    `json:"session"`
	SenderSession string    `json:"sender_session,omitempty"`
	Delivery      string    `json:"delivery,omitempty"`
	Runtime       string    `json:"runtime,omitempty"`
	ProviderTurn  string    `json:"provider_turn,omitempty"`
}

// Journal appends local delivery metadata partitioned by UTC day.
type Journal struct {
	mu            sync.Mutex
	dir           string
	lastPrunedDay string
}

// New constructs a journal without touching the filesystem.
func New(dir string) *Journal { return &Journal{dir: dir} }

// Opaque ids can be supplied by callers. Fingerprint them instead of writing
// arbitrary strings to disk. Equal ids still join across restarts.
func fingerprint(id string) string {
	if id == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:16])
}

// Record fingerprints supplied IDs and appends the event to its UTC-day file.
func (j *Journal) Record(event Event) error {
	if j == nil || event.Session == "" {
		return nil
	}
	switch event.Phase {
	case SessionSend, Attempt, Retry, Accepted:
		if event.Delivery == "" {
			return nil
		}
	case StopObserved:
		// A Stop without a provider turn is useful as a timeline marker, but is
		// never claimed as completion of a particular delivery.
		if event.Runtime == "" {
			return nil
		}
	default:
		return fmt.Errorf("unknown prompt trace phase")
	}
	event.At = event.At.UTC()
	event.Session = fingerprint(event.Session)
	event.SenderSession = fingerprint(event.SenderSession)
	event.Delivery = fingerprint(event.Delivery)
	event.Runtime = fingerprint(event.Runtime)
	event.ProviderTurn = fingerprint(event.ProviderTurn)
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := os.MkdirAll(j.dir, 0o700); err != nil {
		return err
	}
	day := event.At.Format(time.DateOnly)
	if day != j.lastPrunedDay {
		if err := j.prune(event.At); err != nil {
			return err
		}
		j.lastPrunedDay = day
	}
	f, err := os.OpenFile(filepath.Join(j.dir, day+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(f).Encode(event)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// Prune also runs when the daemon starts and while idle.
func (j *Journal) Prune(now time.Time) error {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.prune(now.UTC())
}

func (j *Journal) prune(now time.Time) error {
	entries, err := os.ReadDir(j.dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	keepFrom := now.AddDate(0, 0, 1-retentionDays).Format(time.DateOnly)
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		if len(name) != len("2006-01-02.jsonl") || filepath.Ext(name) != ".jsonl" {
			continue
		}
		day := name[:len(time.DateOnly)]
		if _, err := time.Parse(time.DateOnly, day); err != nil || day >= keepFrom {
			continue
		}
		if err := os.Remove(filepath.Join(j.dir, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
