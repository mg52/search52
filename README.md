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

### MusicBrainz 5 M HTTP load test

Environment: Apple M1 Pro, darwin/arm64, Go 1.27.3, `GOMAXPROCS=10`.

Dataset: 5 000 000 unique English studio-recording MusicBrainz documents (`id` as random UUID, `artist`, `album`, `song`, `year`). Result size: 100. Prefix map cap: 64 terms per prefix (`MaxPrefixTerms` default). Multi-term last-token prefix expansion is adaptive: 50 completions for 1-2 chars, 40 for 3-5 chars, and 30 after that. Query vocabulary: all unique tokens extracted from the same indexed text fields. Single-term queries are 65% prefix, 20% exact, 15% misspelled; multi-term queries use 2-4 tokens, 10% have one misspelled token, and the last token is prefix-truncated 25% of the time. `-mode-mix balanced` sends equal traffic to Single/NoFilter, Single/Filter, Multi/NoFilter, and Multi/Filter.

Index/load summary:

| Metric | Value |
|---|---:|
| Documents indexed | 5 000 000 |
| JSON file size | 754 MB |
| Vocabulary size | All unique tokens from `song`, `artist`, `album` (862 386) |
| Filtered field | `year` |
| Total index time | 35.4 s |

HTTP load-test results:

100 000 queries (25 000 per mode) were sent by 16 workers in 18.071s of wall time (5533.6 RPS overall, 1383.4 RPS per mode). Server RSS after indexing was ~8.7 GB.

| Scope | avg | p50 | p95 | p99 |
|---|---:|---:|---:|---:|
| Overall | 2.87ms | 1.19ms | 8.52ms | 24.87ms |
| Single / NoFilter | 1.99ms | 1.07ms | 6.62ms | 14.81ms |
| Single / Filter | 2.04ms | 1.05ms | 6.99ms | 15.59ms |
| Multi / NoFilter | 5.53ms | 1.65ms | 16.71ms | 70.20ms |
| Multi / Filter | 1.92ms | 1.09ms | 6.18ms | 13.26ms |

### In-process benchmark

This benchmark runs entirely inside the Go process: it loads a JSON dataset, builds the engine in memory, warms up query paths, and measures search latency without HTTP/network overhead.

#### 1 M docs — heap delta ~800 MB

| Mode | avg | p50 | p99 | B/op | allocs/op |
|---|---:|---:|---:|---:|---:|
| SingleTerm / NoFilter | 29.4 µs | 21.2 µs |  88.9 µs | 14 136 | 10 |
| SingleTerm / Filter   |  8.8 µs |  6.6 µs |  26.1 µs |  3 457 | 13 |
| MultiTerm  / NoFilter | 16.6 µs | 12.9 µs |  73.2 µs |  2 831 | 25 |
| MultiTerm  / Filter   | 12.7 µs | 12.1 µs |  32.8 µs |  2 862 | 27 |

#### 5 M docs — heap delta ~2 773 MB

| Mode | avg | p50 | p99 | B/op | allocs/op |
|---|---:|---:|---:|---:|---:|
| SingleTerm / NoFilter | 67.7 µs | 40.4 µs | 318.6 µs | 14 148 | 10 |
| SingleTerm / Filter   | 53.3 µs | 36.5 µs | 230.7 µs |  6 715 | 13 |
| MultiTerm  / NoFilter | 82.0 µs | 41.8 µs | 594.6 µs |  3 472 | 25 |
| MultiTerm  / Filter   | 46.9 µs | 43.0 µs | 173.9 µs |  3 492 | 27 |

Filter queries are faster than no-filter equivalents because the bitset pre-prunes the candidate set before the posting-list scan.

Bench tooling documentation lives in [cmd/bench/README.md](cmd/bench/README.md)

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

Every document is tokenized from the configured `IndexFields`. Tokenization lowercases the text, strips every non-ASCII-alphanumeric character, and drops a fixed stop-word list (`a`, `the`, `and`). Index fields can optionally define `fieldWeights`; missing weights default to `1`, while the HTTP API rejects non-positive weights. Each token receives a normalized score based on its field weight, so a token from a field with weight `3` is worth three times a token from a field with weight `1` while keeping the document's total score budget roughly stable. If the same token appears multiple times its scores are summed, so denser matches rank higher. `DataMap` is the primary posting-list and ranking structure used by the search hot path.

### 2. Internal IDs and Tombstones

Documents are identified internally by a monotonically increasing `uint32`:

| Map | Purpose |
|---|---|
| `ExternalToInternal` | caller's string ID → current internal ID (active docs only) |
| `InternalToExternal` | internal ID → caller's string ID (active docs only) |
| `Documents` | internal ID → raw field map (active docs only) |
| `DocDeleted` | tombstoned internal ID → true |

**Update / delete semantics**: updating a document assigns a new internal ID for the new version; deleting removes it outright. In both cases the old internal ID is **eagerly removed** from `Documents`, `ExternalToInternal`, and `InternalToExternal`, and is recorded in `DocDeleted`. The doc-level maps therefore only ever hold live records — `storedDocs` always equals `activeDocs`.

What is *not* cleaned up eagerly are the old version's entries in the inverted index (`DataMap`) and filter bitsets (`FilterBits`); removing a single ID from every posting list is too expensive, so those stale entries linger and are skipped at scan time via the `DocDeleted` tombstone. `len(DocDeleted)` is the count of versions awaiting reclaim and is surfaced as `deletedVersions` in the list-indexes response. Because there is no compaction, stale entries stay until the index is recreated, so memory grows with every update or delete.

### 3. Prefix and Fuzzy Matching

At index time, every new term seeds two auxiliary structures:

- **`Prefix map[string][]string`** — maps every prefix of a term to a list of up to 64 completions (`MaxPrefixTerms`, env `SEARCH52_MAX_PREFIX_TERMS`), filled in term insertion order. Lookup is a single map read — O(1). At query time the first 3 completions are used for single-term prefix search. Multi-term search uses an adaptive prefix count for the last token: 50 completions for 1-2 chars, 40 for 3-5 chars, and 30 after that.
- **`SymSpell`** — a Levenshtein-distance index used for fuzzy suggestions when the query token has no prefix candidates (i.e. it is not a known prefix of any indexed term). Only terms with length ≥ 4 are added to SymSpell to avoid noise from very short tokens.

Single-term search includes the exact term when it exists, then adds prefix candidates (up to 3). If there are no prefix candidates and no exact term, it falls back to SymSpell suggestions. Multi-term search applies exact + fuzzy expansion on all-but-last tokens, and exact + adaptive prefix expansion on the last token (the partially-typed word).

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
- Index writes (`InsertDocs`, `BuildDocumentIndex`, `AddOrUpdateDocument`) hold **`Lock`** — exclusive, blocks new readers until the write completes.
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

The response includes every in-memory index and its document counts. `activeDocs` is the current live record count; `storedDocs` is the number of documents materialised in memory (always equal to `activeDocs`, since tombstoned versions are removed eagerly); `deletedVersions` is the number of stale posting/bitset versions left behind by updates and deletes (`len(DocDeleted)`).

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

### 10. Health Check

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
