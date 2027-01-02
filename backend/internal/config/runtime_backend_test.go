package config

import (
	"runtime"
	"testing"
)

func TestLoadRuntimeBackend(t *testing.T) {
	t.Setenv("AO_RUNTIME_BACKEND", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := RuntimeBackendTmux
	if runtime.GOOS == "windows" {
		want = RuntimeBackendNative
	}
	if cfg.RuntimeBackend != want {
		t.Fatal(cfg.RuntimeBackend, want)
	}
	t.Setenv("AO_RUNTIME_BACKEND", "native")
	cfg, err = Load()
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		if err != nil || cfg.RuntimeBackend != RuntimeBackendNative {
			t.Fatal(cfg.RuntimeBackend, err)
		}
	}
	t.Setenv("AO_RUNTIME_BACKEND", "typo")
	if _, err = Load(); err == nil {
		t.Fatal("invalid choice accepted")
	}
}
