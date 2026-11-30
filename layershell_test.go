package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFindLayerShellRejectsMissingOverride(t *testing.T) {
	t.Setenv("FOONFILES_LAYER_SHELL_LIB", filepath.Join(t.TempDir(), "does-not-exist.so"))
	if got := findLayerShell(); got != "" {
		t.Errorf("findLayerShell() = %q, want empty string for missing override", got)
	}
}

func TestRestoreLDPreloadAndSentinel(t *testing.T) {
	prevAttempted := preloadAttempted
	t.Cleanup(func() { preloadAttempted = prevAttempted })
	preloadAttempted = false

	t.Setenv("LD_PRELOAD", "/usr/lib/libgtk4-layer-shell.so.0:/orig.so")
	t.Setenv(origPreloadVar, "/orig.so")
	t.Setenv(preloadTriedVar, "1")

	restoreLDPreload()

	if !preloadAttempted {
		t.Error("preloadAttempted should be true after restoreLDPreload")
	}
	if _, ok := os.LookupEnv(preloadTriedVar); ok {
		t.Errorf("%s should be unset", preloadTriedVar)
	}
	if _, ok := os.LookupEnv(origPreloadVar); ok {
		t.Errorf("%s should be unset", origPreloadVar)
	}
	if got := os.Getenv("LD_PRELOAD"); got != "/orig.so" {
		t.Errorf("LD_PRELOAD = %q, want %q", got, "/orig.so")
	}
}
