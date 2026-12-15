/*
 * Kaula KMM V5 · typed handle 实验分支测试
 *
 * 覆盖：
 *   - kmm5_halloc / handle_deref / handle_release 基础语义
 *   - 陈旧句柄拒绝：释放后 deref 返回 NULL（UAF 在 deref 层被拦截）
 *   - 重复释放拒绝、generation 隔离（同下标不复用）
 *   - 野句柄 / NULL 句柄防御
 *   - 4 线程并发分配 + 全量释放（句柄表一致性）
 *
 * 编译：需 -DKMM5_TYPED_HANDLE
 */

#include "kaula_conc_test.h"

#ifndef KMM_THREAD_SAFETY_LEVEL
#define KMM_THREAD_SAFETY_LEVEL 1
#endif
#ifndef KMM5_TYPED_HANDLE
#define KMM5_TYPED_HANDLE
#endif
#include "kmm_scoped_allocator_v4.h"
#include "kmm5.h"
#include <pthread.h>

/* ---------- 基础语义 ---------- */

static void test_basic(void) {
    TEST_CASE("halloc / deref / release 基础语义");

    kmm5_handle_t h = kmm5_halloc(128);
    ASSERT_TRUE(h != KMM5_HANDLE_NULL, "halloc(128) 失败");
    ASSERT_TRUE(kmm5_handle_count() == 1, "存活句柄数应为 1");

    void* p = kmm5_handle_deref(h);
    ASSERT_TRUE(p != NULL, "deref 应返回指针");
    memset(p, 0xAB, 128);
    ASSERT_TRUE(kmm5_handle_size(h) == 128, "handle_size 应为 128");

    ASSERT_TRUE(kmm5_handle_release(h), "首次 release 应成功");
    ASSERT_TRUE(kmm5_handle_count() == 0, "释放后存活句柄数应为 0");
    ASSERT_TRUE(kmm5_handle_deref(h) == NULL, "释放后 deref 必须返回 NULL（UAF 拒绝）");
    ASSERT_TRUE(!kmm5_handle_release(h), "重复 release 必须被拒绝");

    TEST_PASS();
}

/* ---------- 陈旧句柄 / generation 隔离 ---------- */

static void test_stale_handle(void) {
    TEST_CASE("陈旧句柄拒绝与 generation 隔离");

    kmm5_handle_t ha = kmm5_halloc(64);
    ASSERT_TRUE(kmm5_handle_deref(ha) != NULL, "A deref 失败");
    ASSERT_TRUE(kmm5_handle_release(ha), "A release 失败");

    /* 下标向前推进，不复用：B 的句柄必然不同于 A */
    kmm5_handle_t hb = kmm5_halloc(64);
    ASSERT_TRUE(hb != ha, "新句柄必须不同于旧句柄");
    void* pb = kmm5_handle_deref(hb);
    ASSERT_TRUE(pb != NULL, "B deref 失败");
    ASSERT_TRUE(kmm5_handle_deref(ha) == NULL, "A 的陈旧句柄必须被拒绝");

    /* 写 B 的内存不影响 A 的句柄语义 */
    memset(pb, 0xCD, 64);
    ASSERT_TRUE(kmm5_handle_deref(ha) == NULL, "B 写入后 A 句柄仍失效");
    ASSERT_TRUE(kmm5_handle_release(hb), "B release 失败");
    ASSERT_TRUE(!kmm5_handle_release(ha), "A 陈旧句柄 release 必须被拒绝");

    TEST_PASS();
}

/* ---------- 非法句柄防御 ---------- */

static void test_invalid_handles(void) {
    TEST_CASE("NULL / 野句柄 / size=0 防御");

    ASSERT_TRUE(kmm5_handle_deref(KMM5_HANDLE_NULL) == NULL, "NULL 句柄 deref 应返回 NULL");
    ASSERT_TRUE(!kmm5_handle_release(KMM5_HANDLE_NULL), "NULL 句柄 release 应失败");
    ASSERT_TRUE(kmm5_handle_deref((kmm5_handle_t)0xDEADBEEF) == NULL, "野句柄 deref 应返回 NULL");
    ASSERT_TRUE(kmm5_halloc(0) == KMM5_HANDLE_NULL, "size=0 应返回 NULL 句柄");

    TEST_PASS();
}

/* ---------- 并发一致性 ---------- */

enum { THR = 4, PER = 5000 };
static kmm5_handle_t g_handles[THR * PER];
static int g_freed[THR * PER];

static void* worker(void* arg) {
    long id = (long)arg;
    for (int i = 0; i < PER; i++) {
        kmm5_handle_t h = kmm5_halloc((size_t)(16 + (id * PER + i) % 256));
        if (h == KMM5_HANDLE_NULL) return (void*)1;
        g_handles[id * PER + i] = h;
        void* p = kmm5_handle_deref(h);
        if (p == NULL) return (void*)2;
        memset(p, (int)(id & 0xff), 16);
    }
    return NULL;
}

static void* freer(void* arg) {
    (void)arg;
    for (int i = 0; i < THR * PER; i++) {
        if (g_handles[i] == KMM5_HANDLE_NULL || g_freed[i]) continue;
        if (kmm5_handle_release(g_handles[i])) {
            g_freed[i] = 1;
        }
        /* 释放失败（被别的线程先释放）也合法——句柄语义保证只成功一次 */
    }
    return NULL;
}

static void test_concurrent(void) {
    TEST_CASE("4 线程并发分配 + 全量释放一致性");

    pthread_t th[THR], ft;
    memset(g_freed, 0, sizeof(g_freed));
    for (long i = 0; i < THR; i++) pthread_create(&th[i], NULL, worker, (void*)i);
    for (int i = 0; i < THR; i++) pthread_join(th[i], NULL);
    ASSERT_TRUE((size_t)THR * PER == kmm5_handle_count(), "并发分配后存活数不符");

    pthread_create(&ft, NULL, freer, NULL);
    pthread_join(ft, NULL);
    ASSERT_TRUE(kmm5_handle_count() == 0, "全部释放后存活数应为 0");

    TEST_PASS();
}

int main(void) {
    test_basic();
    test_stale_handle();
    test_invalid_handles();
    test_concurrent();

    printf("kmm5_handle: pass=%d fail=%d\n", g_test_pass, g_test_fail);
    return g_test_fail == 0 ? 0 : 1;
}
