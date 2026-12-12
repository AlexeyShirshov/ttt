package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/eugenioenko/ttt/internal/config"
	"github.com/eugenioenko/ttt/internal/fileicons"
	"github.com/eugenioenko/ttt/internal/i18n"
	"github.com/eugenioenko/ttt/internal/icons"
	"github.com/eugenioenko/ttt/internal/lsp"
	"github.com/eugenioenko/ttt/internal/search"
	"github.com/eugenioenko/ttt/internal/symbolindex"
	"github.com/eugenioenko/ttt/internal/ui"
	"github.com/eugenioenko/ttt/internal/widgets"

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
	if a.Root.HasModalOverlay() {
		return
	}
	serverKey, _, ok := a.lspResolve(path, lang)
	if !ok {
		if lang != "" {
			a.StatusWarn(i18n.Format("status.languageServerIsNotConfigured", i18n.Args{"lang": lang}))
		}
		return
	}
	col = a.lspColumn(path, line, col)
	workDir := a.lspWorkDirFor(path, lang)
	gen, ctx := a.beginNavRequest()
	// Local preview first: the server's first cold references search can
	// take minutes building semantic models, while a ripgrep occurrence
	// scan answers in seconds. The authoritative reply replaces it.
	if name := identifierAt(a.lspLines(path), lsp.Position{Line: line, Character: col}); name != "" {
		roots := a.workspaceRootsOrDir(path)
		excludes := a.effectiveScanExcludes(roots)
		go func() {
			locs := a.localReferenceLocations(ctx, roots, excludes, name, path)
			if len(locs) == 0 {
				return
			}
			_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&ReferencesResult{Gen: gen, Lang: lang, Ext: filepath.Ext(path), Locations: locs, Local: true}))
		}()
	}
	go func() {
		client, err := a.LspManager.ClientForLanguage(serverKey, workDir)
		if err != nil {
			slog.Error("lsp client", "err", err)
			_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&ReferencesResult{Gen: gen, Lang: lang, Ext: filepath.Ext(path), Err: err}))
			return
		}
		locs, err := client.ReferencesContext(ctx, FileURI(path), line, col, true)
		if err != nil {
			slog.Error("lsp references", "err", err)
			_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&ReferencesResult{Gen: gen, Lang: lang, Ext: filepath.Ext(path), Err: err}))
			return
		}
		_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&ReferencesResult{Gen: gen, Lang: lang, Ext: filepath.Ext(path), Locations: locs}))
	}()
}

var warmupObjectRE = regexp.MustCompile(`\bobject\b`)
var warmupStringRE = regexp.MustCompile(`\bstring\b`)

// WarmUpLanguageServer forces the server to build its semantic models
// now instead of on the first implementations/references search: it
// runs that search for a ubiquitous symbol (`object`, else `string`)
// in the active C# file (or the workspace anchor's first C# file) and
// discards the locations. The loading segment shows while it runs; a
// navigation press supersedes it like any other request.
func (a *App) WarmUpLanguageServer() {
	if a.Root.HasModalOverlay() {
		return
	}
	path, lang := a.editorPathLang()
	var serverKey, workDir, targetPath string
	if path != "" {
		if key, _, ok := a.lspResolve(path, lang); ok {
			serverKey, workDir, targetPath = key, a.lspWorkDirFor(path, lang), path
		}
	}
	if targetPath == "" {
		anchor, root, found := a.workspaceCSharpAnchor()
		if !found {
			a.StatusWarn(i18n.Format("status.languageServerIsNotConfigured", i18n.Args{"lang": "csharp"}))
			return
		}
		seed := anchor
		if !strings.EqualFold(filepath.Ext(seed), ".cs") {
			seed = filepath.Join(filepath.Dir(anchor), "anchor.cs")
		}
		key, _, resolved := a.lspResolve(seed, "csharp")
		if !resolved {
			a.StatusWarn(i18n.Format("status.languageServerIsNotConfigured", i18n.Args{"lang": "csharp"}))
			return
		}
		serverKey, workDir, targetPath = key, root, anchor
		if !strings.EqualFold(filepath.Ext(targetPath), ".cs") {
			targetPath = firstProjectCSharpFile(root, a.effectiveScanExcludes([]string{root}))
		}
		if targetPath == "" {
			a.StatusWarn(i18n.Format("status.languageServerIsNotConfigured", i18n.Args{"lang": "csharp"}))
			return
		}
	}
	line, col, ok := warmupTargetInLines(a.lspLines(targetPath))
	if !ok {
		a.StatusWarn(i18n.Format("status.languageServerIsNotConfigured", i18n.Args{"lang": "csharp"}))
		return
	}
	a.beginWarmup(serverKey, workDir, targetPath, line, col, true)
}

// beginWarmup starts one background warm-up search for a client. It
// rides the nav-request machinery: the loading segment shows while it
// runs, and an interactive navigation press supersedes (cancels) it.
func (a *App) beginWarmup(serverKey, workDir, targetPath string, line, col int, manual bool) {
	gen, ctx := a.beginNavRequest()
	go func() {
		client, err := a.LspManager.ClientForLanguage(serverKey, workDir)
		if err != nil {
			slog.Error("lsp client", "err", err)
			_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&WarmupResult{Gen: gen, Err: err, Manual: manual}))
			return
		}
		_, err = client.ReferencesContext(ctx, FileURI(targetPath), line, col, true)
		if err != nil && ctx.Err() == nil {
			slog.Error("lsp warmup", "err", err)
		}
		_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&WarmupResult{Gen: gen, Err: err, Manual: manual}))
	}()
}

// maybeStartAutoWarmup starts the background warm-up once per ready but
// not-yet-warmed client (see Client.Warmed), so the first interactive
// implementations/references search is fast instead of paying the
// cold semantic-model build then. Called from the activity tick, which
// keeps running while any client is unwarmed.
func (a *App) maybeStartAutoWarmup() {
	if a.LspManager == nil || a.Root.HasModalOverlay() || a.navRequestPending {
		return
	}
	for _, c := range a.LspManager.UnwarmedClients() {
		if c.Client == nil || !a.projectAutoWarmupEnabled(c.WorkDir) {
			continue
		}
		if a.warmupStarted == nil {
			a.warmupStarted = map[*lsp.Client]bool{}
		}
		if a.warmupStarted[c.Client] {
			continue
		}
		// Prefer the active file (certainly in the workspace); otherwise
		// the first source file under the root. A generated file outside
		// the solution would just error on the server.
		target := ""
		if p, lang := a.editorPathLang(); p != "" {
			if k, _, ok := a.lspResolve(p, lang); ok && k == c.Server && filepath.Clean(a.lspWorkDirFor(p, lang)) == filepath.Clean(c.WorkDir) {
				target = p
			}
		}
		if target == "" {
			target = firstProjectCSharpFile(c.WorkDir, a.effectiveScanExcludes([]string{c.WorkDir}))
		}
		if target == "" {
			continue
		}
		line, col, ok := warmupTargetInLines(a.lspLines(target))
		if !ok {
			continue
		}
		a.warmupStarted[c.Client] = true
		a.beginWarmup(c.Server, c.WorkDir, target, line, col, false)
		// beginWarmup rides the nav-request machinery, so starting a
		// second client's warm-up now would cancel this one. Further
		// clients wait for a later tick.
		break
	}
}

// projectLSPSettings holds the per-project LSP overrides read from
// <root>/.ttt/settings.json. Nil fields mean "not set in the project".
type projectLSPSettings struct {
	autoWarmup     *bool
	idleTimeoutSec *int
	excludeDirs    []string
}

// projectLSP returns the cached per-project overrides for a server
// root, reading <root>/.ttt/settings.json on first use in the session.
func (a *App) projectLSP(workDir string) projectLSPSettings {
	a.projectLSPCacheMu.Lock()
	defer a.projectLSPCacheMu.Unlock()
	if a.projectLSPCache == nil {
		a.projectLSPCache = map[string]projectLSPSettings{}
	}
	if v, ok := a.projectLSPCache[workDir]; ok {
		return v
	}
	v := readProjectLSPSettings(workDir)
	a.projectLSPCache[workDir] = v
	return v
}

// projectAutoWarmupEnabled resolves the effective auto-warmup setting
// for a server root: a per-project override wins over the global one.
func (a *App) projectAutoWarmupEnabled(workDir string) bool {
	if v := a.projectLSP(workDir).autoWarmup; v != nil {
		return *v
	}
	return a.Settings.LSP.AutoWarmupEnabled()
}

// lspIdleTimeoutFor resolves the idle server lifetime for a root: the
// per-project override wins over the global setting.
func (a *App) lspIdleTimeoutFor(workDir string) time.Duration {
	if v := a.projectLSP(workDir).idleTimeoutSec; v != nil {
		if d, ok := config.IdleTimeoutForSec(*v); ok {
			return d
		}
	}
	return a.Settings.LSP.IdleTimeout()
}

// readProjectLSPSettings reads the lsp overrides from
// <workDir>/.ttt/settings.json. Missing or invalid files yield no
// overrides.
func readProjectLSPSettings(workDir string) projectLSPSettings {
	data, err := os.ReadFile(filepath.Join(workDir, ".ttt", "settings.json"))
	if err != nil {
		return projectLSPSettings{}
	}
	var parsed struct {
		LSP struct {
			AutoWarmup     *bool `json:"autoWarmup"`
			IdleTimeoutSec *int  `json:"idleTimeoutSec"`
		} `json:"lsp"`
		Scan struct {
			ExcludeDirs []string `json:"excludeDirs"`
		} `json:"scan"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return projectLSPSettings{}
	}
	return projectLSPSettings{autoWarmup: parsed.LSP.AutoWarmup, idleTimeoutSec: parsed.LSP.IdleTimeoutSec, excludeDirs: parsed.Scan.ExcludeDirs}
}

// effectiveScanExcludes unions the global scan exclusions with each
// root's per-project additions (deduplicated, order stable).
func (a *App) effectiveScanExcludes(roots []string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(list []string) {
		for _, d := range list {
			if d = strings.TrimSpace(d); d != "" && !seen[d] {
				seen[d] = true
				out = append(out, d)
			}
		}
	}
	add(a.Settings.Scan.ExcludeDirs)
	for _, root := range roots {
		add(a.projectLSP(root).excludeDirs)
	}
	return out
}

// builtinScanExcludeDirs are always skipped by local scans/previews,
// mirroring the symbol-index scan policy.
var builtinScanExcludeDirs = []string{"bin", "obj", "node_modules"}

// rgExcludeGlobs renders directory names as ripgrep exclude globs
// (comma-separated, matching the search.Options.Exclude convention).
// The built-in build/vendor directories are always included so local
// previews never surface declarations or occurrences from them.
func rgExcludeGlobs(dirs []string) string {
	seen := make(map[string]bool)
	var globs []string
	add := func(list []string) {
		for _, d := range list {
			if d = strings.TrimSpace(d); d != "" && !seen[d] {
				seen[d] = true
				globs = append(globs, "**/"+d+"/**")
			}
		}
	}
	add(builtinScanExcludeDirs)
	add(dirs)
	return strings.Join(globs, ",")
}

// warmupTargetInLines finds a ubiquitous symbol to warm the server
// with: the first `object` (else `string`) whole-word occurrence, else
// the first capitalized identifier on a non-comment, non-namespace
// line (typically a type declaration or usage). It returns the 0-based
// line and UTF-16 column.
func warmupTargetInLines(lines []string) (int, int, bool) {
	for _, re := range []*regexp.Regexp{warmupObjectRE, warmupStringRE} {
		for i, line := range lines {
			if loc := re.FindStringIndex(line); loc != nil {
				return i, lsp.RuneToUTF16(line, len([]rune(line[:loc[0]]))), true
			}
		}
	}
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "*") {
			continue
		}
		runes := []rune(line)
		prev := ""
		for j := 0; j < len(runes); {
			r := runes[j]
			if r != '_' && !unicode.IsLetter(r) {
				j++
				continue
			}
			start := j
			for j < len(runes) && (runes[j] == '_' || unicode.IsLetter(runes[j]) || unicode.IsDigit(runes[j])) {
				j++
			}
			word := string(runes[start:j])
			if word == "namespace" {
				break
			}
			if prev != "using" && unicode.IsUpper(runes[start]) {
				return i, lsp.RuneToUTF16(line, start), true
			}
			prev = word
		}
	}
	return 0, 0, false
}

func skippedWarmupDir(name string, excluded map[string]bool) bool {
	return strings.HasPrefix(name, ".") || name == "bin" || name == "obj" || name == "node_modules" || name == "artifacts" || name == "BenchmarkDotNet.Artifacts" || name == "TestResults" || excluded[name]
}

func warmupExcludeSet(dirs []string) map[string]bool {
	set := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		if d = strings.TrimSpace(d); d != "" {
			set[d] = true
		}
	}
	return set
}

// firstCSharpFile returns the first .cs file under root, skipping
// hidden, build/vendor, and caller-excluded directories.
func firstCSharpFile(root string, excludeDirs []string) string {
	excluded := warmupExcludeSet(excludeDirs)
	found := ""
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if path != root && skippedWarmupDir(entry.Name(), excluded) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.EqualFold(filepath.Ext(entry.Name()), ".cs") {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

var solutionProjectRE = regexp.MustCompile(`(?i)Path="([^"]+\.csproj)"`)
var classicSolutionProjectRE = regexp.MustCompile(`(?i)Project\("[^"]+"\)\s*=\s*"[^"]+",\s*"([^"]+\.csproj)"`)

// solutionProjectDir returns the directory of the first project listed
// in a solution file (.slnx/.sln) directly under root, if any.
func solutionProjectDir(root string) string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return ""
	}
	var solutions []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if ext := strings.ToLower(filepath.Ext(e.Name())); ext == ".slnx" || ext == ".sln" {
			solutions = append(solutions, filepath.Join(root, e.Name()))
		}
	}
	sort.Strings(solutions)
	for _, sol := range solutions {
		data, err := os.ReadFile(sol)
		if err != nil {
			continue
		}
		re := solutionProjectRE
		if strings.EqualFold(filepath.Ext(sol), ".sln") {
			re = classicSolutionProjectRE
		}
		m := re.FindSubmatch(data)
		if m == nil {
			continue
		}
		rel := filepath.FromSlash(string(m[1]))
		if !filepath.IsAbs(rel) {
			rel = filepath.Join(root, rel)
		}
		return filepath.Dir(rel)
	}
	return ""
}

// pathUnderExcludedDir reports whether any component of dir relative to
// root is an excluded directory name (firstCSharpFile only checks
// descendants of its walk root, never ancestors above it).
func pathUnderExcludedDir(root, dir string, excluded map[string]bool) bool {
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return false
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if excluded[part] {
			return true
		}
	}
	return false
}

// firstProjectCSharpFile returns a .cs file that belongs to a project
// under root: the first source file in the first solution project's
// directory (so the file is in the opened solution), falling back to
// the first project directory found by walking, then to any .cs file.
func firstProjectCSharpFile(root string, excludeDirs []string) string {
	excluded := warmupExcludeSet(excludeDirs)
	if dir := solutionProjectDir(root); dir != "" && !pathUnderExcludedDir(root, dir, excluded) {
		if f := firstCSharpFile(dir, excludeDirs); f != "" {
			return f
		}
	}
	projDir := ""
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if path != root && skippedWarmupDir(entry.Name(), excluded) {
				return filepath.SkipDir
			}
			return nil
		}
		if ext := strings.ToLower(filepath.Ext(entry.Name())); ext == ".csproj" || ext == ".fsproj" || ext == ".vbproj" {
			projDir = filepath.Dir(path)
			return filepath.SkipAll
		}
		return nil
	})
	if projDir != "" {
		if f := firstCSharpFile(projDir, excludeDirs); f != "" {
			return f
		}
	}
	return firstCSharpFile(root, excludeDirs)
}

// localReferenceLocations scans the workspace roots for whole-word
// occurrences of name in files with the queried file's extension,
// sorted by path and position and capped. Matches are textual (same-name
// symbols included); the server reply replaces them when it lands.
func (a *App) workspaceRootsOrDir(sourcePath string) []string {
	if a.Workspace != nil {
		if roots := a.Workspace.Paths(); len(roots) > 0 {
			return roots
		}
	}
	return []string{filepath.Dir(sourcePath)}
}

func (a *App) localReferenceLocations(ctx context.Context, roots, excludes []string, name, sourcePath string) []lsp.Location {
	opts := search.Options{
		CaseSensitive: true,
		UseRegex:      true,
		Exclude:       rgExcludeGlobs(excludes),
		Query:         `\b` + name + `\b`,
	}
	if ext := filepath.Ext(sourcePath); ext != "" {
		opts.Include = "*" + ext
	}
	found, err := search.FindAllMatches(ctx, opts, roots)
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
	if len(flat) > 10000 {
		flat = flat[:10000]
	}
	locs := make([]lsp.Location, 0, len(flat))
	for _, m := range flat {
		start := min(m.ColStart, len(m.LineText))
		end := min(m.ColEnd, len(m.LineText))
		locs = append(locs, lsp.Location{
			URI: FileURI(m.FilePath),
			Range: lsp.Range{
				Start: lsp.Position{Line: m.LineNum - 1, Character: lsp.RuneToUTF16(m.LineText, len([]rune(m.LineText[:start])))},
				End:   lsp.Position{Line: m.LineNum - 1, Character: lsp.RuneToUTF16(m.LineText, len([]rune(m.LineText[:end])))},
			},
		})
	}
	return locs
}

// beginNavRequest marks a definition-family or references request in
// flight: the status-bar segment shows it from the press until its
// result lands instead of leaving a cold server load looking like a
// hang. A new press cancels the previous request's server work, so a
// superseded search never keeps the server busy ahead of the current
// one. It returns the request's generation and context.
func (a *App) beginNavRequest() (uint64, context.Context) {
	if a.navCancel != nil {
		a.navCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.navCancel = cancel
	a.navPopupAnsweredGen = 0
	a.navRequestGen++
	gen := a.navRequestGen
	a.navRequestPending = true
	a.navRequestStartedAt = time.Now()
	a.syncNavRequestSegment()
	a.updateActivityTick()
	return gen, ctx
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
		if a.navCancel != nil {
			a.navCancel()
			a.navCancel = nil
		}
		a.syncNavRequestSegment()
		a.updateActivityTick()
	}
	return true
}

// markNavAnswered records that the user already answered a local
// preview (chose an entry or dismissed the popup). The server search
// keeps running so the server stays warm and the loading segment keeps
// spinning; its reply refreshes data silently instead of reopening UI
// or stealing focus.
func (a *App) markNavAnswered(gen uint64) {
	if gen != 0 {
		a.navPopupAnsweredGen = gen
	}
}

// applyReferencesResult applies a find-references reply: open the panel
// on locations, otherwise say so — an empty or failed reply must not
// leave the panel's previous contents looking like the answer.
func (a *App) applyReferencesResult(v *ReferencesResult) bool {
	if v.Local {
		// Preview only: the request stays pending (segment keeps
		// spinning) until the authoritative server reply lands. A
		// preview arriving after that reply (pending already cleared)
		// must not overwrite it.
		if v.Gen != a.navRequestGen || !a.navRequestPending || len(v.Locations) == 0 {
			return false
		}
		a.showReferences(v.Locations, v.Gen != a.navPopupAnsweredGen, true, "")
		return true
	}
	if !a.finishNavRequest(v.Gen) {
		return false
	}
	if v.Err != nil {
		a.clearLocalReferencesPreview()
		a.StatusWarn(lsp.SanitizeLSPText(v.Err.Error(), maxWorkspaceSymbolErrorRunes))
		return false
	}
	if len(v.Locations) == 0 {
		a.clearLocalReferencesPreview()
		a.StatusNotify(i18n.Text("status.noReferencesFound"))
		return false
	}
	label := ""
	if g := serverSourceGlyph(v.Ext, v.Lang); g != "" {
		label = g + " " + i18n.Text("references.serverResults")
	}
	a.showReferences(v.Locations, v.Gen != a.navPopupAnsweredGen, false, label)
	return true
}

// clearLocalReferencesPreview drops a local preview when the server
// reply that was supposed to replace it came back empty or failed, so
// stale textual matches do not linger as if they were the answer.
func (a *App) clearLocalReferencesPreview() {
	if a.References == nil || !a.References.IsLocalPreview() {
		return
	}
	a.References.SetItems(nil)
	a.References.SetLocalPreview(false)
	a.References.SetServerLabel("")
}

func (a *App) ShowReferences(locs []lsp.Location) {
	a.showReferences(locs, true, false, "")
}

// showReferences loads the panel; with focus=false it only refreshes the
// (already answered) list in the background without stealing keyboard
// focus from wherever the user jumped to. local marks the list as a
// preview awaiting the server reply (grep-icon header row); serverLabel
// marks authoritative results with their language (header row).
func (a *App) showReferences(locs []lsp.Location, focus bool, local bool, serverLabel string) {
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
	a.References.SetLocalPreview(local)
	a.References.SetServerLabel(serverLabel)
	if focus {
		a.BottomPanel.SetActivePanel("references")
		if !a.ContentSplit.ShowBottom {
			a.ShowBottomPanel()
		}
		// Land keyboard focus in the list: arrows/PgUp/PgDn/Home/End walk
		// it, Enter jumps (and refocuses the editor), Escape returns.
		a.Root.SetFocus(a.References)
	}
	// focus=false is a background refresh of an already-answered list:
	// update items in place without reopening a hidden panel or
	// switching away from the tab the user moved to meanwhile.
}

// applyLocationResultEvent applies a definition-family reply: jump on a
// location, otherwise say so — an empty or failed reply must not look like
// the keypress was ignored.
func (a *App) applyLocationResultEvent(v *LocationResult) bool {
	if !a.finishNavRequest(v.Gen) {
		return false
	}
	if v.Gen != 0 && v.Gen == a.navPopupAnsweredGen {
		// Answered from the local popup already; the reply only
		// served to warm the server. Discard it silently.
		return false
	}
	// A local implementations popup for this request is already open:
	// a failed/empty server reply keeps it, an authoritative one
	// replaces it instead of stacking a second popup.
	localOpen := v.Gen != 0 && a.navPopupGen == v.Gen && a.Root.HasModalOverlay()
	if v.Err != nil {
		if !localOpen {
			a.StatusWarn(lsp.SanitizeLSPText(v.Err.Error(), maxWorkspaceSymbolErrorRunes))
		}
		return false
	}
	if len(v.Locations) == 0 {
		if localOpen {
			return false
		}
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
	if localOpen {
		a.DismissDialog()
	}
	// Several implementations: offer the list in a popup instead of
	// jumping to whichever the server happened to return first.
	if v.Method == "textDocument/implementation" && len(v.Locations) > 1 {
		a.showImplementationList(v.Locations, v.Gen, v.Ext, v.Lang)
		return true
	}
	return a.applyLocationResult(v.Locations[0])
}

type implementationTarget struct {
	path string
	loc  lsp.Location
}

// showImplementationPopup presents implementation targets in a wide
// popup. Choosing one jumps to it through the same validated path as a
// direct result and marks the request answered: the server search keeps
// running (segment still spinning, server warming) but its reply is
// discarded instead of reopening the popup. Dismissing does the same.
func (a *App) showImplementationPopup(gen uint64, items []widgets.SelectItem, targets []implementationTarget, local bool, ext, langLabel string) {
	a.navPopupGen = gen
	title := i18n.Text("command.goToImplementation")
	if local {
		title = string(icons.Rune(icons.Grep)) + " " + title
	} else if g := serverSourceGlyph(ext, langLabel); g != "" {
		title = g + " " + title
	}
	a.showSelectDialogSized(title, items, "", 90, func(id string) {
		a.markNavAnswered(gen)
		idx, err := strconv.Atoi(id)
		if err != nil || idx < 0 || idx >= len(targets) {
			return
		}
		a.applyLocationResultAt(targets[idx].path, targets[idx].loc)
	}, nil, func() {
		a.markNavAnswered(gen)
	})
}

// showImplementationList presents every implementation in a popup;
// choosing one jumps to it through the same validated path as a direct
// result.
func (a *App) showImplementationList(locs []lsp.Location, gen uint64, ext, langLabel string) {
	items, targets := a.implementationItems(locs)
	if len(items) == 0 {
		return
	}
	a.showImplementationPopup(gen, items, targets, false, ext, langLabel)
}

// serverSourceGlyph returns the pictogram for authoritative server
// results: the file icon for the queried file's extension (e.g. the
// C# glyph for .cs), falling back to the language label when the
// extension has no specific glyph.
func serverSourceGlyph(ext, lang string) string {
	if ext != "" {
		if g := fileicons.ForFile("file" + ext).Glyph; g != "" && g != "\uf4a5" {
			return g
		}
	}
	return lang
}

// localImplementationItems derives implementations from the persistent
// text index (base lists, transitively) for the identifier at the
// position — instant, where the server's first cold search for a symbol
// can take minutes building semantic models. The server query still
// runs and its reply replaces this list when it lands. col is a UTF-16
// column, as in requestLocation.
func (a *App) localImplementationItems(path string, line, col int) ([]widgets.SelectItem, []implementationTarget) {
	if a.symbolStore == nil || a.Workspace == nil || a.symbolIndexKey != symbolIndexRootsKey(a.Workspace.Paths()) {
		return nil, nil
	}
	name := identifierAt(a.lspLines(path), lsp.Position{Line: line, Character: col})
	if name == "" {
		return nil, nil
	}
	records := symbolindex.Implementations(a.symbolStore.Records(), name)
	if len(records) == 0 {
		return nil, nil
	}
	locs := make([]lsp.Location, 0, len(records))
	documents := make(map[string][]string)
	for _, rec := range records {
		lines, seen := documents[rec.Path]
		if !seen {
			lines = a.lspLines(rec.Path)
			documents[rec.Path] = lines
		}
		text := ""
		if rec.Line >= 0 && rec.Line < len(lines) {
			text = lines[rec.Line]
		}
		locs = append(locs, lsp.Location{
			URI: FileURI(rec.Path),
			Range: lsp.Range{
				Start: lsp.Position{Line: rec.Line, Character: lsp.RuneToUTF16(text, rec.Col)},
				End:   lsp.Position{Line: rec.EndLine, Character: lsp.RuneToUTF16(text, rec.EndCol)},
			},
		})
	}
	return a.implementationItems(locs)
}

func (a *App) implementationItems(locs []lsp.Location) ([]widgets.SelectItem, []implementationTarget) {
	items := make([]widgets.SelectItem, 0, len(locs))
	targets := make([]implementationTarget, 0, len(locs))
	documents := make(map[string][]string)
	for _, loc := range locs {
		if len(targets) >= maxWorkspaceSymbolPickerEntries {
			break
		}
		path, ok := lsp.FilePathFromURI(loc.URI)
		if !ok {
			continue
		}
		lines, seen := documents[path]
		if !seen {
			lines = a.lspLines(path)
			documents[path] = lines
		}
		name := identifierAt(lines, loc.Range.Start)
		if name == "" {
			name = filepath.Base(path)
		}
		label := fmt.Sprintf("%s — %s:%d", name, a.workspaceSymbolPath(path), loc.Range.Start.Line+1)
		label = lsp.SanitizeLSPText(label, maxWorkspaceSymbolLabelRunes)
		items = append(items, widgets.SelectItem{ID: strconv.Itoa(len(targets)), Label: label})
		targets = append(targets, implementationTarget{path: path, loc: loc})
	}
	return items, targets
}

// identifierAt extracts the identifier token around a UTF-16 position.
func identifierAt(lines []string, pos lsp.Position) string {
	if pos.Line < 0 || pos.Line >= len(lines) {
		return ""
	}
	runes := []rune(lines[pos.Line])
	col := lsp.UTF16ToRune(lines[pos.Line], pos.Character)
	if col < 0 || col > len(runes) {
		return ""
	}
	isIdent := func(r rune) bool {
		return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
	}
	start := col
	for start > 0 && isIdent(runes[start-1]) {
		start--
	}
	end := col
	for end < len(runes) && isIdent(runes[end]) {
		end++
	}
	return string(runes[start:end])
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
	if a.Root.HasModalOverlay() {
		return
	}
	serverKey, _, ok := a.lspResolve(path, lang)
	if !ok {
		if lang != "" {
			a.StatusWarn(i18n.Format("status.languageServerIsNotConfigured", i18n.Args{"lang": lang}))
		}
		return
	}
	col = a.lspColumn(path, line, col)
	workDir := a.lspWorkDirFor(path, lang)
	gen, ctx := a.beginNavRequest()
	if method == "textDocument/implementation" {
		if items, targets := a.localImplementationItems(path, line, col); len(items) > 1 {
			a.showImplementationPopup(gen, items, targets, true, filepath.Ext(path), lang)
		}
	}
	go func() {
		client, err := a.LspManager.ClientForLanguage(serverKey, workDir)
		if err != nil {
			slog.Error("lsp client", "err", err)
			_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&LocationResult{Method: method, Gen: gen, Lang: lang, Ext: filepath.Ext(path), Err: err}))
			return
		}
		var locs []lsp.Location
		var reqErr error
		switch method {
		case "textDocument/definition":
			locs, reqErr = client.DefinitionContext(ctx, FileURI(path), line, col)
		case "textDocument/implementation":
			locs, reqErr = client.ImplementationContext(ctx, FileURI(path), line, col)
		case "textDocument/typeDefinition":
			locs, reqErr = client.TypeDefinitionContext(ctx, FileURI(path), line, col)
		}
		if reqErr != nil {
			slog.Error("lsp "+method, "err", reqErr)
			_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&LocationResult{Method: method, Gen: gen, Lang: lang, Ext: filepath.Ext(path), Err: reqErr}))
			return
		}
		_ = a.Screen.PostEvent(tcell.NewEventInterrupt(&LocationResult{Method: method, Gen: gen, Lang: lang, Ext: filepath.Ext(path), Locations: locs}))
	}()
}
