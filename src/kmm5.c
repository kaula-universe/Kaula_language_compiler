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
    kmm_v4_survivor_flush();
#else
    /* 静态池：无 TLS 垃圾箱（延迟归还），free 即时生效，无需 flush */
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
