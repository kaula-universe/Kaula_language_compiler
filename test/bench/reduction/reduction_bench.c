/*
 * reduction 归约 · 计算/内存混合负载基准（C 单线程边）
 *
 * 与 Kaula 边逐位同事务、同内核、同轮次；不使用线程/任务，单线程归约。
 *
 * 用法：reduction_bench_c <mode> <N> <rounds> <steps> [chunk]
 *   mode: 0 compute / 1 memory / 2 mixed / 3 alloc / 4 churn / 5 nodes
 *
 * 输出（与 Kaula 边同键）：
 *   REF checksum=<i64>
 *   RESULT lang=c mode=<m> round=<r> ns=<n> work=<n> checksum=<i64> errors=<n>
 */
#define _POSIX_C_SOURCE 200809L
#include <inttypes.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <time.h>

#define P 1000000007LL
#define DEFAULT_CHUNK 8192

/* 与 Kaula 边的字面量口径对齐：Kaula 模板里 STEPS 是编译期常量，
   内层 mix 循环会被展开；C 若从 argv 读运行期值，循环不展开，compute
   模式会凭空慢一倍。构建时用 -DBENCH_STEPS=<n> 固定，0 表示仍走运行期。 */
#ifndef BENCH_STEPS
#define BENCH_STEPS 0
#endif

static int64_t mix64(int64_t x) {
    int64_t y = x % 1048576;
    y = (y * 1103515245 + 12345) % 2147483647;
    return y % 4096;
}

static int64_t mix_steps(int64_t seed, int64_t steps) {
    int64_t x = seed;
    const int64_t n = (BENCH_STEPS > 0) ? (int64_t)BENCH_STEPS : steps;
    for (int64_t s = 0; s < n; s++) {
        x = (x % 1048576 * 1103515245 + 12345) % 2147483647;
    }
    return x % 4096;
}

static int64_t kernel_compute(int64_t n, int64_t steps) {
    int64_t acc = 0;
    for (int64_t i = 0; i < n; i++) {
        acc = (acc + mix_steps(i, steps)) % P;
    }
    return acc;
}

static int64_t kernel_memory(const int64_t* arr, int64_t n) {
    int64_t acc = 0;
    for (int64_t i = 0; i < n; i++) {
        acc = (acc + arr[i]) % P;
    }
    return acc;
}

static int64_t kernel_mixed(const int64_t* arr, int64_t n, int64_t steps) {
    int64_t acc = 0;
    for (int64_t i = 0; i < n; i++) {
        int64_t x = mix_steps(arr[i], steps);
        acc = (acc + x) % P;
    }
    return acc;
}

static int64_t kernel_alloc(int64_t n, int64_t chunk) {
    int64_t acc = 0;
    for (int64_t off = 0; off < n; ) {
        int64_t m = chunk;
        if (n - off < m) m = n - off;
        int64_t* buf = (int64_t*)malloc((size_t)m * sizeof(int64_t));
        if (buf == NULL) {
            fprintf(stdout, "BENCH_ERROR malloc failed\n");
            exit(2);
        }
        for (int64_t k = 0; k < m; k++) {
            buf[k] = mix64(off + k);
        }
        for (int64_t k = 0; k < m; k++) {
            acc = (acc + buf[k]) % P;
        }
        free(buf);
        off += m;
    }
    return acc;
}

/* ---------- 动态负载（mode 4 churn / mode 5 nodes） ---------- */

typedef struct DNodeC {
    int64_t value;
    struct DNodeC* next;
} DNodeC;

static int64_t kernel_nodes(int64_t n) {
    DNodeC* head = NULL;
    for (int64_t i = 0; i < n; i++) {
        DNodeC* nd = (DNodeC*)malloc(sizeof(DNodeC));
        if (nd == NULL) { fprintf(stdout, "BENCH_ERROR malloc failed\n"); exit(2); }
        nd->value = mix64(i) % 1024;
        nd->next = head;
        head = nd;
    }
    int64_t acc = 0;
    for (DNodeC* cur = head; cur != NULL; cur = cur->next) {
        acc = (acc + cur->value) % P;
    }
    DNodeC* cur = head;
    while (cur != NULL) {
        DNodeC* nx = cur->next;
        free(cur);
        cur = nx;
    }
    return acc;
}

static int64_t kernel_churn(int64_t n) {
    int64_t acc = 0;
    for (int64_t i = 0; i < n; i++) {
        int64_t sz = (2 + i % 7) * 1024;
        int64_t* p = (int64_t*)malloc((size_t)sz);
        if (p == NULL) { fprintf(stdout, "BENCH_ERROR malloc failed\n"); exit(2); }
        int64_t words = sz / 8;
        p[0] = mix64(i);
        p[words - 1] = mix64(i + 1);
        acc = (acc + p[0] + p[words - 1]) % P;
        free(p);
    }
    return acc;
}

static int64_t run_kernel(int mode, const int64_t* arr, int64_t n, int64_t steps, int64_t chunk) {
    switch (mode) {
        case 0: return kernel_compute(n, steps);
        case 1: return kernel_memory(arr, n);
        case 2: return kernel_mixed(arr, n, steps);
        case 4: return kernel_churn(n);
        case 5: return kernel_nodes(n);
        default: return kernel_alloc(n, chunk);
    }
}

static int64_t now_ns(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (int64_t)ts.tv_sec * 1000000000LL + ts.tv_nsec;
}

int main(int argc, char** argv) {
    if (argc < 5) {
        fprintf(stdout, "BENCH_ERROR usage: %s mode N rounds steps [chunk]\n", argv[0]);
        return 2;
    }
    int mode = atoi(argv[1]);
    int64_t n = strtoll(argv[2], NULL, 10);
    int64_t rounds = strtoll(argv[3], NULL, 10);
    int64_t steps = strtoll(argv[4], NULL, 10);
    int64_t chunk = (argc > 5) ? strtoll(argv[5], NULL, 10) : DEFAULT_CHUNK;

    if (mode < 0 || mode > 5 || n <= 0 || rounds <= 0 || steps < 0 || chunk <= 0) {
        fprintf(stdout, "BENCH_ERROR bad args\n");
        return 2;
    }

    int64_t* arr = (int64_t*)malloc((size_t)n * sizeof(int64_t));
    if (arr == NULL) {
        fprintf(stdout, "BENCH_ERROR array alloc failed\n");
        return 2;
    }
    if (mode != 0) {
        for (int64_t i = 0; i < n; i++) arr[i] = mix64(i);
    }

    int64_t expect = run_kernel(mode, arr, n, steps, chunk);
    fprintf(stdout, "REF checksum=%" PRId64 "\n", expect);

    int64_t errors = 0;
    for (int64_t round = 0; round <= rounds; round++) {
        int64_t t0 = (round > 0) ? now_ns() : 0;
        int64_t checksum = run_kernel(mode, arr, n, steps, chunk);
        int64_t elapsed = (round > 0) ? now_ns() - t0 : 0;
        if (round == 0) {
            if (checksum != expect) {
                fprintf(stdout, "BENCH_ERROR warmup mismatch mode=%d got=%" PRId64 "\n", mode, checksum);
                return 2;
            }
            continue;
        }
        if (checksum != expect) {
            errors++;
            fprintf(stdout, "BENCH_ERROR checksum mismatch mode=%d round=%" PRId64 " got=%" PRId64 " expect=%" PRId64 "\n",
                    mode, round, checksum, expect);
        }
        fprintf(stdout, "RESULT lang=c mode=%d round=%" PRId64 " ns=%" PRId64 " work=%" PRId64 " checksum=%" PRId64 " errors=%" PRId64 "\n",
                mode, round, elapsed, n, checksum, errors);
    }
    free(arr);
    return errors == 0 ? 0 : 1;
}
