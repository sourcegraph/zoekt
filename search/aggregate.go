package search

import (
	"context"
	"maps"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/index"
)

var (
	metricFinalAggregateSize = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "zoekt_final_aggregate_size",
		Help:    "The number of file matches we aggregated before flushing",
		Buckets: prometheus.ExponentialBuckets(1, 2, 20),
	}, []string{"reason"})
	metricSearchTimeToFirstResult = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "zoekt_search_time_to_first_result_seconds",
		Help:    "The duration from receiving a streaming search request until the first search result is ready to send.",
		Buckets: prometheus.DefBuckets,
	})
)

// collectSender is a sender that will aggregate results. Once sending is
// done, you call Done to return the aggregated result which are ranked.
//
// Note: It aggregates Progress as well, and expects that the
// MaxPendingPriority it receives are monotonically decreasing.
type collectSender struct {
	opts      *zoekt.SearchOptions
	aggregate *zoekt.SearchResult
}

func newCollectSender(opts *zoekt.SearchOptions) *collectSender {
	return &collectSender{opts: opts}
}

// Send aggregates the new search result by adding its stats. Display-limited
// results are ranked and truncated as chunks arrive to keep the aggregate
// bounded.
func (c *collectSender) Send(r *zoekt.SearchResult) {
	if c.aggregate == nil {
		c.aggregate = &zoekt.SearchResult{
			RepoURLs:      map[string]string{},
			LineFragments: map[string]string{},
		}
	}

	c.aggregate.Add(r.Stats)

	if len(r.Files) > 0 {
		c.aggregate.Files = append(c.aggregate.Files, r.Files...)

		if c.hasDisplayLimit() {
			// Rank before each truncation so the bounded aggregate remains the
			// result we would return from the chunks seen so far.
			c.aggregate.Files = index.SortAndTruncateFiles(c.aggregate.Files, c.opts)
		}

		maps.Copy(c.aggregate.RepoURLs, r.RepoURLs)
		maps.Copy(c.aggregate.LineFragments, r.LineFragments)
	}

	// The priority of our aggregate is the largest priority we collect.
	if c.aggregate.Priority < r.Priority {
		c.aggregate.Priority = r.Priority
	}

	// We receive monotonically decreasing values, so we update on every call.
	c.aggregate.MaxPendingPriority = r.MaxPendingPriority
}

// Done returns the aggregated result.
//
// If no results are aggregated, ok is false and the result is nil.
func (c *collectSender) Done() (_ *zoekt.SearchResult, ok bool) {
	if c.aggregate == nil {
		return nil, false
	}

	agg := c.aggregate
	c.aggregate = nil
	if !c.hasDisplayLimit() {
		// Without a display limit every file must be retained, so sorting after
		// each chunk only repeats work. Rank the full aggregate once at the end.
		agg.Files = index.SortAndTruncateFiles(agg.Files, c.opts)
	}
	return agg, true
}

func (c *collectSender) hasDisplayLimit() bool {
	return c.opts.MaxDocDisplayCount > 0 || c.opts.MaxMatchDisplayCount > 0
}

// newFlushCollectSender creates a sender which will collect and rank results
// until opts.FlushWallTime. After that it will stream each result as it is
// sent.
func newFlushCollectSender(opts *zoekt.SearchOptions, sender zoekt.Sender, searchStart time.Time) (zoekt.Sender, func()) {
	downstream := sender
	var firstResult sync.Once
	sender = zoekt.SenderFunc(func(result *zoekt.SearchResult) {
		firstResult.Do(func() {
			metricSearchTimeToFirstResult.Observe(time.Since(searchStart).Seconds())
		})
		downstream.Send(result)
	})

	// We don't need to do any collecting, so use the instrumented sender
	// directly.
	if opts.FlushWallTime == 0 {
		return sender, func() {}
	}

	// We transition through 3 states
	// 1. collectSender != nil: collect results via collectSender
	// 2. timerFired: send collected results and mark collectSender nil
	// 3. collectSender == nil: directly use sender

	var (
		mu            sync.Mutex
		collectSender = newCollectSender(opts)
		timerCancel   = make(chan struct{})
	)

	// stopCollectingAndFlush will send what we have collected and all future
	// sends will go via sender directly.
	stopCollectingAndFlush := func(reason zoekt.FlushReason) {
		mu.Lock()
		defer mu.Unlock()

		if collectSender == nil {
			return
		}

		if agg, ok := collectSender.Done(); ok {
			metricFinalAggregateSize.WithLabelValues(reason.String()).Observe(float64(len(agg.Files)))
			agg.FlushReason = reason
			sender.Send(agg)
		}

		// From now on use sender directly
		collectSender = nil

		// Stop timer goroutine if it is still running.
		close(timerCancel)
	}

	// Wait FlushWallTime to call stopCollecting.
	go func() {
		timer := time.NewTimer(opts.FlushWallTime)
		select {
		case <-timerCancel:
			timer.Stop()
		case <-timer.C:
			stopCollectingAndFlush(zoekt.FlushReasonTimerExpired)
		}
	}()

	finalFlush := func() {
		stopCollectingAndFlush(zoekt.FlushReasonFinalFlush)
	}

	return zoekt.SenderFunc(func(event *zoekt.SearchResult) {
		mu.Lock()
		if collectSender != nil {
			collectSender.Send(event)
		} else {
			sender.Send(event)
		}
		mu.Unlock()
	}), finalFlush
}

// limitSender wraps a sender and calls cancel once the truncator has finished
// truncating.
func limitSender(cancel context.CancelFunc, sender zoekt.Sender, truncator index.DisplayTruncator) zoekt.Sender {
	return zoekt.SenderFunc(func(result *zoekt.SearchResult) {
		var hasMore bool
		result.Files, hasMore = truncator(result.Files)
		if !hasMore {
			cancel()
		}
		sender.Send(result)
	})
}

func copyFileSender(sender zoekt.Sender, copyResult func(*zoekt.SearchResult)) zoekt.Sender {
	return zoekt.SenderFunc(func(result *zoekt.SearchResult) {
		copyResult(result)
		sender.Send(result)
	})
}
