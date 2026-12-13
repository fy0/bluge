# 全文检索最佳实践

[English](search-best-practices.en.md) · [中文分词与标注集](chinese-search.md) · [编码和查询实测](adaptive-postings-20261213.md)

适用于 Bluge 的 `Writer`、`Reader` 和 BM25 文本检索。先确定哪些内容必须能搜到、是否需要连续短语和稳定翻页，再决定索引哪些字段。**通用列表建议从 Top 10、分数降序、唯一 ID 升序、精确总数、串行、关闭倒排缓存开始。** 只在业务数据上验证过收益后调整。

## 按内容选择字段

| 内容或需求 | 建库 | 查询和取舍 |
|---|---|---|
| 英文产品名、技术文章、保留原词形 | `NewTextField` 默认的 standard，Unicode 分词后转小写 | `MatchQuery` 也用 standard。`RUNNING` 能匹配 `running`，`run` 不会匹配 `running`。标点可能被分词器拆开。 |
| 英文自然语言、词形变化 | 写入和查询都显式用 `en.NewAnalyzer()` | 去英文所有格、转小写、去停用词、提取词干。能用 `run` 找到 `running`。全是停用词时按无匹配处理。需要搜这些词时保留 standard 字段。 |
| 中文笔记、单字和短词 | Unicode 分词、宽度归一、小写、`cjk.NewBigramFilter(true)` | 查询用 `cjk.Analyzer()`，连续汉字以相邻双字为主，单独的字仍可查询。只需要双字时，可在建库端也用该分析器，先检查单字召回。 |
| 中英混合、API 名称和中文说明 | 同上，英文转小写且保留词形 | 按空白分组，分别要求英文和中文关键字命中。没有空白时先查看实际词项。需要强制出现的产品名可另加必选条件。 |
| 版本号、路径、订单号、区分大小写的符号 | 原值或统一归一化后写入 `NewKeywordField` | `NewTermQuery` 精确查整个词项。`Go-v1.2.3` 与 `go-v1.2.3` 默认不同。整段查找和拆词查找可分两个字段。 |
| 连续短语、引号搜索 | 只在需要的字段上加 `SearchTermPositions()`，位置会占空间 | 用 `NewMatchPhraseQuery`，确保两端位置一致。短语检查分析后的词序，不能保证大小写、标点、空格逐字节相同。逐字匹配需取原文验证。 |
| 返回标题、排序或分面 | 要返回原文才用 `StoreValue()`，要按值排序用 `Sortable()`，分面用 `Aggregatable()` | `NewDocument` 的 `_id` 已存储、可排序。只回 ID 再查业务库时，正文通常无需重复存储。 |

### 英文示例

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

三个查询分别用于词形匹配、短语、完整标识符。示例为说明差异而重复索引文本，业务只保留需要的字段。`MatchQuery` 默认 OR，`SetMinShould(2)` 按分析后的词项计数，AND 要求所有词项出现。查询端不会从已建索引推断自定义分析器。已分析好的词项直接传给 `TermQuery`，避免二次分词。

### 中文和混合文本

[完整示例](../benchmarks/textsearch/zhsearch/main.go)将标题权重设为 2，正文为 1。每个空白分隔的关键词至少匹配一半词项，向上取整。多个关键词须在同一字段内满足，标题与正文取 OR。过滤空组，全部为空时使用 `NewMatchNoneQuery()`。

- 搜“人工智能”时，“人工、工智、智能”满足两个即可，因此“人工 智能”也可能命中。需要连续时使用位置查询。混合短语跨越汉字和英文边界时，单双字并存的索引和只用双字的查询可能产生不同位置，建议给短语单独建两端分析器一致的字段。
- 搜“TypeScript 语法剥离”时，必须含 `typescript`，并满足“语法、法剥、剥离”中的两个。需要允许标题有 TypeScript、正文有语法剥离时，先在每个关键词内对字段求 OR，再对关键词求 AND。
- 高频单字 OR 常带来大量候选。先用标注样本比较召回、首位相关率和空结果，再试更严格的组内阈值。权重和 50% 都是起点。不要只靠收紧条件来获得更短的耗时。

在仓库根目录运行以下命令。测试覆盖大小写、词干、停用词、短语与 AND 的区别、标识符、中文末字、混合关键词和标注集。详见[英文用例](../benchmarks/textsearch/zhsearch/fields_test.go)和[中文用例](../benchmarks/textsearch/zhsearch/main_test.go)。

```powershell
Set-Location benchmarks/textsearch
go run ./zhsearch
go test -count=1 -v ./zhsearch
```

## 结果、分页与计数

```go
req := bluge.NewTopNSearch(10, q).
    SortBy([]string{"-_score", "_id"}).
    WithStandardAggregations()
it, err := r.Search(ctx, req)
```

- **同分和翻页**。仅需首屏且允许同分换序时，可只按分数。合并或重建可能改变同分结果的内部顺序。需要稳定翻页时，业务保证 ID 唯一，在同一 Reader 上用同一查询和排序。下一页用新请求的 `After(last.SortValue)`，上一页用 `Before(first.SortValue)`，逐个深拷贝所有排序键，不再叠加 `SetFrom`。换快照后即使 ID 唯一，文档集合和 BM25 统计也可能变化。
- **快速路径仍执行排序**。只保留 `size + from` 个最佳候选。分数已经严格落后时可以省去 ID 读取。分数相同仍需遵守显式次级键。不能因为分数接近就擅自丢弃候选。分页、位置、解释、其他排序或逐条聚合可能回退到普通收集。
- **总数和分面**。`WithStandardAggregations()` 返回精确计数、最高分、耗时。只显示“1000+”时可加 `WithTotalHitsThreshold(1000)`，先检查 `it.Aggregations().CountIsExact()`，再把 `Count()` 解释为精确值或下限。精确排名不变。逐条分面仍要处理全部匹配。不要把未请求的计数当作零命中。
- **生命周期**。检查 `Search`、每次 `Next`、读字段、批量写入与关闭错误。读完再关闭 Reader。传递带截止时间的 context。更新同一 ID 用 `Update`，避免反复 `Insert` 产生重复文档。后台批量写入后发布新的 `w.Reader()`，待在途请求结束再关闭旧快照。只读任务可复用 `OpenReader`。

## 按负载调整

| 现象 | 优先尝试 | 同时检查 |
|---|---|---|
| 低频词或小索引 | 复用 Reader，避免每次打开索引。分别计时查询构造、检索、取字段和回表 | 首次耗时、分配、实际段数。少量命中很难从并行和解码优化中受益。 |
| 高频 OR、AND、MinShould | 从默认 v3 开始。密集路径可复用倒排位图，先计数，再为需要评分的窗口读词频 | 逐类比较相同匹配条件。输入倒排数包含重复文档，不能当成唯一命中数。 |
| 重复访问少量热门词、快照寿命长 | 单独试 `cfg = cfg.WithPostingCacheBytes(8 << 20)` | 预算按快照计算，首次构建会变慢，先到先占、无驱逐，最后一个引用释放后回收。记账量小于实际进程内存。 |
| 多段、单请求慢、并发低 | 单独试 `cfg = cfg.WithSearchParallelism(4)`，上限含调用者 | 实际分区数、吞吐、P95、P99 和分配。设置上限不保证分区，单段不会因此拆成四段。 |
| 高并发、内存敏感 | 先让不同请求并发，单请求保持串行，测完再开缓存或并行 | v3 新路径单个活跃密集查询最多 16 个词，每词最多两张 128 KiB 临时位图，复用缓冲区。另算缓存、多快照、GC 和业务内存。 |
| 更新和删除多 | 按可接受的可见延迟和内存调整批次，观测合并后的真实段数 | 同时测写入、关闭、合并、查询、峰值内存和删除后尾延迟。建库批次不等于最终段数。 |
| 短语、权限过滤或分面开销大 | 在相同过滤和计数语义下独立测，再放回混合流量 | 从预热开始单独移除高成本类别做对照。权限条件必须在返回结果和统计前生效。 |

## 上线和迁移

1. 在原文上抽查词项及位置，再核对固定快照的命中总数、排序后 ID、分数、排序键、最高分和业务聚合。重复运行并覆盖删除、合并与重开。参见[验证规范](search-validation.md)。
2. `b65bad4` 仍用 **zapx-bluge v3**。本轮兼容优化无需重建。调整分析器、补位置、旧版 CJK 漏末字时，需要从原文重写受影响文档。全量重建用新目录，核对后切换，保留旧目录直至验证完成。
3. [实验编码](adaptive-postings-20261213.md)只供基准程序使用。正式文本后端没有可开启的 v4。向量 Collection 有独立版本号。跨引擎比较时固定分词、排序、统计和存储配置，不能从单个英文词的结果推算中文或业务请求速度。
