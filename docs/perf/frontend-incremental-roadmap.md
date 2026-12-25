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

## 待办（按预期收益排序）

### B1（P0）：消除本地 import 重复 parse

**现象**：同一个被导入的 `.kl` 被解析 5–6 次。`cmd/kaulac/main.go` 中以下收集器各自
独立走一遍本地 import 依赖图，并在各自闭包内 `lexer.NewLexer + parser.Parse()` 解析每个
导入文件：

| 收集器 | 位置 | 收集内容 |
| --- | --- | --- |
| `collectLocalImportSymbols` | `main.go:4202` | pubFuncs / exportSet |
| `collectLocalPubFuncReturns` | `main.go:4267` | 函数返回类型 |
| `collectLocalAllFuncs` | `main.go:4394` | 全部函数名 |
| `collectLocalPubVars` | `main.go:4444` | pub/export 变量名 |
| `collectLocalPrefixDefs` | `main.go:4327` | prefix 模板 / 前缀函数 |
| `collectLocalPubTypes` | `main.go:4500` | 导出类型信息 |

**方案**：
1. 新增 `parseLocalImportRegistry(program, inputDir) map[string]*ast.Program`：按入口的本地
   import 闭包做一次带环检测的遍历，每个绝对路径只 parse 一次，结果按路径登记。
2. 上述收集器改为消费这份注册表，去掉各自闭包内的 `lexer/parser` 调用；保留现有的环检测、
   `noteLocalImportParseErrors` 报错记录与遍历顺序语义。
3. `storeFrontendSnapshot`（`main.go:7192`）目前对非入口 TU 再 `parseKLForIncremental`
   一遍取 AST 摘要；在注册表已保留 AST 的前提下直接复用，去掉这一遍 parse。

**风险**：语义归属（哪些符号归哪个文件、裸名重导出转发）、解析报错路径必须与现状一致。
**门槛**：收集器输出（函数 / 变量 / 类型 / 返回类型 / 前缀）在回归语料上与改造前逐键一致；
41 文件工程冷编前端耗时显著下降。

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

**可落地项**（待 native 基准验证后）：
- frag 存在性检查改为一次性 `ReadDir` 建对象名集合，替代逐个 `os.Stat`；
- 维护 frag 键 → 对象的清单文件，避免每个增量对全部片段重复重算哈希；
- frag 编译可复用现有 TU worker 池并发（与 B3 的并发基础设施一并落地）。

## 打点基线

合入任一结构性改动前，先用 `-verbose` 分阶段计时确认占比，避免优化错地方：
probe → precompile → assemble → materialize → TU-clang → link。
