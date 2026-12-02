package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUIStateRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state")

	// Missing file returns defaults.
	if got := loadUIState(p); got.Preview {
		t.Fatalf("loadUIState(missing) = %+v, want Preview=false", got)
	}

	if err := saveUIState(p, uiState{Preview: true}); err != nil {
		t.Fatalf("saveUIState(true): %v", err)
	}
	if got := loadUIState(p); !got.Preview {
		t.Fatalf("loadUIState after true = %+v, want Preview=true", got)
	}

	if err := saveUIState(p, uiState{Preview: false}); err != nil {
		t.Fatalf("saveUIState(false): %v", err)
	}
	if got := loadUIState(p); got.Preview {
		t.Fatalf("loadUIState after false = %+v, want Preview=false", got)
	}
}

func TestParseUIState(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"", false},
		{"# comment\npreview = true\n", true},
		{"preview = false\n", false},
		{"unknown = 123\npreview = 1\n", true},
		{"preview = notabool\n", false},
	}
	for _, tc := range cases {
		if got := parseUIState(tc.in).Preview; got != tc.want {
			t.Errorf("parseUIState(%q).Preview = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestPreviewUseSidePane(t *testing.T) {
	if previewUseSidePane(820) {
		t.Errorf("820px should use floating preview, not side pane")
	}
	if previewUseSidePane(previewSideMinWidth - 1) {
		t.Errorf("%dpx should use floating preview", previewSideMinWidth-1)
	}
	if !previewUseSidePane(previewSideMinWidth) {
		t.Errorf("%dpx should use side pane", previewSideMinWidth)
	}
	if !previewUseSidePane(1400) {
		t.Errorf("1400px should use side pane")
	}
}

func TestFitWithin(t *testing.T) {
	cases := []struct {
		w, h, maxW, maxH int32
		wantW, wantH     int32
	}{
		{100, 100, 260, 200, 100, 100}, // already fits, no upscale
		{800, 400, 260, 200, 260, 130}, // landscape limited by width
		{400, 800, 260, 200, 100, 200}, // portrait limited by height
		{800, 800, 260, 200, 200, 200}, // square limited by height
		{0, 0, 260, 200, 0, 0},
	}
	for _, tc := range cases {
		gw, gh := fitWithin(tc.w, tc.h, tc.maxW, tc.maxH)
		if gw != tc.wantW || gh != tc.wantH {
			t.Errorf("fitWithin(%d,%d,%d,%d) = (%d,%d), want (%d,%d)",
				tc.w, tc.h, tc.maxW, tc.maxH, gw, gh, tc.wantW, tc.wantH)
		}
	}
}

func TestFormatPreviewMeta(t *testing.T) {
	if got := formatPreviewMeta(2048, 1920, 1080); got != "1920 × 1080 · 2.0 KB" {
		t.Errorf("got %q, want %q", got, "1920 × 1080 · 2.0 KB")
	}
	if got := formatPreviewMeta(512, 0, 0); got != "512 B" {
		t.Errorf("got %q, want %q", got, "512 B")
	}
}

func TestPreviewCacheLRU(t *testing.T) {
	previewCache = nil
	t.Cleanup(func() { previewCache = nil })

	for i := 0; i < previewCacheMax+5; i++ {
		k := previewCacheKey{path: fmt.Sprintf("/p/%d", i), size: int64(i)}
		previewCachePut(cachedPreview{key: k, title: fmt.Sprintf("f%d", i)})
	}
	if len(previewCache) != previewCacheMax {
		t.Fatalf("len(previewCache) = %d, want %d", len(previewCache), previewCacheMax)
	}
	// Oldest 5 entries should have been evicted.
	if _, ok := previewCacheGet(previewCacheKey{path: "/p/0", size: 0}); ok {
		t.Errorf("expected oldest entry to be evicted")
	}
	// Accessing an older surviving entry moves it to front.
	k := previewCacheKey{path: "/p/5", size: 5}
	got, ok := previewCacheGet(k)
	if !ok || got.title != "f5" {
		t.Fatalf("expected surviving entry, got ok=%v title=%q", ok, got.title)
	}
	if previewCache[0].key != k {
		t.Errorf("accessed entry should be moved to front")
	}
}

func TestMakePreviewKeyShowHidden(t *testing.T) {
	fileEntry := Entry{Path: "/tmp/a.txt", Size: 10, IsDir: false}
	if makePreviewKey(fileEntry, false) != makePreviewKey(fileEntry, true) {
		t.Errorf("file cache key should not vary by showHidden")
	}
	dirEntry := Entry{Path: "/tmp/dir", IsDir: true}
	if makePreviewKey(dirEntry, false) == makePreviewKey(dirEntry, true) {
		t.Errorf("dir cache key should vary by showHidden")
	}
}

func TestClassifyPreview(t *testing.T) {
	cases := []struct {
		name string
		req  previewRequest
		want previewKind
	}{
		{"directory", previewRequest{entry: Entry{Name: "src", IsDir: true}}, previewKindDir},
		{"png", previewRequest{entry: Entry{Name: "pic.png"}, ctype: "image/png"}, previewKindImage},
		{"svg", previewRequest{entry: Entry{Name: "logo.svg"}, ctype: "image/svg+xml"}, previewKindImage},
		{"pdf", previewRequest{entry: Entry{Name: "doc.pdf"}, ctype: "application/pdf"}, previewKindPDF},
		{"mp4", previewRequest{entry: Entry{Name: "clip.mp4"}, ctype: "video/mp4"}, previewKindVideo},
		{"ts_sniff", previewRequest{entry: Entry{Name: "app.ts"}, ctype: "video/mp2t"}, previewKindSniff},
		{"mp3", previewRequest{entry: Entry{Name: "song.mp3"}, ctype: "audio/mpeg"}, previewKindAudio},
		{"zip", previewRequest{entry: Entry{Name: "a.zip"}, ctype: "application/zip"}, previewKindArchive},
		{"tgz", previewRequest{entry: Entry{Name: "src.tar.gz"}, ctype: "application/x-compressed-tar"}, previewKindArchive},
		{"7z", previewRequest{entry: Entry{Name: "data.7z"}, ctype: "application/x-7z-compressed"}, previewKindArchive},
		{"go_text", previewRequest{entry: Entry{Name: "main.go"}, ctype: "text/x-go", isTextHint: true}, previewKindText},
		{"json_text", previewRequest{entry: Entry{Name: "pkg.json"}, ctype: "application/json"}, previewKindText},
		{"extensionless", previewRequest{entry: Entry{Name: "Makefile"}, ctype: "application/octet-stream"}, previewKindSniff},
		{"elf_binary", previewRequest{entry: Entry{Name: "foonfiles"}, ctype: "application/x-executable"}, previewKindInfo},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyPreview(tc.req); got != tc.want {
				t.Errorf("classifyPreview(%+v) = %v, want %v", tc.req, got, tc.want)
			}
		})
	}
}

func TestIsLikelyTextAndTrimUTF8(t *testing.T) {
	if !isLikelyText([]byte("hello world\n\tline 2 — café\n")) {
		t.Errorf("valid UTF-8 text should be detected as text")
	}
	if isLikelyText([]byte("abc\x00def")) {
		t.Errorf("NUL byte should be rejected as binary")
	}
	if isLikelyText([]byte{0xff, 0xfe, 0xfd}) {
		t.Errorf("invalid UTF-8 should be rejected as binary")
	}

	// Cut a 3-byte UTF-8 rune ("€" = 0xE2 0x82 0xAC) mid-sequence.
	raw := append([]byte("price: "), 0xE2, 0x82)
	trimmed := trimIncompleteUTF8(raw)
	if string(trimmed) != "price: " {
		t.Errorf("trimIncompleteUTF8 = %q, want %q", string(trimmed), "price: ")
	}
}

func TestDecodeTextPreview(t *testing.T) {
	dir := t.TempDir()

	// Normal source file with CRLF.
	p := filepath.Join(dir, "hello.go")
	content := "package main\r\n\r\nfunc main() {\r\n\tprintln(\"hi\")\r\n}\r\n"
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	dec := decodePreview(context.Background(), previewRequest{
		entry:      Entry{Name: "hello.go", Path: p, Size: int64(len(content))},
		ctype:      "text/x-go",
		typeDesc:   "Go source",
		isTextHint: true,
	})
	if dec.kind != previewDisplayText {
		t.Fatalf("kind = %v, want previewDisplayText", dec.kind)
	}
	if strings.Contains(dec.text, "\r") {
		t.Errorf("expected CRLF normalized, got %q", dec.text)
	}
	if !strings.Contains(dec.meta, "5 lines") || !strings.Contains(dec.meta, "Go source") {
		t.Errorf("unexpected meta: %q", dec.meta)
	}

	// TypeScript .ts misclassified as video/mp2t should sniff and preview as text.
	tsPath := filepath.Join(dir, "app.ts")
	tsContent := "export const answer: number = 42;\n"
	if err := os.WriteFile(tsPath, []byte(tsContent), 0o644); err != nil {
		t.Fatal(err)
	}
	tsDec := decodePreview(context.Background(), previewRequest{
		entry: Entry{Name: "app.ts", Path: tsPath, Size: int64(len(tsContent))},
		ctype: "video/mp2t",
	})
	if tsDec.kind != previewDisplayText || !strings.Contains(tsDec.text, "answer") {
		t.Errorf("expected .ts text preview, got kind=%v text=%q", tsDec.kind, tsDec.text)
	}

	// Empty file falls back cleanly to info card.
	emptyPath := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(emptyPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	emptyDec := decodePreview(context.Background(), previewRequest{
		entry:      Entry{Name: "empty.txt", Path: emptyPath, Size: 0},
		ctype:      "text/plain",
		isTextHint: true,
	})
	if emptyDec.kind != previewDisplayInfo || !strings.Contains(emptyDec.text, "Empty file") {
		t.Errorf("expected info card for empty file, got kind=%v text=%q", emptyDec.kind, emptyDec.text)
	}

	// Binary file with unknown extension falls back to info card.
	binPath := filepath.Join(dir, "blob")
	if err := os.WriteFile(binPath, []byte{0x7f, 'E', 'L', 'F', 0, 1, 2}, 0o644); err != nil {
		t.Fatal(err)
	}
	binDec := decodePreview(context.Background(), previewRequest{
		entry: Entry{Name: "blob", Path: binPath, Size: 7},
		ctype: "application/octet-stream",
	})
	if binDec.kind != previewDisplayInfo {
		t.Errorf("expected info card for binary blob, got kind=%v", binDec.kind)
	}

	// Minified single long line should be capped in both side pane and floating box.
	longLine := strings.Repeat("a", 1000)
	sideText, floatText, lines, _ := formatTextPreview(longLine, false)
	if lines != 1 {
		t.Errorf("lines = %d, want 1", lines)
	}
	if len([]rune(sideText)) > previewTextMaxLineRunes+1 {
		t.Errorf("sideText rune len = %d, expected capped at %d", len([]rune(sideText)), previewTextMaxLineRunes+1)
	}
	if len([]rune(floatText)) > previewFloatMaxLineRunes+1 {
		t.Errorf("floatText rune len = %d, expected capped at %d", len([]rune(floatText)), previewFloatMaxLineRunes+1)
	}
}

func TestDecodeDirPreview(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".hidden"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	entry := Entry{Name: "mydir", Path: dir, IsDir: true}
	dec := decodePreview(context.Background(), previewRequest{entry: entry, showHidden: false})
	if dec.kind != previewDisplayText {
		t.Fatalf("kind = %v, want previewDisplayText", dec.kind)
	}
	if dec.text != "sub/\nb.txt" {
		t.Errorf("dir text (hidden=false) = %q, want %q", dec.text, "sub/\nb.txt")
	}
	if !strings.Contains(dec.meta, "1 folder, 1 file") {
		t.Errorf("unexpected dir meta: %q", dec.meta)
	}

	decHidden := decodePreview(context.Background(), previewRequest{entry: entry, showHidden: true})
	if !strings.Contains(decHidden.text, ".hidden") || !strings.Contains(decHidden.meta, "1 folder, 2 files") {
		t.Errorf("expected hidden entry when showHidden=true, got text=%q meta=%q", decHidden.text, decHidden.meta)
	}

	// Empty directory shows info card.
	emptyDir := filepath.Join(dir, "empty")
	if err := os.Mkdir(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	emptyDec := decodePreview(context.Background(), previewRequest{
		entry: Entry{Name: "empty", Path: emptyDir, IsDir: true},
	})
	if emptyDec.kind != previewDisplayInfo || emptyDec.subtitle != "Empty folder" {
		t.Errorf("expected Empty folder info card, got kind=%v subtitle=%q", emptyDec.kind, emptyDec.subtitle)
	}
}

func TestDecodeArchivePreview(t *testing.T) {
	dir := t.TempDir()

	// Create a valid ZIP archive.
	zipPath := filepath.Join(dir, "sample.zip")
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	w, err := zw.Create("docs/readme.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("hello archive"))
	w2, err := zw.Create("src/main.go")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w2.Write([]byte("package main"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = zf.Close()

	st, _ := os.Stat(zipPath)
	dec := decodePreview(context.Background(), previewRequest{
		entry: Entry{Name: "sample.zip", Path: zipPath, Size: st.Size()},
		ctype: "application/zip",
	})
	if dec.kind != previewDisplayText {
		t.Fatalf("zip preview kind = %v, want previewDisplayText", dec.kind)
	}
	if !strings.Contains(dec.text, "docs/readme.txt") || !strings.Contains(dec.text, "src/main.go") {
		t.Errorf("zip listing missing entries: %q", dec.text)
	}
	if !strings.Contains(dec.meta, "ZIP archive") || !strings.Contains(dec.meta, "2 entries") {
		t.Errorf("unexpected zip meta: %q", dec.meta)
	}

	// Create a valid .tar.gz archive.
	tgzPath := filepath.Join(dir, "bundle.tar.gz")
	tf, err := os.Create(tgzPath)
	if err != nil {
		t.Fatal(err)
	}
	gzw := gzip.NewWriter(tf)
	tw := tar.NewWriter(gzw)
	body := []byte("tar body")
	if err := tw.WriteHeader(&tar.Header{Name: "app/config.yaml", Mode: 0o644, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write(body)
	_ = tw.Close()
	_ = gzw.Close()
	_ = tf.Close()

	tst, _ := os.Stat(tgzPath)
	tgzDec := decodePreview(context.Background(), previewRequest{
		entry: Entry{Name: "bundle.tar.gz", Path: tgzPath, Size: tst.Size()},
		ctype: "application/x-compressed-tar",
	})
	if tgzDec.kind != previewDisplayText || !strings.Contains(tgzDec.text, "app/config.yaml") {
		t.Errorf("tar.gz preview failed: kind=%v text=%q", tgzDec.kind, tgzDec.text)
	}

	// Corrupt archive falls back gracefully to info card.
	badZip := filepath.Join(dir, "broken.zip")
	_ = os.WriteFile(badZip, []byte("not a zip"), 0o644)
	badDec := decodePreview(context.Background(), previewRequest{
		entry: Entry{Name: "broken.zip", Path: badZip, Size: 9},
		ctype: "application/zip",
	})
	if badDec.kind != previewDisplayInfo {
		t.Errorf("broken zip should fall back to info card, got %v", badDec.kind)
	}
}

func TestParsePDFInfoPagesAndMeta(t *testing.T) {
	sample := "Title: Report\nAuthor: Alice\nPages:          14\nEncrypted:      no\n"
	if got := parsePDFInfoPages(sample); got != 14 {
		t.Errorf("parsePDFInfoPages = %d, want 14", got)
	}
	if got := formatPDFMeta(1, 2048); got != "1 page · 2.0 KB" {
		t.Errorf("formatPDFMeta(1) = %q", got)
	}
	if got := formatPDFMeta(14, 1024*1024); got != "14 pages · 1.0 MB" {
		t.Errorf("formatPDFMeta(14) = %q", got)
	}
	if got := formatPDFMeta(0, 512); got != "512 B" {
		t.Errorf("formatPDFMeta(0) = %q", got)
	}
}

func TestParseFFProbeJSONAndFormatting(t *testing.T) {
	raw := `{
		"format": {
			"duration": "225.4",
			"bit_rate": "320000",
			"tags": {
				"TITLE": "Midnight Drive",
				"Artist": "Synthwave",
				"album": "Neon Nights",
				"DATE": "2026"
			}
		},
		"streams": [
			{"codec_type": "audio", "codec_name": "mp3", "sample_rate": "44100", "channels": 2},
			{"codec_type": "video", "codec_name": "mjpeg", "width": 500, "height": 500, "disposition": {"attached_pic": 1}}
		]
	}`
	mi, ok := parseFFProbeJSON([]byte(raw))
	if !ok {
		t.Fatalf("parseFFProbeJSON failed")
	}
	if mi.title != "Midnight Drive" || mi.artist != "Synthwave" || mi.album != "Neon Nights" || mi.date != "2026" {
		t.Errorf("unexpected tags: %+v", mi)
	}
	if !mi.hasCoverArt {
		t.Errorf("expected hasCoverArt=true")
	}
	if mi.width != 0 || mi.height != 0 {
		t.Errorf("attached_pic should not set video resolution, got %dx%d", mi.width, mi.height)
	}
	if got := formatDuration(mi.durationSec); got != "3:45" {
		t.Errorf("formatDuration(225.4) = %q, want 3:45", got)
	}
	if got := formatDuration(3661); got != "1:01:01" {
		t.Errorf("formatDuration(3661) = %q, want 1:01:01", got)
	}
	sideMeta, floatMeta := formatAudioVisualMeta(mi, 8*1024*1024)
	if !strings.Contains(sideMeta, "Synthwave — Neon Nights") || !strings.Contains(sideMeta, "3:45 · 320 kbps · 8.0 MB") {
		t.Errorf("unexpected audio sideMeta: %q", sideMeta)
	}
	if !strings.Contains(floatMeta, "Synthwave") || !strings.Contains(floatMeta, "3:45") {
		t.Errorf("unexpected audio floatMeta: %q", floatMeta)
	}
}

func TestDecodeInfoPreviewSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real.bin")
	_ = os.WriteFile(target, []byte("abcd"), 0o755)
	link := filepath.Join(dir, "link.bin")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 15, 14, 30, 0, 0, time.UTC)
	dec := decodeInfoPreview(previewRequest{
		entry:    Entry{Name: "link.bin", Path: link, Size: 4, Mtime: now},
		ctype:    "application/x-executable",
		typeDesc: "executable",
	}, "", "")
	if dec.kind != previewDisplayInfo {
		t.Fatalf("kind = %v, want previewDisplayInfo", dec.kind)
	}
	if !strings.Contains(dec.text, "Target: "+target) {
		t.Errorf("expected symlink target in details: %q", dec.text)
	}
	if !strings.Contains(dec.text, "Permissions:") || !strings.Contains(dec.text, "MIME: application/x-executable") {
		t.Errorf("missing expected details: %q", dec.text)
	}
}

func TestDecodePixbufFromBytes(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 400, 200))
	for y := 0; y < 200; y++ {
		for x := 0; x < 400; x++ {
			img.Set(x, y, color.RGBA{R: 20, G: 120, B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	pb, floatPB, err := decodePixbufFromBytes(buf.Bytes())
	if err != nil {
		t.Fatalf("decodePixbufFromBytes: %v", err)
	}
	defer pb.Unref()
	if floatPB != nil {
		defer floatPB.Unref()
	}
	if pb.GetWidth() != 400 || pb.GetHeight() != 200 {
		t.Errorf("pb size = %dx%d, want 400x200", pb.GetWidth(), pb.GetHeight())
	}
	if floatPB == nil || floatPB.GetWidth() != 260 || floatPB.GetHeight() != 130 {
		t.Errorf("expected floatPB scaled to 260x130, got %v", floatPB)
	}
}

func TestDecodeVideoAndAudioEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}

	dir := t.TempDir()

	// Synthesize a tiny 2-second MP4 video.
	vidPath := filepath.Join(dir, "test.mp4")
	cmd := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=blue:s=320x240:d=2",
		"-pix_fmt", "yuv420p", vidPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("couldn't generate synthetic video: %v (%s)", err, out)
	}
	vst, _ := os.Stat(vidPath)
	vdec := decodePreview(context.Background(), previewRequest{
		entry: Entry{Name: "test.mp4", Path: vidPath, Size: vst.Size()},
		ctype: "video/mp4",
	})
	if vdec.pb != nil {
		defer vdec.pb.Unref()
	}
	if vdec.floatPB != nil {
		defer vdec.floatPB.Unref()
	}
	if vdec.kind != previewDisplayVisual || vdec.pb == nil {
		t.Fatalf("expected visual video preview, got kind=%v pb=%v", vdec.kind, vdec.pb)
	}
	if !strings.Contains(vdec.meta, "320 × 240") || !strings.Contains(vdec.meta, "0:02") {
		t.Errorf("unexpected video meta: %q", vdec.meta)
	}

	// Synthesize a tiny audio file with metadata tags (no cover art).
	audPath := filepath.Join(dir, "tone.ogg")
	cmd2 := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-metadata", "title=Test Tone",
		"-metadata", "artist=Foon",
		audPath)
	if out, err := cmd2.CombinedOutput(); err != nil {
		t.Skipf("couldn't generate synthetic audio: %v (%s)", err, out)
	}
	ast, _ := os.Stat(audPath)
	adec := decodePreview(context.Background(), previewRequest{
		entry: Entry{Name: "tone.ogg", Path: audPath, Size: ast.Size()},
		ctype: "audio/ogg",
	})
	if adec.kind != previewDisplayInfo {
		t.Fatalf("expected info card for audio without cover art, got kind=%v", adec.kind)
	}
	if adec.title != "Test Tone" || !strings.Contains(adec.text, "Artist: Foon") {
		t.Errorf("unexpected audio preview: title=%q text=%q", adec.title, adec.text)
	}

	// Synthesize an MP3 with embedded cover art to verify visual audio preview.
	coverPath := filepath.Join(dir, "cover.png")
	cimg := image.NewRGBA(image.Rect(0, 0, 120, 120))
	cf, err := os.Create(coverPath)
	if err == nil {
		_ = png.Encode(cf, cimg)
		_ = cf.Close()
		mp3Path := filepath.Join(dir, "withcover.mp3")
		cmd3 := exec.Command("ffmpeg", "-v", "error", "-y",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
			"-i", coverPath,
			"-map", "0:0", "-map", "1:0",
			"-c:a", "libmp3lame", "-c:v", "png",
			"-disposition:v", "attached_pic",
			"-metadata", "title=Cover Song",
			"-metadata", "artist=Art Band",
			mp3Path)
		if err := cmd3.Run(); err == nil {
			mst, _ := os.Stat(mp3Path)
			mdec := decodePreview(context.Background(), previewRequest{
				entry: Entry{Name: "withcover.mp3", Path: mp3Path, Size: mst.Size()},
				ctype: "audio/mpeg",
			})
			if mdec.pb != nil {
				defer mdec.pb.Unref()
			}
			if mdec.floatPB != nil {
				defer mdec.floatPB.Unref()
			}
			if mdec.kind != previewDisplayVisual || mdec.pb == nil {
				t.Errorf("expected visual preview for mp3 with cover art, got kind=%v pb=%v", mdec.kind, mdec.pb)
			}
			if mdec.title != "Cover Song" || !strings.Contains(mdec.meta, "Art Band") {
				t.Errorf("unexpected mp3 cover metadata: title=%q meta=%q", mdec.title, mdec.meta)
			}
		}
	}
}

func TestDecodePDFEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("pdftoppm"); err != nil {
		t.Skip("pdftoppm not installed")
	}
	// Minimal valid 1-page PDF document.
	minPDF := "%PDF-1.4\n" +
		"1 0 obj << /Type /Catalog /Pages 2 0 R >> endobj\n" +
		"2 0 obj << /Type /Pages /Kids [3 0 R] /Count 1 >> endobj\n" +
		"3 0 obj << /Type /Page /Parent 2 0 R /MediaBox [0 0 200 300] >> endobj\n" +
		"xref\n0 4\n0000000000 65535 f \n0000000009 00000 n \n0000000058 00000 n \n0000000115 00000 n \n" +
		"trailer << /Size 4 /Root 1 0 R >>\nstartxref\n190\n%%EOF\n"

	pdfPath := filepath.Join(t.TempDir(), "one.pdf")
	if err := os.WriteFile(pdfPath, []byte(minPDF), 0o644); err != nil {
		t.Fatal(err)
	}
	dec := decodePreview(context.Background(), previewRequest{
		entry: Entry{Name: "one.pdf", Path: pdfPath, Size: int64(len(minPDF))},
		ctype: "application/pdf",
	})
	if dec.pb != nil {
		defer dec.pb.Unref()
	}
	if dec.floatPB != nil {
		defer dec.floatPB.Unref()
	}
	if dec.kind != previewDisplayVisual || dec.pb == nil {
		t.Fatalf("expected visual PDF preview, got kind=%v pb=%v", dec.kind, dec.pb)
	}
	if !strings.Contains(dec.meta, "1 page") {
		t.Errorf("expected '1 page' in PDF meta, got %q", dec.meta)
	}
}
