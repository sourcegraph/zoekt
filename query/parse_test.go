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

package query

import (
	"log"
	"reflect"
	"regexp/syntax"
	"testing"

	"github.com/grafana/regexp"
)

func mustParseRE(s string) *syntax.Regexp {
	r, err := syntax.Parse(s, regexpFlags)
	if err != nil {
		log.Panicf("parsing %q: %v", s, err)
	}
	return r
}

func TestParseQuery(t *testing.T) {
	type testcase struct {
		in   string
		want Q
	}

	for _, c := range []testcase{
		{`\bword\b`, &Regexp{Regexp: mustParseRE(`\bword\b`)}},
		{"fi\"le:bla\"", &Substring{Pattern: "file:bla"}},
		{"abc or def", NewOr(&Substring{Pattern: "abc"}, &Substring{Pattern: "def"})},
		{"(abc or def)", NewOr(&Substring{Pattern: "abc"}, &Substring{Pattern: "def"})},
		{"(ppp qqq or rrr sss)", NewOr(
			NewAnd(&Substring{Pattern: "ppp"}, &Substring{Pattern: "qqq"}),
			NewAnd(&Substring{Pattern: "rrr"}, &Substring{Pattern: "sss"}))},
		{"((x) ora b(z(d)))", NewAnd(
			&Substring{Pattern: "x"},
			&Substring{Pattern: "ora"},
			&Substring{Pattern: "bzd"})},
		{"( )", &Const{Value: true}},
		{"(abc)(de)", &Substring{Pattern: "abcde"}},
		{"sub-pixel", &Substring{Pattern: "sub-pixel"}},
		{"abc", &Substring{Pattern: "abc"}},
		{"ABC", &Substring{Pattern: "ABC", CaseSensitive: true}},
		{"\"abc bcd\"", &Substring{Pattern: "abc bcd"}},
		{"abc bcd", NewAnd(
			&Substring{Pattern: "abc"},
			&Substring{Pattern: "bcd"})},
		{"f:fs", &Substring{Pattern: "fs", FileName: true}},
		{"fs", &Substring{Pattern: "fs"}},
		{"-abc", &Not{&Substring{Pattern: "abc"}}},
		{"abccase:yes", &Substring{Pattern: "abccase:yes"}},
		{"file:abc", &Substring{Pattern: "abc", FileName: true}},
		{"branch:pqr", &Branch{Pattern: "pqr"}},
		{"((x|y) )", &Regexp{Regexp: mustParseRE("[xy]")}},
		{"archived:yes", RawConfig(RcOnlyArchived)},
		{"archived:no", RawConfig(RcNoArchived)},
		{"fork:yes", RawConfig(RcOnlyForks)},
		{"fork:no", RawConfig(RcNoForks)},
		{"public:yes", RawConfig(RcOnlyPublic)},
		{"public:no", RawConfig(RcOnlyPrivate)},
		{"file:helpers\\.go byte", NewAnd(
			&Substring{Pattern: "helpers.go", FileName: true},
			&Substring{Pattern: "byte"})},
		{"(abc def)", NewAnd(
			&Substring{Pattern: "abc"},
			&Substring{Pattern: "def"})},
		{"(abc def", nil},
		{"regex:abc[p-q]", &Regexp{Regexp: mustParseRE("abc[p-q]")}},
		{"aBc[p-q]", &Regexp{Regexp: mustParseRE("aBc[p-q]"), CaseSensitive: true}},
		{"aBc[p-q] case:auto", &Regexp{Regexp: mustParseRE("aBc[p-q]"), CaseSensitive: true}},
		{"repo:go", &Repo{regexp.MustCompile("go")}},
		{"repo:.*", &Repo{Regexp: regexp.MustCompile(".*")}},

		{"file:\"\"", &Const{true}},
		{"abc.*def", &Regexp{Regexp: mustParseRE("abc.*def")}},
		{"abc\\.\\*def", &Substring{Pattern: "abc.*def"}},
		{"(abc)", &Substring{Pattern: "abc"}},

		{"c:abc", &Substring{Pattern: "abc", Content: true}},
		{"content:abc", &Substring{Pattern: "abc", Content: true}},

		{"lang:c++", &Language{"C++"}},
		{"lang:cpp", &Language{"C++"}},
		{"lang:mathematica", &Language{"Mathematica"}},
		{"lang:\"Wolfram Language\"", &Language{"Mathematica"}},
		{"sym:pqr", &Symbol{&Substring{Pattern: "pqr"}}},
		{"(sym:pqr)", &Symbol{&Substring{Pattern: "pqr"}}},
		{"((sym:pqr))", &Symbol{&Substring{Pattern: "pqr"}}},
		{"(-sym:pqr)", &Not{&Symbol{&Substring{Pattern: "pqr"}}}},
		{"sym:Pqr", &Symbol{&Substring{Pattern: "Pqr", CaseSensitive: true}}},
		{"sym:.*", &Symbol{&Regexp{Regexp: mustParseRE(".*")}}},
		{"sym:a(b|d)e", &Symbol{&Regexp{Regexp: mustParseRE("a[bd]e")}}},
		{"(file:helpers\\.go)", &Substring{Pattern: "helpers.go", FileName: true}},
		{"(repo:go)", &Repo{regexp.MustCompile("go")}},
		{"-(file:helpers\\.go)", &Not{&Substring{Pattern: "helpers.go", FileName: true}}},

		// case
		{"abc case:yes", &Substring{Pattern: "abc", CaseSensitive: true}},
		{"abc case:auto", &Substring{Pattern: "abc", CaseSensitive: false}},
		{"ABC case:auto", &Substring{Pattern: "ABC", CaseSensitive: true}},
		{"ABC case:\"auto\"", &Substring{Pattern: "ABC", CaseSensitive: true}},

		// character classes that match both cases are not upper case
		{`foo\w+`, &Regexp{Regexp: mustParseRE(`foo\w+`)}},
		{`foo[[:alpha:]]+`, &Regexp{Regexp: mustParseRE(`foo[[:alpha:]]+`)}},
		{`foo\pL+`, &Regexp{Regexp: mustParseRE(`foo\pL+`)}},
		{`foo[^\W\d]+`, &Regexp{Regexp: mustParseRE(`foo[^\W\d]+`)}},
		{`sym:foo\w+`, &Symbol{&Regexp{Regexp: mustParseRE(`foo\w+`)}}},
		{`foo\W\S\D.`, &Regexp{Regexp: mustParseRE(`foo\W\S\D.`)}},
		{`Foo\w+`, &Regexp{Regexp: mustParseRE(`Foo\w+`), CaseSensitive: true}},
		{`foo\w+B`, &Regexp{Regexp: mustParseRE(`foo\w+B`), CaseSensitive: true}},
		{`foo[A-Z]+`, &Regexp{Regexp: mustParseRE(`foo[A-Z]+`), CaseSensitive: true}},
		{`foo[A-Fa-z]+`, &Regexp{Regexp: mustParseRE(`foo[A-Fa-z]+`), CaseSensitive: true}},
		{`foo[^A]+`, &Regexp{Regexp: mustParseRE(`foo[^A]+`), CaseSensitive: true}},
		{`foo\p{Lu}+`, &Regexp{Regexp: mustParseRE(`foo\p{Lu}+`), CaseSensitive: true}},
		{`foo\w+ case:yes`, &Regexp{Regexp: mustParseRE(`foo\w+`), CaseSensitive: true}},

		{"abc -f:def case:yes", NewAnd(
			&Substring{Pattern: "abc", CaseSensitive: true},
			&Not{Child: &Substring{Pattern: "def", FileName: true, CaseSensitive: true}},
		)},
		{"(foo case:yes) bar", NewAnd(
			&Substring{Pattern: "foo", CaseSensitive: true},
			&Substring{Pattern: "bar"},
		)},
		{"(case:yes foo) bar", NewAnd(
			&Substring{Pattern: "foo", CaseSensitive: true},
			&Substring{Pattern: "bar"},
		)},
		{"(case:yes foo (bar))", NewAnd(
			&Substring{Pattern: "foo", CaseSensitive: true},
			&Substring{Pattern: "bar", CaseSensitive: true},
		)},
		{"case:auto (foo case:yes) bar", NewAnd(
			&Substring{Pattern: "foo", CaseSensitive: true},
			&Substring{Pattern: "bar"},
		)},
		{"case:yes (foo case:no) bar", NewAnd(
			&Substring{Pattern: "foo"},
			&Substring{Pattern: "bar", CaseSensitive: true},
		)},

		// type
		{"type:repo abc", &Type{Type: TypeRepo, Child: &Substring{Pattern: "abc"}}},
		{"type:file abc def", &Type{Type: TypeFileName, Child: NewAnd(&Substring{Pattern: "abc"}, &Substring{Pattern: "def"})}},
		{"type:repo foo or bar", &Type{Type: TypeRepo, Child: NewOr(&Substring{Pattern: "foo"}, &Substring{Pattern: "bar"})}},
		{"(type:repo abc) def", NewAnd(&Type{Type: TypeRepo, Child: &Substring{Pattern: "abc"}}, &Substring{Pattern: "def"})},
		{"-(type:repo abc)", &Not{&Type{Type: TypeRepo, Child: &Substring{Pattern: "abc"}}}},

		// errors.
		{"--", nil},
		{"\"abc", nil},
		{"\"a\\", nil},
		{"case:foo", nil},

		{"sym:", nil},
		{"abc or", nil},
		{"or abc", nil},
		{"def or or abc", nil},
		{"type:repo or", nil},
		{"or type:repo", nil},
		{"-case:yes abc", nil},
		{"abc (-case:no def)", nil},
		{"-type:repo abc", nil},

		// unbalanced parentheses
		{"(", nil},
		{"((", nil},
		{"(((", nil},
		{")", nil},
		{"))", nil},
		{")))", nil},
		{"foo)", nil},
		{"foo))", nil},
		{"foo)))", nil},
		{"(foo", nil},
		{"((foo", nil},
		{"(((foo", nil},
		{"(foo))", nil},
		{"(((foo))", nil},

		{"", &Const{Value: true}},

		// whitespace
		{"  (  )  ", &Const{Value: true}},
		{"  ( foo )  ", &Substring{Pattern: "foo"}},
		{"foo\nbar", NewAnd(&Substring{Pattern: "foo"}, &Substring{Pattern: "bar"})},
		{"foo\n", &Substring{Pattern: "foo"}},
		{"(foo\nbar)", NewAnd(&Substring{Pattern: "foo"}, &Substring{Pattern: "bar"})},
		{"foo\r\nbar", NewAnd(&Substring{Pattern: "foo"}, &Substring{Pattern: "bar"})},
	} {
		got, err := Parse(c.in)
		if (c.want == nil) != (err != nil) {
			t.Errorf("Parse(%q): error %v, want %v", c.in, err, c.want)
		} else if got != nil {
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("Parse(%s): got %v want %v", c.in, got, c.want)
			}
		}
	}
}

func TestTokenize(t *testing.T) {
	type testcase struct {
		in   string
		typ  int
		text string
	}

	cases := []testcase{
		{"file:bla", tokFile, "bla"},
		{"file:bla ", tokFile, "bla"},
		{"f:bla ", tokFile, "bla"},
		{"(file:bla)", tokParenOpen, "("},
		{"(sym:bla)", tokParenOpen, "("},
		{"(abc def) ", tokParenOpen, "("},
		{"(abcdef)", tokText, "(abcdef)"},
		{"(abc)(de)", tokText, "(abc)(de)"},
		{"(ab(c)def) ", tokText, "(ab(c)def)"},
		{"(ab\\ def) ", tokText, "(ab\\ def)"},
		{") ", tokParenClose, ")"},
		{"a(bc))", tokText, "a(bc)"},
		{"abc) ", tokText, "abc"},
		{"file:\"bla\"", tokFile, "bla"},
		{"\"file:bla\"", tokText, "file:bla"},
		{"\\", tokError, ""},
		{"o\"r\" bla", tokText, "or"},
		{"or bla", tokOr, "or"},
		{"ar bla", tokText, "ar"},
	}
	for _, c := range cases {
		tok, err := nextToken([]byte(c.in))
		if err != nil {
			tok = &token{Type: tokError}
		}
		if tok.Type != c.typ {
			t.Errorf("%s: got type %d, want %d", c.in, tok.Type, c.typ)
			continue
		}

		if string(tok.Text) != c.text {
			t.Errorf("%s: got text %q, want %q", c.in, tok.Text, c.text)
		}
	}
}

func TestMetaQueryParsing(t *testing.T) {
	cases := []struct {
		input   string
		field   string
		pattern string
		err     bool
	}{
		{
			input:   "meta.visibility_level:20",
			field:   "visibility_level",
			pattern: "20",
			err:     false,
		},
		{
			input:   "meta.needle:ha.*stack",
			field:   "needle",
			pattern: "ha.*stack",
			err:     false,
		},
		{
			input:   "meta.public:true",
			field:   "public",
			pattern: "true",
			err:     false,
		},
		{
			input:   "meta.language:go",
			field:   "language",
			pattern: "go",
			err:     false,
		},
		{
			input:   "meta.invalid_field:(",
			field:   "invalid_field",
			pattern: "(",
			err:     true,
		},
	}

	for _, c := range cases {
		t.Run(c.input, func(t *testing.T) {
			q, err := Parse(c.input)
			if c.err {
				if err == nil {
					t.Errorf("expected error, got nil")
				}
				return
			}

			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}

			meta, ok := q.(*Meta)
			if !ok || meta == nil {
				t.Errorf("expected *Meta, got %T", q)
				return
			}

			if meta.Field != c.field {
				t.Errorf("expected field %q, got %q", c.field, meta.Field)
			}
			if meta.Value == nil || meta.Value.String() != c.pattern {
				t.Errorf("expected pattern %q, got %v", c.pattern, meta.Value)
			}
		})
	}
}
