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
	"log/slog"
	"regexp/syntax"

	"slices"

	"github.com/sourcegraph/zoekt/internal/syntaxutil"
)

func LowerRegexp(r *syntax.Regexp) *syntax.Regexp {
	newRE := *r
	switch r.Op {
	case syntax.OpLiteral, syntax.OpCharClass:
		newRE.Rune = make([]rune, len(r.Rune))
		for i, c := range r.Rune {
			if c >= 'A' && c <= 'Z' {
				newRE.Rune[i] = c + 'a' - 'A'
			} else {
				newRE.Rune[i] = c
			}
		}
	default:
		newRE.Sub = make([]*syntax.Regexp, len(newRE.Sub))
		for i, s := range r.Sub {
			newRE.Sub[i] = LowerRegexp(s)
		}
	}

	return &newRE
}

// hasUpper reports whether r contains an ASCII upper case letter. Character
// classes that match both cases of every letter they contain, such as \w, do
// not count. The parser expands \w to [0-9A-Z_a-z], so a class typed that way
// can't be told apart from it.
func hasUpper(r *syntax.Regexp) bool {
	switch r.Op {
	case syntax.OpLiteral:
		return slices.ContainsFunc(r.Rune, isUpper)
	case syntax.OpCharClass:
		return slices.ContainsFunc(r.Rune, isUpper) && !matchesBothCases(r.Rune)
	}

	return slices.ContainsFunc(r.Sub, hasUpper)
}

func isUpper(c rune) bool {
	return 'A' <= c && c <= 'Z'
}

// matchesBothCases reports whether class, a list of rune ranges as in
// syntax.Regexp.Rune, contains either both or neither case of each ASCII
// letter.
func matchesBothCases(class []rune) bool {
	contains := func(c rune) bool {
		for i := 0; i < len(class); i += 2 {
			if class[i] <= c && c <= class[i+1] {
				return true
			}
		}
		return false
	}

	for c := 'A'; c <= 'Z'; c++ {
		if contains(c) != contains(c+'a'-'A') {
			return false
		}
	}
	return true
}

// OptimizeRegexp converts capturing groups to non-capturing groups.
// Returns original input if an error is encountered
//
// It deliberately does not call Simplify: that expands bounded repeats like
// x{0,500} into hundreds of nested groups, whose string form Go's regexp
// parser rejects as nesting too deeply. Regexp compilation simplifies
// internally, and regexpToMatchTreeRecursive handles OpRepeat directly.
func OptimizeRegexp(re *syntax.Regexp, flags syntax.Flags) *syntax.Regexp {
	return convertCapture(re, flags)
}

func convertCapture(re *syntax.Regexp, flags syntax.Flags) *syntax.Regexp {
	if !hasCapture(re) {
		return re
	}

	// Make a copy so in unlikely event of an error the original can be used as a fallback
	r, err := syntax.Parse(syntaxutil.RegexpString(re), flags)
	if err != nil {
		slog.Warn("failed to copy regexp", "regexp", re.String(), "error", err)
		return re
	}

	r = uncapture(r)

	// Parse again for new structure to take effect
	r, err = syntax.Parse(syntaxutil.RegexpString(r), flags)
	if err != nil {
		slog.Warn("failed to parse regexp after uncapture", "regexp", re.String(), "error", err)
		return re
	}

	return r
}

func hasCapture(r *syntax.Regexp) bool {
	if r.Op == syntax.OpCapture {
		return true
	}

	return slices.ContainsFunc(r.Sub, hasCapture)
}

func uncapture(r *syntax.Regexp) *syntax.Regexp {
	if r.Op == syntax.OpCapture {
		// Captures only have one subexpression
		r.Op = syntax.OpConcat
		r.Cap = 0
		r.Name = ""
	}

	for i, s := range r.Sub {
		r.Sub[i] = uncapture(s)
	}

	return r
}
