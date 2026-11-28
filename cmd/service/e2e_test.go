package main

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/mg52/search52/internal/handler"
)

// E2E: the real API mux over HTTP, fed by testdata/e2e_products.json. Term
// frequencies in the dataset are chosen so every ranked pick is unambiguous:
//
//	prefix "lap":  laptop 8 docs, lapdog 3, lapis 2, lapel 1 (lapel inserted first)
//	fuzzy "phane": phone 6 docs, phase 2, plane 1 (plane inserted first)
//	"case" exact (2 docs) vs prefix completion "cases" (2 docs)
//	"mou" prefix: mouse and mountain; only mouse co-occurs with wireless
//	id "dup-1" appears twice in the batch; numeric ids 12345678 and 20000000

const e2eKey = "e2e-key"

type e2eHit struct {
	ID    string
	Score int
	Name  string
}

type e2eClient struct {
	t   *testing.T
	srv *httptest.Server
}

func (c *e2eClient) do(method, path string, body io.Reader, contentType string) (int, http.Header, []byte) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.srv.URL+path, body)
	if err != nil {
		c.t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("X-Admin-Key", e2eKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, raw
}

func (c *e2eClient) mustOK(method, path string, body io.Reader, contentType string) []byte {
	c.t.Helper()
	code, _, raw := c.do(method, path, body, contentType)
	if code < 200 || code > 299 {
		c.t.Fatalf("%s %s: status %d body=%s", method, path, code, raw)
	}
	return raw
}

func (c *e2eClient) upload(fileContent []byte) (int, []byte) {
	c.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, _ := mw.CreateFormFile("file", "docs.json")
	part.Write(fileContent)
	mw.Close()
	code, _, raw := c.do(http.MethodPost, "/add-to-index?indexName=products", &buf, mw.FormDataContentType())
	return code, raw
}

// search returns hits ordered by score desc, then id asc, so equal-score ties
// (whose engine order follows map iteration) compare deterministically.
func (c *e2eClient) search(q, filter string) []e2eHit {
	c.t.Helper()
	path := "/search?index=products&q=" + urlQueryEscape(q)
	if filter != "" {
		path += "&filter=" + urlQueryEscape(filter)
	}
	raw := c.mustOK(http.MethodGet, path, nil, "")
	var resp struct {
		Response struct {
			Docs []struct {
				ID    string                 `json:"id"`
				Data  map[string]interface{} `json:"data"`
				Score int                    `json:"score"`
			} `json:"docs"`
		} `json:"response"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		c.t.Fatalf("decode search %q: %v body=%s", q, err, raw)
	}
	hits := make([]e2eHit, 0, len(resp.Response.Docs))
	for _, d := range resp.Response.Docs {
		name, _ := d.Data["name"].(string)
		hits = append(hits, e2eHit{ID: d.ID, Score: d.Score, Name: name})
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].ID < hits[j].ID
	})
	return hits
}

func (c *e2eClient) activeDocs() int {
	c.t.Helper()
	var resp struct {
		Indexes []struct {
			Name       string `json:"name"`
			ActiveDocs int    `json:"activeDocs"`
		} `json:"indexes"`
	}
	if err := json.Unmarshal(c.mustOK(http.MethodGet, "/list-indexes", nil, ""), &resp); err != nil {
		c.t.Fatal(err)
	}
	for _, idx := range resp.Indexes {
		if idx.Name == "products" {
			return idx.ActiveDocs
		}
	}
	c.t.Fatal("index products not listed")
	return 0
}

func urlQueryEscape(s string) string {
	return strings.NewReplacer("%", "%25", " ", "%20", "&", "%26", "+", "%2B", ",", "%2C", ":", "%3A").Replace(s)
}

func hitIDs(hits []e2eHit) []string {
	ids := make([]string, len(hits))
	for i, h := range hits {
		ids[i] = h.ID
	}
	return ids
}

func sortedIDs(hits []e2eHit) []string {
	ids := hitIDs(hits)
	sort.Strings(ids)
	return ids
}

func assertIDSet(t *testing.T, label string, hits []e2eHit, want ...string) {
	t.Helper()
	sort.Strings(want)
	if want == nil {
		want = []string{}
	}
	if got := sortedIDs(hits); !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: ids = %v, want %v", label, got, want)
	}
}

func TestE2E(t *testing.T) {
	t.Setenv("ADMINKEY", e2eKey)
	ht := handler.NewHTTP()
	ht.DataDir = t.TempDir()
	srv := httptest.NewServer(newAPIMux(ht))
	defer srv.Close()
	c := &e2eClient{t: t, srv: srv}

	dataset, err := os.ReadFile("testdata/e2e_products.json")
	if err != nil {
		t.Fatal(err)
	}
	var rawDocs []map[string]interface{}
	if err := json.Unmarshal(dataset, &rawDocs); err != nil {
		t.Fatal(err)
	}

	c.mustOK(http.MethodPost, "/create-index", strings.NewReader(`{
		"indexName": "products",
		"indexFields": ["name", "brand"],
		"fieldWeights": {"name": 2, "brand": 1},
		"filters": ["category", "price", "inStock"],
		"resultCount": 100
	}`), "application/json")

	t.Run("bulk upload counts and dedupes", func(t *testing.T) {
		code, raw := c.upload(dataset)
		if code != http.StatusOK {
			t.Fatalf("upload status %d body=%s", code, raw)
		}
		var resp handler.AddToIndexResponse
		json.Unmarshal(raw, &resp)
		if resp.AddedCount != len(rawDocs) {
			t.Fatalf("addedCount = %d, want %d", resp.AddedCount, len(rawDocs))
		}
		// dup-1 appears twice: one active version.
		if resp.TotalDocs != int64(len(rawDocs)-1) || c.activeDocs() != len(rawDocs)-1 {
			t.Fatalf("totalDocs = %d activeDocs = %d, want %d", resp.TotalDocs, c.activeDocs(), len(rawDocs)-1)
		}
	})

	t.Run("upload with an invalid document is rejected whole", func(t *testing.T) {
		code, raw := c.upload([]byte(`[{"id":"x1","name":"Ghost Item"},{"name":"no id"}]`))
		if code != http.StatusBadRequest || !strings.Contains(string(raw), "document 1") {
			t.Fatalf("status %d body=%s, want 400 naming document 1", code, raw)
		}
		assertIDSet(t, "ghost", c.search("ghost", ""))
		if c.activeDocs() != len(rawDocs)-1 {
			t.Fatalf("activeDocs changed after rejected upload: %d", c.activeDocs())
		}
	})

	t.Run("duplicate id in batch keeps only the last version", func(t *testing.T) {
		assertIDSet(t, "obsolete", c.search("obsolete", ""))
		assertIDSet(t, "gadget category:legacy", c.search("gadget", "category:legacy"))
		hits := c.search("gadget", "category:current")
		assertIDSet(t, "gadget category:current", hits, "dup-1")
		if hits[0].Name != "Modern Gadget" {
			t.Fatalf("dup-1 data = %q, want Modern Gadget", hits[0].Name)
		}
	})

	t.Run("single term exact", func(t *testing.T) {
		assertIDSet(t, "laptop", c.search("laptop", ""),
			"12345678", "p08", "p09", "p10", "p11", "p12", "p13", "p14")
	})

	t.Run("single term exact beats prefix completion", func(t *testing.T) {
		// "case" docs score ×ExactMatchBoost; "cases" docs come in via prefix.
		if got := hitIDs(c.search("case", "")); !reflect.DeepEqual(got, []string{"p19", "p20", "p24", "p25"}) {
			t.Fatalf("case order = %v, want [p19 p20 p24 p25]", got)
		}
	})

	t.Run("single term prefix ranked by frequency", func(t *testing.T) {
		// Top 3 of {laptop 8, lapdog 3, lapis 2, lapel 1}: lapel is dropped even
		// though it was inserted first.
		assertIDSet(t, "lap", c.search("lap", ""),
			"12345678", "p08", "p09", "p10", "p11", "p12", "p13", "p14",
			"p04", "p05", "p06", "p02", "p03")
	})

	t.Run("single term fuzzy ranked by frequency", func(t *testing.T) {
		// Top 2 of {phone 6, phase 2, plane 1}: plane is dropped.
		assertIDSet(t, "phane", c.search("phane", ""),
			"p18", "p19", "p20", "p21", "p22", "p23", "p16", "p17")
	})

	t.Run("multi term AND with prefix last token", func(t *testing.T) {
		// "mou" expands to mouse and mountain; AND with wireless keeps mouse only.
		assertIDSet(t, "wireless mou", c.search("wireless mou", ""), "p26", "p27")
		assertIDSet(t, "phone case", c.search("phone case", ""), "p19", "p20")
	})

	t.Run("multi term fuzzy first token", func(t *testing.T) {
		assertIDSet(t, "wireles mouse", c.search("wireles mouse", ""), "p26", "p27")
	})

	t.Run("multi term with filter", func(t *testing.T) {
		assertIDSet(t, "wireless mouse inStock:true", c.search("wireless mouse", "inStock:true"), "p26")
	})

	t.Run("filters", func(t *testing.T) {
		assertIDSet(t, "laptop inStock:false", c.search("laptop", "inStock:false"), "p09", "p13")
		assertIDSet(t, "laptop category:electronics", c.search("laptop", "category:electronics"),
			"12345678", "p08", "p09", "p12", "p14")
		assertIDSet(t, "wireless OR categories AND inStock",
			c.search("wireless", "category:accessories,category:electronics,inStock:true"), "p26", "p28", "p29")
		// Large JSON numbers must not turn into "1.5e+06".
		assertIDSet(t, "laptop price:1500000", c.search("laptop", "price:1500000"), "12345678")
	})

	t.Run("response uses camelCase fields", func(t *testing.T) {
		raw := c.mustOK(http.MethodGet, "/search?index=products&q=laptop", nil, "")
		var m map[string]interface{}
		json.Unmarshal(raw, &m)
		if _, ok := m["durationMs"]; !ok {
			t.Fatalf("durationMs missing: %s", raw)
		}
		docs, _ := m["response"].(map[string]interface{})["docs"].([]interface{})
		if len(docs) == 0 {
			t.Fatalf("response.docs missing: %s", raw)
		}
		first := docs[0].(map[string]interface{})
		for _, k := range []string{"id", "data", "score"} {
			if _, ok := first[k]; !ok {
				t.Fatalf("doc field %q missing: %v", k, first)
			}
		}
	})

	t.Run("search rejects non-GET with Allow header", func(t *testing.T) {
		code, hdr, _ := c.do(http.MethodPost, "/search?index=products&q=laptop", nil, "")
		if code != http.StatusMethodNotAllowed || hdr.Get("Allow") != http.MethodGet {
			t.Fatalf("status %d Allow %q, want 405 GET", code, hdr.Get("Allow"))
		}
	})

	t.Run("single document upsert and numeric id delete", func(t *testing.T) {
		c.mustOK(http.MethodPost, "/document?indexName=products", strings.NewReader(
			`{"document":{"id":"p46","name":"Yoga Mat Premium","brand":"Flexa","category":"outdoor","price":45,"inStock":true}}`),
			"application/json")
		assertIDSet(t, "premium", c.search("premium", ""), "p46")
		assertIDSet(t, "yoga", c.search("yoga", ""), "p46")

		assertIDSet(t, "watch", c.search("watch", ""), "20000000")
		var del handler.DeleteDocumentResponse
		json.Unmarshal(c.mustOK(http.MethodDelete, "/document?indexName=products&id=20000000", nil, ""), &del)
		if !del.Deleted {
			t.Fatal("delete by numeric id 20000000 returned deleted=false")
		}
		assertIDSet(t, "watch after delete", c.search("watch", ""))
	})

	t.Run("save and load reproduce identical results", func(t *testing.T) {
		queries := []struct{ q, filter string }{
			{"laptop", ""}, {"lap", ""}, {"case", ""}, {"phane", ""},
			{"wireless mou", ""}, {"wireles mouse", ""}, {"wireless mouse", "inStock:true"},
			{"laptop", "price:1500000"}, {"gadget", "category:current"}, {"yoga", ""}, {"watch", ""},
		}
		before := make([][]e2eHit, len(queries))
		for i, q := range queries {
			before[i] = c.search(q.q, q.filter)
		}
		activeBefore := c.activeDocs()

		c.mustOK(http.MethodPost, "/save-index?indexName=products", nil, "")
		c.mustOK(http.MethodDelete, "/delete-index?indexName=products", nil, "")
		c.mustOK(http.MethodPost, "/load-index?indexName=products", nil, "")

		if got := c.activeDocs(); got != activeBefore {
			t.Fatalf("activeDocs after load = %d, want %d", got, activeBefore)
		}
		for i, q := range queries {
			if after := c.search(q.q, q.filter); !reflect.DeepEqual(after, before[i]) {
				t.Fatalf("%q %q after load:\n got  %v\n want %v", q.q, q.filter, after, before[i])
			}
		}
	})
}
