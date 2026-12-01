package main

import (
	"path/filepath"
	"testing"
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
		k := previewCacheKey{path: string(rune('a' + i)), size: int64(i)}
		previewCachePut(cachedPreview{key: k, origW: int32(i)})
	}
	if len(previewCache) != previewCacheMax {
		t.Fatalf("len(previewCache) = %d, want %d", len(previewCache), previewCacheMax)
	}
	// Oldest 5 entries should have been evicted.
	if _, ok := previewCacheGet(previewCacheKey{path: "a", size: 0}); ok {
		t.Errorf("expected oldest entry to be evicted")
	}
	// Accessing an older surviving entry moves it to front.
	k := previewCacheKey{path: string(rune('a' + 5)), size: 5}
	got, ok := previewCacheGet(k)
	if !ok || got.origW != 5 {
		t.Fatalf("expected surviving entry, got ok=%v origW=%d", ok, got.origW)
	}
	if previewCache[0].key != k {
		t.Errorf("accessed entry should be moved to front")
	}
}
