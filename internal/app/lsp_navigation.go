package app

import (
	"log/slog"
	"strings"
	"time"

	"github.com/eugenioenko/ttt/internal/i18n"
	"github.com/eugenioenko/ttt/internal/lsp"
	"github.com/eugenioenko/ttt/internal/ui"

	"github.com/gdamore/tcell/v3"
)

func (a *App) RequestRename(path, lang string, line, col int, newName string) {
	serverKey, _, ok := a.lspResolve(path, lang)
	if !ok {
		if lang != "" {
			a.StatusWarn(i18n.Format("status.languageServerIsNotConfigured", i18n.Args{"lang": lang}))
		}
		return
	}
	col = a.lspColumn(path, line, col)
	workDir := a.lspWorkDirFor(path, lang)
	go func() {
		client, err := a.LspManager.ClientForLanguage(serverKey, workDir)
		if err != nil {
			slog.Error("lsp client", "err", err)
			return
		}
		edit, err := client.Rename(FileURI(path), line, col, newName)
		if err != nil {
			slog.Error("lsp rename", "err", err)
			return
		}
		if edit != nil {
			_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&RenameResult{Edit: edit}))
		}
	}()
}

func (a *App) RequestReferences(path, lang string, line, col int) {
	serverKey, _, ok := a.lspResolve(path, lang)
	if !ok {
		if lang != "" {
			a.StatusWarn(i18n.Format("status.languageServerIsNotConfigured", i18n.Args{"lang": lang}))
		}
		return
	}
	col = a.lspColumn(path, line, col)
	workDir := a.lspWorkDirFor(path, lang)
	gen := a.beginNavRequest()
	go func() {
		client, err := a.LspManager.ClientForLanguage(serverKey, workDir)
		if err != nil {
			slog.Error("lsp client", "err", err)
			_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&ReferencesResult{Gen: gen, Err: err}))
			return
		}
		locs, err := client.References(FileURI(path), line, col, true)
		if err != nil {
			slog.Error("lsp references", "err", err)
			_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&ReferencesResult{Gen: gen, Err: err}))
			return
		}
		_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&ReferencesResult{Gen: gen, Locations: locs}))
	}()
}

// beginNavRequest marks a definition-family or references request in
// flight: the status-bar segment shows it from the press until its
// result lands instead of leaving a cold server load looking like a
// hang. It returns the request's generation.
func (a *App) beginNavRequest() uint64 {
	a.navRequestGen++
	gen := a.navRequestGen
	a.navRequestPending = true
	a.navRequestStartedAt = time.Now()
	a.syncNavRequestSegment()
	a.updateActivityTick()
	return gen
}

// finishNavRequest reports whether gen is the current request and, when
// it is, clears the pending segment. A stale result is ignored entirely
// so it neither jumps nor clears a newer request's indicator.
func (a *App) finishNavRequest(gen uint64) bool {
	if gen != 0 && gen != a.navRequestGen {
		return false
	}
	if gen != 0 && a.navRequestPending {
		a.navRequestPending = false
		a.syncNavRequestSegment()
		a.updateActivityTick()
	}
	return true
}

// applyReferencesResult applies a find-references reply: open the panel
// on locations, otherwise say so — an empty or failed reply must not
// leave the panel's previous contents looking like the answer.
func (a *App) applyReferencesResult(v *ReferencesResult) bool {
	if !a.finishNavRequest(v.Gen) {
		return false
	}
	if v.Err != nil {
		a.StatusWarn(lsp.SanitizeLSPText(v.Err.Error(), maxWorkspaceSymbolErrorRunes))
		return false
	}
	if len(v.Locations) == 0 {
		a.StatusNotify(i18n.Text("status.noReferencesFound"))
		return false
	}
	a.ShowReferences(v.Locations)
	return true
}

func (a *App) ShowReferences(locs []lsp.Location) {
	items := make([]ui.ReferenceItem, 0, len(locs))
	documents := make(map[string][]string)
	for _, loc := range locs {
		path := URIToPath(loc.URI)
		lines, ok := documents[path]
		if !ok {
			lines = a.lspLines(path)
			documents[path] = lines
		}
		var text string
		if line := loc.Range.Start.Line; line >= 0 && line < len(lines) {
			text = lines[line]
		}
		items = append(items, ui.ReferenceItem{
			File: path,
			Line: loc.Range.Start.Line,
			Col:  lsp.UTF16ToRune(text, loc.Range.Start.Character),
			Text: strings.TrimSpace(text),
		})
	}
	a.References.SetItems(items)
	a.BottomPanel.SetActivePanel("references")
	if !a.ContentSplit.ShowBottom {
		a.ShowBottomPanel()
	}
}

// applyLocationResultEvent applies a definition-family reply: jump on a
// location, otherwise say so — an empty or failed reply must not look like
// the keypress was ignored.
func (a *App) applyLocationResultEvent(v *LocationResult) bool {
	if !a.finishNavRequest(v.Gen) {
		return false
	}
	if v.Err != nil {
		a.StatusWarn(lsp.SanitizeLSPText(v.Err.Error(), maxWorkspaceSymbolErrorRunes))
		return false
	}
	if len(v.Locations) == 0 {
		switch v.Method {
		case "textDocument/implementation":
			a.StatusNotify(i18n.Text("status.noImplementationFound"))
		case "textDocument/typeDefinition":
			a.StatusNotify(i18n.Text("status.noTypeDefinitionFound"))
		default:
			a.StatusNotify(i18n.Text("status.noDefinitionFound"))
		}
		return false
	}
	// Several implementations: list them (in the references panel) instead
	// of jumping to whichever the server happened to return first.
	if v.Method == "textDocument/implementation" && len(v.Locations) > 1 {
		a.ShowReferences(v.Locations)
		return true
	}
	return a.applyLocationResult(v.Locations[0])
}

// applyLocationResult jumps to the first location of a completed
// definition/implementation/type-definition request and records the jump.
// It reports false when the target file cannot be opened.
func (a *App) applyLocationResult(loc lsp.Location) bool {
	return a.applyLocationResultAt(URIToPath(loc.URI), loc)
}

// applyLocationResultAt is applyLocationResult with an already-validated
// destination path: the caller (workspace-symbol selection) validates the
// URI once and passes the resulting path through, so selection never
// reparses the URI into a possibly different target. A failure notice can
// carry a long server-derived path, so it is sanitized and capped before
// display.
func (a *App) applyLocationResultAt(path string, loc lsp.Location) bool {
	before, ok := a.currentNavPosition()
	if err := a.EditorGroup.OpenFile(path); err != nil {
		a.StatusWarn(lsp.SanitizeLSPText(err.Error(), maxWorkspaceSymbolErrorRunes))
		return false
	}
	pos := lsp.PositionToRunes(a.lspLines(path), loc.Range.Start)
	a.EditorGroup.GoToLineCol(pos.Line+1, pos.Character+1)
	a.recordNavigationJump(before, ok)
	a.Root.SetFocus(a.EditorGroup)
	return true
}

func (a *App) RequestDefinition(path, lang string, line, col int) {
	a.requestLocation("textDocument/definition", path, lang, line, col)
}

func (a *App) RequestImplementation(path, lang string, line, col int) {
	a.requestLocation("textDocument/implementation", path, lang, line, col)
}

func (a *App) RequestTypeDefinition(path, lang string, line, col int) {
	a.requestLocation("textDocument/typeDefinition", path, lang, line, col)
}

func (a *App) requestLocation(method, path, lang string, line, col int) {
	serverKey, _, ok := a.lspResolve(path, lang)
	if !ok {
		if lang != "" {
			a.StatusWarn(i18n.Format("status.languageServerIsNotConfigured", i18n.Args{"lang": lang}))
		}
		return
	}
	col = a.lspColumn(path, line, col)
	workDir := a.lspWorkDirFor(path, lang)
	gen := a.beginNavRequest()
	go func() {
		client, err := a.LspManager.ClientForLanguage(serverKey, workDir)
		if err != nil {
			slog.Error("lsp client", "err", err)
			_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&LocationResult{Method: method, Gen: gen, Err: err}))
			return
		}
		var locs []lsp.Location
		var reqErr error
		switch method {
		case "textDocument/definition":
			locs, reqErr = client.Definition(FileURI(path), line, col)
		case "textDocument/implementation":
			locs, reqErr = client.Implementation(FileURI(path), line, col)
		case "textDocument/typeDefinition":
			locs, reqErr = client.TypeDefinition(FileURI(path), line, col)
		}
		if reqErr != nil {
			slog.Error("lsp "+method, "err", reqErr)
			_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&LocationResult{Method: method, Gen: gen, Err: reqErr}))
			return
		}
		_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&LocationResult{Method: method, Gen: gen, Locations: locs}))
	}()
}
