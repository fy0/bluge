# Resident text search comparison

See [中文检索最佳实践](../../docs/chinese-search.md) for the
[runnable example](zhsearch/main.go), grouped keyword matching and
relevance checks on the original labeled notes. The
[executable size report](../../docs/text-binary-size-20261213.md) compares
the same entry points across releases using [binary_size.py](binary_size.py).

The [posting and scoring report](../../docs/posting-windows-20261213.md)
compares v3 batch decoding, BM25 bounds, optional posting columns and
parallel search across new [mixed-frequency workloads](idbench/README.md).

The [ID sorting report](../../docs/id-order-20261212.md) compares exact
tie-breaking across ID layouts, cursor pagination, and mixed workloads
with and without constant-score queries. See [idbench](idbench/README.md)
to reproduce the frozen-snapshot checks.

The [parallel search report](../../docs/parallel-search-20261212.md) covers
batched decoding, mixed short and long lists, Chinese notes and a
[fixed workload](holdout/README.md) with skewed segments and deletions.

The [search scaling report](../../docs/search-scaling-20261212.md) measures
short postings, allocations and concurrent queries. It also compares two
experimental approaches, running one query across segments and storing
frequency and field length in separate byte columns.

The [dense query report](../../docs/dense-topn-20261212.md) compares the
current ID cache and batched Boolean evaluation with `e5c8b40` and Bleve
v2.5.7. It includes exact totals, low-frequency cases, and both reader modes.

The [Raw Top-N follow-up](../../docs/raw-topn-20261212.md) covers ID
tie-breaking, grouped Boolean queries and exact totals after `e9e1a84`.
The original measurements below describe the earlier collector changes.

The October `LOCATION` benchmark measured a favorable case for Block-Max.
On the same v2 index, revision `1df08ad` scored 1,979 of 287,959 live postings
for Top 5. It skipped 99.31% of the scores. Adding standard aggregations to
that revision took the median from 1.61 to 31.31 ms. Both requests returned
the same five IDs. The original [README](../../README.md) compares Bluge
without aggregations to Bleve with exact totals. Those historical medians
also came from different measurement dates.

## Run the comparison

Use `-notes` to run the [Chinese notes experiment](zhnotes/README.md).
The 207 synthetic documents, 60 queries and relevance labels are in this
module. No external checkout or download is needed for that workload.

Add `-cache-bytes 8388608` to measure a separate read-only Bluge snapshot
with an 8 MiB estimated posting budget. Rows marked `cached` follow the
ordinary readers. The runner checks both the exact count and ordered IDs
against `open` for each sort. A zero budget omits these extra rows.

Add `-parallel 4` to measure an additional `standard-p4` row on the same
snapshot immediately after each serial `standard` row. The runner checks
the exact count and ordered IDs against the serial results. The extra
`partitions` column reports the number of partitions used by the final
search, or zero for serial collection. Without this flag the CSV schema
stays unchanged.

From this directory, use Go 1.24.6 or later. The nested module pins Bleve
v2.5.7 and uses the local Bluge checkout. The root module has no additional
dependencies. These commands use PowerShell.

```powershell
$env:GOMAXPROCS = '8'
$env:GOMEMLIMIT = '2GiB'
go run . -docs 100000 -batch 50 -rounds 20 > results.csv
go run . -docs 1000000 -batch 1000 -rounds 5 > million.csv
go run . -docs 10000 -batch 10000 -rounds 10 > single.csv
go run . -docs 10000 -batch 1000 -no-merge -rounds 10 > unmerged.csv
```

Each run builds disposable on-disk indexes, closes and reopens them, then
reuses a read-only Bleve Scorch handle and both kinds of Bluge reader. The
`-no-merge` switch changes Bluge's merge budget. Bleve retains its default
merge policy. Check `bluge_segments` for the observed snapshot size.

- Both engines index identical whitespace-separated terms. Title and body
  have no stored values, term vectors, DocValues or catch-all field. Each
  engine retains its native document ID. Bluge makes `_id` sortable.
- Bluge uses its Bleve-compatible BM25 mode by default. Pass `-canonical`
  for its default production similarity. Scoring and tie ordering may still
  differ between engines. Compare exact hit counts across engines.
- Frequent and rare terms are `人工` and `稀有`. OR, AND and MinShould 2 use
  `人工`, `智能` and `wasm`. In weighted queries at least one field must satisfy
  the entire condition. Title has boost 2 and body has boost 1.
- Each cell has one warm-up followed by timed searches with a prebuilt
  request. The timer includes collecting the first 10 IDs (or `-top` hits).
  It excludes indexing, opening, query construction and validation. Percentiles
  use nearest rank. Windows uses QueryPerformanceCounter.
- The runner checks repeated IDs and totals, Bluge IDs with aggregations
  off versus on, exact totals against Bleve, and ID-sorted results across
  Bluge readers. Bleve always provides exact totals. For `off`, the zero
  in `total` means no count was requested.
- `raw_scored` counts scored documents and `raw_postings` counts input
  postings on the Raw Top-N path. Both are zero on the ordinary path.
  For OR, a document can occur in several lists. Use the exact distinct
  total to judge how many documents escaped scoring.

To replay the historical query, build against the source that wrote the index.
For example, with the archived October tree at `../../tmp/readme-text-20261018/source`
and its sibling `index-1` (v2), use a separate module file. Current Bluge
reads v3 indexes.

```powershell
Copy-Item go.mod ../../tmp/october.mod
Copy-Item go.sum ../../tmp/october.sum
go mod edit '-modfile=../../tmp/october.mod' '-replace=github.com/fy0/bluge=../../tmp/readme-text-20261018/source'
go run '-modfile=../../tmp/october.mod' . -location ../../tmp/readme-text-20261018/index-1 -top 5 -rounds 20
```

## Results on Windows amd64, 2026-12-12

[CSV measurements](../../docs/benchmarks/text-search-20261212/) include
both reader modes and both sorts. The 100,000-document baseline is
`eac0628` with the iterator and CJK fixes. The second run also includes
collector and DocValues changes. Each built its own indexes from the same
generator. Both Bluge snapshots had 10 segments. The table uses
`OpenReader`, exact totals, Top 10 and median milliseconds.

| Query | Sort | Hits | Bluge before | Bluge after | Bleve v2.5.7 |
|---|---|---:|---:|---:|---:|
| Frequent, body | Score | 50,000 | 13.59 | 0.35 | 7.26 |
| Frequent, body | Score + ID | 50,000 | 54.12 | 8.64 | 13.68 |
| Rare, body | Score | 101 | 0.040 | 0.041 | 0.041 |
| Rare, body | Score + ID | 101 | 2.754 | 1.018 | 0.049 |
| OR, weighted | Score | 94,285 | 65.91 | 47.44 | 47.10 |
| OR, weighted | Score + ID | 94,285 | 149.15 | 47.37 | 63.14 |
| AND, weighted | Score | 6,666 | 12.82 | 9.93 | 9.57 |
| AND, weighted | Score + ID | 6,666 | 22.84 | 12.52 | 11.97 |
| MinShould 2, weighted | Score | 48,097 | 44.73 | 34.81 | 40.03 |
| MinShould 2, weighted | Score + ID | 48,097 | 92.77 | 37.22 | 50.91 |

The Bleve column uses the second run. Each cell has 20 timed samples.
In the frequent single-term case, both Bluge aggregation modes scored
1,188 of 50,000 documents after the change. For weighted OR without ID
sorting, disabling aggregations still took 47.81 ms. Neither mode used
Raw Top-N for that nested query.

For a single term, the live posting count gives the exact total and the
best hit gives the maximum before pagination. This lets standard
aggregations retain block skipping when the scorer and index support it.
For multi-term queries, overlapping posting lists require distinct counts.
The ordinary collector accumulates count and maximum as it visits matches.
Custom aggregations that need individual matches still receive each one.

ID sorting requires a full comparison for score ties. Once the collector
has rejected a hit, strictly lower scores can skip secondary field reads
when aggregations permit. Sparse hits still incur DocValues chunk reads.
For 11 rare matches in 10,000 documents, score plus ID took 0.095 ms in
one segment and 0.264 ms in ten unmerged segments. An ID lookup can decode
a chunk covering up to 1,024 documents.

### One million documents

The same generator produced a 23-segment Bluge index. These are exploratory
medians from five timed searches per cell. The samples are too few for
tail-latency claims.

| Query with exact total | Sort | Hits | Bluge ms | Bleve ms |
|---|---|---:|---:|---:|
| Frequent, body | Score | 500,000 | 2.06 | 81.07 |
| Frequent, body | Score + ID | 500,000 | 83.12 | 145.89 |
| OR, weighted | Score | 942,856 | 497.01 | 494.07 |
| AND, weighted | Score | 66,668 | 130.16 | 113.63 |
| MinShould 2, weighted | Score + ID | 480,950 | 362.51 | 539.63 |

The first row scored only 960 documents. A flat OR without aggregations
also used Raw Top-N but scored 733,311 of 733,334 matching documents.
Nested weighted OR, conjunctions and MinShould above one still traverse
candidates. These workloads can spend most of their time scoring and
combining postings even with secondary sorting disabled.

### YXNote cross-check

YXNote `411bdc28` supplied a separate application workload. Its
`scripts/bluge-eval` runner used Go 1.27.4, 100,000 generated notes, the
`complete` index, `half` grouping, title/body boosts 2/1, standard
aggregations and Top 10 by score then ID. Two processes per version ran
five rounds of 60 queries each, in after/before/before/after order on
one shared read-only index. The earlier binary retained the correctness
fixes. All 60 counts agreed, totaling 163,317 per round.

| 600 samples per version | P50 ms | P95 ms |
|---|---:|---:|
| Before collector and DocValues changes | 3.82 | 6.49 |
| After | 1.73 | 3.05 |

This runner measures the query layer. The full YXNote backend also has
its own batching, metadata and reader lifecycle. On the 207 labeled notes,
the corrected native dual analyzer left 8 empty AND queries. Grouping at
50% yielded 58/60 relevant first results, 92.5% recall at 10 and zero
empty queries. Rebuild indexes affected by the old unigram omission from
source text to recover missing terms.
