package main

import (
	"fmt"
	"strings"

	"codeberg.org/puregotk/puregotk/v4/gdk"
	"codeberg.org/puregotk/puregotk/v4/gdkpixbuf"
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

	// previewCacheMax is the number of decoded textures kept in memory.
	previewCacheMax = 32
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

// isPreviewableImage reports whether name looks like an image file.
// Must be called on the GTK main thread (uses fileContentType's cache).
func isPreviewableImage(name string) bool {
	return strings.HasPrefix(fileContentType(name), "image/")
}

// previewCacheKey identifies a specific version of a file on disk.
type previewCacheKey struct {
	path  string
	size  int64
	mtime int64
}

func makePreviewKey(e Entry) previewCacheKey {
	return previewCacheKey{
		path:  e.Path,
		size:  e.Size,
		mtime: e.Mtime.UnixNano(),
	}
}

type cachedPreview struct {
	key          previewCacheKey
	tex          *gdk.Texture // full preview texture (side pane)
	floatTex     *gdk.Texture // downscaled texture (floating box); may equal tex
	origW, origH int32
}

func (c cachedPreview) unref() {
	if c.floatTex != nil && c.floatTex != c.tex {
		c.floatTex.Unref()
	}
	if c.tex != nil {
		c.tex.Unref()
	}
}

// previewCache is a small main-thread-only LRU cache of decoded image textures.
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

// previewDecodeSem limits concurrent background image decodes when the user
// holds down an arrow key in a folder full of large photos.
var previewDecodeSem = make(chan struct{}, 2)

type decodedPreview struct {
	pb      *gdkpixbuf.Pixbuf // side-pane pixbuf (main thread converts to Texture)
	floatPB *gdkpixbuf.Pixbuf // floating-box pixbuf, or nil if pb already fits
	tex     *gdk.Texture      // fallback Texture when gdk-pixbuf can't decode
	origW   int32
	origH   int32
}

// decodePreviewImage loads and downscales path on a background goroutine.
func decodePreviewImage(path string) (decodedPreview, error) {
	var origW, origH int32
	gdkpixbuf.PixbufGetFileInfo(path, &origW, &origH)

	var (
		pb  *gdkpixbuf.Pixbuf
		err error
	)
	if origW > previewMaxDecodePx || origH > previewMaxDecodePx || (origW == 0 && origH == 0) {
		pb, err = gdkpixbuf.NewPixbufFromFileAtScale(path, previewMaxDecodePx, previewMaxDecodePx, true)
	} else {
		pb, err = gdkpixbuf.NewPixbufFromFile(path)
	}
	if err == nil && pb != nil {
		if oriented := pb.ApplyEmbeddedOrientation(); oriented != nil {
			pb.Unref()
			pb = oriented
		}
		pw, ph := pb.GetWidth(), pb.GetHeight()
		if origW <= 0 || origH <= 0 {
			origW, origH = pw, ph
		}
		var floatPB *gdkpixbuf.Pixbuf
		if fw, fh := fitWithin(pw, ph, previewFloatMaxW, previewFloatMaxH); fw != pw || fh != ph {
			floatPB = pb.ScaleSimple(fw, fh, gdkpixbuf.GdkInterpBilinearValue)
		}
		return decodedPreview{pb: pb, floatPB: floatPB, origW: origW, origH: origH}, nil
	}
	// Fallback: GTK4's GdkTexture loader (e.g. glycin for AVIF/HEIC/JXL).
	tex, err := gdk.NewTextureFromFilename(path)
	if err == nil && tex != nil {
		return decodedPreview{tex: tex, origW: tex.GetWidth(), origH: tex.GetHeight()}, nil
	}
	return decodedPreview{}, err
}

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
	sidePic   *gtk.Picture
	sideName  *gtk.Label
	sideMeta  *gtk.Label
	sideEmpty *gtk.Label

	// Floating hover box (overlaid on the list when previewOn && !wide && image)
	floatBox  *gtk.Box
	floatPic  *gtk.Picture
	floatMeta *gtk.Label
}

func buildPreviewWidgets() *previewWidgets {
	p := &previewWidgets{}

	// Right-side pane
	p.sideBox = gtk.NewBox(gtk.OrientationVerticalValue, 8)
	p.sideBox.SetSizeRequest(200, -1)
	p.sideBox.AddCssClass("foonfiles-preview-side")
	p.sideBox.SetVisible(false)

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
	p.sideMeta.AddCssClass("dim-label")
	p.sideMeta.AddCssClass("foonfiles-preview-meta")

	imgPage := gtk.NewBox(gtk.OrientationVerticalValue, 4)
	imgPage.SetVexpand(true)
	imgPage.Append(&p.sidePic.Widget)
	imgPage.Append(&p.sideName.Widget)
	imgPage.Append(&p.sideMeta.Widget)

	p.sideEmpty = gtk.NewLabel("No preview")
	p.sideEmpty.AddCssClass("dim-label")
	p.sideEmpty.SetHalign(gtk.AlignCenterValue)
	p.sideEmpty.SetValign(gtk.AlignCenterValue)
	p.sideEmpty.SetVexpand(true)

	p.sideStack = gtk.NewStack()
	p.sideStack.SetVexpand(true)
	p.sideStack.AddNamed(&imgPage.Widget, "image")
	p.sideStack.AddNamed(&p.sideEmpty.Widget, "empty")
	p.sideStack.SetVisibleChildName("empty")
	p.sideBox.Append(&p.sideStack.Widget)

	// Floating hover box (overlaid on the list when the window is narrow)
	p.floatBox = gtk.NewBox(gtk.OrientationVerticalValue, 4)
	p.floatBox.AddCssClass("foonfiles-preview-float")
	p.floatBox.SetHalign(gtk.AlignEndValue)
	p.floatBox.SetValign(gtk.AlignEndValue)
	p.floatBox.SetMarginEnd(12)
	p.floatBox.SetMarginBottom(12)
	p.floatBox.SetCanTarget(false) // clicks and scrolling pass straight through
	p.floatBox.SetVisible(false)

	p.floatPic = gtk.NewPicture()
	p.floatPic.SetContentFit(gtk.ContentFitContainValue)
	p.floatPic.SetCanShrink(true)

	p.floatMeta = gtk.NewLabel("")
	p.floatMeta.SetXalign(0.5)
	p.floatMeta.SetMaxWidthChars(28)
	p.floatMeta.SetEllipsize(pango.EllipsizeMiddleValue)
	p.floatMeta.AddCssClass("dim-label")
	p.floatMeta.AddCssClass("foonfiles-preview-meta")

	p.floatBox.Append(&p.floatPic.Widget)
	p.floatBox.Append(&p.floatMeta.Widget)

	return p
}

// setImage displays the preview textures and updates container visibility
// according to whether we are in wide (side-pane) or narrow (floating) mode.
func (p *previewWidgets) setImage(e Entry, tex, floatTex *gdk.Texture, origW, origH int32, wide bool) {
	meta := formatPreviewMeta(e.Size, origW, origH)

	p.sidePic.SetPaintable(tex)
	p.sideName.SetLabel(e.Name)
	p.sideMeta.SetLabel(meta)
	p.sideStack.SetVisibleChildName("image")

	if floatTex != nil {
		p.floatPic.SetPaintable(floatTex)
	} else {
		p.floatPic.SetPaintable(tex)
	}
	p.floatMeta.SetLabel(meta)

	p.applyMode(true, wide, true)
}

// clear hides any image preview and shows msg in the side pane (when wide).
func (p *previewWidgets) clear(msg string, on, wide bool) {
	clearPicture(p.sidePic)
	clearPicture(p.floatPic)
	p.sideEmpty.SetLabel(msg)
	p.sideStack.SetVisibleChildName("empty")
	p.applyMode(on, wide, false)
}

// applyMode shows either the right-side pane, the floating box, or neither.
func (p *previewWidgets) applyMode(on, wide, hasImage bool) {
	showSide := on && wide
	showFloat := on && !wide && hasImage
	p.sideBox.SetVisible(showSide)
	p.floatBox.SetVisible(showFloat)
}
