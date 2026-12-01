package main

import (
	"os"
	"path/filepath"
	"strings"

	"codeberg.org/puregotk/puregotk/v4/gio"
	"codeberg.org/puregotk/puregotk/v4/glib"
	"codeberg.org/puregotk/puregotk/v4/gtk"
)

// iconSize is the pixel size of row icons in both modes.
const iconSize = 24

// Icons come from the user's GTK icon theme. File icons are looked up from
// the MIME type GIO guesses from the file name alone (no file is opened), so
// they are cheap enough to compute while scrolling. Everything here runs on
// the GTK main thread only.
const maxCachedKeys = 2048

var (
	typeByKey   = map[string]string{}   // file-name key -> MIME content type (bounded)
	iconsByType = map[string]gio.Icon{} // MIME content type -> icon (bounded by installed MIME types)
	themedIcons = map[string]gio.Icon{} // icon names -> icon
	specialDirs map[string]string       // folder path -> icon name
)

// newIconImage returns an empty image sized for list rows.
func newIconImage() *gtk.Image {
	img := gtk.NewImage()
	img.SetPixelSize(iconSize)
	return img
}

// setEntryIcon shows the icon for e in img.
func setEntryIcon(img *gtk.Image, e Entry) {
	img.SetFromGicon(entryIcon(e))
}

func entryIcon(e Entry) gio.Icon {
	if e.IsDir {
		if e.Name == ".." {
			return themedIcon("go-up", "folder")
		}
		if name := specialDirIcon(e.Path); name != "" {
			return themedIcon(name, "folder")
		}
		return themedIcon("folder")
	}
	return fileIcon(e.Name)
}

// fileContentType returns the MIME content type guessed from name, cached by
// the part of the name MIME globs care about (everything after the first dot,
// e.g. "tar.gz"), or the whole name when there is no dot ("Makefile", "README").
func fileContentType(name string) string {
	key := name
	if i := strings.IndexByte(name, '.'); i > 0 {
		key = "x" + name[i:] // "x.tar.gz"; the leading part doesn't matter
	}
	ctype, ok := typeByKey[key]
	if !ok {
		var uncertain bool
		ctype = gio.ContentTypeGuess(key, nil, 0, &uncertain)
		if len(typeByKey) >= maxCachedKeys {
			clear(typeByKey)
		}
		typeByKey[key] = ctype
	}
	return ctype
}

// fileIcon returns the icon for a file name.
func fileIcon(name string) gio.Icon {
	ctype := fileContentType(name)
	if icon, ok := iconsByType[ctype]; ok {
		return icon
	}
	var icon gio.Icon = themedIcon("text-x-generic", "application-octet-stream")
	if ctype != "" {
		if ci := gio.ContentTypeGetIcon(ctype); ci != nil {
			icon = ci
		}
	}
	iconsByType[ctype] = icon
	return icon
}

// themedIcon returns a themed icon trying names in order (the theme's own
// fallbacks apply after that).
func themedIcon(names ...string) gio.Icon {
	key := strings.Join(names, "\x00")
	if icon, ok := themedIcons[key]; ok {
		return icon
	}
	icon := gio.NewThemedIconFromNames(names, int32(len(names)))
	themedIcons[key] = icon
	return icon
}

// specialDirIcon returns the icon name for the home folder and the XDG user
// folders (Documents, Downloads, …), or "" for other folders.
func specialDirIcon(path string) string {
	if specialDirs == nil {
		specialDirs = map[string]string{}
		home, _ := os.UserHomeDir()
		for dir, icon := range map[glib.UserDirectory]string{
			glib.GUserDirectoryDesktopValue:     "user-desktop",
			glib.GUserDirectoryDocumentsValue:   "folder-documents",
			glib.GUserDirectoryDownloadValue:    "folder-download",
			glib.GUserDirectoryMusicValue:       "folder-music",
			glib.GUserDirectoryPicturesValue:    "folder-pictures",
			glib.GUserDirectoryPublicShareValue: "folder-publicshare",
			glib.GUserDirectoryTemplatesValue:   "folder-templates",
			glib.GUserDirectoryVideosValue:      "folder-videos",
		} {
			// unset XDG dirs fall back to $HOME; don't let them claim it
			if p := glib.GetUserSpecialDir(dir); p != "" && filepath.Clean(p) != home {
				specialDirs[filepath.Clean(p)] = icon
			}
		}
		if home != "" {
			specialDirs[home] = "user-home"
		}
	}
	return specialDirs[filepath.Clean(path)]
}
