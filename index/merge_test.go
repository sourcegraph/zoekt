package index

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"
)

func TestMergeRepositoryLimit(t *testing.T) {
	// Leave one uint16 repository ID available for the second input shard.
	empty := newShardBuilder(0)
	empty.indexFormatVersion = NextIndexFormatVersion
	for i := range (1 << 16) - 1 {
		if err := empty.setRepository(&zoekt.Repository{
			ID: uint32(i + 1), Name: fmt.Sprintf("empty-%d", i),
			RawConfig: map[string]string{"priority": "100"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	var prefix bytes.Buffer
	if err := empty.Write(&prefix); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		tailRepos int
		document  bool
	}{
		{name: "at limit", tailRepos: 1, document: true},
		{name: "over limit with document", tailRepos: 2, document: true},
		{name: "over limit without documents", tailRepos: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tail := newShardBuilder(0)
			tail.indexFormatVersion = NextIndexFormatVersion
			for i := range tc.tailRepos {
				if err := tail.setRepository(&zoekt.Repository{
					ID: uint32((1 << 16) + i), Name: fmt.Sprintf("tail-%d", i),
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.document {
				if err := tail.Add(Document{Name: "owned.txt", Content: []byte("needle")}); err != nil {
					t.Fatal(err)
				}
			}
			var suffix bytes.Buffer
			if err := tail.Write(&suffix); err != nil {
				t.Fatal(err)
			}
			path, _, err := Merge(t.TempDir(), &memSeeker{prefix.Bytes()}, &memSeeker{suffix.Bytes()})
			if tc.tailRepos > 1 {
				if err == nil || err.Error() != "too many repos in shard: max is 65536" {
					t.Fatalf("Merge: got %v, want repository limit error", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			s, err := NewSearcher(&memSeeker{data})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			result, err := s.Search(context.Background(), &query.Substring{Pattern: "needle"}, &zoekt.SearchOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Files) != 1 || result.Files[0].Repository != "tail-0" || result.Files[0].RepositoryID != 1<<16 {
				t.Fatalf("document ownership at repository limit: got %+v", result.Files)
			}
		})
	}
}

func TestMergePreservesEmptyRepositories(t *testing.T) {
	for _, tc := range []struct {
		name       string
		compound   bool
		empty      []bool
		tombstones bool
	}{
		{name: "simple mixed", empty: []bool{true, false, true, false, true}},
		{name: "simple all empty", empty: []bool{true, true}},
		{name: "compound mixed", compound: true, empty: []bool{true, false, true, false, true}},
		{name: "compound all empty", compound: true, empty: []bool{true, true}},
		{name: "compound tombstones", compound: true, empty: []bool{true, false, true, false, true}, tombstones: true},
		{name: "only empty survives tombstones", compound: true, empty: []bool{true, false, true}, tombstones: true},
		{name: "all tombstoned", compound: true, empty: []bool{true, false}, tombstones: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var repos []*zoekt.Repository
			var wantRepos []*zoekt.Repository
			var docs [][]Document
			var wantFiles []string
			for i, empty := range tc.empty {
				name := fmt.Sprintf("repo%d", i)
				repos = append(repos, &zoekt.Repository{
					ID: uint32(i + 1), Name: name,
					Branches:   []zoekt.RepositoryBranch{{Name: "HEAD", Version: fmt.Sprintf("%040d", i)}},
					Tombstone:  tc.tombstones && i < 2,
					SubRepoMap: map[string]*zoekt.Repository{},
				})
				if !repos[i].Tombstone {
					wantRepos = append(wantRepos, repos[i])
				}
				var documents []Document
				if !empty {
					documents = []Document{{Name: name + ".txt", Content: []byte("needle " + name), Branches: []string{"HEAD"}}}
					if !repos[i].Tombstone {
						wantFiles = append(wantFiles, name+"/"+name+".txt")
					}
				}
				docs = append(docs, documents)
			}
			var inputs []IndexFile
			addInput := func(b *ShardBuilder) {
				t.Helper()
				var buf bytes.Buffer
				if err := b.Write(&buf); err != nil {
					t.Fatal(err)
				}
				inputs = append(inputs, &memSeeker{buf.Bytes()})
			}
			if tc.compound {
				addInput(testShardBuilderCompound(t, repos, docs))
			} else {
				for i, repo := range repos {
					addInput(testShardBuilder(t, repo, docs[i]...))
				}
			}
			// Merge again to exercise empty repositories in the resulting compound shard.
			for round := range 2 {
				path, _, err := Merge(t.TempDir(), inputs...)
				if len(wantRepos) == 0 {
					if err == nil || err.Error() != "merge: no repositories left to merge" {
						t.Fatalf("Merge: got %v, want no repositories left to merge", err)
					}
					break
				}
				if err != nil {
					t.Fatalf("round %d: Merge: %v", round, err)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				input := &memSeeker{data}
				got, _, err := ReadMetadata(input)
				if err != nil {
					t.Fatal(err)
				}
				if diff := cmp.Diff(wantRepos, got, cmpopts.IgnoreUnexported(zoekt.Repository{})); diff != "" {
					t.Fatalf("round %d metadata (-want +got):\n%s", round, diff)
				}
				s, err := NewSearcher(input)
				if err != nil {
					t.Fatal(err)
				}
				listed, err := s.List(context.Background(), &query.Const{Value: true}, nil)
				if err != nil {
					s.Close()
					t.Fatal(err)
				}
				var listedRepos []*zoekt.Repository
				for _, entry := range listed.Repos {
					listedRepos = append(listedRepos, &entry.Repository)
					wantDocuments := 0
					if !tc.empty[entry.Repository.ID-1] {
						wantDocuments = 1
					}
					if entry.Stats.Documents != wantDocuments {
						t.Errorf("%s: documents = %d, want %d", entry.Repository.Name, entry.Stats.Documents, wantDocuments)
					}
				}
				if diff := cmp.Diff(wantRepos, listedRepos, cmpopts.IgnoreUnexported(zoekt.Repository{})); diff != "" {
					t.Errorf("listed repositories (-want +got):\n%s", diff)
				}
				result, err := s.Search(context.Background(), &query.Substring{Pattern: "needle"}, &zoekt.SearchOptions{})
				s.Close()
				if err != nil {
					t.Fatal(err)
				}
				var gotFiles []string
				for _, f := range result.Files {
					gotFiles = append(gotFiles, f.Repository+"/"+f.FileName)
					if diff := cmp.Diff([]string{"HEAD"}, f.Branches); diff != "" {
						t.Fatalf("search branches (-want +got):\n%s", diff)
					}
				}
				slices.Sort(gotFiles)
				if diff := cmp.Diff(wantFiles, gotFiles); diff != "" {
					t.Fatalf("search results (-want +got):\n%s", diff)
				}
				inputs = []IndexFile{input}
			}
		})
	}
}

func TestMergeExplodePreservesOverlappingFileRanks(t *testing.T) {
	// The short generated test must follow the longer non-generated test.
	// Skipped content loses its original bytes, but not its stored category.
	docs := []Document{
		{Name: "vendor/mock_test.go", Content: []byte("// Code generated by mockgen. DO NOT EDIT.\npackage mock")},
		{Name: "much_longer_handwritten_test.go", Content: []byte("package tests")},
		{Name: "skipped.go", Content: []byte("// Code generated by mockgen. DO NOT EDIT.\npackage mock"), SkipReason: SkipReasonTooManyTrigrams},
	}
	wantNames := []string{"much_longer_handwritten_test.go", "vendor/mock_test.go", "skipped.go"}
	wantCategories := []FileCategory{FileCategoryTest, FileCategoryTest, FileCategoryGenerated}
	check := func(d *indexData) {
		t.Helper()
		if got := len(d.fileBranchMasks); got != len(d.repoMetaData)*len(docs) {
			t.Fatalf("document count = %d", got)
		}
		for i := range d.fileBranchMasks {
			j := i % len(docs)
			if got := string(d.fileName(uint32(i))); got != wantNames[j] {
				t.Fatalf("document %d = %q, want %q", i, got, wantNames[j])
			}
			if got := d.getCategory(uint32(i)); got != wantCategories[j] {
				t.Fatalf("document %d category = %v, want %v", i, got, wantCategories[j])
			}
		}
	}
	var inputs []*indexData
	for _, name := range []string{"repo1", "repo2"} {
		b, err := NewBuilder(Options{
			IndexDir: t.TempDir(), DisableCTags: true,
			RepositoryDescription: zoekt.Repository{Name: name},
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, doc := range docs {
			if err := b.Add(doc); err != nil {
				t.Fatal(err)
			}
		}
		if err := b.Finish(); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(b.opts.shardName(0))
		if err != nil {
			t.Fatal(err)
		}
		s, err := NewSearcher(&memSeeker{data})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		d := s.(*indexData)
		check(d)
		inputs = append(inputs, d)
	}
	sb, err := merge(inputs...)
	if err != nil {
		t.Fatal(err)
	}
	merged := searcherForTest(t, sb)
	defer merged.Close()
	check(merged.(*indexData))
	var buf bytes.Buffer
	if err := sb.Write(&buf); err != nil {
		t.Fatal(err)
	}
	exploded, err := explode(t.TempDir(), &memSeeker{buf.Bytes()})
	if err != nil {
		t.Fatal(err)
	}
	if len(exploded) != len(inputs) {
		t.Fatalf("exploded %d shards, want %d", len(exploded), len(inputs))
	}
	for path := range exploded {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		s, err := NewSearcher(&memSeeker{data})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		check(s.(*indexData))
	}
}

func TestMergePreservesStoredCategoryForSkippedGeneratedFile(t *testing.T) {
	sb, err := NewShardBuilder(&zoekt.Repository{Name: "repo"})
	if err != nil {
		t.Fatalf("NewShardBuilder: %v", err)
	}

	err = sb.Add(Document{
		Name:       "generated.go",
		Content:    []byte("// Code generated by protoc-gen-go. DO NOT EDIT.\npackage generated\n"),
		SkipReason: SkipReasonTooManyTrigrams,
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}

	tmpDir := t.TempDir()
	inputPath := filepath.Join(tmpDir, "input.zoekt")
	if err := builderWriteAll(inputPath, sb); err != nil {
		t.Fatalf("builderWriteAll: %v", err)
	}

	inputFile, err := os.Open(inputPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer inputFile.Close()

	indexFile, err := NewIndexFile(inputFile)
	if err != nil {
		t.Fatalf("NewIndexFile: %v", err)
	}
	defer indexFile.Close()

	tmpName, dstName, err := Merge(tmpDir, indexFile)
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if err := os.Rename(tmpName, dstName); err != nil {
		t.Fatalf("Rename: %v", err)
	}

	mergedFile, err := os.Open(dstName)
	if err != nil {
		t.Fatalf("Open merged shard: %v", err)
	}
	defer mergedFile.Close()

	mergedIndexFile, err := NewIndexFile(mergedFile)
	if err != nil {
		t.Fatalf("NewIndexFile merged shard: %v", err)
	}
	defer mergedIndexFile.Close()

	searcher, err := NewSearcher(mergedIndexFile)
	if err != nil {
		t.Fatalf("NewSearcher: %v", err)
	}
	defer searcher.Close()

	data := searcher.(*indexData)
	if got := data.getCategory(0); got != FileCategoryGenerated {
		t.Fatalf("got category %v, want %v", got, FileCategoryGenerated)
	}
}

// We compare 2 simple shards before and after the transformation
// explode(merge(shard1, shard2)). We expect the input and output shards to be
// identical.
func TestExplode(t *testing.T) {
	simpleShards := []string{
		".././testdata/shards/repo_v16.00000.zoekt",
		".././testdata/shards/repo2_v16.00000.zoekt",
	}

	// repo name -> IndexMetadata
	m := make(map[string]*zoekt.IndexMetadata, 2)

	// merge
	var files []IndexFile
	for _, fn := range simpleShards {
		f, err := os.Open(fn)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()

		indexFile, err := NewIndexFile(f)
		if err != nil {
			t.Fatal(err)
		}
		defer indexFile.Close()

		// We save indexMeta because the fields ID and IndexTime are the 2 sources of
		// non-determinism when building a new shard.
		repoMeta, indexMeta, err := ReadMetadata(indexFile)
		if err != nil {
			t.Fatal(err)
		}
		if len(repoMeta) != 1 {
			t.Fatal("this test assumes that indexFile contains only 1 repo")
		}
		m[repoMeta[0].Name] = indexMeta

		files = append(files, indexFile)
	}

	tmpDir := t.TempDir()
	tmpName, dstName, err := Merge(tmpDir, files...)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Rename(tmpName, dstName)
	if err != nil {
		t.Fatal(err)
	}

	// explode
	f, err := os.Open(dstName)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	indexFile, err := NewIndexFile(f)
	if err != nil {
		t.Fatal(err)
	}
	defer indexFile.Close()

	overwriteIndexTimeAndID := func(ib *ShardBuilder) {
		ib.ID = m[ib.repoList[0].Name].ID
		ib.IndexTime = m[ib.repoList[0].Name].IndexTime
	}
	exploded, err := explode(tmpDir, indexFile, overwriteIndexTimeAndID)
	if err != nil {
		t.Fatal(err)
	}
	for tmp, final := range exploded {
		err = os.Rename(tmp, final)
		if err != nil {
			t.Fatal(err)
		}
	}

	for _, s := range simpleShards {
		checkSameShards(t, s, filepath.Join(tmpDir, filepath.Base(s)))
	}
}

func TestMergeExplodePreservesEmptyRepositories(t *testing.T) {
	for _, tc := range []struct {
		name       string
		empty      []bool
		tombstones bool
	}{
		{name: "mixed", empty: []bool{true, false, true, false, true}},
		{name: "all empty", empty: []bool{true, true}},
		{name: "tombstones", empty: []bool{true, false, true, false, true}, tombstones: true},
		{name: "all tombstoned", empty: []bool{true, false}, tombstones: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			var inputs []IndexFile
			var repos []*zoekt.Repository
			for i, empty := range tc.empty {
				repo := &zoekt.Repository{
					ID: uint32(i + 1), Name: fmt.Sprintf("repo%d", i),
					Branches:   []zoekt.RepositoryBranch{{Name: "HEAD", Version: fmt.Sprintf("%040d", i)}},
					SubRepoMap: map[string]*zoekt.Repository{},
				}
				var docs []Document
				if !empty {
					docs = []Document{{Name: "owned.txt", Content: []byte("needle"), Branches: []string{"HEAD"}}}
				}
				var buf bytes.Buffer
				if err := testShardBuilder(t, repo, docs...).Write(&buf); err != nil {
					t.Fatal(err)
				}
				inputs = append(inputs, &memSeeker{buf.Bytes()})
				repos = append(repos, repo)
			}
			tmp, compound, err := Merge(dir, inputs...)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(tmp, compound); err != nil {
				t.Fatal(err)
			}
			// Tombstone both an empty and a nonempty repository after merging.
			if tc.tombstones {
				repos[0].Tombstone = true
				repos[1].Tombstone = true
				tmp, meta, err := JsonMarshalRepoMetaTemp(compound, repos)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(tmp, meta); err != nil {
					t.Fatal(err)
				}
			}
			if err := Explode(dir, compound); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(compound); !os.IsNotExist(err) {
				t.Fatalf("compound was not removed: %v", err)
			}
			shards, err := filepath.Glob(filepath.Join(dir, "*.zoekt"))
			if err != nil {
				t.Fatal(err)
			}
			var gotRepos []*zoekt.Repository
			for _, shard := range shards {
				data, err := os.ReadFile(shard)
				if err != nil {
					t.Fatal(err)
				}
				s, err := NewSearcher(&memSeeker{data})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				listed, err := s.List(context.Background(), &query.Const{Value: true}, nil)
				if err != nil || len(listed.Repos) != 1 {
					t.Fatalf("expected one listed repository in %s: %v, %v", shard, listed, err)
				}
				repo := listed.Repos[0].Repository
				gotRepos = append(gotRepos, &repo)
				wantDocuments := 0
				if !tc.empty[repo.ID-1] {
					wantDocuments = 1
				}
				result, err := s.Search(context.Background(), &query.Substring{Pattern: "needle"}, &zoekt.SearchOptions{})
				if err != nil || len(result.Files) != wantDocuments || listed.Repos[0].Stats.Documents != wantDocuments {
					t.Fatalf("%s: expected %d documents, got list=%+v search=%+v err=%v", repo.Name, wantDocuments, listed, result, err)
				}
				for _, file := range result.Files {
					if file.Repository != repo.Name || file.RepositoryID != repo.ID || file.FileName != "owned.txt" || !slices.Equal(file.Branches, []string{"HEAD"}) {
						t.Fatalf("incorrect document ownership or branches: %+v", file)
					}
				}
			}
			var wantRepos []*zoekt.Repository
			for _, repo := range repos {
				if !repo.Tombstone {
					wantRepos = append(wantRepos, repo)
				}
			}
			if diff := cmp.Diff(wantRepos, gotRepos, cmpopts.IgnoreUnexported(zoekt.Repository{})); diff != "" {
				t.Fatalf("exploded repositories (-want +got):\n%s", diff)
			}
		})
	}
}

// TestExplodeEmptyShard verifies that exploding a compound shard with zero
// repositories removes the shard and returns success, instead of failing and
// leaving an unusable shard on disk. A compound shard reaches this state once
// all of its repos have been tombstoned and merged out. Such a shard cannot be
// loaded by zoekt-webserver, so leaving it in place drives up the indexed
// search error rate until it is removed.
func TestExplodeEmptyShard(t *testing.T) {
	dir := t.TempDir()

	// Build a compound shard that contains no repositories.
	sb := newShardBuilder(0)
	sb.indexFormatVersion = NextIndexFormatVersion
	path := filepath.Join(dir, fmt.Sprintf("compound-empty_v%d.00000.zoekt", NextIndexFormatVersion))
	if err := builderWriteAll(path, sb); err != nil {
		t.Fatalf("builderWriteAll: %v", err)
	}

	// Confirm the shard really is the empty-shard case.
	if _, _, err := ReadMetadataPath(path); !errors.Is(err, ErrEmptyShard) {
		t.Fatalf("ReadMetadataPath: got %v, want ErrEmptyShard", err)
	}

	// Explode should remove the empty shard and return nil.
	if err := Explode(dir, path); err != nil {
		t.Fatalf("Explode: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("empty shard was not removed, stat err = %v", err)
	}
}

// checkSameShards compares 2 shards byte by byte. The shards are expected to be
// small enough to be read in all at once.
func checkSameShards(t *testing.T, shard1, shard2 string) {
	t.Helper()
	b1, err := os.ReadFile(shard1)
	if err != nil {
		t.Fatal(err)
	}

	b2, err := os.ReadFile(shard2)
	if err != nil {
		t.Fatal(err)
	}

	// We could also use bytes.Equal, but the output of cmd.Diff is very helpful for
	// differences in metadata.
	d := cmp.Diff(b1, b2)
	if d == "" {
		return
	}

	if *update {
		t.Logf("updating %s", shard1)
		err := os.WriteFile(shard1, b2, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		return
	}

	t.Fatalf("-%s\n+%s:\n%s", shard1, shard2, d)
}

// Merged documents carry no SkipReason, so merge and explode must copy each
// repository's skipped file counts from its source shard.
func TestMergeExplodePreservesSkippedFiles(t *testing.T) {
	inputDir, mergeDir := t.TempDir(), t.TempDir()
	branches := []zoekt.RepositoryBranch{{Name: "main"}, {Name: "dev"}}

	build := func(name string, docs ...Document) *os.File {
		sb, err := NewShardBuilder(&zoekt.Repository{Name: name, Branches: branches})
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range docs {
			if err := sb.Add(d); err != nil {
				t.Fatal(err)
			}
		}
		fn := filepath.Join(inputDir, name+".zoekt")
		if err := builderWriteAll(fn, sb); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(fn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}

	readSkipped := func(paths ...string) map[string]zoekt.SkippedFiles {
		got := map[string]zoekt.SkippedFiles{}
		for _, p := range paths {
			repos, _, err := ReadMetadataPath(p)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range repos {
				got[r.Name] = r.SkippedFiles
			}
		}
		return got
	}

	var inputs []IndexFile
	for _, f := range []*os.File{
		build("a",
			Document{Name: "large", SkipReason: SkipReasonTooLarge, Branches: []string{"main", "dev"}},
			Document{Name: "bin", Content: []byte("a\x00b"), Branches: []string{"dev"}},
			Document{Name: "text", Content: []byte("not skipped"), Branches: []string{"main"}}),
		build("b",
			Document{Name: "trigrams", SkipReason: SkipReasonTooManyTrigrams, Branches: []string{"main"}}),
	} {
		indexFile, err := NewIndexFile(f)
		if err != nil {
			t.Fatal(err)
		}
		defer indexFile.Close()
		inputs = append(inputs, indexFile)
	}

	want := map[string]zoekt.SkippedFiles{
		"a": {
			TooLarge: zoekt.SkippedFileCount{Total: 1, DefaultBranch: 1},
			Binary:   zoekt.SkippedFileCount{Total: 1, DefaultBranch: 0},
		},
		"b": {
			TooManyTrigrams: zoekt.SkippedFileCount{Total: 1, DefaultBranch: 1},
		},
	}

	tmpName, compound, err := Merge(mergeDir, inputs...)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpName, compound); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(want, readSkipped(compound)); diff != "" {
		t.Fatalf("merged mismatch (-want +got):\n%s", diff)
	}

	f, err := os.Open(compound)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	indexFile, err := NewIndexFile(f)
	if err != nil {
		t.Fatal(err)
	}
	defer indexFile.Close()
	exploded, err := explode(mergeDir, indexFile)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for tmp, final := range exploded {
		if err := os.Rename(tmp, final); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, final)
	}
	if diff := cmp.Diff(want, readSkipped(paths...)); diff != "" {
		t.Fatalf("exploded mismatch (-want +got):\n%s", diff)
	}
}

// TestMergeExplodePreservesHighBranches tests that merge and explode keep the
// branches of documents beyond the 32nd branch of a repository.
func TestMergeExplodePreservesHighBranches(t *testing.T) {
	var branches []zoekt.RepositoryBranch
	for i := range 40 {
		branches = append(branches, zoekt.RepositoryBranch{Name: fmt.Sprintf("b%d", i), Version: "v"})
	}
	repo := &zoekt.Repository{Name: "repo", ID: 1, Branches: branches}
	want := []string{"b0", "b31", "b32", "b39"}
	b := testShardBuilder(t, repo, Document{Name: "f", Content: []byte("content"), Branches: want})

	var buf bytes.Buffer
	if err := b.Write(&buf); err != nil {
		t.Fatal(err)
	}
	f := &memSeeker{buf.Bytes()}
	tmpName, _, err := Merge(t.TempDir(), f)
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	compound, err := os.ReadFile(tmpName)
	if err != nil {
		t.Fatal(err)
	}

	exploded, err := explode(t.TempDir(), &memSeeker{compound})
	if err != nil {
		t.Fatalf("explode: %v", err)
	}
	for tmp := range exploded {
		data, err := os.ReadFile(tmp)
		if err != nil {
			t.Fatal(err)
		}
		s, err := NewSearcher(&memSeeker{data})
		if err != nil {
			t.Fatal(err)
		}
		d := s.(*indexData)
		if got := d.gatherBranches(0, d.fileBranchMasks[0]); !cmp.Equal(got, want) {
			t.Errorf("branches after merge and explode = %v, want %v", got, want)
		}
	}
}
