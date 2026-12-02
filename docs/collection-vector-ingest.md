# Collection v5 向量灌入实战指南

`Collection` 在一份 BM25 文本语料上维护多个独立的向量空间；应用负责分块、算 embedding、选择模型与切换流量。下面三种构型使用同一套写入、检索和维护 API。完整可运行的纯 Go 示例见 [example_collection_test.go](../example_collection_test.go)，磁盘布局见 [Collection v5 存储说明](separate-vector-storage-experiment.md)。

## 1. 选择向量空间构型

| 构型 | `VectorSpaceSpec` | 适用场景 |
| --- | --- | --- |
| Collection Flat | `Storage: "flat"`；`SegmentMaxVectors: 0` 为单块，正值为多块 | 纯 Go 精确检索，不需要原生库；不设置 `Quantization` 或 `FlatThreshold` |
| Collection USearch 单大图 | `Storage: "usearch"`，`SegmentMaxVectors: 0`，`FlatThreshold: 0` | 希望每个空间只维护一张 HNSW 图，可以接受溢出时整图合入 |
| Collection USearch 多块 HNSW | `Storage: "usearch"`，推荐 `SegmentMaxVectors: bluge.DefaultCollectionMultiSegmentMaxVectors`（65,536），可选 `FlatThreshold: 2048` | 大语料持续灌入；分块独立发布，查询并发检索各块并合并命中 |

USearch 需要 ABI 5 原生库，通过 `CollectionConfig.LibraryPath` 或 `BLUGE_USEARCH_LIBRARY_PATH` 配置。`Storage` 省略时继承 Collection 的默认后端（默认 `"usearch"`）；USearch 的 `Quantization` 可选 `f32`、`f16`、`bf16`、`i8`，省略时继承 `USearchOptions.Quantization`（默认 `f32`）。例如：

```go
cfg := bluge.DefaultCollectionConfig("./kb")
cfg.LibraryPath = "/path/to/native/library"

spec := bluge.VectorSpaceSpec{
	ID:                "bge-m3-v1",
	Model:             "bge-m3",
	ModelRevision:     "1",
	Dims:              1024,
	Similarity:        bluge.VectorCosine,
	Storage:           "usearch",
	Quantization:      bluge.VectorQuantizationBF16,
	SegmentMaxVectors: bluge.DefaultCollectionMultiSegmentMaxVectors,
	FlatThreshold:     2048,
}

col, err := bluge.OpenCollection(cfg)
if err != nil {
	return err
}
defer col.Close()
if err := col.CreateVectorSpace(spec); err != nil {
	return err
}
```

构建或合并 USearch 分块时，向量数 **小于** `FlatThreshold` 的块使用精确 Flat；达到阈值则使用 HNSW。空间规格创建后不可修改，要切换模型、维度或分块策略，请新建空间。

## 2. 按导入方式写入

`UpsertDocuments` 返回各文档的 `DocumentRevision`，用其 ID 和 revision 构造 `VectorRecord`。`UpsertVectors` 点查当前文本 revision，拒绝任何已过期的记录。包括冷启动在内，只要新批次和已提交 Delta 合计不超过 `DeltaMaxRecords`（默认 4,096）、`DeltaMaxBytes`（默认 32 MiB，含日志及帧开销），且单帧 payload 不超过 64 MiB，就追加到 Delta。新空间首笔小批发布的是仅含 Delta 的第 1 代（`parts: []`），不用先建图；超过任一限制则发布新的合入代。

### 方式一：批量直灌

先分批写文本，再把模型输出装成一个 `[]bluge.VectorRecord` 调用 `UpsertVectors`。首个向量批次超出 Delta 限制时直接建块；如果批次可进 Delta，可在导入结束时调用 `CompactVectors(spaceID)`。适合能在应用内暂存向量的导入任务，见 `ExampleCollection_bulkIngest`。

### 方式二：多块流式直灌（推荐）

设置正的 `SegmentMaxVectors`，每批写文本、计算向量并立即 `UpsertVectors`，通常不必为了导入扩大 Delta。溢出合入时，满块沿用已有的 `.vec`/`.meta` 引用，不复制、不重写；可以容纳新数据的未满尾块才会重写，否则从新块继续写。启用 `FlatThreshold` 后，尾块合并达到阈值时从 Flat 晋升为 HNSW。这样，追加型多块灌库不再像 v4 单 Base 一样反复重写整个历史语料，不产生满块的梯形写放大。

导入结束后调用 `CompactVectors(spaceID)`，归并剩余 Delta、剔除失效向量并在需要时整理碎片。见 `ExampleCollection_streamingIngest`：用 `SegmentMaxVectors: 4` 和小 Delta 演示首批进日志、溢出建满块、收尾压缩共享满块。

### 方式三：单大图，导入期扩大 Delta

必须使用单大图且希望分批发送向量时，在打开 writer 前按预计总条数、向量维度和 ID/revision 长度提高 `DeltaMaxRecords`、`DeltaMaxBytes`。每批仍须满足单帧 64 MiB 限制；要避免中途重复合入，累计记录数与字节数也必须在导入期设置的限制内。导入结束调用 `CompactVectors(spaceID)`，关闭 writer，再按在线限制打开。Delta 在读侧以 float32 解码到 Go 堆，过大的 Delta 会增加压缩及查询的内存压力；需要长期流式追加时优先选多块。

## 3. 断点续灌与元数据免重算

- 用 `reader.PendingVectors(ctx, spaceID, after, limit)` 分页拉取缺失或过期的向量。将上一页最后一个 ID 作为下一页的 `after`，在同一个 reader 快照上完成一轮分页；要跟进新写入的文档，再打开新 reader。回填遇到 `ErrVectorRevisionConflict` 时，应读取当前 revision 后重试对应文档。
- 用 `UpsertDocuments(docs, versions...)` 传入每篇文档的非空 embedding 输入版本。只改标签或权限时复用版本，正文等实际输入变化时才换版本。省略版本会生成新 revision。见 `ExampleCollection_pendingBackfill`。
- 同一份文本可挂多个模型空间。用 `col.Reader(spaceID)` 或 `bluge.OpenCollectionReader(cfg, spaceID)` 只选择并租用需要的空间，使用后及时关闭。见 `ExampleCollection_multiSpaceAndCompaction`。

## 4. 冷开、筛选与删后维护

- **冷开与 Go 堆**：已发布向量代的 `SyncedTextEpoch` 和打开的文本快照 epoch 相同且非零时，首次向量状态统计和检索无需扫描文本 revision。失配时，有分块的空间通过 `PostingsIterator` 单遍流式核对；仅有小 Delta 时可按 ID 点查。`part-*.meta`（`BCMT` v1）通过只读 mmap 访问，不在 Go 堆建立逐文档字符串 map；Flat 的 `part-*.vec`（`BCFL` v1）也是 mmap，Delta 不在此列。`PendingVectors` 仍需按文本 ID 枚举待回填文档。
- **重复筛选**：在同一个 reader 上用 `PrepareVectorFilter` 缓存每块的过滤计划，再用 `VectorSearchPrepared` 复用。匹配项超过该块物理槽位的 50% 时用补集作黑名单（USearch 使用 `search_excluded`）；较少时用白名单。全匹配和零匹配单独处理，失效向量不会命中。
- **删后压缩**：`DeleteDocuments` 只写文本，失效向量立即不参与查询，但不会触发物理压缩。用不加载 `.vec` 的 `VectorStatus` 观察 `StaleVectors`，按需要调用 `CompactVectors`。合入时，满足格式和建图选项等条件、仍有至少 256 个存活槽位的 HNSW 块，在本次淘汰和合入后累计死槽均不超过 20% 时可增量复用图，超出则自动重建受影响的块。20% 是**合入时的选择门槛**，不会因一次文本删除自动启动压缩。
- **回收与校验**：旧 reader 持有租约时，旧代及其引用的分块仍保留；只有所有保留代都不引用分块时才回收。关掉旧 reader 后用 `col.Maintain(ctx, spaceID)`，或在没有 writer 时用 `bluge.MaintainCollection` 回收。用 `bluge.VerifyCollection` 校验目录、分块和已提交的 Delta。
