# KMM V4 改进路线图（运行时 / 代码生成 / API）

> 状态：2026-12 评审后的待办清单。每条都带**可复现的证据**与**设计要点**，
> 按「影响 × 改动成本」排序。已完成的条目见文末「已落地」。
>
> 前置阅读：`docs/core-runtime.md`（KMM V4 运行时全貌）、`docs/security-review-2026-10.md`
> （安全评审在案缺口）。本文只列**还没做**的事。

---

## 0. 现状快照（2026-12 实测）

| 项 | 状态 |
|---|---|
| slab 桶满回退更大 size class → 内部碎片 | **已修**（同档按几何级数增长） |
| 重复释放 → 同一槽位发给两个对象 | **已修**（逐槽"已释放"标记 + 拒绝） |
| 桶懒分配双检竞争 / 初始化标志内存序 | **已修**（CAS 独占 + release/acquire） |
| nodes 负载（200k 存活节点） | 49.9 ms → **5.70 ms**，占用 188 MB → **3.2 MB** |
| 分配路径原子操作 | free 路径**零 CAS**（relaxed 字节标记），alloc 路径 1 次 CAS |
| 剩余的结构性缺口 | 见下 |

三条主线的缺口分布：**运行时 9 条、代码生成 6 条、API 7 条**。

---

## 1. 运行时（`src/kmm_scoped_allocator_v4.{h,c}`）

### R1 ★★★ 分配失败没有可见语义 → 池耗尽即 SIGSEGV
- **状态**：✅ V5 已提供 `kmm5_set_oom_handler`（`src/kmm5.h:41-44`）；⚠ **代码生成侧仍未发射判空**（见 C2）→ 池耗尽依旧 SIGSEGV，只是终于有 handler 可挂。

- 证据：`kmm_v4_alloc_global` / `kmm_v4_alloc_auto` 失败时返回 `NULL`
  （`src/kmm_scoped_allocator_v4.h` 的 `kmm_v4_alloc_auto` 慢路径、
  `kmm_v4_survivor_bucket_grow` 失败路径）；**生成代码不做任何判空**
  （`compiler/internal/codegen/` 全仓无 `alloc == NULL` 检查）→
  用户代码解引用 `NULL` → SIGSEGV，栈上只有一条 `mov`，没有任何 Kaula 层诊断。
- 影响：OOM 从"可诊断的失败"退化成"随机崩溃"；长跑服务无法优雅降级。
- 设计：
  1. 运行时提供 `kmm_v4_set_oom_handler(fn)`（默认 handler 打印尺寸/桶号并 abort）；
  2. 代码生成在**每个**分配点发射判空 + handler 调用（见 C2）；
  3. `kmm_v4_alloc_auto` 的 `size==0 → 1 字节` 语义保留，不把"0 字节"当失败。

### R2 ★★★ slab 补充区（level>0）永不回收 → 峰值即常驻
- **状态**：✅ V5 Phase 6 已有「空 span 回收」（`a5dca6e`）；V4 侧的 level>0 补充区仍不回收（V5 是独立实验分支，默认路由仍是 V4）。

- 证据：`kmm_v4_idle_reclaim()`（`src/kmm_scoped_allocator_v4.c`）只回收
  **页式对象池**（`kmm_v4_paged_pool_drain`）与**主池尾部**（`kmm_v4_pool_trim_tail`）；
  slab 的补充区（§2.4.0 的 level 1..N）**完全不在回收范围内**，
  `kmm_v4_survivor_destroy` 之外没有任何释放路径。
- 影响：一次峰值（例如 nodes 20 万对象 → 3.2 MB 补充区）之后，那块内存
  **永远常驻**，即使存活量降到 0。长时间运行 + 周期性峰值的程序会缓慢涨内存。
- 设计：给每级维护 `live_count`（分配 +1 / 归还 -1）；`idle_reclaim` 时扫描
  各级的 `live_count == 0 && level > 0` → `madvise(MADV_DONTNEED)`（Linux）
  或 `free`（该级内存整块归还）→ 峰值内存可回收。注意与并发分配互斥
  （复用增长用的那把锁即可）。

### R3 ★★★ UAF 存活探针 O(桶数) → debug 构建慢 33×
- **状态**：✅ V5 Phase 2/5 引入 `kmm_v4_span_locate`（span 按基址有序登记，定位降到 O(log R)），实测探针 slab2048 **20.1 → 9.0 ns**、TLAB **43.8 → 32.5 ns**；⚠ 小 slab 反而变慢（slab16 **3.3 → 9.2 ns**，span 表自旋锁代价）→ 若要全面替代，探针还需要免锁路径（见 §4 Sprint 1 第 4 条）。

- 证据：`kmm_v4_survivor_debug_is_live()` 逐桶扫 50 个 slab 桶
  （`src/kmm_scoped_allocator_v4.h`）。实测单次探针成本：
  | 指针 | 桶下标 | 探针耗时 |
  |---|---:|---:|
  | 16 B 幸存段 | 1 | 3.3 ns |
  | 64 KB 幸存段 | 30 | **20.1 ns** |
  | 线程堆(TLAB) | — | **43.8 ns**（扫完 50 个桶） |
  在 reduction bench 的 `alloc` 模式里，`buf[k]` 每次访问都带探针 →
  debug 358.45 ms vs release 10.72 ms（**33×**，`test/bench/reduction/README.md`）。
- 影响：debug 构建的基准基本不可用；用户不会用 debug 跑自己的程序 → 安全网形同虚设。
- 设计：维护一张**按基址排序的"区域表"**（每条：base / size / bucket_idx / level），
  探针改成**二分查找定位区域**（O(log R)，R 通常 < 64）→ 3~5 ns；
  区域表在桶增长时插入（罕见，排序插入 O(R)）。
  更彻底的方案是 per-object header（见 R5），但那会推翻"不加 header"的设计前提。

### R4 ★★ `realloc` 有三条语义坑，其中一条是静默丢数据
- **状态**：✅ V5 `kmm5_realloc` 已按本条设计落地：「大小未知的指针（主池/TLAB bump）**返回 NULL 并打诊断**，绝不『成功但不复制』」（`src/kmm5.h:18-19`）。

- 证据：`kmm_v4_realloc()`（`src/kmm_scoped_allocator_v4.c`）：
  - **主池 / 扩展段指针** → 只 `malloc` 新块、**不复制旧数据**（注释：
    "调用者已知旧大小，应在外部 memcpy"）→ `std.memory.kmm_v4_realloc` 是
    对用户公开的 API，用户按 realloc 语义用就会**静默丢数据**；
  - **外部(libc)指针** → `KMM_V4_ENABLE_FALLBACK=0` 时是"分配新块且不复制"；
  - **slab 槽位** → 按 `bucket_size` 复制（不是对象的真实大小）。
- 影响：静默数据丢失；跨区域 realloc 无诊断。
- 设计：
  1. 分配器记录**请求大小**（见 R6 的 size 侧表）→ realloc 能精确复制；
  2. 在拿到大小之前，`kmm_v4_realloc` 对"大小未知"的指针**返回 NULL 并报诊断**，
    绝不"成功但不复制"；
  3. 明确 realloc 的跨区域契约（KMM 指针 / libc 指针分别怎么处理），写进 API 文档。

### R5 ★★ 释放后写入无毒化（canary）→ UAF 写静默腐化
- **状态**：✅ V5 Phase 5 已在 debug 构建做 slab free 毒化 0xDD（`6bd7e16`），release 零成本。

- 证据：slab 槽位无 per-object header（`docs/core-runtime.md` §2.9 的设计前提
  "所有分配路径统一不加 header"）；页式对象有双 magic + alive CAS
  （`kmm_v4_survivor_paged_contains`），**slab 侧没有任何等价的写侧校验**。
- 影响：释放后写（UAF 写）不会报错，直接污染相邻槽位或已复用的对象。
- 设计：释放时把槽位内容**毒化**（填 0xDD）并在下次分配时清零；
  debug 模式下维护"已释放槽位"的哈希，探针命中即报"写已释放对象"。
  代价：每次分配多一次 memset（16B 槽 → 16 字节，可接受）。

### R6 ★★ 对象大小查询缺失 → realloc / 复制 / 序列化都做不精确
- **状态**：✅ V4 侧已新增 `kmm_v4_size_of`（`src/kmm_scoped_allocator_v4.c:1735`）→ V5 `kmm5_size_of` 直接复用。

- 证据：分配器不保存"请求大小"（只有 size class），也没有
  `kmm_v4_size_of(ptr)`；`std.memory` 导出的 API 里没有它
  （`compiler/stdlib.json` 的 `std.memory` 段）。
- 影响：`realloc` 只能按桶尺寸复制；用户无法安全地"复制一个对象"。
- 设计：给每级加一张 **size 侧表**（`uint32_t`/槽，与 §2.4.0 的"已释放标记"
  同一套侧表机制，成本 4 B/槽）；提供 `kmm_v4_size_of(ptr)`；
  大小类（>64 KB）槽位少，侧表成本可忽略。

### R7 ★★ 没有子树/arena 回收 → 指针树类 workload 直接 OOM
- **状态**：✅ V5 已有可用原型（region 生命周期模型）：`kmm5_region_new / kmm5_alloc_in / kmm5_region_free`（`src/kmm5.h:83-95`）。**实测**（`test/bench/clbg/REPORT_KMM5_VS_V4.md`）：binary-trees 指针树 N=21 从 **5.97 s / 4.06 GB** 降到 **3.16 s / 133 MB**（内存 **30×**、时间 1.9×；N=20 未复现时间收益，只稳定复现内存差）。

- 证据：`docs/core-runtime.md` §2.10："提升进 survivor 段的对象没有任何自动
  回收路径：`scope_pop` 只回卷 bump 段、`survivor_free` 只按单对象标记空闲
  且**不递归释放子树**"；CLBG binary-trees 标准用法实测 OOM 打断。
- 设计：把"深释放"从**代码生成期的一次性回调**升级为**运行期的所有权树**：
  分配时记录父子关系（父槽位 + 子槽位），`free(parent)` 时递归归还整棵子树；
  或提供显式 `kmm_v4_arena_new/arena_free`，让用户把一棵对象树圈进一个 arena。

### R8 ★ 静态池 / hosted 双实现重复 → 行为漂移与编译断裂

- 证据：`KMM_V4_STATIC_POOL` 在头/源里出现 **27 / 31 次**（共 4560 行），
  两套实现手工保持同步；本项目的两次修复中，**静态池分支曾整体编译不过**
  （UAF 探针引用动态池专有的 TLS 垃圾箱符号）。
- 设计：把"桶/位图/释放"抽成**与池类型无关的核心**（纯位图 + 标记逻辑），
  静态池与动态池只差"内存从哪来"；或让 freestanding 直接复用 hosted 核心 +
  一个 `kmm_v4_raw_alloc` 适配层。

### R9 ★ 多线程语义缺口

- 证据：`kmm_v4_survivor_rewind` / `scope_pop` **非线程安全**
  （§2.10 明确列出）；每线程垃圾箱 4096 × 12 B = **48 KB/线程**；
  `kmm_v4_survivor_free` 的"延迟归还"意味着槽位在 flush 前仍算占用。
- 设计：`scope_pop` 引入 per-thread 的 epoch/ticket（与 conc 内核的 EBR 对齐），
  使回卷只在"没有其他线程可能持有该区间对象"时生效。

---

## 2. 代码生成（`compiler/internal/codegen/`）

### C1 ★★★ 释放后不置 NULL → 编译器无法发现二次释放 / 释放后使用
- **状态**：❌ **仍未做**（V5 只扩展了新 API 的 codegen 路由，未改释放发射形态）→ 仍是本文最值得先做的一条。

- 证据：生成代码发射 `kmm_v4_survivor_free(var);`
  （`compiler/internal/codegen/stmtgen.go:4916`、`codegen.go:1019`），
  **不把变量置 NULL**。于是：
  - 同一变量被 free 两次 → 双重释放（本轮已在运行期拦下，但**编译期本可以
    直接报错**）；
  - free 之后继续读该变量 → UAF 读，debug 探针只在"幸存段来源指针的索引
    访问"上发射（`pointer_extents.go:269`），裸指针解引用不查 → 静默腐化。
- 设计：`kmm_v4_survivor_free(x); x = NULL;` 一并发射 → 前端即可把
  "已释放变量"标记为 moved，后续使用/再次释放变成**编译期错误**
  （配合现有的 borrow 登记机制，见 `recordPointerBorrowFromAST`）。

### C2 ★★★ 分配结果不判空（与 R1 同源）—— ✅ 已覆盖（且已补齐 v4 家族）
- **状态**：✅ 已覆盖。上游 kmm5 的 C2 已给 `kmm5_alloc / alloc_zero /
  alloc_in / region_new` 生成 `if ((p) == NULL) kaula_oom_die(size)`；但
  **v4 的 scope/bump 家族仍无兜底** —— `kmm_v4_alloc / malloc / calloc /
  bump / alloc_aligned` 池耗尽时 `kmm_v4_alloc_auto` 返回 NULL，生成码直接
  解引用 → 段错误且无任何 Kaula 级报错。本轮已补齐这一族（calloc 的诊断字节数
  按 count×size），并把 freestanding 的 `kaula_oom_die` 桩从"死循环"改成走
  runtime 致命错误通道（裸机 `kaula_fatal` + trap；托管打印 + abort）——
  OOM 不再表现为静默卡死。
- 验证：生成码实测产出 `if ((p) == NULL) { kaula_oom_die((size_t)(64)); }`；
  `kmm5_oom_die` 实测打印 `KMM5 FATAL: out of memory (size=1048576)` 并 abort
  （exit 134）；Go 侧新增 `TestV4ScopeAlloc_NullGuard` 三例，`go test ./...` 全绿。
- 剩余：`kmm_v4_global_alloc` 刻意不加（hosted 下它路由到 `kmm5_alloc`，失败
  时已由 runtime 的 OOM 路径 abort）；运行时**内部**（std 容器等）对 NULL 的处理
  仍未逐处加固。

### C3 ★★ promote / free 的类型集合不对称 → struct 悬垂
- **状态**：❌ **仍未做**（V5 未触碰 promote/free 判定）。

- 证据：`isPromotableAggregate`（`compiler/internal/codegen/stmtgen.go:5465-5477`）
  **只认 `classTypes`**；而 `EnsureDeepFreeCB`（`codegen.go:944-954`）
  **认 `classTypes || structTypes`**。→ struct 会被**深释放**但只做**浅提升**：
  根进幸存段、子字段留在会被回卷的 TLAB → 悬垂指针
  （`docs/security-review-2026-10.md` §2.4 在案）。
- 设计：两侧统一到"能深释放就能深提升"；深提升需要可信的拷贝大小——
  struct 的 `sizeof` 是可信的（`classTypes` 的判定历史原因需复核），
  修完补一条 `struct` 递归指针树的回归语料。

### C4 ★★ debug 基准不可用（与 R3 同源）

- 设计：探针 O(1) 化后，debug 模式应有独立的基准口径（现在 debug 数字没有
  参考价值）；或给探针加"抽样"开关（默认全查，`--probe-sample=N`）。

### C5 ★ 借用指针登记的漏判兜底

- 证据：`recordPointerBorrowFromAST`（借用指针登记）在
  `docs/security-review-2026-10.md` §2.5 记过一次真实缺陷（形参 `as<T>()` 别名
  被误回收，reduction bench checksum 漂移）。
- 设计：登记漏判 = 静默误释放（最恶劣的一类）。建议补一条**运行期兜底**：
  释放时校验该槽位的"归属作用域"是否仍有效（见 R6 的侧表可扩展一个
  owner-scope 字段）。

### C6 ★ KMM scope 插入判定的漏判/过判

- 证据：`needsKMMForType` 等判定（`docs/core-runtime.md` §2.4.1）——
  漏判 = 悬垂，过判 = 白付 TLS 元数据与 checkpoint 开销。
- 设计：把判定结果纳入**编译期诊断**（"此类型含指针但未插入 KMM scope"），
  并给判定函数加覆盖率统计（多少函数因判定而插/未插 scope）。

---

## 3. API（`std.memory` / `compiler/stdlib.json`）

### A1 ★★★ `kaula_scope_free` 的参数类型声明错误

- 证据：`compiler/stdlib.json:582` 声明 `"kaula_scope_free": {"args": ["void()"]}`
  —— `void()` 是**返回类型**的写法（该文件里 20+ 处用作返回值），作为**参数**
  类型是错的；C 侧实现是 `void kaula_scope_free(void* ptr)`
  （`std/memory/memory.h:396`）。→ 声明与实现不一致，Kaula 侧该参数会被
  当成函数类型。
- 修法：改为 `"void*"`（本轮已随路线图一并修）。

### A2 ★★★ 缺"对象大小"查询（与 R6 同源）
- **状态**：✅ V5 `kmm5_size_of` 已登记进 `std.memory`（`compiler/stdlib.json`）。

`kmm_v4_size_of(ptr) -> i64`（0 = 不是本分配器的指针）。

### A3 ★★★ 缺子树/arena 释放（与 R7 同源）
- **状态**：✅ V5 `kmm5_region_new / kmm5_alloc_in / kmm5_region_free` 已登记进 `std.memory`。

`kmm_v4_arena_new() / kmm_v4_arena_free(arena) / kmm_v4_arena_attach(ptr)`。

### A4 ★★ 缺 OOM 策略
- **状态**：✅ V5 `kmm5_set_oom_handler` 已提供（回调签名 `void(*)(size_t)`）。

`kmm_v4_set_oom_handler(fn)` / `kmm_v4_oom_policy(abort|return_null)`。

### A5 ★★ 缺"强制归还"
- **状态**：✅ V5 `kmm5_flush` 已提供。

`kmm_v4_flush()`：立即归还本线程垃圾箱里的全部槽位（长循环里可显式调用；
现在是靠"函数出口 rewind"隐式触发）。

### A6 ★★ 统计粒度太粗
- **状态**：✅ V5 `kmm5_stats(kmm5_stats_t*)` 已提供结构化统计。

现状：`kmm_v4_usage / available / capacity` 三个数 + 内部的 alloc_count/peak。
看不到：各 size class 占用、页式对象数、垃圾箱水位、每线程线程堆用量、
补充区（level>0）占用。
设计：`kmm_v4_stats(&out)` 出一个 POD 结构（per-class 计数 + 页式 + 线程堆 +
垃圾箱水位），供基准与诊断使用。

### A7 ★ `kmm_v4_alloc_aligned` 的契约不明

- 证据：`std/memory/memory.c:44` 的实现是"多分配 alignment 再对齐"，
  但**多出来的前缀字节被浪费且不可回收**；也**不保证**对齐后的块仍在
  同一分配器区间内可被 `kmm_v4_free` 正确识别。
- 设计：明确"对齐分配的块用 `kmm_v4_free` 释放"的契约，或改用
  `posix_memalign` 语义（对齐块独立释放）。

---

## 4. 建议落地顺序

**Sprint 1（低风险、高回报，全部是"加检查不改语义"）**
1. C1 释放后置 NULL → 编译期暴露二次释放/释放后使用　**（V5 未做，仍待做）**
2. C2 + R1 分配判空 → OOM 可诊断（V5 已有 handler，只差发射判空）　**（部分覆盖）**
3. A1 stdlib 参数类型修正　**（本轮已修）**
4. R3 探针 O(1) 化 → debug 基准恢复可用　**（V5 Phase 2/5 已做 O(log R) 版；**
   **还差"免锁 + 小 slab 不变慢"这一步）**

**Sprint 2（结构性，需要设计评审）**
5. R4 + R6：size 侧表 + realloc 语义收敛　**（V5 已落地）**
6. R2：补充区可回收（峰值内存回落）　**（V5 Phase 6 空 span 回收已落地）**
7. C3：promote/free 对称性　**（V5 未做）**

**Sprint 3（能力级，工作量大）**
8. R5 毒化 / canary　**（V5 Phase 5 已做 debug 毒化）**
9. R7 + A3：子树/arena 回收　**（V5 region 已落地并实测 30× 内存收益）**
10. R9 多线程 scope_pop 语义　**（V5 未做）**
11. R8 双实现合并　**（V5 未做）**

---

## 5. 已知无法在当前设计内解决的边界

| 边界 | 原因 | 可能的出路 |
|---|---|---|
| 陈旧指针的 free 与合法 free 无法区分 | 无 per-object header → 无 generation 号 | 对象头带 generation（推翻"不加 header"前提）或 per-slot generation 侧表 |
| 释放后写入不报错 | 同上（无 canary） | 毒化 + debug 侧表 |
| survivor 段无法整体回收 | promote 是浅拷贝、所有权关系不在运行时 | 所有权树（R7） |
| scope_pop 与其他线程并发不安全 | 回卷语义本身是"本线程私有区间" | per-thread epoch（R9） |

---

## 6. 已落地（本轮及上一轮）

| 项 | 提交 | 要点 |
|---|---|---|
| slab 桶满改为同档按几何级数增长 | `2280890` | 消除 size class 回退的内部碎片；nodes 49.9 ms → 5.70 ms，188 MB → 3.2 MB |
| 重复释放被拒绝 | `1997f3e` | 逐槽"已释放"标记（relaxed 读写，无 CAS）；同一槽位不再发给两个对象；调试期 abort |
| 桶懒分配 CAS 独占 / 初始化标志 release-acquire | `2280890` | 修掉 3 处 TSan 可复现的数据竞争 |
| KMM V5 实验分支（Phase 1–6） | `9a381b9..2f3505e` | 上游并入：语义化 API + size_of/OOM/region（Phase 1）、span 登记表 + O(log R) 探针 + debug 毒化 + V5 路由（Phase 2–5）、2^L 增长 + 空 span 回收 + typed handle（Phase 6）；CLBG binary-trees 指针树 N=21 内存 4.06 GB → 133 MB |
