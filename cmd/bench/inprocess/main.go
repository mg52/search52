// In-process benchmark: indexes the dataset into an engine and calls
// engine.Search sequentially from one goroutine. No HTTP.
//
//	go run ./cmd/bench/inprocess data/musicbrainz_5m.json
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"runtime"
	"sort"
	"time"

	"github.com/mg52/search52/internal/engine"
)

// ---- config ----

var (
	Seed           int64 = 99
	QueryPoolSize        = 10_000 // distinct single-term and multi-term queries each
	QueriesPerMode       = 10_000
	WarmupPerMode        = 1_000

	ExactPct  = 65 // per query; prefix gets PrefixPct, fuzzy the rest
	PrefixPct = 25

	PrefixMinRunes = 1 // prefix queries keep between this and len-1 runes
	FuzzyMinRunes  = 5 // only words this long get a typo (SymSpell indexes ≥4)
	MultiMinTerms  = 2
	MultiMaxTerms  = 4

	IndexFields  = []string{"song", "artist", "album"}
	FieldWeights = map[string]int{"song": 2, "artist": 2, "album": 1}
	FilterField  = "year"
	ResultSize   = 100
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: inprocess <dataset.json>")
		os.Exit(2)
	}
	se := engine.NewSearchEngine(IndexFields, FieldWeights, map[string]bool{FilterField: true}, ResultSize)

	runtime.GC()
	var m0 runtime.MemStats
	runtime.ReadMemStats(&m0)

	var indexTime time.Duration
	ds, err := scanDataset(os.Args[1], func(doc map[string]interface{}) {
		t0 := time.Now()
		_ = se.AddOrUpdateDocument(doc)
		indexTime += time.Since(t0)
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	runtime.GC()
	var m1 runtime.MemStats
	runtime.ReadMemStats(&m1)

	r := rand.New(rand.NewSource(Seed))
	singles := buildSingleQueries(r, ds)
	multis := buildMultiQueries(r, ds)

	fmt.Printf("Docs %d | vocab %d | index %.1fs | heap delta %.0f MB | GOMAXPROCS %d\n\n",
		ds.docs, len(ds.vocab), indexTime.Seconds(), float64(m1.HeapInuse-m0.HeapInuse)/(1<<20), runtime.GOMAXPROCS(0))

	type mode struct {
		name, group string
		qs          []query
		filter      bool
	}
	modes := []mode{
		{"Single / NoFilter", "Single", singles, false},
		{"Single / Filter", "Single", singles, true},
		{"Multi / NoFilter", "Multi", multis, false},
		{"Multi / Filter", "Multi", multis, true},
	}
	kindLats := map[string][]time.Duration{}
	kindEmpty := map[string]int{}

	fmt.Println("| Mode | avg | p50 | p95 | p99 | empty | B/op | allocs/op |")
	fmt.Println("|---|---:|---:|---:|---:|---:|---:|---:|")
	for _, m := range modes {
		run := func(q query) (time.Duration, bool) {
			var f map[string][]interface{}
			if m.filter {
				f = map[string][]interface{}{FilterField: {q.year}}
			}
			t0 := time.Now()
			res, err := se.Search(context.Background(), q.text, f)
			d := time.Since(t0)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return d, res == nil || len(res.Docs) == 0
		}
		for i := 0; i < WarmupPerMode; i++ {
			run(m.qs[i%len(m.qs)])
		}
		runtime.GC()
		var a, b runtime.MemStats
		runtime.ReadMemStats(&a)
		lats := make([]time.Duration, 0, QueriesPerMode)
		empty := 0
		for i := 0; i < QueriesPerMode; i++ {
			q := m.qs[i%len(m.qs)]
			d, e := run(q)
			lats = append(lats, d)
			key := m.group + " " + q.kind
			kindLats[key] = append(kindLats[key], d)
			if e {
				empty++
				kindEmpty[key]++
			}
		}
		runtime.ReadMemStats(&b)
		sortDur(lats)
		fmt.Printf("| %s | %s | %s | %s | %s | %.1f%% | %d | %d |\n", m.name,
			fmtDur(avg(lats)), fmtDur(pct(lats, 50)), fmtDur(pct(lats, 95)), fmtDur(pct(lats, 99)),
			float64(empty)*100/float64(len(lats)),
			(b.TotalAlloc-a.TotalAlloc)/uint64(QueriesPerMode), (b.Mallocs-a.Mallocs)/uint64(QueriesPerMode))
	}

	fmt.Println("\n| Query kind (both filter modes) | share | avg | p99 | empty |")
	fmt.Println("|---|---:|---:|---:|---:|")
	for _, key := range []string{"Single exact", "Single prefix", "Single fuzzy", "Multi exact", "Multi prefix", "Multi fuzzy"} {
		l := kindLats[key]
		if len(l) == 0 {
			continue
		}
		sortDur(l)
		fmt.Printf("| %s | %.0f%% | %s | %s | %.1f%% |\n", key, float64(len(l))*100/float64(2*QueriesPerMode),
			fmtDur(avg(l)), fmtDur(pct(l, 99)), float64(kindEmpty[key])*100/float64(len(l)))
	}
}

// ---- dataset scan and query generation (same in cmd/bench/http) ----

type docSample struct {
	tokens []string // distinct tokens of the index fields, in field order
	year   interface{}
}

type dataset struct {
	docs     int
	vocab    []string
	wordYear map[string]interface{} // year of the first doc containing each word
	samples  []docSample            // reservoir of docs with ≥ MultiMinTerms tokens
}

type query struct {
	text string
	kind string // exact, prefix or fuzzy
	year interface{}
}

// scanDataset streams the JSON array once, building the vocabulary and a
// seeded reservoir of multi-token docs; onDoc (optional) sees every doc.
func scanDataset(path string, onDoc func(map[string]interface{})) (*dataset, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("%s: expected a JSON array: %w", path, err)
	}
	r := rand.New(rand.NewSource(Seed))
	ds := &dataset{wordYear: map[string]interface{}{}}
	eligible := 0
	for dec.More() {
		var doc map[string]interface{}
		if err := dec.Decode(&doc); err != nil {
			return nil, fmt.Errorf("%s: doc %d: %w", path, ds.docs, err)
		}
		ds.docs++
		if onDoc != nil {
			onDoc(doc)
		}
		var tokens []string
		seen := map[string]struct{}{}
		for _, field := range IndexFields {
			s, _ := doc[field].(string)
			for _, t := range engine.Tokenize(s) {
				if _, ok := ds.wordYear[t]; !ok {
					ds.wordYear[t] = doc[FilterField]
				}
				if _, dup := seen[t]; !dup {
					seen[t] = struct{}{}
					tokens = append(tokens, t)
				}
			}
		}
		if len(tokens) < MultiMinTerms {
			continue
		}
		eligible++
		s := docSample{tokens: tokens, year: doc[FilterField]}
		if len(ds.samples) < QueryPoolSize {
			ds.samples = append(ds.samples, s)
		} else if j := r.Intn(eligible); j < QueryPoolSize {
			ds.samples[j] = s
		}
	}
	ds.vocab = make([]string, 0, len(ds.wordYear))
	for w := range ds.wordYear {
		ds.vocab = append(ds.vocab, w)
	}
	sort.Strings(ds.vocab)
	if len(ds.samples) == 0 {
		return nil, fmt.Errorf("%s: no doc has %d+ tokens", path, MultiMinTerms)
	}
	return ds, nil
}

func pickKind(r *rand.Rand) string {
	switch n := r.Intn(100); {
	case n < ExactPct:
		return "exact"
	case n < ExactPct+PrefixPct:
		return "prefix"
	}
	return "fuzzy"
}

// prefixOf keeps PrefixMinRunes..len-1 runes of w.
func prefixOf(r *rand.Rand, w string) (string, bool) {
	runes := []rune(w)
	if len(runes) <= PrefixMinRunes {
		return "", false
	}
	return string(runes[:PrefixMinRunes+r.Intn(len(runes)-PrefixMinRunes)]), true
}

// typo applies one edit: swap neighbours, delete, duplicate or substitute a rune.
func typo(r *rand.Rand, w string) (string, bool) {
	runes := []rune(w)
	n := len(runes)
	if n < FuzzyMinRunes {
		return "", false
	}
	i := r.Intn(n)
	switch r.Intn(4) {
	case 0:
		i = r.Intn(n - 1)
		runes[i], runes[i+1] = runes[i+1], runes[i]
	case 1:
		runes = append(runes[:i], runes[i+1:]...)
	case 2:
		runes = append(append(append([]rune{}, runes[:i+1]...), runes[i]), runes[i+1:]...)
	default:
		runes[i] = 'a' + rune(r.Intn(26))
	}
	out := string(runes)
	return out, out != w
}

// buildSingleQueries picks words from the dataset vocabulary. The kind is
// drawn once per query and kept while redrawing words, so shares stay exact.
// The filter year comes from a doc containing the word.
func buildSingleQueries(r *rand.Rand, ds *dataset) []query {
	qs := make([]query, 0, QueryPoolSize)
	for len(qs) < QueryPoolSize {
		kind := pickKind(r)
		for {
			w := ds.vocab[r.Intn(len(ds.vocab))]
			text, ok := w, true
			switch kind {
			case "prefix":
				text, ok = prefixOf(r, w)
			case "fuzzy":
				text, ok = typo(r, w)
			}
			if ok {
				qs = append(qs, query{text: text, kind: kind, year: ds.wordYear[w]})
				break
			}
		}
	}
	return qs
}

// buildMultiQueries picks 2-4 distinct tokens of one real doc, in random
// order, so exact queries always match that doc. Prefix truncates the last
// term; fuzzy adds one typo to any term.
func buildMultiQueries(r *rand.Rand, ds *dataset) []query {
	qs := make([]query, 0, QueryPoolSize)
	kind := pickKind(r)
	for len(qs) < QueryPoolSize {
		s := ds.samples[r.Intn(len(ds.samples))]
		maxTerms := MultiMaxTerms
		if len(s.tokens) < maxTerms {
			maxTerms = len(s.tokens)
		}
		n := MultiMinTerms + r.Intn(maxTerms-MultiMinTerms+1)
		terms := make([]string, n)
		for i, j := range r.Perm(len(s.tokens))[:n] {
			terms[i] = s.tokens[j]
		}
		ok := true
		switch kind {
		case "prefix":
			terms[n-1], ok = prefixOf(r, terms[n-1])
		case "fuzzy":
			i := r.Intn(n)
			terms[i], ok = typo(r, terms[i])
		}
		if !ok {
			continue // same kind, redraw doc and terms
		}
		text := terms[0]
		for _, t := range terms[1:] {
			text += " " + t
		}
		qs = append(qs, query{text: text, kind: kind, year: s.year})
		kind = pickKind(r)
	}
	return qs
}

// ---- stats ----

func sortDur(d []time.Duration) { sort.Slice(d, func(i, j int) bool { return d[i] < d[j] }) }

func avg(d []time.Duration) time.Duration {
	var sum time.Duration
	for _, x := range d {
		sum += x
	}
	return sum / time.Duration(len(d))
}

func pct(sorted []time.Duration, p int) time.Duration {
	return sorted[(len(sorted)-1)*p/100]
}

func fmtDur(d time.Duration) string {
	if d < time.Millisecond {
		return fmt.Sprintf("%.1f µs", float64(d)/1e3)
	}
	return fmt.Sprintf("%.2f ms", float64(d)/1e6)
}
