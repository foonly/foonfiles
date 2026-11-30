package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"runtime"
	"strings"
	"unsafe"

	"codeberg.org/puregotk/puregotk/v4/gdk"
	"codeberg.org/puregotk/puregotk/v4/gio"
	"codeberg.org/puregotk/puregotk/v4/glib"
	"codeberg.org/puregotk/puregotk/v4/gobject"
)

// Files on the clipboard use the same formats as GNOME Files, Thunar,
// Dolphin and browsers' upload dialogs:
//
//	x-special/gnome-copied-files   "copy" or "cut", then one file:// URI per line
//	text/uri-list                  file:// URIs, CRLF-separated
//	text/plain                     the paths, one per line (for terminals)
const (
	mimeGnomeFiles = "x-special/gnome-copied-files"
	mimeURIList    = "text/uri-list"
	mimeText       = "text/plain;charset=utf-8"
)

// ourClipboard remembers what this process last put on the clipboard; while
// the clipboard is still ours (IsLocal) pasting uses it directly.
var ourClipboard struct {
	paths []string
	cut   bool
}

func fileURI(path string) string {
	return (&url.URL{Scheme: "file", Path: path}).String()
}

// clipboardPayloads builds the three representations of paths.
func clipboardPayloads(paths []string, cut bool) map[string]string {
	uris := make([]string, len(paths))
	for i, p := range paths {
		uris[i] = fileURI(p)
	}
	op := "copy"
	if cut {
		op = "cut"
	}
	return map[string]string{
		mimeGnomeFiles: op + "\n" + strings.Join(uris, "\n"),
		mimeURIList:    strings.Join(uris, "\r\n") + "\r\n",
		mimeText:       strings.Join(paths, "\n"),
	}
}

// parseClipboardFiles parses gnome-copied-files or uri-list data into local
// paths. cut is only ever true for gnome-copied-files.
func parseClipboardFiles(mime, data string) (paths []string, cut bool) {
	lines := strings.Split(strings.ReplaceAll(data, "\r\n", "\n"), "\n")
	if mime == mimeGnomeFiles && len(lines) > 0 {
		cut = strings.TrimSpace(lines[0]) == "cut"
		lines = lines[1:]
	}
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		u, err := url.Parse(l)
		if err != nil || u.Scheme != "file" || u.Path == "" || (u.Host != "" && u.Host != "localhost") {
			continue // only local files can be pasted
		}
		paths = append(paths, u.Path)
	}
	return paths, cut
}

// setClipboardFiles puts paths on the system clipboard.
func setClipboardFiles(paths []string, cut bool) {
	ourClipboard.paths = append([]string(nil), paths...)
	ourClipboard.cut = cut

	d := gdk.DisplayGetDefault()
	if d == nil {
		return
	}
	payloads := clipboardPayloads(paths, cut)
	var providers []uintptr
	for _, mime := range []string{mimeGnomeFiles, mimeURIList, mimeText} {
		data := []byte(payloads[mime])
		b := glib.NewBytes(data, uint(len(data)))
		providers = append(providers, gdk.NewContentProviderForBytes(mime, b).GoPointer())
		b.Unref()
	}
	union := gdk.NewContentProviderUnion(uintptr(unsafe.Pointer(&providers[0])), uint(len(providers)))
	runtime.KeepAlive(providers)
	d.GetClipboard().SetContent(union)
	union.Unref()
}

// clearClipboardFiles empties the clipboard after a cut has been pasted, so
// the moved files can't be "pasted" again.
func clearClipboardFiles() {
	ourClipboard.paths = nil
	d := gdk.DisplayGetDefault()
	if d == nil {
		return
	}
	clip := d.GetClipboard()
	if clip.IsLocal() {
		clip.SetContent(nil)
	}
}

// Reading the clipboard of another program is asynchronous; there is only
// ever one read in flight, and one shared C callback for it.
var (
	clipReadDone func(paths []string, cut bool, err error)
	clipReadMime string

	clipReadCallback gio.AsyncReadyCallback = func(_, res, _ uintptr) {
		done := clipReadDone
		mime := clipReadMime
		clipReadDone = nil
		d := gdk.DisplayGetDefault()
		if d == nil {
			if done != nil {
				done(nil, false, errors.New("no display"))
			}
			return
		}
		clip := d.GetClipboard()
		var outMime string
		stream, err := clip.ReadFinish(&gio.AsyncResultBase{Ptr: res}, &outMime)
		if err != nil || stream == nil {
			if done != nil {
				done(nil, false, err)
			}
			return
		}
		// The data comes from another process through a pipe, so reading
		// it off the main thread can't deadlock.
		go func() {
			data, err := readStream(stream)
			var paths []string
			var cut bool
			if err == nil {
				paths, cut = parseClipboardFiles(mime, string(data))
			}
			if done != nil {
				runOnMain(func() { done(paths, cut, err) })
			}
		}()
	}
)

// readClipboardFiles gets the files on the clipboard and calls done on the
// main thread.
func readClipboardFiles(done func(paths []string, cut bool, err error)) {
	d := gdk.DisplayGetDefault()
	if d == nil {
		done(nil, false, errors.New("no display"))
		return
	}
	clip := d.GetClipboard()
	if clip.IsLocal() {
		done(append([]string(nil), ourClipboard.paths...), ourClipboard.cut, nil)
		return
	}
	if clipReadDone != nil {
		done(nil, false, fmt.Errorf("already reading the clipboard"))
		return
	}
	formats := clip.GetFormats()
	switch {
	case formats.ContainMimeType(mimeGnomeFiles):
		clipReadMime = mimeGnomeFiles
	case formats.ContainMimeType(mimeURIList):
		clipReadMime = mimeURIList
	default:
		done(nil, false, nil)
		return
	}
	clipReadDone = done
	clip.ReadAsync([]string{clipReadMime}, 0, nil, &clipReadCallback, 0)
}

const maxClipboardBytes = 16 << 20 // 16 MiB

// readStream reads a GInputStream to the end (up to maxClipboardBytes) and closes it.
func readStream(stream *gio.InputStream) ([]byte, error) {
	if stream == nil {
		return nil, errors.New("nil clipboard stream")
	}
	defer stream.Unref()
	defer stream.Close(nil)
	var out []byte
	for {
		b, err := stream.ReadBytes(64*1024, nil)
		if err != nil {
			return out, err
		}
		if b == nil {
			return out, nil
		}
		var n uint
		ptr := b.GetData(&n)
		if n == 0 {
			b.Unref()
			return out, nil
		}
		if uint64(len(out))+uint64(n) > maxClipboardBytes {
			b.Unref()
			return nil, fmt.Errorf("clipboard data exceeds %d bytes", maxClipboardBytes)
		}
		out = append(out, cBytes(ptr, n)...)
		b.Unref()
	}
}

// cBytes views n bytes of C memory at ptr (copy before freeing it).
func cBytes(ptr uintptr, n uint) []byte {
	// go through a pointer variable so vet doesn't flag the uintptr cast
	p := *(*unsafe.Pointer)(unsafe.Pointer(&ptr))
	return unsafe.Slice((*byte)(p), n)
}

// gioErrorNotSupported is G_IO_ERROR_NOT_SUPPORTED, e.g. for trashing on
// /tmp or other "system internal" mounts.
const gioErrorNotSupported = 15

// gioTrash moves path to the freedesktop trash (handling trash folders on
// other filesystems too). Safe to call off the main thread.
func gioTrash(path string) error {
	f := gio.FileNewForPath(path)
	defer (&gobject.Object{Ptr: f.GoPointer()}).Unref()
	if _, err := f.Trash(nil); err != nil {
		var gerr *glib.Error
		if errors.As(err, &gerr) {
			msg := gerr.MessageGo()
			if gerr.Code == gioErrorNotSupported {
				msg = "can't move to trash here (" + msg + "); Shift+Delete deletes permanently"
			}
			return errors.New(msg)
		}
		return err
	}
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("still exists after moving to trash")
	}
	return nil
}
