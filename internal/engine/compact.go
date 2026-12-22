package engine

import (
	"runtime"
	"sort"
	"sync"
)

// CompactStats reports what a Compact call reclaimed.
type CompactStats struct {
	ActiveDocuments int // live docs, unchanged by Compact
	RemovedVersions int // versions replaced or deleted since the last Compact
}

// compactBatchSize bounds how many docs are tokenized ahead of insertion, so
// the parallel step never holds token maps for the whole index at once.
const compactBatchSize = 8192

// compactBeforeSwap is a test hook run after the rebuild, before the swap.
var compactBeforeSwap func()

// Compact rebuilds every derived structure from the live documents. Updates and
// deletes already erase old versions; the rebuild reclaims what they leave behind:
// map memory Go never shrinks, bitsets sized by retired internal IDs, and prefix
// buckets that were full when a term arrived. Internal IDs are reassigned densely
// in their old order; external IDs and stored docs are unchanged.
//
// Writes (upsert, delete) wait until Compact returns, so none are lost.
// Searches keep running on the old structures throughout; they only pause for
// the final pointer swap. Peak memory is roughly two copies of the index.
func (se *SearchEngine) Compact() CompactStats {
	se.writeMu.Lock()
	defer se.writeMu.Unlock()

	// With writeMu held nothing mutates the maps below, so after this snapshot
	// they can be read without se.mu while searches go on.
	se.mu.RLock()
	removed := se.retiredIDsLocked()
	ids := make([]uint32, 0, len(se.Documents))
	for id := range se.Documents {
		ids = append(ids, id)
	}
	docs, extOf := se.Documents, se.InternalToExternal
	fresh := NewSearchEngine(se.IndexFields, se.FieldWeights, se.Filters, se.ResultSize)
	se.mu.RUnlock()

	stats := CompactStats{ActiveDocuments: len(ids), RemovedVersions: removed}
	if removed == 0 {
		return stats
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	// fresh is private to this goroutine, so its *Locked helpers run without its lock.
	workers := runtime.GOMAXPROCS(0)
	scores := make([]map[string]int, compactBatchSize)
	for start := 0; start < len(ids); start += compactBatchSize {
		batch := ids[start:min(start+compactBatchSize, len(ids))]

		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				for i := w; i < len(batch); i += workers {
					scores[i] = weightedTokenScores(docs[batch[i]], fresh.IndexFields, fresh.FieldWeights)
				}
			}(w)
		}
		wg.Wait()

		for i, oldID := range batch {
			id := fresh.nextInternalID
			fresh.nextInternalID++
			ext := extOf[oldID]
			fresh.ExternalToInternal[ext] = id
			fresh.InternalToExternal[id] = ext
			fresh.Documents[id] = docs[oldID] // stored docs are immutable; share them
			for token, score := range scores[i] {
				fresh.indexTokenLocked(token, id, score)
			}
			fresh.setFilterBitsLocked(docs[oldID], id, fresh.Filters)
			scores[i] = nil
		}
	}

	if compactBeforeSwap != nil {
		compactBeforeSwap()
	}

	se.mu.Lock()
	se.DataMap = fresh.DataMap
	se.ExternalToInternal = fresh.ExternalToInternal
	se.InternalToExternal = fresh.InternalToExternal
	se.nextInternalID = fresh.nextInternalID
	se.Documents = fresh.Documents
	se.FilterBits = fresh.FilterBits
	se.Prefix = fresh.Prefix
	se.Symspell = fresh.Symspell
	se.termSet.Store(fresh.termSet.Load())
	se.mu.Unlock()

	return stats
}
