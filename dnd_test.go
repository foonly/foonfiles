package main

import (
	"reflect"
	"strings"
	"testing"

	"codeberg.org/puregotk/puregotk/v4/gdk"
)

func TestDragPayloads(t *testing.T) {
	paths := []string{"/home/u/My Docs/räksmörgås.txt", "/tmp/a#b%c"}
	p := dragPayloads(paths)
	if _, hasGnome := p[mimeGnomeFiles]; hasGnome {
		t.Fatal("drag payloads should not include clipboard-only gnome-copied-files")
	}
	if !strings.Contains(p[mimeURIList], "My%20Docs") {
		t.Errorf("URI list should percent-encode spaces: %q", p[mimeURIList])
	}
	if !strings.HasSuffix(p[mimeURIList], "\r\n") {
		t.Errorf("URI list should end with CRLF: %q", p[mimeURIList])
	}
	got, cut := parseClipboardFiles(mimeURIList, p[mimeURIList])
	if !reflect.DeepEqual(got, paths) || cut {
		t.Errorf("round-trip got (%v, %v), want (%v, false)", got, cut, paths)
	}
	if want := strings.Join(paths, "\n"); p[mimeText] != want {
		t.Errorf("plain text = %q, want %q", p[mimeText], want)
	}
}

func TestDragIconLabel(t *testing.T) {
	if got := dragIconLabel([]string{"/home/u/notes.txt"}); got != "notes.txt" {
		t.Errorf("single file label = %q, want notes.txt", got)
	}
	if got := dragIconLabel([]string{"/home/u/a", "/home/u/b", "/home/u/c"}); got != "3 items" {
		t.Errorf("multi label = %q, want %q", got, "3 items")
	}
}

func TestCanDropPathsInto(t *testing.T) {
	archiveDir := t.TempDir()
	m := &archiveMount{
		key:         archiveMountKey{path: "/home/u/demo.zip", size: 10},
		archivePath: "/home/u/demo.zip",
		virtualRoot: "/home/u/demo.zip",
		tempDir:     archiveDir,
	}
	registerArchiveMount(m, func(string) bool { return false })
	defer cleanupAllArchiveMounts()

	cases := []struct {
		name   string
		srcs   []string
		dstDir string
		want   bool
	}{
		{"empty_srcs", nil, "/home/u", false},
		{"empty_dst", []string{"/home/u/a"}, "", false},
		{"same_dir_single", []string{"/home/u/a.txt"}, "/home/u", false},
		{"same_dir_multi", []string{"/home/u/a.txt", "/home/u/b.txt"}, "/home/u", false},
		{"same_dir_trailing_slash", []string{"/home/u/a.txt"}, "/home/u/", false},
		{"into_subfolder", []string{"/home/u/a.txt"}, "/home/u/sub", true},
		{"into_parent", []string{"/home/u/sub/a.txt"}, "/home/u", true},
		{"into_other_dir", []string{"/home/u/a.txt"}, "/tmp", true},
		{"folder_into_self", []string{"/home/u/sub"}, "/home/u/sub", false},
		{"folder_into_descendant", []string{"/home/u/sub"}, "/home/u/sub/deep", false},
		{"multi_contains_target_folder", []string{"/home/u/a.txt", "/home/u/sub"}, "/home/u/sub", false},
		{"into_archive_root", []string{"/home/u/a.txt"}, archiveDir, false},
		{"into_archive_subdir", []string{"/home/u/a.txt"}, archiveDir + "/nested", false},
		{"out_of_archive", []string{archiveDir + "/inside.txt"}, "/home/u", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := canDropPathsInto(tc.srcs, tc.dstDir); got != tc.want {
				t.Errorf("canDropPathsInto(%v, %q) = %v, want %v", tc.srcs, tc.dstDir, got, tc.want)
			}
		})
	}
}

func TestInAppDropAction(t *testing.T) {
	archiveDir := t.TempDir()
	m := &archiveMount{
		key:         archiveMountKey{path: "/home/u/demo.zip", size: 10},
		archivePath: "/home/u/demo.zip",
		virtualRoot: "/home/u/demo.zip",
		tempDir:     archiveDir,
	}
	registerArchiveMount(m, func(string) bool { return false })
	defer cleanupAllArchiveMounts()

	copyMove := gdk.ActionCopyValue | gdk.ActionMoveValue
	cases := []struct {
		name       string
		sameWin    bool
		folderRow  bool
		srcs       []string
		dstDir     string
		offered    gdk.DragAction
		wantAction gdk.DragAction
	}{
		{"same_window_subfolder_moves", true, true, []string{"/home/u/a.txt"}, "/home/u/sub", copyMove, gdk.ActionMoveValue},
		{"same_window_parent_moves", true, true, []string{"/home/u/sub/a.txt"}, "/home/u", copyMove, gdk.ActionMoveValue},
		{"same_window_subfolder_ctrl_copies", true, true, []string{"/home/u/a.txt"}, "/home/u/sub", gdk.ActionCopyValue, gdk.ActionCopyValue},
		{"same_window_archive_to_parent_copies", true, true, []string{archiveDir + "/a.txt"}, "/home/u", copyMove, gdk.ActionCopyValue},
		{"same_window_same_dir_rejected", true, false, []string{"/home/u/a.txt"}, "/home/u", copyMove, gdk.ActionNoneValue},
		{"same_window_folder_into_self_rejected", true, true, []string{"/home/u/sub"}, "/home/u/sub", copyMove, gdk.ActionNoneValue},
		{"cross_window_folder_row_copies", false, true, []string{"/home/u/a.txt"}, "/tmp/sub", copyMove, gdk.ActionCopyValue},
		{"cross_window_list_copies", false, false, []string{"/home/u/a.txt"}, "/tmp", copyMove, gdk.ActionCopyValue},
		{"into_archive_rejected", true, true, []string{"/home/u/a.txt"}, archiveDir, copyMove, gdk.ActionNoneValue},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := inAppDropAction(tc.sameWin, tc.folderRow, tc.srcs, tc.dstDir, tc.offered)
			if got != tc.wantAction {
				t.Errorf("inAppDropAction(...) = %v, want %v", got, tc.wantAction)
			}
		})
	}
}
