package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/grafana/regexp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/index"
)

var metricCleanupDuration = promauto.NewHistogram(prometheus.HistogramOpts{
	Name:    "index_cleanup_duration_seconds",
	Help:    "The duration of one cleanup run",
	Buckets: prometheus.LinearBuckets(1, 1, 10),
})

// cleanupMaxDelay is how long cleanup takes the global lock only when it is
// free before it waits for it.
const cleanupMaxDelay = time.Hour

// cleanupScheduler is used sequentially by the sync loop. Its zero value is ready.
type cleanupScheduler struct {
	next time.Time
}

func (c *cleanupScheduler) run(mu *indexMutex, cleanup func()) {
	now := time.Now()
	if c.next.IsZero() {
		c.next = now
	}
	if now.Before(c.next) {
		return
	}
	work := func() {
		start := time.Now()
		cleanup()
		finished := time.Now()
		// Rest for 11 times the lock-held work to target at most 1/12 of
		// elapsed time (five minutes/hour), with at least a minute between
		// runs. This is a long-run duty cycle, not a hard hourly budget;
		// time waiting for the lock is not cleanup work.
		c.next = finished.Add(max(time.Minute, 11*finished.Sub(start)))
	}
	// A waiting Global blocks every new index job until all running jobs
	// finish, so one long index stalls the other workers too. Take the lock
	// only when it is free, and wait for it once cleanup is cleanupMaxDelay
	// overdue so that a busy queue cannot starve cleanup.
	if mu.TryGlobal(work) || now.Sub(c.next) < cleanupMaxDelay {
		return
	}
	mu.Global(work)
}

// cleanup trashes shards in indexDir that do not exist in repos. For repos
// that do not exist in indexDir, but do in indexDir/.trash it will move them
// back into indexDir. Additionally it uses now to remove shards that have
// been in the trash for 24 hours. It also deletes files left behind by
// interrupted index operations.
func cleanup(indexDir string, repos []uint32, now time.Time, shardMerging bool, timings *phaseTimings) {
	start := time.Now()
	timings.next("stale_files")
	trashDir := filepath.Join(indexDir, ".trash")
	if err := os.MkdirAll(trashDir, 0o755); err != nil {
		slog.Error("failed to create trash dir", "error", err)
	}
	removeStaleShardFiles(indexDir)
	removeStaleShardFiles(trashDir)

	timings.next("scan_trash")
	trash := getShards(trashDir)
	timings.next("scan_tombstones")
	tombtones := getTombstonedRepos(indexDir)
	timings.next("scan_index")
	indexShards := getShards(indexDir)

	// trash: Remove old shards and conflicts with index
	timings.next("prune_trash")
	minAge := now.Add(-24 * time.Hour)
	for repo, shards := range trash {
		old := false
		for _, shard := range shards {
			if shard.ModTime.Before(minAge) {
				old = true
			} else if shard.ModTime.After(now) {
				slog.Debug("trashed shard has timestamp in the future, resetting to now", "shard", shard.Path)
				_ = os.Chtimes(shard.Path, now, now)
			}
		}

		if _, conflicts := indexShards[repo]; !conflicts && !old {
			continue
		}

		slog.Info("removing old shards from trash", "id", repo)
		removeAll(shards...)
		delete(trash, repo)
	}

	// tombstones: Remove tombstones that conflict with index or trash. After this,
	// tombstones only contain repos that are neither in the trash nor in the index.
	for repo := range tombtones {
		if _, conflicts := indexShards[repo]; conflicts {
			delete(tombtones, repo)
		}
		// Trash takes precedence over tombstones.
		if _, conflicts := trash[repo]; conflicts {
			delete(tombtones, repo)
		}
	}

	// index: We are ID based, but store shards by name still. If we end up with
	// shards that have the same ID but different names delete and start over.
	// This can happen when a repository is renamed. In future we should make
	// shard file names based on ID.
	timings.next("remove_inconsistent")
	for repo, shards := range indexShards {
		if consistentRepoName(shards) {
			continue
		}

		// prevent further processing since we will delete
		delete(indexShards, repo)

		// This should be rare, so give an informative log message.
		var paths []string
		for _, shard := range shards {
			paths = append(paths, filepath.Base(shard.Path))
		}
		slog.Info("removing shards due to multiple repository names", "id", repo, "shards", strings.Join(paths, " "))

		// We may be in both normal and compound shards in this case. First
		// tombstone the compound shards so we don't just rm them.
		simple := shards[:0]
		for _, s := range shards {
			if shardMerging && maybeSetTombstone([]shard{s}, repo) {
				continue
			}

			simple = append(simple, s)
		}

		if len(simple) == 0 {
			continue
		}

		removeAll(simple...)
	}

	// index: Move missing repos from trash into index
	// index: Restore deleted or tombstoned repos.
	timings.next("restore")
	for _, repo := range repos {
		// Delete from index so that index will only contain shards to be
		// trashed.
		delete(indexShards, repo)

		if shards, ok := trash[repo]; ok {
			slog.Info("restoring shards from trash", "id", repo)
			moveAll(indexDir, shards)
			continue
		}

		if s, ok := tombtones[repo]; ok {
			slog.Info("removing tombstone", "id", repo)
			err := index.UnsetTombstone(s.Path, repo)
			if err != nil {
				slog.Error("failed to remove tombstone", "id", repo, "error", err)
			}
		}
	}

	// index: Move non-existent repos into trash
	timings.next("trash_unassigned")
	for repo, shards := range indexShards {
		// Best-effort touch. If touch fails, we will just remove from the
		// trash sooner.
		for _, shard := range shards {
			_ = os.Chtimes(shard.Path, now, now)
		}

		// The repository may be in a compound shard and in simple shards, for
		// example if its indexing was interrupted before it tombstoned the
		// compound copy. Tombstone the compound shards so moveAll doesn't delete
		// them with all their other repositories.
		simple := shards[:0]
		for _, s := range shards {
			if shardMerging && maybeSetTombstone([]shard{s}, repo) {
				continue
			}
			simple = append(simple, s)
		}
		moveAll(trashDir, simple)
	}

	// Remove .tmp files from crashed indexer runs-- for example, if an indexer
	// OOMs, it will leave around .tmp files, usually in a loop. We can remove
	// the files now since cleanup runs with a global lock (no indexing jobs
	// running at the same time).
	timings.next("tmp_files")
	if failures, err := filepath.Glob(filepath.Join(indexDir, "*.tmp")); err != nil {
		slog.Error("failed to glob tmp files", "error", err)
	} else {
		for _, f := range failures {
			st, err := os.Stat(f)
			if err != nil {
				slog.Error("failed to stat tmp file", "path", f, "error", err)
				continue
			}
			if !st.IsDir() {
				slog.Info("removing tmp file", "path", f)
				os.Remove(f)
			}
		}
	}

	metricCleanupDuration.Observe(time.Since(start).Seconds())
}

// phaseTimings records consecutive phases as structured duration fields.
// Its zero value is ready to use; it is owned by a single cleanup pass.
type phaseTimings struct {
	name   string
	start  time.Time
	fields []slog.Attr
}

// next ends the previous phase, if any, and starts name.
func (p *phaseTimings) next(name string) {
	now := time.Now()
	if p.name != "" {
		p.fields = append(p.fields, slog.Duration(p.name, now.Sub(p.start)))
	}
	p.name, p.start = name, now
}

// finish ends the final phase and returns the fields for the caller to log.
func (p *phaseTimings) finish() []slog.Attr {
	p.next("")
	return p.fields
}

type shard struct {
	RepoID        uint32
	RepoName      string
	Path          string
	ModTime       time.Time
	RepoTombstone bool
}

func getShards(dir string) map[uint32][]shard {
	d, err := os.Open(dir)
	if err != nil {
		slog.Debug("failed to get shards", "path", dir)
		return nil
	}
	defer d.Close()
	names, _ := d.Readdirnames(-1)
	sort.Strings(names)

	shards := make(map[uint32][]shard, len(names))
	for _, n := range names {
		path := filepath.Join(dir, n)
		fi, err := os.Stat(path)
		if err != nil {
			slog.Debug("stat failed", "error", err)
			continue
		}
		if fi.IsDir() || filepath.Ext(path) != ".zoekt" {
			continue
		}

		repos, _, err := index.ReadMetadataPathAlive(path)
		if err != nil {
			slog.Debug("failed to read shard", "error", err)
			continue
		}

		for _, repo := range repos {
			shards[repo.ID] = append(shards[repo.ID], shard{
				RepoID:        repo.ID,
				RepoName:      repo.Name,
				Path:          path,
				ModTime:       fi.ModTime(),
				RepoTombstone: repo.Tombstone,
			})
		}
	}
	return shards
}

// getTombstonedRepos return a map of tombstoned repositories in dir. If a
// repository is tombstoned in more than one compound shard, only the latest one,
// as determined by the date of the latest commit, is returned.
func getTombstonedRepos(dir string) map[uint32]shard {
	paths, err := filepath.Glob(filepath.Join(dir, "compound-*.zoekt"))
	if err != nil {
		return nil
	}
	if len(paths) == 0 {
		return nil
	}

	m := make(map[uint32]shard)

	for _, p := range paths {
		repos, _, err := index.ReadMetadataPath(p)
		if err != nil {
			continue
		}
		for _, repo := range repos {
			if !repo.Tombstone {
				continue
			}
			if v, ok := m[repo.ID]; ok && v.ModTime.After(repo.LatestCommitDate) {
				continue
			}
			m[repo.ID] = shard{
				RepoID:        repo.ID,
				RepoName:      repo.Name,
				Path:          p,
				ModTime:       repo.LatestCommitDate,
				RepoTombstone: repo.Tombstone,
			}
		}
	}
	return m
}

var incompleteRE = regexp.MustCompile(`\.zoekt[0-9]+(\.\w+)?$`)

func removeStaleShardFiles(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		slog.Debug("failed to remove stale shard files", "path", dir, "error", err)
		return
	}
	defer d.Close()

	names, _ := d.Readdirnames(-1)
	sort.Strings(names)

	for _, n := range names {
		path := filepath.Join(dir, n)
		kind := ""

		if incompleteRE.MatchString(n) {
			// Incomplete shard writes have a numeric suffix after .zoekt and
			// may also have a metadata suffix.
			kind = "incomplete shard"
		} else if strings.HasSuffix(n, ".zoekt.meta") &&
			!sortContainsString(names, strings.TrimSuffix(n, ".meta")) {
			// Metadata sidecars are orphaned when their corresponding shard
			// is not present in the directory.
			kind = "orphan metadata"
		} else {
			continue
		}

		if err := os.Remove(path); err != nil {
			slog.Debug("failed to remove stale shard file", "kind", kind, "path", path, "error", err)
		} else {
			slog.Debug("cleaned up stale shard file", "kind", kind, "path", path)
		}
	}
}

// sortContainsString reports whether a sorted list contains needle.
func sortContainsString(list []string, needle string) bool {
	i := sort.SearchStrings(list, needle)
	return i < len(list) && list[i] == needle
}

func removeAll(shards ...shard) {
	// Note on error handling here: We only expect this to fail due to
	// IsNotExist, which is fine. Additionally this shouldn't fail
	// partially. But if it does, and the file still exists, then we have the
	// potential for a partial index for a repo. However, this should be
	// exceedingly rare due to it being a mix of partial failure on something in
	// trash + an admin re-adding a repository.
	for _, shard := range shards {
		paths, err := index.IndexFilePaths(shard.Path)
		if err != nil {
			slog.Debug("failed to remove shard", "shard", shard.Path, "error", err)
		}
		for _, p := range paths {
			if err := os.Remove(p); err != nil {
				slog.Debug("failed to remove shard file", "path", p, "error", err)
			}
		}
	}
}

func moveAll(dstDir string, shards []shard) {
	for i, shard := range shards {
		paths, err := index.IndexFilePaths(shard.Path)
		if err != nil {
			slog.Error("failed to stat shard paths, deleting all shards", "repo", shard.RepoName, "error", err)
			removeAll(shards...)
			return
		}

		// Remove all files in dstDir for shard. This is to avoid cases like not
		// overwriting an old meta file.
		dstShard := shard
		dstShard.Path = filepath.Join(dstDir, filepath.Base(shard.Path))
		removeAll(dstShard)

		// HACK we do not yet support tombstones in compound shard. So we avoid
		// needing to deal with it by always deleting the whole compound shard.
		if strings.HasPrefix(filepath.Base(shard.Path), "compound-") {
			slog.Info("removing compound shard since we don't support tombstoning", "shard", shard.Path)
			removeAll(shard)
			continue
		}

		// Rename all paths, stop at first failure
		for _, p := range paths {
			dst := filepath.Join(dstDir, filepath.Base(p))
			err = os.Rename(p, dst)
			if err != nil {
				break
			}
		}

		if err != nil {
			slog.Error("failed to move shard, deleting all shards", "repo", shard.RepoName, "error", err)
			removeAll(dstShard) // some files may have moved to dst
			removeAll(shards...)
			return
		}

		// update shards so partial failure removes the dst path
		shards[i] = dstShard
	}
}

// consistentRepoName returns true if the list of shards have a unique
// repository name.
func consistentRepoName(shards []shard) bool {
	if len(shards) <= 1 {
		return true
	}
	name := shards[0].RepoName
	for _, shard := range shards[1:] {
		if shard.RepoName != name {
			return false
		}
	}
	return true
}

// maybeSetTombstone will call zoekt.SetTombstone for repoID if shards
// represents a compound shard. It returns true if shards represents a
// compound shard.
func maybeSetTombstone(shards []shard, repoID uint32) bool {
	// 1 repo can be split across many simple shards but it should only be contained
	// in 1 compound shard. Hence we check that len(shards)==1 and only consider the
	// shard at index 0.
	if len(shards) != 1 || !strings.HasPrefix(filepath.Base(shards[0].Path), "compound-") {
		return false
	}

	if err := index.SetTombstone(shards[0].Path, repoID); err != nil {
		slog.Error("failed to set tombstone, removing shard", "id", repoID, "shard", shards[0].Path, "error", err)
		_ = os.Remove(shards[0].Path)
	}
	return true
}

var metricVacuumRunning = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "index_vacuum_running",
	Help: "Set to 1 if indexserver's vacuum job is running.",
})

var metricNumberShards = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "index_number_shards",
	Help: "The number of total shards.",
})

var metricNumberCompoundShards = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "index_number_compound_shards",
	Help: "The number of compound shards.",
})

// vacuum removes tombstoned repos from compound shards and explodes compound
// shards below both the byte and repository minimums. Vacuum locks the index
// directory for each compound shard it vacuums.
func (s *Server) vacuum() {
	metricVacuumRunning.Set(1)
	defer metricVacuumRunning.Set(0)

	d, err := os.Open(s.IndexDir)
	if err != nil {
		return
	}
	defer d.Close()
	fns, _ := d.Readdirnames(-1)

	for _, fn := range fns {
		// We could run this over all shards, but based on our current setup, simple
		// shards won't have tombstones but instead will be moved to .trash.
		if !strings.HasPrefix(fn, "compound-") || !strings.HasSuffix(fn, ".zoekt") {
			continue
		}

		path := filepath.Join(s.IndexDir, fn)
		s.muIndexDir.Global(func() {
			info, err := os.Stat(path)
			if err != nil {
				slog.Error("vacuum stat failed", "error", err)
				return
			}

			explode := info.Size() < s.mergeOpts.minSizeBytes
			if explode && s.mergeOpts.targetSizeBytes > 0 {
				repos, _, err := index.ReadMetadataPathAlive(path)
				if err != nil && !errors.Is(err, index.ErrEmptyShard) {
					slog.Error("vacuum metadata failed", "shard", path, "error", err)
					return
				}
				// Apply the same min/target ratio to repository counts, so a
				// count-limited shard can lose some repos without being exploded.
				explode = float64(len(repos))/float64(index.MaxRepositoriesPerShard) <
					float64(s.mergeOpts.minSizeBytes)/float64(s.mergeOpts.targetSizeBytes)
			}
			if explode {
				cmd := exec.Command("zoekt-merge-index", "explode", path)
				b, err := cmd.CombinedOutput()
				if err != nil {
					slog.Error("failed to explode compound shard", "shard", path, "output", string(b), "error", err)
				} else {
					slog.Info("exploded compound shard", "shard", path)
				}
				return
			}

			_, err = removeTombstones(path)
			if err != nil {
				slog.Error("failed to remove tombstones", "shard", path, "error", err)
			}
		})
	}
}

var mockMerger func() error

// removeTombstones removes all tombstones from a compound shard at fn by merging
// the compound shard with itself.
func removeTombstones(fn string) ([]*zoekt.Repository, error) {
	var runMerge func() error
	if mockMerger != nil {
		runMerge = mockMerger
	} else {
		runMerge = exec.Command("zoekt-merge-index", "merge", fn).Run
	}

	repos, _, err := index.ReadMetadataPath(fn)
	if err != nil {
		return nil, fmt.Errorf("zoekt.ReadMetadataPath: %s", err)
	}

	var tombstones []*zoekt.Repository
	for _, r := range repos {
		if r.Tombstone {
			tombstones = append(tombstones, r)
		}
	}
	if len(tombstones) == 0 {
		return nil, nil
	}

	removeShard := func() {
		paths, err := index.IndexFilePaths(fn)
		if err != nil {
			return
		}
		for _, path := range paths {
			os.Remove(path)
		}
	}
	// Merging would write an empty compound shard that zoekt-webserver cannot
	// load. Removing the shard is all that is left to do.
	if len(tombstones) == len(repos) {
		removeShard()
		return tombstones, nil
	}
	err = runMerge()
	if err != nil {
		// Keep the shard. Its live repositories stay searchable and the next
		// vacuum retries.
		return nil, fmt.Errorf("runMerge: %s", err)
	}
	removeShard()
	return tombstones, nil
}
