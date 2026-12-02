package main

import (
	"fmt"
	"strings"

	"codeberg.org/puregotk/puregotk/v4/gdk"
	"codeberg.org/puregotk/puregotk/v4/gio"
	"codeberg.org/puregotk/puregotk/v4/gtk"
	"codeberg.org/puregotk/puregotk/v4/pango"
)

const (
	// previewSideMinWidth is the window width (in pixels) at which the preview
	// switches from a floating hover box to a right-side pane.
	previewSideMinWidth = 960

	// previewSideWidth is the default width of the right-side preview pane.
	previewSideWidth = 320

	// previewFloatMaxW and previewFloatMaxH cap the floating preview image
	// size so it stays a compact card in the corner of narrow windows.
	previewFloatMaxW = 260
	previewFloatMaxH = 200

	// previewMaxDecodePx caps the decoded image dimensions so large photos
	// stay fast and light on memory.
	previewMaxDecodePx = 800

	// previewCacheMax is the number of decoded previews kept in memory.
	previewCacheMax = 48
)

// previewUseSidePane reports whether a window of width w is wide enough to
// show the preview in a right-side pane rather than a floating box.
func previewUseSidePane(w int32) bool {
	return w >= previewSideMinWidth
}

// fitWithin scales (w, h) down to fit inside (maxW, maxH) while preserving
// aspect ratio. Images already within the bounds are returned unchanged.
func fitWithin(w, h, maxW, maxH int32) (int32, int32) {
	if w <= 0 || h <= 0 || (w <= maxW && h <= maxH) {
		return w, h
	}
	// Compare w/maxW vs h/maxH using 64-bit cross-multiplication.
	if int64(w)*int64(maxH) >= int64(h)*int64(maxW) {
		nh := int32(int64(h) * int64(maxW) / int64(w))
		return maxW, max(1, nh)
	}
	nw := int32(int64(w) * int64(maxH) / int64(h))
	return max(1, nw), maxH
}

// makePreviewRequest captures main-thread MIME metadata for e before handing
// decoding off to a background goroutine. Must be called on the GTK main thread.
func makePreviewRequest(e Entry, showHidden bool) previewRequest {
	req := previewRequest{
		entry:      e,
		showHidden: showHidden,
	}
	if !e.IsDir {
		ctype := fileContentType(e.Name)
		req.ctype = ctype
		if ctype != "" {
			req.typeDesc = gio.ContentTypeGetDescription(ctype)
			req.isTextHint = gio.ContentTypeIsA(ctype, "text/plain")
		}
	}
	return req
}

// previewCacheKey identifies a specific version of a file or directory on disk.
type previewCacheKey struct {
	path       string
	size       int64
	mtime      int64
	showHidden bool
}

func makePreviewKey(e Entry, showHidden bool) previewCacheKey {
	return previewCacheKey{
		path:       e.Path,
		size:       e.Size,
		mtime:      e.Mtime.UnixNano(),
		showHidden: e.IsDir && showHidden,
	}
}

type cachedPreview struct {
	key       previewCacheKey
	kind      previewDisplayKind
	tex       *gdk.Texture // full preview texture (side pane)
	floatTex  *gdk.Texture // downscaled texture (floating box); may equal tex
	title     string
	subtitle  string
	meta      string
	floatMeta string
	text      string
	floatText string
}

func (c cachedPreview) unref() {
	if c.floatTex != nil && c.floatTex != c.tex {
		c.floatTex.Unref()
	}
	if c.tex != nil {
		c.tex.Unref()
	}
}

// previewCache is a small main-thread-only LRU cache of decoded previews.
var previewCache []cachedPreview

func previewCacheGet(key previewCacheKey) (cachedPreview, bool) {
	for i, c := range previewCache {
		if c.key == key {
			if i > 0 {
				copy(previewCache[1:i+1], previewCache[0:i])
				previewCache[0] = c
			}
			return c, true
		}
	}
	return cachedPreview{}, false
}

func previewCachePut(entry cachedPreview) {
	for i, c := range previewCache {
		if c.key == entry.key {
			if c.tex != entry.tex || c.floatTex != entry.floatTex {
				c.unref()
			}
			previewCache[i] = entry
			if i > 0 {
				copy(previewCache[1:i+1], previewCache[0:i])
				previewCache[0] = entry
			}
			return
		}
	}
	if len(previewCache) >= previewCacheMax {
		evicted := previewCache[len(previewCache)-1]
		evicted.unref()
		previewCache = previewCache[:len(previewCache)-1]
	}
	previewCache = append([]cachedPreview{entry}, previewCache...)
}

// previewDecodeSem limits concurrent background decodes when the user
// holds down an arrow key in a folder full of large files.
var previewDecodeSem = make(chan struct{}, 2)

// formatPreviewMeta formats image dimensions and file size for the preview caption.
func formatPreviewMeta(size int64, origW, origH int32) string {
	var parts []string
	if origW > 0 && origH > 0 {
		parts = append(parts, fmt.Sprintf("%d × %d", origW, origH))
	}
	if size >= 0 {
		parts = append(parts, formatSize(size))
	}
	return strings.Join(parts, " · ")
}

// clearPicture clears a GtkPicture safely (puregotk's SetPaintable(nil) panics).
func clearPicture(pic *gtk.Picture) {
	xPictureSetPaintable(pic.GoPointer(), 0)
}

// previewWidgets holds the side-pane and floating-box preview widgets for one
// normalUI window.
type previewWidgets struct {
	// Right-side pane (end child of GtkPaned; shown when previewOn && wide)
	sideBox   *gtk.Box
	sideStack *gtk.Stack

	// Side-pane visual page (images, PDFs, videos, audio cover art)
	sidePic  *gtk.Picture
	sideName *gtk.Label
	sideMeta *gtk.Label

	// Side-pane text page (plain text, source code, archives, directories)
	sideTextScroll *gtk.ScrolledWindow
	sideTextView   *gtk.TextView
	sideTextBuf    *gtk.TextBuffer
	sideTextName   *gtk.Label
	sideTextMeta   *gtk.Label

	// Side-pane info page (audio without art, generic/binary files, empty folders)
	sideInfoIcon    *gtk.Image
	sideInfoName    *gtk.Label
	sideInfoType    *gtk.Label
	sideInfoDetails *gtk.Label

	// Side-pane empty / multi-select message
	sideEmpty *gtk.Label

	// Floating hover box (overlaid on the list when previewOn && !wide && hasContent)
	floatBox   *gtk.Box
	floatStack *gtk.Stack

	// Floating visual page
	floatPic  *gtk.Picture
	floatMeta *gtk.Label

	// Floating text page
	floatText     *gtk.Label
	floatTextMeta *gtk.Label

	// Floating info page
	floatInfoIcon *gtk.Image
	floatInfoName *gtk.Label
	floatInfoMeta *gtk.Label
}

func buildPreviewWidgets() *previewWidgets {
	p := &previewWidgets{}

	// ---- Right-side pane ----------------------------------------------------
	p.sideBox = gtk.NewBox(gtk.OrientationVerticalValue, 8)
	p.sideBox.SetSizeRequest(200, -1)
	p.sideBox.AddCssClass("foonfiles-preview-side")
	p.sideBox.SetVisible(false)

	// Visual page
	p.sidePic = gtk.NewPicture()
	p.sidePic.SetContentFit(gtk.ContentFitContainValue)
	p.sidePic.SetCanShrink(true)
	p.sidePic.SetHexpand(true)
	p.sidePic.SetVexpand(true)

	p.sideName = gtk.NewLabel("")
	p.sideName.SetXalign(0.5)
	p.sideName.SetMaxWidthChars(30)
	p.sideName.SetEllipsize(pango.EllipsizeMiddleValue)
	p.sideName.AddCssClass("foonfiles-preview-name")

	p.sideMeta = gtk.NewLabel("")
	p.sideMeta.SetXalign(0.5)
	p.sideMeta.SetJustify(gtk.JustifyCenterValue)
	p.sideMeta.SetWrap(true)
	p.sideMeta.SetWrapMode(pango.WrapWordCharValue)
	p.sideMeta.AddCssClass("dim-label")
	p.sideMeta.AddCssClass("foonfiles-preview-meta")

	visualPage := gtk.NewBox(gtk.OrientationVerticalValue, 4)
	visualPage.SetVexpand(true)
	visualPage.Append(&p.sidePic.Widget)
	visualPage.Append(&p.sideName.Widget)
	visualPage.Append(&p.sideMeta.Widget)

	// Text page (code, plain text, archives, directories)
	p.sideTextView = gtk.NewTextView()
	p.sideTextView.SetEditable(false)
	p.sideTextView.SetCursorVisible(false)
	p.sideTextView.SetMonospace(true)
	p.sideTextView.SetWrapMode(gtk.WrapWordCharValue)
	p.sideTextView.SetCanFocus(false)
	p.sideTextView.SetLeftMargin(8)
	p.sideTextView.SetRightMargin(8)
	p.sideTextView.SetTopMargin(8)
	p.sideTextView.SetBottomMargin(8)
	p.sideTextView.AddCssClass("foonfiles-preview-text")
	p.sideTextBuf = p.sideTextView.GetBuffer()

	p.sideTextScroll = gtk.NewScrolledWindow()
	p.sideTextScroll.SetVexpand(true)
	p.sideTextScroll.SetHexpand(true)
	p.sideTextScroll.SetPolicy(gtk.PolicyNeverValue, gtk.PolicyAutomaticValue)
	p.sideTextScroll.SetOverflow(gtk.OverflowHiddenValue)
	p.sideTextScroll.AddCssClass("foonfiles-preview-text-frame")
	p.sideTextScroll.SetChild(&p.sideTextView.Widget)

	p.sideTextName = gtk.NewLabel("")
	p.sideTextName.SetXalign(0.5)
	p.sideTextName.SetMaxWidthChars(30)
	p.sideTextName.SetEllipsize(pango.EllipsizeMiddleValue)
	p.sideTextName.AddCssClass("foonfiles-preview-name")

	p.sideTextMeta = gtk.NewLabel("")
	p.sideTextMeta.SetXalign(0.5)
	p.sideTextMeta.SetMaxWidthChars(36)
	p.sideTextMeta.SetEllipsize(pango.EllipsizeEndValue)
	p.sideTextMeta.AddCssClass("dim-label")
	p.sideTextMeta.AddCssClass("foonfiles-preview-meta")

	textPage := gtk.NewBox(gtk.OrientationVerticalValue, 4)
	textPage.SetVexpand(true)
	textPage.Append(&p.sideTextScroll.Widget)
	textPage.Append(&p.sideTextName.Widget)
	textPage.Append(&p.sideTextMeta.Widget)

	// Info card page (generic files, audio without art, empty folders)
	p.sideInfoIcon = gtk.NewImage()
	p.sideInfoIcon.SetPixelSize(64)
	p.sideInfoIcon.SetHalign(gtk.AlignCenterValue)

	p.sideInfoName = gtk.NewLabel("")
	p.sideInfoName.SetXalign(0.5)
	p.sideInfoName.SetJustify(gtk.JustifyCenterValue)
	p.sideInfoName.SetWrap(true)
	p.sideInfoName.SetWrapMode(pango.WrapWordCharValue)
	p.sideInfoName.SetMaxWidthChars(28)
	p.sideInfoName.AddCssClass("foonfiles-preview-info-name")

	p.sideInfoType = gtk.NewLabel("")
	p.sideInfoType.SetXalign(0.5)
	p.sideInfoType.SetJustify(gtk.JustifyCenterValue)
	p.sideInfoType.SetWrap(true)
	p.sideInfoType.SetMaxWidthChars(30)
	p.sideInfoType.AddCssClass("dim-label")
	p.sideInfoType.AddCssClass("foonfiles-preview-meta")

	p.sideInfoDetails = gtk.NewLabel("")
	p.sideInfoDetails.SetXalign(0)
	p.sideInfoDetails.SetHalign(gtk.AlignCenterValue)
	p.sideInfoDetails.SetWrap(true)
	p.sideInfoDetails.SetWrapMode(pango.WrapWordCharValue)
	p.sideInfoDetails.SetMaxWidthChars(34)
	p.sideInfoDetails.SetMarginTop(8)
	p.sideInfoDetails.AddCssClass("foonfiles-preview-info-details")

	infoPage := gtk.NewBox(gtk.OrientationVerticalValue, 4)
	infoPage.SetValign(gtk.AlignCenterValue)
	infoPage.SetVexpand(true)
	infoPage.Append(&p.sideInfoIcon.Widget)
	infoPage.Append(&p.sideInfoName.Widget)
	infoPage.Append(&p.sideInfoType.Widget)
	infoPage.Append(&p.sideInfoDetails.Widget)

	// Empty page
	p.sideEmpty = gtk.NewLabel("No preview")
	p.sideEmpty.AddCssClass("dim-label")
	p.sideEmpty.SetHalign(gtk.AlignCenterValue)
	p.sideEmpty.SetValign(gtk.AlignCenterValue)
	p.sideEmpty.SetVexpand(true)

	p.sideStack = gtk.NewStack()
	p.sideStack.SetVexpand(true)
	p.sideStack.AddNamed(&visualPage.Widget, "visual")
	p.sideStack.AddNamed(&textPage.Widget, "text")
	p.sideStack.AddNamed(&infoPage.Widget, "info")
	p.sideStack.AddNamed(&p.sideEmpty.Widget, "empty")
	p.sideStack.SetVisibleChildName("empty")
	p.sideBox.Append(&p.sideStack.Widget)

	// ---- Floating hover box (narrow windows) --------------------------------
	p.floatBox = gtk.NewBox(gtk.OrientationVerticalValue, 0)
	p.floatBox.AddCssClass("foonfiles-preview-float")
	p.floatBox.SetHalign(gtk.AlignEndValue)
	p.floatBox.SetValign(gtk.AlignEndValue)
	p.floatBox.SetMarginEnd(12)
	p.floatBox.SetMarginBottom(12)
	p.floatBox.SetCanTarget(false) // clicks and scrolling pass straight through
	p.floatBox.SetVisible(false)

	// Floating visual page
	p.floatPic = gtk.NewPicture()
	p.floatPic.SetContentFit(gtk.ContentFitContainValue)
	p.floatPic.SetCanShrink(true)

	p.floatMeta = gtk.NewLabel("")
	p.floatMeta.SetXalign(0.5)
	p.floatMeta.SetMaxWidthChars(28)
	p.floatMeta.SetEllipsize(pango.EllipsizeMiddleValue)
	p.floatMeta.AddCssClass("dim-label")
	p.floatMeta.AddCssClass("foonfiles-preview-meta")

	floatVisual := gtk.NewBox(gtk.OrientationVerticalValue, 4)
	floatVisual.Append(&p.floatPic.Widget)
	floatVisual.Append(&p.floatMeta.Widget)

	// Floating text page
	p.floatText = gtk.NewLabel("")
	p.floatText.SetXalign(0)
	p.floatText.SetYalign(0)
	p.floatText.AddCssClass("foonfiles-preview-float-text")

	p.floatTextMeta = gtk.NewLabel("")
	p.floatTextMeta.SetXalign(0)
	p.floatTextMeta.SetMaxWidthChars(36)
	p.floatTextMeta.SetEllipsize(pango.EllipsizeMiddleValue)
	p.floatTextMeta.AddCssClass("dim-label")
	p.floatTextMeta.AddCssClass("foonfiles-preview-meta")

	floatTextPage := gtk.NewBox(gtk.OrientationVerticalValue, 4)
	floatTextPage.Append(&p.floatText.Widget)
	floatTextPage.Append(&p.floatTextMeta.Widget)

	// Floating info page
	p.floatInfoIcon = gtk.NewImage()
	p.floatInfoIcon.SetPixelSize(36)
	p.floatInfoIcon.SetValign(gtk.AlignCenterValue)

	p.floatInfoName = gtk.NewLabel("")
	p.floatInfoName.SetXalign(0)
	p.floatInfoName.SetMaxWidthChars(26)
	p.floatInfoName.SetEllipsize(pango.EllipsizeMiddleValue)
	p.floatInfoName.AddCssClass("foonfiles-preview-info-name")

	p.floatInfoMeta = gtk.NewLabel("")
	p.floatInfoMeta.SetXalign(0)
	p.floatInfoMeta.SetMaxWidthChars(30)
	p.floatInfoMeta.SetEllipsize(pango.EllipsizeEndValue)
	p.floatInfoMeta.AddCssClass("dim-label")
	p.floatInfoMeta.AddCssClass("foonfiles-preview-meta")

	floatInfoText := gtk.NewBox(gtk.OrientationVerticalValue, 2)
	floatInfoText.SetValign(gtk.AlignCenterValue)
	floatInfoText.Append(&p.floatInfoName.Widget)
	floatInfoText.Append(&p.floatInfoMeta.Widget)

	floatInfoPage := gtk.NewBox(gtk.OrientationHorizontalValue, 10)
	floatInfoPage.Append(&p.floatInfoIcon.Widget)
	floatInfoPage.Append(&floatInfoText.Widget)

	p.floatStack = gtk.NewStack()
	p.floatStack.SetHhomogeneous(false)
	p.floatStack.SetVhomogeneous(false)
	p.floatStack.AddNamed(&floatVisual.Widget, "visual")
	p.floatStack.AddNamed(&floatTextPage.Widget, "text")
	p.floatStack.AddNamed(&floatInfoPage.Widget, "info")
	p.floatBox.Append(&p.floatStack.Widget)

	return p
}

// show populates both the side pane and floating box with cp and updates
// visibility according to whether we are in wide (side-pane) or narrow mode.
func (p *previewWidgets) show(e Entry, cp cachedPreview, wide bool) {
	title := cp.title
	if title == "" {
		title = e.Name
	}
	floatMeta := cp.floatMeta
	if floatMeta == "" {
		floatMeta = cp.meta
	}

	switch cp.kind {
	case previewDisplayVisual:
		p.sidePic.SetPaintable(cp.tex)
		p.sideName.SetLabel(title)
		p.sideMeta.SetLabel(cp.meta)
		p.sideStack.SetVisibleChildName("visual")

		if cp.floatTex != nil {
			p.floatPic.SetPaintable(cp.floatTex)
		} else {
			p.floatPic.SetPaintable(cp.tex)
		}
		p.floatMeta.SetLabel(floatMeta)
		p.floatStack.SetVisibleChildName("visual")

	case previewDisplayText:
		clearPicture(p.sidePic)
		clearPicture(p.floatPic)
		p.sideTextBuf.SetText(cp.text, -1)
		if vadj := p.sideTextScroll.GetVadjustment(); vadj != nil {
			vadj.SetValue(0)
		}
		p.sideTextName.SetLabel(title)
		p.sideTextMeta.SetLabel(cp.meta)
		p.sideStack.SetVisibleChildName("text")

		p.floatText.SetLabel(cp.floatText)
		p.floatTextMeta.SetLabel(floatMeta)
		p.floatStack.SetVisibleChildName("text")

	case previewDisplayInfo:
		clearPicture(p.sidePic)
		clearPicture(p.floatPic)
		icon := entryIcon(e)
		p.sideInfoIcon.SetFromGicon(icon)
		p.sideInfoName.SetLabel(title)
		p.sideInfoType.SetLabel(cp.subtitle)
		p.sideInfoDetails.SetLabel(cp.text)
		p.sideStack.SetVisibleChildName("info")

		p.floatInfoIcon.SetFromGicon(icon)
		p.floatInfoName.SetLabel(title)
		p.floatInfoMeta.SetLabel(cp.floatText)
		p.floatStack.SetVisibleChildName("info")

	default:
		p.clear("No preview", true, wide)
		return
	}

	p.applyMode(true, wide, true)
}

// clear hides any active preview and shows msg in the side pane (when wide).
func (p *previewWidgets) clear(msg string, on, wide bool) {
	clearPicture(p.sidePic)
	clearPicture(p.floatPic)
	p.sideTextBuf.SetText("", 0)
	p.sideEmpty.SetLabel(msg)
	p.sideStack.SetVisibleChildName("empty")
	p.applyMode(on, wide, false)
}

// applyMode shows either the right-side pane, the floating box, or neither.
func (p *previewWidgets) applyMode(on, wide, hasContent bool) {
	showSide := on && wide
	showFloat := on && !wide && hasContent
	p.sideBox.SetVisible(showSide)
	p.floatBox.SetVisible(showFloat)
}
