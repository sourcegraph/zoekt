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

package index

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"regexp/syntax"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/grafana/regexp"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"
)

func clearScores(r *zoekt.SearchResult) {
	for i := range r.Files {
		r.Files[i].Score = 0.0
		for j := range r.Files[i].LineMatches {
			r.Files[i].LineMatches[j].Score = 0.0
		}
		for j := range r.Files[i].ChunkMatches {
			r.Files[i].ChunkMatches[j].Score = 0.0
			r.Files[i].ChunkMatches[j].BestLineMatch = 0
		}
		r.Files[i].Checksum = nil
		r.Files[i].Debug = ""
	}
}

// Copy of shardtest.Builder: internal tests of package index cannot import
// internal/shardtest, since it imports index.
func testShardBuilder(tb testing.TB, repo *zoekt.Repository, docs ...Document) *ShardBuilder {
	tb.Helper()

	b, err := NewShardBuilder(repo)
	if err != nil {
		tb.Fatalf("NewShardBuilder: %v", err)
	}

	for i, d := range docs {
		if err := b.Add(d); err != nil {
			tb.Fatalf("Add %d: %v", i, err)
		}
	}

	return b
}

func testShardBuilderCompound(t *testing.T, repos []*zoekt.Repository, docs [][]Document) *ShardBuilder {
	t.Helper()

	b := newShardBuilder(0)
	b.indexFormatVersion = NextIndexFormatVersion

	if len(repos) != len(docs) {
		t.Fatalf("testShardBuilderCompound: repos must be the same length as docs, got: len(repos)=%d len(docs)=%d", len(repos), len(docs))
	}

	for i, repo := range repos {
		if err := b.setRepository(repo); err != nil {
			t.Fatal(err)
		}
		for j, d := range docs[i] {
			if err := b.Add(d); err != nil {
				t.Fatalf("Add %d %d: %v", i, j, err)
			}
		}
	}

	return b
}

func TestBoundary(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{Name: "f1", Content: []byte("x the")},
		Document{Name: "f1", Content: []byte("reader")})
	res := searchForTest(t, b, &query.Substring{Pattern: "there"})
	if len(res.Files) > 0 {
		t.Fatalf("got %v, want no matches", res.Files)
	}
}

func TestSearchPanicsOnCorruptRuneOffset(t *testing.T) {
	for _, tc := range []struct {
		name          string
		fileName      bool
		caseSensitive bool
	}{
		{name: "content case sensitive", caseSensitive: true},
		{name: "content case insensitive"},
		{name: "filename case sensitive", fileName: true, caseSensitive: true},
		{name: "filename case insensitive", fileName: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := strings.Repeat("é", runeOffsetFrequency)
			var docs []Document
			if tc.fileName {
				docs = []Document{
					{Name: first, Content: []byte("first")},
					{Name: "prefixneedle", Content: []byte("second")},
				}
			} else {
				docs = []Document{
					{Name: "first", Content: []byte(first)},
					{Name: "second", Content: []byte("prefixneedle")},
				}
			}

			searcher := searcherForTest(t, testShardBuilder(t, nil, docs...))
			d := searcher.(*indexData)
			corrupt := runeOffsetMap{{runeOffset: runeOffsetFrequency, byteOffset: 0}}
			if tc.fileName {
				d.fileNameRuneOffsets = corrupt
			} else {
				d.runeOffsets = corrupt
			}

			pattern := "NEEDLE"
			if tc.caseSensitive {
				pattern = "needle"
			}
			panicText := searchPanic(t, searcher, &query.Substring{
				Pattern:       pattern,
				FileName:      tc.fileName,
				CaseSensitive: tc.caseSensitive,
			})
			if !strings.Contains(panicText, "before file start") || !strings.Contains(panicText, "document 1") {
				t.Fatalf("Search panic = %q, want contextual before-file-start corruption", panicText)
			}
		})
	}
}

func TestSearchPanicsOnMatchPastDocumentEnd(t *testing.T) {
	for _, tc := range []struct {
		name          string
		fileName      bool
		caseSensitive bool
	}{
		{name: "content case sensitive", caseSensitive: true},
		{name: "content case insensitive"},
		{name: "filename case sensitive", fileName: true, caseSensitive: true},
		{name: "filename case insensitive", fileName: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := Document{Name: "prefixneedle", Content: []byte("prefixneedle")}
			searcher := searcherForTest(t, testShardBuilder(t, nil, doc))
			d := searcher.(*indexData)
			if tc.fileName {
				d.fileNameIndex[1]--
			} else {
				d.boundaries[1]--
			}

			pattern := "NEEDLE"
			if tc.caseSensitive {
				pattern = "needle"
			}
			panicText := searchPanic(t, searcher, &query.Substring{
				Pattern:       pattern,
				FileName:      tc.fileName,
				CaseSensitive: tc.caseSensitive,
			})
			if (!strings.Contains(panicText, "beyond") && !strings.Contains(panicText, "exceeds")) || !strings.Contains(panicText, "document 0") {
				t.Fatalf("Search panic = %q, want contextual match-span corruption", panicText)
			}
		})
	}
}

func TestSearchCaseSensitiveReplacementCharacter(t *testing.T) {
	// The index stores an invalid UTF-8 byte, like the Latin-1 "é" below, as
	// U+FFFD. A pattern with U+FFFD therefore finds it as a candidate, and the
	// match is shorter than the pattern's bytes. Case-insensitive search
	// already compares runes and finds it.
	for _, tc := range []struct {
		name     string
		content  string
		fileName bool
	}{
		{name: "content at end of file", content: "Caf\xe9"},
		{name: "content mid file", content: "Caf\xe9 au lait"},
		{name: "filename", fileName: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := Document{Name: "menu.txt", Content: []byte(tc.content)}
			if tc.fileName {
				doc = Document{Name: "Caf\xe9", Content: []byte("menu")}
			}
			b := testShardBuilder(t, nil, doc)
			for _, caseSensitive := range []bool{false, true} {
				q := &query.Substring{Pattern: "Caf\uFFFD", Content: !tc.fileName, FileName: tc.fileName, CaseSensitive: caseSensitive}
				res := searchForTest(t, b, q)
				if len(res.Files) != 1 || len(res.Files[0].LineMatches) != 1 {
					t.Fatalf("%s: got %d files, want 1", q, len(res.Files))
				}
				frags := res.Files[0].LineMatches[0].LineFragments
				if len(frags) != 1 || frags[0].Offset != 0 || frags[0].MatchLength != 4 {
					t.Fatalf("%s: got fragments %+v, want one 4 byte match at 0", q, frags)
				}
			}
		})
	}
}

func searchPanic(t *testing.T, searcher zoekt.Searcher, q query.Q) string {
	t.Helper()
	var recovered any
	var res *zoekt.SearchResult
	var err error
	func() {
		defer func() { recovered = recover() }()
		res, err = searcher.Search(context.Background(), q, &zoekt.SearchOptions{})
	}()
	if recovered == nil {
		if err != nil {
			t.Fatalf("Search returned error instead of panicking: %v", err)
		}
		t.Fatalf("Search returned result %#v without a corruption panic", res)
	}
	return fmt.Sprint(recovered)
}

func TestDocSectionInvalid(t *testing.T) {
	b, err := NewShardBuilder(nil)
	if err != nil {
		t.Fatalf("NewShardBuilder: %v", err)
	}
	doc := Document{
		Name:    "f1",
		Content: []byte("01234567890123"),
		Symbols: []DocumentSection{{5, 8}, {7, 9}},
	}

	if err := b.Add(doc); err == nil {
		t.Errorf("overlapping doc sections should fail")
	}

	doc = Document{
		Name:    "f1",
		Content: []byte("01234567890123"),
		Symbols: []DocumentSection{{0, 20}},
	}

	if err := b.Add(doc); err == nil {
		t.Errorf("doc sections beyond EOF should fail")
	}
}

func TestBasic(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{
			Name:    "f2",
			Content: []byte("to carry water in the no later bla"),
			// --------------0123456789012345678901234567890123
		})

	t.Run("LineMatch", func(t *testing.T) {
		res := searchForTest(t, b, &query.Substring{
			Pattern:       "water",
			CaseSensitive: true,
		})
		fmatches := res.Files
		if len(fmatches) != 1 || len(fmatches[0].LineMatches) != 1 {
			t.Fatalf("got %v, want 1 matches", fmatches)
		}

		got := fmt.Sprintf("%s:%d", fmatches[0].FileName, fmatches[0].LineMatches[0].LineFragments[0].Offset)
		want := "f2:9"
		if got != want {
			t.Errorf("1: got %s, want %s", got, want)
		}
	})

	t.Run("ChunkMatch", func(t *testing.T) {
		res := searchForTest(t, b, &query.Substring{
			Pattern:       "water",
			CaseSensitive: true,
		}, chunkOpts)
		fmatches := res.Files
		if len(fmatches) != 1 || len(fmatches[0].ChunkMatches) != 1 {
			t.Fatalf("got %v, want 1 matches", fmatches)
		}

		got := fmt.Sprintf("%s:%d", fmatches[0].FileName, fmatches[0].ChunkMatches[0].Ranges[0].Start.ByteOffset)
		want := "f2:9"
		if got != want {
			t.Errorf("1: got %s, want %s", got, want)
		}
	})
}

func TestEmptyIndex(t *testing.T) {
	b := testShardBuilder(t, nil)
	searcher := searcherForTest(t, b)

	var opts zoekt.SearchOptions
	if _, err := searcher.Search(context.Background(), &query.Substring{}, &opts); err != nil {
		t.Fatalf("Search: %v", err)
	}

	if _, err := searcher.List(context.Background(), &query.Repo{Regexp: regexp.MustCompile("")}, nil); err != nil {
		t.Fatalf("List: %v", err)
	}

	if _, err := searcher.Search(context.Background(), &query.Substring{Pattern: "java", FileName: true}, &opts); err != nil {
		t.Fatalf("Search: %v", err)
	}
}

// Copy of shardtest.IndexFile: internal tests of package index cannot import
// internal/shardtest, since it imports index.
type memSeeker struct {
	data []byte
}

func (s *memSeeker) Name() string {
	return "memseeker"
}

func (s *memSeeker) Close() {}
func (s *memSeeker) Read(off, sz uint32) ([]byte, error) {
	return s.data[off : off+sz], nil
}

func (s *memSeeker) Size() (uint32, error) {
	return uint32(len(s.data)), nil
}

func TestNewlines(t *testing.T) {
	b := testShardBuilder(t, nil,
		// -----------------------------------------012345-678901-234
		Document{Name: "filename", Content: []byte("line1\nline2\nbla")})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{Pattern: "ne2"})

		matches := sres.Files
		want := []zoekt.FileMatch{{
			FileName: "filename",
			LineMatches: []zoekt.LineMatch{{
				LineFragments: []zoekt.LineFragmentMatch{{
					Offset:      8,
					LineOffset:  2,
					MatchLength: 3,
				}},
				Line:       []byte("line2\n"),
				LineStart:  6,
				LineEnd:    12,
				LineNumber: 2,
			}},
		}}

		if diff := cmp.Diff(matches, want); diff != "" {
			t.Fatal(diff)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{Pattern: "ne2"}, chunkOpts)

		matches := sres.Files
		want := []zoekt.FileMatch{{
			FileName: "filename",
			ChunkMatches: []zoekt.ChunkMatch{{
				Content: []byte("line2\n"),
				ContentStart: zoekt.Location{
					ByteOffset: 6,
					LineNumber: 2,
					Column:     1,
				},
				Ranges: []zoekt.Range{{
					Start: zoekt.Location{ByteOffset: 8, LineNumber: 2, Column: 3},
					End:   zoekt.Location{ByteOffset: 11, LineNumber: 2, Column: 6},
				}},
			}},
		}}

		if diff := cmp.Diff(want, matches); diff != "" {
			t.Fatal(diff)
		}
	})
}

// A result spanning multiple lines should have LineMatches that only cover
// single lines.
func TestQueryNewlines(t *testing.T) {
	text := "line1\nline2\nbla"
	b := testShardBuilder(t, nil,
		Document{Name: "filename", Content: []byte(text)})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{Pattern: "ine2\nbla"})
		matches := sres.Files
		if len(matches) != 1 {
			t.Fatalf("got %d file matches, want exactly one", len(matches))
		}
		m := matches[0]
		if len(m.LineMatches) != 2 {
			t.Fatalf("got %d line matches, want exactly two %#v", len(m.LineMatches), m.LineMatches)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{Pattern: "ine2\nbla"}, chunkOpts)
		matches := sres.Files
		if len(matches) != 1 {
			t.Fatalf("got %d file matches, want exactly one", len(matches))
		}
		m := matches[0]
		if len(m.ChunkMatches) != 1 {
			t.Fatalf("got %d chunk matches, want exactly one", len(m.ChunkMatches))
		}
	})
}

var chunkOpts = zoekt.SearchOptions{ChunkMatches: true}

func searchForTest(t *testing.T, b *ShardBuilder, q query.Q, o ...zoekt.SearchOptions) *zoekt.SearchResult {
	searcher := searcherForTest(t, b)
	var opts zoekt.SearchOptions
	if len(o) > 0 {
		opts = o[0]
	}
	res, err := searcher.Search(context.Background(), q, &opts)
	if err != nil {
		t.Fatalf("Search(%s): %v", q, err)
	}
	clearScores(res)
	return res
}

// Copy of shardtest.Searcher: internal tests of package index cannot import
// internal/shardtest, since it imports index.
func searcherForTest(t testing.TB, b *ShardBuilder) zoekt.Searcher {
	var buf bytes.Buffer
	if err := b.Write(&buf); err != nil {
		t.Fatal(err)
	}
	f := &memSeeker{buf.Bytes()}

	searcher, err := NewSearcher(f)
	if err != nil {
		t.Fatalf("NewSearcher: %v", err)
	}

	return searcher
}

func TestSearchTypeQuery(t *testing.T) {
	searcher := searcherForTest(t, testShardBuilder(t, nil,
		Document{Name: "foo.go", Content: []byte("func foo() {}")},
	))
	defer searcher.Close()

	for _, tc := range []struct {
		q         string
		wantFiles int
		wantErr   bool
	}{
		{q: "type:file foo", wantFiles: 1},
		{q: "type:filematch foo", wantFiles: 1},
		{q: "type:repo foo", wantErr: true},
	} {
		t.Run(tc.q, func(t *testing.T) {
			q, err := query.Parse(tc.q)
			if err != nil {
				t.Fatal(err)
			}
			res, err := searcher.Search(context.Background(), q, &zoekt.SearchOptions{})
			if tc.wantErr {
				if err == nil {
					t.Fatal("want error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Files) != tc.wantFiles {
				t.Fatalf("got %d files, want %d", len(res.Files), tc.wantFiles)
			}
		})
	}
}

func TestCaseFold(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{Name: "f1", Content: []byte("I love BaNaNAS.")},
		// -----------------------------------012345678901234
	)
	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{
			Pattern:       "bananas",
			CaseSensitive: true,
		})
		matches := sres.Files
		if len(matches) != 0 {
			t.Errorf("foldcase: got %#v, want 0 matches", matches)
		}

		sres = searchForTest(t, b,
			&query.Substring{
				Pattern:       "BaNaNAS",
				CaseSensitive: true,
			})
		matches = sres.Files
		if len(matches) != 1 {
			t.Errorf("no foldcase: got %v, want 1 matches", matches)
		} else if matches[0].LineMatches[0].LineFragments[0].Offset != 7 {
			t.Errorf("foldcase: got %v, want offsets 7", matches)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{
			Pattern:       "bananas",
			CaseSensitive: true,
		}, chunkOpts)
		matches := sres.Files
		if len(matches) != 0 {
			t.Errorf("foldcase: got %#v, want 0 matches", matches)
		}

		sres = searchForTest(t, b,
			&query.Substring{
				Pattern:       "BaNaNAS",
				CaseSensitive: true,
			})
		matches = sres.Files
		if len(matches) != 1 {
			t.Errorf("no foldcase: got %v, want 1 matches", matches)
		} else if matches[0].LineMatches[0].LineFragments[0].Offset != 7 {
			t.Errorf("foldcase: got %v, want offsets 7", matches)
		}
	})
}

// wordsAsSymbols finds all ASCII words in doc.Content which are longer than 2
// chars. Those are then set as symbols.
func wordsAsSymbols(doc Document) Document {
	re := regexp.MustCompile(`\b\w{2,}\b`)
	var symbols []DocumentSection
	var symbolsMetadata []*zoekt.Symbol
	for _, match := range re.FindAllIndex(doc.Content, -1) {
		symbols = append(symbols, DocumentSection{
			Start: uint32(match[0]),
			End:   uint32(match[1]),
		})
		symbolsMetadata = append(symbolsMetadata, &zoekt.Symbol{Kind: "method"})
	}
	doc.Symbols = symbols
	doc.SymbolsMetaData = symbolsMetadata
	return doc
}

func TestSearchStats(t *testing.T) {
	ctx := context.Background()
	searcher := searcherForTest(t, testShardBuilder(t, nil,
		wordsAsSymbols(Document{Name: "f1", Content: []byte("x banana y")}),
		wordsAsSymbols(Document{Name: "f2", Content: []byte("x apple y")}),
		wordsAsSymbols(Document{Name: "f3", Content: []byte("x banana apple y")}),
		// --------------------------------------------------0123456789012345
	))

	andQuery := query.NewAnd(
		&query.Substring{
			Pattern: "banana",
		},
		&query.Substring{
			Pattern: "apple",
		},
	)

	t.Run("LineMatches", func(t *testing.T) {
		sres, err := searcher.Search(ctx, andQuery, &zoekt.SearchOptions{})
		if err != nil {
			t.Fatal(err)
		}
		matches := sres.Files
		if len(matches) != 1 || len(matches[0].LineMatches) != 1 || len(matches[0].LineMatches[0].LineFragments) != 2 {
			t.Fatalf("got %#v, want 1 match with 2 fragments", matches)
		}

		if matches[0].LineMatches[0].LineFragments[0].Offset != 2 || matches[0].LineMatches[0].LineFragments[1].Offset != 9 {
			t.Fatalf("got %#v, want offsets 2,9", matches)
		}
	})
	t.Run("ChunkMatches", func(t *testing.T) {
		sres, err := searcher.Search(ctx, andQuery, &chunkOpts)
		if err != nil {
			t.Fatal(err)
		}
		matches := sres.Files
		if len(matches) != 1 || len(matches[0].ChunkMatches) != 1 || len(matches[0].ChunkMatches[0].Ranges) != 2 {
			t.Fatalf("got %#v, want 1 chunk match with 2 ranges", matches)
		}

		if matches[0].ChunkMatches[0].Ranges[0].Start.ByteOffset != 2 || matches[0].ChunkMatches[0].Ranges[1].Start.ByteOffset != 9 {
			t.Fatalf("got %#v, want offsets 2,9", matches)
		}
	})
	t.Run("Stats", func(t *testing.T) {
		cases := []struct {
			Name string
			Q    query.Q
			Want zoekt.Stats
		}{{
			Name: "and-query",
			Q:    andQuery,
			Want: zoekt.Stats{
				FilesLoaded:        1,
				ContentBytesLoaded: 22,
				IndexBytesLoaded:   10,
				NgramMatches:       3, // we look at doc 1, because it's max(0,1) due to AND
				NgramLookups:       104,
				MatchCount:         2,
				FileCount:          1,
				FilesConsidered:    2,
				ShardsScanned:      1,
			},
		}, {
			Name: "one-trigram",
			Q: &query.Substring{
				Pattern:       "a y",
				Content:       true,
				CaseSensitive: true,
			},
			Want: zoekt.Stats{
				ContentBytesLoaded: 14,
				IndexBytesLoaded:   1,
				FileCount:          1,
				FilesConsidered:    1,
				FilesLoaded:        1,
				ShardsScanned:      1,
				MatchCount:         1,
				NgramMatches:       1,
				NgramLookups:       2, // once to lookup frequency then again to access posting list.
			},
		}, {
			Name: "one-trigram-case-insensitive",
			Q: &query.Substring{
				Pattern: "a y",
				Content: true,
			},
			Want: zoekt.Stats{
				ContentBytesLoaded: 14,
				IndexBytesLoaded:   1,
				FileCount:          1,
				FilesConsidered:    1,
				FilesLoaded:        1,
				ShardsScanned:      1,
				MatchCount:         1,
				NgramMatches:       1,
				NgramLookups:       8, // "a y" has 2**2 casings which we lookup twice.
			},
		}, {
			Name: "one-trigram-pruned",
			Q: &query.Substring{
				Pattern:       "foo",
				Content:       true,
				CaseSensitive: true,
			},
			Want: zoekt.Stats{
				ShardsSkippedFilter: 1,
				NgramLookups:        1, // only had to lookup once
			},
		}, {
			Name: "one-trigram-branch-pruned",
			Q: query.NewAnd(
				&query.Substring{
					Pattern:       "foo",
					Content:       true,
					CaseSensitive: true,
				},
				&query.Substring{
					Pattern:       "a y",
					Content:       true,
					CaseSensitive: true,
				},
			),
			Want: zoekt.Stats{
				IndexBytesLoaded:    1, // we created an iterator for "a y" before pruning.
				ShardsSkippedFilter: 1,
				NgramLookups:        3, // we lookedup "foo" once (1), but lookedup and created "a y" (2).
			},
		}, {
			Name: "symbol-substr-nomatch",
			Q: &query.Symbol{Expr: &query.Substring{
				Pattern:       "banana apple",
				Content:       true,
				CaseSensitive: true,
			}},
			Want: zoekt.Stats{
				IndexBytesLoaded: 3,
				FilesConsidered:  1, // important that we only check 1 file to ensure we are using the index
				MatchCount:       0, // even though there is a match it doesn't align with a symbol
				ShardsScanned:    1,
				NgramMatches:     1,
				NgramLookups:     12,
			},
		}, {
			Name: "symbol-substr",
			Q: &query.Symbol{Expr: &query.Substring{
				Pattern:       "apple",
				Content:       true,
				CaseSensitive: true,
			}},
			Want: zoekt.Stats{
				ContentBytesLoaded: 35,
				IndexBytesLoaded:   4,
				FileCount:          2,
				FilesConsidered:    2, // must be 2 to ensure we used the index
				FilesLoaded:        2,
				MatchCount:         2, // apple symbols is in two files
				ShardsScanned:      1,
				NgramMatches:       2,
				NgramLookups:       5,
			},
		}, {
			Name: "symbol-regexp-nomatch",
			Q: &query.Symbol{Expr: &query.Regexp{
				Regexp:        mustParseRE("^apple.banana$"),
				Content:       true,
				CaseSensitive: true,
			}},
			Want: zoekt.Stats{
				ContentBytesLoaded: 33, // we still have to run regex since "app" matches two documents
				IndexBytesLoaded:   10,
				FilesConsidered:    2, // important that we don't check 3 to ensure we are using the index
				FilesLoaded:        2,
				MatchCount:         0, // even though there is a match it doesn't align with a symbol
				ShardsScanned:      1,
				NgramMatches:       3,
				NgramLookups:       11,
			},
		}, {
			Name: "symbol-regexp",
			Q: &query.Symbol{Expr: &query.Regexp{
				Regexp:        mustParseRE("^app.e$"),
				Content:       true,
				CaseSensitive: true,
			}},
			Want: zoekt.Stats{
				ContentBytesLoaded: 35,
				IndexBytesLoaded:   2,
				FileCount:          2,
				FilesConsidered:    2, // must be 2 to ensure we used the index
				FilesLoaded:        2,
				MatchCount:         2, // apple symbols is in two files
				ShardsScanned:      1,
				NgramMatches:       2,
				NgramLookups:       2,
			},
		}}

		for _, tc := range cases {
			t.Run(tc.Name, func(t *testing.T) {
				sres, err := searcher.Search(ctx, tc.Q, &chunkOpts)
				if err != nil {
					t.Fatal(err)
				}
				if diff := cmp.Diff(tc.Want, sres.Stats, cmpopts.IgnoreFields(zoekt.Stats{}, "MatchTreeConstruction", "MatchTreeSearch")); diff != "" {
					t.Errorf("unexpected Stats (-want +got):\n%s", diff)
				}
			})
		}
	})
}

func TestAndNegateSearch(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{Name: "f1", Content: []byte("x banana y")},
		// -----------------------------------0123456789
		Document{Name: "f4", Content: []byte("x banana apple y")})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, query.NewAnd(
			&query.Substring{
				Pattern: "banana",
			},
			&query.Not{Child: &query.Substring{
				Pattern: "apple",
			}}))

		matches := sres.Files

		if len(matches) != 1 || len(matches[0].LineMatches) != 1 {
			t.Fatalf("got %v, want 1 match", matches)
		}
		if matches[0].FileName != "f1" {
			t.Fatalf("got match %#v, want FileName: f1", matches[0])
		}
		if matches[0].LineMatches[0].LineFragments[0].Offset != 2 {
			t.Fatalf("got %v, want offset 2", matches)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b,
			query.NewAnd(
				&query.Substring{
					Pattern: "banana",
				},
				&query.Not{Child: &query.Substring{
					Pattern: "apple",
				}},
			),
			chunkOpts,
		)

		matches := sres.Files

		if len(matches) != 1 || len(matches[0].ChunkMatches) != 1 {
			t.Fatalf("got %v, want 1 match", matches)
		}
		if matches[0].FileName != "f1" {
			t.Fatalf("got match %#v, want FileName: f1", matches[0])
		}
		if matches[0].ChunkMatches[0].Ranges[0].Start.ByteOffset != 2 {
			t.Fatalf("got %v, want offset 2", matches)
		}
	})
}

func TestNegativeMatchesOnlyShortcut(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{Name: "f1", Content: []byte("x banana y")},
		Document{Name: "f2", Content: []byte("x appelmoes y")},
		Document{Name: "f3", Content: []byte("x appelmoes y")},
		Document{Name: "f3", Content: []byte("x appelmoes y")})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, query.NewAnd(
			&query.Substring{
				Pattern: "banana",
			},
			&query.Not{Child: &query.Substring{
				Pattern: "appel",
			}}))

		if sres.FilesConsidered != 1 {
			t.Errorf("got %#v, want FilesConsidered: 1", sres.Stats)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, query.NewAnd(
			&query.Substring{
				Pattern: "banana",
			},
			&query.Not{Child: &query.Substring{
				Pattern: "appel",
			}}), chunkOpts)

		if sres.FilesConsidered != 1 {
			t.Errorf("got %#v, want FilesConsidered: 1", sres.Stats)
		}
	})
}

func TestFileSearch(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{Name: "banzana", Content: []byte("x orange y")},
		// -------------0123456
		Document{Name: "banana", Content: []byte("x apple y")},
		// -------------012345
	)

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{
			Pattern:  "anan",
			FileName: true,
		})

		matches := sres.Files
		if len(matches) != 1 || len(matches[0].LineMatches) != 1 {
			t.Fatalf("got %v, want 1 match", matches)
		}

		got := matches[0].LineMatches[0]
		want := zoekt.LineMatch{
			Line: []byte("banana"),
			LineFragments: []zoekt.LineFragmentMatch{{
				Offset:      1,
				LineOffset:  1,
				MatchLength: 4,
			}},
			FileName: true,
		}

		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %#v, want %#v", got, want)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{
			Pattern:  "anan",
			FileName: true,
		}, chunkOpts)

		matches := sres.Files
		if len(matches) != 1 || len(matches[0].ChunkMatches) != 1 {
			t.Fatalf("got %v, want 1 match", matches)
		}

		got := matches[0].ChunkMatches[0]
		want := zoekt.ChunkMatch{
			Content:      []byte("banana"),
			ContentStart: zoekt.Location{ByteOffset: 0, LineNumber: 1, Column: 1},
			Ranges: []zoekt.Range{{
				Start: zoekt.Location{ByteOffset: 1, LineNumber: 1, Column: 2},
				End:   zoekt.Location{ByteOffset: 5, LineNumber: 1, Column: 6},
			}},
			FileName: true,
		}

		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatal(diff)
		}
	})

	t.Run("FileNameSet", func(t *testing.T) {
		sres := searchForTest(t, b, query.NewFileNameSet("banana"), chunkOpts)

		matches := sres.Files
		if len(matches) != 1 || len(matches[0].ChunkMatches) != 1 {
			t.Fatalf("got %v, want 1 match", matches)
		}

		got := matches[0].ChunkMatches[0]
		want := zoekt.ChunkMatch{
			Content:      []byte("banana"),
			ContentStart: zoekt.Location{ByteOffset: 0, LineNumber: 1, Column: 1},
			Ranges: []zoekt.Range{{
				Start: zoekt.Location{ByteOffset: 0, LineNumber: 1, Column: 1},
				End:   zoekt.Location{ByteOffset: 6, LineNumber: 1, Column: 7},
			}},
			FileName: true,
		}

		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatal(diff)
		}
	})
}

func TestFileCase(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{Name: "BANANA", Content: []byte("x orange y")})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{
			Pattern:  "banana",
			FileName: true,
		})

		matches := sres.Files
		if len(matches) != 1 || matches[0].FileName != "BANANA" {
			t.Fatalf("got %v, want 1 match 'BANANA'", matches)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{
			Pattern:  "banana",
			FileName: true,
		}, chunkOpts)

		matches := sres.Files
		if len(matches) != 1 || matches[0].FileName != "BANANA" {
			t.Fatalf("got %v, want 1 match 'BANANA'", matches)
		}
	})
}

func TestFileRegexpSearchBruteForce(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{Name: "banzana", Content: []byte("x orange y")},
		Document{Name: "banana", Content: []byte("x apple y")},
	)
	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Regexp{
			Regexp:   mustParseRE("[qn][zx]"),
			FileName: true,
		})

		matches := sres.Files
		if len(matches) != 1 || matches[0].FileName != "banzana" {
			t.Fatalf("got %v, want 1 match on 'banzana'", matches)
		}
	})
	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Regexp{
			Regexp:   mustParseRE("[qn][zx]"),
			FileName: true,
		}, chunkOpts)

		matches := sres.Files
		if len(matches) != 1 || matches[0].FileName != "banzana" {
			t.Fatalf("got %v, want 1 match on 'banzana'", matches)
		}
	})
}

func TestFileRegexpSearchShortString(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{Name: "banana.py", Content: []byte("x orange y")})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Regexp{
			Regexp:   mustParseRE("ana.py"),
			FileName: true,
		})

		matches := sres.Files
		if len(matches) != 1 || matches[0].FileName != "banana.py" {
			t.Fatalf("got %v, want 1 match on 'banana.py'", matches)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Regexp{
			Regexp:   mustParseRE("ana.py"),
			FileName: true,
		}, chunkOpts)

		matches := sres.Files
		if len(matches) != 1 || matches[0].FileName != "banana.py" {
			t.Fatalf("got %v, want 1 match on 'banana.py'", matches)
		}
	})
}

func TestFileSubstringSearchBruteForce(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{Name: "BANZANA", Content: []byte("x orange y")},
		Document{Name: "banana", Content: []byte("x apple y")})

	q := &query.Substring{
		Pattern:  "z",
		FileName: true,
	}

	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, q)
		if len(res.Files) != 1 || res.Files[0].FileName != "BANZANA" {
			t.Fatalf("got %v, want 1 match on 'BANZANA''", res.Files)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != 1 || res.Files[0].FileName != "BANZANA" {
			t.Fatalf("got %v, want 1 match on 'BANZANA''", res.Files)
		}
	})
}

func TestFileSubstringSearchBruteForceEnd(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{Name: "BANZANA", Content: []byte("x orange y")},
		Document{Name: "bananaq", Content: []byte("x apple y")})

	q := &query.Substring{
		Pattern:  "q",
		FileName: true,
	}
	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, q)
		if want := "bananaq"; len(res.Files) != 1 || res.Files[0].FileName != want {
			t.Fatalf("got %v, want 1 match in %q", res.Files, want)
		}
	})

	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, q, chunkOpts)
		if want := "bananaq"; len(res.Files) != 1 || res.Files[0].FileName != want {
			t.Fatalf("got %v, want 1 match in %q", res.Files, want)
		}
	})
}

func TestSearchMatchAll(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{Name: "banzana", Content: []byte("x orange y")},
		Document{Name: "banana", Content: []byte("x apple y")})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Const{Value: true})
		matches := sres.Files
		if len(matches) != 2 {
			t.Fatalf("got %v, want 2 matches", matches)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Const{Value: true}, chunkOpts)
		matches := sres.Files
		if len(matches) != 2 {
			t.Fatalf("got %v, want 2 matches", matches)
		}
	})
}

func TestSearchNewline(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{Name: "banzana", Content: []byte("abcd\ndefg")})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{Pattern: "d\nd"})

		// Just check that we don't crash.

		matches := sres.Files
		if len(matches) != 1 {
			t.Fatalf("got %v, want 1 matches", matches)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{Pattern: "d\nd"}, chunkOpts)

		// Just check that we don't crash.

		matches := sres.Files
		if len(matches) != 1 {
			t.Fatalf("got %v, want 1 matches", matches)
		}
	})
}

func TestSearchMatchAllRegexp(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{Name: "banzana", Content: []byte("abcd")},
		Document{Name: "banana", Content: []byte("pqrs")})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Regexp{Regexp: mustParseRE(".")})

		matches := sres.Files
		if len(matches) != 2 || sres.MatchCount != 2 {
			t.Fatalf("got %v, want 2 matches", matches)
		}
		if len(matches[0].LineMatches[0].Line) != 4 || len(matches[1].LineMatches[0].Line) != 4 {
			t.Fatalf("want 4 chars in every file, got %#v", matches)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Regexp{Regexp: mustParseRE(".")}, chunkOpts)

		matches := sres.Files
		if len(matches) != 2 || sres.MatchCount != 8 {
			t.Fatalf("got %v, want 2 matches", matches)
		}
		if len(matches[0].ChunkMatches[0].Content) != 4 || len(matches[1].ChunkMatches[0].Content) != 4 {
			t.Fatalf("want 4 chars in every file, got %#v", matches)
		}
	})
}

func TestSearchBoundedRepeatRegexp(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{Name: "match", Content: []byte("foo and bar")},
		Document{Name: "nomatch", Content: []byte("bar and foo")})

	q, err := query.Parse(`foo.{0,500}bar`)
	if err != nil {
		t.Fatal(err)
	}
	sres := searchForTest(t, b, q)
	if len(sres.Files) != 1 || sres.Files[0].FileName != "match" {
		t.Fatalf("got %v, want only file \"match\"", sres.Files)
	}
}

func TestSearchBM25ScoresAreDeterministic(t *testing.T) {
	searcher := searcherForTest(t, testShardBuilder(t, nil,
		Document{Name: "a.txt", Content: []byte("alpha beta beta gamma gamma gamma delta delta delta delta\n")},
		// same term frequencies as a.txt, in a different order
		Document{Name: "b.txt", Content: []byte("delta delta delta delta gamma gamma gamma beta beta alpha\n")},
		// a longer file, so the average file length differs from that of a.txt and b.txt
		Document{Name: "c.txt", Content: bytes.Repeat([]byte("lorem ipsum\n"), 20)},
	))
	defer searcher.Close()

	q, err := query.Parse("alpha or beta or gamma or delta")
	if err != nil {
		t.Fatal(err)
	}

	fileScores := map[float64]bool{}
	lineScores := map[float64]bool{}
	for range 200 {
		res, err := searcher.Search(context.Background(), q, &zoekt.SearchOptions{UseBM25Scoring: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Files) != 2 {
			t.Fatalf("got %d files, want 2", len(res.Files))
		}
		for _, fm := range res.Files {
			fileScores[fm.Score] = true
			lineScores[fm.LineMatches[0].Score] = true
		}
	}
	if len(fileScores) != 1 || len(lineScores) != 1 {
		t.Fatalf("got %d distinct file scores and %d distinct line scores, want 1 each", len(fileScores), len(lineScores))
	}
}

// A regexp tree can be valid while its string form is not: Simplify expands
// a{1,501} into nesting deeper than Go's parser allows. Search must return
// an error for such a query instead of panicking.
func TestSearchUncompilableRegexp(t *testing.T) {
	re, err := syntax.Parse("a{1,501}", syntax.Perl)
	if err != nil {
		t.Fatal(err)
	}
	re = re.Simplify()

	searcher := searcherForTest(t, testShardBuilder(t, nil, Document{Name: "f", Content: []byte("aaa")}))
	for name, q := range map[string]query.Q{
		"content": &query.Regexp{Regexp: re, Content: true},
		"file":    &query.Regexp{Regexp: re, FileName: true},
		"sym":     &query.Symbol{Expr: &query.Regexp{Regexp: re}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := searcher.Search(context.Background(), q, &zoekt.SearchOptions{}); err == nil {
				t.Fatal("want error")
			}
		})
	}
}

func TestSearchBM25AverageFileLength(t *testing.T) {
	filler := strings.Repeat("lorem ipsum\n", 10)
	one := Document{Name: "one", Content: []byte("needle\n" + filler)}
	two := Document{Name: "two", Content: []byte("needle needle\n" + filler[:len(filler)-7])}
	big := Document{Name: "big", Content: []byte(strings.Repeat(filler, 50))}
	small := Document{Name: "small", Content: []byte("short\n")}

	totalBytes := len(one.Content) + len(two.Content) + len(big.Content) + 5*len(small.Content)
	avg := float64(totalBytes) / 8

	scores := func(opts zoekt.SearchOptions, shards ...*ShardBuilder) map[string]float64 {
		t.Helper()
		opts.UseBM25Scoring = true
		got := map[string]float64{}
		for _, b := range shards {
			res, err := searcherForTest(t, b).Search(context.Background(), &query.Substring{Pattern: "needle"}, &opts)
			if err != nil {
				t.Fatal(err)
			}
			for _, fm := range res.Files {
				got[fm.FileName] = fm.Score
			}
		}
		return got
	}

	// The same files in one shard, and split so that "one" shares a shard
	// with a long file and "two" with short files.
	oneShard := scores(zoekt.SearchOptions{},
		testShardBuilder(t, nil, one, two, big, small, small, small, small, small))
	split := func(opts zoekt.SearchOptions) map[string]float64 {
		return scores(opts,
			testShardBuilder(t, nil, one, big),
			testShardBuilder(t, nil, two, small, small, small, small, small))
	}

	if got := split(zoekt.SearchOptions{}); got["two"] >= got["one"] {
		t.Fatalf("expected per-shard averages to rank one above two, got %v", got)
	}

	got := split(zoekt.SearchOptions{BM25AverageFileLength: avg})
	if diff := cmp.Diff(oneShard, got, cmpopts.EquateApprox(0, 1e-9)); diff != "" {
		t.Fatalf("split scores differ from one shard scores (-want +got):\n%s", diff)
	}
	if got["two"] <= got["one"] {
		t.Fatalf("want two ranked above one, got %v", got)
	}
}

func TestSearchBM25MatchScores(t *testing.T) {
	ctx := context.Background()
	searcher := searcherForTest(t, testShardBuilder(t, nil,
		Document{Name: "f1", Content: []byte("one two three\naaaaaaaaaa\nbbbbbbbb\none two two")},
		Document{Name: "f2", Content: []byte("four five six\naaaaaaaaaa\nbbbbbbbb\nfour five five\nsix six")},
		wordsAsSymbols(Document{Name: "f3", Content: []byte("public static void main")}),
	))

	t.Run("LineMatches", func(t *testing.T) {
		q := &query.Substring{Pattern: "two"}
		sres, err := searcher.Search(ctx, q, &zoekt.SearchOptions{UseBM25Scoring: true})
		if err != nil {
			t.Fatal(err)
		}
		matches := sres.Files
		if len(matches) != 1 {
			t.Fatalf("want 1 file index, got %d", len(matches))
		}

		if len(matches[0].LineMatches) != 2 {
			t.Fatalf("want 2 chunk matches, got %d", len(matches[0].ChunkMatches))
		}

		if matches[0].LineMatches[0].LineNumber != 4 {
			t.Fatalf("want best-scoring line to be line 4, got %d", matches[0].LineMatches[0].LineNumber)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		q := &query.Substring{Pattern: "five"}
		sres, err := searcher.Search(ctx, q, &zoekt.SearchOptions{UseBM25Scoring: true, ChunkMatches: true, NumContextLines: 1})
		if err != nil {
			t.Fatal(err)
		}

		matches := sres.Files
		if len(matches) != 1 {
			t.Fatalf("want 1 file index, got %d", len(matches))
		}

		if len(matches[0].ChunkMatches) != 2 {
			t.Fatalf("want 2 chunk matches, got %d", len(matches[0].ChunkMatches))
		}

		if matches[0].ChunkMatches[0].BestLineMatch != 4 {
			t.Fatalf("want best-scoring line to be line 4, got %d", matches[0].ChunkMatches[0].BestLineMatch)
		}
	})

	t.Run("ChunkMatches with symbols", func(t *testing.T) {
		q := &query.Or{
			Children: []query.Q{
				&query.Symbol{Expr: &query.Substring{Pattern: "main"}},
				&query.Substring{Pattern: "five"},
			},
		}

		sres, err := searcher.Search(ctx, q, &zoekt.SearchOptions{UseBM25Scoring: true, ChunkMatches: true, NumContextLines: 1})
		if err != nil {
			t.Fatal(err)
		}

		matches := sres.Files
		if len(matches) != 2 {
			t.Fatalf("want 2 file index, got %d", len(matches))
		}

		foundSymbolInfo := false
		for _, m := range matches {
			for _, cm := range m.ChunkMatches {
				if len(cm.SymbolInfo) > 0 {
					foundSymbolInfo = true
				}
			}
		}

		if !foundSymbolInfo {
			t.Fatalf("want symbol info, got none")
		}
	})
}

func TestFileRestriction(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{Name: "banana1", Content: []byte("x orange y")},
		Document{Name: "banana2", Content: []byte("x apple y")},
		Document{Name: "orange", Content: []byte("x apple z")})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, query.NewAnd(
			&query.Substring{
				Pattern:  "banana",
				FileName: true,
			},
			&query.Substring{
				Pattern: "apple",
			}))

		matches := sres.Files
		if len(matches) != 1 || len(matches[0].LineMatches) != 1 {
			t.Fatalf("got %v, want 1 match", matches)
		}

		match := matches[0].LineMatches[0]
		got := string(match.Line)
		want := "x apple y"
		if got != want {
			t.Errorf("got match %#v, want line %q", match, want)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, query.NewAnd(
			&query.Substring{
				Pattern:  "banana",
				FileName: true,
			},
			&query.Substring{
				Pattern: "apple",
			}), chunkOpts)

		matches := sres.Files
		if len(matches) != 1 || len(matches[0].ChunkMatches) != 1 {
			t.Fatalf("got %v, want 1 match", matches)
		}

		match := matches[0].ChunkMatches[0]
		got := string(match.Content)
		want := "x apple y"
		if got != want {
			t.Errorf("got match %#v, want line %q", match, want)
		}
	})
}

func TestFileNameBoundary(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{Name: "banana2", Content: []byte("x apple y")},
		Document{Name: "helpers.go", Content: []byte("x apple y")},
		Document{Name: "foo", Content: []byte("x apple y")})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{
			Pattern:  "helpers.go",
			FileName: true,
		})

		matches := sres.Files
		if len(matches) != 1 || len(matches[0].LineMatches) != 1 {
			t.Fatalf("got %v, want 1 match", matches)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{
			Pattern:  "helpers.go",
			FileName: true,
		}, chunkOpts)

		matches := sres.Files
		if len(matches) != 1 || len(matches[0].ChunkMatches) != 1 {
			t.Fatalf("got %v, want 1 match", matches)
		}
	})
}

func TestDocumentOrder(t *testing.T) {
	var docs []Document
	for i := range 3 {
		docs = append(docs, Document{Name: fmt.Sprintf("f%d", i), Content: []byte("needle")})
	}

	b := testShardBuilder(t, nil, docs...)

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, query.NewAnd(
			&query.Substring{
				Pattern: "needle",
			}))

		want := []string{"f0", "f1", "f2"}
		var got []string
		for _, f := range sres.Files {
			got = append(got, f.FileName)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b,
			query.NewAnd(&query.Substring{
				Pattern: "needle",
			}),
			chunkOpts,
		)

		want := []string{"f0", "f1", "f2"}
		var got []string
		for _, f := range sres.Files {
			got = append(got, f.FileName)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})
}

func TestBranchMask(t *testing.T) {
	b := testShardBuilder(t, &zoekt.Repository{
		Branches: []zoekt.RepositoryBranch{
			{Name: "master", Version: "v-master"},
			{Name: "stable", Version: "v-stable"},
			{Name: "bonzai", Version: "v-bonzai"},
		},
	}, Document{Name: "f1", Content: []byte("needle"), Branches: []string{"master"}},
		Document{Name: "f2", Content: []byte("needle"), Branches: []string{"stable", "master"}},
		Document{Name: "f3", Content: []byte("needle"), Branches: []string{"stable", "master"}},
		Document{Name: "f4", Content: []byte("needle"), Branches: []string{"bonzai"}},
	)

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, query.NewAnd(
			&query.Substring{
				Pattern: "needle",
			},
			&query.Branch{
				Pattern: "table",
			}))

		if len(sres.Files) != 2 || sres.Files[0].FileName != "f2" || sres.Files[1].FileName != "f3" {
			t.Fatalf("got %v, want 2 result from [f2,f3]", sres.Files)
		}

		if len(sres.Files[0].Branches) != 1 || sres.Files[0].Branches[0] != "stable" {
			t.Fatalf("got %v, want 1 branch 'stable'", sres.Files[0].Branches)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, query.NewAnd(
			&query.Substring{
				Pattern: "needle",
			},
			&query.Branch{
				Pattern: "table",
			}),
			chunkOpts,
		)

		if len(sres.Files) != 2 || sres.Files[0].FileName != "f2" || sres.Files[1].FileName != "f3" {
			t.Fatalf("got %v, want 2 result from [f2,f3]", sres.Files)
		}

		if len(sres.Files[0].Branches) != 1 || sres.Files[0].Branches[0] != "stable" {
			t.Fatalf("got %v, want 1 branch 'stable'", sres.Files[0].Branches)
		}
	})
}

func TestBranchLimit(t *testing.T) {
	for limit := 64; limit <= 65; limit++ {
		r := &zoekt.Repository{}
		for i := range limit {
			s := fmt.Sprintf("b%d", i)
			r.Branches = append(r.Branches, zoekt.RepositoryBranch{
				Name: s, Version: "v-" + s,
			})
		}
		_, err := NewShardBuilder(r)
		if limit == 64 && err != nil {
			t.Fatalf("NewShardBuilder: %v", err)
		} else if limit == 65 && err == nil {
			t.Fatalf("NewShardBuilder succeeded")
		}
	}
}

func TestBranchReport(t *testing.T) {
	branches := []string{"stable", "master"}
	b := testShardBuilder(t, &zoekt.Repository{
		Branches: []zoekt.RepositoryBranch{
			{Name: "stable", Version: "vs"},
			{Name: "master", Version: "vm"},
		},
	},
		Document{Name: "f2", Content: []byte("needle"), Branches: branches})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{
			Pattern: "needle",
		})
		if len(sres.Files) != 1 {
			t.Fatalf("got %v, want 1 result from f2", sres.Files)
		}

		f := sres.Files[0]
		if !reflect.DeepEqual(f.Branches, branches) {
			t.Fatalf("got branches %q, want %q", f.Branches, branches)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{
			Pattern: "needle",
		}, chunkOpts)
		if len(sres.Files) != 1 {
			t.Fatalf("got %v, want 1 result from f2", sres.Files)
		}

		f := sres.Files[0]
		if !reflect.DeepEqual(f.Branches, branches) {
			t.Fatalf("got branches %q, want %q", f.Branches, branches)
		}
	})
}

func TestBranchVersions(t *testing.T) {
	b := testShardBuilder(t, &zoekt.Repository{
		Branches: []zoekt.RepositoryBranch{
			{Name: "stable", Version: "v-stable"},
			{Name: "master", Version: "v-master"},
		},
	}, Document{Name: "f2", Content: []byte("needle"), Branches: []string{"master"}})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{
			Pattern: "needle",
		})
		if len(sres.Files) != 1 {
			t.Fatalf("got %v, want 1 result from f2", sres.Files)
		}

		f := sres.Files[0]
		if f.Version != "v-master" {
			t.Fatalf("got file %#v, want version 'v-master'", f)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{
			Pattern: "needle",
		}, chunkOpts)
		if len(sres.Files) != 1 {
			t.Fatalf("got %v, want 1 result from f2", sres.Files)
		}

		f := sres.Files[0]
		if f.Version != "v-master" {
			t.Fatalf("got file %#v, want version 'v-master'", f)
		}
	})
}

func TestBranchVersionMatchesQuery(t *testing.T) {
	const repoID = 42
	b := testShardBuilder(t, &zoekt.Repository{
		ID: repoID,
		Branches: []zoekt.RepositoryBranch{
			{Name: "master", Version: "v-master"},
			{Name: "stable", Version: "v-stable"},
		},
	}, Document{
		Name:     "shared",
		Content:  []byte("needle"),
		Branches: []string{"master", "stable"},
	})

	tests := []struct {
		name         string
		query        query.Q
		wantVersion  string
		wantBranches []string
	}{
		{
			name:         "no branch query",
			query:        &query.Substring{Pattern: "needle"},
			wantVersion:  "v-master",
			wantBranches: []string{"master", "stable"},
		},
		{
			name: "branch query",
			query: query.NewAnd(
				&query.Substring{Pattern: "needle"},
				&query.Branch{Pattern: "stable", Exact: true},
			),
			wantVersion:  "v-stable",
			wantBranches: []string{"stable"},
		},
		{
			name: "branches repos query",
			query: query.NewAnd(
				&query.Substring{Pattern: "needle"},
				query.NewSingleBranchesRepos("stable", repoID),
			),
			wantVersion:  "v-stable",
			wantBranches: []string{"stable"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sres := searchForTest(t, b, tt.query)
			if len(sres.Files) != 1 {
				t.Fatalf("got %v, want 1 result", sres.Files)
			}

			f := sres.Files[0]
			if f.Version != tt.wantVersion {
				t.Errorf("got version %q, want %q", f.Version, tt.wantVersion)
			}
			if diff := cmp.Diff(tt.wantBranches, f.Branches); diff != "" {
				t.Errorf("branches mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func mustParseRE(s string) *syntax.Regexp {
	r, err := syntax.Parse(s, syntax.Perl)
	if err != nil {
		panic(err)
	}

	return r
}

func TestRegexp(t *testing.T) {
	content := []byte("needle the bla")
	// ----------------01234567890123

	b := testShardBuilder(t, nil,
		Document{
			Name:    "f1",
			Content: content,
		})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b,
			&query.Regexp{
				Regexp: mustParseRE("dle.*bla"),
			})

		if len(sres.Files) != 1 || len(sres.Files[0].LineMatches) != 1 {
			t.Fatalf("got %v, want 1 match in 1 file", sres.Files)
		}

		got := sres.Files[0].LineMatches[0]
		want := zoekt.LineMatch{
			LineFragments: []zoekt.LineFragmentMatch{{
				LineOffset:  3,
				Offset:      3,
				MatchLength: 11,
			}},
			Line:       content,
			FileName:   false,
			LineNumber: 1,
			LineStart:  0,
			LineEnd:    14,
		}

		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %#v, want %#v", got, want)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b,
			&query.Regexp{
				Regexp: mustParseRE("dle.*bla"),
			}, chunkOpts)

		if len(sres.Files) != 1 || len(sres.Files[0].ChunkMatches) != 1 {
			t.Fatalf("got %v, want 1 match in 1 file", sres.Files)
		}

		got := sres.Files[0].ChunkMatches[0]
		want := zoekt.ChunkMatch{
			Content:      content,
			ContentStart: zoekt.Location{ByteOffset: 0, LineNumber: 1, Column: 1},
			Ranges: []zoekt.Range{{
				Start: zoekt.Location{ByteOffset: 3, LineNumber: 1, Column: 4},
				End:   zoekt.Location{ByteOffset: 14, LineNumber: 1, Column: 15},
			}},
		}

		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatal(diff)
		}
	})
}

func TestRegexpFile(t *testing.T) {
	content := []byte("needle the bla")

	name := "let's play: find the mussel"
	b := testShardBuilder(t, nil,
		Document{Name: name, Content: content},
		Document{Name: "play.txt", Content: content})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b,
			&query.Regexp{
				Regexp:   mustParseRE("play.*mussel"),
				FileName: true,
			})

		if len(sres.Files) != 1 || len(sres.Files[0].LineMatches) != 1 {
			t.Fatalf("got %v, want 1 match in 1 file", sres.Files)
		}

		if sres.Files[0].FileName != name {
			t.Errorf("got match %#v, want name %q", sres.Files[0], name)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b,
			&query.Regexp{
				Regexp:   mustParseRE("play.*mussel"),
				FileName: true,
			}, chunkOpts)

		if len(sres.Files) != 1 || len(sres.Files[0].ChunkMatches) != 1 {
			t.Fatalf("got %v, want 1 match in 1 file", sres.Files)
		}

		if sres.Files[0].FileName != name {
			t.Errorf("got match %#v, want name %q", sres.Files[0], name)
		}
	})
}

func TestRegexpOrder(t *testing.T) {
	content := []byte("bla the needle")
	// ----------------01234567890123

	b := testShardBuilder(t, nil,
		Document{Name: "f1", Content: content})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b,
			&query.Regexp{
				Regexp: mustParseRE("dle.*bla"),
			})

		if len(sres.Files) != 0 {
			t.Fatalf("got %v, want 0 matches", sres.Files)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b,
			&query.Regexp{
				Regexp: mustParseRE("dle.*bla"),
			})

		if len(sres.Files) != 0 {
			t.Fatalf("got %v, want 0 matches", sres.Files)
		}
	})
}

func TestRepoName(t *testing.T) {
	content := []byte("bla the needle")
	// ----------------01234567890123

	b := testShardBuilder(t, &zoekt.Repository{Name: "bla"},
		Document{Name: "f1", Content: content})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b,
			query.NewAnd(
				&query.Substring{Pattern: "needle"},
				&query.Repo{Regexp: regexp.MustCompile("foo")},
			))

		if len(sres.Files) != 0 {
			t.Fatalf("got %v, want 0 matches", sres.Files)
		}

		if sres.FilesConsidered > 0 {
			t.Fatalf("got FilesConsidered %d, should have short circuited", sres.FilesConsidered)
		}

		sres = searchForTest(t, b,
			query.NewAnd(
				&query.Substring{Pattern: "needle"},
				&query.Repo{Regexp: regexp.MustCompile("bla")},
			))
		if len(sres.Files) != 1 {
			t.Fatalf("got %v, want 1 match", sres.Files)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b,
			query.NewAnd(
				&query.Substring{Pattern: "needle"},
				&query.Repo{Regexp: regexp.MustCompile("foo")},
			),
			chunkOpts,
		)

		if len(sres.Files) != 0 {
			t.Fatalf("got %v, want 0 matches", sres.Files)
		}

		if sres.FilesConsidered > 0 {
			t.Fatalf("got FilesConsidered %d, should have short circuited", sres.FilesConsidered)
		}

		sres = searchForTest(t, b,
			query.NewAnd(
				&query.Substring{Pattern: "needle"},
				&query.Repo{Regexp: regexp.MustCompile("bla")},
			))
		if len(sres.Files) != 1 {
			t.Fatalf("got %v, want 1 match", sres.Files)
		}
	})
}

func TestMergeMatches(t *testing.T) {
	t.Run("LineMatches, adjacent matches", func(t *testing.T) {
		b := testShardBuilder(t, nil,
			Document{Name: "f1", Content: []byte("blablabla")})
		sres := searchForTest(t, b,
			&query.Substring{Pattern: "bla"})

		if len(sres.Files) != 1 || len(sres.Files[0].LineMatches) != 1 {
			t.Fatalf("got %v, want 1 match", sres.Files)
		}

		if len(sres.Files[0].LineMatches[0].LineFragments) != 3 {
			t.Fatalf("got %v, want 3 fragments", sres.Files[0].LineMatches[0].LineFragments)
		}
	})

	t.Run("LineMatches, overlapping matches", func(t *testing.T) {
		b := testShardBuilder(t, nil,
			Document{Name: "f1", Content: []byte("hellogoodbye")})
		sres := searchForTest(t, b,
			&query.And{Children: []query.Q{
				&query.Substring{Pattern: "hello"},
				&query.Substring{Pattern: "logood"},
			}})

		if len(sres.Files) != 1 || len(sres.Files[0].LineMatches) != 1 {
			t.Fatalf("got %v, want 1 match", sres.Files)
		}

		lineFragments := sres.Files[0].LineMatches[0].LineFragments
		if len(lineFragments) != 1 || lineFragments[0].MatchLength != len("hello") {
			t.Fatalf("got %v, want single line fragment 'hello'", lineFragments)
		}
	})

	t.Run("ChunkMatches, no overlap", func(t *testing.T) {
		b := testShardBuilder(t, nil,
			Document{Name: "f1", Content: []byte("blablabla")})

		sres := searchForTest(t, b,
			&query.Substring{Pattern: "bla"},
			chunkOpts,
		)
		if len(sres.Files) != 1 || len(sres.Files[0].ChunkMatches) != 1 {
			t.Fatalf("got %v, want 1 match", sres.Files)
		}

		if len(sres.Files[0].ChunkMatches[0].Ranges) != 3 {
			t.Fatalf("got %v, want 3 ranges", sres.Files[0].ChunkMatches[0].Ranges)
		}
	})

	t.Run("ChunkMatches, overlapping matches", func(t *testing.T) {
		b := testShardBuilder(t, nil,
			Document{Name: "f1", Content: []byte("hellogoodbye")})
		sres := searchForTest(t, b,
			&query.And{Children: []query.Q{
				&query.Substring{Pattern: "hello"},
				&query.Substring{Pattern: "logood"},
			}}, chunkOpts)

		if len(sres.Files) != 1 || len(sres.Files[0].ChunkMatches) != 1 {
			t.Fatalf("got %v, want 1 chunk match", sres.Files)
		}

		ranges := sres.Files[0].ChunkMatches[0].Ranges
		if len(ranges) != 1 || ranges[0].Start.ByteOffset != 0 || ranges[0].End.ByteOffset != 5 {
			t.Fatalf("got %v, want single chunk range 'hello'", ranges)
		}
	})
}

func TestRepoURL(t *testing.T) {
	content := []byte("blablabla")
	b := testShardBuilder(t, &zoekt.Repository{
		Name:                 "name",
		URL:                  "URL",
		CommitURLTemplate:    "commit",
		FileURLTemplate:      "file-url",
		LineFragmentTemplate: "fragment",
	}, Document{Name: "f1", Content: content})

	sres := searchForTest(t, b, &query.Substring{Pattern: "bla"})

	if sres.RepoURLs["name"] != "file-url" {
		t.Errorf("got RepoURLs %v, want {name: URL}", sres.RepoURLs)
	}
	if sres.LineFragments["name"] != "fragment" {
		t.Errorf("got URLs %v, want {name: URL}", sres.LineFragments)
	}
}

func TestRegexpCaseSensitive(t *testing.T) {
	content := []byte("bla\nfunc unmarshalGitiles\n")
	b := testShardBuilder(t, nil, Document{
		Name:    "f1",
		Content: content,
	})

	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b,
			&query.Regexp{
				Regexp:        mustParseRE("func.*Gitiles"),
				CaseSensitive: true,
			})

		if len(res.Files) != 1 {
			t.Fatalf("got %v, want one index", res.Files)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b,
			&query.Regexp{
				Regexp:        mustParseRE("func.*Gitiles"),
				CaseSensitive: true,
			},
			chunkOpts,
		)

		if len(res.Files) != 1 {
			t.Fatalf("got %v, want one index", res.Files)
		}
	})
}

func TestRegexpCaseFolding(t *testing.T) {
	content := []byte("bla\nfunc unmarshalGitiles\n")

	b := testShardBuilder(t, nil,
		Document{Name: "f1", Content: content})
	res := searchForTest(t, b,
		&query.Regexp{
			Regexp:        mustParseRE("func.*GITILES"),
			CaseSensitive: false,
		})

	if len(res.Files) != 1 {
		t.Fatalf("got %v, want one index", res.Files)
	}

	// A case-folded literal must not turn into a case-sensitive substring of
	// its folded (upper case) runes.
	for _, s := range []string{"(?i)gitiles", "(?i)GITILES"} {
		q, err := query.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		if res := searchForTest(t, b, q); len(res.Files) != 1 {
			t.Errorf("%s: got %v, want one file", s, res.Files)
		}
	}
}

func TestRegexpUnicodeFold(t *testing.T) {
	for _, tc := range []struct{ expr, subject string }{
		{"case:no content:σσσ$", "σσς"},
		{"case:yes file:(?i:sss){1}", "ssſ"},
	} {
		t.Run(tc.expr, func(t *testing.T) {
			b := testShardBuilder(t, nil, Document{Name: tc.subject, Content: []byte(tc.subject)})
			q, err := query.Parse(tc.expr)
			if err != nil {
				t.Fatal(err)
			}
			res := searchForTest(t, b, q)
			if len(res.Files) != 1 {
				t.Fatalf("got %d files, want one matching %q", len(res.Files), tc.subject)
			}
			matches := res.Files[0].LineMatches
			if len(matches) != 1 || len(matches[0].LineFragments) != 1 {
				t.Fatalf("got line matches %v, want one fragment", matches)
			}
			f := matches[0].LineFragments[0]
			if f.Offset != 0 || f.MatchLength != len(tc.subject) {
				t.Errorf("got fragment %v, want [0,%d)", f, len(tc.subject))
			}
		})
	}
}

func TestCaseRegexp(t *testing.T) {
	content := []byte("BLABLABLA")
	b := testShardBuilder(t, nil,
		Document{Name: "f1", Content: content})

	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b,
			&query.Regexp{
				Regexp:        mustParseRE("[xb][xl][xa]"),
				CaseSensitive: true,
			})

		if len(res.Files) > 0 {
			t.Fatalf("got %v, want no matches", res.Files)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b,
			&query.Regexp{
				Regexp:        mustParseRE("[xb][xl][xa]"),
				CaseSensitive: true,
			},
			chunkOpts,
		)

		if len(res.Files) > 0 {
			t.Fatalf("got %v, want no matches", res.Files)
		}
	})
}

func TestNegativeRegexp(t *testing.T) {
	content := []byte("BLABLABLA needle bla")
	b := testShardBuilder(t, nil,
		Document{Name: "f1", Content: content})

	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b,
			query.NewAnd(
				&query.Substring{
					Pattern: "needle",
				},
				&query.Not{
					Child: &query.Regexp{
						Regexp: mustParseRE(".cs"),
					},
				}))

		if len(res.Files) != 1 {
			t.Fatalf("got %v, want 1 match", res.Files)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b,
			query.NewAnd(
				&query.Substring{
					Pattern: "needle",
				},
				&query.Not{
					Child: &query.Regexp{
						Regexp: mustParseRE(".cs"),
					},
				},
			),
			chunkOpts)

		if len(res.Files) != 1 {
			t.Fatalf("got %v, want 1 match", res.Files)
		}
	})
}

func TestSymbolRank(t *testing.T) {
	t.Skip()

	content := []byte("func bla() blubxxxxx")
	// ----------------01234567890123456789
	b := testShardBuilder(t, nil,
		Document{
			Name:    "f1",
			Content: content,
		}, Document{
			Name:    "f2",
			Content: content,
			Symbols: []DocumentSection{{5, 8}},
		}, Document{
			Name:    "f3",
			Content: content,
		})

	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b,
			&query.Substring{
				CaseSensitive: false,
				Pattern:       "bla",
			})

		if len(res.Files) != 3 {
			t.Fatalf("got %d files, want 3 files. Full data: %v", len(res.Files), res.Files)
		}
		if res.Files[0].FileName != "f2" {
			t.Errorf("got %#v, want 'f2' as top index", res.Files[0])
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b,
			&query.Substring{
				CaseSensitive: false,
				Pattern:       "bla",
			}, chunkOpts)

		if len(res.Files) != 3 {
			t.Fatalf("got %d files, want 3 files. Full data: %v", len(res.Files), res.Files)
		}
		if res.Files[0].FileName != "f2" {
			t.Errorf("got %#v, want 'f2' as top index", res.Files[0])
		}
	})
}

func TestSymbolRankRegexpUTF8(t *testing.T) {
	t.Skip()

	prefix := strings.Repeat(string([]rune{kelvinCodePoint}), 100) + "\n"
	content := []byte(prefix +
		"func bla() blub")
	// ------012345678901234
	b := testShardBuilder(t, nil,
		Document{
			Name:    "f1",
			Content: content,
		}, Document{
			Name:    "f2",
			Content: content,
			Symbols: []DocumentSection{{uint32(len(prefix) + 5), uint32(len(prefix) + 8)}},
		}, Document{
			Name:    "f3",
			Content: content,
		})

	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b,
			&query.Regexp{
				Regexp: mustParseRE("b.a"),
			})

		if len(res.Files) != 3 {
			t.Fatalf("got %#v, want 3 files", res.Files)
		}
		if res.Files[0].FileName != "f2" {
			t.Errorf("got %#v, want 'f2' as top index", res.Files[0])
		}
	})

	t.Run("ChunjkMatches", func(t *testing.T) {
		res := searchForTest(t, b,
			&query.Regexp{
				Regexp: mustParseRE("b.a"),
			}, chunkOpts)

		if len(res.Files) != 3 {
			t.Fatalf("got %#v, want 3 files", res.Files)
		}
		if res.Files[0].FileName != "f2" {
			t.Errorf("got %#v, want 'f2' as top index", res.Files[0])
		}
	})
}

func TestPartialSymbolRank(t *testing.T) {
	t.Skip()

	content := []byte("func bla() blub")
	// ----------------012345678901234

	b := testShardBuilder(t, nil,
		Document{
			Name:    "f1",
			Content: content,
			Symbols: []DocumentSection{{4, 9}},
		}, Document{
			Name:    "f2",
			Content: content,
			Symbols: []DocumentSection{{4, 8}},
		}, Document{
			Name:    "f3",
			Content: content,
			Symbols: []DocumentSection{{4, 9}},
		})

	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b,
			&query.Substring{
				Pattern: "bla",
			})

		if len(res.Files) != 3 {
			t.Fatalf("got %#v, want 3 files", res.Files)
		}
		if res.Files[0].FileName != "f2" {
			t.Errorf("got %#v, want 'f2' as top index", res.Files[0])
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b,
			&query.Substring{
				Pattern: "bla",
			}, chunkOpts)

		if len(res.Files) != 3 {
			t.Fatalf("got %#v, want 3 files", res.Files)
		}
		if res.Files[0].FileName != "f2" {
			t.Errorf("got %#v, want 'f2' as top index", res.Files[0])
		}
	})
}

func TestNegativeRepo(t *testing.T) {
	content := []byte("bla the needle")
	// ----------------01234567890123
	b := testShardBuilder(t, &zoekt.Repository{
		Name: "bla",
	}, Document{Name: "f1", Content: content})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b,
			query.NewAnd(
				&query.Substring{Pattern: "needle"},
				&query.Not{Child: &query.Repo{Regexp: regexp.MustCompile("bla")}},
			))

		if len(sres.Files) != 0 {
			t.Fatalf("got %v, want 0 matches", sres.Files)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b,
			query.NewAnd(
				&query.Substring{Pattern: "needle"},
				&query.Not{Child: &query.Repo{Regexp: regexp.MustCompile("bla")}},
			), chunkOpts)

		if len(sres.Files) != 0 {
			t.Fatalf("got %v, want 0 matches", sres.Files)
		}
	})
}

func TestListRepos(t *testing.T) {
	content := []byte("bla the needle\n")
	// ----------------012345678901234-

	t.Run("default and minimal fallback", func(t *testing.T) {
		repo := &zoekt.Repository{
			Name:     "reponame",
			Branches: []zoekt.RepositoryBranch{{Name: "main"}, {Name: "dev"}},
		}
		b := testShardBuilder(t, repo,
			Document{Name: "f1", Content: content, Branches: []string{"main", "dev"}},
			Document{Name: "f2", Content: content, Branches: []string{"main"}},
			Document{Name: "f2", Content: content, Branches: []string{"dev"}},
			Document{Name: "f3", Content: content, Branches: []string{"dev"}})

		searcher := searcherForTest(t, b)

		for _, opts := range []*zoekt.ListOptions{
			nil,
			{},
			{Field: zoekt.RepoListFieldRepos},
			{Field: zoekt.RepoListFieldReposMap},
		} {
			t.Run(fmt.Sprint(opts), func(t *testing.T) {
				q := &query.Repo{Regexp: regexp.MustCompile("epo")}

				res, err := searcher.List(context.Background(), q, opts)
				if err != nil {
					t.Fatalf("List(%v): %v", q, err)
				}

				want := &zoekt.RepoList{
					Repos: []*zoekt.RepoListEntry{{
						Repository: *repo,
						Stats: zoekt.RepoStats{
							Documents:        4,
							ContentBytes:     68, // (15 bytes of content and 2 bytes of filename) x 4
							FileContentBytes: 60,
							Shards:           1,

							NewLinesCount:              4,
							DefaultBranchNewLinesCount: 2,
							OtherBranchesNewLinesCount: 3,
						},
					}},
					Stats: zoekt.RepoStats{
						Repos:            1,
						Documents:        4,
						ContentBytes:     68,
						FileContentBytes: 60,
						Shards:           1,

						NewLinesCount:              4,
						DefaultBranchNewLinesCount: 2,
						OtherBranchesNewLinesCount: 3,
					},
				}
				ignored := []cmp.Option{
					cmpopts.EquateEmpty(),
					cmpopts.IgnoreFields(zoekt.RepoListEntry{}, "IndexMetadata"),
					cmpopts.IgnoreFields(zoekt.RepoStats{}, "IndexBytes"),
					cmpopts.IgnoreFields(zoekt.Repository{}, "SubRepoMap"),
					cmpopts.IgnoreFields(zoekt.Repository{}, "priority"),
				}
				if diff := cmp.Diff(want, res, ignored...); diff != "" {
					t.Fatalf("mismatch (-want +got):\n%s", diff)
				}

				q = &query.Repo{Regexp: regexp.MustCompile("bla")}
				res, err = searcher.List(context.Background(), q, nil)
				if err != nil {
					t.Fatalf("List(%v): %v", q, err)
				}
				if len(res.Repos) != 0 || len(res.ReposMap) != 0 {
					t.Fatalf("got %v, want 0 matches", res)
				}
			})
		}
	})

	t.Run("minimal", func(t *testing.T) {
		repo := &zoekt.Repository{
			ID:        1234,
			Name:      "reponame",
			Branches:  []zoekt.RepositoryBranch{{Name: "main"}, {Name: "dev"}},
			RawConfig: map[string]string{"repoid": "1234"},
		}
		b := testShardBuilder(t, repo,
			Document{Name: "f1", Content: content, Branches: []string{"main", "dev"}},
			Document{Name: "f2", Content: content, Branches: []string{"main"}},
			Document{Name: "f2", Content: content, Branches: []string{"dev"}},
			Document{Name: "f3", Content: content, Branches: []string{"dev"}})

		searcher := searcherForTest(t, b)

		q := &query.Repo{Regexp: regexp.MustCompile("epo")}
		res, err := searcher.List(context.Background(), q, &zoekt.ListOptions{Field: zoekt.RepoListFieldReposMap})
		if err != nil {
			t.Fatalf("List(%v): %v", q, err)
		}

		want := &zoekt.RepoList{
			ReposMap: zoekt.ReposMap{
				repo.ID: {
					HasSymbols: repo.HasSymbols,
					Branches:   repo.Branches,
				},
			},
			Stats: zoekt.RepoStats{
				Repos:                      1,
				Shards:                     1,
				Documents:                  4,
				IndexBytes:                 340,
				ContentBytes:               68,
				FileContentBytes:           60,
				NewLinesCount:              4,
				DefaultBranchNewLinesCount: 2,
				OtherBranchesNewLinesCount: 3,
			},
		}

		ignored := []cmp.Option{
			cmpopts.IgnoreFields(zoekt.MinimalRepoListEntry{}, "IndexTimeUnix"),
		}
		if diff := cmp.Diff(want, res, ignored...); diff != "" {
			t.Fatalf("mismatch (-want +got):\n%s", diff)
		}

		q = &query.Repo{Regexp: regexp.MustCompile("bla")}
		res, err = searcher.List(context.Background(), q, &zoekt.ListOptions{Field: zoekt.RepoListFieldReposMap})
		if err != nil {
			t.Fatalf("List(%v): %v", q, err)
		}
		if len(res.Repos) != 0 || len(res.ReposMap) != 0 {
			t.Fatalf("got %v, want 0 matches", res)
		}
	})
}

func TestListReposByContent(t *testing.T) {
	content := []byte("bla the needle")

	for _, compound := range []bool{false, true} {
		t.Run(fmt.Sprintf("compound=%t", compound), func(t *testing.T) {
			var b *ShardBuilder
			if compound {
				b = testShardBuilderCompound(t, []*zoekt.Repository{{Name: "reponame"}, {Name: "other"}}, [][]Document{
					{{Name: "f1", Content: content}, {Name: "f2", Content: content}},
					{{Name: "f1", Content: []byte("other content")}},
				})
			} else {
				b = testShardBuilder(t, &zoekt.Repository{Name: "reponame"},
					Document{Name: "f1", Content: content},
					Document{Name: "f2", Content: content})
			}
			searcher := searcherForTest(t, b)
			defer searcher.Close()
			q := &query.Substring{Pattern: "needle"}
			res, err := searcher.List(context.Background(), q, nil)
			if err != nil {
				t.Fatalf("List(%v): %v", q, err)
			}
			if len(res.Repos) != 1 || res.Repos[0].Repository.Name != "reponame" {
				t.Fatalf("got %v, want 1 matches", res)
			}
			if got := res.Repos[0].Stats.Shards; got != 1 {
				t.Fatalf("got %d, want 1 shard", got)
			}
			q = &query.Substring{Pattern: "foo"}
			res, err = searcher.List(context.Background(), q, nil)
			if err != nil {
				t.Fatalf("List(%v): %v", q, err)
			}
			if len(res.Repos) != 0 {
				t.Fatalf("got %v, want 0 matches", res)
			}
		})
	}
}

func TestListReposSameName(t *testing.T) {
	var repos []*zoekt.Repository
	var docs [][]Document
	for i := range 3 {
		label := fmt.Sprintf("repo%d", i)
		repos = append(repos, &zoekt.Repository{
			ID:       uint32(i),
			Name:     "same-name",
			Branches: []zoekt.RepositoryBranch{{Name: label}},
			Metadata: map[string]string{"label": label},
		})
		docs = append(docs, []Document{{
			Name:     "file",
			Content:  []byte(label + "\n"),
			Branches: []string{label},
		}})
	}
	s := searcherForTest(t, testShardBuilderCompound(t, repos, docs))
	defer s.Close()
	all, err := s.List(context.Background(), &query.Const{Value: true}, nil)
	if err != nil {
		t.Fatal(err)
	}

	for i, repo := range repos {
		label := repo.Branches[0].Name
		for _, q := range []query.Q{
			query.NewRepoIDs(repo.ID),
			&query.Substring{Pattern: label},
			&query.Branch{Pattern: label, Exact: true},
			&query.Meta{Field: "label", Value: regexp.MustCompile("^" + label + "$")},
			&query.And{Children: []query.Q{query.NewRepoIDs(repo.ID), &query.Substring{Pattern: label}}},
		} {
			for _, field := range []zoekt.RepoListField{zoekt.RepoListFieldRepos, zoekt.RepoListFieldReposMap} {
				t.Run(fmt.Sprintf("%d/%s/%d", repo.ID, q, field), func(t *testing.T) {
					got, err := s.List(context.Background(), q, &zoekt.ListOptions{Field: field})
					if err != nil {
						t.Fatal(err)
					}
					rle := all.Repos[i]
					want := &zoekt.RepoList{Stats: rle.Stats}
					want.Stats.Repos = 1
					if field == zoekt.RepoListFieldRepos || repo.ID == 0 {
						want.Repos = []*zoekt.RepoListEntry{rle}
					} else {
						want.ReposMap = zoekt.ReposMap{repo.ID: {
							HasSymbols:    rle.Repository.HasSymbols,
							Branches:      rle.Repository.Branches,
							IndexTimeUnix: rle.IndexMetadata.IndexTime.Unix(),
						}}
					}
					if !cmp.Equal(want, got, cmpopts.EquateEmpty(), cmpopts.IgnoreFields(zoekt.Repository{}, "priority")) {
						t.Errorf("List(%v) returned %d Repos, %d ReposMap, stats %+v; want ID %d, stats %+v", q, len(got.Repos), len(got.ReposMap), got.Stats, repo.ID, want.Stats)
					}
				})
			}
		}
	}
}

// TestListReposByContentCompound checks that List reports every repository of
// a compound shard that has a match, however many matches the repositories
// before it have. type:repo sub-queries are evaluated with List.
func TestListReposByContentCompound(t *testing.T) {
	// 101 repositories whose first file has 1000 matches each, so the matches
	// before the last repository add up to 100,000, the default
	// ShardMaxMatchCount.
	const repoCount = 101
	content := []byte(strings.Repeat("needle\n", 1000))
	var repos []*zoekt.Repository
	var docs [][]Document
	for i := range repoCount {
		repos = append(repos, &zoekt.Repository{Name: fmt.Sprintf("repo%03d", i), ID: uint32(i + 1)})
		docs = append(docs, []Document{{Name: "f1", Content: content}})
	}

	searcher := searcherForTest(t, testShardBuilderCompound(t, repos, docs))
	q := &query.Substring{Pattern: "needle"}
	res, err := searcher.List(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("List(%v): %v", q, err)
	}
	if len(res.Repos) != repoCount {
		listed := map[string]bool{}
		for _, r := range res.Repos {
			listed[r.Repository.Name] = true
		}
		var missing []string
		for _, r := range repos {
			if !listed[r.Name] {
				missing = append(missing, r.Name)
			}
		}
		t.Fatalf("listed %d of %d repositories, missing %v", len(res.Repos), repoCount, missing)
	}
}

func TestMetadata(t *testing.T) {
	content := []byte("bla the needle")

	b := testShardBuilder(t, &zoekt.Repository{
		Name: "reponame",
	}, Document{Name: "f1", Content: content},
		Document{Name: "f2", Content: content})

	var buf bytes.Buffer
	if err := b.Write(&buf); err != nil {
		t.Fatal(err)
	}
	f := &memSeeker{buf.Bytes()}

	rd, _, err := ReadMetadata(f)
	if err != nil {
		t.Fatalf("ReadMetadata: %v", err)
	}

	if got, want := rd[0].Name, "reponame"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestRepoWithMetadata(t *testing.T) {
	sb := newShardBuilder(0)
	sb.repoList = []zoekt.Repository{
		{
			Name:     "repo1",
			Metadata: map[string]string{"language": "go", "custom_key": "value"},
		},
	}

	var buf bytes.Buffer
	if err := sb.Write(&buf); err != nil {
		t.Fatalf("failed to write shard: %v", err)
	}

	// Simulate reading the shard back
	f := &memSeeker{buf.Bytes()}
	repoMetaData, _, err := ReadMetadata(f)
	if err != nil {
		t.Fatalf("failed to read metadata: %v", err)
	}

	// Verify the metadata
	if len(repoMetaData) != 1 {
		t.Fatalf("expected 1 repository, got %d", len(repoMetaData))
	}
	if got, want := repoMetaData[0].Metadata["language"], "go"; got != want {
		t.Errorf("expected metadata 'language' to be %q, got %q", want, got)
	}
	if got, want := repoMetaData[0].Metadata["custom_key"], "value"; got != want {
		t.Errorf("expected metadata 'custom_key' to be %q, got %q", want, got)
	}
}

func TestOr(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{Name: "f1", Content: []byte("needle")},
		Document{Name: "f2", Content: []byte("banana")})
	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, query.NewOr(
			&query.Substring{Pattern: "needle"},
			&query.Substring{Pattern: "banana"}))

		if len(sres.Files) != 2 {
			t.Fatalf("got %v, want 2 files", sres.Files)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, query.NewOr(
			&query.Substring{Pattern: "needle"},
			&query.Substring{Pattern: "banana"}))

		if len(sres.Files) != 2 {
			t.Fatalf("got %v, want 2 files", sres.Files)
		}
	})
}

func TestFrequency(t *testing.T) {
	content := []byte("sla _Py_HashDouble(double v sla las las shd dot dot")

	b := testShardBuilder(t, nil,
		Document{
			Name:    "f1",
			Content: content,
		})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{Pattern: "slashdot"})
		if len(sres.Files) != 0 {
			t.Errorf("got %v, wanted 0 matches", sres.Files)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{Pattern: "slashdot"}, chunkOpts)
		if len(sres.Files) != 0 {
			t.Errorf("got %v, wanted 0 matches", sres.Files)
		}
	})
}

func TestMatchNewline(t *testing.T) {
	re, err := syntax.Parse("[^a]a", syntax.ClassNL)
	if err != nil {
		t.Fatalf("syntax.Parse: %v", err)
	}

	content := []byte("pqr\nalex")

	b := testShardBuilder(t, nil,
		Document{
			Name:    "f1",
			Content: content,
		})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Regexp{Regexp: re, CaseSensitive: true})
		if len(sres.Files) != 1 {
			t.Errorf("got %v, wanted 1 matches", sres.Files)
		} else if l := sres.Files[0].LineMatches[0].Line; !bytes.Equal(l, content[len("pqr\n"):]) {
			t.Errorf("got match line %q, want %q", l, content)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Regexp{Regexp: re, CaseSensitive: true}, chunkOpts)
		if len(sres.Files) != 1 {
			t.Errorf("got %v, wanted 1 matches", sres.Files)
		} else if c := sres.Files[0].ChunkMatches[0].Content; !bytes.Equal(c, content) {
			t.Errorf("got match line %q, want %q", c, content)
		}
	})
}

func TestSubRepo(t *testing.T) {
	subRepos := map[string]*zoekt.Repository{
		"sub": {
			Name:                 "sub-name",
			LineFragmentTemplate: "sub-line",
		},
	}

	content := []byte("pqr\nalex")

	b := testShardBuilder(t, &zoekt.Repository{
		SubRepoMap: subRepos,
	}, Document{
		Name:              "sub/f1",
		Content:           content,
		SubRepositoryPath: "sub",
	})

	sres := searchForTest(t, b, &query.Substring{Pattern: "alex"})
	if len(sres.Files) != 1 {
		t.Fatalf("got %v, wanted 1 matches", sres.Files)
	}

	f := sres.Files[0]
	if f.SubRepositoryPath != "sub" || f.SubRepositoryName != "sub-name" {
		t.Errorf("got %#v, want SubRepository{Path,Name} = {'sub', 'sub-name'}", f)
	}

	if sres.LineFragments["sub-name"] != "sub-line" {
		t.Errorf("got LineFragmentTemplate %v, want {'sub':'sub-line'}", sres.LineFragments)
	}
}

func TestSearchEither(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{Name: "f1", Content: []byte("bla needle bla")},
		Document{Name: "needle-file-branch", Content: []byte("bla content")})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{Pattern: "needle"})
		if len(sres.Files) != 2 {
			t.Fatalf("got %v, wanted 2 matches", sres.Files)
		}

		sres = searchForTest(t, b, &query.Substring{Pattern: "needle", Content: true})
		if len(sres.Files) != 1 {
			t.Fatalf("got %v, wanted 1 index", sres.Files)
		}

		if got, want := sres.Files[0].FileName, "f1"; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b, &query.Substring{Pattern: "needle"}, chunkOpts)
		if len(sres.Files) != 2 {
			t.Fatalf("got %v, wanted 2 matches", sres.Files)
		}

		sres = searchForTest(t, b, &query.Substring{Pattern: "needle", Content: true}, chunkOpts)
		if len(sres.Files) != 1 {
			t.Fatalf("got %v, wanted 1 index", sres.Files)
		}

		if got, want := sres.Files[0].FileName, "f1"; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
}

func TestUnicodeExactMatch(t *testing.T) {
	needle := "néédlÉ"
	content := []byte("blá blá " + needle + " blâ")

	b := testShardBuilder(t, nil,
		Document{Name: "f1", Content: content})

	t.Run("LineMatches", func(t *testing.T) {
		if res := searchForTest(t, b, &query.Substring{Pattern: needle, CaseSensitive: true}); len(res.Files) != 1 {
			t.Fatalf("case sensitive: got %v, wanted 1 index", res.Files)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, &query.Substring{Pattern: needle, CaseSensitive: true}, chunkOpts)
		if len(res.Files) != 1 {
			t.Fatalf("case sensitive: got %v, wanted 1 index", res.Files)
		}
	})
}

func TestUnicodeCoverContent(t *testing.T) {
	needle := "néédlÉ"
	content := []byte("blá blá " + needle + " blâ")

	b := testShardBuilder(t, nil,
		Document{Name: "f1", Content: content})

	t.Run("LineMatches", func(t *testing.T) {
		if res := searchForTest(t, b, &query.Substring{Pattern: "NÉÉDLÉ", CaseSensitive: true}); len(res.Files) != 0 {
			t.Fatalf("case sensitive: got %v, wanted 0 index", res.Files)
		}

		res := searchForTest(t, b, &query.Substring{Pattern: "NÉÉDLÉ"})
		if len(res.Files) != 1 {
			t.Fatalf("case insensitive: got %v, wanted 1 index", res.Files)
		}

		if got, want := res.Files[0].LineMatches[0].LineFragments[0].Offset, uint32(strings.Index(string(content), needle)); got != want {
			t.Errorf("got %d want %d", got, want)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, &query.Substring{Pattern: "NÉÉDLÉ", CaseSensitive: true}, chunkOpts)
		if len(res.Files) != 0 {
			t.Fatalf("case sensitive: got %v, wanted 0 index", res.Files)
		}

		res = searchForTest(t, b, &query.Substring{Pattern: "NÉÉDLÉ"}, chunkOpts)
		if len(res.Files) != 1 {
			t.Fatalf("case insensitive: got %v, wanted 1 index", res.Files)
		}

		got := res.Files[0].ChunkMatches[0].Ranges[0].Start.ByteOffset
		want := uint32(strings.Index(string(content), needle))
		if got != want {
			t.Errorf("got %d want %d", got, want)
		}
	})
}

func TestUnicodeNonCoverContent(t *testing.T) {
	needle := "nééáádlÉ"
	content := []byte("blá blá " + needle + " blâ")

	b := testShardBuilder(t, nil,
		Document{Name: "f1", Content: content})

	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, &query.Substring{Pattern: "NÉÉÁÁDLÉ", Content: true})
		if len(res.Files) != 1 {
			t.Fatalf("got %v, wanted 1 index", res.Files)
		}

		if got, want := res.Files[0].LineMatches[0].LineFragments[0].Offset, uint32(strings.Index(string(content), needle)); got != want {
			t.Errorf("got %d want %d", got, want)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, &query.Substring{Pattern: "NÉÉÁÁDLÉ", Content: true}, chunkOpts)
		if len(res.Files) != 1 {
			t.Fatalf("got %v, wanted 1 index", res.Files)
		}

		got := res.Files[0].ChunkMatches[0].Ranges[0].Start.ByteOffset
		want := uint32(strings.Index(string(content), needle))
		if got != want {
			t.Errorf("got %d want %d", got, want)
		}
	})
}

const kelvinCodePoint = 8490

func TestUnicodeVariableLength(t *testing.T) {
	lower := 'k'
	upper := rune(kelvinCodePoint)

	needle := "nee" + string([]rune{lower}) + "eed"
	corpus := []byte("nee" + string([]rune{upper}) + "eed" +
		" ee" + string([]rune{lower}) + "ee" +
		" ee" + string([]rune{upper}) + "ee")

	t.Run("LineMatches", func(t *testing.T) {
		b := testShardBuilder(t, nil,
			Document{Name: "f1", Content: corpus})

		res := searchForTest(t, b, &query.Substring{Pattern: needle, Content: true})
		if len(res.Files) != 1 {
			t.Fatalf("got %v, wanted 1 index", res.Files)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		b := testShardBuilder(t, nil,
			Document{Name: "f1", Content: corpus})

		res := searchForTest(t, b, &query.Substring{Pattern: needle, Content: true}, chunkOpts)
		if len(res.Files) != 1 {
			t.Fatalf("got %v, wanted 1 index", res.Files)
		}
	})
}

func TestUnicodeFileStartOffsets(t *testing.T) {
	unicode := "世界"
	wat := "waaaaaat"
	b := testShardBuilder(t, nil,
		Document{
			Name:    "f1",
			Content: []byte(unicode),
		},
		Document{
			Name:    "f2",
			Content: []byte(wat),
		},
	)
	q := &query.Substring{Pattern: wat, Content: true}
	res := searchForTest(t, b, q)
	if len(res.Files) != 1 {
		t.Fatalf("got %v, wanted 1 index", res.Files)
	}
}

func TestSearchFourByteUTF8(t *testing.T) {
	for _, prefix := range []string{
		strings.Repeat("😀", 74) + "ab😀",
		strings.Repeat("😀", 76),
	} {
		content := []byte(prefix + "needle")
		b := testShardBuilder(t, nil, Document{
			Name:    "utf8",
			Content: content,
			Symbols: []DocumentSection{{uint32(len(prefix)), uint32(len(content))}},
		})
		searcher := searcherForTest(t, b)
		t.Cleanup(searcher.Close)
		for _, q := range []query.Q{
			&query.Substring{Pattern: "needle", Content: true, CaseSensitive: true},
			&query.Substring{Pattern: "NEEDLE", Content: true},
			&query.Regexp{Regexp: mustParseRE("need.e"), Content: true, CaseSensitive: true},
			&query.Symbol{Expr: &query.Substring{Pattern: "needle", CaseSensitive: true}},
		} {
			for _, chunks := range []bool{false, true} {
				t.Run(fmt.Sprintf("%d/%s/chunks=%t", len(prefix), q, chunks), func(t *testing.T) {
					defer func() {
						if recovered := recover(); recovered != nil {
							t.Errorf("Search panicked for valid UTF-8: %v", recovered)
						}
					}()
					res, err := searcher.Search(context.Background(), q, &zoekt.SearchOptions{ChunkMatches: chunks})
					if err != nil {
						t.Fatal(err)
					}
					if len(res.Files) != 1 {
						t.Fatalf("Search found %d files; want 1", len(res.Files))
					}
					var offset, size uint32
					if chunks {
						if len(res.Files[0].ChunkMatches) != 1 || len(res.Files[0].ChunkMatches[0].Ranges) != 1 {
							t.Fatalf("Search returned chunks %v; want one match", res.Files[0].ChunkMatches)
						}
						r := res.Files[0].ChunkMatches[0].Ranges[0]
						offset, size = r.Start.ByteOffset, r.End.ByteOffset-r.Start.ByteOffset
					} else {
						if len(res.Files[0].LineMatches) != 1 || len(res.Files[0].LineMatches[0].LineFragments) != 1 {
							t.Fatalf("Search returned lines %v; want one match", res.Files[0].LineMatches)
						}
						m := res.Files[0].LineMatches[0].LineFragments[0]
						offset, size = m.Offset, uint32(m.MatchLength)
					}
					if offset != uint32(len(prefix)) || size != uint32(len("needle")) {
						t.Errorf("match offset/length = %d/%d, want %d/%d", offset, size, len(prefix), len("needle"))
					}
				})
			}
		}
	}
}

func TestLongFileUTF8(t *testing.T) {
	needle := "neeedle"

	// 6 bytes.
	unicode := "世界"
	content := []byte(strings.Repeat(unicode, 100) + needle)
	b := testShardBuilder(t, nil,
		Document{
			Name:    "f1",
			Content: []byte(strings.Repeat("a", 50)),
		},
		Document{
			Name:    "f2",
			Content: content,
		})

	t.Run("LineMatches", func(t *testing.T) {
		q := &query.Substring{Pattern: needle, Content: true}
		res := searchForTest(t, b, q)
		if len(res.Files) != 1 {
			t.Errorf("got %v, want 1 result", res)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		q := &query.Substring{Pattern: needle, Content: true}
		res := searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != 1 {
			t.Errorf("got %v, want 1 result", res)
		}
	})
}

func TestEstimateDocCount(t *testing.T) {
	content := []byte("bla needle bla")
	b := testShardBuilder(t, &zoekt.Repository{Name: "reponame"},
		Document{Name: "f1", Content: content},
		Document{Name: "f2", Content: content},
	)

	t.Run("LineMatches", func(t *testing.T) {
		if sres := searchForTest(t, b,
			query.NewAnd(
				&query.Substring{Pattern: "needle"},
				&query.Repo{Regexp: regexp.MustCompile("reponame")},
			), zoekt.SearchOptions{
				EstimateDocCount: true,
			}); sres.ShardFilesConsidered != 2 {
			t.Errorf("got FilesConsidered = %d, want 2", sres.FilesConsidered)
		}
		if sres := searchForTest(t, b,
			query.NewAnd(
				&query.Substring{Pattern: "needle"},
				&query.Repo{Regexp: regexp.MustCompile("nomatch")},
			), zoekt.SearchOptions{
				EstimateDocCount: true,
			}); sres.ShardFilesConsidered != 0 {
			t.Errorf("got FilesConsidered = %d, want 0", sres.FilesConsidered)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		if sres := searchForTest(t, b,
			query.NewAnd(
				&query.Substring{Pattern: "needle"},
				&query.Repo{Regexp: regexp.MustCompile("reponame")},
			), zoekt.SearchOptions{
				EstimateDocCount: true,
				ChunkMatches:     true,
			}); sres.ShardFilesConsidered != 2 {
			t.Errorf("got FilesConsidered = %d, want 2", sres.FilesConsidered)
		}
		if sres := searchForTest(t, b,
			query.NewAnd(
				&query.Substring{Pattern: "needle"},
				&query.Repo{Regexp: regexp.MustCompile("nomatch")},
			), zoekt.SearchOptions{
				EstimateDocCount: true,
				ChunkMatches:     true,
			}); sres.ShardFilesConsidered != 0 {
			t.Errorf("got FilesConsidered = %d, want 0", sres.FilesConsidered)
		}
	})
}

func TestUTF8CorrectCorpus(t *testing.T) {
	needle := "neeedle"

	// 6 bytes.
	unicode := "世界"
	b := testShardBuilder(t, nil,
		Document{
			Name:    "f1",
			Content: []byte(strings.Repeat(unicode, 100)),
		},
		Document{
			Name:    "xxxxxneeedle",
			Content: []byte("hello"),
		})

	t.Run("LineMatches", func(t *testing.T) {
		q := &query.Substring{Pattern: needle, FileName: true}
		res := searchForTest(t, b, q)
		if len(res.Files) != 1 {
			t.Errorf("got %v, want 1 result", res)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		q := &query.Substring{Pattern: needle, FileName: true}
		res := searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != 1 {
			t.Errorf("got %v, want 1 result", res)
		}
	})
}

func TestBuilderStats(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{
			Name:    "f1",
			Content: []byte(strings.Repeat("abcd", 1024)),
		})
	var buf bytes.Buffer
	if err := b.Write(&buf); err != nil {
		t.Fatal(err)
	}

	if got, want := b.ContentSize(), uint32(2+4*1024); got != want {
		t.Errorf("got %d, want %d", got, want)
	}
}

func TestIOStats(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{
			Name:    "f1",
			Content: []byte(strings.Repeat("abcd", 1024)),
		})

	t.Run("LineMatches", func(t *testing.T) {
		q := &query.Substring{Pattern: "abc", CaseSensitive: true, Content: true}
		res := searchForTest(t, b, q)

		// 4096 (content) + 2 (overhead: newlines or doc sections)
		if got, want := res.ContentBytesLoaded, int64(4098); got != want {
			t.Errorf("got content I/O %d, want %d", got, want)
		}

		// 1024 entries, each 4 bytes apart. 4 fits into single byte
		// delta encoded.
		if got, want := res.IndexBytesLoaded, int64(1024); got != want {
			t.Errorf("got index I/O %d, want %d", got, want)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		q := &query.Substring{Pattern: "abc", CaseSensitive: true, Content: true}
		res := searchForTest(t, b, q, chunkOpts)

		// 4096 (content) + 2 (overhead: newlines or doc sections)
		if got, want := res.ContentBytesLoaded, int64(4098); got != want {
			t.Errorf("got content I/O %d, want %d", got, want)
		}

		// 1024 entries, each 4 bytes apart. 4 fits into single byte
		// delta encoded.
		if got, want := res.IndexBytesLoaded, int64(1024); got != want {
			t.Errorf("got index I/O %d, want %d", got, want)
		}
	})

	t.Run("LineMatches with BM25", func(t *testing.T) {
		q := &query.Substring{Pattern: "abc", CaseSensitive: true, Content: true}
		res := searchForTest(t, b, q, zoekt.SearchOptions{UseBM25Scoring: true})

		// 4096 (content) + 2 (overhead: newlines or doc sections)
		if got, want := res.ContentBytesLoaded, int64(4098); got != want {
			t.Errorf("got content I/O %d, want %d", got, want)
		}

		// 1024 entries, each 4 bytes apart. 4 fits into single byte
		// delta encoded.
		if got, want := res.IndexBytesLoaded, int64(1024); got != want {
			t.Errorf("got index I/O %d, want %d", got, want)
		}
	})

	t.Run("ChunkMatches with BM25", func(t *testing.T) {
		q := &query.Substring{Pattern: "abc", CaseSensitive: true, Content: true}
		res := searchForTest(t, b, q, zoekt.SearchOptions{UseBM25Scoring: true, ChunkMatches: true})

		// 4096 (content) + 2 (overhead: newlines or doc sections)
		if got, want := res.ContentBytesLoaded, int64(4098); got != want {
			t.Errorf("got content I/O %d, want %d", got, want)
		}

		// 1024 entries, each 4 bytes apart. 4 fits into single byte
		// delta encoded.
		if got, want := res.IndexBytesLoaded, int64(1024); got != want {
			t.Errorf("got index I/O %d, want %d", got, want)
		}
	})
}

func TestStartLineAnchor(t *testing.T) {
	b := testShardBuilder(t, nil,
		Document{
			Name: "f1",
			Content: []byte(
				`hello
start of middle of line
`),
		})

	t.Run("LineMatches", func(t *testing.T) {
		q, err := query.Parse("^start")
		if err != nil {
			t.Errorf("parse: %v", err)
		}

		res := searchForTest(t, b, q)
		if len(res.Files) != 1 {
			t.Errorf("got %v, want 1 file", res.Files)
		}

		q, err = query.Parse("^middle")
		if err != nil {
			t.Errorf("parse: %v", err)
		}
		res = searchForTest(t, b, q)
		if len(res.Files) != 0 {
			t.Errorf("got %v, want 0 files", res.Files)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		q, err := query.Parse("^start")
		if err != nil {
			t.Errorf("parse: %v", err)
		}

		res := searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != 1 {
			t.Errorf("got %v, want 1 file", res.Files)
		}

		q, err = query.Parse("^middle")
		if err != nil {
			t.Errorf("parse: %v", err)
		}
		res = searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != 0 {
			t.Errorf("got %v, want 0 files", res.Files)
		}
	})
}

func TestAndOrUnicode(t *testing.T) {
	q, err := query.Parse("orange.*apple")
	if err != nil {
		t.Errorf("parse: %v", err)
	}
	finalQ := query.NewAnd(q,
		query.NewOr(query.NewAnd(&query.Repo{Regexp: regexp.MustCompile("name")},
			query.NewOr(&query.Branch{Pattern: "master"}))))

	b := testShardBuilder(t, &zoekt.Repository{
		Name:     "name",
		Branches: []zoekt.RepositoryBranch{{Name: "master", Version: "master-version"}},
	}, Document{
		Name:    "f2",
		Content: []byte("orange\u2318apple"),
		// --------------0123456     78901
		Branches: []string{"master"},
	})

	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, finalQ)
		if len(res.Files) != 1 {
			t.Errorf("got %v, want 1 result", res.Files)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, finalQ, chunkOpts)
		if len(res.Files) != 1 {
			t.Errorf("got %v, want 1 result", res.Files)
		}
	})
}

func TestAndShort(t *testing.T) {
	content := []byte("bla needle at orange bla")
	b := testShardBuilder(t, &zoekt.Repository{Name: "reponame"},
		Document{Name: "f1", Content: content},
		Document{Name: "f2", Content: []byte("xx at xx")},
		Document{Name: "f3", Content: []byte("yy orange xx")},
	)

	q := query.NewAnd(&query.Substring{Pattern: "at"},
		&query.Substring{Pattern: "orange"})

	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, q)
		if len(res.Files) != 1 || res.Files[0].FileName != "f1" {
			t.Errorf("got %v, want 1 result", res.Files)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != 1 || res.Files[0].FileName != "f1" {
			t.Errorf("got %v, want 1 result", res.Files)
		}
	})
}

func TestNoCollectRegexpSubstring(t *testing.T) {
	content := []byte("bla final bla\nfoo final, foo")
	b := testShardBuilder(t, &zoekt.Repository{Name: "reponame"},
		Document{Name: "f1", Content: content},
	)

	q := &query.Regexp{
		Regexp: mustParseRE("final[,.]"),
	}

	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, q)
		if len(res.Files) != 1 {
			t.Fatalf("got %v, want 1 result", res.Files)
		}
		if f := res.Files[0]; len(f.LineMatches) != 1 {
			t.Fatalf("got line matches %v, want 1 line index", printLineMatches(f.LineMatches))
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != 1 {
			t.Fatalf("got %v, want 1 result", res.Files)
		}
		if f := res.Files[0]; len(f.ChunkMatches) != 1 {
			t.Fatalf("got line matches %v, want 1 line index", printLineMatches(f.LineMatches))
		}
	})
}

func printLineMatches(ms []zoekt.LineMatch) string {
	var ss []string
	for _, m := range ms {
		ss = append(ss, fmt.Sprintf("%d:%q %v", m.LineNumber, m.Line, m.LineFragments))
	}

	return strings.Join(ss, ", ")
}

func TestLang(t *testing.T) {
	content := []byte("bla needle bla")
	b := testShardBuilder(t, &zoekt.Repository{Name: "reponame"},
		Document{Name: "f1", Content: content},
		Document{Name: "f2", Language: "java", Content: content},
		Document{Name: "f3", Language: "cpp", Content: content},
	)

	q := query.NewAnd(&query.Substring{Pattern: "needle"},
		&query.Language{Language: "cpp"})

	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, q)
		if len(res.Files) != 1 {
			t.Fatalf("got %v, want 1 result in f3", res.Files)
		}
		f := res.Files[0]
		if f.FileName != "f3" || f.Language != "cpp" {
			t.Fatalf("got %v, want 1 match with language cpp", f)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != 1 {
			t.Fatalf("got %v, want 1 result in f3", res.Files)
		}
		f := res.Files[0]
		if f.FileName != "f3" || f.Language != "cpp" {
			t.Fatalf("got %v, want 1 match with language cpp", f)
		}
	})
}

func TestLangShortcut(t *testing.T) {
	content := []byte("bla needle bla")
	b := testShardBuilder(t, &zoekt.Repository{Name: "reponame"},
		Document{Name: "f2", Language: "java", Content: content},
		Document{Name: "f3", Language: "cpp", Content: content},
	)

	q := query.NewAnd(&query.Substring{Pattern: "needle"},
		&query.Language{Language: "fortran"})

	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, q)
		if len(res.Files) != 0 {
			t.Fatalf("got %v, want 0 results", res.Files)
		}
		if res.IndexBytesLoaded > 0 {
			t.Errorf("got matchBytesLoaded %d, want 0", res.IndexBytesLoaded)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != 0 {
			t.Fatalf("got %v, want 0 results", res.Files)
		}
		if res.IndexBytesLoaded > 0 {
			t.Errorf("got matchBytesLoaded %d, want 0", res.IndexBytesLoaded)
		}
	})
}

func TestNoTextMatchAtoms(t *testing.T) {
	content := []byte("bla needle bla")
	b := testShardBuilder(t, &zoekt.Repository{Name: "reponame"},
		Document{Name: "f1", Content: content},
		Document{Name: "f2", Language: "java", Content: content},
		Document{Name: "f3", Language: "cpp", Content: content},
	)
	q := query.NewAnd(&query.Language{Language: "java"})
	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, q)
		if len(res.Files) != 1 {
			t.Fatalf("got %v, want 1 result in f3", res.Files)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != 1 {
			t.Fatalf("got %v, want 1 result in f3", res.Files)
		}
	})
}

func TestNoPositiveAtoms(t *testing.T) {
	content := []byte("bla needle bla")
	b := testShardBuilder(t, &zoekt.Repository{Name: "reponame"},
		Document{Name: "f1", Content: content},
		Document{Name: "f2", Content: content},
	)

	q := query.NewAnd(
		&query.Not{Child: &query.Substring{Pattern: "xyz"}},
		&query.Repo{Regexp: regexp.MustCompile("reponame")})
	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, q)
		if len(res.Files) != 2 {
			t.Fatalf("got %v, want 2 results in f3", res.Files)
		}
	})
	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != 2 {
			t.Fatalf("got %v, want 2 results in f3", res.Files)
		}
	})
}

func TestSymbolBoundaryStart(t *testing.T) {
	content := []byte("start\nbla bla\nend")
	// ----------------012345-67890123-456

	b := testShardBuilder(t, &zoekt.Repository{Name: "reponame"},
		Document{
			Name:    "f1",
			Content: content,
			Symbols: []DocumentSection{{0, 5}, {14, 17}},
		},
	)
	q := &query.Symbol{
		Expr: &query.Substring{Pattern: "start"},
	}
	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, q)
		if len(res.Files) != 1 || len(res.Files[0].LineMatches) != 1 {
			t.Fatalf("got %v, want 1 line in 1 file", res.Files)
		}
		m := res.Files[0].LineMatches[0].LineFragments[0]
		if m.Offset != 0 {
			t.Fatalf("got offset %d want 0", m.Offset)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != 1 || len(res.Files[0].ChunkMatches) != 1 {
			t.Fatalf("got %v, want 1 line in 1 file", res.Files)
		}
		m := res.Files[0].ChunkMatches[0].Ranges[0]
		if m.Start.ByteOffset != 0 {
			t.Fatalf("got offset %d want 0", m.Start.ByteOffset)
		}
	})
}

func TestSymbolBoundaryEnd(t *testing.T) {
	content := []byte("start\nbla bla\nend")
	// ----------------012345-67890123-456

	b := testShardBuilder(t, &zoekt.Repository{Name: "reponame"},
		Document{
			Name:    "f1",
			Content: content,
			Symbols: []DocumentSection{{14, 17}},
		},
	)
	q := &query.Symbol{
		Expr: &query.Substring{Pattern: "end"},
	}
	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, q)
		if len(res.Files) != 1 || len(res.Files[0].LineMatches) != 1 {
			t.Fatalf("got %v, want 1 line in 1 file", res.Files)
		}
		m := res.Files[0].LineMatches[0].LineFragments[0]
		if m.Offset != 14 {
			t.Fatalf("got offset %d want 0", m.Offset)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != 1 || len(res.Files[0].ChunkMatches) != 1 {
			t.Fatalf("got %v, want 1 line in 1 file", res.Files)
		}
		m := res.Files[0].ChunkMatches[0].Ranges[0]
		if m.Start.ByteOffset != 14 {
			t.Fatalf("got offset %d want 0", m.Start.ByteOffset)
		}
	})
}

func TestSymbolSubstring(t *testing.T) {
	content := []byte("bla\nsymblabla\nbla")
	// ----------------0123-4567890123-456

	b := testShardBuilder(t, &zoekt.Repository{Name: "reponame"},
		Document{
			Name:    "f1",
			Content: content,
			Symbols: []DocumentSection{{4, 12}},
		},
	)
	q := &query.Symbol{
		Expr: &query.Substring{Pattern: "bla"},
	}
	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, q)
		if len(res.Files) != 1 || len(res.Files[0].LineMatches) != 1 {
			t.Fatalf("got %v, want 1 line in 1 file", res.Files)
		}
		m := res.Files[0].LineMatches[0].LineFragments[0]
		if m.Offset != 7 || m.MatchLength != 3 {
			t.Fatalf("got offset %d, size %d want 7 size 3", m.Offset, m.MatchLength)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != 1 || len(res.Files[0].ChunkMatches) != 1 {
			t.Fatalf("got %v, want 1 line in 1 file", res.Files)
		}
		m := res.Files[0].ChunkMatches[0].Ranges[0]
		if m.Start.ByteOffset != 7 || m.End.ByteOffset != 10 {
			t.Fatalf("got offset %d, end %d want 7, 10", m.Start.ByteOffset, m.End.ByteOffset)
		}
	})

	t.Run("ShortSubstring", func(t *testing.T) {
		q := &query.Symbol{
			Expr: &query.Substring{Pattern: "la"},
		}
		res := searchForTest(t, b, q)
		if len(res.Files) != 1 || len(res.Files[0].LineMatches) != 1 {
			t.Fatalf("got %v, want 1 line in 1 file", res.Files)
		}
		m := res.Files[0].LineMatches[0].LineFragments[0]
		if m.Offset != 8 || m.MatchLength != 2 {
			t.Fatalf("got offset %d, size %d want 8 size 2", m.Offset, m.MatchLength)
		}
	})
}

func TestSymbolSubstringExact(t *testing.T) {
	content := []byte("bla\nsym\nbla\nsym\nasymb")
	// ----------------0123-4567-890123456-78901

	b := testShardBuilder(t, &zoekt.Repository{Name: "reponame"},
		Document{
			Name:    "f1",
			Content: content,
			Symbols: []DocumentSection{{4, 7}},
		},
	)
	q := &query.Symbol{
		Expr: &query.Substring{Pattern: "sym"},
	}
	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, q)
		if len(res.Files) != 1 || len(res.Files[0].LineMatches) != 1 {
			t.Fatalf("got %v, want 1 line in 1 file", res.Files)
		}
		m := res.Files[0].LineMatches[0].LineFragments[0]
		if m.Offset != 4 {
			t.Fatalf("got offset %d, want 7", m.Offset)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != 1 || len(res.Files[0].ChunkMatches) != 1 {
			t.Fatalf("got %v, want 1 line in 1 file", res.Files)
		}
		m := res.Files[0].ChunkMatches[0].Ranges[0]
		if m.Start.ByteOffset != 4 {
			t.Fatalf("got offset %d, want 7", m.Start.ByteOffset)
		}
	})
}

func TestSymbolRegexpExact(t *testing.T) {
	content := []byte("blah\nbla\nbl")
	// ----------------01234-5678-90

	b := testShardBuilder(t, &zoekt.Repository{Name: "reponame"},
		Document{
			Name:    "f1",
			Content: content,
			Symbols: []DocumentSection{{0, 4}, {5, 8}, {9, 11}},
		},
	)
	q := &query.Symbol{
		Expr: &query.Regexp{Regexp: mustParseRE("^bla$")},
	}
	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, q)
		if len(res.Files) != 1 || len(res.Files[0].LineMatches) != 1 {
			t.Fatalf("got %v, want 1 line in 1 file", res.Files)
		}
		m := res.Files[0].LineMatches[0].LineFragments[0]
		if m.Offset != 5 {
			t.Fatalf("got offset %d, want 5", m.Offset)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != 1 || len(res.Files[0].ChunkMatches) != 1 {
			t.Fatalf("got %v, want 1 line in 1 file", res.Files)
		}
		m := res.Files[0].ChunkMatches[0].Ranges[0]
		if m.Start.ByteOffset != 5 {
			t.Fatalf("got offset %d, want 5", m.Start.ByteOffset)
		}
	})
}

func TestSymbolRegexpPartial(t *testing.T) {
	content := []byte("abcdef")
	// ----------------012345

	b := testShardBuilder(t, &zoekt.Repository{Name: "reponame"},
		Document{
			Name:    "f1",
			Content: content,
			Symbols: []DocumentSection{{0, 6}},
		},
	)
	q := &query.Symbol{
		Expr: &query.Regexp{Regexp: mustParseRE("(b|d)c(d|b)")},
	}
	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, q)
		if len(res.Files) != 1 || len(res.Files[0].LineMatches) != 1 {
			t.Fatalf("got %v, want 1 line in 1 file", res.Files)
		}
		m := res.Files[0].LineMatches[0].LineFragments[0]
		if m.Offset != 1 {
			t.Fatalf("got offset %d, want 1", m.Offset)
		}
		if m.MatchLength != 3 {
			t.Fatalf("got match length %d, want 3", m.MatchLength)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != 1 || len(res.Files[0].ChunkMatches) != 1 {
			t.Fatalf("got %v, want 1 line in 1 file", res.Files)
		}
		m := res.Files[0].ChunkMatches[0].Ranges[0]
		if m.Start.ByteOffset != 1 {
			t.Fatalf("got offset %d, want 1", m.Start.ByteOffset)
		}
		if m.End.ByteOffset != 4 {
			t.Fatalf("got match end %d, want 4", m.End.ByteOffset)
		}
	})
}

func TestSymbolRegexpAlternation(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		content string
		symbols []DocumentSection
		offsets []uint32
	}{
		{
			name:    "ASCII",
			query:   "sym:(abc|def)",
			content: "abc def abc def",
			symbols: []DocumentSection{{8, 11}, {12, 15}},
			offsets: []uint32{8, 12},
		},
		{
			name:    "Unicode",
			query:   "sym:(éa|êb)",
			content: "éa êb éa êb",
			symbols: []DocumentSection{{8, 11}, {12, 15}},
			offsets: []uint32{8, 12},
		},
		{
			name:    "matches outside symbols only",
			query:   "sym:(abc|def)",
			content: "abc def ghi jkl",
			symbols: []DocumentSection{{8, 11}, {12, 15}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, err := query.Parse(tt.query)
			if err != nil {
				t.Fatal(err)
			}
			b := testShardBuilder(t, &zoekt.Repository{Name: "reponame"},
				Document{
					Name:    "f1",
					Content: []byte(tt.content),
					Symbols: tt.symbols,
				},
			)

			t.Run("LineMatches", func(t *testing.T) {
				res := searchForTest(t, b, q)
				var got []uint32
				for _, file := range res.Files {
					for _, line := range file.LineMatches {
						for _, fragment := range line.LineFragments {
							got = append(got, fragment.Offset)
						}
					}
				}
				if diff := cmp.Diff(tt.offsets, got); diff != "" {
					t.Fatalf("offsets mismatch (-want +got):\n%s", diff)
				}
			})

			t.Run("ChunkMatches", func(t *testing.T) {
				res := searchForTest(t, b, q, chunkOpts)
				var got []uint32
				for _, file := range res.Files {
					for _, chunk := range file.ChunkMatches {
						for _, r := range chunk.Ranges {
							got = append(got, r.Start.ByteOffset)
						}
					}
				}
				if diff := cmp.Diff(tt.offsets, got); diff != "" {
					t.Fatalf("offsets mismatch (-want +got):\n%s", diff)
				}
			})
		})
	}
}

func TestSymbolRegexpAll(t *testing.T) {
	docs := []Document{
		{
			Name:    "f1",
			Content: []byte("Hello Zoekt"),
			// --------------01234567890
			Symbols: []DocumentSection{{0, 5}, {6, 11}},
		},
		{
			Name:    "f2",
			Content: []byte("Second Zoekt Third"),
			// --------------012345678901234567
			Symbols: []DocumentSection{{0, 6}, {7, 12}, {13, 18}},
		},
	}

	b := testShardBuilder(t, &zoekt.Repository{Name: "reponame"}, docs...)
	q := &query.Symbol{
		Expr: &query.Regexp{Regexp: mustParseRE(".*")},
	}
	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, q)
		if len(res.Files) != len(docs) {
			t.Fatalf("got %v, want %d file", res.Files, len(docs))
		}
		for i, want := range docs {
			got := res.Files[i].LineMatches[0].LineFragments
			if len(got) != len(want.Symbols) {
				t.Fatalf("got %d symbols, want %d symbols in doc %s", len(got), len(want.Symbols), want.Name)
			}

			for j, sec := range want.Symbols {
				if sec.Start != got[j].Offset {
					t.Fatalf("got offset %d, want %d in doc %s", got[j].Offset, sec.Start, want.Name)
				}
			}
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != len(docs) {
			t.Fatalf("got %v, want %d file", res.Files, len(docs))
		}
		for i, want := range docs {
			got := res.Files[i].ChunkMatches[0].Ranges
			if len(got) != len(want.Symbols) {
				t.Fatalf("got %d symbols, want %d symbols in doc %s", len(got), len(want.Symbols), want.Name)
			}

			for j, sec := range want.Symbols {
				if sec.Start != got[j].Start.ByteOffset {
					t.Fatalf("got offset %d, want %d in doc %s", got[j].Start.ByteOffset, sec.Start, want.Name)
				}
			}
		}
	})
}

func TestHitIterTerminate(t *testing.T) {
	// contrived input: trigram frequencies forces selecting abc +
	// def for the distance iteration. There is no index, so this
	// will advance the compressedPostingIterator to beyond the
	// end.
	content := []byte("abc bcdbcd cdecde abcabc def efg")
	b := testShardBuilder(t, nil,
		Document{
			Name:    "f1",
			Content: content,
		},
	)

	t.Run("LineMatches", func(t *testing.T) {
		searchForTest(t, b, &query.Substring{Pattern: "abcdef"})
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		searchForTest(t, b, &query.Substring{Pattern: "abcdef"}, chunkOpts)
	})
}

func TestDistanceHitIterBailLast(t *testing.T) {
	content := []byte("AST AST AST UASH")
	b := testShardBuilder(t, nil,
		Document{
			Name:    "f1",
			Content: content,
		},
	)
	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, &query.Substring{Pattern: "UAST"})
		if len(res.Files) != 0 {
			t.Fatalf("got %v, want no results", res.Files)
		}
	})

	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, &query.Substring{Pattern: "UAST"}, chunkOpts)
		if len(res.Files) != 0 {
			t.Fatalf("got %v, want no results", res.Files)
		}
	})
}

func TestDocumentSectionRuneBoundary(t *testing.T) {
	content := string([]rune{kelvinCodePoint, kelvinCodePoint, kelvinCodePoint})
	b, err := NewShardBuilder(nil)
	if err != nil {
		t.Fatalf("NewShardBuilder: %v", err)
	}

	for i, sec := range []DocumentSection{
		{2, 6},
		{3, 7},
	} {
		if err := b.Add(Document{
			Name:    "f1",
			Content: []byte(content),
			Symbols: []DocumentSection{sec},
		}); err == nil {
			t.Errorf("%d: Add succeeded", i)
		}
	}
}

func TestUnicodeQuery(t *testing.T) {
	content := string([]rune{kelvinCodePoint, kelvinCodePoint, kelvinCodePoint})
	b := testShardBuilder(t, nil,
		Document{
			Name:    "f1",
			Content: []byte(content),
		},
	)

	q := &query.Substring{Pattern: content}

	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, q)
		if len(res.Files) != 1 {
			t.Fatalf("want 1 match, got %v", res.Files)
		}

		f := res.Files[0]
		if len(f.LineMatches) != 1 {
			t.Fatalf("want 1 line, got %v", f.LineMatches)
		}
		l := f.LineMatches[0]

		if len(l.LineFragments) != 1 {
			t.Fatalf("want 1 line fragment, got %v", l.LineFragments)
		}
		fr := l.LineFragments[0]
		if fr.MatchLength != len(content) {
			t.Fatalf("got MatchLength %d want %d", fr.MatchLength, len(content))
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, q, chunkOpts)
		if len(res.Files) != 1 {
			t.Fatalf("want 1 match, got %v", res.Files)
		}

		f := res.Files[0]
		if len(f.ChunkMatches) != 1 {
			t.Fatalf("want 1 line, got %v", f.LineMatches)
		}
		cm := f.ChunkMatches[0]

		if len(cm.Ranges) != 1 {
			t.Fatalf("want 1 line fragment, got %v", cm.Ranges)
		}
		rr := cm.Ranges[0]
		if matchLen := rr.End.ByteOffset - rr.Start.ByteOffset; int(matchLen) != len(content) {
			t.Fatalf("got MatchLength %d want %d", matchLen, len(content))
		}
	})
}

func TestSkipInvalidContent(t *testing.T) {
	for _, content := range []string{
		// Binary
		"abc def \x00 abc",
	} {

		b, err := NewShardBuilder(nil)
		if err != nil {
			t.Fatalf("NewShardBuilder: %v", err)
		}

		if err := b.Add(Document{
			Name:    "f1",
			Content: []byte(content),
		}); err != nil {
			t.Fatal(err)
		}

		t.Run("LineMatches", func(t *testing.T) {
			q := &query.Substring{Pattern: "abc def"}
			res := searchForTest(t, b, q)
			if len(res.Files) != 0 {
				t.Fatalf("got %v, want no results", res.Files)
			}

			q = &query.Substring{Pattern: "NOT-INDEXED"}
			res = searchForTest(t, b, q)
			if len(res.Files) != 1 {
				t.Fatalf("got %v, want 1 result", res.Files)
			}
		})

		t.Run("ChunkMatches", func(t *testing.T) {
			q := &query.Substring{Pattern: "abc def"}
			res := searchForTest(t, b, q, chunkOpts)
			if len(res.Files) != 0 {
				t.Fatalf("got %v, want no results", res.Files)
			}

			q = &query.Substring{Pattern: "NOT-INDEXED"}
			res = searchForTest(t, b, q, chunkOpts)
			if len(res.Files) != 1 {
				t.Fatalf("got %v, want 1 result", res.Files)
			}
		})
	}
}

func TestDocChecker(t *testing.T) {
	docChecker := DocChecker{}

	// Test valid and invalid text
	for _, text := range []string{"", "simple ascii", "símplé unicödé", "\uFEFFwith utf8 'bom'", "with \uFFFD unicode replacement char"} {
		if skip := docChecker.Check([]byte(text), 20000, false); skip != SkipReasonNone {
			t.Errorf("Check(%q): %v", text, skip)
		}
	}
	for _, text := range []string{"zero\x00byte", "\x00starts with null byte", "xx", "0123456789abcdefghi"} {
		if skip := docChecker.Check([]byte(text), 15, false); skip == SkipReasonNone {
			t.Errorf("Check(%q) succeeded", text)
		}
	}

	// Test valid and invalid text with an allowed large file
	for _, text := range []string{"0123456789abcdefghi", "qwertyuiopasdfghjklzxcvbnm"} {
		if skip := docChecker.Check([]byte(text), 15, true); skip != SkipReasonNone {
			t.Errorf("Check(%q): %v", text, skip)
		}
	}
	for _, text := range []string{"zero\x00byte", "\x00starts with null byte", "xx"} {
		if skip := docChecker.Check([]byte(text), 15, true); skip == SkipReasonNone {
			t.Errorf("Check(%q) succeeded", text)
		}
	}
}

func TestLineAnd(t *testing.T) {
	b := testShardBuilder(t, &zoekt.Repository{Name: "reponame"},
		Document{Name: "f1", Content: []byte("apple\nbanana\napple banana chocolate apple pudding banana\ngrape")},
		Document{Name: "f2", Content: []byte("apple orange\nbanana")},
		Document{Name: "f3", Content: []byte("banana grape")},
	)
	pattern := "(apple)(?-s:.)*?(banana)"
	r, _ := syntax.Parse(pattern, syntax.Perl)

	q := query.Regexp{
		Regexp:  r,
		Content: true,
	}
	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, &q)
		wantRegexpCount := 1
		if gotRegexpCount := res.RegexpsConsidered; gotRegexpCount != wantRegexpCount {
			t.Errorf("got %d, wanted %d", gotRegexpCount, wantRegexpCount)
		}
		if len(res.Files) != 1 || res.Files[0].FileName != "f1" {
			t.Errorf("got %v, want 1 result", res.Files)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, &q, chunkOpts)
		wantRegexpCount := 1
		if gotRegexpCount := res.RegexpsConsidered; gotRegexpCount != wantRegexpCount {
			t.Errorf("got %d, wanted %d", gotRegexpCount, wantRegexpCount)
		}
		if len(res.Files) != 1 || res.Files[0].FileName != "f1" {
			t.Errorf("got %v, want 1 result", res.Files)
		}
	})
}

func TestLineAndFileName(t *testing.T) {
	b := testShardBuilder(t, &zoekt.Repository{Name: "reponame"},
		Document{Name: "f1", Content: []byte("apple banana\ngrape")},
		Document{Name: "f2", Content: []byte("apple banana\norange")},
		Document{Name: "apple banana", Content: []byte("banana grape")},
	)
	pattern := "(apple)(?-s:.)*?(banana)"
	r, _ := syntax.Parse(pattern, syntax.Perl)

	q := query.Regexp{
		Regexp:   r,
		FileName: true,
	}
	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, &q)
		wantRegexpCount := 1
		if gotRegexpCount := res.RegexpsConsidered; gotRegexpCount != wantRegexpCount {
			t.Errorf("got %d, wanted %d", gotRegexpCount, wantRegexpCount)
		}
		if len(res.Files) != 1 || res.Files[0].FileName != "apple banana" {
			t.Errorf("got %v, want 1 result", res.Files)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, &q, chunkOpts)
		wantRegexpCount := 1
		if gotRegexpCount := res.RegexpsConsidered; gotRegexpCount != wantRegexpCount {
			t.Errorf("got %d, wanted %d", gotRegexpCount, wantRegexpCount)
		}
		if len(res.Files) != 1 || res.Files[0].FileName != "apple banana" {
			t.Errorf("got %v, want 1 result", res.Files)
		}
	})
}

func TestMultiLineRegex(t *testing.T) {
	b := testShardBuilder(t, &zoekt.Repository{Name: "reponame"},
		Document{Name: "f1", Content: []byte("apple banana\ngrape")},
		Document{Name: "f2", Content: []byte("apple orange")},
		Document{Name: "f3", Content: []byte("grape apple")},
	)
	pattern := "(apple).*?[[:space:]].*?(grape)"
	r, _ := syntax.Parse(pattern, syntax.Perl)

	q := query.Regexp{
		Regexp: r,
	}
	t.Run("LineMatches", func(t *testing.T) {
		res := searchForTest(t, b, &q)
		wantRegexpCount := 2
		if gotRegexpCount := res.RegexpsConsidered; gotRegexpCount != wantRegexpCount {
			t.Errorf("got %d, wanted %d", gotRegexpCount, wantRegexpCount)
		}
		if len(res.Files) != 1 || res.Files[0].FileName != "f1" {
			t.Errorf("got %v, want 1 result", res.Files)
		}
		if l := len(res.Files[0].LineMatches); l != 2 {
			t.Errorf("got %v, want 2 line matches", l)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		res := searchForTest(t, b, &q, chunkOpts)
		wantRegexpCount := 2
		if gotRegexpCount := res.RegexpsConsidered; gotRegexpCount != wantRegexpCount {
			t.Errorf("got %d, wanted %d", gotRegexpCount, wantRegexpCount)
		}
		if len(res.Files) != 1 || res.Files[0].FileName != "f1" {
			t.Errorf("got %v, want 1 result", res.Files)
		}
		if l := len(res.Files[0].ChunkMatches); l != 1 {
			t.Errorf("got %v, want 1 chunk matches", l)
		}
		if l := len(res.Files[0].ChunkMatches[0].Ranges); l != 1 {
			t.Errorf("got %v, want 1 chunk ranges", l)
		}
	})
}

func TestSearchTypeFileName(t *testing.T) {
	b := testShardBuilder(t, &zoekt.Repository{
		Name: "reponame",
	},
		Document{Name: "f1", Content: []byte("bla the needle")},
		Document{Name: "f2", Content: []byte("another file another\nneedle")},
		// -----------------------------------012345678901234567890-123456
	)

	t.Run("Score", func(t *testing.T) {
		s := searcherForTest(t, b)
		defer s.Close()
		file := &query.Substring{Pattern: "file", Content: true}
		var want float64
		for i, child := range []query.Q{
			file,
			query.NewAnd(file, &query.Substring{Pattern: "needle", Content: true}),
			&query.Boost{Boost: 2, Child: file},
		} {
			res, err := s.Search(context.Background(), &query.Type{Type: query.TypeFileName, Child: child}, &zoekt.SearchOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Files) != 1 {
				t.Fatalf("got %d files, want 1", len(res.Files))
			}
			if i == 0 {
				want = res.Files[0].Score
			} else if got := res.Files[0].Score; got != want {
				t.Errorf("filename-only query %s: score = %v, want %v", child, got, want)
			}
		}
	})

	t.Run("LineMatches", func(t *testing.T) {
		wantSingleMatch := func(res *zoekt.SearchResult, want string) {
			t.Helper()
			fmatches := res.Files
			if len(fmatches) != 1 {
				t.Errorf("got %v, want 1 matches", len(fmatches))
				return
			}
			if len(fmatches[0].LineMatches) != 1 {
				t.Errorf("got %d line matches", len(fmatches[0].LineMatches))
				return
			}
			var got string
			if fmatches[0].LineMatches[0].FileName {
				got = fmatches[0].FileName
			} else {
				got = fmt.Sprintf("%s:%d", fmatches[0].FileName, fmatches[0].LineMatches[0].LineFragments[0].Offset)
			}

			if got != want {
				t.Errorf("got %s, want %s", got, want)
			}
		}

		// Only return the later match in the second file
		res := searchForTest(t, b, query.NewAnd(
			&query.Type{
				Type:  query.TypeFileName,
				Child: &query.Substring{Pattern: "needle"},
			},
			&query.Substring{Pattern: "file"}))
		wantSingleMatch(res, "f2:8")

		// Only return a filename result
		res = searchForTest(t, b,
			&query.Type{
				Type:  query.TypeFileName,
				Child: &query.Substring{Pattern: "file"},
			})
		wantSingleMatch(res, "f2")
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		wantSingleMatch := func(res *zoekt.SearchResult, want string) {
			t.Helper()
			fmatches := res.Files
			if len(fmatches) != 1 {
				t.Errorf("got %v, want 1 matches", len(fmatches))
				return
			}
			if len(fmatches[0].ChunkMatches) != 1 {
				t.Errorf("got %d line matches", len(fmatches[0].ChunkMatches))
				return
			}
			var got string
			if fmatches[0].ChunkMatches[0].FileName {
				got = fmatches[0].FileName
			} else {
				got = fmt.Sprintf("%s:%d", fmatches[0].FileName, fmatches[0].ChunkMatches[0].Ranges[0].Start.ByteOffset)
			}

			if got != want {
				t.Errorf("got %s, want %s", got, want)
			}
		}

		// Only return the later match in the second file
		res := searchForTest(t, b, query.NewAnd(
			&query.Type{
				Type:  query.TypeFileName,
				Child: &query.Substring{Pattern: "needle"},
			},
			&query.Substring{Pattern: "file"}),
			chunkOpts,
		)
		wantSingleMatch(res, "f2:8")

		// Only return a filename result
		res = searchForTest(t, b,
			&query.Type{
				Type:  query.TypeFileName,
				Child: &query.Substring{Pattern: "file"},
			},
			chunkOpts,
		)
		wantSingleMatch(res, "f2")
	})
}

func TestSearchTypeLanguage(t *testing.T) {
	b := testShardBuilder(t, &zoekt.Repository{
		Name: "reponame",
	},
		Document{Name: "apex.cls", Content: []byte("public class Car extends Vehicle {")},
		Document{Name: "tex.cls", Content: []byte(`\DeclareOption*{`)},
		Document{Name: "hello.h", Content: []byte(`#include <stdio.h>`)},
		Document{Name: "be.magik", Content: []byte(`_package unicorn`)},
	)

	t.Log(b.languageMap)

	t.Run("LineMatches", func(t *testing.T) {
		wantSingleMatch := func(res *zoekt.SearchResult, want string) {
			t.Helper()
			fmatches := res.Files
			if len(fmatches) != 1 {
				t.Errorf("got %v, want 1 matches", len(fmatches))
				return
			}
			if len(fmatches[0].LineMatches) != 1 {
				t.Errorf("got %d line matches", len(fmatches[0].LineMatches))
				return
			}
			var got string
			if fmatches[0].LineMatches[0].FileName {
				got = fmatches[0].FileName
			} else {
				got = fmt.Sprintf("%s:%d", fmatches[0].FileName, fmatches[0].LineMatches[0].LineFragments[0].Offset)
			}

			if got != want {
				t.Errorf("got %s, want %s", got, want)
			}
		}

		res := searchForTest(t, b, &query.Language{Language: "Apex"})
		wantSingleMatch(res, "apex.cls")

		res = searchForTest(t, b, &query.Language{Language: "TeX"})
		wantSingleMatch(res, "tex.cls")

		res = searchForTest(t, b, &query.Language{Language: "C"})
		wantSingleMatch(res, "hello.h")

		res = searchForTest(t, b, &query.Language{Language: "Magik"})
		wantSingleMatch(res, "be.magik")

		// test fallback language search by pretending it's an older index version
		res = searchForTest(t, b, &query.Language{Language: "C++"})
		if len(res.Files) != 0 {
			t.Errorf("got %d results for C++, want 0", len(res.Files))
		}

		b.featureVersion = 11 // force fallback
		res = searchForTest(t, b, &query.Language{Language: "C++"})
		wantSingleMatch(res, "hello.h")
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		wantSingleMatch := func(res *zoekt.SearchResult, want string) {
			t.Helper()
			fmatches := res.Files
			if len(fmatches) != 1 {
				t.Errorf("got %v, want 1 matches", len(fmatches))
				return
			}
			if len(fmatches[0].ChunkMatches) != 1 {
				t.Errorf("got %d line matches", len(fmatches[0].ChunkMatches))
				return
			}
			var got string
			if fmatches[0].ChunkMatches[0].FileName {
				got = fmatches[0].FileName
			} else {
				got = fmt.Sprintf("%s:%d", fmatches[0].FileName, fmatches[0].ChunkMatches[0].Ranges[0].Start.ByteOffset)
			}

			if got != want {
				t.Errorf("got %s, want %s", got, want)
			}
		}

		b.featureVersion = FeatureVersion // reset feature version
		res := searchForTest(t, b, &query.Language{Language: "Apex"}, chunkOpts)
		wantSingleMatch(res, "apex.cls")

		res = searchForTest(t, b, &query.Language{Language: "TeX"}, chunkOpts)
		wantSingleMatch(res, "tex.cls")

		res = searchForTest(t, b, &query.Language{Language: "C"}, chunkOpts)
		wantSingleMatch(res, "hello.h")

		// test fallback language search by pretending it's an older index version
		res = searchForTest(t, b, &query.Language{Language: "C++"}, chunkOpts)
		if len(res.Files) != 0 {
			t.Errorf("got %d results for C++, want 0", len(res.Files))
		}

		b.featureVersion = 11 // force fallback
		res = searchForTest(t, b, &query.Language{Language: "C++"}, chunkOpts)
		wantSingleMatch(res, "hello.h")
	})
}

func TestStats(t *testing.T) {
	ignored := []cmp.Option{
		cmpopts.EquateEmpty(),
		cmpopts.IgnoreFields(zoekt.RepoListEntry{}, "Repository"),
		cmpopts.IgnoreFields(zoekt.RepoListEntry{}, "IndexMetadata"),
		cmpopts.IgnoreFields(zoekt.RepoStats{}, "IndexBytes"),
	}

	repoListEntries := func(b *ShardBuilder) []zoekt.RepoListEntry {
		searcher := searcherForTest(t, b)
		indexdata := searcher.(*indexData)
		return indexdata.repoListEntry
	}

	t.Run("one empty repo", func(t *testing.T) {
		b := testShardBuilder(t, nil)
		got := repoListEntries(b)
		want := []zoekt.RepoListEntry{
			{
				Stats: zoekt.RepoStats{
					Repos:                      0,
					Shards:                     1,
					Documents:                  0,
					IndexBytes:                 20,
					ContentBytes:               0,
					FileContentBytes:           0,
					NewLinesCount:              0,
					DefaultBranchNewLinesCount: 0,
					OtherBranchesNewLinesCount: 0,
				},
			},
		}

		if diff := cmp.Diff(want, got, ignored...); diff != "" {
			t.Fatalf("mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("one simple shard", func(t *testing.T) {
		b := testShardBuilder(t, nil,
			Document{Name: "doc 0", Content: []byte("content 0")},
			Document{Name: "doc 1", Content: []byte("content 1")},
		)
		got := repoListEntries(b)
		want := []zoekt.RepoListEntry{
			{
				Stats: zoekt.RepoStats{
					Repos:                      0,
					Shards:                     1,
					Documents:                  2,
					IndexBytes:                 224,
					ContentBytes:               28,
					FileContentBytes:           18,
					NewLinesCount:              0,
					DefaultBranchNewLinesCount: 0,
					OtherBranchesNewLinesCount: 0,
				},
			},
		}

		if diff := cmp.Diff(want, got, ignored...); diff != "" {
			t.Fatalf("mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("one compound shard", func(t *testing.T) {
		b := testShardBuilderCompound(t,
			[]*zoekt.Repository{
				{Name: "repo 0"},
				{Name: "repo 1"},
			},
			[][]Document{
				{
					{Name: "doc 0", Content: []byte("content 0")},
					{Name: "doc 1", Content: []byte("content 1")},
				},
				{
					{Name: "doc 2", Content: []byte("content 2")},
					{Name: "doc 3", Content: []byte("content 3")},
				},
			},
		)
		got := repoListEntries(b)
		want := []zoekt.RepoListEntry{
			{
				Stats: zoekt.RepoStats{
					Repos:                      0,
					Shards:                     1,
					Documents:                  2,
					IndexBytes:                 180,
					ContentBytes:               28,
					FileContentBytes:           18,
					NewLinesCount:              0,
					DefaultBranchNewLinesCount: 0,
					OtherBranchesNewLinesCount: 0,
				},
			},
			{
				Stats: zoekt.RepoStats{
					Repos:                      0,
					Shards:                     1,
					Documents:                  2,
					IndexBytes:                 180,
					ContentBytes:               28,
					FileContentBytes:           18,
					NewLinesCount:              0,
					DefaultBranchNewLinesCount: 0,
					OtherBranchesNewLinesCount: 0,
				},
			},
		}

		if diff := cmp.Diff(want, got, ignored...); diff != "" {
			t.Fatalf("mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("compound shard with empty repos", func(t *testing.T) {
		b := testShardBuilderCompound(t,
			[]*zoekt.Repository{
				{Name: "repo 0"},
				{Name: "repo 1"},
				{Name: "repo 2"},
				{Name: "repo 3"},
				{Name: "repo 4"},
			},
			[][]Document{
				{{Name: "doc 0", Content: []byte("content 0")}},
				nil,
				{{Name: "doc 1", Content: []byte("content 1")}},
				nil,
				nil,
			},
		)
		got := repoListEntries(b)

		entryEmpty := zoekt.RepoListEntry{Stats: zoekt.RepoStats{
			Shards:           1,
			Documents:        0,
			ContentBytes:     0,
			FileContentBytes: 0,
		}}
		entryNonEmpty := zoekt.RepoListEntry{Stats: zoekt.RepoStats{
			Shards:           1,
			Documents:        1,
			ContentBytes:     14,
			FileContentBytes: 9,
		}}

		want := []zoekt.RepoListEntry{
			entryNonEmpty,
			entryEmpty,
			entryNonEmpty,
			entryEmpty,
			entryEmpty,
		}

		if diff := cmp.Diff(want, got, ignored...); diff != "" {
			t.Fatalf("mismatch (-want +got):\n%s", diff)
		}
	})
}

// This tests the frequent pattern "\bLITERAL\b".
func TestWordSearch(t *testing.T) {
	content := []byte("needle the bla")
	// ----------------01234567890123

	b := testShardBuilder(t, nil,
		Document{
			Name:    "f1",
			Content: content,
		})

	t.Run("LineMatches", func(t *testing.T) {
		sres := searchForTest(t, b,
			&query.Regexp{
				Regexp:        mustParseRE("\\bthe\\b"),
				CaseSensitive: true,
				Content:       true,
			})

		if len(sres.Files) != 1 || len(sres.Files[0].LineMatches) != 1 {
			t.Fatalf("got %v, want 1 match in 1 file", sres.Files)
		}

		if sres.RegexpsConsidered != 0 {
			t.Fatal("expected regexp to be skipped")
		}

		got := sres.Files[0].LineMatches[0]
		want := zoekt.LineMatch{
			LineFragments: []zoekt.LineFragmentMatch{{
				LineOffset:  7,
				Offset:      7,
				MatchLength: 3,
			}},
			Line:       content,
			FileName:   false,
			LineNumber: 1,
			LineStart:  0,
			LineEnd:    14,
		}

		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %#v, want %#v", got, want)
		}
	})

	t.Run("ChunkMatches", func(t *testing.T) {
		sres := searchForTest(t, b,
			&query.Regexp{
				Regexp:        mustParseRE("\\bthe\\b"),
				CaseSensitive: true,
			}, chunkOpts)

		if len(sres.Files) != 1 || len(sres.Files[0].ChunkMatches) != 1 {
			t.Fatalf("got %v, want 1 match in 1 file", sres.Files)
		}

		if sres.RegexpsConsidered != 0 {
			t.Fatal("expected regexp to be skipped")
		}

		got := sres.Files[0].ChunkMatches[0]
		want := zoekt.ChunkMatch{
			Content:      content,
			ContentStart: zoekt.Location{ByteOffset: 0, LineNumber: 1, Column: 1},
			Ranges: []zoekt.Range{{
				Start: zoekt.Location{ByteOffset: 7, LineNumber: 1, Column: 8},
				End:   zoekt.Location{ByteOffset: 10, LineNumber: 1, Column: 11},
			}},
		}

		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatal(diff)
		}
	})
}

func TestWordSearchOverlap(t *testing.T) {
	// "0.0" at offset 2 is not a word, the overlapping one at offset 4 is.
	b := testShardBuilder(t, nil, Document{Name: "f1", Content: []byte("v10.0.0")})

	sres := searchForTest(t, b,
		&query.Regexp{
			Regexp:        mustParseRE(`\b0\.0\b`),
			CaseSensitive: true,
			Content:       true,
		})

	if len(sres.Files) != 1 || len(sres.Files[0].LineMatches) != 1 {
		t.Fatalf("got %v, want 1 match in 1 file", sres.Files)
	}

	if got := sres.Files[0].LineMatches[0].LineFragments[0].Offset; got != 4 {
		t.Errorf("got offset %d, want 4", got)
	}
}

// The \bLITERAL\b fast path must find what the regexp finds.
func TestWordSearchMatchesRegexp(t *testing.T) {
	for _, tc := range []struct {
		q, re, content string
	}{
		// (?i) folds only the literal. The first is how users type it.
		{q: `(?i)\bfoo\b`, re: `(?i)\bfoo\b`, content: "x Foo y"},
		{q: `case:yes \b(?i:foo)\b`, re: `\b(?i:foo)\b`, content: "x Foo y"},
		// \b next to a non-word character needs a word character on the
		// other side.
		{q: `\b@Override\b`, re: `\b@Override\b`, content: "  @Override"},
		{q: `\b@Override\b`, re: `\b@Override\b`, content: "x@Override"},
		{q: `case:yes \b-foo\b`, re: `\b-foo\b`, content: "a-foo"},
		{q: `case:yes \b-foo\b`, re: `\b-foo\b`, content: "x -foo"},
		{q: `case:yes \bfoo-\b`, re: `\bfoo-\b`, content: "foo-a"},
		{q: `case:yes \bfoo-\b`, re: `\bfoo-\b`, content: "foo- "},
		{q: `case:yes \b\.\b`, re: `\b\.\b`, content: "a.b"},
	} {
		t.Run(tc.q+" in "+tc.content, func(t *testing.T) {
			b := testShardBuilder(t, nil, Document{Name: "f1", Content: []byte(tc.content)})
			q, err := query.Parse(tc.q)
			if err != nil {
				t.Fatal(err)
			}

			var got [][]int
			for _, f := range searchForTest(t, b, q).Files {
				for _, lm := range f.LineMatches {
					for _, fr := range lm.LineFragments {
						got = append(got, []int{int(fr.Offset), int(fr.Offset) + fr.MatchLength})
					}
				}
			}
			want := regexp.MustCompile(tc.re).FindAllStringIndex(tc.content, -1)
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("matches (-regexp +search):\n%s", diff)
			}
		})
	}
}

// Simple benchmark focused on chunk match scoring. It creates a single file that will have a 1000-line chunk match.
// The benchmark time is expected to be strongly correlated with time spent assembling and scoring this chunk.
func BenchmarkScoreChunkMatches(b *testing.B) {
	ctx := context.Background()
	var builder strings.Builder
	for i := range 1000 {
		fmt.Fprintf(&builder, "line-%d one one one two two two three three three four four four five five\n", i)
	}

	searcher := searcherForTest(b, testShardBuilder(b, nil,
		Document{Name: "f1", Content: []byte(builder.String())},
	))

	q := &query.Or{
		Children: []query.Q{
			&query.Substring{Pattern: "f"},
			&query.Substring{Pattern: "t"},
		}}

	b.Run("score large ChunkMatch", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()

		for i := 0; i < b.N; i++ {
			sres, err := searcher.Search(ctx, q, &zoekt.SearchOptions{ChunkMatches: true, NumContextLines: 1})
			if err != nil {
				b.Fatal(err)
			}

			matches := sres.Files
			if len(matches) == 0 {
				b.Fatalf("want file index, got none")
			}
		}
	})

	b.Run("score large ChunkMatch with BM25", func(b *testing.B) {
		b.ReportAllocs()

		for b.Loop() {
			sres, err := searcher.Search(ctx, q, &zoekt.SearchOptions{ChunkMatches: true, NumContextLines: 1, UseBM25Scoring: true})
			if err != nil {
				b.Fatal(err)
			}
			if len(sres.Files) == 0 {
				b.Fatalf("want file index, got none")
			}
		}
	})
}

func TestSearchTopic(t *testing.T) {
	repos := []*zoekt.Repository{
		{ID: 1, Name: "r1", RawConfig: map[string]string{"topics": "go,code-search"}},
		{ID: 2, Name: "r2", RawConfig: map[string]string{"topics": "Rust"}},
		{ID: 3, Name: "r3"},
	}
	var docs [][]Document
	for _, repo := range repos {
		docs = append(docs, []Document{{Name: "f", Content: []byte("needle in " + repo.Name + "\n")}})
	}

	cases := map[string][]string{
		"topic:go needle":                          {"r1"},
		"topic:GO needle":                          {"r1"},
		"topic:rust needle":                        {"r2"},
		"-topic:go needle":                         {"r2", "r3"},
		"(topic:code-search or topic:rust) needle": {"r1", "r2"},
		"topic:go topic:rust needle":               nil,
		"topic:search needle":                      nil,
	}

	reposOf := func(t *testing.T, s zoekt.Searcher, q query.Q) []string {
		t.Helper()
		res, err := s.Search(context.Background(), q, &zoekt.SearchOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, f := range res.Files {
			got = append(got, f.Repository)
		}
		slices.Sort(got)
		return got
	}

	t.Run("compound", func(t *testing.T) {
		s := searcherForTest(t, testShardBuilderCompound(t, repos, docs))
		defer s.Close()
		for qs, want := range cases {
			q, err := query.Parse(qs)
			if err != nil {
				t.Fatal(err)
			}
			if got := reposOf(t, s, q); !reflect.DeepEqual(got, want) {
				t.Errorf("Search(%s): got repos %v, want %v", qs, got, want)
			}

			rl, err := s.List(context.Background(), q, nil)
			if err != nil {
				t.Fatal(err)
			}
			var listed []string
			for _, r := range rl.Repos {
				listed = append(listed, r.Repository.Name)
			}
			slices.Sort(listed)
			if !reflect.DeepEqual(listed, want) {
				t.Errorf("List(%s): got repos %v, want %v", qs, listed, want)
			}
		}
	})

	// A shard with one repository simplifies the topic to true or false.
	t.Run("simple", func(t *testing.T) {
		for i, repo := range repos {
			s := searcherForTest(t, testShardBuilder(t, repo, docs[i]...))
			for qs, wantAll := range cases {
				q, err := query.Parse(qs)
				if err != nil {
					t.Fatal(err)
				}
				var want []string
				if slices.Contains(wantAll, repo.Name) {
					want = []string{repo.Name}
				}
				if got := reposOf(t, s, q); !reflect.DeepEqual(got, want) {
					t.Errorf("%s: Search(%s): got repos %v, want %v", repo.Name, qs, got, want)
				}
			}
			s.Close()
		}
	})
}
