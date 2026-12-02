package main

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"codeberg.org/puregotk/puregotk/v4/gdk"
	"codeberg.org/puregotk/puregotk/v4/gdkpixbuf"
)

const (
	// previewTextMaxBytes caps how much of a text file we read for preview.
	previewTextMaxBytes = 16 * 1024

	// previewTextMaxLines caps how many lines we show in the side pane.
	previewTextMaxLines = 300

	// previewTextMaxLineRunes caps individual line length so minified files
	// don't stall Pango text layout.
	previewTextMaxLineRunes = 400

	// previewFloatMaxLines and previewFloatMaxLineRunes bound the compact
	// floating text snippet shown on narrow windows.
	previewFloatMaxLines     = 10
	previewFloatMaxLineRunes = 38

	// previewDirMaxDisplay and previewDirMaxScan bound directory previews.
	previewDirMaxDisplay = 80
	previewDirMaxScan    = 500

	// previewArchiveMaxDisplay and previewArchiveMaxScan bound archive listings.
	previewArchiveMaxDisplay = 100
	previewArchiveMaxScan    = 2000

	// previewToolTimeout limits external helper processes (pdftoppm, ffmpeg, etc.).
	previewToolTimeout = 5 * time.Second

	// previewMaxToolImageBytes caps image bytes read from external thumbnailers.
	previewMaxToolImageBytes = 16 << 20

	// previewMaxToolTextBytes caps text output read from external tools.
	previewMaxToolTextBytes = 1 << 20
)

type previewKind int

const (
	previewKindInfo previewKind = iota
	previewKindImage
	previewKindPDF
	previewKindVideo
	previewKindAudio
	previewKindArchive
	previewKindText
	previewKindSniff
	previewKindDir
)

type previewDisplayKind int

const (
	previewDisplayNone previewDisplayKind = iota
	previewDisplayVisual
	previewDisplayText
	previewDisplayInfo
)

// previewRequest carries main-thread metadata into the background decoder so
// worker goroutines never touch main-thread-only GIO/icon caches.
type previewRequest struct {
	entry      Entry
	ctype      string
	typeDesc   string
	isTextHint bool
	showHidden bool
}

// decodedPreview is the background decoder's output, handed back to the GTK
// main thread to construct textures and populate preview widgets.
type decodedPreview struct {
	kind      previewDisplayKind
	pb        *gdkpixbuf.Pixbuf // side-pane pixbuf (main thread converts to Texture)
	floatPB   *gdkpixbuf.Pixbuf // floating-box pixbuf, or nil if pb already fits
	tex       *gdk.Texture      // fallback Texture when gdk-pixbuf can't decode
	title     string            // heading (defaults to entry.Name if empty)
	subtitle  string            // secondary heading for info cards (e.g. MIME description)
	meta      string            // side-pane caption
	floatMeta string            // floating-box caption (falls back to meta if empty)
	text      string            // side-pane body text (text preview or info details)
	floatText string            // floating-box compact body text
}

// classifyPreview picks a decoding strategy from entry metadata and MIME type.
func classifyPreview(req previewRequest) previewKind {
	if req.entry.IsDir {
		return previewKindDir
	}
	ctype := req.ctype
	lower := strings.ToLower(req.entry.Name)

	if strings.HasPrefix(ctype, "image/") {
		return previewKindImage
	}
	if ctype == "application/pdf" || strings.HasSuffix(lower, ".pdf") {
		return previewKindPDF
	}
	// Shared-mime-info maps .ts to video/mp2t; sniff first so TypeScript
	// source files render as text rather than failing video probing.
	if ctype == "video/mp2t" && strings.HasSuffix(lower, ".ts") {
		return previewKindSniff
	}
	if strings.HasPrefix(ctype, "video/") {
		return previewKindVideo
	}
	if strings.HasPrefix(ctype, "audio/") {
		return previewKindAudio
	}
	if archiveFormat(req.entry.Name, ctype) != "" {
		return previewKindArchive
	}
	if req.isTextHint || isKnownTextType(ctype) {
		return previewKindText
	}
	if ctype == "" || ctype == "application/octet-stream" || ctype == "application/x-zerosize" {
		return previewKindSniff
	}
	return previewKindInfo
}

func isKnownTextType(ctype string) bool {
	if strings.HasPrefix(ctype, "text/") {
		return true
	}
	switch ctype {
	case "application/json",
		"application/ld+json",
		"application/xml",
		"application/javascript",
		"application/ecmascript",
		"application/x-javascript",
		"application/x-shellscript",
		"application/x-yaml",
		"application/yaml",
		"application/toml",
		"application/sql",
		"application/x-perl",
		"application/x-ruby",
		"application/x-php",
		"application/x-python",
		"application/x-desktop",
		"application/x-wine-extension-ini",
		"application/x-subrip",
		"application/xhtml+xml":
		return true
	}
	return strings.HasSuffix(ctype, "+xml") || strings.HasSuffix(ctype, "+json")
}

// archiveFormat identifies supported archive formats by filename or MIME type.
func archiveFormat(name, ctype string) string {
	lower := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return "tar.gz"
	case strings.HasSuffix(lower, ".tar.bz2"), strings.HasSuffix(lower, ".tbz2"), strings.HasSuffix(lower, ".tbz"):
		return "tar.bz2"
	case strings.HasSuffix(lower, ".tar.xz"), strings.HasSuffix(lower, ".txz"):
		return "tar.xz"
	case strings.HasSuffix(lower, ".tar.zst"), strings.HasSuffix(lower, ".tzst"):
		return "tar.zst"
	case strings.HasSuffix(lower, ".tar"):
		return "tar"
	case strings.HasSuffix(lower, ".zip"), strings.HasSuffix(lower, ".cbz"),
		strings.HasSuffix(lower, ".jar"), strings.HasSuffix(lower, ".whl"):
		return "zip"
	case strings.HasSuffix(lower, ".7z"):
		return "7z"
	case strings.HasSuffix(lower, ".rar"), strings.HasSuffix(lower, ".cbr"):
		return "rar"
	}
	switch ctype {
	case "application/zip":
		return "zip"
	case "application/x-tar":
		return "tar"
	case "application/x-compressed-tar":
		return "tar.gz"
	case "application/x-bzip-compressed-tar", "application/x-bzip2-compressed-tar":
		return "tar.bz2"
	case "application/x-xz-compressed-tar":
		return "tar.xz"
	case "application/x-zstd-compressed-tar":
		return "tar.zst"
	case "application/x-7z-compressed":
		return "7z"
	case "application/vnd.rar", "application/x-rar":
		return "rar"
	}
	return ""
}

// decodePreview runs on a background goroutine and always returns a displayable
// preview (falling back to a generic file info card if specialized decoding fails).
func decodePreview(ctx context.Context, req previewRequest) decodedPreview {
	switch classifyPreview(req) {
	case previewKindDir:
		return decodeDirPreview(req)
	case previewKindImage:
		if dec, err := decodePreviewImage(req.entry.Path, req.entry.Size); err == nil {
			return dec
		}
		return decodeInfoPreview(req, "", "Can't decode image")
	case previewKindPDF:
		if dec, ok := decodePDFPreview(ctx, req); ok {
			return dec
		}
		return decodeInfoPreview(req, "", "")
	case previewKindVideo:
		return decodeVideoPreview(ctx, req)
	case previewKindAudio:
		return decodeAudioPreview(ctx, req)
	case previewKindArchive:
		if dec, ok := decodeArchivePreview(ctx, req); ok {
			return dec
		}
		return decodeInfoPreview(req, "", "")
	case previewKindText:
		if dec, ok := decodeTextPreview(req, false); ok {
			return dec
		}
		return decodeInfoPreview(req, "", "")
	case previewKindSniff:
		if dec, ok := decodeTextPreview(req, true); ok {
			return dec
		}
		// If it was a .ts file that turned out to be binary MPEG-TS, try video preview.
		if req.ctype == "video/mp2t" {
			return decodeVideoPreview(ctx, req)
		}
		return decodeInfoPreview(req, "", "")
	default:
		return decodeInfoPreview(req, "", "")
	}
}

// ---- image helpers ----------------------------------------------------------

// decodePreviewImage loads and downscales path on a background goroutine.
func decodePreviewImage(path string, size int64) (decodedPreview, error) {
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
		meta := formatPreviewMeta(size, origW, origH)
		return decodedPreview{
			kind:      previewDisplayVisual,
			pb:        pb,
			floatPB:   floatPB,
			meta:      meta,
			floatMeta: meta,
		}, nil
	}
	// Fallback: GTK4's GdkTexture loader (e.g. glycin for AVIF/HEIC/JXL).
	tex, err := gdk.NewTextureFromFilename(path)
	if err == nil && tex != nil {
		meta := formatPreviewMeta(size, tex.GetWidth(), tex.GetHeight())
		return decodedPreview{
			kind:      previewDisplayVisual,
			tex:       tex,
			meta:      meta,
			floatMeta: meta,
		}, nil
	}
	return decodedPreview{}, err
}

// decodePixbufFromBytes decodes encoded image bytes (PNG/JPEG) into side-pane
// and floating-box pixbufs on a background goroutine.
func decodePixbufFromBytes(data []byte) (pb, floatPB *gdkpixbuf.Pixbuf, err error) {
	if len(data) == 0 {
		return nil, nil, errors.New("empty image data")
	}
	loader := gdkpixbuf.NewPixbufLoader()
	if loader == nil {
		return nil, nil, errors.New("couldn't create pixbuf loader")
	}
	defer loader.Unref()
	if _, err := loader.Write(data, uint(len(data))); err != nil {
		loader.Close()
		return nil, nil, err
	}
	if _, err := loader.Close(); err != nil {
		return nil, nil, err
	}
	// puregotk's GetPixbuf already increases the GObject refcount.
	pb = loader.GetPixbuf()
	if pb == nil {
		return nil, nil, errors.New("no pixbuf decoded")
	}
	pw, ph := pb.GetWidth(), pb.GetHeight()
	if sw, sh := fitWithin(pw, ph, previewMaxDecodePx, previewMaxDecodePx); sw != pw || sh != ph {
		if scaled := pb.ScaleSimple(sw, sh, gdkpixbuf.GdkInterpBilinearValue); scaled != nil {
			pb.Unref()
			pb = scaled
			pw, ph = sw, sh
		}
	}
	if fw, fh := fitWithin(pw, ph, previewFloatMaxW, previewFloatMaxH); fw != pw || fh != ph {
		floatPB = pb.ScaleSimple(fw, fh, gdkpixbuf.GdkInterpBilinearValue)
	}
	return pb, floatPB, nil
}

// ---- external command helper ------------------------------------------------

func runTool(ctx context.Context, timeout time.Duration, maxBytes int64, name string, args ...string) ([]byte, error) {
	if _, err := exec.LookPath(name); err != nil {
		return nil, err
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(tctx, name, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	out, readErr := io.ReadAll(io.LimitReader(stdout, maxBytes))
	// Drain/close happens when Wait finishes; if we hit maxBytes, kill early.
	if int64(len(out)) >= maxBytes {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if readErr != nil {
		return nil, readErr
	}
	if waitErr != nil && int64(len(out)) < maxBytes {
		return nil, waitErr
	}
	return out, nil
}

// ---- PDF preview ------------------------------------------------------------

func decodePDFPreview(ctx context.Context, req previewRequest) (decodedPreview, bool) {
	pages := probePDFPages(ctx, req.entry.Path)

	pngData, err := runTool(ctx, previewToolTimeout, previewMaxToolImageBytes,
		"pdftoppm", "-png", "-f", "1", "-l", "1", "-scale-to", strconv.Itoa(previewMaxDecodePx), req.entry.Path)
	if err == nil && len(pngData) > 0 {
		pb, floatPB, decErr := decodePixbufFromBytes(pngData)
		if decErr == nil {
			meta := formatPDFMeta(pages, req.entry.Size)
			return decodedPreview{
				kind:      previewDisplayVisual,
				pb:        pb,
				floatPB:   floatPB,
				meta:      meta,
				floatMeta: meta,
			}, true
		}
	}
	// Fallback: if we at least got page count, enrich the info card.
	if pages > 0 {
		return decodeInfoPreview(req, "", fmt.Sprintf("Pages: %d", pages)), true
	}
	return decodedPreview{}, false
}

func probePDFPages(ctx context.Context, path string) int {
	out, err := runTool(ctx, 2*time.Second, 64*1024, "pdfinfo", path)
	if err != nil {
		return 0
	}
	return parsePDFInfoPages(string(out))
}

func parsePDFInfoPages(out string) int {
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		if rest, ok := strings.CutPrefix(line, "Pages:"); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(rest)); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

func formatPDFMeta(pages int, size int64) string {
	var parts []string
	if pages == 1 {
		parts = append(parts, "1 page")
	} else if pages > 1 {
		parts = append(parts, fmt.Sprintf("%d pages", pages))
	}
	if size >= 0 {
		parts = append(parts, formatSize(size))
	}
	return strings.Join(parts, " · ")
}

// ---- media probing (ffprobe) for video & audio ------------------------------

type mediaInfo struct {
	durationSec float64
	bitrate     int64
	width       int32
	height      int32
	videoCodec  string
	audioCodec  string
	sampleRate  int
	channels    int
	hasCoverArt bool
	title       string
	artist      string
	album       string
	date        string
}

type ffprobeOutput struct {
	Format struct {
		Duration string            `json:"duration"`
		BitRate  string            `json:"bit_rate"`
		Tags     map[string]string `json:"tags"`
	} `json:"format"`
	Streams []struct {
		CodecType   string            `json:"codec_type"`
		CodecName   string            `json:"codec_name"`
		Width       int32             `json:"width"`
		Height      int32             `json:"height"`
		SampleRate  string            `json:"sample_rate"`
		Channels    int               `json:"channels"`
		Tags        map[string]string `json:"tags"`
		Disposition struct {
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
	} `json:"streams"`
}

func probeMedia(ctx context.Context, path string) (mediaInfo, bool) {
	out, err := runTool(ctx, previewToolTimeout, previewMaxToolTextBytes,
		"ffprobe", "-v", "quiet", "-print_format", "json", "-show_format", "-show_streams", path)
	if err != nil || len(out) == 0 {
		return mediaInfo{}, false
	}
	return parseFFProbeJSON(out)
}

func parseFFProbeJSON(data []byte) (mediaInfo, bool) {
	var raw ffprobeOutput
	if err := json.Unmarshal(data, &raw); err != nil {
		return mediaInfo{}, false
	}
	var mi mediaInfo
	if d, err := strconv.ParseFloat(strings.TrimSpace(raw.Format.Duration), 64); err == nil && d > 0 {
		mi.durationSec = d
	}
	if b, err := strconv.ParseInt(strings.TrimSpace(raw.Format.BitRate), 10, 64); err == nil && b > 0 {
		mi.bitrate = b
	}

	tags := map[string]string{}
	addTags := func(m map[string]string) {
		for k, v := range m {
			lk := strings.ToLower(strings.TrimSpace(k))
			v = strings.TrimSpace(v)
			if v != "" && tags[lk] == "" {
				tags[lk] = v
			}
		}
	}
	addTags(raw.Format.Tags)

	for _, s := range raw.Streams {
		addTags(s.Tags)
		switch s.CodecType {
		case "video":
			if s.Disposition.AttachedPic == 1 {
				mi.hasCoverArt = true
				continue
			}
			if mi.width == 0 && s.Width > 0 && s.Height > 0 {
				mi.width = s.Width
				mi.height = s.Height
				mi.videoCodec = s.CodecName
			}
		case "audio":
			if mi.audioCodec == "" {
				mi.audioCodec = s.CodecName
				mi.channels = s.Channels
				if sr, err := strconv.Atoi(strings.TrimSpace(s.SampleRate)); err == nil && sr > 0 {
					mi.sampleRate = sr
				}
			}
		}
	}

	mi.title = tags["title"]
	mi.artist = tags["artist"]
	if mi.artist == "" {
		mi.artist = tags["album_artist"]
	}
	mi.album = tags["album"]
	mi.date = tags["date"]
	if mi.date == "" {
		mi.date = tags["year"]
	}
	return mi, true
}

func formatDuration(sec float64) string {
	if sec <= 0 {
		return ""
	}
	total := int(sec + 0.5)
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

// ---- video preview ----------------------------------------------------------

func decodeVideoPreview(ctx context.Context, req previewRequest) decodedPreview {
	mi, hasProbe := probeMedia(ctx, req.entry.Path)

	var pngData []byte
	var err error
	// Prefer ffmpegthumbnailer (fast smart seeking).
	pngData, err = runTool(ctx, previewToolTimeout, previewMaxToolImageBytes,
		"ffmpegthumbnailer", "-i", req.entry.Path, "-o", "-", "-s", strconv.Itoa(previewMaxDecodePx), "-c", "png")
	if err != nil || len(pngData) == 0 {
		// Fallback to ffmpeg frame grab.
		seek := "00:00:01"
		if hasProbe && mi.durationSec > 0 && mi.durationSec < 2 {
			seek = "0"
		}
		pngData, err = runTool(ctx, previewToolTimeout, previewMaxToolImageBytes,
			"ffmpeg", "-v", "error", "-nostdin", "-ss", seek, "-i", req.entry.Path,
			"-frames:v", "1", "-vf", fmt.Sprintf("scale=min(%d\\,iw):-2", previewMaxDecodePx),
			"-f", "image2pipe", "-vcodec", "png", "-")
	}

	if err == nil && len(pngData) > 0 {
		if pb, floatPB, decErr := decodePixbufFromBytes(pngData); decErr == nil {
			meta := formatVideoMeta(mi, req.entry.Size)
			return decodedPreview{
				kind:      previewDisplayVisual,
				pb:        pb,
				floatPB:   floatPB,
				meta:      meta,
				floatMeta: meta,
			}
		}
	}

	// Fallback to info card enriched with ffprobe details.
	var extra []string
	if d := formatDuration(mi.durationSec); d != "" {
		extra = append(extra, "Duration: "+d)
	}
	if mi.width > 0 && mi.height > 0 {
		extra = append(extra, fmt.Sprintf("Resolution: %d × %d", mi.width, mi.height))
	}
	if mi.videoCodec != "" {
		extra = append(extra, "Codec: "+strings.ToUpper(mi.videoCodec))
	}
	return decodeInfoPreview(req, "", strings.Join(extra, "\n"))
}

func formatVideoMeta(mi mediaInfo, size int64) string {
	var parts []string
	if d := formatDuration(mi.durationSec); d != "" {
		parts = append(parts, d)
	}
	if mi.width > 0 && mi.height > 0 {
		parts = append(parts, fmt.Sprintf("%d × %d", mi.width, mi.height))
	}
	if size >= 0 {
		parts = append(parts, formatSize(size))
	}
	return strings.Join(parts, " · ")
}

// ---- audio preview ----------------------------------------------------------

func decodeAudioPreview(ctx context.Context, req previewRequest) decodedPreview {
	mi, _ := probeMedia(ctx, req.entry.Path)

	title := req.entry.Name
	if mi.title != "" {
		title = mi.title
	}

	// Extract embedded cover art if present.
	if mi.hasCoverArt {
		pngData, err := runTool(ctx, previewToolTimeout, previewMaxToolImageBytes,
			"ffmpeg", "-v", "error", "-nostdin", "-i", req.entry.Path,
			"-an", "-vcodec", "png", "-frames:v", "1", "-f", "image2pipe", "-")
		if err == nil && len(pngData) > 0 {
			if pb, floatPB, decErr := decodePixbufFromBytes(pngData); decErr == nil {
				sideMeta, floatMeta := formatAudioVisualMeta(mi, req.entry.Size)
				return decodedPreview{
					kind:      previewDisplayVisual,
					pb:        pb,
					floatPB:   floatPB,
					title:     title,
					meta:      sideMeta,
					floatMeta: floatMeta,
				}
			}
		}
	}

	// No cover art (or ffmpeg unavailable): show rich audio info card.
	var lines []string
	if mi.artist != "" {
		lines = append(lines, "Artist: "+mi.artist)
	}
	if mi.album != "" {
		albumLine := mi.album
		if mi.date != "" {
			albumLine += " (" + mi.date + ")"
		}
		lines = append(lines, "Album: "+albumLine)
	} else if mi.date != "" {
		lines = append(lines, "Date: "+mi.date)
	}
	if d := formatDuration(mi.durationSec); d != "" {
		lines = append(lines, "Duration: "+d)
	}
	var tech []string
	if mi.audioCodec != "" {
		tech = append(tech, strings.ToUpper(mi.audioCodec))
	}
	if mi.bitrate > 0 {
		tech = append(tech, fmt.Sprintf("%d kbps", mi.bitrate/1000))
	}
	if mi.sampleRate > 0 {
		tech = append(tech, fmt.Sprintf("%.1f kHz", float64(mi.sampleRate)/1000.0))
	}
	if len(tech) > 0 {
		lines = append(lines, "Format: "+strings.Join(tech, " · "))
	}

	dec := decodeInfoPreview(req, "", strings.Join(lines, "\n"))
	dec.title = title
	// Make floating card summary audio-specific when tags exist.
	var floatLines []string
	if mi.artist != "" {
		floatLines = append(floatLines, mi.artist)
	} else if dec.subtitle != "" {
		floatLines = append(floatLines, dec.subtitle)
	}
	var compact []string
	if d := formatDuration(mi.durationSec); d != "" {
		compact = append(compact, d)
	}
	if mi.bitrate > 0 {
		compact = append(compact, fmt.Sprintf("%d kbps", mi.bitrate/1000))
	}
	compact = append(compact, formatSize(req.entry.Size))
	floatLines = append(floatLines, strings.Join(compact, " · "))
	dec.floatText = strings.Join(floatLines, "\n")
	return dec
}

func formatAudioVisualMeta(mi mediaInfo, size int64) (sideMeta, floatMeta string) {
	var top []string
	if mi.artist != "" {
		top = append(top, mi.artist)
	}
	if mi.album != "" {
		top = append(top, mi.album)
	}

	var bottom []string
	if d := formatDuration(mi.durationSec); d != "" {
		bottom = append(bottom, d)
	}
	if mi.bitrate > 0 {
		bottom = append(bottom, fmt.Sprintf("%d kbps", mi.bitrate/1000))
	}
	if size >= 0 {
		bottom = append(bottom, formatSize(size))
	}

	bottomStr := strings.Join(bottom, " · ")
	if len(top) > 0 {
		topStr := strings.Join(top, " — ")
		sideMeta = topStr
		if bottomStr != "" {
			sideMeta += "\n" + bottomStr
		}
		if mi.artist != "" && bottomStr != "" {
			floatMeta = mi.artist + " · " + bottomStr
		} else {
			floatMeta = topStr
		}
		return sideMeta, floatMeta
	}
	return bottomStr, bottomStr
}

// ---- archive preview --------------------------------------------------------

type archiveItem struct {
	name  string
	size  int64
	isDir bool
}

func decodeArchivePreview(ctx context.Context, req previewRequest) (decodedPreview, bool) {
	format := archiveFormat(req.entry.Name, req.ctype)
	if format == "" {
		return decodedPreview{}, false
	}

	var (
		items     []archiveItem
		total     int
		truncated bool
		err       error
	)

	switch format {
	case "zip":
		items, total, truncated, err = readZipEntries(req.entry.Path)
	case "tar":
		items, total, truncated, err = readTarEntries(req.entry.Path, "")
	case "tar.gz":
		items, total, truncated, err = readTarEntries(req.entry.Path, "gz")
	case "tar.bz2":
		items, total, truncated, err = readTarEntries(req.entry.Path, "bz2")
	default:
		items, total, truncated, err = readArchiveExternal(ctx, req.entry.Path, format)
	}
	if err != nil {
		return decodedPreview{}, false
	}

	label := strings.ToUpper(format) + " archive"
	if total == 0 {
		return decodeInfoPreview(req, label, "Empty archive"), true
	}

	var sideLines []string
	for i, it := range items {
		if i >= previewArchiveMaxDisplay {
			break
		}
		line := it.name
		if it.isDir && !strings.HasSuffix(line, "/") {
			line += "/"
		}
		if !it.isDir && it.size > 0 {
			line = fmt.Sprintf("%s  (%s)", line, formatSize(it.size))
		}
		sideLines = append(sideLines, truncateRunes(line, previewTextMaxLineRunes))
	}
	if total > len(sideLines) || truncated {
		if truncated {
			sideLines = append(sideLines, fmt.Sprintf("… and %d+ more", max(1, total-len(sideLines))))
		} else {
			sideLines = append(sideLines, fmt.Sprintf("… and %d more", total-len(sideLines)))
		}
	}

	var floatLines []string
	for i, it := range items {
		if i >= previewFloatMaxLines-1 {
			break
		}
		line := it.name
		if it.isDir && !strings.HasSuffix(line, "/") {
			line += "/"
		}
		floatLines = append(floatLines, truncateRunes(line, previewFloatMaxLineRunes))
	}
	if total > len(floatLines) || truncated {
		if truncated {
			floatLines = append(floatLines, fmt.Sprintf("… +%d+ more", max(1, total-len(floatLines))))
		} else {
			floatLines = append(floatLines, fmt.Sprintf("… +%d more", total-len(floatLines)))
		}
	}

	countStr := fmt.Sprintf("%d entries", total)
	if total == 1 {
		countStr = "1 entry"
	}
	if truncated {
		countStr = fmt.Sprintf("%d+ entries", total)
	}
	meta := fmt.Sprintf("%s · %s · %s", label, countStr, formatSize(req.entry.Size))
	floatMeta := fmt.Sprintf("%s · %s", countStr, formatSize(req.entry.Size))

	return decodedPreview{
		kind:      previewDisplayText,
		title:     req.entry.Name,
		meta:      meta,
		floatMeta: floatMeta,
		text:      strings.Join(sideLines, "\n"),
		floatText: strings.Join(floatLines, "\n"),
	}, true
}

func readZipEntries(path string) (items []archiveItem, total int, truncated bool, err error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, 0, false, err
	}
	defer zr.Close()

	total = len(zr.File)
	limit := min(total, previewArchiveMaxDisplay)
	items = make([]archiveItem, 0, limit)
	for i := 0; i < limit; i++ {
		f := zr.File[i]
		items = append(items, archiveItem{
			name:  f.Name,
			size:  int64(f.UncompressedSize64),
			isDir: f.FileInfo().IsDir(),
		})
	}
	return items, total, false, nil
}

func readTarEntries(path, comp string) (items []archiveItem, total int, truncated bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, false, err
	}
	defer f.Close()

	var r io.Reader = f
	switch comp {
	case "gz":
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, 0, false, err
		}
		defer gz.Close()
		r = gz
	case "bz2":
		r = bzip2.NewReader(f)
	}

	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if total > 0 {
				truncated = true
				break
			}
			return nil, 0, false, err
		}
		total++
		if len(items) < previewArchiveMaxDisplay {
			items = append(items, archiveItem{
				name:  hdr.Name,
				size:  hdr.Size,
				isDir: hdr.Typeflag == tar.TypeDir,
			})
		}
		if total >= previewArchiveMaxScan {
			truncated = true
			break
		}
	}
	return items, total, truncated, nil
}

func readArchiveExternal(ctx context.Context, path, format string) (items []archiveItem, total int, truncated bool, err error) {
	var out []byte
	if _, lookErr := exec.LookPath("bsdtar"); lookErr == nil {
		out, err = runTool(ctx, 3*time.Second, previewMaxToolTextBytes, "bsdtar", "-tf", path)
	} else if (format == "tar.xz" || format == "tar.zst") && func() bool { _, e := exec.LookPath("tar"); return e == nil }() {
		out, err = runTool(ctx, 3*time.Second, previewMaxToolTextBytes, "tar", "-tf", path)
	} else if _, lookErr := exec.LookPath("7z"); lookErr == nil {
		out, err = runTool(ctx, 3*time.Second, previewMaxToolTextBytes, "7z", "l", "-ba", path)
		if err == nil {
			return parse7zList(string(out))
		}
	} else {
		return nil, 0, false, errors.New("no archive tool available")
	}
	if err != nil {
		return nil, 0, false, err
	}
	return parseLineList(string(out))
}

func parseLineList(out string) (items []archiveItem, total int, truncated bool, err error) {
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		total++
		if len(items) < previewArchiveMaxDisplay {
			items = append(items, archiveItem{
				name:  line,
				isDir: strings.HasSuffix(line, "/"),
			})
		}
		if total >= previewArchiveMaxScan {
			truncated = true
			break
		}
	}
	return items, total, truncated, nil
}

func parse7zList(out string) (items []archiveItem, total int, truncated bool, err error) {
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		// 7z -ba columns: Date(10) Time(8) Attr(5) Size(12) Compressed(12) Name...
		// Name starts at column 53 when present.
		if len(line) <= 53 {
			continue
		}
		name := strings.TrimSpace(line[53:])
		if name == "" {
			continue
		}
		attr := strings.TrimSpace(line[20:25])
		isDir := strings.HasPrefix(attr, "D")
		size, _ := strconv.ParseInt(strings.TrimSpace(line[26:38]), 10, 64)
		total++
		if len(items) < previewArchiveMaxDisplay {
			items = append(items, archiveItem{
				name:  name,
				size:  size,
				isDir: isDir,
			})
		}
		if total >= previewArchiveMaxScan {
			truncated = true
			break
		}
	}
	return items, total, truncated, nil
}

// ---- text & source code preview ---------------------------------------------

func decodeTextPreview(req previewRequest, requireSniff bool) (decodedPreview, bool) {
	f, err := os.Open(req.entry.Path)
	if err != nil {
		return decodedPreview{}, false
	}
	defer f.Close()

	buf := make([]byte, previewTextMaxBytes+1)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return decodedPreview{}, false
	}
	truncatedBytes := n > previewTextMaxBytes
	if truncatedBytes {
		n = previewTextMaxBytes
	}
	data := buf[:n]

	if len(data) == 0 {
		// Empty files read cleaner as an info card than a blank text box.
		return decodeInfoPreview(req, "", "Empty file"), true
	}

	// Trim any incomplete trailing UTF-8 sequence caused by the byte limit.
	if truncatedBytes {
		data = trimIncompleteUTF8(data)
	}
	if !isLikelyText(data) {
		return decodedPreview{}, false
	}

	sideText, floatText, shownLines, truncatedLines := formatTextPreview(string(data), truncatedBytes)
	lineCountStr := fmt.Sprintf("%d lines", shownLines)
	if shownLines == 1 {
		lineCountStr = "1 line"
	}
	if truncatedBytes || truncatedLines {
		lineCountStr = fmt.Sprintf("%d+ lines", shownLines)
	}

	var metaParts []string
	if req.typeDesc != "" && (!requireSniff || req.ctype != "application/octet-stream") {
		metaParts = append(metaParts, req.typeDesc)
	} else if requireSniff {
		metaParts = append(metaParts, "Plain text")
	}
	metaParts = append(metaParts, lineCountStr, formatSize(req.entry.Size))

	floatMeta := fmt.Sprintf("%s · %s", lineCountStr, formatSize(req.entry.Size))
	return decodedPreview{
		kind:      previewDisplayText,
		title:     req.entry.Name,
		meta:      strings.Join(metaParts, " · "),
		floatMeta: floatMeta,
		text:      sideText,
		floatText: floatText,
	}, true
}

// trimIncompleteUTF8 drops up to 3 trailing bytes if they form an incomplete
// multi-byte UTF-8 rune at a fixed-size read boundary.
func trimIncompleteUTF8(b []byte) []byte {
	for i := 1; i <= 3 && i <= len(b); i++ {
		if utf8.Valid(b) {
			return b
		}
		if utf8.RuneStart(b[len(b)-i]) {
			return b[:len(b)-i]
		}
	}
	return b
}

// isLikelyText reports whether b is valid UTF-8 text without NUL bytes or a
// significant number of binary control characters.
func isLikelyText(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	if bytes.IndexByte(b, 0) >= 0 {
		return false
	}
	if !utf8.Valid(b) {
		return false
	}
	ctrl := 0
	for _, c := range b {
		if c < 0x20 && c != '\t' && c != '\n' && c != '\r' && c != '\f' && c != '\v' {
			ctrl++
		}
	}
	// Reject if more than 1% of bytes are non-whitespace control characters.
	return ctrl*100 <= len(b)
}

func formatTextPreview(s string, truncatedBytes bool) (sideText, floatText string, lineCount int, truncatedLines bool) {
	// Normalize CRLF / CR line endings.
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")

	rawLines := strings.Split(s, "\n")
	// Drop a single trailing empty element produced by a final newline.
	if len(rawLines) > 1 && rawLines[len(rawLines)-1] == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}

	lineCount = len(rawLines)
	if len(rawLines) > previewTextMaxLines {
		rawLines = rawLines[:previewTextMaxLines]
		lineCount = previewTextMaxLines
		truncatedLines = true
	}

	sideLines := make([]string, len(rawLines))
	for i, l := range rawLines {
		// Expand tabs gently for consistent display width.
		l = strings.ReplaceAll(l, "\t", "    ")
		sideLines[i] = truncateRunes(l, previewTextMaxLineRunes)
	}
	if truncatedBytes || truncatedLines {
		sideLines = append(sideLines, "…")
	}

	floatLimit := min(len(sideLines), previewFloatMaxLines)
	floatLines := make([]string, 0, floatLimit)
	for i := 0; i < floatLimit; i++ {
		floatLines = append(floatLines, truncateRunes(sideLines[i], previewFloatMaxLineRunes))
	}
	// Trim trailing blank lines in the compact floating card.
	for len(floatLines) > 1 && strings.TrimSpace(floatLines[len(floatLines)-1]) == "" {
		floatLines = floatLines[:len(floatLines)-1]
	}

	return strings.Join(sideLines, "\n"), strings.Join(floatLines, "\n"), lineCount, truncatedLines
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || len(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i] + "…"
		}
		count++
	}
	return s
}

// ---- directory preview ------------------------------------------------------

func decodeDirPreview(req previewRequest) decodedPreview {
	des, err := os.ReadDir(req.entry.Path)
	if err != nil {
		return decodeInfoPreview(req, "Folder", "Can't read folder")
	}

	type dirItem struct {
		name  string
		isDir bool
	}
	var (
		items []dirItem
		dirs  int
		files int
	)
	for _, de := range des {
		name := de.Name()
		if !req.showHidden && strings.HasPrefix(name, ".") {
			continue
		}
		isDir := de.IsDir()
		if !isDir && de.Type()&os.ModeSymlink != 0 {
			if st, err := os.Stat(filepath.Join(req.entry.Path, name)); err == nil && st.IsDir() {
				isDir = true
			}
		}
		if isDir {
			dirs++
		} else {
			files++
		}
		if len(items) < previewDirMaxScan {
			items = append(items, dirItem{name: name, isDir: isDir})
		}
	}

	total := dirs + files
	if total == 0 {
		return decodeInfoPreview(req, "Empty folder", "")
	}

	sort.SliceStable(items, func(i, j int) bool {
		if items[i].isDir != items[j].isDir {
			return items[i].isDir
		}
		return strings.ToLower(items[i].name) < strings.ToLower(items[j].name)
	})

	var sideLines []string
	for i, it := range items {
		if i >= previewDirMaxDisplay {
			break
		}
		line := it.name
		if it.isDir {
			line += "/"
		}
		sideLines = append(sideLines, truncateRunes(line, previewTextMaxLineRunes))
	}
	if total > len(sideLines) {
		sideLines = append(sideLines, fmt.Sprintf("… and %d more", total-len(sideLines)))
	}

	var floatLines []string
	for i, it := range items {
		if i >= previewFloatMaxLines-1 {
			break
		}
		line := it.name
		if it.isDir {
			line += "/"
		}
		floatLines = append(floatLines, truncateRunes(line, previewFloatMaxLineRunes))
	}
	if total > len(floatLines) {
		floatLines = append(floatLines, fmt.Sprintf("… +%d more", total-len(floatLines)))
	}

	summary := formatDirSummary(dirs, files)
	return decodedPreview{
		kind:      previewDisplayText,
		title:     req.entry.Name + "/",
		meta:      "Folder · " + summary,
		floatMeta: summary,
		text:      strings.Join(sideLines, "\n"),
		floatText: strings.Join(floatLines, "\n"),
	}
}

func formatDirSummary(dirs, files int) string {
	var parts []string
	if dirs == 1 {
		parts = append(parts, "1 folder")
	} else if dirs > 1 {
		parts = append(parts, fmt.Sprintf("%d folders", dirs))
	}
	if files == 1 {
		parts = append(parts, "1 file")
	} else if files > 1 {
		parts = append(parts, fmt.Sprintf("%d files", files))
	}
	return strings.Join(parts, ", ")
}

// ---- generic file info card -------------------------------------------------

func decodeInfoPreview(req previewRequest, subtitleOverride, extra string) decodedPreview {
	e := req.entry
	subtitle := subtitleOverride
	if subtitle == "" {
		if e.IsDir {
			subtitle = "Folder"
		} else if req.typeDesc != "" {
			subtitle = req.typeDesc
		} else if req.ctype != "" {
			subtitle = req.ctype
		} else {
			subtitle = "File"
		}
	}

	var details []string
	if extra != "" {
		details = append(details, extra)
	}
	if !e.IsDir {
		details = append(details, "Size: "+formatSize(e.Size))
	}
	if !e.Mtime.IsZero() {
		details = append(details, "Modified: "+e.Mtime.Format("2006-01-02 15:04"))
	}
	if linfo, err := os.Lstat(e.Path); err == nil {
		details = append(details, "Permissions: "+linfo.Mode().String())
		if linfo.Mode()&os.ModeSymlink != 0 {
			if target, err := os.Readlink(e.Path); err == nil {
				details = append(details, "Target: "+target)
			}
		}
	}
	if !e.IsDir && req.ctype != "" && req.ctype != subtitle {
		details = append(details, "MIME: "+req.ctype)
	}

	// Compact floating card text (2-3 lines).
	var floatLines []string
	floatLines = append(floatLines, subtitle)
	var line2 []string
	if !e.IsDir {
		line2 = append(line2, formatSize(e.Size))
	}
	if !e.Mtime.IsZero() {
		line2 = append(line2, e.Mtime.Format("2006-01-02"))
	}
	if len(line2) > 0 {
		floatLines = append(floatLines, strings.Join(line2, " · "))
	}

	title := e.Name
	if e.IsDir {
		title += "/"
	}
	return decodedPreview{
		kind:      previewDisplayInfo,
		title:     title,
		subtitle:  subtitle,
		text:      strings.Join(details, "\n"),
		floatText: strings.Join(floatLines, "\n"),
	}
}
