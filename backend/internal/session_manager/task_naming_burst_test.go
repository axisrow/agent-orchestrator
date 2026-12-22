package sessionmanager

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestTaskNamingWaitsOnlyForAnObservedSpawnBurst(t *testing.T) {
	for _, mode := range []string{"single", "burst", "cap", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				called := make(chan time.Time, 1)
				launcher := &taskNamingLauncher{
					result:   `{"title":"Fix login","slug":"ai-name"}`,
					onNaming: func() { called <- time.Now() },
				}
				m, st, _ := newChatManager(t, launcher)
				m.taskNamingBurst.noteSpawn()
				if mode != "single" {
					m.taskNamingBurst.noteSpawn()
				}
				started := time.Now()
				cfg := asyncChatSpawnConfig("Fix login")
				cfg.NameFromPrompt = true
				wait, cancel := m.startTaskNaming(cfg, domain.SessionRecord{ID: "mer-1", Harness: cfg.Harness}, st.projects["mer"].Config)
				defer cancel()
				assertNotCalled := func() {
					t.Helper()
					synctest.Wait()
					select {
					case at := <-called:
						t.Fatalf("provider started during burst after %v", at.Sub(started))
					default:
					}
				}
				var want time.Duration
				switch mode {
				case "single":
					// A lone launch never pays the quiet window.
				case "burst":
					assertNotCalled()
					time.Sleep(3 * time.Second)
					m.taskNamingBurst.noteSpawn()
					time.Sleep(4 * time.Second)
					assertNotCalled()
					want = 8 * time.Second
				case "cap":
					assertNotCalled()
					for range 6 {
						time.Sleep(4 * time.Second)
						m.taskNamingBurst.noteSpawn()
						assertNotCalled()
					}
					want = taskNamingMaxQuietWait
				case "cancel":
					assertNotCalled()
					cancel()
					if got := wait().Slug; got != "fix-login" {
						t.Fatalf("cancel fallback = %q", got)
					}
					assertNotCalled()
					if len(m.taskNamingSlots) != 0 {
						t.Fatal("canceled wait retained a naming slot")
					}
					return
				}
				if got := wait().Slug; got != "ai-name" {
					t.Fatalf("generated slug = %q", got)
				}
				if got := (<-called).Sub(started); got != want {
					t.Fatalf("provider start after %v, want %v", got, want)
				}
			})
		})
	}
}
