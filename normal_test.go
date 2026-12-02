package main

import (
	"slices"
	"testing"
)

func TestResolvePathInput(t *testing.T) {
	dir := "/home/alice/Projects"
	home := "/home/alice"
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   \t  ", ""},
		{"~", "/home/alice"},
		{"~/", "/home/alice"},
		{"~/Downloads", "/home/alice/Downloads"},
		{"~/Downloads/../Documents/", "/home/alice/Documents"},
		{"/etc/systemd/", "/etc/systemd"},
		{"/", "/"},
		{"foonfiles", "/home/alice/Projects/foonfiles"},
		{"..", "/home/alice"},
		{"./sub/../other", "/home/alice/Projects/other"},
		{"  /tmp/foo  ", "/tmp/foo"},
		{"~bob", "/home/alice/Projects/~bob"},
	}
	for _, tc := range cases {
		if got := resolvePathInput(tc.in, dir, home); got != tc.want {
			t.Errorf("resolvePathInput(%q, %q, %q) = %q, want %q", tc.in, dir, home, got, tc.want)
		}
	}
}

func TestDeletedAnchorTarget(t *testing.T) {
	cases := []struct {
		name   string
		anchor int
		count  int
		dir    int
		want   int
	}{
		{"empty_down", 0, 0, +1, -1},
		{"empty_up", 0, 0, -1, -1},
		{"middle_down", 3, 5, +1, 3},
		{"middle_up", 3, 5, -1, 2},
		{"last_deleted_down", 3, 3, +1, 2},
		{"last_deleted_up", 3, 3, -1, 2},
		{"first_after_up_down", 1, 2, +1, 1},
		{"first_after_up_up", 1, 2, -1, 0},
		{"only_up_left_down", 1, 1, +1, 0},
		{"only_up_left_up", 1, 1, -1, 0},
		{"root_first_down", 0, 1, +1, 0},
		{"root_first_up", 0, 1, -1, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := deletedAnchorTarget(tc.anchor, tc.count, tc.dir); got != tc.want {
				t.Errorf("deletedAnchorTarget(%d, %d, %d) = %d, want %d",
					tc.anchor, tc.count, tc.dir, got, tc.want)
			}
		})
	}
}

func applyListEdits(old []string, edits []listEdit) []string {
	cur := slices.Clone(old)
	for _, ed := range edits {
		cur = slices.Replace(cur, int(ed.pos), int(ed.pos+ed.remove), ed.add...)
	}
	return cur
}

func TestDiffStringList(t *testing.T) {
	cases := []struct {
		name      string
		old, want []string
		maxEdits  int
	}{
		{"identical", []string{"..", "a", "b", "c"}, []string{"..", "a", "b", "c"}, 0},
		{"delete_one_middle", []string{"..", "a", "b", "c", "d"}, []string{"..", "a", "c", "d"}, 1},
		{"delete_two_contiguous", []string{"..", "a", "b", "c", "d"}, []string{"..", "a", "d"}, 1},
		{"delete_two_noncontiguous", []string{"..", "a", "b", "c", "d", "e"}, []string{"..", "a", "c", "e"}, 2},
		{"delete_last", []string{"..", "a", "b"}, []string{"..", "a"}, 1},
		{"insert_middle", []string{"..", "a", "c"}, []string{"..", "a", "b", "c"}, 1},
		{"rename_moves", []string{"..", "a", "b", "c", "d"}, []string{"..", "a", "c", "d", "z"}, 2},
		{"replace_all", []string{"a", "b", "c"}, []string{"x", "y"}, 1},
		{"reorder_swap", []string{"a", "b", "c"}, []string{"c", "a", "b"}, 2},
		{"empty_to_nonempty", nil, []string{"a", "b"}, 1},
		{"nonempty_to_empty", []string{"a", "b"}, nil, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			edits := diffStringList(tc.old, tc.want)
			if len(edits) > tc.maxEdits {
				t.Errorf("got %d edits (%+v), want <= %d", len(edits), edits, tc.maxEdits)
			}
			got := applyListEdits(tc.old, edits)
			if !slices.Equal(got, tc.want) {
				t.Errorf("apply(diff(%v, %v)) = %v, want %v (edits=%+v)",
					tc.old, tc.want, got, tc.want, edits)
			}
		})
	}
}
