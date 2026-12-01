package main

import (
	"runtime"
	"sync"

	"codeberg.org/puregotk/purego"
	"codeberg.org/puregotk/puregotk/pkg/core"
	"codeberg.org/puregotk/puregotk/v4/gdk"
	"codeberg.org/puregotk/puregotk/v4/glib"
)

// GTK must only ever be used from the main OS thread.
func init() { runtime.LockOSThread() }

// Background goroutines hand work to the GTK main thread through runOnMain.
// It uses one shared idle callback: purego can only create a limited number
// of C callbacks, so code must never create a fresh one per call.
var (
	mainMu      sync.Mutex
	mainPending []func()
	mainIdleFn  glib.SourceFunc = func(uintptr) bool {
		mainMu.Lock()
		jobs := mainPending
		mainPending = nil
		mainMu.Unlock()
		for _, j := range jobs {
			j()
		}
		return false // one-shot; runOnMain re-arms it
	}
)

// runOnMain queues f to run on the GTK main thread. Safe from any goroutine.
func runOnMain(f func()) {
	mainMu.Lock()
	first := len(mainPending) == 0
	mainPending = append(mainPending, f)
	mainMu.Unlock()
	if first {
		glib.IdleAdd(&mainIdleFn, 0)
	}
}

// keepalive holds signal callbacks: puregotk takes them by pointer, so they
// must stay referenced for as long as the widget can emit the signal.
var keepalive []any

func keep(cbs ...any) { keepalive = append(keepalive, cbs...) }

// A few GLib calls that puregotk doesn't wrap usefully (string-array returns,
// NULL interface arguments) are bound directly here.
var (
	xCmdlineGetArguments  func(cmdline uintptr, argc *int32) uintptr
	xAppLaunchCtxNotifyID func(ctx, info, files uintptr) uintptr
	xMenuAppendSection    func(menu, label, section uintptr)
	xPictureSetPaintable  func(picture, paintable uintptr)
	xStrfreev             func(uintptr)
	xFree                 func(uintptr)
)

func init() {
	gio, err := purego.Dlopen("libgio-2.0.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		panic(err)
	}
	glibLib, err := purego.Dlopen("libglib-2.0.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		panic(err)
	}
	gtkLib, err := purego.Dlopen("libgtk-4.so.1", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		panic(err)
	}
	purego.RegisterLibFunc(&xCmdlineGetArguments, gio, "g_application_command_line_get_arguments")
	purego.RegisterLibFunc(&xAppLaunchCtxNotifyID, gio, "g_app_launch_context_get_startup_notify_id")
	purego.RegisterLibFunc(&xMenuAppendSection, gio, "g_menu_append_section")
	purego.RegisterLibFunc(&xPictureSetPaintable, gtkLib, "gtk_picture_set_paintable")
	purego.RegisterLibFunc(&xStrfreev, glibLib, "g_strfreev")
	purego.RegisterLibFunc(&xFree, glibLib, "g_free")
}

// cmdlineArgs returns the argv of a GApplicationCommandLine, which may come
// from another (remote) foonfiles process.
func cmdlineArgs(cmdline uintptr) []string {
	var argc int32
	p := xCmdlineGetArguments(cmdline, &argc)
	if p == 0 {
		return nil
	}
	defer xStrfreev(p)
	return core.GoStringSlice(p)
}

// activationToken asks the compositor for an xdg-activation token, which lets
// a window we cause to open (or raise) take focus. Returns "" on failure.
func activationToken() string {
	d := gdk.DisplayGetDefault()
	if d == nil {
		return ""
	}
	ctx := d.GetAppLaunchContext()
	if ctx == nil {
		return ""
	}
	defer ctx.Unref()
	p := xAppLaunchCtxNotifyID(ctx.GoPointer(), 0, 0)
	if p == 0 {
		return ""
	}
	defer xFree(p)
	return core.GoString(p)
}
