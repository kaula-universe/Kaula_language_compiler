/*
 * KMM V5 · 兼容层实现（Phase 1）
 *
 * 设计约束（见 docs/kmm5.md）：
 *   - 用户源码零改动：全部能力由编译器/运行时承担；
 *   - 不向对象前插 header：元数据由 V4 side-table / kmm_v4_size_of 提供；
 *   - 旧 kmm_v4_* 语义不变：kmm5_* 是新入口，不改变旧入口行为。
 */

#include "kmm_scoped_allocator_v4.h"
#include "kmm5.h"

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

/* ========== OOM ========== */

static kmm5_oom_fn g_kmm5_oom_handler = NULL;

static void kmm5_oom_default(size_t size) {
    fprintf(stderr, "KMM5 FATAL: out of memory (size=%zu)\n", size);
    abort();
}

void kmm5_oom_die(size_t size) {
    /* C2 修复：生成码判空失败路径。handler 已在 kmm5_alloc 内部拿到过
     * 一次自救机会，这里不再回调用户 handler，直接走默认致命路径。 */
    kmm5_oom_default(size);
}

void kmm5_set_oom_handler(kmm5_oom_fn fn) {
    g_kmm5_oom_handler = fn;
}

static void kmm5_oom(size_t size) {
    if (g_kmm5_oom_handler != NULL) {
        g_kmm5_oom_handler(size);
        return;
    }
    kmm5_oom_default(size);
}

static void kmm5_diag(const char *msg) {
    fprintf(stderr, "KMM5 WARN: %s\n", msg);
}

/* ========== 基础分配 ========== */

void *kmm5_alloc(size_t size) {
    void *p = kmm_v4_alloc_global(size);
    if (p == NULL) {
        kmm5_oom(size);
        /* C2 修复：自定义 handler 可能通过释放缓存完成自救——返回后重试
         * 一次；仍失败说明 handler 未兜住，走默认致命路径（abort）。
         * 保证本函数对调用方"要么成功要么不返回"，生成码判空只是双保险。 */
        p = kmm_v4_alloc_global(size);
        if (p == NULL) {
            kmm5_oom_default(size);
        }
    }
    return p;
}

void *kmm5_alloc_zero(size_t size) {
    void *p = kmm5_alloc(size);
    if (p != NULL) {
        memset(p, 0, size);
    }
    return p;
}

void *kmm5_alloc_scope(size_t size) {
    void *p = kmm_v4_alloc_auto(size);
    if (p == NULL) {
        kmm5_oom(size);
        /* C2 修复：与 kmm5_alloc 同口径——handler 自救后重试一次，
         * 仍失败走默认致命路径（abort）。 */
        p = kmm_v4_alloc_auto(size);
        if (p == NULL) {
            kmm5_oom_default(size);
        }
    }
    return p;
}

void *kmm5_alloc_aligned(size_t size, size_t alignment) {
    /* 只接受不超过默认对齐的请求：更大对齐需要"游离基址登记"才能保证
     * release 正确，Phase 1 宁可失败也不返回一个无法精确释放的指针。 */
    if (alignment == 0 || alignment > KMM_V4_ALIGNMENT) {
        return NULL;
    }
    return kmm5_alloc(size);
}

/* ========== 释放 / 查询 ========== */

bool kmm5_release(void *ptr) {
    return kmm_v4_survivor_free(ptr);
}

void kmm5_discard(void *ptr) {
    kmm_v4_free(ptr);
}

size_t kmm5_size_of(const void *ptr) {
    return kmm_v4_size_of(ptr);
}

void *kmm5_realloc(void *ptr, size_t size) {
    if (ptr == NULL) {
        return kmm5_alloc(size);
    }
    if (size == 0) {
        (void)kmm5_release(ptr);
        return NULL;
    }

    size_t old = kmm_v4_size_of(ptr);
    if (old == 0) {
        /* 大小未知（主池/TLAB bump/外部指针）：拒绝，绝不"成功但不复制"。 */
        kmm5_diag("kmm5_realloc: unknown object size, refused (use alloc+copy)");
        return NULL;
    }

    void *p = kmm5_alloc(size);
    if (p == NULL) {
        return NULL;
    }
    memcpy(p, ptr, old < size ? old : size);
    (void)kmm5_release(ptr);
    return p;
}

/* ========== 作用域 ========== */

void kmm5_scope_enter(void) {
    kmm_v4_scope_push();
}

void kmm5_scope_exit(void) {
    kmm_v4_scope_pop();
}

/* ========== 区域（独立 bump arena） ========== */

#define KMM5_REGION_CHUNK_MIN (64 * 1024)

typedef struct kmm5_region_chunk {
    struct kmm5_region_chunk *next;
    size_t cap;
    size_t used;
    /* payload 紧随其后，16 字节对齐 */
} kmm5_region_chunk_t;

struct kmm5_region {
    kmm5_region_chunk_t *head;
    size_t bytes; /* 全部 chunk payload 总量（分配口径，非对齐后） */
};

static kmm5_region_chunk_t *kmm5_region_chunk_new(size_t need) {
    size_t cap = KMM5_REGION_CHUNK_MIN;
    if (need > cap) {
        cap = need;
    }
    kmm5_region_chunk_t *c = (kmm5_region_chunk_t *)malloc(sizeof(*c) + cap);
    if (c == NULL) {
        return NULL;
    }
    c->next = NULL;
    c->cap = cap;
    c->used = 0;
    return c;
}

kmm5_region_t *kmm5_region_new(void) {
    kmm5_region_t *r = (kmm5_region_t *)malloc(sizeof(*r));
    if (r == NULL) {
        return NULL;
    }
    r->head = NULL;
    r->bytes = 0;
    return r;
}

void *kmm5_alloc_in(size_t size, kmm5_region_t *r) {
    if (r == NULL) {
        return NULL;
    }
    if (size == 0) {
        size = 1;
    }
    size_t total = (size + 15u) & ~(size_t)15u;
    if (total < size) {
        return NULL; /* 溢出 */
    }

    kmm5_region_chunk_t *c = r->head;
    if (c == NULL || c->cap - c->used < total) {
        c = kmm5_region_chunk_new(total);
        if (c == NULL) {
            return NULL;
        }
        c->next = r->head;
        r->head = c;
    }

    void *p = (void *)((uint8_t *)(c + 1) + c->used);
    c->used += total;
    r->bytes += size;
    return p;
}

void kmm5_region_free(kmm5_region_t *r) {
    if (r == NULL) {
        return;
    }
    kmm5_region_chunk_t *c = r->head;
    while (c != NULL) {
        kmm5_region_chunk_t *next = c->next;
        free(c);
        c = next;
    }
    free(r);
}

size_t kmm5_region_usage(const kmm5_region_t *r) {
    return r == NULL ? 0 : r->bytes;
}

/* ========== 运维 ========== */

void kmm5_flush(void) {
#ifndef KMM_V4_STATIC_POOL
    /* 先归还 TLS 垃圾箱槽位（位图清零），再收缩位图全空的补充区级：
       顺序不能反——垃圾箱里的槽位如果还在位图上，对应级不会被判定为空 */
    kmm_v4_survivor_flush();
    kmm_v4_slab_shrink();
#else
    /* 静态池：无 TLS 垃圾箱（延迟归还），free 即时生效，内存布局固定，无收缩 */
#endif
}

void kmm5_reset(void) {
    kmm_v4_reset_full();
}

void kmm5_stats(kmm5_stats_t *out) {
    if (out == NULL) {
        return;
    }
    memset(out, 0, sizeof(*out));
    out->usage = kmm_v4_usage();
    out->available = kmm_v4_available();
    /* capacity = 首段 + 已安装扩展段（与 memory.c 的口径一致） */
#if KMM_THREAD_SAFETY_LEVEL >= 1
    out->capacity = g_kmm_v4_pool_capacity +
                    (size_t)KMM_ATOMIC_LOAD(g_kmm_v4_extra_capacity);
    out->double_free_count =
        (size_t)KMM_ATOMIC_LOAD(g_kmm_v4_double_free_count);
#else
    out->capacity = g_kmm_v4_pool_capacity + (size_t)g_kmm_v4_extra_capacity;
    out->double_free_count = (size_t)g_kmm_v4_double_free_count;
#endif
    /* peak / alloc_count 只在 KMM_V4_DEBUG 下可见（V4 现有口径）；
     * Phase 1 不强求，置 0 并在文档中说明。 */
    out->peak = 0;
    out->alloc_count = 0;
}

/* ============================================================
 * V5 实验分支：typed handle（generation 句柄表）
 * 设计见 kmm5.h 注释。表项 12 字节/对象；下标不复用（gen 单调），
 * 释放后表项保留 gen+1 供陈旧句柄精确拒绝；kmm5_handle_compact()
 * 可选压缩（把 gen 归零槽位重新利用，实验性，暂不暴露）。
 * ============================================================ */
#ifdef KMM5_TYPED_HANDLE

#include <stdlib.h>

typedef struct kmm5_hslot {
    void    *ptr;   /* 对象指针（kmm5_alloc 后端） */
    uint32_t size;  /* 请求大小 */
    uint32_t gen;   /* 当前 generation；释放时 +1 */
} kmm5_hslot_t;

static kmm5_hslot_t *g_hslots      = NULL;
static size_t        g_hslot_cap   = 0;
static size_t        g_hslot_count = 0;   /* 已用下标数（含已释放） */
static size_t        g_hlive       = 0;   /* 存活句柄数 */

static KMM_ATOMIC_TYPE g_hlock = 0;

static void hlock(void) {
    while (__atomic_exchange_n(&g_hlock, 1, __ATOMIC_ACQUIRE) != 0) {
        while (__atomic_load_n(&g_hlock, __ATOMIC_RELAXED) != 0) { }
    }
}
static void hunlock(void) {
    __atomic_store_n(&g_hlock, 0, __ATOMIC_RELEASE);
}

kmm5_handle_t kmm5_halloc(size_t size) {
    if (size == 0) return KMM5_HANDLE_NULL;
    void *p = kmm5_alloc(size);
    if (p == NULL) return KMM5_HANDLE_NULL;

    hlock();
    if (g_hslot_count == g_hslot_cap) {
        size_t ncap = g_hslot_cap == 0 ? 256 : g_hslot_cap * 2;
        kmm5_hslot_t *ns = (kmm5_hslot_t *)realloc(g_hslots, ncap * sizeof(*ns));
        if (ns == NULL) {
            hunlock();
            kmm5_release(p);
            return KMM5_HANDLE_NULL;
        }
        /* 新扩的槽位 gen 必须清零（下标未复用，gen 恒从 0 起步） */
        memset(ns + g_hslot_cap, 0, (ncap - g_hslot_cap) * sizeof(*ns));
        g_hslots = ns;
        g_hslot_cap = ncap;
    }
    size_t idx = g_hslot_count++;
    g_hslots[idx].ptr  = p;
    g_hslots[idx].size = (uint32_t)(size > 0xFFFFFFFFu ? 0xFFFFFFFFu : size);
    g_hslots[idx].gen  = 1;   /* 0 是"未使用"哨兵：handle==0 即 NULL */
    g_hlive++;
    hunlock();
    return ((kmm5_handle_t)1 << 32) | (kmm5_handle_t)idx;
}

/* 句柄解码 + 活性校验。返回表项指针，无效返回 NULL（不出锁）。 */
static kmm5_hslot_t *handle_slot(kmm5_handle_t h) {
    size_t idx = (size_t)(h & 0xFFFFFFFFu);
    uint32_t gen = (uint32_t)(h >> 32);
    if (idx >= g_hslot_count) return NULL;
    kmm5_hslot_t *s = &g_hslots[idx];
    if (s->gen == 0 || s->gen != gen || s->ptr == NULL) return NULL;
    return s;
}

void *kmm5_handle_deref(kmm5_handle_t h) {
    hlock();
    kmm5_hslot_t *s = handle_slot(h);
    void *p = s ? s->ptr : NULL;
    hunlock();
    return p;
}

bool kmm5_handle_release(kmm5_handle_t h) {
    hlock();
    kmm5_hslot_t *s = handle_slot(h);
    if (s == NULL) {
        hunlock();
        return false;   /* 陈旧句柄 / 重复释放：直接拒绝 */
    }
    void *p = s->ptr;
    s->ptr = NULL;
    s->gen++;           /* 关键：generation 自增，所有旧句柄立即失效 */
    s->size = 0;
    g_hlive--;
    hunlock();
    return kmm5_release(p);
}

size_t kmm5_handle_size(kmm5_handle_t h) {
    hlock();
    kmm5_hslot_t *s = handle_slot(h);
    size_t n = s ? (size_t)s->size : 0;
    hunlock();
    return n;
}

size_t kmm5_handle_count(void) {
    return __atomic_load_n(&g_hlive, __ATOMIC_RELAXED);
}

#endif /* KMM5_TYPED_HANDLE */
