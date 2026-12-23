package index

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/internal/testutil"
)

var update = flag.Bool("update", false, "update golden file")

func TestOptionsSetDefaultsUsesRepositoryPaths(t *testing.T) {
	opts := Options{
		RepositoryDescription: zoekt.Repository{
			URL: "https://github.com/sourcegraph/zoekt",
		},
	}
	opts.SetDefaults()

	if got, want := opts.RepositoryDescription.Name, "github.com/sourcegraph/zoekt"; got != want {
		t.Fatalf("repository name = %q, want %q", got, want)
	}
}

// ensure we don't regress on how we build v16
func TestBuildv16(t *testing.T) {
	dir := t.TempDir()

	opts := Options{
		IndexDir: dir,
		RepositoryDescription: zoekt.Repository{
			Name:     "repo",
			Source:   "./testdata/repo/",
			Metadata: map[string]string{"foo": "bar"},
		},
		DisableCTags: true,
	}
	opts.SetDefaults()

	b, err := NewBuilder(opts)
	if err != nil {
		t.Fatal(err)
	}

	for _, p := range []string{"main.go"} {
		blob, err := os.ReadFile(filepath.Join("../testdata/repo", p))
		if err != nil {
			t.Fatal(err)
		}
		if err := b.AddFile(p, blob); err != nil {
			t.Fatal(err)
		}
	}

	wantP := filepath.Join("../testdata/shards", "repo_v16.00000.zoekt")

	// fields indexTime and id depend on time. For this test, we copy the fields from
	// the old shard.
	_, wantMetadata, err := ReadMetadataPath(wantP)
	if err != nil {
		t.Fatal(err)
	}
	b.indexTime = wantMetadata.IndexTime
	b.id = wantMetadata.ID

	if err := b.Finish(); err != nil {
		t.Fatal(err)
	}

	gotP := filepath.Join(dir, "repo_v16.00000.zoekt")

	if *update {
		data, err := os.ReadFile(gotP)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(wantP, data, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		return
	}

	got, err := os.ReadFile(gotP)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(wantP)
	if err != nil {
		t.Fatal(err)
	}

	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("mismatch (-want +got):\n%s", d)
	}
}

func TestFlags(t *testing.T) {
	cases := []struct {
		args []string
		want Options
	}{{
		// Defaults
		args: []string{},
		want: Options{},
	}, {
		args: []string{"-index", "/tmp"},
		want: Options{
			IndexDir: "/tmp",
		},
	}, {
		// single large file pattern
		args: []string{"-large_file", "*.md"},
		want: Options{
			LargeFiles: []string{"*.md"},
		},
	}, {
		// multiple large file pattern
		args: []string{"-large_file", "*.md", "-large_file", "*.yaml"},
		want: Options{
			LargeFiles: []string{"*.md", "*.yaml"},
		},
	}, {
		// multiple large file pattern with negated pattern
		args: []string{"-large_file", "*.md", "-large_file", "!*.yaml"},
		want: Options{
			LargeFiles: []string{"*.md", "!*.yaml"},
		},
	}, {
		// multiple large file pattern with escaped character
		args: []string{"-large_file", "*.md", "-large_file", "\\!*.yaml"},
		want: Options{
			LargeFiles: []string{"*.md", "\\!*.yaml"},
		},
	}}

	ignored := []cmp.Option{
		// depends on $PATH setting.
		cmpopts.IgnoreFields(Options{}, "CTagsPath"),
		cmpopts.IgnoreFields(Options{}, "ScipCTagsPath"),
		cmpopts.IgnoreFields(Options{}, "changedOrRemovedFiles"),
		cmpopts.IgnoreFields(zoekt.Repository{}, "priority"),
	}

	for _, c := range cases {
		c.want.SetDefaults()
		// depends on $PATH setting.
		c.want.CTagsPath = ""

		got := Options{}
		fs := flag.NewFlagSet("", flag.ContinueOnError)
		got.Flags(fs)
		if err := fs.Parse(c.args); err != nil {
			t.Errorf("failed to parse args %v: %v", c.args, err)
		} else if d := cmp.Diff(c.want, got, ignored...); d != "" {
			t.Errorf("mismatch for %v (-want +got):\n%s", c.args, d)
		}
	}
}

func TestIncrementalSkipIndexing(t *testing.T) {
	cases := []struct {
		name string
		want bool
		opts Options
	}{{
		name: "v17-noop",
		want: true,
		opts: Options{
			RepositoryDescription: zoekt.Repository{
				Name: "repo17",
			},
			SizeMax:      2097152,
			DisableCTags: true,
		},
	}, {
		name: "v16-noop",
		want: true,
		opts: Options{
			RepositoryDescription: zoekt.Repository{
				Name: "repo",
			},
			SizeMax:      2097152,
			DisableCTags: true,
		},
	}, {
		name: "v17-id",
		want: false,
		opts: Options{
			RepositoryDescription: zoekt.Repository{
				Name: "repo17",
				RawConfig: map[string]string{
					"repoid": "123",
				},
			},
			SizeMax:      2097152,
			DisableCTags: true,
		},
	}, {
		name: "doesnotexist",
		want: false,
		opts: Options{
			RepositoryDescription: zoekt.Repository{
				Name: "doesnotexist",
			},
			SizeMax:      2097152,
			DisableCTags: true,
		},
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.IndexDir = "../testdata/shards"
			t.Log(tc.opts.IndexState())
			got := tc.opts.IncrementalSkipIndexing()
			if got != tc.want {
				t.Fatalf("want %v got %v", tc.want, got)
			}
		})
	}
}

func TestMain(m *testing.M) {
	testutil.Main(m)
}

func TestDontCountContentOfSkippedFiles(t *testing.T) {
	b, err := NewBuilder(Options{RepositoryDescription: zoekt.Repository{
		Name: "foo",
	}})
	if err != nil {
		t.Fatal(err)
	}

	// content with at least 100 bytes
	binary := append([]byte("abc def \x00"), make([]byte, 100)...)
	err = b.Add(Document{
		Name:    "f1",
		Content: binary,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(b.todo) != 1 || b.todo[0].SkipReason == SkipReasonNone {
		t.Fatalf("document should have been skipped")
	}
	if b.todo[0].Content != nil {
		t.Fatalf("document content should be empty")
	}
	if b.size >= 100 {
		t.Fatalf("content of skipped documents should not count towards shard size thresold")
	}
}

func TestPartialSuccess(t *testing.T) {
	dir := t.TempDir()

	opts := Options{
		IndexDir:    dir,
		ShardMax:    1024,
		SizeMax:     1 << 20,
		Parallelism: 1,
	}
	opts.RepositoryDescription.Name = "repo"
	opts.SetDefaults()

	b, err := NewBuilder(opts)
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}

	for i := range 4 {
		nm := fmt.Sprintf("F%d", i)
		_ = b.AddFile(nm, []byte(strings.Repeat("01234567\n", 128)))
	}
	b.buildError = fmt.Errorf("any error")

	// No error checking.
	_ = b.Finish()

	// Finish cleans up temporary files.
	if fs, err := filepath.Glob(dir + "/*"); err != nil {
		t.Errorf("glob(%s): %v", dir, err)
	} else if len(fs) != 0 {
		t.Errorf("got shards %v, want []", fs)
	}
}

func TestIndexStateNullSibling(t *testing.T) {
	o := Options{IndexDir: t.TempDir(), RepositoryDescription: zoekt.Repository{Name: "repo"}}
	o.SetDefaults()
	shards := createTestShard(t, o.IndexDir, o.RepositoryDescription, 3)
	require.NoError(t, os.WriteFile(shards[2]+".meta", []byte("null"), 0o600))
	if state, _ := o.IndexState(); state != IndexStateCorrupt {
		t.Errorf("null sibling metadata: got %s, want corrupt", state)
	}
}

func TestIndexStateSiblingMetadata(t *testing.T) {
	o := Options{IndexDir: t.TempDir(), RepositoryDescription: zoekt.Repository{Name: "repo"}}
	o.SetDefaults()
	shards := createTestShard(t, o.IndexDir, o.RepositoryDescription, 3)
	sibling := shards[1]
	repos, _, err := ReadMetadataPath(sibling)
	require.NoError(t, err)
	for _, tc := range []struct {
		field  string
		change func(*zoekt.Repository)
		want   IndexState
	}{
		{"name", func(r *zoekt.Repository) { r.Name = "other" }, IndexStateCorrupt},
		{"ID", func(r *zoekt.Repository) { r.ID++ }, IndexStateContent},
		{"tombstone", func(r *zoekt.Repository) { r.Tombstone = true }, IndexStateCorrupt},
		{"options", func(r *zoekt.Repository) { r.IndexOptions = "old" }, IndexStateOption},
		{"branches", func(r *zoekt.Repository) { r.Branches = []zoekt.RepositoryBranch{{Name: "main", Version: "old"}} }, IndexStateContent},
	} {
		repo := *repos[0]
		tc.change(&repo)
		tmp, meta, err := JsonMarshalRepoMetaTemp(sibling, &repo)
		require.NoError(t, err)
		require.NoError(t, os.Rename(tmp, meta))
		if state, _ := o.IndexState(); state != tc.want {
			t.Errorf("sibling %s change: got %s, want %s", tc.field, state, tc.want)
		}
		require.NoError(t, os.Remove(meta))
	}

	// Keep the encoded widths so the table of contents stays valid.
	data, err := os.ReadFile(sibling)
	require.NoError(t, err)
	old := fmt.Sprintf(`"IndexFeatureVersion":%d`, FeatureVersion)
	prev := fmt.Sprintf(`"IndexFeatureVersion":%d`, FeatureVersion-1)
	require.Len(t, prev, len(old))
	require.Contains(t, string(data), old)
	require.NoError(t, os.WriteFile(sibling, bytes.Replace(data, []byte(old), []byte(prev), 1), 0o600))
	state, _ := o.IndexState()
	require.Equal(t, IndexStateVersion, state)
}

func TestBuilderFinishDanglingShard(t *testing.T) {
	dir := t.TempDir()
	// Even with merging enabled, a numbered sibling is simple.
	repo := zoekt.Repository{Name: "compound-tools", ID: 22}
	shards := createTestShard(t, dir, repo, 3)
	require.NoError(t, os.Remove(shards[1]))
	if err := os.Symlink("missing", shards[1]); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	createTestShard(t, dir, repo, 1, func(o *Options) { o.ShardMerging = true })
	require.NoFileExists(t, shards[2])
	require.NoFileExists(t, shards[2]+".meta")
}

func TestBuilderFinishWithoutDirectoryRead(t *testing.T) {
	dir := t.TempDir()
	repo := zoekt.Repository{Name: "repo"}
	shards := createTestShard(t, dir, repo, 3)
	require.NoError(t, os.Chmod(dir, 0o300))
	defer func() { require.NoError(t, os.Chmod(dir, 0o700)) }()
	if _, err := os.ReadDir(dir); !os.IsPermission(err) {
		t.Skip("requires a directory that cannot be listed")
	}

	repo.Branches = []zoekt.RepositoryBranch{{Name: "main", Version: "new"}}
	createTestShard(t, dir, repo, 1)
	repos, _, err := ReadMetadataPath(shards[0])
	require.NoError(t, err)
	require.Equal(t, repo.Branches, repos[0].Branches)
	require.NoFileExists(t, shards[1])
	require.NoFileExists(t, shards[2])
}

func TestBuilderFinishUnresolvablePaths(t *testing.T) {
	o := Options{IndexDir: t.TempDir(), RepositoryDescription: zoekt.Repository{Name: "repo"}}
	o.SetDefaults()
	shards := createTestShard(t, o.IndexDir, o.RepositoryDescription, 3)
	require.NoError(t, os.Remove(shards[1]))
	// Stat fails with ELOOP rather than ENOENT.
	if err := os.Symlink(filepath.Base(shards[1]), shards[1]); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	require.NoError(t, os.Symlink(filepath.Base(shards[2])+".meta", shards[2]+".meta"))
	require.True(t, o.IncrementalSkipIndexing())
	createTestShard(t, o.IndexDir, o.RepositoryDescription, 1)
	require.NoFileExists(t, shards[2])
}

func TestBuilderFinishInterruptedShrink(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "[index]")
	require.NoError(t, os.Mkdir(dir, 0o700))
	repo := zoekt.Repository{Name: "org/repo", Branches: []zoekt.RepositoryBranch{{Name: "main", Version: "old"}}}
	opts := Options{IndexDir: dir, RepositoryDescription: repo}
	opts.SetDefaults()
	old := createTestShard(t, dir, repo, 4)
	require.True(t, opts.IncrementalSkipIndexing())

	// Publish only shard zero, leaving the old tail on disk.
	repo.Branches = []zoekt.RepositoryBranch{{Name: "main", Version: "new"}}
	opts.RepositoryDescription = repo
	fresh := createTestShard(t, t.TempDir(), repo, 1)
	require.NoError(t, os.Rename(fresh[0], old[0]))
	if state, first := opts.IndexState(); state != IndexStateContent || first != old[0] {
		t.Errorf("after replacing shard zero got %s, %s; want content mismatch, %s", state, first, old[0])
	}

	opts.RepositoryDescription.URL = "https://example.org/new"
	if state, _ := opts.IndexState(); state != IndexStateContent {
		t.Errorf("stale sibling behind metadata change: got %s, want content mismatch", state)
	}
	opts.RepositoryDescription = repo

	// An older indexer could have removed shard one first. Shard numbers
	// have a minimum width of five, not a maximum.
	require.NoError(t, os.Remove(old[1]))
	low, high := opts.shardName(99999), opts.shardName(100000)
	for i, path := range []string{low, high} {
		require.NoError(t, os.Rename(old[i+2], path))
		repos, _, err := ReadMetadataPath(path)
		require.NoError(t, err)
		tmp, meta, err := JsonMarshalRepoMetaTemp(path, repos[0])
		require.NoError(t, err)
		require.NoError(t, os.Rename(tmp, meta))
	}
	// Include the smallest gap and enough numbered files to span batches.
	for i := 2; i <= 260; i++ {
		require.NoError(t, os.WriteFile(opts.shardName(i), nil, 0o600))
	}
	neighbor := createTestShard(t, dir, zoekt.Repository{Name: "org/repo_v16.other", ID: 2}, 2)[1]
	require.NoError(t, os.Mkdir(opts.shardName(300), 0o700))
	var logs bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logs)
	createTestShard(t, dir, repo, 1)
	for _, path := range []string{low, high} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("retry left stale shard %s: %v", path, err)
		}
	}
	data := strings.Index(logs.String(), filepath.Base(high))
	sidecar := strings.Index(logs.String(), filepath.Base(high)+".meta")
	if data < 0 || sidecar <= data || strings.Index(logs.String(), filepath.Base(low)) <= sidecar {
		t.Error("expected shard 100000 and its sidecar to be retired before shard 99999")
	}
	require.NoFileExists(t, high+".meta")
	require.NoFileExists(t, low+".meta")
	require.FileExists(t, neighbor)
	require.DirExists(t, opts.shardName(300))
	for i := 2; i <= 260; i++ {
		require.NoFileExists(t, opts.shardName(i))
	}
	require.True(t, opts.IncrementalSkipIndexing())
}

func TestBuilderFinishRetirementErrorPastGap(t *testing.T) {
	o := Options{IndexDir: t.TempDir(), RepositoryDescription: zoekt.Repository{Name: "repo"}, Parallelism: 1, ShardMax: 1}
	shards := createTestShard(t, o.IndexDir, o.RepositoryDescription, 5)
	require.NoError(t, os.Remove(shards[2]))
	b, err := NewBuilder(o)
	require.NoError(t, err)
	require.NoError(t, b.AddFile("new", []byte("data")))

	// Stage zero at shard four's path so publication makes it disappear
	// between the gap scan and retirement, forcing os.Remove to fail.
	require.Len(t, b.finishedShards, 1)
	for tmp := range b.finishedShards {
		require.NoError(t, os.Rename(tmp, shards[4]))
	}
	b.finishedShards = map[string]string{shards[4]: shards[0]}
	// A failed unlink may leave data searchable. Keep its tombstones.
	tombstones := []byte(`{"FileTombstones":{"4":{}}}`)
	require.NoError(t, os.WriteFile(shards[4]+".meta", tombstones, 0o600))
	if err := b.Finish(); err != nil {
		t.Errorf("Finish after shard four disappeared: %v", err)
	}
	require.FileExists(t, shards[0])
	require.NoFileExists(t, shards[1])
	require.NoFileExists(t, shards[3])
	require.NoFileExists(t, shards[4])
	meta, err := os.ReadFile(shards[4] + ".meta")
	require.NoError(t, err)
	require.Equal(t, tombstones, meta)
}

func TestBuilderFinishRetirementError(t *testing.T) {
	o := Options{IndexDir: t.TempDir(), RepositoryDescription: zoekt.Repository{Name: "repo"}}
	shards := createTestShard(t, o.IndexDir, o.RepositoryDescription, 3)
	// The highest shard cannot be unlinked. Removing one would leave a gap.
	require.NoError(t, os.Remove(shards[2]))
	require.NoError(t, os.Mkdir(shards[2], 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(shards[2], "entry"), nil, 0o600))
	b, err := NewBuilder(o)
	require.NoError(t, err)
	require.NoError(t, b.AddFile("new", []byte("data")))
	err = b.Finish()
	require.Error(t, err)
	require.Equal(t, err, b.Finish())
	require.FileExists(t, shards[1])
}

func TestBuilderFinishPublication(t *testing.T) {
	for _, tt := range []struct {
		storage   string
		failShard int // -1 means success
	}{
		{"simple", -1}, {"simple", 1}, {"simple", 0},
		{"compound", -1}, {"compound", 1}, {"compound", 0},
	} {
		t.Run(fmt.Sprintf("%s/rename_%d", tt.storage, tt.failShard), func(t *testing.T) {
			dir := t.TempDir()
			repo := zoekt.Repository{Name: "repo", ID: 1, Branches: []zoekt.RepositoryBranch{{Name: "main", Version: "old"}}}
			disableCTags := func(o *Options) { o.DisableCTags = true; o.CTagsPath = ""; o.ScipCTagsPath = ""; o.ShardMerging = true }
			if tt.storage == "compound" {
				createTestCompoundShard(t, dir, []zoekt.Repository{repo, {Name: "neighbor", ID: 2}}, disableCTags)
			} else {
				createTestShard(t, dir, repo, 3, disableCTags)
			}
			opts := Options{IndexDir: dir, RepositoryDescription: repo, DisableCTags: true, ShardMerging: true, Parallelism: 1, ShardMax: 1}
			opts.SetDefaults()
			oldShards := opts.FindAllShards()
			oldFiles := make(map[string][]byte)
			for _, shard := range oldShards {
				repos, _, err := ReadMetadataPathAlive(shard)
				require.NoError(t, err)
				// Stale sidecars must not hide reintroduced files after replacement.
				repos[0].FileTombstones = map[string]struct{}{"replacement-0": {}, "replacement-1": {}}
				var metadata any = repos[0]
				if tt.storage == "compound" {
					metadata = repos
				}
				tmp, final, err := JsonMarshalRepoMetaTemp(shard, metadata)
				require.NoError(t, err)
				require.NoError(t, os.Rename(tmp, final))
				for _, path := range []string{shard, final} {
					oldFiles[path], err = os.ReadFile(path)
					require.NoError(t, err)
				}
			}

			opts.RepositoryDescription.Branches = []zoekt.RepositoryBranch{{Name: "main", Version: "new"}}
			b, err := NewBuilder(opts)
			require.NoError(t, err)
			for i := range 2 {
				require.NoError(t, b.Add(Document{Name: fmt.Sprintf("replacement-%d", i), Content: []byte("replacement contents"), Branches: []string{"main"}}))
			}
			require.Len(t, b.finishedShards, 2)
			newFiles := make(map[string][]byte)
			var missing string
			for tmp, final := range b.finishedShards {
				newFiles[final], err = os.ReadFile(tmp)
				require.NoError(t, err)
				if final == opts.shardName(tt.failShard) {
					missing = tmp
					require.NoError(t, os.Remove(tmp))
				}
			}

			err = b.Finish()
			if tt.failShard >= 0 {
				var linkErr *os.LinkError
				if !errors.As(err, &linkErr) || linkErr.Op != "rename" || linkErr.Old != missing || linkErr.New != opts.shardName(tt.failShard) || !os.IsNotExist(err) {
					t.Errorf("Finish returned %v, want the rename error for shard %d", err, tt.failShard)
				}
				if opts.IncrementalSkipIndexing() {
					t.Error("failed publication looks current")
				}
			} else if err != nil {
				t.Errorf("Finish returned %v, want successful publication", err)
			}
			if got := b.Finish(); got != err {
				t.Errorf("second Finish returned %v, want %v", got, err)
			}
			staged, globErr := filepath.Glob(filepath.Join(dir, "*.tmp"))
			require.NoError(t, globErr)
			if len(staged) != 0 || len(b.finishedShards) != 0 {
				t.Errorf("staged artifacts remain: %v, %v", staged, b.finishedShards)
			}

			for final, want := range newFiles {
				published := tt.failShard < 0 || (tt.storage == "simple" && tt.failShard == 0 && final == opts.shardName(1))
				if published {
					got, readErr := os.ReadFile(final)
					if readErr != nil || !bytes.Equal(got, want) {
						t.Errorf("published shard %s differs from staged data: %v", final, readErr)
					}
					if _, statErr := os.Stat(final + ".meta"); !os.IsNotExist(statErr) {
						t.Errorf("published shard %s retains stale sidecar: %v", final, statErr)
					}
					delete(oldFiles, final)
					delete(oldFiles, final+".meta")
				} else if tt.storage == "compound" {
					if _, statErr := os.Stat(final); !os.IsNotExist(statErr) {
						t.Errorf("new shard %s remains after failed compound conversion: %v", final, statErr)
					}
				}
			}
			if tt.storage == "compound" && tt.failShard < 0 {
				repos, _, readErr := ReadMetadataPathAlive(oldShards[0])
				if readErr != nil || len(repos) != 1 || repos[0].ID != 2 {
					t.Errorf("compound retirement changed neighboring repository: %+v, %v", repos, readErr)
				}
			} else {
				for path, want := range oldFiles {
					got, readErr := os.ReadFile(path)
					if tt.failShard < 0 {
						if !os.IsNotExist(readErr) {
							t.Errorf("stale shard file %s remains: %v", path, readErr)
						}
					} else if readErr != nil || !bytes.Equal(got, want) {
						t.Errorf("unpublished shard file %s changed: %v", path, readErr)
					}
				}
			}
			// A smaller retry must discover and retire all remaining simple shards.
			createTestShard(t, dir, opts.RepositoryDescription, 1, disableCTags)
			shards, globErr := filepath.Glob(filepath.Join(dir, "repo_*.zoekt"))
			require.NoError(t, globErr)
			if diff := cmp.Diff([]string{opts.shardName(0)}, shards); diff != "" {
				t.Errorf("retry left stale shards (-want +got):\n%s", diff)
			}
			if tt.storage == "compound" {
				repos, _, readErr := ReadMetadataPathAlive(oldShards[0])
				if readErr != nil || len(repos) != 1 || repos[0].ID != 2 {
					t.Errorf("retry changed neighboring repository: %+v, %v", repos, readErr)
				}
			}
		})
	}
}

func TestBuilderFinishDeltaPublicationFailure(t *testing.T) {
	dir := t.TempDir()
	repo := zoekt.Repository{Name: "repo", ID: 1, Branches: []zoekt.RepositoryBranch{{Name: "main", Version: "old"}}}
	oldShards := createTestShard(t, dir, repo, 2, func(o *Options) { o.DisableCTags = true; o.CTagsPath = ""; o.ScipCTagsPath = "" })
	oldFiles := make(map[string][]byte)
	for _, shard := range oldShards {
		var err error
		oldFiles[shard], err = os.ReadFile(shard)
		require.NoError(t, err)
	}
	repo.Branches = []zoekt.RepositoryBranch{{Name: "main", Version: "new"}}
	opts := Options{IndexDir: dir, RepositoryDescription: repo, DisableCTags: true, IsDelta: true, Parallelism: 1, ShardMax: 1}
	opts.SetDefaults()
	b, err := NewBuilder(opts)
	require.NoError(t, err)
	b.MarkFileAsChangedOrRemoved("0")
	for i := range 2 {
		require.NoError(t, b.AddFile(fmt.Sprintf("replacement-%d", i), []byte("replacement contents")))
	}
	var missing string
	for tmp, final := range b.finishedShards {
		if final == opts.shardName(len(oldShards)) {
			missing = tmp
			require.NoError(t, os.Remove(tmp))
		}
	}
	require.NotEmpty(t, missing)
	err = b.Finish()
	var linkErr *os.LinkError
	if !errors.As(err, &linkErr) || linkErr.Op != "rename" || linkErr.Old != missing || !os.IsNotExist(err) {
		t.Errorf("Finish returned %v, want the missing delta shard's rename error", err)
	}
	for path, want := range oldFiles {
		got, readErr := os.ReadFile(path)
		if readErr != nil || !bytes.Equal(got, want) {
			t.Errorf("prior shard file %s changed: %v", path, readErr)
		}
		if _, statErr := os.Stat(path + ".meta"); !os.IsNotExist(statErr) {
			t.Errorf("delta metadata published before data: %s, %v", path, statErr)
		}
	}
	if got := b.Finish(); got != err {
		t.Errorf("second Finish returned %v, want %v", got, err)
	}
}

func TestBuilderAbort(t *testing.T) {
	for _, parallelism := range []int{1, 2} {
		for _, shardMax := range []int{1, 1024} {
			t.Run(fmt.Sprintf("parallelism=%d/shardMax=%d", parallelism, shardMax), func(t *testing.T) {
				dir := t.TempDir()
				b, err := NewBuilder(Options{
					IndexDir:              dir,
					RepositoryDescription: zoekt.Repository{Name: "repo"},
					DisableCTags:          true,
					Parallelism:           parallelism,
					ShardMax:              shardMax,
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := b.AddFile("a.txt", []byte("hello\n")); err != nil {
					t.Fatal(err)
				}
				b.Abort()
				b.Abort()
				if err := b.AddFile("b.txt", []byte("world\n")); err != nil {
					t.Fatal(err)
				}
				if err := b.Finish(); err != nil {
					t.Fatal(err)
				}
				files, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				if len(files) != 0 {
					t.Fatalf("Abort left files: %v", files)
				}
			})
		}
	}
}

func TestBuilderCancel(t *testing.T) {
	newBuilder := func(t *testing.T, dir string) *Builder {
		b, err := NewBuilder(Options{
			IndexDir:              dir,
			RepositoryDescription: zoekt.Repository{Name: "repo"},
			DisableCTags:          true,
			Parallelism:           2,
			ShardMax:              1,
		})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	t.Run("unblocks a flush waiting for a build slot", func(t *testing.T) {
		dir := t.TempDir()
		b := newBuilder(t, dir)
		// Occupy every build slot, as long running shard builds would.
		b.throttle <- 1
		b.throttle <- 1

		added := make(chan error, 1)
		go func() { added <- b.AddFile("a.txt", []byte("hello\n")) }()
		b.Cancel()
		select {
		case err := <-added:
			if !errors.Is(err, errBuildCanceled) {
				t.Fatalf("AddFile returned %v, want errBuildCanceled", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("AddFile still blocked after Cancel")
		}
		b.Abort()
		if files, _ := os.ReadDir(dir); len(files) != 0 {
			t.Fatalf("canceled build left files: %v", files)
		}
	})

	t.Run("stops a shard build in progress", func(t *testing.T) {
		dir := t.TempDir()
		b := newBuilder(t, dir)
		b.Cancel()
		if _, err := b.buildShard([]*Document{{Name: "a.txt", Content: []byte("hello\n")}}, 0); !errors.Is(err, errBuildCanceled) {
			t.Fatalf("buildShard returned %v, want errBuildCanceled", err)
		}
		if err := b.Finish(); !errors.Is(err, errBuildCanceled) {
			t.Fatalf("Finish returned %v, want errBuildCanceled", err)
		}
		if files, _ := os.ReadDir(dir); len(files) != 0 {
			t.Fatalf("canceled build left files: %v", files)
		}
	})
}

// Tests that we skip looping over repos in compound shards when we know that
// the repository we are looking for is not in the shard.
func TestSkipCompoundShards(t *testing.T) {
	metricCompoundShardLookups.Reset()

	compoundShards := [][]zoekt.Repository{
		{
			{Name: "repoA", ID: 1},
			{Name: "repoB", ID: 2},
			{Name: "repoC", ID: 3},
		},
		{
			{Name: "repoD", ID: 4},
			{Name: "repoE", ID: 5},
			{Name: "repoF", ID: 6},
			{Name: "repoF", ID: 7},
			{Name: "repoF", ID: 8},
		},
	}
	var lookForRepoID uint32 = 99
	wantSkippedCount := 2

	indexDir := t.TempDir()
	for _, repositoryGroup := range compoundShards {
		createTestCompoundShard(t, indexDir, repositoryGroup)
	}
	o := &Options{
		IndexDir:              indexDir,
		RepositoryDescription: zoekt.Repository{ID: lookForRepoID},
	}

	shard := o.findCompoundShard()
	require.Empty(t, shard)

	// Check if the "skipped" counter was incremented
	skippedCount := int(promtestutil.ToFloat64(metricCompoundShardLookups.WithLabelValues("skipped")))
	require.Equal(t, wantSkippedCount, skippedCount)
}

// With optimization
// BenchmarkFindCompoundShard-16    	   33505	     36016 ns/op
//
// Without optimization
// BenchmarkFindCompoundShard-16    	      76	  15568589 ns/op
func BenchmarkFindCompoundShard(b *testing.B) {
	// Generate a large compound shard
	const numRepos = 5000
	repositories := make([]zoekt.Repository, numRepos)
	for i := range numRepos {
		repositories[i] = zoekt.Repository{
			Name: fmt.Sprintf("repo%d", i+1),
			ID:   uint32(i + 1),
		}
	}
	indexDir := b.TempDir()
	createTestCompoundShard(b, indexDir, repositories)

	// pick id that is not in the shard
	var searchRepoID uint32 = numRepos + 1

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		o := &Options{
			IndexDir:              indexDir,
			RepositoryDescription: zoekt.Repository{ID: searchRepoID},
		}

		shard := o.findCompoundShard()
		if shard != "" {
			b.Fatal("expected empty result")
		}
	}
}

func TestOptions_FindAllShards(t *testing.T) {
	type simpleShard struct {
		Repository zoekt.Repository
		// NumShards is the number of shards that should be created that
		// contain data for "Repository".
		NumShards int
	}

	tests := []struct {
		name               string
		simpleShards       []simpleShard
		compoundShards     [][]zoekt.Repository
		expectedShardCount int
		expectedRepository zoekt.Repository
	}{
		{
			name: "repository in normal shard",
			simpleShards: []simpleShard{
				{Repository: zoekt.Repository{Name: "repoA", ID: 1}},
				{Repository: zoekt.Repository{Name: "repoB", ID: 2}},
				{Repository: zoekt.Repository{Name: "repoC", ID: 3}},
			},
			expectedShardCount: 1,
			expectedRepository: zoekt.Repository{Name: "repoB", ID: 2},
		},
		{
			name: "repository in compound shard",
			compoundShards: [][]zoekt.Repository{
				{
					{Name: "repoA", ID: 1},
					{Name: "repoB", ID: 2},
					{Name: "repoC", ID: 3},
				},
				{
					{Name: "repoD", ID: 4},
					{Name: "repoE", ID: 5},
					{Name: "repoF", ID: 6},
				},
			},
			expectedShardCount: 1,
			expectedRepository: zoekt.Repository{Name: "repoB", ID: 2},
		},
		{
			name: "repository split across multiple shards",
			simpleShards: []simpleShard{
				{Repository: zoekt.Repository{Name: "repoA", ID: 1}},
				{Repository: zoekt.Repository{Name: "repoB", ID: 2}, NumShards: 2},
				{Repository: zoekt.Repository{Name: "repoC", ID: 3}},
			},
			expectedShardCount: 2,
			expectedRepository: zoekt.Repository{Name: "repoB", ID: 2},
		},
		{
			name: "unknown repository",
			simpleShards: []simpleShard{
				{Repository: zoekt.Repository{Name: "repoA", ID: 1}},
				{Repository: zoekt.Repository{Name: "repoB", ID: 2}},
				{Repository: zoekt.Repository{Name: "repoC", ID: 3}},
			},
			compoundShards: [][]zoekt.Repository{
				{
					{Name: "repoD", ID: 4},
					{Name: "repoE", ID: 5},
					{Name: "repoF", ID: 6},
				},
			},
			expectedShardCount: 0,
		},
		{
			name: "match on ID, not name (compound only)",
			compoundShards: [][]zoekt.Repository{
				{
					{Name: "repoA", ID: 1},
					{Name: "repoB", ID: 2},
					{Name: "repoC", ID: 3},
				},
				{
					{Name: "repoD", ID: 4},
					{Name: "repoE", ID: 5},
					{Name: "repoF", ID: 6},
				},
			},
			expectedShardCount: 1,
			expectedRepository: zoekt.Repository{Name: "something-else", ID: 5},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// prepare
			indexDir := t.TempDir()

			for _, s := range tt.simpleShards {
				createTestShard(t, indexDir, s.Repository, s.NumShards)
			}

			for _, repositoryGroup := range tt.compoundShards {
				createTestCompoundShard(t, indexDir, repositoryGroup)
			}

			o := &Options{
				IndexDir:              indexDir,
				RepositoryDescription: tt.expectedRepository,
			}
			o.SetDefaults()

			// run test
			shards := o.FindAllShards()

			// verify results
			if len(shards) != tt.expectedShardCount {
				t.Fatalf("expected %d shard(s), received %d shard(s)", tt.expectedShardCount, len(shards))
			}

			if tt.expectedShardCount > 0 {
				for _, s := range shards {
					// all shards should contain the metadata for the desired repository
					repos, _, err := ReadMetadataPathAlive(s)
					if err != nil {
						t.Fatalf("reading metadata from shard %q: %s", s, err)
					}

					foundRepository := false
					for _, r := range repos {
						if r.ID == tt.expectedRepository.ID {
							foundRepository = true
							break
						}
					}

					if !foundRepository {
						t.Errorf("shard %q doesn't contain metadata for repository %d", s, tt.expectedRepository.ID)
					}
				}
			}
		})
	}
}

func TestBuilder_BranchNamesEqual(t *testing.T) {
	for i, test := range []struct {
		oldBranches []zoekt.RepositoryBranch
		newBranches []zoekt.RepositoryBranch
		expected    bool
	}{
		{
			oldBranches: []zoekt.RepositoryBranch{{Name: "main", Version: "v1"}, {Name: "release", Version: "v1"}},
			newBranches: []zoekt.RepositoryBranch{{Name: "main", Version: "v1"}, {Name: "release", Version: "v1"}},
			expected:    true,
		},
		{
			oldBranches: []zoekt.RepositoryBranch{{Name: "main", Version: "v1"}, {Name: "release", Version: "v3"}},
			newBranches: []zoekt.RepositoryBranch{{Name: "main", Version: "v2"}, {Name: "release", Version: "v4"}},
			expected:    true,
		},
		{
			oldBranches: []zoekt.RepositoryBranch{{Name: "main", Version: "v1"}},
			newBranches: []zoekt.RepositoryBranch{{Name: "main", Version: "v2"}, {Name: "release", Version: "v1"}},
			expected:    false,
		},
		{
			oldBranches: []zoekt.RepositoryBranch{{Name: "main", Version: "v1"}},
			newBranches: []zoekt.RepositoryBranch{{Name: "release", Version: "v1"}},
			expected:    false,
		},
		{
			oldBranches: []zoekt.RepositoryBranch{{Name: "main", Version: "v1"}},
			newBranches: []zoekt.RepositoryBranch{},
			expected:    false,
		},
		{
			oldBranches: []zoekt.RepositoryBranch{},
			newBranches: []zoekt.RepositoryBranch{{Name: "main", Version: "v1"}},
			expected:    false,
		},
	} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			actual := BranchNamesEqual(test.oldBranches, test.newBranches)
			if test.expected != actual {
				t.Errorf("expected: %t, got: %t", test.expected, actual)
			}
		})
	}
}

func TestBuilder_DeltaShardsBuildsShouldErrorOnBranchSet(t *testing.T) {
	indexDir := t.TempDir()

	repository := zoekt.Repository{
		Name:     "repo",
		ID:       1,
		Branches: []zoekt.RepositoryBranch{{Name: "foo"}, {Name: "bar"}},
	}
	createTestShard(t, indexDir, repository, 2)

	repositoryNewBranches := zoekt.Repository{
		Name:     "repo",
		ID:       1,
		Branches: []zoekt.RepositoryBranch{{Name: "foo"}, {Name: "baz"}},
	}

	o := Options{
		IndexDir:              indexDir,
		RepositoryDescription: repositoryNewBranches,
		IsDelta:               true,
	}
	o.SetDefaults()

	b, err := NewBuilder(o)
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}

	err = b.Finish()
	if !errors.As(err, &deltaBranchSetError{}) {
		t.Fatalf("expected error complaning about different branch names, got: %s", err)
	}
}

func TestBuilder_DeltaShardsBuildsShouldErrorOnIndexOptionsMismatch(t *testing.T) {
	repository := zoekt.Repository{
		Name:     "repo",
		ID:       1,
		Branches: []zoekt.RepositoryBranch{{Name: "foo"}},
	}

	for _, test := range []struct {
		name    string
		options func(options *Options)
	}{
		{
			name:    "update option CTagsPath to non default",
			options: func(options *Options) { options.CTagsPath = "ctags_updated_test/universal-ctags" },
		},
		{
			name:    "update option DisableCTags to non default",
			options: func(options *Options) { options.DisableCTags = true },
		},
		{
			name:    "update option SizeMax to non default",
			options: func(options *Options) { options.SizeMax -= 10 },
		},
		{
			name:    "update option LargeFiles to non default",
			options: func(options *Options) { options.LargeFiles = []string{"-large_file", "*.md", "-large_file", "*.yaml"} },
		},
	} {

		t.Run(test.name, func(t *testing.T) {
			indexDir := t.TempDir()

			// initially use default options
			createTestShard(t, indexDir, repository, 2)

			o := Options{
				IndexDir:              indexDir,
				RepositoryDescription: repository,
				IsDelta:               true,
			}
			test.options(&o)

			b, err := NewBuilder(o)
			if err != nil {
				t.Fatalf("NewBuilder: %v", err)
			}

			err = b.Finish()
			if err == nil {
				t.Fatalf("no error regarding index options mismatch")
			}

			var optionsMismatchError *deltaIndexOptionsMismatchError
			if !errors.As(err, &optionsMismatchError) {
				t.Fatalf("expected error complaining about index options mismatch, got: %s", err)
			}
		})
	}
}

func TestBuilder_DeltaShardsMetadataInOlderShards(t *testing.T) {
	olderTime := time.Unix(0, 0)
	newerTime := time.Unix(10000, 0)

	for _, test := range []struct {
		name               string
		originalRepository zoekt.Repository
		updatedRepository  zoekt.Repository
	}{
		{
			name: "update commit information",
			originalRepository: zoekt.Repository{
				Name: "repo",
				ID:   1,
				Branches: []zoekt.RepositoryBranch{
					{Name: "main", Version: "v1"},
					{Name: "release", Version: "v1"},
				},
			},
			updatedRepository: zoekt.Repository{
				Name: "repo",
				ID:   1,
				Branches: []zoekt.RepositoryBranch{
					{Name: "main", Version: "v2"},
					{Name: "release", Version: "v2"},
				},
			},
		},
		{
			name: "update latest commit date (older -> newer)",
			originalRepository: zoekt.Repository{
				Name: "repo",
				ID:   1,
				Branches: []zoekt.RepositoryBranch{
					{Name: "main", Version: "v1"},
				},
				LatestCommitDate: olderTime,
			},
			updatedRepository: zoekt.Repository{
				Name: "repo",
				ID:   1,
				Branches: []zoekt.RepositoryBranch{
					{Name: "main", Version: "v2"},
				},
				LatestCommitDate: newerTime,
			},
		},
		{
			name: "update latest commit date (even if latest commit date is older - the most recent commits are the source of truth)",
			originalRepository: zoekt.Repository{
				Name: "repo",
				ID:   1,
				Branches: []zoekt.RepositoryBranch{
					{Name: "main", Version: "v1"},
				},
				LatestCommitDate: newerTime,
			},
			updatedRepository: zoekt.Repository{
				Name: "repo",
				ID:   1,
				Branches: []zoekt.RepositoryBranch{
					{Name: "main", Version: "v2"},
				},
				LatestCommitDate: olderTime,
			},
		},
	} {

		t.Run(test.name, func(t *testing.T) {
			indexDir := t.TempDir()

			createTestShard(t, indexDir, test.originalRepository, 2, func(o *Options) {
				o.DisableCTags = true
			})

			shards := createTestShard(t, indexDir, test.updatedRepository, 1, func(o *Options) {
				o.IsDelta = true
				o.DisableCTags = true
			})

			if len(shards) < 3 {
				t.Fatalf("expected at least 3 shards, got %d (%s)", len(shards), strings.Join(shards, ", "))
			}

			for _, s := range shards {
				repositories, _, err := ReadMetadataPathAlive(s)
				if err != nil {
					t.Fatalf("reading repository metadata from shard %q", s)
				}

				var foundRepository *zoekt.Repository
				for _, r := range repositories {
					if r.ID == test.updatedRepository.ID {
						foundRepository = r
						break
					}
				}

				if foundRepository == nil {
					t.Fatalf("repository ID %d not in shard %q", test.updatedRepository.ID, s)
				}

				diffOptions := []cmp.Option{
					cmpopts.IgnoreUnexported(zoekt.Repository{}),
					cmpopts.IgnoreFields(zoekt.Repository{}, "IndexOptions", "SkippedFiles"),
					cmpopts.EquateEmpty(),
				}

				if diff := cmp.Diff(&test.updatedRepository, foundRepository, diffOptions...); diff != "" {
					t.Errorf("shard %q: unexpected diff in repository metadata (-want +got):\n%s", s, diff)
				}
			}
		})
	}
}

func TestFindRepositoryMetadata(t *testing.T) {
	tests := []struct {
		name                      string
		normalShardRepositories   []zoekt.Repository
		compoundShardRepositories []zoekt.Repository
		input                     *zoekt.Repository
		expectedRepository        *zoekt.Repository
		expectedOk                bool
	}{
		{
			name: "repository in normal shards",
			normalShardRepositories: []zoekt.Repository{
				{Name: "repoA", ID: 1},
				{Name: "repoB", ID: 2},
				{Name: "repoC", ID: 3},
			},
			compoundShardRepositories: []zoekt.Repository{
				{Name: "repoD", ID: 4},
				{Name: "repoE", ID: 5},
				{Name: "repoF", ID: 6},
			},
			input:              &zoekt.Repository{Name: "repoB", ID: 2},
			expectedRepository: &zoekt.Repository{Name: "repoB", ID: 2},
			expectedOk:         true,
		},
		{
			name: "repository in compound shards",
			normalShardRepositories: []zoekt.Repository{
				{Name: "repoA", ID: 1},
				{Name: "repoB", ID: 2},
				{Name: "repoC", ID: 3},
			},
			compoundShardRepositories: []zoekt.Repository{
				{Name: "repoD", ID: 4},
				{Name: "repoE", ID: 5},
				{Name: "repoF", ID: 6},
			},
			input:              &zoekt.Repository{Name: "repoE", ID: 5},
			expectedRepository: &zoekt.Repository{Name: "repoE", ID: 5},
			expectedOk:         true,
		},
		{
			name: "repository not in any shard",
			normalShardRepositories: []zoekt.Repository{
				{Name: "repoA", ID: 1},
				{Name: "repoB", ID: 2},
				{Name: "repoC", ID: 3},
			},
			compoundShardRepositories: []zoekt.Repository{
				{Name: "repoD", ID: 4},
				{Name: "repoE", ID: 5},
				{Name: "repoF", ID: 6},
			},
			input:              &zoekt.Repository{Name: "notPresent", ID: 123},
			expectedRepository: nil,
			expectedOk:         false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// setup
			indexDir := t.TempDir()

			optFns := []func(o *Options){
				// ctags aren't important for this test, and the equality checks
				// for diffing repositories can break due to local configuration
				func(o *Options) {
					o.DisableCTags = true
				},
			}

			for _, r := range tt.normalShardRepositories {
				createTestShard(t, indexDir, r, 1, optFns...)
			}

			if len(tt.compoundShardRepositories) > 0 {
				createTestCompoundShard(t, indexDir, tt.compoundShardRepositories, optFns...)
			}

			o := &Options{
				IndexDir:              indexDir,
				RepositoryDescription: *tt.input,
			}
			o.SetDefaults()

			// run test
			got, _, gotOk, err := o.FindRepositoryMetadata()
			if err != nil {
				t.Errorf("received unexpected error: %v", err)
				return
			}

			// check outcome
			compareOptions := []cmp.Option{
				cmpopts.IgnoreUnexported(zoekt.Repository{}),
				cmpopts.IgnoreFields(zoekt.Repository{}, "IndexOptions", "SkippedFiles"),
				cmpopts.EquateEmpty(),
			}

			if diff := cmp.Diff(tt.expectedRepository, got, compareOptions...); diff != "" {
				t.Errorf("unexpected difference in repositories (-want +got):\n%s", diff)
			}

			if tt.expectedOk != gotOk {
				t.Errorf("unexpected difference in 'ok' value: wanted %t, got %t", tt.expectedOk, gotOk)
			}
		})
	}
}

func createTestShard(t testing.TB, indexDir string, r zoekt.Repository, numShards int, optFns ...func(options *Options)) []string {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(indexDir), 0o700); err != nil {
		t.Fatal(err)
	}

	o := Options{
		IndexDir:              indexDir,
		RepositoryDescription: r,
		ShardMax:              75, // create a new shard every 75 bytes
	}
	o.SetDefaults()

	for _, fn := range optFns {
		fn(&o)
	}

	b, err := NewBuilder(o)
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}

	if numShards == 0 {
		// We have to make at least 1 shard.
		numShards = 1
	}

	for i := range numShards {
		// Create entries (file + contents) that are ~100 bytes each.
		// This (along with our shardMax setting of 75 bytes) means that each shard
		// will contain at most one of these.
		fileName := strconv.Itoa(i)
		document := Document{Name: fileName, Content: []byte(strings.Repeat("A", 100))}
		for _, branch := range o.RepositoryDescription.Branches {
			document.Branches = append(document.Branches, branch.Name)
		}

		err := b.Add(document)
		if err != nil {
			t.Fatalf("failed to add file %q to builder: %s", fileName, err)
		}
	}

	if err := b.Finish(); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	return o.FindAllShards()
}

func createTestCompoundShard(t testing.TB, indexDir string, repositories []zoekt.Repository, optFns ...func(options *Options)) {
	t.Helper()

	var shardNames []string

	for _, r := range repositories {
		// create an isolated scratch space to store normal shards for this repository
		scratchDir := t.TempDir()

		// create shards that'll be merged later
		createTestShard(t, scratchDir, r, 1, optFns...)

		// discover file names for all the normal shards we created
		// note: this only looks in the immediate 'scratchDir' folder and doesn't recurse
		shards, err := filepath.Glob(filepath.Join(scratchDir, "*.zoekt"))
		if err != nil {
			t.Fatalf("while globbing %q to find normal shards: %s", scratchDir, err)
		}

		shardNames = append(shardNames, shards...)
	}

	// load the normal shards that we created
	var files []IndexFile
	for _, shard := range shardNames {
		f, err := os.Open(shard)
		if err != nil {
			t.Fatalf("opening shard file: %s", err)
		}
		defer f.Close()

		indexFile, err := NewIndexFile(f)
		if err != nil {
			t.Fatalf("creating index file: %s", err)
		}
		defer indexFile.Close()

		files = append(files, indexFile)
	}

	// merge all the simple shards into a compound shard
	tmpName, dstName, err := Merge(indexDir, files...)
	if err != nil {
		t.Fatalf("merging index files into compound shard: %s", err)
	}
	if err := os.Rename(tmpName, dstName); err != nil {
		t.Fatal(err)
	}
}

func TestIgnoreSizeMax(t *testing.T) {
	for _, test := range []struct {
		name       string
		largeFiles []string
		filePaths  []string
		expected   bool
	}{
		{
			name:       "star does not match across directories",
			largeFiles: []string{"dir/*.md"},
			filePaths:  []string{"dir/sub/file.md"},
			expected:   false,
		},
		{
			name:       "empty pattern does nothing",
			largeFiles: []string{""},
			filePaths:  []string{"F0"},
			expected:   false,
		},
		{
			name:       "positive match allows",
			largeFiles: []string{"F0"},
			filePaths:  []string{"F0"},
			expected:   true,
		},
		{
			name:       "positive and negative patterns allows",
			largeFiles: []string{"F?", "!F0"},
			filePaths:  []string{"F1"},
			expected:   true,
		},
		{
			name:       "positive and negative patterns disallows",
			largeFiles: []string{"F?", "!F0"},
			filePaths:  []string{"F0"},
			expected:   false,
		},
		{
			name:       "positive escaped pattern allows",
			largeFiles: []string{"\\!F?"},
			filePaths:  []string{"!F0", "!F1"},
			expected:   true,
		},
		{
			name:       "postive escaped pattern does not disallow",
			largeFiles: []string{"F0", "\\!F?"},
			filePaths:  []string{"F0", "!F0"},
			expected:   true,
		},
		{
			name:       "combined meta and literal interpretation disallows",
			largeFiles: []string{"*F*", "!!F*"},
			filePaths:  []string{"!F0"},
			expected:   false,
		},
		{
			name:       "combined meta and literal interpretation allows",
			largeFiles: []string{"*F*", "!!F*"},
			filePaths:  []string{"F0"},
			expected:   true,
		},
		{
			name:       "largeFiles order: positive match overrides previous negative match and allows",
			largeFiles: []string{"F?", "!F0", "!F1", "F0"},
			filePaths:  []string{"F0"},
			expected:   true,
		},
		{
			name:       "largeFiles order: positive match overrides previous negative match and disallows",
			largeFiles: []string{"F?", "!F0", "!F1", "F0"},
			filePaths:  []string{"F1"},
			expected:   false,
		},
		{
			name:       "largeFiles order: negative match overrides previous positive match and allows",
			largeFiles: []string{"F?", "!?0", "F0", "!F0"},
			filePaths:  []string{"F1"},
			expected:   true,
		},
		{
			name:       "largeFiles order: negative match overrides previous positive match and disallows",
			largeFiles: []string{"F?", "!?0", "F0", "!F0"},
			filePaths:  []string{"F0"},
			expected:   false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			o := Options{
				LargeFiles: test.largeFiles,
			}

			for _, filePath := range test.filePaths {
				ignore := o.IgnoreSizeMax(filePath)
				if ignore != test.expected {
					t.Errorf("IgnoreSizeMax() for filepath %v returned unexpected result %v", filePath, ignore)
				}
			}
		})
	}
}

func TestSkipTooLarge(t *testing.T) {
	o := Options{SizeMax: 10, LargeFiles: []string{"*.bin"}}
	for _, test := range []struct {
		name string
		size int64
		want bool
	}{
		{"a.txt", 10, false},
		{"a.txt", 11, true},
		{"a.bin", 11, false},
		{"a.bin", math.MaxInt32, false},
		// LargeFiles does not lift the 2 GiB cap.
		{"a.bin", math.MaxInt32 + 1, true},
	} {
		if got := o.SkipTooLarge(test.name, test.size); got != test.want {
			t.Errorf("SkipTooLarge(%q, %d) = %v, want %v", test.name, test.size, got, test.want)
		}
	}
}

type filerankCase struct {
	name string
	docs []*Document
	want []int
}

func testFileRankAspect(t *testing.T, c filerankCase) {
	var want []*Document
	for _, j := range c.want {
		want = append(want, c.docs[j])
	}

	got := make([]*Document, len(c.docs))
	copy(got, c.docs)
	for _, d := range got {
		DetermineFileCategory(d)
	}
	sortDocuments(got)

	print := func(ds []*Document) string {
		var r strings.Builder
		for _, d := range ds {
			fmt.Fprintf(&r, "%v, ", d)
		}
		return r.String()
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got docs [%v], want [%v]", print(got), print(want))
	}
}

func TestFileRank(t *testing.T) {
	for _, c := range []filerankCase{{
		name: "filename",
		docs: []*Document{
			{
				Name:    "longlonglong",
				Content: []byte("bla"),
			},
			{
				Name:    "short",
				Content: []byte("bla"),
			},
		},
		want: []int{1, 0},
	}, {
		name: "test",
		docs: []*Document{
			{
				Name:    "foo_test.go",
				Content: []byte("bla"),
			},
			{
				Name:    "longlonglong",
				Content: []byte("bla"),
			},
		},
		want: []int{1, 0},
	}, {
		name: "content",
		docs: []*Document{
			{
				Content: []byte("bla"),
			},
			{
				Content: []byte("blablablabla"),
			},
			{
				Content: []byte("blabla"),
			},
		},
		want: []int{0, 2, 1},
	}, {
		name: "skipped docs",
		docs: []*Document{
			{
				Name:       "binary_file",
				SkipReason: SkipReasonBinary,
			},
			{
				Name:    "some_test.go",
				Content: []byte("bla"),
			},
			{
				Name:       "large_file.go",
				SkipReason: SkipReasonTooLarge,
			},
			{
				Name:    "file.go",
				Content: []byte("blabla"),
			},
		},
		want: []int{3, 1, 0, 2},
	}} {
		t.Run(c.name, func(t *testing.T) {
			testFileRankAspect(t, c)
		})
	}
}

func TestRankGeneratedTestKeepsGeneratedPenalty(t *testing.T) {
	for _, tc := range []struct {
		name       string
		trigramMax int
		wantSkip   SkipReason
	}{
		{name: "indexed"},
		{name: "too many trigrams", trigramMax: 1, wantSkip: SkipReasonTooManyTrigrams},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := NewBuilder(Options{
				IndexDir:              t.TempDir(),
				DisableCTags:          true,
				TrigramMax:            tc.trigramMax,
				RepositoryDescription: zoekt.Repository{Name: "repo"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := b.Add(Document{
				Name:    "vendor/mock_test.go",
				Content: []byte("// Code generated by mockgen. DO NOT EDIT.\npackage mock"),
			}); err != nil {
				t.Fatal(err)
			}
			doc := b.todo[0]
			if doc.SkipReason != tc.wantSkip {
				t.Fatalf("skip reason = %v, want %v", doc.SkipReason, tc.wantSkip)
			}
			if tc.wantSkip != SkipReasonNone && doc.Content != nil {
				t.Fatal("skipped content was not discarded")
			}
			if doc.Category != FileCategoryTest {
				t.Fatalf("category = %v, want test", doc.Category)
			}
			if got := rank(doc, 0)[1:4]; !reflect.DeepEqual(got, []float64{1, 1, 1}) {
				t.Fatalf("generated/vendor/test penalties = %v, want [1 1 1]", got)
			}
			if err := b.Finish(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOptions_shardName(t *testing.T) {
	opts := Options{
		IndexDir: "/data",
		RepositoryDescription: zoekt.Repository{
			Name:     "a/b",
			TenantID: 123,
			ID:       456,
		},
	}

	t.Setenv("WORKSPACES_API_URL", "")
	if got, want := opts.shardNameVersion(16, 0), filepath.Join("/data", "a%2Fb_v16.00000.zoekt"); got != want {
		t.Fatalf("expected shard name to be repo name based:\ngot:  %q\nwant: %q", got, want)
	}

	t.Setenv("WORKSPACES_API_URL", "http://example.com")
	if got, want := opts.shardNameVersion(16, 0), filepath.Join("/data", "000000123_000000456_v16.00000.zoekt"); got != want {
		t.Fatalf("expected shard name to be ID based:\ngot:  %q\nwant: %q", got, want)
	}

	// If something goes wrong and TenantID and RepoID is unset, we create a
	// name which won't be visible by any tenant.
	opts = Options{
		IndexDir: "/data",
		RepositoryDescription: zoekt.Repository{
			Name: "a/b",
		},
	}
	if got, want := opts.shardNameVersion(16, 0), filepath.Join("/data", "000000000_000000000_v16.00000.zoekt"); got != want {
		t.Fatalf("expected shard name to be with no tenant:\ngot:  %q\nwant: %q", got, want)
	}
}
