package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/grafana/regexp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.uber.org/atomic"

	"github.com/sourcegraph/zoekt/index"
	"github.com/sourcegraph/zoekt/internal/tenant"
)

var metricShardMergingRunning = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "index_shard_merging_running",
	Help: "Set to 1 if indexserver's merge job is running.",
})

var metricShardMergingDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "index_shard_merging_duration_seconds",
	Help:    "The duration of 1 shard merge operation.",
	Buckets: prometheus.LinearBuckets(30, 30, 10),
}, []string{"error"})

func pickCandidates(shards []candidate, targetSizeBytes int64) compound {
	c := compound{}
	for _, shard := range shards {
		c.add(shard)
		// loadCandidates excludes compound shards, so each shard has one repo.
		if c.size >= targetSizeBytes || len(c.shards) >= index.MaxRepositoriesPerShard {
			return c
		}
	}
	return compound{}
}

var mergeRunning atomic.Bool

func defaultMergeCmd(args ...string) *exec.Cmd {
	// A repository-limited batch can exceed the OS command-line size limit.
	cmd := exec.Command("zoekt-merge-index", "merge", "-")
	cmd.Stdin = strings.NewReader(strings.Join(args, "\n"))
	return cmd
}

func defaultExplodeCmd(args ...string) *exec.Cmd {
	cmd := exec.Command("zoekt-merge-index", "explode")
	cmd.Args = append(cmd.Args, args...)
	return cmd
}

// doMerge drives the merge process. It holds the lock on s.indexDir for the
// duration of 1 merge, which might be several minutes, depending on the target
// size of the compound shard.
func (s *Server) doMerge() {
	s.merge(defaultMergeCmd)
}

// same as doMerge but with a configurable merge command.
func (s *Server) merge(mergeCmd func(args ...string) *exec.Cmd) {
	// Guard against the user triggering competing merge jobs with the debug
	// command.
	if !mergeRunning.CompareAndSwap(false, true) {
		slog.Info("merge already running")
		return
	}
	defer mergeRunning.Store(false)

	metricShardMergingRunning.Set(1)
	defer metricShardMergingRunning.Set(0)

	// We keep creating compound shards until we run out of shards to merge or until
	// we encounter an error during merging.
	next := true
	for next {
		next = false
		s.muIndexDir.Global(func() {
			candidates, excluded := loadCandidates(s.IndexDir, s.mergeOpts)
			slog.Info("loaded merge candidates", "candidates", len(candidates), "excluded", excluded)

			c := pickCandidates(candidates, s.mergeOpts.targetSizeBytes)
			if len(c.shards) <= 1 {
				slog.Info("could not find enough shards to build a compound shard")
				return
			}
			slog.Info("start merging", "count", len(c.shards), "size_bytes", c.size)

			var paths []string
			for _, p := range c.shards {
				paths = append(paths, p.path)
			}

			start := time.Now()

			cmd := mergeCmd(paths...)

			// zoekt-merge-index writes the full path of the new compound shard to stdout.
			stdoutBuf := &bytes.Buffer{}
			stderrBuf := &bytes.Buffer{}
			cmd.Stdout = stdoutBuf
			cmd.Stderr = stderrBuf

			err := cmd.Run()

			duration := time.Since(start)
			metricShardMergingDuration.WithLabelValues(strconv.FormatBool(err != nil)).Observe(duration.Seconds())
			if err != nil {
				slog.Error("failed to merge shards", "stdout", stdoutBuf.String(), "stderr", stderrBuf.String(), "duration", duration, "error", err)
				return
			}

			slog.Info("finished merging", "stdout", stdoutBuf.String(), "duration", duration)

			next = true
		})
	}
}

type candidate struct {
	path string

	// The size as reported by os.Stat.
	sizeBytes int64
}

// loadCandidates returns all shards eligible for merging.
func loadCandidates(dir string, opts mergeOpts) ([]candidate, int) {
	excluded := 0

	d, err := os.Open(dir)
	if err != nil {
		slog.Debug("failed to load candidates", "path", dir)
		return []candidate{}, excluded
	}
	defer d.Close()
	names, _ := d.Readdirnames(-1)

	candidates := make([]candidate, 0, len(names))
	for _, n := range names {
		path := filepath.Join(dir, n)

		fi, err := os.Stat(path)
		if err != nil {
			slog.Debug("stat failed", "path", n, "error", err)
			continue
		}

		if fi.IsDir() || filepath.Ext(path) != ".zoekt" {
			continue
		}

		if isExcluded(path, fi, opts) {
			excluded++
			continue
		}

		candidates = append(candidates, candidate{
			path:      path,
			sizeBytes: fi.Size(),
		})
	}
	return candidates, excluded
}

var reShard = regexp.MustCompile(`\.[0-9]{5}\.zoekt$`)

func hasMultipleShards(path string) bool {
	if !reShard.MatchString(path) {
		return false
	}
	secondShard := reShard.ReplaceAllString(path, ".00001.zoekt")
	_, err := os.Stat(secondShard)
	return !os.IsNotExist(err)
}

type mergeOpts struct {
	// targetSizeBytes is the target size in bytes for compound shards. The higher
	// the value the more repositories a compound shard will contain and the bigger
	// the potential for saving MEM. The savings in MEM come at the cost of a
	// degraded search performance.
	targetSizeBytes int64

	// Vacuum explodes shards below both minSizeBytes and the corresponding
	// minSizeBytes/targetSizeBytes fraction of the repository limit.
	minSizeBytes int64

	// vacuumInterval is how often indexserver scans compound shards to remove
	// tombstones.
	vacuumInterval time.Duration

	// mergeInterval defines how often indexserver runs the merge operation in
	// the index directory.
	mergeInterval time.Duration

	// number of days since the last commit until we consider the shard for
	// merging. For example, a value of 7 means that only repos that have been
	// inactive for 7 days will be considered for merging.
	minAgeDays int
}

// isExcluded returns true if a shard should not be merged, false otherwise.
//
// We need path and FileInfo because FileInfo does not contain the full path, see
// discussion here https://github.com/golang/go/issues/32300.
func isExcluded(path string, fi os.FileInfo, opts mergeOpts) bool {
	if hasMultipleShards(path) {
		return true
	}

	repos, _, err := index.ReadMetadataPath(path)
	if err != nil {
		slog.Debug("failed to load metadata", "path", fi.Name())
		return true
	}

	// Exclude compound shards from being merge targets. Why? We want repositories in a
	// compound shard to be ordered based on their priority. The easiest way to
	// enforce this is to delete the compound shard once it drops below a certain
	// size (handled by cleanup), reindex the repositories and merge them with other
	// shards in the correct order.
	if len(repos) > 1 {
		return true
	}

	if repos[0].LatestCommitDate.After(time.Now().AddDate(0, 0, -opts.minAgeDays)) {
		return true
	}

	return false
}

type compound struct {
	shards []candidate
	size   int64
}

func (c *compound) add(cand candidate) {
	c.shards = append(c.shards, cand)
	c.size += cand.sizeBytes
}

// explodeTenantCompoundShards explodes all compound shards that have repos from
// the tenant in question. The caller must hold the global lock.
func (s *Server) explodeTenantCompoundShards(ctx context.Context, explodeFunc func(path string) error) error {
	tnt, err := tenant.FromContext(ctx)
	if err != nil {
		return err
	}

	paths, err := filepath.Glob(filepath.Join(s.IndexDir, "compound-*.zoekt"))
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return nil
	}

nextCompoundShard:
	for _, path := range paths {
		// We don't use ReadMetadataPathAlive because we want to detect
		// tombstoned repos, too.
		repos, _, err := index.ReadMetadataPath(path)
		if err != nil {
			return err
		}
		for _, repo := range repos {
			if repo.TenantID == tnt.ID() {
				err := explodeFunc(path)
				if err != nil {
					return err
				}

				continue nextCompoundShard
			}
		}
	}
	return nil
}
