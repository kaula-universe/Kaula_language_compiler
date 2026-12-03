# KMM V5 · 兼容层（Phase 1）

> 状态：Phase 1 已落地。目标：**用户源码零改动**，为 V4 运行时提供语义化的
> V5 入口，并为后续 span side-table / region / generation 铺路。
>
> 前置阅读：`docs/core-runtime.md`（KMM V4 全貌）、
> `docs/perf/KMM-v4-roadmap.md`（V4 遗留问题）。

---

## 1. 定位

V5 不要求用户改语法或 API 调用方式。Phase 1 的边界：

| 层 | Phase 1 状态 |
|---|---|
| 用户 Kaula 源码 | **零改动** |
| 旧 `kmm_v4_*` API | 签名与语义完全不变 |
| 新 `kmm5_*` API | 已落地（HEAP/SCOPE/release/size_of/realloc/region/stats） |
| 生成 C | 后续版本切换到 `kmm5_*` |
| span side-table / generation | 未落地（Phase 2） |
| 隐式 region（编译器生成） | 未落地（Phase 3） |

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

## 4. Phase 路线

| Phase | 内容 | 状态 |
|---|---|---|
| 1 | API 层 + size_of + OOM + stats + 独立 region | **已落地** |
| 2 | span table + per-slot generation + 空 span 回收 | 待办 |
| 3 | 编译器发射 `kmm5_*` + 隐式 region + 判空/置空 | 待办 |
| 4 | std API 语义化更名（`std.memory.alloc/release/...`）+ 旧名 deprecated | 待办 |
| 5 | debug 探针 O(1) 化 + canary/毒化 + 陈旧指针拒绝 | 待办 |

## 5. 测试

- `test/concurrency/test_kmm5_api.c`：41 项断言全过（release/debug 口径同源）。
- 并发全量回归：35 用例全过（含 `test_kmm_slab_growth`、`test_mixed_load`、
  `test_reduction_load`）。
- 编译器 `go test ./...` 全绿。

已知边界（Phase 1 如实标注）：

- `kmm5_stats` 的 `peak` / `alloc_count` 仅在 `KMM_V4_DEBUG` 构建下由 V4
  维护，Phase 1 置 0；
- region 不是线程安全容器（单线程 bump arena 语义）；
- 陈旧指针的 free 与合法 free 仍无法区分（需要 Phase 2 generation）。
