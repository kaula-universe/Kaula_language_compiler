// kaula_runtime.h - Minimal stubs for Kaula runtime features
//
// 托管模式与裸机模式共用：代码生成器在启用溢出检查（debug）时会对整数运算
// 产出 kaula_add_i64 / kaula_sub_i64 / ... 调用，声明必须对两种环境都可用。
// 因此本头文件不直接依赖 <stdio.h>/<stdlib.h>：裸机（-ffreestanding -nostdlib）
// 下没有 libc，fprintf/abort 不可用，改为调用弱钩子 kaula_fatal 并停机。
#ifndef KAULA_RUNTIME_H
#define KAULA_RUNTIME_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

// ===== 致命错误上报 =====
// 托管模式: 先 fflush(stdout) 保住已缓冲的标准输出，再 fprintf(stderr) + abort()。
//   程序在管道/重定向下 stdout 是全缓冲的，abort() 不保证刷新 stdio 缓冲；
//   若不在报错前显式 flush，FATAL 之前 print 出的内容会静默丢失（如 R16 运行期 FATAL）。
// 裸机模式: 调用弱钩子 kaula_fatal（用户可覆写为串口/LED 指示），随后 __builtin_trap 停机。
#if defined(KAULA_FREESTANDING) || defined(KAULA_NO_LIBC)
extern void kaula_fatal(const char* msg) __attribute__((weak));
static inline void kaula_report_fatal(const char* op) {
    if (kaula_fatal) kaula_fatal(op);
    __builtin_trap();
}
#else
#include <stdio.h>
#include <stdlib.h>
static inline void kaula_report_fatal(const char* op) {
    fflush(stdout);
    fprintf(stderr, "KAULA FATAL: %s\n", op);
    abort();
}
#endif

// ===== assert() 内建失败上报 =====
//
// 之前直接生成 `fprintf(stderr, ...); exit(1);` —— 裸机下 fprintf/exit 都不存在，
// 生成的 C 直接编译失败（"call to undeclared function 'exit'"）。统一走本函数：
// 托管模式 = 先 fflush(stdout) 再打印断言文本 + exit(1)；裸机模式 = 弱钩子 kaula_fatal + trap。
#if defined(KAULA_FREESTANDING) || defined(KAULA_NO_LIBC)
__attribute__((noreturn))
static inline void kaula_assert_failed(const char* expr, const char* file, int line) {
    (void)expr; (void)file; (void)line;
    if (kaula_fatal) kaula_fatal("assertion failed");
    __builtin_trap();
}
#else
__attribute__((noreturn))
static inline void kaula_assert_failed(const char* expr, const char* file, int line) {
    fflush(stdout);
    fprintf(stderr, "assertion failed: (%s) at %s:%d\n", expr, file, line);
    exit(1);
}
#endif

// ===== 整数溢出检查（debug 模式默认启用，零开销 __builtin_*_overflow） =====
// 使用 GCC/Clang 内置溢出检查函数，编译期优化为条件标志位检查，零运行时开销。

static inline int64_t kaula_add_i64(int64_t a, int64_t b) {
    int64_t result;
    if (__builtin_add_overflow(a, b, &result)) {
        kaula_report_fatal("integer overflow in addition");
    }
    return result;
}

static inline int64_t kaula_sub_i64(int64_t a, int64_t b) {
    int64_t result;
    if (__builtin_sub_overflow(a, b, &result)) {
        kaula_report_fatal("integer overflow in subtraction");
    }
    return result;
}

static inline int64_t kaula_mul_i64(int64_t a, int64_t b) {
    int64_t result;
    if (__builtin_mul_overflow(a, b, &result)) {
        kaula_report_fatal("integer overflow in multiplication");
    }
    return result;
}

// ===== 有界指针（Extent-Tracked Raw Pointers）运行期护栏 =====
//
// 设计：指针保持裸形态（零 ABI 变化、零内存开销），边界信息来自
// **分配器契约本身**——kmm_v4_alloc(size) 的 size 是调用的必要参数，
// 编译器在分配点捕获字节数、换算为元素容量（extent），在使用点
// p[i] 处发射 kaula_bounds_idx 护栏。
//
// 分层：
//   - 编译期：常量索引 × 常量容量 → 直接编译错误（sema，--release 也生效）；
//     编译期可证明安全的访问不发射任何运行期检查；
//   - debug 运行期：不可证明的访问走本护栏，越界即 FATAL；
//   - --release：不发射运行期护栏（与溢出检查同一开关），编译期保证仍在。
//
// 负索引：Kaula 下标为 i64，(size_t) 转换后负值变巨大，被同一比较捕获。
#if defined(KAULA_FREESTANDING) || defined(KAULA_NO_LIBC)
__attribute__((noreturn))
static inline void kaula_bounds_fail(uint64_t idx, uint64_t extent) {
    (void)idx; (void)extent;
    if (kaula_fatal) kaula_fatal("pointer index out of bounds");
    __builtin_trap();
}
#else
__attribute__((noreturn))
static inline void kaula_bounds_fail(uint64_t idx, uint64_t extent) {
    fflush(stdout);
    fprintf(stderr, "KAULA FATAL: pointer index out of bounds: idx=%llu extent=%llu\n",
            (unsigned long long)idx, (unsigned long long)extent);
    abort();
}
#endif

// kaula_bounds_idx 返回已验证的下标。用法（读/写同形，保持左值合法性）：
//     p[kaula_bounds_idx((size_t)(i), (size_t)(EXTENT))]
static inline size_t kaula_bounds_idx(uint64_t idx, uint64_t extent) {
    if (idx >= extent) {
        kaula_bounds_fail(idx, extent);
    }
    return (size_t)idx;
}

// kaula_bounds_ptr_idx 有界指针 + UAF 存活探针（item4，debug）。
// probe_alive=1 时先验证 base 所在幸存段槽位仍然活跃，已释放即 FATAL
// （use-after-free 检测）；随后同 kaula_bounds_idx 做边界验证。
// 探针的存活判定由分配器的 kmm_v4_survivor_debug_is_live 提供（位图 +
// 垃圾箱双查）；非幸存段指针（TLAB/libc/extern）返回 -1，视同存活放行。
// 读写同构：下标表达式仍是合法左值。
static inline size_t kaula_bounds_ptr_idx(const void* base, uint64_t idx, uint64_t extent, int probe_alive) {
    if (probe_alive) {
        extern int kmm_v4_survivor_debug_is_live(void* ptr);
        if (kmm_v4_survivor_debug_is_live((void*)base) == 0) {
#if defined(KAULA_FREESTANDING) || defined(KAULA_NO_LIBC)
            if (kaula_fatal) kaula_fatal("use after free");
            __builtin_trap();
#else
            fflush(stdout);
            fprintf(stderr, "KAULA FATAL: use after free: pointer to freed survivor slot (idx=%llu extent=%llu)\n",
                    (unsigned long long)idx, (unsigned long long)extent);
            abort();
#endif
        }
    }
    if (idx >= extent) {
        kaula_bounds_fail(idx, extent);
    }
    return (size_t)idx;
}

// ===== 窄类型截断检查（debug 模式默认启用；与溢出检查同一开关） =====
//
// security-review-2026-10.md 在案缺口：u8 x=200; x=x+x 先算 i64 再截断存回，
// 截断处无检查（静默数据损坏）。本组助手在**赋值落窄类型变量**处验证
// 64 位值是否落在目标类型值域内，越界即 FATAL。调用点由代码生成器在
// debug 模式下发射；显式 as<T>() 强转（用户自担截断意图）不发射。
//
// 语义注意：检查的是「本次赋值是否发生截断」，不改变 C 的既有截断行为——
// --release 下完全不发射，依赖截断的合法代码零影响。

__attribute__((noreturn))
static inline void kaula_trunc_fail(int64_t v, const char* tgt) {
#if defined(KAULA_FREESTANDING) || defined(KAULA_NO_LIBC)
    (void)v; (void)tgt;
    if (kaula_fatal) kaula_fatal("integer truncation");
    __builtin_trap();
#else
    fflush(stdout);
    fprintf(stderr, "KAULA FATAL: integer truncation: value %lld out of range for %s\n",
            (long long)v, tgt);
    abort();
#endif
}

static inline int64_t kaula_trunc_chk_i8(int64_t v) {
    if (v < -128 || v > 127) kaula_trunc_fail(v, "i8");
    return v;
}
static inline int64_t kaula_trunc_chk_i16(int64_t v) {
    if (v < -32768 || v > 32767) kaula_trunc_fail(v, "i16");
    return v;
}
static inline int64_t kaula_trunc_chk_i32(int64_t v) {
    if (v < -2147483648LL || v > 2147483647LL) kaula_trunc_fail(v, "i32");
    return v;
}
static inline int64_t kaula_trunc_chk_u8(uint64_t v) {
    if (v > 255) kaula_trunc_fail((int64_t)v, "u8");
    return (int64_t)v;
}
static inline int64_t kaula_trunc_chk_u16(uint64_t v) {
    if (v > 65535) kaula_trunc_fail((int64_t)v, "u16");
    return (int64_t)v;
}
static inline int64_t kaula_trunc_chk_u32(uint64_t v) {
    if (v > 4294967295ULL) kaula_trunc_fail((int64_t)v, "u32");
    return (int64_t)v;
}

static inline uint64_t kaula_add_u64(uint64_t a, uint64_t b) {
    uint64_t result;
    if (__builtin_add_overflow(a, b, &result)) {
        kaula_report_fatal("unsigned integer overflow in addition");
    }
    return result;
}

static inline uint64_t kaula_sub_u64(uint64_t a, uint64_t b) {
    uint64_t result;
    if (__builtin_sub_overflow(a, b, &result)) {
        kaula_report_fatal("unsigned integer overflow in subtraction");
    }
    return result;
}

static inline uint64_t kaula_mul_u64(uint64_t a, uint64_t b) {
    uint64_t result;
    if (__builtin_mul_overflow(a, b, &result)) {
        kaula_report_fatal("unsigned integer overflow in multiplication");
    }
    return result;
}

#ifdef __cplusplus
}
#endif

#endif
