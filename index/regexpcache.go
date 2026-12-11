package index

import (
	"runtime"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/grafana/regexp"

	"github.com/sourcegraph/zoekt/internal/hybridre2"
)

// RegexpTarget identifies what kind of text a RegexpMatcher will match.
type RegexpTarget uint8

const (
	RegexpTargetContent RegexpTarget = iota
	RegexpTargetFileName
	RegexpTargetSymbol
)

// RegexpMatcher matches a compiled regular expression against byte slices.
// Implementations must be safe for concurrent use across goroutines and follow
// github.com/grafana/regexp semantics.
type RegexpMatcher interface {
	String() string
	FindIndex(b []byte) []int
	FindAllIndex(b []byte, n int) [][]int
}

// RegexpAppendMatcher is an optional interface a RegexpMatcher may implement
// to append [start, end] match bounds into a caller-reused slice without
// allocating a [][]int per document.
type RegexpAppendMatcher interface {
	AppendAllIndex(dst [][2]int, b []byte) [][2]int
}

// RegexpBoundsMatcher is an optional interface a RegexpMatcher may implement
// to return the leftmost match bounds without allocating a []int per call.
type RegexpBoundsMatcher interface {
	FindIndexBounds(b []byte) (start, end int, ok bool)
}

// RegexpCompiler compiles a regular expression pattern for the given target.
// Returning (nil, nil) falls back to Zoekt's built-in matcher for that pattern
// and target.
type RegexpCompiler func(pattern string, target RegexpTarget) (RegexpMatcher, error)

type customRegexp struct {
	matcher  RegexpMatcher
	appender RegexpAppendMatcher
	bounds   RegexpBoundsMatcher
}

type customCompilerState struct {
	compile RegexpCompiler
	caches  [3]weakCache[customRegexp]
}

// customRegexpCompiler holds the optional process-wide custom regexp compiler
// installed by embedders via SetRegexpCompiler.
var customRegexpCompiler atomic.Pointer[customCompilerState]

// SetRegexpCompiler installs a custom regular expression compiler used by
// Zoekt's regexp and symbol-regexp match trees, returning the previously
// installed compiler (or nil). Passing nil restores Zoekt's default built-in
// matcher. Compiled matchers are cached weakly per (target, pattern), and
// swapping the compiler starts a fresh cache.
func SetRegexpCompiler(compiler RegexpCompiler) RegexpCompiler {
	var next *customCompilerState
	if compiler != nil {
		next = &customCompilerState{compile: compiler}
	}
	prev := customRegexpCompiler.Swap(next)
	if prev == nil {
		return nil
	}
	return prev.compile
}

// regexpCache holds the process-wide caches of compiled regexps, one for
// grafana/regexp and one for hybridre2.
var regexpCache = &compiledRegexps{}

type compiledRegexps struct {
	plain  weakCache[regexp.Regexp]
	hybrid weakCache[hybridre2.Regexp]
}

func (c *compiledRegexps) compile(pattern string) (*regexp.Regexp, error) {
	return c.plain.get(pattern, regexp.Compile)
}

func (c *compiledRegexps) compileHybrid(pattern string) (*hybridre2.Regexp, error) {
	return c.hybrid.get(pattern, hybridre2.Compile)
}

func (c *compiledRegexps) compileCustom(pattern string, target RegexpTarget) (*customRegexp, error) {
	state := customRegexpCompiler.Load()
	if state == nil || int(target) >= len(state.caches) {
		return nil, nil
	}
	entry, err := state.caches[target].get(pattern, func(p string) (*customRegexp, error) {
		m, err := state.compile(p, target)
		if err != nil {
			return nil, err
		}
		if m == nil {
			return &customRegexp{}, nil
		}
		appender, _ := m.(RegexpAppendMatcher)
		bounds, _ := m.(RegexpBoundsMatcher)
		return &customRegexp{
			matcher:  m,
			appender: appender,
			bounds:   bounds,
		}, nil
	})
	if err != nil || entry == nil || entry.matcher == nil {
		return nil, err
	}
	return entry, nil
}

// weakCache shares a compiled value between its users for as long as any
// of them holds it. A search compiles the same pattern once per shard, and
// the shards of a search (and concurrent searches with the same pattern)
// overlap, so they share one compile. The cache only holds values weakly:
// once no search references a value the garbage collector frees it and a
// cleanup removes its entry, so the cache needs no size limit and never
// pins a regexp (or RE2's lazy DFA) that nothing uses.
//
// Concurrent callers missing on the same key wait for a single compile.
// Errors are returned to the callers sharing that compile but not cached,
// since there is no value whose collection would remove the entry.
type weakCache[T any] struct {
	m sync.Map // string -> *weakEntry[T]
}

type weakEntry[T any] struct {
	// done is closed when the compile finishes. Waiters block on it rather
	// than a mutex, so they all wake at once instead of one at a time.
	done chan struct{}
	val  weak.Pointer[T]
	err  error
}

func (c *weakCache[T]) get(key string, compile func(string) (*T, error)) (*T, error) {
	for {
		v, ok := c.m.Load(key)
		if !ok {
			e := &weakEntry[T]{done: make(chan struct{})}
			if v, ok = c.m.LoadOrStore(key, e); !ok {
				return c.fill(key, e, compile)
			}
		}
		e := v.(*weakEntry[T])

		// A non-blocking receive on a closed channel doesn't take its lock,
		// so check that first: most calls hit a finished entry.
		select {
		case <-e.done:
		default:
			<-e.done
		}
		if e.err != nil {
			return nil, e.err
		}
		if val := e.val.Value(); val != nil {
			return val, nil
		}
		// The value was collected before its cleanup ran, or the compile
		// panicked. Replace the entry.
		c.m.CompareAndDelete(key, e)
	}
}

// fill compiles key into e, which the caller just stored, and wakes the
// callers waiting on it. If compile panics, done is still closed and the
// waiters replace e.
func (c *weakCache[T]) fill(key string, e *weakEntry[T], compile func(string) (*T, error)) (*T, error) {
	defer close(e.done)

	val, err := compile(key)
	if err != nil {
		e.err = err
		c.m.CompareAndDelete(key, e)
		return nil, err
	}
	e.val = weak.Make(val)
	// Only remove e: a newer entry for key may already exist.
	runtime.AddCleanup(val, func(e *weakEntry[T]) { c.m.CompareAndDelete(key, e) }, e)
	return val, nil
}
