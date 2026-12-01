package main

import "testing"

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
