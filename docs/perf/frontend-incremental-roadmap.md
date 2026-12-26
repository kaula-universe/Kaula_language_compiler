# 前端 / 多 TU 增量性能路线图

本文件记录基准对比（Kaula vs Jalium / Riddle / GCC）中定位到的前端与增量路径开销。
**已落地并通过单元测试 / `-race` / 全量回归的项见 `docs/incremental-cache.md` §5.6、§5.6.1；
本文件仅列尚未实施的结构性改动，及其落地前必须满足的验证门槛。**

> 门槛要求：以下改动影响前端解析、语义归属或并发模型，必须在带本地回归语料 + 可出 native
> 二进制的 CI 上完成「改动前后产物逐字节一致 / 行为一致」对照，并在 10k 行单文件与 41 文件
> 两个工程上跑出收敛的分阶段打点（probe / precompile / assemble / materialize / TU-clang /
> link）后，方可合入。未通过该门槛前，不在缺少 native 复现环境的分支上投机提交。

## 已落地（cache 层，低风险、已验证）

- 前端快照分组 / 数量上限淘汰，杜绝随编辑次数线性膨胀。
- 快照读取廉价元数据（上下文 / 路径 / 源哈希）先比对，再读大体积 `.c` / TU 产物校验。
- `ComputeLinkFingerprint` 进程内 memo，消除一次编译内两次重复全目录扫描。
- 快照 TU 产物 / 入口 C 去重写盘：JSON 只存内容哈希，源只落 `-tu/` 与独立 `.c`。
- **B1（已落地）**：`localImportRegistry` 一次 parse 本地 import 闭包，各 `collectLocal*`
  收集器复用同一份 AST，消除重复词法/语法解析；保留环检测、错误记录与先到先得语义。
- **增量探测去重（已落地）**：多 TU 下以源文件内容哈希跳过未变 TU 的 probe / 快照写入重复
  parse，probe 阶段仅复用 `ProbeCaptured` 的 TU 复用条目，并缓存进程内 import 环境模块集合；
  详见 `docs/incremental-cache.md` §5.9。

## 待办（按预期收益排序）

### B2（P1）：全量 prelude 下沉为共享头文件

**现象**：`tuOwnerIndex.HeaderBlock` 汇总全部 TU 的 prelude + 带 guard 的接口段，
`localCfg.TUPrelude = s.tuHeaderBlock` 注入每个定义 TU（`main.go:785`），入口 TU 再注入
`split.Prelude + split.Headers`（`main.go:555`）。C 源体积 ≈ N × 全程序接口段，clang 对
动态 prelude 重复解析 N 次（现有 PCH 只覆盖运行时头，覆盖不到这段动态接口）。

**方案（保守优先）**：把 `HeaderBlock` 落成一个 `kaula_tu_prelude.h`，各 TU 以 `#include`
引用而非全文贴入；include guard 已具备，语义不变。后续再评估是否做成 PCH 供全部 TU 消费。

**风险**：guard 命名冲突、顺序依赖、各 TU 可见性差异。
**门槛**：N 个 TU 生成的 C 经 clang 编译产物与改造前等价；C 体积与 clang 解析耗时下降。

### B3（P2）：TU 前端并行化

**现象**：现有并行只在 `clang -c` 层（`multi_tu.go` 的 `compileTUsParallel`，上限 16 worker）；
probe、precompile、assemble、materialize 写盘、LTO 链接仍串行。

**方案**：probe 与正式两遍的 parse+sema+opt+codegen 按 TU 并发；共享 state（map / slice）
按路径汇总或加锁。注意单例语义分析上下文、错误收集器与 codegen 状态的归属。

**风险**：并发安全、错误聚合顺序、共享可变状态。
**门槛**：race 检测干净；多 TU 产物与串行结果一致；多核前端耗时下降。

### A1（P1）：单文件局部改动走真正前端增量

**现象**：`astIncrementalProbe` 在 AST 有变化时返回 `nil, nil, plan`（`main.go:7389`），
单文件只有一个 TU，改任意函数体都退回 Stage 1→2→2.5→3a 整条重跑；探针本身还用反射
`CanonicalASTHash` 全量序列化 AST。

**方案**：单 TU + 仅 BodyOnlyChanged 时，按函数粒度复用已解析 AST / codegen 产物重建
`Output`，避免整前端重跑；或在快照命中路径直接复用 `frontendSnap.Output` 并做生成 C 级局部 diff。

**风险**：增量复用的产物一致性、函数签名 / 类型联动变化的失效判定。
**门槛**：改动单函数体后增量路径不进 Stage 1/2/3a，产物与全量编译等价。

### A3（P2）：函数级对象缓存的链接与清单开销

**现象**：`tryFuncObjectSplit`（`main.go:6289`）串行遍历全部 frag 做存在性检查；最终链接
带 `-flto`，frag.o 为 bitcode，链接期对全程序再做一次 LTO。

**已确认不做**：不主动在增量路径剥 `-flto`。LTO 是为跨 TU / 跨函数内联有意开启（`main.go:5300`
注释），关闭会损失二进制优化；是否仅 release 开启需在可对比二进制质量的基准上决定。

**可落地项**：
- **已落地**：frag 存在性检查改为一次性 `ReadDir` 建 `.o` 基名集合，替代逐个 `os.Stat`。
- **已落地（A3a）**：frag 编译复用现有 TU worker 池并发（`funcobj_parallel.go` 的
  `compileFragObjects`），见下节「A3a：函数级对象并发编译」。
- 待 native 基准验证后：维护 frag 键 → 对象的清单文件，避免每个增量对全部片段重复重算哈希。

### A3a（P1，已落地）：函数级对象并发编译

**现象**：`tryFuncObjectSplit` 在冷编或大范围函数体变更时，逐个 frag 串行写 `.c` 并
`clang -O2 -flto -c`。10000 行单文件（668 个函数 frag）冷编中，Stage 1+2 合计仅约 20ms，
耗时几乎全在 Stage 3 的串行 frag clang（3 vCPU 环境下约 40s）。

**实现**：`compiler/cmd/kaulac/funcobj_parallel.go` 提供 `compileFragObjects`，
将 frag 构建抽象为纯数据 `fragBuildTask`，复用 `tuWorkers`（`KAULAC_TU_JOBS` /
`runtime.NumCPU()` / 上限 16）并发执行。

**边界情况与确定性保证**：
- 输出 `objs` 与 verbose 日志严格按输入 frag 顺序返回，与 worker 完成顺序无关；链接命令行
  逐字节确定。
- 写盘仍复用 `compileToObjectAtomic`（临时文件 + 原子 rename），每个 frag 独占自己的 `.c` / `.o`。
- 按 `ObjPath` 串行预先选代表任务去重，避免重复路径被并发写入。
- 编译参数切片每次显式新分配，规避 `append(prefix, args...)` 共享底层数组的数据竞争。
- 全部待编译任务都会尝试；失败时按输入顺序返回第一个失败者的诊断（`函数名 + 编译器输出`），
  错误稳定可复现。
- `jobs <= 1` 或 `KAULAC_TU_JOBS=1` 时退化为等价串行路径；无 frag 需编译时不起 goroutine。
- 不改动 frag 拆分资格、缓存键、编译旗标或链接参数，语义零变化。

**验证**：
- `go test -race ./...` 全绿；新增 6 个单测覆盖顺序确定性、真实并发度、复用/串行退化、
  重复路径去重、失败顺序稳定性、真实 clang 原子落盘。
- 1000 行 5 文件 / 10000 行 1 文件 / 10000 行 41 文件 ×（冷编、无改动、改空白、改底层函数体），
  与基线二进制逐字节一致（SHA256 全等）。
- `KAULAC_TU_JOBS=1/16` 产物逐字节一致、verbose 日志逐行顺序一致。
- 3 vCPU 环境下 10000 行单文件冷编 42991ms → 31217ms（1.38×）；`KAULAC_TU_JOBS=2` 可达
  约 26.7s（1.61×）。高核数机器建议按实际 CPU 与内存调整 `KAULAC_TU_JOBS`，避免 clang
  过度订阅导致资源争用。

## 打点基线

合入任一结构性改动前，先用 `-verbose` 分阶段计时确认占比，避免优化错地方：
probe → precompile → assemble → materialize → TU-clang → link。
