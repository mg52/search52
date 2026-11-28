// HTTP load test: (re)creates the index on a running search52 service, uploads
// the dataset, then sends search requests from parallel workers.
//
//	ADMINKEY=bench-key go run ./cmd/service          # in another terminal
//	go run ./cmd/bench/http data/musicbrainz_5m.json
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mg52/search52/internal/engine"
)

// ---- config ----

var (
	BaseURL        = "http://127.0.0.1:8080"
	AdminKey       = "bench-key" // must match the service's ADMINKEY
	IndexName      = "mb5m"
	Workers        = 16
	Requests       = 100_000 // cycled evenly over the four modes
	RequestTimeout = 10 * time.Second

	Seed          int64 = 99
	QueryPoolSize       = 10_000 // distinct single-term and multi-term queries each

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

type result struct {
	lat    time.Duration
	mode   int
	kind   string
	status int // 0 = transport error
	empty  bool
}

var modeNames = []string{"Single / NoFilter", "Single / Filter", "Multi / NoFilter", "Multi / Filter"}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: http <dataset.json>")
		os.Exit(2)
	}
	path := os.Args[1]
	ds, err := scanDataset(path, nil)
	check(err)
	r := rand.New(rand.NewSource(Seed))
	singles := buildSingleQueries(r, ds)
	multis := buildMultiQueries(r, ds)
	fmt.Printf("Docs %d | vocab %d | query pools %d single + %d multi\n", ds.docs, len(ds.vocab), len(singles), len(multis))

	check(setupIndex(path))

	client := &http.Client{Timeout: RequestTimeout, Transport: &http.Transport{MaxIdleConnsPerHost: Workers}}
	results := make([]result, Requests)
	var next int64 = -1
	var wg sync.WaitGroup
	start := time.Now()
	for w := 0; w < Workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(atomic.AddInt64(&next, 1))
				if i >= Requests {
					return
				}
				mode := i % 4
				pool := singles
				if mode >= 2 {
					pool = multis
				}
				q := pool[(i/4)%len(pool)]
				params := url.Values{"index": {IndexName}, "q": {q.text}}
				if mode%2 == 1 {
					params.Set("filter", FilterField+":"+engine.ValueString(q.year))
				}
				t0 := time.Now()
				resp, err := client.Get(BaseURL + "/search?" + params.Encode())
				res := result{mode: mode, kind: q.kind}
				if err == nil {
					body, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					res.status = resp.StatusCode
					res.empty = bytes.Contains(body, []byte(`"docs":null`)) || bytes.Contains(body, []byte(`"docs":[]`))
				}
				res.lat = time.Since(t0)
				results[i] = res
			}
		}()
	}
	wg.Wait()
	wall := time.Since(start)
	report(results, wall)
}

// setupIndex deletes any existing index, creates it and uploads the dataset.
func setupIndex(path string) error {
	do := func(method, endpoint, contentType string, body io.Reader) ([]byte, int, error) {
		req, err := http.NewRequest(method, BaseURL+endpoint, body)
		if err != nil {
			return nil, 0, err
		}
		req.Header.Set("X-Admin-Key", AdminKey)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, 0, err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return b, resp.StatusCode, err
	}

	if _, code, err := do(http.MethodDelete, "/delete-index?indexName="+url.QueryEscape(IndexName), "", nil); err != nil {
		return fmt.Errorf("service not reachable at %s: %w", BaseURL, err)
	} else if code == http.StatusUnauthorized {
		return fmt.Errorf("unauthorized: AdminKey must match the service's ADMINKEY")
	}

	filters := []string{FilterField}
	create, _ := json.Marshal(map[string]interface{}{
		"indexName": IndexName, "indexFields": IndexFields, "fieldWeights": FieldWeights,
		"filters": filters, "resultCount": ResultSize,
	})
	if b, code, err := do(http.MethodPost, "/create-index", "application/json", bytes.NewReader(create)); err != nil || code != http.StatusCreated {
		return fmt.Errorf("create-index: status %d %s %v", code, b, err)
	}

	// Stream the file as multipart instead of buffering it in memory.
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		part, err := mw.CreateFormFile("file", filepath.Base(path))
		if err == nil {
			var f *os.File
			if f, err = os.Open(path); err == nil {
				_, err = io.Copy(part, f)
				f.Close()
			}
		}
		if err == nil {
			err = mw.Close()
		}
		pw.CloseWithError(err)
	}()
	fmt.Println("Uploading and indexing...")
	t0 := time.Now()
	b, code, err := do(http.MethodPost, "/add-to-index?indexName="+url.QueryEscape(IndexName), mw.FormDataContentType(), pr)
	if err != nil || code != http.StatusOK {
		return fmt.Errorf("add-to-index: status %d %s %v", code, b, err)
	}
	var up struct {
		AddedCount int   `json:"addedCount"`
		DurationMs int64 `json:"durationMs"`
		TotalDocs  int64 `json:"totalDocs"`
	}
	_ = json.Unmarshal(b, &up)
	fmt.Printf("Indexed %d docs (active %d): server index %.1fs, upload+index wall %.1fs\n\n",
		up.AddedCount, up.TotalDocs, float64(up.DurationMs)/1000, time.Since(t0).Seconds())
	return nil
}

func report(results []result, wall time.Duration) {
	fmt.Printf("%d requests, %d workers, %s wall, %.0f RPS, GOMAXPROCS %d\n\n",
		len(results), Workers, wall.Round(time.Millisecond), float64(len(results))/wall.Seconds(), runtime.GOMAXPROCS(0))

	row := func(label string, rs []result) {
		lats := make([]time.Duration, len(rs))
		statuses := map[int]int{}
		empty := 0
		for i, x := range rs {
			lats[i] = x.lat
			statuses[x.status]++
			if x.empty {
				empty++
			}
		}
		sortDur(lats)
		codes := make([]string, 0, len(statuses))
		for c, n := range statuses {
			codes = append(codes, fmt.Sprintf("%d:%d", c, n))
		}
		sort.Strings(codes)
		fmt.Printf("| %s | %d | %s | %s | %s | %s | %s | %.1f%% |\n", label, len(rs), strings.Join(codes, " "),
			fmtDur(avg(lats)), fmtDur(pct(lats, 50)), fmtDur(pct(lats, 95)), fmtDur(pct(lats, 99)),
			float64(empty)*100/float64(len(rs)))
	}

	fmt.Println("| Mode | requests | statuses | avg | p50 | p95 | p99 | empty |")
	fmt.Println("|---|---:|---|---:|---:|---:|---:|---:|")
	row("Overall", results)
	for m, name := range modeNames {
		var rs []result
		for _, x := range results {
			if x.mode == m {
				rs = append(rs, x)
			}
		}
		row(name, rs)
	}

	fmt.Println("\n| Query kind (both filter modes) | requests | statuses | avg | p50 | p95 | p99 | empty |")
	fmt.Println("|---|---:|---|---:|---:|---:|---:|---:|")
	for _, group := range []string{"Single", "Multi"} {
		for _, kind := range []string{"exact", "prefix", "fuzzy"} {
			var rs []result
			for _, x := range results {
				if (x.mode < 2) == (group == "Single") && x.kind == kind {
					rs = append(rs, x)
				}
			}
			if len(rs) > 0 {
				row(group+" "+kind, rs)
			}
		}
	}
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// ---- dataset scan and query generation (same in cmd/bench/inprocess) ----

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
