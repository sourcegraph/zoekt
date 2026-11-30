package search

import (
	"context"
	"math"

	"github.com/RoaringBitmap/roaring/v2"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/internal/tenant"
	"github.com/sourcegraph/zoekt/internal/trace"
	"github.com/sourcegraph/zoekt/query"
)

// typeRepoSearcher evaluates all type:repo sub-queries before sending the query
// to the underlying searcher. We need to evaluate type:repo queries first
// since they need to do cross shard operations.
type typeRepoSearcher struct {
	zoekt.Streamer
}

func (s *typeRepoSearcher) Search(ctx context.Context, q query.Q, opts *zoekt.SearchOptions) (sr *zoekt.SearchResult, err error) {
	tr, ctx := trace.New(ctx, "typeRepoSearcher.Search", "")
	tr.LazyLog(q, true)
	tr.LazyPrintf("opts: %+v", opts)
	tenant.Log(ctx, tr)
	defer func() {
		if sr != nil {
			tr.LazyPrintf("num files: %d", len(sr.Files))
			tr.LazyPrintf("stats: %+v", sr.Stats)
		}
		if err != nil {
			tr.LazyPrintf("error: %v", err)
			tr.SetError(err)
		}
		tr.Finish()
	}()

	// MaxWallTime counts from when the search arrives, so it bounds the
	// type:repo sub-queries too.
	ctx, cancel := withMaxWallTime(ctx, opts)
	defer cancel()

	q, crashes, err := s.eval(withSearchOptions(ctx, opts), tr, q)
	if err != nil {
		return nil, err
	}

	sr, err = s.Streamer.Search(ctx, q, opts)
	if sr != nil {
		sr.Crashes += crashes
	}
	return sr, err
}

func (s *typeRepoSearcher) StreamSearch(ctx context.Context, q query.Q, opts *zoekt.SearchOptions, sender zoekt.Sender) (err error) {
	tr, ctx := trace.New(ctx, "typeRepoSearcher.StreamSearch", "")
	tr.LazyLog(q, true)
	tr.LazyPrintf("opts: %+v", opts)
	tenant.Log(ctx, tr)
	var stats zoekt.Stats
	defer func() {
		tr.LazyPrintf("stats: %+v", stats)
		if err != nil {
			tr.LazyPrintf("error: %v", err)
			tr.SetError(err)
		}
		tr.Finish()
	}()

	ctx, cancel := withMaxWallTime(ctx, opts)
	defer cancel()

	q, crashes, err := s.eval(withSearchOptions(ctx, opts), tr, q)
	if err != nil {
		return err
	}

	err = s.Streamer.StreamSearch(ctx, q, opts, zoekt.SenderFunc(func(event *zoekt.SearchResult) {
		stats.Add(event.Stats)
		sender.Send(event)
	}))

	// Report shards that crashed while evaluating type:repo sub-queries. The
	// stream is done, so nothing is pending anymore.
	if crashes > 0 {
		stats.Crashes += crashes
		sender.Send(&zoekt.SearchResult{
			Stats: zoekt.Stats{Crashes: crashes},
			Progress: zoekt.Progress{
				Priority:           math.Inf(-1),
				MaxPendingPriority: math.Inf(-1),
			},
		})
	}

	return err
}

func (s *typeRepoSearcher) List(ctx context.Context, q query.Q, opts *zoekt.ListOptions) (rl *zoekt.RepoList, err error) {
	tr, ctx := trace.New(ctx, "typeRepoSearcher.List", "")
	tr.LazyLog(q, true)
	tr.LazyPrintf("opts: %s", opts)
	tenant.Log(ctx, tr)
	defer func() {
		if rl != nil {
			tr.LazyPrintf("repos.size=%d reposmap.size=%d crashes=%d stats=%+v", len(rl.Repos), len(rl.ReposMap), rl.Crashes, rl.Stats)
		}
		if err != nil {
			tr.LazyPrintf("error: %v", err)
			tr.SetError(err)
		}
		tr.Finish()
	}()

	q, crashes, err := s.eval(ctx, tr, q)
	if err != nil {
		return nil, err
	}

	rl, err = s.Streamer.List(ctx, q, opts)
	if rl != nil {
		rl.Crashes += crashes
	}
	return rl, err
}

// eval replaces type:repo sub-queries with the set of repositories they match.
// It returns the number of shards that crashed while listing those
// repositories. Their repositories are missing from the set, so callers must
// report the crashes or the results look complete.
//
// A sub-query is listed only in the repositories q is limited to, see
// repoScope. Without that, a search of a few repositories lists the sub-query
// in every shard, and a repository outside the limit selects the repositories
// inside it that share its name.
func (s *typeRepoSearcher) eval(ctx context.Context, tr *trace.Trace, q query.Q) (_ query.Q, crashes int, err error) {
	// Most queries have no type:repo sub-query, so the scope is computed for
	// the first one.
	var (
		root   = q
		scope  []query.Q
		scoped bool
	)
	q = query.Map(q, func(q query.Q) query.Q {
		if err != nil {
			return nil
		}

		rq, ok := q.(*query.Type)
		if !ok || rq.Type != query.TypeRepo {
			return q
		}

		tr.LazyPrintf("evaluating sub-expression %s", rq)

		if !scoped {
			scope, scoped = repoScope(root), true
		}
		child := rq.Child
		if len(scope) > 0 {
			// One flat And, so the shards of other repositories are skipped
			// before they are searched (selectRepoSet).
			children := make([]query.Q, 0, len(scope)+1)
			children = append(children, scope...)
			child = &query.And{Children: append(children, child)}
		}

		var rl *zoekt.RepoList
		rl, err = s.Streamer.List(ctx, child, nil)
		if err != nil {
			return nil
		}
		crashes += rl.Crashes

		rs := &query.RepoSet{Set: make(map[string]bool, len(rl.Repos))}
		for _, r := range rl.Repos {
			rs.Set[r.Repository.Name] = true
		}

		tr.LazyPrintf("replaced sub-expression with %s", rs)

		return rs
	})
	return q, crashes, err
}

// repoScope returns the repository filters every result of q must match:
// each RepoIDs, RepoSet and BranchesRepos that is q or is reached from q
// through Ands only. Results come from the repositories matching all of them,
// so a type:repo sub-query anywhere in q only needs listing in those.
//
// A BranchesRepos is returned as the RepoIDs of its repositories: a type:repo
// sub-query selects a repository that matches on any of its branches, not
// only the branches being searched.
func repoScope(q query.Q) []query.Q {
	switch s := q.(type) {
	case *query.And:
		var scope []query.Q
		for _, c := range s.Children {
			scope = append(scope, repoScope(c)...)
		}
		return scope
	case *query.RepoIDs, *query.RepoSet:
		return []query.Q{q}
	case *query.BranchesRepos:
		if len(s.List) == 1 {
			// Shared, not copied: queries are not modified.
			return []query.Q{&query.RepoIDs{Repos: s.List[0].Repos}}
		}
		bitmaps := make([]*roaring.Bitmap, 0, len(s.List))
		for _, br := range s.List {
			bitmaps = append(bitmaps, br.Repos)
		}
		return []query.Q{&query.RepoIDs{Repos: roaring.FastOr(bitmaps...)}}
	}
	return nil
}
