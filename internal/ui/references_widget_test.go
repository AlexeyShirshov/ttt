package ui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/eugenioenko/ttt/internal/i18n"
	"github.com/eugenioenko/ttt/internal/term"

	"github.com/gdamore/tcell/v3"
)

func TestReferencesWidgetEmptyStateDrawTextWidth(t *testing.T) {
	t.Cleanup(func() { i18n.SetCatalog(nil) })

	wideCatalog := `{"references.noReferences":"界a"}`
	for _, tc := range []struct {
		name    string
		catalog string
		width   int
		want    string
	}{
		{"wide glyph advances two columns", wideCatalog, 4, ".界.a."},
		{"wide glyph clips at the right edge", wideCatalog, 2, ". ..."},
		{"ASCII keeps inset and layout", `{"references.noReferences":"abc"}`, 4, ".abc."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog, err := i18n.ParseCatalog([]byte(tc.catalog), nil)
			if err != nil {
				t.Fatal(err)
			}
			i18n.SetCatalog(catalog)

			grid := makeGrid(5, 1)
			NewReferencesWidget().Render(NewRenderSurface(grid, Rect{W: tc.width, H: 1}))

			for x, ch := range []rune(tc.want) {
				if cell := grid[0][x]; cell.Ch != ch {
					t.Errorf("column %d = %q, want %q", x, cell.Ch, ch)
				} else if ch != '.' && cell.Style != term.StyleMuted {
					t.Errorf("column %d style = %v, want term.StyleMuted", x, cell.Style)
				}
			}
		})
	}
}

// A local preview shows a marked header row above the items, and
// clicks are offset by it.
func TestReferencesWidgetLocalPreviewHeader(t *testing.T) {
	r := NewReferencesWidget()
	r.SetItems([]ReferenceItem{
		{File: "/work/A.cs", Line: 0, Col: 0, Text: "first"},
		{File: "/work/B.cs", Line: 1, Col: 0, Text: "second"},
	})
	r.SetLocalPreview(true)
	if !r.IsLocalPreview() {
		t.Fatal("IsLocalPreview = false after SetLocalPreview(true)")
	}

	grid := makeGrid(40, 6)
	r.Render(NewRenderSurface(grid, Rect{W: 40, H: 6}))
	text := gridText(grid)
	if !strings.Contains(text, "Local preview") {
		t.Fatalf("header row missing local-preview mark:\n%s", text)
	}
	if !strings.Contains(text, "A.cs:1:1") {
		t.Fatalf("first item not rendered below the header:\n%s", text)
	}

	var navigated string
	r.OnNavigate = func(file string, line, col int) { navigated = file }
	// Rect is unset in this render-only setup (origin 0,0): row 1 is the
	// first item under the header.
	r.HandleEvent(tcell.NewEventMouse(2, 1, tcell.Button1, tcell.ModNone))
	if navigated != "/work/A.cs" {
		t.Fatalf("click under header navigated to %q, want A.cs", navigated)
	}

	r.SetLocalPreview(false)
	grid = makeGrid(40, 6)
	r.Render(NewRenderSurface(grid, Rect{W: 40, H: 6}))
	if strings.Contains(gridText(grid), "Local preview") {
		t.Fatal("header still shown after the server list replaced the preview")
	}

	r.SetServerLabel("C# — server results")
	grid = makeGrid(40, 6)
	r.Render(NewRenderSurface(grid, Rect{W: 40, H: 6}))
	if text := gridText(grid); !strings.Contains(text, "C# — server results") {
		t.Fatalf("server header row missing provenance label:\n%s", text)
	}
}

// Long lists get a scrollbar, and PgUp/PgDn/Home/End plus the mouse wheel
// move the selection by page/row.
func TestReferencesWidgetPagingKeysAndScrollbar(t *testing.T) {
	r := NewReferencesWidget()
	items := make([]ReferenceItem, 30)
	for i := range items {
		items[i] = ReferenceItem{File: fmt.Sprintf("f%d.cs", i), Line: i}
	}
	r.SetItems(items)

	grid := makeGrid(40, 10)
	r.Render(NewRenderSurface(grid, Rect{W: 40, H: 10}))
	if cell := grid[0][39]; cell.Ch != '█' {
		t.Fatalf("scrollbar thumb cell = %q, want a block glyph", cell.Ch)
	}

	key := func(k tcell.Key) {
		t.Helper()
		if got := r.HandleEvent(tcell.NewEventKey(k, "", tcell.ModNone)); got != EventConsumed {
			t.Fatalf("key %v not consumed", k)
		}
	}
	key(tcell.KeyPgDn)
	if r.selected != 10 {
		t.Fatalf("after PgDn selected = %d, want one page (10)", r.selected)
	}
	key(tcell.KeyEnd)
	if r.selected != 29 {
		t.Fatalf("after End selected = %d, want last (29)", r.selected)
	}
	key(tcell.KeyPgUp)
	if r.selected != 19 {
		t.Fatalf("after PgUp selected = %d, want 19", r.selected)
	}
	key(tcell.KeyHome)
	if r.selected != 0 {
		t.Fatalf("after Home selected = %d, want 0", r.selected)
	}

	r.HandleEvent(tcell.NewEventMouse(1, 1, tcell.WheelDown, tcell.ModNone))
	if r.selected != 1 {
		t.Fatalf("after wheel down selected = %d, want 1", r.selected)
	}
}
