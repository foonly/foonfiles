// Command foonfiles is a small file manager for Hyprland with two modes:
//
//	foonfiles [dir]        normal mode: a regular (tiled) window listing the
//	                       files in dir (default: your home folder)
//	foonfiles --launcher   launcher mode: a floating overlay-layer window with
//	                       a search box that filters files and folders live
//	foonfiles --reuse-window dir
//	                       show dir in the most recently focused normal window,
//	                       or open one if none is running (used by the launcher)
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func usage() {
	fmt.Fprintf(os.Stderr, `foonfiles - a tiny file manager for Hyprland

usage:
  foonfiles [dir]        open a normal file-manager window at dir (default: ~)
  foonfiles --launcher   open the floating search launcher (overlay layer)
  foonfiles --reuse-window dir
                         show dir in an already open window, or open one
  foonfiles --help       show this help
`)
}

func main() {
	restoreLDPreload()

	launcher, reuse := false, false
	path := ""
	endOfFlags := false

	for _, arg := range os.Args[1:] {
		if !endOfFlags {
			switch arg {
			case "--":
				endOfFlags = true
				continue
			case "--launcher", "-l":
				launcher = true
				continue
			case "--reuse-window":
				reuse = true
				continue
			case "--help", "-h":
				usage()
				return
			}
			if strings.HasPrefix(arg, "-") && arg != "-" {
				fmt.Fprintf(os.Stderr, "foonfiles: unknown option %q\n", arg)
				usage()
				os.Exit(2)
			}
		}
		if path == "" {
			path = arg
		} else {
			fmt.Fprintf(os.Stderr, "foonfiles: unexpected argument %q\n", arg)
			usage()
			os.Exit(2)
		}
	}

	if launcher {
		runLauncher()
		return
	}

	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			home = "/"
		}
		path = home
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "foonfiles: %v\n", err)
		os.Exit(1)
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		fmt.Fprintf(os.Stderr, "foonfiles: %q is not a directory\n", abs)
		os.Exit(1)
	}

	runNormal(abs, reuse)
}
