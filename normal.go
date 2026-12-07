package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"codeberg.org/puregotk/puregotk/v4/gdk"
	"codeberg.org/puregotk/puregotk/v4/gio"
	"codeberg.org/puregotk/puregotk/v4/glib"
	"codeberg.org/puregotk/puregotk/v4/gobject"
	"codeberg.org/puregotk/puregotk/v4/graphene"
	"codeberg.org/puregotk/puregotk/v4/gtk"
	"codeberg.org/puregotk/puregotk/v4/pango"
)

const normalAppID = "dev.foonfiles.FileManager"

// Keyboard shortcuts in normal mode (there is no header bar):
//
//	Enter / double-click   open folder, archive, or file
//	Ctrl+E                 extract selected archive(s) here
//	Backspace, Alt+Up      parent folder
//	Alt+Left               back
//	Ctrl+L / click path    edit path in the address bar
//	Ctrl+C / Ctrl+X        copy / cut the selection to the clipboard
//	Ctrl+V                 paste into the current folder
//	F2                     rename
//	Ctrl+Shift+N           new folder
//	Delete                 move to trash
//	Shift+Delete           delete permanently (asks first)
//	Ctrl+A                 select all
//	Ctrl+H                 show/hide hidden files
//	Ctrl+P                 show/hide file preview
//	Menu, Shift+F10        context menu
//	Ctrl+W                 close window
//
// Ctrl/Shift+click and Shift+arrows extend the selection; right-click opens
// a menu with the same actions.
//
// All normal-mode windows live in one process (the app id is single-instance).
// Later invocations forward their command line to it over D-Bus:
//
//	foonfiles [dir]                 always opens a new window at dir
//	foonfiles --reuse-window dir    shows dir in the most recently focused
//	                                window, or opens one if there is none
func runNormal(startDir string, reuse bool) {
	defer cleanupAllArchiveMounts()

	app := gtk.NewApplication(normalAppID, gio.GApplicationHandlesCommandLineValue)
	defer app.Unref()
	theApp = app

	onCommandLine := func(_ gio.Application, cmdline uintptr) int32 {
		dir, reuse, ok := parseNormalArgs(cmdlineArgs(cmdline))
		if !ok {
			return 2
		}
		if reuse {
			if w := app.GetActiveWindow(); w != nil {
				if ui := normalWindows[w.GoPointer()]; ui != nil {
					ui.navigate(dir)
					ui.win.Present()
					return 0
				}
			}
		}
		newNormal(app, dir)
		return 0
	}
	app.ConnectCommandLine(&onCommandLine)
	keep(&onCommandLine)

	// main already validated the arguments and made dir absolute (a remote
	// instance may have a different working directory than the primary one).
	argv := []string{os.Args[0]}
	if reuse {
		argv = append(argv, "--reuse-window")
	}
	argv = append(argv, startDir)
	if code := app.Run(int32(len(argv)), argv); code > 0 {
		os.Exit(int(code))
	}
}

// parseNormalArgs parses the argv built by runNormal: [prog] [--reuse-window] dir.
func parseNormalArgs(args []string) (dir string, reuse, ok bool) {
	for _, a := range args[min(1, len(args)):] {
		if a == "--reuse-window" {
			reuse = true
		} else {
			dir = a
		}
	}
	return dir, reuse, filepath.IsAbs(dir)
}

var theApp *gtk.Application

// normalWindows are the open windows, keyed by GtkWindow pointer.
var normalWindows = map[uintptr]*normalUI{}

type normalUI struct {
	win       *gtk.ApplicationWindow
	paths     *gtk.StringList // the model: one full path per row
	sel       *gtk.MultiSelection
	list      *gtk.ListView
	scrolled  *gtk.ScrolledWindow
	pathStack *gtk.Stack
	pathLabel *gtk.Label
	pathEdit  *gtk.Entry
	menu      *gtk.PopoverMenu
	actions   map[string]*gio.SimpleAction

	status       *gtk.Box
	statusLabel  *gtk.Label
	statusCancel *gtk.Button
	statusGen    int // bumps on every message, so stale hide-timers do nothing

	paned             *gtk.Paned
	preview           *previewWidgets
	previewOn         bool
	previewWide       bool
	previewHasContent bool
	previewGen        atomic.Int64
	previewKey        previewCacheKey
	previewCancel     context.CancelFunc
	surfacePtr        uintptr

	dir        string
	loadedDir  string           // directory currently populated in ui.paths
	showHidden bool
	history    []string         // previously visited directories, for "back"
	entries    map[string]Entry // by path
	hasUp      bool             // the first row is ".."
	rows       map[uintptr]*row // by GtkListItem pointer

	editingPath      bool   // address bar is showing the editable path field
	renamePath       string // entry being renamed (or about to be, once its row is bound)
	renaming         *row   // row whose rename field is open
	hasDeletedAnchor bool // remembers where deleted/vanished selection sat for Up/Down
	deletedAnchor    int
	archiveOpenGen   atomic.Int64
	archiveCancel    context.CancelFunc
	job              *Job // the job this window started, while it runs
	pendingDragPaths []string
	dropHoverRow     *row
	dropListActive   bool
	ownedObjects     []uintptr
	closed           bool
}

// row holds the widgets of one list row.
type row struct {
	ui       *normalUI
	item     uintptr // GtkListItem
	box      *gtk.Box
	icon     *gtk.Image
	stack    *gtk.Stack
	name     *gtk.Label
	edit     *gtk.Entry
	size     *gtk.Label
	mod      *gtk.Label
	keysPtr  uintptr
	focusPtr uintptr
	dragPtr  uintptr
	path     string // bound path, "" while unbound
}

func (ui *normalUI) registerObject(ptr uintptr) {
	uiByObject[ptr] = ui
	ui.ownedObjects = append(ui.ownedObjects, ptr)
}

func (r *row) cleanup() {
	if r.ui.dropHoverRow == r {
		r.ui.dropHoverRow = nil
	}
	delete(rowByObject, r.box.GoPointer())
	delete(rowByObject, r.edit.GoPointer())
	delete(rowByObject, r.keysPtr)
	delete(rowByObject, r.focusPtr)
	delete(rowByObject, r.dragPtr)
}

// Signal handlers are shared by all windows and rows (purego can only make
// a limited number of C callbacks); they find their window or row through
// these maps, keyed by the emitting object's pointer.
var (
	uiByObject  = map[uintptr]*normalUI{}
	rowByObject = map[uintptr]*row{}
	actionNames = map[uintptr]string{}
)

func newNormal(app *gtk.Application, startDir string) *normalUI {
	ui := &normalUI{
		dir:       startDir,
		rows:      map[uintptr]*row{},
		entries:   map[string]Entry{},
		previewOn: loadUIState(statePath()).Preview,
	}
	applyNormalCSS()

	win := gtk.NewApplicationWindow(app)
	win.SetTitle("foonfiles")
	win.SetDecorated(false) // no title bar / close button; the WM manages it
	win.SetDefaultSize(820, 560)
	win.ConnectCloseRequest(&nCloseRequest)
	win.ConnectRealize(&nRealize)
	ui.win = win
	ui.registerObject(win.GoPointer())
	normalWindows[win.GoPointer()] = ui

	box := gtk.NewBox(gtk.OrientationVerticalValue, 0)

	// Slim path bar showing the current directory; click or Ctrl+L to edit.
	ui.pathLabel = gtk.NewLabel(startDir)
	ui.pathLabel.SetXalign(0)
	ui.pathLabel.SetHexpand(true)
	ui.pathLabel.SetEllipsize(pango.EllipsizeMiddleValue)
	ui.pathLabel.SetCursorFromName("text")
	ui.pathLabel.AddCssClass("foonfiles-path")
	ui.pathLabel.AddCssClass("dim-label")
	pathClick := gtk.NewGestureClick()
	pathClick.SetButton(1)
	ui.registerObject(pathClick.GoPointer())
	pathClick.ConnectPressed(&nPathClick)
	ui.pathLabel.AddController(&pathClick.EventController)

	ui.pathEdit = gtk.NewEntry()
	ui.pathEdit.AddCssClass("foonfiles-path-edit")
	ui.registerObject(ui.pathEdit.GoPointer())
	ui.pathEdit.ConnectActivate(&nPathActivate)
	pathKeys := gtk.NewEventControllerKey()
	ui.registerObject(pathKeys.GoPointer())
	pathKeys.ConnectKeyPressed(&nPathKey)
	ui.pathEdit.AddController(&pathKeys.EventController)
	pathFocus := gtk.NewEventControllerFocus()
	ui.registerObject(pathFocus.GoPointer())
	pathFocus.ConnectLeave(&nPathFocusLeave)
	ui.pathEdit.AddController(&pathFocus.EventController)

	ui.pathStack = gtk.NewStack()
	ui.pathStack.AddNamed(&ui.pathLabel.Widget, "label")
	ui.pathStack.AddNamed(&ui.pathEdit.Widget, "edit")
	box.Append(&ui.pathStack.Widget)

	ui.paths = gtk.NewStringList(nil)
	ui.sel = gtk.NewMultiSelection(ui.paths)
	ui.registerObject(ui.sel.GoPointer())
	nSelectionChangedOnce.Do(func() {
		nSelectionChangedCB = glib.NewCallback(&nSelectionChangedFn)
	})
	gobject.SignalConnect(ui.sel.GoPointer(), "selection-changed", nSelectionChangedCB)

	factory := gtk.NewSignalListItemFactory()
	ui.registerObject(factory.GoPointer())
	factory.ConnectSetup(&nSetup)
	factory.ConnectBind(&nBind)
	factory.ConnectUnbind(&nUnbind)
	factory.ConnectTeardown(&nTeardown)

	ui.list = gtk.NewListView(ui.sel, &factory.ListItemFactory)
	ui.list.SetEnableRubberband(true)
	ui.registerObject(ui.list.GoPointer())
	ui.list.ConnectActivate(&nActivate)

	click := gtk.NewGestureClick()
	click.SetButton(3) // right button
	ui.registerObject(click.GoPointer())
	click.ConnectPressed(&nRightClick)
	ui.list.AddController(&click.EventController)

	ui.attachDropTarget()

	scrolled := gtk.NewScrolledWindow()
	scrolled.SetVexpand(true)
	scrolled.SetHexpand(true)
	scrolled.SetChild(&ui.list.Widget)
	ui.scrolled = scrolled

	ui.preview = buildPreviewWidgets()

	overlay := gtk.NewOverlay()
	overlay.SetHexpand(true)
	overlay.SetVexpand(true)
	overlay.SetChild(&scrolled.Widget)
	overlay.AddOverlay(&ui.preview.floatBox.Widget)
	overlay.SetMeasureOverlay(&ui.preview.floatBox.Widget, false)

	ui.paned = gtk.NewPaned(gtk.OrientationHorizontalValue)
	ui.paned.SetVexpand(true)
	ui.paned.SetStartChild(&overlay.Widget)
	ui.paned.SetEndChild(&ui.preview.sideBox.Widget)
	ui.paned.SetResizeStartChild(true)
	ui.paned.SetShrinkStartChild(false)
	ui.paned.SetResizeEndChild(false)
	ui.paned.SetShrinkEndChild(true)
	box.Append(&ui.paned.Widget)

	// Status line for running operations and errors, hidden when idle.
	ui.status = gtk.NewBox(gtk.OrientationHorizontalValue, 8)
	ui.status.AddCssClass("foonfiles-status")
	ui.statusLabel = gtk.NewLabel("")
	ui.statusLabel.SetXalign(0)
	ui.statusLabel.SetHexpand(true)
	ui.statusLabel.SetEllipsize(pango.EllipsizeMiddleValue)
	ui.status.Append(&ui.statusLabel.Widget)
	ui.statusCancel = gtk.NewButtonWithLabel("Cancel")
	ui.statusCancel.AddCssClass("flat")
	ui.registerObject(ui.statusCancel.GoPointer())
	ui.statusCancel.ConnectClicked(&nCancelJob)
	ui.status.Append(&ui.statusCancel.Widget)
	ui.status.SetVisible(false)
	box.Append(&ui.status.Widget)

	win.SetChild(&box.Widget)

	ui.addActions()
	ui.actions["preview"].SetState(glib.NewVariantBoolean(ui.previewOn))
	ui.menu = gtk.NewPopoverMenuFromModel(&contextMenu().MenuModel)
	ui.menu.SetHasArrow(false)
	ui.menu.SetParent(&ui.list.Widget)

	keys := gtk.NewEventControllerKey()
	keys.SetPropagationPhase(gtk.PhaseCaptureValue)
	ui.registerObject(keys.GoPointer())
	keys.ConnectKeyPressed(&nKey)
	win.AddController(&keys.EventController)

	ui.reload(nil, true)
	win.Present()
	ui.list.GrabFocus()
	return ui
}

const normalCSS = `
.foonfiles-path { padding: 6px 10px; }
.foonfiles-path-edit { min-height: 0; padding: 2px 10px; margin: 2px 4px; }
.foonfiles-status { padding: 2px 4px 2px 10px; }
.foonfiles-rename { min-height: 0; padding-top: 0; padding-bottom: 0; }
.foonfiles-preview-side { padding: 12px; }
.foonfiles-preview-float {
	background-color: @theme_bg_color;
	border: 1px solid alpha(@theme_fg_color, 0.15);
	border-radius: 10px;
	padding: 8px;
	box-shadow: 0 4px 16px rgba(0, 0, 0, 0.35);
}
.foonfiles-preview-name {
	line-height: 1.3;
	padding: 2px 0;
}
.foonfiles-preview-meta {
	font-size: 0.85em;
	line-height: 1.25;
}
.foonfiles-preview-text-frame {
	background-color: alpha(@theme_fg_color, 0.04);
	border: 1px solid alpha(@theme_fg_color, 0.14);
	border-radius: 6px;
	margin-bottom: 4px;
}
.foonfiles-preview-text,
.foonfiles-preview-text text {
	background-color: transparent;
	font-size: 0.85em;
}
.foonfiles-preview-float-text {
	font-family: monospace;
	font-size: 0.8em;
}
.foonfiles-preview-info-name {
	font-weight: 600;
	line-height: 1.3;
	padding: 2px 0;
}
.foonfiles-preview-info-details {
	font-size: 0.85em;
}
.foonfiles-drag-icon {
	background-color: @theme_bg_color;
	border: 1px solid alpha(@theme_fg_color, 0.22);
	border-radius: 8px;
	padding: 6px 10px;
	box-shadow: 0 4px 12px rgba(0, 0, 0, 0.35);
}
.foonfiles-drop-row {
	background-color: alpha(@theme_selected_bg_color, 0.22);
	outline: 1px solid alpha(@theme_selected_bg_color, 0.7);
	border-radius: 6px;
}
.foonfiles-drop-active {
	outline: 2px solid alpha(@theme_selected_bg_color, 0.6);
	outline-offset: -2px;
}
`

var normalCSSApplied bool

func applyNormalCSS() {
	if normalCSSApplied {
		return
	}
	display := gdk.DisplayGetDefault()
	if display == nil {
		return
	}
	normalCSSApplied = true
	css := gtk.NewCssProvider()
	css.LoadFromString(normalCSS)
	gtk.StyleContextAddProviderForDisplay(display, css, uint32(gtk.STYLE_PROVIDER_PRIORITY_APPLICATION))
}

// ---- actions and the context menu ------------------------------------------

// normalActions are the window actions ("win.<name>") with their shortcut
// labels for the menu. The shortcuts themselves are handled in nKey, so
// they can be ignored while a rename field has the keyboard.
var normalActions = []struct {
	name, label, accel string
	toggle             bool
}{
	{"open", "Open", "Return", false},
	{"extract", "Extract Here", "<Control>e", false},
	{"cut", "Cut", "<Control>x", false},
	{"copy", "Copy", "<Control>c", false},
	{"paste", "Paste", "<Control>v", false},
	{"rename", "Rename…", "F2", false},
	{"new-folder", "New Folder", "<Control><Shift>n", false},
	{"trash", "Move to Trash", "Delete", false},
	{"delete", "Delete Permanently…", "<Shift>Delete", false},
	{"show-hidden", "Show Hidden Files", "<Control>h", true},
	{"preview", "Show Preview", "<Control>p", true},
}

var theContextMenu *gio.Menu

func contextMenu() *gio.Menu {
	if theContextMenu != nil {
		return theContextMenu
	}
	menu := gio.NewMenu()
	section := func(names ...string) {
		s := gio.NewMenu()
		for _, n := range names {
			for _, a := range normalActions {
				if a.name == n {
					item := gio.NewMenuItem(a.label, "win."+a.name)
					item.SetAttributeValue("accel", glib.NewVariantString(a.accel))
					s.AppendItem(item)
				}
			}
		}
		// a "" label would show an empty header; the section needs NULL
		xMenuAppendSection(menu.GoPointer(), 0, s.GoPointer())
	}
	section("open", "extract")
	section("cut", "copy", "paste")
	section("rename", "new-folder")
	section("trash", "delete")
	section("show-hidden", "preview")
	theContextMenu = menu
	return menu
}

func (ui *normalUI) addActions() {
	ui.actions = map[string]*gio.SimpleAction{}
	for _, a := range normalActions {
		var act *gio.SimpleAction
		if a.toggle {
			act = gio.NewSimpleActionStateful(a.name, nil, glib.NewVariantBoolean(false))
		} else {
			act = gio.NewSimpleAction(a.name, nil)
		}
		act.ConnectActivate(&nAction)
		actionNames[act.GoPointer()] = a.name
		ui.registerObject(act.GoPointer())
		ui.win.AddAction(act)
		ui.actions[a.name] = act
	}
}

func (ui *normalUI) runAction(name string) {
	switch name {
	case "open":
		ui.openSelection()
	case "extract":
		ui.extractSelection()
	case "cut", "copy":
		ui.copySelection(name == "cut")
	case "paste":
		ui.paste()
	case "rename":
		ui.startRename()
	case "new-folder":
		ui.newFolder()
	case "trash":
		ui.trashSelection()
	case "delete":
		ui.deleteSelection()
	case "show-hidden":
		ui.toggleHidden()
	case "preview":
		ui.togglePreview()
	}
}

// updateActions enables the menu entries that make sense right now.
func (ui *normalUI) updateActions() {
	n := len(ui.selectedPaths())
	ro := ui.inArchive()
	ui.actions["open"].SetEnabled(n > 0)
	ui.actions["extract"].SetEnabled(!ro && len(ui.selectedArchives()) > 0 && ui.job == nil)
	ui.actions["cut"].SetEnabled(!ro && n > 0)
	ui.actions["copy"].SetEnabled(n > 0)
	ui.actions["rename"].SetEnabled(!ro && n == 1)
	ui.actions["new-folder"].SetEnabled(!ro)
	ui.actions["trash"].SetEnabled(!ro && n > 0)
	ui.actions["delete"].SetEnabled(!ro && n > 0)
	ui.actions["paste"].SetEnabled(!ro && ui.job == nil)
}

// ---- shared signal handlers ---------------------------------------------------

var (
	nSetup = func(f gtk.SignalListItemFactory, item uintptr) {
		ui := uiByObject[f.GoPointer()]
		if ui == nil {
			return
		}
		r := ui.makeRow(item)
		ui.rows[item] = r
		gtk.ListItemNewFromInternalPtr(item).SetChild(&r.box.Widget)
	}
	nBind = func(f gtk.SignalListItemFactory, item uintptr) {
		ui := uiByObject[f.GoPointer()]
		if ui == nil {
			return
		}
		r := ui.rows[item]
		if r == nil {
			return
		}
		pos := gtk.ListItemNewFromInternalPtr(item).GetPosition()
		r.path = ui.paths.GetString(pos)
		e, ok := ui.entries[r.path]
		if !ok {
			return
		}
		r.fill(e, ui.hasUp && pos == 0)
		if ui.renamePath != "" && ui.renamePath == r.path && ui.renaming == nil {
			r.beginRename()
		}
	}
	nUnbind = func(f gtk.SignalListItemFactory, item uintptr) {
		ui := uiByObject[f.GoPointer()]
		if ui == nil {
			return
		}
		if r := ui.rows[item]; r != nil {
			if ui.renaming == r {
				ui.endRename(false) // scrolled away while renaming
			}
			if ui.dropHoverRow == r {
				ui.setDropHighlight(nil, ui.dropListActive)
			}
			r.path = ""
		}
	}
	nTeardown = func(f gtk.SignalListItemFactory, item uintptr) {
		ui := uiByObject[f.GoPointer()]
		if ui == nil {
			return
		}
		if r := ui.rows[item]; r != nil {
			r.cleanup()
		}
		delete(ui.rows, item)
	}
	nActivate = func(l gtk.ListView, pos uint32) {
		if ui := uiByObject[l.GoPointer()]; ui != nil {
			ui.activate(int(pos))
		}
	}
	nCloseRequest = func(w gtk.Window) bool {
		ui := uiByObject[w.GoPointer()]
		if ui == nil {
			return false
		}
		ui.closed = true
		ui.pendingDragPaths = nil
		ui.setDropHighlight(nil, false)
		ui.previewGen.Add(1)
		ui.cancelPreview()
		ui.cancelArchiveOpen()
		if ui.job != nil {
			ui.job.Cancel()
		}
		dismissDialogFor(&ui.win.Window)
		ui.menu.Unparent()
		delete(normalWindows, w.GoPointer())
		for _, ptr := range ui.ownedObjects {
			delete(uiByObject, ptr)
			delete(actionNames, ptr)
		}
		ui.ownedObjects = nil
		for item, r := range ui.rows {
			r.cleanup()
			delete(ui.rows, item)
		}
		return false // let it close
	}
	nRealize = func(w gtk.Widget) {
		ui := uiByObject[w.GoPointer()]
		if ui == nil || ui.closed {
			return
		}
		if surf := ui.win.GetSurface(); surf != nil && surf.GoPointer() != ui.surfacePtr {
			ui.surfacePtr = surf.GoPointer()
			ui.registerObject(ui.surfacePtr)
			surf.ConnectLayout(&nSurfaceLayout)
		}
	}
	nSurfaceLayout = func(s gdk.Surface, width, _ int32) {
		if ui := uiByObject[s.GoPointer()]; ui != nil && !ui.closed {
			ui.onWindowWidth(width)
		}
	}
	nSelectionChangedOnce sync.Once
	nSelectionChangedCB   uintptr
	nSelectionChangedFn   = func(selPtr uintptr, _, _ uint32, _ uintptr) {
		if ui := uiByObject[selPtr]; ui != nil && !ui.closed {
			if ui.hasDeletedAnchor && ui.hasSelection() {
				ui.hasDeletedAnchor = false
			}
			ui.updatePreview()
		}
	}
	nAction = func(a gio.SimpleAction, _ uintptr) {
		if ui := uiByObject[a.GoPointer()]; ui != nil {
			ui.runAction(actionNames[a.GoPointer()])
		}
	}
	nCancelJob = func(b gtk.Button) {
		ui := uiByObject[b.GoPointer()]
		if ui == nil {
			return
		}
		if ui.job != nil {
			ui.job.Cancel()
			ui.setStatus("Cancelling…", false, true)
		} else if ui.archiveCancel != nil {
			ui.archiveCancel()
			ui.setStatus("Cancelling…", false, true)
		}
	}
	nRightClick = func(g gtk.GestureClick, _ int32, x, y float64) {
		if ui := uiByObject[g.GoPointer()]; ui != nil {
			ui.showMenu(x, y)
		}
	}
	nKey = func(c gtk.EventControllerKey, keyval, _ uint32, state gdk.ModifierType) bool {
		if ui := uiByObject[c.GoPointer()]; ui != nil {
			return ui.onKey(keyval, state)
		}
		return false
	}
	nPathClick = func(g gtk.GestureClick, _ int32, _, _ float64) {
		if ui := uiByObject[g.GoPointer()]; ui != nil {
			ui.startEditPath()
		}
	}
	nPathActivate = func(e gtk.Entry) {
		if ui := uiByObject[e.GoPointer()]; ui != nil && ui.editingPath {
			ui.endEditPath(true, true)
		}
	}
	nPathKey = func(c gtk.EventControllerKey, keyval, _ uint32, _ gdk.ModifierType) bool {
		ui := uiByObject[c.GoPointer()]
		if ui != nil && ui.editingPath && int32(keyval) == gdk.KEY_Escape {
			ui.endEditPath(false, true)
			return true
		}
		return false
	}
	nPathFocusLeave = func(c gtk.EventControllerFocus) {
		if ui := uiByObject[c.GoPointer()]; ui != nil && ui.editingPath {
			ui.endEditPath(false, false)
		}
	}
	nRenameActivate = func(e gtk.Entry) {
		if r := rowByObject[e.GoPointer()]; r != nil && r.ui.renaming == r {
			r.ui.endRename(true)
		}
	}
	nRenameKey = func(c gtk.EventControllerKey, keyval, _ uint32, _ gdk.ModifierType) bool {
		r := rowByObject[c.GoPointer()]
		if r != nil && r.ui.renaming == r && int32(keyval) == gdk.KEY_Escape {
			r.ui.endRename(false)
			return true
		}
		return false
	}
	nRenameFocusLeave = func(c gtk.EventControllerFocus) {
		// clicking elsewhere keeps the new name, like other file managers
		if r := rowByObject[c.GoPointer()]; r != nil && r.ui.renaming == r {
			r.ui.endRename(true)
		}
	}
	nStatusTimeout glib.SourceFunc = func(id uintptr) bool {
		// id identifies the message in statusTimers; see setStatus
		if t, ok := statusTimers[id]; ok {
			delete(statusTimers, id)
			if !t.ui.closed && t.ui.statusGen == t.gen {
				t.ui.status.SetVisible(false)
			}
		}
		return false
	}
)

type statusTimer struct {
	ui  *normalUI
	gen int
}

var (
	statusTimers   = map[uintptr]statusTimer{}
	statusTimerSeq uintptr
)

// ---- rows ---------------------------------------------------------------------

// makeRow builds the widgets for one list row: icon, name (or the rename
// field), size and modification date.
func (ui *normalUI) makeRow(item uintptr) *row {
	r := &row{ui: ui, item: item}
	r.box = gtk.NewBox(gtk.OrientationHorizontalValue, 10)
	r.box.SetMarginTop(4)
	r.box.SetMarginBottom(4)
	r.box.SetMarginStart(8)
	r.box.SetMarginEnd(8)
	rowByObject[r.box.GoPointer()] = r

	r.icon = newIconImage()
	r.box.Append(&r.icon.Widget)

	r.name = gtk.NewLabel("")
	r.name.SetXalign(0)
	r.name.SetEllipsize(pango.EllipsizeEndValue)

	r.edit = gtk.NewEntry()
	r.edit.AddCssClass("foonfiles-rename")
	rowByObject[r.edit.GoPointer()] = r
	r.edit.ConnectActivate(&nRenameActivate)
	keys := gtk.NewEventControllerKey()
	r.keysPtr = keys.GoPointer()
	rowByObject[r.keysPtr] = r
	keys.ConnectKeyPressed(&nRenameKey)
	r.edit.AddController(&keys.EventController)
	focus := gtk.NewEventControllerFocus()
	r.focusPtr = focus.GoPointer()
	rowByObject[r.focusPtr] = r
	focus.ConnectLeave(&nRenameFocusLeave)
	r.edit.AddController(&focus.EventController)

	r.stack = gtk.NewStack()
	r.stack.SetHexpand(true)
	r.stack.AddNamed(&r.name.Widget, "label")
	r.stack.AddNamed(&r.edit.Widget, "edit")
	r.box.Append(&r.stack.Widget)

	r.size = gtk.NewLabel("")
	r.size.SetSizeRequest(90, -1)
	r.size.SetXalign(1)
	r.box.Append(&r.size.Widget)

	r.mod = gtk.NewLabel("")
	r.mod.SetSizeRequest(170, -1)
	r.mod.SetXalign(1)
	r.box.Append(&r.mod.Widget)

	r.attachDragSource()
	return r
}

func (r *row) fill(e Entry, up bool) {
	r.stack.SetVisibleChildName("label")
	if up {
		e.Name = ".."
	}
	setEntryIcon(r.icon, e)
	if e.IsDir {
		r.name.SetLabel(e.Name + "/")
		r.size.SetLabel("")
	} else {
		r.name.SetLabel(e.Name)
		r.size.SetLabel(formatSize(e.Size))
	}
	if e.Mtime.IsZero() {
		r.mod.SetLabel("")
	} else {
		r.mod.SetLabel(e.Mtime.Format(time.DateTime))
	}
}

// ---- directory listing --------------------------------------------------------

// reload re-reads the current directory. The selection is set to selectPaths
// if given, else the previously selected entries that still exist are kept.
// With focus set, the list scrolls to and focuses the first selected row
// (or the first row). The focus is applied later, during layout, so it must
// be off when something else (the rename field) is about to take the focus.
func (ui *normalUI) reload(selectPaths []string, focus bool) {
	prevFirst := -1
	if selectPaths == nil {
		prevFirst = ui.firstSelectedPos()
		selectPaths = ui.selectedPaths()
	}
	entries, err := listDir(ui.dir, ui.showHidden)
	if err != nil {
		ui.setStatus("Can't read folder: "+err.Error(), true, false)
	}
	paths := make([]string, 0, len(entries)+1)
	ui.entries = make(map[string]Entry, len(entries)+1)
	parent, _ := parentDir(ui.dir)
	ui.hasUp = parent != ui.dir
	if ui.hasUp {
		paths = append(paths, parent)
		ui.entries[parent] = Entry{Name: "..", Path: parent, IsDir: true}
	}
	for _, e := range entries {
		paths = append(paths, e.Path)
		ui.entries[e.Path] = e
	}

	sameDir := ui.loadedDir == ui.dir
	ui.loadedDir = ui.dir
	var savedVScroll float64
	if sameDir && !focus && ui.scrolled != nil {
		if vadj := ui.scrolled.GetVadjustment(); vadj != nil {
			savedVScroll = vadj.GetValue()
		}
	}
	if sameDir {
		n := ui.paths.GetNItems()
		oldPaths := make([]string, n)
		for i := uint32(0); i < n; i++ {
			oldPaths[i] = ui.paths.GetString(i)
		}
		for _, ed := range diffStringList(oldPaths, paths) {
			if ed.remove == 1 && len(ed.add) == 0 {
				ui.paths.Remove(ed.pos)
			} else {
				ui.paths.Splice(ed.pos, ed.remove, ed.add)
			}
		}
		for _, r := range ui.rows {
			if r.path == "" || ui.renaming == r {
				continue
			}
			if e, ok := ui.entries[r.path]; ok {
				pos := gtk.ListItemNewFromInternalPtr(r.item).GetPosition()
				r.fill(e, ui.hasUp && pos == 0)
			}
		}
	} else {
		ui.paths.Splice(0, ui.paths.GetNItems(), paths)
	}

	vdir := virtualPath(ui.dir)
	ui.pathLabel.SetLabel(displayPath(vdir, homeDir()))
	ui.win.SetTitle("foonfiles — " + filepath.Base(vdir))

	pos := map[string]uint32{}
	for i, p := range paths {
		pos[p] = uint32(i)
	}
	ui.sel.UnselectAll()
	first := -1
	for _, p := range selectPaths {
		if i, ok := pos[p]; ok && !(ui.hasUp && i == 0) {
			ui.sel.SelectItem(i, false)
			if first < 0 || int(i) < first {
				first = int(i)
			}
		}
	}
	ui.hasDeletedAnchor = false
	flags := gtk.ListScrollNoneValue
	if focus {
		flags = gtk.ListScrollFocusValue
	}
	if first >= 0 {
		if focus || !sameDir {
			ui.list.ScrollTo(uint32(first), flags, nil)
		}
	} else if prevFirst >= 0 && len(paths) > 0 {
		// All previously selected items vanished (e.g. deleted, trashed, or
		// moved away). Remember the gap position so Down selects the entry
		// below and Up selects the entry above, and move GtkListView's focus
		// (without selecting) to the neighbouring row so GTK doesn't fall back
		// to focusing row 0 and jumping to the top.
		ui.hasDeletedAnchor = true
		ui.deletedAnchor = min(prevFirst, len(paths))
		keepPos := uint32(min(ui.deletedAnchor, len(paths)-1))
		ui.list.ScrollTo(keepPos, gtk.ListScrollFocusValue, nil)
	} else if len(paths) > 0 && focus {
		ui.list.ScrollTo(0, flags, nil)
	}
	if sameDir && !focus && savedVScroll > 0 && ui.scrolled != nil {
		if vadj := ui.scrolled.GetVadjustment(); vadj != nil {
			vadj.SetValue(savedVScroll)
		}
		dir := ui.dir
		runOnMain(func() {
			if ui.closed || ui.dir != dir || ui.scrolled == nil {
				return
			}
			if vadj := ui.scrolled.GetVadjustment(); vadj != nil {
				vadj.SetValue(savedVScroll)
			}
		})
	}
	ui.updatePreview()
}

type listEdit struct {
	pos    uint32
	remove uint32
	add    []string
}

// diffStringList returns minimal splice operations that transform old into
// want while leaving unchanged items untouched (preserving GtkListView scroll
// position and bound row widgets across in-place reloads).
func diffStringList(old, want []string) []listEdit {
	oldRem := make(map[string]int, len(old))
	for _, s := range old {
		oldRem[s]++
	}
	wantRem := make(map[string]int, len(want))
	for _, s := range want {
		wantRem[s]++
	}

	var edits []listEdit
	emit := func(pos, remove uint32, add []string) {
		if remove == 0 && len(add) == 0 {
			return
		}
		if n := len(edits); n > 0 && len(edits[n-1].add) == 0 && edits[n-1].pos == pos {
			edits[n-1].remove += remove
			edits[n-1].add = add
			return
		}
		edits = append(edits, listEdit{pos: pos, remove: remove, add: add})
	}

	i, j, cur := 0, 0, 0
	for i < len(old) || j < len(want) {
		if i < len(old) && j < len(want) && old[i] == want[j] {
			oldRem[old[i]]--
			wantRem[want[j]]--
			i++
			j++
			cur++
			continue
		}
		if i < len(old) && wantRem[old[i]] == 0 {
			start := i
			for i < len(old) && wantRem[old[i]] == 0 {
				oldRem[old[i]]--
				i++
			}
			emit(uint32(cur), uint32(i-start), nil)
			continue
		}
		if j < len(want) && oldRem[want[j]] == 0 {
			start := j
			for j < len(want) && oldRem[want[j]] == 0 {
				wantRem[want[j]]--
				j++
			}
			emit(uint32(cur), 0, want[start:j])
			cur += j - start
			continue
		}
		// Both old[i] and want[j] exist in the other slice, so relative order
		// changed. Drop old[i] here; it will be re-inserted when j reaches it.
		oldRem[old[i]]--
		emit(uint32(cur), 1, nil)
		i++
	}
	return edits
}

// reloadAll refreshes every window showing one of dirs (all windows if dirs
// is empty), keeping their selections.
func reloadAll(dirs ...string) {
	for _, ui := range normalWindows {
		if ui.closed {
			continue
		}
		show := len(dirs) == 0
		for _, d := range dirs {
			if d == ui.dir {
				show = true
			}
		}
		if show {
			ui.reload(nil, false)
		}
	}
}

// selectedPaths returns the selected entries' paths, without the ".." row.
func (ui *normalUI) selectedPaths() []string {
	set := ui.sel.GetSelection()
	defer set.Unref()
	var out []string
	for i := uint64(0); i < set.GetSize(); i++ {
		pos := set.GetNth(uint32(i))
		if ui.hasUp && pos == 0 {
			continue
		}
		out = append(out, ui.paths.GetString(pos))
	}
	return out
}

func (ui *normalUI) firstSelectedPos() int {
	set := ui.sel.GetSelection()
	defer set.Unref()
	for i := uint64(0); i < set.GetSize(); i++ {
		pos := set.GetNth(uint32(i))
		if ui.hasUp && pos == 0 {
			continue
		}
		return int(pos)
	}
	return -1
}

func (ui *normalUI) hasSelection() bool {
	set := ui.sel.GetSelection()
	defer set.Unref()
	return set.GetSize() > 0
}

// deletedAnchorTarget returns the row index to select when pressing Up (dir < 0)
// or Down (dir > 0) from the gap left by deleted entries at anchor in a list of
// count rows. Returns -1 when the list is empty.
func deletedAnchorTarget(anchor, count, dir int) int {
	if count <= 0 {
		return -1
	}
	target := anchor
	if dir < 0 {
		target = anchor - 1
	}
	if target < 0 {
		return 0
	}
	if target >= count {
		return count - 1
	}
	return target
}

func (ui *normalUI) selectFromDeletedAnchor(dir int) bool {
	if !ui.hasDeletedAnchor {
		return false
	}
	target := deletedAnchorTarget(ui.deletedAnchor, int(ui.paths.GetNItems()), dir)
	ui.hasDeletedAnchor = false
	if target < 0 {
		return false
	}
	ui.sel.SelectItem(uint32(target), true)
	ui.list.ScrollTo(uint32(target), gtk.ListScrollFocusValue|gtk.ListScrollSelectValue, nil)
	ui.list.GrabFocus()
	return true
}

// navigate switches to dir, remembering the current one for "back".
func (ui *normalUI) navigate(dir string) {
	abs, err := filepath.Abs(dir)
	if err != nil || abs == ui.dir {
		return
	}
	if info, err := os.Stat(abs); err != nil || !info.IsDir() {
		return
	}
	ui.cancelArchiveOpen()
	ui.endRename(false)
	ui.endEditPath(false, false)
	prev := ui.dir
	ui.history = append(ui.history, ui.dir)
	ui.dir = abs
	// going up selects the folder we came from
	ui.reload(selectIfChild(prev, abs), true)
}

func (ui *normalUI) back() {
	if len(ui.history) == 0 {
		return
	}
	ui.cancelArchiveOpen()
	ui.endRename(false)
	ui.endEditPath(false, false)
	prev := ui.dir
	ui.dir = ui.history[len(ui.history)-1]
	ui.history = ui.history[:len(ui.history)-1]
	ui.reload(selectIfChild(prev, ui.dir), true)
}

// selectIfChild returns [child] if prev (or the archive mounted at prev) is
// directly inside dir, else an empty (non-nil) selection.
func selectIfChild(prev, dir string) []string {
	_, child := parentDir(prev)
	if filepath.Dir(child) == dir {
		return []string{child}
	}
	return []string{}
}

func (ui *normalUI) inArchive() bool {
	return isInArchive(ui.dir)
}

func (ui *normalUI) isArchive(e Entry) bool {
	return !e.IsDir && isBrowsableArchive(e.Name, fileContentType(e.Name))
}

func (ui *normalUI) selectedArchives() []string {
	var out []string
	for _, p := range ui.selectedPaths() {
		if e, ok := ui.entries[p]; ok && ui.isArchive(e) {
			out = append(out, p)
		}
	}
	return out
}

func (ui *normalUI) cancelArchiveOpen() {
	ui.archiveOpenGen.Add(1)
	if ui.archiveCancel != nil {
		ui.archiveCancel()
		ui.archiveCancel = nil
	}
}

func archiveMountInUse(tempDir string) bool {
	for _, ui := range normalWindows {
		if ui.closed {
			continue
		}
		if ui.dir == tempDir || isInside(ui.dir, tempDir) {
			return true
		}
		for _, h := range ui.history {
			if h == tempDir || isInside(h, tempDir) {
				return true
			}
		}
	}
	return false
}

// openArchive extracts e to a cached temp folder (if not already mounted) and
// navigates into it as a read-only virtual subfolder.
func (ui *normalUI) openArchive(e Entry) {
	key := makeArchiveMountKey(e)
	if m := lookupArchiveMount(key); m != nil {
		ui.navigate(m.tempDir)
		return
	}
	ui.cancelArchiveOpen()
	gen := ui.archiveOpenGen.Load()
	ctx, cancel := context.WithCancel(context.Background())
	ui.archiveCancel = cancel

	ctype := fileContentType(e.Name)
	vroot := virtualPath(e.Path)
	ui.setStatus(fmt.Sprintf("Opening “%s”…", e.Name), false, true)

	go func() {
		tempDir, err := os.MkdirTemp("", "foonfiles-archive-*")
		if err == nil {
			err = extractArchive(ctx, e.Path, ctype, tempDir)
		}
		if err != nil {
			removeTreeForce(tempDir)
		}
		runOnMain(func() {
			if ui.closed || ui.archiveOpenGen.Load() != gen {
				if err == nil {
					go removeTreeForce(tempDir)
				}
				return
			}
			ui.archiveCancel = nil
			if errors.Is(err, errCancelled) {
				ui.setStatus("Cancelled", false, false)
				return
			}
			if err != nil {
				ui.setStatus(fmt.Sprintf("Can't open archive: %v", err), true, false)
				return
			}
			if ui.job == nil {
				ui.status.SetVisible(false)
			}
			m := &archiveMount{
				key:         key,
				archivePath: e.Path,
				virtualRoot: vroot,
				tempDir:     tempDir,
			}
			registerArchiveMount(m, archiveMountInUse)
			ui.navigate(m.tempDir)
		})
	}()
}

// activate handles double-click/Enter on a row: enter folders/archives, open files.
func (ui *normalUI) activate(pos int) {
	if pos < 0 || pos >= int(ui.paths.GetNItems()) {
		return
	}
	e, ok := ui.entries[ui.paths.GetString(uint32(pos))]
	if !ok {
		return
	}
	if e.IsDir {
		ui.navigate(e.Path)
		return
	}
	if ui.isArchive(e) {
		ui.openArchive(e)
		return
	}
	openPath(e.Path)
}

// openSelection opens all selected files, or enters the selected folder/archive.
func (ui *normalUI) openSelection() {
	paths := ui.selectedPaths()
	for _, p := range paths {
		e := ui.entries[p]
		if e.IsDir {
			if len(paths) == 1 {
				ui.navigate(p)
			}
			continue
		}
		if len(paths) == 1 && ui.isArchive(e) {
			ui.openArchive(e)
			return
		}
		openPath(p)
	}
}

func (ui *normalUI) toggleHidden() {
	ui.showHidden = !ui.showHidden
	ui.actions["show-hidden"].SetState(glib.NewVariantBoolean(ui.showHidden))
	ui.reload(nil, true)
}

func (ui *normalUI) cancelPreview() {
	if ui.previewCancel != nil {
		ui.previewCancel()
		ui.previewCancel = nil
	}
}

func (ui *normalUI) togglePreview() {
	ui.previewOn = !ui.previewOn
	ui.actions["preview"].SetState(glib.NewVariantBoolean(ui.previewOn))
	if err := saveUIState(statePath(), uiState{Preview: ui.previewOn}); err != nil {
		fmt.Fprintln(os.Stderr, "foonfiles: saving state:", err)
	}
	if w := ui.win.GetWidth(); w > 0 {
		ui.previewWide = previewUseSidePane(w)
		if ui.previewOn && ui.previewWide {
			ui.paned.SetPosition(max(520, w-previewSideWidth))
		}
	}
	if !ui.previewOn {
		ui.previewGen.Add(1)
		ui.cancelPreview()
		ui.previewKey = previewCacheKey{}
		ui.previewHasContent = false
		ui.preview.clear("No preview", false, ui.previewWide)
		return
	}
	ui.updatePreview()
}

func (ui *normalUI) onWindowWidth(width int32) {
	wide := previewUseSidePane(width)
	if wide == ui.previewWide {
		return
	}
	ui.previewWide = wide
	// Defer visibility changes out of GdkSurface::layout so GTK doesn't
	// re-allocate widgets mid-layout.
	runOnMain(func() {
		if ui.closed {
			return
		}
		if ui.previewOn && ui.previewWide {
			ui.paned.SetPosition(max(520, width-previewSideWidth))
		}
		ui.preview.applyMode(ui.previewOn, ui.previewWide, ui.previewHasContent)
	})
}

// updatePreview refreshes the preview pane/hover box for the current selection.
func (ui *normalUI) updatePreview() {
	if !ui.previewOn {
		return
	}
	paths := ui.selectedPaths()
	if len(paths) != 1 {
		ui.previewGen.Add(1)
		ui.cancelPreview()
		ui.previewKey = previewCacheKey{}
		ui.previewHasContent = false
		msg := "No preview"
		if len(paths) > 1 {
			msg = fmt.Sprintf("%d items selected", len(paths))
		}
		ui.preview.clear(msg, true, ui.previewWide)
		return
	}
	e, ok := ui.entries[paths[0]]
	if !ok {
		ui.previewGen.Add(1)
		ui.cancelPreview()
		ui.previewKey = previewCacheKey{}
		ui.previewHasContent = false
		ui.preview.clear("No preview", true, ui.previewWide)
		return
	}

	key := makePreviewKey(e, ui.showHidden)
	if key == ui.previewKey && ui.previewHasContent {
		ui.preview.applyMode(true, ui.previewWide, true)
		return
	}

	if cached, hit := previewCacheGet(key); hit {
		ui.previewGen.Add(1)
		ui.cancelPreview()
		ui.previewKey = key
		ui.previewHasContent = true
		ui.preview.show(e, cached, ui.previewWide)
		return
	}

	gen := ui.previewGen.Add(1)
	ui.cancelPreview()
	ctx, cancel := context.WithCancel(context.Background())
	ui.previewCancel = cancel
	ui.previewKey = key
	req := makePreviewRequest(e, ui.showHidden)

	// Hide any stale floating preview while the new item decodes.
	if !ui.previewWide {
		ui.preview.applyMode(true, false, false)
	}

	go func() {
		select {
		case previewDecodeSem <- struct{}{}:
			defer func() { <-previewDecodeSem }()
		case <-ctx.Done():
			return
		}
		if ui.previewGen.Load() != gen {
			return
		}
		dec := decodePreview(ctx, req)
		runOnMain(func() {
			stale := ui.closed || ui.previewGen.Load() != gen
			var tex, floatTex *gdk.Texture
			if dec.pb != nil {
				if !stale {
					tex = gdk.NewTextureForPixbuf(dec.pb)
				}
				dec.pb.Unref()
			} else if dec.tex != nil {
				if stale {
					dec.tex.Unref()
				} else {
					tex = dec.tex
				}
			}
			if dec.floatPB != nil {
				if !stale {
					floatTex = gdk.NewTextureForPixbuf(dec.floatPB)
				}
				dec.floatPB.Unref()
			}
			if stale {
				return
			}
			if dec.kind == previewDisplayVisual && tex == nil {
				if floatTex != nil {
					floatTex.Unref()
				}
				ui.previewHasContent = false
				ui.preview.clear("Can't preview file", true, ui.previewWide)
				return
			}
			if dec.kind == previewDisplayVisual && floatTex == nil {
				floatTex = tex
			}
			cp := cachedPreview{
				key:       key,
				kind:      dec.kind,
				tex:       tex,
				floatTex:  floatTex,
				title:     dec.title,
				subtitle:  dec.subtitle,
				meta:      dec.meta,
				floatMeta: dec.floatMeta,
				text:      dec.text,
				floatText: dec.floatText,
			}
			previewCachePut(cp)
			ui.previewHasContent = true
			ui.preview.show(e, cp, ui.previewWide)
		})
	}()
}

func (ui *normalUI) startEditPath() {
	if ui.editingPath {
		ui.pathEdit.GrabFocus()
		ui.pathEdit.SelectRegion(0, -1)
		return
	}
	ui.endRename(true)
	ui.editingPath = true
	ui.pathEdit.SetText(virtualPath(ui.dir))
	ui.pathStack.SetVisibleChildName("edit")
	ui.pathEdit.GrabFocus()
	ui.pathEdit.SelectRegion(0, -1)
}

// endEditPath leaves address-bar editing mode. With commit set, it navigates
// to the entered directory (staying in edit mode on error so typos can be
// fixed). With focusList set, keyboard focus is returned to the file list.
func (ui *normalUI) endEditPath(commit, focusList bool) {
	if !ui.editingPath {
		return
	}
	if commit {
		curVirtual := virtualPath(ui.dir)
		target := resolvePathInput(ui.pathEdit.GetText(), curVirtual, homeDir())
		if target != "" && target != curVirtual {
			if real, ok := realPathFromVirtual(target); ok {
				target = real
			}
			info, err := os.Stat(target)
			if err != nil {
				ui.setStatus("Can't open folder: "+err.Error(), true, false)
				return
			}
			if !info.IsDir() {
				name := filepath.Base(target)
				if isBrowsableArchive(name, fileContentType(name)) {
					ui.editingPath = false
					ui.pathStack.SetVisibleChildName("label")
					ui.openArchive(Entry{
						Name:  name,
						Path:  target,
						Size:  info.Size(),
						Mtime: info.ModTime(),
					})
					if focusList {
						ui.list.GrabFocus()
					}
					return
				}
				ui.setStatus("Not a folder: "+displayPath(target, homeDir()), true, false)
				return
			}
			ui.editingPath = false
			ui.pathStack.SetVisibleChildName("label")
			ui.navigate(target)
			if focusList {
				ui.list.GrabFocus()
			}
			return
		}
	}
	ui.editingPath = false
	ui.pathStack.SetVisibleChildName("label")
	if focusList {
		ui.list.GrabFocus()
	}
}

// resolvePathInput turns text typed into the address bar into a clean
// absolute path. "~" expands to home; relative paths are resolved against dir.
func resolvePathInput(input, dir, home string) string {
	s := strings.TrimSpace(input)
	if s == "" {
		return ""
	}
	switch {
	case s == "~" && home != "":
		return filepath.Clean(home)
	case strings.HasPrefix(s, "~/") && home != "":
		return filepath.Clean(filepath.Join(home, s[2:]))
	case filepath.IsAbs(s):
		return filepath.Clean(s)
	default:
		return filepath.Clean(filepath.Join(dir, s))
	}
}

// ---- keyboard and menu --------------------------------------------------------

func (ui *normalUI) onKey(keyval uint32, state gdk.ModifierType) bool {
	if ui.renaming != nil {
		return false // the rename field gets all keys
	}
	alt := state&gdk.AltMaskValue != 0
	ctrl := state&gdk.ControlMaskValue != 0
	shift := state&gdk.ShiftMaskValue != 0
	k := int32(gdk.KeyvalToLower(keyval))
	if ui.editingPath {
		if ctrl && !shift && !alt && k == gdk.KEY_l {
			ui.pathEdit.SelectRegion(0, -1)
			return true
		}
		return false // the path field gets all other keys
	}
	switch {
	case ui.hasDeletedAnchor && !ctrl && !alt && (k == gdk.KEY_Down || k == gdk.KEY_KP_Down):
		return ui.selectFromDeletedAnchor(+1)
	case ui.hasDeletedAnchor && !ctrl && !alt && (k == gdk.KEY_Up || k == gdk.KEY_KP_Up):
		return ui.selectFromDeletedAnchor(-1)
	case k == gdk.KEY_BackSpace && !ctrl && !alt, alt && k == gdk.KEY_Up:
		parent, _ := parentDir(ui.dir)
		ui.navigate(parent)
	case alt && k == gdk.KEY_Left:
		ui.back()
	case ctrl && !shift && !alt && k == gdk.KEY_e:
		ui.extractSelection()
	case ctrl && !shift && !alt && k == gdk.KEY_l:
		ui.startEditPath()
	case ctrl && k == gdk.KEY_w:
		ui.win.Close()
	case ctrl && !shift && k == gdk.KEY_c:
		ui.copySelection(false)
	case ctrl && !shift && k == gdk.KEY_x:
		ui.copySelection(true)
	case ctrl && !shift && k == gdk.KEY_v:
		ui.paste()
	case ctrl && !shift && k == gdk.KEY_a:
		ui.sel.SelectAll()
		if ui.hasUp {
			ui.sel.UnselectItem(0)
		}
	case ctrl && !shift && !alt && k == gdk.KEY_h:
		ui.toggleHidden()
	case ctrl && !shift && !alt && k == gdk.KEY_p:
		ui.togglePreview()
	case ctrl && shift && k == gdk.KEY_n:
		ui.newFolder()
	case k == gdk.KEY_F2 && !ctrl && !alt:
		ui.startRename()
	case k == gdk.KEY_Delete && shift && !ctrl:
		ui.deleteSelection()
	case k == gdk.KEY_Delete && !ctrl && !alt:
		ui.trashSelection()
	case k == gdk.KEY_Menu, shift && k == gdk.KEY_F10:
		ui.showMenuForSelection()
	default:
		return false
	}
	return true
}

// showMenu opens the context menu at (x, y) in list coordinates. A click on
// an unselected row selects just that row first; a click on empty space
// clears the selection (so the menu offers Paste / New Folder).
func (ui *normalUI) showMenu(x, y float64) {
	ui.endRename(true)
	ui.endEditPath(false, false)
	if r := ui.rowAt(x, y); r != nil && r.path != "" {
		pos := gtk.ListItemNewFromInternalPtr(r.item).GetPosition()
		if !ui.sel.IsSelected(pos) {
			ui.sel.SelectItem(pos, true)
		}
	} else {
		ui.sel.UnselectAll()
	}
	ui.popupMenu(x, y)
}

// showMenuForSelection opens the context menu below the first selected row
// (keyboard: Menu key, Shift+F10).
func (ui *normalUI) showMenuForSelection() {
	x, y := 24.0, 24.0
	if paths := ui.selectedPaths(); len(paths) > 0 {
		for _, r := range ui.rows {
			if r.path == paths[0] {
				var b graphene.Rect
				if r.box.ComputeBounds(&ui.list.Widget, &b) {
					x, y = float64(b.GetX())+40, float64(b.GetY()+b.GetHeight())
				}
				break
			}
		}
	}
	ui.popupMenu(x, y)
}

func (ui *normalUI) popupMenu(x, y float64) {
	ui.updateActions()
	ui.menu.SetPointingTo(&gdk.Rectangle{X: int32(x), Y: int32(y), Width: 1, Height: 1})
	ui.menu.Popup()
}

// rowAt finds the row widget under (x, y) in list coordinates.
func (ui *normalUI) rowAt(x, y float64) *row {
	w := ui.list.Pick(x, y, gtk.PickDefaultValue)
	for w != nil && w.GoPointer() != ui.list.GoPointer() {
		if r := rowByObject[w.GoPointer()]; r != nil {
			return r
		}
		w = w.GetParent()
	}
	return nil
}

// ---- status line -----------------------------------------------------------------

// setStatus shows msg in the status line. Errors are highlighted; working
// messages show the Cancel button. Plain messages hide after a few seconds.
func (ui *normalUI) setStatus(msg string, isError, working bool) {
	if ui.closed {
		return
	}
	ui.statusGen++
	ui.statusLabel.SetText(msg)
	if isError {
		ui.statusLabel.AddCssClass("error")
	} else {
		ui.statusLabel.RemoveCssClass("error")
	}
	ui.statusCancel.SetVisible(working)
	ui.status.SetVisible(true)
	if !working {
		statusTimerSeq++
		statusTimers[statusTimerSeq] = statusTimer{ui, ui.statusGen}
		delay := uint32(4000)
		if isError {
			delay = 10000
		}
		glib.TimeoutAdd(delay, &nStatusTimeout, statusTimerSeq)
	}
}

// ---- rename and new folder --------------------------------------------------

// startRename opens the rename field for the single selected entry.
func (ui *normalUI) startRename() {
	if ui.inArchive() {
		ui.setStatus("Archive is read-only", false, false)
		return
	}
	paths := ui.selectedPaths()
	if len(paths) != 1 {
		if len(paths) > 1 {
			ui.setStatus("Select a single item to rename", false, false)
		}
		return
	}
	ui.renameEntry(paths[0])
}

func (ui *normalUI) renameEntry(path string) {
	ui.endRename(false)
	ui.renamePath = path
	for _, r := range ui.rows {
		if r.path == path {
			r.beginRename()
			return
		}
	}
	// not on screen yet: scroll there; nBind starts the rename
	for i := uint32(0); i < ui.paths.GetNItems(); i++ {
		if ui.paths.GetString(i) == path {
			ui.list.ScrollTo(i, gtk.ListScrollNoneValue, nil)
			return
		}
	}
}

func (r *row) beginRename() {
	r.ui.renaming = r
	name := filepath.Base(r.path)
	r.edit.SetText(name)
	r.stack.SetVisibleChildName("edit")
	r.edit.GrabFocus()
	// select the name without its extension, like other file managers
	end := utf8.RuneCountInString(name)
	if e := r.ui.entries[r.path]; !e.IsDir {
		if ext := filepath.Ext(name); ext != "" && ext != name {
			end -= utf8.RuneCountInString(ext)
		}
	}
	r.edit.SelectRegion(0, int32(end))
}

// endRename closes the rename field, renaming the entry if commit is set.
func (ui *normalUI) endRename(commit bool) {
	r := ui.renaming
	path := ui.renamePath
	ui.renaming = nil
	ui.renamePath = ""
	if r == nil {
		return
	}
	newName := r.edit.GetText()
	r.stack.SetVisibleChildName("label")
	ui.list.GrabFocus()
	if !commit || newName == filepath.Base(path) {
		return
	}
	newPath, err := renameEntry(path, newName)
	if err != nil {
		ui.setStatus("Can't rename: "+err.Error(), true, false)
		return
	}
	reloadAll(ui.dir)
	ui.reload([]string{newPath}, true)
}

func (ui *normalUI) newFolder() {
	if ui.inArchive() {
		ui.setStatus("Archive is read-only", false, false)
		return
	}
	p, err := newFolder(ui.dir, "New Folder")
	if err != nil {
		ui.setStatus("Can't create folder: "+err.Error(), true, false)
		return
	}
	reloadAll(ui.dir)
	ui.reload([]string{p}, false)
	ui.renameEntry(p)
}

// ---- clipboard, trash, delete --------------------------------------------------

func (ui *normalUI) copySelection(cut bool) {
	if cut && ui.inArchive() {
		ui.setStatus("Archive is read-only", false, false)
		return
	}
	paths := ui.selectedPaths()
	if len(paths) == 0 {
		return
	}
	setClipboardFiles(paths, cut)
	verb := "Copied"
	if cut {
		verb = "Cut"
	}
	ui.setStatus(fmt.Sprintf("%s %s to the clipboard", verb, countItems(paths)), false, false)
}

func (ui *normalUI) paste() {
	if ui.inArchive() {
		ui.setStatus("Archive is read-only", false, false)
		return
	}
	if ui.job != nil {
		return
	}
	dir := ui.dir
	readClipboardFiles(func(paths []string, cut bool, err error) {
		switch {
		case ui.closed, ui.job != nil:
		case err != nil:
			ui.setStatus("Can't read the clipboard: "+err.Error(), true, false)
		case len(paths) == 0:
			ui.setStatus("No files on the clipboard", false, false)
		default:
			kind := JobCopy
			if cut {
				kind = JobMove
			}
			ui.startJob(&Job{Kind: kind, Srcs: paths, DstDir: dir}, cut)
		}
	})
}

func (ui *normalUI) extractSelection() {
	if ui.inArchive() {
		ui.setStatus("Archive is read-only", false, false)
		return
	}
	if ui.job != nil {
		return
	}
	archives := ui.selectedArchives()
	if len(archives) == 0 {
		return
	}
	ui.startJob(&Job{Kind: JobExtract, Srcs: archives, DstDir: ui.dir}, false)
}

func (ui *normalUI) trashSelection() {
	if ui.inArchive() {
		ui.setStatus("Archive is read-only", false, false)
		return
	}
	if paths := ui.selectedPaths(); len(paths) > 0 && ui.job == nil {
		ui.startJob(&Job{Kind: JobTrash, Srcs: paths, Trash: gioTrash}, false)
	}
}

func (ui *normalUI) deleteSelection() {
	if ui.inArchive() {
		ui.setStatus("Archive is read-only", false, false)
		return
	}
	paths := ui.selectedPaths()
	if len(paths) == 0 || ui.job != nil {
		return
	}
	title := fmt.Sprintf("Permanently delete %s?", countItems(paths))
	if len(paths) == 1 {
		title = fmt.Sprintf("Permanently delete “%s”?", filepath.Base(paths[0]))
	}
	showDialog(&ui.win.Window, title, "This can't be undone.", "",
		[]dialogButton{{"Cancel", ""}, {"Delete", "destructive-action"}}, 0,
		func(choice int, _ bool) {
			if choice == 1 && !ui.closed && ui.job == nil {
				ui.startJob(&Job{Kind: JobDelete, Srcs: paths}, false)
			}
		})
}

// ---- running jobs -------------------------------------------------------------------

// startJob runs job in the background, showing progress in the status line
// and asking about conflicts with a dialog. clearCut empties the clipboard
// afterwards (a cut has been pasted).
func (ui *normalUI) startJob(job *Job, clearCut bool) {
	ui.job = job
	verb := job.Kind.verb()
	ui.setStatus(verb+"…", false, true)

	job.Progress = func(done, total int, name string) {
		if name == "" {
			return
		}
		msg := fmt.Sprintf("%s “%s”", verb, name)
		if total > 1 {
			msg += fmt.Sprintf(" (%d of %d)", done+1, total)
		}
		runOnMain(func() { ui.setStatus(msg+"…", false, true) })
	}
	job.Ask = func(c Conflict) (ConflictChoice, bool) {
		answer := make(chan [2]int, 1)
		runOnMain(func() {
			ui.askConflict(c, func(choice ConflictChoice, all bool) {
				a := 0
				if all {
					a = 1
				}
				answer <- [2]int{int(choice), a}
			})
		})
		a := <-answer
		return ConflictChoice(a[0]), a[1] == 1
	}

	go func() {
		res := job.Run()
		runOnMain(func() { ui.jobDone(job, res, clearCut) })
	}()
}

func (ui *normalUI) jobDone(job *Job, res JobResult, clearCut bool) {
	ui.job = nil
	if clearCut && len(res.Errors) == 0 && !res.Cancelled {
		clearClipboardFiles()
	}

	dirs := []string{}
	if job.DstDir != "" {
		dirs = append(dirs, job.DstDir)
	}
	for _, s := range job.Srcs {
		dirs = append(dirs, filepath.Dir(s))
	}
	reloadAll(dirs...)
	if !ui.closed && len(res.Created) > 0 && job.DstDir == ui.dir {
		ui.reload(res.Created, true)
	}

	done := map[JobKind]string{
		JobCopy:    "Copied",
		JobMove:    "Moved",
		JobTrash:   "Moved to trash",
		JobDelete:  "Deleted",
		JobExtract: "Extracted",
	}[job.Kind]
	switch {
	case len(res.Errors) > 0:
		msg := fmt.Sprintf("Couldn't finish: %v", res.Errors[0])
		if len(res.Errors) > 1 {
			msg += fmt.Sprintf(" (and %d more errors)", len(res.Errors)-1)
		}
		ui.setStatus(msg, true, false)
	case res.Cancelled:
		ui.setStatus("Cancelled", false, false)
	case job.Kind == JobCopy || job.Kind == JobMove || job.Kind == JobExtract:
		ui.setStatus(fmt.Sprintf("%s %s", done, countItems(res.Created)), false, false)
	default:
		ui.setStatus(fmt.Sprintf("%s %s", done, countItems(job.Srcs)), false, false)
	}
}

// askConflict shows the conflict dialog and calls answer with the choice.
func (ui *normalUI) askConflict(c Conflict, answer func(ConflictChoice, bool)) {
	if ui.closed {
		answer(ConflictCancel, false)
		return
	}
	name := filepath.Base(c.Dst)
	kind := "A file"
	if c.DstIsDir {
		kind = "A folder"
	}
	title := fmt.Sprintf("%s named “%s” already exists", kind, name)
	body := "in " + displayPath(filepath.Dir(c.Dst), homeDir())

	var buttons []dialogButton
	var choices []ConflictChoice
	add := func(label, style string, ch ConflictChoice) {
		buttons = append(buttons, dialogButton{label, style})
		choices = append(choices, ch)
	}
	add("Cancel", "", ConflictCancel)
	add("Skip", "", ConflictSkip)
	add("Keep Both", "", ConflictKeepBoth)
	switch {
	case c.ReplaceMeansMerge:
		add("Merge", "suggested-action", ConflictReplace)
		body += ". Merging adds the contents to the existing folder, asking again about files that exist in both."
	case c.CanReplace:
		add("Replace", "destructive-action", ConflictReplace)
	default:
		body += ". It can't be replaced, because one is a file and the other a folder."
	}
	showDialog(&ui.win.Window, title, body, "Apply to all conflicts", buttons, 2,
		func(i int, all bool) {
			if i < 0 {
				answer(ConflictCancel, false)
				return
			}
			answer(choices[i], all)
		})
}

// countItems renders "1 item" / "3 items" (or the name when there is one).
func countItems(paths []string) string {
	if len(paths) == 1 {
		return "“" + filepath.Base(paths[0]) + "”"
	}
	return fmt.Sprintf("%d items", len(paths))
}

func homeDir() string {
	h, _ := os.UserHomeDir()
	return strings.TrimSuffix(h, "/")
}
