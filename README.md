![build](https://github.com/mg52/search52/actions/workflows/go.yml/badge.svg)

# In-Memory Search Engine

A lightweight, fast, in-memory inverted-index search engine with HTTP handlers. 

## Features

- **Full-text indexing** on arbitrary JSON documents  
- **Prefix & fuzzy matching** — prefix map for instant completions + SymSpell for Levenshtein fuzzy suggestions  
- **Filters** on arbitrary document fields (OR within a field, AND across fields)  
- **HTTP API** for index creation, search, single-doc upsert/delete, bulk add  
- **Persistance** - `save-index` / `load-index` to write an index to disk and restore it 
- **Docker-ready** — runs as an unprivileged user  

---

## Benchmarks

Both take only the dataset path; all other settings are variables at the top of each file. Queries are 65 % exact, 25 % prefix, 10 % fuzzy; multi-term queries use 2–4 words from one real document.

- **Data:** 5 M MusicBrainz docs; fields `song`, `artist`, `album`; filter `year`; result size 100
- **Env:** Apple M1 Pro, Go 1.27.3, `GOMAXPROCS=10`

100 000 HTTP requests from 16 workers, spread evenly over the four modes: 4 535 RPS. Index time 44.1 s.

| Mode | avg | p50 | p95 | p99 |
|---|---:|---:|---:|---:|
| Overall           | 3.46 ms | 1.26 ms |  8.76 ms |  28.32 ms |
| Single / NoFilter | 1.90 ms | 1.04 ms |  6.34 ms |  13.49 ms |
| Single / Filter   | 2.04 ms | 1.09 ms |  6.79 ms |  14.45 ms |
| Multi / NoFilter  | 7.86 ms | 1.77 ms | 20.34 ms | 115.15 ms |
| Multi / Filter    | 2.05 ms | 1.24 ms |  6.14 ms |  13.18 ms |


```bash
go run ./cmd/bench/http data/musicbrainz_5m.json        # HTTP; needs a running service (ADMINKEY=bench-key)
go run ./cmd/bench/inprocess data/musicbrainz_5m.json   # engine.Search, no HTTP
```


---

## Quickstart

### Run Locally

```bash
export ADMINKEY='local-dev-key'
go run ./cmd/service
```

The API service listens on `:8080`. A small admin UI listens on `:8081`.

Open the admin UI:

```text
http://localhost:8081
```

Enter the same `ADMINKEY` value in the UI header before creating indexes or writing documents. Read-only actions such as listing indexes, search, and health checks do not require the key.

### Docker

```bash
docker build -t searchengine:latest .

docker run -d \
  -p 8080:8080 \
  -p 8081:8081 \
  -e ADMINKEY='change-me' \
  -v search52-data:/data \
  --name searchengine \
  searchengine:latest
```

---

## How It Works

### 1. Inverted Index

```go
DataMap map[string]map[uint32]int
// term → internalDocID → score
```

Every document is tokenized from the configured `IndexFields`. Tokenization lowercases the text, splits it on whitespace and on `/`, `,`, `;`, `:`, `|`, strips all other punctuation inside a word (`don't` → `dont`, `wi-fi` → `wifi`), keeps letters and digits of every script, and drops a fixed stop-word list (`a`, `the`, `and`). Index fields can optionally define `fieldWeights`; missing weights default to `1`, while the HTTP API rejects non-positive weights. Each token receives a normalized score based on its field weight, so a token from a field with weight `3` is worth three times a token from a field with weight `1` while keeping the document's total score budget roughly stable. If the same token appears multiple times its scores are summed, so denser matches rank higher. `DataMap` is the primary posting-list and ranking structure used by the search hot path.

### 2. Internal IDs, Updates and Deletes

Documents are identified internally by a monotonically increasing `uint32`:

| Map | Purpose |
|---|---|
| `ExternalToInternal` | caller's string ID → current internal ID (active docs only) |
| `InternalToExternal` | internal ID → caller's string ID (active docs only) |
| `Documents` | internal ID → raw field map (active docs only) |

**Update / delete semantics**: a write removes the old version completely. The stored document is tokenized again to find its terms (before the lock is taken), then its internal ID is erased from those posting lists, the filter bitsets and the ID maps. A term no document uses any more also leaves `termSet`, `Prefix` and SymSpell. An update indexes the new version under a new internal ID and erases the old one under the same lock, so a search always sees exactly one of them.

Internal IDs are not reused, Go maps keep their memory after deletes, and a term that did not fit in a full `Prefix` bucket is not added when a slot frees up. `POST /compact-index` rebuilds the index to reclaim all three. The number of IDs retired since the last compaction is surfaced as `deletedVersions` in the list-indexes response.

### 3. Prefix and Fuzzy Matching

At index time, every new term seeds two auxiliary structures:

- **`Prefix map[string][]string`** — maps every prefix of a term to a list of up to 200 completions (`MaxPrefixTerms`, env `SEARCH52_MAX_PREFIX_TERMS`), filled in term insertion order. Lookup is a single map read — O(1). At query time the bucket is ranked by document frequency (most common first, ties alphabetical): single-term search keeps the top 3 (`SEARCH52_SINGLE_TERM_MAX_PREFIX_TOKENS`), multi-term search keeps the top 50 for the last token (`SEARCH52_MULTI_TERM_MAX_PREFIX_TOKENS`).
- **`SymSpell`** — a symmetric-delete index (one deletion on each side) used for fuzzy suggestions when the query token has no prefix candidates (i.e. it is not a known prefix of any indexed term). Only terms with length ≥ 4 are added to SymSpell to avoid noise from very short tokens. It catches every edit-distance-1 typo (insert, delete, substitute) plus adjacent transpositions, but it is **not** strictly Levenshtein ≤ 1: two words that share a single-deletion variant also match even when their real distance is 2 (e.g. `bcd` → `abc`, both reduce to `bc`).

Single-term search includes the exact term when it exists, then adds prefix candidates (up to 3). If filters are set and those candidates do not fill the result page, the search is repeated with every stored completion of the prefix. If there are no prefix candidates and no exact term, it falls back to SymSpell suggestions. Fuzzy candidates are ranked at query time by document frequency (most common term first, ties alphabetical) before the per-query cap is applied. Up to 30 candidates are collected per token (`MaxFuzzyTerms`, env `SEARCH52_MAX_FUZZY_TERMS`); single-term search keeps the top 2 (`SEARCH52_SINGLE_TERM_MAX_FUZZY_TOKENS`), multi-term search keeps all of them. Multi-term search applies exact + fuzzy expansion on all-but-last tokens, and exact + prefix expansion on the last token (the partially-typed word); if the last token is neither a term nor a prefix, it falls back to fuzzy. If the top 50 completions do not fill the result page, the search is repeated with every stored completion of the last token.

### 4. Bitset Filters

Filter fields (e.g. `year`) are stored as permanent per-value bitsets instead of per-query maps:

```go
FilterBits map[string][]uint64
// "year:2020" → []uint64  (bit i set ↔ internalDocID i matches)
```

At index time each matching internal ID flips one bit: `bits[id>>6] |= 1 << (id&63)`. At query time a single bit test replaces a map lookup:

```
filterBitTest(allowed, id)  →  bits[id>>6] & (1<<(id&63)) != 0
```

**Memory**: ~1.25 MB per filter value per 1 M documents, paid once at index time.  
**Per-query allocation**: zero for the common case (single field, single value) — `applyFilterLocked` returns a direct slice reference into `se.FilterBits` with no copy.

Multi-value filters within one field are ORed (bitwise union); multiple fields are ANDed (bitwise intersection). Both operations produce a new `[]uint64` and are O(N/64) where N is the highest internal ID.

### 5. Top-k Extraction with a Specialized Min-Heap

Search maintains a bounded min-heap of the top-k candidates:

```go
type internalHit struct { id uint32; score int }
```

The heap operations (`heapPushHit`, `heapReplaceTop`, `siftDownHit`) are inlined directly over `[]internalHit` with no interface dispatch or boxing — unlike `container/heap` which boxes every element into `any`. At k = 100 this saves ~200 allocations per query.

**Fill phase**: while `len(h) < k`, push every passing candidate. Once full, replace the root only when `candidate.score > h[0].score` (the current minimum).

**Extraction phase**: repeated inline heap-pop fills the result slice from the last index down, yielding results in descending score order without an extra sort pass.

### 6. Concurrency and Zero-Copy Filter Resolution

The engine uses a single `sync.RWMutex` plus a lock-free `termSet`:

- All search paths hold **`RLock`** — unlimited concurrent readers, no blocking between searches.
- Index writes (`Index`, `AddOrUpdateDocument`, `DeleteDocument`) hold **`Lock`** — exclusive, blocks new readers until the write completes.
- A separate **write mutex** serializes all writes and `Compact`. Searches never take it, so a compaction holds back writes but not searches.
- **`termSet sync.Map`** — a lock-free set of every indexed term. `SingleTermSearch` and `MultiTermSearch` check exact-term existence here before acquiring `RLock`, avoiding a mutex round-trip for the common case.

`SingleTermSearchLoop` and `MultiTermSearchLoop` acquire `RLock` **once at the top** and hold it across both filter resolution and the posting-map scan:

```
RLock acquired
  └─ applyFilterLocked()   →  returns direct []uint64 reference (no copy)
  └─ posting-map scan      →  filterBitTest reads from same reference
RLock released
```

For the common case (single field, single value), `applyFilterLocked` returns a slice header pointing directly into `se.FilterBits` with zero allocation.

### 7. Multi-Term Search: Anchor-Group Strategy

Multi-term queries use a boolean AND-across-groups, OR-within-group model. A "group" is a set of synonyms or expansions for one query token.

Rather than intersecting all groups eagerly, the engine picks the **smallest group** (fewest total posting entries) as the anchor and iterates only its candidates. For each candidate it checks membership in every other group with a map lookup — O(1) per group. This avoids materialising a full intersection set and keeps multi-term search fast even when individual terms are common.

Score for a matching document is the sum of its scores across all matched groups.

---

## HTTP API

All endpoints return JSON and use HTTP status codes (`201 Created`, `200 OK`, `400 Bad Request`, `404 Not Found`, `405 Method Not Allowed`, `409 Conflict`, `504 Gateway Timeout`, `500 Internal Server Error`). Error responses have a fixed schema:

```json
{
  "status": "error",
  "statusCode": 400,
  "error": "message"
}
```

Input validation is intentionally strict: index/filter/field names may contain only letters, numbers, `_`, `-`, and `.` (names made only of dots, such as `.` or `..`, are rejected); unknown JSON fields are rejected; `resultCount` must be between 1 and 10 000; search queries are capped at 512 characters; filter strings are capped at 2 048 characters; individual filter values are capped at 256 characters; JSON request bodies are capped at 1 MiB except single-document writes, which allow 5 MiB; bulk uploads allow up to 1 GiB.

Mutating endpoints require an admin key. Set `ADMINKEY` in the service environment and send the same value with the `X-Admin-Key` header. Missing or wrong keys return `401 Unauthorized`.

Protected endpoints:

- `POST /create-index`
- `POST /add-to-index`
- `POST /document`
- `DELETE /document`
- `POST /save-index`
- `POST /load-index`
- `DELETE /delete-index`
- `POST /compact-index`

Read-only endpoints (`/list-indexes`, `/search`, `/health`) do not require the key.

The admin UI port exposes the same API under `/api/...`, for example `/api/create-index` and `/api/search`.

### 1. Create Index

```bash
curl -X POST http://localhost:8080/create-index \
  -H 'Content-Type: application/json' \
  -H 'X-Admin-Key: local-dev-key' \
  -d '{
    "indexName":   "products",
    "indexFields": ["name", "tags"],
    "fieldWeights": { "name": 3, "tags": 1 },
    "filters":     ["year"],
    "resultCount": 10
  }'
```

### 2. List Indexes

```bash
curl http://localhost:8080/list-indexes
```

The response includes every in-memory index and its document counts. `activeDocs` is the current live record count; `storedDocs` is the number of documents materialised in memory (always equal to `activeDocs`, since old versions are removed immediately); `deletedVersions` is the number of versions replaced or deleted since the last compaction.

```json
{
  "status": "success",
  "statusCode": 200,
  "total": 1,
  "indexes": [
    {
      "name": "products",
      "activeDocs": 2,
      "storedDocs": 2,
      "deletedVersions": 1,
      "indexFields": ["name", "tags"],
      "filters": ["year"],
      "resultCount": 10
    }
  ]
}
```

### 3. Bulk Add to Index

```bash
curl -X POST 'http://localhost:8080/add-to-index?indexName=products' \
  -H 'X-Admin-Key: local-dev-key' \
  -F 'file=@docs.json'
```

The uploaded file can be either a JSON array of objects or a CSV file with a header row. Every document should include an `id` field; documents without a usable `id` are skipped by the indexer.

JSON example:

```json
[
  { "id": "1", "name": "foo", "tags": ["a", "b"], "year": "2020" },
  { "id": "2", "name": "bar", "tags": ["c"],       "year": "2021" }
]
```

CSV example:

```csv
id,name,tags,year
1,foo,a b,2020
2,bar,c,2021
```

### 4. Search

```bash
# Simple query
curl 'http://localhost:8080/search?index=products&q=laptop'

# With a single filter
curl 'http://localhost:8080/search?index=products&q=laptop&filter=year:2020'

# With multiple filters (AND across fields, OR within a field)
curl 'http://localhost:8080/search?index=products&q=laptop&filter=year:2020,year:2021,category:electronics'
```

| Param | Description |
|---|---|
| `index` | Index name |
| `q` | Search query (single or multi-term) |
| `filter` | Comma-separated `field:value` pairs |

Search requests use a 10 second context timeout. If a query exceeds that budget, the endpoint returns `504 Gateway Timeout`.

### 5. Add or Update Single Document

```bash
curl -X POST 'http://localhost:8080/document?indexName=products' \
  -H 'Content-Type: application/json' \
  -H 'X-Admin-Key: local-dev-key' \
  -d '{
    "document": { "id": "14", "name": "New Name", "tags": ["x"], "year": "2021" }
  }'
```

`indexName` can also be sent in the JSON body instead of the query string.

### 6. Delete Single Document

```bash
curl -X DELETE 'http://localhost:8080/document?indexName=products&id=14' \
  -H 'X-Admin-Key: local-dev-key'
```

### 7. Save Index

`POST /save-index?indexName=products` writes a snapshot into the data directory (`SEARCH52_INDEX_DATA_DIR`, default `./data`). Two files are written, with a UTC timestamp:

- `index_<indexName>_<YYYYMMDDHHMMSS>.json` — the index definition (same fields as `create-index`)
- `documents_<indexName>_<YYYYMMDDHHMMSS>.json` — a JSON array of the active documents

Only a short read lock is held to copy document references; encoding and disk writes run outside the engine lock, so searches and writes continue while saving. Files are written to a temp name and renamed, documents first.

```json
{"status":"success","statusCode":200,"indexName":"products","indexFile":"index_products_20261122144532.json","documentsFile":"documents_products_20261122144532.json","savedDocs":3,"duration":"1.2ms","durationMs":1}
```

### 8. Load Index

`POST /load-index?indexName=products[&timestamp=20261122144532]` recreates the index from a snapshot (newest one when `timestamp` is omitted). It returns `409` if the index already exists and `404` if no snapshot is found. The index is built off to the side and only becomes visible when complete, so other indexes keep serving and no one sees a half-loaded index. Files are validated with the same rules as `create-index`.

### 9. Delete Index

`DELETE /delete-index?indexName=products` removes the index and all its documents from memory. Only the registry entry is removed under a brief lock: searches, updates and bulk adds already running on that index finish normally (a write that lands after the delete is discarded with the index), and other indexes are not affected. Saved snapshots on disk are not deleted. Returns `404` if the index does not exist.

### 10. Compact Index

`POST /compact-index?indexName=products` rebuilds the index from its live documents to reclaim the memory left by updates and deletes (`deletedVersions` in list-indexes goes to 0). Search results do not depend on it, except for terms that did not fit in a full prefix bucket. Searches keep running on the old data during the rebuild and only pause for a final pointer swap; document writes to this index wait until compaction finishes, so none are lost. Peak memory is roughly two copies of the index. Returns `404` if the index does not exist.

```json
{"status":"success","statusCode":200,"indexName":"products","activeDocs":1000000,"removedVersions":100000,"duration":"10.179186917s","durationMs":10179}
```

### 11. Health Check

```bash
curl http://localhost:8080/health
```

```json
{ "status": "ok", "statusCode": 200, "duration": "5µs", "durationMs": 0 }
```

---

## Admin UI

Start the service and open:

```text
http://localhost:8081
```

The admin UI runs on a separate port and shares the same in-memory engine instance as the API server. It can:

- list indexes and active document counts
- create an index
- add or update a single JSON document
- delete a single document by ID
- run search queries with optional filters
- save an index to disk and load it back
- delete an index

The UI port can be changed with `SEARCH52_ADMIN_ADDR`; the API port can be changed with `SEARCH52_API_ADDR`.

Mutating UI actions require the same `ADMINKEY` used by the server. Enter it in the password field in the UI header; the browser stores it in local storage and sends it as `X-Admin-Key` for protected requests.

---

## Testing

```bash
# Run all tests
go test -count=1 ./...

# With race detection
go test -race -count=1 ./...

# With filtered coverage
./scripts/coverage.sh coverage.out
go tool cover -func=coverage.out
```

---

## License

MIT © mg52
