# 中文笔记检索实验

应用接入可从[中文检索最佳实践](../../../docs/chinese-search.md)和[可运行示例](../zhsearch/main.go)开始。在 `benchmarks/textsearch` 目录运行 `go test -v -count=1 ./zhsearch` 可在原始标注集上复测首位相关和 Recall@10。

[dataset.go](dataset.go) 包含 137 篇主题文档、70 篇背景文档和 60 条带分级相关性标注的查询。五类查询分别覆盖字符重叠、经典术语、新词、短词和中英混排，每类 12 条。标注 2 表示主要相关，1 表示次要相关。只有原始 207 篇文档有标注。语料可直接从本目录读取，无需安装 Node 或下载数据。

## 来源与核对范围

采用 YXNote 提交 `411bdc285e93f96e028395b083eb3ceb70349879` 的 `scripts/bluge-eval/dataset.go`，仅将包名从 `main` 改为 `zhnotes`。上游文件按 LF 换行计算的 SHA-256 为 `ad21cf6d1becc7638606d0cc07efc0f81229df5de6fd571a13aece4e9ad826f6`。上游文件头标明合成文档和标注来自 XR 的 `experiments/js-engine-eval/bluge-seg-ablation`。核对到的两份 `BuildDataset` 函数一致。XR 实验目录没有可追溯的 Git 版本，未查到更早的公开下载地址或最初的编写方法。

那次实验比较了单字、CJK 双字、单双字，以及三种使用 [go-intl v0.9.0](https://github.com/go-quickjs/go-intl/blob/v0.9.0/segmenter.go) 的词典方案。后者调用 `NewSegmenter`，语言为 `zh-CN`，粒度为 `word`，对应 JavaScript 的 `Intl.Segmenter`。ICU 的 `cjdict` 是分词词典。核对 [Node 录制脚本](https://github.com/go-quickjs/go-intl/blob/v0.9.0/testdata/segmenter_node.js) 及其输出和 `intl_golden.txt`，没有匹配到任何一个完整文档标题。没有证据把这批检索样本归为 Node、ICU 或 Unicode 官方数据集。

本目录只收录实验用的短文、测试查询和标注。建库过程没有读取用户笔记、请求日志或现存业务索引。原 README 中的英文 `LOCATION` 基准使用[另一套公开语料](../../../docs/data-simplification-benchmark.md#data-set)。

## 运行

在 [benchmarks/textsearch](../README.md) 目录执行以下命令。

```powershell
$env:GOMAXPROCS = '8'
$env:GOMEMLIMIT = '2GiB'
go test ./...
go run . -notes -docs 207 -batch 50 -rounds 5 > notes-207.csv
go run . -notes -docs 100000 -batch 50 -rounds 5 > notes-100k.csv
```

- [生成器](../index.go)保留最初的 207 篇，再按 PCG(2026, 1212) 抽取两篇，取第一篇标题并拼接两段正文。下标为 20 的倍数时再追加八段，末尾加编号。扩展文档只用于计时，不能直接沿用原始相关性标注评估召回率。
- 索引时采用 Unicode 分词、宽度归一化、小写和 CJK 单双字。两种引擎写入同一份空格分隔词流。[查询](../main.go)按空白拆关键词，CJK 分析后每个关键词至少命中一半词项，向上取整。所有关键词须在同一字段内满足。标题权重 2，正文权重 1。
- 程序逐查询检查两个引擎的精确总数，检查重复查询和两种 Bluge Reader 的结果。输出只含查询编号、配置、计数和耗时。运行 10 万篇时，选取单个引擎、单一排序和精确计数的一组 60 行，`total` 合计应为 163,317。不要将不同排序或读者的行重复相加。
- 该入口复现[统一词项对照](../../../docs/dense-topn-20261212.md)的语料和匹配条件。这里逐条查询预热、重复计时，原报告轮流执行全部查询并合并多进程样本。两者的分位数口径不同。程序不加载 YXNote 适配器，也不计算 NDCG。
