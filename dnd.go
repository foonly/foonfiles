package main

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"codeberg.org/puregotk/puregotk/v4/gdk"
	"codeberg.org/puregotk/puregotk/v4/gio"
	"codeberg.org/puregotk/puregotk/v4/glib"
	"codeberg.org/puregotk/puregotk/v4/gobject"
	"codeberg.org/puregotk/puregotk/v4/gtk"
	"codeberg.org/puregotk/puregotk/v4/pango"
)

// Drag-and-drop for normal mode:
//
//   - Drag out: each list row carries a GtkDragSource offering text/uri-list
//     (for file-aware apps, browsers, editors, terminals, and other foonfiles
//     windows) plus text/plain;charset=utf-8 (for plain text targets).
//   - Drag in: the list view carries a GtkDropTargetAsync accepting
//     text/uri-list drops, targeting either the hovered folder row or the
//     current directory. External and cross-window drops copy; dropping onto a
//     folder row within the same window moves (unless dragging from a
//     read-only archive or holding Ctrl to copy).

// dragPayloads builds the MIME representations offered when dragging paths out.
func dragPayloads(paths []string) map[string]string {
	uris := make([]string, len(paths))
	for i, p := range paths {
		uris[i] = fileURI(p)
	}
	return map[string]string{
		mimeURIList: strings.Join(uris, "\r\n") + "\r\n",
		mimeText:    strings.Join(paths, "\n"),
	}
}

// newDragContentProvider returns a freshly referenced GdkContentProvider for
// dragging paths (transfer full; caller hands it directly to GtkDragSource).
func newDragContentProvider(paths []string) *gdk.ContentProvider {
	if len(paths) == 0 {
		return nil
	}
	payloads := dragPayloads(paths)
	var providers []uintptr
	for _, mime := range []string{mimeURIList, mimeText} {
		data := []byte(payloads[mime])
		b := glib.NewBytes(data, uint(len(data)))
		providers = append(providers, gdk.NewContentProviderForBytes(mime, b).GoPointer())
		b.Unref()
	}
	union := gdk.NewContentProviderUnion(uintptr(unsafe.Pointer(&providers[0])), uint(len(providers)))
	runtime.KeepAlive(providers)
	return union
}

// dragIconLabel returns the short label shown in the drag icon chip.
func dragIconLabel(paths []string) string {
	if len(paths) == 1 {
		return filepath.Base(paths[0])
	}
	return fmt.Sprintf("%d items", len(paths))
}

// canDropPathsInto reports whether srcs can be copy-dropped into dstDir.
// It rejects empty or read-only archive destinations, dropping a folder into
// itself or one of its descendants, and in-app drops back into the exact
// folder every item already lives in (preventing accidental duplicates from
// tiny mouse slips).
func canDropPathsInto(srcs []string, dstDir string) bool {
	if len(srcs) == 0 || dstDir == "" || isInArchive(dstDir) {
		return false
	}
	dst := filepath.Clean(dstDir)
	allSameDir := true
	for _, s := range srcs {
		clean := filepath.Clean(s)
		if dst == clean || isInside(dst, clean) {
			return false
		}
		if filepath.Dir(clean) != dst {
			allSameDir = false
		}
	}
	return !allSameDir
}

func anyInArchive(paths []string) bool {
	for _, p := range paths {
		if isInArchive(p) {
			return true
		}
	}
	return false
}

// inAppDropAction picks the drag action for an in-app drop. Dragging within
// the same window onto a folder row (subfolder or "..") moves the items unless
// they come from a read-only archive or Ctrl narrows offered to Copy.
// Cross-window drops always copy.
func inAppDropAction(sameWindow, ontoFolderRow bool, srcs []string, dstDir string, offered gdk.DragAction) gdk.DragAction {
	if !canDropPathsInto(srcs, dstDir) {
		return gdk.ActionNoneValue
	}
	if sameWindow && ontoFolderRow && !anyInArchive(srcs) && offered&gdk.ActionMoveValue != 0 {
		return gdk.ActionMoveValue
	}
	if offered&gdk.ActionCopyValue != 0 {
		return gdk.ActionCopyValue
	}
	return gdk.ActionNoneValue
}

// activeDrag remembers the source window and dragged paths for an ongoing
// in-app drag, keyed by GdkDrag pointer, so drops into a foonfiles window know
// the sources immediately without a pipe round-trip (and can choose move vs
// copy or reject invalid targets while hovering).
type activeDrag struct {
	ui           *normalUI
	paths        []string
	handledInApp bool
}

var activeDrags = map[uintptr]*activeDrag{}

func inAppDrag(drop *gdk.Drop) (*activeDrag, bool) {
	if drop == nil {
		return nil, false
	}
	drag := drop.GetDrag()
	if drag == nil {
		return nil, false
	}
	defer drag.Unref()
	ad, ok := activeDrags[drag.GoPointer()]
	return ad, ok
}

// pendingDrop holds the state of an async external drop read while the pipe is
// being drained off the main thread.
type pendingDrop struct {
	ui     *normalUI
	drop   *gdk.Drop
	dstDir string
}

var (
	dropReadSeq  uintptr
	pendingDrops = map[uintptr]*pendingDrop{}

	// Shared GtkDragSource signal handlers (purego has a finite callback limit).
	nDragPrepare = func(s gtk.DragSource, _, _ float64) gdk.ContentProvider {
		r := rowByObject[s.GoPointer()]
		if r == nil {
			return gdk.ContentProvider{}
		}
		return r.ui.prepareDrag(r, &s)
	}
	nDragBegin = func(s gtk.DragSource, dragPtr uintptr) {
		if r := rowByObject[s.GoPointer()]; r != nil {
			r.ui.beginDrag(dragPtr)
		}
	}
	nDragEnd = func(s gtk.DragSource, dragPtr uintptr, _ bool) {
		ad := activeDrags[dragPtr]
		delete(activeDrags, dragPtr)
		if r := rowByObject[s.GoPointer()]; r != nil {
			r.ui.pendingDragPaths = nil
		}
		if ad != nil && !ad.handledInApp && dragPtr != 0 {
			drag := gdk.DragNewFromInternalPtr(dragPtr)
			if drag.GetSelectedAction() == gdk.ActionMoveValue {
				var dirs []string
				for _, p := range ad.paths {
					dirs = append(dirs, filepath.Dir(p))
				}
				reloadAll(dirs...)
			}
		}
	}

	// Shared GtkDropTargetAsync signal handlers.
	nDropAccept = func(t gtk.DropTargetAsync, dropPtr uintptr) bool {
		ui := uiByObject[t.GoPointer()]
		if ui == nil || ui.closed || ui.job != nil {
			return false
		}
		drop := gdk.DropNewFromInternalPtr(dropPtr)
		actions := drop.GetActions()
		if _, inApp := inAppDrag(drop); inApp {
			if actions&(gdk.ActionCopyValue|gdk.ActionMoveValue) == 0 {
				return false
			}
		} else if actions&gdk.ActionCopyValue == 0 {
			return false
		}
		formats := drop.GetFormats()
		return formats != nil && formats.ContainMimeType(mimeURIList)
	}
	nDropEnter = func(t gtk.DropTargetAsync, dropPtr uintptr, x, y float64) gdk.DragAction {
		if ui := uiByObject[t.GoPointer()]; ui != nil {
			return ui.onDropHover(dropPtr, x, y)
		}
		return gdk.ActionNoneValue
	}
	nDropMotion = func(t gtk.DropTargetAsync, dropPtr uintptr, x, y float64) gdk.DragAction {
		if ui := uiByObject[t.GoPointer()]; ui != nil {
			return ui.onDropHover(dropPtr, x, y)
		}
		return gdk.ActionNoneValue
	}
	nDropLeave = func(t gtk.DropTargetAsync, _ uintptr) {
		if ui := uiByObject[t.GoPointer()]; ui != nil {
			ui.setDropHighlight(nil, false)
		}
	}
	nDrop = func(t gtk.DropTargetAsync, dropPtr uintptr, x, y float64) bool {
		if ui := uiByObject[t.GoPointer()]; ui != nil {
			return ui.onDrop(dropPtr, x, y)
		}
		return false
	}

	// Shared GAsyncReadyCallback for reading external text/uri-list drops.
	dropReadCallback gio.AsyncReadyCallback = func(_, res, userData uintptr) {
		pd := pendingDrops[userData]
		delete(pendingDrops, userData)
		if pd == nil {
			return
		}
		var outMime string
		stream, err := pd.drop.ReadFinish(&gio.AsyncResultBase{Ptr: res}, &outMime)
		if err != nil || stream == nil {
			pd.drop.Finish(gdk.ActionNoneValue)
			pd.drop.Unref()
			if err != nil && !pd.ui.closed {
				pd.ui.setStatus("Can't read dropped files: "+err.Error(), true, false)
			}
			return
		}
		go func() {
			data, err := readStream(stream)
			var paths []string
			if err == nil {
				paths, _ = parseClipboardFiles(mimeURIList, string(data))
			}
			runOnMain(func() {
				action := gdk.ActionNoneValue
				if err == nil && len(paths) > 0 && !pd.ui.closed && pd.ui.job == nil && !isInArchive(pd.dstDir) {
					action = gdk.ActionCopyValue
				}
				pd.drop.Finish(action)
				pd.drop.Unref()
				if pd.ui.closed {
					return
				}
				switch {
				case err != nil:
					pd.ui.setStatus("Can't read dropped files: "+err.Error(), true, false)
				case len(paths) == 0:
					pd.ui.setStatus("No local files in drop", false, false)
				case pd.ui.job != nil:
					pd.ui.setStatus("Another operation is already running", false, false)
				case isInArchive(pd.dstDir):
					pd.ui.setStatus("Archive is read-only", false, false)
				default:
					pd.ui.startJob(&Job{Kind: JobCopy, Srcs: paths, DstDir: pd.dstDir}, false)
				}
			})
		}()
	}
)

// attachDragSource installs a GtkDragSource on r.box.
// Attaching to each row (rather than ui.list) lets GtkListView's rubberband
// selection keep working on empty space and lets r.edit claim text-selection
// drags while renaming.
func (r *row) attachDragSource() {
	src := gtk.NewDragSource()
	src.SetButton(1)
	src.SetActions(gdk.ActionCopyValue | gdk.ActionMoveValue)
	r.dragPtr = src.GoPointer()
	rowByObject[r.dragPtr] = r
	src.ConnectPrepare(&nDragPrepare)
	src.ConnectDragBegin(&nDragBegin)
	src.ConnectDragEnd(&nDragEnd)
	r.box.AddController(&src.EventController)
}

// attachDropTarget installs a GtkDropTargetAsync on ui.list.
func (ui *normalUI) attachDropTarget() {
	b := gdk.NewContentFormatsBuilder()
	b.AddMimeType(mimeURIList)
	formats := b.FreeToFormats()
	// gtk_drop_target_async_new takes transfer-full ownership of formats.
	target := gtk.NewDropTargetAsync(formats, gdk.ActionCopyValue|gdk.ActionMoveValue)
	ui.registerObject(target.GoPointer())
	target.ConnectAccept(&nDropAccept)
	target.ConnectDragEnter(&nDropEnter)
	target.ConnectDragMotion(&nDropMotion)
	target.ConnectDragLeave(&nDropLeave)
	target.ConnectDrop(&nDrop)
	ui.list.AddController(&target.EventController)
}

func (ui *normalUI) prepareDrag(r *row, src *gtk.DragSource) gdk.ContentProvider {
	if ui.closed || r == nil || r.path == "" || ui.renaming != nil {
		return gdk.ContentProvider{}
	}
	pos := gtk.ListItemNewFromInternalPtr(r.item).GetPosition()
	if ui.hasUp && pos == 0 {
		return gdk.ContentProvider{}
	}
	ui.endEditPath(false, false)

	var paths []string
	if ui.sel.IsSelected(pos) {
		paths = ui.selectedPaths()
	} else {
		ui.sel.SelectItem(pos, true)
		paths = []string{r.path}
	}
	if len(paths) == 0 {
		return gdk.ContentProvider{}
	}
	if anyInArchive(paths) {
		src.SetActions(gdk.ActionCopyValue)
	} else {
		src.SetActions(gdk.ActionCopyValue | gdk.ActionMoveValue)
	}
	ui.pendingDragPaths = paths
	p := newDragContentProvider(paths)
	if p == nil {
		ui.pendingDragPaths = nil
		return gdk.ContentProvider{}
	}
	return *p // transfer full to GTK
}

func (ui *normalUI) beginDrag(dragPtr uintptr) {
	paths := ui.pendingDragPaths
	ui.pendingDragPaths = nil
	if len(paths) == 0 || dragPtr == 0 {
		return
	}
	activeDrags[dragPtr] = &activeDrag{ui: ui, paths: paths}

	drag := gdk.DragNewFromInternalPtr(dragPtr)
	icon := gtk.DragIconGetForDrag(drag)
	if icon == nil {
		return
	}
	defer icon.Unref()
	chip := buildDragIcon(paths, ui.entries)
	icon.SetChild(&chip.Widget)
	drag.SetHotspot(16, 16)
}

func buildDragIcon(paths []string, entries map[string]Entry) *gtk.Box {
	chip := gtk.NewBox(gtk.OrientationHorizontalValue, 6)
	chip.AddCssClass("foonfiles-drag-icon")

	e, ok := entries[paths[0]]
	if !ok {
		e = Entry{Name: filepath.Base(paths[0]), Path: paths[0]}
	}
	img := newIconImage()
	setEntryIcon(img, e)
	chip.Append(&img.Widget)

	label := gtk.NewLabel(dragIconLabel(paths))
	label.SetEllipsize(pango.EllipsizeMiddleValue)
	label.SetMaxWidthChars(32)
	chip.Append(&label.Widget)
	return chip
}

// dropTarget resolves the destination directory and (if hovering a folder row)
// that row for a drop at (x, y) in ui.list coordinates. Returns ("", nil) when
// dropping here is not allowed (e.g. inside a read-only archive or while a job
// is running).
func (ui *normalUI) dropTarget(x, y float64) (dstDir string, hoverRow *row) {
	if ui.closed || ui.job != nil {
		return "", nil
	}
	if r := ui.rowAt(x, y); r != nil && r.path != "" {
		if e, ok := ui.entries[r.path]; ok && e.IsDir {
			if isInArchive(e.Path) {
				return "", nil
			}
			return e.Path, r
		}
	}
	if ui.inArchive() {
		return "", nil
	}
	return ui.dir, nil
}

func (ui *normalUI) setDropHighlight(hoverRow *row, listActive bool) {
	if ui.dropHoverRow != hoverRow {
		if ui.dropHoverRow != nil {
			ui.dropHoverRow.box.RemoveCssClass("foonfiles-drop-row")
		}
		ui.dropHoverRow = hoverRow
		if hoverRow != nil {
			hoverRow.box.AddCssClass("foonfiles-drop-row")
		}
	}
	if ui.dropListActive != listActive {
		ui.dropListActive = listActive
		if ui.scrolled != nil {
			if listActive {
				ui.scrolled.AddCssClass("foonfiles-drop-active")
			} else {
				ui.scrolled.RemoveCssClass("foonfiles-drop-active")
			}
		}
	}
}

func (ui *normalUI) onDropHover(dropPtr uintptr, x, y float64) gdk.DragAction {
	dstDir, hoverRow := ui.dropTarget(x, y)
	if dstDir == "" {
		ui.setDropHighlight(nil, false)
		return gdk.ActionNoneValue
	}
	drop := gdk.DropNewFromInternalPtr(dropPtr)
	if ad, ok := inAppDrag(drop); ok {
		action := inAppDropAction(ad.ui == ui, hoverRow != nil, ad.paths, dstDir, drop.GetActions())
		if action == gdk.ActionNoneValue {
			ui.setDropHighlight(nil, false)
			return gdk.ActionNoneValue
		}
		ui.setDropHighlight(hoverRow, hoverRow == nil)
		return action
	}
	ui.setDropHighlight(hoverRow, hoverRow == nil)
	return gdk.ActionCopyValue
}

func (ui *normalUI) onDrop(dropPtr uintptr, x, y float64) bool {
	ui.setDropHighlight(nil, false)
	dstDir, hoverRow := ui.dropTarget(x, y)
	if dstDir == "" {
		return false
	}
	drop := gdk.DropNewFromInternalPtr(dropPtr)
	if ad, ok := inAppDrag(drop); ok {
		action := inAppDropAction(ad.ui == ui, hoverRow != nil, ad.paths, dstDir, drop.GetActions())
		if action == gdk.ActionNoneValue {
			return false
		}
		ad.handledInApp = true
		kind := JobCopy
		if action == gdk.ActionMoveValue {
			kind = JobMove
		}
		drop.Finish(action)
		ui.startJob(&Job{Kind: kind, Srcs: append([]string(nil), ad.paths...), DstDir: dstDir}, false)
		return true
	}

	formats := drop.GetFormats()
	if formats == nil || !formats.ContainMimeType(mimeURIList) {
		return false
	}
	gobject.IncreaseRef(dropPtr)
	dropReadSeq++
	seq := dropReadSeq
	pendingDrops[seq] = &pendingDrop{ui: ui, drop: drop, dstDir: dstDir}
	drop.ReadAsync([]string{mimeURIList}, 0, nil, &dropReadCallback, seq)
	return true
}
