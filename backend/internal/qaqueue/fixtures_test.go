package qaqueue

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"
)

type synthTask struct {
	ID       string   `json:"id"`
	Issue    string   `json:"issue"`
	Priority int      `json:"priority"`
	OS       string   `json:"os"`
	Harness  string   `json:"harness"`
	Heavy    bool     `json:"heavy"`
	Requires []string `json:"requires,omitempty"`
}

type fakeHost struct {
	ID         string   `json:"id"`
	OS         string   `json:"os"`
	Harnesses  []string `json:"harnesses"`
	Slots      int      `json:"slots"`
	Reserved   int      `json:"reserved"`
	HeavySlots int      `json:"heavySlots"`
}

const fixtureDigest = "fbd381e27e3bcbda69b063af0230ec58dab7fef873dfdcd9897b445b648b2835"

func synthTasks() []synthTask {
	tasks := make([]synthTask, 150)
	for i := range tasks {
		tasks[i] = synthTask{
			ID:       fmt.Sprintf("T%03d", i+1),
			Issue:    fmt.Sprintf("demo/repo#%d", i+1),
			Priority: 150 - i,
			OS:       [...]string{"linux", "macos", "windows"}[(i/3)%3],
			Harness:  [...]string{"claude", "codex"}[i%2],
			Heavy:    i%10 == 0,
		}
		switch i % 3 {
		case 1:
			tasks[i].Requires = []string{tasks[i-1].ID}
		case 2:
			tasks[i].Requires = []string{tasks[i-1].ID, tasks[i-2].ID}
		}
	}
	return tasks
}

func fakeHosts() []fakeHost {
	return []fakeHost{
		{ID: "linux-1", OS: "linux", Harnesses: []string{"claude", "codex"}, Slots: 6, Reserved: 1, HeavySlots: 2},
		{ID: "mac-1", OS: "macos", Harnesses: []string{"claude", "codex"}, Slots: 4, Reserved: 1, HeavySlots: 1},
		{ID: "win-1", OS: "windows", Harnesses: []string{"claude", "codex"}, Slots: 4, Reserved: 1, HeavySlots: 1},
	}
}

func fitsHost(task synthTask, h fakeHost) bool {
	return task.OS == h.OS && slices.Contains(h.Harnesses, task.Harness)
}

func TestFixtureShape(t *testing.T) {
	tasks, hosts := synthTasks(), fakeHosts()
	if len(tasks) != 150 || len(hosts) != 3 {
		t.Fatalf("tasks=%d hosts=%d, want 150 and 3", len(tasks), len(hosts))
	}
	seen := map[string]bool{}
	for i, task := range tasks {
		if task.ID == "" || seen[task.ID] {
			t.Fatalf("task %d: empty or duplicate id %q", i, task.ID)
		}
		for _, dep := range task.Requires {
			if !seen[dep] {
				t.Fatalf("%s requires %q, which is not an earlier task", task.ID, dep)
			}
		}
		seen[task.ID] = true
	}
	hostIDs := map[string]bool{}
	for _, h := range hosts {
		if h.ID == "" || hostIDs[h.ID] || h.Reserved >= h.Slots || h.HeavySlots > h.Slots-h.Reserved || len(h.Harnesses) == 0 {
			t.Fatalf("bad host %+v", h)
		}
		hostIDs[h.ID] = true
	}
}

func TestHostsAndTasksDistinguishThreeOSes(t *testing.T) {
	tasks, hosts := synthTasks(), fakeHosts()
	want := map[string][2]int{"linux-1": {51, 99}, "mac-1": {51, 99}, "win-1": {48, 102}}
	hostsByOS := map[string]int{}
	fits := map[string]int{}
	for _, h := range hosts {
		hostsByOS[h.OS]++
		var counts [2]int
		for _, task := range tasks {
			if !fitsHost(task, h) {
				counts[1]++
				continue
			}
			counts[0]++
			fits[task.ID]++
		}
		if counts != want[h.ID] {
			t.Fatalf("%s: compatible=%d incompatible=%d, want %d and %d", h.ID, counts[0], counts[1], want[h.ID][0], want[h.ID][1])
		}
	}
	if wantOS := map[string]int{"linux": 1, "macos": 1, "windows": 1}; !maps.Equal(hostsByOS, wantOS) {
		t.Fatalf("hosts by OS %v, want %v", hostsByOS, wantOS)
	}
	for _, task := range tasks {
		if fits[task.ID] != 1 {
			t.Fatalf("%s fits %d hosts, want exactly one", task.ID, fits[task.ID])
		}
	}
}

func TestFixtureDigestIsPinned(t *testing.T) {
	b, err := json.Marshal(struct {
		Tasks []synthTask
		Hosts []fakeHost
	}{synthTasks(), fakeHosts()})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	if got := hex.EncodeToString(sum[:]); got != fixtureDigest {
		t.Fatalf("fixture digest %s, pinned %s", got, fixtureDigest)
	}
}
