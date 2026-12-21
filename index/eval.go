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
	"context"
	"fmt"
	"log"
	"math"
	"regexp/syntax"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/grafana/regexp"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/internal/tenant"
	"github.com/sourcegraph/zoekt/languages"
	"github.com/sourcegraph/zoekt/query"
)

// simplifyMultiRepo takes a query and a predicate. It returns Const(true) if all
// repository names fulfill the predicate, Const(false) if none of them do, and q
// otherwise.
func (d *indexData) simplifyMultiRepo(q query.Q, predicate func(*zoekt.Repository) bool) query.Q {
	count := 0
	alive := len(d.repoMetaData)
	for i := range d.repoMetaData {
		if d.repoMetaData[i].Tombstone {
			alive--
		} else if predicate(&d.repoMetaData[i]) {
			count++
		}
	}
	if count == alive {
		return &query.Const{Value: true}
	}
	if count > 0 {
		return q
	}
	return &query.Const{Value: false}
}

func (d *indexData) simplify(in query.Q) query.Q {
	eval := query.Map(in, func(q query.Q) query.Q {
		switch r := q.(type) {
		case *query.Repo:
			return d.simplifyMultiRepo(q, func(repo *zoekt.Repository) bool {
				return r.Regexp.MatchString(repo.Name)
			})
		case *query.RepoRegexp:
			return d.simplifyMultiRepo(q, func(repo *zoekt.Repository) bool {
				return r.Regexp.MatchString(repo.Name)
			})
		case *query.BranchesRepos:
			for i := range d.repoMetaData {
				for _, br := range r.List {
					if br.Repos.Contains(d.repoMetaData[i].ID) {
						return q
					}
				}
			}
			return &query.Const{Value: false}
		case *query.RepoSet:
			return d.simplifyMultiRepo(q, func(repo *zoekt.Repository) bool {
				return r.Set[repo.Name]
			})
		case query.RawConfig:
			return d.simplifyMultiRepo(q, func(repo *zoekt.Repository) bool { return uint8(r)&encodeRawConfig(repo.RawConfig) == uint8(r) })
		case *query.RepoIDs:
			return d.simplifyMultiRepo(q, func(repo *zoekt.Repository) bool {
				return r.Repos.Contains(repo.ID)
			})
		case *query.Language:
			_, has := d.metaData.LanguageMap[r.Language]
			if !has && d.metaData.IndexFeatureVersion < 12 {
				// For index files that haven't been re-indexed by go-enry,
				// fall back to file-based matching and continue even if this
				// repo doesn't have the specific language present.
				extsForLang := languages.GetLanguageExtensions(r.Language)
				if extsForLang != nil {
					extFrags := make([]string, 0, len(extsForLang))
					for _, ext := range extsForLang {
						extFrags = append(extFrags, regexp.QuoteMeta(ext))
					}
					if len(extFrags) > 0 {
						pattern := fmt.Sprintf("(?i)(%s)$", strings.Join(extFrags, "|"))
						// inlined copy of query.regexpQuery
						re, err := syntax.Parse(pattern, syntax.Perl)
						if err != nil {
							return &query.Const{Value: false}
						}
						if re.Op == syntax.OpLiteral {
							return &query.Substring{
								Pattern:  string(re.Rune),
								FileName: true,
							}
						}
						return &query.Regexp{
							Regexp:   re,
							FileName: true,
						}
					}
				}
			}
			if !has {
				return &query.Const{Value: false}
			}
		case *query.Meta:
			return d.simplifyMultiRepo(q, func(repo *zoekt.Repository) bool {
				if repo.Metadata == nil {
					return false
				}
				v, ok := repo.Metadata[r.Field]
				if !ok {
					return false
				}
				return r.Value.MatchString(v)
			})
		case *query.Topic:
			return d.simplifyMultiRepo(q, func(repo *zoekt.Repository) bool {
				return repo.HasTopic(r.Topic)
			})
		}
		return q
	})
	return query.Simplify(eval)
}

func (d *indexData) Search(ctx context.Context, q query.Q, opts *zoekt.SearchOptions) (sr *zoekt.SearchResult, err error) {
	timer := newTimer()

	copyOpts := *opts
	opts = &copyOpts
	opts.SetDefaults()

	var res zoekt.SearchResult
	if len(d.fileNameIndex) == 0 {
		return &res, nil
	}

	select {
	case <-ctx.Done():
		res.ShardsSkipped++
		return &res, nil
	default:
	}

	q = d.simplify(q)
	if c, ok := q.(*query.Const); ok && !c.Value {
		return &res, nil
	}

	if opts.EstimateDocCount {
		res.ShardFilesConsidered = len(d.fileBranchMasks)
		return &res, nil
	}

	q = query.Map(q, query.ExpandFileContent)

	mt, err := d.newMatchTree(q)
	if err != nil {
		return nil, err
	}

	// Capture the costs of construction before pruning
	updateMatchTreeStats(mt, &res.Stats)

	mt, err = pruneMatchTree(mt)
	if err != nil {
		return nil, err
	}
	res.MatchTreeConstruction = timer.Elapsed()
	if mt == nil {
		res.ShardsSkippedFilter++
		return &res, nil
	}

	res.ShardsScanned++

	cp := &contentProvider{
		id:    d,
		stats: &res.Stats,
	}

	// Track the number of documents found in a repository for
	// ShardRepoMaxMatchCount
	var (
		lastRepoID     uint16
		repoMatchCount int
	)

	docCount := uint32(len(d.fileBranchMasks))
	lastDoc := int(-1)

nextFileMatch:
	for {
		canceled := false
		select {
		case <-ctx.Done():
			canceled = true
		default:
		}

		nextDoc := mt.nextDoc()
		if int(nextDoc) <= lastDoc {
			nextDoc = uint32(lastDoc + 1)
		}

		for ; nextDoc < docCount; nextDoc++ {
			repoID := d.repos[nextDoc]
			repoMetadata := &d.repoMetaData[repoID]

			// Skip tombstoned repositories
			if repoMetadata.Tombstone {
				continue
			}

			// 🚨 SECURITY: Skip documents that don't belong to the tenant. This check is
			// necessary to prevent leaking data across tenants.
			if !tenant.HasAccess(ctx, repoMetadata.TenantID) {
				continue
			}

			// Skip documents that are tombstoned
			if d.isDocTombstoned(nextDoc) {
				continue
			}

			// Skip documents over ShardRepoMaxMatchCount if specified.
			if opts.ShardRepoMaxMatchCount > 0 {
				if repoMatchCount >= opts.ShardRepoMaxMatchCount && repoID == lastRepoID {
					res.FilesSkipped++
					continue
				}
			}

			break
		}

		if nextDoc >= docCount {
			break
		}

		lastDoc = int(nextDoc)

		// We track lastRepoID for ShardRepoMaxMatchCount
		if lastRepoID != d.repos[nextDoc] {
			lastRepoID = d.repos[nextDoc]
			repoMatchCount = 0
		}

		shardMaxMatchCountReached := opts.ShardMaxMatchCount > 0 && res.MatchCount >= opts.ShardMaxMatchCount
		if canceled || shardMaxMatchCountReached {
			filesSkipped := int(docCount - nextDoc)
			res.FilesSkipped += filesSkipped
			if canceled && !shardMaxMatchCountReached {
				res.FilesSkippedDueToCancellation += filesSkipped
			}
			break
		}

		res.FilesConsidered++
		mt.prepare(nextDoc)

		cp.setDocument(nextDoc)

		known := make(map[matchTree]bool)
		md := d.repoMetaData[d.repos[nextDoc]]

		for cost := costMin; cost <= costMax; cost++ {
			switch evalMatchTree(cp, cost, known, mt) {
			case matchesRequiresHigherCost:
				if cost == costMax {
					log.Panicf("did not decide. Repo %s, doc %d, known %v",
						md.Name, nextDoc, known)
				}
			case matchesFound:
				// could short-circuit now, but we want to run higher costs to
				// potentially find higher ranked matches.
			case matchesNone:
				continue nextFileMatch
			}
		}

		fileMatch := zoekt.FileMatch{
			Repository:         md.Name,
			RepositoryID:       md.ID,
			RepositoryPriority: md.GetPriority(),
			FileName:           string(d.fileName(nextDoc)),
			Checksum:           d.getChecksum(nextDoc),
			Language:           d.languageMap[d.getLanguage(nextDoc)],
		}
		branchMask := d.matchingBranchMask(nextDoc, mt, known)

		if s := d.subRepos[nextDoc]; s > 0 {
			if s >= uint32(len(d.subRepoPaths[d.repos[nextDoc]])) {
				log.Panicf("corrupt index: subrepo %d beyond %v", s, d.subRepoPaths)
			}
			path := d.subRepoPaths[d.repos[nextDoc]][s]
			fileMatch.SubRepositoryPath = path
			sr := md.SubRepoMap[path]
			fileMatch.SubRepositoryName = sr.Name
			if idx := branchIndex(branchMask); idx >= 0 {
				if idx < len(sr.Branches) && sr.Branches[idx].Name == md.Branches[idx].Name {
					fileMatch.Version = sr.Branches[idx].Version
				} else {
					// Subrepository branches need not have the parent's order or length.
					for _, branch := range sr.Branches {
						if branch.Name == md.Branches[idx].Name {
							fileMatch.Version = branch.Version
							break
						}
					}
				}
			}
		} else {
			idx := branchIndex(branchMask)
			if idx >= 0 {
				fileMatch.Version = md.Branches[idx].Version
			}
		}

		// Important invariant for performance: finalCands is sorted by offset and
		// non-overlapping. gatherMatches respects this invariant and all later
		// transformations respect this.
		finalCands := d.gatherMatches(nextDoc, mt, known)

		if opts.ChunkMatches {
			fileMatch.ChunkMatches = cp.fillChunkMatches(finalCands, opts.NumContextLines, fileMatch.Language, opts)
		} else {
			fileMatch.LineMatches = cp.fillMatches(finalCands, opts.NumContextLines, fileMatch.Language, opts)
		}

		if opts.UseBM25Scoring {
			d.scoreFileBM25(&fileMatch, nextDoc, finalCands, cp, opts)
		} else {
			// Use the standard, non-experimental scoring method by default
			d.scoreFile(&fileMatch, nextDoc, mt, known, opts)
		}

		fileMatch.Branches = d.gatherBranches(nextDoc, branchMask)
		sortMatchesByScore(fileMatch.LineMatches)
		sortChunkMatchesByScore(fileMatch.ChunkMatches)
		if opts.Whole {
			fileMatch.Content = cp.data(false)
		}

		matchedChunkRanges := 0
		for _, cm := range fileMatch.ChunkMatches {
			matchedChunkRanges += len(cm.Ranges)
		}

		repoMatchCount += len(fileMatch.LineMatches)
		repoMatchCount += matchedChunkRanges

		res.Files = append(res.Files, fileMatch)

		res.MatchCount += len(fileMatch.LineMatches)
		res.MatchCount += matchedChunkRanges
		res.FileCount++
	}

	for _, md := range d.repoMetaData {
		r := md
		addRepo(&res, &r)
		for _, v := range r.SubRepoMap {
			addRepo(&res, v)
		}
	}

	// Update stats based on work done during document search.
	updateMatchTreeStats(mt, &res.Stats)

	res.MatchTreeSearch = timer.Elapsed()

	return &res, nil
}

func addRepo(res *zoekt.SearchResult, repo *zoekt.Repository) {
	if res.RepoURLs == nil {
		res.RepoURLs = map[string]string{}
	}
	res.RepoURLs[repo.Name] = repo.FileURLTemplate

	if res.LineFragments == nil {
		res.LineFragments = map[string]string{}
	}
	res.LineFragments[repo.Name] = repo.LineFragmentTemplate
}

// Gather matches from this document. The matches are returned in document
// order and are non-overlapping. All filename and content matches are
// returned, with filename matches first.
//
// If `merge` is set, overlapping and adjacent matches will be merged
// into a single index. Otherwise, overlapping matches will be removed,
// but adjacent matches will remain.
func (d *indexData) gatherMatches(nextDoc uint32, mt matchTree, known map[matchTree]bool) []*candidateMatch {
	var cands []*candidateMatch
	visitMatches(mt, known, 1, false, func(mt matchTree, scoreWeight float64) {
		if smt, ok := mt.(*substrMatchTree); ok {
			cands = append(cands, setScoreWeight(scoreWeight, smt.current)...)
		}
		if rmt, ok := mt.(*regexpMatchTree); ok {
			cands = append(cands, setScoreWeight(scoreWeight, rmt.found)...)
		}
		if rmt, ok := mt.(*wordMatchTree); ok {
			cands = append(cands, setScoreWeight(scoreWeight, rmt.found)...)
		}
		if smt, ok := mt.(*symbolRegexpMatchTree); ok {
			cands = append(cands, setScoreWeight(scoreWeight, smt.found)...)
		}
	})

	// If we found no candidate matches at all, assume there must have been a match on filename.
	if len(cands) == 0 {
		nm := d.fileName(nextDoc)
		return []*candidateMatch{{
			caseSensitive: false,
			fileName:      true,
			substrBytes:   nm,
			substrLowered: nm,
			file:          nextDoc,
			runeOffset:    0,
			byteOffset:    0,
			byteMatchSz:   uint32(len(nm)),
		}}
	}

	// Remove overlapping candidates. This guarantees that the matches
	// are non-overlapping, but also preserves expected match counts.
	sort.Sort((sortByOffsetSlice)(cands))
	res := cands[:0]
	for i, c := range cands {
		if i == 0 {
			res = append(res, c)
			continue
		}

		last := res[len(res)-1]

		// Never compare filename and content matches
		if last.fileName != c.fileName {
			res = append(res, c)
			continue
		}

		// Only add the match if its range doesn't overlap
		lastEnd := last.byteOffset + last.byteMatchSz
		if lastEnd <= c.byteOffset {
			res = append(res, c)
			continue
		}
	}
	return res
}

type sortByOffsetSlice []*candidateMatch

func (m sortByOffsetSlice) Len() int      { return len(m) }
func (m sortByOffsetSlice) Swap(i, j int) { m[i], m[j] = m[j], m[i] }
func (m sortByOffsetSlice) Less(i, j int) bool {
	// Sort all filename matches to the start
	if m[i].fileName != m[j].fileName {
		return m[i].fileName
	}

	if m[i].byteOffset == m[j].byteOffset { // tie break if same offset
		// Prefer longer candidates if starting at same position
		return m[i].byteMatchSz > m[j].byteMatchSz
	}
	return m[i].byteOffset < m[j].byteOffset
}

// setScoreWeight is a helper used by gatherMatches to set the weight based on
// the score weight of the matchTree.
func setScoreWeight(scoreWeight float64, cm []*candidateMatch) []*candidateMatch {
	for _, m := range cm {
		m.scoreWeight = scoreWeight
	}
	return cm
}

func branchIndex(mask uint64) int {
	idx := 0
	for mask != 0 {
		if mask&0x1 != 0 {
			return idx
		}
		idx++
		mask >>= 1
	}
	return -1
}

// matchingBranchMask returns the branches containing docID which matched a
// branch filter in the query. If no branch filter matched, it returns all
// branches containing docID.
func (d *indexData) matchingBranchMask(docID uint32, mt matchTree, known map[matchTree]bool) uint64 {
	var mask uint64
	visitMatchAtoms(mt, known, func(mt matchTree) {
		bq, ok := mt.(*branchQueryMatchTree)
		if !ok {
			return
		}

		mask = mask | bq.branchMask()
	})

	if mask == 0 {
		mask = d.fileBranchMasks[docID]
	}
	return mask
}

func (d *indexData) gatherBranches(docID uint32, mask uint64) []string {
	var branches []string
	id := uint64(1)
	branchNames := d.branchNames[d.repos[docID]]
	for mask != 0 {
		if mask&0x1 != 0 {
			branches = append(branches, branchNames[uint(id)])
		}
		id <<= 1
		mask >>= 1
	}

	return branches
}

func (d *indexData) List(ctx context.Context, q query.Q, opts *zoekt.ListOptions) (rl *zoekt.RepoList, err error) {
	var include func(rle *zoekt.RepoListEntry) bool

	q = d.simplify(q)
	if c, ok := q.(*query.Const); ok {
		if !c.Value {
			return &zoekt.RepoList{}, nil
		}
		include = func(rle *zoekt.RepoListEntry) bool {
			return true
		}
	} else {
		// One match per repository is enough to list it. ShardMaxMatchCount
		// counts the matches of all repositories in the shard, so the default
		// would end the search before it reaches the later repositories of a
		// compound shard.
		sr, err := d.Search(ctx, q, &zoekt.SearchOptions{
			ShardRepoMaxMatchCount: 1,
			ShardMaxMatchCount:     math.MaxInt,
			TotalMaxMatchCount:     math.MaxInt,
		})
		if err != nil {
			return nil, err
		}

		foundRepoIDs := make(map[uint32]struct{}, len(sr.Files))
		foundRepoNames := make(map[string]struct{})
		for _, file := range sr.Files {
			if file.RepositoryID == 0 {
				// Older indexes and OSS users may not have repository IDs.
				foundRepoNames[file.Repository] = struct{}{}
			} else {
				foundRepoIDs[file.RepositoryID] = struct{}{}
			}
		}

		include = func(rle *zoekt.RepoListEntry) bool {
			if rle.Repository.ID == 0 {
				_, ok := foundRepoNames[rle.Repository.Name]
				return ok
			}
			_, ok := foundRepoIDs[rle.Repository.ID]
			return ok
		}
	}

	var l zoekt.RepoList

	field, err := opts.GetField()
	if err != nil {
		return nil, err
	}
	switch field {
	case zoekt.RepoListFieldRepos:
		l.Repos = make([]*zoekt.RepoListEntry, 0, len(d.repoListEntry))
	case zoekt.RepoListFieldReposMap:
		l.ReposMap = make(zoekt.ReposMap, len(d.repoListEntry))
	}

	for i := range d.repoListEntry {
		if d.repoMetaData[i].Tombstone {
			continue
		}
		// 🚨 SECURITY: Skip documents that don't belong to the tenant. This check is
		// necessary to prevent leaking data across tenants.
		if !tenant.HasAccess(ctx, d.repoMetaData[i].TenantID) {
			continue
		}
		rle := &d.repoListEntry[i]
		if !include(rle) {
			continue
		}

		l.Stats.Add(&rle.Stats)

		// Backwards compat for when ID is missing
		if rle.Repository.ID == 0 {
			l.Repos = append(l.Repos, rle)
			continue
		}

		switch field {
		case zoekt.RepoListFieldRepos:
			l.Repos = append(l.Repos, rle)
		case zoekt.RepoListFieldReposMap:
			l.ReposMap[rle.Repository.ID] = zoekt.MinimalRepoListEntry{
				HasSymbols:    rle.Repository.HasSymbols,
				Branches:      rle.Repository.Branches,
				IndexTimeUnix: rle.IndexMetadata.IndexTime.Unix(),
			}
		}

	}

	// Only one of these fields is populated and in all cases the size of that
	// field is the number of Repos in this shard.
	l.Stats.Repos = len(l.Repos) + len(l.ReposMap)

	return &l, nil
}

// regexpToMatchTreeRecursive converts a regular expression to a matchTree mt. If
// mt is equivalent to the input r, isEqual = true and the matchTree can be used
// in place of the regex r. If singleLine = true, then the matchTree and all
// its children only match terms on the same line. singleLine is used during
// recursion to decide whether to return an andLineMatchTree (singleLine = true)
// or a andMatchTree (singleLine = false).
func (d *indexData) regexpToMatchTreeRecursive(r *syntax.Regexp, minTextSize int, fileName bool, caseSensitive bool) (mt matchTree, isEqual bool, singleLine bool, err error) {
	// TODO - we could perhaps transform Begin/EndText in '\n'?
	switch r.Op {
	case syntax.OpLiteral:
		s := string(r.Rune)
		if len(r.Rune) >= minTextSize {
			ignoreCase := syntax.FoldCase == (r.Flags & syntax.FoldCase)
			mt, err := d.newSubstringMatchTree(&query.Substring{Pattern: s, FileName: fileName, CaseSensitive: !ignoreCase && caseSensitive})
			return mt, true, !strings.Contains(s, "\n"), err
		}
	case syntax.OpCapture:
		return d.regexpToMatchTreeRecursive(r.Sub[0], minTextSize, fileName, caseSensitive)

	case syntax.OpPlus:
		return d.regexpToMatchTreeRecursive(r.Sub[0], minTextSize, fileName, caseSensitive)

	case syntax.OpRepeat:
		if r.Min == 1 {
			// Like OpPlus for (x){1} and (x){1,}. A bounded (x){1,n} is
			// not equivalent to x: it can't cover a run of more than n x's
			// with a single match.
			mt, isEq, singleLine, err := d.regexpToMatchTreeRecursive(r.Sub[0], minTextSize, fileName, caseSensitive)
			return mt, isEq && (r.Max == 1 || r.Max == -1), singleLine, err
		} else if r.Min > 1 {
			// (x){2,} can't be expressed precisely by the matchTree
			mt, _, singleLine, err := d.regexpToMatchTreeRecursive(r.Sub[0], minTextSize, fileName, caseSensitive)
			return mt, false, singleLine, err
		}
	case syntax.OpConcat, syntax.OpAlternate:
		if r.Op == syntax.OpConcat && literalNodes(r, maxLiteralNodes) <= maxLiteralNodes {
			strs, ok := expandLiterals(r, maxLiteralExpansions, !caseSensitive)
			for i := 0; ok && i < len(strs); i++ {
				// The regexp reports the first alternative that matches, so it
				// can differ when one string is a prefix of another. This only
				// checks one concat on purpose: an outer alternation such as
				// (?:[ab]cd|bcdef) can highlight a different span than the
				// regexp, but it matches the same files.
				ok = utf8.RuneCountInString(strs[i]) >= minTextSize && (i == 0 || !strings.HasPrefix(strs[i], strs[i-1]))
			}
			if ok {
				qs := make([]matchTree, 0, len(strs))
				singleLine = true
				for _, s := range strs {
					mt, err := d.newSubstringMatchTree(&query.Substring{Pattern: s, FileName: fileName, CaseSensitive: caseSensitive})
					if err != nil {
						return nil, false, false, err
					}
					qs = append(qs, mt)
					singleLine = singleLine && !strings.Contains(s, "\n")
				}
				if len(qs) == 1 {
					return qs[0], true, singleLine, nil
				}
				return &orMatchTree{qs}, true, singleLine, nil
			}
		}
		var qs []matchTree
		isEq := true
		singleLine = true
		for _, sr := range r.Sub {
			if sq, subIsEq, subSingleLine, err := d.regexpToMatchTreeRecursive(sr, minTextSize, fileName, caseSensitive); sq != nil {
				if err != nil {
					return nil, false, false, err
				}
				isEq = isEq && subIsEq
				singleLine = singleLine && subSingleLine
				qs = append(qs, sq)
			}
		}
		if r.Op == syntax.OpConcat {
			if len(qs) > 1 {
				isEq = false
			}
			newQs := make([]matchTree, 0, len(qs))
			for _, q := range qs {
				if _, ok := q.(*bruteForceMatchTree); ok {
					continue
				}
				newQs = append(newQs, q)
			}
			if len(newQs) == 1 {
				return newQs[0], isEq, singleLine, nil
			}
			if len(newQs) == 0 {
				return &bruteForceMatchTree{}, isEq, singleLine, nil
			}
			if singleLine {
				return &andLineMatchTree{andMatchTree{children: newQs}}, isEq, singleLine, nil
			}
			return &andMatchTree{newQs}, isEq, singleLine, nil
		}
		for _, q := range qs {
			if _, ok := q.(*bruteForceMatchTree); ok {
				return q, isEq, false, nil
			}
		}
		if len(qs) == 0 {
			return &noMatchTree{Why: "const"}, isEq, false, nil
		}
		return &orMatchTree{qs}, isEq, false, nil
	case syntax.OpStar:
		if r.Sub[0].Op == syntax.OpAnyCharNotNL {
			return &bruteForceMatchTree{}, false, true, nil
		}
	}
	return &bruteForceMatchTree{}, false, false, nil
}

// maxLiteralExpansions caps the substrings a concat of short literals,
// character classes and alternations is expanded into. maxLiteralNodes caps
// the size of such a concat, so planning stays linear when concats nest; four
// nodes per string covers an alternation of short concats.
const (
	maxLiteralExpansions = 16
	maxLiteralNodes      = 4 * maxLiteralExpansions
)

// expandLiterals returns the strings r matches if r is made only of literals,
// character classes, alternations, captures and concats, and matches at most
// max strings. With ignoreCase, each rune becomes the smallest rune of its case
// orbit, as syntax stores FoldCase literals. Without it, each rune of a
// FoldCase literal of at most max runes, from (?i:e) or a class like [Ee],
// expands to its orbit.
func expandLiterals(r *syntax.Regexp, max int, ignoreCase bool) (strs []string, ok bool) {
	switch r.Op {
	case syntax.OpLiteral:
		if ignoreCase {
			return []string{strings.Map(minFold, string(r.Rune))}, true
		}
		if r.Flags&syntax.FoldCase == 0 {
			return []string{string(r.Rune)}, true
		}
		if len(r.Rune) > max {
			// Copying every string for each rune below is quadratic in len(r.Rune).
			return nil, false
		}
		strs = []string{""}
		for _, c := range r.Rune {
			orbit := []string{string(c)}
			for f := unicode.SimpleFold(c); f != c; f = unicode.SimpleFold(f) {
				orbit = append(orbit, string(f))
			}
			if strs, ok = crossLiterals(strs, orbit, max); !ok {
				return nil, false
			}
		}
	case syntax.OpCharClass:
		for i := 0; i < len(r.Rune); i += 2 {
			if len(strs)+int(r.Rune[i+1]-r.Rune[i]) >= max {
				return nil, false
			}
			for c := r.Rune[i]; c <= r.Rune[i+1]; c++ {
				s := c
				if ignoreCase {
					s = minFold(c)
				}
				strs = append(strs, string(s))
			}
		}
	case syntax.OpCapture:
		return expandLiterals(r.Sub[0], max, ignoreCase)
	case syntax.OpConcat, syntax.OpAlternate:
		if r.Op == syntax.OpConcat {
			strs = []string{""}
		}
		for _, sub := range r.Sub {
			subStrs, ok := expandLiterals(sub, max, ignoreCase)
			if !ok {
				return nil, false
			}
			if r.Op == syntax.OpAlternate {
				strs = append(strs, subStrs...)
			} else if strs, ok = crossLiterals(strs, subStrs, max); !ok {
				return nil, false
			}
		}
	default:
		return nil, false
	}
	slices.Sort(strs)
	strs = slices.Compact(strs)
	return strs, len(strs) > 0 && len(strs) <= max
}

// literalNodes counts r's nodes without allocating. It returns more than max
// once there are more, or if r has an op expandLiterals doesn't expand.
func literalNodes(r *syntax.Regexp, max int) int {
	n := 1
	switch r.Op {
	case syntax.OpLiteral, syntax.OpCharClass:
	case syntax.OpCapture, syntax.OpConcat, syntax.OpAlternate:
		for i := 0; i < len(r.Sub) && n <= max; i++ {
			n += literalNodes(r.Sub[i], max-n)
		}
	default:
		n = max + 1
	}
	return n
}

// crossLiterals returns every string of a followed by one of b, if there are
// at most max.
func crossLiterals(a, b []string, max int) ([]string, bool) {
	if len(a)*len(b) > max {
		return nil, false
	}
	out := make([]string, 0, len(a)*len(b))
	for _, x := range a {
		for _, y := range b {
			out = append(out, x+y)
		}
	}
	return out, true
}

// minFold returns the smallest rune of c's case orbit.
func minFold(c rune) rune {
	m := c
	for f := unicode.SimpleFold(c); f != c; f = unicode.SimpleFold(f) {
		m = min(m, f)
	}
	return m
}

type timer struct {
	last time.Time
}

func newTimer() *timer {
	return &timer{
		last: time.Now(),
	}
}

func (t *timer) Elapsed() time.Duration {
	now := time.Now()
	d := now.Sub(t.last)
	t.last = now
	return d
}
