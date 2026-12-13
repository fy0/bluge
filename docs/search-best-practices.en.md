# Full-text search best practices

[中文](search-best-practices.md) · [Chinese relevance tests](chinese-search.md) · [Posting formats and end-to-end benchmarks](adaptive-postings-20261213.md)

For a BM25 search UI using Bluge's `Writer` and `Reader`, start with **Top 10, descending score, ascending unique ID, exact totals, serial execution and the posting cache disabled**. Decide which matches users expect before tuning speed. Check representative queries each time you change the analyzer, required terms or field weights.

## Choose fields by intent

| User intent | Indexing | Query behavior |
|---|---|---|
| English product names, technical writing, original word forms | The default standard analyzer on `NewTextField` uses Unicode tokenization and lowercasing. | Use standard on the query too. `RUNNING` matches `running`. A search for `run` misses `running`. Punctuation can split tokens. |
| English prose with inflections | Set `en.NewAnalyzer()` explicitly on both sides. | It strips possessives, lowercases, removes stop words and stems. `run` matches `running`. An all-stop-word query has no matches. Keep a standard field if those words matter. |
| Chinese notes, including single-character searches | Use Unicode tokenization, width normalization, lowercasing and `cjk.NewBigramFilter(true)`. | Query with `cjk.Analyzer()` to prefer adjacent bigrams and retain isolated characters. Using that same analyzer at indexing time saves postings but can lose single-character matches within longer strings. |
| Chinese mixed with English or API names | Use the Chinese setup above. It lowercases English and preserves word forms. | Group keywords by whitespace. Require each group to match. Inspect the tokens for input without spaces. A mandatory product name can be a separate required clause. |
| Exact versions, paths, order IDs or case-sensitive symbols | Store the original or a consistently normalized value with `NewKeywordField`. | Use `NewTermQuery` on the whole term. `Go-v1.2.3` and `go-v1.2.3` differ by default. Use a separate text field for token searches. |
| Quoted phrases | Enable `SearchTermPositions()` only on the fields that need it. Positions cost space. | Use `NewMatchPhraseQuery` with compatible token positions. It checks the analyzed sequence. To require identical case, punctuation or spaces, verify the original text. |
| Display, custom sorting or facets | Use `StoreValue()` to retrieve originals, `Sortable()` for field ordering and `Aggregatable()` for facets. | `NewDocument` already stores a sortable `_id`. If you fetch content from another store by ID, you can usually omit the stored body. |

### English example

```go
english := en.NewAnalyzer()
standard := analyzer.NewStandardAnalyzer()
doc := bluge.NewDocument(id).
    AddField(bluge.NewTextField("prose", text).WithAnalyzer(english)).
    AddField(bluge.NewTextField("quote", text).WithAnalyzer(standard).SearchTermPositions()).
    AddField(bluge.NewKeywordField("release", release))

q := bluge.NewMatchQuery("running reports").SetField("prose").
    SetAnalyzer(english).SetOperator(bluge.MatchQueryOperatorAnd)
phrase := bluge.NewMatchPhraseQuery("quick brown").SetField("quote").SetAnalyzer(standard)
version := bluge.NewTermQuery("Go-v1.2.3").SetField("release")
```

These are three separate searches. Keep both text fields only if your application needs both behaviors. `MatchQuery` defaults to OR. `SetMinShould(2)` requires two analyzed terms. AND requires every term. Queries cannot infer a custom analyzer from an indexed field. Pass an already analyzed term directly to `TermQuery`.

### Chinese and mixed input

The [runnable example](../benchmarks/textsearch/zhsearch/main.go) gives title terms a weight of 2 and body terms a weight of 1. Within each whitespace-separated keyword it requires at least half of the analyzed terms, rounded up. All keywords must match in the same field. Either title or body can qualify. Ignore empty groups and return `NewMatchNoneQuery()` when none remain.

- For 人工智能, any two of 人工, 工智 and 智能 suffice. This can match 人工 智能 with a space. Use positions for phrases. A mixed Chinese and English phrase may have different positions in a unigram-plus-bigram index and a bigram query. For phrase search consider a separate field with the same analyzer on both sides.
- For TypeScript 语法剥离, require `typescript` and at least two of 语法, 法剥 and 剥离. To let TypeScript appear in the title and the rest in the body, OR fields within each keyword and AND the keyword groups.
- OR across frequent single characters can create many candidates. Check recall, first-result relevance and empty searches on a labeled sample before tightening the threshold. The example weights and 50% threshold are starting points.

From the repository root, run the following commands. The [English tests](../benchmarks/textsearch/zhsearch/fields_test.go) cover case, stemming, stop words, phrases, AND and identifiers. The [Chinese tests](../benchmarks/textsearch/zhsearch/main_test.go) cover final characters, mixed keywords and the labeled fixture.

```powershell
Set-Location benchmarks/textsearch
go run ./zhsearch
go test -count=1 -v ./zhsearch
```

## Ranking, pagination and counts

```go
req := bluge.NewTopNSearch(10, q).
    SortBy([]string{"-_score", "_id"}).
    WithStandardAggregations()
it, err := r.Search(ctx, req)
```

- **Ties and cursors.** Score alone is fine for a first page where ties may move after merges or rebuilds. For stable pagination, enforce ID uniqueness in your application. Keep the reader snapshot, query and sort fixed. Use a new request with `After(last.SortValue)` or `Before(first.SortValue)`. Deep-copy every byte slice in the cursor and omit `SetFrom`. A new snapshot can change the matching set and BM25 statistics even with unique IDs.
- **Top-N still orders candidates.** Retain the best `size + from` candidates. With descending score first, a strictly lower score than the current cutoff can avoid an ID lookup once the window is full. Equal scores still require the requested tie-breaker. Pagination, positions, explanations, other sort keys and per-hit aggregations may require ordinary collection.
- **Counting.** `WithStandardAggregations()` requests the exact count, max score and duration. For a “1000+” display, add `WithTotalHitsThreshold(1000)`. Check `it.Aggregations().CountIsExact()` before treating `Count()` as an exact value or a lower bound. Ranking stays exact. Per-hit facets still have to see every match. An unrequested count cannot tell you whether there were zero matches.
- **Lifecycle.** Check errors from search, each `Next`, field visits, batch writes and close. Propagate context deadlines. Use `Update` when replacing a document with the same ID. Publish a new `w.Reader()` after a batch of writes and close the previous snapshot after in-flight searches finish. Reuse `OpenReader` for read-only work.

## Tune for the workload

| Symptom | First experiment | What to measure |
|---|---|---|
| Rare terms or small index | Reuse the reader. Time query construction, search, stored fields and application fetches separately. | First request, allocations and segment count. Parallelism and faster decoding do little if there are few matches. |
| Frequent OR, AND or minimum-match groups | Start with v3. The dense path can count live matches with posting bitmaps before reading scoring inputs for the necessary windows. | Compare identical match semantics by query class. Multiple postings can belong to one document. |
| Repeated hot terms on a long-lived snapshot | Try `cfg = cfg.WithPostingCacheBytes(8 << 20)` in isolation. | The first fill adds work. The budget is per snapshot, first come, with no eviction. The last close releases it. Account for extra allocator and process memory. |
| Slow individual requests, many segments, low concurrency | Try `cfg = cfg.WithSearchParallelism(4)` in isolation. The limit includes the caller. | Actual partition count, throughput, P95, P99 and allocations. The limit cannot turn one segment into four partitions. |
| High concurrency or limited memory | Start with serial execution per request. Allow independent requests to run concurrently. | The v3 path uses up to two temporary 128 KiB masks per term for up to 16 terms in a dense search. Buffers can be reused. Include cache, overlapping snapshots, GC and application memory. |
| Many updates or deletions | Tune the batch size for visibility latency and memory. Inspect actual segments after merging. | Indexing, close, merges, peak memory and query tails after deletes. Batch count does not predict final segment count. |
| Expensive phrases, authorization filters or facets | Measure each class and then the full mix with identical filtering and count semantics. | To isolate an expensive class, exclude it starting at warmup in a separate process. Enforce authorization before returning hits or statistics. |

## Deployment and migration

1. Inspect tokens and positions on original text. On one snapshot compare totals, ordered IDs, scores, sort keys, max score and application aggregations. Repeat after deletes, merges and reopen. See the [validation checklist](search-validation.md).
2. The reader changes in `b65bad4` still use **zapx-bluge v3**. Existing v3 indexes need no rebuild for this optimization. Changing indexed terms, adding positions or recovering missing final CJK characters requires reindexing the affected documents from source. Build a replacement in a separate directory and validate it before switching.
3. [Experimental codecs](adaptive-postings-20261213.md) are benchmark-only. There is no production text v4 switch. Vector Collection versions are independent. For engine comparisons, align tokenization, sort order, counting and storage settings. A single English term cannot predict performance on mixed queries.
