package engine

import (
	"context"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"testing"
)

// indexView is an engine's content keyed by external ID, so engines whose
// internal IDs differ can be compared.
type indexView struct {
	Postings map[string]map[string]int
	Bits     map[string][]string
	Prefix   map[string][]string
	Fuzzy    map[string][]string
	Terms    []string
}

func sortedLists(m map[string][]string) map[string][]string {
	out := map[string][]string{}
	for k, v := range m {
		out[k] = append([]string(nil), v...)
		sort.Strings(out[k])
	}
	return out
}

func viewOf(se *SearchEngine) indexView {
	v := indexView{
		Postings: map[string]map[string]int{},
		Bits:     map[string][]string{},
		Prefix:   sortedLists(se.Prefix),
		Fuzzy:    sortedLists(se.Symspell.DeleteMap),
	}
	for term, postings := range se.DataMap {
		v.Postings[term] = map[string]int{}
		for id, score := range postings {
			v.Postings[term][se.InternalToExternal[id]] = score
		}
	}
	for key, bits := range se.FilterBits {
		for id := uint32(0); id < se.nextInternalID; id++ {
			if filterBitTest(bits, id) {
				v.Bits[key] = append(v.Bits[key], se.InternalToExternal[id])
			}
		}
		sort.Strings(v.Bits[key])
	}
	for key, ids := range v.Bits {
		if len(ids) == 0 {
			delete(v.Bits, key) // a cleared bitset equals a missing one
		}
	}
	se.termSet.Load().Range(func(term, _ any) bool {
		v.Terms = append(v.Terms, term.(string))
		return true
	})
	sort.Strings(v.Terms)
	return v
}

// After random upserts and deletes the index must equal one built from the
// surviving documents alone.
func TestWrites_LeaveSameIndexAsRebuild(t *testing.T) {
	fields := []string{"title", "tags"}
	weights := map[string]int{"title": 3}
	filters := map[string]bool{"cat": true, "year": true}
	words := []string{"apple", "apply", "apricot", "ape", "banana", "band", "ban", "café", "red", "x", "1984"}
	r := rand.New(rand.NewSource(1))
	pick := func() string { return words[r.Intn(len(words))] }

	se := NewSearchEngine(fields, weights, filters, 10)
	model := map[string]map[string]interface{}{}
	for step := 1; step <= 2000; step++ {
		id := fmt.Sprint(r.Intn(15))
		if r.Intn(3) == 0 {
			_, exists := model[id]
			if got := se.DeleteDocument(id); got != exists {
				t.Fatalf("step %d: DeleteDocument(%s) = %v, want %v", step, id, got, exists)
			}
			delete(model, id)
		} else {
			doc := map[string]interface{}{
				"id": id, "title": pick() + " " + pick() + " " + pick(),
				"tags": []interface{}{pick(), pick()},
				"cat":  []interface{}{pick(), pick()},
			}
			if r.Intn(2) == 0 {
				doc["year"] = 2000 + r.Intn(3)
			}
			mustUpsert(t, se, doc)
			model[id] = doc
		}
		if step%50 != 0 {
			continue
		}
		fresh := NewSearchEngine(fields, weights, filters, 10)
		for _, doc := range model {
			mustUpsert(t, fresh, doc)
		}
		if got, want := viewOf(se), viewOf(fresh); !reflect.DeepEqual(got, want) {
			t.Fatalf("step %d: index differs from rebuild\n got %+v\nwant %+v", step, got, want)
		}
	}
}

// A search running next to updates must always find exactly one version.
func TestUpdate_DocumentNeverDisappears(t *testing.T) {
	se := newCompactEngine()
	mustUpsert(t, se, map[string]interface{}{"id": "1", "title": "steady v0", "cat": "a"})

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 1; i <= 3000; i++ {
			_ = se.AddOrUpdateDocument(map[string]interface{}{"id": "1", "title": fmt.Sprintf("steady v%d", i), "cat": "a"})
		}
	}()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		res, err := se.Search(context.Background(), "steady", map[string][]interface{}{"cat": {"a"}})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Docs) != 1 || res.Docs[0].ID != "1" || res.Docs[0].Data == nil {
			t.Fatalf("search during update = %+v", res.Docs)
		}
	}
}

// A freed prefix slot is not backfilled by writes; Compact restores the term.
func TestCompact_BackfillsPrefixBucket(t *testing.T) {
	old := MaxPrefixTerms
	MaxPrefixTerms = 1
	t.Cleanup(func() { MaxPrefixTerms = old })

	se := newCompactEngine()
	mustUpsert(t, se, map[string]interface{}{"id": "1", "title": "apple"})
	mustUpsert(t, se, map[string]interface{}{"id": "2", "title": "apricot"})
	se.DeleteDocument("1")
	se.Compact()
	if got := searchIDs(t, se, "ap", nil); !reflect.DeepEqual(got, []string{"2"}) {
		t.Fatalf("after compact: ids = %v, want [2]", got)
	}
}
