package ui

import (
	"fmt"
	"path/filepath"

	"github.com/eugenioenko/ttt/internal/i18n"
	"github.com/eugenioenko/ttt/internal/term"
	"github.com/gdamore/tcell/v3"
)

type ReferenceItem struct {
	File string
	Line int
	Col  int
	Text string
}

type ReferencesWidget struct {
	BaseWidget
	Items      []ReferenceItem
	selected   int
	scrollTop  int
	viewH      int
	scrollbar  Scrollbar
	OnNavigate func(file string, line, col int)
}

func NewReferencesWidget() *ReferencesWidget {
	return &ReferencesWidget{}
}

func (r *ReferencesWidget) Focusable() bool { return true }

func (r *ReferencesWidget) SetItems(items []ReferenceItem) {
	r.Items = items
	r.selected = 0
	r.scrollTop = 0
}

func (r *ReferencesWidget) Render(surface Surface) {
	w, h := surface.Size()
	r.viewH = h

	if len(r.Items) == 0 {
		msg := i18n.Text("references.noReferences")
		surface.DrawText(1, 0, msg, w, term.StyleMuted)
		return
	}

	if r.scrollTop > r.selected {
		r.scrollTop = r.selected
	}
	if r.selected >= r.scrollTop+h {
		r.scrollTop = r.selected - h + 1
	}
	if maxTop := max(0, len(r.Items)-h); r.scrollTop > maxTop {
		r.scrollTop = maxTop
	}

	for y := 0; y < h; y++ {
		idx := r.scrollTop + y
		if idx >= len(r.Items) {
			break
		}
		item := r.Items[idx]

		style := term.StyleDefault
		if idx == r.selected {
			style = term.StyleSidebarSelected
		}

		for x := 0; x < w; x++ {
			surface.SetCell(x, y, term.Cell{Ch: ' ', Style: style})
		}

		x := 1

		loc := fmt.Sprintf("%s:%d:%d", filepath.Base(item.File), item.Line+1, item.Col+1)
		x = surface.DrawText(x, y, loc, w, style) + 1

		textStyle := style
		if idx != r.selected {
			textStyle = term.StyleMuted
		}
		if x < w-1 {
			surface.DrawText(x, y, item.Text, w-1, textStyle)
		}
	}

	if len(r.Items) > h {
		rect := r.GetRect()
		r.scrollbar.X = rect.X + w - 1
		r.scrollbar.Y = rect.Y
		r.scrollbar.Height = h
		r.scrollbar.TotalItems = len(r.Items)
		r.scrollbar.TopItem = r.scrollTop
		r.scrollbar.Render(surface, w-1, 0)
	}
}

func (r *ReferencesWidget) HandleEvent(ev tcell.Event) EventResult {
	switch tev := ev.(type) {
	case *tcell.EventKey:
		switch tev.Key() {
		case tcell.KeyUp:
			if r.selected > 0 {
				r.selected--
			}
			return EventConsumed
		case tcell.KeyDown:
			if r.selected < len(r.Items)-1 {
				r.selected++
			}
			return EventConsumed
		case tcell.KeyPgUp:
			r.selected = max(0, r.selected-r.pageSize())
			return EventConsumed
		case tcell.KeyPgDn:
			r.selected = min(max(0, len(r.Items)-1), r.selected+r.pageSize())
			return EventConsumed
		case tcell.KeyHome:
			r.selected = 0
			return EventConsumed
		case tcell.KeyEnd:
			r.selected = max(0, len(r.Items)-1)
			return EventConsumed
		case tcell.KeyEnter:
			if r.selected < len(r.Items) && r.OnNavigate != nil {
				item := r.Items[r.selected]
				r.OnNavigate(item.File, item.Line, item.Col)
			}
			return EventConsumed
		}
	case *tcell.EventMouse:
		if newTop, consumed := r.scrollbar.HandleEvent(ev); consumed {
			r.scrollTop = newTop
			r.keepSelectedVisible()
			return EventConsumed
		}
		if r.scrollbar.IsDragging() {
			return EventConsumed
		}
		btn := tev.Buttons()
		_, my := tev.Position()
		rect := r.GetRect()
		row := my - rect.Y
		idx := r.scrollTop + row
		if btn&tcell.Button1 != 0 && idx >= 0 && idx < len(r.Items) {
			r.selected = idx
			if r.OnNavigate != nil {
				item := r.Items[r.selected]
				r.OnNavigate(item.File, item.Line, item.Col)
			}
			return EventConsumed
		}
		if btn&tcell.WheelUp != 0 {
			if r.selected > 0 {
				r.selected--
			}
			return EventConsumed
		}
		if btn&tcell.WheelDown != 0 {
			if r.selected < len(r.Items)-1 {
				r.selected++
			}
			return EventConsumed
		}
	}
	return EventIgnored
}

func (r *ReferencesWidget) pageSize() int {
	if r.viewH > 0 {
		return r.viewH
	}
	return 10
}

// keepSelectedVisible pulls the selection back into the viewport after
// the scrollbar moved the top item.
func (r *ReferencesWidget) keepSelectedVisible() {
	if r.viewH <= 0 || len(r.Items) == 0 {
		return
	}
	if r.selected < r.scrollTop {
		r.selected = r.scrollTop
	}
	if r.selected >= r.scrollTop+r.viewH {
		r.selected = r.scrollTop + r.viewH - 1
	}
	r.selected = min(max(r.selected, 0), len(r.Items)-1)
}
