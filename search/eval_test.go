package search

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/index"
	"github.com/sourcegraph/zoekt/internal/shardtest"
	"github.com/sourcegraph/zoekt/query"
)

func TestSearchTypeRepo(t *testing.T) {
	ss := newShardedSearcher(2)
	nextShardNum := 1
	addShard := func(docs ...index.Document) {
		b := shardtest.Builder(t, &zoekt.Repository{ID: 1, Name: "reponame"}, docs...)
		shard := shardtest.Searcher(t, b)
		ss.replace(map[string]zoekt.Searcher{fmt.Sprintf("key-%d", nextShardNum): shard})
		nextShardNum++
	}
	addShard(
		index.Document{Name: "f1", Content: []byte("bla the needle")},
		index.Document{Name: "f2", Content: []byte("another file another needle")})
	addShard(
		index.Document{Name: "f3", Content: []byte("another shard")})

	searcher := &typeRepoSearcher{ss}
	search := func(q query.Q, o ...zoekt.SearchOptions) *zoekt.SearchResult {
		t.Helper()
		var opts zoekt.SearchOptions
		if len(o) > 0 {
			opts = o[0]
		}
		res, err := searcher.Search(context.Background(), q, &opts)
		if err != nil {
			t.Fatalf("Search(%s): %v", q, err)
		}
		return res
	}
	wantSingleMatch := func(res *zoekt.SearchResult, want string) {
		t.Helper()
		fmatches := res.Files
		if len(fmatches) != 1 || len(fmatches[0].LineMatches) != 1 {
			t.Fatalf("got %v, want 1 matches", fmatches)
		}
		got := fmt.Sprintf("%s:%d", fmatches[0].FileName, fmatches[0].LineMatches[0].LineFragments[0].Offset)
		if got != want {
			t.Errorf("1: got %s, want %s", got, want)
		}
	}

	// type filter matches in different file
	res := search(query.NewAnd(
		&query.Type{
			Type:  query.TypeRepo,
			Child: &query.Substring{Pattern: "bla"},
		},
		&query.Substring{Pattern: "file"}))
	wantSingleMatch(res, "f2:8")

	// type filter matches in same file. Do not include that result
	res = search(query.NewAnd(
		&query.Type{
			Type:  query.TypeRepo,
			Child: &query.Substring{Pattern: "needle"},
		},
		&query.Substring{Pattern: "file"}))
	wantSingleMatch(res, "f2:8")

	// type filter matches path in different file
	res = search(query.NewAnd(
		&query.Type{
			Type:  query.TypeRepo,
			Child: &query.Substring{Pattern: "f1", FileName: true},
		},
		&query.Substring{Pattern: "file"}))
	wantSingleMatch(res, "f2:8")

	// type filter matches path in same file
	res = search(query.NewAnd(
		&query.Type{
			Type:  query.TypeRepo,
			Child: &query.Substring{Pattern: "f2", FileName: true},
		},
		&query.Substring{Pattern: "file"}))
	wantSingleMatch(res, "f2:8")

	// no match by content
	res = search(query.NewAnd(
		&query.Type{
			Type:  query.TypeRepo,
			Child: &query.Substring{Pattern: "nope"},
		},
		&query.Substring{Pattern: "file"}))
	if len(res.Files) != 0 {
		t.Fatalf("got %v, want 0 matches", len(res.Files))
	}

	// no index by path
	res = search(query.NewAnd(
		&query.Type{
			Type:  query.TypeRepo,
			Child: &query.Substring{Pattern: "nope", FileName: true},
		},
		&query.Substring{Pattern: "file"}))
	if len(res.Files) != 0 {
		t.Fatalf("got %v, want 0 matches", len(res.Files))
	}

	// type filter matches in a different shard
	res = search(query.NewAnd(
		&query.Type{
			Type:  query.TypeRepo,
			Child: &query.Substring{Pattern: "another shard"},
		},
		&query.Substring{Pattern: "file"}))
	wantSingleMatch(res, "f2:8")
}

// TestSearchTypeRepoReportsCrashes checks that a shard which crashes while
// evaluating a type:repo sub-query is reported. Its repositories are missing
// from the repo set, so the main search skips the shard and would not report
// the crash itself.
func TestSearchTypeRepoReportsCrashes(t *testing.T) {
	oldShardRecoveryLogger := shardRecoveryLogger
	shardRecoveryLogger = func() *slog.Logger { return slog.New(slog.DiscardHandler) }
	defer func() { shardRecoveryLogger = oldShardRecoveryLogger }()

	ss := newShardedSearcher(2)
	b := shardtest.Builder(t, &zoekt.Repository{ID: 1, Name: "reponame"},
		index.Document{Name: "f1", Content: []byte("needle in a file")})
	ss.replace(map[string]zoekt.Searcher{"key-1": shardtest.Searcher(t, b)})
	// replace calls List on the shard, which crashSearcher does not survive,
	// so add it to the ranked shards directly.
	ss.ranked.Store(newRankedShards([]*rankedShard{
		ss.getLoaded().ranked.shards[0],
		{
			Searcher: &crashSearcher{},
			repos:    []*zoekt.Repository{{ID: 2, Name: "crashrepo"}},
		},
	}))
	ss.markReady()

	searcher := &typeRepoSearcher{ss}
	q := query.NewAnd(
		&query.Type{Type: query.TypeRepo, Child: &query.Substring{Pattern: "needle"}},
		&query.Substring{Pattern: "file"})

	t.Run("Search", func(t *testing.T) {
		res, err := searcher.Search(context.Background(), q, &zoekt.SearchOptions{})
		require.NoError(t, err)
		assert.Len(t, res.Files, 1)
		assert.Equal(t, 1, res.Crashes)
	})

	t.Run("StreamSearch", func(t *testing.T) {
		var files int
		var stats zoekt.Stats
		err := searcher.StreamSearch(context.Background(), q, &zoekt.SearchOptions{}, zoekt.SenderFunc(func(sr *zoekt.SearchResult) {
			files += len(sr.Files)
			stats.Add(sr.Stats)
		}))
		require.NoError(t, err)
		assert.Equal(t, 1, files)
		assert.Equal(t, 1, stats.Crashes)
	})

	t.Run("List", func(t *testing.T) {
		rl, err := searcher.List(context.Background(), q, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, rl.Crashes)
	})
}

// typeRepoQuery is the shape Sourcegraph sends for repo:has.content.
func typeRepoQuery() query.Q {
	return query.NewAnd(
		&query.Type{Type: query.TypeRepo, Child: &query.Substring{Pattern: "needle"}},
		&query.Substring{Pattern: "file"})
}

// TestSearchTypeRepoMaxWallTime checks that MaxWallTime also bounds the List
// calls that evaluate type:repo sub-queries. Otherwise a search runs for as
// long as its sub-queries take, plus MaxWallTime.
func TestSearchTypeRepoMaxWallTime(t *testing.T) {
	const maxWallTime = time.Minute
	opts := &zoekt.SearchOptions{MaxWallTime: maxWallTime}

	for _, tc := range []struct {
		name   string
		search func(*typeRepoSearcher) error
	}{
		{"Search", func(s *typeRepoSearcher) error {
			_, err := s.Search(context.Background(), typeRepoQuery(), opts)
			return err
		}},
		{"StreamSearch", func(s *typeRepoSearcher) error {
			return s.StreamSearch(context.Background(), typeRepoQuery(), opts, zoekt.SenderFunc(func(*zoekt.SearchResult) {}))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shard := &deadlineSearcher{}
			ss := newShardedSearcher(1)
			ss.ranked.Store(newRankedShards([]*rankedShard{{Searcher: shard}}))

			if err := tc.search(&typeRepoSearcher{ss}); err != nil {
				t.Fatal(err)
			}

			if latest := time.Now().Add(maxWallTime); shard.listDeadline.IsZero() || shard.listDeadline.After(latest) {
				t.Errorf("type:repo sub-query listed the shard with deadline %v, want at most %v", shard.listDeadline, latest)
			}
		})
	}
}

// TestSearchTypeRepoShedding checks that a search is rejected with
// ErrOverloaded when its type:repo sub-query can't get a scheduler slot in
// time, like the search itself would be.
func TestSearchTypeRepoShedding(t *testing.T) {
	ss := newShardedSearcher(1)
	ss.ranked.Store(newRankedShards([]*rankedShard{{Searcher: &deadlineSearcher{}}}))
	for _, class := range []zoekt.SchedulingClass{zoekt.SchedulingClassInteractive, zoekt.SchedulingClassBatch} {
		proc, err := ss.sched.Acquire(context.Background(), class)
		if err != nil {
			t.Fatal(err)
		}
		defer proc.Release()
	}
	searcher := &typeRepoSearcher{ss}
	opts := &zoekt.SearchOptions{MaxWallTime: 50 * time.Millisecond}

	// The client would wait much longer than the admission deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if _, err := searcher.Search(ctx, typeRepoQuery(), opts); !errors.Is(err, zoekt.ErrOverloaded) {
		t.Errorf("Search: got %v, want ErrOverloaded", err)
	}
	if err := searcher.StreamSearch(ctx, typeRepoQuery(), opts, zoekt.SenderFunc(func(*zoekt.SearchResult) {})); !errors.Is(err, zoekt.ErrOverloaded) {
		t.Errorf("StreamSearch: got %v, want ErrOverloaded", err)
	}
}

// TestSearchTypeRepoSchedulingClass checks that the type:repo sub-queries of
// a batch search are scheduled as batch too. A List on its own stays
// interactive.
func TestSearchTypeRepoSchedulingClass(t *testing.T) {
	sched := &recordingScheduler{}
	ss := newShardedSearcher(1)
	ss.sched = sched
	ss.ranked.Store(newRankedShards([]*rankedShard{{Searcher: &deadlineSearcher{}}}))
	searcher := &typeRepoSearcher{ss}
	opts := &zoekt.SearchOptions{SchedulingClass: zoekt.SchedulingClassBatch}

	_, err := searcher.Search(context.Background(), typeRepoQuery(), opts)
	require.NoError(t, err)
	err = searcher.StreamSearch(context.Background(), typeRepoQuery(), opts, zoekt.SenderFunc(func(*zoekt.SearchResult) {}))
	require.NoError(t, err)
	_, err = searcher.List(context.Background(), typeRepoQuery(), nil)
	require.NoError(t, err)

	batch, interactive := zoekt.SchedulingClassBatch, zoekt.SchedulingClassInteractive
	want := []zoekt.SchedulingClass{
		batch, batch, // Search: sub-query, then the search
		batch, batch, // StreamSearch: sub-query, then the search
		interactive, interactive, // List: sub-query, then the list
	}
	assert.Equal(t, want, sched.classes)
}

// TestSearchTypeRepoScope checks that a type:repo sub-query only selects
// repositories the query is limited to. Repository names are not unique
// across tenants, and the sub-query is replaced by the names it matched.
func TestSearchTypeRepoScope(t *testing.T) {
	ss := newShardedSearcher(2)
	shards := map[string]zoekt.Searcher{
		// Two repositories share a name. Only the second has the needle.
		"same-1": shardtest.Searcher(t, shardtest.Builder(t, &zoekt.Repository{ID: 1, Name: "same"},
			index.Document{Name: "f1", Content: []byte("haystack")})),
		"same-2": shardtest.Searcher(t, shardtest.Builder(t, &zoekt.Repository{ID: 2, Name: "same"},
			index.Document{Name: "f2", Content: []byte("haystack with a needle")})),
		// The needle is only on a branch that is not searched.
		"branches": shardtest.Searcher(t, shardtest.Builder(t, &zoekt.Repository{
			ID:       3,
			Name:     "branches",
			Branches: []zoekt.RepositoryBranch{{Name: "main", Version: "v1"}, {Name: "dev", Version: "v2"}},
		},
			index.Document{Name: "f3", Content: []byte("haystack"), Branches: []string{"main"}},
			index.Document{Name: "f4", Content: []byte("needle"), Branches: []string{"dev"}})),
	}
	ss.replace(shards)
	searcher := &typeRepoSearcher{ss}

	hasNeedle := &query.Type{Type: query.TypeRepo, Child: &query.Substring{Pattern: "needle"}}
	haystack := &query.Substring{Pattern: "haystack"}

	tests := []struct {
		name string
		q    query.Q
		want []string
	}{{
		name: "repository with the needle",
		q:    query.NewAnd(query.NewRepoIDs(2), hasNeedle, haystack),
		want: []string{"f2"},
	}, {
		name: "repository sharing its name with one that has the needle",
		q:    query.NewAnd(query.NewRepoIDs(1), hasNeedle, haystack),
		want: nil,
	}, {
		name: "negated",
		q:    query.NewAnd(query.NewRepoIDs(1), &query.Not{Child: hasNeedle}, haystack),
		want: []string{"f1"},
	}, {
		name: "limit in a nested And",
		q:    query.NewAnd(query.NewRepoIDs(1, 2, 3), query.NewAnd(query.NewRepoIDs(1), query.NewAnd(hasNeedle, haystack))),
		want: nil,
	}, {
		name: "branches of the limit do not limit the sub-query",
		q:    query.NewAnd(query.NewSingleBranchesRepos("main", 3), hasNeedle, haystack),
		want: []string{"f3"},
	}, {
		name: "limit that is not required",
		q:    query.NewAnd(query.NewOr(query.NewRepoIDs(1), query.NewRepoIDs(3)), hasNeedle, haystack),
		// Not limited: the first repository is selected by the name it shares.
		want: []string{"f1", "f3"},
	}, {
		name: "no limit",
		q:    query.NewAnd(hasNeedle, haystack),
		want: []string{"f1", "f2", "f3"},
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := searcher.Search(context.Background(), tc.q, &zoekt.SearchOptions{})
			require.NoError(t, err)
			var got []string
			for _, f := range res.Files {
				got = append(got, f.FileName)
			}
			assert.ElementsMatch(t, tc.want, got)
		})
	}

	t.Run("List", func(t *testing.T) {
		rl, err := searcher.List(context.Background(), query.NewAnd(query.NewRepoIDs(1), hasNeedle), nil)
		require.NoError(t, err)
		assert.Empty(t, rl.Repos)

		rl, err = searcher.List(context.Background(), query.NewAnd(query.NewRepoIDs(2), hasNeedle), nil)
		require.NoError(t, err)
		require.Len(t, rl.Repos, 1)
		assert.Equal(t, uint32(2), rl.Repos[0].Repository.ID)
	})
}

func TestRepoScope(t *testing.T) {
	sub := &query.Type{Type: query.TypeRepo, Child: &query.Substring{Pattern: "needle"}}
	tests := []struct {
		name string
		q    query.Q
		want string
	}{{
		name: "no filters",
		q:    query.NewAnd(sub, &query.Substring{Pattern: "haystack"}),
		want: "[]",
	}, {
		name: "not an And",
		q:    sub,
		want: "[]",
	}, {
		name: "filters in nested Ands",
		q:    query.NewAnd(query.NewRepoIDs(7), query.NewAnd(query.NewRepoSet("a"), sub)),
		want: "[(repoids repoid={7}) (reposet a)]",
	}, {
		name: "one branch",
		q:    query.NewAnd(query.NewSingleBranchesRepos("HEAD", 7), sub),
		want: "[(repoids repoid={7})]",
	}, {
		name: "branches are merged",
		q: query.NewAnd(&query.BranchesRepos{List: []query.BranchRepos{
			{Branch: "HEAD", Repos: roaring.BitmapOf(1, 2)},
			{Branch: "dev", Repos: roaring.BitmapOf(2, 3)},
		}}, sub),
		want: "[(repoids count:3)]",
	}, {
		name: "no branches",
		q:    query.NewAnd(&query.BranchesRepos{}, sub),
		want: "[(repoids repoid={})]",
	}, {
		name: "filters that are not required",
		q: query.NewAnd(
			query.NewOr(query.NewRepoIDs(1), query.NewRepoIDs(2)),
			&query.Not{Child: query.NewRepoIDs(3)},
			&query.Type{Type: query.TypeRepo, Child: query.NewRepoIDs(4)},
			sub),
		want: "[]",
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, fmt.Sprint(repoScope(tc.q)))
		})
	}
}
