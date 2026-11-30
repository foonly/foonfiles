package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"codeberg.org/puregotk/puregotk/v4/gdk"
	"codeberg.org/puregotk/puregotk/v4/gio"
	"codeberg.org/puregotk/puregotk/v4/gtk"
	"codeberg.org/puregotk/puregotk/v4/pango"
)

const (
	launcherAppID = "dev.foonfiles.Launcher"
	launcherWidth = 640
	maxResults    = 60
)

type launcherUI struct {
	win    *gtk.ApplicationWindow
	search *gtk.SearchEntry
	list   *gtk.ListBox
	home   string

	index   *Index   // nil until the background build finishes
	history *History // nil until loaded together with the index
	results []Entry
	cancel  chan struct{}
	closed  bool
}

func runLauncher() {
	lib := ensureLayerShellPreloaded()
	loadLayerShell(lib)

	app := gtk.NewApplication(launcherAppID, gio.GApplicationFlagsNoneValue)
	defer app.Unref()
	// The app id is single-instance: a second `foonfiles --launcher` while one
	// is open just re-activates this process, which re-focuses the window.
	var ui *launcherUI
	activate := func(gio.Application) {
		if ui != nil && !ui.closed {
			ui.search.SetText("")
			ui.win.Present()
			ui.search.GrabFocus()
			return
		}
		ui = newLauncher(app)
	}
	app.ConnectActivate(&activate)
	// Don't forward our own flags (e.g. --launcher) to GApplication.
	if code := app.Run(1, os.Args[:1]); code > 0 {
		os.Exit(int(code))
	}
}

func newLauncher(app *gtk.Application) *launcherUI {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = "/"
	}
	ui := &launcherUI{home: home, cancel: make(chan struct{})}

	win := gtk.NewApplicationWindow(app)
	win.SetTitle("foonfiles launcher")
	win.SetDecorated(false)
	win.SetResizable(false)
	win.SetDefaultSize(launcherWidth, 460)
	setupLayerShell(win.GoPointer(), 80)
	ui.win = win

	win.AddCssClass("foonfiles-launcher")
	applyLauncherCSS()

	box := gtk.NewBox(gtk.OrientationVerticalValue, 8)
	box.AddCssClass("launcher-frame")

	ui.search = gtk.NewSearchEntry()
	ui.search.SetPlaceholderText("Indexing …")
	ui.search.SetSearchDelay(120)
	onChanged := func(gtk.SearchEntry) { ui.onSearchChanged() }
	onActivate := func(gtk.SearchEntry) { ui.openSelected() }
	ui.search.ConnectSearchChanged(&onChanged)
	ui.search.ConnectActivate(&onActivate)
	box.Append(&ui.search.Widget)

	ui.list = gtk.NewListBox()
	ui.list.SetSelectionMode(gtk.SelectionBrowseValue)
	onRow := func(_ gtk.ListBox, rowPtr uintptr) {
		ui.open(int(gtk.ListBoxRowNewFromInternalPtr(rowPtr).GetIndex()))
	}
	ui.list.ConnectRowActivated(&onRow)

	scrolled := gtk.NewScrolledWindow()
	scrolled.SetVexpand(true)
	scrolled.SetMinContentHeight(320)
	scrolled.SetChild(&ui.list.Widget)
	box.Append(&scrolled.Widget)
	win.SetChild(&box.Widget)

	// Capture phase: otherwise the search entry eats Esc (clears itself) and
	// Up/Down before the window ever sees them.
	keys := gtk.NewEventControllerKey()
	keys.SetPropagationPhase(gtk.PhaseCaptureValue)
	onKey := func(_ gtk.EventControllerKey, keyval, _ uint32, _ gdk.ModifierType) bool {
		switch int32(keyval) {
		case gdk.KEY_Escape:
			ui.win.Close()
			return true
		case gdk.KEY_Down:
			ui.move(1)
			return true
		case gdk.KEY_Up:
			ui.move(-1)
			return true
		}
		return false
	}
	keys.ConnectKeyPressed(&onKey)
	win.AddController(&keys.EventController)

	onClose := func(gtk.Window) bool {
		if !ui.closed {
			ui.closed = true
			close(ui.cancel)
		}
		return false
	}
	win.ConnectCloseRequest(&onClose)

	keep(&onChanged, &onActivate, &onRow, &onKey, &onClose)

	win.Present()
	ui.search.GrabFocus()

	// Load the history first (it's tiny) so the most-used entries show right
	// away, then build the file index in the background. Anything typed
	// meanwhile is searched as soon as the index is ready.
	go func() {
		hist, err := loadHistory(historyPath())
		if err != nil {
			fmt.Fprintln(os.Stderr, "foonfiles: reading history:", err)
		}
		boost := hist.Scores(time.Now())
		runOnMain(func() {
			if ui.closed {
				return
			}
			ui.history = hist
			ui.onSearchChanged()
		})

		cfg, warns := loadConfig()
		for _, w := range warns {
			fmt.Fprintln(os.Stderr, "foonfiles:", w)
		}
		idx := buildIndex(cfg)
		idx.boost = boost
		runOnMain(func() {
			if ui.closed {
				return
			}
			ui.index = idx
			ui.search.SetPlaceholderText(fmt.Sprintf("Search %d files and folders …", idx.Len()))
			ui.onSearchChanged()
		})
	}()
	return ui
}

// launcherCSS makes the launcher a translucent, blurred dark panel. The window
// itself is fully transparent so the rounded corners stay clean.
//
// backdrop-filter is what gets the blur: GTK (4.24+) turns it into a blur
// region for the compositor via the ext-background-effect protocol. Because
// GTK uses that protocol, Hyprland ignores layer rules' "blur" for this
// surface, so a layer rule can't do it instead.
const launcherCSS = `
window.foonfiles-launcher {
	background: none;
}
.launcher-frame {
	background-color: rgba(24, 24, 28, 0.60);
	border: 1px solid rgba(255, 255, 255, 0.08);
	border-radius: 14px;
	padding: 12px;
	backdrop-filter: blur(16px);
}
.launcher-frame scrolledwindow,
.launcher-frame viewport,
.launcher-frame list {
	background: none;
}
.launcher-frame list row {
	border-radius: 8px;
}
.launcher-frame entry {
	background-color: rgba(255, 255, 255, 0.07);
}
`

// applyLauncherCSS installs launcherCSS, then the user's
// ~/.config/foonfiles/launcher.css (if any) on top of it.
func applyLauncherCSS() {
	display := gdk.DisplayGetDefault()
	if display == nil {
		return
	}
	css := gtk.NewCssProvider()
	css.LoadFromString(launcherCSS)
	gtk.StyleContextAddProviderForDisplay(display, css, uint32(gtk.STYLE_PROVIDER_PRIORITY_APPLICATION))

	user := filepath.Join(configDir(), "launcher.css")
	if _, err := os.Stat(user); err == nil {
		userCSS := gtk.NewCssProvider()
		userCSS.LoadFromPath(user)
		gtk.StyleContextAddProviderForDisplay(display, userCSS, uint32(gtk.STYLE_PROVIDER_PRIORITY_USER))
	}
}

// onSearchChanged starts a new background search, cancelling the previous
// one. With an empty query it lists the most-used entries from the history.
func (ui *launcherUI) onSearchChanged() {
	if ui.closed {
		return
	}
	close(ui.cancel)
	ui.cancel = make(chan struct{})
	q := strings.TrimSpace(ui.search.GetText())

	var find func() []Entry
	switch {
	case q == "" && ui.history != nil:
		// Top runs here: the history is only touched on the main thread.
		top := ui.history.Top(maxResults, time.Now())
		find = func() []Entry { return existingEntries(top) }
	case q == "" || ui.index == nil:
		ui.setResults(nil)
		return
	default:
		idx, cancel := ui.index, ui.cancel
		find = func() []Entry { return idx.Search(q, maxResults, cancel) }
	}

	cancel := ui.cancel
	go func() {
		res := find()
		runOnMain(func() {
			if ui.closed {
				return
			}
			select {
			case <-cancel: // superseded by a newer query
			default:
				ui.setResults(res)
			}
		})
	}()
}

// existingEntries turns paths into entries, dropping ones that no longer
// exist. It stats files, so it runs off the main thread.
func existingEntries(paths []string) []Entry {
	var out []Entry
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		out = append(out, Entry{Name: filepath.Base(p), Path: p, IsDir: info.IsDir()})
	}
	return out
}

// setResults replaces the list contents. Main thread only.
func (ui *launcherUI) setResults(res []Entry) {
	ui.results = res
	ui.list.RemoveAll()
	for _, e := range res {
		row := gtk.NewBox(gtk.OrientationHorizontalValue, 10)
		row.SetMarginTop(4)
		row.SetMarginBottom(4)
		row.SetMarginStart(8)
		row.SetMarginEnd(8)

		icon := newIconImage()
		setEntryIcon(icon, e)
		row.Append(&icon.Widget)

		name := e.Name
		if e.IsDir {
			name += "/"
		}
		nameLabel := gtk.NewLabel(name)
		nameLabel.SetXalign(0)
		nameLabel.SetEllipsize(pango.EllipsizeMiddleValue)
		row.Append(&nameLabel.Widget)

		// where it is, dimmed; this is what gets cut short when space runs out
		where := gtk.NewLabel(displayPath(filepath.Dir(e.Path), ui.home))
		where.SetXalign(0)
		where.SetHexpand(true)
		where.SetEllipsize(pango.EllipsizeStartValue)
		where.AddCssClass("dim-label")
		row.Append(&where.Widget)

		ui.list.Append(&row.Widget)
	}
	if len(res) > 0 {
		ui.list.SelectRow(ui.list.GetRowAtIndex(0))
	}
}

func (ui *launcherUI) selected() int {
	row := ui.list.GetSelectedRow()
	if row == nil || row.GoPointer() == 0 {
		return -1
	}
	return int(row.GetIndex())
}

func (ui *launcherUI) move(delta int) {
	if len(ui.results) == 0 {
		return
	}
	pos := max(0, min(len(ui.results)-1, ui.selected()+delta))
	ui.list.SelectRow(ui.list.GetRowAtIndex(int32(pos)))
}

// openSelected opens the highlighted result (Enter in the search box).
func (ui *launcherUI) openSelected() { ui.open(ui.selected()) }

// open opens result i: folders in a foonfiles window (an existing one if
// there is one), files with their default application.
func (ui *launcherUI) open(i int) {
	if i < 0 || i >= len(ui.results) {
		return
	}
	e := ui.results[i]
	if ui.history != nil {
		now := time.Now()
		ui.history.Record(e.Path, now)
		if err := ui.history.Save(now); err != nil {
			fmt.Fprintln(os.Stderr, "foonfiles: saving history:", err)
		}
	}
	var env []string
	if tok := activationToken(); tok != "" {
		env = append(env, "XDG_ACTIVATION_TOKEN="+tok)
	}
	if e.IsDir {
		exe, err := os.Executable()
		if err != nil {
			exe = os.Args[0]
		}
		spawn(exe, []string{"--reuse-window", e.Path}, env)
	} else {
		openPath(e.Path, env...)
	}
	ui.win.Close()
}
