package index

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/sourcegraph/zoekt"
)

func TestReadLiveDocuments(t *testing.T) {
	dir := t.TempDir()
	opts := Options{
		IndexDir: dir,
		RepositoryDescription: zoekt.Repository{
			Name:     "repo",
			ID:       1,
			Branches: []zoekt.RepositoryBranch{{Name: "main", Version: "v1"}, {Name: "release", Version: "r1"}},
		},
		DisableCTags: true,
		SizeMax:      100,
	}
	opts.SetDefaults()
	build := func(opts Options, changed []string, docs ...Document) {
		t.Helper()
		b, err := NewBuilder(opts)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range changed {
			b.MarkFileAsChangedOrRemoved(p)
		}
		for _, doc := range docs {
			if err := b.Add(doc); err != nil {
				t.Fatal(err)
			}
		}
		if err := b.Finish(); err != nil {
			t.Fatal(err)
		}
	}
	sym := &zoekt.Symbol{Kind: "function", Parent: "T", ParentKind: "type"}
	build(opts, nil,
		Document{Name: "kept.go", Content: []byte("package kept\nfunc Kept() {}\n"), Branches: []string{"main", "release"},
			Symbols: []DocumentSection{{Start: 18, End: 22}}, SymbolsMetaData: []*zoekt.Symbol{sym}},
		Document{Name: "changed.go", Content: []byte("package changed // old\n"), Branches: []string{"main", "release"}},
		Document{Name: "large.txt", Content: []byte(strings.Repeat("x", 200)), Branches: []string{"main"}},
		Document{Name: "binary.bin", Content: []byte("bin\x00ary"), Branches: []string{"release"}},
	)

	// A delta changes changed.go on main only, so both of its versions move
	// to the delta shard.
	delta := opts
	delta.IsDelta = true
	delta.RepositoryDescription.Branches = []zoekt.RepositoryBranch{{Name: "main", Version: "v2"}, {Name: "release", Version: "r1"}}
	build(delta, []string{"changed.go"},
		Document{Name: "changed.go", Content: []byte("package changed // new\n"), Branches: []string{"main"}},
		Document{Name: "changed.go", Content: []byte("package changed // old\n"), Branches: []string{"release"}},
	)

	shards := opts.FindAllShards()
	if len(shards) != 2 {
		t.Fatalf("got shards %v, want a base and a delta shard", shards)
	}
	var files []IndexFile
	for _, p := range shards {
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		file, err := NewIndexFile(f)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	var got []Document
	if err := ReadLiveDocuments(files, func(d Document) error {
		got = append(got, d)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	want := []Document{
		{Name: "binary.bin", Branches: []string{"release"}, SkipReason: SkipReasonBinary},
		{Name: "kept.go", Content: []byte("package kept\nfunc Kept() {}\n"), Branches: []string{"main", "release"},
			Symbols: []DocumentSection{{Start: 18, End: 22}}, SymbolsMetaData: []*zoekt.Symbol{sym}},
		{Name: "large.txt", Branches: []string{"main"}, SkipReason: SkipReasonTooLarge},
		{Name: "changed.go", Content: []byte("package changed // new\n"), Branches: []string{"main"}, Symbols: []DocumentSection{}, SymbolsMetaData: []*zoekt.Symbol{}},
		{Name: "changed.go", Content: []byte("package changed // old\n"), Branches: []string{"release"}, Symbols: []DocumentSection{}, SymbolsMetaData: []*zoekt.Symbol{}},
	}
	// Builders order a shard's documents by their rank, so compare the base
	// shard's as a set.
	sortBase := func(docs []Document) {
		slices.SortFunc(docs[:3], func(a, b Document) int { return strings.Compare(a.Name, b.Name) })
	}
	if len(got) != len(want) {
		t.Fatalf("got %d documents, want %d: %v", len(got), len(want), got)
	}
	sortBase(got)
	// The language and category are the builder's; the rebuild below checks
	// they carry over.
	if diff := cmp.Diff(want, got, cmp.AllowUnexported(Document{}), cmpopts.IgnoreFields(Document{}, "Language", "Category")); diff != "" {
		t.Fatalf("live documents mismatch (-want +got):\n%s", diff)
	}

	// Rebuilding the live documents into fresh shards searches like the
	// shards they came from.
	out := opts
	out.IndexDir = filepath.Join(t.TempDir(), "out")
	if err := os.MkdirAll(out.IndexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	build(out, nil, got...)
	rebuilt := out.FindAllShards()
	if len(rebuilt) != 1 {
		t.Fatalf("got rebuilt shards %v, want 1", rebuilt)
	}
	f, err := os.Open(rebuilt[0])
	if err != nil {
		t.Fatal(err)
	}
	file, err := NewIndexFile(f)
	if err != nil {
		t.Fatal(err)
	}
	var again []Document
	if err := ReadLiveDocuments([]IndexFile{file}, func(d Document) error {
		again = append(again, d)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(again, func(a, b Document) int {
		return strings.Compare(a.Name+strings.Join(a.Branches, ","), b.Name+strings.Join(b.Branches, ","))
	})
	slices.SortFunc(got, func(a, b Document) int {
		return strings.Compare(a.Name+strings.Join(a.Branches, ","), b.Name+strings.Join(b.Branches, ","))
	})
	if diff := cmp.Diff(got, again, cmp.AllowUnexported(Document{})); diff != "" {
		t.Fatalf("rebuilt documents mismatch (-want +got):\n%s", diff)
	}
}
