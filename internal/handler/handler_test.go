package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/mg52/search52/internal/engine"
)

func assertEngineSearchIDs(t *testing.T, docs []engine.ReturnedDocument, exp ...string) {
	t.Helper()
	got := make([]string, 0, len(docs))
	for _, doc := range docs {
		got = append(got, doc.ID)
	}
	sort.Strings(got)
	sort.Strings(exp)
	if len(got) != len(exp) {
		t.Fatalf("ids mismatch: got=%v exp=%v", got, exp)
	}
	for i := range got {
		if got[i] != exp[i] {
			t.Fatalf("ids mismatch: got=%v exp=%v", got, exp)
		}
	}
}

func mustEngineSearch(t *testing.T, se *engine.SearchEngine, query string, filters map[string][]interface{}) []engine.ReturnedDocument {
	t.Helper()
	res, _ := se.Search(context.Background(), query, filters)
	if res == nil {
		return nil
	}
	return res.Docs
}

func TestCreateIndexHandler(t *testing.T) {
	h := NewHTTP()
	// Valid create-index request
	body := `{"indexName":"testidx","indexFields":["name"],"filters":["year"],"resultCount":5}`
	req := httptest.NewRequest(http.MethodPost, "/create-index", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h.CreateIndex(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("expected status 201 Created; got %d", rr.Code)
	}

	var resp CreateIndexResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("invalid JSON response: %v", err)
	}
	if resp.IndexName != "testidx" {
		t.Errorf("expected IndexName=testidx; got %q", resp.IndexName)
	}
	if resp.FieldWeights["name"] != 1 {
		t.Errorf("expected default name field weight 1; got %d", resp.FieldWeights["name"])
	}
}

func TestCreateIndexHandler_FieldWeights(t *testing.T) {
	h := NewHTTP()
	body := `{
		"indexName":"weightedidx",
		"indexFields":["title","artist","album"],
		"fieldWeights":{"title":5,"artist":2,"album":1},
		"filters":["year"],
		"resultCount":5
	}`
	req := httptest.NewRequest(http.MethodPost, "/create-index", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h.CreateIndex(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("expected status 201 Created; got %d", rr.Code)
	}

	var resp CreateIndexResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("invalid JSON response: %v", err)
	}
	if resp.FieldWeights["title"] != 5 {
		t.Fatalf("expected title weight 5; got %+v", resp.FieldWeights)
	}
	if resp.FieldWeights["artist"] != 2 {
		t.Fatalf("expected artist weight 2; got %+v", resp.FieldWeights)
	}
	if resp.FieldWeights["album"] != 1 {
		t.Fatalf("expected album weight 1; got %+v", resp.FieldWeights)
	}

	created := h.engines["weightedidx"]
	if created == nil {
		t.Fatalf("expected weightedidx engine to be registered")
	}
	if created.FieldWeights["title"] != 5 || created.FieldWeights["artist"] != 2 || created.FieldWeights["album"] != 1 {
		t.Fatalf("engine field weights mismatch: %+v", created.FieldWeights)
	}
}

func TestListIndexesHandler(t *testing.T) {
	h := NewHTTP()
	h.engines["products"] = engine.NewSearchEngine(
		[]string{"name", "tags"},
		map[string]int{"name": 3, "tags": 1},
		map[string]bool{"year": true, "category": true},
		10,
	)
	h.engines["empty"] = engine.NewSearchEngine([]string{"title"}, nil, nil, 5)

	if err := h.engines["products"].AddOrUpdateDocument(map[string]interface{}{
		"id": "1", "name": "Sunny Rio", "tags": "music", "year": "2020", "category": "album",
	}); err != nil {
		t.Fatalf("AddOrUpdateDocument doc1: %v", err)
	}
	if err := h.engines["products"].AddOrUpdateDocument(map[string]interface{}{
		"id": "2", "name": "Cloudy Day", "tags": "weather", "year": "2021", "category": "book",
	}); err != nil {
		t.Fatalf("AddOrUpdateDocument doc2: %v", err)
	}
	if err := h.engines["products"].AddOrUpdateDocument(map[string]interface{}{
		"id": "2", "name": "Updated Day", "tags": "weather", "year": "2021", "category": "book",
	}); err != nil {
		t.Fatalf("AddOrUpdateDocument doc2 update: %v", err)
	}
	if ok := h.engines["products"].DeleteDocument("1"); !ok {
		t.Fatalf("DeleteDocument doc1 expected true")
	}

	req := httptest.NewRequest(http.MethodGet, "/list-indexes", nil)
	rr := httptest.NewRecorder()
	h.ListIndexes(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	var resp ListIndexesResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Total != 2 {
		t.Fatalf("expected 2 indexes, got %+v", resp)
	}
	if resp.Indexes[0].Name != "empty" || resp.Indexes[1].Name != "products" {
		t.Fatalf("expected sorted indexes, got %+v", resp.Indexes)
	}
	products := resp.Indexes[1]
	if products.ActiveDocs != 1 {
		t.Fatalf("expected products activeDocs=1, got %+v", products)
	}
	if products.StoredDocs != 1 {
		t.Fatalf("expected products storedDocs=1, got %+v", products)
	}
	if products.DeletedVersions != 2 {
		t.Fatalf("expected products deletedVersions=2, got %+v", products)
	}
	if products.ResultCount != 10 {
		t.Fatalf("expected products resultCount=10, got %+v", products)
	}
	if products.FieldWeights["name"] != 3 || products.FieldWeights["tags"] != 1 {
		t.Fatalf("expected field weights, got %+v", products.FieldWeights)
	}
	if len(products.Filters) != 2 || products.Filters[0] != "category" || products.Filters[1] != "year" {
		t.Fatalf("expected sorted filters, got %+v", products.Filters)
	}
}

func TestListIndexesHandler_MethodNotAllowed(t *testing.T) {
	h := NewHTTP()
	req := httptest.NewRequest(http.MethodPost, "/list-indexes", nil)
	rr := httptest.NewRecorder()
	h.ListIndexes(rr, req)

	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rr.Code)
	}
}

func TestHealthHandler(t *testing.T) {
	h := NewHTTP()
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	rr := httptest.NewRecorder()
	h.Health(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 OK; got %d", rr.Code)
	}
	var resp map[string]interface{}
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if resp["status"] != "ok" {
		t.Errorf("expected status=ok; got %v", resp["status"])
	}
}

func TestErrorResponseSchema(t *testing.T) {
	h := NewHTTP()
	req := httptest.NewRequest(http.MethodGet, "/search?q=x", nil)
	rr := httptest.NewRecorder()
	h.Search(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400; got %d", rr.Code)
	}
	var resp ErrorResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode error response: %v", err)
	}
	if resp.Status != "error" || resp.StatusCode != http.StatusBadRequest || resp.Error == "" {
		t.Fatalf("unexpected error response: %+v", resp)
	}
}

func TestSearchHandler_NoIndex(t *testing.T) {
	h := NewHTTP()
	req := httptest.NewRequest(http.MethodGet, "/search?index=unknown&q=a", nil)
	rr := httptest.NewRecorder()
	h.Search(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404; got %d", rr.Code)
	}
}

func TestAddToIndexHandler_InvalidIndex(t *testing.T) {
	h := NewHTTP()
	// no index created
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	w.WriteField("indexName", "nope")
	w.Close()
	r := httptest.NewRequest(http.MethodPost, "/add-to-index?indexName=nope", &b)
	r.Header.Set("Content-Type", w.FormDataContentType())
	rw := httptest.NewRecorder()
	h.AddToIndex(rw, r)
	if rw.Code != http.StatusNotFound {
		t.Errorf("expected 404 for missing index; got %d", rw.Code)
	}
}

func TestSearchHandler_Errors(t *testing.T) {
	h := NewHTTP()
	// Method not allowed
	req := httptest.NewRequest(http.MethodPost, "/search?index=idx&q=x", nil)
	rr := httptest.NewRecorder()
	h.Search(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /search expected 405, got %d", rr.Code)
	}

	// Missing index param
	req = httptest.NewRequest(http.MethodGet, "/search?q=x", nil)
	rr = httptest.NewRecorder()
	h.Search(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("GET /search missing index expected 400, got %d", rr.Code)
	}

	h.engines["idx"] = engine.NewSearchEngine([]string{"name"}, nil, map[string]bool{"year": true}, 10)
	req = httptest.NewRequest(http.MethodGet, "/search?index=idx&q="+strings.Repeat("a", maxQueryLength+1), nil)
	rr = httptest.NewRecorder()
	h.Search(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("GET /search oversized query expected 400, got %d", rr.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/search?index=idx&q=x&filter=category:books", nil)
	rr = httptest.NewRecorder()
	h.Search(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("GET /search unconfigured filter expected 400, got %d", rr.Code)
	}
}

func TestCreateIndexHandler_ConcurrentNoDuplicate(t *testing.T) {
	// Verifies the TOCTOU fix: concurrent creates must produce exactly one 201
	// and all others 409 — no silent overwrite, no data race.
	h := NewHTTP()

	const goroutines = 20
	codes := make([]int, goroutines)
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			body := `{"indexName":"shared","indexFields":["name"],"resultCount":5}`
			req := httptest.NewRequest(http.MethodPost, "/create-index", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			h.CreateIndex(rr, req)
			codes[idx] = rr.Code
		}(i)
	}
	wg.Wait()

	created, conflicted := 0, 0
	for _, code := range codes {
		switch code {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflicted++
		default:
			t.Errorf("unexpected status code %d", code)
		}
	}
	if created != 1 {
		t.Errorf("expected exactly 1 created, got %d", created)
	}
	if conflicted != goroutines-1 {
		t.Errorf("expected %d conflicts, got %d", goroutines-1, conflicted)
	}

	h.mu.RLock()
	se, exists := h.engines["shared"]
	h.mu.RUnlock()
	if !exists || se == nil {
		t.Fatal("index 'shared' must exist after concurrent creation")
	}
}

func TestCreateIndexHandler_Errors(t *testing.T) {
	h := NewHTTP()
	// Method not allowed
	req := httptest.NewRequest(http.MethodGet, "/create-index", nil)
	rr := httptest.NewRecorder()
	h.CreateIndex(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /create-index expected 405, got %d", rr.Code)
	}

	// Invalid JSON
	req = httptest.NewRequest(http.MethodPost, "/create-index", strings.NewReader("{bad json}"))
	rr = httptest.NewRecorder()
	h.CreateIndex(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("POST /create-index invalid JSON expected 400, got %d", rr.Code)
	}

	// Missing indexName
	body := `{"indexFields":["f"],"filters":[],"resultCount":1}`
	req = httptest.NewRequest(http.MethodPost, "/create-index", strings.NewReader(body))
	rr = httptest.NewRecorder()
	h.CreateIndex(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("POST /create-index missing indexName expected 400, got %d", rr.Code)
	}

	// Already exists
	valid := `{"indexName":"dup","indexFields":["f"],"filters":[],"resultCount":1}`
	req = httptest.NewRequest(http.MethodPost, "/create-index", strings.NewReader(valid))
	rr = httptest.NewRecorder()
	h.CreateIndex(rr, req)
	// second same
	req = httptest.NewRequest(http.MethodPost, "/create-index", strings.NewReader(valid))
	rr = httptest.NewRecorder()
	h.CreateIndex(rr, req)
	if rr.Code != http.StatusConflict {
		t.Errorf("POST /create-index duplicate expected 409, got %d", rr.Code)
	}

	invalidWeight := `{"indexName":"badweight","indexFields":["f"],"fieldWeights":{"other":2},"resultCount":1}`
	req = httptest.NewRequest(http.MethodPost, "/create-index", strings.NewReader(invalidWeight))
	rr = httptest.NewRecorder()
	h.CreateIndex(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("POST /create-index invalid fieldWeights expected 400, got %d", rr.Code)
	}

	unknownField := `{"indexName":"unknown","indexFields":["f"],"resultCount":1,"workers":1}`
	req = httptest.NewRequest(http.MethodPost, "/create-index", strings.NewReader(unknownField))
	rr = httptest.NewRecorder()
	h.CreateIndex(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("POST /create-index unknown field expected 400, got %d", rr.Code)
	}
}

func TestAddToIndexHandler_Errors(t *testing.T) {
	h := NewHTTP()
	// Method not allowed
	req := httptest.NewRequest(http.MethodGet, "/add-to-index?indexName=idx", nil)
	rr := httptest.NewRecorder()
	h.AddToIndex(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /add-to-index expected 405, got %d", rr.Code)
	}

	// Missing indexName
	req = httptest.NewRequest(http.MethodPost, "/add-to-index", nil)
	rr = httptest.NewRecorder()
	h.AddToIndex(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("POST /add-to-index missing indexName expected 400, got %d", rr.Code)
	}

	// Not multipart
	h.engines["idx"] = engine.NewSearchEngine([]string{"f"}, nil, nil, 1)
	req = httptest.NewRequest(http.MethodPost, "/add-to-index?indexName=idx", strings.NewReader("not multipart"))
	req.Header.Set("Content-Type", "text/plain")
	rr = httptest.NewRecorder()
	h.AddToIndex(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("POST /add-to-index invalid form expected 400, got %d", rr.Code)
	}

	// Multipart with no file
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.Close()
	req = httptest.NewRequest(http.MethodPost, "/add-to-index?indexName=idx", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rr = httptest.NewRecorder()
	h.AddToIndex(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("POST /add-to-index missing file expected 400, got %d", rr.Code)
	}

	// Multipart file with invalid JSON and invalid CSV
	buf.Reset()
	mw = multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", "bad.txt")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := part.Write([]byte("not json and not csv")); err != nil {
		t.Fatalf("write multipart file: %v", err)
	}
	mw.Close()
	req = httptest.NewRequest(http.MethodPost, "/add-to-index?indexName=idx", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rr = httptest.NewRecorder()
	h.AddToIndex(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("POST /add-to-index invalid upload expected 400, got %d", rr.Code)
	}
}

func TestAddToIndexHandler_JSONSuccess(t *testing.T) {
	h := NewHTTP()
	h.engines["idx"] = engine.NewSearchEngine([]string{"name"}, nil, map[string]bool{"year": true}, 10)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", "docs.json")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := part.Write([]byte(`[
		{"id":"1","name":"Sunny Rio","year":"2020"},
		{"id":"2","name":"Cloudy Day","year":"2021"}
	]`)); err != nil {
		t.Fatalf("write multipart file: %v", err)
	}
	mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/add-to-index?indexName=idx", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rr := httptest.NewRecorder()
	h.AddToIndex(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	var resp AddToIndexResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.AddedCount != 2 || resp.TotalDocs != 2 {
		t.Fatalf("unexpected add response: %+v", resp)
	}
	assertEngineSearchIDs(t, mustEngineSearch(t, h.engines["idx"], "sunny", nil), "1")
	assertEngineSearchIDs(t, mustEngineSearch(t, h.engines["idx"], "cloudy", nil), "2")
}

func TestAddToIndexHandler_RejectsInvalidDocument(t *testing.T) {
	h := NewHTTP()
	h.engines["idx"] = engine.NewSearchEngine([]string{"name"}, nil, nil, 10)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, _ := mw.CreateFormFile("file", "docs.json")
	part.Write([]byte(`[{"id":"1","name":"ok"},{"name":"no id"}]`))
	mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/add-to-index?indexName=idx", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rr := httptest.NewRecorder()
	h.AddToIndex(rr, req)

	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "document 1") {
		t.Fatalf("expected 400 naming document 1, got %d body=%s", rr.Code, rr.Body.String())
	}
	if n := h.engines["idx"].StoredDocumentCount(); n != 0 {
		t.Fatalf("nothing should be indexed on rejection, got %d docs", n)
	}
}

func TestAddToIndexHandler_CSVSuccess(t *testing.T) {
	h := NewHTTP()
	h.engines["idx"] = engine.NewSearchEngine([]string{"name"}, nil, map[string]bool{"year": true}, 10)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", "docs.csv")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := part.Write([]byte("id,name,year\n1,Sunny Rio,2020\n2,Cloudy Day,2021\n")); err != nil {
		t.Fatalf("write multipart file: %v", err)
	}
	mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/add-to-index?indexName=idx", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rr := httptest.NewRecorder()
	h.AddToIndex(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	var resp AddToIndexResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.AddedCount != 2 || resp.TotalDocs != 2 {
		t.Fatalf("unexpected add response: %+v", resp)
	}
	assertEngineSearchIDs(t, mustEngineSearch(t, h.engines["idx"], "rio", nil), "1")
}

func TestAddOrUpdateDocumentHandler_Errors(t *testing.T) {
	h := NewHTTP()

	// Method not allowed
	req := httptest.NewRequest(http.MethodGet, "/document?indexName=idx", nil)
	rr := httptest.NewRecorder()
	h.AddOrUpdateDocument(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /document expected 405, got %d", rr.Code)
	}

	// Missing indexName (query and body)
	body := `{"document":{"id":"1","name":"x"}}`
	req = httptest.NewRequest(http.MethodPost, "/document", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr = httptest.NewRecorder()
	h.AddOrUpdateDocument(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("POST /document missing indexName expected 400, got %d", rr.Code)
	}

	// Index not found
	req = httptest.NewRequest(http.MethodPost, "/document?indexName=nope", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr = httptest.NewRecorder()
	h.AddOrUpdateDocument(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("POST /document index not found expected 404, got %d", rr.Code)
	}

	// Invalid JSON
	h.engines["idx"] = engine.NewSearchEngine([]string{"name"}, nil, map[string]bool{"year": true}, 10)
	req = httptest.NewRequest(http.MethodPost, "/document?indexName=idx", strings.NewReader("{bad json}"))
	req.Header.Set("Content-Type", "application/json")
	rr = httptest.NewRecorder()
	h.AddOrUpdateDocument(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("POST /document invalid JSON expected 400, got %d", rr.Code)
	}

	// Missing document
	req = httptest.NewRequest(http.MethodPost, "/document?indexName=idx", strings.NewReader(`{"indexName":"idx"}`))
	req.Header.Set("Content-Type", "application/json")
	rr = httptest.NewRecorder()
	h.AddOrUpdateDocument(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("POST /document missing document expected 400, got %d", rr.Code)
	}

	// Missing id inside document
	req = httptest.NewRequest(http.MethodPost, "/document?indexName=idx", strings.NewReader(`{"document":{"name":"x"}}`))
	req.Header.Set("Content-Type", "application/json")
	rr = httptest.NewRecorder()
	h.AddOrUpdateDocument(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("POST /document missing id expected 400, got %d", rr.Code)
	}
}

func TestDeleteDocumentHandler_Errors(t *testing.T) {
	h := NewHTTP()

	// Method not allowed
	req := httptest.NewRequest(http.MethodPost, "/document?indexName=idx&id=1", nil)
	rr := httptest.NewRecorder()
	h.DeleteDocument(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /document (delete) expected 405, got %d", rr.Code)
	}

	// Missing indexName
	req = httptest.NewRequest(http.MethodDelete, "/document?id=1", nil)
	rr = httptest.NewRecorder()
	h.DeleteDocument(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("DELETE /document missing indexName expected 400, got %d", rr.Code)
	}

	// Missing id
	req = httptest.NewRequest(http.MethodDelete, "/document?indexName=idx", nil)
	rr = httptest.NewRecorder()
	h.DeleteDocument(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("DELETE /document missing id expected 400, got %d", rr.Code)
	}

	// Index not found
	req = httptest.NewRequest(http.MethodDelete, "/document?indexName=nope&id=1", nil)
	rr = httptest.NewRecorder()
	h.DeleteDocument(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("DELETE /document index not found expected 404, got %d", rr.Code)
	}
}

func TestDocumentEndpoints_E2E_AddUpdateDeleteSearch(t *testing.T) {
	h := NewHTTP()

	// 1) Create index with indexFields=["name"] and filter=["year"]
	createBody := `{"indexName":"testidx","indexFields":["name"],"filters":["year"],"resultCount":10}`
	req := httptest.NewRequest(http.MethodPost, "/create-index", strings.NewReader(createBody))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h.CreateIndex(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create-index expected 201, got %d body=%s", rr.Code, rr.Body.String())
	}

	// helper: POST /document
	postDoc := func(doc map[string]interface{}) *httptest.ResponseRecorder {
		b, _ := json.Marshal(map[string]interface{}{"document": doc})
		r := httptest.NewRequest(http.MethodPost, "/document?indexName=testidx", bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.AddOrUpdateDocument(rec, r)
		return rec
	}

	// helper: DELETE /document
	delDoc := func(id string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodDelete, "/document?indexName=testidx&id="+id, nil)
		rec := httptest.NewRecorder()
		h.DeleteDocument(rec, r)
		return rec
	}

	// helper: GET /search
	search := func(q string) map[string]interface{} {
		r := httptest.NewRequest(http.MethodGet, "/search?index=testidx&q="+q, nil)
		rec := httptest.NewRecorder()
		h.Search(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("search %q expected 200, got %d body=%s", q, rec.Code, rec.Body.String())
		}
		var resp map[string]interface{}
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatalf("decode search resp: %v", err)
		}
		return resp
	}

	// helper: extract returned doc IDs from /search response
	// response shape:
	// { "response": { "docs": [ { "id": "...", "data": {...}, "score": ... }, ... ] } }
	extractIDs := func(searchResp map[string]interface{}) []string {
		respObj, ok := searchResp["response"].(map[string]interface{})
		if !ok {
			return nil
		}
		docsAny, ok := respObj["docs"].([]interface{})
		if !ok {
			return nil
		}
		out := make([]string, 0, len(docsAny))
		for _, d := range docsAny {
			m, _ := d.(map[string]interface{})
			if m == nil {
				continue
			}
			if id, ok := m["id"].(string); ok {
				out = append(out, id)
			}
		}
		sort.Strings(out)
		return out
	}

	assertIDs := func(got []string, exp ...string) {
		t.Helper()
		sort.Strings(exp)
		if len(got) != len(exp) {
			t.Fatalf("ids mismatch: got=%v exp=%v", got, exp)
		}
		for i := range got {
			if got[i] != exp[i] {
				t.Fatalf("ids mismatch: got=%v exp=%v", got, exp)
			}
		}
	}

	// 2) Add documents
	rec := postDoc(map[string]interface{}{"id": "1", "name": "Sunny Rio", "year": "2020"})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /document doc1 expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	rec = postDoc(map[string]interface{}{"id": "2", "name": "Rio Nights", "year": "2021"})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /document doc2 expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	rec = postDoc(map[string]interface{}{"id": "3", "name": "Cloudy Day", "year": "2021"})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /document doc3 expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 3) Search verifies initial state
	ids := extractIDs(search("sunny"))
	assertIDs(ids, "1")

	ids = extractIDs(search("rio"))
	assertIDs(ids, "1", "2")

	// 4) Update doc2: remove "rio", add "sunny"
	rec = postDoc(map[string]interface{}{"id": "2", "name": "Sunny Days", "year": "2021"})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /document doc2 update expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}

	ids = extractIDs(search("rio"))
	assertIDs(ids, "1")

	ids = extractIDs(search("sunny"))
	assertIDs(ids, "1", "2")

	// 5) Delete doc1 and verify it disappears
	rec = delDoc("1")
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /document doc1 expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}

	ids = extractIDs(search("rio"))
	assertIDs(ids) // empty

	ids = extractIDs(search("sunny"))
	assertIDs(ids, "2")

	// 6) Add doc4 and verify it shows up
	rec = postDoc(map[string]interface{}{"id": "4", "name": "Rio Sunny", "year": "2022"})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /document doc4 expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}

	ids = extractIDs(search("rio"))
	assertIDs(ids, "4")

	ids = extractIDs(search("sunny"))
	assertIDs(ids, "2", "4")

	// 7) Delete non-existing should still succeed with deleted=false
	rec = delDoc("does-not-exist")
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /document non-existing expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var delResp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&delResp); err != nil {
		t.Fatalf("decode delete resp: %v", err)
	}
	if d, ok := delResp["deleted"].(bool); ok {
		if d {
			t.Fatalf("expected deleted=false for non-existing doc")
		}
	}
}

func TestCompactIndexHandler_Errors(t *testing.T) {
	h := NewHTTP()
	h.engines["idx"] = engine.NewSearchEngine([]string{"name"}, nil, nil, 10)

	rr := httptest.NewRecorder()
	h.CompactIndex(rr, httptest.NewRequest(http.MethodGet, "/compact-index?indexName=idx", nil))
	if rr.Code != http.StatusMethodNotAllowed || rr.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("GET: status %d Allow %q, want 405 POST", rr.Code, rr.Header().Get("Allow"))
	}
	for target, want := range map[string]int{
		"/compact-index":                    http.StatusBadRequest,
		"/compact-index?indexName=bad/name": http.StatusBadRequest,
		"/compact-index?indexName=missing":  http.StatusNotFound,
	} {
		rr := httptest.NewRecorder()
		h.CompactIndex(rr, httptest.NewRequest(http.MethodPost, target, nil))
		if rr.Code != want {
			t.Errorf("POST %s: status %d, want %d body=%s", target, rr.Code, want, rr.Body.String())
		}
	}
}

func TestCompactIndexHandler_Success(t *testing.T) {
	h := NewHTTP()
	sec := engine.NewSearchEngine([]string{"name"}, nil, nil, 10)
	sec.Index([]map[string]interface{}{
		{"id": "1", "name": "alpha"}, {"id": "2", "name": "beta"}, {"id": "3", "name": "gamma"},
	})
	sec.DeleteDocument("1")
	_ = sec.AddOrUpdateDocument(map[string]interface{}{"id": "2", "name": "beta two"})
	h.engines["idx"] = sec

	rr := httptest.NewRecorder()
	h.CompactIndex(rr, httptest.NewRequest(http.MethodPost, "/compact-index?indexName=idx", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d body=%s", rr.Code, rr.Body.String())
	}
	var resp CompactIndexResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp.Status != "success" || resp.IndexName != "idx" || resp.ActiveDocs != 2 || resp.RemovedVersions != 2 || resp.Duration == "" {
		t.Fatalf("unexpected response: %+v", resp)
	}

	rr = httptest.NewRecorder()
	h.ListIndexes(rr, httptest.NewRequest(http.MethodGet, "/list-indexes", nil))
	var list ListIndexesResponse
	_ = json.NewDecoder(rr.Body).Decode(&list)
	if len(list.Indexes) != 1 || list.Indexes[0].DeletedVersions != 0 || list.Indexes[0].ActiveDocs != 2 {
		t.Fatalf("list-indexes after compact: %+v", list.Indexes)
	}
	assertEngineSearchIDs(t, mustEngineSearch(t, sec, "two", nil), "2")
}
