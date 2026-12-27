/*
 * KMM V5 内存占用对比基准（V4 heap / V5 heap / V5 region / scope bump）
 *
 * 口径：每场景独立 fork 进程，RSS 取 /proc/self/statm 常驻页。
 * 负载：2×10^5 个 128B 对象，payload 全部写满（memset），20 轮 churn。
 *
 * 用法：
 *   gcc -O2 -DKMM_THREAD_SAFETY_LEVEL=1 -Isrc -Itest/concurrency \
 *       -o /tmp/mem_bench_kmm5 \
 *       test/bench/kmm5/memory_usage.c src/kmm5.c src/kmm_scoped_allocator_v4.c -lpthread
 *   /tmp/mem_bench_kmm5
 */
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include <sys/wait.h>
#include "kmm5.h"
#include "kmm_scoped_allocator_v4.h"

static size_t rss_kb(void) {
    FILE *f = fopen("/proc/self/statm", "r");
    long t, r;
    if (fscanf(f, "%ld %ld", &t, &r) != 2) { fclose(f); return 0; }
    fclose(f);
    return (size_t)r * 4; /* 4KB 页 */
}

#define N      200000
#define ITER   20
#define OBJ    128

static volatile int sink = 0;

static void run(int id) {
    size_t s0 = rss_kb();
    switch (id) {
    case 1: { /* V4 纯路径：live 开销 + 全释放残留 */
        void **arr = malloc(N * sizeof(void *));
        for (int i = 0; i < N; i++) { arr[i] = kmm_v4_alloc_global(OBJ); memset(arr[i], 1, OBJ); }
        size_t live = rss_kb();
        for (int i = 0; i < N; i++) sink += kmm_v4_survivor_free(arr[i]);
        free(arr);
        printf("1 V4 heap live(写满)      : +%.1f MB (开销 x%.2f)；全释放后残留 +%.1f MB\n",
               (live - s0) / 1024.0, (live - s0) / (N * OBJ / 1024.0), (rss_kb() - s0) / 1024.0);
        break;
    }
    case 2: { /* V5 入口同口径（同一后端，应与 V4 一致） */
        void **arr = malloc(N * sizeof(void *));
        for (int i = 0; i < N; i++) { arr[i] = kmm5_alloc(OBJ); memset(arr[i], 1, OBJ); }
        size_t live = rss_kb();
        for (int i = 0; i < N; i++) sink += kmm5_release(arr[i]);
        free(arr);
        printf("2 V5 heap live(同口径)    : +%.1f MB (开销 x%.2f)；全释放后残留 +%.1f MB\n",
               (live - s0) / 1024.0, (live - s0) / (N * OBJ / 1024.0), (rss_kb() - s0) / 1024.0);
        break;
    }
    case 3: { /* 20 轮写满 churn：增长趋势 */
        size_t peak = s0;
        for (int it = 0; it < ITER; it++) {
            void **arr = malloc(N * sizeof(void *));
            for (int i = 0; i < N; i++) { arr[i] = kmm5_alloc(OBJ); memset(arr[i], (int)(it & 0xff), OBJ); }
            for (int i = 0; i < N; i++) sink += kmm5_release(arr[i]);
            free(arr);
            size_t r = rss_kb(); if (r > peak) peak = r;
        }
        printf("3 heap churn 20 轮写满    : peak=+%.1f MB end=+%.1f MB（应稳定）\n",
               (peak - s0) / 1024.0, (rss_kb() - s0) / 1024.0);
        break;
    }
    case 4: { /* V5 region 批量回收：在途峰值 + 残留 */
        size_t peak = s0, inflight = 0;
        for (int it = 0; it < ITER; it++) {
            kmm5_region_t *rg = kmm5_region_new();
            for (int i = 0; i < N; i++) {
                void *p = kmm5_alloc_in(OBJ, rg);
                if (p) memset(p, (int)(it & 0xff), OBJ);
            }
            size_t r = rss_kb(); if (r - s0 > inflight) inflight = r - s0;
            kmm5_region_free(rg);
            r = rss_kb(); if (r > peak) peak = r;
        }
        printf("4 region 20 轮写满        : 在途峰值=+%.1f MB (开销 x%.2f)；残留 +%.1f MB\n",
               inflight / 1024.0, inflight / (N * OBJ / 1024.0), (rss_kb() - s0) / 1024.0);
        break;
    }
    case 5: { /* scope bump 回卷：峰值即单轮 live */
        size_t peak = s0;
        for (int it = 0; it < ITER; it++) {
            kmm5_scope_enter();
            for (int i = 0; i < N; i++) {
                void *p = kmm5_alloc_scope(OBJ);
                if (p) memset(p, (int)(it & 0xff), OBJ);
                sink++;
            }
            kmm5_scope_exit();
            size_t r = rss_kb(); if (r > peak) peak = r;
        }
        printf("5 scope bump 20 轮写满    : peak=+%.1f MB (开销 x%.2f)\n",
               (peak - s0) / 1024.0, (peak - s0) / (N * OBJ / 1024.0));
        break;
    }
    }
    fflush(stdout);
}

int main(void) {
    printf("=== KMM 内存占用对比（N=%d x %dB 写满 x %d 轮，每场景独立进程）===\n\n", N, OBJ, ITER);
    for (int id = 1; id <= 5; id++) {
        pid_t pid = fork();
        if (pid == 0) { run(id); _exit(0); }
        int st; waitpid(pid, &st, 0);
    }
    return 0;
}
