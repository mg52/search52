// Package engine implements a lightweight, in-memory search engine
// built on an inverted index with prefix map and fuzzy (SymSpell) matching.
// It is concurrency-safe for reads/writes via an internal RWMutex. All state
// lives in memory only.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/mg52/search52/internal/symspell"
)

type ReturnedDocument struct {
	ID    string                 `json:"id"`
	Data  map[string]interface{} `json:"data"`
	Score int                    `json:"score"`
}

type SearchResult struct {
	Docs []ReturnedDocument `json:"docs"`
}

// ValueString formats an id or filter value. Numbers are printed without exponent,
// so 1000000 stays "1000000" instead of "%v"'s "1e+06". Integer json.Numbers keep
// every digit: a float64 would merge ids above 2^53.
func ValueString(v interface{}) string {
	switch n := v.(type) {
	case json.Number:
		if strings.ContainsAny(n.String(), ".eE") {
			if f, err := n.Float64(); err == nil {
				return ValueString(f)
			}
		}
		return n.String()
	case float64:
		return strconv.FormatFloat(n, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(n), 'f', -1, 32)
	}
	return fmt.Sprintf("%v", v)
}

var ErrSearchCanceled = errors.New("search canceled")

type IndexStats struct {
	ActiveDocuments int
	StoredDocuments int
	RetiredVersions int // versions replaced or deleted since the last Compact
	IndexFields     []string
	FieldWeights    map[string]int
	Filters         map[string]bool
	ResultSize      int
}

type termCandidate struct {
	term  string
	boost int // 1 normal, ExactmatchBoost for exact
}

type postingCandidate struct {
	m     map[uint32]int
	boost int
}

// SearchEngine maintains an inverted index plus auxiliary structures for
// prefix and fuzzy lookup. It is safe for concurrent use.
type SearchEngine struct {
	DataMap map[string]map[uint32]int // term -> internalDocID -> postings

	// ID mapping: updates create a NEW internalDocID and delete the previous one
	ExternalToInternal map[string]uint32 // externalDocID -> current internalDocID
	InternalToExternal map[uint32]string // internalDocID -> externalDocID
	nextInternalID     uint32

	Documents    map[uint32]map[string]interface{} // internalDocID -> doc fields
	FilterBits   map[string][]uint64               // "field:value" -> bitset of internalDocIDs
	Prefix       map[string][]string               // prefix -> matching terms (capped at MaxPrefixTerms)
	Symspell     *symspell.SymSpell
	IndexFields  []string
	FieldWeights map[string]int
	Filters      map[string]bool
	ResultSize   int

	// termSet is a lock-free set of all indexed terms, used for O(1) existence
	// checks in the search path without touching se.mu.
	termSet atomic.Pointer[sync.Map]

	mu sync.RWMutex

	// writeMu serializes every mutation (upsert, delete, Compact). Searches never
	// take it, so a long Compact holds back writes but not reads.
	// Lock order: writeMu before mu.
	writeMu sync.Mutex
}

// NewSearchEngine constructs a new engine with per-index-field scoring weights.
// Missing or non-positive weights default to 1. Pass nil for fieldWeights to
// use uniform weights.
func NewSearchEngine(indexFields []string, fieldWeights map[string]int, filters map[string]bool, resultSize int) *SearchEngine {
	se := &SearchEngine{
		DataMap:            make(map[string]map[uint32]int),
		ExternalToInternal: make(map[string]uint32),
		InternalToExternal: make(map[uint32]string),
		nextInternalID:     1,
		Documents:          make(map[uint32]map[string]interface{}),
		IndexFields:        append([]string(nil), indexFields...),
		FieldWeights:       normalizeFieldWeights(indexFields, fieldWeights),
		Filters:            copyBoolMap(filters),
		Prefix:             make(map[string][]string),
		Symspell:           symspell.NewSymSpell(),
		FilterBits:         make(map[string][]uint64),
		ResultSize:         resultSize,
	}
	se.termSet.Store(new(sync.Map))
	return se
}

func (se *SearchEngine) Stats() IndexStats {
	se.mu.RLock()
	defer se.mu.RUnlock()

	return IndexStats{
		ActiveDocuments: len(se.ExternalToInternal),
		StoredDocuments: len(se.Documents),
		RetiredVersions: se.retiredIDsLocked(),
		IndexFields:     append([]string(nil), se.IndexFields...),
		FieldWeights:    copyIntMap(se.FieldWeights),
		Filters:         copyBoolMap(se.Filters),
		ResultSize:      se.ResultSize,
	}
}

// retiredIDsLocked counts internal IDs that no longer belong to a document.
// Caller must hold se.mu.RLock or se.writeMu.
func (se *SearchEngine) retiredIDsLocked() int {
	return int(se.nextInternalID) - 1 - len(se.Documents)
}

func (se *SearchEngine) FilterFields() map[string]bool {
	se.mu.RLock()
	defer se.mu.RUnlock()

	return copyBoolMap(se.Filters)
}

func (se *SearchEngine) StoredDocumentCount() int {
	se.mu.RLock()
	defer se.mu.RUnlock()

	return len(se.Documents)
}

// ExportDocuments returns the active documents in insertion order. Stored doc
// maps are never mutated after insert, so only references are copied under the
// read lock; callers can serialize the result without blocking searches or writes.
func (se *SearchEngine) ExportDocuments() []map[string]interface{} {
	type entry struct {
		id  uint32
		doc map[string]interface{}
	}
	se.mu.RLock()
	entries := make([]entry, 0, len(se.Documents))
	for id, doc := range se.Documents {
		entries = append(entries, entry{id, doc})
	}
	se.mu.RUnlock()

	sort.Slice(entries, func(i, j int) bool { return entries[i].id < entries[j].id })
	out := make([]map[string]interface{}, len(entries))
	for i, e := range entries {
		out[i] = e.doc
	}
	return out
}

// -------------------- Indexing --------------------

// Index upserts docs one by one. Docs without a valid id are skipped. Returns
// how many docs were indexed. Each doc is stored and indexed under one lock, so
// duplicate ids in a batch (or a concurrent upsert) can never attach one
// version's terms to another version.
func (se *SearchEngine) Index(docs []map[string]interface{}) int {
	start := time.Now()
	added := 0
	for i, doc := range docs {
		if i%100_000 == 0 {
			slog.Info("Index", "doc", i)
		}
		if se.AddOrUpdateDocument(doc) == nil {
			added++
		}
	}
	slog.Info("Index done", "added", added, "duration", time.Since(start))
	return added
}

// topByFreqLocked returns up to n of words, most frequent term first (ties
// alphabetical). It sorts a copy, so stored Prefix buckets are never reordered.
// Caller must hold se.mu.RLock.
func (se *SearchEngine) topByFreqLocked(words []string, n int) []string {
	out := append([]string(nil), words...)
	sort.Slice(out, func(i, j int) bool {
		fi, fj := len(se.DataMap[out[i]]), len(se.DataMap[out[j]])
		if fi != fj {
			return fi > fj
		}
		return out[i] < out[j]
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// indexTokenLocked adds term -> id to DataMap, Symspell, and Prefix map.
// Caller must hold se.mu.Lock().
func (se *SearchEngine) indexTokenLocked(term string, id uint32, score int) {
	docMap, termExists := se.DataMap[term]
	if !termExists {
		se.termSet.Load().Store(term, struct{}{})
		if utf8.RuneCountInString(term) >= 4 {
			se.Symspell.AddWord(term)
		}
		for i := range term {
			if i == 0 {
				continue
			}
			pfx := term[:i]
			if len(se.Prefix[pfx]) < MaxPrefixTerms {
				se.Prefix[pfx] = append(se.Prefix[pfx], term)
			}
		}
		docMap = make(map[uint32]int)
		se.DataMap[term] = docMap
	}
	docMap[id] += score
}

// oldVersion returns the stored version of extID and its terms, so the caller can
// tokenize before taking se.mu. Caller must hold se.writeMu.
func (se *SearchEngine) oldVersion(extID string) (id uint32, terms map[string]int, ok bool) {
	id, ok = se.ExternalToInternal[extID]
	if ok {
		terms = weightedTokenScores(se.Documents[id], se.IndexFields, se.FieldWeights)
	}
	return id, terms, ok
}

// removeVersionLocked erases a document version from every index structure.
// terms must be the version's own terms. Caller must hold se.mu.Lock().
func (se *SearchEngine) removeVersionLocked(id uint32, terms map[string]int) {
	for term := range terms {
		docMap := se.DataMap[term]
		delete(docMap, id)
		if len(docMap) == 0 {
			se.removeTermLocked(term)
		}
	}
	for field := range se.Filters {
		for _, key := range filterKeys(field, se.Documents[id][field]) {
			filterBitClear(se.FilterBits[key], id)
		}
	}
	delete(se.Documents, id)
	delete(se.InternalToExternal, id)
}

// removeTermLocked drops a term no document uses any more; it undoes the new-term
// branch of indexTokenLocked. Caller must hold se.mu.Lock().
func (se *SearchEngine) removeTermLocked(term string) {
	delete(se.DataMap, term)
	se.termSet.Load().Delete(term)
	if utf8.RuneCountInString(term) >= 4 {
		se.Symspell.DeleteWord(term)
	}
	for i := range term {
		if i == 0 {
			continue
		}
		pfx := term[:i]
		words := se.Prefix[pfx]
		at := slices.Index(words, term)
		if at < 0 {
			continue // the bucket was full when the term was added
		}
		if len(words) == 1 {
			delete(se.Prefix, pfx)
		} else {
			se.Prefix[pfx] = slices.Delete(words, at, at+1)
		}
	}
}

func (se *SearchEngine) setFilterBitsLocked(doc map[string]interface{}, internalID uint32, filters map[string]bool) {
	for field := range filters {
		value, exists := doc[field]
		if !exists {
			continue
		}
		for _, key := range filterKeys(field, value) {
			se.FilterBits[key] = filterBitSet(se.FilterBits[key], internalID)
		}
	}
}

func filterKeys(field string, value interface{}) []string {
	switch v := value.(type) {
	case int, int8, int16, int32, int64, float32, float64, bool, json.Number:
		return []string{field + ":" + ValueString(v)}
	case string:
		if v == "" {
			return nil
		}
		return []string{fmt.Sprintf("%s:%s", field, v)}
	case []string:
		keys := make([]string, 0, len(v))
		for _, item := range v {
			if item != "" {
				keys = append(keys, fmt.Sprintf("%s:%s", field, item))
			}
		}
		return keys
	case []interface{}:
		keys := make([]string, 0, len(v))
		for _, item := range v {
			keys = append(keys, filterKeys(field, item)...)
		}
		return keys
	default:
		return nil
	}
}

// -------------------- Search --------------------

// SingleTermSearchLoop returns the top-k documents matching the candidate terms,
// ranked by boosted score. If filters is non-empty, only passing docs are
// considered. Holds RLock for the whole function.
func (se *SearchEngine) SingleTermSearchLoop(
	ctx context.Context,
	candidates []termCandidate,
	filters map[string][]interface{},
) ([]ReturnedDocument, error) {
	if len(candidates) == 0 {
		return nil, nil
	}

	se.mu.RLock()
	defer se.mu.RUnlock()

	if err := ctx.Err(); err != nil {
		return nil, ErrSearchCanceled
	}

	var allowed []uint64
	if len(filters) > 0 {
		allowed = se.ApplyFilterLocked(filters)
		if allowed == nil {
			return nil, nil
		}
	}

	k := se.ResultSize
	if k <= 0 {
		return nil, nil
	}

	dataMap := se.DataMap

	postings := make([]postingCandidate, 0, len(candidates))

	for _, cand := range candidates {
		m := dataMap[cand.term]
		if len(m) == 0 {
			continue
		}

		postings = append(postings, postingCandidate{
			m:     m,
			boost: cand.boost,
		})
	}

	if len(postings) == 0 {
		return nil, nil
	}

	h := make([]internalHit, 0, k)

	var visited *visitedBits
	if len(postings) > 1 {
		visited = getVisited(se.nextInternalID)
		defer putVisited(visited)
	}

	extMap := se.InternalToExternal

	scanned := 0

	for _, posting := range postings {
		for id, score := range posting.m {
			scanned++
			if scanned%1024 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, ErrSearchCanceled
				}
			}

			if visited != nil && visited.markSeen(id) {
				continue
			}

			if allowed != nil && !filterBitTest(allowed, id) {
				continue
			}

			boostedScore := score * posting.boost

			if len(h) < k {
				h = heapPushHit(h, internalHit{
					id:    id,
					score: boostedScore,
				})

				if SingleTermSkipWholeScan && len(h) >= k {
					goto BreakLoop
				}
			} else if h[0].score < boostedScore {
				heapReplaceTop(h, internalHit{
					id:    id,
					score: boostedScore,
				})
			}
		}
	}

BreakLoop:
	n := len(h)
	if n == 0 {
		return nil, nil
	}

	docs := se.Documents
	out := make([]ReturnedDocument, n)

	for i := n - 1; i >= 0; i-- {
		hit := h[0]

		if i > 0 {
			h[0] = h[i]
			siftDownHit(h, 0, i)
		}

		out[i] = ReturnedDocument{
			ID:    extMap[hit.id],
			Data:  docs[hit.id],
			Score: hit.score,
		}
	}

	return out, nil
}

// MultiTermSearchLoop returns the top-k matching documents for a multi-term
// query expressed as boosted groups of synonyms. Semantics: AND across groups,
// OR within a group. If filters is non-empty, only documents passing the filter
// are considered. RLock is held for the whole function.
func (se *SearchEngine) MultiTermSearchLoop(
	ctx context.Context,
	termArrList [][]termCandidate,
	filters map[string][]interface{},
) ([]ReturnedDocument, error) {
	if len(termArrList) == 0 {
		return nil, nil
	}

	se.mu.RLock()
	defer se.mu.RUnlock()

	if err := ctx.Err(); err != nil {
		return nil, ErrSearchCanceled
	}

	var allowed []uint64
	if len(filters) > 0 {
		allowed = se.ApplyFilterLocked(filters)
		if allowed == nil {
			return nil, nil
		}
	}

	k := se.ResultSize
	if k <= 0 {
		return nil, nil
	}

	dataMap := se.DataMap

	groups := make([][]postingCandidate, len(termArrList))
	groupSizes := make([]int, len(termArrList))

	for i, terms := range termArrList {
		if len(terms) == 0 {
			return nil, nil
		}

		group := make([]postingCandidate, 0, len(terms))
		sizeSum := 0

		for _, cand := range terms {
			if m := dataMap[cand.term]; m != nil {
				group = append(group, postingCandidate{
					m:     m,
					boost: cand.boost,
				})
				sizeSum += len(m)
			}
		}

		if len(group) == 0 {
			return nil, nil
		}

		groups[i] = group
		groupSizes[i] = sizeSum
	}

	anchorIdx := 0
	anchorSize := groupSizes[0]
	for i := 1; i < len(groupSizes); i++ {
		if groupSizes[i] < anchorSize {
			anchorSize = groupSizes[i]
			anchorIdx = i
		}
	}

	anchorGroup := groups[anchorIdx]

	var visited *visitedBits
	if len(anchorGroup) > 1 {
		visited = getVisited(se.nextInternalID)
		defer putVisited(visited)
	}

	h := make([]internalHit, 0, k)

	extMap := se.InternalToExternal

	scanned := 0

	for _, anchor := range anchorGroup {
		for internalID, score := range anchor.m {
			scanned++
			if scanned%1024 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, ErrSearchCanceled
				}
			}

			if visited != nil && visited.markSeen(internalID) {
				continue
			}

			if allowed != nil && !filterBitTest(allowed, internalID) {
				continue
			}

			total := score * anchor.boost
			valid := true

			for gi, group := range groups {
				if gi == anchorIdx {
					continue
				}

				found := false

				for _, cand := range group {
					if s, ok := cand.m[internalID]; ok {
						total += s * cand.boost
						found = true
						break
					}
				}

				if !found {
					valid = false
					break
				}
			}

			if !valid {
				continue
			}

			if len(h) < k {
				h = heapPushHit(h, internalHit{id: internalID, score: total})
				if MultiTermSkipWholeScan && len(h) >= k {
					goto BreakLoop
				}
			} else if h[0].score < total {
				heapReplaceTop(h, internalHit{id: internalID, score: total})
			}
		}
	}

BreakLoop:
	n := len(h)
	if n == 0 {
		return nil, nil
	}

	docs := se.Documents
	out := make([]ReturnedDocument, n)

	for i := n - 1; i >= 0; i-- {
		hit := h[0]
		if i > 0 {
			h[0] = h[i]
			siftDownHit(h, 0, i)
		}

		out[i] = ReturnedDocument{
			ID:    extMap[hit.id],
			Data:  docs[hit.id],
			Score: hit.score,
		}
	}

	return out, nil
}

// ApplyFilterLocked resolves filters to a bitset. Caller must hold se.mu.RLock
// while the returned slice is used. A single field+value returns a direct
// reference into se.FilterBits (no alloc); OR/AND cases allocate.
func (se *SearchEngine) ApplyFilterLocked(filters map[string][]interface{}) []uint64 {
	var result []uint64
	first := true

	for field, values := range filters {
		var fieldBits []uint64

		if len(values) == 1 {
			// Fast path: direct reference, no copy.
			key := field + ":" + ValueString(values[0])
			fieldBits = se.FilterBits[key]
		} else {
			// Multi-value OR: must build a union (allocates once).
			for _, v := range values {
				key := field + ":" + ValueString(v)
				bits := se.FilterBits[key]
				if len(bits) == 0 {
					continue
				}
				if fieldBits == nil {
					fieldBits = append([]uint64(nil), bits...)
				} else {
					fieldBits = filterBitOr(fieldBits, bits)
				}
			}
		}

		if len(fieldBits) == 0 {
			return nil
		}

		if first {
			result = fieldBits
			first = false
		} else {
			result = filterBitAnd(result, fieldBits)
			hasAny := false
			for _, w := range result {
				if w != 0 {
					hasAny = true
					break
				}
			}
			if !hasAny {
				return nil
			}
		}
	}

	return result
}

// Search executes a query (single or multi-term), selecting between exact/prefix/fuzzy strategies.
func (se *SearchEngine) Search(ctx context.Context, query string, filters map[string][]interface{}) (*SearchResult, error) {
	queryTokens := Tokenize(query)
	if len(queryTokens) == 0 {
		return nil, nil
	} else if len(queryTokens) == 1 {
		return se.SingleTermSearch(ctx, queryTokens, filters)
	} else {
		return se.MultiTermSearch(ctx, queryTokens, filters)
	}
}

func (se *SearchEngine) SingleTermSearch(
	ctx context.Context,
	queryTokens []string,
	filters map[string][]interface{},
) (*SearchResult, error) {
	if len(queryTokens) == 0 {
		return &SearchResult{}, nil
	}

	query := queryTokens[0]

	maxPrefixTokens := SingleTermMaxPrefixTokens
	maxFuzzyTokens := SingleTermMaxFuzzyTokens

	candidates := make([]termCandidate, 0, 1+maxPrefixTokens+maxFuzzyTokens)

	_, exactExists := se.termSet.Load().Load(query)

	se.mu.RLock()

	prefixTokens := se.topByFreqLocked(se.Prefix[query], maxPrefixTokens)

	var fuzzyWords []string
	if len(prefixTokens) == 0 && !exactExists {
		fuzzyWords = se.topByFreqLocked(se.Symspell.FuzzySearch(query, MaxFuzzyTerms), maxFuzzyTokens)
	}

	se.mu.RUnlock()

	seen := make(map[string]struct{}, 1+len(prefixTokens)+len(fuzzyWords))

	if exactExists {
		candidates = append(candidates, termCandidate{
			term:  query,
			boost: ExactMatchBoost,
		})
		seen[query] = struct{}{}
	}

	if len(prefixTokens) > 0 {
		for _, term := range prefixTokens {
			if _, ok := seen[term]; ok {
				continue
			}

			candidates = append(candidates, termCandidate{
				term:  term,
				boost: 1,
			})
			seen[term] = struct{}{}
		}
	} else if len(fuzzyWords) > 0 {
		for _, term := range fuzzyWords {
			if _, ok := seen[term]; ok {
				continue
			}

			candidates = append(candidates, termCandidate{
				term:  term,
				boost: 1,
			})
			seen[term] = struct{}{}
		}
	}

	docs, err := se.SingleTermSearchLoop(ctx, candidates, filters)
	if err != nil {
		return nil, err
	}

	// The top completions are picked before filtering, so a filter can empty them:
	// retry with the whole prefix bucket when the page is not full.
	if len(filters) > 0 && len(docs) < se.ResultSize && len(prefixTokens) == maxPrefixTokens {
		se.mu.RLock()
		all := se.topByFreqLocked(se.Prefix[query], MaxPrefixTerms)
		se.mu.RUnlock()

		for _, term := range all {
			if _, ok := seen[term]; !ok {
				candidates = append(candidates, termCandidate{term: term, boost: 1})
			}
		}

		docs, err = se.SingleTermSearchLoop(ctx, candidates, filters)
		if err != nil {
			return nil, err
		}
	}

	return &SearchResult{Docs: docs}, nil
}

func (se *SearchEngine) MultiTermSearch(
	ctx context.Context,
	queryTokens []string,
	filters map[string][]interface{},
) (*SearchResult, error) {
	if len(queryTokens) == 0 {
		return &SearchResult{}, nil
	}

	lastQueryIndex := len(queryTokens) - 1
	rawFirstTerms := queryTokens[:lastQueryIndex]
	rawLastTerm := queryTokens[lastQueryIndex]

	termArrList := make([][]termCandidate, len(queryTokens))

	_, lastExists := se.termSet.Load().Load(rawLastTerm)

	se.mu.RLock()

	lastTermGuessArr := se.topByFreqLocked(se.Prefix[rawLastTerm], MaxPrefixTerms)
	topN := min(len(lastTermGuessArr), MultiTermMaxPrefixTokens)
	lastTermGuessArr, restGuesses := lastTermGuessArr[:topN], lastTermGuessArr[topN:]
	if !lastExists && len(lastTermGuessArr) == 0 {
		// Fallback: a misspelled last word is neither a term nor a prefix.
		lastTermGuessArr = se.topByFreqLocked(se.Symspell.FuzzySearch(rawLastTerm, MaxFuzzyTerms), MaxFuzzyTerms)
	}

	for k, firstTerm := range rawFirstTerms {
		if _, ok := se.termSet.Load().Load(firstTerm); ok {
			termArrList[k] = append(termArrList[k], termCandidate{
				term:  firstTerm,
				boost: ExactMatchBoost,
			})
		}

		for _, fuzzy := range se.topByFreqLocked(se.Symspell.FuzzySearch(firstTerm, MaxFuzzyTerms), MaxFuzzyTerms) {
			// Avoid adding duplicate exact term as fuzzy result.
			if fuzzy == firstTerm {
				continue
			}

			termArrList[k] = append(termArrList[k], termCandidate{
				term:  fuzzy,
				boost: 1,
			})
		}
	}

	se.mu.RUnlock()

	if lastExists {
		termArrList[lastQueryIndex] = append(termArrList[lastQueryIndex], termCandidate{
			term:  rawLastTerm,
			boost: ExactMatchBoost,
		})
	}

	for _, guess := range lastTermGuessArr {
		if guess == rawLastTerm {
			continue
		}

		termArrList[lastQueryIndex] = append(termArrList[lastQueryIndex], termCandidate{
			term:  guess,
			boost: 1,
		})
	}

	docs, err := se.MultiTermSearchLoop(ctx, termArrList, filters)
	if err != nil {
		return nil, err
	}

	// The top completions are picked without looking at the other terms or filters,
	// so they may miss: retry with the whole prefix bucket when the page is not full.
	if len(restGuesses) > 0 && len(docs) < se.ResultSize {
		for _, guess := range restGuesses {
			termArrList[lastQueryIndex] = append(termArrList[lastQueryIndex], termCandidate{term: guess, boost: 1})
		}

		docs, err = se.MultiTermSearchLoop(ctx, termArrList, filters)
		if err != nil {
			return nil, err
		}
	}

	return &SearchResult{Docs: docs}, nil
}

// AddOrUpdateDocument inserts or updates a single document.
// Semantics:
//   - If extID is new: assign a new internal ID and index it.
//   - If extID exists: index the new version under a new internal ID and erase the old one,
//     under one lock, so a search sees exactly one of the two.
func (se *SearchEngine) AddOrUpdateDocument(doc map[string]interface{}) error {
	if doc == nil {
		return fmt.Errorf("doc is nil")
	}

	rawID, ok := doc["id"]
	if !ok || rawID == nil {
		return fmt.Errorf("doc missing id field")
	}
	extID := ValueString(rawID)
	if extID == "" || extID == "<nil>" {
		return fmt.Errorf("invalid id value")
	}

	// Resolve fields used for indexing/filtering.
	se.mu.RLock()
	indexFields := append([]string(nil), se.IndexFields...)
	fieldWeights := copyIntMap(se.FieldWeights)
	filters := se.Filters
	se.mu.RUnlock()

	// Tokenize without holding locks.
	localScores := weightedTokenScores(doc, indexFields, fieldWeights)

	// Assign new internal ID, store, and index under a single lock.
	se.writeMu.Lock()
	defer se.writeMu.Unlock()
	oldInternal, oldTerms, exists := se.oldVersion(extID)
	se.mu.Lock()

	internal := se.nextInternalID
	se.nextInternalID++

	se.ExternalToInternal[extID] = internal
	se.InternalToExternal[internal] = extID

	se.Documents[internal] = make(map[string]interface{}, len(doc))
	for k, v := range doc {
		se.Documents[internal][k] = v
	}

	for token, score := range localScores {
		se.indexTokenLocked(token, internal, score)
	}

	se.setFilterBitsLocked(doc, internal, filters)

	// After the insert, so terms shared by both versions are not dropped and re-added.
	if exists {
		se.removeVersionLocked(oldInternal, oldTerms)
	}

	se.mu.Unlock()

	return nil
}

// DeleteDocument removes the document with the given external ID and all its
// index entries. It reports whether the document existed.
func (se *SearchEngine) DeleteDocument(externalID string) bool {
	if externalID == "" || externalID == "<nil>" {
		return false
	}

	se.writeMu.Lock()
	defer se.writeMu.Unlock()

	internal, terms, ok := se.oldVersion(externalID)
	if !ok {
		return false
	}

	se.mu.Lock()
	defer se.mu.Unlock()

	se.removeVersionLocked(internal, terms)
	delete(se.ExternalToInternal, externalID)

	return true
}
