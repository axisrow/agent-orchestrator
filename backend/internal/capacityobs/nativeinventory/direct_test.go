package nativeinventory

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty/ptyregistry"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/runtimeselect"
	"github.com/aoagents/agent-orchestrator/backend/internal/capacityobs"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/procmem"
)

type fakeObserver struct {
	refs    []ports.FencedRuntimeRef
	handled bool
	facts   ports.RuntimeFacts
	err     error
}

func (f *fakeObserver) ObserveSessionRuntimeEvidence(_ context.Context, ref ports.FencedRuntimeRef) (ports.RuntimeFacts, bool, error) {
	f.refs = append(f.refs, ref)
	return f.facts, f.handled, f.err
}

type directFixture struct {
	reader                                                                  DirectReader
	identity                                                                capacityobs.AdmissionIdentity
	membership                                                              domain.AdmissionOccupancyMembership
	entries                                                                 []ptyregistry.Entry
	records                                                                 map[domain.SessionID]domain.SessionRecord
	starts                                                                  map[int]procmem.Identity
	births                                                                  map[domain.SessionID]BirthReceipt
	observer                                                                *fakeObserver
	t0                                                                      time.Time
	identityReads, membershipReads, registryReads, birthReads, processReads int
}

func newDirectFixture() *directFixture {
	t0 := time.Unix(1_700_000_000, 0).UTC()
	f := &directFixture{
		identity: capacityobs.AdmissionIdentity{HostID: "host", DaemonIncarnation: "daemon", DatabaseIncarnation: "db"},
		t0:       t0,
		membership: domain.AdmissionOccupancyMembership{
			Basis:          domain.AdmissionObservationBasis{WindowID: "w", HostID: "host", DurableFloor: 4, ReservationRevision: 2, CDCSequence: 3, OccupancyDigest: strings.Repeat("a", 64)},
			Workers:        []domain.AdmissionWorkerMember{{ID: "a", Generation: "tui:la"}, {ID: "b", Generation: "tui:lb"}, {ID: "chat", Generation: "chat:lc"}},
			UnlinkedClaims: []string{"claim"},
		},
		entries: []ptyregistry.Entry{
			{SessionID: "b", LaunchID: "lb", PtyHostPID: 102, PipePath: "127.0.0.1:1020", RegisteredAt: t0.Add(-time.Second).Format(time.RFC3339)},
			{SessionID: "a", LaunchID: "la", PtyHostPID: 101, PipePath: "127.0.0.1:1010", RegisteredAt: t0.Add(-time.Second).Format(time.RFC3339)},
		},
		records: map[domain.SessionID]domain.SessionRecord{
			"a":    {ID: "a", Kind: domain.KindWorker, Mode: domain.SessionModeTUI, Metadata: domain.SessionMetadata{RuntimeHandleID: runtimeselect.DirectHandleID("a"), RuntimeLaunchID: "la"}},
			"b":    {ID: "b", Kind: domain.KindWorker, Mode: domain.SessionModeTUI, Metadata: domain.SessionMetadata{RuntimeHandleID: runtimeselect.DirectHandleID("b"), RuntimeLaunchID: "lb"}},
			"chat": {ID: "chat", Kind: domain.KindWorker, Mode: domain.SessionModeChat, Metadata: domain.SessionMetadata{ControllerGeneration: "lc"}},
		},
		starts:   map[int]procmem.Identity{101: {Start: "birth-a"}, 102: {Start: "birth-b"}},
		observer: &fakeObserver{handled: true, facts: ports.RuntimeFacts{Runtime: ports.ProbeAlive, Workload: ports.ProbeAlive}},
	}
	// Independent synthetic launch receipts, not derived from the current
	// process scan when the read happens.
	f.births = map[domain.SessionID]BirthReceipt{
		"a": {Subject: BirthSubject{Identity: f.identity, SessionID: "a", HandleID: runtimeselect.DirectHandleID("a"), LaunchID: "la", Address: "127.0.0.1:1010", PID: 101}, Start: "birth-a"},
		"b": {Subject: BirthSubject{Identity: f.identity, SessionID: "b", HandleID: runtimeselect.DirectHandleID("b"), LaunchID: "lb", Address: "127.0.0.1:1020", PID: 102}, Start: "birth-b"},
	}
	tick := t0
	f.reader = DirectReader{
		WindowID: "w",
		Identity: func(context.Context) (capacityobs.AdmissionIdentity, error) {
			f.identityReads++
			return f.identity, nil
		},
		Membership: func(context.Context, string) (domain.AdmissionOccupancyMembership, error) {
			f.membershipReads++
			return f.membership, nil
		},
		Registry: func(context.Context) ([]ptyregistry.Entry, bool, error) {
			f.registryReads++
			return f.entries, true, nil
		},
		Session: func(_ context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
			rec, ok := f.records[id]
			return rec, ok, nil
		},
		Birth: func(_ context.Context, subject BirthSubject) (BirthReceipt, bool, error) {
			f.birthReads++
			receipt, ok := f.births[subject.SessionID]
			return receipt, ok, nil
		},
		Processes: func(context.Context) (map[int]procmem.Identity, error) { f.processReads++; return f.starts, nil },
		Runtime:   f.observer,
		Clock:     func() time.Time { tick = tick.Add(time.Second); return tick },
	}
	return f
}

func TestDirectReaderExactSubsetNeverCompleteAdmission(t *testing.T) {
	f := newDirectFixture()
	inv, err := f.reader.ScanAdmissionInventory(t.Context())
	if err != nil || inv.Complete || inv.Cached || inv.Disabled || inv.Identity != f.identity ||
		len(inv.Workers) != 2 || inv.Workers[0] != (capacityobs.LogicalWorker{Owner: "db", ID: "a", Generation: "tui:la"}) ||
		inv.Workers[1] != (capacityobs.LogicalWorker{Owner: "db", ID: "b", Generation: "tui:lb"}) {
		t.Fatalf("direct subset=%+v err=%v", inv, err)
	}
	if len(f.observer.refs) != 2 || f.observer.refs[0].Handle.ID != runtimeselect.DirectHandleID("a") ||
		f.observer.refs[0].Generation != "la" || f.observer.refs[1].SessionID != "b" ||
		f.registryReads != 2 || f.processReads != 2 || f.membershipReads != 2 {
		t.Fatalf("wrong exact reads: refs=%+v registry=%d process=%d membership=%d", f.observer.refs, f.registryReads, f.processReads, f.membershipReads)
	}
	// The unsupported Chat worker and unresolved claim stay in the durable
	// floor. Two verified direct workers do not make a host-wide inventory.
	o := capacityobs.ObserveAdmission(t.Context(), f.identity, capacityobs.AdmissionPolicy{WindowID: "w", MaxWorkers: 8, MaxAge: time.Minute}, f.reader, f.reader.Clock)
	if c, ok := o.CapacityFor(f.identity, "w", f.reader.Clock()); ok || c.Complete {
		t.Fatalf("partial direct subset authorized capacity: %+v %+v", o, c)
	}
}

func TestDirectReaderMissingAndEmptyRegistryNeverComplete(t *testing.T) {
	f := newDirectFixture()
	f.membership.Workers = []domain.AdmissionWorkerMember{{ID: "chat", Generation: "chat:lc"}}
	f.membership.Basis.DurableFloor = 2
	f.entries = nil
	if inv, err := f.reader.ScanAdmissionInventory(t.Context()); !errors.Is(err, ErrDirectInventoryUnproven) || inv.Complete || len(f.observer.refs) != 0 {
		t.Fatalf("missing registry treated as complete: %+v %v", inv, err)
	}
	f.entries = []ptyregistry.Entry{}
	inv, err := f.reader.ScanAdmissionInventory(t.Context())
	if err != nil || inv.Complete || inv.Workers == nil || len(inv.Workers) != 0 || f.processReads != 0 || len(f.observer.refs) != 0 {
		t.Fatalf("explicit empty registry not an empty direct-only subset: %+v %v", inv, err)
	}
}

func TestDirectReaderRejectsUnknownBeforeStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*directFixture)
	}{
		{"missing registry file", func(f *directFixture) { f.entries = nil }},
		{"incomplete registry", func(f *directFixture) {
			f.reader.Registry = func(context.Context) ([]ptyregistry.Entry, bool, error) { return f.entries, false, nil }
		}},
		{"registry read error", func(f *directFixture) {
			f.reader.Registry = func(context.Context) ([]ptyregistry.Entry, bool, error) { return nil, false, errors.New("fixture") }
		}},
		{"duplicate session", func(f *directFixture) { f.entries = append(f.entries, f.entries[0]) }},
		{"shared PID", func(f *directFixture) { f.entries[0].PtyHostPID = f.entries[1].PtyHostPID }},
		{"shared address", func(f *directFixture) { f.entries[0].PipePath = f.entries[1].PipePath }},
		{"equivalent shared IPv6 address", func(f *directFixture) {
			f.entries[0].PipePath = "[::1]:1010"
			f.entries[1].PipePath = "[0:0:0:0:0:0:0:1]:1010"
		}},
		{"remote address", func(f *directFixture) { f.entries[0].PipePath = "192.0.2.1:1234" }},
		{"unresolved PID", func(f *directFixture) {
			f.entries[0].PtyHostPID = 0
			f.entries[0].PipePath = ptyregistry.UnresolvedPipePath
		}},
		{"future registry time", func(f *directFixture) { f.entries[0].RegisteredAt = f.t0.Add(time.Hour).Format(time.RFC3339) }},
		{"missing registry time", func(f *directFixture) { f.entries[0].RegisteredAt = "" }},
		{"wrong registry launch", func(f *directFixture) { f.entries[0].LaunchID = "old" }},
		{"missing expected direct row", func(f *directFixture) { f.entries = f.entries[:1] }},
		{"foreign registry row", func(f *directFixture) {
			e := f.entries[0]
			e.SessionID = "foreign"
			e.PtyHostPID = 103
			e.PipePath = "127.0.0.1:1030"
			f.entries = append(f.entries, e)
		}},
		{"legacy handle with direct registry", func(f *directFixture) {
			rec := f.records["a"]
			rec.Metadata.RuntimeHandleID = "a"
			f.records["a"] = rec
		}},
		{"foreign direct handle", func(f *directFixture) {
			rec := f.records["a"]
			rec.Metadata.RuntimeHandleID = runtimeselect.DirectHandleID("other")
			f.records["a"] = rec
		}},
		{"worker replaced", func(f *directFixture) {
			rec := f.records["a"]
			rec.Metadata.RuntimeLaunchID = "new"
			f.records["a"] = rec
		}},
		{"worker terminated", func(f *directFixture) { rec := f.records["a"]; rec.IsTerminated = true; f.records["a"] = rec }},
		{"wrong worker kind", func(f *directFixture) {
			rec := f.records["a"]
			rec.Kind = domain.KindOrchestrator
			f.records["a"] = rec
		}},
		{"duplicate durable member", func(f *directFixture) { f.membership.Workers[1] = f.membership.Workers[0] }},
		{"duplicate claim", func(f *directFixture) {
			f.membership.UnlinkedClaims = append(f.membership.UnlinkedClaims, "claim")
			f.membership.Basis.DurableFloor++
		}},
		{"unconfirmed birth", func(f *directFixture) {
			f.reader.Birth = func(context.Context, BirthSubject) (BirthReceipt, bool, error) { return BirthReceipt{}, false, nil }
		}},
		{"foreign birth generation", func(f *directFixture) {
			f.reader.Birth = func(_ context.Context, s BirthSubject) (BirthReceipt, bool, error) {
				s.LaunchID = "other"
				return BirthReceipt{Subject: s, Start: "birth-a"}, true, nil
			}
		}},
		{"foreign birth PID", func(f *directFixture) {
			f.reader.Birth = func(_ context.Context, s BirthSubject) (BirthReceipt, bool, error) {
				s.PID++
				return BirthReceipt{Subject: s, Start: "birth-a"}, true, nil
			}
		}},
		{"foreign birth address", func(f *directFixture) {
			f.reader.Birth = func(_ context.Context, s BirthSubject) (BirthReceipt, bool, error) {
				s.Address = "127.0.0.1:999"
				return BirthReceipt{Subject: s, Start: "birth-a"}, true, nil
			}
		}},
		{"foreign birth incarnation", func(f *directFixture) {
			f.reader.Birth = func(_ context.Context, s BirthSubject) (BirthReceipt, bool, error) {
				s.Identity.DatabaseIncarnation = "db-other"
				return BirthReceipt{Subject: s, Start: "birth-a"}, true, nil
			}
		}},
		{"PID recycled before observation", func(f *directFixture) {
			f.reader.Processes = func(context.Context) (map[int]procmem.Identity, error) {
				return map[int]procmem.Identity{101: {Start: "new"}, 102: {Start: "birth-b"}}, nil
			}
		}},
		{"PID birth unreadable", func(f *directFixture) {
			f.reader.Processes = func(context.Context) (map[int]procmem.Identity, error) {
				return map[int]procmem.Identity{101: {}, 102: {Start: "birth-b"}}, nil
			}
		}},
		{"process scan fails", func(f *directFixture) {
			f.reader.Processes = func(context.Context) (map[int]procmem.Identity, error) { return nil, errors.New("fixture") }
		}},
		{"identity absent", func(f *directFixture) { f.identity.DaemonIncarnation = "" }},
		{"malformed basis", func(f *directFixture) { f.membership.Basis.OccupancyDigest = "bad" }},
		{"nil runtime", func(f *directFixture) { f.reader.Runtime = nil }},
		{"no recorded birth source", func(f *directFixture) { f.reader.Birth = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDirectFixture()
			tc.edit(f)
			inv, err := f.reader.ScanAdmissionInventory(t.Context())
			if !errors.Is(err, ErrDirectInventoryUnproven) || inv.Complete || len(inv.Workers) != 0 || len(f.observer.refs) != 0 {
				t.Fatalf("unproven direct source reached status or claimed evidence: %+v err=%v refs=%+v", inv, err, f.observer.refs)
			}
		})
	}
}

func TestDirectReaderRejectsChangesAndUnknownStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*directFixture)
	}{
		{"unsupported runtime observer", func(f *directFixture) { f.observer.handled = false }},
		{"status read failure", func(f *directFixture) { f.observer.err = errors.New("fixture") }},
		{"workload unconfirmed", func(f *directFixture) { f.observer.facts.Workload = ports.ProbeFailed }},
		{"dead workload still retains floor", func(f *directFixture) { f.observer.facts.Workload = ports.ProbeDead }},
		{"other generation status", func(f *directFixture) { f.observer.facts.LaunchID = "old" }},
		{"birth replaced after probes", func(f *directFixture) {
			f.reader.Processes = func(context.Context) (map[int]procmem.Identity, error) {
				f.processReads++
				if f.processReads == 2 {
					return map[int]procmem.Identity{101: {Start: "new"}, 102: {Start: "birth-b"}}, nil
				}
				return f.starts, nil
			}
		}},
		{"registry removed after probes", func(f *directFixture) {
			f.reader.Registry = func(context.Context) ([]ptyregistry.Entry, bool, error) {
				f.registryReads++
				if f.registryReads == 2 {
					return nil, true, nil
				}
				return f.entries, true, nil
			}
		}},
		{"registry address changed", func(f *directFixture) {
			f.reader.Registry = func(context.Context) ([]ptyregistry.Entry, bool, error) {
				f.registryReads++
				if f.registryReads == 2 {
					f.entries[0].PipePath = "127.0.0.1:999"
				}
				return f.entries, true, nil
			}
		}},
		{"DB ABA after probes", func(f *directFixture) {
			f.reader.Membership = func(context.Context, string) (domain.AdmissionOccupancyMembership, error) {
				f.membershipReads++
				if f.membershipReads == 2 {
					f.membership.Basis.CDCSequence++
				}
				return f.membership, nil
			}
		}},
		{"daemon replaced after probes", func(f *directFixture) {
			f.reader.Identity = func(context.Context) (capacityobs.AdmissionIdentity, error) {
				f.identityReads++
				if f.identityReads >= 3 {
					f.identity.DaemonIncarnation = "replacement"
				}
				return f.identity, nil
			}
		}},
		{"clock regressed", func(f *directFixture) {
			n := 0
			f.reader.Clock = func() time.Time {
				n++
				if n == 1 {
					return f.t0
				}
				return f.t0.Add(-time.Second)
			}
		}},
		{"database replaced after probes", func(f *directFixture) {
			f.reader.Identity = func(context.Context) (capacityobs.AdmissionIdentity, error) {
				f.identityReads++
				if f.identityReads >= 3 {
					f.identity.DatabaseIncarnation = "replacement"
				}
				return f.identity, nil
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDirectFixture()
			tc.edit(f)
			inv, err := f.reader.ScanAdmissionInventory(t.Context())
			if !errors.Is(err, ErrDirectInventoryUnproven) || inv.Complete || len(inv.Workers) != 0 || len(f.observer.refs) == 0 {
				t.Fatalf("unproven final observation=%+v err=%v refs=%+v", inv, err, f.observer.refs)
			}
		})
	}
}

func TestDirectReaderCanceledBeforeAnyRead(t *testing.T) {
	f := newDirectFixture()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	inv, err := f.reader.ScanAdmissionInventory(ctx)
	if !errors.Is(err, ErrDirectInventoryUnproven) || inv.Complete || f.identityReads != 0 || f.registryReads != 0 ||
		f.membershipReads != 0 || f.processReads != 0 || len(f.observer.refs) != 0 {
		t.Fatalf("cancelled scan touched a source: %+v %v", inv, err)
	}
}
