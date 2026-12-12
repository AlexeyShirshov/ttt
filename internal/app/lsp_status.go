package app

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/eugenioenko/ttt/internal/i18n"
	"github.com/eugenioenko/ttt/internal/lsp"
	"github.com/eugenioenko/ttt/internal/term"
	"github.com/eugenioenko/ttt/internal/textwidth"
	"github.com/eugenioenko/ttt/internal/view"
	"github.com/eugenioenko/ttt/internal/widgets"

	"github.com/gdamore/tcell/v3"
)

func lspStatusMessage(err error) string {
	msg := err.Error()
	if textwidth.String(msg) > 60 {
		msg = textwidth.Truncate(msg, 60, "") + "…"
	}
	return i18n.Format("lsp.lsp", i18n.Args{"msg": msg})
}

// SyncLanguageSegment refreshes the language status bar segment. It is separate
// from syncStatus so a language server changing state asynchronously can update
// the indicator without the full status sync, which the event loop runs only on
// user input.
func (a *App) SyncLanguageSegment() {
	if a.EditorGroup.ActiveBuffer() == nil {
		a.Status.SetSegment(view.StatusSegment{ID: "language", Side: "right", Priority: 500, Text: ""})
		a.Status.SetSegment(view.StatusSegment{ID: "lsp", Side: "right", Priority: 501, Text: ""})
		return
	}

	lang := i18n.Text("lsp.plainText")
	if h := a.EditorGroup.Editor.Highlighter; h != nil {
		lang = h.Language()
	}
	a.Status.SetSegment(view.StatusSegment{
		ID: "language", Side: "right", Priority: 500,
		Text:    lang,
		OnClick: a.ShowLanguagePicker,
	})
	icon, iconStyle := a.lspStatusIcon(a.EditorGroup.ActiveFilePath(), a.EditorGroup.ActiveLanguage())
	if icon == "" {
		// No resolving document (welcome screen, untitled buffer, non-C#
		// file): a C# project in the workspace still gets its server
		// indicator from the workspace anchor. Cached only — the anchor
		// search itself runs in the background, never on this sync path.
		if anchor, _, found := a.cachedWorkspaceCSharpAnchor(); found {
			seed := anchor
			if !strings.EqualFold(filepath.Ext(seed), ".cs") {
				seed = filepath.Join(filepath.Dir(anchor), "anchor.cs")
			}
			if serverKey, _, resolved := a.lspResolve(seed, "csharp"); resolved {
				state, binaryOK := a.lspServerState(serverKey)
				icon, iconStyle = lspSegmentDisplay(state, binaryOK, a.lspServerBusy(serverKey), time.Now(), !a.navRequestPending)
			}
		}
	}
	a.Status.SetSegment(view.StatusSegment{
		ID: "lsp", Side: "right", Priority: 501, Attached: true,
		Text:    icon,
		Style:   iconStyle,
		OnClick: a.ShowOutputPanel,
	})
}

// lspStatusIcon reports the language server indicator for the status bar.
func (a *App) lspStatusIcon(filePath, lang string) (string, term.Style) {
	serverKey, _, configured := a.lspResolve(filePath, lang)
	if !configured {
		return "", 0
	}

	state, binaryOK := a.lspServerState(serverKey)
	// While an F12 request is in flight its own segment carries the
	// loading text; here the glyph alone avoids showing it twice.
	return lspSegmentDisplay(state, binaryOK, a.lspServerBusy(serverKey), time.Now(), !a.navRequestPending)
}

// lspServerBusy reports whether the server is still starting, loading
// its projects, or ready but not yet warmed by a completed
// implementations/references search. A finished F12 point lookup does
// not clear the last state, so the status bar never claims full
// readiness while the first solution-wide search would still take
// minutes.
func (a *App) lspServerBusy(serverKey string) bool {
	return a.LspManager != nil && (a.LspManager.ProjectInitPending(serverKey) || a.LspManager.ServerNotWarmed(serverKey))
}

// lspSegmentDisplay renders the status segment for a server state. While
// the server starts or its opened projects are still loading (Roslyn
// reports ready at initialize, long before project load finishes), the
// segment shows a blinking hollow circle plus loading text instead of a
// misleading filled "ready" circle; the off blink phase is a space so the
// segment width never changes.
func lspSegmentDisplay(state lsp.ServerState, binaryOK, pending bool, now time.Time, withText bool) (string, term.Style) {
	if state == lsp.ServerStarting || (state == lsp.ServerReady && pending) {
		glyph := "◌"
		if now.UnixMilli()/500%2 != 0 {
			glyph = " "
		}
		if !withText {
			// A nav request is in flight: its own segment (right after
			// this one) carries the loading text; stay empty here so
			// the indicator never appears in two places at once.
			return "", 0
		}
		return glyph + " " + i18n.Text("status.lspLoading"), 0
	}
	return lspIcon(state, binaryOK, now)
}

func (a *App) lspServerState(serverKey string) (state lsp.ServerState, binaryOK bool) {
	// The status bar syncs on every keystroke, so only stat the binary when its
	// presence is what the icon actually turns on.
	state = a.LspManager.State(serverKey)
	binaryOK = true
	if state == lsp.ServerStopped {
		if cfg := a.LspManager.ServerConfig(serverKey); len(cfg.Command) > 0 {
			_, err := exec.LookPath(cfg.Command[0])
			binaryOK = err == nil
		}
	}
	return state, binaryOK
}

func (a *App) ShowLSPServerLog() {
	path, lang := a.editorPathLang()
	serverKey, _, ok := a.lspResolve(path, lang)
	if path == "" || !ok {
		a.StatusNotify(i18n.Text("status.noLanguageServerForThisFile"))
		return
	}
	a.ShowOutputPanel()
	a.StatusNotify(fmt.Sprintf("%s: %s", serverKey, lspStateLabel(a.lspServerState(serverKey))))
}

func lspStateLabel(state lsp.ServerState, binaryOK bool) string {
	switch state {
	case lsp.ServerReady:
		return i18n.Text("lsp.running")
	case lsp.ServerStarting:
		return i18n.Text("lsp.starting")
	case lsp.ServerFailed:
		return i18n.Text("lsp.failed")
	}
	if !binaryOK {
		return i18n.Text("lsp.notInstalled")
	}
	return i18n.Text("lsp.notStarted")
}

// lspIcon maps a server state to its indicator: nothing before the server
// first starts, a blinking hollow circle while it starts (the activity tick
// redraws it), and a filled circle once ready. Every non-empty icon is
// single-width under both normal and East Asian width rules, so the segment
// does not shift as the state changes — ⊕, ● and ○ are ambiguous width and
// would.
func lspIcon(state lsp.ServerState, binaryOK bool, now time.Time) (string, term.Style) {
	switch state {
	case lsp.ServerReady:
		return "◉", 0
	case lsp.ServerStarting:
		if now.UnixMilli()/500%2 == 0 {
			return "◌", 0
		}
		// The off phase is a space, not empty: the segment keeps its width
		// while blinking, so the rest of the status bar never shifts.
		return " ", 0
	case lsp.ServerFailed:
		return "⚠", term.StyleDanger
	}

	// Not started — servers launch lazily on the first request, so there is
	// no indicator yet. A missing binary is the one failure knowable before
	// then, and ttt never even tries.
	if !binaryOK {
		return "⚠", term.StyleDanger
	}
	return "", 0
}

// LSPStateChanged tells the event loop a language server changed state.
type LSPStateChanged struct{}

// activityTick is the periodic redraw that keeps loading indicators moving
// (the symbol search spinner row and the starting state of the LSP status
// segment) while work is in flight. One timer is ever pending; ticks carry
// the generation they were scheduled for so a stale timer never reschedules.
type activityTick struct{ generation uint64 }

const activityTickInterval = 100 * time.Millisecond

func (a *App) activityNeeded() bool {
	if a.navRequestPending {
		return true
	}
	if a.symbolSearch != nil && a.symbolSearch.palette.SymbolsLoading() {
		return true
	}
	if a.LspManager == nil {
		return false
	}
	return a.LspManager.AnyStarting() || a.LspManager.AnyProjectInitPending() || a.LspManager.AnyNotWarmed()
}

// syncNavRequestSegment shows the in-flight definition-family request in
// the status bar from the moment it is pressed until its result lands.
func (a *App) syncNavRequestSegment() {
	text := ""
	if a.navRequestPending {
		text = string(widgets.SpinnerRune(time.Since(a.navRequestStartedAt))) + " " + i18n.Text("status.lspLoading")
	}
	// Priority 502 keeps the request segment right after the language
	// (500) and LSP (501) segments: loading text always sits at the same
	// place, whether it comes from this segment (request in flight) or
	// from the LSP segment (server busy, no request running).
	a.Status.SetSegment(view.StatusSegment{
		ID: "lsp-request", Side: "right", Priority: 502, Attached: true,
		Text: text,
	})
}

func (a *App) updateActivityTick() {
	if a.Screen == nil || !a.activityNeeded() || a.activityTickPending {
		return
	}
	a.activityTickPending = true
	a.activityTickGen++
	generation := a.activityTickGen
	screen := a.Screen
	time.AfterFunc(activityTickInterval, func() {
		_ = screen.PostEvent(tcell.NewEventInterrupt(&activityTick{generation: generation}))
	})
}

func (a *App) handleActivityTick(tick *activityTick) {
	if tick.generation != a.activityTickGen {
		return
	}
	a.activityTickPending = false
	a.maybeStartAutoWarmup()
	a.SyncLanguageSegment()
	a.syncNavRequestSegment()
	a.updateActivityTick()
}
