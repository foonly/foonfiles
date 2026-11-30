package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestClipboardRoundTrip(t *testing.T) {
	paths := []string{"/home/u/My Documents/räksmörgås.txt", "/tmp/a#b%c", "/x/y"}
	for _, cut := range []bool{false, true} {
		p := clipboardPayloads(paths, cut)
		if !strings.HasPrefix(p[mimeGnomeFiles], map[bool]string{false: "copy\n", true: "cut\n"}[cut]) {
			t.Errorf("gnome payload header wrong: %q", p[mimeGnomeFiles])
		}
		got, gotCut := parseClipboardFiles(mimeGnomeFiles, p[mimeGnomeFiles])
		if !reflect.DeepEqual(got, paths) || gotCut != cut {
			t.Errorf("gnome round trip: %v %v", got, gotCut)
		}
		got, gotCut = parseClipboardFiles(mimeURIList, p[mimeURIList])
		if !reflect.DeepEqual(got, paths) || gotCut {
			t.Errorf("uri-list round trip: %v %v", got, gotCut)
		}
	}
	if !strings.Contains(clipboardPayloads(paths, false)[mimeURIList], "My%20Documents") {
		t.Error("URIs must be percent-encoded")
	}
}

func TestParseClipboardIgnoresNonLocal(t *testing.T) {
	data := "# comment\r\nhttps://example.com/a\r\nfile://otherhost/x\r\nfile:///ok\r\nfile://localhost/also%20ok\r\n"
	got, _ := parseClipboardFiles(mimeURIList, data)
	if want := []string{"/ok", "/also ok"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
