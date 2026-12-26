# 函数级增量编译缓存（Rust 式源码级缓存）

> 状态：已落地（v1.1.505+）。目标：**改一行只重编对应函数**，并提供带
> 版本标识的运行时组件缓存，编译器升级自动失效。

## 1. 缓存总览

| 层 | 内容 | 粒度 | 失效条件 |
|---|---|---|---|
| **前端快照（AST 增量）** | Stage 1 之前的生成 C + 前端派生状态 + Canonical AST / 声明摘要 / 依赖图 | 整程序 / AST 等价 / **TU** | 见 §5 |
| 整程序 .c 缓存 | 生成的 C 源码 | 整文件 | 源码/import/链接输入指纹/**编译器构建戳**任一变化 |
| **函数级对象缓存** | ctx.o + frag-\<函数\>-\<哈希\>.o | **函数** | 见 §2 |
| **运行时组件缓存** | std/runtime .o + PCH，RUNTIME-STAMP.json | 模块/组件 | 源码/C 编译器/优化级别/目标/**kaulac 版本标识**任一变化 |

## 2. 函数级对象缓存

生成的 C 用稳定注释标记每个顶层函数（`// __KAULA_FUNC_BEGIN/END`），
编译阶段拆成两部分：

```
ctx-<key>.c / ctx.h   上下文 TU：includes + 类型 + 前置声明 + 全局变量定义
frag-<name>-<key>.c   片段 TU：#include "ctx.h" + 单个函数的定义（含提升的嵌套函数）
```

- **ctxKey** = SHA256(ctx.h 内容 + ctx.c 内容 + 编译器构建戳 + 优化级别 +
  编译命令)；版本 banner（含时间戳）不参与哈希。
- **片段键** = SHA256(片段 C + ctxKey)。改一行只改该函数的键，仅重编该函数。
- 类型/全局/签名任一变化 → ctxKey 变化 → 全部片段失效（保守，正确性优先）。
- 编译器升级 → buildStamp 变化 → 全部失效，绝不复用旧编译器生成的对象。
- **自愈回退**：任一环节失败（跨 TU static 引用如 lambda/类方法、罕见 C
  形态等）整体回退单 TU 编译路径——正确性永远有单 TU 兜底。
- 片段/ctx 对象写入均为原子（tmp + rename），并行构建安全。

### 拆分资格（命中任一即整体回退单 TU）

类 / lambda / 泛型实例化 / 动态对象 / 深提升回调 / static 全局 / class 全局 /
测试模式 / --sourcemap / 无用户 main / freestanding / 多 TU 模式。
（这些形态的 static 定义横跨片段 TU，跨 TU 引用会链接失败——整体让路。）

### 验收记录（--sor，4 函数 + 全局程序）

| 场景 | 行为 |
|---|---|
| 无改动重编 | ctx 复用 + 4 函数全部复用（编译 0）|
| 改一个函数体 | ctx 复用 + 仅该函数重编（复用 3，编译 1）|
| 改全局变量 | ctx 失效 + 4 函数全量重编（保守正确）|
| 类程序 | 资格判定跳过，单 TU 路径 |

## 3. 运行时组件缓存版本标识

`cache/std-objects/<目标指纹>/RUNTIME-STAMP.json`：

```json
{
  "kaulac_version": "v1.1.505",
  "build_stamp": "10289304-1796743934537214577",
  "c_compiler": "/usr/bin/clang",
  "opt_level": "-O3",
  "target": "",
  "updated_at": "2026-12-08T15:33:33Z"
}
```

- kaulac 版本号 + 二进制构建戳同时混入 std/runtime .o 的语义指纹与 PCH
  判活指纹——**编译器升级（版本号或二进制任一变化）后，std/runtime .o 与
  PCH 全量失效重建**，杜绝"编译器升级了、链接的还是旧运行时组件"。
- 标识文件缺失/损坏/字段不一致一律判死重建。
- 实测：重建 kaulac 后重编同一程序 → `Std modules pre-compiled (5 updated,
  0 cached)` + `kmm_v4.o/kmm5.o/allocator.o compiled`（全量重建）。

## 4. 相关测试

- `internal/cache/funcsplit_test.go`：标记切分 / extern 变换 / 残缺标记
- `cmd/kaulac/runtime_stamp_test.go`：版本标识判活/判死（5 字段逐一变异）
- `internal/codegen/default_ctor_regression_test.go`：默认构造函数合成
- 语料 `test/incremental_func_cache.kl`（拆分编译语义一致性）

## 5. 前端快照与 AST 增量编译

旧缓存的命中点在「生成 C 之后」：即使源码一字未改，parse → 语义 → SOR →
codegen 仍会完整跑完，只省掉 C 编译。前端快照把命中点前移到 Stage 1 之前，
形成三级递进（源码维度与上下文维度正交）：

```
上下文代次 = 链接输入指纹（运行时头/源、std-objects、pkglib）
           + 编译器构建戳 + 优化级别 + 目标/语义宏 + flags
       └─ 一变 → 全量失效，AST 都不必比
          └─ 不变 →
             1) 源文本 + 参与编译的全部 .kl 哈希一致 → 跳过整个前端
             2) 否则 parse 出 canonical AST，全等价 → 同样跳过整个前端
             3) 否则声明级 diff + 依赖传播 → 只重跑失效 TU，复用其余 TU
```

### 5.1 上下文与 AST 正交

`frontendContextKey` 汇总 `optLevel`、编译器构建戳、目标/语义宏、flags、
`runtimeHeaderDigestFromArgs`（`kaula.h` / `kaula_runtime.h` /
`kmm_scoped_allocator_v4.h` 内容摘要）；`frontendContextFP` 为
`ComputeLinkFingerprint(collectLinkFingerprintRoots(...))`。运行时组件或头一变，
上下文代次即变，前端快照与对象/PCH/链接各级缓存同步失效，**自动用最新组件**。
AST 摘要只负责源码这一维，不重复维护清单。

### 5.2 Canonical AST 摘要

`canonicalText` 以反射遍历 AST，剥离 `ast.Position` 与 `Pos` 等位置字段，
按确定性顺序序列化（map 按键规范化文本排序、指针环检测），因此文件开头加
空行、改注释都不会改变摘要。快照 `cache/frontend/<key>.json` 保存：

- `ast_hash`：入口 canonical AST 摘要
- `tu_asts` / `tu_decls` / `tu_deps` / `tu_exports`：全部参与编译 `.kl` 的
  AST 摘要、每声明的 (接口摘要, 函数体摘要)、依赖图与声明归属
- `tu_reuse`：多 TU 模式下每个本地 TU 的派生产物（符号表条目、C 源、prelude/header、
  泛型定义、usedModules），供 AST 未变时直接恢复
- `output`：独立 `.c` 文件保存，`c_hash` 校验完整性；多 TU 产物在 `<key>-tu/`
  下逐个校验后经 `MaterializeFrontendTUDir` 物化到运行目录

### 5.3 声明级 diff 与接口摘要隔离

`ExtractDeclDigests` 为每个顶层声明生成两个哈希：

- **接口摘要**：剔掉 `Body` 字段，覆盖签名、类型布局、属性等对外可见部分
- **函数体摘要**：仅覆盖 `Body`

`DiffDeclDigests` 区分「仅函数体变化」与「接口变化」；`PropagateInvalidation`
只沿接口变化反向传播依赖闭包。改了某个函数实现、导出签名与布局未动时，
依赖它的 TU / 函数不会被打穿。

`PlanTUInvalidation` 在多 TU 场景生成 `Reusable` / `Stale` 计划：全量接口段
（`TUHeaderBlock`）变化或 TU 集合变化时保守全量失效；否则 AST 完全一致的 TU
直接复用，AST 变化的 TU 按接口摘要隔离与跨 TU 导出引用传播失效。
`pendingTUReuse` 注入 `localCompileState.tuReuse`，`compileFile` 在 parse 后核对
canonical AST，命中即 `applyTUReuse` 跳过语义分析与代码生成。

TU 复用必须守住两条不变式，否则会出现链接期 `undefined reference`：

1. **依赖链照常遍历**：复用只跳过本 TU 的语义分析与代码生成，嵌套本地 import
   必须仍由 `compileFile` 递归走完。若随复用一并跳过，链上定义 TU 不会进入
   `s.tus` / `s.fileHashes` / `s.reuseLog`，既导致当前链接缺符号，也会让下一轮
   快照的 TU 集合被截断、错误持续放大。
2. **复用条目完整落盘**：`applyTUReuse` 需将复用条目写回 `reuseLog`（否则 defer
   回填的空 `Source` 会覆盖它，下一轮快照丢失该 TU 的 C 源）；多 TU 正式构建
   遇到 `Source` 为空的历史损坏条目时直接回退完整编译，实现自愈。

### 5.4 整程序 C 缓存按生成内容判等

前端等价命中时源码文本已变（注释/空行），若整程序 `.c` 缓存仍按源文本哈希判活，
会误判未命中并触发整份 clang 重编译。`CacheManager.CheckWithCOutput` 在前端命中路径上
改为核对生成 C 的内容哈希（同时仍校验 `.meta` 版本/模式、链接输入指纹与 import 内容哈希），
C 逐字节一致即复用已有可执行文件。

生成 C 的文件头包含 ` * Generated at: <编译时间戳>`，两次不同时刻生成的等价 C 仅该行不同，
逐字节判等会必然失败。因此 `CanonicalCHash` 仅对文件开头固定格式的生成头时间戳行做归一化
（不会改写字符串字面量中的相似文本），`CheckWithCOutput` 比较归一化摘要；旧条目仍兼容原始
哈希。前端快照另登记 `LexHash` / `TULexHashes`（`LexicalCanonicalHash`，剥离注释/空白后的
token 流摘要），源文本哈希不同时先做 O(tokens) 快路径判等，避免退回 parser +
反射式 `CanonicalASTHash` 慢探针。词法流一致 ⇒ 语法树必然一致，故该快路径保守正确。

### 5.5 诊断与验收

- `KAULAC_DEBUG_FRONTEND_CACHE=1`：输出上下文代次、命中情况与 TUPlan
- `KAULAC_NO_FRONTEND_CACHE=1`：关闭前端快照，用于 A/B 验证
- `internal/cache/frontend_snapshot_test.go`：位置剥离、接口/body 分离、依赖传播、
  TU 失效计划、快照判活/上下文隔离、AST 等价查找、生成 C 判等复用
- 实测 `test/incremental_func_cache.kl`（默认模式）：

  | 场景 | 耗时 | 命中情况 |
  |---|---|---|
  | 冷启动（清 cache） | 2194 ms | `FE_hit=false` |
  | 一字未动 | **9 ms** | `FE_hit=true` + 生成 C 判等 |
  | 仅注释/空行改动（4 种位置） | **9–11 ms** | `FE_hit=true` + 生成 C 判等 |

  一万行 `-release` 生成源码（`native_scale` 同构，5 次采集中位数）补充验收：

  | 场景 | 耗时 | 说明 |
  |---|---|---|
  | 冷编（`-no-cache`） | 4854.06 ms | 全量编译 |
  | 一字未动 | 15.31 ms | 前端快照 + 生成 C 归一化判等 |
  | 仅改空白/注释 | 22.67 ms | 词法快路径命中，与一字未动同量级 |
  | 改一行计算逻辑 | 15.10 ms | TU 级增量编译，产物输出已变化 |

  同一万行源码前端缓存 OFF/ON：485.12 ms / 15.97 ms（30.4× 提速）。
  | 改 1 个函数体 | **173 ms** | 全量重编校验 2114 ms |
  | 改 2 个函数体 | **179 ms** | 全量重编校验 2206 ms |
  | 改函数签名（`pub`） | **136 ms** | 全量重编校验 2161 ms |

  各组产物运行结果均与清 cache 全量重编逐字节一致。

- `--verbose` 诊断模式（关闭前端快照，走函数级对象缓存）：注释改动
  `obj(reuse=4,comp=0)` 137ms；改 1 个函数体 `reuse=3,comp=1` 190ms；
  改 2 个函数体 176ms。
- 实测 `test/prefix_xfile.kl`（本地 import 多 TU）：冷启动 1.88s，一字未动 **6ms**，
  本地 import 仅加注释 **20ms**；改本地 import 函数体 → `body=[util_version]`、
  `iface=[]`，仅该 TU 失效；改入口函数体 → `TUPlan reusable=1 stale=1` 且
  `TU reused: prefix_helper.kl`；产物与无缓存基线逐字节一致

### 5.6 快照淘汰与廉价元数据优先

快照键混入源哈希与导入哈希，**每一次源码改动都会落一条新条目**（`.json` + `.c` +
`<key>-tu/`）。早期实现只清理主 `.c` 缓存，前端快照目录永不淘汰，连续编辑多轮后目录
里堆积大量历史快照，`FrontendCheck` / `FindEquivalentSnapshot` 每次都要逐条读取并
校验，形成纯 I/O + 哈希税，且磁盘占用随编辑次数线性增长。

当前策略：

- **分组保留**：按上下文分组（`keyExtra | linkFingerprint | path`），每组只保留最近
  `frontendSnapPerGroup`（默认 2）份；同一项目的历史快照对当前构建不可达，旧条目随
  淘汰一并删除 `.json`、`.c` 与 `<key>-tu/` 产物目录。
- **全局上限**：全部快照超过 `frontendSnapMaxTotal`（默认 32）时，在分组保留集合之外
  按最旧优先继续淘汰；已无对应快照的 `frontend-run/<key>` 物化目录作为孤儿一并清理。
- **廉价元数据优先**：快照读取分两步——先只解析 `.json`（版本 + 上下文/路径/源哈希等
  廉价字段），字段不匹配直接跳过；只有廉价字段通过后，才读取大体积 `.c` 与 `-tu/`
  产物做内容指纹校验。避免为上下文或源码都不匹配的快照白读整份生成 C 与全部 TU 产物。
- **保守自愈**：残缺/半写 JSON、缺失或哈希不符的产物一律判未命中，不淘汰其产物，
  留待下一轮校验；淘汰只删除本进程可确认的条目，不影响并发构建。

### 5.6.1 指纹 memo 与快照写盘去重

- **链接指纹 memo**：一次编译内 `ComputeLinkFingerprint` 被前端上下文指纹与整程序缓存
  指纹各调用一次，根集合相同。进程内按归一化排序后的根路径集合缓存指纹结果，第二次
  直接复用，不再重复递归扫描 std/src/freestanding/pkglib 目录并逐文件 stat + 哈希。
  memo 仅存活于当前进程；源码文件在编译过程中不会被改写。
- **快照写盘去重**：多 TU 生成 C 源只落 `frontend/<key>-tu/` 目录，快照 JSON 内仅存
  各产物内容哈希（`tu_file_hashes`），不再内嵌完整 C 源；入口生成 C 同样只存独立 `.c`。
  回载时按哈希校验产物完整性，物化运行目录时从缓存 `-tu/` 复制，避免一份 C 源写两份。

淘汰在每次 `FrontendStore` 落盘后自动执行，显式 `cache clean`（`CacheManager.Clean`）
也会一并清理前端快照，无需人工干预。

### 5.7 相关测试（快照缓存）

- `internal/cache/frontend_snapshot_test.go`：
  - 分组淘汰保留最新 N 份、旧快照 `.c` / `-tu` 产物清理
  - 全局条目数上限与最旧优先淘汰
  - 孤儿 `frontend-run` 物化目录清理
  - 上下文隔离（keyExtra / 链接指纹变化即失效）、残缺 JSON 不 panic
  - 连续 40 轮「编辑 → 存快照」压测：条目数收敛到上限内且不再单调增长，末轮快照仍命中

### 5.8 未落地的结构性前端 / 多 TU 优化

剩余的重复 parse、prelude 下沉、TU 前端并行、单文件前端增量、函数级链接开销等结构性改动，
连同位置、方案、风险与合入门槛，记录在 `docs/perf/frontend-incremental-roadmap.md`。这些
改动影响解析归属与并发模型，须在带 native 回归语料与分阶段打点的 CI 上验证产物等价后再合入。

### 5.9 多 TU 增量探测与快照写入的重复 parse 消除

多 TU 工改一个文件时，原有 `astIncrementalProbe` 仍对全部 `.kl` 重新做
`parse → CanonicalASTHash → ExtractDeclDigests/ExtractDependencies`，
`storeFrontendSnapshot` 又完整重做一遍，`buildGenericOwnerIndex` 的 probe 阶段同样全量重跑，
`validateImports` 则每个 TU 重复读取并解析 `stdlib.json`。

本轮改动把「源文件内容哈希相等 ⇒ AST、声明摘要、依赖图必然一致」作为保守复用依据：

- `probeTUIncrementalFacts`：按 `ImportHashes[p]` 比对当前文件内容哈希，命中的 TU 直接复用
  基线快照的 `TUASTs/TUDecls/TUDeps`；仅内容缺失或变化的 TU 才解析。入口程序已由调用方
  解析，其事实按 canonical AST 是否等价决定复用或重新提取。
- `storeFrontendSnapshot`：复用 `pendingTUFacts` 中未变 TU 的事实（同时核对当前哈希与基线
  `ImportHashes` 一致），并复用基线 `TULexHashes`，消除快照写盘前的第二轮全量 parse；
  所有写入集合按路径排序，保证 `TUExports` 归属顺序稳定。
- probe 阶段 TU 复用：`buildGenericOwnerIndex` 与 probe 遍的 `precompileLocalImportsWithHeader`
  在 `headerBlock == ""` 时只复用带 `ProbeCaptured` 标记的条目（快照 `tu_reuse` 新增
  `probe_captured` 字段），确保旧快照缺少 `ProbeGenericDefs` 时不会丢失泛型归属；
  `applyTUReuse` 在 probe 阶段同步恢复 `probeGenericsByPath`。正式构建仍须复核全量接口段不变。
- `parser.EnableImportEnvCache()`：仅 kaulac 主流程开启进程内 import 环境模块集合缓存
  （键为 cwd + stdlib/pkglib 路径），库与格式化器调用方默认关闭，行为不变。

实测 10k 行 41 文件（3 vCPU，改一个函数体）：约 1.2s → 0.82~0.88s（1.4~1.56×），
冷编约 3.2s → 2.86s；四种编辑场景下产物与基线逐字节一致（SHA256 全等），
`cmd/kaulac`、`internal/cache`、`internal/parser` 单测全通过。
