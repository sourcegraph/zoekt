// Copyright 2016 Google Inc. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//    http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package search

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/quick"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/grafana/regexp"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sourcegraph/zoekt/index"
	"github.com/sourcegraph/zoekt/internal/shardtest"
	"github.com/sourcegraph/zoekt/internal/testutil"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"
)

func TestMain(m *testing.M) {
	testutil.Main(m)
}

type crashSearcher struct{}

func (s *crashSearcher) Search(ctx context.Context, q query.Q, opts *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
	panic("search")
}

func (s *crashSearcher) List(ctx context.Context, q query.Q, opts *zoekt.ListOptions) (*zoekt.RepoList, error) {
	panic("list")
}

func (s *crashSearcher) Stats() (*zoekt.RepoStats, error) {
	return &zoekt.RepoStats{}, nil
}

func (s *crashSearcher) Close() {}

func (s *crashSearcher) String() string { return "crashSearcher" }

type recordingScheduler struct {
	classes []zoekt.SchedulingClass
}

func (s *recordingScheduler) Acquire(_ context.Context, class zoekt.SchedulingClass) (*process, error) {
	s.classes = append(s.classes, class)
	return &process{releaseFunc: func() {}}, nil
}

func TestSearchSchedulingClass(t *testing.T) {
	sched := &recordingScheduler{}
	ss := newShardedSearcher(1)
	ss.sched = sched
	opts := &zoekt.SearchOptions{SchedulingClass: zoekt.SchedulingClassBatch}
	q := &query.Const{Value: true}

	if _, err := ss.Search(context.Background(), q, nil); err != nil {
		t.Fatalf("Search with default options: %v", err)
	}
	if _, err := ss.Search(context.Background(), q, opts); err != nil {
		t.Fatalf("Search: %v", err)
	}
	if err := ss.StreamSearch(context.Background(), q, opts, zoekt.SenderFunc(func(*zoekt.SearchResult) {})); err != nil {
		t.Fatalf("StreamSearch: %v", err)
	}

	want := []zoekt.SchedulingClass{
		zoekt.SchedulingClassInteractive,
		zoekt.SchedulingClassBatch,
		zoekt.SchedulingClassBatch,
	}
	if diff := cmp.Diff(want, sched.classes); diff != "" {
		t.Fatalf("scheduling classes mismatch (-want +got):\n%s", diff)
	}
}

func TestSearchHealthCheckSkipsScheduler(t *testing.T) {
	ss := newShardedSearcher(1)
	proc, err := ss.sched.Acquire(context.Background(), zoekt.SchedulingClassInteractive)
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Release()

	ctx, cancel := context.WithTimeout(WithHealthCheck(context.Background()), time.Second)
	defer cancel()
	if _, err := ss.Search(ctx, &query.Const{Value: true}, nil); err != nil {
		t.Fatalf("health check Search with every slot taken: %v", err)
	}
}

func TestSearchShedding(t *testing.T) {
	q := &query.Substring{Pattern: "foo"}
	interactive := zoekt.SchedulingClassInteractive
	batch := zoekt.SchedulingClassBatch

	// saturated returns a searcher whose interactive and batch slots are
	// held, and a func to release them.
	saturated := func(t *testing.T) (*shardedSearcher, func()) {
		ss := newShardedSearcher(1)
		ss.ranked.Store([]*rankedShard{{Searcher: &deadlineSearcher{}}})
		var procs []*process
		for _, class := range []zoekt.SchedulingClass{interactive, batch} {
			proc, err := ss.sched.Acquire(context.Background(), class)
			if err != nil {
				t.Fatal(err)
			}
			procs = append(procs, proc)
		}
		return ss, func() {
			for _, p := range procs {
				p.Release()
			}
		}
	}

	cases := []struct {
		name      string
		queueWait time.Duration
		opts      zoekt.SearchOptions
	}{
		{"MaxWallTime bounds wait", 0, zoekt.SearchOptions{MaxWallTime: 50 * time.Millisecond}},
		{"queuewait bounds wait", 50 * time.Millisecond, zoekt.SearchOptions{}},
		{"queuewait shorter than MaxWallTime", 50 * time.Millisecond, zoekt.SearchOptions{MaxWallTime: time.Hour}},
		{"batch", 50 * time.Millisecond, zoekt.SearchOptions{SchedulingClass: batch}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ss, release := saturated(t)
			ss.queueWait = tc.queueWait

			// The client would wait much longer than the admission deadline.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			if _, err := ss.Search(ctx, q, &tc.opts); !errors.Is(err, zoekt.ErrOverloaded) {
				t.Errorf("Search: got %v, want ErrOverloaded", err)
			}
			if err := ss.StreamSearch(ctx, q, &tc.opts, zoekt.SenderFunc(func(*zoekt.SearchResult) {})); !errors.Is(err, zoekt.ErrOverloaded) {
				t.Errorf("StreamSearch: got %v, want ErrOverloaded", err)
			}

			// Rejected searches must not hold on to scheduler capacity.
			release()
			if _, err := ss.Search(context.Background(), q, &tc.opts); err != nil {
				t.Errorf("Search after release: %v", err)
			}
		})
	}

	t.Run("List is not shed", func(t *testing.T) {
		ss, release := saturated(t)
		defer release()
		ss.queueWait = time.Millisecond

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if _, err := ss.List(ctx, q, nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("List: got %v, want context.DeadlineExceeded", err)
		}
	})
}

func TestMaxWallTimeIncludesQueueWait(t *testing.T) {
	shard := &deadlineSearcher{}
	ss := newShardedSearcher(1)
	ss.ranked.Store([]*rankedShard{{Searcher: shard}})

	holder, err := ss.sched.Acquire(context.Background(), zoekt.SchedulingClassInteractive)
	if err != nil {
		t.Fatal(err)
	}

	const maxWallTime = time.Minute
	const wait = 100 * time.Millisecond
	arrived := time.Now()
	go func() {
		time.Sleep(wait)
		holder.Release()
	}()

	if _, err := ss.Search(context.Background(), &query.Substring{Pattern: "foo"}, &zoekt.SearchOptions{MaxWallTime: maxWallTime}); err != nil {
		t.Fatal(err)
	}

	// The search queued for at least wait. If its budget started at admission
	// the shard deadline would be at least arrived+maxWallTime+wait.
	if latest := arrived.Add(maxWallTime + wait/2); shard.deadline.IsZero() || shard.deadline.After(latest) {
		t.Fatalf("shard searched with deadline %v, want at most %v", shard.deadline, latest)
	}
}

// deadlineSearcher records the context deadline of its last search and of its
// last list.
type deadlineSearcher struct {
	deadline     time.Time
	listDeadline time.Time
}

func (s *deadlineSearcher) Search(ctx context.Context, _ query.Q, _ *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
	s.deadline, _ = ctx.Deadline()
	return &zoekt.SearchResult{}, nil
}

func (s *deadlineSearcher) List(ctx context.Context, _ query.Q, _ *zoekt.ListOptions) (*zoekt.RepoList, error) {
	s.listDeadline, _ = ctx.Deadline()
	return &zoekt.RepoList{}, nil
}

func (s *deadlineSearcher) Close() {}

func (s *deadlineSearcher) String() string { return "deadlineSearcher" }

func TestCrashResilience(t *testing.T) {
	out := &bytes.Buffer{}
	oldOut := log.Writer()
	log.SetOutput(out)
	defer log.SetOutput(oldOut)

	oldShardRecoveryLogger := shardRecoveryLogger
	shardRecoveryLogger = func() *slog.Logger { return slog.New(slog.DiscardHandler) }
	defer func() { shardRecoveryLogger = oldShardRecoveryLogger }()

	ss := newShardedSearcher(2)
	ss.ranked.Store([]*rankedShard{{Searcher: &crashSearcher{}}})
	if ss.Ready() {
		t.Fatal("new sharded searcher is ready before its initial load")
	}

	var wantCrashes int
	test := func(t *testing.T) {
		q := &query.Substring{Pattern: "hoi"}
		opts := &zoekt.SearchOptions{}
		if res, err := ss.Search(context.Background(), q, opts); err != nil {
			t.Fatalf("Search: %v", err)
		} else if res.Crashes != wantCrashes {
			t.Errorf("got stats %#v, want crashes = %d", res.Stats, wantCrashes)
		}

		if res, err := ss.List(context.Background(), q, nil); err != nil {
			t.Fatalf("List: %v", err)
		} else if res.Crashes != wantCrashes {
			t.Errorf("got result %#v, want crashes = %d", res, wantCrashes)
		}
	}

	// Before we are marked as ready we have one extra crash
	wantCrashes = 2
	t.Run("loading", test)

	// After marking as ready we should only have the crashSearcher
	// contributing.
	ss.markReady()
	if !ss.Ready() {
		t.Fatal("sharded searcher is not ready after its initial load")
	}
	wantCrashes = 1
	t.Run("ready", test)
}

type rankSearcher struct {
	rank uint16
	repo *zoekt.Repository
}

func (s *rankSearcher) Close() {
}

func (s *rankSearcher) String() string {
	return ""
}

func (s *rankSearcher) Search(ctx context.Context, q query.Q, opts *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
	select {
	case <-ctx.Done():
		return &zoekt.SearchResult{}, nil
	default:
	}

	// Ugly, but without sleep it's too fast, and we can't
	// simulate the cutoff.
	time.Sleep(time.Millisecond)
	return &zoekt.SearchResult{
		Files: []zoekt.FileMatch{
			{
				FileName: fmt.Sprintf("f%d", s.rank),
				Score:    float64(s.rank),
			},
		},
		Stats: zoekt.Stats{
			MatchCount: 1,
		},
	}, nil
}

func (s *rankSearcher) List(ctx context.Context, q query.Q, opts *zoekt.ListOptions) (*zoekt.RepoList, error) {
	r := zoekt.Repository{}
	if s.repo != nil {
		r = *s.repo
	}
	r.Rank = s.rank
	return &zoekt.RepoList{
		Repos: []*zoekt.RepoListEntry{
			{Repository: r},
		},
	}, nil
}

func (s *rankSearcher) Repository() *zoekt.Repository { return s.repo }

func TestOrderByShard(t *testing.T) {
	ss := newShardedSearcher(1)

	n := 10 * runtime.GOMAXPROCS(0)
	for i := range n {
		ss.replace(map[string]zoekt.Searcher{
			fmt.Sprintf("shard%d", i): &rankSearcher{rank: uint16(i)},
		})
	}

	if res, err := ss.Search(context.Background(), &query.Substring{Pattern: "bla"}, &zoekt.SearchOptions{}); err != nil {
		t.Errorf("Search: %v", err)
	} else if len(res.Files) != n {
		t.Fatalf("empty options: got %d results, want %d", len(res.Files), n)
	}

	opts := zoekt.SearchOptions{
		TotalMaxMatchCount: 3,
	}
	res, err := ss.Search(context.Background(), &query.Substring{Pattern: "bla"}, &opts)
	if err != nil {
		t.Errorf("Search: %v", err)
	}

	if len(res.Files) < opts.TotalMaxMatchCount {
		t.Errorf("got %d results, want %d", len(res.Files), opts.TotalMaxMatchCount)
	}
	if len(res.Files) == n {
		t.Errorf("got %d results, want < %d", len(res.Files), n)
	}
	for i, f := range res.Files {
		rev := n - 1 - i
		want := fmt.Sprintf("f%d", rev)
		got := f.FileName

		if got != want {
			t.Logf("%d: got %q, want %q", i, got, want)
		}
	}
}

// TestTotalMaxMatchCountReportsSkippedShards checks that shards abandoned
// after TotalMaxMatchCount is reached are reported in ShardsSkipped, so a
// client can tell the results are incomplete.
func TestTotalMaxMatchCountReportsSkippedShards(t *testing.T) {
	ss := newShardedSearcher(1)

	// Each rankSearcher returns exactly one file, so every shard is either
	// searched (one file) or skipped.
	n := 10 * runtime.GOMAXPROCS(0)
	shards := map[string]zoekt.Searcher{}
	for i := range n {
		shards[fmt.Sprintf("shard%d", i)] = &rankSearcher{rank: uint16(i)}
	}
	ss.replace(shards)
	ss.markReady()

	q := &query.Substring{Pattern: "bla"}
	opts := &zoekt.SearchOptions{TotalMaxMatchCount: 3}

	t.Run("Search", func(t *testing.T) {
		res, err := ss.Search(context.Background(), q, opts)
		require.NoError(t, err)
		require.Less(t, len(res.Files), n, "TotalMaxMatchCount did not stop the search early")
		assert.Equal(t, n, len(res.Files)+res.ShardsSkipped, "files=%d skipped=%d", len(res.Files), res.ShardsSkipped)
	})

	t.Run("StreamSearch", func(t *testing.T) {
		var files int
		var stats zoekt.Stats
		err := ss.StreamSearch(context.Background(), q, opts, zoekt.SenderFunc(func(sr *zoekt.SearchResult) {
			files += len(sr.Files)
			stats.Add(sr.Stats)
		}))
		require.NoError(t, err)
		require.Less(t, files, n, "TotalMaxMatchCount did not stop the search early")
		assert.Equal(t, n, files+stats.ShardsSkipped, "files=%d skipped=%d", files, stats.ShardsSkipped)
	})
}

func TestShardedSearcher_Ranking(t *testing.T) {
	ss := newShardedSearcher(1)

	var nextShardNum int
	addShard := func(repo string, priority float64, docs ...index.Document) {
		r := &zoekt.Repository{ID: hash(repo), Name: repo}
		r.RawConfig = map[string]string{
			"public":   "1",
			"priority": strconv.FormatFloat(priority, 'f', 2, 64),
		}
		b := shardtest.Builder(t, r, docs...)
		shard := shardtest.Searcher(t, b)
		ss.replace(map[string]zoekt.Searcher{
			fmt.Sprintf("key-%d", nextShardNum): shard,
		})
		nextShardNum++
	}

	addShard("weekend-project", 20, index.Document{Name: "f2", Content: []byte("foo bas")})
	addShard("moderately-popular", 500, index.Document{Name: "f3", Content: []byte("foo bar")})
	addShard("weekend-project-2", 20, index.Document{Name: "f2", Content: []byte("foo bas")})
	addShard("super-star", 5000, index.Document{Name: "f1", Content: []byte("foo bar bas")})

	want := []string{
		"super-star",
		"moderately-popular",
		"weekend-project",
		"weekend-project-2",
	}

	var have []string
	for _, s := range ss.getLoaded().shards {
		for _, r := range s.repos {
			have = append(have, r.Name)
		}
	}

	if !reflect.DeepEqual(want, have) {
		t.Fatalf("\nwant: %s\nhave: %s", want, have)
	}
}

func TestShardedSearcher_DocumentRanking(t *testing.T) {
	ss := newShardedSearcher(1)

	var nextShardNum int
	addShard := func(repo string, rank uint16, docs ...index.Document) {
		r := &zoekt.Repository{ID: hash(repo), Name: repo}
		r.RawConfig = map[string]string{
			"public": "1",
		}
		r.Rank = rank
		b := shardtest.Builder(t, r, docs...)
		shard := shardtest.Searcher(t, b)
		ss.replace(map[string]zoekt.Searcher{
			fmt.Sprintf("key-%d", nextShardNum): shard,
		})
		nextShardNum++
	}

	addShard("old-project", 1, index.Document{Name: "f1", Content: []byte("foobar")})
	addShard("recent", 2, index.Document{Name: "f2", Content: []byte("foobaz")})
	addShard("old-project-2", 1, index.Document{Name: "f3", Content: []byte("foo bar")})
	addShard("new", 3, index.Document{Name: "f4", Content: []byte("foo baz")},
		index.Document{Name: "f5", Content: []byte("fooooo")})

	// Run a stream search and gather the results
	var results []*zoekt.SearchResult
	opts := &zoekt.SearchOptions{
		FlushWallTime: 100 * time.Millisecond,
	}

	err := ss.StreamSearch(context.Background(), &query.Substring{Pattern: "foo"}, opts,
		zoekt.SenderFunc(func(event *zoekt.SearchResult) {
			results = append(results, event)
		}))
	if err != nil {
		t.Fatal(err)
	}

	// There should always be two stream results, first progress-only, then the file results
	if len(results) != 2 {
		t.Fatalf("expected 2 streamed results, but got %d", len(results))
	}

	// The ranking should be determined by whether it's an exact word match,
	// followed by repository priority
	want := []string{"f4", "f3", "f5", "f2", "f1"}

	files := results[1].Files
	got := make([]string, len(files))
	for i := range files {
		got[i] = files[i].FileName
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestFilteringShardsByRepoSetOrBranchesReposOrRepoIDs(t *testing.T) {
	ss := newShardedSearcher(1)

	// namePrefix is so we can create a repo:foo filter and match the same set
	// of repos.
	namePrefix := [3]string{"foo", "bar", "baz"}

	repoSetNames := []string{}
	repoIDs := []uint32{}
	n := 10 * runtime.GOMAXPROCS(0)
	for i := range n {
		shardName := fmt.Sprintf("shard%d", i)
		repoName := fmt.Sprintf("%s-repository%.3d", namePrefix[i%3], i)
		repoID := hash(repoName)

		if i%3 == 0 {
			repoSetNames = append(repoSetNames, repoName)
			repoIDs = append(repoIDs, repoID)
		}

		ss.replace(map[string]zoekt.Searcher{
			shardName: &rankSearcher{
				repo: &zoekt.Repository{ID: repoID, Name: repoName},
				rank: uint16(n - i),
			},
		})
	}

	res, err := ss.Search(context.Background(), &query.Substring{Pattern: "bla"}, &zoekt.SearchOptions{})
	if err != nil {
		t.Errorf("Search: %v", err)
	}
	if len(res.Files) != n {
		t.Fatalf("no reposet: got %d results, want %d", len(res.Files), n)
	}

	branchesRepos := &query.BranchesRepos{List: []query.BranchRepos{
		{Branch: "HEAD", Repos: roaring.New()},
	}}

	for _, name := range repoSetNames {
		branchesRepos.List[0].Repos.Add(hash(name))
	}

	set := query.NewRepoSet(repoSetNames...)
	sub := &query.Substring{Pattern: "bla"}

	repoIDsQuery := query.NewRepoIDs(repoIDs...)
	repoQuery := &query.Repo{Regexp: regexp.MustCompile("^foo-.*")}

	queries := []query.Q{
		query.NewAnd(set, sub),
		// Test with the same reposet again
		query.NewAnd(set, sub),

		query.NewAnd(branchesRepos, sub),
		// Test with the same repoBranches with IDs again
		query.NewAnd(branchesRepos, sub),

		query.NewAnd(repoIDsQuery, sub),
		// Test with the same repoIDs again
		query.NewAnd(repoIDsQuery, sub),

		query.NewAnd(repoQuery, sub),
		query.NewAnd(repoQuery, sub),

		// List has queries which are just the reposet atoms. We also test twice.
		set,
		set,
		branchesRepos,
		branchesRepos,
		repoIDsQuery,
		repoIDsQuery,
		repoQuery,
		repoQuery,
	}

	for _, q := range queries {
		res, err = ss.Search(context.Background(), q, &zoekt.SearchOptions{})
		if err != nil {
			t.Errorf("Search(%s): %v", q, err)
		}
		// Note: Assertion is based on fact that `rankSearcher` always returns a
		// result and using repoSet will half the number of results
		if len(res.Files) != len(repoSetNames) {
			t.Fatalf("%s: got %d results, want %d", q, len(res.Files), len(repoSetNames))
		}
	}
}

func TestFilteringShardsByMeta(t *testing.T) {
	ss := newShardedSearcher(1)

	// Create repos with different metadata values
	// We'll create 30 repos total:
	// - 10 with nickname="project-A"
	// - 10 with nickname="project-B"
	// - 10 with no metadata
	n := 30
	projectARepos := []string{}
	projectBRepos := []string{}

	// Common document that will be in all repos
	doc := index.Document{
		Name:    "common.go",
		Content: []byte("needle haystack"),
	}

	for i := range n {
		shardName := fmt.Sprintf("shard%d", i)
		repoName := fmt.Sprintf("repository%.3d", i)

		var metadata map[string]string
		if i < 10 {
			// First 10 repos have project-A
			metadata = map[string]string{"nickname": "project-A", "visibility": "public"}
			projectARepos = append(projectARepos, repoName)
		} else if i < 20 {
			// Next 10 repos have project-B
			metadata = map[string]string{"nickname": "project-B", "visibility": "private"}
			projectBRepos = append(projectBRepos, repoName)
		}
		// Last 10 repos have no metadata

		repo := &zoekt.Repository{
			ID:       uint32(i + 1),
			Name:     repoName,
			Metadata: metadata,
		}

		ss.replace(map[string]zoekt.Searcher{
			shardName: shardtest.Searcher(t, shardtest.Builder(t, repo, doc)),
		})
	}

	// Test 1: Search without Meta filter - should search all shards
	res, err := ss.Search(context.Background(), &query.Substring{Pattern: "needle"}, &zoekt.SearchOptions{})
	if err != nil {
		t.Fatalf("Search without filter: %v", err)
	}
	if len(res.Files) != n {
		t.Fatalf("no meta filter: got %d results, want %d", len(res.Files), n)
	}

	sub := &query.Substring{Pattern: "needle"}

	// Helper function to extract unique repo names from search results
	getRepoNames := func(files []zoekt.FileMatch) []string {
		repoSet := make(map[string]struct{})
		for _, f := range files {
			repoSet[f.Repository] = struct{}{}
		}
		repos := make([]string, 0, len(repoSet))
		for repo := range repoSet {
			repos = append(repos, repo)
		}
		sort.Strings(repos)
		return repos
	}

	// Test 2: Filter by nickname="project-A" - should only search 10 shards
	metaQueryA := &query.Meta{
		Field: "nickname",
		Value: regexp.MustCompile("^project-A$"),
	}
	res, err = ss.Search(context.Background(), query.NewAnd(metaQueryA, sub), &zoekt.SearchOptions{})
	if err != nil {
		t.Fatalf("Search with Meta filter A: %v", err)
	}
	gotRepos := getRepoNames(res.Files)
	wantRepos := append([]string{}, projectARepos...)
	sort.Strings(wantRepos)
	if !reflect.DeepEqual(gotRepos, wantRepos) {
		t.Fatalf("Meta(nickname=project-A):\ngot repos:  %v\nwant repos: %v", gotRepos, wantRepos)
	}

	// Test 3: Filter by nickname="project-B" - should only search 10 shards
	metaQueryB := &query.Meta{
		Field: "nickname",
		Value: regexp.MustCompile("^project-B$"),
	}
	res, err = ss.Search(context.Background(), query.NewAnd(metaQueryB, sub), &zoekt.SearchOptions{})
	if err != nil {
		t.Fatalf("Search with Meta filter B: %v", err)
	}
	gotRepos = getRepoNames(res.Files)
	wantRepos = append([]string{}, projectBRepos...)
	sort.Strings(wantRepos)
	if !reflect.DeepEqual(gotRepos, wantRepos) {
		t.Fatalf("Meta(nickname=project-B):\ngot repos:  %v\nwant repos: %v", gotRepos, wantRepos)
	}

	// Test 4: Filter by visibility="public" - should only search 10 shards (project-A repos)
	metaQueryPublic := &query.Meta{
		Field: "visibility",
		Value: regexp.MustCompile("^public$"),
	}
	res, err = ss.Search(context.Background(), query.NewAnd(metaQueryPublic, sub), &zoekt.SearchOptions{})
	if err != nil {
		t.Fatalf("Search with Meta filter public: %v", err)
	}
	gotRepos = getRepoNames(res.Files)
	wantRepos = append([]string{}, projectARepos...)
	sort.Strings(wantRepos)
	if !reflect.DeepEqual(gotRepos, wantRepos) {
		t.Fatalf("Meta(visibility=public):\ngot repos:  %v\nwant repos: %v", gotRepos, wantRepos)
	}

	// Test 5: Filter by non-existent field - should return 0 results
	metaQueryNonExistent := &query.Meta{
		Field: "nonexistent_field",
		Value: regexp.MustCompile(".*"),
	}
	res, err = ss.Search(context.Background(), query.NewAnd(metaQueryNonExistent, sub), &zoekt.SearchOptions{})
	if err != nil {
		t.Fatalf("Search with Meta filter non-existent: %v", err)
	}
	if len(res.Files) != 0 {
		t.Fatalf("Meta(nonexistent_field): got %d results, want 0", len(res.Files))
	}

	// Test 6: Filter by regex pattern matching multiple values
	metaQueryRegex := &query.Meta{
		Field: "nickname",
		Value: regexp.MustCompile("project-.*"), // Matches both project-A and project-B
	}
	res, err = ss.Search(context.Background(), query.NewAnd(metaQueryRegex, sub), &zoekt.SearchOptions{})
	if err != nil {
		t.Fatalf("Search with Meta regex filter: %v", err)
	}
	gotRepos = getRepoNames(res.Files)
	wantRepos = append(append([]string{}, projectARepos...), projectBRepos...)
	sort.Strings(wantRepos)
	if !reflect.DeepEqual(gotRepos, wantRepos) {
		t.Fatalf("Meta(nickname=project-.*):\ngot repos:  %v\nwant repos: %v", gotRepos, wantRepos)
	}

	// Test 7: Test that Meta query alone (without content search) works
	res, err = ss.Search(context.Background(), metaQueryA, &zoekt.SearchOptions{})
	if err != nil {
		t.Fatalf("Search with Meta query alone: %v", err)
	}
	gotRepos = getRepoNames(res.Files)
	wantRepos = append([]string{}, projectARepos...)
	sort.Strings(wantRepos)
	if !reflect.DeepEqual(gotRepos, wantRepos) {
		t.Fatalf("Meta query alone:\ngot repos:  %v\nwant repos: %v", gotRepos, wantRepos)
	}

	// Test 8: Test with List operation (not just Search)
	listRes, err := ss.List(context.Background(), metaQueryA, nil)
	if err != nil {
		t.Fatalf("List with Meta filter: %v", err)
	}
	gotListRepos := make([]string, len(listRes.Repos))
	for i, r := range listRes.Repos {
		gotListRepos[i] = r.Repository.Name
	}
	sort.Strings(gotListRepos)
	wantRepos = append([]string{}, projectARepos...)
	sort.Strings(wantRepos)
	if !reflect.DeepEqual(gotListRepos, wantRepos) {
		t.Fatalf("List with Meta(nickname=project-A):\ngot repos:  %v\nwant repos: %v", gotListRepos, wantRepos)
	}
}

func hash(name string) uint32 {
	h := fnv.New32()
	h.Write([]byte(name))
	return h.Sum32()
}

func TestUnloadIndex(t *testing.T) {
	b := shardtest.Builder(t, nil, index.Document{
		Name:    "filename",
		Content: []byte("needle needle needle"),
	})

	var buf bytes.Buffer
	if err := b.Write(&buf); err != nil {
		t.Fatal(err)
	}
	indexBytes := buf.Bytes()
	indexFile := shardtest.IndexFile(indexBytes)
	searcher, err := index.NewSearcher(indexFile)
	if err != nil {
		t.Fatalf("NewSearcher: %v", err)
	}

	ss := newShardedSearcher(2)
	ss.replace(map[string]zoekt.Searcher{"key": searcher})

	var opts zoekt.SearchOptions
	q := &query.Substring{Pattern: "needle"}
	res, err := ss.Search(context.Background(), q, &opts)
	if err != nil {
		t.Fatalf("Search(%s): %v", q, err)
	}

	forbidden := byte(29)
	for i := range indexBytes {
		// non-ASCII
		indexBytes[i] = forbidden
	}

	for _, f := range res.Files {
		if bytes.Contains(f.Content, []byte{forbidden}) {
			t.Errorf("found %d in content %q", forbidden, f.Content)
		}
		if bytes.Contains(f.Checksum, []byte{forbidden}) {
			t.Errorf("found %d in checksum %q", forbidden, f.Checksum)
		}

		for _, l := range f.LineMatches {
			if bytes.Contains(l.Line, []byte{forbidden}) {
				t.Errorf("found %d in line %q", forbidden, l.Line)
			}
		}
	}
}

func TestShardedSearcher_List(t *testing.T) {
	repos := []*zoekt.Repository{
		{
			ID:        1234,
			Name:      "repo-a",
			Branches:  []zoekt.RepositoryBranch{{Name: "main"}, {Name: "dev"}},
			RawConfig: map[string]string{"repoid": "1234"},
		},
		{
			Name:     "repo-b",
			Branches: []zoekt.RepositoryBranch{{Name: "main"}, {Name: "dev"}},
		},
	}

	doc := index.Document{
		Name:     "foo.go",
		Content:  []byte("bar\nbaz"),
		Branches: []string{"main", "dev"},
	}

	// Test duplicate removal when ListOptions.Minimal is true and false
	ss := newShardedSearcher(4)
	ss.replace(map[string]zoekt.Searcher{
		"1": shardtest.Searcher(t, shardtest.Builder(t, repos[0], doc)),
		"2": shardtest.Searcher(t, shardtest.Builder(t, repos[0])),
		"3": shardtest.Searcher(t, shardtest.Builder(t, repos[1], doc)),
		"4": shardtest.Searcher(t, shardtest.Builder(t, repos[1])),
	})
	ss.markReady()

	stats := zoekt.RepoStats{
		Shards:                     2,
		Documents:                  1,
		IndexBytes:                 196,
		ContentBytes:               13,
		FileContentBytes:           7,
		NewLinesCount:              1,
		DefaultBranchNewLinesCount: 1,
		OtherBranchesNewLinesCount: 1,
	}

	aggStats := stats
	aggStats.Add(&aggStats) // since both repos have the exact same stats, this works
	aggStats.Repos = 2      // Add doesn't populate Repos, this is done in Shards	based on the response sizes.

	for _, tc := range []struct {
		name string
		opts *zoekt.ListOptions
		want *zoekt.RepoList
	}{
		{
			name: "nil opts",
			opts: nil,
			want: &zoekt.RepoList{
				Repos: []*zoekt.RepoListEntry{
					{
						Repository: *repos[0],
						Stats:      stats,
					},
					{
						Repository: *repos[1],
						Stats:      stats,
					},
				},
				Stats: aggStats,
			},
		},
		{
			name: "default",
			opts: &zoekt.ListOptions{},
			want: &zoekt.RepoList{
				Repos: []*zoekt.RepoListEntry{
					{
						Repository: *repos[0],
						Stats:      stats,
					},
					{
						Repository: *repos[1],
						Stats:      stats,
					},
				},
				Stats: aggStats,
			},
		},
		{
			name: "field=repos",
			opts: &zoekt.ListOptions{Field: zoekt.RepoListFieldRepos},
			want: &zoekt.RepoList{
				Repos: []*zoekt.RepoListEntry{
					{
						Repository: *repos[0],
						Stats:      stats,
					},
					{
						Repository: *repos[1],
						Stats:      stats,
					},
				},
				Stats: aggStats,
			},
		},
		{
			name: "field=reposmap",
			opts: &zoekt.ListOptions{Field: zoekt.RepoListFieldReposMap},
			want: &zoekt.RepoList{
				Repos: []*zoekt.RepoListEntry{
					{
						Repository: *repos[1],
						Stats:      stats,
					},
				},
				ReposMap: zoekt.ReposMap{
					repos[0].ID: {
						HasSymbols: repos[0].HasSymbols,
						Branches:   repos[0].Branches,
					},
				},
				Stats: aggStats,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			q := &query.Repo{Regexp: regexp.MustCompile("repo")}

			res, err := ss.List(context.Background(), q, tc.opts)
			if err != nil {
				t.Fatalf("List(%v, %s): %v", q, tc.opts, err)
			}

			sort.Slice(res.Repos, func(i, j int) bool {
				return res.Repos[i].Repository.Name < res.Repos[j].Repository.Name
			})

			ignored := []cmp.Option{
				cmpopts.EquateEmpty(),
				cmpopts.IgnoreFields(zoekt.MinimalRepoListEntry{}, "IndexTimeUnix"),
				cmpopts.IgnoreFields(zoekt.RepoListEntry{}, "IndexMetadata"),
				cmpopts.IgnoreFields(zoekt.RepoStats{}, "IndexBytes"),
				cmpopts.IgnoreFields(zoekt.Repository{}, "SubRepoMap"),
				cmpopts.IgnoreFields(zoekt.Repository{}, "priority"),
			}

			if diff := cmp.Diff(tc.want, res, ignored...); diff != "" {
				t.Fatalf("mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func reposForTest(n int) (result []*zoekt.Repository) {
	for i := range n {
		result = append(result, &zoekt.Repository{
			ID:   uint32(i + 1),
			Name: fmt.Sprintf("test-repository-%d", i),
		})
	}
	return result
}

func testSearcherForRepo(b testing.TB, r *zoekt.Repository, numFiles int) zoekt.Searcher {
	builder := shardtest.Builder(b, r)

	if err := builder.Add(index.Document{
		Name:    fmt.Sprintf("%s/filename-%d.go", r.Name, 0),
		Content: []byte("needle needle needle haystack"),
	}); err != nil {
		b.Fatal(err)
	}

	for i := 1; i < numFiles; i++ {
		if err := builder.Add(index.Document{
			Name:    fmt.Sprintf("%s/filename-%d.go", r.Name, i),
			Content: []byte("haystack haystack haystack"),
		}); err != nil {
			b.Fatal(err)
		}
	}

	return shardtest.Searcher(b, builder)
}

func BenchmarkShardedSearch(b *testing.B) {
	ss := newShardedSearcher(int64(runtime.GOMAXPROCS(0)))

	filesPerRepo := 300
	repos := reposForTest(3000)
	var repoSetIDs []uint32

	shards := make(map[string]zoekt.Searcher, len(repos))
	for i, r := range repos {
		shards[r.Name] = testSearcherForRepo(b, r, filesPerRepo)
		if i%2 == 0 {
			repoSetIDs = append(repoSetIDs, r.ID)
		}
	}

	ss.replace(shards)

	ctx := context.Background()
	opts := &zoekt.SearchOptions{}

	needleSub := &query.Substring{Pattern: "needle"}
	haystackSub := &query.Substring{Pattern: "haystack"}
	helloworldSub := &query.Substring{Pattern: "helloworld"}
	haystackCap, err := query.Parse("hay(s(t))(a)ck")
	if err != nil {
		b.Fatal(err)
	}

	haystackNonCap, err := query.Parse("hay(?:s(?:t))(?:a)ck")
	if err != nil {
		b.Fatal(err)
	}

	setAnd := func(q query.Q) func() query.Q {
		return func() query.Q {
			return query.NewAnd(query.NewSingleBranchesRepos("head", repoSetIDs...), q)
		}
	}

	search := func(b *testing.B, q query.Q, wantFiles int) {
		b.Helper()

		res, err := ss.Search(ctx, q, opts)
		if err != nil {
			b.Fatalf("Search(%s): %v", q, err)
		}
		if have := len(res.Files); have != wantFiles {
			b.Fatalf("wrong number of file results. have=%d, want=%d", have, wantFiles)
		}
	}

	benchmarks := []struct {
		name      string
		q         func() query.Q
		wantFiles int
	}{
		{"substring all results", func() query.Q { return haystackSub }, len(repos) * filesPerRepo},
		{"substring no results", func() query.Q { return helloworldSub }, 0},
		{"substring some results", func() query.Q { return needleSub }, len(repos)},

		{"regexp all results capture", func() query.Q { return haystackCap }, len(repos) * filesPerRepo},
		{"regexp all results non-capture", func() query.Q { return haystackNonCap }, len(repos) * filesPerRepo},

		{"substring all results and repo set", setAnd(haystackSub), len(repoSetIDs) * filesPerRepo},
		{"substring some results and repo set", setAnd(needleSub), len(repoSetIDs)},
		{"substring no results and repo set", setAnd(helloworldSub), 0},
	}

	for _, bb := range benchmarks {
		b.Run(bb.name, func(b *testing.B) {
			b.ReportAllocs()

			for n := 0; n < b.N; n++ {
				q := bb.q()

				search(b, q, bb.wantFiles)
			}
		})
	}
}

func TestRawQuerySearch(t *testing.T) {
	ss := newShardedSearcher(1)

	var nextShardNum int
	addShard := func(repo string, rawConfig map[string]string, docs ...index.Document) {
		r := &zoekt.Repository{Name: repo}
		r.RawConfig = rawConfig
		b := shardtest.Builder(t, r, docs...)
		shard := shardtest.Searcher(t, b)
		ss.replace(map[string]zoekt.Searcher{fmt.Sprintf("key-%d", nextShardNum): shard})
		nextShardNum++
	}
	addShard("public", map[string]string{"public": "1"}, index.Document{Name: "f1", Content: []byte("foo bar bas")})
	addShard("private_archived", map[string]string{"archived": "1"}, index.Document{Name: "f2", Content: []byte("foo bas")})
	addShard("public_fork", map[string]string{"public": "1", "fork": "1"}, index.Document{Name: "f3", Content: []byte("foo bar")})

	cases := []struct {
		pattern   string
		flags     query.RawConfig
		wantRepos []string
		wantFiles int
	}{
		{
			pattern:   "bas",
			flags:     query.RcOnlyPublic,
			wantRepos: []string{"public"},
			wantFiles: 1,
		},
		{
			pattern:   "foo",
			flags:     query.RcOnlyPublic,
			wantRepos: []string{"public", "public_fork"},
			wantFiles: 2,
		},
		{
			pattern:   "foo",
			flags:     query.RcOnlyPublic | query.RcNoForks,
			wantRepos: []string{"public"},
			wantFiles: 1,
		},
		{
			pattern:   "bar",
			flags:     query.RcOnlyForks,
			wantRepos: []string{"public_fork"},
			wantFiles: 1,
		},
		{
			pattern:   "bas",
			flags:     query.RcNoArchived,
			wantRepos: []string{"public"},
			wantFiles: 1,
		},
		{
			pattern:   "foo",
			flags:     query.RcNoForks,
			wantRepos: []string{"public", "private_archived"},
			wantFiles: 2,
		},
		{
			pattern:   "bas",
			flags:     query.RcOnlyArchived,
			wantRepos: []string{"private_archived"},
			wantFiles: 1,
		},
		{
			pattern:   "foo",
			flags:     query.RcOnlyPrivate,
			wantRepos: []string{"private_archived"},
			wantFiles: 1,
		},
		{
			pattern:   "foo",
			flags:     query.RcOnlyPrivate | query.RcNoArchived,
			wantRepos: []string{},
			wantFiles: 0,
		},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("pattern:%s", c.pattern), func(t *testing.T) {
			q := query.NewAnd(&query.Substring{Pattern: c.pattern}, c.flags)

			sr, err := ss.Search(context.Background(), q, &zoekt.SearchOptions{})
			if err != nil {
				t.Fatal(err)
			}

			if got := len(sr.Files); got != c.wantFiles {
				t.Fatalf("wanted %d, got %d", c.wantFiles, got)
			}

			if c.wantFiles == 0 {
				return
			}

			gotRepos := make([]string, 0, len(sr.RepoURLs))
			for k := range sr.RepoURLs {
				gotRepos = append(gotRepos, k)
			}
			sort.Strings(gotRepos)
			sort.Strings(c.wantRepos)
			if d := cmp.Diff(c.wantRepos, gotRepos); d != "" {
				t.Fatalf("(-want, +got):\n%s", d)
			}
		})
	}
}

func TestPrioritySlice(t *testing.T) {
	p := &prioritySlice{}
	for step, oper := range []struct {
		isAppend    bool
		value       float64
		expectedMax float64
	}{
		{true, 1, 1},
		{true, 3, 3},
		{true, 2, 3},
		{false, 1, 3},
		{false, 3, 2},
		{false, 2, math.Inf(-1)},
	} {
		if oper.isAppend {
			p.append(oper.value)
		} else {
			p.remove(oper.value)
		}
		max := p.max()
		if max != oper.expectedMax {
			t.Errorf("%d: got %f, want %f", step, max, oper.expectedMax)
		}
	}
}

// prioritySearcher is a shard with one repository of the given priority.
type prioritySearcher struct {
	priority float64
}

func (s *prioritySearcher) repo() zoekt.Repository {
	return zoekt.Repository{
		ID:        uint32(s.priority),
		Name:      fmt.Sprintf("repo%v", s.priority),
		RawConfig: map[string]string{"priority": strconv.FormatFloat(s.priority, 'f', -1, 64)},
	}
}

func (s *prioritySearcher) Search(context.Context, query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
	r := s.repo()
	return &zoekt.SearchResult{
		Files: []zoekt.FileMatch{{
			FileName:           "f",
			Repository:         r.Name,
			RepositoryID:       r.ID,
			RepositoryPriority: s.priority,
		}},
		Stats:    zoekt.Stats{MatchCount: 1},
		RepoURLs: map[string]string{r.Name: ""},
	}, nil
}

func (s *prioritySearcher) List(context.Context, query.Q, *zoekt.ListOptions) (*zoekt.RepoList, error) {
	return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{{Repository: s.repo()}}}, nil
}

func (s *prioritySearcher) Close()         {}
func (s *prioritySearcher) String() string { return fmt.Sprintf("prioritySearcher(%v)", s.priority) }

// MaxPendingPriority promises that no later result has a higher priority, so
// shards that have not been handed to a worker yet are pending too.
func TestStreamSearchMaxPendingPriorityCoversUnsearchedShards(t *testing.T) {
	// With one worker at most two shards are in flight. While a slow client
	// receives a result, the worker finishes both and more shards wait.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	const n = 50
	ss := newShardedSearcher(1)
	shards := map[string]zoekt.Searcher{}
	for i := 1; i <= n; i++ {
		shards[fmt.Sprintf("shard%d", i)] = &prioritySearcher{priority: float64(i)}
	}
	ss.replace(shards)
	ss.markReady()

	for run := range 20 {
		var events []zoekt.Progress
		err := ss.StreamSearch(context.Background(), &query.Const{Value: true}, &zoekt.SearchOptions{}, zoekt.SenderFunc(func(sr *zoekt.SearchResult) {
			if len(sr.Files) > 0 {
				time.Sleep(100 * time.Microsecond)
			}
			events = append(events, sr.Progress)
		}))
		if err != nil {
			t.Fatal(err)
		}
		for i, e := range events {
			for _, later := range events[i+1:] {
				if later.Priority > e.MaxPendingPriority {
					t.Fatalf("run %d: event %d has MaxPendingPriority %v, but a later event has priority %v", run, i, e.MaxPendingPriority, later.Priority)
				}
			}
		}
	}
}

func TestSendByRepository(t *testing.T) {
	wantStats := zoekt.Stats{}
	wantStats.ShardsScanned = 1

	// n1, n2, n3 are the number of file matches for each of the 3 repositories in this
	// test.
	f := func(n1, n2, n3 uint8) bool {
		sr := createMockSearchResult(n1, n2, n3, wantStats)

		mock := &mockSender{}
		sendByRepository(sr, &zoekt.SearchOptions{}, mock)

		if diff := cmp.Diff(wantStats, mock.stats); diff != "" {
			t.Logf("-want,+got\n%s", diff)
			return false
		}

		nonZero := 0
		for _, l := range []uint8{n1, n2, n3} {
			if l > 0 {
				nonZero++
			}
		}
		if l := len(mock.files); l != nonZero {
			t.Logf("wanted results from %d repositores, got %d", nonZero, l)
			return false
		}

		gotTotal := 0
		for _, fs := range mock.files {
			gotTotal += len(fs)
		}
		wantTotal := int(n1) + int(n2) + int(n3)
		if gotTotal != wantTotal {
			t.Logf("wanted %d file matches, got %d", wantTotal, gotTotal)
			return false
		}

		for _, fs := range mock.files {
			if len(fs) == 0 {
				t.Logf("got search result with 0 file matches after split")
				return false
			}
		}
		return true
	}

	if err := quick.Check(f, nil); err != nil {
		t.Error(err)
	}
}

// Repositories indexed without an ID all have RepositoryID 0. A compound
// shard of them must still send each repository's URLs with its files.
func TestSendByRepositoryWithoutIDs(t *testing.T) {
	sr := &zoekt.SearchResult{
		Files: []zoekt.FileMatch{
			{Repository: "r1", FileName: "a", RepositoryPriority: 2},
			{Repository: "r2", FileName: "b", RepositoryPriority: 1},
		},
		RepoURLs:      map[string]string{"r1": "https://r1/{{.Path}}", "r2": "https://r2/{{.Path}}"},
		LineFragments: map[string]string{"r1": "#r1-{{.LineNumber}}", "r2": "#r2-{{.LineNumber}}"},
	}

	var sent []*zoekt.SearchResult
	sendByRepository(sr, &zoekt.SearchOptions{}, zoekt.SenderFunc(func(r *zoekt.SearchResult) {
		sent = append(sent, r)
	}))

	if len(sent) != 2 {
		t.Fatalf("got %d batches, want one per repository", len(sent))
	}
	for _, r := range sent {
		if len(r.Files) != 1 {
			t.Fatalf("got a batch with %d files, want 1", len(r.Files))
		}
		if got, want := r.Priority, r.Files[0].RepositoryPriority; got != want {
			t.Errorf("%s: batch priority %v, want %v", r.Files[0].Repository, got, want)
		}
		for _, f := range r.Files {
			if got, want := r.RepoURLs[f.Repository], sr.RepoURLs[f.Repository]; got != want {
				t.Errorf("%s: RepoURLs has %q, want %q", f.Repository, got, want)
			}
			if got, want := r.LineFragments[f.Repository], sr.LineFragments[f.Repository]; got != want {
				t.Errorf("%s: LineFragments has %q, want %q", f.Repository, got, want)
			}
		}
	}
}

type mockSender struct {
	stats zoekt.Stats
	files [][]zoekt.FileMatch
}

func (s *mockSender) Send(sr *zoekt.SearchResult) {
	s.stats.Add(sr.Stats)
	if len(sr.Files) == 0 {
		return
	}
	s.files = append(s.files, sr.Files)
}

func createMockSearchResult(n1, n2, n3 uint8, stats zoekt.Stats) *zoekt.SearchResult {
	sr := &zoekt.SearchResult{RepoURLs: make(map[string]string)}
	for i, n := range []uint8{n1, n2, n3} {
		if n == 0 {
			continue
		}
		tmp := mkSearchResult(int(n), uint32(i))
		sr.Files = append(sr.Files, tmp.Files...)
		for k := range tmp.RepoURLs {
			sr.RepoURLs[k] = ""
		}
	}
	sr.Stats = stats
	return sr
}

func mkSearchResult(n int, repoID uint32) *zoekt.SearchResult {
	if n == 0 {
		return &zoekt.SearchResult{}
	}
	fm := make([]zoekt.FileMatch, 0, n)
	for range n {
		fm = append(fm, zoekt.FileMatch{Repository: fmt.Sprintf("repo%d", repoID), RepositoryID: repoID})
	}

	return &zoekt.SearchResult{Files: fm, RepoURLs: map[string]string{fmt.Sprintf("repo%d", repoID): ""}}
}

func TestFileBasedSearch(t *testing.T) {
	cases := []struct {
		name              string
		testShardedSearch func(t *testing.T, q query.Q, ib *index.ShardBuilder, useDocumentRanks bool) []zoekt.FileMatch
	}{
		{"Search", testShardedSearch},
		{"StreamSearch", testShardedStreamSearch},
	}

	c1 := []byte("I love bananas without skin")
	// -----------0123456789012345678901234567890123456789
	c2 := []byte("In Dutch, ananas means pineapple")
	// -----------0123456789012345678901234567890123456789
	b := shardtest.Builder(t, nil,
		index.Document{Name: "f1", Content: c1},
		index.Document{Name: "f2", Content: c2},
	)

	for _, tt := range cases {
		for _, useDocumentRanks := range []bool{false, true} {
			t.Run(tt.name, func(t *testing.T) {
				matches := tt.testShardedSearch(t, &query.Substring{
					CaseSensitive: false,
					Pattern:       "ananas",
				}, b, useDocumentRanks)

				if len(matches) != 2 {
					t.Fatalf("got %v, want 2 matches", matches)
				}
				if matches[0].FileName != "f2" || matches[1].FileName != "f1" {
					t.Fatalf("got %v, want matches {f1,f2}", matches)
				}
				if matches[0].LineMatches[0].LineFragments[0].Offset != 10 || matches[1].LineMatches[0].LineFragments[0].Offset != 8 {
					t.Fatalf("got %#v, want offsets 10,8", matches)
				}
			})
		}
	}
}

func TestWordBoundaryRanking(t *testing.T) {
	cases := []struct {
		name              string
		testShardedSearch func(t *testing.T, q query.Q, ib *index.ShardBuilder, useDocumentRanks bool) []zoekt.FileMatch
	}{
		{"Search", testShardedSearch},
		{"StreamSearch", testShardedStreamSearch},
	}

	b := shardtest.Builder(t, nil,
		index.Document{Name: "f1", Content: []byte("xbytex xbytex")},
		index.Document{Name: "f2", Content: []byte("xbytex\nbytex\nbyte bla")},
		// -----------------------------------------0123456 789012 34567890
		index.Document{Name: "f3", Content: []byte("xbytex ybytex")})

	for _, tt := range cases {
		for _, useDocumentRanks := range []bool{false, true} {
			t.Run(tt.name, func(t *testing.T) {
				files := tt.testShardedSearch(t, &query.Substring{Pattern: "byte"}, b, useDocumentRanks)

				if len(files) != 3 {
					t.Fatalf("got %#v, want 3 files", files)
				}

				file0 := files[0]
				if file0.FileName != "f2" || len(file0.LineMatches) != 3 {
					t.Fatalf("got file %s, num matches %d (%#v), want 3 matches in file f2", file0.FileName, len(file0.LineMatches), file0)
				}

				if file0.LineMatches[0].LineFragments[0].Offset != 13 {
					t.Fatalf("got first match %#v, want full word match", files[0].LineMatches[0])
				}
				if file0.LineMatches[1].LineFragments[0].Offset != 7 {
					t.Fatalf("got second match %#v, want partial word match", files[0].LineMatches[1])
				}
			})
		}
	}
}

func TestAtomCountScore(t *testing.T) {
	cases := []struct {
		name              string
		testShardedSearch func(t *testing.T, q query.Q, ib *index.ShardBuilder, useDocumentRanks bool) []zoekt.FileMatch
	}{
		{"Search", testShardedSearch},
		{"StreamSearch", testShardedStreamSearch},
	}

	b := shardtest.Builder(t,
		&zoekt.Repository{
			Branches: []zoekt.RepositoryBranch{
				{Name: "branches", Version: "v1"},
				{Name: "needle", Version: "v2"},
			},
		},
		index.Document{Name: "f1", Content: []byte("needle the bla"), Branches: []string{"branches"}},
		index.Document{Name: "needle-file-branch", Content: []byte("needle content"), Branches: []string{"needle"}},
		index.Document{Name: "needle-file", Content: []byte("needle content"), Branches: []string{"branches"}})

	for _, tt := range cases {
		for _, useDocumentRanks := range []bool{false, true} {
			t.Run(tt.name, func(t *testing.T) {
				files := tt.testShardedSearch(t,
					query.NewOr(
						&query.Substring{Pattern: "needle"},
						&query.Substring{Pattern: "needle", FileName: true},
						&query.Branch{Pattern: "needle"},
					), b, useDocumentRanks)
				var got []string
				for _, f := range files {
					got = append(got, f.FileName)
				}
				want := []string{"needle-file-branch", "needle-file", "f1"}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("got %v, want %v", got, want)
				}
			})
		}
	}
}

func TestUseBM25Scoring(t *testing.T) {
	b := shardtest.Builder(t,
		&zoekt.Repository{},
		index.Document{Name: "f1", Content: []byte("one two two three")},
		index.Document{Name: "f2", Content: []byte("one two one two")},
		index.Document{Name: "f3", Content: []byte("one three three three")})

	ss := newShardedSearcher(1)
	searcher := shardtest.Searcher(t, b)
	ss.replace(map[string]zoekt.Searcher{"r1": searcher})

	q := query.NewOr(
		&query.Substring{Pattern: "one"},
		&query.Substring{Pattern: "three"})

	opts := zoekt.SearchOptions{
		UseBM25Scoring: true,
	}

	results, err := ss.Search(context.Background(), q, &opts)
	if err != nil {
		t.Fatal(err)
	}

	var got []string
	for _, f := range results.Files {
		got = append(got, f.FileName)
	}

	want := []string{"f3", "f1", "f2"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func testShardedStreamSearch(t *testing.T, q query.Q, ib *index.ShardBuilder, useDocumentRanks bool) []zoekt.FileMatch {
	ss := newShardedSearcher(1)
	searcher := shardtest.Searcher(t, ib)
	ss.replace(map[string]zoekt.Searcher{"r1": searcher})

	var files []zoekt.FileMatch
	sender := zoekt.SenderFunc(func(result *zoekt.SearchResult) {
		files = append(files, result.Files...)
	})

	opts := zoekt.SearchOptions{}
	if useDocumentRanks {
		opts.FlushWallTime = 10 * time.Millisecond
	}
	if err := ss.StreamSearch(context.Background(), q, &opts, sender); err != nil {
		t.Fatal(err)
	}
	return files
}

func TestStreamSearchTimeToFirstResultMetric(t *testing.T) {
	b := shardtest.Builder(t,
		&zoekt.Repository{},
		index.Document{Name: "file", Content: []byte("needle")})

	sampleCount := func() uint64 {
		m := &dto.Metric{}
		if err := metricSearchTimeToFirstResult.Write(m); err != nil {
			t.Fatal(err)
		}
		return m.GetHistogram().GetSampleCount()
	}

	before := sampleCount()
	files := testShardedStreamSearch(t, &query.Substring{Pattern: "needle"}, b, false)
	if len(files) != 1 {
		t.Fatalf("got %d files, want 1", len(files))
	}
	if got := sampleCount(); got != before+1 {
		t.Fatalf("sample count after matching search is %d, want %d", got, before+1)
	}

	testShardedStreamSearch(t, &query.Substring{Pattern: "missing"}, b, false)
	if got := sampleCount(); got != before+2 {
		t.Fatalf("sample count after search without matches is %d, want %d", got, before+2)
	}

	testShardedStreamSearch(t, &query.Substring{Pattern: "needle"}, b, true)
	if got := sampleCount(); got != before+3 {
		t.Fatalf("sample count after buffered search is %d, want %d", got, before+3)
	}
}

func testShardedSearch(t *testing.T, q query.Q, ib *index.ShardBuilder, useDocumentRanks bool) []zoekt.FileMatch {
	ss := newShardedSearcher(1)
	searcher := shardtest.Searcher(t, ib)
	ss.replace(map[string]zoekt.Searcher{"r1": searcher})

	opts := zoekt.SearchOptions{}
	if useDocumentRanks {
		opts.FlushWallTime = 50 * time.Millisecond
	}
	sres, _ := ss.Search(context.Background(), q, &opts)
	return sres.Files
}

// Ensure we work on empty shard directories.
func TestNewDirectorySearcher_empty(t *testing.T) {
	ctx := context.Background()

	test := func(t *testing.T, ss zoekt.Streamer) {
		res, err := ss.Search(ctx, &query.Const{Value: true}, nil)
		if err != nil {
			t.Fatal("Search non-nil error", err)
		}

		if diff := cmp.Diff(&zoekt.SearchResult{}, res, cmpopts.IgnoreFields(zoekt.Stats{}, "Duration", "Wait"), cmpopts.EquateEmpty()); diff != "" {
			t.Fatalf("Search had non empty results (-want, +got):\n%s", diff)
		}

		rl, err := ss.List(ctx, &query.Const{Value: true}, nil)
		if err != nil {
			t.Fatal("List non-nil error", err)
		}
		if diff := cmp.Diff(&zoekt.RepoList{}, rl, cmpopts.EquateEmpty()); diff != "" {
			t.Fatalf("List had non empty results (-want, +got):\n%s", diff)
		}
	}

	dir := t.TempDir()
	t.Run("blocking", func(t *testing.T) {
		ss, err := NewDirectorySearcher(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(ss.Close)

		// We expect crashes to be empty as soon as NewDirectorySearcher returns
		// so we can validate straight away.
		test(t, ss)
	})

	t.Run("fast", func(t *testing.T) {
		ss, err := NewDirectorySearcherFast(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(ss.Close)

		// Wait for scanning of directory to be done. We should be returning
		// non-zero crashes until then.
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			res, err := ss.Search(ctx, &query.Const{Value: true}, nil)
			require.NoError(c, err)
			assert.Zero(c, res.Crashes)
		}, 10*time.Second, 10*time.Millisecond)

		test(t, ss)
	})
}

func TestDirectorySearcherOptionsIndexFileOpener(t *testing.T) {
	dir := t.TempDir()
	writeShard := func(name string, repositoryID uint32) {
		t.Helper()
		builder := shardtest.Builder(t, &zoekt.Repository{
			ID:   repositoryID,
			Name: name,
		}, index.Document{
			Name:    "file.txt",
			Content: []byte("content"),
		})
		var contents bytes.Buffer
		if err := builder.Write(&contents); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(
			filepath.Join(dir, name+".zoekt"),
			contents.Bytes(),
			0o600,
		); err != nil {
			t.Fatal(err)
		}
	}

	writeShard("initial", 1)
	var opens atomic.Int32
	searcher, err := NewDirectorySearcherWithOptions(dir, DirectorySearcherOptions{
		IndexFileOpener: func(file *os.File) (index.IndexFile, error) {
			opens.Add(1)
			return index.NewIndexFile(file)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(searcher.Close)
	if got := opens.Load(); got != 1 {
		t.Fatalf("initial shard opens = %d, want 1", got)
	}

	writeShard("added", 2)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(2), opens.Load(), "shard opens after watcher reload")
	}, 10*time.Second, 10*time.Millisecond)
}

// countingSearcher records how many times the sharded searcher dispatched a
// search to the wrapped shard.
type countingSearcher struct {
	zoekt.Searcher
	searches *atomic.Int64
}

func (s *countingSearcher) Search(ctx context.Context, q query.Q, opts *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
	s.searches.Add(1)
	return s.Searcher.Search(ctx, q, opts)
}

// TestSelectRepoSetUsesEveryRepoFilter checks that shard pruning applies every
// repository filter of an And, not only the first one. A broad filter such as
// archived:false placed before a narrow repo id filter must not cause every
// shard to be searched.
func TestSelectRepoSetUsesEveryRepoFilter(t *testing.T) {
	const n = 200
	const target = 42

	shards := make([]*rankedShard, 0, n)
	names := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		name := fmt.Sprintf("repo%03d", i)
		names = append(names, name)
		shards = append(shards, &rankedShard{repos: []*zoekt.Repository{{
			ID:   uint32(i),
			Name: name,
			Metadata: map[string]string{
				"archived":   "false",
				"project_id": strconv.Itoa(i),
			},
		}}})
	}

	sub := &query.Substring{Pattern: "needle"}
	archived := &query.Meta{Field: "archived", Value: regexp.MustCompile("^false$")}
	project := &query.Meta{Field: "project_id", Value: regexp.MustCompile(fmt.Sprintf("^(%d)$", target))}
	repoIDs := query.NewRepoIDs(target)
	repoRegexp := &query.Repo{Regexp: regexp.MustCompile("^repo")}
	allRepos := query.NewRepoSet(names...)
	head := &query.BranchesRepos{List: []query.BranchRepos{{Branch: "HEAD", Repos: roaring.BitmapOf(target)}}}

	cases := []struct {
		name string
		q    query.Q
		want query.Q
	}{{
		name: "meta before repo ids",
		q:    query.NewAnd(sub, archived, repoIDs),
		want: sub,
	}, {
		name: "two meta filters",
		q:    query.NewAnd(archived, project, sub),
		want: sub,
	}, {
		name: "repo regexp before repo ids",
		q:    query.NewAnd(repoRegexp, repoIDs, sub),
		want: sub,
	}, {
		name: "reposet before branches repos",
		q:    query.NewAnd(allRepos, head, sub),
		want: query.NewAnd(&query.Branch{Pattern: "HEAD", Exact: true}, sub),
	}, {
		name: "meta before branches repos",
		q:    query.NewAnd(archived, head, sub),
		want: query.NewAnd(&query.Branch{Pattern: "HEAD", Exact: true}, sub),
	}, {
		name: "repo ids before meta",
		q:    query.NewAnd(repoIDs, archived, sub),
		want: sub,
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, gotQ := selectRepoSet(shards, tc.q)
			if len(got) != 1 || got[0].repos[0].ID != target {
				t.Fatalf("%s: selected %d shards, want only the shard of repo %d", tc.q, len(got), target)
			}
			if gotQ.String() != tc.want.String() {
				t.Fatalf("%s: got query %s, want %s", tc.q, gotQ, tc.want)
			}
		})
	}

	// The same through Search: only the matching shard is searched.
	ss := newShardedSearcher(1)
	var searches atomic.Int64
	doc := index.Document{Name: "f.go", Content: []byte("needle")}
	for i := 1; i <= n; i++ {
		repo := &zoekt.Repository{
			ID:       uint32(i),
			Name:     fmt.Sprintf("repo%03d", i),
			Metadata: map[string]string{"archived": "false"},
		}
		shard := shardtest.Searcher(t, shardtest.Builder(t, repo, doc))
		ss.replace(map[string]zoekt.Searcher{
			fmt.Sprintf("shard%d", i): &countingSearcher{Searcher: shard, searches: &searches},
		})
	}

	res, err := ss.Search(context.Background(), query.NewAnd(sub, archived, repoIDs), &zoekt.SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 1 || res.Files[0].RepositoryID != target {
		t.Fatalf("got %d files, want 1 from repo %d", len(res.Files), target)
	}
	if got := searches.Load(); got != 1 {
		t.Fatalf("searched %d of %d shards, want 1", got, n)
	}
}

// TestSelectRepoSetTopic checks that a topic filter prunes the shards without
// a repository that has the topic, and that it is dropped from the query only
// when every repository of the remaining shards has the topic.
func TestSelectRepoSetTopic(t *testing.T) {
	shardGo := &rankedShard{repos: []*zoekt.Repository{
		{ID: 1, Name: "go", RawConfig: map[string]string{"topics": "go,search"}},
	}}
	shardRust := &rankedShard{repos: []*zoekt.Repository{
		{ID: 2, Name: "rust", RawConfig: map[string]string{"topics": "rust"}},
	}}
	shardMixed := &rankedShard{repos: []*zoekt.Repository{
		{ID: 3, Name: "mixed-go", RawConfig: map[string]string{"topics": "Go"}},
		{ID: 4, Name: "mixed-none"},
	}}
	shards := []*rankedShard{shardGo, shardRust, shardMixed}
	sub := &query.Substring{Pattern: "needle"}

	cases := []struct {
		q          query.Q
		wantShards []*rankedShard
		wantQ      query.Q
	}{{
		q:          query.NewAnd(&query.Topic{Topic: "go"}, sub),
		wantShards: []*rankedShard{shardGo, shardMixed},
		wantQ:      query.NewAnd(&query.Topic{Topic: "go"}, sub),
	}, {
		q:          query.NewAnd(&query.Topic{Topic: "RUST"}, sub),
		wantShards: []*rankedShard{shardRust},
		wantQ:      sub,
	}, {
		q:          query.NewAnd(&query.Topic{Topic: "search"}, sub),
		wantShards: []*rankedShard{shardGo},
		wantQ:      sub,
	}, {
		q:          query.NewAnd(&query.Topic{Topic: "java"}, sub),
		wantShards: nil,
	}}
	for _, tc := range cases {
		got, gotQ := selectRepoSet(append([]*rankedShard(nil), shards...), tc.q)
		if len(got) != len(tc.wantShards) {
			t.Errorf("%s: selected %d shards, want %d", tc.q, len(got), len(tc.wantShards))
			continue
		}
		for i := range got {
			if got[i] != tc.wantShards[i] {
				t.Errorf("%s: shard %d is %s, want %s", tc.q, i, got[i].repos[0].Name, tc.wantShards[i].repos[0].Name)
			}
		}
		if len(got) > 0 && gotQ.String() != tc.wantQ.String() {
			t.Errorf("%s: got query %s, want %s", tc.q, gotQ, tc.wantQ)
		}
	}

	// The same through Search: only the shards with the topic are searched.
	const n = 20
	ss := newShardedSearcher(1)
	var searches atomic.Int64
	doc := index.Document{Name: "f.go", Content: []byte("needle")}
	var want []string
	for i := 1; i <= n; i++ {
		repo := &zoekt.Repository{ID: uint32(i), Name: fmt.Sprintf("repo%03d", i)}
		if i%4 == 0 {
			repo.RawConfig = map[string]string{"topics": "infra,go"}
			want = append(want, repo.Name)
		}
		shard := shardtest.Searcher(t, shardtest.Builder(t, repo, doc))
		ss.replace(map[string]zoekt.Searcher{
			fmt.Sprintf("shard%d", i): &countingSearcher{Searcher: shard, searches: &searches},
		})
	}

	q, err := query.Parse("topic:go needle")
	if err != nil {
		t.Fatal(err)
	}
	res, err := ss.Search(context.Background(), q, &zoekt.SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range res.Files {
		got = append(got, f.Repository)
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got repos %v, want %v", got, want)
	}
	if got := searches.Load(); got != int64(len(want)) {
		t.Fatalf("searched %d of %d shards, want %d", got, n, len(want))
	}
}
