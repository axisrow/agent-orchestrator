package domain

import (
	"strings"
	"testing"
	"time"
)

func TestStandaloneShellInputGenerationBoundToLifetime(t *testing.T) {
	handle := "shellterm-1234567890abcdef"
	t0 := time.Unix(100, 1234).UTC()
	g := StandaloneShellInputGeneration(handle, "run-A", t0)
	if !ValidStandaloneShellInputGeneration(g) || strings.Contains(g, handle) || g != StandaloneShellInputGeneration(handle, "run-A", t0) {
		t.Fatal("invalid stable opaque generation")
	}
	for _, next := range []string{StandaloneShellInputGeneration(handle, "run-B", t0), StandaloneShellInputGeneration(handle, "run-A", t0.Add(time.Nanosecond)), StandaloneShellInputGeneration("shellterm-0000000000000000", "run-A", t0)} {
		if next == g || !ValidStandaloneShellInputGeneration(next) {
			t.Fatal("lifetime not fenced")
		}
	}
	for _, invalid := range []string{StandaloneShellInputGeneration("other", "run-A", t0), StandaloneShellInputGeneration(handle, "", t0), StandaloneShellInputGeneration(handle, "run-A", time.Time{})} {
		if invalid != "" {
			t.Fatal("unknown identity got generation")
		}
	}
}
