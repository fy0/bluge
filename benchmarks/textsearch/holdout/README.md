# 跨分布检索验证

在调参前固定语料生成器、查询、分段方案和测量顺序。用同一版本的命令分别链接两版 Bluge，只建一次索引。每次运行完整组合，保留退化场景。若根据本组测量调参，应另选未使用过的分布验证后续结论。

## 复现

从 `benchmarks/textsearch` 目录运行下列 PowerShell 命令，选择一个尚不存在的实验目录。命令将基线库解压到实验目录，保留工作区现有的模块配置。要求两个版本都能读取该索引格式。

```powershell
$env:GOMAXPROCS = '8'
$env:GOMEMLIMIT = '2GiB'
$run = '../../tmp/holdout-run'
New-Item -ItemType Directory -Path $run
git -C ../.. archive --format=zip --output=tmp/holdout-run/base.zip 4579739
Expand-Archive "$run/base.zip" "$run/base"
Copy-Item go.mod "$run/base.mod"
Copy-Item go.sum "$run/base.sum"
go mod edit "-modfile=$run/base.mod" "-replace=github.com/fy0/bluge=$run/base"
go build "-modfile=$run/base.mod" -o "$run/before.exe" ./holdout
go build -o "$run/after.exe" ./holdout
& "$run/before.exe" -build -index "$run/index" -docs 120000
& "$run/before.exe" -index "$run/index" -rounds 20 -workers 8 > "$run/before.jsonl"
& "$run/after.exe" -index "$run/index" -rounds 20 -workers 8 > "$run/after.jsonl"
& "$run/after.exe" -index "$run/index" -rounds 20 -workers 8 -parallel 4 > "$run/parallel.jsonl"
```

`-workers` 控制同时发送的独立请求数。默认先跑串行，再跑 8 个并发请求，设为 1 只测串行。`-parallel` 指单次查询的并行度上限，默认 1。最后一条需要被测库支持 `Config.WithSearchParallelism`。正式测量时轮换进程顺序、收集多轮结果，避免同时运行其他基准。可用 `go test ./holdout` 检查小规模数据、实际分段和参考结果。

使用 `-reverse` 反转布局顺序，或用 `-layout even`、`-layout skew`、`-layout deleted` 各启动一个独立测量进程。后一种做法将三个进程的输出依次追加到同一个全新文件，形成一组完整的 6 行记录。[实验报告](../../../docs/parallel-search-20261212.md)给出了轮换顺序和两种方法的差异。

## 固定工作负载

可给测量命令添加 `-without-ties`，从预热开始排除 `ties/score` 和 `ties/score+id`，只运行其余 18 个组合。这样可以观察高分配的全同分查询对混合吞吐和尾延迟的影响。汇总时相应添加 `--without-ties`。脚本会按 18 个组合校验完整性和吞吐。下文的 20 个组合指默认模式。

- [生成器](workload.go)使用 PCG(0x549f6c23, 0x98733511)。每种布局从同一随机状态生成相同的文档和固定宽度、非单调的 ID。每次批量写入对应一个段。输出中的 `segment_lengths` 记录实际段长，`live` 记录删除后的存活文档总数。
- `even` 使用 8 个等长段。`skew` 将文档按 2%、8%、1%、44%、3%、4%、7%、31% 分配到 8 个段。`deleted` 在相同倾斜布局上从编号 3 开始每隔 13 篇删除一篇，编号从 0 起。
- 正文用空白分词。随机填充 8–62 个词，另有概率增加 130–289 个或 1,024 个词。三个独立词的文档出现概率分别是 69%、39%、26%，词频随机为 1–7，偶尔追加 64 次。每篇还带一个 Zipf 长尾词。聚集词集中在前 20% 和后 10% 的文档。同分查询使用单独的关键字字段。
- 每种布局有 10 种查询，涵盖缺失、长尾、随机高频、局部聚集、同分、OR、三选二、AND、稀疏过滤和跨字段加权。每种查询各跑分数降序、分数降序再按唯一 ID 升序。固定 Top 10、标准聚合、精确计数和默认 BM25。每轮按 PCG(0x63ac9e77, 0x13c4b8d9) 重新打乱 20 个请求，串行和并发使用同一请求序列。并发只固定派发序列，完成顺序取决于调度。

## 输出与核对

[参考路径](verify.go)通过隐藏评分器的可选接口，强制普通 BM25 遍历。预热时对每条查询各执行一次参考搜索和一次被测搜索。每次计时搜索都核对精确总数、最高分、内部文档号、得分及有序排序键。固定快照中文档号对应唯一的外部 ID。计时外读取参考结果的存储 ID，结合总数、最高分、文档号、分数和排序键生成 SHA-256。摘要仅覆盖返回窗口和统计量，不验证窗口外所有 ID。

每行 JSON 对应一种布局和一个请求并发度。对比前先检查 `index_sha256`、`live`、各查询的 `total` 和 `digest` 一致。以下命令正常时没有差异输出。

```powershell
function Get-HoldoutChecks([string]$Path) {
    foreach ($line in (Get-Content -Encoding UTF8 $Path)) {
        $r = ConvertFrom-Json -InputObject $line
        foreach ($q in $r.cases) {
            "$($r.layout) $($r.workers) $($r.index_sha256) $($r.live) $($q.name) $($q.total) $($q.digest)"
        }
    }
}
$want = Get-HoldoutChecks "$run/before.jsonl"
Compare-Object $want (Get-HoldoutChecks "$run/after.jsonl")
Compare-Object $want (Get-HoldoutChecks "$run/parallel.jsonl")
```

- `times_ns` 记录单次 `Reader.Search` 至取完结果和聚合的时间，不含查询构造、打开索引、预热、存储字段读取或与参考结果比较。P50 和 P95 采用最近秩。20 个样本只能粗略观察尾延迟。
- `qps` 按完整混合请求数除以整组墙钟耗时计算，含调度、计时和结果核对。并发为闭环，每个工作协程收到上个结果后再取下一个请求。
- `raw_postings`、`raw_scored` 和 `partitions` 来自每格计时前的单次预热。分别表示 Raw Top-N 的输入 posting 数、实际评分候选数和并行分区数。普通路径前两项记录 0，基线库或串行执行的分区数记录 0。OR 的输入可能重复，不能据此推算被跳过的文档比例。并发计时阶段的可用分区数可能与预热不同。
- `bytes_per_op` 和 `allocs_per_op` 按整组运行期间进程内 Go 堆累计分配的增量除以请求数计算，含测量开销。未采集 RSS、缓存命中率和字段读取次数。这里只测常驻只读快照，不覆盖写入竞争、排队服务或冷启动。

## 多轮汇总与跨版本校验

[汇总脚本](summarize.py)只用 Python 3 标准库。从 `benchmarks/textsearch` 目录传入多个结果文件或通配符。文件名用 `模式-进程序号.jsonl`，例如 `before-1.jsonl`、`serial-1.jsonl`、`parallel-1.jsonl`。无编号的 `before.jsonl` 等价于第 1 次运行。以下示例要求每种模式各 3 次进程，每个进程每格测 20 轮。

```powershell
python ./holdout/summarize.py --baseline before --runs 3 --rounds 20 "$run/before-*.jsonl" "$run/serial-*.jsonl" "$run/parallel-*.jsonl" > "$run/summary.csv"
Import-Csv "$run/summary.csv" | Where-Object { $_.layout -eq 'all' -and $_.case -eq 'all' } | Format-Table mode,workers,samples,p50_ms,p95_ms,qps,bytes_per_op
```

- 每个文件应有三种布局、单请求和同一并发度共 6 行，每行 20 个查询与排序组合。各模式进程序号集合、Go 版本、GOMAXPROCS 及每格样本数须相同。脚本逐布局核对索引指纹、段长、存活篇数、查询命中数与有序结果摘要，复算分位数和吞吐，遇到不一致就终止。省略 `--runs` 或 `--rounds` 时只校验相对一致性，无法识别各版同时少跑的轮次。
- `layout=all` 合并三种布局，`case=all` 合并 20 个查询与排序组合。两者同时为 `all` 的行给出每个模式、每个并发度的全量指标。各层级包含相同原始样本，勿重复相加。P50、P95 和 P99 在合并后的原始耗时上取最近秩，保留各次运行的全部样本。每格只有几十条样本时，P99 可能就是最大值。
- `qps` 按总请求数除以总墙钟时间，`bytes_per_op` 和 `allocs_per_op` 按请求数加权。混合负载没有逐查询的独立吞吐或分配记录，这些列在单查询行留空。`parallel_warmups` 统计使用多个分区的预热次数，同一进程内不同请求并发度共用同一组预热结果。
- `*_change_pct` 为相对 `--baseline` 模式的百分比变化，计算式为 `(本组 / 基线 - 1) × 100`。吞吐提升为正，耗时或分配降低为负。改用 `--baseline serial` 可单独评价新版本的并行增益。汇报时同时检查全量、各布局和逐条退化结果。
