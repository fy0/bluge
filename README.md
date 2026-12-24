# ![Bluge](docs/bluge.png) Bluge

[![PkgGoDev](https://pkg.go.dev/badge/github.com/fy0/bluge)](https://pkg.go.dev/github.com/fy0/bluge)
[![Tests](https://github.com/fy0/bluge/workflows/Tests/badge.svg?branch=master&event=push)](https://github.com/fy0/bluge/actions?query=workflow%3ATests+event%3Apush+branch%3Amaster)
[![Lint](https://github.com/fy0/bluge/workflows/Lint/badge.svg?branch=master&event=push)](https://github.com/fy0/bluge/actions?query=workflow%3ALint+event%3Apush+branch%3Amaster)

modern text indexing in go - [blugelabs.com](https://www.blugelabs.com/)

## Installation

The module is published directly from this repository and does not require a
`replace` directive:

```console
go get github.com/fy0/bluge@master
```

```go
import "github.com/fy0/bluge"
```

[Search best practices](docs/search-best-practices.en.md) · [中英文检索最佳实践](docs/search-best-practices.md) · [中文示例与标注集](docs/chinese-search.md) · [发布体积与索引兼容性](docs/text-binary-size-20261213.md)

## About This Branch

This branch is a performance- and correctness-focused fork of the official
Bluge v0.2.2 baseline (`5741419`).  It keeps the public document, writer, and
query APIs familiar while replacing the segment implementation and optimizing
the indexing and search hot paths.

### Search And Storage Scenarios

| Scenario | API or backend | Storage and lifecycle |
|---|---|---|
| Text search | `Writer` / `Reader` | BM25 indexing and search with a portable Go decoder and optional amd64 AVX2 acceleration. No native library required. |
| Vector search and independent embedding models | `Collection` | One shared BM25 corpus with named vector spaces, independent publication, and a choice of `usearch` (HNSW) or `flat` (exact search). |
| Single-directory chunk search | `EmbeddedUSearchVectorBackend` | Text and vectors share segment snapshots; `WithFlatThreshold` enables exact search (`f32`/`sq8`) for small segments. |

For practical backend (`Flat` vs `Embedded USearch` vs `Collection`) and quantization (`SQ8`, `I8` with $L_\infty$ Cosine bypass, `BF16`/`F16`, `B1 + SQ8 Rescore`) selection guidelines with benchmarks, see [ADR-001: Vector Storage & Quantization Selection Guide](docs/adr-001-vector-storage-and-quantization.md).

### Performance Comparison

The following tables summarize the latest recorded results for
`Current v2[2026.10]`. Each workload lists its measurement conditions and date.

#### Text Indexing And BM25

The cross-engine comparison uses 1,547,580 documents, 176.24 MiB of body text,
ordinary safe writers with batches of 1,000, and score-descending Top-5
`LOCATION` searches. All measurements use Windows/amd64 on the same machine.
The current branch was remeasured on 2026-10-18 at `1df08ad`: build time,
throughput, and index size are three-run means; memory values are the highest
after-batch Go heap samples across those runs. Query values are medians from
ten fresh processes with 20 resident searches each, after one unmeasured
warm-up process. Other engines retain their July 2026 baselines.

| Metric | Current v2[2026.10] | Bluge Official | Bleve v2.5.7 |
|---|---:|---:|---:|
| Writer configuration | ordinary, batch 1,000 | ordinary, batch 1,000 | scorch, batch 1,000 |
| Indexing time | **1m56.025s average** | 2m39.744s | 2m25.974s |
| Throughput | **13,341 docs/s** | 9,688 docs/s | 10,602 docs/s |
| Fresh `LOCATION` lifecycle | **6.403 ms** | 39 ms | 35 ms |
| Resident `LOCATION` median | **1.666 ms** | 30.1 ms | 16.6 ms |
| Peak Go `Alloc` | 77.80 MiB | **71.71 MiB** | 78.53 MiB |
| Peak Go `Sys` | 113.71 MiB | **101.14 MiB** | 108.46 MiB |
| Final index size | **303.45 MiB average** | 475.40 MiB | 536.47 MiB |
| Release `.exe` size | **4.60 MiB / 4,819,456 bytes** | **4.60 MiB / 4,819,456 bytes** | 10.67 MiB / 11,192,320 bytes |

The [December executable size check](docs/text-binary-size-20261213.md)
rebuilt the same runner at `v0.10.0` and `019ad28`. It grew from 4.56 to
4.73 MiB (+175 KiB, 3.75%). The table above retains the October build.

On 100,000 [synthetic Chinese notes](docs/chinese-search.md), serial
OpenReader searches with exact totals and Top 10 took 0.948 ms by score
and 0.954 ms by score then ID. Bleve v2.5.7 took 2.819 and 3.403 ms.
These are medians of the 60 per-query medians.

The resident result depends on how many postings Block-Max can skip.
Replaying the October index scored 1,979 of 287,959 matches for `LOCATION`.
The [text search comparison](benchmarks/textsearch/README.md) measures how
Boolean queries, exact totals, weighted fields and ID tie-breaking change
this result against Bleve v2.5.7.
The [ID sorting experiments](docs/id-order-20261212.md) separate workloads
with many equal scores from mixed queries and test both ID directions.

The [posting and scoring experiments](docs/posting-windows-20261213.md)
cover v3 batch decoding, exact BM25 pruning and indexes with deletions.
Frequently reused terms in dense Boolean queries can benefit from
`bluge.DefaultConfig(path).WithPostingCacheBytes(8 << 20)`. This example
sets an estimated 8 MiB budget per active snapshot. The default is zero.
Entries retain raw frequencies and field lengths until the snapshot closes.
Measure the first query and the number of live snapshots before enabling it.

For large, multi-segment BM25 queries, `bluge.DefaultConfig(path).WithSearchParallelism(4)`
allows up to four workers per eligible query, including the caller. The default
is serial. Measure tail latency at your expected request concurrency before
enabling it. See the [parallel search report](docs/parallel-search-20261212.md)
for the Chinese notes comparison, fallback conditions and mixed-load results.

#### Improvement Ratios

Official Bluge is normalized to 100%. Query time uses the fresh lifecycle.
Lower percentages are better for time, size, and memory; higher percentages
are better for throughput.

| Engine | Query time | Index size | Binary size | Indexing time | Throughput | Peak `Alloc` | Peak `Sys` |
|---|---:|---:|---:|---:|---:|---:|---:|
| Bluge Official | 100% | 100% | 100% | 100% | 100% | 100% | 100% |
| **Current v2[2026.10]** | **16.42%** | **63.83%** | **100.00%** | **72.63%** | **137.70%** | 108.49% | 112.43% |
| Bleve v2.5.7 | 89.74% | 112.85% | 232.23% | 91.38% | 109.43% | 109.51% | 107.24% |

Relative to official Bluge, the current measurements have an 83.58% lower fresh
query lifecycle, a 36.17% smaller index, and 27.37% less indexing time, with
37.70% higher throughput.

#### LanceDB And zvec

| Metric | Current v2[2026.10] | LanceDB positions | LanceDB Match-only | zvec v0.5.1 adapter |
|---|---:|---:|---:|---:|
| Build time | **1m56.025s average** | 2m37.440s | **1m32.239s** | 13m6.275s |
| Throughput | **13,341 docs/s** | 9,830 docs/s | **16,778 docs/s** | 1,968 docs/s |
| Fresh `LOCATION` lifecycle | **6.403 ms** | 34 ms | 32.5 ms | 227 ms |
| Final directory | **303.45 MiB average** | 669.00 MiB | **242.95 MiB** | 1,549.43 MiB |

LanceDB Match-only omits token positions and phrase-query support. The zvec
adapter uses duplicate pre-tokenized fields and a compatibility vector.
External-engine figures retain the original single-run baselines; native RSS
and Go heap samples use different memory accounting. These tables compare
text indexing and search, with vector workloads reported separately below.

See the [October text benchmark report](docs/text-search-benchmark-20261018.md)
for current per-run data, raw logs, methodology, and reproduction commands, and
the [cross-engine source report](docs/data-simplification-v2-benchmark.md) plus
[official Bluge/Bleve baselines](docs/data-simplification-benchmark.md) for
the comparison measurements.

#### Multi-Model Collection

One shared text corpus with either one or two independent vector spaces:

| Metric | Current v2[2026.10], one model | Current v2[2026.10], two models |
|---|---:|---:|
| Final total file size | **8.37 MiB** | **15.52 MiB** |
| Query p50, per model | **0.0634 ms** | **0.0613 / 0.0633 ms** |
| Query p95, per model | **0.1027 ms** | **0.0952 / 0.1123 ms** |
| Total time for two update rounds | **253.2 ms** | **503.1 ms** |
| Reclamation after releasing the pinned reader | **5.4 ms** | **18.4 ms** |
| Recall@10, per model | **100%** | **100% / 99.6875%** |

Recorded for the 2026-10-17 report on Windows/amd64, Go 1.24.6,
`GOMAXPROCS=4`, using the same native DLL. Each model has 10,000 synthetic
128-dimension vectors, initially written in one batch, followed by two rounds
of 1% updates. Background merging is disabled; 32 queries per model are each
timed three times. Each configuration was measured once. The measurements
precede the final format cleanup and update/key-mapping follow-up changes
described in the report.

Collection loads selected model spaces, avoids constructing a full filter set
when all vectors match the text snapshot, and retains the current generation
plus generations pinned by readers. Vector publication writes a complete
generation; first load includes integrity checks and document-version reads.
These small synthetic workloads describe Collection storage and query behavior;
production scale and cross-engine ANN comparisons require separate measurements.

See the [Collection report](docs/collection-simplification-20261017.md) and
[machine-readable summary](docs/benchmarks/collection-simplification-20261017/summary.json)
for configurations, recall validation, and reproduction commands.

#### Embedded Vector Search

Embedded search reads stored identifiers for candidates that reach the global
Top-K or its cutoff tie group. Reader-bound prepared filters let repeated
queries reuse the same filter evaluation.

| Workload (26 segments, k=512) | Current v2[2026.10], median query time | Allocations/search |
|---|---:|---:|
| 27,000 docs, 64 dimensions, unfiltered | **9.38 ms** | 2,771 |
| 41,000 docs, 64 dimensions, unfiltered | **12.03 ms** | 2,772 |
| 27,000 docs, 1024 dimensions, unfiltered | **69.3 ms** | 2,781 |
| 27,000 docs, 64 dimensions, document-number filter | **11.29 ms** | 10,141 |

These synthetic workloads were measured on Windows/amd64 on 2026-09-14
through 2026-09-15. Times are medians of three process-level measurements:
100 iterations per process at 64 dimensions and 50 at 1024 dimensions.
The document-number filter matches one quarter of the corpus and includes
per-query filter evaluation. Timing depends on segment count, K, dimensions,
and filtering.

See the [embedded search report](docs/embedded-usearch-search-hot-path.md)
for all workloads, raw results, correctness checks, and reproduction commands.

### Branch Highlights

* **zapx-bluge v3 segment format** - the default backend is a text-focused
  adaptation of zapx. It does not require FAISS or cgo.
* **Exact Block-Max BM25 WAND** - high-cardinality terms persist 64-posting
  blocks with non-dominated frequency/raw-norm impacts.  Score-descending
  Top-N term and OR queries use exact block upper bounds and a raw collector;
  unsupported similarities, sorts, aggregations, explanations, locations, and
  low-cardinality-only terms retain the ordinary collection path.
* **Compact text storage** - stored fields are packed into Snappy-compressed
  blocks, integer posting chunks select raw or compressed encoding by size,
  and native numeric and document-value metadata use compact canonical forms.
* **Exact BM25 inputs** - the standard BM25 IDF formula is corrected and
  guarded against invalid statistics.  Segments persist exact per-field
  document counts and total term frequencies, including multi-valued fields.
* **Configured norms are preserved** - custom `DefaultSimilarity` and
  `PerFieldSimilarity` norm calculations survive segment creation, persistence,
  and merges.
* **Native Bluge document build path** - analyzed fields and token frequencies
  are exported directly into the segment builder.  Custom
  `segment.Document` implementations continue to use the compatibility path.
* **Faster ordinary Writer persistence** - a bounded set of newly persisted,
  read-only segments is reused instead of being immediately reopened and
  mmap'ed.  Reuse is capped at four segments and 8 MiB; persistence, fsync,
  snapshot atomicity, and crash recovery are unchanged.
* **Parallel OfflineWriter** - segment construction uses bounded parallelism,
  followed by bounded, multi-round merges that honor the configured merge
  fan-in.
* **Lower query overhead** - collection statistics are read directly from the
  segment, BM25 can score raw stored norms, single-term queries avoid redundant
  work, Block-Max skips non-competitive postings without scoring them, and the
  common score-descending Top-N path avoids generic sort-value construction.
* **Stable `_id` behavior** - `_id` remains stored, indexed, and available as a
  doc value by default.
* **32-bit coverage** - atomic counters used by the segment code are aligned
  and the core packages are tested with `GOARCH=386`.

### Writer Memory Tuning

For a disk-backed text writer on a 256 MB-class edge device, the following
is a measured starting point. It allows foreground writes and background
merges to overlap, but avoids building disproportionately large merge tasks
when each document is a large text chunk:

```go
import (
    "github.com/fy0/bluge"
    "github.com/fy0/bluge/index/mergeplan"
)

options := mergeplan.DefaultMergePlanOptions
options.SegmentsPerMergeTask = 4
options.FloorSegmentSize = 256 << 10
options.MaxSegmentSize = 4 << 20
config := bluge.DefaultConfig("index").
    WithNumAnalysisWorkers(2).
    WithMaxConcurrentBatches(2).
    WithMaxBatchInputBytes(512 << 10).
    WithMergeBufferSize(64 * 1024).
    WithMergePlanningByBytes(true).
    WithMergePlanOptions(options)
writer, err := bluge.OpenWriter(config)
```

With byte-based planning, the floor and maximum refer to estimated live encoded
bytes rather than document counts. Persistence writes oversized groups of
memory segments directly; subsequent disk merges use the planner. Smaller
segments can increase query fan-out. Defaults still use document counts,
4 analysis workers, unlimited admitted batches, and a 1 MiB merge buffer.

When concurrent producers create their own documents, use `Writer.BatchFunc`
to acquire a slot **before** reading or allocating a batch. For large text
streams use [`ImportText`](docs/text-chunk-import.md). These controls bound
specific work; they do not set a process or vector memory limit. See the
[edge-device experiments](docs/writer-edge-memory.md) for process peak memory,
write time, and search latency, and the [encoder measurements](docs/writer-memory-tuning.md)
for allocation details.

### Background Write Failures

Background segment merges and snapshot persistence retry with exponential
backoff: 1, 2, 4, 8, 16, and 32 seconds, then once per minute until success or
writer close. They retry even without new writes, allowing recovery after disk
space is freed. Only success resets the delay; new snapshots do not bypass it.
Use `config.WithBackgroundRetryBackoff(initialDelay, maxDelay)` to customize
the delays, for example:

```go
config = config.WithBackgroundRetryBackoff(time.Second, 5*time.Minute)
```

Zero uses the default for that delay; negative delays or a maximum below the
initial delay are rejected by `OpenWriter`.
Errors reported through `index.Config.AsyncError` include the retry status and
preserve the underlying cause for `errors.Is`. `Writer.Close()` returns an
outstanding background error promptly instead of waiting through backoff.

For a full storage volume, free space and background work will resume on a
subsequent attempt, without restarting the writer. Check write and close errors:
data whose persistence failed is not guaranteed durable. Backoff does not free
disk space; applications should also limit log and backup retention.

### Index Compatibility

The built-in text backend supports **zapx-bluge v3** only. Dense Boolean
searches can use the existing document bitmaps to defer frequency and length
decoding. This works with existing v3 indexes. The [fixed-window prototype](internal/zapxtext/posting_layout_test.go)
and [adaptive encoding experiments](docs/adaptive-postings-20261213.md) are benchmark-only.
Vector Collection versions are independent. A v3 index created with an
older CJK unigram filter remains readable. Reindex affected documents from
source to recover [missing single-character terms](docs/chinese-search.md#升级与索引兼容性).

Rebuild indexes created with zapx-bluge v1/v2, the official ice-backed
release, or the earlier experimental zap v17 format. The vector
API and zapx vector section extension points remain available.  The default
build does not require FAISS or cgo and returns `ErrVectorUnsupported` unless an
application supplies a vector backend.

Use `Collection` for vector search with independently published embeddings and
one shared text index. Its named vector spaces support `usearch` for HNSW and
`flat` for pure-Go exact search. HNSW loads a separately built native library
through `purego` on amd64 and arm64 Windows, Linux, and macOS, with no cgo
requirement. Build with `-tags no_usearch` to compile out `purego` and the
native USearch loader (for example, to produce fully static `CGO_ENABLED=0`
Linux binaries for Alpine/musl or `scratch` containers while keeping full-text
search and pure-Go `flat` vectors). See the
[USearch native adapter instructions](usearch-ffi/README.md) before deploying
HNSW.

For a single index directory with `Writer` and `Reader`, use
`EmbeddedUSearchVectorBackend`. It stores vectors and their local document
mapping in the same zapx segments as the text index. Enable exact
Flat payloads for segments below the recommended 2,048-vector threshold with
`WithFlatThreshold(bluge.DefaultEmbeddedFlatThreshold)`; segments at or above
the threshold use HNSW. The default threshold is zero (HNSW-only writes), but
both formats are always readable. Flat-only snapshots need no native library;
opening an HNSW payload without it returns `ErrVectorUnsupported`.

Merges choose the output format by surviving vector count and can reuse a
compatible HNSW graph incrementally when its base has at least 256 live vectors
and at most 20% deletes. Queries search segments concurrently, bounded by
`GOMAXPROCS`. For vector-heavy indexes, use
`config.WithMergePlanOptions(bluge.DefaultEmbeddedVectorMergePlanOptions())`
to reduce segment fan-out.

For RAG ingestion, one Bluge `Document` should represent one chunk, matching
the row model used by LanceDB and zvec. Give the chunk its own `_id`, index the
chunk text for BM25, and store `source_id`, chunk position, and other metadata
on that same document. With the embedded backend, attach its
embedding as a vector field. With `Collection`, write text once and publish
embeddings separately to named vector spaces using the matching document
revision. Text and ANN results then fuse on the same chunk ID; the full source
normally remains in an external source store instead of being indexed a second
time. Bluge does not split source material or run an embedding model.

`Writer.InsertMany` and `Writer.UpdateMany` submit a slice of documents as one
index batch, including any embedded vectors. `OfflineWriter.InsertMany`
groups a large initial corpus by its configured batch size and is preferred for
bulk construction. Native USearch additions cross the FFI boundary in bounded
row-major batches rather than one call per vector. The default text-only path
for `Insert` and `Batch` does not allocate vector changes or inspect document
IDs, while still rejecting an accidental vector field before the text batch is
accepted.

Vector requests can be composed without changing the text search API:

```go
vector := bluge.NewVectorSearchRequest("embedding", query).SetK(10)
hits, err := reader.SearchVectorRequest(ctx, vector)

hybrid := bluge.NewHybridSearchRequest(
    bluge.NewMatchQuery("wireless headphones").SetField("title"),
    vector,
).SetK(10).SetFusion(bluge.HybridFusionRRF)
hybridHits, err := reader.HybridSearch(ctx, hybrid)
```

`HybridSearch` supports a Bluge filter, weighted score fusion, and reciprocal
rank fusion. Bluge evaluates filters against the text snapshot and pushes the
resulting native key set into USearch's filtered HNSW traversal without native
callbacks into Go. The USearch native library is built and published
independently by the `usearch-ffi` GitHub Actions workflow; it is not compiled
by `go build`.

### Collection v5

The `Collection` API shares one BM25 corpus across independently
published embedding models. `collection.Reader("model-a")` and
`OpenCollectionReader(config, "model-a")` select and pin only the named spaces.
`UpsertDocuments(documents, versions...)` accepts explicit embedding-input
versions: reuse a version for metadata-only changes, and change it when the
embedding inputs change. `PendingVectors` lists missing or stale embeddings.
Model execution, migration, traffic switching, and rollback stay with the
application.

Collection v5 stores immutable `part-*.{vec,meta}` files and an append-only Delta.
Flat payloads and part metadata are read-only mmap data, without a per-vector Go
heap copy. `SegmentMaxVectors: 0` keeps one part (a single graph for USearch
without a `FlatThreshold`); positive limits enable multiple parts. An optional
`FlatThreshold` keeps small USearch parts in exact Flat format. Each space can
also use only Flat and need no native library.

`spec.json` atomically commits generations and the visible Delta prefix. When
nonzero `SyncedTextEpoch` matches the text snapshot, vector search opens without scanning
document revisions. `CompactVectors` merges Delta and removes stale vectors.
Maintenance respects reader leases and reclaims shared parts only when no retained
generation references them. `VerifyCollection` checks metadata, part files, and
committed Delta frames. USearch requires ABI 5. See the
[Collection vector ingest guide](docs/collection-vector-ingest.md) and the
[Collection storage reference](docs/separate-vector-storage-experiment.md).

### BM25 Scoring Modes

`NewBM25Similarity()` is the default and implements the canonical BM25 term
score, including the `(k1 + 1)` numerator factor. It uses the number of
documents containing a field when calculating that field's average length.

For Bleve-style BM25:

```go
import "github.com/fy0/bluge/search/similarity"

config := bluge.DefaultConfig(path)
config.DefaultSimilarity = similarity.NewBleveBM25Similarity()
```

The Bleve mode uses square-root term frequency, query normalization, global
document-count statistics, and per-segment dictionary cardinality for the
average-length numerator. Both modes use the same norm encoding.

## Features

* Supported field types:
    * Text, Numeric, Date, Geo Point
* Supported query types:
    * Term, Phrase, Match, Match Phrase, Prefix
    * Conjunction, Disjunction, Boolean
    * Numeric Range, Date Range
* BM25 Similarity/Scoring with pluggable interfaces
* Search result match highlighting
* Extendable Aggregations:
    * Bucketing
        * Terms
        * Numeric Range
        * Date Range
    * Metrics
        * Min/Max/Count/Sum
        * Avg/Weighted Avg
        * Cardinality Estimation ([HyperLogLog++](https://github.com/axiomhq/hyperloglog))
        * Quantile Approximation ([T-Digest](https://github.com/caio/go-tdigest)) 

## Indexing

```go
    config := bluge.DefaultConfig(path)
    writer, err := bluge.OpenWriter(config)
    if err != nil {
        log.Fatalf("error opening writer: %v", err)
    }
    defer writer.Close()

    doc := bluge.NewDocument("example").
        AddField(bluge.NewTextField("name", "bluge"))

    err = writer.Update(doc.ID(), doc)
    if err != nil {
        log.Fatalf("error updating document: %v", err)
    }
```

## Querying

```go
    reader, err := writer.Reader()
    if err != nil {
        log.Fatalf("error getting index reader: %v", err)
    }
    defer reader.Close()

    query := bluge.NewMatchQuery("bluge").SetField("name")
    request := bluge.NewTopNSearch(10, query).
        WithStandardAggregations()
    documentMatchIterator, err := reader.Search(context.Background(), request)
    if err != nil {
        log.Fatalf("error executing search: %v", err)
    }
    match, err := documentMatchIterator.Next()
    for err == nil && match != nil {
        err = match.VisitStoredFields(func(field string, value []byte) bool {
            if field == "_id" {
                fmt.Printf("match: %s\n", string(value))
            }
            return true
        })
        if err != nil {
            log.Fatalf("error loading stored fields: %v", err)
        }
        match, err = documentMatchIterator.Next()
    }
    if err != nil {
        log.Fatalf("error iterator document matches: %v", err)
    }
```

Standard aggregations return an exact count by default. Applications that
display a lower bound such as `10000+` can opt into a threshold. The top
hits, sort keys and pagination stay exact. A limit of zero restores exact
counting. Some queries can skip blocks after the threshold is exceeded.
Custom aggregations that consume individual matches still visit every hit.

```go
    request := bluge.NewTopNSearch(10, query).
        SortBy([]string{"-_score", "_id"}).
        WithStandardAggregations().
        WithTotalHitsThreshold(10000)
    it, err := reader.Search(context.Background(), request)
    if err != nil {
        log.Fatal(err)
    }
    stats := it.Aggregations()
    if stats.CountIsExact() {
        fmt.Printf("%d matches\n", stats.Count())
    } else {
        fmt.Printf("%d+ matches\n", stats.Count())
    }
```

## Repobeats

![Alt](https://repobeats.axiom.co/api/embed/0d7f8bc7927e15b07f1ae592eeff01811c5a2f80.svg "Repobeats analytics image")

## License

Apache License Version 2.0
