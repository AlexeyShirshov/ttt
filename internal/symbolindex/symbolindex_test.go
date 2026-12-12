package symbolindex

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const sampleSource = `using System;
// class FakeComment { void Nope() {} }
namespace Demo {
  /* string trap "class Nope2 {}" */
  public sealed class Widget<T> : Base where T : class {
    private int count = 3, other;
    public string Name { get; set; }
    public event EventHandler Changed;
    public Widget() {}
    public async Task<int> CreateBatchAsync(string id, int n = 5) {
      var s = "class Fake { void M() {} }";
      var v = @"verbatim ""class AlsoFake {}"" text";
      return await Task.FromResult(1);
    }
    public int Size => 42;
    private enum Mode { Off, On = 2 }
    public delegate void Handler(int x);
    protected virtual List<string> Items { get; } = new();
    public static Widget CreateBar() => new Widget();
  }
  public record Point(int X, int Y);
  public interface IService { void Run(); }
}
`

func TestExtractCSharpDeclarations(t *testing.T) {
	records := ExtractCSharp("Widget.cs", []byte(sampleSource))
	byName := make(map[string]Record)
	for _, rec := range records {
		if _, dup := byName[rec.Name]; !dup {
			byName[rec.Name] = rec
		}
	}
	want := map[string]struct {
		kind      int
		container string
	}{
		"Widget":           {KindClass, ""},
		"count":            {KindField, "Widget"},
		"other":            {KindField, "Widget"},
		"Name":             {KindProperty, "Widget"},
		"Changed":          {KindEvent, "Widget"},
		"CreateBatchAsync": {KindMethod, "Widget"},
		"Size":             {KindProperty, "Widget"},
		"Mode":             {KindEnum, "Widget"},
		"Off":              {KindEnumMember, "Widget.Mode"},
		"On":               {KindEnumMember, "Widget.Mode"},
		"Handler":          {KindFunction, "Widget"},
		"Items":            {KindProperty, "Widget"},
		"CreateBar":        {KindMethod, "Widget"},
		"Point":            {KindClass, ""},
		"IService":         {KindInterface, ""},
		"Run":              {KindMethod, "IService"},
	}
	for name, w := range want {
		rec, ok := byName[name]
		if !ok {
			t.Errorf("missing record %q (have %v)", name, keys(byName))
			continue
		}
		if rec.Kind != w.kind || rec.Container != w.container {
			t.Errorf("%s = kind %d container %q, want kind %d container %q", name, rec.Kind, rec.Container, w.kind, w.container)
		}
		if rec.Path != "Widget.cs" || rec.Col < 0 || rec.EndCol <= rec.Col {
			t.Errorf("%s has bad position %+v", name, rec)
		}
	}
	ctor := byName["Widget"]
	if ctor.Kind != KindClass {
		t.Fatalf("Widget first record = kind %d, want the class itself", ctor.Kind)
	}
	foundCtor := false
	for _, rec := range records {
		if rec.Name == "Widget" && rec.Kind == KindConstructor {
			foundCtor = true
		}
		if rec.Name == "Fake" || rec.Name == "Nope" || rec.Name == "Nope2" || rec.Name == "AlsoFake" || rec.Name == "FakeComment" || rec.Name == "new" || rec.Name == "void" {
			t.Errorf("spurious declaration leaked into the index: %+v", rec)
		}
	}
	if !foundCtor {
		t.Fatal("constructor Widget() not recorded")
	}
}

// Record columns are UTF-16 code units (the LSP convention): after a
// comment containing an astral-plane emoji, Widget starts at UTF-16
// column 13 (the emoji counts twice), not rune column 12.
func TestExtractExactSpanAfterNonASCIIComment(t *testing.T) {
	records := ExtractCSharp("W.cs", []byte("/*\U0001F600*/ class Widget {}\n"))
	if len(records) == 0 || records[0].Name != "Widget" {
		t.Fatalf("records = %+v, want Widget first", records)
	}
	rec := records[0]
	if rec.Line != 0 || rec.Col != 13 || rec.EndLine != 0 || rec.EndCol != 19 {
		t.Fatalf("Widget span = line %d col %d-%d, want 0:13-19 (UTF-16)", rec.Line, rec.Col, rec.EndCol)
	}
}

func TestExtractCtorInitializerAndAttributedEnumMembers(t *testing.T) {
	src := `
namespace N;
public class Parent { }
public class Child : Parent {
	public Child() : base() { }
}
public enum Mode { [Obsolete] Off, On }
`
	records := ExtractCSharp("W.cs", []byte(src))
	kinds := map[string]int{}
	for _, r := range records {
		kinds[r.Name] = r.Kind
	}
	if kinds["Child"] == 0 {
		t.Fatal("Child class missing")
	}
	// The constructor is recorded exactly once, as a constructor, and
	// the base(...) initializer is not indexed as a method.
	ctors, baseCalls := 0, 0
	for _, r := range records {
		if r.Name == "Child" && r.Kind == KindConstructor {
			ctors++
		}
		if r.Name == "base" {
			baseCalls++
		}
	}
	if ctors != 1 || baseCalls != 0 {
		t.Fatalf("constructor records = %d, base call records = %d, want 1 and 0 (%v)", ctors, baseCalls, kinds)
	}
	if kinds["Off"] != KindEnumMember || kinds["On"] != KindEnumMember {
		t.Fatalf("enum members skipped: Off=%d On=%d, want both KindEnumMember", kinds["Off"], kinds["On"])
	}
}

func TestExtractBasesAndImplementations(t *testing.T) {
	src := `
namespace N;
public interface IService { }
public interface IDerivedService : IService { }
public class Base : IService { }
public sealed class Direct : IService { }
public sealed class ViaBase : Base { }
public sealed class ViaInterface : IDerivedService { }
public sealed class Qualified : N.IService, global::Other.IThing { }
public sealed class Generic : Base<int> { }
public record Rec(int X) : IService;
public interface IOther { }
public sealed class Unrelated : IOther { }
`
	records := ExtractCSharp("Impl.cs", []byte(src))
	byName := make(map[string]Record)
	for _, rec := range records {
		if _, dup := byName[rec.Name]; !dup {
			byName[rec.Name] = rec
		}
	}
	wantBases := map[string][]string{
		"Base":         {"IService"},
		"Direct":       {"IService"},
		"ViaBase":      {"Base"},
		"ViaInterface": {"IDerivedService"},
		"Qualified":    {"IService", "IThing"},
		"Generic":      {"Base"},
		"Rec":          {"IService"},
	}
	for name, want := range wantBases {
		rec, ok := byName[name]
		if !ok {
			t.Fatalf("missing record %q", name)
		}
		if len(rec.Bases) != len(want) {
			t.Fatalf("%s bases = %v, want %v", name, rec.Bases, want)
		}
		for i := range want {
			if rec.Bases[i] != want[i] {
				t.Fatalf("%s bases = %v, want %v", name, rec.Bases, want)
			}
		}
	}

	implNames := map[string]bool{}
	for _, rec := range Implementations(records, "IService") {
		implNames[rec.Name] = true
	}
	for _, name := range []string{"Base", "Direct", "ViaBase", "ViaInterface", "Qualified", "Generic", "Rec"} {
		if !implNames[name] {
			t.Errorf("Implementations(IService) missing %q (have %v)", name, implNames)
		}
	}
	if implNames["Unrelated"] || implNames["IDerivedService"] {
		t.Errorf("Implementations(IService) = %v, want no Unrelated/interface records", implNames)
	}
	if got := Implementations(records, "Missing"); len(got) != 0 {
		t.Errorf("Implementations(Missing) = %v, want none", got)
	}
}

func keys(m map[string]Record) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestScanExcludedDirs(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("A.cs", "public class A { }\n")
	write(filepath.Join("generated", "G.cs"), "public class G { }\n")

	store := NewStore()
	stats, err := Scan(context.Background(), []string{root}, store, []string{"generated"})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Total != 1 {
		t.Fatalf("scan with exclusion = %+v, want only A.cs counted", stats)
	}
	if got := names(store.Records()); contains(got, "G") {
		t.Fatalf("records = %v, want generated/G.cs excluded", got)
	}

	// Without the exclusion the same tree indexes both files.
	store2 := NewStore()
	if _, err := Scan(context.Background(), []string{root}, store2, nil); err != nil {
		t.Fatal(err)
	}
	if got := names(store2.Records()); !contains(got, "G") {
		t.Fatalf("records without exclusion = %v, want G present", got)
	}
}

func TestScanIncrementalAndInvalidation(t *testing.T) {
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
	aPath := write("A.cs", "public class A { public void M1() {} }\n")
	bPath := write("B.cs", "public class B { public void M2() {} }\n")
	write(filepath.Join("obj", "Skip.cs"), "public class Skip { public void M3() {} }\n")
	write(filepath.Join(".pdca", "baseline", "Copy.cs"), "public class Copy { public void M4() {} }\n")

	store := NewStore()
	stats, err := Scan(context.Background(), []string{root}, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Parsed != 2 || stats.Total != 2 || !stats.Changed {
		t.Fatalf("first scan = %+v, want 2 parsed of 2 (obj skipped)", stats)
	}
	if got := names(store.Records()); len(got) != 4 {
		t.Fatalf("records = %v, want A/M1/B/M2", got)
	}
	if got := names(store.Records()); contains(got, "Copy") || contains(got, "M4") {
		t.Fatalf("records = %v, want hidden .pdca sources skipped", got)
	}

	path := StorePath(t.TempDir(), []string{root})
	if err := store.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(loaded.Records()); len(got) != 4 {
		t.Fatalf("loaded records = %v, want 4", got)
	}

	// Unchanged files are reused; a changed file is reparsed.
	write("A.cs", "public class A { public void Renamed() {} }\n")
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(aPath, future, future); err != nil {
		t.Fatal(err)
	}
	stats, err = Scan(context.Background(), []string{root}, loaded, nil)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Parsed != 1 || stats.Reused != 1 {
		t.Fatalf("second scan = %+v, want 1 parsed (changed A) and 1 reused (B)", stats)
	}
	got := names(loaded.Records())
	if contains(got, "M1") || !contains(got, "Renamed") {
		t.Fatalf("records after change = %v, want Renamed without M1", got)
	}

	// Deleting a file invalidates its records on the next scan.
	if err := os.Remove(bPath); err != nil {
		t.Fatal(err)
	}
	stats, err = Scan(context.Background(), []string{root}, loaded, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !stats.Changed {
		t.Fatal("deletion did not mark the store changed")
	}
	got = names(loaded.Records())
	if contains(got, "B") || contains(got, "M2") {
		t.Fatalf("records after delete = %v, want B/M2 gone", got)
	}
}

func TestMergeDeduplicates(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "A.cs")
	if err := os.WriteFile(path, []byte("public class A {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	rec := Record{Name: "A", Kind: KindClass, Path: path, Line: 0, Col: 15, EndLine: 0, EndCol: 16}
	if !store.Merge([]Record{rec}) {
		t.Fatal("first merge reported no change")
	}
	if store.Merge([]Record{rec}) {
		t.Fatal("duplicate merge reported a change")
	}
	if len(store.Records()) != 1 {
		t.Fatalf("records = %+v, want exactly the merged one", store.Records())
	}
}

func TestSearchRanking(t *testing.T) {
	ix := Build([]Record{
		{Name: "CreateBatch", Kind: KindMethod, Container: "Widget", Path: "b.cs", Line: 9},
		{Name: "CreateBar", Kind: KindMethod, Container: "Widget", Path: "a.cs", Line: 3},
		{Name: "TargetMethod", Kind: KindMethod, Container: "TargetClass", Path: "t.cs", Line: 4},
		{Name: "HTTPServer", Kind: KindClass, Path: "h.cs", Line: 0},
	})
	if got := ix.Search("CreateBatch", 10); len(got) == 0 || got[0].Name != "CreateBatch" {
		t.Fatalf("exact search = %+v, want CreateBatch first", got)
	}
	got := ix.Search("create", 10)
	if len(got) != 2 {
		t.Fatalf("prefix search = %+v, want both Create* records", got)
	}
	if got := ix.Search("targetclass", 10); len(got) != 1 || got[0].Name != "TargetMethod" {
		t.Fatalf("container search = %+v, want TargetMethod via container token", got)
	}
	if got := ix.Search("httpserver", 10); len(got) != 1 || got[0].Name != "HTTPServer" {
		t.Fatalf("camel search = %+v, want HTTPServer", got)
	}
	if got := ix.Search("zzzz", 10); len(got) != 0 {
		t.Fatalf("no-match search = %+v, want empty", got)
	}
	if got := ix.Search("", 10); len(got) != 0 {
		t.Fatalf("empty search = %+v, want empty", got)
	}
	if got := ix.Search("create", 1); len(got) != 1 {
		t.Fatalf("limited search = %+v, want exactly 1", got)
	}
}

func names(records []Record) []string {
	out := make([]string, len(records))
	for i, r := range records {
		out[i] = r.Name
	}
	return out
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
