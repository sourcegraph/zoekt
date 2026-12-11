package index

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/grafana/regexp"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"
)

type countingRegexpMatcher struct {
	re          *regexp.Regexp
	appendCalls *atomic.Int64
	boundsCalls *atomic.Int64
}

func (m *countingRegexpMatcher) String() string                       { return m.re.String() }
func (m *countingRegexpMatcher) FindIndex(b []byte) []int             { return m.re.FindIndex(b) }
func (m *countingRegexpMatcher) FindAllIndex(b []byte, n int) [][]int { return m.re.FindAllIndex(b, n) }

func (m *countingRegexpMatcher) AppendAllIndex(dst [][2]int, b []byte) [][2]int {
	m.appendCalls.Add(1)
	for _, loc := range m.re.FindAllIndex(b, -1) {
		dst = append(dst, [2]int{loc[0], loc[1]})
	}
	return dst
}

func (m *countingRegexpMatcher) FindIndexBounds(b []byte) (int, int, bool) {
	m.boundsCalls.Add(1)
	loc := m.re.FindIndex(b)
	if loc == nil {
		return 0, 0, false
	}
	return loc[0], loc[1], true
}

func TestSetRegexpCompiler(t *testing.T) {
	b, err := NewShardBuilder(&zoekt.Repository{
		Name:     "custom-re-repo",
		Branches: []zoekt.RepositoryBranch{{Name: "main"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	content := []byte("package demo\nfunc NewServer() {}\n// token_1234\n")
	if err := b.Add(Document{
		Name:            "internal/demo_server.go",
		Branches:        []string{"main"},
		Content:         content,
		Symbols:         []DocumentSection{{Start: 18, End: 27}},
		SymbolsMetaData: []*zoekt.Symbol{{Sym: "NewServer", Kind: "function"}},
	}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := b.Write(&buf); err != nil {
		t.Fatal(err)
	}
	s, err := NewSearcher(&memSeeker{data: buf.Bytes()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	var compiles, appendCalls, boundsCalls atomic.Int64
	prev := SetRegexpCompiler(func(pattern string, target RegexpTarget) (RegexpMatcher, error) {
		compiles.Add(1)
		if target == RegexpTargetFileName {
			// Exercise (nil, nil) fallback to built-in grafana/regexp.
			return nil, nil
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, err
		}
		return &countingRegexpMatcher{
			re:          re,
			appendCalls: &appendCalls,
			boundsCalls: &boundsCalls,
		}, nil
	})
	defer SetRegexpCompiler(prev)

	ctx := context.Background()
	opts := &zoekt.SearchOptions{}

	// Content regexp uses AppendAllIndex fast path and caches across searches.
	qContent, err := query.Parse(`token_[0-9]+`)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		res, err := s.Search(ctx, qContent, opts)
		if err != nil {
			t.Fatal(err)
		}
		if res.Stats.MatchCount != 1 {
			t.Fatalf("content match count = %d, want 1", res.Stats.MatchCount)
		}
	}
	if appendCalls.Load() < 2 {
		t.Fatalf("expected AppendAllIndex calls >= 2, got %d", appendCalls.Load())
	}

	// Filename regexp fell back cleanly via (nil, nil).
	qFile, err := query.Parse(`f:demo_.*\.go$`)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Search(ctx, qFile, opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Stats.FileCount != 1 {
		t.Fatalf("filename file count = %d, want 1", res.Stats.FileCount)
	}

	// Symbol regexp uses FindIndexBounds fast path.
	qSym, err := query.Parse(`sym:New.*Server`)
	if err != nil {
		t.Fatal(err)
	}
	res, err = s.Search(ctx, qSym, opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Stats.MatchCount != 1 {
		t.Fatalf("symbol match count = %d, want 1", res.Stats.MatchCount)
	}
	if boundsCalls.Load() < 1 {
		t.Fatalf("expected FindIndexBounds calls >= 1, got %d", boundsCalls.Load())
	}

	// Error propagation from custom compiler.
	boom := errors.New("custom compile error")
	SetRegexpCompiler(func(string, RegexpTarget) (RegexpMatcher, error) {
		return nil, boom
	})
	if _, err := s.Search(ctx, qContent, opts); !errors.Is(err, boom) {
		t.Fatalf("expected error %v, got %v", boom, err)
	}
}
