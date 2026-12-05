package index

import (
	"strings"

	"github.com/sourcegraph/zoekt"
)

// ReadLiveDocuments calls add with each document of a repository's shards
// that is not tombstoned, in shard and document order, and closes the files.
// Pass the shards with their ".meta" sidecars in place, so the tombstones
// newer delta shards recorded apply.
//
// Each document carries the content, symbols, language, category, branches
// and sub-repository path the shard stores, so a Builder with the same
// options writes it into new shards without the repository and without
// running ctags: its symbols are set, if empty, so ctags skips it. A document
// skipped at indexing comes back with its skip reason and no content. This
// lets a delta-indexed repository compact its shards: rewrite them, or merge
// its delta shards, without indexing it again.
func ReadLiveDocuments(files []IndexFile, add func(Document) error) error {
	var ds []*indexData
	defer func() {
		for _, d := range ds {
			d.Close()
		}
	}()
	for i, f := range files {
		s, err := NewSearcher(f)
		if err != nil {
			for _, f := range files[i:] {
				f.Close()
			}
			return err
		}
		ds = append(ds, s.(*indexData))
	}
	for _, d := range ds {
		for docID := range d.numDocs() {
			repoID := int(d.repos[docID])
			if d.repoMetaData[repoID].Tombstone || d.isDocTombstoned(docID) {
				continue
			}
			doc, err := d.liveDocument(repoID, docID)
			if err != nil {
				return err
			}
			if err := add(doc); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *indexData) liveDocument(repoID int, docID uint32) (Document, error) {
	doc := Document{
		Name:              string(d.fileName(docID)),
		SubRepositoryPath: d.subRepoPaths[repoID][d.subRepos[docID]],
		Language:          d.languageMap[d.getLanguage(docID)],
		Category:          d.getCategory(docID),
	}
	mask := d.fileBranchMasks[docID]
	for id := uint64(1); mask != 0; id, mask = id<<1, mask>>1 {
		if mask&1 != 0 {
			doc.Branches = append(doc.Branches, d.branchNames[repoID][uint(id)])
		}
	}

	content, err := d.readContents(docID)
	if err != nil {
		return doc, err
	}
	// A skipped document stores why instead of its content.
	if explanation, ok := strings.CutPrefix(string(content), notIndexedMarker); ok {
		for _, r := range []SkipReason{SkipReasonTooLarge, SkipReasonTooSmall, SkipReasonBinary, SkipReasonTooManyTrigrams} {
			if explanation == r.explanation() {
				doc.SkipReason = r
				return doc, nil
			}
		}
	}
	// The content outlives the shard's memory map, which closes when
	// ReadLiveDocuments returns, while a Builder still buffers it.
	doc.Content = append([]byte(nil), content...)
	secs, _, err := d.readDocSections(docID, nil)
	if err != nil {
		return doc, err
	}
	doc.Symbols = append(make([]DocumentSection, 0, len(secs)), secs...)
	doc.SymbolsMetaData = make([]*zoekt.Symbol, len(secs))
	for i := range secs {
		doc.SymbolsMetaData[i] = d.symbols.data(d.fileEndSymbol[docID] + uint32(i))
	}
	return doc, nil
}
