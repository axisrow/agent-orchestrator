package nativeinventory

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/capacityobs"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestProcessLocalIdentityDistinctDaemonAndStoreLifetime(t *testing.T) {
	db := strings.Repeat("a", 32)
	open := true
	reader := func() (string, bool) { return db, open }
	a, err := NewProcessLocalIdentity("host", reader)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewProcessLocalIdentity("host", reader)
	if err != nil {
		t.Fatal(err)
	}
	one, err := a.Current(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	scope, ok := a.BirthScope(t.Context())
	if !ok || scope != runtimeBirthScope(one) {
		t.Fatalf("birth scope %+v %v", scope, ok)
	}
	two, err := a.Current(t.Context())
	if err != nil || one != two {
		t.Fatalf("same lifetime changed: %+v %+v %v", one, two, err)
	}
	other, err := b.Current(t.Context())
	if err != nil || other.DaemonIncarnation == one.DaemonIncarnation || other.DatabaseIncarnation != one.DatabaseIncarnation {
		t.Fatalf("new daemon not distinct: %+v %+v %v", one, other, err)
	}
	db = strings.Repeat("b", 32)
	reopened, err := a.Current(t.Context())
	if err != nil || reopened.DatabaseIncarnation == one.DatabaseIncarnation || reopened.DaemonIncarnation != one.DaemonIncarnation {
		t.Fatalf("new store not distinct: %+v %+v %v", one, reopened, err)
	}
	open = false
	if id, err := a.Current(t.Context()); !errors.Is(err, ErrDirectInventoryUnproven) || id != (capacityobs.AdmissionIdentity{}) {
		t.Fatalf("closed store returned identity %+v %v", id, err)
	}
}

func TestProcessLocalIdentityMissingOrMalformed(t *testing.T) {
	if _, err := NewProcessLocalIdentity("", func() (string, bool) { return "", false }); !errors.Is(err, ErrDirectInventoryUnproven) {
		t.Fatalf("missing host %v", err)
	}
	if _, err := NewProcessLocalIdentity("host", nil); !errors.Is(err, ErrDirectInventoryUnproven) {
		t.Fatalf("missing reader %v", err)
	}
	for _, db := range []string{"", "small", strings.Repeat("g", 32), strings.Repeat("A", 32)} {
		s, err := NewProcessLocalIdentity("host", func() (string, bool) { return db, true })
		if err != nil {
			t.Fatal(err)
		}
		if id, err := s.Current(t.Context()); !errors.Is(err, ErrDirectInventoryUnproven) || id != (capacityobs.AdmissionIdentity{}) {
			t.Fatalf("malformed %q returned identity %+v %v", db, id, err)
		}
	}
	calls := 0
	s, err := NewProcessLocalIdentity("host", func() (string, bool) { calls++; return strings.Repeat("a", 32), true })
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Current(ctx); !errors.Is(err, ErrDirectInventoryUnproven) || calls != 0 {
		t.Fatalf("cancelled read %v calls=%d", err, calls)
	}
}

type recordedBirthFake struct {
	receipt ports.OwnedRuntimeBirth
	refs    []ports.FencedRuntimeRef
	found   bool
	onRead  func()
}

func (f *recordedBirthFake) ReadOwnedRuntimeBirth(_ context.Context, ref ports.FencedRuntimeRef) (ports.OwnedRuntimeBirth, bool) {
	f.refs = append(f.refs, ref)
	if f.onRead != nil {
		f.onRead()
	}
	return f.receipt, f.found
}

func TestOwnedBirthSourceExactCurrentIncarnationAndReceipt(t *testing.T) {
	id := capacityobs.AdmissionIdentity{HostID: "host", DaemonIncarnation: "daemon", DatabaseIncarnation: "db"}
	subject := BirthSubject{Identity: id, SessionID: "worker", HandleID: "ptyhost-v1:worker", LaunchID: "launch", Address: "127.0.0.1:1234", PID: 42}
	for _, tc := range []struct {
		name  string
		valid bool
		edit  func(*recordedBirthFake, *capacityobs.AdmissionIdentity, *BirthSubject)
	}{
		{"exact", true, func(*recordedBirthFake, *capacityobs.AdmissionIdentity, *BirthSubject) {}},
		{"missing receipt", false, func(f *recordedBirthFake, _ *capacityobs.AdmissionIdentity, _ *BirthSubject) { f.found = false }},
		{"wrong session", false, func(f *recordedBirthFake, _ *capacityobs.AdmissionIdentity, _ *BirthSubject) {
			f.receipt.SessionID = "foreign"
		}},
		{"wrong generation", false, func(f *recordedBirthFake, _ *capacityobs.AdmissionIdentity, _ *BirthSubject) {
			f.receipt.Generation = "old"
		}},
		{"wrong handle", false, func(f *recordedBirthFake, _ *capacityobs.AdmissionIdentity, _ *BirthSubject) {
			f.receipt.HandleID = "worker"
		}},
		{"wrong PID", false, func(f *recordedBirthFake, _ *capacityobs.AdmissionIdentity, _ *BirthSubject) { f.receipt.PID++ }},
		{"wrong address", false, func(f *recordedBirthFake, _ *capacityobs.AdmissionIdentity, _ *BirthSubject) {
			f.receipt.Address = "127.0.0.1:9999"
		}},
		{"old receipt after store replaced, subject/current both new", false, func(_ *recordedBirthFake, i *capacityobs.AdmissionIdentity, s *BirthSubject) {
			i.DatabaseIncarnation = "reopened"
			s.Identity = *i
		}},
		{"old receipt after daemon replaced, subject/current both new", false, func(_ *recordedBirthFake, i *capacityobs.AdmissionIdentity, s *BirthSubject) {
			i.DaemonIncarnation = "replacement"
			s.Identity = *i
		}},
		{"unknown birth", false, func(f *recordedBirthFake, _ *capacityobs.AdmissionIdentity, _ *BirthSubject) { f.receipt.Start = "" }},
		{"stale store before read", false, func(_ *recordedBirthFake, i *capacityobs.AdmissionIdentity, _ *BirthSubject) {
			i.DatabaseIncarnation = "reopened"
		}},
		{"store replaced during read", false, func(f *recordedBirthFake, i *capacityobs.AdmissionIdentity, _ *BirthSubject) {
			f.onRead = func() { i.DatabaseIncarnation = "reopened" }
		}},
		{"daemon replaced during read", false, func(f *recordedBirthFake, i *capacityobs.AdmissionIdentity, _ *BirthSubject) {
			f.onRead = func() { i.DaemonIncarnation = "new" }
		}},
		{"malformed subject", false, func(_ *recordedBirthFake, _ *capacityobs.AdmissionIdentity, s *BirthSubject) { s.LaunchID = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := id
			s := subject
			f := &recordedBirthFake{found: true, receipt: ports.OwnedRuntimeBirth{
				Scope: runtimeBirthScope(s.Identity), SessionID: s.SessionID, HandleID: s.HandleID, Generation: s.LaunchID, Address: s.Address, PID: s.PID, Start: "recorded-birth",
			}}
			tc.edit(f, &current, &s)
			read := OwnedBirthSource(func(context.Context) (capacityobs.AdmissionIdentity, error) { return current, nil }, f)
			b, ok, err := read(t.Context(), s)
			if tc.valid {
				if err != nil || !ok || b.Subject != s || b.Start != "recorded-birth" || len(f.refs) != 1 || f.refs[0].Handle.ID != s.HandleID {
					t.Fatalf("receipt %+v %v %v refs=%+v", b, ok, err, f.refs)
				}
			} else if ok || !errors.Is(err, ErrDirectInventoryUnproven) || b != (BirthReceipt{}) {
				t.Fatalf("unsafe receipt %+v %v %v", b, ok, err)
			}
		})
	}
}
