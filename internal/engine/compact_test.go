package engine

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newCompactEngine() *SearchEngine {
	return NewSearchEngine([]string{"title"}, nil, map[string]bool{"cat": true}, 100)
}

type hit struct {
	ID    string
	Score int
}

// searchHits returns hits sorted by id so results compare independently of
// tie order.
func searchHits(t *testing.T, se *SearchEngine, q string, filters map[string][]interface{}) []hit {
	t.Helper()
	res, err := se.Search(context.Background(), q, filters)
	if err != nil {
		t.Fatal(err)
	}
	out := []hit{}
	if res != nil {
		for _, d := range res.Docs {
			out = append(out, hit{d.ID, d.Score})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func searchIDs(t *testing.T, se *SearchEngine, q string, filters map[string][]interface{}) []string {
	t.Helper()
	ids := []string{}
	for _, h := range searchHits(t, se, q, filters) {
		ids = append(ids, h.ID)
	}
	return ids
}

func mustUpsert(t *testing.T, se *SearchEngine, doc map[string]interface{}) {
	t.Helper()
	if err := se.AddOrUpdateDocument(doc); err != nil {
		t.Fatal(err)
	}
}

func setCompactHook(t *testing.T, fn func()) {
	t.Helper()
	compactBeforeSwap = fn
	t.Cleanup(func() { compactBeforeSwap = nil })
}

func TestCompact_NothingRetiredIsNoop(t *testing.T) {
	se := newCompactEngine()
	se.Index([]map[string]interface{}{
		{"id": "1", "title": "red apple", "cat": "fruit"},
		{"id": "2", "title": "green pear", "cat": "fruit"},
	})
	dataMapBefore := reflect.ValueOf(se.DataMap).Pointer()

	stats := se.Compact()

	if stats != (CompactStats{ActiveDocuments: 2, RemovedVersions: 0}) {
		t.Fatalf("stats = %+v", stats)
	}
	if reflect.ValueOf(se.DataMap).Pointer() != dataMapBefore {
		t.Fatal("no-op compact must not rebuild the index")
	}
}

func TestCompact_EmptyIndex(t *testing.T) {
	se := newCompactEngine()
	if stats := se.Compact(); stats != (CompactStats{}) {
		t.Fatalf("stats = %+v", stats)
	}
	if got := searchIDs(t, se, "anything", nil); len(got) != 0 {
		t.Fatalf("empty index returned %v", got)
	}
}

func TestCompact_DropsDeletedAndSupersededVersions(t *testing.T) {
	se := newCompactEngine()
	se.Index([]map[string]interface{}{
		{"id": "1", "title": "red apple", "cat": "fruit"},
		{"id": "2", "title": "green apple", "cat": "fruit"},
		{"id": "3", "title": "red car", "cat": "vehicle"},
		{"id": "4", "title": "blue car", "cat": "vehicle"},
		{"id": "5", "title": "red bus", "cat": "vehicle"},
	})
	mustUpsert(t, se, map[string]interface{}{"id": "2", "title": "green apple tart", "cat": "fruit"})
	mustUpsert(t, se, map[string]interface{}{"id": "2", "title": "green apple pie", "cat": "fruit"})
	se.DeleteDocument("4")

	queries := []struct {
		q string
		f map[string][]interface{}
	}{
		{"red", nil}, {"apple", nil}, {"car", nil}, {"pie", nil}, {"tart", nil},
		{"red car", nil}, {"green apple", nil},
		{"red", map[string][]interface{}{"cat": {"vehicle"}}},
		{"apple", map[string][]interface{}{"cat": {"fruit"}}},
	}
	before := make([][]hit, len(queries))
	for i, q := range queries {
		before[i] = searchHits(t, se, q.q, q.f)
	}

	stats := se.Compact()

	if stats != (CompactStats{ActiveDocuments: 4, RemovedVersions: 3}) {
		t.Fatalf("stats = %+v, want 4 active / 3 removed", stats)
	}
	st := se.Stats()
	if st.RetiredVersions != 0 || st.ActiveDocuments != 4 || st.StoredDocuments != 4 {
		t.Fatalf("Stats after compact = %+v", st)
	}
	for i, q := range queries {
		if after := searchHits(t, se, q.q, q.f); !reflect.DeepEqual(after, before[i]) {
			t.Errorf("%q %v: after compact %v, before %v", q.q, q.f, after, before[i])
		}
	}

	// Internal IDs are dense and every mapping is consistent.
	if se.nextInternalID != 5 {
		t.Fatalf("nextInternalID = %d, want 5", se.nextInternalID)
	}
	for ext, id := range se.ExternalToInternal {
		if se.InternalToExternal[id] != ext || se.Documents[id] == nil || id < 1 || id > 4 {
			t.Fatalf("inconsistent mapping %q -> %d", ext, id)
		}
	}
	// Every posting points at a live doc.
	for term, postings := range se.DataMap {
		for id := range postings {
			if se.Documents[id] == nil {
				t.Fatalf("term %q keeps posting for dead id %d", term, id)
			}
		}
	}
	// Old internal order is preserved.
	ids := []string{}
	for _, d := range se.ExportDocuments() {
		ids = append(ids, d["id"].(string))
	}
	if !reflect.DeepEqual(ids, []string{"1", "3", "5", "2"}) {
		t.Fatalf("export order = %v, want [1 3 5 2]", ids)
	}
}

func TestCompact_RemovesDeadTerms(t *testing.T) {
	se := newCompactEngine()
	se.Index([]map[string]interface{}{
		{"id": "1", "title": "zebra stripes", "cat": "animal"},
		{"id": "2", "title": "lonely walrus", "cat": "arctic"},
	})
	mustUpsert(t, se, map[string]interface{}{"id": "1", "title": "horse stripes", "cat": "animal"})
	se.DeleteDocument("2")

	assertNoDeadTerms(t, se) // updates and deletes drop them right away
	se.Compact()
	assertNoDeadTerms(t, se)
	if bits := se.FilterBits["cat:arctic"]; len(bits) != 0 {
		t.Errorf("filter bits for deleted-only value still present: %v", bits)
	}
}

func assertNoDeadTerms(t *testing.T, se *SearchEngine) {
	t.Helper()
	for _, dead := range []string{"zebra", "lonely", "walrus"} {
		if _, ok := se.DataMap[dead]; ok {
			t.Errorf("DataMap still has %q", dead)
		}
		if _, ok := se.termSet.Load().Load(dead); ok {
			t.Errorf("termSet still has %q", dead)
		}
		for pfx, terms := range se.Prefix {
			for _, term := range terms {
				if term == dead {
					t.Errorf("Prefix[%q] still has %q", pfx, dead)
				}
			}
		}
	}
	if got := se.Symspell.FuzzySearch("zebr", 0); len(got) != 0 {
		t.Errorf("SymSpell still suggests %v for zebr", got)
	}
	if got := searchIDs(t, se, "zeb", nil); len(got) != 0 {
		t.Errorf("prefix of dead term still matches %v", got)
	}
	if got := searchIDs(t, se, "horse", nil); !reflect.DeepEqual(got, []string{"1"}) {
		t.Errorf("live term: ids = %v", got)
	}
}

// Updates erase old postings, so a term's frequency counts live documents only.
func TestUpdate_KeepsFrequencyRanking(t *testing.T) {
	old := SingleTermMaxPrefixTokens
	SingleTermMaxPrefixTokens = 1
	t.Cleanup(func() { SingleTermMaxPrefixTokens = old })

	se := newCompactEngine()
	se.Index([]map[string]interface{}{
		{"id": "a", "title": "apple"},
		{"id": "p1", "title": "apricot"},
		{"id": "p2", "title": "apricot"},
		{"id": "p3", "title": "apricot"},
	})
	for i := 0; i < 5; i++ {
		mustUpsert(t, se, map[string]interface{}{"id": "a", "title": fmt.Sprintf("apple v%d", i)})
	}

	want := []string{"p1", "p2", "p3"}
	if got := searchIDs(t, se, "ap", nil); !reflect.DeepEqual(got, want) {
		t.Fatalf("before compact: ids = %v, want %v", got, want)
	}
	se.Compact()
	if got := searchIDs(t, se, "ap", nil); !reflect.DeepEqual(got, want) {
		t.Fatalf("after compact: ids = %v, want %v", got, want)
	}
}

func TestCompact_FilterBitsAfterCategoryChange(t *testing.T) {
	se := newCompactEngine()
	se.Index([]map[string]interface{}{{"id": "1", "title": "shirt", "cat": "summer"}})
	mustUpsert(t, se, map[string]interface{}{"id": "1", "title": "shirt", "cat": "winter"})

	summer := map[string][]interface{}{"cat": {"summer"}}
	winter := map[string][]interface{}{"cat": {"winter"}}
	if got := searchIDs(t, se, "shirt", summer); len(got) != 0 {
		t.Fatalf("stale category matched before compact: %v", got)
	}
	se.Compact()
	if bits := se.FilterBits["cat:summer"]; len(bits) != 0 {
		t.Fatalf("stale filter bits survive compact: %v", bits)
	}
	if got := searchIDs(t, se, "shirt", summer); len(got) != 0 {
		t.Fatalf("stale category matched after compact: %v", got)
	}
	if got := searchIDs(t, se, "shirt", winter); !reflect.DeepEqual(got, []string{"1"}) {
		t.Fatalf("current category: ids = %v", got)
	}
}

func TestCompact_AllDocumentsDeleted(t *testing.T) {
	se := newCompactEngine()
	se.Index([]map[string]interface{}{{"id": "1", "title": "alpha"}, {"id": "2", "title": "beta"}})
	se.DeleteDocument("1")
	se.DeleteDocument("2")

	if stats := se.Compact(); stats != (CompactStats{ActiveDocuments: 0, RemovedVersions: 2}) {
		t.Fatalf("stats = %+v", stats)
	}
	if len(se.DataMap) != 0 || len(se.Prefix) != 0 || len(se.Symspell.DeleteMap) != 0 || len(se.FilterBits) != 0 {
		t.Fatalf("structures not empty: data=%d prefix=%d fuzzy=%d bits=%d",
			len(se.DataMap), len(se.Prefix), len(se.Symspell.DeleteMap), len(se.FilterBits))
	}
	if se.nextInternalID != 1 {
		t.Fatalf("nextInternalID = %d, want 1", se.nextInternalID)
	}
	if got := searchIDs(t, se, "alpha", nil); len(got) != 0 {
		t.Fatalf("deleted doc found: %v", got)
	}
}

func TestCompact_WritesAfterCompactAndIdempotent(t *testing.T) {
	se := newCompactEngine()
	se.Index([]map[string]interface{}{{"id": "1", "title": "one"}, {"id": "2", "title": "two"}})
	se.DeleteDocument("1")
	se.Compact()

	mustUpsert(t, se, map[string]interface{}{"id": "3", "title": "three"})
	mustUpsert(t, se, map[string]interface{}{"id": "2", "title": "two updated"})
	if se.nextInternalID != 4 { // 2 got id 1 at compact; then 3 -> 2, new 2 -> 3
		t.Fatalf("nextInternalID = %d, want 4", se.nextInternalID)
	}
	if got := searchIDs(t, se, "updated", nil); !reflect.DeepEqual(got, []string{"2"}) {
		t.Fatalf("updated doc: %v", got)
	}
	if got := searchIDs(t, se, "three", nil); !reflect.DeepEqual(got, []string{"3"}) {
		t.Fatalf("new doc: %v", got)
	}

	first := se.Compact()
	second := se.Compact()
	if first.RemovedVersions != 1 || second.RemovedVersions != 0 || second.ActiveDocuments != 2 {
		t.Fatalf("first = %+v, second = %+v", first, second)
	}
}

// The hook freezes Compact right before its swap: searches must finish while
// it is frozen, writes must wait, and the writes must land afterwards.
func TestCompact_WritesWaitSearchesContinue(t *testing.T) {
	se := newCompactEngine()
	docs := make([]map[string]interface{}, 0, 200)
	for i := 0; i < 200; i++ {
		docs = append(docs, map[string]interface{}{"id": fmt.Sprint(i), "title": fmt.Sprintf("item number%d", i), "cat": "base"})
	}
	se.Index(docs)
	for i := 0; i < 50; i++ {
		se.DeleteDocument(fmt.Sprint(i))
	}

	frozen, release := make(chan struct{}), make(chan struct{})
	setCompactHook(t, func() {
		close(frozen)
		<-release
	})

	compactDone := make(chan CompactStats)
	go func() { compactDone <- se.Compact() }()
	<-frozen

	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		_ = se.AddOrUpdateDocument(map[string]interface{}{"id": "new", "title": "brand fresh", "cat": "late"})
		se.DeleteDocument("100")
	}()

	// Searches complete while Compact is frozen.
	for i := 0; i < 100; i++ {
		done := make(chan []string)
		go func() { done <- searchIDs(t, se, "item", nil) }()
		select {
		case ids := <-done:
			if len(ids) != 100 { // resultSize; 150 live docs match
				t.Fatalf("search during compact returned %d docs", len(ids))
			}
		case <-time.After(2 * time.Second):
			t.Fatal("search blocked while compact was running")
		}
	}

	select {
	case <-writeDone:
		t.Fatal("write finished while compact was running")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	if stats := <-compactDone; stats != (CompactStats{ActiveDocuments: 150, RemovedVersions: 50}) {
		t.Fatalf("stats = %+v", stats)
	}
	select {
	case <-writeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("write never finished after compact")
	}

	if got := searchIDs(t, se, "fresh", nil); !reflect.DeepEqual(got, []string{"new"}) {
		t.Fatalf("write made during compact lost: %v", got)
	}
	// The term is gone, so the query may return fuzzy neighbours, never doc 100.
	if got := searchIDs(t, se, "number100", nil); slices.Contains(got, "100") {
		t.Fatalf("delete made during compact lost: %v", got)
	}
	if st := se.Stats(); st.ActiveDocuments != 150 || st.RetiredVersions != 1 {
		t.Fatalf("Stats = %+v, want 150 active, 1 retired (the late delete)", st)
	}
}

// Stress under -race: searchers, writers and repeated compactions run together;
// the final state must equal a model of the writes.
func TestCompact_ConcurrentStress(t *testing.T) {
	se := newCompactEngine()
	const writers, keysPerWriter, rounds = 4, 50, 60

	var mu sync.Mutex
	model := map[string]string{} // id -> title, nil entry = deleted
	var seed []map[string]interface{}
	for w := 0; w < writers; w++ {
		for k := 0; k < keysPerWriter; k++ {
			id := fmt.Sprintf("w%d-%d", w, k)
			title := fmt.Sprintf("seed doc%send", id)
			seed = append(seed, map[string]interface{}{"id": id, "title": title, "cat": "a"})
			model[id] = title
		}
	}
	se.Index(seed)

	stop := make(chan struct{})
	var searches atomic.Int64
	var bg sync.WaitGroup
	for s := 0; s < 4; s++ {
		bg.Add(1)
		go func() {
			defer bg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := se.Search(context.Background(), "doc", nil); err != nil {
					t.Error(err)
					return
				}
				_, _ = se.Search(context.Background(), "seed do", map[string][]interface{}{"cat": {"a"}})
				searches.Add(1)
			}
		}()
	}
	bg.Add(1)
	go func() {
		defer bg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				se.Compact()
			}
		}
	}()

	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				id := fmt.Sprintf("w%d-%d", w, r%keysPerWriter)
				if r%3 == 2 {
					se.DeleteDocument(id)
					mu.Lock()
					delete(model, id)
					mu.Unlock()
					continue
				}
				title := fmt.Sprintf("round%d doc%send", r, id)
				_ = se.AddOrUpdateDocument(map[string]interface{}{"id": id, "title": title, "cat": "a"})
				mu.Lock()
				model[id] = title
				mu.Unlock()
			}
		}(w)
	}
	wg.Wait()
	close(stop)
	bg.Wait()
	se.Compact()

	if searches.Load() == 0 {
		t.Fatal("no searches ran")
	}
	got := map[string]string{}
	for _, d := range se.ExportDocuments() {
		got[d["id"].(string)] = d["title"].(string)
	}
	if !reflect.DeepEqual(got, model) {
		t.Fatalf("final docs differ from model: %d vs %d docs", len(got), len(model))
	}
	if st := se.Stats(); st.RetiredVersions != 0 || st.ActiveDocuments != len(model) {
		t.Fatalf("Stats = %+v", st)
	}
	for id, title := range model {
		token := Tokenize(title)[1] // "doc<id>end" is unique and no other token's prefix
		if ids := searchIDs(t, se, token, nil); !reflect.DeepEqual(ids, []string{id}) {
			t.Fatalf("%s: search %q = %v", id, token, ids)
		}
	}
}
