package ui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/eugenioenko/ttt/internal/icons"
	"github.com/eugenioenko/ttt/internal/widgets"

	"github.com/gdamore/tcell/v3"
)

func TestSymbolPaletteQueriesOnTypingAndLocksMode(t *testing.T) {
	p := NewSymbolDialogWidget()
	if p.mode != paletteSymbolMode {
		t.Fatalf("mode = %v, want paletteSymbolMode", p.mode)
	}
	if p.Input.Config.Placeholder == "" {
		t.Fatal("symbol palette input has no hint placeholder")
	}
	var queries []string
	p.OnSymbolQuery = func(query string) { queries = append(queries, query) }
	for _, text := range []string{"Foo", ">comm", ":12", "?help"} {
		p.Input.SetText(text)
		if p.mode != paletteSymbolMode {
			t.Fatalf("typing %q switched mode to %v, want locked symbol mode", text, p.mode)
		}
	}
	want := []string{"Foo", ">comm", ":12", "?help"}
	if len(queries) != len(want) {
		t.Fatalf("queries = %q, want %q", queries, want)
	}
	for i := range want {
		if queries[i] != want[i] {
			t.Fatalf("queries = %q, want %q", queries, want)
		}
	}
}

// Hovering a row whose path detail was truncated shows the full detail
// in a tooltip anchored at the mouse.
func TestSymbolPaletteHoverTooltipShowsTruncatedPath(t *testing.T) {
	p := NewSymbolDialogWidget()
	longDetail := "very/long/path/to/some/deeply/nested/project/module/DataContext/IDataContext.cs:16"
	p.SetSymbols([]PaletteItem{{ID: "0", Label: "IDataContext", Detail: longDetail}})

	grid := makeGrid(160, 40)
	p.Render(NewRenderSurface(grid, Rect{W: 160, H: 40}))
	if strings.Contains(gridText(grid), longDetail) {
		t.Fatal("setup: the long detail fits the row, want it truncated")
	}

	p.HandleEvent(tcell.NewEventMouse(p.boxX+4, p.boxY+3, tcell.ButtonNone, tcell.ModNone))
	if !p.hoverRow || p.hoverIdx != 0 {
		t.Fatalf("hoverRow=%v hoverIdx=%d, want the first row tracked", p.hoverRow, p.hoverIdx)
	}

	grid = makeGrid(160, 40)
	p.Render(NewRenderSurface(grid, Rect{W: 160, H: 40}))
	if text := gridText(grid); !strings.Contains(text, longDetail) {
		t.Fatalf("tooltip did not show the full detail:\n%s", text)
	}
}

// The symbol palette uses the wide/tall layout (like the implementations
// popup): 90 columns and up to 18 visible rows on a large screen.
func TestSymbolPaletteLayoutIsWideAndTall(t *testing.T) {
	p := NewSymbolDialogWidget()
	items := make([]PaletteItem, 30)
	for i := range items {
		items[i] = PaletteItem{ID: fmt.Sprint(i), Label: fmt.Sprintf("S%02d", i)}
	}
	p.SetSymbols(items)
	layout := p.calculateLayout(160, 50)
	if layout.boxW != 90 {
		t.Fatalf("boxW = %d, want 90", layout.boxW)
	}
	if layout.visibleItems != 18 {
		t.Fatalf("visibleItems = %d, want 18", layout.visibleItems)
	}
}

// Symbol rows show the kind icon before the label.
func TestSymbolPaletteRowShowsKindIcon(t *testing.T) {
	p := NewSymbolDialogWidget()
	p.SetSymbols([]PaletteItem{{ID: "0", Label: "Widget", Detail: "Widget.cs:1", Icon: icons.Class}})
	grid := makeGrid(160, 40)
	p.Render(NewRenderSurface(grid, Rect{W: 160, H: 40}))
	if text := gridText(grid); !strings.Contains(text, "◆ Widget") {
		t.Fatalf("row does not show the class icon before the label:\n%s", text)
	}
}

// The provenance marker renders at the right end of the input row.
func TestSymbolPaletteSourceMarker(t *testing.T) {
	p := NewSymbolDialogWidget()
	p.SetSymbols([]PaletteItem{{ID: "0", Label: "Widget", Detail: "Widget.cs:1"}})
	p.SetSymbolSource(string(icons.Rune(icons.Grep)))

	grid := makeGrid(160, 40)
	p.Render(NewRenderSurface(grid, Rect{W: 160, H: 40}))
	if text := gridText(grid); !strings.Contains(text, "⌕") {
		t.Fatalf("source marker not rendered:\n%s", text)
	}

	p.SetSymbolSource("C#")
	grid = makeGrid(160, 40)
	p.Render(NewRenderSurface(grid, Rect{W: 160, H: 40}))
	if text := gridText(grid); !strings.Contains(text, "C#") {
		t.Fatalf("server source marker not rendered:\n%s", text)
	}
}

func TestSymbolPaletteLoadingRowAndActivation(t *testing.T) {
	p := NewSymbolDialogWidget()
	p.SetSymbolsLoading(true)
	if p.loadingSince.IsZero() {
		t.Fatal("loading start time was not recorded for the spinner/elapsed row")
	}
	if p.calculateLayout(80, 24).visibleItems < 1 {
		t.Fatal("loading state has no row to show progress in")
	}
	var selected string
	p.OnSymbolSelect = func(id string) { selected = id }
	p.SetSymbols([]PaletteItem{
		{ID: "0", Label: "Target", Detail: "pkg · target.go:3"},
		{ID: "1", Label: "Other", Detail: "other.go:1"},
	})
	if p.symbolsLoading {
		t.Fatal("SetSymbols did not clear the loading state")
	}
	if !p.loadingSince.IsZero() {
		t.Fatal("SetSymbols did not clear the loading clock")
	}
	if len(p.Items) != 2 || p.Items[0].Label != "Target" {
		t.Fatalf("items = %+v, want server order preserved", p.Items)
	}
	p.HandleEvent(tcell.NewEventKey(tcell.KeyDown, "", 0))
	p.HandleEvent(tcell.NewEventKey(tcell.KeyEnter, "", 0))
	if selected != "1" {
		t.Fatalf("selected = %q, want highlighted second item", selected)
	}
}

// A refresh query over an already populated list shows only the spinner
// (on the divider row): the results stay visible and no Loading row or
// box resize appears.
func TestSymbolPaletteRefreshShowsOnlySpinnerOverPopulatedList(t *testing.T) {
	p := NewSymbolDialogWidget()
	p.SetSymbols([]PaletteItem{{ID: "0", Label: "Target", Detail: "Target.cs:5"}})
	p.SetSymbolsLoading(true)
	grid := makeGrid(80, 24)
	p.Render(NewRenderSurface(grid, Rect{W: 80, H: 24}))
	text := gridText(grid)
	if !strings.Contains(text, "Target") {
		t.Fatalf("populated list lost its result row while refreshing:\n%s", text)
	}
	if strings.Contains(text, "Loading") {
		t.Fatalf("populated refresh showed the full Loading row, want spinner only:\n%s", text)
	}
	spinnerShown := false
	for _, frame := range widgets.SpinnerFrames {
		if strings.ContainsRune(text, frame) {
			spinnerShown = true
			break
		}
	}
	if !spinnerShown {
		t.Fatalf("no spinner frame drawn for refresh over populated list:\n%s", text)
	}
}
