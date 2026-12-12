// Package symbolindex is a persistent, client-side symbol index for
// workspace sources. It exists because the standalone Roslyn LSP server
// searches by enumerating every compilation on each workspace/symbol query
// (minutes on large solutions). The store is built from the C# sources
// directly, persisted as JSON, and invalidated per file by mtime+size: a
// scan reuses unchanged files and reparse only new/changed ones. Scans run
// only when a consumer asks (dialog open), never from a background watcher.
package symbolindex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
)

// LSP SymbolKind values, mirrored so the store stays independent of the
// lsp package's types.
const (
	KindClass       = 5
	KindMethod      = 6
	KindProperty    = 7
	KindField       = 8
	KindConstructor = 9
	KindEnum        = 10
	KindInterface   = 11
	KindFunction    = 12
	KindEnumMember  = 22
	KindStruct      = 23
	KindEvent       = 24
)

// Record is one indexed declaration. Line/Col are 0-based; Col is a rune
// index within the line.
type Record struct {
	Name      string   `json:"name"`
	Kind      int      `json:"kind"`
	Container string   `json:"container,omitempty"`
	Path      string   `json:"path"`
	Line      int      `json:"line"`
	Col       int      `json:"col"`
	EndLine   int      `json:"endLine"`
	EndCol    int      `json:"endCol"`
	Bases     []string `json:"bases,omitempty"`
}

type fileEntry struct {
	ModTime int64    `json:"modTime"`
	Size    int64    `json:"size"`
	Symbols []Record `json:"symbols,omitempty"`
}

// Store is the persistent per-workspace index file content.
type Store struct {
	Version int                   `json:"version"`
	Files   map[string]*fileEntry `json:"files"`
}

const storeVersion = 2

func NewStore() *Store {
	return &Store{Version: storeVersion, Files: make(map[string]*fileEntry)}
}

// Load reads a store file. A missing file yields an empty store and no
// error; a corrupt file yields an empty store and the decode error so the
// caller can log it and rebuild from scratch.
func Load(path string) (*Store, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return NewStore(), nil
		}
		return NewStore(), err
	}
	var s Store
	if err := json.Unmarshal(data, &s); err != nil {
		return NewStore(), err
	}
	if s.Version != storeVersion || s.Files == nil {
		return NewStore(), nil
	}
	return &s, nil
}

// Save writes the store atomically (temp file in the same directory, then
// rename) so a crash mid-write never leaves a torn index behind.
func (s *Store) Save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// StorePath returns the persistent file for a workspace root set under the
// config directory.
func StorePath(configDir string, roots []string) string {
	sum := sha256.Sum256([]byte(strings.Join(roots, "\x00")))
	return filepath.Join(configDir, "index", "symbols-"+hex.EncodeToString(sum[:])[:16]+".json")
}

// Records returns every indexed declaration in deterministic order.
func (s *Store) Records() []Record {
	paths := make([]string, 0, len(s.Files))
	for p := range s.Files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var out []Record
	for _, p := range paths {
		out = append(out, s.Files[p].Symbols...)
	}
	return out
}

// Implementations returns the class/struct records that derive directly
// or transitively from typeName, matched by simple base name, in record
// order. Interface records participate in the graph as intermediates
// (a class implementing a sub-interface of the target counts) but are
// never returned themselves.
func Implementations(records []Record, typeName string) []Record {
	if typeName == "" {
		return nil
	}
	children := make(map[string][]int)
	for i, r := range records {
		if r.Kind != KindClass && r.Kind != KindStruct && r.Kind != KindInterface {
			continue
		}
		for _, b := range r.Bases {
			children[b] = append(children[b], i)
		}
	}
	wanted := make(map[int]bool)
	seen := map[string]bool{typeName: true}
	queue := []string{typeName}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		for _, idx := range children[name] {
			if records[idx].Kind == KindClass || records[idx].Kind == KindStruct {
				wanted[idx] = true
			}
			if !seen[records[idx].Name] {
				seen[records[idx].Name] = true
				queue = append(queue, records[idx].Name)
			}
		}
	}
	var out []Record
	for i, r := range records {
		if wanted[i] {
			out = append(out, r)
		}
	}
	return out
}

// Merge adds records not already present (same path, name, and start
// position), e.g. authoritative server replies merged into the text index.
// It reports whether anything changed.
func (s *Store) Merge(records []Record) bool {
	changed := false
	for _, rec := range records {
		entry := s.Files[rec.Path]
		if entry == nil {
			info, err := os.Stat(rec.Path)
			if err != nil {
				continue
			}
			entry = &fileEntry{ModTime: info.ModTime().UnixNano(), Size: info.Size()}
			s.Files[rec.Path] = entry
		}
		exists := false
		for _, e := range entry.Symbols {
			if e.Name == rec.Name && e.Line == rec.Line && e.Col == rec.Col {
				exists = true
				break
			}
		}
		if !exists {
			entry.Symbols = append(entry.Symbols, rec)
			changed = true
		}
	}
	return changed
}

// skippedDirs are non-hidden build/vendor directories never indexed.
// Hidden directories are skipped too (see Scan): their sources are not
// part of the build, so indexing them surfaces duplicate symbols whose
// files no language server has loaded.
var skippedDirs = map[string]bool{
	"bin":          true,
	"obj":          true,
	"node_modules": true,
}

// ScanStats summarizes one Scan pass.
type ScanStats struct {
	Parsed  int
	Reused  int
	Total   int
	Changed bool
}

// Scan walks the roots for C# sources, reusing store entries whose file
// mtime+size are unchanged and reparsing the rest. Entries for files that
// no longer exist are dropped (invalidation on use). excludeDirs lists
// additional directory names to skip anywhere in the tree (global and
// per-project scan settings); built-in skips always apply.
func Scan(ctx context.Context, roots []string, store *Store, excludeDirs []string) (ScanStats, error) {
	var stats ScanStats
	excluded := make(map[string]bool, len(excludeDirs))
	for _, d := range excludeDirs {
		if d = strings.TrimSpace(d); d != "" {
			excluded[d] = true
		}
	}
	seen := make(map[string]bool)
	for _, root := range roots {
		if root == "" {
			continue
		}
		err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if entry.IsDir() {
				if path != root && (skippedDirs[entry.Name()] || excluded[entry.Name()] || strings.HasPrefix(entry.Name(), ".")) {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.EqualFold(filepath.Ext(path), ".cs") {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return nil
			}
			seen[path] = true
			stats.Total++
			if e, ok := store.Files[path]; ok && e.ModTime == info.ModTime().UnixNano() && e.Size == info.Size() {
				stats.Reused++
				return nil
			}
			content, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			store.Files[path] = &fileEntry{
				ModTime: info.ModTime().UnixNano(),
				Size:    info.Size(),
				Symbols: ExtractCSharp(path, content),
			}
			stats.Parsed++
			stats.Changed = true
			return nil
		})
		if err != nil {
			return stats, err
		}
	}
	for p := range store.Files {
		if !seen[p] {
			delete(store.Files, p)
			stats.Changed = true
		}
	}
	return stats, nil
}

// Index is the in-memory search structure over a record set: per-record
// lowercased names/containers and identifier tokens, precomputed once.
type Index struct {
	records    []Record
	lowerNames []string
	lowerConts []string
	tokens     [][]string
}

func Build(records []Record) *Index {
	ix := &Index{
		records:    records,
		lowerNames: make([]string, len(records)),
		lowerConts: make([]string, len(records)),
		tokens:     make([][]string, len(records)),
	}
	for i, rec := range records {
		ix.lowerNames[i] = strings.ToLower(rec.Name)
		ix.lowerConts[i] = strings.ToLower(rec.Container)
		ix.tokens[i] = SplitTokens(rec.Name + " " + rec.Container)
	}
	return ix
}

func (ix *Index) Len() int {
	if ix == nil {
		return 0
	}
	return len(ix.records)
}

// Search returns at most limit records matching query, best first.
func (ix *Index) Search(query string, limit int) []Record {
	if ix == nil || limit <= 0 {
		return nil
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return nil
	}
	qLower := strings.ToLower(q)
	qCompact := compactAlnum(qLower)
	qTokens := SplitTokens(q)
	type scored struct {
		rec   Record
		score int
	}
	var out []scored
	for i, rec := range ix.records {
		score := 0
		name := ix.lowerNames[i]
		switch {
		case name == qCompact:
			score = 100
		case strings.HasPrefix(name, qCompact):
			score = 80
		case strings.Contains(name, qCompact):
			score = 60
		case qCompact != "" && tokensMatch(ix.tokens[i], qTokens):
			score = 40
		case qCompact != "" && strings.Contains(name+" "+ix.lowerConts[i], qCompact):
			score = 20
		}
		if score > 0 {
			out = append(out, scored{rec, score})
		}
	}
	sort.SliceStable(out, func(a, b int) bool {
		if out[a].score != out[b].score {
			return out[a].score > out[b].score
		}
		if len(out[a].rec.Name) != len(out[b].rec.Name) {
			return len(out[a].rec.Name) < len(out[b].rec.Name)
		}
		if out[a].rec.Path != out[b].rec.Path {
			return out[a].rec.Path < out[b].rec.Path
		}
		return out[a].rec.Line < out[b].rec.Line
	})
	if len(out) > limit {
		out = out[:limit]
	}
	res := make([]Record, len(out))
	for i, s := range out {
		res[i] = s.rec
	}
	return res
}

func tokensMatch(recordTokens, queryTokens []string) bool {
	if len(queryTokens) == 0 {
		return false
	}
	for _, qt := range queryTokens {
		found := false
		for _, rt := range recordTokens {
			if strings.HasPrefix(rt, qt) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func compactAlnum(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// SplitTokens splits an identifier/word sequence into lowercase tokens at
// separators, digit boundaries, and camelCase transitions
// ("CreateBatchAsync" -> [create batch async], "HTTPServer" -> [http server]).
func SplitTokens(s string) []string {
	runes := []rune(s)
	var tokens []string
	start := -1
	flush := func(end int) {
		if start >= 0 && end > start {
			tokens = append(tokens, strings.ToLower(string(runes[start:end])))
		}
		start = -1
	}
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush(i)
			continue
		}
		if start < 0 {
			start = i
			continue
		}
		prev := runes[i-1]
		boundary := (unicode.IsLower(prev) && unicode.IsUpper(r)) ||
			(unicode.IsLetter(prev) && unicode.IsDigit(r)) ||
			(unicode.IsDigit(prev) && unicode.IsLetter(r)) ||
			(unicode.IsUpper(prev) && unicode.IsUpper(r) && i+1 < len(runes) && unicode.IsLower(runes[i+1]))
		if boundary {
			flush(i)
			start = i
		}
	}
	flush(len(runes))
	return tokens
}

// String is a small formatting helper for logs.
func (r Record) String() string {
	return fmt.Sprintf("%s %s:%d", r.Name, r.Path, r.Line+1)
}
