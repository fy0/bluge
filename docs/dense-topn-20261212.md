# 密集布尔查询和 ID 读取优化

2026-12-12，基线为 `e5c8b40`，对照 Bleve v2.5.7。本轮使用相同的 zapx-bluge v3 格式，旧 v3 索引可直接读取。下列测试都要求精确总数、Top 10 和精确排序。延迟降低比例按两组分位数之差除以基线分位数计算。

## 10 万篇合成笔记

[中文笔记实验](../benchmarks/textsearch/zhnotes/README.md)收录了原始样本、相关性标注、来源核对和独立复测命令。使用 `-notes` 可以在 Bluge 仓库内运行统一词项对照。

使用 YXNote `411bdc28` 的 207 篇标注语料和 60 条查询。每种配置启四个独立进程，每次预热全部查询后执行五轮，共 1,200 个样本。每格为合并样本按最近秩计算的 P50 / P95，单位毫秒。

| 计时范围 | 排序 | Bleve | Bluge 基线 | Bluge 本轮 |
|---|---|---:|---:|---:|
| 统一词项和查询规则 | 分数 | 1.023 / 2.261 | 1.009 / 2.490 | 0.547 / 1.210 |
| 统一词项和查询规则 | 分数、ID | 1.381 / 2.797 | 1.434 / 2.944 | 0.609 / 1.207 |
| 各自的 YXNote 适配器 | 分数 | 1.763 / 3.383 | 1.113 / 2.540 | 0.679 / 1.413 |
| 各自的 YXNote 适配器 | 分数、ID | 2.477 / 4.960 | 1.651 / 3.201 | 0.772 / 1.552 |

**统一查询规则**下，分数加 ID 的 P50 比旧 Bluge 低 57.6%，比 Bleve 低 55.9%。按每条查询的中位数比较，60 条都优于旧 Bluge，其中 57 条优于 Bleve。三者每轮均命中 163,317 次。计时外拉取全部结果，确认本轮 Bluge 与 Bleve 的 60 个命中 ID 集合相同，前十集合有 55 组相同，其中 52 组顺序也相同。两边的 BM25 实现仍有差异。新旧 Bluge 在四种测试配置下逐查询命中数一致，按顺序核对的前十 ID 摘要也一致。

**适配器**使用各自的字段配置和匹配策略，每轮 Bleve 命中 166,253 次，Bluge 命中 163,317 次。该组包含请求构造、打开查询读者和提取所需字段，不含权限过滤、数据库回表和 HTTP。性能差异同时受到查询规则和索引配置影响。

### 复测步骤

1. Windows amd64，i5-13600KF，GOMAXPROCS=8，GOMEMLIMIT=2GiB。笔记对照用 Go 1.27.4。复用 YXNote 的 `scripts/bluge-eval` 中的 `BuildDataset` 和 `note`，PCG 种子为 2026 和 1212。使用前一轮生成并关闭的索引，写入批次 50，合成文档 ID 为 `memo:` 加笔记 ID。
2. 统一组在写入时共用 `blugetext.IndexAnalyzer()` 生成的词流，用空白分词写入 title、body 两个字段，沿用[交叉基准](../benchmarks/textsearch/README.md)的字段映射和 Bleve 兼容 BM25。Bluge 有 8 个段。按空白拆分查询关键词，用 CJK 分析器产生相同的查询词项。每个关键词至少命中一半词项，向上取整，所有关键词须在同一个字段内满足。标题权重 2，正文权重 1。常驻只读句柄，计时从执行预构造的查询到取回前十 ID。
3. 适配器组对两个后端用相同的 memo 数据，通过 ApplyBatch 写入，关闭、重开，List 核对篇数。调用 Search 取第一页，SkipFields 开启，分别指定 `-_score` 和 `-_score, _id`。Bluge 使用 complete / half，Bleve 使用字段内 AND。
4. 在 YXNote 的临时 Go 模块文件中分别 replace 到旧版和本轮源码，复用上述索引。每种排序的运行顺序为 Bleve、旧版、本轮、本轮、旧版、Bleve、旧版、Bleve、本轮、本轮、Bleve、旧版。使用 QueryPerformanceCounter 计时。[原始记录](benchmarks/text-search-20261212/yxnote-dense.jsonl)中 pair 表示统一组，bench 表示适配器，old 和 new 分别表示 Bluge 基线和本轮。hits 为每条查询的命中数，samples_ns 按轮次和查询顺序记录。只保存配置、计数和耗时。

## 密集查询压力测试

使用 Go 1.24.6，在 `benchmarks/textsearch` 执行以下命令。测试生成器和笔记对照不同。表中选用 OpenReader、标准聚合、分数降序、ID 升序。数值为 P50 毫秒，百万篇每格只测五次，仅作探索性比较。

```powershell
$env:GOMAXPROCS = '8'
$env:GOMEMLIMIT = '2GiB'
go run . -docs 100000 -batch 50 -rounds 20
go run . -docs 1000000 -batch 1000 -rounds 5
```

| 查询 | 10 万 Bleve | 10 万 Bluge | 100 万 Bleve | 100 万 Bluge |
|---|---:|---:|---:|---:|
| 正文高频词 | 12.636 | 3.112 | 138.782 | 28.188 |
| 正文低频词 | 0.046 | 0.069 | 0.331 | 0.181 |
| 多字段加权高频词 | 26.659 | 5.406 | 289.172 | 54.221 |
| 加权 OR | 58.466 | 12.267 | 651.317 | 143.188 |
| 加权 AND | 12.253 | 6.600 | 136.529 | 62.840 |
| 加权 MinShould 2 | 46.533 | 9.892 | 510.845 | 108.311 |

[10 万篇原始 CSV](benchmarks/text-search-20261212/search-dense-100k.csv)的 Bluge 有 10 个段。两类读者各有 16/20 个组合中位数更低，低频词的四个组合均落后。[百万篇原始 CSV](benchmarks/text-search-20261212/search-dense-1m.csv)有 23 个段，OpenReader 和 Writer.Reader 分别有 20/20 和 19/20 个组合中位数更低。Writer.Reader 的正文低频词纯分数查询为 0.180 ms，Bleve 为 0.167 ms。全部精确计数均与 Bleve 相同。

## 执行策略和边界

- 每段的 `_id` DocValues 按需解压。缓存按段内文档号定位，块大小 1,024，使用 16 位偏移。块的解压数据超过 65,535 字节或每段缓存预算达到 64 MiB 时走原读取路径。多个活跃段的内存会叠加。预算统计块目录、偏移和数据，不含分配器开销。按段共享，合并生成的新段独立建表。旧 v3 索引不需要为了这些优化重建。此前分词遗漏的词项仍需从原文重建。
- 对块上界应用 MAXSCORE 分区。移除高上界子句后，若其余子句无法竞争，只有至少匹配一个已移除子句的文档才需要评分。精确总数仍覆盖全部匹配。同分时继续比较 ID。
- 对符合条件的多词查询，先观察至少 256 个候选。如果丢弃的块不超过八分之一，就可以切到每窗口 64 个文档的位图路径。规划器限制为 16 条活跃倒排表和 32 个表达式节点，至少 1,024 个输入 posting。窗口先判断分组阈值，再按原有顺序累加得分和权重。长度差异大的 AND 保留原求交。该选择基于查询前段，后段分布变化可能降低剪枝收益。
- 百万篇加权 OR 仍对 942,856 条命中中的 942,790 条完成评分。单字段高频词只按分数时只需给 500,000 条中的 960 条评分。两者分别体现批量处理和块跳过的收益。raw_scored 不含未通过分组阈值的子句评分，raw_postings 允许重复文档。本轮未采集每次查询的字段读取次数、分配量、冷启动峰值或并发吞吐量。

设计参考 [Ding 与 Suel 的 Block-Max 论文](https://doi.org/10.1145/2009916.2010048)、[Lucene BooleanScorer](https://github.com/apache/lucene/blob/main/lucene/core/src/java/org/apache/lucene/search/BooleanScorer.java)、[Elastic 的 Block-Max MAXSCORE 分析](https://www.elastic.co/search-labs/blog/more-skipping-with-bm-maxscore)和 [Lucene SortedDocValues](https://lucene.apache.org/core/10_3_1/core/org/apache/lucene/index/SortedDocValues.html)。
