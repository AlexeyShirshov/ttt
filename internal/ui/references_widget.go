package ui

import (
	"fmt"
	"path/filepath"

	"github.com/eugenioenko/ttt/internal/i18n"
	"github.com/eugenioenko/ttt/internal/icons"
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
	Items       []ReferenceItem
	selected    int
	scrollTop   int
	viewH       int
	scrollbar   Scrollbar
	local       bool
	sourceLabel string
	OnNavigate  func(file string, line, col int)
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

// SetLocalPreview marks the items as a local preview (index/ripgrep)
// awaiting the authoritative server reply; the panel shows a header
// row naming it until the server list replaces these.
func (r *ReferencesWidget) SetLocalPreview(local bool) {
	r.local = local
}

// IsLocalPreview reports whether the shown items are a local preview.
func (r *ReferencesWidget) IsLocalPreview() bool {
	return r.local
}

// SetServerLabel marks the items as authoritative server results with a
// provenance label (e.g. "C# — server results") shown in the header row
// instead of the local-preview mark.
func (r *ReferencesWidget) SetServerLabel(label string) {
	r.sourceLabel = label
}

// SourceLabel returns the server provenance label, or "".
func (r *ReferencesWidget) SourceLabel() string {
	return r.sourceLabel
}

func (r *ReferencesWidget) headerRows() int {
	if len(r.Items) > 0 && (r.local || r.sourceLabel != "") {
		return 1
	}
	return 0
}

func (r *ReferencesWidget) listHeight() int {
	h := r.viewH - r.headerRows()
	if h < 1 {
		return 1
	}
	return h
}

func (r *ReferencesWidget) Render(surface Surface) {
	w, h := surface.Size()
	r.viewH = h

	if len(r.Items) == 0 {
		msg := i18n.Text("references.noReferences")
		surface.DrawText(1, 0, msg, w, term.StyleMuted)
		return
	}

	listH := r.listHeight()
	if r.headerRows() > 0 {
		if r.local {
			surface.DrawText(1, 0, string(icons.Rune(icons.Grep))+" "+i18n.Text("references.localPreview"), w, term.StyleMuted)
		} else {
			surface.DrawText(1, 0, r.sourceLabel, w, term.StyleMuted)
		}
	}

	if r.scrollTop > r.selected {
		r.scrollTop = r.selected
	}
	if r.selected >= r.scrollTop+listH {
		r.scrollTop = r.selected - listH + 1
	}
	if maxTop := max(0, len(r.Items)-listH); r.scrollTop > maxTop {
		r.scrollTop = maxTop
	}

	for y := r.headerRows(); y < h; y++ {
		idx := r.scrollTop + (y - r.headerRows())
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

	if len(r.Items) > listH {
		rect := r.GetRect()
		r.scrollbar.X = rect.X + w - 1
		r.scrollbar.Y = rect.Y + r.headerRows()
		r.scrollbar.Height = listH
		r.scrollbar.TotalItems = len(r.Items)
		r.scrollbar.TopItem = r.scrollTop
		r.scrollbar.Render(surface, w-1, r.headerRows())
	} else {
		r.scrollbar.X, r.scrollbar.Y, r.scrollbar.Height = -1, -1, 0
		r.scrollbar.TotalItems = len(r.Items)
		r.scrollbar.TopItem = r.scrollTop
		r.scrollbar.dragging = false
	}
}

func (r *ReferencesWidget) OwnsPointerCapture() bool {
	return r.scrollbar.IsDragging()
}

func (r *ReferencesWidget) CancelPointerCapture() bool {
	if !r.scrollbar.dragging {
		return false
	}
	r.scrollbar.dragging = false
	r.scrollbar.onMark = false
	return true
}

func (r *ReferencesWidget) InvalidatePointerInteraction() bool {
	return r.CancelPointerCapture()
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
			if r.scrollbar.IsDragging() {
				return EventCaptured
			}
			return EventConsumed
		}
		if r.scrollbar.IsDragging() {
			return EventCaptured
		}
		btn := tev.Buttons()
		_, my := tev.Position()
		rect := r.GetRect()
		row := my - rect.Y - r.headerRows()
		if row < 0 {
			return EventIgnored
		}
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
		return r.listHeight()
	}
	return 10
}

// keepSelectedVisible pulls the selection back into the viewport after
// the scrollbar moved the top item.
func (r *ReferencesWidget) keepSelectedVisible() {
	if r.viewH <= 0 || len(r.Items) == 0 {
		return
	}
	listH := r.listHeight()
	if r.selected < r.scrollTop {
		r.selected = r.scrollTop
	}
	if r.selected >= r.scrollTop+listH {
		r.selected = r.scrollTop + listH - 1
	}
	r.selected = min(max(r.selected, 0), len(r.Items)-1)
}
