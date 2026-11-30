package main

import (
	"codeberg.org/puregotk/puregotk/v4/gdk"
	"codeberg.org/puregotk/puregotk/v4/gtk"
)

// dialogButton is one button of a dialog. style is an optional CSS class
// ("suggested-action", "destructive-action").
type dialogButton struct {
	label, style string
}

// dialog is a small modal question window. There is only one per process,
// reused for every question, so its signal handlers are created once.
type dialog struct {
	win     *gtk.Window
	title   *gtk.Label
	body    *gtk.Label
	check   *gtk.CheckButton
	buttons []*gtk.Button
	styles  []string

	// onChoice gets the index of the clicked button (-1 if the dialog was
	// dismissed) and whether the check box was ticked.
	onChoice func(choice int, checked bool)
}

const maxDialogButtons = 4

var theDialog *dialog

var (
	dialogClicked = func(b gtk.Button) {
		d := theDialog
		for i, btn := range d.buttons {
			if btn.GoPointer() == b.GoPointer() {
				d.finish(i)
				return
			}
		}
	}
	dialogCloseRequest = func(gtk.Window) bool {
		theDialog.finish(-1)
		return true // finish hides it; don't destroy the reusable window
	}
	dialogKey = func(_ gtk.EventControllerKey, keyval, _ uint32, _ gdk.ModifierType) bool {
		if int32(keyval) == gdk.KEY_Escape {
			theDialog.finish(-1)
			return true
		}
		return false
	}
)

func getDialog() *dialog {
	if theDialog != nil {
		return theDialog
	}
	d := &dialog{}
	d.win = gtk.NewWindow()
	d.win.SetModal(true)
	d.win.SetResizable(false)
	d.win.SetTitle("foonfiles")
	d.win.ConnectCloseRequest(&dialogCloseRequest)

	box := gtk.NewBox(gtk.OrientationVerticalValue, 12)
	box.SetMarginTop(18)
	box.SetMarginBottom(18)
	box.SetMarginStart(20)
	box.SetMarginEnd(20)

	d.title = gtk.NewLabel("")
	d.title.AddCssClass("title-4")
	d.title.SetXalign(0)
	d.title.SetWrap(true)
	d.title.SetMaxWidthChars(50)
	box.Append(&d.title.Widget)

	d.body = gtk.NewLabel("")
	d.body.SetXalign(0)
	d.body.SetWrap(true)
	d.body.SetMaxWidthChars(50)
	box.Append(&d.body.Widget)

	d.check = gtk.NewCheckButtonWithLabel("")
	box.Append(&d.check.Widget)

	row := gtk.NewBox(gtk.OrientationHorizontalValue, 8)
	row.SetHalign(gtk.AlignEndValue)
	row.SetMarginTop(6)
	for i := 0; i < maxDialogButtons; i++ {
		b := gtk.NewButtonWithLabel("")
		b.ConnectClicked(&dialogClicked)
		row.Append(&b.Widget)
		d.buttons = append(d.buttons, b)
	}
	d.styles = make([]string, maxDialogButtons)
	box.Append(&row.Widget)
	d.win.SetChild(&box.Widget)

	keys := gtk.NewEventControllerKey()
	keys.ConnectKeyPressed(&dialogKey)
	d.win.AddController(&keys.EventController)

	theDialog = d
	return d
}

// showDialog asks a question. checkLabel == "" hides the check box. The
// button marked def gets the keyboard focus. onChoice is called once, on
// the main thread.
func showDialog(parent *gtk.Window, title, body, checkLabel string, buttons []dialogButton, def int, onChoice func(choice int, checked bool)) {
	d := getDialog()
	if d.onChoice != nil {
		// a question is already open; answer it as dismissed first
		d.finish(-1)
	}
	d.onChoice = onChoice
	d.win.SetTransientFor(parent)
	d.title.SetText(title)
	d.body.SetText(body)
	d.body.SetVisible(body != "")
	d.check.SetLabel(checkLabel)
	d.check.SetActive(false)
	d.check.SetVisible(checkLabel != "")
	for i, b := range d.buttons {
		if d.styles[i] != "" {
			b.RemoveCssClass(d.styles[i])
			d.styles[i] = ""
		}
		if i >= len(buttons) {
			b.SetVisible(false)
			continue
		}
		b.SetLabel(buttons[i].label)
		b.SetVisible(true)
		if buttons[i].style != "" {
			b.AddCssClass(buttons[i].style)
			d.styles[i] = buttons[i].style
		}
	}
	d.win.Present()
	if def >= 0 && def < len(buttons) {
		d.buttons[def].GrabFocus()
	}
}

func (d *dialog) finish(choice int) {
	cb := d.onChoice
	d.onChoice = nil
	checked := d.check.GetActive()
	d.win.SetVisible(false)
	if cb != nil {
		cb(choice, checked)
	}
}
