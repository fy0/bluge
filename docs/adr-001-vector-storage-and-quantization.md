# ADR-001: 向量存储架构（Embedded vs Collection v5）与量化选型决策

- **状态**：Accepted
- **日期**：2026-12-03
- **基线提交**：`aa16428`（包含 Collection v5 重构 `871c475`..`bdd7362` 及 Embedded 过滤反转优化 `aa16428`）
- **适用范围**：`EmbeddedUSearchVectorBackend`、`Collection` v5（`usearch` / `flat`）、`usearch-ffi`（USearch 2.26.6 / NumKong 7.8.7）及下游 RAG/代码检索引擎

---

## 1. 背景与约束

在 Bluge 早期（`v0.7.0`）演进中，向量检索同时存在独立 sidecar（`FlatVectorBackend`、`USearchVectorBackend`）、Embedded USearch、以及多代 Collection 格式。大规模真实语料压测暴露了三个核心问题：

1. **旧 sidecar 内存代价不可接受**：在 `75,178 × 1024d` 真实语料（`pb2k`）上，`v0.7.0 Flat` sidecar 的构建期 Go 堆峰值高达 **3,144 MB**，稳态查询 Go 堆仍占 **397–694 MB**，无法满足单机嵌入式与边缘部署约束。
2. **多形态维护面过宽**：sidecar、旧版 Collection、Embedded 三套持久化和过滤路径重复演进，但缺乏统一的零堆（mmap）元数据设计。
3. **量化与硬件边界缺乏实测基准**：不同维度（256d 静态码向量 vs 1024d 稠密模型）、不同存储形态（Embedded vs Collection Single/Multi/Flat）及不同量化档位（F32/BF16/F16/I8/FP8/B1/SQ8）在磁盘、构建速度、延迟和纯向量召回率上的权衡需要可复现的实测结论支撑。

---

## 2. 架构决策

### 决策 D1：收敛为三种 mmap 零堆向量存储形态，抛弃旧 sidecar 与旧格式

彻底移除旧 sidecar backend 与 Collection v1–v4 兼容代码，收敛为三种均支持只读 mmap 零堆加载的形态：

1. **`EmbeddedUSearchVectorBackend`**（单目录，文本与向量共享 zapx segment 事务快照）：
   - 通过 `WithFlatThreshold(n)` 统一兼容小段精确扫描（`n = math.MaxInt` 即纯 Go 精确 Flat 模式）与大段 USearch HNSW。
2. **`Collection` v5 `usearch`**（独立 `text/` 与 `vectors/space-<id>/` 目录，`BCMT` mmap 元数据 + USearch mmap 视图）：
   - `SegmentMaxVectors = 0`：单图模式（Single-Graph），最少段数、最优高选择率/全量查询延迟。
   - `SegmentMaxVectors > 0`（如 `20,000`）：流式分块模式（Multi-Chunk），显著降低大图写入放大与构建耗时，并借助并行多段加速低选择率过滤查询。
3. **`Collection` v5 `flat`**（`BCFL` v1 mmap 连续 `float32` 行存储，纯 Go 零 native 依赖，100% 精确扫描基准）。

### 决策 D2：`Embedded` 与分离式 `Collection` 的工程选型边界

实测表明，完成 Collection v5 mmap 重构与 `aa16428` 过滤反转优化后，**两者在内存占用（均近零 Go 堆 `+0.01–0.08 MiB`）、冷启动（`4.5–6.2 ms`）以及未过滤 / 预编译过滤（`PrepareVectorFilter`）查询延迟上已处于同一量级**，核心取舍在于**架构耦合度、构建吞吐、未预编译过滤开销和磁盘元数据成本**：

| 维度 | `EmbeddedUSearch`（融合） | `Collection v5`（分离） | 实测结论 |
| --- | --- | --- | --- |
| **冷启动 + 首次查询** | `4.72 ms`（`+0.08 MiB` Go 堆） | `4.57–6.16 ms`（`+0.01–0.02 MiB`） | **打平**，均为零堆 mmap |
| **无过滤 / Prepared 过滤查询** | 20k×256d: `1.00 ms`（Unf）/ `5.74 ms`（1%） | Single `<0.5 / 5.23 ms`；Multi4 `1.00 / 3.14 ms` | **打平或 Collection 更优**（Multi 并行分块对 1% 过滤提速 ~1.8×） |
| **Raw 未预编译过滤** | 直接 segment-local docNum 映射 | 每次需 `docNum → BCMT external key` 转换 | 25%–75% 选择率下 Collection 慢 **+1.5–2.5 ms**；调用 `PrepareVectorFilter` 后完全消除 |
| **磁盘额外开销** | 无外部 key 映射表 | `BCMT` 元数据约 **`+119 B/vec`**（含 72B chunk ID） | 256d I8 下占比明显（`+29%`）；1024d 下可忽略（`~9%`） |
| **大规模构建耗时** | 随 zapx segment merge 反复重建 HNSW | 流式分块独立构建，不触发文本重写 | `pb2k` 75k×1024d：`Col-Multi4 BF16` **46s** / `I8` **24s** vs `Emb-USearch BF16` **195s**（**快 4×+**） |
| **多模型 / 异步向量化 / 独立重算** | 耦合在文本段内，换模型需重写整个索引 | 同一份 `text/` 挂多个 `VectorSpace`，独立发布与切换 Flat/HNSW | **Collection 独有优势** |

**选型准则**：
- **选 `EmbeddedUSearch`**：单模型、文本与向量 1:1 强绑定、追求单目录原子快照与极致紧凑体积（尤其是 `<= 256d` 代码/短文本索引）、或存在大量临时动态过滤条件无法复用 `PrepareVectorFilter` 的应用（如 `bce-go-rag` / `bluegrep` 单库模式）。
- **选 `Collection v5`**：需要多模型并存/灰度切换、文本入库与异步 embedding 解耦、大规模高频写入（用 `Multi-Chunk` 规避 HNSW merge 写放大）、或希望独立切换 `flat` / `usearch` 而不重建 BM25 文本索引。

### 决策 D3：量化档位全部开放可调，不写死默认值，文档提供明确边界

Bluge 内核**不写死**量化档位，所有参数均已通过公开 API 开放：
- Embedded 路径：`USearchVectorOptions`（[`vector_usearch.go`](../vector_usearch.go)）提供 `Quantization`（`f32` / `f16` / `bf16` / `i8`）、`Connectivity`（`M`）、`ExpansionAdd`、`ExpansionSearch`，默认仍保持保守的 `f32`（`M=16, efAdd=128, efSearch=64`）以确保零惊喜精确基线。
- Collection 路径：`VectorSpaceSpec`（[`collection.go`](../collection.go)）支持按向量空间独立配置 `Storage`、`Quantization`、`SegmentMaxVectors`、`FlatThreshold`。

各下游应用（如 `bce-go-rag` / `bluegrep`）应透出配置项允许用户按第 4 节指南调整，而非在业务层硬编码单一档位。

### 决策 D4：热路径工程规范

1. **批量 stored-field 水化**：zapx v3 使用 `storedBlockSize=32` Snappy 块压缩。循环内逐条 `VisitStoredFields` 会导致同一压缩块被重复解压。下游检索后水化必须使用 `VisitStoredFieldsBatch` 或 `VisitStoredFieldsByIDs`（按 docNum 升序批读，每个压缩块只解压一次）。
2. **高选择率过滤反转**：`EmbeddedUSearch`（`aa16428`）对匹配率 `100%` 的过滤走无过滤快速路径，对 `> 50%` 匹配率将白名单反转为黑名单（exclude list），避免传递/二分查找大白名单切片。
3. **重复过滤缓存**：Collection 路径对可复用的 scope/tenant/repo 过滤条件必须使用 `PrepareVectorFilter`。

---

## 3. 实测基准数据

> **环境说明**：Windows / amd64，CPU 支持 `AVX2 + F16C`（NumKong `haswell`），不支持 `AVX-512`（`skylake` 不可用）。
> **口径说明**：3.1–3.3 节中的 `R@10 / R@50` 均为**纯向量检索（Pure Vector）**相对精确 Float32 余弦 Top-K 的召回率；3.4 节 Semble 基准中的 `NDCG@10 / Recall@10` 为**混合检索（BM25 + 向量 + RRF + 代码重排）**的端到端业务指标。

### 3.1 Layer 0 同构对比（`20,000 × 256d BF16`，完全相同 text+vec schema）

| 形态 | 总磁盘 | 向量区 | 构建耗时 | 冷开 + 首查 | +Go Heap | Unfiltered | 1% Prep | 25% Prep | 75% Prep | 25% Raw | 75% Raw |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `Emb-USearch` (1 seg) | **13.13 MiB** | 12.03 MiB | 5.88 s | 4.72 ms | +0.08 MiB | 1.00 ms | 5.74 ms | 1.01 ms | 1.00 ms | **1.00 ms** | **1.01 ms** |
| `Col-v5 Single` | 14.88 MiB | 13.78 MiB | 6.17 s | **4.57 ms** | **+0.01 MiB** | **<0.5 ms** | 5.23 ms | 1.00 ms | **0.50 ms** | 2.52 ms | 3.04 ms |
| `Col-v5 Multi4` | 14.89 MiB | 13.79 MiB | **3.63 s** | 6.16 ms | +0.02 MiB | 1.00 ms | **3.14 ms** | 1.00 ms | 1.00 ms | 2.55 ms | 3.56 ms |
| `Col-v5 Flat` (F32) | 21.81 MiB | 20.71 MiB | **0.26 s** | 2.53 ms | +0.01 MiB | 10.63 ms | **<0.5 ms** | 2.94 ms | 8.22 ms | 4.46 ms | 10.65 ms |

### 3.2 大规模真实 Chunk 语料（`pb2k`：`75,178 × 1024d`）

#### A. 端到端完整 RAG 引擎（`bce-go-rag preselectbench`，含完整原文 stored fields + BM25 + 向量融合）

| 配置 | 磁盘总量 | 构建耗时 | Go 堆峰值 | 稳态 Go 堆 | OFF c=1 P50 | ON c=1 P50 (vec) | ON c=4 QPS | Subset-500 c=4 QPS |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `v0.7.0 Flat`（旧 sidecar） | 453.1 MB | 157.0 s | 3,144 MB | 397–694 MB | 289.7 ms | 294.5 ms (137.2) | 9.0 req/s | — |
| `Emb-Flat`（纯 Go，12 segs） | 383.9 MB | 117.4 s | 925 MB | 55–95 MB | 118.7 ms | 99.7 ms (30.1) | 27.8 req/s | — |
| `Emb-USearch F32`（7 segs） | 388.5 MB | 272.8 s | 896 MB | ~70 MB | 76.4 ms | 53.9 ms (8.8) | 55.1 req/s | 125.9 req/s |
| `Emb-USearch BF16`（7 segs） | 248.7 MB | 194.7 s | 870 MB | ~65 MB | — | 52.8 ms (7.0) | 60.9 req/s | — |
| `Emb-USearch F16`（7 segs） | 247.7 MB | 178.4 s | 889 MB | ~65 MB | — | 50.3 ms (6.8) | 56.8 req/s | — |
| `Emb-USearch I8`（6 segs） | **168.1 MB** | 153.0 s | **638 MB** | ~60 MB | — | **48.9 ms (5.3)** | **64.5 req/s** | **140.1 req/s** |

> 注：以上 `I8` 仅测延迟/吞吐/体积；**1024d 下 USearch `I8` 存在严重纯向量召回塌陷，详见 3.3 与 5.1 节**。

#### B. `Collection v5` 同语料实测（`75,178 × 1024d`，精简文本索引 `31.4 MB`）

| Collection 配置 | 总磁盘 | 向量区 | B/vec | 构建耗时 | Open | +Go Heap | Unf P50 | 1% Prep | 25% Prep | 75% Prep |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `Col-Flat` (F32) | 333.4 MB | 302.0 MB | 4,212 | **13.0 s** | 2.07 ms | +0.01M | 125.59 ms | **1.03 ms** | 35.66 ms | 97.40 ms |
| `Col-Single F32` | 344.0 MB | 312.6 MB | 4,361 | 116.9 s | 1.06 ms | +0.01M | 3.09 ms | 32.67 ms | 2.56 ms | 1.05 ms |
| `Col-Single BF16` | 197.2 MB | 165.8 MB | 2,313 | 76.3 s | 1.54 ms | +0.01M | 1.58 ms | 22.52 ms | 1.58 ms | 1.03 ms |
| `Col-Multi4 BF16` (`20k/part`) | 197.2 MB | 165.8 MB | 2,313 | **46.0 s** | 1.03 ms | +0.01M | 1.52 ms | **14.60 ms** | 2.63 ms | 1.51 ms |
| `Col-Single I8` | 123.8 MB | 92.4 MB | 1,289 | 50.5 s | 1.05 ms | +0.01M | 1.05 ms | 18.98 ms | 1.56 ms | 0.53 ms |
| `Col-Multi4 I8` | 123.8 MB | 92.4 MB | 1,289 | 24.4 s | 1.05 ms | +0.01M | 0.53 ms | 11.53 ms | 1.60 ms | 0.53 ms |
| `Col-Multi4 I8 M8` | **119.2 MB** | **87.8 MB** | **1,225** | **17.5 s** | **0.55 ms** | +0.01M | **0.52 ms** | **10.48 ms** | **1.04 ms** | **<0.5 ms** |

> 关键发现：`Col-Multi4`（`SegmentMaxVectors=20000`）相比 `Col-Single`，在**零额外磁盘开销**的前提下，将构建时间缩短 **1.66×–2.07×**，同时将 1% 稀疏过滤查询缩短 **1.54×–1.65×**。

### 3.3 量化体积与纯向量召回矩阵

#### A. Bluge `Emb-*` vs `Col-*` 真实代码向量（`21,804 × 256d`，`potion-code-16M-v2`，159 条真实 Semble 查询，文本基线 `7.08 MiB`）

| 变体 | 总磁盘 | 向量区 | B/vec | 相对裸 F32 | 构建 | 查询 P50 | 纯向量 R@10 | 纯向量 R@50 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `Emb-Flat` (F32) | 28.42 MiB | 21.34 MiB | 1,026 | 100.2% | 262 ms | 10.31 ms | 100.00% | 100.00% |
| `Emb-USearch F32 M16` | 31.51 MiB | 24.43 MiB | 1,175 | 114.7% | 3,200 ms | 0.51 ms | 98.55% | 96.79% |
| `Emb-USearch BF16 M16` | 20.86 MiB | 13.78 MiB | 663 | 64.7% | 2,250 ms | 0.51 ms | **98.49%** | **96.81%** |
| `Emb-USearch F16 M16` | 20.86 MiB | 13.78 MiB | 663 | 64.7% | 2,354 ms | 0.50 ms | **98.55%** | **96.89%** |
| `Emb-USearch BF16 M8` | 19.55 MiB | 12.47 MiB | 599 | 58.5% | 1,946 ms | 0.51 ms | 97.17% | 94.91% |
| `Emb-USearch I8 M16` | 15.54 MiB | 8.46 MiB | 407 | 39.7% | 1,823 ms | 0.51 ms | **94.97%** | **94.38%** |
| `Emb-USearch I8 M8` | **14.22 MiB** | **7.14 MiB** | **343** | **33.5%** | 1,629 ms | 0.51 ms | 94.09% | 93.13% |
| `Col-v5 Flat` (F32) | 31.60 MiB | 23.81 MiB | 1,145 | 111.8% | 661 ms | 9.93 ms | 100.00% | 100.00% |
| `Col-v5 Single BF16 M16` | 24.05 MiB | 16.26 MiB | 782 | 76.3% | 3,074 ms | <0.5 ms | 98.55% | 97.38% |
| `Col-v5 Single I8 M16` | 18.72 MiB | 10.93 MiB | 526 | 51.3% | 2,384 ms | <0.5 ms | 95.16% | 95.04% |
| `Col-v5 Single I8 M8` | 17.40 MiB | 9.61 MiB | 462 | 45.1% | 1,971 ms | <0.5 ms | 94.72% | 94.05% |
| `Col-v5 Multi4 I8 M16` | 18.73 MiB | 10.94 MiB | 526 | 51.4% | 2,307 ms | <0.5 ms | 95.85% | 96.08% |

#### B. 纯 Go 零图开销 Flat 量化对照（同 `21,804 × 256d` 真实语料）

| Flat 量化方案 | 向量体积 | B/vec | 相对裸 F32 | 扫描 P50 | 纯向量 R@10 | 纯向量 R@50 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `Flat F16`（`staticvec` 当前格式） | 10.65 MiB | 512 | 50.0% | 8.66 ms | 99.81% | 99.46% |
| **`Flat SQ8`**（per-vec max-abs int8） | **5.41 MiB** | **260** | **25.4%** | **5.58 ms** | **99.43%** | **98.99%** |
| `Flat SQ4`（4-bit packed） | 2.75 MiB | 132 | 12.9% | 7.09 ms | 91.19% | 92.72% |
| `Flat B1`（1-bit Hamming） | 0.67 MiB | 32 | 3.1% | 1.04 ms | 54.40% | 57.14% |
| `Flat B1(200) → Rescore` | 0.67 MiB (+重排源) | 32 | 3.1% | 1.04 ms | 97.23% | — |

#### C. USearch 2.26.6 扩展量化对照（`256d` 真实向量 vs `1024d` 聚类单位向量，纯向量 Recall）

| USearch 量化 | 256d 体积 (vsF32) | 256d 构建 | 256d P50 | 256d R@10 | 1024d 体积 (vsF32) | 1024d 构建 | 1024d P50 | 1024d R@10 / R@50 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `F32 Cos M16` | 24.38 MiB (114.5%) | 2.93 s | 0.085 ms | 98.30% | 80.96 MiB (103.6%) | 8.41 s | 0.223 ms | 99.90% / 99.30% |
| `BF16 Cos M16` | 13.74 MiB (64.5%) | 1.96 s | 0.057 ms | **98.30%** | 41.90 MiB (53.6%) | 5.20 s | 0.125 ms | **99.30% / 98.98%** |
| `F16 Cos M16` | 13.74 MiB (64.5%) | 2.04 s | 0.066 ms | **98.30%** | 41.90 MiB (53.6%) | 5.35 s | 0.134 ms | **99.70% / 99.26%** |
| `E4M3 Cos M16` (FP8) | 8.41 MiB (39.5%) | **50.35 s** | **1.318 ms** | 96.79% | — | — | — | — |
| `E5M2 Cos M16` (FP8) | 8.41 MiB (39.5%) | 2.15 s | 0.059 ms | 94.21% | 22.36 MiB (28.6%) | 5.06 s | 0.121 ms | 83.70% / 90.34% |
| `I8 Cos M16` | 8.41 MiB (39.5%) | 1.57 s | 0.046 ms | **94.78%** | 22.36 MiB (28.6%) | 2.77 s | 0.075 ms | **68.60% / 79.76%** |
| `I8 Cos M8` | 7.09 MiB (33.3%) | 1.31 s | 0.032 ms | 94.09% | 21.16 MiB (27.1%) | 1.98 s | 0.059 ms | **68.20% / 78.58%** |
| `B1 Ham M16` | 3.75 MiB (17.6%) | 1.25 s | 0.101 ms | 54.47% | 5.27 MiB (6.8%) | 1.21 s | 0.074 ms | 13.30% / 34.32% |
| `B1(200) → F32 Rescore` | 3.75 MiB (+源) | — | — | 97.04% | 5.27 MiB (+源) | — | — | 91.30% |

### 3.4 下游混合检索回归（Semble 8-Repo，159 条查询，BM25 + 256d staticvec 融合）

| 引擎 | Chunk 数 | 磁盘体积 | 索引均值 | P50 | P95 | NDCG@10 | Recall@10 | Token R@500 | 首次命中 Token |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `Semble`（Python 纯内存） | 12,268 | 28.7 MB | 1,124 ms | **2.48 ms** | 17.08 ms | 0.8003 | 95.28% | 73.27% | 330.3 |
| `bluegrep`（`v0.7.0`） | 21,804 | 43.4 MB | 1,123 ms | 3.11 ms | 6.98 ms | 0.8228 | 95.28% | 88.68% | 203.3 |
| `bluegrep`（`v5 + batch`） | 21,804 | 43.3 MB | **1,085 ms** | 3.00 ms | **6.05 ms** | **0.8228** | 95.28% | **88.68%** | **203.3** |
| `bce-go-rag`（`v0.7.0`） | 21,804 | — | 741 ms | 4.55 ms | 8.17 ms | 0.8246 | 96.86% | — | — |
| `bce-go-rag`（`v5 + batch`） | 21,804 | — | **731 ms** | **3.53 ms** | **7.57 ms** | **0.8246** | **96.86%** | — | — |

> 说明：`bluegrep` / `bce-go-rag` 采用更细粒度 AST 切块（Chunk 数比 Semble 多 **1.78×**）且使用落盘 mmap + Snappy 压缩索引；Semble 则将全部未压缩 Chunk 与 numpy 矩阵常驻 RAM（调用 OpenBLAS AVX2 SGEMV），因此在小库 P50 上略快，但 P95 随库规模线性恶化（**17.08 ms vs 6.05 ms**），且质量指标（NDCG@10、Token Recall@500、首次命中 Token）全面落后。

---

## 4. 量化档位选型指导（给用户与下游集成方）

| 场景 / 维度 | 推荐量化 | 建议 `M` / 分块 | 预期体积（相对裸 F32） | 预期纯向量 R@10 | 备注 |
| --- | --- | --- | --- | --- | --- |
| **通用默认（512d–1536d+，如 bge-m3 / qwen3 / OpenAI）** | **`bf16` 或 `f16`** | `M=16`；>50k 向量建议 Collection `SegmentMaxVectors=20000` | `~54%` | `99.3%–99.7%` | **首选甜点**：体积减半、查询比 F32 快 ~1.8×、几乎零精度损失 |
| **低维向量（`<= 256d`，如 model2vec / 静态词表模型）— 精度优先** | **`bf16` / `f16`** | `M=16` | `~65%` | `~98.5%` | 与 F32 召回几乎一致 |
| **低维向量（`<= 256d`）— 体积优先 / 混合检索（BM25+Vec）** | **`i8`** | `M=16`（极致瘦身可用 `M=8`） | `33%–40%` | `94.1%–95.0%` | 混合检索下 BM25 补位，端到端 NDCG 几乎无感，磁盘再省 ~40% |
| **高维向量（`>= 512d`）使用 `i8`** | **当前不推荐** | — | `~29%` | **68.6% (@1024d)** | 受上游 `cast_to_i8_gt` $L_2$ 缩放限制（见 5.1 节），待 $L_\infty$ 绕过优化落地后再开放推荐 |
| **绝对精确基线 / 小语料（`< 20k`） / 零 native 依赖** | `flat` (`f32`) | `WithFlatThreshold(math.MaxInt)` 或 `Collection flat` | `100%–112%` | `100.0%` | 纯 Go、构建极快、1% 稀疏过滤延迟 `< 1 ms` |
| **1-bit 二值量化（`b1`）** | 仅限**两阶段粗排 + 原向量精排** | — | `5%–18%`（不含精排源） | 直出仅 `13%–54%`；Top-200 重排后 `91%–97%` | 不可单独直出作为最终排序 |

---

## 5. 上游限制、CPU FP8 指令与根因分析

### 5.1 USearch `I8` 高维召回塌陷：上游自动转换的设计限制（非内存错误）

在 `usearch 2.26.6` 的 `include/usearch/index_plugins.hpp`（`cast_to_i8_gt`，1963–1986 行）中，当调用方传入 `f32` 向量写入 `i8` 索引时，USearch 执行如下转换：

```cpp
// 计算 L2 范数而非 L_inf 范数
magnitude = std::sqrt(sum(x[i] * x[i]));
typed_output[i] = static_cast<int8_t>(clamp(x[i] * 127.0 / magnitude, -127.0, 127.0));
```

上游源码在 1970–1972 行明确注释提醒：*"it's recommended to avoid automatic casting from floats to integers"*。

**数学根因**：对于 $D$ 维 L2 单位向量，各分量典型幅值为 $\pm 1/\sqrt{D}$：
- $D = 256$ 时：$127 / \sqrt{256} \approx 7.9$，大部分坐标落入 `[-16, +16]`，尚剩约 4–5 bit 有效动态范围（R@10 约 `94.8%`）。
- $D = 1024$ 时：$127 / \sqrt{1024} \approx 3.97$，绝大部分坐标被截断压缩到 `[-4, +4]`，直接丢弃约 5 bit 有效位，导致纯向量 R@10 塌陷至 `68.6%`。
- 更关键的是：即便调用方在外部把 `f32` 预放大，通过 `add(&[f32])` 传入仍会被 `cast_to_i8_gt` 重新除以 $L_2$ 范数抵消。

**Bluge 侧可行修复路径（零磁盘格式变化，仅限 `VectorCosine`）**：
- `metric_cos_i8_t`（底层 `nk_angular_i8`）对正数缩放严格不变（$\cos(\alpha a, \beta b) = \cos(a, b)$），且采用 `int32` 累加（`127^2 × dim` 在 `dim <= 130,000` 内无溢出风险）。
- 若 `usearch-ffi` 对 `MetricKind::Cos + ScalarKind::I8` 改为自行执行 **$L_\infty$ 量化**（`round(x[i] * 127.0 / max_j |x[j]|)`），并直接调用 USearch 的 `index.add(key, &[i8])` / `index.search(&[i8], k)` 绕过 `cast_to_i8_gt`，可在**不增加任何 scale 存储字节**的前提下，使 1024d `I8` 充分利用 `[-127, +127]` 全动态范围（预期纯向量 R@10 可恢复至 `~99%`，参考 3.3 B 节 `Flat SQ8` 的 `99.43%`）。注：该技巧不适用于 `VectorL2`（非缩放不变）和未归一化 `VectorDot`。

### 5.2 CPU 原生 FP8 指令现状与 `E4M3` / `E5M2` 实测反差

**CPU 端确实存在原生 FP8 SIMD 指令**，NumKong 7.8.7 已内置对应后端：
- **x86 Intel AVX10.2（Diamond Rapids）**：`numkong/spatial/diamond.h:89-93` 使用 `_mm512_cvthf8_ph` + `_mm512_dpph_ps`。
- **ARMv9.5+ NEON FP8（`FEAT_FP8` / `FEAT_FP8DOT4`）**：`numkong/spatial/neonfp8.h:80-82` 使用 `vdotq_f32_mf8_fpm` 四路硬件 FP8 乘加。

但在**当前主流 x86（Haswell / AVX2 + F16C，无 AVX-512）**上，两种 FP8 格式表现截然不同：
- **`E5M2`**（`dispatch_e5m2.c:225-230`）：与 IEEE `F16` 共享 5-bit 指数（bias=15），NumKong 通过单条移位 `byte << 8` 零成本转成 `F16` 再走硬件 `vcvtph2ps`（F16C），因此在 Haswell 上具备完整 `nk_angular_e5m2_haswell` 路径（`0.059 ms`）；缺点是仅 2-bit 尾数，1024d 纯向量 R@10 降至 `83.7%`。
- **`E4M3`**（`dispatch_e4m3.c:210-228` vs `265-270`）：Haswell 分支仅实现了 `nk_dot_e4m3_haswell`，**缺失 `nk_angular_e4m3_haswell` 与 `nk_euclidean_e4m3_haswell`**（AVX-512 `skylake`/`icelake` 才有）。因此在 AVX2-only CPU 上使用 `Cosine` 会静默退化到 `nk_angular_e4m3_serial` 纯标量解码，导致查询慢 **22×**（`1.318 ms`）、构图慢 **23×**（`50.35 s`）。

综上，**当前版本不将 `E4M3` / `E5M2` 暴露为 Bluge 公开量化档位**；待上游完善 AVX2 `angular_e4m3` 或完成 $L_\infty$ `I8` 绕过后再评估。

---

## 6. 单条 BM25 查询多段并行（暂不纳入计划）

曾评估是否像向量侧（`vector_usearch_embedded_search.go`）一样，在 `Snapshot` 上先汇总全局 `CollectionStats` 与 `docFreq` 构造共享 `BM25Scorer`，再按 segment 并行打分并用原子最低入堆分维持 Block-Max WAND 剪枝。

**决策：暂不纳入近期开发计划（Deferred / Opt-in 远期候选项）**，理由如下：
1. **侵入面大**：BM25 检索层面向全局 `docNum` 统一抽象，拆分为多段并行需要同时改造 `index.Snapshot`、`search/searcher` 组合检索器与 `search/collector`（含聚合与排序归并）。
2. **实测主瓶颈不在此**：154 万文档 / 20 段纯 BM25 Top-5 中位仅 `1.666 ms`；`bluegrep` 端到端仅 `3.00 ms`；高并发服务下多请求已打满 CPU，单查拆多核反而增加调度竞争。
3. **存在 ROI 高得多的直接优化**：`pb2k` 上 `branch=28–60 ms` 的真正开销来自 `HybridSearch` 文本/向量串行、`vectorFilterDocumentNumbers` 未设 `Score="none"` 导致未触发 `disjunction:unadorned` Roaring 位图合并，以及 `BooleanQuery` 缺少非打分 `Filter` 子句。

---

## 7. 后续演进计划（已启动分批实施）

1. **Batch 1 — `usearch-ffi` 与 Go 扩展量化**：
   - `Cosine + I8` $L_\infty$ 直写绕过 `cast_to_i8_gt`（零磁盘格式变化，修复 1024d 召回塌陷）；
   - 开放 `E5M2`（FP8，AVX2+F16C 快路径）与 `B1`（1-bit Hamming 二值量化）。
2. **Batch 2 — 纯 Go `Flat SQ8` 与 `Collection` 两阶段 Rescore**：
   - `Collection Flat`（`BCFL` header 保留位编码）与 `Embedded Flat` 增加 `SQ8`（per-vector `float32 scale + int8`，~25% 体积、零图开销）；
   - `Collection v5` 增加可选 `RescoreQuantization`（`sq8` / `f32`），支持 `B1`（或其他低位量化）粗排 + mmap 高精度两阶段精排。
3. **Batch 3 — 过滤快路径与 `HybridSearch` 并发**：
   - `AllMatches.SetScore("none")` 与 `vectorFilterDocumentNumbers` 启用无打分模式，释放既有 `disjunction:unadorned` / `conjunction:unadorned` Roaring 位图并交优化；
   - 新增 `BooleanQuery.AddFilter(...)` 非打分过滤子句与 `NewTermsQuery(field, terms...)` 高基数成员过滤；
   - `HybridSearch` 文本与向量两路并发执行，且过滤条件走 `AddFilter` 不污染 BM25 文本分。
4. **下游配置暴露**：在 `bce-go-rag`（`RAG_VECTOR_QUANTIZATION`）和 `bluegrep` 中正式开放量化配置项，并引用本 ADR 第 4 节作为选型指南。
