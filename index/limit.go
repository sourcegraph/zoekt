package index

import (
	"bytes"
	"cmp"
	"log"
	"slices"
	"strings"

	"github.com/sourcegraph/zoekt"
)

// SortAndTruncateFiles is a convenience around SortFiles and
// DisplayTruncator. Given an aggregated files it will sort in the order
// selected by opts.SortBy and then truncate based on the search options.
func SortAndTruncateFiles(files []zoekt.FileMatch, opts *zoekt.SearchOptions) []zoekt.FileMatch {
	if opts.SortBy == zoekt.SortByPath {
		sortFilesByPath(files)
	} else {
		SortFiles(files)
	}
	truncator, _ := NewDisplayTruncator(opts)
	files, _ = truncator(files)
	return files
}

// sortFilesByPath sorts files by repository name, then file name. Equal paths
// (e.g. from different branches) keep the higher score first.
func sortFilesByPath(files []zoekt.FileMatch) {
	slices.SortFunc(files, func(a, b zoekt.FileMatch) int {
		return cmp.Or(
			strings.Compare(a.Repository, b.Repository),
			strings.Compare(a.FileName, b.FileName),
			cmp.Compare(b.Score, a.Score),
		)
	})
}

// DisplayTruncator is a stateful function which enforces Document and Match
// display limits by truncating and mutating before. hasMore is true until the
// limits are exhausted. Once hasMore is false each subsequent call will
// return an empty after and hasMore false.
type DisplayTruncator func(before []zoekt.FileMatch) (after []zoekt.FileMatch, hasMore bool)

// NewDisplayTruncator will return a DisplayTruncator which enforces the limits in
// opts. If there are no limits to enforce, hasLimits is false and there is no
// need to call DisplayTruncator.
func NewDisplayTruncator(opts *zoekt.SearchOptions) (_ DisplayTruncator, hasLimits bool) {
	docLimit := opts.MaxDocDisplayCount
	docLimited := docLimit > 0

	matchLimit := opts.MaxMatchDisplayCount
	matchLimited := matchLimit > 0

	done := false

	if !docLimited && !matchLimited {
		return func(fm []zoekt.FileMatch) ([]zoekt.FileMatch, bool) {
			return fm, true
		}, false
	}

	return func(fm []zoekt.FileMatch) ([]zoekt.FileMatch, bool) {
		if done {
			return nil, false
		}

		if docLimited {
			if len(fm) >= docLimit {
				done = true
				fm = fm[:docLimit]
			}
			docLimit -= len(fm)
		}

		if matchLimited {
			fm, matchLimit = limitMatches(fm, matchLimit, opts.ChunkMatches, opts.NumContextLines)
			if matchLimit <= 0 {
				done = true
			}
		}

		return fm, !done
	}, true
}

func limitMatches(files []zoekt.FileMatch, limit int, chunkMatches bool, numContextLines int) ([]zoekt.FileMatch, int) {
	var limiter func(file *zoekt.FileMatch, limit int) int
	if chunkMatches {
		limiter = func(file *zoekt.FileMatch, limit int) int {
			return limitChunkMatches(file, limit, numContextLines)
		}
	} else {
		limiter = limitLineMatches
	}
	for i := range files {
		limit = limiter(&files[i], limit)
		if limit <= 0 {
			return files[:i+1], 0
		}
	}
	return files, limit
}

// Limit the number of ChunkMatches in the given FileMatch, returning the
// remaining limit, if any.
func limitChunkMatches(file *zoekt.FileMatch, limit, numContextLines int) int {
	for i := range file.ChunkMatches {
		cm := &file.ChunkMatches[i]
		if len(cm.Ranges) > limit {
			// We potentially need to effect the limit upon 3 different fields:
			// Ranges, SymbolInfo, and Content.

			// Content is the most complicated: we need to remove the lines
			// after the context of the new last Range. Counting from the old
			// last Range is not enough: the end of the file may have cut its
			// context short. Ranges can span lines, so use the end line.
			lines := bytes.Count(cm.Content, []byte{'\n'})
			if len(cm.Content) > 0 && cm.Content[len(cm.Content)-1] != '\n' {
				lines++
			}
			lastLine := int(cm.ContentStart.LineNumber) + lines - 1
			n := lastLine - (int(cm.Ranges[limit-1].End.LineNumber) + numContextLines)
			if n > 0 {
				// Lines in Content keep their terminating newline. The last one
				// closes the last line, so skip it before counting. The newline
				// we stop at terminates the last line we keep, so keep it.
				content := cm.Content
				if len(content) > 0 && content[len(content)-1] == '\n' {
					content = content[:len(content)-1]
				}
				for b, v := range slices.Backward(content) {
					if v == '\n' {
						n -= 1
					}
					if n == 0 {
						cm.Content = cm.Content[:b+1]
						break
					}
				}
				if n > 0 {
					// Should be impossible.
					log.Panicf("Failed to find enough newlines when truncating Content, %d left over, %d ranges", n, len(cm.Ranges))
				}
			}

			cm.Ranges = cm.Ranges[:limit]
			if cm.SymbolInfo != nil {
				// When non-nil, SymbolInfo is specified to have the same length
				// as Ranges.
				cm.SymbolInfo = cm.SymbolInfo[:limit]
			}
			// The best line may have been dropped. Without its score we
			// can't pick the next best, so fall back to the chunk's first
			// match.
			if cm.BestLineMatch > cm.Ranges[limit-1].End.LineNumber {
				cm.BestLineMatch = cm.Ranges[0].Start.LineNumber
			}
		}
		if len(cm.Ranges) == limit {
			file.ChunkMatches = file.ChunkMatches[:i+1]
			limit = 0
			break
		}
		limit -= len(cm.Ranges)
	}
	return limit
}

// Limit the number of LineMatches in the given FileMatch, returning the
// remaining limit, if any.
func limitLineMatches(file *zoekt.FileMatch, limit int) int {
	for i := range file.LineMatches {
		lm := &file.LineMatches[i]
		if len(lm.LineFragments) > limit {
			lm.LineFragments = lm.LineFragments[:limit]
		}
		if len(lm.LineFragments) == limit {
			file.LineMatches = file.LineMatches[:i+1]
			limit = 0
			break
		}
		limit -= len(lm.LineFragments)
	}
	return limit
}
