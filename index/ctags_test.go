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
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/sourcegraph/zoekt/internal/ctags"
	"github.com/sourcegraph/zoekt/internal/testutil"
)

func TestParseSymbolsLanguageMap(t *testing.T) {
	// Starting this binary fails, so parseSymbols returns an error if it runs
	// ctags on a document.
	parserBins := ctags.ParserBinMap{
		ctags.UniversalCTags: filepath.Join(t.TempDir(), "missing-universal-ctags"),
	}

	t.Run("runs ctags for a language without an entry", func(t *testing.T) {
		docs := []*Document{{Name: "main.go", Content: []byte("package main\n"), Language: "Go"}}

		err := parseSymbols(docs, ctags.LanguageMap{}, parserBins, make(chan struct{}, 1), func() bool { return false })

		if err == nil {
			t.Fatal("want an error from starting ctags, got nil")
		}
	})

	// The language map uses the names from languages.NormalizeLanguage, while
	// documents carry go-enry's names.
	for _, tc := range []struct {
		language string
		key      string
	}{
		{language: "Go", key: "go"},
		{language: "C#", key: "c_sharp"},
		{language: "C++", key: "cpp"},
	} {
		t.Run("skips "+tc.language+" turned off as "+tc.key, func(t *testing.T) {
			docs := []*Document{{Name: "file", Content: []byte("content\n"), Language: tc.language}}

			err := parseSymbols(docs, ctags.LanguageMap{tc.key: ctags.NoCTags}, parserBins, make(chan struct{}, 1), func() bool { return false })

			if err != nil {
				t.Fatalf("want no ctags run, got error: %v", err)
			}
		})
	}
}

func TestTagsToSections(t *testing.T) {
	c := []byte("package foo\nfunc bar(j int) {}\n//bla")
	// ----------01234567890 1234567890123456789 012345

	tags := []*ctags.Entry{
		{
			Name: "bar",
			Line: 2,
		},
	}

	secs, _, err := (&tagsToSections{}).Convert(c, tags)
	if err != nil {
		t.Fatal("tagsToSections", err)
	}

	if len(secs) != 1 || secs[0].Start != 17 || secs[0].End != 20 {
		t.Fatalf("got %#v, want 1 section (17,20)", secs)
	}
}

func TestTagsToSectionsMultiple(t *testing.T) {
	c := []byte("class Foo { int x; int b; }")
	// ----------012345678901234567890123456

	tags := []*ctags.Entry{
		{
			Name: "x",
			Line: 1,
		},
		{
			Name: "b",
			Line: 1,
		},
	}

	got, _, err := (&tagsToSections{}).Convert(c, tags)
	if err != nil {
		t.Fatal("tagsToSections", err)
	}

	want := []DocumentSection{
		{Start: 16, End: 17},
		{Start: 23, End: 24},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestTagsToSectionsReverse(t *testing.T) {
	c := []byte("typedef enum { FOO, BAR } bas\n")
	// ----------01234567890123456789012345678

	tags := []*ctags.Entry{
		{
			Name: "bas",
			Line: 1,
		},
		{
			Name: "FOO",
			Line: 1,
		},
		{
			Name: "BAR",
			Line: 1,
		},
	}

	got, _, err := (&tagsToSections{}).Convert(c, tags)
	if err != nil {
		t.Fatal("tagsToSections", err)
	}

	want := []DocumentSection{
		{Start: 15, End: 18},
		{Start: 20, End: 23},
		{Start: 26, End: 29},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestTagsToSectionsEOF(t *testing.T) {
	c := []byte("package foo\nfunc bar(j int) {}")
	// ----------01234567890 1234567890123456789 012345

	tags := []*ctags.Entry{
		{
			Name: "bar",
			Line: 2,
		},

		// We have seen ctags do this on a JS file
		{
			Name: "wat",
			Line: -1,
		},

		// We have seen ctags return out of bounds lines
		{
			Name: "goliath",
			Line: 3,
		},
	}

	// We run this test twice. Once with a final \n and without.
	do := func(t *testing.T, doc []byte) {
		secs, _, err := (&tagsToSections{}).Convert(doc, tags)
		if err != nil {
			t.Fatal("tagsToSections", err)
		}

		if len(secs) != 1 || secs[0].Start != 17 || secs[0].End != 20 {
			t.Fatalf("got %#v, want 1 section (17,20)", secs)
		}
	}

	t.Run("no final newline", func(t *testing.T) {
		do(t, c)
	})
	t.Run("trailing newline", func(t *testing.T) {
		do(t, append(c, '\n'))
	})
}

func TestOverlaps(t *testing.T) {
	tests := []struct {
		documentSections []DocumentSection
		start            uint32
		end              uint32
		pos              int
	}{
		//
		// overlap
		//
		{
			documentSections: []DocumentSection{{0, 3}, {5, 10}},
			start:            6,
			end:              9,
			pos:              -1,
		},
		{
			documentSections: []DocumentSection{{0, 3}, {5, 10}},
			start:            6,
			end:              12,
			pos:              -1,
		},
		{
			documentSections: []DocumentSection{{0, 3}, {5, 10}},
			start:            4,
			end:              9,
			pos:              -1,
		},
		{
			documentSections: []DocumentSection{{0, 3}, {5, 10}},
			start:            1,
			end:              9,
			pos:              -1,
		},
		{
			documentSections: []DocumentSection{{0, 3}, {5, 10}},
			start:            0,
			end:              25,
			pos:              -1,
		},
		{
			documentSections: []DocumentSection{{0, 3}},
			start:            0,
			end:              1,
			pos:              -1,
		},
		//
		// NO overlap
		//
		{
			documentSections: []DocumentSection{{2, 3}, {5, 10}},
			start:            0,
			end:              2,
			pos:              0,
		},
		{
			documentSections: []DocumentSection{{0, 3}, {5, 10}},
			start:            3,
			end:              4,
			pos:              1,
		},
		{
			documentSections: []DocumentSection{{0, 3}, {5, 10}},
			start:            3,
			end:              5,
			pos:              1,
		},
		{
			documentSections: []DocumentSection{{0, 3}, {5, 10}},
			start:            11,
			end:              14,
			pos:              2,
		},
		{
			documentSections: []DocumentSection{{0, 3}, {5, 10}, {14, 15}},
			start:            11,
			end:              13,
			pos:              2,
		},
		{
			documentSections: []DocumentSection{{0, 3}, {5, 10}, {14, 15}},
			start:            18,
			end:              19,
			pos:              3,
		},
		{
			documentSections: nil,
			start:            1,
			end:              3,
			pos:              0,
		},
	}

	for _, tt := range tests {
		t.Run("", func(t *testing.T) {
			got := overlaps(tt.documentSections, tt.start, tt.end)
			if got != tt.pos {
				t.Fatalf("want %d, got %d", tt.pos, got)
			}
		})
	}
}

func BenchmarkTagsToSections(b *testing.B) {
	testutil.RequireCTags(b)

	file, err := os.ReadFile("./testdata/large_file.cc")
	if err != nil {
		b.Fatal(err)
	}

	bins, err := ctags.NewParserBinMap("universal-ctags", "", ctags.LanguageMap{}, true)
	if err != nil {
		b.Fatal(err)
	}

	parser := ctags.NewCTagsParser(bins)
	entries, err := parser.Parse("./testdata/large_file.cc", file, ctags.UniversalCTags)
	if err != nil {
		b.Fatal(err)
	}

	var tagsToSections tagsToSections
	secs, _, err := tagsToSections.Convert(file, entries)
	if err != nil {
		b.Fatal(err)
	}

	if len(secs) != 439 {
		b.Fatalf("got %d sections, want 439 sections", len(secs))
	}

	b.ResetTimer()
	b.ReportAllocs()

	for n := 0; n < b.N; n++ {
		_, _, err := tagsToSections.Convert(file, entries)
		if err != nil {
			b.Fatal(err)
		}
	}
}
