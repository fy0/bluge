# Collection v5 Vector Storage

`Collection` provides one BM25 corpus with independent vector spaces. A vector
space has a stable ID such as `e5-base-v1` and immutable dimension, metric, and
field metadata. Model, model revision, and preprocessing descriptions are optional.
The application selects models and decides when to switch traffic between spaces.

```go
config := bluge.DefaultCollectionConfig("./kb")
config.VectorStorage = "flat" // Pure Go, exact search.
collection, _ := bluge.OpenCollection(config)
defer collection.Close()

collection.CreateVectorSpace(bluge.VectorSpaceSpec{
    ID: "model-a-v1", Dims: 768, // Defaults: field "embedding", cosine similarity.
})
revisions, _ := collection.UpsertDocuments(documents)
collection.UpsertVectors("model-a-v1", []bluge.VectorRecord{{
    ID: revisions[0].ID, Revision: revisions[0].Revision, Vector: embedding,
}})
reader, _ := collection.Reader("model-a-v1")
defer reader.Close()
hits, _ := reader.SearchVectorRequest(ctx, "model-a-v1",
    bluge.NewVectorSearchRequest("embedding", query).SetK(10))
```

## Disk Layout

```text
<root>/
  collection.json
  text/
  vectors/space-<id>/
    spec.json
    part-<20d>.vec
    part-<20d>.meta
    delta-<20d>.log
    lease-<20d>.lock
```

`collection.json` stores format version **5**, the corpus identity, and default
vector storage. `text/` is the BM25 index. Opening a Collection does not migrate
older formats. Part IDs and generation IDs are independent; both use 20 decimal
digits in filenames. Files in a space have these roles:

| File | Contents |
| --- | --- |
| `spec.json` | Version, corpus ID, immutable space specification, effective backend and quantization, `next_part_id`, and ordered `generations`. Each generation lists `parts` (ID, format, row count and file sizes), optional `delta_length` / `delta_records`, and optional `synced_text_epoch`. |
| `part-<20d>.vec` | Immutable vector payload: a native USearch HNSW graph or compact `BCFL` v1 exact Float32 rows. Flat vectors are read from a read-only mmap; USearch opens a zero-copy buffer view of the mapped native payload. |
| `part-<20d>.meta` | Immutable `BCMT` v1 metadata for lookup by part-local key or document ID, including revisions. Readers use a read-only mmap instead of retaining a per-document Go heap map. |
| `delta-<20d>.log` | Optional per-generation append-only float32 updates in CRC32-protected frames. Readers consume only the committed prefix; the decoded Delta uses Go heap. |
| `lease-<20d>.lock` | Per-generation kernel lock file for reader leases, keyed by generation ID like the Delta. |

`spec.json` is the sole vector commit point. New parts and Delta appends are
synced before atomic catalog replacement. Readers pin the active generation
and its committed Delta length together. An append after a crash first truncates
any uncommitted tail; it never modifies the committed prefix. Consolidation
publishes a new generation without modifying the retired generation's Delta or
any part already published. Several generations can reference the same part.

## Revisions, Ingestion, and Search

Each document stores its revision in the internal `_collection_revision` field.
The revision and text commit atomically in one text batch; callers cannot supply
that reserved field. Document writes and deletes do not acquire `generations.lock`.
Readers capture a text snapshot and pin vector generations without mapping parts
or scanning revisions on open. On first vector search or `VectorStatus`, a nonzero
`SyncedTextEpoch` equal to the reader's text epoch avoids scanning text revisions.
On mismatch, reconciliation uses one streaming `PostingsIterator` pass, or ID
point lookups for a space with only a small Delta. `PendingVectors` enumerates
text IDs to report missing or stale embeddings for backfill. Neither
`VectorStatus` nor `PendingVectors` needs to open `.vec` payloads.

By default, text updates create a fresh revision, so an older embedding is
excluded until the caller writes a vector with the new revision. Alternatively,
pass one nonempty embedding input version per document:
`collection.UpsertDocuments(documents, versions...)`. Keeping that version
preserves vectors when only unrelated metadata changes; change it when embedding
inputs change. `UpsertVectors` point-checks revisions and rejects a batch with
conflicts. A small first write publishes generation 1 with `parts: []` and a
committed Delta. Writes exceeding `DeltaMaxRecords` (default 4,096),
`DeltaMaxBytes` (default 32 MiB), or the 64 MiB frame payload limit consolidate.
`CompactVectors()` can merge earlier and remove stale vectors, optionally in
named spaces only. With multiple parts, a stream overflow shares intact full
parts rather than rewriting the corpus. See the
[vector ingest guide](collection-vector-ingest.md) for ingestion recipes.

`collection.Reader("model-a-v1")` and
`bluge.OpenCollectionReader(config, "model-a-v1")` load catalogs and pin generations
only for the requested names. Omit names to select all registered spaces.
Vector searches query parts concurrently and merge their results with exact
Delta hits. A Delta ID supersedes older part entries even when the Delta
revision is stale. Revision exclusions intersect with business filters. A
`PreparedVectorFilter` caches a plan per part for reuse by the same reader;
when more than half of a part's slots match (but not all), the plan uses the
complement as an exclusion list (`search_excluded` for USearch).

Set `CollectionConfig.VectorStorage` to `"flat"` for a cgo-free exact-search
backend. The default `"usearch"` mode loads the native library through
`LibraryPath` or `BLUGE_USEARCH_LIBRARY_PATH` and requires `ABI_VERSION == 5`.
Each `VectorSpaceSpec` can override `Storage` and, for USearch, `Quantization`
(`f32`, `f16`, `bf16`, or `i8`). If omitted, native spaces inherit
`USearchOptions.Quantization` at creation (`f32` by default).
`SegmentMaxVectors: 0` keeps one materialized part (a single HNSW graph for
USearch with `FlatThreshold: 0`). Set a positive limit for multiple parts;
`bluge.DefaultCollectionMultiSegmentMaxVectors` (65,536) is the recommended
starting point. In USearch spaces, an optional `FlatThreshold: 2048` keeps
parts with fewer than 2,048 rows in Flat format, promoting them to HNSW when
a merge reaches the threshold. Flat spaces do not take a quantization or threshold.

When consolidation rewrites a native part, incremental graph reuse requires
matching graph options and at least 256 live vectors. Both current removals
and accumulated dead slots after the merge must stay at or below 20%; above
the limit the rewritten part is rebuilt. Text deletes hide stale vectors from
search but do not trigger compaction by themselves.

## Generation Maintenance

Publication attempts maintenance of that space; opening a writer maintains all
spaces. Only the current generation and older generations held by readers are
retained. Both `Collection.Reader` and `OpenCollectionReader` acquire shared
kernel file locks for **all** selected spaces before returning, even when vectors
will only be loaded much later. `Close` releases them after closing native handles
and mappings; process termination also releases them. No PID timeout or
in-process reference count determines whether a generation is safe to retire.

`generations.lock` is a permanent coordinator inode. Discovery, reader lease
acquisition, spec publication, and retirement use this lock. Maintenance also
requires the collection writer lock, so it cannot delete active staging data.
Readers must be able to create/open lease files for writing. Use local
filesystems with working kernel locks and atomic rename.

```go
result, err := collection.Maintain(ctx)
// Restrict cleanup to a named model:
result, err = collection.Maintain(ctx, "model-a-v1")
// When no writer is open:
result, err = bluge.MaintainCollection(ctx, config)
// UpsertVectors returning nil means committed. Cleanup errors are separate:
maintenanceErr := collection.LastMaintenanceError()
// Part metadata, payload validation and committed Delta verification:
err = bluge.VerifyCollection(ctx, config, "model-a-v1")
```

Maintenance validates the selected catalogs and referenced file presence before
reclamation. A missing `spec.json` in a directory containing managed vector
files is corruption; maintenance preserves those files. Obsolete unpinned
generations are removed from `spec.json` atomically, then their leases and Delta
logs are reclaimed. Shared parts use catalog-based reference tracking: a part's
`.vec` and `.meta` files are removed only after no retained generation references
the part. This also preserves parts shared with the current generation. Abandoned
`.pending-*` directories and unreferenced files with managed names are reclaimed
on writer reopen or the next maintenance pass; unknown files are preserved.

`VerifyCollection` checks corpus and space identity, retained generation catalogs,
part sizes and headers, `BCMT` and `BCFL` checksums, and every retained generation's
committed Delta frames. Shared parts are checked once. Native payloads receive
header checks, not a full graph-integrity scan; opening a native view also checks
its dimensions and live row count. Verification holds the coordinator, blocking
publication and new reader creation; existing readers can keep querying.

An automatic maintenance error leaves an already published vector generation
committed. `LastMaintenanceError` exposes it; an explicit `Maintain` returns the
error with partial progress.

Windows atomic renames retry transient sharing/access conflicts for at most
127 ms before returning the underlying error with both paths. This accommodates
briefly open handles and does not delete the target before replacement.

## Reproducible Benchmark

The [2026-10-17 report](collection-simplification-20261017.md) is historical: it
compares the previous two-generation retention policy with current-only retention
plus reader pins and does not measure the v5 layout.

```bash
BLUGE_USEARCH_LIBRARY_PATH=/absolute/path/to/vector_engine.dll \
  bash docs/run-collection-benchmark.sh tmp/storage-experiment
```

The opt-in `TestCollectionStorageBenchmark` defaults to 100,000 synthetic documents,
768 float32 dimensions, cosine, HNSW 16/128/64, batches of 10,000, 20 rounds updating
1% of documents chosen randomly with a fixed seed (unique within each round),
and 64 independent queries per model. It runs Embedded USearch and Collection
with one and two models. Each case has one shared
text index. Background merging is explicitly disabled in all cases; actual segment
and deletion counts are recorded before and after updates. This isolates storage
and update behavior from nondeterministic merge scheduling, and does not represent
a fully merged production index.

Every case produces `report.json`, query worker configuration/results, and index
files. Query workers are fresh processes; OS page caches are not evicted. Open,
first query per model, 192 resident timings per model, p50/p95, and per-query recall
against exact Flat ground truth are separate. `process_ms` is the entire
worker lifetime including Flat validation, **not** a cold-start latency.
Windows query timings use `QueryPerformanceCounter`, because the Go clock can
round short queries to zero on this platform. Other platforms use Go's monotonic
clock. Each query result records its clock explicitly.
After timing, every current vector is checked against the generated corpus,
using the live Delta value or the native key and stored vector. This prevents
incorrect key mappings from being misinterpreted as ordinary ANN recall loss.

Sizes are logical bytes. In initial/final summaries, embedded native payload and encoded mapping/envelope
bytes are subtracted from the shared segment container; its residual includes
text, shared segment headers, and snapshots. Collection vector sizes include
`.vec` and Delta files. The current Delta's uncommitted tail counts as temporary;
an older pinned Delta file counts in full as history. Part metadata and catalog
files are counted separately. Disk peaks are sampled every 5 ms and can miss
short-lived peaks. Resident vector memory and filesystem allocation granularity
are outside these disk measurements. An additional Collection pin probe performs
three vector-only publications while an independent lazy reader holds the earlier
generation, then measures reclamation after release.

Per-batch Embedded disk samples use `unsplit_embedded_container_bytes`; decoding
all segment payloads during every update would disturb subsequent measurements.
The initial/final summaries split this container using the actual vector payloads.
With merging disabled, embedded native payloads include deleted rows in still-live
segments; these are not counted as separate generations. The query report records
their deleted-row count so this update overhead is not mistaken for format overhead.

Use `-collection-bench-docs`, `-collection-bench-dims`, `-collection-bench-batch`,
`-collection-bench-rounds`, `-collection-bench-queries`, and
`-collection-bench-cases=collection` after the output path for smaller smoke runs.
The dataset is synthetic, not model-generated or real business data. It fixes
input vectors, queries and write order; native HNSW graph internals and randomized
Collection revision tokens are not promised bit-identical across runs.

Collection temporary measurements also include final generation filenames that
are not yet catalog-committed. On Windows the sampler opens catalogs with delete
sharing so observation does not prevent the atomic replacement it is measuring.
Directory sampling also uses delete sharing. Sampling still has observation
overhead, and Windows name replacement may require the bounded sharing retry.

For current runs, keep the per-case `report.json`, worker results, and run logs.
The historical six-case archive summarizer does not accept the current four-case
output.
