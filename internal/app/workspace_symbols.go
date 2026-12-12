package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/eugenioenko/ttt/internal/asynctask"
	"github.com/eugenioenko/ttt/internal/config"
	"github.com/eugenioenko/ttt/internal/i18n"
	"github.com/eugenioenko/ttt/internal/icons"
	"github.com/eugenioenko/ttt/internal/lsp"
	"github.com/eugenioenko/ttt/internal/search"
	"github.com/eugenioenko/ttt/internal/symbolindex"
	"github.com/eugenioenko/ttt/internal/ui"
	"github.com/eugenioenko/ttt/internal/widgets"

	"github.com/gdamore/tcell/v3"
)

type WorkspaceSymbolsResult struct {
	Symbols    []lsp.WorkspaceSymbol
	Err        error
	Generation uint64
	Query      string
}

// maxWorkspaceSymbolPickerEntries bounds the dialog entries built for one
// reply, independent of how many records the caller already holds.
const maxWorkspaceSymbolPickerEntries = 1000

// maxWorkspaceSymbolPickerRecords bounds how many records the picker will
// even examine for one reply, so a direct caller supplying arbitrarily many
// rejected records cannot make it scan unbounded input. The RPC path already
// supplies at most the client's 1000-record ceiling; this bounds the rest.
const maxWorkspaceSymbolPickerRecords = 10000

const (
	maxWorkspaceSymbolLabelRunes = 1024
	maxWorkspaceSymbolNameRunes  = 256
	maxWorkspaceSymbolErrorRunes = 512
)

// The debounce is deliberately human-scale: on a slow server every fired
// query costs minutes and abandoned searches keep consuming it, so typing
// pauses under half a second must not launch one.
const workspaceSymbolQueryDelay = 500 * time.Millisecond

// workspaceCSharpAnchor returns a C# seed file and its workspace root for
// starting the Roslyn server when no C# document is the resolution context
// (no file open, or a non-C# file active). Positive results are cached per
// workspace root set; negative results expire quickly so a project created
// while the editor runs is still found.
func (a *App) workspaceCSharpAnchor() (string, string, bool) {
	if a.Workspace == nil {
		return "", "", false
	}
	roots := a.Workspace.Paths()
	key := strings.Join(roots, "\x00")
	if a.anchorCacheKey != key || (!a.anchorFound && time.Since(a.anchorCheckedAt) >= 10*time.Second) {
		a.anchorCacheKey = key
		a.anchorPath, a.anchorRoot, a.anchorFound = lsp.FindCSharpAnchor(context.Background(), roots)
		a.anchorCheckedAt = time.Now()
	}
	return a.anchorPath, a.anchorRoot, a.anchorFound
}

type anchorRefreshResult struct {
	key   string
	path  string
	root  string
	found bool
}

// cachedWorkspaceCSharpAnchor returns the last anchor lookup without ever
// walking the tree on the caller's goroutine: the status-bar sync path
// calls it on every frame, and a synchronous search there stalls startup
// and typing on large or absent-anchor workspaces. A stale or missing
// cache schedules one background refresh and serves the stale value.
func (a *App) cachedWorkspaceCSharpAnchor() (string, string, bool) {
	if a.Workspace == nil {
		return "", "", false
	}
	roots := a.Workspace.Paths()
	key := strings.Join(roots, "\x00")
	stale := a.anchorCacheKey != key || (!a.anchorFound && time.Since(a.anchorCheckedAt) >= 10*time.Second)
	if stale {
		a.startAnchorRefresh(key, roots)
		if a.anchorCacheKey != key {
			return "", "", false
		}
	}
	if a.anchorCacheKey != key {
		return "", "", false
	}
	return a.anchorPath, a.anchorRoot, a.anchorFound
}

func (a *App) startAnchorRefresh(key string, roots []string) {
	if a.anchorRefreshActive {
		return
	}
	a.anchorRefreshActive = true
	snapshot := append([]string(nil), roots...)
	task := NewTask[anchorRefreshResult](a, asynctask.TaskOptions{})
	a.anchorRefreshTask = task
	task.Schedule(func(ctx context.Context) (anchorRefreshResult, error) {
		path, root, found := lsp.FindCSharpAnchor(ctx, snapshot)
		return anchorRefreshResult{key: key, path: path, root: root, found: found}, nil
	}, func(result anchorRefreshResult, err error) {
		a.anchorRefreshActive = false
		if err != nil {
			return
		}
		current := ""
		if a.Workspace != nil {
			current = strings.Join(a.Workspace.Paths(), "\x00")
		}
		if result.key != current {
			return
		}
		a.anchorCacheKey = result.key
		a.anchorPath, a.anchorRoot, a.anchorFound = result.path, result.root, result.found
		a.anchorCheckedAt = time.Now()
		a.SyncLanguageSegment()
	})
}

type workspaceSymbolSearchState struct {
	palette     *ui.SelectDialogWidget
	task        *asynctask.Task[WorkspaceSymbolsResult]
	previewTask *asynctask.Task[[]lsp.WorkspaceSymbol]
	serverKey   string
	workDir     string
	generation  uint64
	shown       []lsp.WorkspaceSymbol
	// cacheQuery/cacheSymbols hold the last successful server reply so a
	// refined query (its prefix extended) can be answered locally at once
	// while the authoritative server query refreshes in the background.
	cacheQuery   string
	cacheSymbols []lsp.WorkspaceSymbol
	// Persistent C# source index (symbolindex), loaded/scanned on dialog
	// open and saved to disk; queries answer from it instantly while the
	// server query refreshes in the background.
	index        *symbolindex.Index
	store        *symbolindex.Store
	storePath    string
	roots        []string
	csharp       bool
	langLabel    string
	ext          string
	currentQuery string
	// answeredGeneration is the generation whose server reply (success
	// or failure) has been applied; the index scan uses it to avoid
	// publishing local results over a completed request.
	answeredGeneration uint64
}

type symbolIndexResult struct {
	index *symbolindex.Index
	store *symbolindex.Store
	stats symbolindex.ScanStats
}

// ShowWorkspaceSymbolSearch opens a live search dialog: typing a query asks
// the active file's language server for workspace/symbol matches
// (debounced, with the previous query cancelled) and the results appear in
// the list as they arrive.
func (a *App) ShowWorkspaceSymbolSearch() {
	if a.Root.HasModalOverlay() || a.symbolSearch != nil {
		return
	}
	path, lang := a.editorPathLang()
	var serverKey, workDir string
	csharp := false
	ok := false
	langLabel := lang
	if path != "" {
		serverKey, _, ok = a.lspResolve(path, lang)
	}
	ext := ""
	if ok {
		workDir = a.lspWorkDirFor(path, lang)
		csharp = lang == "csharp" || strings.EqualFold(filepath.Ext(path), ".cs")
		ext = filepath.Ext(path)
	} else if anchor, root, found := a.workspaceCSharpAnchor(); found {
		langLabel = "C#"
		// No C# document needs to be open: a solution, project, or C# source
		// anywhere in the workspace starts the server for that root. The
		// seed path only carries the .cs extension the server's languages
		// map keys on; it is never opened.
		seed := anchor
		if !strings.EqualFold(filepath.Ext(seed), ".cs") {
			seed = filepath.Join(filepath.Dir(anchor), "anchor.cs")
		}
		if key, _, resolved := a.lspResolve(seed, "csharp"); resolved {
			serverKey, workDir, ok = key, root, true
			csharp = true
			ext = ".cs"
		}
	}
	if !ok {
		warnLang := lang
		if warnLang == "" {
			warnLang = "csharp"
		}
		a.StatusWarn(i18n.Format("status.languageServerIsNotConfigured", i18n.Args{"lang": warnLang}))
		return
	}
	palette := ui.NewSymbolDialogWidget()
	palette.Borders = a.Borders
	palette.Icons = a.Settings.Appearance.Icons
	palette.Input.ControlModifiers = &a.Root.ControlModifiers
	state := &workspaceSymbolSearchState{
		palette:   palette,
		serverKey: serverKey,
		workDir:   workDir,
		task:      NewTask[WorkspaceSymbolsResult](a, asynctask.TaskOptions{Delay: workspaceSymbolQueryDelay}),
		csharp:    csharp,
		langLabel: langLabel,
		ext:       ext,
	}
	if a.Workspace != nil {
		state.roots = a.Workspace.Paths()
	}
	state.storePath = symbolindex.StorePath(config.UserConfigDir(), state.roots)
	if a.symbolIndex != nil && a.symbolIndexKey == symbolIndexRootsKey(state.roots) {
		state.index = a.symbolIndex
		state.store = a.symbolStore
		state.storePath = a.symbolStorePath
	}
	a.symbolSearch = state
	palette.OnSymbolQuery = func(query string) {
		a.scheduleWorkspaceSymbolQuery(state, query)
	}
	palette.OnSymbolSelect = func(id string) {
		idx, err := strconv.Atoi(id)
		if err != nil || idx < 0 || idx >= len(state.shown) {
			return
		}
		sym := state.shown[idx]
		a.dismissWorkspaceSymbolSearch()
		dest, ok := lsp.FilePathFromURI(sym.Location.URI)
		if !ok {
			return
		}
		a.applyLocationResultAt(dest, sym.Location)
	}
	palette.OnDismiss = func() {
		a.dismissWorkspaceSymbolSearch()
	}
	a.ShowDialog(palette)
	if state.csharp {
		a.startSymbolIndexScan(state)
	}
}

// startSymbolIndexScan loads the persistent C# symbol index for the
// workspace and rescans changed sources on a background task. It runs only
// on dialog use: file changes are picked up by the mtime/size check here,
// never by a watcher.
func symbolIndexRootsKey(roots []string) string {
	return strings.Join(roots, "\x00")
}

// startSymbolIndexScan loads the persistent C# symbol index for the
// workspace and rescans changed sources on a background task. It runs only
// on dialog use: file changes are picked up by the mtime/size check here,
// never by a watcher. The scan is owned by the app, not the dialog:
// closing the search mid-scan does not cancel it, and the result lands in
// the app-level cache for the next dialog.
func (a *App) startSymbolIndexScan(state *workspaceSymbolSearchState) {
	if a.symbolIndexActive {
		return
	}
	roots := state.roots
	path := state.storePath
	if path == "" {
		path = symbolindex.StorePath(config.UserConfigDir(), roots)
	}
	key := symbolIndexRootsKey(roots)
	serverKey := state.serverKey
	excludeDirs := a.effectiveScanExcludes(roots)
	a.symbolIndexActive = true
	task := NewTask[symbolIndexResult](a, asynctask.TaskOptions{})
	a.symbolIndexTask = task
	a.LogOutput("info", "lsp:"+serverKey, "building symbol index from workspace sources…")
	task.Schedule(func(ctx context.Context) (symbolIndexResult, error) {
		store, loadErr := symbolindex.Load(path)
		if loadErr != nil {
			a.LogOutputAsync("warn", "lsp:"+serverKey, "symbol index load failed, rebuilding: "+lsp.SanitizeLSPText(loadErr.Error(), maxWorkspaceSymbolErrorRunes))
		}
		stats, err := symbolindex.Scan(ctx, roots, store, excludeDirs)
		if err != nil {
			return symbolIndexResult{}, err
		}
		if stats.Changed {
			if err := store.Save(path); err != nil {
				a.LogOutputAsync("warn", "lsp:"+serverKey, "symbol index save failed: "+lsp.SanitizeLSPText(err.Error(), maxWorkspaceSymbolErrorRunes))
			}
		}
		return symbolIndexResult{index: symbolindex.Build(store.Records()), store: store, stats: stats}, nil
	}, func(result symbolIndexResult, err error) {
		a.symbolIndexActive = false
		if a.symbolIndexTask == task {
			a.symbolIndexTask = nil
			a.releaseTask(task)
		}
		if err != nil {
			a.LogOutput("warn", "lsp:"+serverKey, "symbol index scan failed: "+lsp.SanitizeLSPText(err.Error(), maxWorkspaceSymbolErrorRunes))
			return
		}
		a.symbolIndex = result.index
		a.symbolStore = result.store
		a.symbolStorePath = path
		a.symbolIndexKey = key
		a.LogOutput("info", "lsp:"+serverKey, fmt.Sprintf("symbol index ready: %d symbols (%d parsed, %d reused)", result.index.Len(), result.stats.Parsed, result.stats.Reused))
		cur := a.symbolSearch
		if cur == nil || !cur.csharp || symbolIndexRootsKey(cur.roots) != key {
			return
		}
		cur.store = result.store
		cur.storePath = path
		cur.index = result.index
		// Install the index always, but only publish its preview while
		// the server query for the current text is still pending: a
		// scan finishing after the authoritative reply must not
		// replace it with local matches.
		if cur.currentQuery != "" && cur.answeredGeneration != cur.generation {
			if a.applyLocalSymbolResults(cur, cur.currentQuery) {
				cur.palette.SetSymbolsLoading(true)
			}
		}
	})
}

func (a *App) dismissWorkspaceSymbolSearch() {
	state := a.symbolSearch
	if state == nil {
		a.DismissDialog()
		return
	}
	a.symbolSearch = nil
	if state.task != nil {
		a.releaseTask(state.task)
	}
	if state.previewTask != nil {
		a.releaseTask(state.previewTask)
	}
	// The index scan task is app-owned and deliberately not released here:
	// closing the dialog must not abort a scan whose result the next
	// dialog will reuse.
	a.DismissDialog()
}

func (a *App) scheduleWorkspaceSymbolQuery(state *workspaceSymbolSearchState, query string) {
	if a.symbolSearch != state || a.Root.TopOverlayWidget() != state.palette {
		return
	}
	state.generation++
	generation := state.generation
	state.currentQuery = query
	if strings.TrimSpace(query) == "" {
		state.shown = nil
		state.palette.SetSymbols(nil)
		state.palette.SetSymbolSource("")
		state.palette.SetSymbolsLoading(false)
		if state.task != nil {
			state.task.Stop()
		}
		if state.previewTask != nil {
			state.previewTask.Stop()
		}
		return
	}
	// Local answers (persistent index, then the last server reply) show
	// instantly; the server query below still runs and replaces them.
	// While the index is still building, a ripgrep declaration scan
	// previews results in the meantime.
	if !a.applyLocalSymbolResults(state, query) && state.csharp {
		a.scheduleRipgrepPreview(state, generation, query)
	}
	state.palette.SetSymbolsLoading(true)
	a.updateActivityTick()
	serverKey, workDir := state.serverKey, state.workDir
	state.task.Schedule(func(ctx context.Context) (WorkspaceSymbolsResult, error) {
		result := WorkspaceSymbolsResult{Generation: generation, Query: query}
		client, err := a.LspManager.ClientForLanguageCurrent(serverKey, workDir, func() bool {
			return ctx.Err() == nil
		})
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("lsp client", "err", lsp.SanitizeLSPText(err.Error(), maxWorkspaceSymbolErrorRunes))
			}
			result.Err = err
			return result, nil
		}
		if !client.SupportsWorkspaceSymbols() {
			result.Err = errors.New(i18n.Text("status.workspaceSymbolsNotSupported"))
			return result, nil
		}
		symbols, err := client.WorkspaceSymbols(ctx, query)
		if err != nil && ctx.Err() == nil {
			slog.Error("lsp workspace/symbol", "err", lsp.SanitizeLSPText(err.Error(), maxWorkspaceSymbolErrorRunes))
		}
		result.Symbols, result.Err = symbols, err
		return result, nil
	}, func(result WorkspaceSymbolsResult, _ error) {
		a.applyLiveWorkspaceSymbols(state, result)
	})
}

func (a *App) applyLiveWorkspaceSymbols(state *workspaceSymbolSearchState, result WorkspaceSymbolsResult) {
	if a.symbolSearch != state || result.Generation != state.generation || a.Root.TopOverlayWidget() != state.palette {
		return
	}
	state.answeredGeneration = result.Generation
	state.palette.SetSymbolsLoading(false)
	a.updateActivityTick()
	if result.Err != nil {
		message := lsp.SanitizeLSPText(result.Err.Error(), maxWorkspaceSymbolErrorRunes)
		a.LogOutput("error", "lsp:"+state.serverKey, "workspace symbol search failed: "+message)
		state.palette.SetSymbolError(message)
		a.StatusWarn(message)
		return
	}
	items, shown := a.workspaceSymbolPaletteItems(result.Symbols)
	state.shown = shown
	if result.Query != "" {
		state.cacheQuery = result.Query
		state.cacheSymbols = shown
	}
	state.palette.SetSymbols(items)
	state.palette.SetSymbolSource(state.serverSourceLabel())
	a.LogOutput("info", "lsp:"+state.serverKey, fmt.Sprintf("workspace symbol search returned %d symbols", len(shown)))
	a.mergeSymbolsIntoIndex(state, shown)
}

// applyLocalSymbolResults shows the best local answer for query — the
// persistent index first, then a refinement of the last server reply —
// and reports whether anything was shown. The authoritative server reply
// replaces it when it arrives.
func (a *App) applyLocalSymbolResults(state *workspaceSymbolSearchState, query string) bool {
	if state.index != nil {
		if recs := state.index.Search(query, 250); len(recs) > 0 {
			shown := workspaceSymbolsFromRecords(recs)
			state.shown = shown
			state.palette.SetSymbols(a.workspaceSymbolPaletteItemsFromShown(shown))
			state.palette.SetSymbolSource(localSymbolSource())
			return true
		}
	}
	if state.cacheQuery != "" && len(state.cacheSymbols) > 0 && strings.HasPrefix(query, state.cacheQuery) {
		refined := state.cacheSymbols
		if query != state.cacheQuery {
			refined = filterCachedWorkspaceSymbols(state.cacheSymbols, query)
		}
		if len(refined) > 0 {
			state.shown = refined
			state.palette.SetSymbols(a.workspaceSymbolPaletteItemsFromShown(refined))
			state.palette.SetSymbolSource(state.serverSourceLabel())
			return true
		}
	}
	return false
}

// localSymbolSource is the provenance marker for results answered
// locally (persistent index or ripgrep preview) rather than by the
// language server.
func localSymbolSource() string {
	return string(icons.Rune(icons.Grep))
}

// serverSourceLabel is the provenance marker for authoritative server
// results: the queried file's glyph when available, else the language
// label (e.g. "C#").
func (s *workspaceSymbolSearchState) serverSourceLabel() string {
	if g := serverSourceGlyph(s.ext, s.langLabel); g != "" {
		return g
	}
	return "LSP"
}

// scheduleRipgrepPreview scans type declarations with ripgrep for a
// query the persistent index cannot answer yet (still building). The
// preview is generation-guarded and yields to index/server results.
func (a *App) scheduleRipgrepPreview(state *workspaceSymbolSearchState, generation uint64, query string) {
	if state.previewTask == nil {
		state.previewTask = NewTask[[]lsp.WorkspaceSymbol](a, asynctask.TaskOptions{})
	}
	roots := state.roots
	excludes := a.effectiveScanExcludes(roots)
	state.previewTask.Schedule(func(ctx context.Context) ([]lsp.WorkspaceSymbol, error) {
		return a.ripgrepDeclarationSymbols(ctx, roots, excludes, query), nil
	}, func(symbols []lsp.WorkspaceSymbol, _ error) {
		a.applyRipgrepPreview(state, generation, symbols)
	})
}

func (a *App) applyRipgrepPreview(state *workspaceSymbolSearchState, generation uint64, symbols []lsp.WorkspaceSymbol) bool {
	if a.symbolSearch != state || generation != state.generation || a.Root.TopOverlayWidget() != state.palette {
		return false
	}
	if state.answeredGeneration == generation {
		return false
	}
	if state.index != nil || len(state.palette.Items) > 0 || len(symbols) == 0 {
		return false
	}
	shown := a.validatedWorkspaceSymbols(symbols)
	if len(shown) == 0 {
		return false
	}
	state.shown = shown
	state.palette.SetSymbols(a.workspaceSymbolPaletteItemsFromShown(shown))
	state.palette.SetSymbolSource(localSymbolSource())
	// The server query is still in flight; keep its spinner state.
	state.palette.SetSymbolsLoading(true)
	a.updateActivityTick()
	return true
}

// ripgrepDeclarationSymbols finds C# type declarations whose name
// contains the query (case-insensitive), sorted by path and position.
func (a *App) ripgrepDeclarationSymbols(ctx context.Context, roots, excludes []string, query string) []lsp.WorkspaceSymbol {
	q := strings.TrimSpace(query)
	if q == "" || len(roots) == 0 {
		return nil
	}
	pattern := `(?i)\b(class|interface|struct|record|enum)\s+\w*` + regexp.QuoteMeta(q)
	found, err := search.FindAllMatches(ctx, search.Options{
		CaseSensitive: false,
		UseRegex:      true,
		Include:       "*.cs",
		Exclude:       rgExcludeGlobs(excludes),
		Query:         pattern,
	}, roots)
	if err != nil || len(found) == 0 {
		return nil
	}
	flat := make([]search.Match, 0, len(found))
	for _, ms := range found {
		flat = append(flat, ms...)
	}
	sort.Slice(flat, func(i, j int) bool {
		if flat[i].FilePath != flat[j].FilePath {
			return flat[i].FilePath < flat[j].FilePath
		}
		if flat[i].LineNum != flat[j].LineNum {
			return flat[i].LineNum < flat[j].LineNum
		}
		return flat[i].ColStart < flat[j].ColStart
	})
	var symbols []lsp.WorkspaceSymbol
	for _, m := range flat {
		if len(symbols) >= 250 {
			break
		}
		name, kind, col, ok := declarationNameAt(m.LineText, q)
		if !ok {
			continue
		}
		symbols = append(symbols, lsp.WorkspaceSymbol{
			Name: name,
			Kind: kind,
			Location: lsp.Location{
				URI: lsp.FileURI(m.FilePath),
				Range: lsp.Range{
					Start: lsp.Position{Line: m.LineNum - 1, Character: lsp.RuneToUTF16(m.LineText, col)},
					End:   lsp.Position{Line: m.LineNum - 1, Character: lsp.RuneToUTF16(m.LineText, col+len([]rune(name)))},
				},
			},
		})
	}
	return symbols
}

// declarationNameAt finds the type name following a type keyword in a
// line whose name contains query (case-insensitive), returning the name,
// its symbol kind, and the name's rune column.
func declarationNameAt(lineText, query string) (string, lsp.SymbolKind, int, bool) {
	runes := []rune(lineText)
	type tok struct {
		text string
		col  int
	}
	var toks []tok
	for i := 0; i < len(runes); {
		r := runes[i]
		if r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r > 127 {
			j := i
			for j < len(runes) {
				c := runes[j]
				if c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c > 127 {
					j++
					continue
				}
				break
			}
			toks = append(toks, tok{text: string(runes[i:j]), col: i})
			i = j
			continue
		}
		i++
	}
	lowerQuery := strings.ToLower(query)
	for i, tk := range toks {
		var kind lsp.SymbolKind
		switch strings.ToLower(tk.text) {
		case "class":
			kind = lsp.SKClass
		case "interface":
			kind = lsp.SKInterface
		case "struct":
			kind = lsp.SKStruct
		case "enum":
			kind = lsp.SKEnum
		case "record":
			kind = lsp.SKClass
		default:
			continue
		}
		j := i + 1
		if strings.EqualFold(tk.text, "record") && j < len(toks) && (strings.EqualFold(toks[j].text, "struct") || strings.EqualFold(toks[j].text, "class")) {
			if strings.EqualFold(toks[j].text, "struct") {
				kind = lsp.SKStruct
			}
			j++
		}
		if j >= len(toks) {
			continue
		}
		nameTok := toks[j]
		if strings.Contains(strings.ToLower(nameTok.text), lowerQuery) {
			return nameTok.text, kind, nameTok.col, true
		}
	}
	return "", 0, 0, false
}

// symbolKindIcon maps an LSP symbol kind to the row icon shown in the
// goto-symbol list. Structs share the class diamond (no distinct
// single-width glyph exists for them); enums use the generic symbol.
func symbolKindIcon(kind lsp.SymbolKind) icons.Name {
	switch kind {
	case lsp.SKClass, lsp.SKStruct:
		return icons.Class
	case lsp.SKInterface:
		return icons.Interface
	case lsp.SKMethod, lsp.SKFunction, lsp.SKConstructor:
		return icons.Function
	case lsp.SKProperty, lsp.SKField, lsp.SKEnumMember, lsp.SKEvent:
		return icons.Field
	case lsp.SKVariable:
		return icons.Variable
	case lsp.SKConstant:
		return icons.Constant
	case lsp.SKModule, lsp.SKPackage, lsp.SKNamespace:
		return icons.Module
	case lsp.SKString:
		return icons.String
	default:
		return icons.Symbol
	}
}

func workspaceSymbolsFromRecords(records []symbolindex.Record) []lsp.WorkspaceSymbol {
	out := make([]lsp.WorkspaceSymbol, len(records))
	for i, rec := range records {
		out[i] = lsp.WorkspaceSymbol{
			Name:          rec.Name,
			Kind:          lsp.SymbolKind(rec.Kind),
			ContainerName: rec.Container,
			Location: lsp.Location{
				URI: lsp.FileURI(rec.Path),
				Range: lsp.Range{
					Start: lsp.Position{Line: rec.Line, Character: rec.Col},
					End:   lsp.Position{Line: rec.EndLine, Character: rec.EndCol},
				},
			},
		}
	}
	return out
}

// enrichableIndexPath reports whether a server-returned path belongs in
// the local index: a .cs file under a workspace root that the scan
// policy would index (not hidden, not built-in or configured excluded).
// Authoritative rows stay visible regardless; this filters only what
// gets folded into the local store.
func (a *App) enrichableIndexPath(roots []string, path string) bool {
	if !strings.EqualFold(filepath.Ext(path), ".cs") {
		return false
	}
	excluded := warmupExcludeSet(a.effectiveScanExcludes(roots))
	for _, root := range roots {
		rel, err := filepath.Rel(root, path)
		if err != nil || strings.HasPrefix(rel, "..") {
			continue
		}
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			if skippedWarmupDir(part, excluded) {
				return false
			}
		}
		return true
	}
	return false
}

// mergeSymbolsIntoIndex folds authoritative server symbols into the
// persistent store (records the text scan may have missed or placed
// slightly differently) and saves when anything actually changed.
func (a *App) mergeSymbolsIntoIndex(state *workspaceSymbolSearchState, shown []lsp.WorkspaceSymbol) {
	if state.store == nil || state.storePath == "" {
		return
	}
	records := make([]symbolindex.Record, 0, len(shown))
	for _, sym := range shown {
		path, ok := lsp.FilePathFromURI(sym.Location.URI)
		if !ok || !a.enrichableIndexPath(state.roots, path) {
			continue
		}
		records = append(records, symbolindex.Record{
			Name: sym.Name, Kind: int(sym.Kind), Container: sym.ContainerName, Path: path,
			Line: sym.Location.Range.Start.Line, Col: sym.Location.Range.Start.Character,
			EndLine: sym.Location.Range.End.Line, EndCol: sym.Location.Range.End.Character,
		})
	}
	if len(records) == 0 || !state.store.Merge(records) {
		return
	}
	if err := state.store.Save(state.storePath); err != nil {
		a.LogOutput("warn", "lsp:"+state.serverKey, "symbol index save failed: "+lsp.SanitizeLSPText(err.Error(), maxWorkspaceSymbolErrorRunes))
		return
	}
	state.index = symbolindex.Build(state.store.Records())
	if state.store == a.symbolStore {
		a.symbolIndex = state.index
	}
}

func (a *App) RequestWorkspaceSymbols(path, lang, query string) {
	serverKey, _, ok := a.lspResolve(path, lang)
	if !ok {
		if lang != "" {
			a.StatusWarn(i18n.Format("status.languageServerIsNotConfigured", i18n.Args{"lang": lang}))
		}
		return
	}
	workDir := a.lspWorkDirFor(path, lang)
	go func() {
		client, err := a.LspManager.ClientForLanguage(serverKey, workDir)
		if err != nil {
			slog.Error("lsp client", "err", lsp.SanitizeLSPText(err.Error(), maxWorkspaceSymbolErrorRunes))
			_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&WorkspaceSymbolsResult{Err: err}))
			return
		}
		if !client.SupportsWorkspaceSymbols() {
			_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&WorkspaceSymbolsResult{Err: errors.New(i18n.Text("status.workspaceSymbolsNotSupported"))}))
			return
		}
		symbols, err := client.WorkspaceSymbols(context.Background(), query)
		if err != nil {
			slog.Error("lsp workspace/symbol", "err", lsp.SanitizeLSPText(err.Error(), maxWorkspaceSymbolErrorRunes))
		}
		_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&WorkspaceSymbolsResult{Symbols: symbols, Err: err}))
	}()
}

func (a *App) applyWorkspaceSymbolsResult(v *WorkspaceSymbolsResult) {
	if v.Err != nil {
		a.StatusWarn(lsp.SanitizeLSPText(v.Err.Error(), maxWorkspaceSymbolErrorRunes))
		return
	}
	if len(v.Symbols) == 0 {
		a.StatusNotify(i18n.Text("status.noWorkspaceSymbolsFound"))
		return
	}
	a.ShowWorkspaceSymbols(v.Symbols)
}

// ShowWorkspaceSymbols lists workspace/symbol matches; selecting one opens
// its file (even when it was not open) and jumps to the symbol. Listing or
// cancelling opens nothing. Records with an unsupported target URI or an
// invalid position never reach the picker, and at most
// maxWorkspaceSymbolPickerEntries entries are built.
func (a *App) ShowWorkspaceSymbols(symbols []lsp.WorkspaceSymbol) {
	items, shown := a.workspaceSymbolPicker(symbols)
	if len(items) == 0 {
		a.StatusNotify(i18n.Text("status.noWorkspaceSymbolsFound"))
		return
	}
	a.ShowSelectDialog(i18n.Text("command.goToWorkspaceSymbol"), items, func(id string) {
		idx, err := strconv.Atoi(id)
		if err != nil || idx < 0 || idx >= len(shown) {
			return
		}
		// Selection opens the destination validated here, passed through
		// directly — the URI is never reparsed into a different target.
		path, ok := lsp.FilePathFromURI(shown[idx].Location.URI)
		if !ok {
			return
		}
		a.applyLocationResultAt(path, shown[idx].Location)
	}, nil)
}

func (a *App) workspaceSymbolPicker(symbols []lsp.WorkspaceSymbol) ([]widgets.SelectItem, []lsp.WorkspaceSymbol) {
	shown := a.validatedWorkspaceSymbols(symbols)
	items := make([]widgets.SelectItem, 0, len(shown))
	for i, sym := range shown {
		label := fmt.Sprintf("%s — %s:%d", sym.Name, a.workspaceSymbolDetail(sym), sym.Location.Range.Start.Line+1)
		label = lsp.SanitizeLSPText(label, maxWorkspaceSymbolLabelRunes)
		items = append(items, widgets.SelectItem{ID: strconv.Itoa(i), Label: label})
	}
	return items, shown
}

func (a *App) workspaceSymbolPaletteItems(symbols []lsp.WorkspaceSymbol) ([]ui.PaletteItem, []lsp.WorkspaceSymbol) {
	shown := a.validatedWorkspaceSymbols(symbols)
	return a.workspaceSymbolPaletteItemsFromShown(shown), shown
}

func (a *App) workspaceSymbolPaletteItemsFromShown(shown []lsp.WorkspaceSymbol) []ui.PaletteItem {
	items := make([]ui.PaletteItem, 0, len(shown))
	for i, sym := range shown {
		detail := fmt.Sprintf("%s:%d", a.workspaceSymbolDetail(sym), sym.Location.Range.Start.Line+1)
		detail = lsp.SanitizeLSPText(detail, maxWorkspaceSymbolLabelRunes)
		items = append(items, ui.PaletteItem{ID: strconv.Itoa(i), Label: sym.Name, Detail: detail, Icon: symbolKindIcon(sym.Kind)})
	}
	return items
}

// filterCachedWorkspaceSymbols narrows a cached reply to a refined query by
// case-insensitive substring over name and container. It only ever runs on
// a query that extends the cached one, where the server's match set is a
// subset of the cached set; the authoritative server reply replaces it.
func filterCachedWorkspaceSymbols(symbols []lsp.WorkspaceSymbol, query string) []lsp.WorkspaceSymbol {
	needle := strings.ToLower(strings.TrimSpace(query))
	if needle == "" {
		return symbols
	}
	filtered := make([]lsp.WorkspaceSymbol, 0, len(symbols))
	for _, sym := range symbols {
		haystack := strings.ToLower(sym.Name + " " + sym.ContainerName)
		if strings.Contains(haystack, needle) {
			filtered = append(filtered, sym)
		}
	}
	return filtered
}

// workspaceSymbolDetail renders the container and workspace-relative path of
// an already validated symbol for picker rows.
func (a *App) workspaceSymbolDetail(sym lsp.WorkspaceSymbol) string {
	path, _ := lsp.FilePathFromURI(sym.Location.URI)
	detail := a.workspaceSymbolPath(path)
	if sym.ContainerName != "" {
		detail = sym.ContainerName + " · " + detail
	}
	return detail
}

func (a *App) validatedWorkspaceSymbols(symbols []lsp.WorkspaceSymbol) []lsp.WorkspaceSymbol {
	shown := make([]lsp.WorkspaceSymbol, 0, min(len(symbols), maxWorkspaceSymbolPickerEntries))
	for i, sym := range symbols {
		if i >= maxWorkspaceSymbolPickerRecords || len(shown) >= maxWorkspaceSymbolPickerEntries {
			break
		}
		if _, ok := lsp.FilePathFromURI(sym.Location.URI); !ok || !workspaceSymbolRangeOK(sym.Location.Range) {
			continue
		}
		name := lsp.SanitizeLSPText(sym.Name, maxWorkspaceSymbolNameRunes)
		if name == "" {
			continue
		}
		sym.Name = name
		sym.ContainerName = lsp.SanitizeLSPText(sym.ContainerName, maxWorkspaceSymbolNameRunes)
		shown = append(shown, sym)
	}
	return shown
}

// workspaceSymbolRangeOK validates a range handed to the picker. The LSP
// client already requires a complete, well-ordered range from the wire;
// here a zero End is the point-range shorthand (only Start set) that
// internal callers use, while any explicit End must still be a valid
// position not before Start.
func workspaceSymbolRangeOK(r lsp.Range) bool {
	if !lsp.ValidPosition(r.Start) || !lsp.ValidPosition(r.End) {
		return false
	}
	if r.End == (lsp.Position{}) {
		return true
	}
	if r.End.Line < r.Start.Line {
		return false
	}
	return r.End.Line > r.Start.Line || r.End.Character >= r.Start.Character
}

func (a *App) workspaceSymbolPath(path string) string {
	for _, root := range a.Workspace.Paths() {
		rel, err := filepath.Rel(root, path)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return rel
		}
	}
	if wd, err := os.Getwd(); err == nil {
		if rel, err := filepath.Rel(wd, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return rel
		}
	}
	return path
}
