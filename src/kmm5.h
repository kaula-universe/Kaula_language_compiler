#ifndef KMM5_H
#define KMM5_H

/*
 * KMM V5 · 兼容层 API（Phase 1）
 *
 * 目标：在**不改动任何用户源码**的前提下，为 V4 运行时提供一套语义化的
 * V5 入口，并为后续 span side-table / region / generation 铺路。
 *
 * Phase 1 覆盖（本文件）：
 *   - kmm5_alloc / alloc_zero：默认 HEAP（survivor）分配
 *   - kmm5_alloc_scope：SCOPE（bump/TLAB）分配
 *   - kmm5_release：精确释放（替代 kmm_v4_global_free / survivor_free）
 *   - kmm5_size_of：对象真实大小查询（V4 新增 kmm_v4_size_of 支撑）
 *   - kmm5_realloc：真实复制语义；大小未知的指针拒绝而非"成功但不复制"
 *   - kmm5_scope_enter/exit：映射 V4 scope
 *   - kmm5_region_*：独立 bump 区域，region_free 批量回收（独立于 V4 池）
 *   - kmm5_flush / stats / reset / oom handler
 *
 * 兼容契约：
 *   - 返回的仍是 void*，对象前不插 header；
 *   - 旧 kmm_v4_* API 签名与语义保持不变，由 std/memory/memory.h shim 承接；
 *   - kmm5_realloc 对"无法知道旧大小"的指针（主池/TLAB bump）返回 NULL
 *     并打诊断，绝不"成功但不复制"。
 */

#include <stddef.h>
#include <stdbool.h>

/* 注意：本头文件只提供声明，**不**包含 kmm_scoped_allocator_v4.h。
 * 原因：std/memory/memory.c 需要先定义 KMM_V4_*_IMPL 再首次展开 KMM 头，
 * 若这里抢先 include，会破坏 memory.c 的"extern 声明 + 函数实现"模式。
 * 需要 KMM 常量/内联实现的 TU（如 kmm5.c、测试）自行显式 include。 */

#ifdef __cplusplus
extern "C" {
#endif

/* ---------- OOM ---------- */

typedef void (*kmm5_oom_fn)(size_t size);

/* 设置 OOM 处理器；NULL 恢复默认（打印尺寸并 abort）。 */
void kmm5_set_oom_handler(kmm5_oom_fn fn);

/* ---------- 基础分配 ---------- */

/* HEAP 分配（survivor slab/页式），支持 kmm5_release 精确释放。 */
void *kmm5_alloc(size_t size);

/* HEAP 分配并清零。 */
void *kmm5_alloc_zero(size_t size);

/* SCOPE 分配（bump/TLAB），随 kmm5_scope_exit 批量回收。 */
void *kmm5_alloc_scope(size_t size);

/* 对齐分配：Phase 1 仅保证 KMM_V4_ALIGNMENT 以内的对齐（不产生游离基址）。
 * 更大对齐返回 NULL——宁可失败，也不返回一个 release 无法识别的指针。 */
void *kmm5_alloc_aligned(size_t size, size_t alignment);

/* ---------- 释放 / 查询 ---------- */

/* 精确释放 HEAP 对象；false = 不属于 survivor 段。 */
bool kmm5_release(void *ptr);

/* 逻辑丢弃（SCOPE 语义 no-op，与 kmm_v4_free 一致；调试期可诊断重复丢弃）。 */
void kmm5_discard(void *ptr);

/* 对象真实大小：slab 返回精确档尺寸，页式返回请求大小，
 * 主池/TLAB/外部指针返回 0。 */
size_t kmm5_size_of(const void *ptr);

/* realloc：已知大小（slab/页式）→ 精确复制；未知大小 → NULL + 诊断。 */
void *kmm5_realloc(void *ptr, size_t size);

/* ---------- 作用域 ---------- */

void kmm5_scope_enter(void);
void kmm5_scope_exit(void);

/* ---------- 区域（独立 bump arena） ---------- */

typedef struct kmm5_region kmm5_region_t;

/* 创建独立区域（malloc 后端，与 V4 池互不影响）。 */
kmm5_region_t *kmm5_region_new(void);

/* 区域内 bump 分配（零原子操作）。 */
void *kmm5_alloc_in(size_t size, kmm5_region_t *r);

/* 销毁区域：一次性归还全部 chunk（批量回收）。 */
void kmm5_region_free(kmm5_region_t *r);

/* 区域当前占用字节数（含 chunk 头与对齐 padding）。 */
size_t kmm5_region_usage(const kmm5_region_t *r);

/* ---------- 运维 ---------- */

/* 立即归还本线程 TLS 垃圾箱中的全部槽位。 */
void kmm5_flush(void);

/* 全量重置（转调 kmm_v4_reset_full）。 */
void kmm5_reset(void);

typedef struct kmm5_stats {
    size_t usage;            /* 主池 offset + survivor 用量 */
    size_t available;        /* 多段感知可用量 */
    size_t capacity;         /* 首段 + 扩展段 */
    size_t peak;             /* 历史峰值 */
    size_t alloc_count;      /* 累计分配次数 */
    size_t double_free_count;/* 发布期重复释放计数 */
} kmm5_stats_t;

/* 粗粒度统计快照（V5 后续版本细化到 per-class）。 */
void kmm5_stats(kmm5_stats_t *out);

#ifdef __cplusplus
}
#endif

#endif /* KMM5_H */
