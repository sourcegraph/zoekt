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
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/internal/ctags"
	"github.com/sourcegraph/zoekt/languages"
)

// parseSymbols parses the symbols of the documents in todo. It runs a ctags
// parser in each of up to cap(parsers) workers, each holding a slot in
// parsers while it runs, so that shards built at the same time share the
// parsers instead of each running its own. Parsing a shard's documents in
// parallel, rather than parsing shards in parallel, finishes each shard
// sooner, so fewer shards are held in memory at a time.
func parseSymbols(todo []*Document, languageMap ctags.LanguageMap, parserBins ctags.ParserBinMap, parsers chan struct{}, canceled func() bool) error {
	workers := max(min(cap(parsers), len(todo)), 1)
	monitor := newMonitor(workers)
	defer monitor.Stop()

	var (
		next     atomic.Int64
		failed   atomic.Bool
		errOnce  sync.Once
		firstErr error
		wg       sync.WaitGroup
	)
	fail := func(err error) {
		errOnce.Do(func() { firstErr = err })
		failed.Store(true)
	}
	for worker := range workers {
		wg.Go(func() {
			parsers <- struct{}{}
			defer func() { <-parsers }()

			var tagsToSections tagsToSections
			parser := ctags.NewCTagsParser(parserBins)
			defer parser.Close()

			for {
				i := int(next.Add(1) - 1)
				if i >= len(todo) || failed.Load() {
					return
				}
				if canceled() {
					fail(errBuildCanceled)
					return
				}
				doc := todo[i]
				if len(doc.Content) == 0 || doc.Symbols != nil {
					continue
				}

				parserType := languageMap[languages.NormalizeLanguage(doc.Language)]
				if parserType == ctags.NoCTags {
					continue
				}

				// If the parser type is unknown, default to universal-ctags
				if parserType == ctags.UnknownCTags {
					parserType = ctags.UniversalCTags
				}

				monitor.BeginParsing(worker, doc)
				es, err := parser.Parse(doc.Name, doc.Content, parserType)
				monitor.EndParsing(worker, es, parserType, err)

				if err != nil {
					var timeoutErr *ctags.ParseTimeoutError
					if errors.As(err, &timeoutErr) {
						// Symbol extraction is best effort. A timeout only means this file
						// has no symbol metadata, so continue indexing the remaining files.
						continue
					}
					fail(err)
					return
				}
				if len(es) == 0 {
					continue
				}

				symOffsets, symMetaData, err := tagsToSections.Convert(doc.Content, es)
				if err != nil {
					fail(fmt.Errorf("%s: %v", doc.Name, err))
					return
				}
				doc.Symbols = symOffsets
				doc.SymbolsMetaData = symMetaData
			}
		})
	}
	wg.Wait()
	return firstErr
}

// overlaps finds the proper position to insert a zoekt.DocumentSection with
// "start and "end" into "symOffsets". It returns -1 if the new section overlaps
// with one of the existing ones.
func overlaps(symOffsets []DocumentSection, start, end uint32) int {
	i := 0
	for i = len(symOffsets) - 1; i >= 0; i-- {
		// The most common case is that we exit here, because symOffsets is sorted by
		// construction and start is in many cases monotonically increasing.
		if start >= symOffsets[i].End {
			break
		}
		if end <= symOffsets[i].Start {
			continue
		}
		// overlap
		return -1
	}
	return i + 1
}

// tagsToSections contains buffers to be reused between conversions of bytes
// ranges to metadata. This is done to reduce pressure on the garbage
// collector.
type tagsToSections struct {
	nlsBuf []uint32
}

// Convert ctags entries to byte ranges (zoekt.DocumentSection) with
// corresponding metadata (zoekt.Symbol).
//
// This can not be called concurrently.
func (t *tagsToSections) Convert(content []byte, tags []*ctags.Entry) ([]DocumentSection, []*zoekt.Symbol, error) {
	nls := t.newLinesIndices(content)
	symOffsets := make([]DocumentSection, 0, len(tags))
	symMetaData := make([]*zoekt.Symbol, 0, len(tags))

	for _, t := range tags {
		if t.Line <= 0 {
			// Observed this with a .JS file.
			continue
		}
		lineIdx := t.Line - 1
		if lineIdx >= len(nls) {
			// Observed this with a .TS file.
			continue
		}

		lineOff := uint32(0)
		if lineIdx > 0 {
			lineOff = nls[lineIdx-1] + 1
		}

		end := nls[lineIdx]
		line := content[lineOff:end]

		// This is best-effort only. For short symbol names, we will often determine the
		// wrong offset.
		intraOff := bytes.Index(line, []byte(t.Name))
		if intraOff < 0 {
			// for Go code, this is very common, since
			// ctags barfs on multi-line declarations
			continue
		}

		start := lineOff + uint32(intraOff)
		endSym := start + uint32(len(t.Name))

		i := overlaps(symOffsets, start, endSym)
		if i == -1 {
			// Detected an overlap. Give up.
			continue
		}

		symOffsets = slices.Insert(symOffsets, i, DocumentSection{
			Start: start,
			End:   endSym,
		})
		symMetaData = slices.Insert(symMetaData, i, &zoekt.Symbol{
			Sym:        t.Name,
			Kind:       t.Kind,
			Parent:     t.Parent,
			ParentKind: t.ParentKind,
		})
	}

	return symOffsets, symMetaData, nil
}

// newLinesIndices returns an array of all indexes of '\n' aswell as a final
// value for the length of the document.
func (t *tagsToSections) newLinesIndices(in []byte) []uint32 {
	// reuse nlsBuf between calls to tagsToSections.Convert
	out := t.nlsBuf
	if out == nil {
		out = make([]uint32, 0, len(in)/30)
	}

	finalEntry := uint32(len(in))
	off := uint32(0)
	for len(in) > 0 {
		i := bytes.IndexByte(in, '\n')
		if i < 0 {
			out = append(out, finalEntry)
			break
		}

		off += uint32(i)
		out = append(out, off)

		in = in[i+1:]
		off++
	}

	// save buffer for reuse
	t.nlsBuf = out[:0]

	return out
}

// monitorReportStuck is how long we need to be analysing a document before
// reporting it to stdout.
const monitorReportStuck = 10 * time.Second

// monitorReportStatus is how often we given status updates
const monitorReportStatus = time.Minute

type monitor struct {
	mu sync.Mutex

	start        time.Time
	totalSize    int
	totalSymbols int

	// parsing is the document each worker is parsing; a worker parsing
	// none has an empty name.
	parsing []parsingDocument

	done chan struct{}
}

type parsingDocument struct {
	name       string
	size       int
	start      time.Time
	stuckCount int
}

func newMonitor(workers int) *monitor {
	m := &monitor{
		start:   time.Now(),
		parsing: make([]parsingDocument, workers),
		done:    make(chan struct{}),
	}
	go m.run()
	return m
}

func (m *monitor) BeginParsing(worker int, doc *Document) {
	now := time.Now()
	m.mu.Lock()
	m.parsing[worker] = parsingDocument{name: doc.Name, size: len(doc.Content), start: now}
	m.mu.Unlock()
}

func (m *monitor) EndParsing(worker int, entries []*ctags.Entry, parserType ctags.CTagsParserType, err error) {
	now := time.Now()
	m.mu.Lock()
	p := m.parsing[worker]

	// update aggregate stats
	m.totalSize += p.size
	m.totalSymbols += len(entries)

	var timeoutErr *ctags.ParseTimeoutError
	if errors.As(err, &timeoutErr) {
		slog.Warn("skipping symbol analysis after timeout", "file", p.name, "parser", ctags.ParserToString(parserType), "duration", now.Sub(p.start).Truncate(time.Second), "timeout", timeoutErr.Timeout, "size_bytes", p.size)
	} else if p.stuckCount > 0 {
		// Inform done if we warned about the current document.
		slog.Info("symbol analysis for document is done", "file", p.name, "size_bytes", p.size, "symbols", len(entries))
	}

	// unset current document
	m.parsing[worker] = parsingDocument{}

	m.mu.Unlock()
}

func (m *monitor) Stop() {
	close(m.done)
}

func (m *monitor) run() {
	stuckTicker := time.NewTicker(monitorReportStuck / 2) // half due to sampling theorem (nyquist)
	statusTicker := time.NewTicker(monitorReportStatus)

	defer stuckTicker.Stop()
	defer statusTicker.Stop()

	for {
		select {
		case <-m.done:
			now := time.Now()
			m.mu.Lock()
			slog.Info("symbol analysis finished for shard", "duration", now.Sub(m.start).Truncate(time.Second), "symbols", m.totalSymbols, "size_bytes", m.totalSize)
			m.mu.Unlock()
			return

		case <-stuckTicker.C:
			now := time.Now()
			m.mu.Lock()
			for i := range m.parsing {
				p := &m.parsing[i]
				running := now.Sub(p.start).Truncate(time.Second)
				report := monitorReportStuck * (1 << p.stuckCount) // double the amount of time each time we report
				if p.name != "" && running >= report {
					p.stuckCount++
					slog.Warn("symbol analysis for document is still running", "file", p.name, "size_bytes", p.size, "duration", running)
				}
			}
			m.mu.Unlock()

		case <-statusTicker.C:
			now := time.Now()
			m.mu.Lock()
			slog.Debug("symbol analysis still running for shard", "duration", now.Sub(m.start).Truncate(time.Second), "symbols", m.totalSymbols, "size_bytes", m.totalSize)
			m.mu.Unlock()
		}
	}
}
