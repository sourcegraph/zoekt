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

// Package index contains logic for building Zoekt indexes. NOTE: this package is not considered
// part of the public API, and it is not recommended to rely on it in external code.
package index

import (
	"crypto/sha1"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/pprof"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/rs/xid"

	"maps"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/internal/ctags"
	"github.com/sourcegraph/zoekt/internal/tenant"
)

var DefaultDir = filepath.Join(os.Getenv("HOME"), ".zoekt")

// Branch describes a single branch version.
type Branch struct {
	Name    string
	Version string
}

// Options sets options for the index building.
type Options struct {
	// IndexDir is a directory that holds *.zoekt index files.
	IndexDir string

	// ShardPrefixOverride sets the prefix for shards name
	ShardPrefixOverride string

	// SizeMax is the maximum file size
	SizeMax int

	// Parallelism is the maximum number of shards to index in parallel
	Parallelism int

	// ShardMax sets the maximum corpus size for a single shard
	ShardMax int

	// TrigramMax sets the maximum number of distinct trigrams per document.
	TrigramMax int

	// RepositoryDescription holds names and URLs for the repository.
	RepositoryDescription zoekt.Repository

	// SubRepositories is a path => sub repository map.
	SubRepositories map[string]*zoekt.Repository

	// DisableCTags disables the generation of ctags metadata.
	DisableCTags bool

	// CtagsPath is the path to the ctags binary to run, or empty
	// if a valid binary couldn't be found.
	CTagsPath string

	// Same as CTagsPath but for scip-ctags
	ScipCTagsPath string

	// If set, ctags binaries must be available and non-timeout parser errors
	// fail indexing. Per-file parsing timeouts are skipped.
	CTagsMustSucceed bool

	// LargeFiles is a slice of glob patterns, including ** for any number
	// of directories, where matching file paths should be indexed
	// regardless of their size. Paths and patterns always use forward slashes
	// as separators. The full pattern syntax is here:
	// https://github.com/bmatcuk/doublestar/tree/v4#patterns.
	LargeFiles []string

	// IsDelta is true if this run contains only the changed documents since the
	// last run.
	IsDelta bool

	// DeltaBase, if set, describes the shards of the repository's existing
	// index for a delta build, in place of shard files in IndexDir, such as
	// when the shards are in object storage. The build reads neither those
	// shards nor their metadata from disk: it numbers its new shards after
	// them and writes each base shard's updated metadata to its path plus
	// ".meta". Without the shard files it cannot tell which files each one
	// holds, so every base shard records every changed or removed file as a
	// file tombstone; a tombstone for a file a shard lacks has no effect.
	// It is ignored by builds that are not delta builds.
	DeltaBase []DeltaBaseShard

	// changedOrRemovedFiles is a list of file paths that have been changed or removed
	// since the last indexing job for this repository. These files will be tombstoned
	// in the older shards for this repository.
	changedOrRemovedFiles []string

	LanguageMap ctags.LanguageMap

	// ShardMerging is true if builder should respect compound shards. This is a
	// Sourcegraph specific option.
	ShardMerging bool

	// HeapProfileTriggerBytes is the heap allocation in bytes that will trigger a memory profile. If 0, no memory profile
	// will be triggered. Note this trigger looks at total heap allocation (which includes both inuse and garbage objects).
	//
	// Profiles will be written to files named `index-memory.prof.n` in the index directory. No more than 10 files are written.
	//
	// Note: heap checking is "best effort", and it's possible for the process to OOM without triggering the heap profile.
	HeapProfileTriggerBytes uint64
}

// HashOptions contains only the options in Options that upon modification leads to IndexState of IndexStateMismatch during the next index building.
type HashOptions struct {
	sizeMax          int
	disableCTags     bool
	ctagsPath        string
	cTagsMustSucceed bool
	largeFiles       []string
}

func (o *Options) HashOptions() HashOptions {
	return HashOptions{
		sizeMax:          o.SizeMax,
		disableCTags:     o.DisableCTags,
		ctagsPath:        o.CTagsPath,
		cTagsMustSucceed: o.CTagsMustSucceed,
		largeFiles:       o.LargeFiles,
	}
}

func (o *Options) GetHash() string {
	h := o.HashOptions()
	hasher := sha1.New()

	hasher.Write([]byte(h.ctagsPath))
	hasher.Write(fmt.Appendf(nil, "%t", h.cTagsMustSucceed))
	hasher.Write(fmt.Appendf(nil, "%d", h.sizeMax))
	hasher.Write(fmt.Appendf(nil, "%q", h.largeFiles))
	hasher.Write(fmt.Appendf(nil, "%t", h.disableCTags))

	return fmt.Sprintf("%x", hasher.Sum(nil))
}

type largeFilesFlag struct{ *Options }

func (f largeFilesFlag) String() string {
	// From flag.Value documentation:
	//
	// The flag package may call the String method with a zero-valued receiver,
	// such as a nil pointer.
	if f.Options == nil {
		return ""
	}
	s := append([]string{""}, f.LargeFiles...)
	return strings.Join(s, "-large_file ")
}

func (f largeFilesFlag) Set(value string) error {
	f.LargeFiles = append(f.LargeFiles, value)
	return nil
}

// Flags adds flags for build options to fs. It is the "inverse" of Args.
func (o *Options) Flags(fs *flag.FlagSet) {
	x := *o
	x.SetDefaults()
	fs.IntVar(&o.SizeMax, "file_limit", x.SizeMax, "maximum file size")
	fs.IntVar(&o.TrigramMax, "max_trigram_count", x.TrigramMax, "maximum number of trigrams per document")
	fs.IntVar(&o.ShardMax, "shard_limit", x.ShardMax, "maximum corpus size for a shard")
	fs.IntVar(&o.Parallelism, "parallelism", x.Parallelism, "maximum number of parallel indexing processes.")
	fs.StringVar(&o.IndexDir, "index", x.IndexDir, "directory for search indices")
	fs.StringVar(&o.ShardPrefixOverride, "shard_prefix_override", x.ShardPrefixOverride, "prefix for shard name")
	fs.BoolVar(&o.CTagsMustSucceed, "require_ctags", x.CTagsMustSucceed, "If set, ctags calls must succeed.")
	fs.Var(largeFilesFlag{o}, "large_file", "A glob pattern where matching files are to be index regardless of their size. You can add multiple patterns by setting this more than once.")

	// Sourcegraph specific
	fs.BoolVar(&o.DisableCTags, "disable_ctags", x.DisableCTags, "If set, ctags will not be called.")
	fs.BoolVar(&o.ShardMerging, "shard_merging", x.ShardMerging, "If set, builder will respect compound shards.")
}

// Args generates command line arguments for o. It is the "inverse" of Flags.
func (o *Options) Args() []string {
	var args []string

	if o.SizeMax != 0 {
		args = append(args, "-file_limit", strconv.Itoa(o.SizeMax))
	}

	if o.TrigramMax != 0 {
		args = append(args, "-max_trigram_count", strconv.Itoa(o.TrigramMax))
	}

	if o.ShardMax != 0 {
		args = append(args, "-shard_limit", strconv.Itoa(o.ShardMax))
	}

	if o.Parallelism != 0 {
		args = append(args, "-parallelism", strconv.Itoa(o.Parallelism))
	}

	if o.IndexDir != "" {
		args = append(args, "-index", o.IndexDir)
	}

	if o.ShardPrefixOverride != "" {
		args = append(args, "-shard_prefix_override", o.ShardPrefixOverride)
	}

	if o.CTagsMustSucceed {
		args = append(args, "-require_ctags")
	}

	for _, a := range o.LargeFiles {
		args = append(args, "-large_file", a)
	}

	// Sourcegraph specific
	if o.DisableCTags {
		args = append(args, "-disable_ctags")
	}

	if o.ShardMerging {
		args = append(args, "-shard_merging")
	}

	return args
}

// Builder manages (parallel) creation of uniformly sized shards. The
// builder buffers up documents until it collects enough documents and
// then builds a shard and writes.
type Builder struct {
	opts     Options
	throttle chan int

	nextShardNum int
	todo         []*Document
	docChecker   DocChecker
	size         int

	parserBins ctags.ParserBinMap
	building   sync.WaitGroup

	errMu      sync.Mutex
	buildError error

	// canceled is closed by Cancel.
	canceled   chan struct{}
	cancelOnce sync.Once

	// temp name => final name for finished shards. We only rename
	// them once all shards succeed to avoid Frankstein corpuses.
	finishedShards map[string]string

	// indexTime is set by tests for doing reproducible builds.
	indexTime time.Time

	// heapProfileMu is used to ensure that only one memory profile is written at a time
	heapProfileMu  sync.Mutex
	heapProfileNum int

	// a sortable 20 chars long id.
	id string

	finishCalled bool

	// postingsPool reuses postingsBuilder instances across shard builds,
	// retaining their map and slice allocations to avoid repeated
	// memclr/madvise overhead.
	postingsPool sync.Pool
}

type finishedShard struct {
	temp, final string
}

func checkCTags() string {
	if ctags := os.Getenv("CTAGS_COMMAND"); ctags != "" {
		return ctags
	}

	if ctags, err := exec.LookPath("universal-ctags"); err == nil {
		return ctags
	}

	return ""
}

func checkScipCTags() string {
	if ctags := os.Getenv("SCIP_CTAGS_COMMAND"); ctags != "" {
		return ctags
	}

	if ctags, err := exec.LookPath("scip-ctags"); err == nil {
		return ctags
	}

	return ""
}

// SetDefaults sets reasonable default options.
func (o *Options) SetDefaults() {
	if o.CTagsPath == "" && !o.DisableCTags {
		o.CTagsPath = checkCTags()
	}

	if o.ScipCTagsPath == "" && !o.DisableCTags {
		o.ScipCTagsPath = checkScipCTags()
	}

	if o.Parallelism == 0 {
		o.Parallelism = 4
	}
	if o.SizeMax == 0 {
		o.SizeMax = 2 << 20
	}
	if o.ShardMax == 0 {
		o.ShardMax = 100 << 20
	}
	if o.TrigramMax == 0 {
		o.TrigramMax = 20000
	}

	if o.RepositoryDescription.Name == "" && o.RepositoryDescription.URL != "" {
		parsed, _ := url.Parse(o.RepositoryDescription.URL)
		if parsed != nil {
			o.RepositoryDescription.Name = path.Join(parsed.Host, parsed.Path)
		}
	}
}

// ShardName returns the name the given index shard.
func (o *Options) shardName(n int) string {
	return o.shardNameVersion(IndexFormatVersion, n)
}

func (o *Options) shardNameVersion(version, n int) string {
	prefix := o.ShardPrefixOverride // ShardPrefixOverride takes precedence to support custom shard naming strategies

	if prefix == "" {
		// Sourcegraph specific: We use IDs in shard names on multi-tenant
		// instances to prevent conflicts.
		if tenant.UseIDBasedShardNames() {
			prefix = fmt.Sprintf("%09d_%09d", o.RepositoryDescription.TenantID, o.RepositoryDescription.ID)
		} else {
			prefix = o.RepositoryDescription.Name
		}
	}

	return shardName(o.IndexDir, prefix, version, n)
}

type IndexState string

const (
	IndexStateMissing IndexState = "missing"
	IndexStateCorrupt IndexState = "corrupt"
	IndexStateVersion IndexState = "version-mismatch"
	IndexStateOption  IndexState = "option-mismatch"
	IndexStateMeta    IndexState = "meta-mismatch"
	IndexStateContent IndexState = "content-mismatch"
	IndexStateEqual   IndexState = "equal"
)

var readVersions = []struct {
	IndexFormatVersion int
	FeatureVersion     int
}{{
	IndexFormatVersion: IndexFormatVersion,
	FeatureVersion:     FeatureVersion,
}, {
	IndexFormatVersion: NextIndexFormatVersion,
	FeatureVersion:     FeatureVersion,
}}

// IncrementalSkipIndexing returns true if the index present on disk matches
// the build options.
func (o *Options) IncrementalSkipIndexing() bool {
	state, _ := o.IndexState()
	return state == IndexStateEqual
}

// IndexState checks how the index present on disk compares to the build
// options and returns the IndexState and the name of the first shard.
func (o *Options) IndexState() (IndexState, string) {
	first, version := o.findShard()
	if first == "" {
		return IndexStateMissing, first
	}
	hash := o.GetHash()
	state := o.shardState(first, hash)
	if version == 0 {
		return state, first
	}

	// A shrink publishes zero before retiring the old tail. Check consecutive
	// siblings without scanning the entire index directory on every sync.
	for i := 1; state == IndexStateEqual || state == IndexStateMeta; i++ {
		path := o.shardNameVersion(version, i)
		// Opening a non-regular sibling (e.g. a named pipe) may block.
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			break
		}
		// Only shard zero determines whether mutable metadata needs updating.
		if other := o.shardState(path, hash); other != IndexStateEqual && other != IndexStateMeta {
			state = other
		}
	}
	return state, first
}

func (o *Options) shardState(fn, hash string) IndexState {
	repos, index, err := ReadMetadataPathAlive(fn)
	if os.IsNotExist(err) {
		return IndexStateMissing
	} else if err != nil {
		return IndexStateCorrupt
	}
	for _, v := range readVersions {
		if v.IndexFormatVersion == index.IndexFormatVersion && v.FeatureVersion != index.IndexFeatureVersion {
			return IndexStateVersion
		}
	}

	var repo *zoekt.Repository
	for _, cand := range repos {
		if cand.Name == o.RepositoryDescription.Name {
			repo = cand
			break
		}
	}

	if repo == nil {
		return IndexStateCorrupt
	}

	if repo.IndexOptions != hash {
		return IndexStateOption
	}

	if !reflect.DeepEqual(repo.Branches, o.RepositoryDescription.Branches) {
		return IndexStateContent
	}

	// We can mutate repo since it lives in the scope of this function call.
	if updated, err := repo.MergeMutable(&o.RepositoryDescription); err != nil {
		// non-nil err means we are trying to update an immutable field =>
		// reindex content.
		slog.Warn("immutable field changed, requires re-index", "error", err)
		return IndexStateContent
	} else if updated {
		return IndexStateMeta
	}

	return IndexStateEqual
}

// DeltaBaseShard is a shard of a repository's existing index that a delta
// build stacks on without reading it.
type DeltaBaseShard struct {
	// Path is the shard's path in the build's IndexDir. The file need not
	// exist.
	Path string
	// Repository is the shard's current repository metadata: the metadata
	// embedded in the shard, or its ".meta" sidecar if it has one.
	Repository zoekt.Repository
}

// deltaBase reports whether a delta build uses DeltaBase instead of the
// shards in IndexDir.
func (o *Options) deltaBase() bool {
	return o.IsDelta && len(o.DeltaBase) > 0
}

// FindRepositoryMetadata returns the index metadata for the repository
// specified in the options. 'ok' is false if the repository's metadata
// couldn't be found or if an error occurred.
func (o *Options) FindRepositoryMetadata() (repository *zoekt.Repository, metadata *zoekt.IndexMetadata, ok bool, err error) {
	if o.deltaBase() {
		r := o.DeltaBase[0].Repository
		return &r, nil, true, nil
	}
	shard, _ := o.findShard()
	if shard == "" {
		return nil, nil, false, nil
	}

	repositories, metadata, err := ReadMetadataPathAlive(shard)
	if err != nil {
		return nil, nil, false, fmt.Errorf("reading metadata for shard %q: %w", shard, err)
	}

	ID := o.RepositoryDescription.ID
	for _, r := range repositories {
		// compound shards contain multiple repositories, so we
		// have to pick only the one we're looking for
		if r.ID == ID {
			return r, metadata, true, nil
		}
	}

	// If we're here, then we're somehow in a state where we found a matching
	// shard that's missing the repository metadata we're looking for. This
	// should never happen.
	name := o.RepositoryDescription.Name
	return nil, nil, false, fmt.Errorf("matching shard %q doesn't contain metadata for repo id %d (%q)", shard, ID, name)
}

// findShard returns shard zero and its format version, or version zero for a compound shard.
func (o *Options) findShard() (string, int) {
	for _, v := range readVersions {
		fn := o.shardNameVersion(v.IndexFormatVersion, 0)
		if _, err := os.Stat(fn); err == nil {
			return fn, v.IndexFormatVersion
		}
	}

	// Brute force finding the shard in compound shards. We should only hit this
	// code path for repositories that don't exist yet or are in compound shards.
	return o.findCompoundShard(), 0
}

func (o *Options) findCompoundShard() string {
	compoundShards, err := filepath.Glob(filepath.Join(o.IndexDir, "compound-*.zoekt"))
	if err != nil {
		return ""
	}
	for _, fn := range compoundShards {
		if containsRepo(fn, o.RepositoryDescription.ID) {
			return fn
		}
	}

	return ""
}

// FindAllShards returns the supplied delta base, consecutive simple shards,
// or a matching compound shard.
func (o *Options) FindAllShards() []string {
	shards, _ := o.findAllShards()
	return shards
}

// findAllShards also returns the format version for simple shards on disk.
func (o *Options) findAllShards() ([]string, int) {
	if o.deltaBase() {
		paths := make([]string, len(o.DeltaBase))
		for i, s := range o.DeltaBase {
			paths[i] = s.Path
		}
		return paths, 0
	}
	first, version := o.findShard()
	if first == "" {
		return nil, 0
	}
	shards := []string{first}
	if version != 0 {
		for i := 1; ; i++ {
			fn := o.shardNameVersion(version, i)
			if _, err := os.Stat(fn); err != nil {
				break
			}
			shards = append(shards, fn)
		}
	}
	return shards, version
}

// A previous build may have removed lower-numbered shards first. Look
// beyond the contiguous prefix only when retiring old simple shards.
func (o *Options) pathsPastGap(zero string, version, count int) ([]string, error) {
	dir := filepath.Dir(zero)
	d, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	prefix := strings.TrimSuffix(filepath.Base(zero), "00000.zoekt")
	var paths []string
	for {
		names, err := d.Readdirnames(256)
		if err == io.EOF {
			return paths, nil
		}
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".zoekt") {
				continue
			}
			n := shardNumber(name)
			if n < count {
				continue
			}
			path := o.shardNameVersion(version, n)
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
				paths = append(paths, path)
				meta := path + ".meta"
				if info, err := os.Stat(meta); err == nil && info.Mode().IsRegular() {
					paths = append(paths, meta)
				}
			}
		}
	}
}

func shardNumber(path string) int {
	name := strings.TrimSuffix(strings.TrimSuffix(path, ".meta"), ".zoekt")
	n, err := strconv.Atoi(name[strings.LastIndexByte(name, '.')+1:])
	if err != nil { // Compound shard names need not have a shard number.
		return 0
	}
	return n
}

// IgnoreSizeMax determines whether the max size should be ignored.
func (o *Options) IgnoreSizeMax(name string) bool {
	// A pattern match will override preceding pattern matches.
	for _, v := range slices.Backward(o.LargeFiles) {
		pattern := strings.TrimSpace(v)
		negated, validatedPattern := checkIsNegatePattern(pattern)

		if m, _ := doublestar.Match(validatedPattern, filepath.ToSlash(name)); m {
			if negated {
				return false
			} else {
				return true
			}
		}
	}

	return false
}

// SkipTooLarge reports whether a document of the given size should be
// skipped as too large. Documents over math.MaxInt32 bytes are always skipped,
// even when LargeFiles matches: shards store sizes and offsets as uint32, and
// we would otherwise read the whole document into memory.
func (o *Options) SkipTooLarge(name string, size int64) bool {
	if size > math.MaxInt32 {
		return true
	}
	return size > int64(o.SizeMax) && !o.IgnoreSizeMax(name)
}

func checkIsNegatePattern(pattern string) (bool, string) {
	negate := "!"

	// if negated then strip prefix meta character which identifies negated filter pattern
	if strings.HasPrefix(pattern, negate) {
		return true, pattern[len(negate):]
	}

	return false, pattern
}

// NewBuilder creates a new Builder instance.
func NewBuilder(opts Options) (*Builder, error) {
	opts.SetDefaults()
	if opts.RepositoryDescription.Name == "" {
		return nil, fmt.Errorf("builder: must set Name")
	}

	b := &Builder{
		opts:           opts,
		throttle:       make(chan int, opts.Parallelism),
		finishedShards: map[string]string{},
		canceled:       make(chan struct{}),
	}

	parserBins, err := ctags.NewParserBinMap(
		b.opts.CTagsPath,
		b.opts.ScipCTagsPath,
		opts.LanguageMap,
		b.opts.CTagsMustSucceed,
	)
	if err != nil {
		return nil, err
	}

	b.parserBins = parserBins

	if opts.IsDelta {
		// Delta shards build on top of previously existing shards.
		// As a consequence, the shardNum for delta shards starts from
		// the number following the most recently generated shard - not 0.
		//
		// Using this numbering scheme allows all the shards to be
		// discovered as a set.
		shards := b.opts.FindAllShards()
		b.nextShardNum = len(shards) // shards are zero indexed, so len() provides the next number after the last one
	}

	if _, err := b.newShardBuilder(); err != nil {
		return nil, err
	}

	now := time.Now()
	b.indexTime = now
	b.id = xid.NewWithTime(now).String()

	return b, nil
}

// AddFile is a convenience wrapper for the Add method
func (b *Builder) AddFile(name string, content []byte) error {
	return b.Add(Document{Name: name, Content: content})
}

func (b *Builder) Add(doc Document) error {
	if b.finishCalled {
		return nil
	}

	allowLargeFile := b.opts.IgnoreSizeMax(doc.Name)
	if b.opts.SkipTooLarge(doc.Name, int64(len(doc.Content))) {
		// We could pass the document on to the shardbuilder, but if
		// we pass through a part of the source tree with binary/large
		// files, the corresponding shard would be mostly empty, so
		// insert a reason here too.
		doc.SkipReason = SkipReasonTooLarge
	} else if skip := b.docChecker.Check(doc.Content, b.opts.TrigramMax, allowLargeFile); skip != SkipReasonNone {
		doc.SkipReason = skip
	}

	// Pre-compute file category and language while content is still
	// available, before content is dropped for skipped documents.
	DetermineFileCategory(&doc)
	DetermineLanguageIfUnknown(&doc)

	if doc.SkipReason == SkipReasonNone {
		b.size += len(doc.Name) + len(doc.Content)
	} else {
		b.size += len(doc.Name)
		// Drop the content if we are skipping the document. Skipped content is not counted towards the
		// shard size limit, so otherwise we might buffer too much data in memory before flushing.
		doc.Content = nil
	}

	b.todo = append(b.todo, &doc)

	if b.size > b.opts.ShardMax {
		return b.flush()
	}

	return nil
}

// MarkFileAsChangedOrRemoved indicates that the file specified by the given path
// has been changed or removed since the last indexing job for this repository.
//
// If this build is a delta build, these files will be tombstoned in the older shards for this repository.
func (b *Builder) MarkFileAsChangedOrRemoved(path string) {
	b.opts.changedOrRemovedFiles = append(b.opts.changedOrRemovedFiles, path)
}

// Abort discards buffered documents, waits for shard builds to complete, and
// removes their temporary files without publishing them or changing the old index.
// After Abort, Add and Finish do no further work. It is safe to call Abort
// multiple times, including after Finish.
func (b *Builder) Abort() {
	b.finishCalled = true
	b.todo = nil
	b.building.Wait()
	for tmp := range b.finishedShards {
		if err := os.Remove(tmp); err != nil && !os.IsNotExist(err) {
			slog.Warn("removing temporary shard after abort failed", "shard", tmp, "error", err)
		}
	}
	b.finishedShards = nil
}

// errBuildCanceled is the build error after Cancel.
var errBuildCanceled = errors.New("shard build canceled")

// Cancel makes shard builds in progress stop at their next document and
// fail, so that a following Abort or Finish returns promptly instead of
// waiting for symbol parsing and shard writing. Unlike the other methods, it
// is safe to call from any goroutine, any number of times. The caller must
// still call Abort.
func (b *Builder) Cancel() {
	b.cancelOnce.Do(func() { close(b.canceled) })
}

func (b *Builder) isCanceled() bool {
	select {
	case <-b.canceled:
		return true
	default:
		return false
	}
}

// Finish creates a last shard from the buffered documents, and clears
// stale shards from previous runs. Either Finish or Abort must be called to
// ensure cleanup. Use Abort if input could not be read completely.
//
// A failed publication can leave a mix of old and new shards until a retry.
// It is safe to call Finish() multiple times.
func (b *Builder) Finish() error {
	if b.finishCalled {
		return b.buildError
	}

	b.finishCalled = true

	b.flush()
	b.building.Wait()

	if b.buildError != nil {
		b.Abort()
		return b.buildError
	}

	// map of temporary -> final names for all updated shards + shard metadata files
	artifactPaths := make(map[string]string)
	maps.Copy(artifactPaths, b.finishedShards)

	oldShards, version := b.opts.findAllShards()

	if b.opts.IsDelta {
		// Delta shard builds need to update FileTombstone and branch commit information for all
		// existing shards
		for i, shard := range oldShards {
			var repository *zoekt.Repository
			if b.opts.deltaBase() {
				r := b.opts.DeltaBase[i].Repository
				r.FileTombstones = maps.Clone(r.FileTombstones)
				repository = &r
			} else {
				repositories, _, err := ReadMetadataPathAlive(shard)
				if err != nil {
					return fmt.Errorf("reading metadata from shard %q: %w", shard, err)
				}

				if len(repositories) > 1 {
					return fmt.Errorf("delta shard builds don't support repositories contained in compound shards (shard %q)", shard)
				}

				if len(repositories) == 0 {
					return fmt.Errorf("failed to update repository metadata for shard %q - shard contains no repositories", shard)
				}

				repository = repositories[0]
			}
			if repository.ID != b.opts.RepositoryDescription.ID {
				return fmt.Errorf("shard %q doesn't contain repository ID %d (%q)", shard, b.opts.RepositoryDescription.ID, b.opts.RepositoryDescription.Name)
			}

			if len(b.opts.changedOrRemovedFiles) > 0 && repository.FileTombstones == nil {
				repository.FileTombstones = make(map[string]struct{}, len(b.opts.changedOrRemovedFiles))
			}

			for _, f := range b.opts.changedOrRemovedFiles {
				repository.FileTombstones[f] = struct{}{}
			}

			if !BranchNamesEqual(repository.Branches, b.opts.RepositoryDescription.Branches) {
				return deltaBranchSetError{
					shardName: shard,
					old:       repository.Branches,
					new:       b.opts.RepositoryDescription.Branches,
				}
			}

			if b.opts.GetHash() != repository.IndexOptions {
				return &deltaIndexOptionsMismatchError{
					shardName:  shard,
					newOptions: b.opts.HashOptions(),
				}
			}

			if len(repository.FileTombstones) > 0 && !b.opts.deltaBase() {
				filteredTombstones, err := filterShardFileTombstones(shard, repository.FileTombstones)
				if err != nil {
					return fmt.Errorf("filtering file tombstones for shard %q: %w", shard, err)
				}
				repository.FileTombstones = filteredTombstones
			}

			repository.Branches = b.opts.RepositoryDescription.Branches

			repository.LatestCommitDate = b.opts.RepositoryDescription.LatestCommitDate

			repository.Metadata = b.opts.RepositoryDescription.Metadata

			tempPath, finalPath, err := JsonMarshalRepoMetaTemp(shard, repository)
			if err != nil {
				return fmt.Errorf("writing repository metadta for shard %q: %w", shard, err)
			}

			artifactPaths[tempPath] = finalPath
		}
	}

	// We mark finished shards as empty when we successfully finish. Return now
	// to allow call sites to call Finish idempotently.
	if len(artifactPaths) == 0 {
		return b.buildError
	}

	// Collect a map of the old shards on disk. For each new shard we replace we
	// delete it from toDelete. Anything remaining in toDelete will be removed
	// after we have renamed everything into place.

	var toDelete map[string]struct{}
	if !b.opts.IsDelta {
		toDelete = make(map[string]struct{})
		if version != 0 {
			// Gap recovery is best-effort: publication only requires access
			// to known paths, not permission to list the directory.
			paths, err := b.opts.pathsPastGap(oldShards[0], version, len(oldShards))
			if err != nil {
				slog.Warn("failed to scan for shards beyond a gap", "error", err)
			}
			for _, p := range paths {
				toDelete[p] = struct{}{}
			}
		}
		for _, name := range oldShards {
			paths, err := IndexFilePaths(name)
			if err != nil {
				b.buildError = fmt.Errorf("failed to find old paths for %s: %w", name, err)
				for tmp := range artifactPaths {
					if err := os.Remove(tmp); err != nil && !os.IsNotExist(err) {
						slog.Warn("removing incomplete shard artifact failed", "path", tmp, "error", err)
					}
				}
				b.finishedShards = map[string]string{}
				return b.buildError
			}
			for _, p := range paths {
				toDelete[p] = struct{}{}
			}
		}
	}

	type publicationArtifact struct {
		finishedShard
		isMeta, isShardZero bool
		shardNum            int
	}
	artifacts := make([]publicationArtifact, 0, len(artifactPaths))
	for tmp, final := range artifactPaths {
		isMeta := strings.HasSuffix(final, ".meta")
		shardNum := shardNumber(final)
		artifacts = append(artifacts, publicationArtifact{finishedShard{tmp, final}, isMeta, shardNum == 0, shardNum})
	}
	// Publish data before metadata, ascending with shard zero last for discovery and indexing decisions.
	sort.Slice(artifacts, func(i, j int) bool {
		a, b := artifacts[i], artifacts[j]
		if a.isMeta != b.isMeta {
			return !a.isMeta
		}
		if a.isShardZero != b.isShardZero {
			return !a.isShardZero
		}
		return a.shardNum < b.shardNum
	})

	hadShardZero := len(oldShards) > 0 && oldShards[0] == b.opts.shardName(0)
	renamed := 0
	for _, artifact := range artifacts {
		if err := os.Rename(artifact.temp, artifact.final); err != nil {
			b.buildError = err
			break
		}
		renamed++
		delete(toDelete, artifact.final)
		if !artifact.isMeta {
			// The old sidecar overrides embedded metadata. Remove it only
			// after replacing its shard, even if a later rename fails.
			meta := artifact.final + ".meta"
			if err := os.Remove(meta); err != nil && !os.IsNotExist(err) {
				b.buildError = err
				break
			}
			delete(toDelete, meta)
		}
	}

	b.finishedShards = map[string]string{}

	// Keep un-replaced prior shards live if publication failed. Without a prior
	// simple shard zero, remove new data too: a smaller retry cannot discover
	// and retire it. Replacements of an existing simple index are not rolled back.
	if b.buildError != nil {
		for i, artifact := range artifacts {
			paths := []string{artifact.temp, artifact.final}
			if hadShardZero || i >= renamed || artifact.isMeta {
				paths = paths[:1]
			}
			for _, p := range paths {
				if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
					slog.Warn("removing incomplete shard artifact failed", "path", p, "error", err)
				}
			}
		}
		return b.buildError
	}

	// Remove the highest numbers first so an interruption doesn't create
	// gaps. For each shard, remove the data before its sidecar.
	paths := slices.Collect(maps.Keys(toDelete))
	sort.Slice(paths, func(i, j int) bool {
		a, b := shardNumber(paths[i]), shardNumber(paths[j])
		if a == b {
			return paths[i] < paths[j]
		}
		return a > b
	})
	var keepMeta string
	for _, p := range paths {
		if p == keepMeta {
			continue
		}
		// A known simple index can also have a compound- name.
		if b.opts.ShardMerging && !hadShardZero && strings.HasPrefix(filepath.Base(p), "compound-") {
			if !strings.HasSuffix(p, ".zoekt") {
				continue
			}
			err := SetTombstone(p, b.opts.RepositoryDescription.ID)
			b.buildError = err
			continue
		}
		slog.Info("removing old shard file", "shard", p)
		if err := os.Remove(p); err != nil {
			if version != 0 && shardNumber(p) >= len(oldShards) {
				// The shard may still be searchable and need its tombstones.
				keepMeta = p + ".meta"
				slog.Warn("failed to remove shard file beyond a gap", "shard", p, "error", err)
				continue
			}
			b.buildError = err
			break
		}
	}

	return b.buildError
}

// BranchNamesEqual compares the given zoekt.RepositoryBranch slices, and returns true
// iff both slices specify the same set of branch names in the same order.
func BranchNamesEqual(a, b []zoekt.RepositoryBranch) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		x, y := a[i], b[i]
		if x.Name != y.Name {
			return false
		}
	}

	return true
}

func (b *Builder) flush() error {
	todo := b.todo
	b.todo = nil
	b.size = 0
	b.errMu.Lock()
	defer b.errMu.Unlock()
	if b.buildError != nil {
		return b.buildError
	}

	hasShard := b.nextShardNum > 0
	if len(todo) == 0 && hasShard {
		return nil
	}

	shard := b.nextShardNum
	b.nextShardNum++

	if b.opts.Parallelism > 1 {
		b.building.Add(1)
		select {
		case b.throttle <- 1:
		case <-b.canceled:
			b.building.Done()
			b.buildError = errBuildCanceled
			return b.buildError
		}
		go func() {
			done, err := b.buildShard(todo, shard)
			<-b.throttle

			b.errMu.Lock()
			defer b.errMu.Unlock()
			if err != nil && b.buildError == nil {
				b.buildError = err
			}
			if err == nil {
				b.finishedShards[done.temp] = done.final
			}
			b.building.Done()
		}()
	} else {
		// No goroutines when we're not parallel. This
		// simplifies memory profiling.
		done, err := b.buildShard(todo, shard)
		b.buildError = err
		if err == nil {
			b.finishedShards[done.temp] = done.final
		}

		return b.buildError
	}

	return nil
}

// map [0,inf) to [0,1) monotonically
func squashRange(j int) float64 {
	x := float64(j)
	return x / (1 + x)
}

type rankedDoc struct {
	*Document
	rank []float64
}

// rank returns a vector of scores which is used at index-time to sort documents
// before writing them to disk. The order of documents in the shard is important
// at query time, because earlier documents receive a boost at query time and
// have a higher chance of being searched before limits kick in.
func rank(d *Document, origIdx int) []float64 {
	flags := d.rankFlags

	skipped := 0.0
	if d.SkipReason != SkipReasonNone {
		skipped = 1.0
	}
	generated := 0.0
	if flags.has(fileRankGenerated) {
		generated = 1.0
	}

	vendor := 0.0
	if flags.has(fileRankVendored) {
		vendor = 1.0
	}

	test := 0.0
	if flags.has(fileRankTest) {
		test = 1.0
	}

	// Smaller is earlier (=better).
	return []float64{
		// Always place skipped docs last
		skipped,

		// Prefer docs that are not generated
		generated,

		// Prefer docs that are not vendored
		vendor,

		// Prefer docs that are not tests
		test,

		// With short names
		squashRange(len(d.Name)),

		// With many symbols
		1.0 - squashRange(len(d.Symbols)),

		// With short content
		squashRange(len(d.Content)),

		// That is present is as many branches as possible
		1.0 - squashRange(len(d.Branches)),

		// Preserve original ordering.
		squashRange(origIdx),
	}
}

func sortDocuments(todo []*Document) {
	rs := make([]rankedDoc, 0, len(todo))
	for i, t := range todo {
		rd := rankedDoc{t, rank(t, i)}
		rs = append(rs, rd)
	}
	sort.Slice(rs, func(i, j int) bool {
		r1 := rs[i].rank
		r2 := rs[j].rank
		for i := range r1 {
			if r1[i] < r2[i] {
				return true
			}
			if r1[i] > r2[i] {
				return false
			}
		}

		return false
	})
	for i := range todo {
		todo[i] = rs[i].Document
	}
}

func (b *Builder) buildShard(todo []*Document, nextShardNum int) (*finishedShard, error) {
	if b.isCanceled() {
		return nil, errBuildCanceled
	}
	if !b.opts.DisableCTags && (b.opts.CTagsPath != "" || b.opts.ScipCTagsPath != "") {
		err := parseSymbols(todo, b.opts.LanguageMap, b.parserBins, b.isCanceled)
		if errors.Is(err, errBuildCanceled) || b.opts.CTagsMustSucceed && err != nil {
			return nil, err
		}
		if err != nil {
			slog.Warn("ignoring symbol parsing error", "ctags_path", b.opts.CTagsPath, "scip_ctags_path", b.opts.ScipCTagsPath, "error", err)
		}
	}

	name := b.opts.shardName(nextShardNum)

	shardBuilder, err := b.newShardBuilder()
	if err != nil {
		return nil, err
	}

	sortDocuments(todo)

	for idx, t := range todo {
		if b.isCanceled() {
			b.returnPostingsBuilders(shardBuilder)
			return nil, errBuildCanceled
		}
		if err := shardBuilder.Add(*t); err != nil {
			return nil, err
		}

		if idx%10_000 == 0 {
			b.CheckMemoryUsage()
		}
	}

	result, err := b.writeShard(name, shardBuilder)
	b.returnPostingsBuilders(shardBuilder)
	return result, err
}

// CheckMemoryUsage checks the memory usage of the process and writes a memory profile if the heap usage exceeds the
// configured threshold. NOTE: this method is expensive and should only be used for debugging.
func (b *Builder) CheckMemoryUsage() {
	// Don't check memory if heap profiling is disabled, or we've already written 10 profiles
	if b.opts.HeapProfileTriggerBytes <= 0 || b.heapProfileNum >= 10 {
		return
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	if m.HeapAlloc > b.opts.HeapProfileTriggerBytes && b.heapProfileMu.TryLock() {
		defer b.heapProfileMu.Unlock()

		slog.Info("writing memory profile", "heap_alloc_bytes", m.HeapAlloc)
		name := filepath.Join(b.opts.IndexDir, fmt.Sprintf("indexmemory.prof.%d", b.heapProfileNum))
		f, err := os.Create(name)
		if err != nil {
			slog.Warn("failed to create memory profile file", "error", err)
			return
		}

		err = pprof.WriteHeapProfile(f)
		if err != nil {
			slog.Warn("failed to write memory profile", "error", err)
		}

		b.heapProfileNum++
	}
}

func (b *Builder) getPostingsBuilder() *postingsBuilder {
	if pb, ok := b.postingsPool.Get().(*postingsBuilder); ok {
		pb.reset()
		return pb
	}
	return newPostingsBuilder(b.opts.ShardMax)
}

// returnPostingsBuilders returns both postings builders from sb to the
// pool and nils the fields so any subsequent misuse crashes obviously.
func (b *Builder) returnPostingsBuilders(sb *ShardBuilder) {
	if sb.contentPostings != nil {
		b.postingsPool.Put(sb.contentPostings)
		sb.contentPostings = nil
	}
	if sb.namePostings != nil {
		b.postingsPool.Put(sb.namePostings)
		sb.namePostings = nil
	}
}

func (b *Builder) newShardBuilder() (*ShardBuilder, error) {
	desc := b.opts.RepositoryDescription
	desc.HasSymbols = !b.opts.DisableCTags && b.opts.CTagsPath != ""
	desc.SubRepoMap = b.opts.SubRepositories
	desc.IndexOptions = b.opts.GetHash()
	desc.SkippedFiles = zoekt.SkippedFiles{}

	content := b.getPostingsBuilder()
	name := b.getPostingsBuilder()
	shardBuilder := newShardBuilderWithPostings(content, name)
	if err := shardBuilder.setRepository(&desc); err != nil {
		return nil, err
	}
	shardBuilder.IndexTime = b.indexTime
	shardBuilder.ID = b.id
	return shardBuilder, nil
}

func (b *Builder) writeShard(fn string, ib *ShardBuilder) (*finishedShard, error) {
	dir := filepath.Dir(fn)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}

	f, err := os.CreateTemp(dir, filepath.Base(fn)+".*.tmp")
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" {
		if err := f.Chmod(0o666 &^ umask); err != nil {
			return nil, err
		}
	}

	defer f.Close()
	if err := ib.Write(f); err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}

	slog.Info("finished shard",
		"shard", fn,
		"index_bytes", fi.Size(),
		"overhead", float64(fi.Size())/float64(ib.ContentSize()+1),
		"files_processed", ib.NumFiles())

	return &finishedShard{f.Name(), fn}, nil
}

type deltaBranchSetError struct {
	shardName string
	old, new  []zoekt.RepositoryBranch
}

func (e deltaBranchSetError) Error() string {
	return fmt.Sprintf("repository metadata in shard %q contains a different set of branch names than what was requested, which is unsupported in a delta shard build. old: %+v, new: %+v", e.shardName, e.old, e.new)
}

type deltaIndexOptionsMismatchError struct {
	shardName  string
	newOptions HashOptions
}

func (e *deltaIndexOptionsMismatchError) Error() string {
	return fmt.Sprintf("one or more index options for shard %q do not match Builder's index options. These index option updates are incompatible with delta build. New index options: %+v", e.shardName, e.newOptions)
}

// umask holds the Umask of the current process
var umask os.FileMode
