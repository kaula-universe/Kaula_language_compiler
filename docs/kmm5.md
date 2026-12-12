# KMM V5 · 兼容层（Phase 1）

> 状态：Phase 1 已落地。目标：**用户源码零改动**，为 V4 运行时提供语义化的
> V5 入口，并为后续 span side-table / region / generation 铺路。
>
> 前置阅读：`docs/core-runtime.md`（KMM V4 全貌）、
> `docs/perf/KMM-v4-roadmap.md`（V4 遗留问题）。

---

## 1. 定位

V5 不要求用户改语法或 API 调用方式。Phase 1 的边界：

| 层 | 当前状态（Phase 5） |
|---|---|
| 用户 Kaula 源码 | **零改动** |
| 旧 `kmm_v4_*` API | 签名与语义完全不变 |
| 新 `kmm5_*` API | 已落地（HEAP/SCOPE/release/size_of/realloc/region/stats/OOM） |
| 生成 C | `kmm_v4_global_alloc/free` 统一路由到 `kmm5_alloc/release` |
| span 登记表 | 已落地（O(log R) 定位） |
| debug 毒化 | 已落地（release 构建零成本） |
| 陈旧指针 free 区分 | 无 header ABI 下的硬边界（见 §4） |

## 2. API 一览

```c
/* HEAP（survivor slab/页式），支持精确释放 */
void  *kmm5_alloc(size_t size);
void  *kmm5_alloc_zero(size_t size);
bool   kmm5_release(void *ptr);

/* SCOPE（bump/TLAB），随作用域批量回收 */
void  *kmm5_alloc_scope(size_t size);
void   kmm5_scope_enter(void);
void   kmm5_scope_exit(void);

/* 对象大小与 realloc */
size_t kmm5_size_of(const void *ptr);
void  *kmm5_realloc(void *ptr, size_t size);

/* 独立 bump 区域（批量回收，与 V4 池互不影响） */
kmm5_region_t *kmm5_region_new(void);
void  *kmm5_alloc_in(size_t size, kmm5_region_t *r);
void   kmm5_region_free(kmm5_region_t *r);
size_t kmm5_region_usage(const kmm5_region_t *r);

/* 运维 */
void   kmm5_flush(void);
void   kmm5_reset(void);
void   kmm5_stats(kmm5_stats_t *out);
void   kmm5_set_oom_handler(kmm5_oom_fn fn);
```

Kaula 侧（`std.memory`）：`kmm5_alloc` / `kmm5_alloc_zero` / `kmm5_alloc_scope` /
`kmm5_release` / `kmm5_discard` / `kmm5_size_of` / `kmm5_realloc` /
`kmm5_scope_enter` / `kmm5_scope_exit` / `kmm5_flush`。

## 3. 关键语义决策

1. **不向对象前插 header**：返回的仍是干净 payload 指针，
   `as<T>()`、指针算术、结构体布局不变。
2. **`kmm5_size_of`**：slab 返回精确档尺寸，页式返回请求大小，
   主池/TLAB/外部指针返回 0。V4 新增 `kmm_v4_size_of` 支撑（R6 第一步）。
3. **`kmm5_realloc` 拒绝"成功但不复制"**：大小已知（slab/页式）→ 精确复制；
   大小未知（主池/TLAB bump）→ 返回 NULL + 诊断。旧 `kmm_v4_realloc`
   的语义**不变**（兼容期不改变既有调用方）。
4. **`kmm5_alloc_aligned` 只接受 ≤ `KMM_V4_ALIGNMENT`**：更大对齐需要
   "游离基址登记"才能保证 release 正确，Phase 1 宁可失败。
5. **`kmm5_discard` 是 no-op**：与 `kmm_v4_free` 一致，靠作用域回收；
   调试期重复丢弃可诊断。
6. **region 是独立 malloc 后端的 bump arena**：与 V4 池互不影响，
   `region_free` 批量归还全部 chunk。Phase 3 由编译器自动生成隐式 region。

## 3.5 生成码安全三修复（C1/C2/C3）

针对"V5 有 OOM handler 但生成码不判空 → handler 永远不可达"等三个审查项，
编译器与 runtime 侧同步落地：

### C1 · 释放后置 NULL + 编译期二次释放检测

- 语句级 `std.memory.kmm5_release(p)` 之后，生成码追加 `p = NULL;`：
  悬垂指针立即可判定（后续 `free(NULL)` 安全 no-op，误用 NULL 立刻暴露，
  而非静默 UAF）。
- 同一执行路径（直线语句序列，中间无重新赋值/重新声明）对同一变量二次
  `kmm5_release` → **编译期报错**。检测不跨分支/跨迭代（保守，绝不误报）；
  分支内/循环内的释放仍由 runtime 的重复释放拒绝兜底（计入
  `kmm5_stats.double_free_count`）。
- 只对 V5 的 `kmm5_release` 生效；`kmm_v4_*` / libc 释放行为不变。

### C2 · 分配判空（OOM 兜底可达）

- 声明初始化为 `kmm5_alloc` / `kmm5_alloc_zero` / `kmm5_alloc_in` /
  `kmm5_region_new` 时，生成码追加
  `if ((v) == NULL) { kaula_oom_die((size_t)(...)); }`。
  其中 `kmm5_alloc_in`（region bump）失败返回 NULL 且**不**触发 runtime
  内部 OOM 路径——生成码判空兜底是其 OOM 可达的唯一通道。
- runtime 侧 `kmm5_alloc` / `kmm5_alloc_scope`：handler 触发后重试一次；
  仍失败走默认致命路径（打印尺寸并 abort）。语义保证："要么成功要么不
  返回"，自定义自救 handler（释放缓存后返回）现在真正生效。
- `kaula_oom_die` 在 `std/memory/memory.h` 提供：hosted → `kmm5_oom_die`；
  freestanding / 静态池 → 安全桩（不链接 kmm5.o，链接完整）。

### C3 · promote/free 类型集合对称（struct 悬垂）

- 根因：深释放 cb（`__kaula_deepfree_T`）覆盖 class 与 struct，而深提升
  cb（`__kaula_deeppromote_T`）此前只覆盖 class，且指针字段子 cb 判定
  用带星号键（`classTypes["Node*"]` 永远 miss）。
- 后果：struct 聚合被浅提升（外壳进幸存段、指针字段仍指向已回卷的作用域
  内存），随后深释放按"已提升"口径遍历字段释放 → 悬垂/UAF。
- 修复：`EnsureDeepPromoteCB` 与 `isPromotableAggregate` 对称覆盖
  class + struct；指针字段用 pointee 裸名判定并递归合成子 cb（与深释放
  同一套可达性判定）。

回归测试：`compiler/internal/codegen/v5_release_alloc_promote_test.go`；
C 侧 `test/concurrency/test_kmm5_api.c`（41 项断言全过）。

### 3.6 region 自动配对回收（auto region pairing）

`kmm5_region_new` 与 `kmm5_region_free` 此前必须手动配对，漏写 free 就是
永久泄漏（region 是独立 malloc 后端，V4 的 scope_pop / survivor_free 对它
全部无效）。现在编译器对 region 句柄变量自动配对回收：句柄离开其声明
作用域时自动发射 `kmm5_region_free(v); v = NULL;`。

发射时机（全部是单遍生成中的互斥代码路径，直线执行不存在 double free）：

| 时机 | 位置 |
|---|---|
| 作用域出口 | `generateSurvivorFreeForScope`（if/else/while/for/block/switch/函数体的既有钩子点），只回收登记在当前作用域的变量，逆声明序 |
| return | `generateSurvivorFreeForReturn` 沿作用域链逐层回收（复用 survivorStopScope 函数边界，嵌套函数不越界） |
| break / continue | 沿作用域链回收至最近的循环/switch 作用域（含）；循环外的变量不动 |

所有权判定（函数级预扫描 `PlanRegionAutoFree`，保守让路原则）：

1. **显式 free 优先**：同一函数内调用过 `kmm5_region_free(v)` → v 保持手动
   配对，绝不自动回收（杜绝 double free）；
2. **逃逸让路**（不自动回收）：句柄或 region 内存（`kmm5_alloc_in` /
   region-return 函数的接收者）出现以下任一——出现在 return 表达式；
   出现在赋值两侧的拷贝位置（别名/写穿容器/覆盖句柄）；传给直接或传递
   调用 `kmm5_region_free` 的函数；被嵌套函数/lambda 捕获；spawn 实参；
3. **借用不妨碍回收**：句柄/内存传给不回收 region 的函数视为借用
   （如 `bottomUpTree(depth, region)`），region 模型的核心用法照常自动回收；
   数值语境读取 region 内存（`sum + p[0]`）不算逃逸；
4. **同名遮蔽 / 全局 / 静态 / conc fn / lambda / 类方法内的 region 变量**
   不参与自动回收（保持手动配对语义）。

所有权契约：借用方不得把借来的句柄或 region 内存存放到超出出借作用域
生命周期的地方（与手动 region_free 的使用契约一致）；违反即悬垂，与
C 的 arena 模型相同。

实测（N=21 binary-trees 自动形态，`test/bench/clbg/kaula/binary_trees_ptr_v5_auto.kl`）：
checksum 与手动形态逐字节一致，峰值 RSS 226MB（手动 133MB——long-lived 树
在自动形态下存活到 main 出口；V4 形态 4.06GB），时间与手动形态同阶。
收敛压测：2 万轮循环、每轮 64 次 alloc_in（累计 ~40MB），自动回收下
峰值 RSS 1.4MB——回收失效即线性增长，逐轮收敛。

回归测试：`compiler/internal/codegen/region_auto_free_test.go`；
e2e `test/kmm5_region_auto_free.kl`（default/sor 双口径）。

### 3.7 scope 模式 do-while(0) 区间内的 break/continue 改写（KBUG_SOR_DOWHILE_BREAK）

scope 模式的 KMM 区间用 `kmm_v4_scope_push(); do { ... } while (0);
kmm_v4_scope_pop()` 包裹。落在区间内的用户 `break`/`continue` 会命中
**do-while(0)** 而不是外层循环/switch：跳过 `kmm_v4_scope_pop`（作用域栈
泄漏，叠加触发 3GB 级内存增长）且跳过区间内剩余语句（循环自增被跳过 →
外层循环永不推进 → 死循环）。return 路径早已由修复 #22 补齐 pop；
break/continue 此前漏掉。

修复：循环/switch 生成期登记跳转上下文（目标标签 + 进入时作用域深度），
目标与语句之间存在 do-while 区间时改写为「逐层补 pop + goto 目标标签」；
continue 标签放在循环收口（守卫/步进复位之前，保持 continue 语义）。
mark 模式（递归环内函数）与 offset 模式用裸块包裹，C break 语义天然正确，
不改写。回归：`compiler/internal/codegen/sor_dowhile_jump_test.go` +
e2e `test/kmm5_sor_break_scope.kl`（修复前 --sor 必挂死）。

## 4. Phase 路线（当前全量落地状态）

| Phase | 内容 | 状态 |
|---|---|---|
| 1 | API 层 + size_of + OOM + stats + 独立 region | **已落地** |
| 2 | span 登记表 + O(log R) 定位 + size_of 走 span | **已落地** |
| 3 | 生成代码统一路由 V5（`global_alloc/free` → `kmm5_alloc/release`） | **已落地** |
| 4 | std API 更名：`kmm5_*` 为新主名，旧 `kmm_v4_*` 保留兼容 | **已落地** |
| 5 | debug 探针 span 定位 + 释放毒化（0xDD） | **已落地** |

### 已知硬边界

- **陈旧指针 free 与合法 free 无法区分**：无 per-object header / typed handle
  的 `void*` ABI 下，这是数学上不可解的（V4 路线图同样在案）。Phase 5 已把
  可做部分做完：重复释放拒绝 + debug 毒化 + O(log R) 探针。彻底解决需要
  typed handle 或对象头 generation——**typed handle 已作为实验分支落地**
  （`KMM5_TYPED_HANDLE` 编译开关，见 §8），不破坏默认 ABI，现有源码零影响。
- **slab 空 span 的并发回收**：与无锁分配路径存在竞态，Phase 5 未引入。
  当前回收路径：`kmm5_region_free`（独立区域整批归还）、`kmm5_flush`
  （延迟槽位归还）、`kmm_v4_idle_reclaim`（页式池 + 主池尾段）。
- **`kmm5_stats.peak/alloc_count`**：仅 `KMM_V4_DEBUG` 构建维护，当前置 0。

## 5. V4 → V5 前后对比（本机实测）

探针基准：1M 次调用取 3 轮均值，gcc -O2，`KMM_THREAD_SAFETY_LEVEL=1`。
V4 口径取自 `docs/perf/KMM-v4-roadmap.md` 的实测表。

| 指针 | V4 探针 | V5 探针（span 表） | 变化 |
|---|---:|---:|---|
| slab 16B 槽位 | 3.3 ns | 9.2 ns | O(log R) + 自旋锁；仍远低于旧 TLAB 扫描 |
| slab 2048B 槽位 | 20.1 ns | 9.0 ns | **2.2× 更快** |
| TLAB（扫完 50 桶） | 43.8 ns | 32.5 ns | **1.35× 更快** |

| 能力 | V4 | V5 |
|---|---|---|
| 指针识别 | 扫最多 50 桶 | span 二分定位 O(log R) |
| size_of | 无 | slab 精确档 / 页式请求大小 |
| realloc | 大小未知时可能"成功但不复制" | 大小未知拒绝并诊断 |
| OOM | 返回 NULL，生成码不判空 → SIGSEGV | handler 可诊断（默认 fail-fast） |
| 释放后内存 | 未毒化 | debug 填 0xDD，UAF 读可辨识 |
| region/arena | 无 | `kmm5_region_*` 独立 bump arena，整批回收 |
| 旧源码 | — | **零改动兼容** |

### 5.1 内存占用对比（本机实测）

基准：2×10⁵ 个 128B 对象（payload 24.4 MB，全部 memset 写满），20 轮 churn，
每场景独立进程，RSS 取 `/proc/self/statm`。工具：`test/bench/kmm5/memory_usage.c`。

| 场景 | 在途峰值 | 开销倍率 | 全释放后残留 |
|---|---:|---:|---:|
| V4/V5 heap（2^L 前） | +44.6 MB | x1.83 | +43.2 MB（常驻） |
| **V4/V5 heap（2^L 后，当前）** | **+34.1 MB** | **x1.40** | **`kmm5_flush` 后 +1.7 MB（归还 OS）** |
| V5 region（kmm5_region_* 批量回收） | +24.5 MB | **x1.00** | +0.3 MB（归还） |
| V5 scope bump（kmm5_scope_enter/exit） | +24.6 MB | **x1.01** | 段常驻，复用不增长 |
| 对照：glibc malloc 同负载 | +29.7 MB | x1.19 | 归还（trim） |

关键结论（V5 Phase 6 更新后）：

1. **增长因子 4^L → 2^L 已落地**：过冲上界 x4 → x2，20 万对象 heap
   开销 x1.83 → x1.40（+44.6 → +34.1 MB）。修复配套 bug：分配慢路径
   从不复扫 cur 以下级，churn 负载下释放槽位无法复用（2^L 时 RSS 一度
   翻倍）——现全满时先复扫全部级再增长，churn 稳定在 34 MB。
2. **空 span 回收已落地**（`kmm_v4_slab_shrink`，接入 `kmm5_flush` 与
   `kmm_v4_idle_reclaim`）：位图全空的补充区级归还 OS。并发协议：
   per-level state（active/retiring/dead）+ 分配侧 CAS 后守卫 + grow 锁内
   双重验证。实测 20 万对象峰值 +33.8 MB，`kmm5_flush` 后 +1.7 MB——
   V4 的"43 MB 常驻"问题解决。
3. **region 仍是 O(1) 归还路径**：峰值即真实 live set（x1.00），
   20 轮零增长。
4. 遗留：heap 常驻元数据（fmark + bitmap + level 描述符）约 1-2 MB，
   level 0 槽位永不回收（内联在桶描述符中，热路径）。

## 6. CLBG binary-trees 实战：V4 指针形态 vs V5 region 形态 vs C

`test/bench/clbg/kaula/binary_trees_ptr_v5.kl`：标准递归指针树，每棵树一个
`kmm5_region`，树用完 `region_free` 整批回收（替代 C 参考的递归 DeleteTree）。
checksum 与 C 参考逐字节一致（N=10/16/18/21 全验）。3 轮取中位，clang/gcc -O3。

| 实现 | N | wall | peak RSS | 说明 |
|---|---|---:|---:|---|
| Kaula V4 指针形态（弃树不回收） | 21 | 5.97 s | **4.06 GB** | 全程不回收，线性累积 |
| Kaula V4 指针形态 | 20 | 3.24 s | 2.03 GB | 同上 |
| Kaula V4 指针形态 | 16 | 0.05 s | 10.6 MB | — |
| **Kaula V5 region 形态** | 21 | **3.16 s** | **133 MB** | **内存 x1/30，快 1.9×** |
| Kaula V5 region 形态 | 18 | 0.34 s | 18.6 MB | — |
| C 参考（gcc，递归 malloc/free） | 21 | 22.2 s | 264 MB | 每节点 malloc+递归 free |

结论：

1. **V5 region 让指针树形态首次在标准参数 N=21 下可用**：4.06 GB → 133 MB。
   （注：V4 指针形态的 17GB/OOM 数据是旧版行为；本轮实测 V4 经历
   所有权回收修复后驻留降至 ~4GB，但仍是"只增不减"模型。）
2. **V5 比 C 参考快 7×**：C 每节点 malloc + 递归 free（~1700 万次分配/释放），
   V5 region 是 bump 分配 + O(chunk) 批量回收——CLBG binary-trees 正是
   region 模型的最佳场景。
3. 相对 V4 还快 1.9×：弃树路径从"逐节点 survivor_free"变为 region 整批归还。

编译器侧配套改动：`kmm5_alloc_in` 及"返回 region 内存的函数"在 SOR 中按
region 所有权处理（不 promote、不 deep-free、不 per-object free）——
接收 region 返回值的变量自动豁免 promote/deepfree，防止对已 region_free
内存的悬垂回收。

## 7. 测试

- `test/concurrency/test_kmm5_api.c`：41 项断言全过（release/debug 口径同源）。
- 并发全量回归：35 用例全过（含 `test_kmm_slab_growth`、`test_mixed_load`、
  `test_reduction_load`）。
- 编译器 `go test ./...` 全绿。
- region 自动配对回收：`region_auto_free_test.go` +
  `test/kmm5_region_auto_free.kl`（default/sor 双口径）+
  `test/kmm5_sor_break_scope.kl`（KBUG_SOR_DOWHILE_BREAK 回归）。
- 语言级全量语料：`scripts/run_tests.py` 170 程序 × 2 口径全过。

已知边界（Phase 1 如实标注）：

- `kmm5_stats` 的 `peak` / `alloc_count` 仅在 `KMM_V4_DEBUG` 构建下由 V4
  维护，Phase 1 置 0；
- region 不是线程安全容器（单线程 bump arena 语义）；
- 陈旧指针的 free 与合法 free 仍无法区分（需要 Phase 2 generation）。

## 8. typed handle 实验分支（`KMM5_TYPED_HANDLE`）

陈旧指针 free 的最终解：64 位句柄替代裸指针（高 32 位 generation、
低 32 位表下标），释放即 generation 自增，全部旧句柄立即失效。

```c
kmm5_handle_t kmm5_halloc(size_t size);
void    *kmm5_handle_deref(kmm5_handle_t h);   /* 陈旧/野句柄返回 NULL */
bool     kmm5_handle_release(kmm5_handle_t h); /* 重复释放/陈旧句柄拒绝 */
size_t   kmm5_handle_size(kmm5_handle_t h);
size_t   kmm5_handle_count(void);
```

- 仅在 `KMM5_TYPED_HANDLE` 编译时存在，默认 ABI（`void*` 裸指针）完全不变；
- deref O(1)（表查询 + generation 校验，自旋锁保护表结构本身）；
- 下标不复用（gen 单调），杜绝"释放后复用下标导致旧句柄指向新对象"；
- 测试：`test/concurrency/test_kmm5_handle.c` 26 项断言，
  release / debug / **TSan 三口径全绿**（4 线程 × 5000 句柄并发）；
- 代价：句柄表 12 字节/对象 + 每次 deref 一次锁内查询——高频 deref
  场景建议取指后局部缓存裸指针（作用域内 pin）。
