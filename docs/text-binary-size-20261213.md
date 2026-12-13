# 文本搜索程序体积与索引格式

后续 [v3 位图读取与自适应编码实验](adaptive-postings-20261213.md)分别比较了程序大小、整库字节数和实际查询。早期原型的 73.6% 增幅只涉及一个稀疏词的倒排，不能用来估算整库或可执行文件的变化。

2026-12-13。比较发布标签 `v0.10.0`（`eac0628`）、本轮倒排优化前的 `1a3b608` 和优化后的 `019ad28`。

**用 README 的原程序重新编译，发布版从 4.56 MiB 增至 4.73 MiB，比 `v0.10.0` 增加 175 KiB（3.75%）。** 其中最后一轮相对 `1a3b608` 增加 34.5 KiB（0.72%）。现有文本索引继续使用 v3。

## 同一程序的发布体积

下表给出 Windows amd64 下的文件字节数。每行横向比较相同入口。不同应用链接到的代码不同，完整 YXNote 客户端需要用其自身发布参数单独测量。

| 编译入口 | `v0.10.0` | `1a3b608` | `019ad28` | 相对 `v0.10.0` |
|---|---:|---:|---:|---:|
| [README 文本基准](benchmarks/text-search-20261018/runner.go.txt) | 4,780,032 | 4,923,904 | 4,959,232 | +175 KiB，3.75% |
| [中文检索示例](../benchmarks/textsearch/zhsearch/main.go) | 4,461,056 | 4,588,544 | 4,622,336 | +157.5 KiB，3.62% |
| [仓库命令行工具](../cmd/bluge/main.go) | 3,209,216 | 3,207,680 | 3,222,016 | +12.5 KiB，0.40% |

README 的 4.60 MiB 来自 [2026 年 10 月的 `1df08ad`](text-search-benchmark-20261018.md)。按原参数重建得到 4,819,456 字节，SHA-256 也与[历史记录](benchmarks/text-search-20261018/summary.json)一致。以该次为起点，到 `019ad28` 增加 136.5 KiB（2.90%）。比较发布包时请先选定基线。

### AVX2 增加了多少

在 `019ad28` 上额外构建两种变体。`scalar` 通过 Go 构建覆盖文件仅替换 Bluge 自己的 AVX2 入口和汇编，保留 Go 批量解码。`purego` 使用全局构建标签，会同时改变依赖库选用的实现。

| 程序 | 默认发布版 | 仅移除本库 AVX2 | `-tags=purego` |
|---|---:|---:|---:|
| README 文本基准 | 4,959,232 | 4,945,408 | 4,853,248 |
| 中文检索示例 | 4,622,336 | 4,609,024 | 4,517,888 |

单独移除 AVX2 后文件分别缩小 13.5 KiB 和 13 KiB。这是最终链接文件的差值，包含链接对齐等影响。其余增量来自多轮改动，未按单个函数分摊。运行时关闭倒排缓存或并行仍会保留对应的实现。缓存预算指活跃快照的内存用量，和可执行文件字节数分开计算。

### 复现

在包含上述提交的仓库根目录，用 Go 1.24.6、Python 3 和 Git 运行[体积测量脚本](../benchmarks/textsearch/binary_size.py)。脚本将指定提交解压到临时目录，复制相同入口，构建后读取文件大小和 SHA-256。只需源码和 Go 依赖，不需要下载语料或打开索引。

```powershell
python benchmarks/textsearch/binary_size.py
```

本次使用 Windows amd64、`CGO_ENABLED=0`、`GOAMD64=v1`、`GOWORK=off`、空 `GOFLAGS` 和 `go build -trimpath -buildvcs=false -ldflags="-s -w"`。[原始 CSV](benchmarks/text-binary-size-20261213.csv)包含 14 个构建，两次独立构建的字节数和摘要全部一致。中文示例只编译 `main.go`，不链接标注语料、测试或 Bleve。工具链、目标平台、源文件和构建参数变化都可能影响体积。

## v3、定宽原型和 v4 分别指什么

### 内置文本段

`v0.10.0` 和 `019ad28` 都只内置 **zapx-bluge v3**。[版本常量](../internal/zapxtext/build.go)、[默认插件注册](../index/config.go)和[读入检查](../internal/zapxtext/api.go)均指向 v3。实测给内置写入器设置 `WithSegmentVersion(4)` 会在打开时返回 `unsupported version 4 for segment type: zapx-bluge, supported: [3]`。没有可切换的文本 v4。

| 对照项 | 当前 v3 | 定宽倒排实验 |
|---|---|---|
| 文档编号 | 普通倒排使用 Roaring 位图，单命中有专用表示 | 每 64 个文档编号一个 64 位掩码 |
| 频率与字段长度 | 词频和位置标记、字段长度按变长整数分块编码 | 同一窗口的命中行按 2、3、4 或 12 字节定宽编码，另测试了单存例外值 |
| 读取 | 已支持批量读取，兼容的 amd64 CPU 自动选用 AVX2 | 预先知道候选掩码时可直接定位部分记录 |
| 使用范围 | 正式读、写和合并 | [测试文件](../internal/zapxtext/posting_layout_test.go)中的原型，未进入发布程序 |

对照新版 v3，定宽原型在长、短字段的完整扫描上约快 13%，但稀疏词扫描耗时约为 v3 的 4.5 倍，该词项的编码体积增加 73.6%。预选实验提前提供了候选掩码，未测生成掩码、位置流、随机跳转、评分和合并的完整成本。详细条件见[编码实验](posting-windows-20261213.md#定宽窗口原型)。目前继续写入 v3。

可选的 `WithPostingCacheBytes` 在内存中缓存频率和长度。它与定宽原型都按 64 个文档处理，但不会改变索引文件。升级和补齐旧分词器漏词的条件见[中文检索最佳实践](chinese-search.md#升级与索引兼容性)。

### 向量 Collection

向量集合的 `collection.json` 有独立版本号。历史 Collection v3 使用单个基础索引。v4（`8d4383c`）在此基础上增加可追加的 Delta Flat 增量日志、`CompactVectors` 合并和按空间配置存储与量化。v5（`3c9314d`）引入内存映射元数据和分块管理，可复用已写满的块。

当前 [Collection 版本](../collection.go)为 v5，[加载代码](../collection_storage.go)会拒绝旧版清单。旧向量集合需要按当前格式重新构建。只使用文本 `Writer` / `Reader` 的应用无需处理 Collection 迁移。参见[向量灌入指南](collection-vector-ingest.md)和[存储决策](adr-001-vector-storage-and-quantization.md)。
