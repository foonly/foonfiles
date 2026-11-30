package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"codeberg.org/puregotk/purego"
)

// gtk4-layer-shell must be loaded before libwayland-client, but puregotk
// dlopens GTK (and with it libwayland-client) in package init, before main
// runs. So if it isn't preloaded yet, re-exec ourselves with LD_PRELOAD set.
var layerShellCandidates = []string{
	"/usr/lib/libgtk4-layer-shell.so.0",
	"/usr/lib64/libgtk4-layer-shell.so.0",
	"/usr/lib/x86_64-linux-gnu/libgtk4-layer-shell.so.0",
	"/usr/lib/aarch64-linux-gnu/libgtk4-layer-shell.so.0",
}

// layerShellMapped reports whether lib is already loaded into this process
// (i.e. we are the re-exec'd child).
func layerShellMapped(lib string) bool {
	maps, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		return false
	}
	real, err := filepath.EvalSymlinks(lib)
	if err != nil {
		real = lib
	}
	return strings.Contains(string(maps), real)
}

func findLayerShell() string {
	if p := os.Getenv("FOONFILES_LAYER_SHELL_LIB"); p != "" {
		if _, err := os.Stat(p); err != nil {
			fmt.Fprintf(os.Stderr, "foonfiles: FOONFILES_LAYER_SHELL_LIB=%q: %v\n", p, err)
			return ""
		}
		return p
	}
	for _, p := range layerShellCandidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// ensureLayerShellPreloaded re-execs the process with gtk4-layer-shell in
// LD_PRELOAD if it isn't there already. Returns the library path.
func ensureLayerShellPreloaded() string {
	lib := findLayerShell()
	if lib == "" {
		fmt.Fprintln(os.Stderr, "foonfiles: libgtk4-layer-shell.so.0 not found (set FOONFILES_LAYER_SHELL_LIB)")
		os.Exit(1)
	}
	if layerShellMapped(lib) || os.Getenv("FOONFILES_NO_PRELOAD") != "" {
		return lib
	}
	if preloadAttempted {
		fmt.Fprintf(os.Stderr, "foonfiles: %s is still not mapped after re-exec; continuing without preload\n", lib)
		return lib
	}
	pre := os.Getenv("LD_PRELOAD")
	os.Setenv(origPreloadVar, pre)
	os.Setenv(preloadTriedVar, "1")
	if pre != "" {
		pre = lib + ":" + pre
	} else {
		pre = lib
	}
	os.Setenv("LD_PRELOAD", pre)
	exe, err := os.Executable()
	if err != nil {
		exe = "/proc/self/exe"
	}
	err = syscall.Exec(exe, os.Args, os.Environ())
	fmt.Fprintf(os.Stderr, "foonfiles: re-exec with LD_PRELOAD failed: %v\n", err)
	os.Exit(1)
	return ""
}

const (
	// origPreloadVar carries the user's LD_PRELOAD across the re-exec, so that
	// it can be restored and programs we launch don't inherit gtk4-layer-shell.
	origPreloadVar = "FOONFILES_ORIG_LD_PRELOAD"
	// preloadTriedVar prevents an infinite re-exec loop if LD_PRELOAD fails to
	// map the library.
	preloadTriedVar = "FOONFILES_PRELOAD_TRIED"
)

var preloadAttempted bool

// restoreLDPreload undoes the re-exec's LD_PRELOAD for child processes. The
// library stays loaded in this process; only the environment changes.
func restoreLDPreload() {
	if _, ok := os.LookupEnv(preloadTriedVar); ok {
		preloadAttempted = true
		os.Unsetenv(preloadTriedVar)
	}
	orig, ok := os.LookupEnv(origPreloadVar)
	if !ok {
		return
	}
	os.Unsetenv(origPreloadVar)
	if orig == "" {
		os.Unsetenv("LD_PRELOAD")
	} else {
		os.Setenv("LD_PRELOAD", orig)
	}
}

const (
	layerOverlay          = 3
	edgeTop               = 2
	keyboardModeExclusive = 1
)

var (
	layerIsSupported      func() bool
	layerInitForWindow    func(win uintptr)
	layerSetNamespace     func(win uintptr, ns string)
	layerSetLayer         func(win uintptr, layer int32)
	layerSetAnchor        func(win uintptr, edge int32, anchor bool)
	layerSetMargin        func(win uintptr, edge int32, margin int32)
	layerSetKeyboardMode  func(win uintptr, mode int32)
	layerSetExclusiveZone func(win uintptr, zone int32)
)

func loadLayerShell(lib string) {
	h, err := purego.Dlopen(lib, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		panic(err)
	}
	purego.RegisterLibFunc(&layerIsSupported, h, "gtk_layer_is_supported")
	purego.RegisterLibFunc(&layerInitForWindow, h, "gtk_layer_init_for_window")
	purego.RegisterLibFunc(&layerSetNamespace, h, "gtk_layer_set_namespace")
	purego.RegisterLibFunc(&layerSetLayer, h, "gtk_layer_set_layer")
	purego.RegisterLibFunc(&layerSetAnchor, h, "gtk_layer_set_anchor")
	purego.RegisterLibFunc(&layerSetMargin, h, "gtk_layer_set_margin")
	purego.RegisterLibFunc(&layerSetKeyboardMode, h, "gtk_layer_set_keyboard_mode")
	purego.RegisterLibFunc(&layerSetExclusiveZone, h, "gtk_layer_set_exclusive_zone")
}

// setupLayerShell makes win a top-anchored, horizontally centered overlay
// surface with exclusive keyboard focus. Must be called before Present.
func setupLayerShell(win uintptr, topMargin int32) {
	if !layerIsSupported() {
		fmt.Fprintln(os.Stderr, "foonfiles: compositor does not support layer-shell; using a normal window")
		return
	}
	layerInitForWindow(win)
	layerSetNamespace(win, "foonfiles-launcher")
	layerSetLayer(win, layerOverlay)
	layerSetAnchor(win, edgeTop, true)
	layerSetMargin(win, edgeTop, topMargin)
	layerSetKeyboardMode(win, keyboardModeExclusive)
	layerSetExclusiveZone(win, -1)
}
