# foonfiles

A tiny file manager for Hyprland (Wayland), written in Go with GTK4 via
[puregotk](https://codeberg.org/puregotk/puregotk) — no cgo, so it builds in
seconds and needs no C toolchain.

It has two modes:

| Mode | Invocation | Behaviour |
|---|---|---|
| Normal | `foonfiles [dir]` | A regular window (Hyprland tiles it like any other). Lists the files of `dir` (default: your home folder) with name, size and modification date. No title bar. Double-click or `Enter` opens a folder or file (`xdg-open`); see keys below. |
| Launcher | `foonfiles --launcher` | A floating window on the **overlay layer** (via gtk4-layer-shell) with exclusive keyboard focus. A search box on top filters files and folders under your home folder live as you type; `Enter` opens the highlighted result (files with their default app, folders in a foonfiles window — an already open one if there is one), `↑`/`↓` move the selection, `Esc` closes. |

## Build

Building needs only Go and make:

```
make            # build ./foonfiles
make install    # install to ~/.local/bin (override with PREFIX=… or BINDIR=…)
make uninstall
make test
```

`make` builds with `CGO_ENABLED=0`; a plain `CGO_ENABLED=0 go build -o foonfiles .`
works too.

At runtime GTK 4 and gtk4-layer-shell are loaded dynamically, so they must be
installed (Arch: `gtk4 gtk4-layer-shell`; Debian/Ubuntu: `libgtk-4-1
libgtk4-layer-shell0`). If gtk4-layer-shell lives somewhere unusual, point
`FOONFILES_LAYER_SHELL_LIB` at the `.so` file.

Optional tools extend file previews and archive support when installed:
`pdftoppm`/`pdfinfo` (poppler) for PDF previews,
`ffmpegthumbnailer`/`ffmpeg`/`ffprobe` for video thumbnails and audio metadata
or cover art, and `bsdtar` or `7z` for `.tar.xz`/`.tar.zst`/`.7z`/`.rar`
archives (`.zip`, `.tar`, `.tar.gz`, and `.tar.bz2` are handled natively in Go).

## Keys (normal mode)

| Key | Action |
|---|---|
| `Enter` / double-click | open folder, browse inside archive (read-only), or open file |
| `Ctrl+E` | extract selected archive(s) here (unwraps a single top-level folder, otherwise creates a folder named after the archive) |
| `Backspace`, `Alt+↑` | parent folder |
| `Alt+←` | back |
| `Ctrl+L` / click path bar | edit path (`Enter` to go, `Esc` to cancel) |
| `Ctrl`/`Shift`+click, `Shift+↑/↓`, `Ctrl+A` | select several entries (or drag a rubber band) |
| `Ctrl+C` / `Ctrl+X` / `Ctrl+V` | copy / cut / paste files |
| `F2` | rename (inline) |
| `Ctrl+Shift+N` | new folder |
| `Delete` | move to trash |
| `Shift+Delete` | delete permanently (asks first) |
| `Ctrl+H` | show/hide hidden files |
| `Ctrl+P` | show/hide file preview (side pane when wide, floating box when narrow; remembered across restarts). Supports images, text & source code, PDFs, videos, audio (tags & cover art), archives, folders, and a generic file info card. |
| right-click, `Menu`, `Shift+F10` | context menu with all of the above |
| `Ctrl+W` | close window |

Copies and moves run in the background with progress (and Cancel) in a status
line at the bottom. When a pasted item already exists you're asked whether to
replace it (for folders: merge), keep both (`name (2).ext`) or skip, optionally
for all remaining conflicts. Pasting a copy into its own folder makes
`name (2)` without asking.

The clipboard uses the same formats as other file managers
(`x-special/gnome-copied-files`, `text/uri-list`, plus plain paths), so files
can be copied between foonfiles and other apps. Files and folders can also be
dragged out to other apps (offering `text/uri-list` and plain paths) and
dragged into a foonfiles window or onto a folder row (copying by default, or
moving when dragged onto a folder row within the same window; hold `Ctrl` to
copy instead). Trash is the standard freedesktop trash; on mounts without one
(e.g. `/tmp`) use `Shift+Delete`.

## Hyprland configuration

Key bindings, Lua config (Hyprland 0.57+):

```lua
hl.bind("SUPER + E", hl.dsp.exec_cmd("foonfiles"))
hl.bind("SUPER + Space", hl.dsp.exec_cmd("foonfiles --launcher"))
```

or in an older `hyprland.conf`:

```
bind = $mainMod, E, exec, foonfiles
bind = $mainMod, Space, exec, foonfiles --launcher
```

The launcher's panel is translucent and asks the compositor to blur what's
behind it itself (CSS `backdrop-filter`, which GTK 4.24+ sends through the
`ext-background-effect` Wayland protocol), so no layer rule is needed. A
layer rule's `blur` has no effect on it: Hyprland ignores that rule for
surfaces that use the protocol. Other layer rules (animations, `dim_around`, …)
work as usual; the layer-shell namespace is `foonfiles-launcher`, and Hyprland
matches the whole name.

The panel's look can be changed in `~/.config/foonfiles/launcher.css`, which is
loaded on top of the built-in style, e.g.:

```css
.launcher-frame {
	background-color: rgba(24, 24, 28, 0.80);
	backdrop-filter: none; /* no blur */
}
```

## Configuration

The launcher reads two files from `~/.config/foonfiles/` (or
`$XDG_CONFIG_HOME/foonfiles/`), creating them with defaults on first run:

`config`: `key = value` lines.

| Setting | Default | Meaning |
|---|---|---|
| `root = <dir>` | `~` | A folder to index; repeat the line for several. |
| `hidden = true\|false` | `false` | Index names starting with `.`. |
| `gitignore = true\|false` | `true` | Skip what `.gitignore` files in indexed folders ignore (e.g. Composer-installed plugins, build output). |

`ignore`: extra exclusions in `.gitignore` syntax, relative to each root
(`name` matches at any depth, `/path` only directly under a root, a trailing
`/` matches only folders, `!pattern` re-includes). It starts out with
`node_modules/`, `vendor/`, `target/`, `/go/pkg/` and similar.

Changes apply the next time the launcher opens.

## Notes

- The launcher is single-instance: running `--launcher` while one is open just
  re-focuses it.
- All normal-mode windows share one process. `foonfiles [dir]` always opens a
  new window; `foonfiles --reuse-window dir` shows `dir` in the most recently
  focused window instead (or opens one if none is running). The launcher uses
  the latter for folders.
- gtk4-layer-shell must be loaded before GTK's Wayland library, which puregotk
  loads at startup, so `--launcher` re-executes itself once with the library in
  `LD_PRELOAD`.
- The launcher builds an in-memory index when it opens; see *Configuration*.
- Search is case-insensitive. Space-separated words must all appear somewhere
  in the path, in any order (`foon main` finds `foonfiles/main.go`). Results are
  ranked by how well the best word matches the name (exact, then prefix, then
  substring, then path-only), then by how often and recently you opened them
  from the launcher, then by depth.
- What you open from the launcher is remembered in
  `~/.local/state/foonfiles/history` (or `$XDG_STATE_HOME/foonfiles/history`,
  at most 500 entries). With an empty search box the launcher lists these,
  most-used first. Delete the file to reset it. - Opening files/dirs goes through `xdg-open`.
