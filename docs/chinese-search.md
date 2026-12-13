# 中文检索最佳实践

字段选择、英文词干、技术标识符、位置和并发配置见[中英文检索最佳实践](search-best-practices.md)和 [English guide](search-best-practices.en.md)。新一轮 [10 万与百万篇中文实测](adaptive-postings-20261213.md)比较同一引擎的读取和编码策略。

面向支持中文、英文和混合关键词的笔记搜索。以 `github.com/fy0/bluge` 的 `019ad28` 为准。**建议先用单双字索引、双字为主的查询、按关键词分组匹配、分数降序加唯一 ID 升序。** 先保留精确计数和默认串行，按实际查询分布决定是否启用缓存和并行。

在仓库根目录运行[最小示例](../benchmarks/textsearch/zhsearch/main.go)。它在内存中写入两篇笔记，直接分析原文，复用同一个 `Writer.Reader()` 查询三次。只需 Go 1.24.6 和项目依赖。

```powershell
Set-Location benchmarks/textsearch
go run ./zhsearch
go test -count=1 -v ./zhsearch
```

```text
人工智能 2 [a b]
TypeScript 语法剥离 1 [a]
离 1 [a]
```

## 分词与匹配

### 写入时保留单字

`NewTextField` 默认使用 standard 分析器。需要在长词中搜到单字时，在标题和正文显式设置以下分析器。文档 ID 由业务保证唯一。更新已有 ID 时用 `w.Update(doc.ID(), doc)` 或批量更新，避免重复插入。

```go
a := &analysis.Analyzer{
    Tokenizer: tokenizer.NewUnicodeTokenizer(),
    TokenFilters: []analysis.TokenFilter{
        cjk.NewWidthFilter(), token.NewLowerCaseFilter(), cjk.NewBigramFilter(true),
    },
}
doc := bluge.NewDocument(id).
    AddField(bluge.NewTextField("title", title).WithAnalyzer(a)).
    AddField(bluge.NewTextField("body", body).WithAnalyzer(a))
```

例如 `人工智能` 在上述配置下产生 `人、人工、工、工智、智、智能、能`。多存单字会增加倒排量，也会改变用于 BM25 的字段长度。若只需要文档 ID，`NewDocument` 已将 `_id` 存储并设为可排序。需要直接返回标题时再为标题加 `StoreValue()`。

### 查询时按关键词分组

[示例中的 noteQuery](../benchmarks/textsearch/zhsearch/main.go) 使用以下规则。

1. 按空白拆关键词，逐个用 `cjk.Analyzer()` 分析。它使用 `NewBigramFilter(false)`，连续汉字生成相邻双字，孤立单字仍保留。宽度归一化与小写规则和写入端一致。忽略分析后为空的组，全部为空时返回 `NewMatchNoneQuery()`。
2. 每个词项用 `NewTermQuery(term).SetField(field).SetBoost(weight)` 构造。TermQuery 直接匹配已经分析好的词项。组内用 `AddShould`，以 `SetMinShould((n+1)/2)` 要求至少一半，向上取整。只有一个词项时直接使用该词项。
3. 同一字段内各关键词用 `AddMust`。标题和正文两组用 `AddShould(...).SetMinShould(1)`，标题词项权重 2，正文 1。若产品允许关键词分散在标题和正文，把字段间的 OR 放进每个关键词组，再对各组求 AND。

| 输入 | 实际条件 | 需要注意 |
|---|---|---|
| 人工智能 | 人工、工智、智能至少命中两个 | “人工 智能”也可能命中，不保证连续 |
| 人工 智能 | 同一个字段同时含“人工”和“智能” | 标题只有“人工”、正文只有“智能”时不命中 |
| TypeScript 语法剥离 | 同一个字段含 `typescript`，并命中“语法、法剥、剥离”中的至少两个 | 英文和中文各有自己的匹配要求 |
| 离 | 直接匹配单字“离” | 依赖索引中有该单字 |

精确标识符可单独写入 `NewKeywordField`，在查询端使用相同的归一化规则，再用 TermQuery 匹配。需要连续短语时，可以给独立的短语字段加 `SearchTermPositions()`，在两端使用相同的 `cjk.Analyzer()`，查询用 `NewMatchPhraseQuery(text).SetField("phrase").SetAnalyzer(cjk.Analyzer())` 检查顺序和位置。混合文本中，单双字索引会为连续汉字的最后一个单字多占一个位置，下一词的位置可能与双字查询不一致。即使所有双字都命中，Boolean AND 也无法保证它们在原文中连续出现。

## 排序、分页和计数

```go
req := bluge.NewTopNSearch(10, noteQuery(text)).
    SortBy([]string{"-_score", "_id"}).
    WithStandardAggregations()
it, err := reader.Search(ctx, req)
```

- **列表和翻页**。按分数降序，再按唯一 ID 升序。只按分数时同分文档依赖内部编号，段合并或重建可能改变顺序。固定 Reader、查询和排序，下一页对新请求调用 `After(last.SortValue)`，上一页用 `Before(first.SortValue)`。保留全部排序键，跨请求保存时深拷贝每个字节串。只保存分数会跨过部分同分结果。不要再叠加 `SetFrom`。
- **精确统计**。`WithStandardAggregations()` 提供精确总数、最高分和耗时。仅需显示“1000+”时可再加 `WithTotalHitsThreshold(1000)`。检查 `it.Aggregations().CountIsExact()`，为真时展示 `Count()` 原值，为假时展示下限。截断计数不改变排名。没有请求计数时，不要把默认值解释为零命中。
- **查询成本**。深偏移会扩大候选窗口。游标分页、位置、评分解释、逐条聚合或其他排序可能走普通收集路径，第一页的性能数据不能代表这些请求。检查 `Search`、`Next` 和读取字段时的错误。
- **快照**。只读任务可复用 `OpenReader(cfg)`，有写入的服务可在一批更新后获取新的 `w.Reader()`。已有 Reader 始终读取原快照。旧请求结束后再关闭旧 Reader。跨多页要求视图一致时，让这次翻页持有同一个快照，并设置合理的保留期限。

## 中文查询实测

### 检索质量

[示例测试](../benchmarks/textsearch/zhsearch/main_test.go)用默认标准 BM25、内存单批次、分数加 ID 和标准聚合，对[原始 207 篇合成笔记及 60 条带标注查询](../benchmarks/textsearch/zhnotes/README.md)运行上述策略。**0 条空结果，58/60 条首位相关，平均 Recall@10 为 92.5%。** 标注等级 1、2 都计为相关。每条查询分别计算前十覆盖的已标注相关文档比例，再对查询取平均。标注仅覆盖这套小样本，调整策略时还应检查自己的单字、专名、代码、标点和跨字段样本。

### 与 Bleve v2.5.7 的耗时对照

下表来自[10 万篇合成笔记的原始数据](benchmarks/posting-windows-20261213/final/notes.csv)，使用 `de8ad2a`、10 段、串行 `OpenReader`、关闭倒排缓存、Top 10、标准聚合和精确总数。两个引擎使用相同的预分词输入，Bluge 选用 `similarity.NewBleveBM25Similarity()`。每条查询预热 1 次、计时 7 次，先取单条 P50，再按组取中位数。倍数为 Bleve 耗时除以 Bluge 耗时。各类别 12 条，总体直接汇总全部 60 条。

| 类别 | 纯分数 Bluge / Bleve（ms） | 倍数 | 分数加 ID Bluge / Bleve（ms） | 倍数 |
|---|---:|---:|---:|---:|
| 字符重叠 | 0.917 / 3.373 | 3.68× | 0.973 / 3.853 | 3.96× |
| 经典术语 | 1.088 / 3.172 | 2.92× | 1.171 / 4.033 | 3.44× |
| 新词 | 1.131 / 3.358 | 2.97× | 1.040 / 4.177 | 4.02× |
| 短词 | 0.378 / 1.042 | 2.76× | 0.424 / 1.711 | 4.04× |
| 中英混合 | 0.998 / 2.129 | 2.13× | 1.014 / 2.403 | 2.37× |
| **总体** | **0.948 / 2.819** | **2.97×** | **0.954 / 3.403** | **3.57×** |

这组查询保留 ID 次级排序的总体开销很小，中英混合的相对优势最小。两引擎逐条精确总数一致，合计 163,317，跨引擎排名可能不同。[另一轮独立建库](benchmarks/posting-windows-20261213/notes.csv)使用 `228795e`，13 段，对应总体 2.65× 和 3.38×。两轮同时改变了提交与段数，不能用它们的差值估计单项优化效果。

计时包括取回 ID，排除建库、查询构造和校验。扩展到 10 万篇的数据只用于计时，尚未覆盖业务回表、权限过滤、百万篇中文笔记或线上尾延迟。平台、版本、原始样本和命令见[实验报告](posting-windows-20261213.md)。原 README 的 `LOCATION` 是高跳过率的单个英文词，不能据此推算中文查询倍数。

## 什么时候开缓存和并行

| 使用场景 | 建议 |
|---|---|
| 普通中文笔记搜索 | 先用默认串行、缓存关闭。上表的分数加 ID 查询开 8 MiB 缓存后为 0.944 ms，允许 4 路并行为 0.938 ms，差距很小。 |
| 同一快照重复查询高频词组合 | 单独试 `cfg = cfg.WithPostingCacheBytes(8 << 20)`。按活跃快照分别估算预算，冷建增加首次耗时，缓存不驱逐，随快照最后关闭而释放。实际内存还包括分配器等开销。 |
| 多段、大量命中、请求并发低 | 单独试 `cfg = cfg.WithSearchParallelism(4)`，上限包含调用方。中文对照中仅 13/60 条实际分成两个区。并发高时同时观察吞吐、P95、P99 和分配量。 |
| 频繁更新或大量低频查询 | 优先记录实际段数、快照生命周期、首次耗时和分配量。不要只用一次预热后的热门查询决定全局配置。 |

## 升级与索引兼容性

**`v0.10.0` 到 `019ad28` 仍使用 `zapx-bluge v3`。** 只升级迭代器、解码器、评分或排序无需重建已有 v3 索引。

- 旧版 `NewBigramFilter(true)` 可能在空白、英文或标点前漏掉最后一个单字。示例中正文含 `语法剥离 tsstrip.wasm`，用 `v0.10.0` 重新建库后搜“离”得 0 条，新版重新建库后得 1 条。升级读者无法补出缺失的词项。对受影响文档用原文执行更新，无法确定范围时在新目录全量重建，核对命中数和有序 ID 后再切换。
- 从纯双字改为单双字也要重新索引需要单字检索的字段。早于 v3 的文本段需要从源数据重建。仅改变查询阈值、排序或缓存配置无需改写分词结果。
- [二进制大小与格式说明](text-binary-size-20261213.md)列出同一入口编译出的文件大小、v3 与定宽实验的差别，以及向量 Collection 的独立版本号。
