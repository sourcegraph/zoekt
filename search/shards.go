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
	"context"
	"fmt"
	"log/slog"
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"
	"unsafe"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.uber.org/atomic"
	"golang.org/x/sync/semaphore"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/index"
	"github.com/sourcegraph/zoekt/internal/logging"
	"github.com/sourcegraph/zoekt/internal/tenant/systemtenant"
	"github.com/sourcegraph/zoekt/internal/trace"
	"github.com/sourcegraph/zoekt/query"
)

var (
	shardRecoveryLogger = sync.OnceValue(func() *slog.Logger {
		return logging.Scoped(slog.Default(), "searchShards")
	})

	metricShardsLoaded = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "zoekt_shards_loaded",
		Help: "The number of shards currently loaded",
	})
	metricShardsLoadedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "zoekt_shards_loaded_total",
		Help: "The total number of shards loaded",
	})
	metricShardsLoadFailedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "zoekt_shards_load_failed_total",
		Help: "The total number of shard loads that failed",
	})

	metricSearchRunning = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "zoekt_search_running",
		Help: "The number of concurrent search requests running",
	})
	metricSearchShardRunning = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "zoekt_search_shard_running",
		Help: "The number of concurrent search requests in a shard running",
	})
	metricSearchFailedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "zoekt_search_failed_total",
		Help: "The total number of search requests that failed",
	})
	metricSearchDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "zoekt_search_duration_seconds",
		Help:    "The duration a search request took in seconds",
		Buckets: prometheus.DefBuckets, // DefBuckets good for service timings
	})

	// A Counter per Stat. Name should match field in zoekt.Stats.
	metricSearchContentBytesLoadedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "zoekt_search_content_loaded_bytes_total",
		Help: "Total amount of I/O for reading contents",
	})
	metricSearchIndexBytesLoadedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "zoekt_search_index_loaded_bytes_total",
		Help: "Total amount of I/O for reading from index",
	})
	metricSearchCrashesTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "zoekt_search_crashes_total",
		Help: "Total number of search shards that had a crash",
	})
	metricSearchFileCountTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "zoekt_search_file_count_total",
		Help: "Total number of files containing a match",
	})
	metricSearchShardFilesConsideredTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "zoekt_search_shard_files_considered_total",
		Help: "Total number of files in shards that we considered",
	})
	metricSearchFilesConsideredTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "zoekt_search_files_considered_total",
		Help: "Total files that we evaluated. Equivalent to files for which all atom matches (including negations) evaluated to true",
	})
	metricSearchFilesLoadedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "zoekt_search_files_loaded_total",
		Help: "Total files for which we loaded file content to verify substring matches",
	})
	metricSearchFilesSkippedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "zoekt_search_files_skipped_total",
		Help: "Total candidate files whose contents weren't examined because a search limit was reached or the search context was canceled",
	})
	metricSearchFilesSkippedDueToCancellationTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "zoekt_search_files_skipped_due_to_cancellation_total",
		Help: "Total files skipped because a context cancellation was observed while searching a shard",
	})
	metricSearchShardsSkippedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "zoekt_search_shards_skipped_total",
		Help: "Total shards that we did not process because a query was canceled",
	})
	metricSearchMatchCountTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "zoekt_search_match_count_total",
		Help: "Total number of non-overlapping matches",
	})
	metricSearchNgramMatchesTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "zoekt_search_ngram_matches_total",
		Help: "Total number of candidate matches as a result of searching ngrams",
	})
	metricSearchNgramLookupsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "zoekt_search_ngram_lookups_total",
		Help: "Total number of times we accessed an ngram in the index",
	})
	metricSearchRegexpsConsideredTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "zoekt_search_regexps_considered_total",
		Help: "Total number of times regexp was called on files that we evaluated",
	})

	metricListRunning = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "zoekt_list_running",
		Help: "The number of concurrent list requests running",
	})
	metricListShardRunning = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "zoekt_list_shard_running",
		Help: "The number of concurrent list requests in a shard running",
	})
	metricShardsBatchReplaceDurationSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "zoekt_shards_batch_replace_duration_seconds",
		Help:    "The time it takes to replace a batch of Searchers.",
		Buckets: []float64{0.01, 0.02, 0.05, 0.1, 0.2, 0.5, 1, 2, 5, 10, 30},
	})
	metricListAllRepos = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "zoekt_list_all_stats_repos",
		Help: "The last List(true) value for RepoStats.Repos. Repos is used for aggregrating the number of repositories.",
	})
	metricListAllShards = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "zoekt_list_all_stats_shards",
		Help: "The last List(true) value for RepoStats.Shards. Shards is the total number of search shards.",
	})
	metricListAllDocuments = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "zoekt_list_all_stats_documents",
		Help: "The last List(true) value for RepoStats.Documents. Documents holds the number of documents or files.",
	})
	metricListAllIndexBytes = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "zoekt_list_all_stats_index_bytes",
		Help: "The last List(true) value for RepoStats.IndexBytes. IndexBytes is the amount of RAM used for index overhead.",
	})
	metricListAllContentBytes = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "zoekt_list_all_stats_content_bytes",
		Help: "The last List(true) value for RepoStats.ContentBytes. ContentBytes is the amount of RAM used for raw content.",
	})
	metricListAllNewLinesCount = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "zoekt_list_all_stats_new_lines_count",
		Help: "The last List(true) value for RepoStats.NewLinesCount.",
	})
	metricListAllDefaultBranchNewLinesCount = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "zoekt_list_all_stats_default_branch_new_lines_count",
		Help: "The last List(true) value for RepoStats.DefaultBranchNewLinesCount.",
	})
	metricListAllOtherBranchesNewLinesCount = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "zoekt_list_all_stats_other_branches_new_lines_count",
		Help: "The last List(true) value for RepoStats.OtherBranchesNewLinesCount.",
	})
)

type rankedShard struct {
	zoekt.Searcher

	priority float64 // maximum priority across all repos in the shard

	// We have out of band ranking on compound shards which can change even if
	// the shard file does not. So we compute a rank in getShards. We store
	// repos here to avoid the cost of List in the search request path.
	//
	// repos is nil only if that call failed.
	repos []*zoekt.Repository
}

// loaded stores the state we compute when updating the state of shards from
// disk.
type loaded struct {
	// shards is the currently loaded shards sorted by decreasing rank and
	// should not be mutated.
	shards []*rankedShard

	// ready is true if sharded searcher has finished loading all initial
	// shards on startup.
	ready bool
}

type shardedSearcher struct {
	// Limit the number of parallel queries. Since searching is
	// CPU bound, we can't do better than #CPU queries in
	// parallel.  If we do so, we just create more memory
	// pressure.
	sched scheduler

	// healthCheck admits searches marked with WithHealthCheck, one at a time,
	// instead of sched.
	healthCheck *semaphore.Weighted

	// queueWait bounds how long a search waits for the scheduler before it is
	// rejected with zoekt.ErrOverloaded. Zero means only MaxWallTime bounds it.
	queueWait time.Duration

	mu     sync.Mutex // protects writes to shards
	shards map[string]*rankedShard

	ready           atomic.Bool
	ranked          atomic.Value
	shardRepairs    *shardRepairQueue
	indexFileOpener IndexFileOpener
}

func newShardedSearcher(n int64) *shardedSearcher {
	return &shardedSearcher{
		shards:      make(map[string]*rankedShard),
		sched:       newScheduler(n),
		healthCheck: semaphore.NewWeighted(1),
		queueWait:   schedQueueWait,
	}
}

type healthCheckKey struct{}

// WithHealthCheck marks ctx as belonging to a health check. Search and
// StreamSearch calls made with the returned context skip the search scheduler,
// so they answer even when every search slot is taken. They still search the
// loaded shards, but only one runs at a time. Only use it for cheap queries,
// like the one zoekt-webserver's /healthz runs.
func WithHealthCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, healthCheckKey{}, true)
}

// acquire admits a search to the scheduler, rejecting it with
// zoekt.ErrOverloaded if it is not admitted in time, see
// withAdmissionDeadline. Health checks bypass the scheduler and are never
// shed, see WithHealthCheck.
func (ss *shardedSearcher) acquire(ctx context.Context, opts *zoekt.SearchOptions) (*process, error) {
	if ctx.Value(healthCheckKey{}) == nil {
		ctx, cancel := withAdmissionDeadline(ctx, ss.queueWait)
		defer cancel()
		return ss.sched.Acquire(ctx, schedulingClass(opts))
	}
	if err := ss.healthCheck.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	return &process{releaseFunc: func() { ss.healthCheck.Release(1) }}, nil
}

// IndexFileOpener constructs an index file and takes ownership of f. A
// directory searcher may call the opener concurrently for different shards.
type IndexFileOpener func(f *os.File) (index.IndexFile, error)

// DirectorySearcherOptions configures how a directory searcher loads shards.
type DirectorySearcherOptions struct {
	// IndexFileOpener defaults to index.NewIndexFile.
	IndexFileOpener IndexFileOpener
}

func (o DirectorySearcherOptions) indexFileOpener() IndexFileOpener {
	if o.IndexFileOpener != nil {
		return o.IndexFileOpener
	}
	return index.NewIndexFile
}

// NewDirectorySearcher returns a searcher instance that loads all
// shards corresponding to a glob into memory.
func NewDirectorySearcher(dir string) (zoekt.Streamer, error) {
	return NewDirectorySearcherWithOptions(dir, DirectorySearcherOptions{})
}

// NewDirectorySearcherWithOptions is like NewDirectorySearcher, with control
// over how shard files are opened.
func NewDirectorySearcherWithOptions(
	dir string,
	opts DirectorySearcherOptions,
) (zoekt.Streamer, error) {
	return newDirectorySearcher(dir, true, opts)
}

// ReadySearcher is a Streamer that reports whether its initial load is
// complete.
type ReadySearcher interface {
	zoekt.Streamer
	Ready() bool
}

// NewDirectorySearcherFast is like NewDirectorySearcher, but does not block
// on the initial loading of shards.
//
// This exists since in the case of zoekt-webserver we are happy with having
// partial availability since that is better than no availability on large
// instances.
func NewDirectorySearcherFast(dir string) (ReadySearcher, error) {
	return NewDirectorySearcherFastWithOptions(dir, DirectorySearcherOptions{})
}

// NewDirectorySearcherFastWithOptions is like NewDirectorySearcherFast, with
// control over how shard files are opened.
func NewDirectorySearcherFastWithOptions(
	dir string,
	opts DirectorySearcherOptions,
) (ReadySearcher, error) {
	return newDirectorySearcher(dir, false, opts)
}

func newDirectorySearcher(
	dir string,
	waitUntilReady bool,
	opts DirectorySearcherOptions,
) (ReadySearcher, error) {
	ss := newShardedSearcher(int64(runtime.GOMAXPROCS(0)))
	// Only directory keys are paths. ManagedSearcher owns its shards and
	// accepts arbitrary keys, so it must never reopen them from disk.
	ss.indexFileOpener = opts.indexFileOpener()
	ss.shardRepairs = newShardRepairQueue(ss.reloadShardByKey)
	tl := &loader{
		ss:              ss,
		indexFileOpener: ss.indexFileOpener,
	}
	dw, err := newDirectoryWatcher(dir, tl)
	if err != nil {
		return nil, err
	}

	if waitUntilReady {
		if err := dw.WaitUntilReady(); err != nil {
			return nil, err
		}
	}

	ds := &directorySearcher{
		Streamer:         ss,
		directoryWatcher: dw,
	}

	return &readySearcher{
		Streamer: &typeRepoSearcher{Streamer: ds},
		ready:    ss,
	}, nil
}

type readySearcher struct {
	zoekt.Streamer
	ready *shardedSearcher
}

func (s *readySearcher) Ready() bool {
	return s.ready.Ready()
}

type directorySearcher struct {
	zoekt.Streamer

	directoryWatcher *DirectoryWatcher
}

func (s *directorySearcher) Close() {
	// We need to Stop directoryWatcher first since it calls load/unload on
	// Searcher.
	s.directoryWatcher.Stop()
	s.Streamer.Close()
}

type loader struct {
	ss              *shardedSearcher
	indexFileOpener IndexFileOpener
}

func (tl *loader) load(keys ...string) {
	// This is called with all keys on startup, so once this function has
	// finished running shardedSearcher will be ready.
	defer tl.ss.markReady()

	if len(keys) == 0 {
		// If there's nothing to load, we exit early here, but we want to mark
		// ourselves as ready.
		return
	}

	var (
		mu           sync.Mutex     // synchronizes writes to the shards map
		wg           sync.WaitGroup // used to wait for all shards to load
		sem          = semaphore.NewWeighted(int64(runtime.GOMAXPROCS(0)))
		loadedShards = make(map[string]zoekt.Searcher)
	)

	publishLoaded := func() {
		mu.Lock()
		chunk := loadedShards
		loadedShards = make(map[string]zoekt.Searcher)
		mu.Unlock()
		tl.ss.replace(chunk)
	}

	slog.Info("loading shards", "count", len(keys), "shards", humanTruncateList(keys, 5))

	lastProgress := time.Now()
	for i, key := range keys {
		// If taking a while to start-up occasionally give a progress message
		if time.Since(lastProgress) > 5*time.Second {
			slog.Info("still loading shards", "count", len(keys)-i)
			lastProgress = time.Now()

			publishLoaded()
		}

		_ = sem.Acquire(context.Background(), 1)
		wg.Add(1)

		go func(key string) {
			defer sem.Release(1)
			defer wg.Done()

			shard, err := loadShard(key, tl.indexFileOpener)
			if err != nil {
				metricShardsLoadFailedTotal.Inc()
				slog.Error("failed to reload shard", "shard", key, "error", err)
				return
			}
			metricShardsLoadedTotal.Inc()

			mu.Lock()
			loadedShards[key] = shard
			mu.Unlock()
		}(key)
	}

	wg.Wait()

	publishLoaded()
}

func (tl *loader) drop(keys ...string) {
	shards := make(map[string]zoekt.Searcher, len(keys))
	for _, key := range keys {
		shards[key] = nil
	}
	tl.ss.replace(shards)
}

func (ss *shardedSearcher) String() string {
	return "shardedSearcher"
}

// Close closes references to open files. It may be called only once.
func (ss *shardedSearcher) Close() {
	ss.mu.Lock()
	shards := make(map[string]zoekt.Searcher, len(ss.shards))
	for k := range ss.shards {
		shards[k] = nil
	}
	ss.mu.Unlock()

	ss.replace(shards)
}

const (
	// Wait until direct misses have paid for building a membership filter.
	branchesReposMinimumMissProbes uint64 = 16 << 10

	// An adaptive selector near the end of shard selection cannot repay its
	// setup cost.
	branchesReposMinimumRemainingShards = 16

	// The fixed 16 KiB filter avoids allocating a union for each query. Two
	// hashes keep false positives low for the miss-heavy searches that reach the
	// adaptive path.
	branchesReposBloomWords = 2048
	branchesReposBloomBits  = branchesReposBloomWords * 64
	branchesReposBloomMask  = branchesReposBloomBits - 1

	// Keep at least four filter bits per requested ID, so most direct misses
	// can be rejected before scanning the branch bitmaps.
	branchesReposBloomMaxCardinality = branchesReposBloomBits / 4
)

type branchesReposBloom struct {
	bits [branchesReposBloomWords]uint64
}

var branchesReposBlooms = sync.Pool{
	New: func() any { return new(branchesReposBloom) },
}

type branchesReposSelector struct {
	branches    []query.BranchRepos
	cardinality uint64
	preferred   int

	missProbes uint64

	// settled is set once filtering has been enabled or ruled out for the
	// remaining shards.
	settled bool
}

func newBranchesReposSelector(branches []query.BranchRepos, cardinality uint64) *branchesReposSelector {
	return &branchesReposSelector{
		branches:    branches,
		cardinality: cardinality,
		settled:     !branchesReposCanBuildBloom(cardinality),
	}
}

func branchesReposBloomHash(id uint32) uint32 {
	id ^= id >> 16
	id *= 0x7feb352d
	id ^= id >> 15
	id *= 0x846ca68b
	return id ^ id>>16
}

func (b *branchesReposBloom) add(id uint32) {
	first := branchesReposBloomHash(id)
	second := branchesReposBloomHash(id ^ 0x9e3779b9)
	b.bits[(first&branchesReposBloomMask)>>6] |= uint64(1) << (first & 63)
	b.bits[(second&branchesReposBloomMask)>>6] |= uint64(1) << (second & 63)
}

func (b *branchesReposBloom) mayContain(id uint32) bool {
	first := branchesReposBloomHash(id)
	second := branchesReposBloomHash(id ^ 0x9e3779b9)
	return b.bits[(first&branchesReposBloomMask)>>6]&(uint64(1)<<(first&63)) != 0 &&
		b.bits[(second&branchesReposBloomMask)>>6]&(uint64(1)<<(second&63)) != 0
}

func (b *branchesReposBloom) build(branches []query.BranchRepos) {
	for _, branch := range branches {
		branch.Repos.Iterate(func(id uint32) bool {
			b.add(id)
			return true
		})
	}
}

func (s *branchesReposSelector) maybeBuildBloom(remaining []*rankedShard) *branchesReposBloom {
	if s.settled || s.missProbes < branchesReposMinimumMissProbes {
		return nil
	}
	if len(remaining) < branchesReposMinimumRemainingShards {
		s.settled = true
		return nil
	}

	// An unlisted shard skips membership checks during selection. Keep the
	// uncertain remainder on the direct path rather than building a filter.
	remainingRepoShards := 0
	for _, shard := range remaining {
		if shard.repos == nil {
			s.settled = true
			return nil
		}
		if len(shard.repos) > 0 {
			remainingRepoShards++
		}
	}
	if remainingRepoShards < branchesReposMinimumRemainingShards {
		s.settled = true
		return nil
	}

	// Building the filter visits each requested repository ID once. Count one
	// repository per remaining shard, deliberately underestimating compound
	// shards so uncertain scans stay on the direct path.
	futureProbes := uint64(remainingRepoShards) * uint64(len(s.branches))
	if futureProbes <= s.cardinality {
		s.settled = true
		return nil
	}

	bloom := branchesReposBlooms.Get().(*branchesReposBloom)
	bloom.build(s.branches)
	s.settled = true
	return bloom
}

// branchesReposCanBuildBloom reports whether the fixed filter retains at least
// four bits per requested repository ID.
func branchesReposCanBuildBloom(cardinality uint64) bool {
	return cardinality <= branchesReposBloomMaxCardinality
}

// selectBranchesRepos allocates the fixed filter only after observed misses
// justify it.
func selectBranchesRepos(shards []*rankedShard, branches []query.BranchRepos, cardinality uint64, setSize int) ([]*rankedShard, bool) {
	selector := newBranchesReposSelector(branches, cardinality)
	var bloom *branchesReposBloom
	filtered := make([]*rankedShard, 0, setSize)
	filteredAll := true
	for shardIndex, shard := range shards {
		if shard.repos == nil {
			// repos is nil if we failed to List the shard. This shouldn't happen,
			// but if it does we don't know what is in it and must search it without
			// simplifying the query.
			filtered = append(filtered, shard)
			filteredAll = false
			continue
		}

		any, all := false, true
		for _, repo := range shard.repos {
			matched := false
			if bloom == nil || bloom.mayContain(repo.ID) {
				matched = branches[selector.preferred].Repos.Contains(repo.ID)
				if !matched {
					for i, branch := range branches {
						if i == selector.preferred {
							continue
						}
						if branch.Repos.Contains(repo.ID) {
							selector.preferred = i
							matched = true
							break
						}
					}
					if !matched {
						selector.missProbes += uint64(len(branches))
					}
				}
			}
			any = any || matched
			all = all && matched
		}
		if !selector.settled && selector.missProbes >= branchesReposMinimumMissProbes && bloom == nil {
			bloom = selector.maybeBuildBloom(shards[shardIndex+1:])
		}
		if any {
			filtered = append(filtered, shard)
			filteredAll = filteredAll && all
		}
	}
	if bloom != nil {
		clear(bloom.bits[:])
		branchesReposBlooms.Put(bloom)
	}
	return filtered, filteredAll
}

// selectBranchesReposDirect avoids adaptive filter bookkeeping when the fixed
// filter would be saturated.
func selectBranchesReposDirect(shards []*rankedShard, branches []query.BranchRepos, setSize int) ([]*rankedShard, bool) {
	preferred := 0
	filtered := make([]*rankedShard, 0, setSize)
	filteredAll := true
	for _, shard := range shards {
		if shard.repos == nil {
			filtered = append(filtered, shard)
			filteredAll = false
			continue
		}

		any, all := false, true
		for _, repo := range shard.repos {
			matched := branches[preferred].Repos.Contains(repo.ID)
			if !matched {
				for i, branch := range branches {
					if i != preferred && branch.Repos.Contains(repo.ID) {
						preferred = i
						matched = true
						break
					}
				}
			}
			any = any || matched
			all = all && matched
		}
		if any {
			filtered = append(filtered, shard)
			filteredAll = filteredAll && all
		}
	}
	return filtered, filteredAll
}

func selectRepoSet(shards []*rankedShard, q query.Q) ([]*rankedShard, query.Q) {
	and, ok := q.(*query.And)
	if ok {
		return doSelectRepoSet(shards, and)
	}

	// We have queries which look like (reposet ...) and we want to do the same
	// optimizations. To simplify we just always wrap the query in And and then
	// on the return value call Simplify to unwrap. In particular this is
	// important for List calls.
	and = &query.And{Children: []query.Q{q}}
	shards, q = doSelectRepoSet(shards, and)
	return shards, query.Simplify(q)
}

func doSelectRepoSet(shards []*rankedShard, and *query.And) ([]*rankedShard, query.Q) {
	// (and (reposet ...) (q))
	// (and true (q)) with a filtered shards
	// (and false) // noop

	// (and (repobranches ...) (q))
	// (and (repobranches ...) (q))

	// Note: we also support (and (repo ...) (q)) even though sourcegraph does
	// not generate those sorts of queries. This is to support manual testing.

	hasReposForPredicate := func(pred func(repo *zoekt.Repository) bool) func(repos []*zoekt.Repository) (any, all bool) {
		return func(repos []*zoekt.Repository) (any, all bool) {
			any = false
			all = true
			for _, repo := range repos {
				b := pred(repo)
				any = any || b
				all = all && b
			}
			return any, all
		}
	}

	// Every repository filter narrows the shards further, since all children of
	// an And must match. Filters that match every repository of the remaining
	// shards are replaced in a copy of the query.
	var simplified *query.And
	for i, c := range and.Children {
		var setSize int
		var hasRepos func([]*zoekt.Repository) (bool, bool)
		var branchesForSelector []query.BranchRepos
		var branchesCardinality uint64
		switch setQuery := c.(type) {
		case *query.RepoSet:
			setSize = len(setQuery.Set)
			hasRepos = hasReposForPredicate(func(repo *zoekt.Repository) bool {
				return setQuery.Set[repo.Name]
			})
		case *query.RepoIDs:
			setSize = int(setQuery.Repos.GetCardinality())
			hasRepos = hasReposForPredicate(func(repo *zoekt.Repository) bool {
				return setQuery.Repos.Contains(repo.ID)
			})
		case *query.Repo:
			setSize = 0
			hasRepos = hasReposForPredicate(func(repo *zoekt.Repository) bool {
				return setQuery.Regexp.MatchString(repo.Name)
			})
		case *query.BranchesRepos:
			if len(setQuery.List) == 0 {
				hasRepos = hasReposForPredicate(func(*zoekt.Repository) bool { return false })
				break
			}

			var cardinality uint64
			nonEmptyBranches := 0
			onlyBranch := -1
			for branch, br := range setQuery.List {
				branchCardinality := br.Repos.GetCardinality()
				setSize += int(branchCardinality)
				cardinality += branchCardinality
				if branchCardinality != 0 {
					nonEmptyBranches++
					onlyBranch = branch
				}
			}

			if nonEmptyBranches == 1 {
				repos := setQuery.List[onlyBranch].Repos
				hasRepos = hasReposForPredicate(func(repo *zoekt.Repository) bool {
					return repos.Contains(repo.ID)
				})
				break
			}

			branchesForSelector = setQuery.List
			branchesCardinality = cardinality
		case *query.Meta:
			// Meta queries filter repositories based on metadata fields.
			// By checking this at the shard level, we can skip entire shards
			// that don't contain any matching repositories, avoiding expensive
			// I/O operations.
			setSize = 0 // Unknown size, we'll filter based on metadata
			hasRepos = hasReposForPredicate(func(repo *zoekt.Repository) bool {
				if repo.Metadata == nil {
					return false
				}
				v, ok := repo.Metadata[setQuery.Field]
				if !ok {
					return false
				}
				return setQuery.Value.MatchString(v)
			})
		default:
			continue
		}

		// setSize may be larger than the number of shards we have. The size of
		// filtered is bounded by min(len(set), len(shards))
		if setSize > len(shards) {
			setSize = len(shards)
		}

		var filtered []*rankedShard
		var filteredAll bool
		if branchesForSelector != nil {
			if branchesReposCanBuildBloom(branchesCardinality) {
				filtered, filteredAll = selectBranchesRepos(shards, branchesForSelector, branchesCardinality, setSize)
			} else {
				filtered, filteredAll = selectBranchesReposDirect(shards, branchesForSelector, setSize)
			}
		} else {
			filtered = make([]*rankedShard, 0, setSize)
			filteredAll = true
			for _, s := range shards {
				if s.repos == nil {
					// repos is nil if we failed to List the shard. This shouldn't
					// happen, but if it does we don't know what is in it and must search
					// it without simplifying the query.
					filtered = append(filtered, s)
					filteredAll = false
				} else if any, all := hasRepos(s.repos); any {
					filtered = append(filtered, s)
					filteredAll = filteredAll && all
				}
			}
		}

		// We don't need to adjust the query since we are returning an empty set
		// of shards to search.
		if len(filtered) == 0 {
			return filtered, and
		}
		shards = filtered

		// We can't simplify this filter since we are searching shards which
		// contain repos it excludes.
		if !filteredAll {
			continue
		}

		// This optimization allows us to avoid the work done by
		// indexData.simplify for each shard.
		//
		// For example if our query is (and (reposet foo bar) (content baz))
		// then at this point filtered is [foo bar] and q is the same. For each
		// shard indexData.simplify will simplify to (and true (content baz)) ->
		// (content baz). This work can be done now once, rather than per shard.
		var replacement query.Q
		switch c := c.(type) {
		case *query.RepoSet, *query.RepoIDs, *query.Repo, *query.Meta:
			replacement = &query.Const{Value: true}

		case *query.BranchesRepos:
			// We can only replace if all the repos want the same branches. We
			// simplify and just check that we are requesting 1 branch. The common
			// case is just asking for HEAD, so this should be effective.
			if len(c.List) != 1 {
				continue
			}

			// Every repo wants the same branches, so we can replace RepoBranches
			// with a list of branch queries.
			replacement = &query.Branch{Pattern: c.List[0].Branch, Exact: true}
		}

		// We don't want to mutate the original and, so we clone it before
		// mutating it.
		if simplified == nil {
			simplified = &query.And{Children: slices.Clone(and.Children)}
		}
		simplified.Children[i] = replacement
	}

	if simplified != nil {
		return shards, query.Simplify(simplified)
	}
	return shards, and
}

func (ss *shardedSearcher) Search(ctx context.Context, q query.Q, opts *zoekt.SearchOptions) (sr *zoekt.SearchResult, err error) {
	tr, ctx := trace.New(ctx, "shardedSearcher.Search", "")
	tr.LazyLog(q, true)
	tr.LazyPrintf("opts: %+v", opts)
	defer func() {
		if sr != nil {
			tr.LazyPrintf("num files: %d", len(sr.Files))
			tr.LazyPrintf("stats: %+v", sr.Stats)
		}
		if err != nil {
			tr.LazyPrintf("error: %v", err)
			tr.SetError(err)
		}
		tr.Finish()
	}()
	ctx, cancel := withMaxWallTime(ctx, opts)
	defer cancel()

	collectSender := newCollectSender(opts)

	start := time.Now()
	proc, err := ss.acquire(ctx, opts)
	if err != nil {
		return nil, err
	}
	defer proc.Release()
	tr.LazyPrintf("acquired process")

	wait := time.Since(start)
	start = time.Now()

	loaded := ss.getLoaded()
	origins := &fileMatchOrigins{}
	done, err := ss.streamSearch(ctx, proc, q, opts, loaded.shards, collectSender, origins)
	defer done()
	if err != nil {
		return nil, err
	}

	aggregate, ok := collectSender.Done()
	if !ok {
		aggregate = &zoekt.SearchResult{
			RepoURLs:      map[string]string{},
			LineFragments: map[string]string{},
		}
	}

	ss.handleFileCopyFaults(q, copyFiles(aggregate, origins))

	if !loaded.ready {
		// We may have missed results due to not being fully loaded.
		aggregate.Crashes++
	}

	aggregate.Wait = wait
	aggregate.Duration = time.Since(start)

	return aggregate, nil
}

func (ss *shardedSearcher) StreamSearch(ctx context.Context, q query.Q, opts *zoekt.SearchOptions, sender zoekt.Sender) (err error) {
	tr, ctx := trace.New(ctx, "shardedSearcher.StreamSearch", "")
	defer func() {
		if err != nil {
			tr.LazyPrintf("error: %v", err)
			tr.SetError(err)
		}
		tr.Finish()
	}()
	ctx, cancel := withMaxWallTime(ctx, opts)
	defer cancel()

	start := time.Now()
	proc, err := ss.acquire(ctx, opts)
	if err != nil {
		return err
	}
	defer proc.Release()
	tr.LazyPrintf("acquired process")

	loaded := ss.getLoaded()
	shards := loaded.shards

	maxPendingPriority := math.Inf(-1)
	if len(shards) > 0 {
		maxPendingPriority = shards[0].priority
	}

	stillLoadingCrashes := 0
	if !loaded.ready {
		// We may have missed results due to not being fully loaded.
		stillLoadingCrashes++
	}

	sender.Send(&zoekt.SearchResult{
		Stats: zoekt.Stats{
			Crashes: stillLoadingCrashes,
			Wait:    time.Since(start),
		},
		Progress: zoekt.Progress{
			MaxPendingPriority: maxPendingPriority,
		},
	})

	// Matches flow from the shards up the stack in the following order:
	//
	// 1. Search shards
	// 2. flushCollectSender (aggregate)
	// 3. limitSender (limit)
	// 4. copyFileSender (copy)
	//
	// For streaming, the wrapping has to happen in the inverted order.
	origins := &fileMatchOrigins{}
	sender = copyFileSender(sender, func(result *zoekt.SearchResult) {
		ss.handleFileCopyFaults(q, copyFiles(result, origins))
	})

	if truncator, hasLimits := index.NewDisplayTruncator(opts); hasLimits {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		sender = limitSender(cancel, sender, truncator)
	}

	sender, flush := newFlushCollectSender(opts, sender, start)

	done, err := ss.streamSearch(ctx, proc, q, opts, shards, sender, origins)

	// Even though streaming is done, we may have results sitting in a buffer we
	// need to flush. So we need to send those before calling done.
	flush()
	done()

	return err
}

// withMaxWallTime bounds ctx by opts.MaxWallTime. Callers apply it when the
// request arrives so time spent waiting for the scheduler counts against it.
func withMaxWallTime(ctx context.Context, opts *zoekt.SearchOptions) (context.Context, context.CancelFunc) {
	if opts == nil || opts.MaxWallTime == 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, opts.MaxWallTime)
}

type searchOptionsKey struct{}

// withSearchOptions marks ctx as belonging to a search with opts. A List made
// with the returned context is admitted to the scheduler like that search,
// with its scheduling class, and is shed if it waits too long. typeRepoSearcher
// uses it to list the repositories that match a type:repo sub-query.
func withSearchOptions(ctx context.Context, opts *zoekt.SearchOptions) context.Context {
	return context.WithValue(ctx, searchOptionsKey{}, opts)
}

func schedulingClass(opts *zoekt.SearchOptions) zoekt.SchedulingClass {
	if opts == nil {
		return zoekt.SchedulingClassInteractive
	}
	return opts.SchedulingClass
}

// streamSearch is an internal helper since both Search and StreamSearch are
// largely similar.
//
// done must always be called, even if err is non-nil. The SearchResults sent
// via sender contain references to the underlying mmap data that the garbage
// collector can't see. Calling done informs the garbage collector it is free
// to collect those shards. The caller must call copyFiles on any
// SearchResults it returns/streams out before calling done.
func (ss *shardedSearcher) streamSearch(ctx context.Context, proc *process, q query.Q, opts *zoekt.SearchOptions, shards []*rankedShard, sender zoekt.Sender, origins *fileMatchOrigins) (done func(), err error) {
	tr, ctx := trace.New(ctx, "shardedSearcher.streamSearch", "")
	overallStart := time.Now()
	metricSearchRunning.Inc()
	defer func() {
		metricSearchRunning.Dec()
		metricSearchDuration.Observe(time.Since(overallStart).Seconds())
		if err != nil {
			metricSearchFailedTotal.Inc()

			tr.LazyPrintf("error: %v", err)
			tr.SetError(err)
		}
		tr.Finish()
	}()

	// Select the subset of shards that we will search over for the given query.
	{
		beforeLen := len(shards)
		beforeQ := q
		shards, q = selectRepoSet(shards, q)
		tr.LazyPrintf("selectRepoSet shards=%d->%d q=%s->%s", beforeLen, len(shards), beforeQ, q)
	}

	if len(shards) == 0 {
		return func() {}, nil
	}

	// Search and StreamSearch already bound ctx by MaxWallTime.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// We set the number of workers to GOMAXPROCS, or the number of shards,
	// whichever is smaller.
	workers := min(runtime.GOMAXPROCS(0), len(shards))

	type result struct {
		priority float64
		*zoekt.SearchResult
		err error
	}

	var (
		// buffered channels to continue searching when sending back results
		// takes a while / blocks. The maximum pending result set is workers * 2.
		results = make(chan *result, workers)
		search  = make(chan *rankedShard, workers)
		wg      sync.WaitGroup
	)

	// Start workers that receive shards from the search channel, search them,
	// and send the results to the results channel. This process is repeated
	// until the search channel is closed.
	//
	// Note: Making "search" a buffered channel has the effect of limiting the number of parallel shard searches.
	// Since searching is mostly CPU bound, limiting parallel shard searches also reduces the peak working set.
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for s := range search {
				sr, err := ss.searchOneShard(ctx, s, q, opts)
				origins.register(s, sr)
				r := &result{priority: s.priority, SearchResult: sr, err: err}
				results <- r
			}
		}()
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	var (
		pending = make(prioritySlice, 0, workers)
		shard   = 0
		next    = shards[shard]

		// We need a separate nil-able reference to the same channel so we can close(search) for the worker
		// go-routines to finish but also set work to nil in order for the select statement below to ignore
		// that case when we want to stop a search. This is needed because sending on a closed channel panics.
		work = search
	)

	stop := func() {
		if work != nil {
			close(search)
			work = nil
			next = nil
		}
	}

	// tracked so we can stop when we hit TotalMaxMatchCount
	var totalMatchCount int

search:
	for {
		// At the top of each iteration, have the proc associated with this search yield its won "timeslice"
		// to possibly allow other searches to make progress
		_ = proc.Yield(ctx) // Note: we let searchOneShard handle context errors

		select {
		case work <- next: // is there a worker available to search the next shard?
			pending.append(next.priority)

			shard++
			if shard == len(shards) {
				stop()
			} else {
				next = shards[shard]
			}
		case r, ok := <-results: // is there a result to send back?
			if !ok {
				break search
			}

			// delete this result's priority from pending before computing the new max pending priority
			pending.remove(r.priority)

			if r.err != nil {
				// Set final error and stop searching new shards, but consume any pending
				// search results.
				stop()
				err = r.err
				continue
			}

			// Update the match count statistics and stop searching new shards if we've
			// reached the limit set in the options.
			totalMatchCount += r.MatchCount
			if opts.TotalMaxMatchCount > 0 && totalMatchCount > opts.TotalMaxMatchCount && work != nil {
				// Shards never handed to a worker are abandoned. Report them as
				// skipped so clients know the results are incomplete. Checking
				// work != nil counts them only once, on a result we send.
				r.ShardsSkipped += len(shards) - shard
				stop()
			}

			observeMetrics(r.SearchResult)

			r.Priority = r.priority
			r.MaxPendingPriority = pending.max()
			if next != nil {
				// Shards not handed to a worker yet are pending too. They are
				// sorted by priority, so next has the highest.
				r.MaxPendingPriority = max(r.MaxPendingPriority, next.priority)
			}

			sendByRepository(r.SearchResult, opts, sender) // send the result back to the client
		}
	}

	return func() { runtime.KeepAlive(shards) }, err
}

// sendByRepository splits a zoekt.SearchResult by repository and calls
// sender.Send for each batch. Ranking in Sourcegraph expects zoekt.SearchResult
// to contain results with the same zoekt.SearchResult.priority only.
//
// We split by repository instead of by priority because it is easier to set
// RepoURLs and LineFragments in zoekt.SearchResult.
func sendByRepository(result *zoekt.SearchResult, opts *zoekt.SearchOptions, sender zoekt.Sender) {
	if len(result.RepoURLs) <= 1 || len(result.Files) == 0 {
		index.SortFiles(result.Files)
		sender.Send(result)
		return
	}

	send := func(repoName string, a, b int, stats zoekt.Stats) {
		index.SortFiles(result.Files[a:b])

		filteredRepoURLs := map[string]string{repoName: result.RepoURLs[repoName]}
		filteredLineFragments := map[string]string{repoName: result.LineFragments[repoName]}

		// Filter RepoURLs and LineFragments to only those of repoName and its
		// subRepositories if there are subRepositories
		for _, file := range result.Files[a:b] {
			name := file.SubRepositoryName
			if name == "" {
				continue
			}
			_, repoSet := filteredRepoURLs[name]
			url, ok := result.RepoURLs[name]
			if !repoSet && ok {
				filteredRepoURLs[name] = url
			}
			_, fragSet := filteredLineFragments[name]
			frag, ok := result.LineFragments[name]
			if !fragSet && ok {
				filteredLineFragments[name] = frag
			}
		}

		sender.Send(&zoekt.SearchResult{
			Stats: stats,
			Progress: zoekt.Progress{
				Priority:           result.Files[a].RepositoryPriority,
				MaxPendingPriority: result.MaxPendingPriority,
			},
			Files:         result.Files[a:b],
			RepoURLs:      filteredRepoURLs,
			LineFragments: filteredLineFragments,
		})
	}

	var startIndex, endIndex int
	curRepoID := result.Files[0].RepositoryID
	curRepoName := result.Files[0].Repository

	fm := zoekt.FileMatch{}
	for endIndex, fm = range result.Files {
		// Repositories indexed without an ID all have RepositoryID 0, so
		// compare names too.
		if curRepoID != fm.RepositoryID || curRepoName != fm.Repository {
			// Stats must stay aggregate-able, hence we sent the aggregate stats with the
			// last event.
			send(curRepoName, startIndex, endIndex, zoekt.Stats{})

			startIndex = endIndex
			curRepoID = fm.RepositoryID
			curRepoName = fm.Repository
		}
	}

	send(curRepoName, startIndex, endIndex+1, result.Stats)
}

func observeMetrics(sr *zoekt.SearchResult) {
	metricSearchContentBytesLoadedTotal.Add(float64(sr.ContentBytesLoaded))
	metricSearchIndexBytesLoadedTotal.Add(float64(sr.IndexBytesLoaded))
	metricSearchCrashesTotal.Add(float64(sr.Crashes))
	metricSearchFileCountTotal.Add(float64(sr.FileCount))
	metricSearchShardFilesConsideredTotal.Add(float64(sr.ShardFilesConsidered))
	metricSearchFilesConsideredTotal.Add(float64(sr.FilesConsidered))
	metricSearchFilesLoadedTotal.Add(float64(sr.FilesLoaded))
	metricSearchFilesSkippedTotal.Add(float64(sr.FilesSkipped))
	metricSearchFilesSkippedDueToCancellationTotal.Add(float64(sr.FilesSkippedDueToCancellation))
	metricSearchShardsSkippedTotal.Add(float64(sr.ShardsSkipped))
	metricSearchMatchCountTotal.Add(float64(sr.MatchCount))
	metricSearchNgramMatchesTotal.Add(float64(sr.NgramMatches))
	metricSearchNgramLookupsTotal.Add(float64(sr.NgramLookups))
	metricSearchRegexpsConsideredTotal.Add(float64(sr.RegexpsConsidered))
}

func copySlice(src *[]byte) {
	if *src == nil {
		return
	}
	dst := make([]byte, len(*src))
	copy(dst, *src)
	*src = dst
}

func copyFile(file *zoekt.FileMatch) (recovered any, stack []byte) {
	restorePanicOnFault := debug.SetPanicOnFault(true)
	defer func() {
		debug.SetPanicOnFault(restorePanicOnFault)
		if recovered = recover(); recovered != nil {
			stack = debug.Stack()
		}
	}()

	copySlice(&file.Content)
	copySlice(&file.Checksum)
	for i := range file.LineMatches {
		copySlice(&file.LineMatches[i].Line)
		copySlice(&file.LineMatches[i].Before)
		copySlice(&file.LineMatches[i].After)
	}
	for i := range file.ChunkMatches {
		copySlice(&file.ChunkMatches[i].Content)
	}
	return nil, nil
}

type fileMatchOrigins struct {
	mu      sync.Mutex
	ranges  []fileMatchOriginRange
	faulted map[zoekt.Searcher]struct{}
	unknown map[unknownFileCopyFaultKey]struct{}
}

type fileMatchOriginRange struct {
	first uintptr
	last  uintptr
	shard zoekt.Searcher
}

type unknownFileCopyFaultKey struct {
	repositoryID uint32
	repository   string
	fileName     string
	version      string
}

// Aggregation copies and reorders FileMatch values but preserves their byte
// slice headers. Each shard result contributes one pointer range, keeping
// provenance proportional to searched shards rather than returned matches.
func fileMatchDataPointer(file *zoekt.FileMatch) uintptr {
	data := file.Content
	if len(data) == 0 {
		data = file.Checksum
	}
	for i := 0; len(data) == 0 && i < len(file.LineMatches); i++ {
		data = file.LineMatches[i].Line
		if len(data) == 0 {
			data = file.LineMatches[i].Before
		}
		if len(data) == 0 {
			data = file.LineMatches[i].After
		}
	}
	for i := 0; len(data) == 0 && i < len(file.ChunkMatches); i++ {
		data = file.ChunkMatches[i].Content
	}
	if len(data) == 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(unsafe.SliceData(data)))
}

func (o *fileMatchOrigins) register(shard zoekt.Searcher, result *zoekt.SearchResult) {
	if result == nil {
		return
	}

	var first, last uintptr
	for i := range result.Files {
		pointer := fileMatchDataPointer(&result.Files[i])
		if pointer == 0 {
			continue
		}
		if first == 0 || pointer < first {
			first = pointer
		}
		if pointer > last {
			last = pointer
		}
	}
	if first == 0 {
		return
	}

	o.mu.Lock()
	o.ranges = append(o.ranges, fileMatchOriginRange{
		first: first,
		last:  last,
		shard: shard,
	})
	o.mu.Unlock()
}

func (o *fileMatchOrigins) recordFault(pointer uintptr, file *zoekt.FileMatch) (zoekt.Searcher, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()

	var shard zoekt.Searcher
	for _, candidate := range o.ranges {
		if pointer < candidate.first || pointer > candidate.last {
			continue
		}
		if shard != nil && shard != candidate.shard {
			shard = nil
			break
		}
		shard = candidate.shard
	}
	if shard != nil {
		if o.faulted == nil {
			o.faulted = make(map[zoekt.Searcher]struct{})
		}
		if _, exists := o.faulted[shard]; exists {
			return shard, false
		}
		o.faulted[shard] = struct{}{}
		return shard, true
	}

	key := unknownFileCopyFaultKey{
		repositoryID: file.RepositoryID,
		repository:   file.Repository,
		fileName:     file.FileName,
		version:      file.Version,
	}
	if o.unknown == nil {
		o.unknown = make(map[unknownFileCopyFaultKey]struct{})
	}
	if _, exists := o.unknown[key]; exists {
		return nil, false
	}
	o.unknown[key] = struct{}{}
	return nil, true
}

type fileCopyFault struct {
	file      zoekt.FileMatch
	shard     zoekt.Searcher
	recovered any
	stack     []byte
}

func copyFiles(sr *zoekt.SearchResult, origins *fileMatchOrigins) []fileCopyFault {
	kept := sr.Files[:0]
	var faults []fileCopyFault
	for i := range sr.Files {
		file := &sr.Files[i]
		originKey := fileMatchDataPointer(file)
		fileRecovered, fileStack := copyFile(file)
		if fileRecovered != nil {
			shard, record := origins.recordFault(originKey, file)
			if !record {
				continue
			}
			faults = append(faults, fileCopyFault{
				file:      *file,
				shard:     shard,
				recovered: fileRecovered,
				stack:     fileStack,
			})
			continue
		}
		kept = append(kept, *file)
	}
	clear(sr.Files[len(kept):])
	sr.Files = kept
	if len(faults) > 0 {
		sr.Stats.Crashes += len(faults)
		metricSearchCrashesTotal.Add(float64(len(faults)))
	}
	return faults
}

func (ss *shardedSearcher) handleFileCopyFaults(q query.Q, faults []fileCopyFault) {
	for _, fault := range faults {
		if fault.shard == nil {
			shardRecoveryLogger().Error(
				"crashed result copy for unknown shard",
				slog.Uint64("repository_id", uint64(fault.file.RepositoryID)),
				slog.String("repository", fault.file.Repository),
				slog.String("file", fault.file.FileName),
				slog.String("stacktrace", string(fault.stack)),
			)
			continue
		}

		logShardCrash("copy", fault.shard, q, fault.recovered, fault.stack)
		if isMemoryFault(fault.recovered) {
			ss.shardRepairs.schedule(fault.shard)
		}
	}
}

func logShardCrash(operation string, s zoekt.Searcher, q query.Q, recovered any, stack []byte) {
	fields := []slog.Attr{
		slog.String("operation", operation),
		slog.String("shard", s.String()),
		slog.String("query", q.String()),
		slog.String("stacktrace", string(stack)),
	}

	if err, ok := recovered.(error); ok {
		fields = append(fields, slog.Any("error", err))
	} else {
		fields = append(fields, slog.String("panic", fmt.Sprint(recovered)))
	}

	shardRecoveryLogger().LogAttrs(context.Background(), slog.LevelError, "crashed shard", fields...)
}

func isMemoryFault(recovered any) bool {
	_, ok := recovered.(interface {
		runtime.Error
		Addr() uintptr
	})
	return ok
}

func (ss *shardedSearcher) searchOneShard(ctx context.Context, s zoekt.Searcher, q query.Q, opts *zoekt.SearchOptions) (sr *zoekt.SearchResult, err error) {
	metricSearchShardRunning.Inc()
	restorePanicOnFault := debug.SetPanicOnFault(true)
	defer func() {
		debug.SetPanicOnFault(restorePanicOnFault)
		metricSearchShardRunning.Dec()
		if e := recover(); e != nil {
			logShardCrash("search", s, q, e, debug.Stack())

			if sr == nil {
				sr = &zoekt.SearchResult{}
			}
			sr.Crashes = 1
			if isMemoryFault(e) {
				ss.shardRepairs.schedule(s)
			}
		}
	}()

	return s.Search(ctx, q, opts)
}

type shardListResult struct {
	rl  *zoekt.RepoList
	err error
}

func (ss *shardedSearcher) listOneShard(ctx context.Context, s zoekt.Searcher, q query.Q, opts *zoekt.ListOptions, sink chan shardListResult) {
	metricListShardRunning.Inc()
	restorePanicOnFault := debug.SetPanicOnFault(true)
	defer func() {
		debug.SetPanicOnFault(restorePanicOnFault)
		metricListShardRunning.Dec()
		if r := recover(); r != nil {
			logShardCrash("list", s, q, r, debug.Stack())
			if isMemoryFault(r) {
				ss.shardRepairs.schedule(s)
			}
			sink <- shardListResult{
				&zoekt.RepoList{Crashes: 1}, nil,
			}
		}
	}()

	ms, err := s.List(ctx, q, opts)
	sink <- shardListResult{ms, err}
}

func (ss *shardedSearcher) List(ctx context.Context, q query.Q, opts *zoekt.ListOptions) (rl *zoekt.RepoList, err error) {
	tr, ctx := trace.New(ctx, "shardedSearcher.List", "")
	metricListRunning.Inc()
	defer func() {
		metricListRunning.Dec()
		if rl != nil {
			tr.LazyPrintf("repos.size=%d reposmap.size=%d crashes=%d stats=%+v", len(rl.Repos), len(rl.ReposMap), rl.Crashes, rl.Stats)
		}
		if err != nil {
			tr.LazyPrintf("error: %v", err)
			tr.SetError(err)
		}
		tr.Finish()
	}()

	q = query.Simplify(q)
	isAll := false
	if c, ok := q.(*query.Const); ok {
		isAll = c.Value
	}

	// List is not shed: clients use it to learn what is indexed, so a
	// rejection does more harm than waiting. A List that evaluates a type:repo
	// sub-query is part of a search though, so it is admitted like that search.
	var proc *process
	if searchOpts, ok := ctx.Value(searchOptionsKey{}).(*zoekt.SearchOptions); ok {
		proc, err = ss.acquire(ctx, searchOpts)
	} else {
		proc, err = ss.sched.Acquire(ctx, zoekt.SchedulingClassInteractive)
	}
	if err != nil {
		return nil, err
	}
	defer proc.Release()
	tr.LazyPrintf("acquired process")

	loaded := ss.getLoaded()
	shards := loaded.shards

	// Setup what we return now, since we may short circuit if there are no
	// shards to search.
	stillLoadingCrashes := 0
	if !loaded.ready {
		// We may have missed results due to not being fully loaded.
		stillLoadingCrashes++
	}
	agg := zoekt.RepoList{
		Crashes:  stillLoadingCrashes,
		ReposMap: zoekt.ReposMap{},
		Repos:    []*zoekt.RepoListEntry{},
	}

	// PERF: Select the subset of shards that we will search over for the given
	// query. A common List query only asks for a specific repo, so this is an
	// important optimization.
	{
		beforeLen := len(shards)
		beforeQ := q
		shards, q = selectRepoSet(shards, q)
		tr.LazyPrintf("selectRepoSet shards=%d->%d q=%s->%s", beforeLen, len(shards), beforeQ, q)
	}

	if len(shards) == 0 {
		return &agg, nil
	}

	shardCount := len(shards)
	all := make(chan shardListResult, shardCount)
	feeder := make(chan zoekt.Searcher, len(shards))
	for _, s := range shards {
		feeder <- s
	}
	close(feeder)

	for range runtime.GOMAXPROCS(0) {
		go func() {
			for s := range feeder {
				ss.listOneShard(ctx, s, q, opts, all)
			}
		}()
	}

	uniq := map[string]*zoekt.RepoListEntry{}

	for range shards {
		r := <-all
		if r.err != nil {
			return nil, r.err
		}

		agg.Crashes += r.rl.Crashes
		agg.Stats.Add(&r.rl.Stats)

		for _, r := range r.rl.Repos {
			prev, ok := uniq[r.Repository.Name]
			if !ok {
				cp := *r // We need to copy because we mutate r.Stats when merging duplicates
				uniq[r.Repository.Name] = &cp
			} else {
				prev.Stats.Add(&r.Stats)
			}
		}

		for id, r := range r.rl.ReposMap {
			_, ok := agg.ReposMap[id]
			if !ok {
				agg.ReposMap[id] = r
			}
		}
	}

	agg.Repos = make([]*zoekt.RepoListEntry, 0, len(uniq))
	for _, r := range uniq {
		agg.Repos = append(agg.Repos, r)
	}

	// Only one of these fields is populated and in all cases the size of that
	// field is the number of Repos.
	//
	// Note: we don't just add individual Stats.Repos since a repository can
	// have multiple shards.
	agg.Stats.Repos = len(uniq) + len(agg.ReposMap)

	if isAll && len(agg.Repos) > 0 {
		reportListAllMetrics(agg.Repos)
	}

	return &agg, nil
}

func reportListAllMetrics(repos []*zoekt.RepoListEntry) {
	var stats zoekt.RepoStats
	for _, r := range repos {
		stats.Add(&r.Stats)
	}

	metricListAllRepos.Set(float64(stats.Repos))
	metricListAllIndexBytes.Set(float64(stats.IndexBytes))
	metricListAllContentBytes.Set(float64(stats.ContentBytes))
	metricListAllDocuments.Set(float64(stats.Documents))
	metricListAllShards.Set(float64(stats.Shards))
	metricListAllNewLinesCount.Set(float64(stats.NewLinesCount))
	metricListAllDefaultBranchNewLinesCount.Set(float64(stats.DefaultBranchNewLinesCount))
	metricListAllOtherBranchesNewLinesCount.Set(float64(stats.OtherBranchesNewLinesCount))
}

// getLoaded returns the currently loaded shards. Shared so do not mutate.
func (s *shardedSearcher) getLoaded() loaded {
	// next commit will store the true value of this, for now we keep the
	// backwards compatible behaviour.
	ready := s.ready.Load()
	// ranked is loaded after ready to avoid a race were ready is true but
	// ranked is still not the final set of shards.
	ranked, _ := s.ranked.Load().([]*rankedShard)
	return loaded{
		shards: ranked,
		ready:  ready,
	}
}

// Ready reports whether all shards present at startup have finished loading.
func (s *shardedSearcher) Ready() bool {
	return s.ready.Load()
}

func mkRankedShard(s zoekt.Searcher) *rankedShard {
	q := query.Const{Value: true}
	// We need to use WithUnsafeContext here, otherwise we cannot return a proper
	// rankedShard. On the user request path we use selectRepoSet which relies on
	// rankedShard.repos being set.
	result, err := s.List(systemtenant.WithUnsafeContext(context.Background()), &q, nil)
	if err != nil {
		slog.Error("failed to cache repository list for shard", "shard", s.String(), "error", err)
		return &rankedShard{Searcher: s}
	}

	var (
		maxPriority float64
		repos       = make([]*zoekt.Repository, 0, len(result.Repos))
	)
	for i := range result.Repos {
		repo := &result.Repos[i].Repository
		repos = append(repos, repo)
		if repo.RawConfig != nil {
			priority, _ := strconv.ParseFloat(repo.RawConfig["priority"], 64)
			if priority > maxPriority {
				maxPriority = priority
			}
		}
	}

	return &rankedShard{
		Searcher: s,
		repos:    repos,
		priority: maxPriority,
	}
}

// markReady should be called once all shards have been passed into replace on
// startup. Once s is marked as ready it stops reporting a Crash in the
// response Stats.
func (s *shardedSearcher) markReady() {
	s.ready.CompareAndSwap(false, true)
}

func (s *shardedSearcher) replace(shards map[string]zoekt.Searcher) {
	if len(shards) == 0 {
		return
	}

	defer func(began time.Time) {
		metricShardsBatchReplaceDurationSeconds.Observe(time.Since(began).Seconds())
	}(time.Now())

	s.mu.Lock()
	defer s.mu.Unlock()

	s.replaceLocked(shards)
}

func (s *shardedSearcher) replaceLocked(shards map[string]zoekt.Searcher) {
	for key, shard := range shards {
		var r *rankedShard
		if shard != nil {
			r = mkRankedShard(shard)
		}

		old := s.shards[key]
		if shard == nil {
			delete(s.shards, key)
		} else {
			s.shards[key] = r
		}

		if s.shardRepairs != nil {
			if old != nil {
				s.shardRepairs.unregister(old)
			}
			if r != nil {
				s.shardRepairs.register(r, key)
			}
		}

		if old != nil && old.Searcher != nil {
			//                 _ ___                /^^\ /^\  /^^\_
			//     _          _@)@) \            ,,/ '` ~ `'~~ ', `\.
			//   _/o\_ _ _ _/~`.`...'~\        ./~~..,'`','',.,' '  ~:
			//  / `,'.~,~.~  .   , . , ~|,   ,/ .,' , ,. .. ,,.   `,  ~\_
			// ( ' _' _ '_` _  '  .    , `\_/ .' ..' '  `  `   `..  `,   \_
			//  ~V~ V~ V~ V~ ~\ `   ' .  '    , ' .,.,''`.,.''`.,.``. ',   \_
			//   _/\ /\ /\ /\_/, . ' ,   `_/~\_ .' .,. ,, , _/~\_ `. `. '.,  \_
			//  < ~ ~ '~`'~'`, .,  .   `_: ::: \_ '      `_/ ::: \_ `.,' . ',  \_
			//   \ ' `_  '`_    _    ',/ _::_::_ \ _    _/ _::_::_ \   `.,'.,`., \-,-,-,_,_,
			//    `'~~ `'~~ `'~~ `'~~  \(_)(_)(_)/  `~~' \(_)(_)(_)/ ~'`\_.._,._,'_;_;_;_;_;
			//
			// We can't just call Close now, because there may be ongoing searches
			// which have old in the shards list. Previously we used an exclusive
			// lock to guarantee there were no concurrent searches. However, that
			// led to blocking on the read path.
			//
			// We could introduce granular locking per rankedShard to know when
			// there are no more references. However, this becomes tricky in
			// practice. Instead we rely on the garbage collector noticing old is no
			// longer used. We take care in our searchers to runtime.KeepAlive until
			// we have stopped referencing the underling mmap data.
			runtime.SetFinalizer(old, func(r *rankedShard) {
				r.Close()
			})
		}
	}

	ranked := make([]*rankedShard, 0, len(s.shards))
	for _, r := range s.shards {
		ranked = append(ranked, r)
	}

	sort.Slice(ranked, func(i, j int) bool {
		priorityDiff := ranked[i].priority - ranked[j].priority
		if priorityDiff != 0 {
			return priorityDiff > 0
		}
		if len(ranked[i].repos) == 0 || len(ranked[j].repos) == 0 {
			// Protect against empty names which can happen if we fail to List or
			// the shard is full of tombstones. Prefer the shard which has names.
			return len(ranked[i].repos) >= len(ranked[j].repos)
		}
		return ranked[i].repos[0].Name < ranked[j].repos[0].Name
	})

	s.ranked.Store(ranked)

	metricShardsLoaded.Set(float64(len(ranked)))
}

func (s *shardedSearcher) reloadShardByKey(key string, faulted zoekt.Searcher) error {
	shard, err := loadShard(key, s.indexFileOpener)
	if err != nil {
		return err
	}

	if !s.installReloadedShard(key, faulted, shard) {
		return errShardRepairSuperseded
	}
	return nil
}

func (s *shardedSearcher) installReloadedShard(key string, faulted, shard zoekt.Searcher) (installed bool) {
	defer func() {
		if !installed {
			shard.Close()
		}
	}()

	installed = s.swapIfCurrent(key, faulted, shard)
	return installed
}

func (s *shardedSearcher) swapIfCurrent(key string, faulted, replacement zoekt.Searcher) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	current, ok := s.shards[key]
	if !ok || current != faulted {
		return false
	}
	s.replaceLocked(map[string]zoekt.Searcher{key: replacement})
	return true
}

func newSearcherFromIndexFile(fn string, iFile index.IndexFile) (searcher zoekt.Searcher, err error) {
	ownershipTransferred := false
	defer func() {
		if !ownershipTransferred {
			iFile.Close()
		}
	}()

	searcher, err = index.NewSearcher(iFile)
	if err != nil {
		return nil, fmt.Errorf("NewSearcher(%s): %v", fn, err)
	}
	ownershipTransferred = true
	return searcher, nil
}

func loadShard(fn string, openIndexFile IndexFileOpener) (zoekt.Searcher, error) {
	f, err := os.Open(fn)
	if err != nil {
		return nil, err
	}

	iFile, err := openIndexFile(f)
	if err != nil {
		return nil, err
	}
	return newSearcherFromIndexFile(fn, iFile)
}

// prioritySlice is a trivial implementation of an array that provides three
// things: appending a value, removing a value, and getting the array's max.
// Operations take O(n) time, which is acceptable because N is restricted to
// GOMAXPROCS (i.e., number of cpu cores) by the shardedSearcher interface.
type prioritySlice []float64

func (p *prioritySlice) append(pri float64) {
	*p = append(*p, pri)
}

func (p *prioritySlice) remove(pri float64) {
	for i, opri := range *p {
		if opri == pri {
			if i != len(*p)-1 {
				// swap to make this element the tail
				(*p)[i] = (*p)[len(*p)-1]
			}
			// pop the end off
			*p = (*p)[:len(*p)-1]
			break
		}
	}
}

func (p *prioritySlice) max() float64 {
	// remove() and max() could be combined, but this is easier to read and
	// the expected performance difference from the extra lock and loop is
	// almost certainly irrelevant.
	maxPri := math.Inf(-1)
	for _, pri := range *p {
		if pri > maxPri {
			maxPri = pri
		}
	}
	return maxPri
}
