/*
 * Kaula KMM V5 · 兼容层 API 测试（Phase 1）
 *
 * 覆盖：
 *   - kmm5_alloc / alloc_zero / alloc_scope 基础语义
 *   - kmm5_size_of：slab 精确档 / 页式请求大小 / 未知指针
 *   - kmm5_realloc：精确复制、扩容内容保留、未知大小拒绝
 *   - kmm5_release：精确释放与重复释放拒绝
 *   - kmm5_region：独立 bump 区域与批量回收
 *   - kmm5_stats / flush / scope
 */

#include "kaula_conc_test.h"

#ifndef KMM_THREAD_SAFETY_LEVEL
#define KMM_THREAD_SAFETY_LEVEL 1
#endif
#include "kmm_scoped_allocator_v4.h"
#include "kmm5.h"

/* ---------- alloc / zero / scope ---------- */

static void test_basic_alloc(void) {
    TEST_CASE("基础分配：HEAP / zero / scope");

    void* p = kmm5_alloc(64);
    ASSERT_TRUE(p != NULL, "kmm5_alloc(64) 失败");
    ASSERT_TRUE(((uintptr_t)p & 15u) == 0, "HEAP 指针应 16 对齐");

    unsigned char* z = (unsigned char*)kmm5_alloc_zero(128);
    ASSERT_TRUE(z != NULL, "kmm5_alloc_zero(128) 失败");
    int all_zero = 1;
    for (int i = 0; i < 128; i++) {
        if (z[i] != 0) { all_zero = 0; break; }
    }
    ASSERT_TRUE(all_zero, "alloc_zero 未清零");

    /* 填充后再释放，确认对象可写 */
    for (int i = 0; i < 128; i++) z[i] = (unsigned char)i;
    ASSERT_TRUE(kmm5_release(z), "kmm5_release(zero_buf) 应成功");

    kmm5_scope_enter();
    void* s = kmm5_alloc_scope(256);
    ASSERT_TRUE(s != NULL, "kmm5_alloc_scope(256) 失败");
    memset(s, 0xAB, 256);
    kmm5_scope_exit();

    TEST_PASS();
}

/* ---------- size_of / realloc / release ---------- */

static void test_size_of_and_realloc(void) {
    TEST_CASE("size_of / realloc：精确档与页式");

    /* 16B 精确档：size_of 应返回 16，realloc 扩容复制原 16 字节 */
    unsigned char* p = (unsigned char*)kmm5_alloc(16);
    ASSERT_TRUE(p != NULL, "alloc(16) 失败");
    ASSERT_TRUE(kmm5_size_of(p) == 16, "size_of(slab16) 应为 16");
    for (int i = 0; i < 16; i++) p[i] = (unsigned char)(0x40 + i);

    unsigned char* q = (unsigned char*)kmm5_realloc(p, 4096);
    ASSERT_TRUE(q != NULL, "realloc(16 -> 4096) 失败");
    int keep = 1;
    for (int i = 0; i < 16; i++) {
        if (q[i] != (unsigned char)(0x40 + i)) { keep = 0; break; }
    }
    ASSERT_TRUE(keep, "realloc 未保留原 16 字节内容");
    (void)kmm5_release(q);

    /* 页式对象：请求大小应精确记录 */
    size_t big = (size_t)1 << 20;
    unsigned char* big_p = (unsigned char*)kmm5_alloc(big);
    ASSERT_TRUE(big_p != NULL, "alloc(1MB) 失败");
    ASSERT_TRUE(kmm5_size_of(big_p) == big, "size_of(paged) 应等于请求大小");
    big_p[0] = 0x5A;
    unsigned char* big_q = (unsigned char*)kmm5_realloc(big_p, big * 2);
    ASSERT_TRUE(big_q != NULL, "realloc(1MB -> 2MB) 失败");
    ASSERT_TRUE(big_q[0] == 0x5A, "页式 realloc 未复制首字节");
    (void)kmm5_release(big_q);

    /* 未知大小指针：拒绝而非静默不复制 */
    kmm5_scope_enter();
    void* scope_p = kmm5_alloc_scope(32);
    ASSERT_TRUE(scope_p != NULL, "scope alloc 失败");
    ASSERT_TRUE(kmm5_size_of(scope_p) == 0, "scope 指针大小应未知（=0）");
    ASSERT_TRUE(kmm5_realloc(scope_p, 64) == NULL,
               "未知大小的 realloc 必须拒绝");
    kmm5_scope_exit();

    TEST_PASS();
}

/* ---------- release / double free 拒绝 ---------- */

static void test_release_semantics(void) {
    TEST_CASE("release：正常释放 + 重复释放被拒");

    void* p = kmm5_alloc(32);
    ASSERT_TRUE(p != NULL, "alloc(32) 失败");
    ASSERT_TRUE(kmm5_release(p), "首次 release 应成功");
    /* debug 构建默认 abort；本用例要断言"拒绝"语义本身 */
    int saved_abort = kmm_v4_double_free_abort;
    kmm_v4_double_free_abort = 0;
    ASSERT_TRUE(!kmm5_release(p), "重复 release 应被拒绝");
    kmm_v4_double_free_abort = saved_abort;

    /* 外部指针不属于 survivor 段 */
    void* ext = malloc(64);
    ASSERT_TRUE(ext != NULL, "malloc 失败");
    ASSERT_TRUE(!kmm5_release(ext), "外部指针 release 应返回 false");
    free(ext);

    TEST_PASS();
}

/* ---------- region ---------- */

static void test_region(void) {
    TEST_CASE("region：bump 分配与批量回收");

    kmm5_region_t* r = kmm5_region_new();
    ASSERT_TRUE(r != NULL, "region_new 失败");

    /* 大量小对象：bump 快路径 */
    enum { N = 1000 };
    void** ps = (void**)malloc(sizeof(void*) * N);
    ASSERT_TRUE(ps != NULL, "malloc(ps) 失败");
    int ok = 1;
    for (int i = 0; i < N; i++) {
        unsigned char* p = (unsigned char*)kmm5_alloc_in(24, r);
        if (p == NULL) { ok = 0; break; }
        p[0] = (unsigned char)i;
        p[23] = (unsigned char)(i >> 8);
        ps[i] = p;
    }
    ASSERT_TRUE(ok, "region 内 1000 次分配失败");
    ok = 1;
    for (int i = 0; i < N; i++) {
        unsigned char* p = (unsigned char*)ps[i];
        if (p[0] != (unsigned char)i || p[23] != (unsigned char)(i >> 8)) { ok = 0; break; }
    }
    ASSERT_TRUE(ok, "region 对象内容串扰");
    ASSERT_TRUE(kmm5_region_usage(r) >= (size_t)N * 24, "region 用量应覆盖分配量");

    /* 大对象跨 chunk */
    void* big = kmm5_alloc_in(256 * 1024, r);
    ASSERT_TRUE(big != NULL, "region 大对象分配失败");

    kmm5_region_free(r);
    free(ps);
    TEST_PASS();
}

/* ---------- stats / flush ---------- */

static void test_stats(void) {
    TEST_CASE("stats：口径自洽（usage <= capacity）");

    void* p = kmm5_alloc(1024);
    ASSERT_TRUE(p != NULL, "alloc(1024) 失败");

    kmm5_stats_t st;
    kmm5_stats(&st);
    ASSERT_TRUE(st.capacity > 0, "capacity 应大于 0");
    ASSERT_TRUE(st.usage <= st.capacity, "usage 不应超过 capacity");
    ASSERT_TRUE(st.usage > 0, "分配 1024 后 usage 应大于 0");

    kmm5_flush();
    (void)kmm5_release(p);

    /* reset 后 usage 应回落（survivor 清空） */
    kmm5_reset();
    kmm5_stats(&st);
    ASSERT_TRUE(st.usage == 0, "reset 后 usage 应为 0");

    TEST_PASS();
}

/* ---------- OOM handler 注册（不实际触发 OOM） ---------- */

static int g_oom_calls = 0;
static void test_oom_handler(size_t size) {
    (void)size;
    g_oom_calls++;
}

static void test_oom_register(void) {
    TEST_CASE("oom handler：可注册且不影响正常分配");

    kmm5_set_oom_handler(test_oom_handler);
    void* p = kmm5_alloc(16);
    ASSERT_TRUE(p != NULL, "注册 handler 后分配失败");
    ASSERT_TRUE(g_oom_calls == 0, "正常分配不应触发 OOM");
    kmm5_set_oom_handler(NULL); /* 恢复默认 */
    (void)kmm5_release(p);

    TEST_PASS();
}

int main(void) {
    test_basic_alloc();
    test_size_of_and_realloc();
    test_release_semantics();
    test_region();
    test_stats();
    test_oom_register();

    printf("kmm5_api: pass=%d fail=%d\n", g_test_pass, g_test_fail);
    return g_test_fail == 0 ? 0 : 1;
}
