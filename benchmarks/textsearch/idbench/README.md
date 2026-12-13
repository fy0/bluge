# ID 排序、布尔组合与混合词频验证

原文建库另有 `-text notes`（10 段中文）、`-text scale`（25 段中文）和 `-text articles`（7 段英文）三组。用同一参数配合 `-build -docs N` 建库，去掉 `-build` 后测量。`-text lexical` 读取 articles 快照，从预热开始排除短语查询。具体参数和结果见[自适应倒排对照](../../../docs/adaptive-postings-20261213.md)。

用同一份固定索引验证不同版本的常驻查询。语料、段布局和查询在调参前冻结。[默认生成器](workload.go)与[混合词频生成器](mix.go)仅构造合成数据，不读取业务索引或笔记。结果文件只包含类别、统计、校验摘要和耗时。

## 复现

在 `benchmarks/textsearch` 目录用 PowerShell 7 执行。选择尚不存在的实验目录，基线 `1176f37` 和工作树分别链接同一个测量命令。基线只建一次索引。每个布局、版本和轮次单独启动进程，轮换布局和版本的执行顺序。

```powershell
$env:GOMAXPROCS = '8'
$env:GOMEMLIMIT = '2GiB'
$run = '../../tmp/idbench-run'
New-Item -ItemType Directory -Path $run -ErrorAction Stop
git -C ../.. archive --format=zip --output=tmp/idbench-run/base.zip 1176f37
Expand-Archive "$run/base.zip" "$run/base"
Copy-Item go.mod "$run/base.mod"
Copy-Item go.sum "$run/base.sum"
go mod edit "-modfile=$run/base.mod" "-replace=github.com/fy0/bluge=$run/base"
go build "-modfile=$run/base.mod" -o "$run/before.exe" ./idbench
go build -o "$run/after.exe" ./idbench
& "$run/before.exe" -build -index "$run/ids" -docs 48000
$layouts = 'ordered','permuted','prefix'
$modes = 'before','after','parallel'
foreach ($i in 1..3) {
    foreach ($l in 0..2) {
        $layout = $layouts[($i+$l-1)%3]
        foreach ($j in 0..2) {
            $mode = $modes[($i+$j-1)%3]
            $exe = if ($mode -eq 'before') { "$run/before.exe" } else { "$run/after.exe" }
            $p = if ($mode -eq 'parallel') { 4 } else { 1 }
            & $exe -index "$run/ids" -layout $layout -workers 8 -parallel $p -rounds 20 >> "$run/$mode-$i.jsonl"
            if ($LASTEXITCODE -ne 0) { throw "idbench failed for $mode $layout $i" }
        }
    }
}
python ./idbench/summarize.py --runs 3 --rounds 20 "$run/before-*.jsonl" "$run/after-*.jsonl" "$run/parallel-*.jsonl" > "$run/summary.csv"
```

## 负载

各布局使用相同的正文和标签。正文按空白分词，含 1–40 个填充词和独立出现的三个词，概率为 51%、33%、21%，各重复 1–4 次。每 401 篇有一个长尾词。所有文档带同一个类型标签，约 1/13 有置顶标签，约 40% 有对应标题。文档生成、ID 排列和测量派发使用不同的固定 PCG 随机序列。

| 布局 | 段大小占比 | ID | 删除 |
|---|---|---|---|
| ordered | 单段 | 递增，固定宽度 | 无 |
| permuted | 9、32、13、29、17% | 随机置换，变长后缀 | 无 |
| prefix | 11、5、23、2、17、36、6% | 50 字节，长公共前缀，递减 | 从编号 0 起每 11 篇删除一篇 |

各布局同时改变了 ID 与分段条件。比较版本时固定布局，不能用跨布局差距单独归因于 ID 顺序、段数或删除。默认 BM25、Top 10、标准聚合、精确总数。15 条请求组成等权混合负载。

- `ties` 包含 8 条定向查询。全同分 `tie`、稀疏同分 `sparse`、类型和加权标题形成的两档得分 `tier`、全同分并跳过 37 条的 `page`，各测分数降序后按 ID 升序或降序。
- `controls` 包含 7 条对照。全同分只按分数排序、无匹配、长尾词、三词 OR、三选二、跨字段加权和稀疏过滤。除纯分数外均带 ID，三选二使用 ID 降序，其余升序。

### 密集布尔查询

用同一份索引测[另一组 15 条请求](dense.go)。这组保留了语料和布局，改变了查询。三词 OR、跨字段三选二、五选三、两词 AND 和嵌套组合分别跳过 0、9、23、3 和 61 条，各测纯分数、分数加 ID 升序和分数加 ID 降序。使用非整数权重，覆盖需要多次累加和应用组权重的评分。

按上面的命令另选输出目录，测量时增加 `-dense`，汇总时增加 `--dense`。首次查询列改为 `first_dense_ns`，对应三词 OR 纯分数排序。汇总用 `case=score/asc/desc` 分别合并三类排序。Raw 计数反映实际评分工作量，不能据此断定某个查询必然进入批处理循环。

### 混合词频与字段长度

本组单独建库。按上方复现命令改用基线 `1a3b608` 和新实验目录，保留编译与进程轮换步骤。建库和测量时都加 `-mix`，汇总时加 `--mix`。不能与 `-dense` 合用。将相应行替换为下列命令。

```powershell
& "$run/before.exe" -mix -build -index "$run/mix" -docs 48000
$layouts = 'short','long','churn'
# 在原循环中调用当前版本
& $exe -mix -index "$run/mix" -layout $layout -workers 8 -parallel $p -rounds 20 >> "$run/$mode-$i.jsonl"
# 所有进程结束后汇总
python ./idbench/summarize.py --mix --runs 3 --rounds 20 "$run/before-*.jsonl" "$run/after-*.jsonl" "$run/parallel-*.jsonl" > "$run/summary.csv"
```

| 布局 | 段大小占比 | 正文填充词数 | 删除 |
|---|---|---|---|
| short | 31、17、24、28% | 2–24 | 无 |
| long | 12、7、19、41、13、8% | 在 short 基础上增加 128–338 | 无 |
| churn | 同 long | 同 long | 从编号 5 起每 17 篇删除一篇 |

三个布局在删除前的 ID、标题和查询词出现情况相同。short 和 long 同时改变字段长度与段布局，long 和 churn 可单独观察删除的影响。[生成器](mix.go)用两条独立 PCG 序列控制语料和 ID 置换。正文按空白分词，`t0` 到 `t9` 的基础出现概率依次为 88%、74%、61%、52%、41%、32%、23%、14%、5%、2%。每 733 篇轮换一组词，将其概率降为原来的三分之一并向下取整到整数百分比。每个出现的词重复 1–8 次，另有 1/97 的概率增加 64 次。每 577 篇加入一次 `needle`，约 27% 的标题命中 `t4`。

每组查询分别按分数降序、分数降序加 ID 升序执行，共 18 条，均使用 Top 10、标准聚合和精确计数。首次查询列 `first_mix_ns` 对应 `wide/score`，汇总用 `case=score` 和 `case=asc` 分别合并两种排序。

- `wide` 与 `six` 对 `t0` 到 `t7` 分别做 OR 和八选六。`two` 对 `t2` 到 `t5` 做四选二。`and` 对 `t0` 到 `t2` 取交集。
- `weighted` 对标题 `t4` 和正文 `t1` 到 `t5` 的五选三取并集，权重分别为 2.6 和 0.85。
- `mixed` 对 `t0` 与 `needle` 取并集，`sparse` 对 `t8`、`t9` 与 `needle` 取并集。`common` 与 `tail` 分别是 `t0` 和 `needle` 单词项对照。

在单独的目录执行 `-mix -build -shuffle -docs 73513`，可以复现[随机删除对照](../../../docs/posting-windows-20261213.md)。它更换语料和 ID 的种子，`churn` 的删除对象由独立的随机排列选出，删除后剩 69,189 篇。测量仍用 `-mix`，汇总用 `--mix`。两组的索引指纹不同，需分开汇总。

### 倒排评分缓存

被测版本支持 `WithPostingCacheBytes` 时，可在测量命令加 `-cache-bytes 8388608`，给被测 Reader 的快照设置 8 MiB 预算。参考 Reader 保持默认配置。基线 `1a3b608` 不支持该功能，运行基线时省略参数。默认值 0 关闭缓存并保持原输出格式。

预算为正时，JSONL 增加 `cache_budget_bytes` 和 `cache_used_bytes`。后者记录所有查询预热结束时快照已计入预算的字节数，允许为 0。两个请求并发度共用这一读数，无法据此推算进程实际驻留内存。不同预算请使用不同模式名，例如 `cache8m-1.jsonl`。汇总脚本会核对同一模式的预算一致且占用未超限，CSV 列保持不变。

### 逐项测试 ID 优化

在仓库根目录执行 `python benchmarks/textsearch/idbench/ablate.py > ablation.csv`。脚本用 Go 的 `-overlay` 在临时目录生成不同版本，每版跑四次独立进程。每轮轮换测试顺序，记录 [BenchmarkIDLayout](../../../search_layout_bench_test.go) 的每次操作耗时、评分和分配。若目标分支的条件已改变，脚本会停止，避免将相同的构建当作不同方案。

## 计时与结果核对

[验证代码](verify.go)在另一个只读 Reader 上隐藏 BM25 的可选接口，附加逐条消费的 `type` 词项聚合，让普通收集器完整遍历并加载每个匹配的字段。该聚合只用于构造参考结果。每个进程先单独计时当前负载的首条查询，默认负载为全同分加 ID 升序，列名 `first_tie_asc_ns`。此时已读取文件计算快照指纹，操作系统的文件缓存可能已热。每条请求预热一次，核对参考结果并对返回窗口的存储 ID、文档号、分数、排序键、ID DocValues 和统计量计算摘要。首次及每次计时查询均在计时外核对精确总数、最高分、窗口长度、文档号、得分、排序键和 ID DocValues。固定快照内文档号唯一定位存储 ID。未枚举窗口外全部匹配。

`-workers` 指独立请求并发数，先测单请求，设为 1 时只测单请求。`-parallel` 指每个请求的协程上限。每轮打乱整组请求，各工作协程完成上一个请求和核对后再取下一个。单次计时从 `Reader.Search` 到取完结果和聚合，不含查询构造、校验或存储字段读取。整组吞吐包含调度和验证。分配按 Go 堆累计增量计算，含测量开销。未采集 RSS、CPU 时间和缓存命中率。

`raw_postings`、`raw_scored`、`partitions` 及 ID 计数来自同一组预热，两个请求并发度共用。并发计时中实际分区数可能不同。普通路径的 Raw 计数为零。OR 输入包含重复文档。三个 ID 指标均仅统计 Raw Top-N。`id_comparisons` 为专用 ID 比较次数，`id_blocks_skipped` 为通过 ID 边界跳过的块数，`id_values_loaded` 为完整读取 ID DocValues 的次数。旧版本缺少这些指标时写入 null，CSV 留空。

[汇总脚本](summarize.py)使用 Python 3 标准库，按 `模式-轮次.jsonl` 文件核对快照、摘要、段长、运行条件和样本数。每个文件包含全部布局。分位数对原始样本合并后取最近秩，样本少时 P99 可能是最大值。计数为预热均值。仅 `case=all` 有整组 QPS、分配和首次查询的中位数。各层级汇总使用相同样本，勿重复相加。
