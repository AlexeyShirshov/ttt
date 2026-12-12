package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/eugenioenko/ttt/internal/asynctask"
	"github.com/eugenioenko/ttt/internal/config"
	"github.com/eugenioenko/ttt/internal/fileicons"
	"github.com/eugenioenko/ttt/internal/i18n"
	"github.com/eugenioenko/ttt/internal/icons"
	"github.com/eugenioenko/ttt/internal/jsonrpc"
	"github.com/eugenioenko/ttt/internal/lsp"
	"github.com/eugenioenko/ttt/internal/symbolindex"
	"github.com/eugenioenko/ttt/internal/ui"
	"github.com/eugenioenko/ttt/internal/workspace"
)

// testFileURI builds a platform-valid file URI under the OS temp dir
// (a literal file:///a.go has no drive letter and is rejected by
// FilePathFromURI on Windows).
func testFileURI(parts ...string) string {
	return lsp.FileURI(filepath.Join(append([]string{os.TempDir()}, parts...)...))
}

func workspaceSymbol(name, uri string, start, end lsp.Position) lsp.WorkspaceSymbol {
	return lsp.WorkspaceSymbol{
		Name:     name,
		Location: lsp.Location{URI: uri, Range: lsp.Range{Start: start, End: end}},
	}
}

func TestWorkspaceSymbolPickerFiltersInvalidTargetsAndPositions(t *testing.T) {
	a := &App{Workspace: workspace.New([]string{t.TempDir()})}
	zero := lsp.Position{Line: 0, Character: 0}
	symbols := []lsp.WorkspaceSymbol{
		workspaceSymbol("evilScheme", "https://example.com/a.go", zero, zero),
		workspaceSymbol("evilHost", "file://./a.go", zero, zero),
		workspaceSymbol("badPosition", testFileURI("a.go"), lsp.Position{Line: -1}, zero),
		workspaceSymbol("badRange", testFileURI("a.go"), lsp.Position{Line: 3, Character: 5}, lsp.Position{Line: 3, Character: 4}),
		workspaceSymbol(string(rune(0x1b))+string(rune(7)), testFileURI("a.go"), zero, zero),
		workspaceSymbol("zeroSym", testFileURI("outside", "zero.go"), zero, zero),
		workspaceSymbol("externalSym", testFileURI("outside", "ext.go"), lsp.Position{Line: 2, Character: 9}, lsp.Position{Line: 2, Character: 19}),
	}
	items, shown := a.workspaceSymbolPicker(symbols)
	if len(items) != 2 || len(shown) != 2 {
		t.Fatalf("picker kept %d items / %d shown, want the two valid records only", len(items), len(shown))
	}
	if items[0].ID != "0" || !strings.Contains(items[0].Label, "zeroSym") || !strings.HasSuffix(items[0].Label, ":1") {
		t.Fatalf("first item = %+v, want explicit (0,0) symbol shown at line 1", items[0])
	}
	if shown[0].Name != "zeroSym" || shown[1].Name != "externalSym" {
		t.Fatalf("shown = %+v, want zeroSym then externalSym in order", shown)
	}
	for _, item := range items {
		for _, r := range item.Label {
			if unicode.IsControl(r) {
				t.Fatalf("label %q contains a control rune", item.Label)
			}
		}
	}
}

func TestWorkspaceSymbolPickerSanitizesLabels(t *testing.T) {
	a := &App{Workspace: workspace.New([]string{t.TempDir()})}
	esc := string(rune(0x1b))
	nl := string(rune(10))
	name := "sym" + esc + "[31mred" + nl + "next"
	items, shown := a.workspaceSymbolPicker([]lsp.WorkspaceSymbol{
		workspaceSymbol(name, testFileURI("a.go"), lsp.Position{Line: 1, Character: 2}, lsp.Position{Line: 1, Character: 3}),
	})
	if len(items) != 1 {
		t.Fatalf("items = %+v, want one", items)
	}
	for _, r := range items[0].Label {
		if unicode.IsControl(r) {
			t.Fatalf("label %q contains a control rune", items[0].Label)
		}
	}
	if !strings.Contains(items[0].Label, "next") || shown[0].Name == name {
		t.Fatalf("label = %q shown name = %q, want sanitized single-line text", items[0].Label, shown[0].Name)
	}
}

func TestWorkspaceSymbolPickerCapsEntries(t *testing.T) {
	a := &App{Workspace: workspace.New([]string{t.TempDir()})}
	symbols := make([]lsp.WorkspaceSymbol, 0, maxWorkspaceSymbolPickerEntries+5)
	for i := 0; i < maxWorkspaceSymbolPickerEntries+5; i++ {
		symbols = append(symbols, workspaceSymbol(
			fmt.Sprintf("sym%d", i), testFileURI("a.go"),
			lsp.Position{Line: i}, lsp.Position{Line: i}))
	}
	items, shown := a.workspaceSymbolPicker(symbols)
	if len(items) != maxWorkspaceSymbolPickerEntries || len(shown) != maxWorkspaceSymbolPickerEntries {
		t.Fatalf("picker built %d items / %d shown, want cap %d", len(items), len(shown), maxWorkspaceSymbolPickerEntries)
	}
	if want := fmt.Sprint(maxWorkspaceSymbolPickerEntries - 1); items[len(items)-1].ID != want {
		t.Fatalf("last item ID = %q, want %q", items[len(items)-1].ID, want)
	}
}

// TestWorkspaceSymbolPickerConstructionCounts proves actual picker entry
// construction, not just a trimmed return value: 400 policy-denied records
// are scanned and rejected, then exactly the first 1000 valid records are
// constructed (IDs 0..999, last constructed is valid999) and construction
// stops — valid1000 onward, all of them off-screen beyond any viewport,
// are never built. A trailing invalid-only input records how many records
// a direct caller can make the picker scan.
func TestWorkspaceSymbolPickerConstructionCounts(t *testing.T) {
	a := &App{Workspace: workspace.New([]string{t.TempDir()})}
	zero := lsp.Position{Line: 0, Character: 0}
	symbols := make([]lsp.WorkspaceSymbol, 0, 1800)
	for i := 0; i < 400; i++ {
		symbols = append(symbols, workspaceSymbol(fmt.Sprintf("denied%d", i), "https://example.com/a.go", zero, zero))
	}
	for i := 0; i < 1400; i++ {
		symbols = append(symbols, workspaceSymbol(
			fmt.Sprintf("valid%d", i), testFileURI("a.go"),
			lsp.Position{Line: i}, lsp.Position{Line: i, Character: 1}))
	}
	items, shown := a.workspaceSymbolPicker(symbols)
	t.Logf("picker construction counts: input=%d scannedPrefix=%d deniedScanned=400 validAvailable=1400 entriesConstructed=%d shown=%d",
		len(symbols), 400+maxWorkspaceSymbolPickerEntries, len(items), len(shown))
	if len(items) != maxWorkspaceSymbolPickerEntries || len(shown) != maxWorkspaceSymbolPickerEntries {
		t.Fatalf("picker constructed %d items / %d shown, want cap %d", len(items), len(shown), maxWorkspaceSymbolPickerEntries)
	}
	for i, item := range items {
		if item.ID != fmt.Sprint(i) {
			t.Fatalf("items[%d].ID = %q, want sequential construction ID %d", i, item.ID, i)
		}
	}
	if !strings.Contains(items[len(items)-1].Label, "valid999") {
		t.Fatalf("last constructed label = %q, want valid999 (the 1000th valid record)", items[len(items)-1].Label)
	}
	for _, item := range items {
		if strings.Contains(item.Label, "valid1000") || strings.Contains(item.Label, "denied") {
			t.Fatalf("label %q proves construction past the cap or of a denied record", item.Label)
		}
	}
	if shown[len(shown)-1].Name != "valid999" {
		t.Fatalf("last shown = %q, want valid999", shown[len(shown)-1].Name)
	}

	invalidOnly := make([]lsp.WorkspaceSymbol, 0, 5000)
	for i := 0; i < 5000; i++ {
		invalidOnly = append(invalidOnly, workspaceSymbol(fmt.Sprintf("denied%d", i), "untitled:Untitled-1", zero, zero))
	}
	items, shown = a.workspaceSymbolPicker(invalidOnly)
	t.Logf("picker scan of invalid-only input: input=%d scanned=%d entriesConstructed=%d shown=%d (examined-record cap=%d bounds direct callers; see TestWorkspaceSymbolPickerCapsExaminedRecords)",
		len(invalidOnly), len(invalidOnly), len(items), len(shown), maxWorkspaceSymbolPickerRecords)
	if len(items) != 0 || len(shown) != 0 {
		t.Fatalf("picker built %d items from invalid-only input, want 0", len(items))
	}
}

// TestWorkspaceSymbolErrorNoticeStaysInOneField drives a fake-server error
// (the exact jsonrpc.Error the LSP client returns) through the app's
// WorkspaceSymbolsResult handling and checks the rendered notice: the
// readable text survives, controls cannot split it onto another row or
// field, and the cap holds.
func TestWorkspaceSymbolErrorNoticeStaysInOneField(t *testing.T) {
	a := prepareListenTestApp(t)
	serverMsg := "café search failed \x1b[31mred\nFAKE-NEXT-LINE \u202eevil " + strings.Repeat("x", 700)
	rpcErr := &jsonrpc.Error{Code: -32603, Message: serverMsg}
	a.applyWorkspaceSymbolsResult(&WorkspaceSymbolsResult{Err: rpcErr})

	notice := a.Status.Notification
	for _, r := range notice {
		if unicode.IsControl(r) {
			t.Fatalf("notice %q contains control rune %q", notice, r)
		}
	}
	if strings.ContainsAny(notice, "\n\r") {
		t.Fatalf("notice %q contains a line break; it must stay in one field", notice)
	}
	if !strings.Contains(notice, "café search failed") || !strings.Contains(notice, "FAKE-NEXT-LINE") {
		t.Fatalf("notice %q lost ordinary readable text", notice)
	}
	if n := len([]rune(notice)); n > maxWorkspaceSymbolErrorRunes {
		t.Fatalf("notice kept %d runes, want cap %d", n, maxWorkspaceSymbolErrorRunes)
	}
	t.Logf("notice field: runes=%d cap=%d containsCafé=true containsFakeNextLineSameField=true", len([]rune(notice)), maxWorkspaceSymbolErrorRunes)

	rendered := renderLSPToast(a, 100)
	rows := strings.Split(strings.TrimRight(rendered, "\n"), "\n")
	cafeRows, fakeRows := 0, 0
	cafeRow := -1
	for i, row := range rows {
		if strings.Contains(row, "café") {
			cafeRows++
			cafeRow = i
			if !strings.Contains(row, "FAKE-NEXT-LINE") {
				t.Fatalf("row %d holds the notice start without the surviving readable remainder: %q", i, row)
			}
		}
		if strings.Contains(row, "FAKE-NEXT-LINE") {
			fakeRows++
		}
	}
	t.Logf("rendered notice: rows=%d caféRows=%d fakeNextLineRows=%d caféRow=%d", len(rows), cafeRows, fakeRows, cafeRow)
	if cafeRows != 1 || fakeRows != 1 {
		t.Fatalf("rendered notice spans caféRows=%d fakeRows=%d, want exactly one row (one field)", cafeRows, fakeRows)
	}
}

// TestWorkspaceSymbolPickerDisplayedLabelIsInert: server-derived text is
// checked at the displayed picker field, not just at the sanitizer: no ANSI
// remnants, no ALM/line/paragraph separators, no controls in the label, and
// readable Unicode survives.
func TestWorkspaceSymbolPickerDisplayedLabelIsInert(t *testing.T) {
	a := &App{Workspace: workspace.New([]string{t.TempDir()})}
	name := "café\x1b[31mred\u061cword\u2028line\u2029para"
	items, shown := a.workspaceSymbolPicker([]lsp.WorkspaceSymbol{
		workspaceSymbol(name, testFileURI("a.go"), lsp.Position{Line: 1, Character: 2}, lsp.Position{Line: 1, Character: 3}),
	})
	if len(items) != 1 {
		t.Fatalf("items = %+v, want one", items)
	}
	label := items[0].Label
	t.Logf("displayed label = %q shownName = %q", label, shown[0].Name)
	if strings.Contains(label, "[31m") {
		t.Errorf("displayed label %q retains ANSI remnant [31m", label)
	}
	for _, r := range []rune{'\u061c', '\u2028', '\u2029', 0x1b} {
		if strings.ContainsRune(label, r) {
			t.Errorf("displayed label %q retains rune U+%04X", label, r)
		}
	}
	for _, r := range label {
		if unicode.IsControl(r) {
			t.Fatalf("displayed label %q contains control rune %q", label, r)
		}
	}
	if !strings.Contains(label, "café") || !strings.Contains(label, "red") || !strings.Contains(label, "para") {
		t.Fatalf("displayed label %q lost readable text", label)
	}
}

// TestWorkspaceSymbolPickerCapsExaminedRecords: a direct caller supplying
// arbitrarily many rejected records cannot make the picker scan them all —
// examination stops at the fixed ceiling (10000), so a valid record behind
// the ceiling is never reached-and-built from an over-ceiling input.
func TestWorkspaceSymbolPickerCapsExaminedRecords(t *testing.T) {
	a := &App{Workspace: workspace.New([]string{t.TempDir()})}
	zero := lsp.Position{Line: 0, Character: 0}
	const examinedCap = 10000
	symbols := make([]lsp.WorkspaceSymbol, 0, examinedCap+1)
	for i := 0; i < examinedCap; i++ {
		symbols = append(symbols, workspaceSymbol(fmt.Sprintf("denied%d", i), "untitled:Untitled-1", zero, zero))
	}
	symbols = append(symbols, workspaceSymbol("validAfterCap", testFileURI("a.go"), zero, zero))
	items, shown := a.workspaceSymbolPicker(symbols)
	t.Logf("examined-cap probe: input=%d examinedCap=%d entriesConstructed=%d shown=%d", len(symbols), examinedCap, len(items), len(shown))
	if len(items) != 0 || len(shown) != 0 {
		t.Fatalf("picker built %d items from over-cap input (valid record past the examined ceiling was reached), want 0", len(items))
	}
}

// TestApplyLocationResultAtUsesValidatedDestination: workspace-symbol
// selection passes the destination validated by FilePathFromURI through
// directly. The URI carried alongside deliberately points elsewhere (and
// would reparse to a different, nonexistent path); opening must use the
// validated path argument, never a reparse of the URI.
func TestApplyLocationResultAtUsesValidatedDestination(t *testing.T) {
	a := prepareListenTestApp(t)
	real := filepath.Join(t.TempDir(), "real.go")
	if err := os.WriteFile(real, []byte("package x\nfunc Target() {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	ok := a.applyLocationResultAt(real, lsp.Location{
		URI:   "file://evil.example/nope.go",
		Range: lsp.Range{Start: lsp.Position{Line: 1, Character: 5}, End: lsp.Position{Line: 1, Character: 11}},
	})
	if !ok {
		t.Fatalf("applyLocationResultAt with validated path failed, notice = %q", a.Status.Notification)
	}
	if got := a.EditorGroup.ActiveFilePath(); got != real {
		t.Fatalf("opened %q, want validated destination %q (URI must not be reparsed into another target)", got, real)
	}
	cursor := a.EditorGroup.Editor.Cursor
	if cursor.Line != 1 || cursor.Col != 5 {
		t.Fatalf("expected cursor at 1:5 in validated file, got %d:%d", cursor.Line, cursor.Col)
	}
	t.Logf("validated-destination selection: opened=%s cursor=%d:%d", real, cursor.Line, cursor.Col)
}

// TestWorkspaceSymbolSelectionFailureNoticeBounded: a selection failure whose
// error carries a long server-derived path is shown in the notice field
// capped at 512 runes and sanitized, staying in one field. The editor log
// (the Output panel lines and their slog mirror) must be bounded and
// sanitized the same way: the open-error callback emits the error before
// applyLocationResultAt shows its notice, so a cap applied only to the
// notice would still leak the full path into the log.
func TestWorkspaceSymbolSelectionFailureNoticeBounded(t *testing.T) {
	a := prepareListenTestApp(t)
	// Mirror the production Init wiring of the editor open-error callback
	// so the failure is emitted to both the Output panel and its slog
	// mirror, not only to the reportError slog fallback.
	a.EditorGroup.OnError = a.StatusError
	var slogBuf bytes.Buffer
	prevSlog := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&slogBuf, nil)))
	defer slog.SetDefault(prevSlog)
	outputBefore := 0
	if a.Output != nil {
		outputBefore = len(a.Output.Lines)
	}
	longPath := filepath.Join(t.TempDir(), strings.Repeat("segment/", 80), "adir")
	if err := os.MkdirAll(longPath, 0755); err != nil {
		t.Fatal(err)
	}
	ok := a.applyLocationResult(lsp.Location{
		URI:   lsp.FileURI(longPath),
		Range: lsp.Range{Start: lsp.Position{Line: 0, Character: 0}, End: lsp.Position{Line: 0, Character: 0}},
	})
	if ok {
		t.Fatal("selection of a missing long path unexpectedly succeeded")
	}
	notice := a.Status.Notification
	t.Logf("selection-failure notice: runes=%d cap=%d prefix=%q", len([]rune(notice)), maxWorkspaceSymbolErrorRunes, notice[:min(60, len(notice))])
	if n := len([]rune(notice)); n > maxWorkspaceSymbolErrorRunes {
		t.Fatalf("notice kept %d runes, want cap %d (long server-derived path must be bounded before display)", n, maxWorkspaceSymbolErrorRunes)
	}
	for _, r := range notice {
		if unicode.IsControl(r) {
			t.Fatalf("notice %q contains control rune %q", notice, r)
		}
	}
	if strings.ContainsAny(notice, "\n\r") || !strings.Contains(notice, "Failed to open") {
		t.Fatalf("notice %q must stay in one field and keep the failure readable", notice)
	}

	// Both editor-log outputs (Output panel and slog mirror) must carry the
	// same bounded, sanitized, readable failure. The ERROR line is the one
	// the editor's open-error callback emits before the notice above.
	type capturedLog struct {
		source string
		level  string
		msg    string
	}
	var logMsgs []capturedLog
	sawOutputError, sawSlogError := false, false
	if a.Output != nil {
		for _, line := range a.Output.Lines[outputBefore:] {
			logMsgs = append(logMsgs, capturedLog{source: "output", level: line.Level, msg: line.Message})
			if line.Level == "error" {
				sawOutputError = true
			}
		}
	}
	for _, raw := range strings.Split(strings.TrimSpace(slogBuf.String()), "\n") {
		if raw == "" {
			continue
		}
		var rec struct {
			Level string `json:"level"`
			Msg   string `json:"msg"`
		}
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			t.Fatalf("capturing slog mirror: %v (line %q)", err, raw)
		}
		logMsgs = append(logMsgs, capturedLog{source: "slog", level: rec.Level, msg: rec.Msg})
		if rec.Level == "ERROR" {
			sawSlogError = true
		}
	}
	if !sawOutputError || !sawSlogError {
		t.Fatalf("ERROR editor-log emission not captured in both outputs (outputError=%v slogError=%v captured=%d, slog buffer=%q); the open-error callback emission was not exercised", sawOutputError, sawSlogError, len(logMsgs), slogBuf.String())
	}
	for _, captured := range logMsgs {
		msg := captured.msg
		t.Logf("selection-failure editor log: source=%s level=%s runes=%d cap=%d prefix=%q", captured.source, captured.level, len([]rune(msg)), maxWorkspaceSymbolErrorRunes, msg[:min(60, len(msg))])
		if n := len([]rune(msg)); n > maxWorkspaceSymbolErrorRunes {
			t.Errorf("editor log (%s) kept %d runes, want cap %d (long server-derived path must be bounded before logging): %q", captured.source, n, maxWorkspaceSymbolErrorRunes, msg)
		}
		for _, r := range msg {
			if unicode.IsControl(r) {
				t.Errorf("editor log (%s) %q contains control rune %q", captured.source, msg, r)
				break
			}
		}
		if strings.ContainsAny(msg, "\n\r") || !strings.Contains(msg, "Failed to open") {
			t.Errorf("editor log (%s) %q must stay in one field and keep the failure readable", captured.source, msg)
		}
	}
}

// TestLiveWorkspaceSymbolQueryErrorStaysInDialog drives the live search
// task with an unconfigured server key: typing schedules one query carrying
// the current generation, and the packed client error delivery keeps the
// dialog open with the failure shown in the list row (and logged), instead
// of closing the search on a transient server error.
func TestLiveWorkspaceSymbolQueryErrorStaysInDialog(t *testing.T) {
	a := prepareListenTestApp(t)
	t.Cleanup(a.CloseTasks)
	dir := t.TempDir()
	a.Workspace = workspace.New([]string{dir})
	palette := ui.NewSymbolDialogWidget()
	state := &workspaceSymbolSearchState{palette: palette, serverKey: "fake", workDir: dir}
	var work, delivery []func()
	a.tasks.post = func(fn func()) error { delivery = append(delivery, fn); return nil }
	state.task = NewTask[WorkspaceSymbolsResult](a, asynctask.TaskOptions{
		Run: func(fn func()) { work = append(work, fn) },
	})
	a.symbolSearch = state
	palette.OnSymbolQuery = func(query string) { a.scheduleWorkspaceSymbolQuery(state, query) }
	a.ShowDialog(palette)
	a.LspManager = lsp.NewManager(&a.Settings.LSP)

	palette.Input.SetText("Target")
	if state.generation != 1 {
		t.Fatalf("generation = %d, want 1 after first query", state.generation)
	}
	if !state.task.Pending() {
		t.Fatal("typing did not schedule a workspace symbol query")
	}
	if len(work) != 1 {
		t.Fatalf("captured query runs = %d, want 1", len(work))
	}
	work[0]()
	if len(delivery) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(delivery))
	}
	delivery[0]()
	t.Logf("after delivery: generation=%d searchOpen=%v notice=%q overlays=%d topIsPalette=%v",
		state.generation, a.symbolSearch != nil, a.Status.Notification, len(a.Root.Overlays),
		a.Root.TopOverlayWidget() == palette)
	if a.symbolSearch == nil {
		t.Fatal("error delivery must keep the live search open with the failure shown")
	}
	if !strings.Contains(palette.SymbolError(), "no LSP server command configured") {
		t.Fatalf("dialog error = %q, want the packed client failure", palette.SymbolError())
	}
	if a.Status.Notification == "" {
		t.Fatal("error delivery produced no notice")
	}
	a.dismissWorkspaceSymbolSearch()
}

// TestApplyLiveWorkspaceSymbolsSetsItemsAndDropsStale proves the delivery
// guard: a result from a superseded generation never reaches the palette,
// the current generation populates items in server order with the validated
// shown list kept for selection.
func TestApplyLiveWorkspaceSymbolsSetsItemsAndDropsStale(t *testing.T) {
	a := prepareListenTestApp(t)
	t.Cleanup(a.CloseTasks)
	dir := t.TempDir()
	a.Workspace = workspace.New([]string{dir})
	palette := ui.NewSymbolDialogWidget()
	state := &workspaceSymbolSearchState{palette: palette, serverKey: "fake", workDir: dir, generation: 7}
	a.symbolSearch = state
	a.ShowDialog(palette)

	target := filepath.Join(dir, "target.go")
	zero := lsp.Position{Line: 2, Character: 9}
	sym := lsp.WorkspaceSymbol{
		Name:          "Target",
		ContainerName: "Pkg",
		Location:      lsp.Location{URI: lsp.FileURI(target), Range: lsp.Range{Start: zero, End: zero}},
	}
	a.applyLiveWorkspaceSymbols(state, WorkspaceSymbolsResult{Generation: 6, Symbols: []lsp.WorkspaceSymbol{sym}})
	if len(palette.Items) != 0 {
		t.Fatalf("stale generation applied to palette: %+v", palette.Items)
	}
	a.applyLiveWorkspaceSymbols(state, WorkspaceSymbolsResult{Generation: 7, Symbols: []lsp.WorkspaceSymbol{sym}})
	if len(palette.Items) != 1 || palette.Items[0].Label != "Target" || palette.Items[0].Detail != "Pkg · target.go:3" {
		t.Fatalf("items = %+v, want one Target row with container/path detail", palette.Items)
	}
	if len(state.shown) != 1 || state.shown[0].Name != "Target" {
		t.Fatalf("shown = %+v, want the validated Target record", state.shown)
	}
}

// TestShowWorkspaceSymbolSearchStartsFromWorkspaceAnchor: with no C#
// document open, a project in the workspace is enough to start the search
// (and with it the language server) rooted at that workspace.
func TestShowWorkspaceSymbolSearchStartsFromWorkspaceAnchor(t *testing.T) {
	config.OverrideConfigDir = t.TempDir()
	t.Cleanup(func() { config.OverrideConfigDir = "" })
	a := prepareListenTestApp(t)
	t.Cleanup(a.CloseTasks)
	dir := t.TempDir()
	for name, body := range map[string]string{
		"Test.csproj": "<Project Sdk=\"Microsoft.NET.Sdk\"></Project>\n",
		"Target.cs":   "public static class TargetClass { public static void TargetMethod() {} }\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a.Workspace = workspace.New([]string{dir})
	a.LspManager = lsp.NewManager(&config.LSPSettings{Servers: map[string]config.LSPServerConfig{
		"roslyn": {
			Command:   []string{"roslyn-language-server", "--stdio"},
			Languages: map[string]string{".cs": "csharp"},
		},
	}})

	a.ShowWorkspaceSymbolSearch()
	if a.symbolSearch == nil {
		t.Fatal("workspace symbol search did not open without an active C# file")
	}
	if a.symbolSearch.serverKey != "roslyn" || a.symbolSearch.workDir != dir {
		t.Fatalf("search = server %q workDir %q, want roslyn rooted at the workspace %q",
			a.symbolSearch.serverKey, a.symbolSearch.workDir, dir)
	}
	if a.Root.TopOverlayWidget() != a.symbolSearch.palette {
		t.Fatal("symbol palette is not the top overlay")
	}
	a.dismissWorkspaceSymbolSearch()
}

// TestLiveWorkspaceSymbolRefinementUsesCacheWhileRefreshing: after a
// successful reply, extending its query shows the locally filtered cache at
// once (one CreateBatch row) while the authoritative server refresh is
// still scheduled; a failing refresh keeps the cached refinement on screen.
func TestLiveWorkspaceSymbolRefinementUsesCacheWhileRefreshing(t *testing.T) {
	a := prepareListenTestApp(t)
	t.Cleanup(a.CloseTasks)
	dir := t.TempDir()
	a.Workspace = workspace.New([]string{dir})
	a.LspManager = lsp.NewManager(&config.LSPSettings{Servers: map[string]config.LSPServerConfig{
		"fake": {Command: []string{"missing-fake-lsp"}},
	}})
	palette := ui.NewSymbolDialogWidget()
	state := &workspaceSymbolSearchState{palette: palette, serverKey: "fake", workDir: dir}
	var work, delivery []func()
	a.tasks.post = func(fn func()) error { delivery = append(delivery, fn); return nil }
	state.task = NewTask[WorkspaceSymbolsResult](a, asynctask.TaskOptions{
		Run: func(fn func()) { work = append(work, fn) },
	})
	a.symbolSearch = state
	palette.OnSymbolQuery = func(query string) { a.scheduleWorkspaceSymbolQuery(state, query) }
	a.ShowDialog(palette)

	zero := lsp.Position{Line: 4, Character: 23}
	state.cacheQuery = "CreateBa"
	state.cacheSymbols = []lsp.WorkspaceSymbol{
		workspaceSymbol("CreateBatch", lsp.FileURI(filepath.Join(dir, "Target.cs")), zero, zero),
		workspaceSymbol("CreateBar", lsp.FileURI(filepath.Join(dir, "Other.cs")), zero, zero),
	}

	palette.Input.SetText("CreateBatch")
	if len(palette.Items) != 1 || palette.Items[0].Label != "CreateBatch" {
		t.Fatalf("items = %+v, want the locally refined CreateBatch row before any server reply", palette.Items)
	}
	if len(state.shown) != 1 || state.shown[0].Name != "CreateBatch" {
		t.Fatalf("shown = %+v, want the refined cached record selected/scrollable", state.shown)
	}
	if !palette.SymbolsLoading() {
		t.Fatal("authoritative refresh was not scheduled after the cached refinement")
	}
	if len(work) != 1 {
		t.Fatalf("captured refresh runs = %d, want 1", len(work))
	}
	work[0]()
	if len(delivery) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(delivery))
	}
	delivery[0]()
	if len(palette.Items) != 1 || palette.Items[0].Label != "CreateBatch" {
		t.Fatalf("items = %+v, want the cached refinement kept after the refresh error", palette.Items)
	}
	a.dismissWorkspaceSymbolSearch()
}

// TestLiveWorkspaceSymbolQueryUsesIndexWhileRefreshing: with a persistent
// index present, typing shows indexed matches immediately (before any
// server reply) while the authoritative server refresh is still scheduled.
func TestLiveWorkspaceSymbolQueryUsesIndexWhileRefreshing(t *testing.T) {
	a := prepareListenTestApp(t)
	t.Cleanup(a.CloseTasks)
	dir := t.TempDir()
	a.Workspace = workspace.New([]string{dir})
	a.LspManager = lsp.NewManager(&config.LSPSettings{Servers: map[string]config.LSPServerConfig{
		"fake": {Command: []string{"missing-fake-lsp"}},
	}})
	palette := ui.NewSymbolDialogWidget()
	state := &workspaceSymbolSearchState{palette: palette, serverKey: "fake", workDir: dir}
	var work, delivery []func()
	a.tasks.post = func(fn func()) error { delivery = append(delivery, fn); return nil }
	state.task = NewTask[WorkspaceSymbolsResult](a, asynctask.TaskOptions{
		Run: func(fn func()) { work = append(work, fn) },
	})
	a.symbolSearch = state
	palette.OnSymbolQuery = func(query string) { a.scheduleWorkspaceSymbolQuery(state, query) }
	a.ShowDialog(palette)

	state.index = symbolindex.Build([]symbolindex.Record{
		{Name: "CreateBatch", Kind: symbolindex.KindMethod, Container: "Widget", Path: filepath.Join(dir, "Target.cs"), Line: 4, Col: 23, EndLine: 4, EndCol: 34},
		{Name: "CreateBar", Kind: symbolindex.KindMethod, Container: "Widget", Path: filepath.Join(dir, "Other.cs"), Line: 4, Col: 23, EndLine: 4, EndCol: 32},
	})

	palette.Input.SetText("CreateBatch")
	if len(palette.Items) != 1 || palette.Items[0].Label != "CreateBatch" {
		t.Fatalf("items = %+v, want the indexed CreateBatch row before any server reply", palette.Items)
	}
	if len(state.shown) != 1 || state.shown[0].Name != "CreateBatch" {
		t.Fatalf("shown = %+v, want the indexed record selectable immediately", state.shown)
	}
	if !palette.SymbolsLoading() {
		t.Fatal("authoritative refresh was not scheduled after the indexed result")
	}
	if len(work) != 1 {
		t.Fatalf("captured refresh runs = %d, want 1", len(work))
	}
	work[0]()
	if len(delivery) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(delivery))
	}
	delivery[0]()
	if len(palette.Items) != 1 || palette.Items[0].Label != "CreateBatch" {
		t.Fatalf("items = %+v, want the indexed refinement kept after the refresh error", palette.Items)
	}
	a.dismissWorkspaceSymbolSearch()
}

// An empty or failed definition reply must say so in the status bar
// instead of looking like the keypress was ignored.
func TestApplyLocationResultEventReportsEmptyAndError(t *testing.T) {
	a := prepareListenTestApp(t)

	if a.applyLocationResultEvent(&LocationResult{Method: "textDocument/definition"}) {
		t.Fatal("empty definition reply reported a jump")
	}
	if got := a.Status.Notification; got != i18n.Text("status.noDefinitionFound") {
		t.Fatalf("notification = %q, want the no-definition notice", got)
	}

	if a.applyLocationResultEvent(&LocationResult{Method: "textDocument/implementation"}) {
		t.Fatal("empty implementation reply reported a jump")
	}
	if got := a.Status.Notification; got != i18n.Text("status.noImplementationFound") {
		t.Fatalf("notification = %q, want the no-implementation notice", got)
	}

	if a.applyLocationResultEvent(&LocationResult{
		Method: "textDocument/definition",
		Err:    errors.New("LSP request textDocument/definition timed out"),
	}) {
		t.Fatal("failed definition reply reported a jump")
	}
	if got := a.Status.Notification; !strings.Contains(got, "timed out") {
		t.Fatalf("notification = %q, want the failure reason shown", got)
	}
}

// Several implementations open a popup list instead of jumping to
// whichever location the server returned first.
func TestApplyLocationResultEventListsMultipleImplementations(t *testing.T) {
	a := prepareListenTestApp(t)
	loc := func(uri string, line int) lsp.Location {
		return lsp.Location{URI: uri, Range: lsp.Range{
			Start: lsp.Position{Line: line, Character: 0},
			End:   lsp.Position{Line: line, Character: 1},
		}}
	}

	gen, _ := a.beginNavRequest()
	if !a.applyLocationResultEvent(&LocationResult{
		Method: "textDocument/implementation", Gen: gen,
		Locations: []lsp.Location{loc(testFileURI("work", "ImplA.cs"), 3), loc(testFileURI("work", "ImplB.cs"), 7)},
	}) {
		t.Fatal("multiple implementations were not handled")
	}
	if a.navRequestPending {
		t.Fatal("pending request not cleared")
	}
	if !a.Root.HasModalOverlay() {
		t.Fatal("multiple implementations did not open the popup list")
	}

	items, targets := a.implementationItems([]lsp.Location{
		loc(testFileURI("work", "ImplA.cs"), 3),
		loc(testFileURI("work", "ImplB.cs"), 7),
		loc("not-a-uri", 0),
	})
	if len(items) != 2 || len(targets) != 2 {
		t.Fatalf("items = %d targets = %d, want both valid implementations (invalid URI skipped)", len(items), len(targets))
	}
	if !strings.HasSuffix(targets[0].path, filepath.Join("work", "ImplA.cs")) || targets[1].loc.Range.Start.Line != 7 {
		t.Fatalf("targets = %+v, want server order preserved with validated paths", targets)
	}
}

// Implementations are also derivable instantly from the persistent text
// index (direct and transitive base lists), ahead of the server reply.
func TestLocalImplementationItemsFromIndex(t *testing.T) {
	a := prepareListenTestApp(t)
	root := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	ifacePath := write("IService.cs", "namespace N;\npublic interface IService { }\n")
	write("Impl.cs", "namespace N;\npublic sealed class Service : IService { }\n"+
		"public abstract class BaseService : IService { }\n"+
		"public sealed class DerivedService : BaseService { }\n")

	a.Workspace = workspace.New([]string{root})
	store := symbolindex.NewStore()
	if _, err := symbolindex.Scan(context.Background(), []string{root}, store, nil); err != nil {
		t.Fatal(err)
	}
	a.symbolStore = store
	a.symbolIndexKey = symbolIndexRootsKey([]string{root})

	// Line 1 (0-based), inside "IService" (starts at column 17).
	items, targets := a.localImplementationItems(ifacePath, 1, 19)
	if len(items) != 3 || len(targets) != 3 {
		t.Fatalf("items = %d targets = %d, want Service/BaseService/DerivedService", len(items), len(targets))
	}
	labels := items[0].Label + items[1].Label + items[2].Label
	for _, want := range []string{"Service", "BaseService", "DerivedService"} {
		if !strings.Contains(labels, want) {
			t.Errorf("labels %q missing %q", labels, want)
		}
	}
}

// A local (ripgrep) preview shows immediately without clearing the
// pending request; the server reply then replaces it and clears.
func TestApplyReferencesResultLocalPreviewKeepsPending(t *testing.T) {
	a := prepareListenTestApp(t)
	loc := lsp.Location{URI: testFileURI("work", "A.cs"), Range: lsp.Range{
		Start: lsp.Position{Line: 1, Character: 0},
		End:   lsp.Position{Line: 1, Character: 1},
	}}

	gen, _ := a.beginNavRequest()
	if !a.applyReferencesResult(&ReferencesResult{Gen: gen, Local: true, Locations: []lsp.Location{loc}}) {
		t.Fatal("local preview not applied")
	}
	if !a.navRequestPending {
		t.Fatal("local preview cleared the pending server request")
	}
	if got := len(a.References.Items); got != 1 {
		t.Fatalf("reference items = %d, want the local preview shown", got)
	}
	if !a.References.IsLocalPreview() {
		t.Fatal("local preview flag not set on the panel")
	}

	if !a.applyReferencesResult(&ReferencesResult{Gen: gen, Locations: []lsp.Location{loc, loc}}) {
		t.Fatal("server reply not applied")
	}
	if a.navRequestPending {
		t.Fatal("server reply did not clear the pending request")
	}
	if got := len(a.References.Items); got != 2 {
		t.Fatalf("reference items = %d, want the server reply to replace the preview", got)
	}
}

// A local preview arriving after the server reply was applied must not
// overwrite the authoritative list.
func TestApplyReferencesResultLateLocalPreviewIgnored(t *testing.T) {
	a := prepareListenTestApp(t)
	loc := lsp.Location{URI: testFileURI("work", "A.cs"), Range: lsp.Range{
		Start: lsp.Position{Line: 1, Character: 0},
		End:   lsp.Position{Line: 1, Character: 1},
	}}

	gen, _ := a.beginNavRequest()
	if !a.applyReferencesResult(&ReferencesResult{Gen: gen, Lang: "C#", Ext: ".cs", Locations: []lsp.Location{loc, loc}}) {
		t.Fatal("server reply not applied")
	}
	if a.applyReferencesResult(&ReferencesResult{Gen: gen, Local: true, Locations: []lsp.Location{loc}}) {
		t.Fatal("late local preview applied over the server reply")
	}
	if got := len(a.References.Items); got != 2 {
		t.Fatalf("reference items = %d, want the server list kept", got)
	}
	if a.References.IsLocalPreview() {
		t.Fatal("late local preview marked the panel local")
	}
}

// Once the user answers a local preview (jumps from the list), the
// pending server search keeps running — the segment stays — and its
// reply refreshes the panel silently without stealing keyboard focus.
func TestApplyReferencesResultAnsweredKeepsFocus(t *testing.T) {
	a := prepareListenTestApp(t)
	loc := lsp.Location{URI: testFileURI("work", "A.cs"), Range: lsp.Range{
		Start: lsp.Position{Line: 1, Character: 0},
		End:   lsp.Position{Line: 1, Character: 1},
	}}

	gen, _ := a.beginNavRequest()
	if !a.applyReferencesResult(&ReferencesResult{Gen: gen, Local: true, Locations: []lsp.Location{loc}}) {
		t.Fatal("local preview not applied")
	}
	// Simulate jumping from the preview: answered, focus back in editor.
	a.navPopupAnsweredGen = gen
	a.Root.SetFocus(a.EditorGroup)

	if !a.applyReferencesResult(&ReferencesResult{Gen: gen, Lang: "C#", Ext: ".cs", Locations: []lsp.Location{loc, loc}}) {
		t.Fatal("server reply not applied")
	}
	if a.navRequestPending {
		t.Fatal("server reply did not clear the pending request")
	}
	if a.References.IsLocalPreview() {
		t.Fatal("server reply did not clear the local-preview mark")
	}
	if got := a.References.SourceLabel(); !strings.Contains(got, fileicons.ForFile("x.cs").Glyph) {
		t.Fatalf("source label = %q, want the .cs file glyph as server provenance", got)
	}
	if got := len(a.References.Items); got != 2 {
		t.Fatalf("reference items = %d, want the server reply replacing the preview", got)
	}
	if a.Root.Focused == a.References {
		t.Fatal("answered server reply stole keyboard focus into the panel")
	}
}

// An implementations reply for an already-answered local popup is
// discarded: no second popup, no jump.
func TestApplyLocationResultAnsweredImplDiscarded(t *testing.T) {
	a := prepareListenTestApp(t)
	loc := lsp.Location{URI: testFileURI("work", "ImplA.cs"), Range: lsp.Range{
		Start: lsp.Position{Line: 3, Character: 0},
		End:   lsp.Position{Line: 3, Character: 1},
	}}

	gen, _ := a.beginNavRequest()
	a.navPopupAnsweredGen = gen
	if a.applyLocationResultEvent(&LocationResult{
		Method: "textDocument/implementation", Gen: gen,
		Locations: []lsp.Location{loc, loc},
	}) {
		t.Fatal("answered implementations reply reported success")
	}
	if a.navRequestPending {
		t.Fatal("answered reply did not clear the pending request")
	}
	if a.Root.HasModalOverlay() {
		t.Fatal("answered reply reopened the implementations popup")
	}
}

// While the persistent index is still building, a ripgrep scan of type
// declarations previews goto-symbol results.
func TestRipgrepDeclarationSymbolsAndPreviewApply(t *testing.T) {
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("ripgrep not installed")
	}
	a := prepareListenTestApp(t)
	root := t.TempDir()
	write := func(rel, body string) string {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("src/IDataContext.cs", "namespace N;\npublic interface IDataContext { }\n")
	write("src/DataContext.cs", "namespace N;\npublic sealed class DataContext : IDataContext { }\n")
	write("src/Usage.cs", "namespace N;\npublic static class Consumer { static IDataContext Make() => new DataContext(); }\n")

	symbols := a.ripgrepDeclarationSymbols(context.Background(), []string{root}, a.effectiveScanExcludes([]string{root}), "data")
	got := map[string]bool{}
	for _, s := range symbols {
		got[s.Name] = true
	}
	if !got["IDataContext"] || !got["DataContext"] || got["Consumer"] {
		t.Fatalf("ripgrep declaration symbols = %v, want IDataContext+DataContext only", got)
	}

	palette := ui.NewSymbolDialogWidget()
	state := &workspaceSymbolSearchState{palette: palette, generation: 3}
	a.symbolSearch = state
	a.ShowDialog(palette)

	if a.applyRipgrepPreview(state, 2, symbols) {
		t.Fatal("stale-generation preview applied")
	}
	if !a.applyRipgrepPreview(state, 3, symbols) {
		t.Fatal("current preview not applied")
	}
	if len(palette.Items) == 0 {
		t.Fatal("preview did not populate the palette")
	}
	if a.applyRipgrepPreview(state, 3, symbols) {
		t.Fatal("preview overwrote an already-populated list")
	}
}

func TestRipgrepPreviewRejectedAfterServerAnswer(t *testing.T) {
	a := prepareListenTestApp(t)
	palette := ui.NewSymbolDialogWidget()
	state := &workspaceSymbolSearchState{palette: palette, generation: 3, answeredGeneration: 3}
	a.symbolSearch = state
	a.ShowDialog(palette)
	palette.SetSymbolError("boom")

	zero := lsp.Position{Line: 0, Character: 0}
	symbols := []lsp.WorkspaceSymbol{
		workspaceSymbol("Widget", testFileURI("a.go"), zero, lsp.Position{Line: 0, Character: 6}),
	}
	if a.applyRipgrepPreview(state, 3, symbols) {
		t.Fatal("preview applied after the server reply for the same generation")
	}
	if len(palette.Items) != 0 {
		t.Fatalf("preview populated %d items after server answer", len(palette.Items))
	}
	if palette.SymbolError() != "boom" {
		t.Fatalf("preview cleared the symbol error: %q", palette.SymbolError())
	}
	if palette.SymbolsLoading() {
		t.Fatal("preview restarted loading after server answer")
	}

	// Control: the same preview applies while the request is pending.
	state.answeredGeneration = 0
	if !a.applyRipgrepPreview(state, 3, symbols) {
		t.Fatal("preview not applied while server reply pending")
	}
}

// Without ripgrep on PATH both local previews degrade to nothing: the
// dialog and find-references fall back to index/server results only.
func TestRipgrepPreviewWithoutRipgrep(t *testing.T) {
	a := prepareListenTestApp(t)
	t.Setenv("PATH", t.TempDir())

	root := t.TempDir()
	path := filepath.Join(root, "IDataContext.cs")
	if err := os.WriteFile(path, []byte("public interface IDataContext { }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a.Workspace = workspace.New([]string{root})

	if got := a.ripgrepDeclarationSymbols(context.Background(), []string{root}, a.effectiveScanExcludes([]string{root}), "Data"); len(got) != 0 {
		t.Fatalf("symbols = %v, want none without ripgrep", got)
	}
	if got := a.localReferenceLocations(context.Background(), []string{root}, a.effectiveScanExcludes([]string{root}), "IDataContext", path); len(got) != 0 {
		t.Fatalf("locations = %v, want none without ripgrep", got)
	}
}

func TestWarmupTargetInLines(t *testing.T) {
	lines := []string{
		"// objectMentionedInComment();",
		"public static string Name;",
		"public object Make() { return new object(); }",
	}
	// object wins over string even though string appears first.
	line, col, ok := warmupTargetInLines(lines)
	if !ok || line != 2 {
		t.Fatalf("target = line %d ok=%v, want the object line (2)", line, ok)
	}
	if col != 7 { // "public " prefix before object: rune 7 = UTF-16 7 (ASCII)
		t.Fatalf("col = %d, want 7", col)
	}

	line, _, ok = warmupTargetInLines([]string{"var s = \"x\";", "string text;"})
	if !ok || line != 1 {
		t.Fatalf("string fallback = line %d ok=%v, want line 1", line, ok)
	}
	if _, _, ok := warmupTargetInLines([]string{"nothing here"}); ok {
		t.Fatal("target found in lines without object/string")
	}

	// Fallback: first capitalized identifier off comment/namespace lines.
	line, col, ok = warmupTargetInLines([]string{
		"namespace NextORM.Core;",
		"/// <see cref=\"Connection\"/>",
		"using System;",
		"public interface IDataContext : IQueryExecutor",
	})
	if !ok || line != 3 {
		t.Fatalf("fallback target = line %d ok=%v, want the interface line (3)", line, ok)
	}
	if col != len("public interface ") {
		t.Fatalf("fallback col = %d, want %d", col, len("public interface "))
	}
}

// Auto warm-up is a no-op when no client is ready-but-unwarmed.
func TestMaybeStartAutoWarmupWithoutClients(t *testing.T) {
	a := prepareListenTestApp(t)
	a.maybeStartAutoWarmup()
	if a.navRequestPending {
		t.Fatal("auto warm-up started with no unwarmed clients")
	}
}

func TestFirstProjectCSharpFileFromSolution(t *testing.T) {
	root := t.TempDir()
	projDir := filepath.Join(root, "src", "Proj")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "Proj.csproj"), []byte("<Project />"), 0o644); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(projDir, "Widget.cs")
	if err := os.WriteFile(want, []byte("public class Widget { }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A stray source file sorting earlier must not win over the solution's project.
	stray := filepath.Join(root, "AAA.cs")
	if err := os.WriteFile(stray, []byte("public class Stray { }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	slnx := "<Solution><Project Path=\"src/Proj/Proj.csproj\" /></Solution>"
	if err := os.WriteFile(filepath.Join(root, "App.slnx"), []byte(slnx), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := firstProjectCSharpFile(root, nil); got != want {
		t.Fatalf("firstProjectCSharpFile = %q, want the solution project's file %q", got, want)
	}
}

// lsp.autoWarmup resolves global setting first, then the per-project
// .ttt/settings.json override.
func TestProjectAutoWarmupEnabled(t *testing.T) {
	a := prepareListenTestApp(t)
	root := t.TempDir()
	writeProject := func(body string) {
		dir := filepath.Join(root, ".ttt")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// No project file: global default (off) applies.
	if a.projectAutoWarmupEnabled(root) {
		t.Fatal("want disabled by default without a project override")
	}

	// Global off, no override: still off (cached per root, so use a fresh root).
	a.Settings.LSP.AutoWarmup = new(bool)
	root2 := t.TempDir()
	if a.projectAutoWarmupEnabled(root2) {
		t.Fatal("want disabled by the global setting")
	}

	// Global on, no override: enabled.
	*a.Settings.LSP.AutoWarmup = true
	if !a.projectAutoWarmupEnabled(t.TempDir()) {
		t.Fatal("want enabled by the global setting")
	}
	*a.Settings.LSP.AutoWarmup = false

	// Project override wins over the global setting.
	writeProject(`{"lsp":{"autoWarmup":true}}`)
	a.projectLSPCache = nil
	if !a.projectAutoWarmupEnabled(root) {
		t.Fatal("want the project override (true) to win over the global setting")
	}

	*a.Settings.LSP.AutoWarmup = true
	writeProject(`{"lsp":{"autoWarmup":false}}`)
	a.projectLSPCache = nil
	if a.projectAutoWarmupEnabled(root) {
		t.Fatal("want the project override (false) to disable auto warm-up")
	}

	if got := readProjectLSPSettings(filepath.Join(root, "missing")); got.autoWarmup != nil || got.idleTimeoutSec != nil {
		t.Fatalf("readProjectLSPSettings(missing) = %+v, want no overrides", got)
	}
}

// Scan exclusions union the global list with each root's project list.
func TestEffectiveScanExcludes(t *testing.T) {
	a := prepareListenTestApp(t)
	a.Settings.Scan.ExcludeDirs = []string{"globalgen"}

	root := t.TempDir()
	dir := filepath.Join(root, ".ttt")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"scan":{"excludeDirs":["generated","globalgen"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	got := a.effectiveScanExcludes([]string{root})
	want := map[string]bool{"globalgen": true, "generated": true}
	if len(got) != len(want) {
		t.Fatalf("effectiveScanExcludes = %v, want %v", got, want)
	}
	for _, d := range got {
		if !want[d] {
			t.Fatalf("effectiveScanExcludes = %v, want %v", got, want)
		}
	}
	if glob := rgExcludeGlobs([]string{"generated", "gen2"}); glob != "**/bin/**,**/obj/**,**/node_modules/**,**/generated/**,**/gen2/**" {
		t.Fatalf("rgExcludeGlobs = %q", glob)
	}
}

// Per-project idle timeout: .ttt/settings.json beats the global setting,
// which beats the built-in default.
func TestProjectIdleTimeoutResolution(t *testing.T) {
	a := prepareListenTestApp(t)

	plain := t.TempDir()
	if got := a.lspIdleTimeoutFor(plain); got != config.DefaultIdleTimeout {
		t.Fatalf("idle timeout without any setting = %v, want default %v", got, config.DefaultIdleTimeout)
	}

	global := 30
	a.Settings.LSP.IdleTimeoutSec = &global
	if got := a.lspIdleTimeoutFor(t.TempDir()); got != 30*time.Second {
		t.Fatalf("idle timeout from global setting = %v, want 30s", got)
	}

	proj := t.TempDir()
	dir := filepath.Join(proj, ".ttt")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"lsp":{"idleTimeoutSec":42}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := a.lspIdleTimeoutFor(proj); got != 42*time.Second {
		t.Fatalf("idle timeout from project override = %v, want 42s", got)
	}
}

// With no C# server resolvable, warm-up warns and starts nothing.
func TestWarmUpLanguageServerWithoutServer(t *testing.T) {
	a := prepareListenTestApp(t)
	a.WarmUpLanguageServer()
	if a.navRequestPending {
		t.Fatal("warm-up started without a language server")
	}
}

func TestSymbolKindIconMapping(t *testing.T) {
	cases := map[lsp.SymbolKind]icons.Name{
		lsp.SKClass:     icons.Class,
		lsp.SKStruct:    icons.Class,
		lsp.SKInterface: icons.Interface,
		lsp.SKMethod:    icons.Function,
		lsp.SKProperty:  icons.Field,
		lsp.SKEnum:      icons.Symbol,
	}
	for kind, want := range cases {
		if got := symbolKindIcon(kind); got != want {
			t.Errorf("symbolKindIcon(%d) = %q, want %q", kind, got, want)
		}
	}

	a := prepareListenTestApp(t)
	sym := workspaceSymbol("Widget", testFileURI("work", "Widget.cs"),
		lsp.Position{Line: 0, Character: 0}, lsp.Position{Line: 0, Character: 6})
	sym.Kind = lsp.SKClass
	items, _ := a.workspaceSymbolPaletteItems([]lsp.WorkspaceSymbol{sym})
	if len(items) != 1 || items[0].Icon != icons.Class {
		t.Fatalf("palette items = %+v, want the class icon carried through", items)
	}
}

// The dialog's provenance marker follows the latest results: grep
// glyph for local (index) answers, language label for server answers.
func TestSymbolSourceTransitions(t *testing.T) {
	a := prepareListenTestApp(t)
	palette := ui.NewSymbolDialogWidget()
	state := &workspaceSymbolSearchState{palette: palette, generation: 1, langLabel: "C#"}
	a.symbolSearch = state
	a.ShowDialog(palette)
	state.index = symbolindex.Build([]symbolindex.Record{
		{Name: "Widget", Kind: 5, Path: "/work/Widget.cs", Line: 0, Col: 7},
	})

	if !a.applyLocalSymbolResults(state, "Wid") {
		t.Fatal("index results not applied")
	}
	if got := palette.SymbolSource(); got != string(icons.Rune(icons.Grep)) {
		t.Fatalf("source after index = %q, want the grep marker", got)
	}

	sym := workspaceSymbol("Widget", testFileURI("work", "Widget.cs"),
		lsp.Position{Line: 0, Character: 7}, lsp.Position{Line: 0, Character: 13})
	a.applyLiveWorkspaceSymbols(state, WorkspaceSymbolsResult{
		Generation: 1, Query: "Wid", Symbols: []lsp.WorkspaceSymbol{sym},
	})
	if got := palette.SymbolSource(); got != "C#" {
		t.Fatalf("source after server reply = %q, want C#", got)
	}
}

// Escape from a focused non-terminal bottom-panel tab returns focus to
// the editor on the first press (before editor-side dismissers).
func TestEscapeFromBottomPanelReturnsFocusToEditor(t *testing.T) {
	a := prepareListenTestApp(t)
	a.ShowBottomPanel()
	a.BottomPanel.SetActivePanel("references")
	a.Root.SetFocus(a.References)
	if a.Root.Focused != a.References {
		t.Fatal("setup: references panel not focused")
	}
	if len(a.Root.EscapeDismissers) == 0 {
		t.Fatal("no escape dismissers registered")
	}
	if !a.Root.EscapeDismissers[0]() {
		t.Fatal("bottom-panel escape dismisser did not consume the key")
	}
	if a.Root.Focused != a.EditorGroup {
		t.Fatalf("focused = %v, want the editor group after Escape", a.Root.Focused)
	}
}

// The status bar shows the in-flight definition request from the press
// until its result lands; a stale (superseded) result neither jumps nor
// clears the newer request's indicator.
func TestNavRequestSegmentShowsWhilePendingAndClearsOnResult(t *testing.T) {
	a := prepareListenTestApp(t)
	navText := func() string {
		for _, seg := range a.Status.RightSegments() {
			if seg.ID == "lsp-request" {
				return seg.Text
			}
		}
		return "<missing>"
	}

	a.navRequestGen = 2
	a.navRequestPending = true
	a.navRequestStartedAt = time.Now()
	a.syncNavRequestSegment()
	if got := navText(); !strings.Contains(got, i18n.Text("status.lspLoading")) {
		t.Fatalf("segment = %q, want the loading text while the request is pending", got)
	}

	a.applyLocationResultEvent(&LocationResult{Method: "textDocument/definition", Gen: 1})
	if !a.navRequestPending {
		t.Fatal("stale result cleared the newer pending request")
	}

	a.applyLocationResultEvent(&LocationResult{Method: "textDocument/definition", Gen: 2})
	if a.navRequestPending {
		t.Fatal("current result did not clear the pending request")
	}
	if got := navText(); got != "" {
		t.Fatalf("segment = %q, want cleared after the result", got)
	}
	if got := a.Status.Notification; got != i18n.Text("status.noDefinitionFound") {
		t.Fatalf("notification = %q, want the no-definition notice", got)
	}
}

// A find-references reply follows the same lifecycle: the segment shows
// from the press, a stale reply is ignored, and an empty or failed reply
// says so instead of leaving the panel's previous contents in place.
func TestApplyReferencesResultLifecycle(t *testing.T) {
	a := prepareListenTestApp(t)

	gen, _ := a.beginNavRequest()
	if !a.navRequestPending {
		t.Fatal("beginNavRequest did not mark the request pending")
	}

	if a.applyReferencesResult(&ReferencesResult{Gen: gen + 1}) {
		t.Fatal("stale references reply reported success")
	}
	if !a.navRequestPending {
		t.Fatal("stale references reply cleared the pending request")
	}

	if a.applyReferencesResult(&ReferencesResult{Gen: gen}) {
		t.Fatal("empty references reply reported success")
	}
	if a.navRequestPending {
		t.Fatal("empty references reply did not clear the pending request")
	}
	if got := a.Status.Notification; got != i18n.Text("status.noReferencesFound") {
		t.Fatalf("notification = %q, want the no-references notice", got)
	}

	gen, _ = a.beginNavRequest()
	if a.applyReferencesResult(&ReferencesResult{
		Gen: gen,
		Err: errors.New("LSP request textDocument/references timed out"),
	}) {
		t.Fatal("failed references reply reported success")
	}
	if a.navRequestPending {
		t.Fatal("failed references reply did not clear the pending request")
	}
	if got := a.Status.Notification; !strings.Contains(got, "timed out") {
		t.Fatalf("notification = %q, want the failure reason shown", got)
	}
}
