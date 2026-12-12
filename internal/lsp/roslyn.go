package lsp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Roslyn does not load a project from rootUri: it keeps files covered by no
// project as loose files, with only file-local symbols, until the client asks
// it to open a solution or project.
const maxRoslynProjects = 500

var skippedProjectDirs = map[string]bool{
	".git":         true,
	".vs":          true,
	"bin":          true,
	"node_modules": true,
	"obj":          true,
}

type roslynSolutionParams struct {
	Solution string `json:"solution"`
}

type roslynProjectsParams struct {
	Projects []string `json:"projects"`
}

// Roslyn returns some code actions unresolved and asks the client to finish
// them through these commands. ttt must run them itself: the server rejects
// them if they are sent back through workspace/executeCommand.
const (
	RoslynCommandCompletionComplexEdit = "roslyn.client.completionComplexEdit"
	RoslynCommandFixAllCodeAction      = "roslyn.client.fixAllCodeAction"
	RoslynCommandNestedCodeAction      = "roslyn.client.nestedCodeAction"
)

// RoslynCodeActionResolveData is the Data Roslyn attaches to unresolved code
// actions and passes to its client commands. The server writes PascalCase
// property names.
type RoslynCodeActionResolveData struct {
	UniqueIdentifier  string                 `json:"UniqueIdentifier"`
	Range             Range                  `json:"Range"`
	TextDocument      TextDocumentIdentifier `json:"TextDocument"`
	CodeActionPath    []string               `json:"CodeActionPath"`
	FixAllFlavors     []string               `json:"FixAllFlavors,omitempty"`
	NestedCodeActions []CodeAction           `json:"NestedCodeActions,omitempty"`
}

// ParseRoslynCompletionComplexEdit returns the edit carried by a
// roslyn.client.completionComplexEdit command. The edit replaces the completion
// item's own text edit, and newOffset is the UTF-16 document offset for the
// caret after the edit, or -1 when the server did not request one.
func ParseRoslynCompletionComplexEdit(command Command) (edit TextEdit, snippet bool, newOffset int, ok bool) {
	if command.Command != RoslynCommandCompletionComplexEdit || len(command.Arguments) < 4 {
		return TextEdit{}, false, 0, false
	}
	if err := json.Unmarshal(command.Arguments[1], &edit); err != nil {
		return TextEdit{}, false, 0, false
	}
	if err := json.Unmarshal(command.Arguments[2], &snippet); err != nil {
		return TextEdit{}, false, 0, false
	}
	if err := json.Unmarshal(command.Arguments[3], &newOffset); err != nil {
		return TextEdit{}, false, 0, false
	}
	return edit, snippet, newOffset, true
}

func isRoslynServer(serverKey string, command []string) bool {
	if strings.Contains(strings.ToLower(serverKey), "roslyn") {
		return true
	}
	for _, arg := range command {
		name := strings.ToLower(filepath.Base(arg))
		if strings.Contains(name, "roslyn") || strings.Contains(name, "microsoft.codeanalysis.languageserver") {
			return true
		}
	}
	return false
}

func (c *Client) OpenRoslynWorkspace(ctx context.Context, root string) error {
	solution, projects, err := FindRoslynWorkspace(ctx, root)
	if err != nil {
		return err
	}
	switch {
	case solution != "":
		c.projectInitAwaited.Store(true)
		if err := c.notifyContext(ctx, "solution/open", roslynSolutionParams{Solution: FileURI(solution)}); err != nil {
			c.projectInitAwaited.Store(false)
			return fmt.Errorf("solution/open: %w", err)
		}
		c.log("info", "loading solution "+solution)
	case len(projects) > 0:
		uris := make([]string, len(projects))
		for i, project := range projects {
			uris[i] = FileURI(project)
		}
		c.projectInitAwaited.Store(true)
		if err := c.notifyContext(ctx, "project/open", roslynProjectsParams{Projects: uris}); err != nil {
			c.projectInitAwaited.Store(false)
			return fmt.Errorf("project/open: %w", err)
		}
		c.log("info", fmt.Sprintf("loading %d project(s)", len(projects)))
	default:
		c.log("info", "no .sln or .csproj found under "+root)
	}
	return nil
}

// projectInitializationTimeout bounds how long a workspace/symbol query
// waits for Roslyn to finish loading opened projects. It is a var so tests
// can shrink it.
var projectInitializationTimeout = 3 * time.Minute

// Warmed reports whether a solution-wide semantic query
// (implementations/references) has completed on this client. Roslyn
// builds semantic models lazily per project, so until then the first
// such query can take minutes even though projects report loaded; the
// status bar keeps showing loading until then, since a finished F12
// (a point lookup) says nothing about that warmth. Clients that never
// await project initialization are always warmed.
func (c *Client) Warmed() bool {
	if c == nil || !c.projectInitAwaited.Load() {
		return true
	}
	return c.warmed.Load()
}

// ProjectInitializationPending reports whether an opened Roslyn
// solution/project is still loading (opened, but the completion signal has
// not arrived). The status bar uses it to show loading instead of ready.
func (c *Client) ProjectInitializationPending() bool {
	if c == nil || !c.projectInitAwaited.Load() || c.projectInitFallback.Load() {
		return false
	}
	select {
	case <-c.projectInitDone:
		return false
	default:
		return true
	}
}

// ProjectInitializationFallback reports whether a client stopped waiting
// for the completion signal after the readiness deadline and now queries
// anyway (the server may never send it). Distinct from confirmed
// readiness: projectInitDone still closes if the signal arrives later.
func (c *Client) ProjectInitializationFallback() bool {
	return c != nil && c.projectInitFallback.Load()
}

// awaitProjectInitialization blocks until Roslyn reports its opened
// solutions/projects loaded (workspace/projectInitializationComplete).
// Until then workspace/symbol answers with an empty list rather than an
// error, so a query issued right after solution/open races the load. A
// timeout proceeds with the query anyway (older servers may never send the
// notification); context cancellation aborts.
func (c *Client) awaitProjectInitialization(ctx context.Context) error {
	if c == nil || !c.projectInitAwaited.Load() || c.projectInitFallback.Load() {
		return nil
	}
	select {
	case <-c.projectInitDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if c.projectInitWaitLogged.CompareAndSwap(false, true) {
		c.log("info", "waiting for Roslyn project initialization before workspace/symbol")
	}
	timer := time.NewTimer(projectInitializationTimeout)
	defer timer.Stop()
	select {
	case <-c.projectInitDone:
		c.projectInitWaitLogged.Store(false)
		c.log("info", "Roslyn project initialization complete")
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		c.projectInitWaitLogged.Store(false)
		c.projectInitFallback.Store(true)
		c.log("info", "timed out waiting for Roslyn project initialization; querying anyway")
		return nil
	}
}

// FindCSharpAnchor locates a C# seed for starting the Roslyn server when no
// C# document is open: a solution at or above the root, then a solution,
// project, or C# source below it. It returns the anchor and the workspace
// root that contains it.
func FindCSharpAnchor(ctx context.Context, roots []string) (anchor, root string, ok bool) {
	for _, r := range roots {
		if r == "" {
			continue
		}
		// WalkDir does not descend into a symlinked root; search the
		// resolved tree but keep the original root for server
		// selection and per-root settings.
		searchRoot := r
		if resolved, err := filepath.EvalSymlinks(r); err == nil {
			searchRoot = resolved
		}
		if solution, err := solutionAtOrAbove(ctx, searchRoot); err == nil && solution != "" {
			return solution, r, true
		}
		if found := directProjectFiles(searchRoot, isSolutionFile); len(found) > 0 {
			return found[0], r, true
		}
		if found := directProjectFiles(searchRoot, isProjectFile); len(found) > 0 {
			return found[0], r, true
		}
		if found := directProjectFiles(searchRoot, isCSharpFile); len(found) > 0 {
			return found[0], r, true
		}
		solutions, err := findProjectFiles(ctx, searchRoot, isSolutionFile, 1)
		if err != nil {
			return "", "", false
		}
		if len(solutions) > 0 {
			return solutions[0], r, true
		}
		projects, err := findProjectFiles(ctx, searchRoot, isProjectFile, 1)
		if err != nil {
			return "", "", false
		}
		if len(projects) > 0 {
			return projects[0], r, true
		}
		files, err := findProjectFiles(ctx, searchRoot, isCSharpFile, 1)
		if err != nil {
			return "", "", false
		}
		if len(files) > 0 {
			return files[0], r, true
		}
	}
	return "", "", false
}

// FindRoslynWorkspace prefers a solution next to root or in one of its
// ancestors, then a single solution discovered below it, then every project.
// It returns ctx.Err() when ctx is canceled while searching.
func FindRoslynWorkspace(ctx context.Context, root string) (solution string, projects []string, err error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if root == "" {
		return "", nil, nil
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", nil, nil
	}
	// WalkDir does not descend into a symlinked root, and walking up a symlink
	// path reaches the link's parent rather than the target's ancestors.
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	solution, err = solutionAtOrAbove(ctx, abs)
	if err != nil {
		return "", nil, err
	}
	if solution != "" {
		return solution, nil, nil
	}
	solutions, err := findProjectFiles(ctx, abs, isSolutionFile, 2)
	if err != nil {
		return "", nil, err
	}
	if len(solutions) == 1 {
		return solutions[0], nil, nil
	}
	projects, err = findProjectFiles(ctx, abs, isProjectFile, maxRoslynProjects)
	return "", projects, err
}

func solutionAtOrAbove(ctx context.Context, dir string) (string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		solutions := directProjectFiles(dir, isSolutionFile)
		if len(solutions) == 1 {
			return solutions[0], nil
		}
		if len(solutions) > 1 {
			return "", nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", nil
		}
		dir = parent
	}
}

func directProjectFiles(dir string, match func(string) bool) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var found []string
	for _, entry := range entries {
		if !entry.IsDir() && match(entry.Name()) {
			found = append(found, filepath.Join(dir, entry.Name()))
		}
	}
	return found
}

func findProjectFiles(ctx context.Context, root string, match func(string) bool, limit int) ([]string, error) {
	var found []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if path != root && skippedProjectDirs[entry.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if match(entry.Name()) {
			found = append(found, path)
			if len(found) >= limit {
				return filepath.SkipAll
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(found)
	return found, nil
}

func isSolutionFile(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".sln") || strings.HasSuffix(lower, ".slnx")
}

func isProjectFile(name string) bool {
	return strings.HasSuffix(strings.ToLower(name), ".csproj")
}

func isCSharpFile(name string) bool {
	return strings.HasSuffix(strings.ToLower(name), ".cs")
}
