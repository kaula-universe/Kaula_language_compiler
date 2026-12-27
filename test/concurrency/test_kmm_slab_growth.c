/*
 * Kaula KMM V4 · survivor slab 桶增长 测试
 *
 * 背景（bug）：
 *   survivor slab 按 size class 分桶，每档**固定 256 槽**。同档存活对象超过
 *   256 个时，旧实现把对象回退到**更大**的 size class（16B → 32B → … → 1MB 档）。
 *   后果不是"稍慢"，而是：
 *     1. 巨大内部碎片——5000 个 16B 对象占用 15.6MB（真实数据仅 80KB）；
 *     2. 初始化成本爆炸——1MB 档一次性 memset 掉 256MB；
 *     3. 释放路径要走页式 magic/链表锁，慢一个数量级。
 *   现在改为"同档按几何级数增长"（level 0 = 256 槽，level L = 4^L 倍补充区），
 *   对象始终留在精确 size class。
 *
 * 本文件覆盖：
 *   - 精确档语义（对象不重叠、内容不串扰、边界尺寸不越界）
 *   - 桶增长路径（跨 256 槽、跨多级、跨 1M 槽上限的边界）
 *   - 记账一致性（survivor_usage / 桶级 allocated / 释放后归零）
 *   - 无内部碎片（16B 档占用 == 真实字节数）
 *   - 释放语义（乱序释放、二次释放被拒、释放后可复用）
 *   - 页式边界（>1MB 走页式；1MB 整走密档）
 *   - 并发压力（多线程同档分配/释放，计数与内容一致）
 */

#include "kaula_conc_test.h"

/* 线程安全级别固定为 1（原子路径）：本用例含并发压力，且与线上口径一致。
 * 运行器对本用例额外传 -DKMM_THREAD_SAFETY_LEVEL=1（见 run_tests.py）。 */
#ifndef KMM_THREAD_SAFETY_LEVEL
#define KMM_THREAD_SAFETY_LEVEL 1
#endif
#include "kmm_scoped_allocator_v4.h"

#include <pthread.h>
#include <time.h>

/* ========== 工具 ========== */

static uint64_t now_ns(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (uint64_t)ts.tv_sec * 1000000000ull + (uint64_t)ts.tv_nsec;
}

/* 桶级已分配槽位总数（跨桶）——从位图推导（唯一真相源，无计数器漂移） */
static size_t slab_allocated_slots(void) {
    size_t total = 0;
    for (int i = 0; i < KMM_V4_SLAB_BUCKETS; i++) {
        kmm_slab_bucket_t* b = &g_kmm_v4_survivor.buckets[i];
        size_t lc = kmm_v4_slab_level_count(b);
        for (size_t L = 0; L < lc; L++) {
            total += kmm_v4_slab_level_used(kmm_v4_slab_level_c(b, L));
        }
    }
    return total;
}

/* 桶级总槽位容量 */
static size_t slab_total_slots(void) {
    size_t total = 0;
    for (int i = 0; i < KMM_V4_SLAB_BUCKETS; i++) {
        total += g_kmm_v4_survivor.buckets[i].total_slots;
    }
    return total;
}

/* ========== 1. 精确档语义 ========== */

static void test_exact_class_semantics(void) {
    TEST_CASE("精确档语义：对象不重叠、内容不串扰");
    enum { N = 64, SZ = 16 };
    void* p[N];
    int ok = 1;

    for (int i = 0; i < N; i++) {
        p[i] = kmm_v4_alloc_global(SZ);
        if (p[i] == NULL) { ok = 0; break; }
        memset(p[i], 0, SZ);
        *(int*)p[i] = i;
    }
    ASSERT_TRUE(ok, "分配应成功");
    if (!ok) return;

    /* 地址互不相同 */
    int distinct = 1;
    for (int i = 0; i < N && distinct; i++) {
        for (int j = i + 1; j < N; j++) {
            if (p[i] == p[j]) { distinct = 0; break; }
        }
    }
    ASSERT_TRUE(distinct, "同批对象地址应互不相同");

    /* 内容互不串扰 */
    int intact = 1;
    for (int i = 0; i < N; i++) {
        if (*(int*)p[i] != i) { intact = 0; break; }
    }
    ASSERT_TRUE(intact, "写入内容不应被其它对象覆盖");

    for (int i = 0; i < N; i++) kmm_v4_survivor_free(p[i]);
    kmm_v4_survivor_flush();
    TEST_PASS();
}

/* ========== 2. 桶增长：跨 256 槽与多级 ========== */

static void test_bucket_growth(void) {
    TEST_CASE("桶增长：跨 256 槽触发补充区，内容独立");
    enum { N = 5000, SZ = 16 };
    void** p = (void**)calloc(N, sizeof(void*));
    if (p == NULL) { TEST_FAIL("calloc 失败"); return; }

    int ok = 1;
    for (int i = 0; i < N; i++) {
        p[i] = kmm_v4_alloc_global(SZ);
        if (p[i] == NULL) { ok = 0; break; }
        *(long long*)p[i] = (long long)i;
    }
    ASSERT_TRUE(ok, "5000 个 16B 对象应全部分配成功");
    if (!ok) { free(p); return; }

    /* 内容独立 */
    int intact = 1;
    for (int i = 0; i < N; i++) {
        if (*(long long*)p[i] != (long long)i) { intact = 0; break; }
    }
    ASSERT_TRUE(intact, "跨补充区后内容仍应独立");

    /* 地址互不相同（补充区与初始区不重叠） */
    int distinct = 1;
    for (int i = 0; i < N && distinct; i++) {
        for (int j = i + 1; j < N; j++) {
            if (p[i] == p[j]) { distinct = 0; break; }
        }
    }
    ASSERT_TRUE(distinct, "补充区与初始区地址不应重叠");

    /* 桶已增长（级数 > 1）且总容量 > 初始 256 槽 */
    kmm_slab_bucket_t* b = &g_kmm_v4_survivor.buckets[kmm_v4_slab_bucket_index(SZ)];
    ASSERT_TRUE(kmm_v4_slab_level_count(b) > 1, "16B 档应已增长出补充区");
    ASSERT_TRUE(b->total_slots > KMM_V4_SLAB_SLOTS, "总容量应超过初始 256 槽");

    /* 全部释放 */
    int freed = 0;
    for (int i = 0; i < N; i++) {
        if (kmm_v4_survivor_free(p[i])) freed++;
    }
    ASSERT_EQ(freed, N, "全部对象应释放成功");
    kmm_v4_survivor_flush();
    ASSERT_EQ(slab_allocated_slots(), 0, "释放并 flush 后已分配槽位数应归零");
    free(p);
    TEST_PASS();
}

/* ========== 3. 无内部碎片 ========== */

static void test_no_internal_fragmentation(void) {
    TEST_CASE("无内部碎片：16B 档占用应等于真实字节数");
    enum { N = 5000, SZ = 16 };
    void** p = (void**)calloc(N, sizeof(void*));
    if (p == NULL) { TEST_FAIL("calloc 失败"); return; }

    size_t before = kmm_v4_survivor_usage();
    for (int i = 0; i < N; i++) p[i] = kmm_v4_alloc_global(SZ);
    size_t used = kmm_v4_survivor_usage() - before;

    /* 旧实现：5000 个 16B 对象被塞进 32B…1MB 档，占用 15.6MB。
     * 新实现：全部留在 16B 精确档，占用 5000×16 = 80KB。 */
    ASSERT_EQ(used, (size_t)N * SZ, "占用字节应等于 5000×16");

    for (int i = 0; i < N; i++) kmm_v4_survivor_free(p[i]);
    kmm_v4_survivor_flush();
    free(p);
    TEST_PASS();
}

/* ========== 4. 边界尺寸 ========== */

static void test_boundary_sizes(void) {
    TEST_CASE("边界尺寸：档位边界与页式阈值");
    /* 每档的最小/最大请求都应落在正确档，且不越界写邻槽 */
    static const size_t sizes[] = {
        8, 9, 16, 17, 32, 33, 48, 49, 64, 65, 127, 128, 129,
        255, 256, 257, 383, 384, 385, 511, 512, 513, 1023, 1024, 1025,
        2047, 2048, 2049, 2560, 4096, 65535, 65536, 65537,
        1024 * 1024, 1024 * 1024 + 1
    };
    const int n = (int)(sizeof(sizes) / sizeof(sizes[0]));

    int ok = 1;
    void** keep = (void**)calloc((size_t)n * 2, sizeof(void*));
    if (keep == NULL) { TEST_FAIL("calloc 失败"); return; }

    for (int i = 0; i < n; i++) {
        void* p = kmm_v4_alloc_global(sizes[i]);
        if (p == NULL) { ok = 0; break; }
        /* 写满整个对象（含最后一个字节），确保不越界 */
        memset(p, 0xA5, sizes[i]);
        keep[i] = p;
        /* 再分配一个同尺寸对象，确认不与前一个重叠 */
        void* q = kmm_v4_alloc_global(sizes[i]);
        if (q == NULL) { ok = 0; break; }
        memset(q, 0x5A, sizes[i]);
        keep[n + i] = q;
    }
    ASSERT_TRUE(ok, "所有边界尺寸分配应成功");

    /* 前一个对象的内容未被后一个覆盖 */
    int intact = 1;
    for (int i = 0; i < n; i++) {
        unsigned char* p = (unsigned char*)keep[i];
        for (size_t k = 0; k < sizes[i]; k++) {
            if (p[k] != 0xA5) { intact = 0; break; }
        }
        if (!intact) break;
    }
    ASSERT_TRUE(intact, "相邻同尺寸对象不应互相覆盖");

    for (int i = 0; i < 2 * n; i++) kmm_v4_survivor_free(keep[i]);
    kmm_v4_survivor_flush();
    free(keep);
    TEST_PASS();
}

/* ========== 5. 释放语义：乱序 / 二次释放 / 复用 ========== */

static void test_release_semantics(void) {
    TEST_CASE("释放语义：乱序释放、二次释放被拒、释放后可复用");
    enum { N = 3000, SZ = 24 };
    void** p = (void**)calloc(N, sizeof(void*));
    if (p == NULL) { TEST_FAIL("calloc 失败"); return; }

    for (int i = 0; i < N; i++) {
        p[i] = kmm_v4_alloc_global(SZ);
        if (p[i] == NULL) { TEST_FAIL("分配失败"); free(p); return; }
        *(int*)p[i] = i;
    }

    /* 乱序释放（步长互质打散） */
    int freed = 0;
    for (int i = 0; i < N; i++) {
        int idx = (int)(((long long)i * 7919) % N);
        if (kmm_v4_survivor_free(p[idx])) freed++;
        p[idx] = NULL;
    }
    ASSERT_EQ(freed, N, "乱序释放应全部成功");

    /* 释放后应能重新分配并正常释放 */
    void* again = kmm_v4_alloc_global(SZ);
    ASSERT_TRUE(again != NULL, "释放后应能重新分配");
    ASSERT_TRUE(kmm_v4_survivor_free(again), "重新分配的对象应可正常释放");

    /* 已释放槽位必须被 UAF 存活探针判为"非存活"。
     * 说明：slab 路径的 free 是**延迟归还**（进 TLS 垃圾箱，flush 时才清
     * 位图），因此"同一指针二次 free"不会被 survivor_free 直接拒绝——
     * 这是已登记的独立缺陷（docs/security-review-2026-10.md §2.5，P3），
     * 不在本用例范围内；本项目依赖 UAF 存活探针
     * （kmm_v4_survivor_debug_is_live）来发现"已释放仍被使用"。 */
    void* probe = kmm_v4_alloc_global(SZ);
    ASSERT_TRUE(probe != NULL, "探针用对象分配应成功");
    kmm_v4_survivor_free(probe);
    ASSERT_EQ(kmm_v4_survivor_debug_is_live(probe), 0,
              "已释放槽位应被 UAF 存活探针判为非存活");

    kmm_v4_survivor_flush();
    ASSERT_EQ(slab_allocated_slots(), 0, "全部释放后已分配槽位数应归零");
    free(p);
    TEST_PASS();
}

/* ========== 6. 记账一致性 ========== */

static void test_accounting(void) {
    TEST_CASE("记账一致性：usage / 已分配槽位 / 容量三者自洽");
    enum { N = 1000 };
    size_t usage_before = kmm_v4_survivor_usage();
    size_t slots_before = slab_allocated_slots();

    void** p = (void**)calloc(N, sizeof(void*));
    if (p == NULL) { TEST_FAIL("calloc 失败"); return; }
    for (int i = 0; i < N; i++) {
        p[i] = kmm_v4_alloc_global(32);
        if (p[i] == NULL) { TEST_FAIL("分配失败"); free(p); return; }
    }
    ASSERT_EQ(slab_allocated_slots() - slots_before, N, "已分配槽位数应等于分配数");
    ASSERT_EQ(kmm_v4_survivor_usage() - usage_before, (size_t)N * 32,
              "占用字节应等于 N×32");

    /* 容量不小于已分配 */
    ASSERT_TRUE(slab_total_slots() >= slab_allocated_slots(), "容量应不小于已分配");

    for (int i = 0; i < N; i++) kmm_v4_survivor_free(p[i]);
    kmm_v4_survivor_flush();
    ASSERT_EQ(slab_allocated_slots(), slots_before, "释放后槽位数应回到初始值");
    free(p);
    TEST_PASS();
}

/* ========== 7. 混合尺寸 churn ========== */

static void test_mixed_churn(void) {
    TEST_CASE("混合尺寸 churn：随机尺寸随机释放，计数归零");
    enum { N = 20000 };
    void** p = (void**)calloc(N, sizeof(void*));
    size_t* sz = (size_t*)calloc(N, sizeof(size_t));
    if (p == NULL || sz == NULL) { TEST_FAIL("calloc 失败"); free(p); free(sz); return; }

    unsigned seed = 12345u;
    int ok = 1;
    for (int i = 0; i < N; i++) {
        seed = seed * 1103515245u + 12345u;
        size_t s = 1 + (seed >> 16) % 8192;
        sz[i] = s;
        p[i] = kmm_v4_alloc_global(s);
        if (p[i] == NULL) { ok = 0; break; }
        memset(p[i], (int)(i & 0xFF), s);
    }
    ASSERT_TRUE(ok, "混合尺寸分配应全部成功");
    if (!ok) { free(p); free(sz); return; }

    /* 随机释放一半，再释放剩下的 */
    for (int i = 0; i < N; i++) {
        seed = seed * 1103515245u + 12345u;
        if ((seed >> 20) & 1) {
            if (p[i]) { kmm_v4_survivor_free(p[i]); p[i] = NULL; }
        }
    }
    for (int i = 0; i < N; i++) {
        if (p[i]) kmm_v4_survivor_free(p[i]);
    }
    kmm_v4_survivor_flush();
    ASSERT_EQ(slab_allocated_slots(), 0, "全部释放后已分配槽位数应归零");
    free(p);
    free(sz);
    TEST_PASS();
}

/* ========== 8. 并发压力 ========== */

typedef struct {
    int thread_id;
    int per_thread;
    size_t obj_size;
    int failed;
} stress_arg_t;

static void* stress_worker(void* raw) {
    stress_arg_t* a = (stress_arg_t*)raw;
    void** p = (void**)calloc((size_t)a->per_thread, sizeof(void*));
    if (p == NULL) { a->failed = 1; return NULL; }
    for (int i = 0; i < a->per_thread; i++) {
        p[i] = kmm_v4_alloc_global(a->obj_size);
        if (p[i] == NULL) { a->failed = 1; break; }
        memset(p[i], a->thread_id, a->obj_size);
    }
    for (int i = 0; i < a->per_thread; i++) {
        if (!p[i]) break;
        /* 内容校验：本线程写入的字节必须仍是本线程的标记 */
        unsigned char* q = (unsigned char*)p[i];
        for (size_t k = 0; k < a->obj_size; k++) {
            if (q[k] != (unsigned char)a->thread_id) { a->failed = 1; break; }
        }
        kmm_v4_survivor_free(p[i]);
    }
    free(p);
    /* 归还本线程延迟释放的槽位（垃圾箱是 TLS，只有本线程能归还） */
    kmm_v4_survivor_flush();
    return NULL;
}

static void test_concurrent_stress(void) {
    TEST_CASE("并发压力：多线程同档分配/释放，内容不串扰");
    enum { THREADS = 4, PER_THREAD = 20000 };
    pthread_t th[THREADS];
    stress_arg_t args[THREADS];
    int failed = 0;

    for (int i = 0; i < THREADS; i++) {
        args[i].thread_id = i + 1;
        args[i].per_thread = PER_THREAD;
        args[i].obj_size = 16;
        args[i].failed = 0;
        if (pthread_create(&th[i], NULL, stress_worker, &args[i]) != 0) {
            failed = 1;
            break;
        }
    }
    for (int i = 0; i < THREADS; i++) {
        pthread_join(th[i], NULL);
        if (args[i].failed) failed = 1;
    }
    ASSERT_FALSE(failed, "并发分配/释放不应失败或串扰");
    kmm_v4_survivor_flush();
    ASSERT_EQ(slab_allocated_slots(), 0, "并发释放后已分配槽位数应归零");
    TEST_PASS();
}

/* ========== 8.5 重复释放检测（security-review §2.5 / P3） ========== */

static void test_double_free_rejected(void) {
    TEST_CASE("重复释放：第二次 free 被拒绝，槽位不被重复归还");
    /* 调试期默认对重复释放 abort（fail-fast），本用例要断言"被拒绝"这条
     * 语义本身 → 临时关掉 abort，结束后恢复。 */
    int saved_abort = kmm_v4_double_free_abort;
    kmm_v4_double_free_abort = 0;
    size_t count_before = (size_t)g_kmm_v4_double_free_count;

    void* p = kmm_v4_alloc_global(64);
    ASSERT_TRUE(p != NULL, "分配应成功");
    if (p == NULL) { kmm_v4_double_free_abort = saved_abort; return; }
    memset(p, 0x5A, 64);

    ASSERT_TRUE(kmm_v4_survivor_free(p), "首次 free 应成功");
    ASSERT_FALSE(kmm_v4_survivor_free(p), "重复 free 必须被拒绝");
    ASSERT_EQ((size_t)g_kmm_v4_double_free_count, count_before + 1,
              "重复 free 应被计数一次");

    /* 被拒绝的重复 free 不得影响槽位状态：flush 后该槽位只归还一次，
     * 重新分配拿到的是干净的槽位（不是被"清零两次"的坏槽位）。 */
    kmm_v4_survivor_flush();
    void* q = kmm_v4_alloc_global(64);
    ASSERT_TRUE(q != NULL, "释放后应能重新分配");
    if (q) {
        memset(q, 0x33, 64);
        unsigned char* bytes = (unsigned char*)q;
        int clean = 1;
        for (int i = 0; i < 64; i++) {
            if (bytes[i] != 0x33) { clean = 0; break; }
        }
        ASSERT_TRUE(clean, "重新分配到的槽位内容应完全可控（未被旧对象残留污染）");
        ASSERT_TRUE(kmm_v4_survivor_free(q), "回收应成功");
    }
    kmm_v4_survivor_flush();

    /* 释放已归还槽位（陈旧指针）同样必须被拒绝 */
    void* r = kmm_v4_alloc_global(64);
    ASSERT_TRUE(r != NULL, "分配应成功");
    if (r) {
        ASSERT_TRUE(kmm_v4_survivor_free(r), "首次 free 应成功");
        kmm_v4_survivor_flush();               /* 槽位已归还 */
        ASSERT_FALSE(kmm_v4_survivor_free(r), "对已归还槽位的再次 free 必须被拒绝");
        ASSERT_EQ((size_t)g_kmm_v4_double_free_count, count_before + 2,
                  "陈旧 free 应再被计数一次");
    }
    kmm_v4_double_free_abort = saved_abort;
    TEST_PASS();
}

#if KMM_V4_DEBUG_MODE
/* ========== 8.6 kmm_v4_free（no-op）的重复释放检测（调试期） ========== */

static void test_kmm_v4_free_double(void) {
    TEST_CASE("kmm_v4_free（no-op）：调试期重复 free 被检出");
    /* no-op free 的检测只在调试期编译（发布期零成本）；断言"被检出"而不是
     * 被 abort → 临时关掉 abort。 */
    int saved_abort = kmm_v4_double_free_abort;
    kmm_v4_double_free_abort = 0;
    size_t count_before = (size_t)g_kmm_v4_double_free_count;
    void* p = kmm_v4_malloc(64);
    ASSERT_TRUE(p != NULL, "分配应成功");
    if (p) {
        kmm_v4_free(p);
        kmm_v4_free(p);                       /* 重复 free */
        ASSERT_EQ((size_t)g_kmm_v4_double_free_count, count_before + 1,
                  "重复 kmm_v4_free 应被检出并计数");
    }
    kmm_v4_double_free_abort = saved_abort;
    TEST_PASS();
}
#endif

/* ========== 9. 页式边界（>1MB） ========== */

static void test_paged_threshold(void) {
    TEST_CASE("页式阈值：>1MB 走页式分配并可释放");
    size_t big = 2 * 1024 * 1024;
    void* p = kmm_v4_alloc_global(big);
    ASSERT_TRUE(p != NULL, "2MB 分配应成功");
    if (p == NULL) return;
    memset(p, 0x11, big);
    ASSERT_TRUE(kmm_v4_survivor_free(p), "页式对象应可释放");
    kmm_v4_survivor_flush();
    TEST_PASS();
}

int main(void) {
    setvbuf(stdout, NULL, _IONBF, 0);
    setvbuf(stderr, NULL, _IONBF, 0);

    TEST_SECTION("精确档");
    test_exact_class_semantics();
    TEST_SECTION("桶增长");
    test_bucket_growth();
    test_no_internal_fragmentation();
    TEST_SECTION("边界");
    test_boundary_sizes();
    test_paged_threshold();
    TEST_SECTION("释放语义");
    test_release_semantics();
    TEST_SECTION("记账");
    test_accounting();
    TEST_SECTION("重复释放");
    test_double_free_rejected();
#if KMM_V4_DEBUG_MODE
    test_kmm_v4_free_double();
#endif
    TEST_SECTION("churn");
    test_mixed_churn();
    TEST_SECTION("并发");
    test_concurrent_stress();
    return test_report("kmm_slab_growth");
}
