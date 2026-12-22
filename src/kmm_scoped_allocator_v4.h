#ifndef KMM_SCOPED_ALLOCATOR_V4_H
#define KMM_SCOPED_ALLOCATOR_V4_H

#include <stdint.h>
#include <stddef.h>
#include <stdbool.h>

// SIZE_MAX 兜底：freestanding 或旧标准下可能未定义
#ifndef SIZE_MAX
#define SIZE_MAX ((size_t)-1)
#endif

#ifndef KAULA_FREESTANDING
#include <string.h>
#include <stdlib.h>
#else
// freestanding/bare-metal：libc 头不存在，声明 kaula_freestanding_runtime.c 提供的函数
void* memset(void* s, int c, size_t n);
void* memcpy(void* dst, const void* src, size_t n);
void* memmove(void* dst, const void* src, size_t n);
int   memcmp(const void* a, const void* b, size_t n);
size_t strlen(const char* s);
#endif

// 诊断输出宏（而不是 `#define fprintf(...) (0)` 那种毒化标准符号的写法）。
//
// 本头文件会被代码生成器无条件包含在所有 TU 的最前面，用户代码随后 include 的
// 头（std/io/io.h → <stdio.h>）里的 `fprintf(` 声明会被宏吃掉，展开成 `(0)` 后
// UCRT 头直接语法报错 "expected identifier or '('" —— 报错位置落在 Windows SDK
// 里，与真正的原因隔了十万八千里。
//
// freestanding 无 stderr：诊断降级为空操作（常量表达式，编译器整段消掉）。
#if defined(KAULA_FREESTANDING) || defined(KAULA_NO_LIBC)
#define KMM_V4_DIAGF(...) ((void)0)
#else
#define KMM_V4_DIAGF(...) fprintf(stderr, __VA_ARGS__)
#endif

#ifndef KAULA_FREESTANDING
// hosted 模式下包含 stdio.h（用于 debug 输出）
#include <stdio.h>
#endif

#ifdef __cplusplus
// C++ 没有 C11 的 _Static_assert 关键字，统一映射为 static_assert
#define _Static_assert(cond, msg) static_assert(cond, msg)
extern "C" {
#endif

// ==================== 辅助宏（必须在配置信息输出之前定义） ====================
#define KMM_V4_STRINGIFY_IMPL(x) #x
#define KMM_V4_STRINGIFY(x) KMM_V4_STRINGIFY_IMPL(x)

// ==================== 第 1 层：编译器特性检测 ====================

// GCC/Clang 检测
#if defined(__GNUC__) || defined(__clang__)
    #define KMM_V4_GCC_LIKE 1
    #define KMM_V4_HAS_BUILTIN(x) __builtin_expect(x, 1)
#else
    #define KMM_V4_GCC_LIKE 0
    #define KMM_V4_HAS_BUILTIN(x) (x)
#endif

// Clang 特定特性
#ifdef __clang__
    #define KMM_V4_COMPILER_CLANG 1
    #define KMM_V4_COMPILER_VERSION (__clang_major__ * 10000 + __clang_minor__ * 100 + __clang_patchlevel__)
    #define KMM_V4_COMPILER_NAME "Clang"
#else
    #define KMM_V4_COMPILER_CLANG 0
#endif

// GCC 特定特性
#if defined(__GNUC__) && !defined(__clang__)
    #define KMM_V4_COMPILER_GCC 1
    #ifndef KMM_V4_COMPILER_VERSION
        #define KMM_V4_COMPILER_VERSION (__GNUC__ * 10000 + __GNUC_MINOR__ * 100 + __GNUC_PATCHLEVEL__)
    #endif
    #ifndef KMM_V4_COMPILER_NAME
        #define KMM_V4_COMPILER_NAME "GCC"
    #endif
#else
    #define KMM_V4_COMPILER_GCC 0
#endif

// MSVC 检测
#ifdef _MSC_VER
    #define KMM_V4_COMPILER_MSVC 1
    #ifndef KMM_V4_COMPILER_VERSION
        #define KMM_V4_COMPILER_VERSION _MSC_VER
    #endif
    #ifndef KMM_V4_COMPILER_NAME
        #define KMM_V4_COMPILER_NAME "MSVC"
    #endif
#else
    #define KMM_V4_COMPILER_MSVC 0
#endif

// 默认编译器名称
#ifndef KMM_V4_COMPILER_NAME
    #define KMM_V4_COMPILER_NAME "Unknown"
#endif

// C11 原子操作支持检测
#ifndef KMM_V4_HAS_C11_ATOMICS
    #if defined(__STDC_VERSION__) && __STDC_VERSION__ >= 201112L && !defined(__STDC_NO_ATOMICS__)
        #define KMM_V4_HAS_C11_ATOMICS 1
    #elif defined(__GNUC__) || defined(__clang__)
        #define KMM_V4_HAS_C11_ATOMICS 1  // GCC/Clang 内置原子操作
    #else
        #define KMM_V4_HAS_C11_ATOMICS 0
    #endif
#endif

// 线程本地存储支持检测
#ifndef KMM_V4_HAS_TLS
    #if defined(__STDC_VERSION__) && __STDC_VERSION__ >= 201112L && !defined(__STDC_NO_THREADS__)
        #define KMM_V4_HAS_TLS 1
        #define KMM_V4_TLS _Thread_local
    #elif defined(__GNUC__) || defined(__clang__)
        #define KMM_V4_HAS_TLS 1
        #define KMM_V4_TLS __thread
    #elif defined(_MSC_VER)
        #define KMM_V4_HAS_TLS 1
        #define KMM_V4_TLS __declspec(thread)
    #else
        #define KMM_V4_HAS_TLS 0
        #define KMM_V4_TLS
    #endif
#endif

// 预取指令支持
#ifndef KMM_V4_HAS_PREFETCH
    #if KMM_V4_GCC_LIKE
        #define KMM_V4_HAS_PREFETCH 1
        #define KMM_V4_PREFETCH(ptr) __builtin_prefetch((ptr), 0, 3)
    #else
        #define KMM_V4_HAS_PREFETCH 0
        #define KMM_V4_PREFETCH(ptr) ((void)0)
    #endif
#endif

// 分支预测提示
#ifndef KMM_V4_HAS_BUILTIN_EXPECT
    #if KMM_V4_GCC_LIKE
        #define KMM_V4_HAS_BUILTIN_EXPECT 1
    #else
        #define KMM_V4_HAS_BUILTIN_EXPECT 0
    #endif
#endif

#if KMM_V4_HAS_BUILTIN_EXPECT
    #define KMM_V4_LIKELY(x)   __builtin_expect(!!(x), 1)
    #define KMM_V4_UNLIKELY(x) __builtin_expect(!!(x), 0)
#else
    #define KMM_V4_LIKELY(x)   (x)
    #define KMM_V4_UNLIKELY(x) (x)
#endif

// ==================== 第 2 层：操作系统检测 ====================

#ifdef _WIN32
    #define KMM_V4_OS_WINDOWS 1
    #define KMM_V4_OS_NAME "Windows"
#else
    #define KMM_V4_OS_WINDOWS 0
#endif

#ifdef __linux__
    #define KMM_V4_OS_LINUX 1
    #define KMM_V4_OS_NAME "Linux"
#else
    #define KMM_V4_OS_LINUX 0
#endif

#ifdef __APPLE__
    #define KMM_V4_OS_MACOS 1
    #define KMM_V4_OS_NAME "macOS"
#else
    #define KMM_V4_OS_MACOS 0
#endif

// TLS 宏（基于编译器优先，兼容 Clang on Windows）
// 修复：Clang 在 Windows 下将 __declspec(thread) 展开为 __attribute__((thread))，
// 但 Clang 不支持 thread 属性，需要使用 __thread
#ifndef KMM_TLS
    #if defined(KMM_V4_STATIC_POOL) && defined(KAULA_FREESTANDING)
        // freestanding/bare-metal：无 TLS 运行时支持（FS/TPIDR 未初始化），
        // 单线程模型下线程局部变量退化为普通全局变量。
        // 多核内核可自行设置 TLS 并用 -DKMM_TLS=__thread 覆盖。
        #define KMM_TLS
    #elif defined(__GNUC__) || defined(__clang__)
        #define KMM_TLS __thread
    #elif KMM_V4_OS_WINDOWS
        #define KMM_TLS __declspec(thread)
    #else
        #define KMM_TLS __thread
    #endif
#endif

// ==================== 第 3 层：CPU 架构检测 ====================

// x86_64
#if defined(__x86_64__) || defined(_M_X64)
    #define KMM_V4_ARCH_X86_64 1
    #define KMM_V4_ARCH_NAME "x86_64"
#else
    #define KMM_V4_ARCH_X86_64 0
#endif

// ARM64
#if defined(__aarch64__) || defined(_M_ARM64)
    #define KMM_V4_ARCH_ARM64 1
    #define KMM_V4_ARCH_NAME "ARM64"
#else
    #define KMM_V4_ARCH_ARM64 0
#endif

// x86 (32-bit)
#if defined(__i386__) || defined(_M_IX86)
    #define KMM_V4_ARCH_X86 1
    #define KMM_V4_ARCH_NAME "x86"
#else
    #define KMM_V4_ARCH_X86 0
#endif

// ARM (32-bit)
#if defined(__arm__) || defined(_M_ARM)
    #define KMM_V4_ARCH_ARM 1
    #define KMM_V4_ARCH_NAME "ARM"
#else
    #define KMM_V4_ARCH_ARM 0
#endif

// 指针大小（自动检测 64位/32位）
#ifndef KMM_V4_POINTER_SIZE
    #if defined(__SIZEOF_POINTER__)
        #define KMM_V4_POINTER_SIZE __SIZEOF_POINTER__
    #elif KMM_V4_ARCH_X86_64 || KMM_V4_ARCH_ARM64
        #define KMM_V4_POINTER_SIZE 8
    #else
        #define KMM_V4_POINTER_SIZE 4
    #endif
#endif

// ==================== 第 4 层：SIMD 指令集检测 ====================

#ifndef KMM_V4_SIMD_LEVEL
    #if defined(__AVX512F__)
        #define KMM_V4_SIMD_LEVEL 3  // AVX-512
        #define KMM_V4_SIMD_NAME "AVX-512"
    #elif defined(__AVX2__)
        #define KMM_V4_SIMD_LEVEL 2  // AVX2
        #define KMM_V4_SIMD_NAME "AVX2"
    #elif defined(__SSE2__) || defined(_M_X64)
        #define KMM_V4_SIMD_LEVEL 1  // SSE2
        #define KMM_V4_SIMD_NAME "SSE2"
    #elif defined(__ARM_NEON)
        #define KMM_V4_SIMD_LEVEL 1  // ARM NEON
        #define KMM_V4_SIMD_NAME "NEON"
    #else
        #define KMM_V4_SIMD_LEVEL 0  // 无 SIMD
        #define KMM_V4_SIMD_NAME "None"
    #endif
#endif

// ==================== 第 5 层：缓存和内存层次检测 ====================

// 缓存行大小（基于架构）
#ifndef KMM_CACHE_LINE_SIZE
    #if KMM_V4_ARCH_ARM64
        #define KMM_CACHE_LINE_SIZE 128
    #else
        #define KMM_CACHE_LINE_SIZE 64
    #endif
#endif

// L1 缓存大小估算（用于 TLAB 大小优化）
#ifndef KMM_V4_L1_CACHE_SIZE
    #if KMM_V4_ARCH_ARM64
        #define KMM_V4_L1_CACHE_SIZE (64 * 1024)   // 典型 64KB
    #else
        #define KMM_V4_L1_CACHE_SIZE (32 * 1024)   // 典型 32KB
    #endif
#endif

// 页面大小（基于操作系统）
#ifndef KMM_V4_PAGE_SIZE
    #if KMM_V4_OS_WINDOWS
        #define KMM_V4_PAGE_SIZE 4096
    #elif KMM_V4_OS_LINUX || KMM_V4_OS_MACOS
        #if KMM_V4_ARCH_ARM64
            #define KMM_V4_PAGE_SIZE 16384  // ARM64 常用 16KB 页面
        #else
            #define KMM_V4_PAGE_SIZE 4096
        #endif
    #else
        #define KMM_V4_PAGE_SIZE 4096
    #endif
#endif

// ==================== 第 6 层：性能模式自动选择 ====================
// 注意：第 6/7 层是配置的唯一定义点。
// 前面不再硬编码默认值，用户可通过 -D 覆盖。

// 调试模式检测
#ifndef KMM_V4_DEBUG_MODE
    #if defined(DEBUG) || defined(_DEBUG) || defined(KMM_V4_DEBUG)
        #define KMM_V4_DEBUG_MODE 1
    #else
        #define KMM_V4_DEBUG_MODE 0
    #endif
#endif

// 优化级别检测
#ifndef KMM_V4_OPT_LEVEL
    #if defined(__OPTIMIZE__)
        #if defined(__OPTIMIZE_SIZE__)
            #define KMM_V4_OPT_LEVEL 1  // -Os
        #else
            #define KMM_V4_OPT_LEVEL 2  // -O2 or -O3
        #endif
    #else
        #define KMM_V4_OPT_LEVEL 0  // -O0
    #endif
#endif

// 线程安全级别控制
// 0 = 单线程(零开销)
// 1 = 轻量实时(原子操作+per-thread heap,推荐)
// 2 = 完全线程安全(额外锁保护共享资源)
#ifndef KMM_THREAD_SAFETY_LEVEL
    #if KMM_V4_DEBUG_MODE
        #define KMM_THREAD_SAFETY_LEVEL 2  // 调试模式：完全线程安全
    #elif KMM_V4_OPT_LEVEL >= 2
        #define KMM_THREAD_SAFETY_LEVEL 1  // 优化模式：轻量实时
    #else
        #define KMM_THREAD_SAFETY_LEVEL 0  // 未优化：单线程
    #endif
#endif

// ---- KMM_ATOMIC_TYPE 必须与优化级别无关（宏口径一致性约束）----
//
// 这个 typedef 出现在 extern 声明、struct 成员和 sizeof 里，是**跨 TU 的
// 类型契约**。一旦让它随 KMM_THREAD_SAFETY_LEVEL（进而随 -O）变形，
// 同一程序里就会同时存在两种类型的同名符号：
//
//   TU A（用户 TU，-DKMM_THREAD_SAFETY_LEVEL=1）  extern KMM_ATOMIC_TYPE g_kmm_v4_offset;
//   TU B（std .o，-O0 由 __OPTIMIZE__ 推导出 level 0） extern size_t      g_kmm_v4_offset;
//
// 这带来的**可见症状**（实测）：std .o 用 -O0 编译时，头文件里
// __OPTIMIZE__ 未定义 → KMM_V4_OPT_LEVEL=0 → KMM_THREAD_SAFETY_LEVEL=0，
// 而用户 TU 由 kaulac 无条件带 -DKMM_THREAD_SAFETY_LEVEL=1（优先于推导）：
// 同一个程序里并存 level 0 / level 1 两套 KMM inline 副本。
// 注意方向：-D 只作用于它所在的那个 TU，管不到独立的 std .o；
// 编译器强制的一侧是 1，所以**缺的总是 -O0 那一侧**，-O1/-O2/-O3 两侧都是 1。
//
// 现在两侧都退化成 size_t，C 又不把链接期类型当契约，所以**当前二进制看不出来**
// ——这正是最坏的情形：错误被隐藏，直到将来把底层类型换成 _Atomic size_t
// （对齐/大小可能与 size_t 不同）才以静默的 ABI 错配爆发。
// 所以底层类型只由目标决定（与 -O、与线程安全级别无关），
// KMM_THREAD_SAFETY_LEVEL 只决定**操作方式**（原子内建 vs 普通读写）。
//
// 为什么不直接上 _Atomic size_t：src/ 与 src/concurrency/ 里有约 60 处
// 直接对 KMM_ATOMIC_TYPE 变量写 __atomic_*（clang 明确拒绝 _Atomic 地址，
// 报 "address argument to atomic operation must be a pointer to integer or
// pointer"），本头文件的 BORROW 宏兜不住这些调用点；而 _Atomic size_t 与
// size_t 的大小/对齐在所有目标上一致（第 8 层静态断言兜底），换成 _Atomic
// 对现有二进制零收益、只带来内部 ABI 分层（.c 里 extern 声明必须与定义
// 逐字一致，否则 -O0 下直接 redefinition 编译失败）。
// 若将来真要提高原子类型契约，需要一并把 .c 的裸 __atomic 调用收敛到
// KMM_ATOMIC_* 宏，二者必须同轮完成。
typedef size_t kmm_atomic_t;
#define KMM_ATOMIC_TYPE kmm_atomic_t

// 原子操作支持（基于线程安全级别）
// 修复 #14：区分循环 CAS（weak）和非循环 CAS（strong）
#if KMM_THREAD_SAFETY_LEVEL >= 1
// 统一使用 GCC/Clang 内置原子函数（__atomic_*）。
// 注意：__atomic_* 不接受 _Atomic 限定类型，clang 会报
// "address argument to atomic operation must be a pointer to integer or pointer"。
// 下面统一经 KMM_ATOMIC_BORROW 交给 __atomic_*：借出物与 (var) 同地址、
// 同宽同对齐（"第 8 层"有静态断言），由此把"底层类型"与"操作方式"解耦
// ——负载类型将来若变化，改这里的 typedef 一处即可。
// LOAD 传的是**表达式**而非临时变量：无锁 size_t 内建不取地址，
// 优化后不会残留临时变量。
// 注意 level 0 分支里 LOAD 返回的是**右值** (size_t)(var)，
// 不能写 &KMM_ATOMIC_LOAD(x)，也不能拿它当赋值目标。
#define KMM_ATOMIC_BORROW(var) (*(size_t *)(void *)&(var))
#define KMM_USE_ATOMICS 1
#define KMM_ATOMIC_LOAD(var) __atomic_load_n(&KMM_ATOMIC_BORROW(var), __ATOMIC_RELAXED)
#define KMM_ATOMIC_STORE(var, val) \
    __atomic_store_n(&KMM_ATOMIC_BORROW(var), (size_t)(val), __ATOMIC_RELAXED)
// 循环 CAS（允许伪失败，循环重试）
#define KMM_ATOMIC_CAS_WEAK(var, expected, desired) \
    __atomic_compare_exchange_n(&KMM_ATOMIC_BORROW(var), \
                                &(expected), (size_t)(desired), 1, __ATOMIC_ACQUIRE, __ATOMIC_RELAXED)
// 非循环 CAS（不允许伪失败，单次判断）
#define KMM_ATOMIC_CAS_STRONG(var, expected, desired) \
    __atomic_compare_exchange_n(&KMM_ATOMIC_BORROW(var), \
                                &(expected), (size_t)(desired), 0, __ATOMIC_ACQUIRE, __ATOMIC_RELAXED)
#define KMM_ATOMIC_FETCH_ADD(var, val) \
    __atomic_fetch_add(&KMM_ATOMIC_BORROW(var), (size_t)(val), __ATOMIC_RELAXED)
#else
// 单线程模式，无原子操作
#define KMM_USE_ATOMICS 0
#define KMM_ATOMIC_BORROW(var) (var)
#define KMM_ATOMIC_LOAD(var) ((size_t)(var))
#define KMM_ATOMIC_STORE(var, val) do { (var) = (val); } while (0)
#define KMM_ATOMIC_CAS_WEAK(var, expected, desired) \
    (((var) == (expected)) ? ((var) = (desired), 1) : ((expected) = (var), 0))
#define KMM_ATOMIC_CAS_STRONG(var, expected, desired) \
    (((var) == (expected)) ? ((var) = (desired), 1) : ((expected) = (var), 0))
#define KMM_ATOMIC_FETCH_ADD(var, val) \
    (((var) += (val)) - (val))
#endif

// 兼容旧代码：KMM_ATOMIC_CAS 默认使用 weak（循环场景）
#define KMM_ATOMIC_CAS KMM_ATOMIC_CAS_WEAK

// 自动选择 TLAB 大小（基于 L1 缓存）
#ifndef KMM_TLS_BUFFER_SIZE
    #if KMM_V4_OPT_LEVEL >= 2
        // 优化模式：使用较大的 TLAB（L1 缓存的 4 倍）
        #define KMM_TLS_BUFFER_SIZE (KMM_V4_L1_CACHE_SIZE * 4)
    #else
        // 调试模式：使用较小的 TLAB（L1 缓存大小）
        #define KMM_TLS_BUFFER_SIZE KMM_V4_L1_CACHE_SIZE
    #endif
#endif

// 自动选择批量提交粒度（基于页面大小）
#ifndef KMM_BATCH_COMMIT_SIZE
    #if KMM_V4_OPT_LEVEL >= 2
        #define KMM_BATCH_COMMIT_SIZE (KMM_V4_PAGE_SIZE * 1024)  // 4MB
    #else
        #define KMM_BATCH_COMMIT_SIZE (KMM_V4_PAGE_SIZE * 256)   // 1MB
    #endif
#endif

// 自动选择内存池大小（基于指针大小和架构）
// 修复 #13：freestanding 模式下调低默认值
#ifndef KMM_V4_POOL_SIZE
    #if defined(KMM_V4_STATIC_POOL)
        // freestanding/bare-metal 模式：默认 16MB，避免过大 BSS 段
        #define KMM_V4_POOL_SIZE (16 * 1024 * 1024)
    #elif KMM_V4_POINTER_SIZE == 8
        #if KMM_V4_ARCH_X86_64 || KMM_V4_ARCH_ARM64
            #define KMM_V4_POOL_SIZE (256 * 1024 * 1024)  // 64位 hosted：256MB
        #else
            #define KMM_V4_POOL_SIZE (64 * 1024 * 1024)   // 64位其他：64MB
        #endif
    #else
        #define KMM_V4_POOL_SIZE (16 * 1024 * 1024)       // 32位：16MB
    #endif
#endif

// Survivor 段大小（方案 C：可回卷幸存段，独立于主池）
// 用于 kmm_v4_promote / kmm_v4_alloc_global 分配的对象，
// 支持 checkpoint/rewind 批量回收，避免单调耗尽。
#ifndef KMM_V4_SURVIVOR_REGION_SIZE
    #if defined(KMM_V4_STATIC_POOL)
        // freestanding：从静态池中划出 1/8 作为 survivor 段（默认 2MB）
        #define KMM_V4_SURVIVOR_REGION_SIZE (KMM_V4_POOL_SIZE / 8)
    #else
        // hosted：独立 mmap 预留，可设较大（默认 16MB）
        #define KMM_V4_SURVIVOR_REGION_SIZE (16 * 1024 * 1024)
    #endif
#endif

// 自动选择对齐方式
#ifndef KMM_V4_ALIGNMENT
    #if KMM_V4_SIMD_LEVEL >= 3
        #define KMM_V4_ALIGNMENT 64  // AVX-512：64字节对齐
    #elif KMM_V4_SIMD_LEVEL >= 2
        #define KMM_V4_ALIGNMENT 32  // AVX2：32字节对齐
    #elif KMM_V4_SIMD_LEVEL >= 1
        #define KMM_V4_ALIGNMENT 16  // SSE/NEON：16字节对齐
    #else
        #define KMM_V4_ALIGNMENT 8   // 无 SIMD：8字节对齐
    #endif
#endif

// 自动选择回退策略
// D4 修复：FALLBACK 会把 libc malloc 指针混进 KMM 返回值，
// 而 kmm_v4_free 是 no-op、survivor_free 只收 KMM 区域指针，
// 导致该内存永久泄漏，且所有权语义被破坏。
// 因此所有模式下默认关闭 FALLBACK：池耗尽即返回 NULL，
// 返回的所有指针都在 KMM 管理区域（pool/extra/survivor），所有权语义一致。
// 用户如需 libc，直接用 std_malloc；如需在 realloc 中兼容外部指针，
// 可手动 -D KMM_V4_ENABLE_FALLBACK=1 开启（仅限 realloc 外部指针兼容分支生效，
// alloc_global 仍不做 malloc fallback，仍保证 KMM 返回指针归属可追踪）。
#ifndef KMM_V4_ENABLE_FALLBACK
    #define KMM_V4_ENABLE_FALLBACK 0  // 所有模式默认关闭：严格池，所有权语义一致
#endif

// ==================== 第 7 层：功能开关自动配置 ====================

#ifndef KMM_ENABLE_ARENA
    #define KMM_ENABLE_ARENA 0  // V4: arena 子系统已移除，V5 预留
#endif

#ifndef KMM_ENABLE_THREAD_CACHE
    #define KMM_ENABLE_THREAD_CACHE (KMM_THREAD_SAFETY_LEVEL >= 1)
#endif

// 线程缓存容量（仅用于遗留 kmm_thread_cache 结构体，V4 主路径使用 per-thread heap）
#ifndef KMM_THREAD_CACHE_SIZE
    #define KMM_THREAD_CACHE_SIZE 64
#endif

#ifndef KMM_ENABLE_CLEANUP_STACK
    #define KMM_ENABLE_CLEANUP_STACK 1
#endif

#ifndef KMM_ENABLE_UNION_DOMAIN
    #define KMM_ENABLE_UNION_DOMAIN 1
#endif

#ifndef KMM_ENABLE_SAFE_ALLOC
    #if KMM_V4_DEBUG_MODE
        #define KMM_ENABLE_SAFE_ALLOC 1  // 调试模式：启用安全分配
    #else
        #define KMM_ENABLE_SAFE_ALLOC 0  // 发布模式：禁用（减少开销）
    #endif
#endif

// ==================== 第 8 层：编译期验证 ====================

_Static_assert(KMM_V4_POOL_SIZE > 0, "Pool size must be positive");
_Static_assert((KMM_V4_ALIGNMENT & (KMM_V4_ALIGNMENT - 1)) == 0, "Alignment must be power of 2");
_Static_assert(KMM_V4_ALIGNMENT >= 8, "Alignment must be at least 8 bytes");
_Static_assert(KMM_CACHE_LINE_SIZE >= 16, "Cache line size must be at least 16 bytes");
_Static_assert(KMM_V4_PAGE_SIZE >= 4096, "Page size must be at least 4KB");
_Static_assert(KMM_TLS_BUFFER_SIZE >= KMM_V4_PAGE_SIZE, "TLAB size must be at least one page");
// KMM_ATOMIC_TYPE 与 size_t 同宽同对齐：KMM_ATOMIC_* 宏依赖这一点
// （它们把 _Atomic 变量借到普通 size_t 临时变量上做 __atomic_* 内建，
//  借出的地址必须能代表原对象）。任何目标上不满足都必须编译期失败，
//  而不是在运行期静默读错半个字。
_Static_assert(sizeof(KMM_ATOMIC_TYPE) == sizeof(size_t), "KMM_ATOMIC_TYPE must match size_t width");
_Static_assert(_Alignof(KMM_ATOMIC_TYPE) == _Alignof(size_t), "KMM_ATOMIC_TYPE must match size_t alignment");

// ==================== 第 9 层：配置信息输出（调试用）====================

#ifdef KMM_V4_PRINT_CONFIG
    #pragma message("KMM_V4 Configuration:")
    #pragma message("  Compiler: " KMM_V4_COMPILER_NAME)
    #pragma message("  OS: " KMM_V4_OS_NAME)
    #pragma message("  Arch: " KMM_V4_ARCH_NAME)
    #pragma message("  SIMD: " KMM_V4_SIMD_NAME)
    #pragma message("  Pointer Size: " KMM_V4_STRINGIFY(KMM_V4_POINTER_SIZE) " bytes")
    #pragma message("  Cache Line: " KMM_V4_STRINGIFY(KMM_CACHE_LINE_SIZE) " bytes")
    #pragma message("  Page Size: " KMM_V4_STRINGIFY(KMM_V4_PAGE_SIZE) " bytes")
    #pragma message("  Pool Size: " KMM_V4_STRINGIFY(KMM_V4_POOL_SIZE) " bytes")
    #pragma message("  TLAB Size: " KMM_V4_STRINGIFY(KMM_TLS_BUFFER_SIZE) " bytes")
    #pragma message("  Alignment: " KMM_V4_STRINGIFY(KMM_V4_ALIGNMENT) " bytes")
    #pragma message("  Thread Safety: Level " KMM_V4_STRINGIFY(KMM_THREAD_SAFETY_LEVEL))
    #pragma message("  Debug Mode: " KMM_V4_STRINGIFY(KMM_V4_DEBUG_MODE))
    #pragma message("  Opt Level: " KMM_V4_STRINGIFY(KMM_V4_OPT_LEVEL))
#endif

// ==================== 常量定义 ====================

// 联合域配置
#ifndef KMM_MAX_UNION_NODES
#define KMM_MAX_UNION_NODES 128
#endif

#ifndef KMM_MAX_UNION_DEPTH
#define KMM_MAX_UNION_DEPTH 64
#endif

#ifndef KMM_MAX_DEPENDENCIES
#define KMM_MAX_DEPENDENCIES 32
#endif

// 作用域栈最大深度（支持嵌套作用域）
//
// 该上限限制的是**会 push 作用域的嵌套层数**——即"用到 KMM 分配器的函数
// 递归/嵌套调用"的最深层次（纯计算函数不 push，实测 2 亿层递归不受限）。
// 原默认值 64 意味着"递归 + 分配"超过 63 层直接 FATAL abort，对递归算法
// （树/图遍历、分治）过紧。
//
// 内存代价：每帧 16 字节 {base, offset}，常驻 TLS。
//   64 帧 → 1 KB      1024 帧 → 16 KB
// 取 1024 兼顾深层递归与 TLS 体积；可用 -DKMM_V4_MAX_SCOPE_DEPTH=N 覆盖。
#ifndef KMM_V4_MAX_SCOPE_DEPTH
#define KMM_V4_MAX_SCOPE_DEPTH 1024
#endif

// ==================== 前向类型声明 ====================
// 修复 #7：arena 子系统已移除，kmm_arena_t 仅保留为不透明占位（V5 预留）
typedef struct kmm_arena kmm_arena_t;
typedef struct kmm_thread_cache kmm_thread_cache_t;
typedef struct kmm_cleanup_node kmm_cleanup_node_t;
typedef struct kmm_union_node kmm_union_node_t;
typedef struct kmm_union_domain kmm_union_domain_t;

// ==================== 枚举类型定义 ====================
// Union Domain 状态枚举
typedef enum {
    KMM_DOMAIN_LOCAL = 0,
    KMM_DOMAIN_UNION = 1,
    KMM_DOMAIN_ESCAPED = 2
} kmm_domain_status_t;

// ==================== 结构体定义 ====================

// 清理节点
struct kmm_cleanup_node {
    void* resource;
    void (*cleanup)(void* ptr);
    struct kmm_cleanup_node* next;
};

// 线程缓存
struct kmm_thread_cache {
    void* cache[KMM_THREAD_CACHE_SIZE];
    size_t cache_size;
};

// Union Node 结构（用于联合域管理）
struct kmm_union_node {
    void* object;
    size_t object_size;
    kmm_domain_status_t status;
    size_t scope_depth;
    struct kmm_union_node* parent;
    struct kmm_union_node* next;
    struct kmm_union_node** dependencies;
    size_t dependency_count;
    bool is_root;
    bool is_elected;
    size_t temp_in_degree;
    bool temp_visited;
};

// Union Domain 结构
struct kmm_union_domain {
    struct kmm_union_node* root;
    struct kmm_union_node* current;
    size_t scope_depth;
    size_t node_count;
    size_t max_depth;
};

// ==================== Per-Thread Heap 模型（修复 #1/#19） ====================
// 核心改动：scope_push/pop 只操作 per-thread heap offset，不碰全局 offset。
// 全局 offset 单调递增，仅在线程 heap refill 时 CAS 推进。
// 这样 scope 回退只影响当前线程，其他线程无感知。

// 作用域栈结构（支持嵌套作用域，每层独立保存/恢复 thread_heap {base, offset}）
// 修复 Bug A：只保存 offset 会在 TLAB refill 后破坏回卷——refill 会重置
// base/offset/capacity，scope_pop 把旧 offset 恢复到新 TLAB 上会导致后续分配
// 从新 TLAB 中间开始，覆盖存活对象。因此每帧保存完整 {base, offset}；
// 恢复时 base 变了统一走 kmm_v4_tlab_restore_to（TLAB 登记表）：
// 目标 TLAB 若仍有存活前缀则收缩水位，当前 TLAB 置 offset=0 原地复用。
typedef struct {
    struct {
        uint8_t* base;    // push 时的 thread_heap.base
        size_t   offset;  // push 时的 thread_heap.offset
    } frames[KMM_V4_MAX_SCOPE_DEPTH];
    size_t depth;
} kmm_scope_stack_t;

// Per-thread heap：每个线程从全局池批量获取一块内存，后续分配在 TLS 内完成
typedef struct {
    uint8_t* base;        // 当前 thread heap 起始地址（从全局池获取）
    size_t   offset;      // 当前 thread heap 内的分配偏移（scope_push/pop 只动这个）
    size_t   capacity;    // 当前 thread heap 容量
    size_t   total_allocated; // 该线程累计分配总量（用于统计）
} kmm_thread_heap_t;

// ==================== TLAB 区域登记表（非侵入式回收） ====================
// 背景：mark_restore / scope_pop 遇到「保存的 base 不是当前 TLAB」时，旧实现
// 只把当前 TLAB 的 offset 置 0，保存 base 指向的旧 TLAB 从此不再被使用——
// 它的剩余容量（最多 KMM_TLS_BUFFER_SIZE）被永久浪费。嵌套作用域交替
// refill 时，每个被跨过的 TLAB 都会留下这样一段死容量。
//
// 本登记表把 TLAB 的 **元数据** 放在 TLS 数组里，绝不向 TLAB payload 写入
// 任何 header/魔术字（payload 中的每个字节都属于用户对象，回卷时可能仍被
// 上层存活对象引用）：
//   - suspended[]：因 refill 被换下、且仍可能承载「目标 mark 之前存活
//     对象」的 TLAB。登记其最新存活水位 offset；回卷命中时只收缩水位，
//     不抢占当前 TLAB（避免循环里 A↔B 乒乓 refill）；
//   - free_list[]：因「回卷到更旧 mark」而整体死亡的 TLAB，可被下一次
//     refill 直接复用（LIFO），无需推进全局 offset。
//
// 安全性依赖 mark/scope 的严格 LIFO 使用：回卷到 mark 时，seq 更大的
// TLAB 及其中的全部分配都位于被回卷区间内，整体死亡，可安全退役/复用。
// 登记表满或目标未命中时回退到旧语义（当前 TLAB offset=0），只泄漏容量，
// 不会错误复用仍存活的对象。
#define KMM_V4_TLAB_REGISTRY_CAP 512

typedef struct {
    uint8_t* base;
    size_t   capacity;
    size_t   offset;   // 存活水位（仅 suspended 有意义）
    uint64_t seq;      // 分配序号：越小越老，用于判断谁在回卷区间内
} kmm_tlab_region_t;

typedef struct {
    kmm_tlab_region_t suspended[KMM_V4_TLAB_REGISTRY_CAP];
    kmm_tlab_region_t free_list[KMM_V4_TLAB_REGISTRY_CAP];
    size_t suspended_count;
    size_t free_count;
    uint64_t next_seq;      // 单调递增的 TLAB 分配序号
    uint64_t current_seq;   // 当前 thread heap 的序号
} kmm_tlab_registry_t;

// ==================== 智能内存池（自动化管理） ====================
// 内存池声明（实际定义在 .c 文件中）
//
// 多段自动扩容（Task #17）：
//   KMM_V4_POOL_SIZE 仅决定首段大小（编译期静态估算继续生效）。
//   hosted 模式下首段耗尽时，thread heap refill 触发 kmm_v4_pool_grow：
//   用系统 malloc 追加新段（链式段表 g_kmm_v4_extra_segs），绝不整体
//   realloc/搬移（池内有大量活跃指针）。g_kmm_v4_offset 升级为跨段统一
//   额度计数器：[0, primary_capacity) 对应首段，超出部分按段链顺序落
//   入扩展段。扩容失败（malloc 返回 NULL）保持现有失败约定（返回 NULL）
//   并打一条 stderr 日志。freestanding（KAULA_FREESTANDING）无 malloc，
//   不扩容，行为与旧版一致。
//   跨段 scope 回卷策略：thread heap 永远是单次 refill 的完整段块（不会
//   跨段拼接），scope push/pop 仅操作 thread heap 内部，{base, offset}
//   帧语义不变；refill 换段导致 base 变化时按既有 Bug A 修复路径失效
//   重填——因此无需段级回卷标记。取舍：回卷不会把已消耗的扩展段额度
//   归还全局计数器（与首段一致），扩展段内存随段链存活到 destroy_pool，
//   换取实现简单与指针稳定。扩展段已消耗额度直接由 g_kmm_v4_offset 派生
//   （max(0, offset - 首段容量)），不单独维护计数器。
#ifdef KMM_V4_STATIC_POOL
extern uint8_t g_kmm_v4_pool[KMM_V4_POOL_SIZE];
static inline void kmm_v4_pool_commit(size_t needed) { (void)needed; }
#else
extern uint8_t* g_kmm_v4_pool;
extern void kmm_v4_pool_commit(size_t needed);
#endif
extern size_t g_kmm_v4_pool_capacity;

// 扩展段额度统计（Task #17）：已安装扩展段的总额度（字节）。
// 已消耗部分 = max(0, g_kmm_v4_offset - g_kmm_v4_pool_capacity)，由统一
// offset 直接派生，不单独维护计数器。
// 这里**不能**再按 KMM_THREAD_SAFETY_LEVEL 分叉写 extern：extern 声明的
// 类型必须与 .c 里的定义逐字一致，而定义已固定为 KMM_ATOMIC_TYPE。
// 历史上这里写成 level>=1 时 KMM_ATOMIC_TYPE / 否则 size_t，两边恰好都
// 是 size_t 才没炸；一旦底层类型变化就会变成跨 TU 类型不一致。
extern KMM_ATOMIC_TYPE g_kmm_v4_extra_capacity;

// 池耗尽时追加新段（至少 min_needed 字节），成功返回 1；
// 不可扩容（freestanding）或 malloc 失败返回 0（实现见 .c）
extern int kmm_v4_pool_grow(size_t min_needed);

// Task #25：offset 回卷后归还全空尾段（实现见 .c，归还条件与安全性
// 论证见实现处注释）。watermark = 回卷后的全局 offset；完整额度区间
// 全部 >= watermark 的尾段被连续摘除并 free。静态池无扩展段，no-op。
#ifdef KMM_V4_STATIC_POOL
static inline void kmm_v4_pool_trim_tail(size_t watermark) { (void)watermark; }
#else
extern void kmm_v4_pool_trim_tail(size_t watermark);
#endif

// 全局 offset（单调递增，仅 CAS 推进，永不回退）
// extern 类型必须与 .c 定义逐字一致，且**不随级别变形**。
// 这一行原本按 KMM_THREAD_SAFETY_LEVEL 分成 KMM_ATOMIC_TYPE / size_t 两支：
// -O0 下 std .o 推出 level 0 取第二支、用户 TU 推出 level 1 取第一支，
// 就是"同一符号两种声明"的原发现场。现在两支恒等，分叉已无意义。
extern KMM_ATOMIC_TYPE g_kmm_v4_offset;

// 作用域栈（线程本地，支持嵌套作用域）
extern KMM_TLS kmm_scope_stack_t g_kmm_v4_scope_stack;

/*
 * ---- 作用域栈深度的读写（runtime 兜底用） ----
 *
 * 用途：把「提前 return 漏弹栈」这类 codegen 疏漏的正确性从
 * 「生成器处处小心」收敛到「runtime 单点兜底」。
 *
 * 并发内核在执行一个 task 之前记录当前 TLS 深度，task 完成/挂起时
 * 校验深度是否回到记录值；不一致说明该 task 的路径上有 push/pop 失配，
 * 由 runtime 强制回卷，避免污染后续 task 甚至撑爆定长栈（默认 1024，
 * 溢出即 abort）。
 *
 * 语义：仅操作本线程 TLS，与 kmm_v4_scope_push/pop 同域，无锁。
 * 回卷只减不增（kmm_v4_scope_depth_restore 在 depth 更小时才裁剪），
 * 因此对「本来配对正确」的路径是零开销空操作。
 */
static inline size_t kmm_v4_scope_depth_get(void) {
    return g_kmm_v4_scope_stack.depth;
}

/*
 * 把本线程作用域栈深度恢复到 `depth`。
 *
 * 只在当前深度**更深**时裁剪（反向恢复不做事：那意味着 caller 记错了，
 * 凭空加深度会制造假的合法帧）。返回被裁剪的层数（0 表示本来就配平）。
 *
 * 不触碰 g_kmm_v4_scope_owner：那个符号是各 TU 各自的 static TLS（仅用于
 * 溢出诊断），这里够不着也不该够着 —— 回卷后 owner 可能指得过深，但它
 * 只在 abort 诊断路径读，不影响正确性。
 */
static inline size_t kmm_v4_scope_depth_restore(size_t depth) {
    kmm_scope_stack_t* stack = &g_kmm_v4_scope_stack;
    if (stack->depth <= depth) {
        return 0;
    }
    size_t trimmed = stack->depth - depth;
    stack->depth = depth;
    return trimmed;
}

// Per-thread heap（线程本地）
extern KMM_TLS kmm_thread_heap_t g_kmm_v4_thread_heap;

// TLAB 区域登记表（线程本地；元数据独立于 payload，见上方结构注释）
extern KMM_TLS kmm_tlab_registry_t g_kmm_v4_tlab_registry;

#ifdef KMM_V4_DEBUG
// 同上：extern 类型与 .c 定义一致，不随级别变形。
extern KMM_ATOMIC_TYPE g_kmm_v4_peak;
extern KMM_ATOMIC_TYPE g_kmm_v4_alloc_count;
#endif

// Thread heap refill 函数声明（实现在 .c 文件中）
extern uint8_t* kmm_v4_thread_heap_refill(size_t min_needed);
extern void kmm_v4_thread_heap_invalidate(void);

// 跨 base 回卷：把逻辑回卷点恢复为 base/offset，并回收被回卷区间内的
// TLAB 区域。由 mark_restore / scope_pop 在 base 变化时调用（out-of-line，
// 避免把登记表操作内联进每个回卷点）。
//
// 策略（非侵入式，保持循环快速路径稳定）：
//   - 命中 suspended[]：只把目标 TLAB 的存活水位收缩到 offset；当前 TLAB
//     的分配全部位于回卷区间之后，整体死亡 → offset=0 原地复用（不抢占
//     当前 TLAB，避免每次迭代都 refill 造成 A↔B 乒乓）；
//   - seq 比目标更新的 suspended 条目整体死亡 → 退役到 free_list；
//   - base==NULL（mark 保存于任何 TLAB 之前）：suspended 全部退役到
//     free_list，当前 TLAB 保留并置 offset=0（与旧语义一致，避免循环
//     每次回卷都重新 refill）；
//   - 目标未命中：保留当前 TLAB，回退到 offset=0（安全，只泄漏容量）。
extern void kmm_v4_tlab_restore_to(uint8_t* base, size_t offset);

// 完整重置（P1 削峰平谷 · 方案 3）：主池 offset 归零 + survivor 段清空 +
// thread heap 失效 + 扩展段 trim_tail。头文件 inline 版 kmm_v4_reset 与
// std/memory 的导出版（KMM_V4_RESET_IMPL）**共用这一份实现**，避免两份
// 语义漂移——历史上 memory.c 的导出版只写了 offset=0，导致用户调用
// std.memory.kmm_v4_reset() 后扩展段与 survivor 段仍滞留，RSS 不回落。
// 本声明不受 KMM_V4_*_IMPL / KMM_V4_EXTERNAL_DECLS 宏约束，恒定可用。
extern void kmm_v4_reset_full(void);

// ---- P1 削峰平谷：冷块回收（方案 1 / 4 / 6） ----
// 稳态热池预算：idle 回收后**保留**这么多字节的池化块（LIFO 栈顶 = 最近
// 释放 = 最可能复用）。保留热块 ⇒ 峰期"免 mmap 复用"的快路径完全不变，
// 这是本方案不损失性能的关键；清掉的只是长期无人复用的冷块。
// 设为 0 表示 idle 时清空整个池（RSS 最省，但下一轮峰值要重新 mmap）。
#ifndef KMM_V4_PAGED_POOL_STEADY
    #define KMM_V4_PAGED_POOL_STEADY (4ull * 1024 * 1024)  // 默认 4MB
#endif

// 迟滞计数：需连续这么多次 idle 调用都观察到"池量超稳态预算"才真正回收。
// 防止"刚清完立刻又要回来"的 mmap 抖动（那比不清更慢）。1 = 不迟滞。
#ifndef KMM_V4_IDLE_RECLAIM_STREAK
    #define KMM_V4_IDLE_RECLAIM_STREAK 2
#endif

// 页式池冷块清瘦：保留 keep_bytes 字节的最近释放块，其余 free 归还 glibc。
// 并发安全（Treiber 栈 exchange 摘链），返回归还字节数。
extern size_t kmm_v4_paged_pool_drain(size_t keep_bytes);

// idle 回收钩子：调用方在空闲时调用（async idle worker / 请求间隙 / 显式
// 维护点）。做两件事——清页式池冷块（把 MADV_FREE 的惰性标记换成真归还，
// RSS 立降）+ 归还全空扩展段。热路径零改动，故无性能损失。
// 返回本次归还字节数，0 表示因迟滞未动作或无内存可回收。
extern size_t kmm_v4_idle_reclaim(void);

// V5 · 空 span 回收：把位图全空的 slab 补充区级归还 OS（level 0 不动）。
// 显式维护点调用（kmm5_flush / kmm_v4_idle_reclaim），与无锁分配路径通过
// per-level state（active/retiring/dead）+ 分配侧守卫消解竞态。
// 返回归还字节数。静态池恒返回 0。
extern size_t kmm_v4_slab_shrink(void);

// ==================== Survivor 段（方案 A：slab 分配器 + per-object free） ====================
// 修复设计层面问题：survivor 段原为全局池的 bump 子区域，单调增长无回收。
// 方案 A：slab 分配器，按 size class 分桶 + bitmap，支持 per-object free。
//
// - kmm_v4_alloc_global / kmm_v4_promote 从 slab 桶分配（小对象）或大对象区（≥2KB）
// - kmm_v4_survivor_free(ptr) 标记槽位空闲（per-object 回收）
// - kmm_v4_survivor_checkpoint() / rewind(cp) 批量回卷（兜底，code gen 未发射 free 时）
//
// SOR 用法（编译器自动发射）：
//   变量死亡点 → kmm_v4_survivor_free(ptr)（per-object 精确回收）
//   函数入口 checkpoint → 函数出口 rewind（兜底批量回收，仅对不向外 promote 的函数）
//
// 非 SOR 用法（手写 C）：
//   void* p = kmm_v4_alloc_global(64);
//   ... 使用 p ...
//   kmm_v4_survivor_free(p);  // 精确回收
//
// 线程安全：分配/释放走原子 CAS（线程安全）；rewind 非线程安全——
// 调用方需确保被回卷的 survivor 对象无其他线程引用。

// Slab 配置
// 方案 A（修复 rewind 非线程安全）：大对象区 bump 在动态池移除，
// slab 密档梯度覆盖到 1MB，超大对象走页式独立分配（per-object free）。
// 静态池（freestanding，单线程）保留原 9 档 + large bump 旧路径。
#define KMM_V4_SLAB_MIN_SIZE     8      // 最小 size class
#define KMM_V4_SLAB_MAX_SIZE     2048   // 2 倍档位覆盖上限
#define KMM_V4_SLAB_SLOTS        256    // bitmap 容量（每桶最大槽位数）
#define KMM_V4_SLAB_BITMAP_WORDS ((KMM_V4_SLAB_SLOTS + 63) / 64)  // bitmap 字数
// 动态池：11 小档（8..2048，2 倍档基础上补 48、384 两个 1.5x 档）
//         + 39 密档（2.5K..1M，每 2 倍区间 4 档插值）= 50 档
// 插值档位：区间 [B, 2B) 内 B, 1.25B, 1.5B, 1.75B（B = 2^k，k=11..20）
#define KMM_V4_SLAB_PAGED_THRESHOLD (1024 * 1024)  // 超过走页式分配
#ifdef KMM_V4_STATIC_POOL
#define KMM_V4_SLAB_BUCKETS 9
#else
#define KMM_V4_SLAB_BUCKETS 50
#endif

// ---- 桶增长（动态池）：同一 size class 槽位不够时按几何级数追加补充区 ----
// level 0 = 初始区（KMM_V4_SLAB_SLOTS 槽，位图内联在桶里，热路径不变）
// level L>0 = 补充区：槽位数 = level0 槽位 × 4^L（受单级槽位/字节上限约束）
//
// 为什么需要（nodes 基准实测）：size class 是**精确**尺寸档（16B 档就是 16B），
// 每档固定 256 槽。20 万个 16B 节点同时存活 → 16B 档 256 槽远远不够。
// 旧实现把溢出对象回退到**更大**的 size class（16B → 32B → … → 1MB 档），
// 于是 5000 个 16B 对象占了 15.6MB（真实数据仅 80KB），并为 1MB 档
// memset 掉 256MB——比走页式 malloc 还慢，且制造巨大内部碎片。
// 改为"同档按级数增长"后：溢出对象留在精确档，碎片消失，分配/释放都走
// slab 快路径（无 per-object header、无全局链表锁、无 malloc 往返）。
#define KMM_V4_SLAB_MAX_LEVELS      12                          // 每桶最大级数（level 0..11）
#define KMM_V4_SLAB_MAX_LEVEL_SLOTS (1u << 20)                 // 单级槽位上限（1M）
#define KMM_V4_SLAB_MAX_LEVEL_BYTES (64ull << 20)              // 单级字节上限（64MB）

// 8 字节对齐属性：32 位目标（i386）上 uint64_t 的自然对齐只有 4 字节，
// clang 对未对齐的 8 字节原子操作不敢内联 cmpxchg8b，会 lower 成
// __atomic_load / __atomic_compare_exchange 等 libcall —— 裸机没有 libatomic，
// 链接期直接 undefined symbol（i386 boot 链路的阻塞点）。
// 显式对齐后 clang 全部内联，零外部依赖。
#if defined(__GNUC__) || defined(__clang__)
#define KMM_V4_ALIGN64 __attribute__((aligned(8)))
#else
#define KMM_V4_ALIGN64
#endif

#if defined(__GNUC__) || defined(__clang__)
#define KMM_V4_SLAB_ALWAYS_INLINE inline __attribute__((always_inline))
#else
#define KMM_V4_SLAB_ALWAYS_INLINE inline
#endif

// slab 位图的一个字。**类型自带 8 字节对齐**：位图指针的类型即携带对齐
// 信息，编译器才能证明 &bitmap[word] 是 8 字节对齐的 —— 32 位目标（i386
// 裸机）上未证明对齐的 uint64_t 原子操作会被 clang 降级成
// __atomic_* libcall，而裸机没有 libatomic → 链接期 undefined symbol
// （docs/core-runtime.md §2.7）。补充区级（堆上）的位图由 calloc 分配，
// 运行时同样是 8 字节对齐 ✓。
typedef uint64_t KMM_V4_ALIGN64 kmm_slab_word_t;

// Slab 级别（level）：一个 size class 的槽位按级组织。
// level 0 = 初始区（热区：扫描/分配/释放路径只碰它）；
// level L>0 = 桶满时追加的补充区（冷区，容量按 4^L 几何增长）。
// 各级的槽位内存**永不搬移**（搬移会让已发放给用户的指针悬垂），
// 因此每级都是独立 malloc 区域。
//
// ⚠ 不设"已分配槽位"计数器：满级判定与用量统计一律**从位图推导**
// （逐 word 扫描 / popcount）。原因：计数器在多线程下必然漂移——
// 丢失的更新会让计数器偏大，把"还有空位"的级误判成已满，进而触发
// **无谓的级增长**（内存只涨不落）。位图是 CAS 同步的唯一真相源，
// 天然无漂移。
typedef struct {
    uint8_t*  slots;        // 本级槽位内存（slots_count * bucket_size）
    kmm_slab_word_t* bitmap; // 本级占用位图（level 0 指向桶内联位图；对齐见 kmm_slab_word_t）
    uint8_t*  fmark;        // 本级逐槽"已释放"标记（1 字节/槽；level 0 指向桶内联数组）
    size_t    slots_count;  // 本级槽位数
    size_t    free_hint;    // 下一个可能空闲的槽位（原子操作用 __atomic 内建）
    int       state;        // 级状态：0=active 1=retiring 2=dead（V5 空 span 回收；
                            //  level 0 恒 active，静态池恒 active）
} kmm_slab_level_t;

// 级状态常量与访问器（V5 空 span 回收协议）
#define KMM_LV_ACTIVE   0
#define KMM_LV_RETIRING 1
#define KMM_LV_DEAD     2

static inline int kmm_v4_slab_level_state(kmm_slab_level_t* lv) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    return __atomic_load_n(&lv->state, __ATOMIC_ACQUIRE);
#else
    return lv->state;
#endif
}

// 分配成功后的守卫：级正在被 retire 时撤销占用位并返回失败。
// 返回 true 表示"守卫通过，可以使用返回的槽位"。
static inline bool kmm_v4_slab_alloc_state_guard(kmm_slab_level_t* lv, size_t word,
                                                 uint64_t bit) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    if (KMM_V4_LIKELY(__atomic_load_n(&lv->state, __ATOMIC_ACQUIRE) == KMM_LV_ACTIVE)) {
        return true;
    }
    // 撤销刚设置的占用位（级已进入回收流程，槽位内存即将释放）
    uint64_t old = __atomic_load_n(&lv->bitmap[word], __ATOMIC_RELAXED);
    for (;;) {
        uint64_t neu = old & ~bit;
        if (__atomic_compare_exchange_n(&lv->bitmap[word], &old, neu, 1,
                                        __ATOMIC_RELAXED, __ATOMIC_RELAXED)) {
            break;
        }
    }
    return false;
#else
    (void)lv; (void)word; (void)bit;
    return true;
#endif
}

// 内部：槽位是否已被释放过（"已释放"标记）。
// 用 relaxed 原子访问：x86 上就是普通 load/store（无 lock 前缀、无 CAS），
// 但让数据竞争检测器（TSan）能看清 happens-before 关系。
// 逐槽 1 字节 → 不同槽位不共享缓存行，不存在位图那种"同 word 互相覆盖"
// 的丢失更新问题（并发重复释放至多漏检一次，不会误伤合法释放）。
static inline bool kmm_v4_slab_is_freed(kmm_slab_level_t* lv, size_t slot) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    return __atomic_load_n(&lv->fmark[slot], __ATOMIC_RELAXED) != 0;
#else
    return lv->fmark[slot] != 0;
#endif
}

// 内部：标记槽位"已释放"（free 时调用）
static inline void kmm_v4_slab_set_freed(kmm_slab_level_t* lv, size_t slot) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    __atomic_store_n(&lv->fmark[slot], (uint8_t)1, __ATOMIC_RELAXED);
#else
    lv->fmark[slot] = 1;
#endif
}

// 内部：清"已释放"标记（分配时清；flush 归还时清）
static inline void kmm_v4_slab_clear_freed(kmm_slab_level_t* lv, size_t slot) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    __atomic_store_n(&lv->fmark[slot], (uint8_t)0, __ATOMIC_RELAXED);
#else
    lv->fmark[slot] = 0;
#endif
}

// V5 Phase 5：debug 构建下释放时毒化槽位（0xDD），UAF 读会看到可辨识填充；
// 下次分配由 alloc 侧按需写内容覆盖。release 构建零成本（编译为空）。
static inline void kmm_v4_slab_debug_poison(kmm_slab_level_t* lv, size_t slot, size_t bucket_size) {
#if KMM_V4_DEBUG_MODE
    if (lv->slots != NULL) {
        memset(lv->slots + slot * bucket_size, 0xDD, bucket_size);
    }
#else
    (void)lv; (void)slot; (void)bucket_size;
#endif
}

// Slab 桶。**热区分区**是刻意的：释放路径在桶缓存未命中时会扫全部 50 个桶，
// 每次扫描只应碰每个桶的第一条 cache line——桶若摊得太宽（级描述符内联
// 在桶里），扫描就会退化成 L2 往返（50 桶 × 7 行 = 22KB，装不进 L1）。
// 因此：level 0 的描述符 + 计数元数据放热区（首条 cache line），
// 补充区描述符（level 1+）与 level 0 位图放冷区。
typedef struct {
    kmm_slab_level_t level0;                       // level 0（热）
    uint8_t*  level0_end;                 // level 0 区间上界（热：扫描路径两次比较即可排除）
    size_t level0_state;                  // level 0 就绪标志：0=未初始化 1=初始化中 2=就绪
    size_t bucket_size;                   // 本桶的 size class
    size_t level_count;                   // 已用级数（>=1；发布后只增不减，原子读）
    size_t cur_level;                     // 当前分配级（原子访问）
    size_t total_slots;                   // 全部级总槽位容量（统计用）
    kmm_slab_level_t extra[KMM_V4_SLAB_MAX_LEVELS - 1]; // level 1.. 的补充区（冷）
    kmm_slab_word_t bitmap0[KMM_V4_SLAB_BITMAP_WORDS];  // level 0 位图（热：CAS 目标，8 字节对齐）
    uint8_t  fmark0[KMM_V4_SLAB_SLOTS];               // level 0 逐槽"已释放"标记（冷）
} kmm_slab_bucket_t;

// 内部：level 0 是否已就绪（桶的槽位内存已分配并发布）。
// 用状态位而不是"slots != NULL"：桶的懒分配必须**独占**——两个线程同时
// 准备同一个桶时，双检（load 后 store）会互相覆盖对方的槽位内存，
// 于是位图与内存对不上（同一槽位号落在两块内存上）→ 已释放的槽位
// 永远清不掉、活对象被复用。
static inline bool kmm_v4_slab_level0_ready(const kmm_slab_bucket_t* b) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    return __atomic_load_n(&b->level0_state, __ATOMIC_ACQUIRE) == 2;
#else
    return b->level0_state == 2;
#endif
}

// 内部：取某级的描述符（level 0 在热区，level>0 在冷区）
static inline kmm_slab_level_t* kmm_v4_slab_level(kmm_slab_bucket_t* b, size_t L) {
    return (L == 0) ? &b->level0 : &b->extra[L - 1];
}
static inline const kmm_slab_level_t* kmm_v4_slab_level_c(const kmm_slab_bucket_t* b, size_t L) {
    return (L == 0) ? &b->level0 : &b->extra[L - 1];
}

// Survivor 段状态
typedef struct {
    kmm_slab_bucket_t buckets[KMM_V4_SLAB_BUCKETS];  // slab 桶数组
    // 大对象区（≥2KB）走 bump，仅靠 rewind 回收
    uint8_t* large_base;
    size_t   large_capacity;
#if KMM_THREAD_SAFETY_LEVEL >= 1
    KMM_ATOMIC_TYPE large_offset;
#else
    size_t   large_offset;
#endif
    bool     initialized;
} kmm_survivor_state_t;

// Survivor checkpoint（不透明令牌）
typedef struct {
    size_t _large_offset;  // checkpoint 时的大对象区 offset（slab 桶 per-slot 回收，不回卷）
} kmm_survivor_checkpoint_t;

// Survivor 段全局状态（定义在 .c 中）
extern kmm_survivor_state_t g_kmm_v4_survivor;

// 懒初始化的发布/读取：initialized 用 release/acquire 配对，
// 保证"看到 initialized==true"必然也能看到完整的桶元数据
// （否则读到的 bucket_size 可能还没写 → 落错 size class）。
static inline bool kmm_v4_survivor_initialized(void) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    return __atomic_load_n(&g_kmm_v4_survivor.initialized, __ATOMIC_ACQUIRE);
#else
    return g_kmm_v4_survivor.initialized;
#endif
}
static inline void kmm_v4_survivor_mark_initialized(void) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    __atomic_store_n(&g_kmm_v4_survivor.initialized, true, __ATOMIC_RELEASE);
#else
    g_kmm_v4_survivor.initialized = true;
#endif
}
static inline void kmm_v4_survivor_mark_uninitialized(void) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    __atomic_store_n(&g_kmm_v4_survivor.initialized, false, __ATOMIC_RELEASE);
#else
    g_kmm_v4_survivor.initialized = false;
#endif
}

// 大对象区内存基址（slab 桶内存从 .c 中按需分配）
// 对象大小查询：两种池口径都提供（slab 精确档 / 页式请求大小；未知=0）。
extern size_t kmm_v4_size_of(const void* ptr);
// span 登记表定位（O(log R)）：命中返回 1 并输出桶/级；未命中返回 0。
extern int kmm_v4_span_locate(const void* ptr, int* bucket_idx, size_t* level_idx);
#ifdef KMM_V4_STATIC_POOL
// 静态池：slab 桶 slots 内存 + 大对象区,统一从一块静态数组中划分
extern uint8_t g_kmm_v4_survivor_storage[KMM_V4_SURVIVOR_REGION_SIZE];
static inline void kmm_v4_survivor_commit(size_t needed) { (void)needed; }
#else
// 动态池（方案 A）：无大对象 bump 区；桶 slots 懒分配，超大对象页式
extern int  kmm_v4_survivor_bucket_ensure(int idx);        // 懒分配桶 slots，0=成功
extern void kmm_v4_survivor_ensure_init(void);            // 懒初始化（双检锁，多线程安全）
extern int  kmm_v4_survivor_bucket_grow(int idx);          // 桶满时追加补充区(level)，0=成功
extern void* kmm_v4_survivor_paged_alloc(size_t size);     // 页式分配（池化复用 + 登记）
extern bool kmm_v4_survivor_paged_free(void* ptr);         // 页式释放（O(1) 双 magic + alive CAS，池化/归还）
extern bool kmm_v4_survivor_paged_contains(const void* ptr); // 页式对象识别（O(1) magic 校验）
extern void kmm_v4_survivor_paged_purge(void);             // 销毁全部页式对象（活跃 + 池，destroy_pool）
extern void kmm_v4_survivor_slab_release(int bucket_idx, size_t slot); // 槽位入 TLS 垃圾箱（兼容）
extern void kmm_v4_survivor_flush(void);                   // 批量归还垃圾箱槽位
extern void kmm_v4_survivor_commit(size_t needed);         // 兼容保留（no-op）

// ---- TLS 垃圾箱（延迟批量归还 slab 槽位，header 内联访问消除跨 TU 调用）----
typedef struct {
    int    bucket;   // 桶下标
    uint32_t level;  // 桶内级号（level 0 = 初始区）
    uint32_t slot;   // 本级内槽位下标
} kmm_garbage_entry_t;

#define KMM_V4_GARBAGE_CAP 4096   // 垃圾箱容量（槽位数），满则 flush
// 小批量逐槽阈值。桶满时的主动归还（见 kmm_v4_alloc_global）一次可达数百槽，
// 逐槽清除 = 每槽一次原子 CAS；按桶聚合后 49 桶 × 4 word 即可清完，故阈值取
// 128：函数出口 rewind 的常见 1~16 槽仍走逐槽（省掉聚合用的栈数组 memset），
// 成百的批量走聚合并把原子操作摊到每 word 一次。
#define KMM_V4_FLUSH_SMALL_N 128

extern KMM_TLS kmm_garbage_entry_t g_kmm_garbage[KMM_V4_GARBAGE_CAP];
extern KMM_TLS size_t              g_kmm_garbage_count;
#endif

// ==================== 批量分配 API ====================

// kmm_v4_bump: 批量分配，从 per-thread heap 推进 offset
// 用于编译器将同一 scope 内的多次 malloc 合并为一次分配
#ifndef KMM_V4_BUMP_IMPL
static inline void* kmm_v4_bump(size_t total_size) {
    const size_t mask = KMM_V4_ALIGNMENT - 1;
    // D3 修复：对齐前检查 total_size + mask 溢出
    if (KMM_V4_UNLIKELY(total_size == 0 || total_size > SIZE_MAX - mask)) return NULL;
    size_t aligned_size = (total_size + mask) & ~mask;

    // 快速路径：从 per-thread heap 分配（无原子操作）
    if (KMM_V4_LIKELY(aligned_size <= g_kmm_v4_thread_heap.capacity - g_kmm_v4_thread_heap.offset)) {
        uint8_t* ptr = g_kmm_v4_thread_heap.base + g_kmm_v4_thread_heap.offset;
        g_kmm_v4_thread_heap.offset += aligned_size;
        return ptr;
    }

    // thread heap 耗尽，尝试 refill
    if (KMM_V4_LIKELY(kmm_v4_thread_heap_refill(aligned_size) != NULL)) {
        if (KMM_V4_LIKELY(aligned_size <= g_kmm_v4_thread_heap.capacity - g_kmm_v4_thread_heap.offset)) {
            uint8_t* ptr = g_kmm_v4_thread_heap.base + g_kmm_v4_thread_heap.offset;
            g_kmm_v4_thread_heap.offset += aligned_size;
            return ptr;
        }
    }

    return NULL;
}
#endif

// kmm_v4_offset_save: 保存当前 thread heap offset（用于 scope 优化）
// 修复 #19：只保存 per-thread heap offset，不碰全局 offset
#ifndef KMM_V4_OFFSET_SAVE_IMPL
static inline size_t kmm_v4_offset_save(void) {
    return g_kmm_v4_thread_heap.offset;
}
#endif

// kmm_v4_offset_restore: 恢复 thread heap offset（scope 回退）
// 修复 #19：只恢复 per-thread heap offset，不影响其他线程
// 注意：本函数**无 refill 保护**。若 save/restore 区间内发生 thread_heap_refill，
// base 已变、旧 offset 属于已废弃的旧 TLAB，直接写回会把 bump 指针回卷进新
// TLAB，覆盖 refill 之后分配的存活对象。新代码请一律改用下面的
// kmm_v4_mark_save / kmm_v4_mark_restore（base 感知版本）。
#ifndef KMM_V4_OFFSET_RESTORE_IMPL
static inline void kmm_v4_offset_restore(size_t saved) {
    g_kmm_v4_thread_heap.offset = saved;
}
#endif

// ==================== base 感知的 mark save/restore ====================
// 与 scope push/pop 语义等价（退出区间时回卷 thread heap offset 回收区间内分配），
// 但 mark 保存在 **C 栈局部变量** 中，不占用 g_kmm_v4_scope_stack 的定长槽位，
// 因此不受 KMM_V4_MAX_SCOPE_DEPTH 约束：递归/深层嵌套不再触发作用域栈溢出 abort。
//
// 相对 kmm_v4_offset_save/restore 补上 refill 保护：restore 时校验 base，
//   - base 未变   → 精确回卷 offset；
//   - base 已变（区间内 refill 过）→ 沿用 scope_pop 的 Bug A 修复：保留新 TLAB、
//     置 offset=0，避免把指针回卷进新 TLAB 踩坏存活对象。
typedef struct {
    uint8_t* base;
    size_t   offset;
} kmm_v4_mark_t;

#ifndef KMM_V4_MARK_IMPL
static inline kmm_v4_mark_t kmm_v4_mark_save(void) {
    kmm_v4_mark_t m;
    m.base   = g_kmm_v4_thread_heap.base;
    m.offset = g_kmm_v4_thread_heap.offset;
    return m;
}

static inline void kmm_v4_mark_restore(kmm_v4_mark_t m) {
    if (KMM_V4_LIKELY(g_kmm_v4_thread_heap.base == m.base)) {
        g_kmm_v4_thread_heap.offset = m.offset;
    } else {
        // 区间内发生过 refill（或 m.base 为 NULL）：交给 TLAB 登记表。
        // 旧实现只把当前 TLAB offset 置 0，保存 base 指向的旧 TLAB 从此
        // 被永久弃用；kmm_v4_tlab_restore_to 会重新激活它，并把当前已
        // 整体死亡的 TLAB 放入 free_list 供后续 refill 复用。
        kmm_v4_tlab_restore_to(m.base, m.offset);
    }
}
#endif

// ==================== 全局幸存段分配 + 提升（survivor）API ====================
// 修复 #25：SOR 跨作用域所有权提升。
// 方案 A：slab 分配器，per-object free。
// kmm_v4_promote：把对象从当前作用域段"提升"到幸存段（分配 + 拷贝）。
// 用于 SOR 在 yield/extract/return 边界实现真正的跨作用域所有权转移。

// 内部：由 bucket index 计算 size class（档位表）
// 动态池小档 idx 0..10：8..2048，2 倍档基础上补 48、384 两个 1.5x 档；
// 动态池密档 idx>=11：区间 [2^k, 2^k·2) 内 4 档插值 B·(4+i)/4。
// 静态池（freestanding）保持 8..2048 九档 2 倍递增不变。
static inline size_t kmm_v4_slab_bucket_size(int idx) {
#ifdef KMM_V4_STATIC_POOL
    return (size_t)KMM_V4_SLAB_MIN_SIZE << idx;
#else
    static const size_t small[11] =
        { 8, 16, 32, 48, 64, 128, 256, 384, 512, 1024, 2048 };
    if (idx <= 10) return small[idx];
    int q = idx - 10;       // 密档 q=1..39
    int k = 11 + q / 4;     // k=11..20，对应 2K..1M 区间
    int i = q % 4;          // 区间内插值 0..3
    return ((size_t)1 << (k - 2)) * (size_t)(4 + i);
#endif
}

// 内部：每档槽位数（小档密、大档少，控制单桶内存）
// 小档（≤2KB）256 槽：承接连续数百~数千个小对象（如 20 万个 16B 节点的
// nodes 负载），避免高频分配 fallback 到页式慢路径；桶懒分配，未用档不占内存。
//
// 中/大档（>2KB）按 level0 字节预算定槽位：某档首次触达时懒分配一次性提交
// slots × bucket_size，槽位数与档宽相乘才是真实驻留。旧实现中档固定 256 槽，
// 一个 44KB 请求落入 48K 密档 → 49152×256 = 12MB 立即提交（spectral-norm
// 仅 3 个 44KB 向量实测 RSS 14.5MB 的根因；1M 档 8 槽同理提交 8MB）。
// 预算 256KB 后：4K 档 64 槽、48K/64K 档 4 槽、128K 档 2 槽、≥256K 档 1 槽。
// 批量场景由逐级翻倍增长（kmm_v4_slab_level_slots）按需扩容承接，总容量
// 达到 256 槽等效不劣于旧实现，只是分多次 grow（一次性成本，换按需驻留）。
//
// 槽位必须取 2 的幂：kmm_v4_slab_level_slots 从 base_slots 逐级翻倍后向下
// 取整到 2 的幂，非 2 的幂 base 会让下一级槽位回缩，槽位利用率下降。
#define KMM_V4_SLAB_LEVEL0_BUDGET (256 * 1024)
static inline size_t kmm_v4_slab_slots_for(size_t bucket_size) {
    if (bucket_size <= KMM_V4_SLAB_MAX_SIZE) return KMM_V4_SLAB_SLOTS;   // 256
    size_t by_budget = KMM_V4_SLAB_LEVEL0_BUDGET / bucket_size;
    size_t p = 1;                                                        // 保底 1 槽
    while ((p << 1) != 0 && (p << 1) <= by_budget) p <<= 1;
    return p;
}

// 内部：选 bucket index（size→bucket），返回桶下标，超限返回 -1
// 动态池：≤1MB 走密档 slab；>1MB 返回 -1 由调用方走页式分配。
// O(1)：小档 ceil(log2(size))-3（clz 位长），中档 floor(log2(size)) 定位区间。
static inline int kmm_v4_slab_bucket_index(size_t size) {
    if (size == 0) return -1;
#ifdef KMM_V4_STATIC_POOL
    if (size > KMM_V4_SLAB_MAX_SIZE) return -1;
    if (size <= KMM_V4_SLAB_MIN_SIZE) return 0;
    // 2 倍档：idx = ceil(log2(size)) - 3 = 位长(size-1) - 3。
    // 位长 = 64 - clzll（clzll 是前导零数），不能用 63 - clzll
    // （那是最高位索引）：差 1 会让 16B 请求落入 8B 档、64B 落入 32B 档，
    // 写第 2 个 8 字节时越界覆盖相邻槽（16B slot 并发场景实测错位）。
    return (int)((sizeof(size_t) * 8) - __builtin_clzll((unsigned long long)(size - 1))) - 3;
#else
    // 小档区 idx 0..10（含 48/384 插值）：显式边界，O(1) 且无 clz off-by-one
    if (size <= 8)    return 0;
    if (size <= 16)   return 1;
    if (size <= 32)   return 2;
    if (size <= 48)   return 3;
    if (size <= 64)   return 4;
    if (size <= 128)  return 5;
    if (size <= 256)  return 6;
    if (size <= 384)  return 7;
    if (size <= 512)  return 8;
    if (size <= 1024) return 9;
    if (size <= KMM_V4_SLAB_MAX_SIZE) return 10;
    if (size > KMM_V4_SLAB_PAGED_THRESHOLD) return -1;  // 页式
    // 密档：k = floor(log2(size))（B=2^k ≤ size，k≥11），区间内 4 档插值
    int k = (int)((sizeof(size_t) * 8 - 1) - __builtin_clzll((unsigned long long)size));
    size_t B = (size_t)1 << k;
    size_t step = B / 4;
    size_t i = (size - B + step - 1) / step;  // ceil((size-B)/step)，0..4
    if (i > 3) { k++; i = 0; }                // 落入区间端点 → 下一区间首档
    return 9 + (k - 11) * 4 + (int)i + 1;     // 旧编号 +1 对齐新小档表
#endif
}

// ---- 桶元数据的原子访问（level_count / cur_level 跨线程共享）----
static inline size_t kmm_v4_slab_level_count(kmm_slab_bucket_t* bucket) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    return __atomic_load_n(&bucket->level_count, __ATOMIC_ACQUIRE);
#else
    return bucket->level_count;
#endif
}
static inline void kmm_v4_slab_set_level_count(kmm_slab_bucket_t* bucket, size_t v) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    __atomic_store_n(&bucket->level_count, v, __ATOMIC_RELEASE);
#else
    bucket->level_count = v;
#endif
}
static inline size_t kmm_v4_slab_cur_level(kmm_slab_bucket_t* bucket) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    return __atomic_load_n(&bucket->cur_level, __ATOMIC_RELAXED);
#else
    return bucket->cur_level;
#endif
}
static inline void kmm_v4_slab_set_cur_level(kmm_slab_bucket_t* bucket, size_t v) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    __atomic_store_n(&bucket->cur_level, v, __ATOMIC_RELAXED);
#else
    bucket->cur_level = v;
#endif
}

// 内部：某一级(level)的槽位数。level 0 = 基准档槽位数；level L 按 2^L 几何
// 增长，并受单级槽位上限(1M)与单级字节上限(64MB)约束。
// 几何级数保证"级数"随对象数对数增长——2^L 相比 4^L 级数更多（12 级上限
// 内总容量更大），但**容量过冲上界从 x4 降到 x2**：刚扩完一级时预留最多
// 是需求的 2 倍。实测 20 万对象场景 heap 开销 x1.83 → x1.40。
// 指针定位走 span 登记表的二分查找，级数增加对定位成本影响 O(log 级数)。
// ⚠ 结果恒为 2 的幂：分配热路径用掩码代替取模（省一次整数除法）。
static inline size_t kmm_v4_slab_level_slots(size_t bucket_size, size_t base_slots, int level) {
    if (level <= 0) return base_slots;
    size_t slots = base_slots;
    for (int i = 0; i < level; i++) {
        if (slots >= KMM_V4_SLAB_MAX_LEVEL_SLOTS / 2) {
            slots = KMM_V4_SLAB_MAX_LEVEL_SLOTS;
            break;
        }
        slots *= 2;
    }
    if (slots > KMM_V4_SLAB_MAX_LEVEL_SLOTS) slots = KMM_V4_SLAB_MAX_LEVEL_SLOTS;
    size_t max_by_bytes = (size_t)(KMM_V4_SLAB_MAX_LEVEL_BYTES / (bucket_size ? bucket_size : 1));
    if (max_by_bytes < 1) max_by_bytes = 1;
    if (slots > max_by_bytes) slots = max_by_bytes;
    // 向下取整到 2 的幂（掩码寻址的前提）
    size_t p = 1;
    while ((p << 1) != 0 && (p << 1) <= slots) p <<= 1;
    return p;
}

// 内部：从指定级分配一个槽位，返回槽位指针，本级已满返回 NULL
//
// 两条路径：
//  A. 快路径（占绝大多数，内联）：命中 hint 指向的槽位 → 1 次 load + 1 次 CAS，
//     与旧实现逐槽扫描同构，指令数基本持平（无回归）。
//  B. 慢路径（不内联）：hint 槽已被占用 → **逐 word** 扫描（成本 O(slots/64)，
//     而非旧实现的 O(slots)）。
// 满级判定完全来自位图（唯一真相源），不依赖任何计数器——多线程下计数器
// 漂移会把"还有空位"的级误判成已满，触发无谓的级增长（内存只涨不落）。
//
// ⚠ 慢路径必须独立成函数（不内联）：快路径只有十几条指令，内联后每次分配
// 只剩一次 CAS；慢路径带循环，内联进来会把分配点的指令缓存 footprint 撑大，
// 实测反而更慢（20M 次分配多耗 ~90ms）。

// 慢路径：hint 槽已被占用时，逐 word 扫描本级找空位。
static __attribute__((noinline)) void* kmm_v4_slab_alloc_from_level_slow(kmm_slab_level_t* lv,
                                                                        size_t bucket_size) {
    const size_t n = lv->slots_count;
    const size_t nmask = n - 1;          // n 恒为 2 的幂（见 level_slots）
    const size_t words = (n + 63) / 64;
    // words 恒为 2 的幂（n 是 2 的幂 → ceil(n/64) 也是 2 的幂）→ 用掩码环形
    // 扫描，**不能写成 % words**：运行期整数除法一次 20~40 周期，在
    // "hint 槽已被占用"的常态路径上直接吃掉整个分配优势。
    const size_t wmask = words - 1;
    // 末位 word 的有效位掩码（n 不是 64 的倍数时，高位是无效槽位）
    const uint64_t last_mask = (n % 64) ? (((uint64_t)1 << (n % 64)) - 1) : ~(uint64_t)0;
#if KMM_THREAD_SAFETY_LEVEL >= 1
    const size_t hint = __atomic_load_n(&lv->free_hint, __ATOMIC_RELAXED);
#else
    const size_t hint = 0;
#endif
    const size_t w0 = (hint & nmask) / 64;
    for (size_t k = 0; k < words; k++) {
        const size_t w = (w0 + k) & wmask;
        // 同一 word 内重试若干次：CAS 失败说明有并发抢占，重读该 word 再试
        for (int tries = 0; tries < 8; tries++) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
            uint64_t old = __atomic_load_n(&lv->bitmap[w], __ATOMIC_RELAXED);
#else
            uint64_t old = lv->bitmap[w];
#endif
            uint64_t avail = ~old;
            if (w == words - 1) avail &= last_mask;
            if (avail == 0) break;   // 该 word 已满 → 下一个 word
            const size_t bit_idx = (size_t)__builtin_ctzll((unsigned long long)avail);
            const uint64_t bit = (uint64_t)1 << bit_idx;
#if KMM_THREAD_SAFETY_LEVEL >= 1
            uint64_t neu = old | bit;
            if (__atomic_compare_exchange_n(&lv->bitmap[w], &old, neu, 1,
                                            __ATOMIC_ACQ_REL, __ATOMIC_RELAXED)) {
                const size_t slot = w * 64 + bit_idx;
                __atomic_store_n(&lv->free_hint, slot + 1, __ATOMIC_RELAXED);
                kmm_v4_slab_clear_freed(lv, slot);
                if (KMM_V4_UNLIKELY(!kmm_v4_slab_alloc_state_guard(lv, w, bit))) {
                    return NULL;  // 级正在 retire：撤销并失败
                }
                return lv->slots + slot * bucket_size;
            }
            // CAS 失败：重读该 word 重试
#else
            lv->bitmap[w] = old | bit;
            const size_t slot = w * 64 + bit_idx;
            lv->free_hint = slot + 1;
            kmm_v4_slab_clear_freed(lv, slot);
            return lv->slots + slot * bucket_size;
#endif
        }
    }
    return NULL;  // 本级已满
}

// 快路径 + 慢路径兜底（快路径内联进分配点）
static KMM_V4_SLAB_ALWAYS_INLINE void* kmm_v4_slab_alloc_from_level(kmm_slab_level_t* lv,
                                                                    size_t bucket_size) {
    const size_t n = lv->slots_count;
    if (KMM_V4_UNLIKELY(n == 0)) return NULL;
    const size_t nmask = n - 1;          // n 恒为 2 的幂（见 level_slots）
#if KMM_THREAD_SAFETY_LEVEL >= 1
    const size_t hint = __atomic_load_n(&lv->free_hint, __ATOMIC_RELAXED);
#else
    const size_t hint = 0;
#endif
    const size_t slot = hint & nmask;
    const size_t word = slot / 64;
    const uint64_t bit = (uint64_t)1 << (slot % 64);
#if KMM_THREAD_SAFETY_LEVEL >= 1
    uint64_t old = __atomic_load_n(&lv->bitmap[word], __ATOMIC_RELAXED);
    if (!(old & bit)) {
        uint64_t neu = old | bit;
        if (__atomic_compare_exchange_n(&lv->bitmap[word], &old, neu, 1,
                                        __ATOMIC_ACQ_REL, __ATOMIC_RELAXED)) {
            __atomic_store_n(&lv->free_hint, slot + 1, __ATOMIC_RELAXED);
            kmm_v4_slab_clear_freed(lv, slot);
            if (KMM_V4_UNLIKELY(!kmm_v4_slab_alloc_state_guard(lv, word, bit))) {
                return NULL;  // 级正在 retire：撤销并失败（换级重试）
            }
            return lv->slots + slot * bucket_size;
        }
    }
#else
    uint64_t old = lv->bitmap[word];
    if (!(old & bit)) {
        lv->bitmap[word] = old | bit;
        lv->free_hint = slot + 1;
        kmm_v4_slab_clear_freed(lv, slot);
        return lv->slots + slot * bucket_size;
    }
#endif
    return kmm_v4_slab_alloc_from_level_slow(lv, bucket_size);
}

// 内部：从指定桶分配一个槽位（按级遍历：当前级 → 后续补充区），全满返回 NULL
// 慢路径（不内联）：level 0 已满且桶已增长 → 在补充区里找空位。
// 独立成函数是为了让分配点只保留"level 0 一次 CAS"的紧凑代码——
// 把它内联进分配点会撑大指令缓存 footprint，实测反而更慢。
static __attribute__((noinline)) void* kmm_v4_slab_alloc_from_levels(kmm_slab_bucket_t* bucket,
                                                                      size_t cur) {
    const size_t lc = kmm_v4_slab_level_count(bucket);
    if (lc == 0) return NULL;
    // 第一遍：cur 及以上（常态：cur 是最近有货的级）
    for (size_t L = (cur > 0) ? cur : 1; L < lc; L++) {
        void* p = kmm_v4_slab_alloc_from_level(kmm_v4_slab_level(bucket, L), bucket->bucket_size);
        if (p) {
            kmm_v4_slab_set_cur_level(bucket, L);
            return p;
        }
    }
    // 第二遍（仅第一遍全满时）：复扫 level 0..cur-1。此前 cur 以下级的空槽
    // 永不复用——churn 负载下每轮都可能扩一级（2^L 时实测 RSS 翻倍）。
    // 本函数是 noinline 慢路径，第二遍只在"全满"时才付出扫描成本。
    void* p0 = kmm_v4_slab_alloc_from_level(&bucket->level0, bucket->bucket_size);
    if (p0) {
        kmm_v4_slab_set_cur_level(bucket, 0);
        return p0;
    }
    for (size_t L = 1; L < cur && L < lc; L++) {
        void* p = kmm_v4_slab_alloc_from_level(kmm_v4_slab_level(bucket, L), bucket->bucket_size);
        if (p) {
            kmm_v4_slab_set_cur_level(bucket, L);
            return p;
        }
    }
    return NULL;  // 全级已满（调用方负责增长）
}

static inline void* kmm_v4_slab_alloc_from_bucket(kmm_slab_bucket_t* bucket) {
    // 热路径：桶未增长时只有 level 0，一次 cur_level 读 + 一次 level 0 分配。
    // （不读 level_count：它只在"桶已增长"时才需要。）
    const size_t cur = kmm_v4_slab_cur_level(bucket);
    if (KMM_V4_LIKELY(cur == 0)) {
        void* p = kmm_v4_slab_alloc_from_level(&bucket->level0, bucket->bucket_size);
        if (KMM_V4_LIKELY(p != NULL)) return p;
    }
    return kmm_v4_slab_alloc_from_levels(bucket, cur);
}

// 内部：由「桶内偏移」求槽位号；未落在槽位边界返回 SIZE_MAX。
// 槽位判定走「2 的幂 → 掩码 + 移位」快路径：idx<9 的 8..2048 档全是 2 的幂，
// 也正是热点档；密档大对象（2560 以上，步长 B/4）保留一次除法。
// 每次分配/释放省掉一次运行期整数除法（x86 div 约 20-40 周期）。
// ⚠ always_inline：释放路径在桶缓存未命中时要扫全部 50 个桶，这段代码
// 必须内联进扫描循环，否则每次释放多出 50 次函数调用开销（实测 +14ns/op）。

static KMM_V4_SLAB_ALWAYS_INLINE size_t kmm_v4_slab_slot_index(size_t bs, size_t offset) {
    if (KMM_V4_LIKELY((bs & (bs - 1)) == 0)) {   // 2 的幂
        const size_t bmask = bs - 1;
        if (offset & bmask) return SIZE_MAX;      // 未落在槽位边界
        return offset >> __builtin_ctzll((unsigned long long)bs);
    }
    const size_t slot = offset / bs;
    return (slot * bs == offset) ? slot : SIZE_MAX;
}

// 内部：ptr 在某一级内的槽位号；不属于该级返回 SIZE_MAX
static inline size_t kmm_v4_slab_level_slot_of(const kmm_slab_level_t* lv, size_t bucket_size, const void* ptr) {
    if (lv->slots == NULL) return SIZE_MAX;
    const size_t bs = bucket_size;
    if (KMM_V4_UNLIKELY(bs == 0)) return SIZE_MAX;
    const size_t offset = (size_t)((const uint8_t*)ptr - lv->slots);
    if (offset >= lv->slots_count * bs) return SIZE_MAX;
    return kmm_v4_slab_slot_index(bs, offset);
}

// 内部：ptr 在 level 0（初始区）内的槽位号；不属于返回 SIZE_MAX。
// 释放路径的主力判定：绝大多数对象都在 level 0，一条区间比较 + 一次
// 掩码/移位即可定位，**不触碰任何补充区元数据**。
static KMM_V4_SLAB_ALWAYS_INLINE size_t kmm_v4_slab_level0_slot(const kmm_slab_bucket_t* b, const void* ptr) {
    // 就绪标志（acquire）：确保同时可见 slots / level0_end（发布者在
    // 写完两者后才 release 置位）
    if (KMM_V4_UNLIKELY(!kmm_v4_slab_level0_ready(b))) return SIZE_MAX;
#if KMM_THREAD_SAFETY_LEVEL >= 1
    const uint8_t* s = b->level0.slots;
#else
    const uint8_t* s = b->level0.slots;
#endif
    // 区间判定用预置的上界（level0_end）：两次比较即可排除，
    // 免掉"槽位数 × size class"的一次乘法与两次访存。
    // 与 slots 同为原子访问：level0_end 由桶懒分配线程写、由释放线程读，
    // 两者靠 slots 的 release/acquire 配对发布，但原子访问才能让
    // 数据竞争检测器（TSan）看清这条 happens-before 链。
#if KMM_THREAD_SAFETY_LEVEL >= 1
    const uint8_t* e = __atomic_load_n(&b->level0_end, __ATOMIC_ACQUIRE);
#else
    const uint8_t* e = b->level0_end;
#endif
    if ((const uint8_t*)ptr < s || (const uint8_t*)ptr >= e) return SIZE_MAX;
    const size_t bs = b->bucket_size;
    if (KMM_V4_UNLIKELY(bs == 0)) return SIZE_MAX;
    return kmm_v4_slab_slot_index(bs, (size_t)((const uint8_t*)ptr - s));
}

// 内部：桶内定位结果（命中：level + 槽位号；未命中：slot == SIZE_MAX）。
// 用 16 字节结构体返回（寄存器返回），**不用出参指针**——出参会被编译器
// 强制落到栈内存，在释放热路径上凭空多出一次内存写 + 一次读。
typedef struct {
    size_t level;
    size_t slot;
} kmm_slab_hit_t;

// 内部：在桶内定位 ptr 所属的级与槽位。pref 级优先（TLS 缓存的最近命中级，
// 顺序分配/释放的负载命中率极高）；未命中再逐级扫描（级数 ≤ 12）。
static inline kmm_slab_hit_t kmm_v4_slab_bucket_locate(kmm_slab_bucket_t* bucket, const void* ptr,
                                                        size_t pref) {
    kmm_slab_hit_t miss = { 0, SIZE_MAX };
    // 最快失败：未初始化的桶。50 档里通常只用几档，释放路径在桶缓存未命中
    // 时会扫全部 50 个桶——这一条必须只有一次内存读（与旧实现同构），
    // 否则每次多几次访存就是每次释放多几纳秒。
    if (KMM_V4_UNLIKELY(bucket->level0.slots == NULL)) return miss;
    const size_t lc = kmm_v4_slab_level_count(bucket);
    if (lc == 0) return miss;
    if (pref < lc) {
        size_t slot = kmm_v4_slab_level_slot_of(kmm_v4_slab_level(bucket, pref), bucket->bucket_size, ptr);
        if (slot != SIZE_MAX) { kmm_slab_hit_t h = { pref, slot }; return h; }
    }
    for (size_t L = 0; L < lc; L++) {
        if (L == pref) continue;
        size_t slot = kmm_v4_slab_level_slot_of(kmm_v4_slab_level(bucket, L), bucket->bucket_size, ptr);
        if (slot != SIZE_MAX) { kmm_slab_hit_t h = { L, slot }; return h; }
    }
    return miss;
}

// ---- 重复释放检测（security-review §2.5 / P3） ----
//
// 重复释放计数：发布期只计数并**拒绝这次释放**（不压垃圾箱、不清位图，
// 因此不会把在用槽位误清成空闲）；调试期（KMM_V4_DEBUG_MODE）额外 fail-fast
// ——重复释放是调用方的逻辑错误，继续跑只会把错误推迟到更难查的地方。
extern KMM_ATOMIC_TYPE g_kmm_v4_double_free_count;
// 重复释放的处理策略：1 = 立即 abort（调试期默认，fail-fast）；0 = 只计数并拒绝。
// 测试可以临时置 0 以便断言"重复释放被拒绝"而不是被 abort 掉。
extern int kmm_v4_double_free_abort;

static inline void kmm_v4_double_free_report(void* ptr) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    KMM_ATOMIC_FETCH_ADD(g_kmm_v4_double_free_count, 1);
#else
    g_kmm_v4_double_free_count++;
#endif
#if KMM_V4_DEBUG_MODE
    if (kmm_v4_double_free_abort) {
#if defined(KAULA_FREESTANDING) || defined(KMM_V4_STATIC_POOL)
        (void)ptr;
        __builtin_trap();
#else
        fflush(stdout);
        fprintf(stderr, "KMM FATAL: double free of %p (already freed)\n", ptr);
        abort();
#endif
    }
#else
    (void)ptr;
#endif
}

//
// 动态池的 slab free 是**延迟归还**：free 时不立即清占用位，而是把槽位压进
// TLS 垃圾箱，flush 时才批量归还。于是"同一指针 free 两次"会把同一个槽位
// 压进垃圾箱两次：flush 时位图被清零两次 → 若期间该槽位已被重新发放，
// 第二次清零会把**在用对象**的槽位标成空闲 → 同一槽位被发给两个对象
// （静默内存损坏）。
//
// 修法：给每级加一张逐槽的"已释放"标记（fmark，1 字节/槽）：
//   - 标记语义 = "自该槽位上次被分配以来，已被 free 过"。
//   - 分配：发放槽位时清标记（该槽位现在是"活着"的）。
//   - free：标记已置位 ⇒ 同一指针被 free 两次 ⇒ **拒绝这次 free**
//     （不压垃圾箱、不清位图 → 槽位不会被归还两次 → 不会被发给两个对象）。
//   - flush：只清占用位（归还槽位），**不动标记**——标记由下次分配清，
//     这样 flush 路径不必逐槽写标记（省一次写），且"释放过但还没被重新
//     分配"的槽位在标记上仍可辨识。
//   - 静态池（freestanding）free 是立即归还，占用位本身就是状态：位已清
//     ⇒ 重复释放，同样拒绝。
// 逐槽 1 字节 + relaxed 原子读写（x86 上就是普通 load/store，无 CAS）：
// 释放热路径不引入任何 lock 前缀指令，也不在同 word 上互相覆盖。
//
// 已知边界（无法在没有 per-object header 的前提下消除）：槽位被回收并
// 重新发放后，**陈旧指针**的再次 free 与"对新持有者的合法 free"在分配器
// 看来完全一样，无法区分——这需要对象头里的 generation 号，超出本次范围。

// ---- kmm_v4_free（no-op）的重复释放检测（调试期）----
//
// kmm_v4_free 是显式 no-op：池按作用域回收，对象并没有真的被释放。于是
// "同一指针被 free 两次"在池看来完全正常——第一次 free 什么都没做，
// 第二次也什么都没做，直到某次作用域回卷把还在用的内存一起回收（静默腐化）。
// 池无法自己发现，但**调用方**可以：这里用一张小哈希表记录"已逻辑释放"的
// 指针，重复 free 立即报出来（调试期 abort，发布期不计成本）。
//
// 配对方覆盖 kmm_v4_free 的真实使用路径：kmm_v4_malloc / kmm_v4_strdup
// 都落在 kmm_v4_alloc_auto 上，而 kmm_v4_alloc_auto 返回精确指针 →
// 地址被重新分配时能精确失效旧记录（不会把"地址复用"误报成重复释放）。
#if KMM_V4_DEBUG_MODE
extern bool kmm_v4_free_registry_check(void* ptr);   // true = 重复释放
extern void kmm_v4_free_registry_note_alloc(void* ptr); // 地址复用 → 失效旧记录
#endif

// 内部：释放指定桶中的槽位（静态池路径：立即清位图）
static inline bool kmm_v4_slab_free_from_bucket(kmm_slab_bucket_t* bucket, void* ptr) {
    kmm_slab_hit_t hit = kmm_v4_slab_bucket_locate(bucket, ptr, 0);
    if (hit.slot == SIZE_MAX) return false;
    const size_t L = hit.level;
    const size_t slot = hit.slot;
    kmm_slab_level_t* lv = kmm_v4_slab_level(bucket, L);
    size_t word = slot / 64;
    uint64_t bit = (uint64_t)1 << (slot % 64);
#if KMM_THREAD_SAFETY_LEVEL >= 1
    uint64_t old = __atomic_load_n(&lv->bitmap[word], __ATOMIC_RELAXED);
    if (!(old & bit)) {
        // 占用位已清 ⇒ 该槽位已被归还 ⇒ 重复释放
        kmm_v4_double_free_report(ptr);
        return false;
    }
    uint64_t neu = old & ~bit;
    while (!__atomic_compare_exchange_n(&lv->bitmap[word], &old, neu, 1,
                                         __ATOMIC_RELEASE, __ATOMIC_RELAXED)) {
        if (!(old & bit)) {
            kmm_v4_double_free_report(ptr);
            return false;
        }
        neu = old & ~bit;
    }
#else
    if (!(lv->bitmap[word] & bit)) {
        kmm_v4_double_free_report(ptr);
        return false;
    }
    lv->bitmap[word] &= ~bit;
#endif
    return true;
}

// 内部：判断 ptr 是否在指定桶的任一级范围内（不要求槽位对齐）
static inline bool kmm_v4_slab_bucket_contains(kmm_slab_bucket_t* bucket, const void* ptr) {
    const size_t lc = kmm_v4_slab_level_count(bucket);
    for (size_t L = 0; L < lc; L++) {
        const kmm_slab_level_t* lv = kmm_v4_slab_level(bucket, L);
        if (lv->slots == NULL) continue;
        if ((const uint8_t*)ptr >= lv->slots &&
            (const uint8_t*)ptr <  lv->slots + lv->slots_count * bucket->bucket_size) {
            return true;
        }
    }
    return false;
}

// ---- Survivor lazy init ----
// kmm_v4_alloc_global 首次调用时触发。
// 静态池：从 g_kmm_v4_survivor_storage 划分 slab 桶 + 大对象区（预分配）。
// 动态池：只初始化桶元数据（bucket_size/slots_count），slots 置 NULL，
// 首次分配时由 kmm_v4_survivor_bucket_ensure 懒分配（避免 49 档全预分配）。
static inline void kmm_v4_survivor_lazy_init(void) {
    if (kmm_v4_survivor_initialized()) return;
#ifdef KMM_V4_STATIC_POOL
    static const size_t _bucket_sizes[KMM_V4_SLAB_BUCKETS] = {8,16,32,64,128,256,512,1024,2048};
    size_t _slab_total = 0;
    for (int i = 0; i < KMM_V4_SLAB_BUCKETS; i++)
        _slab_total += _bucket_sizes[i] * KMM_V4_SLAB_SLOTS;
    size_t _off = 0;
    for (int i = 0; i < KMM_V4_SLAB_BUCKETS; i++) {
        g_kmm_v4_survivor.buckets[i].bucket_size = _bucket_sizes[i];
        g_kmm_v4_survivor.buckets[i].level0.slots = g_kmm_v4_survivor_storage + _off;
        g_kmm_v4_survivor.buckets[i].level0_end =
            g_kmm_v4_survivor.buckets[i].level0.slots + KMM_V4_SLAB_SLOTS * _bucket_sizes[i];
#if KMM_THREAD_SAFETY_LEVEL >= 1
        // 静态池：预分配，直接就绪（原子发布：并发读者用 acquire 读）
        __atomic_store_n(&g_kmm_v4_survivor.buckets[i].level0_state, 2, __ATOMIC_RELEASE);
#else
        g_kmm_v4_survivor.buckets[i].level0_state = 2;  // 静态池：预分配，直接就绪
#endif
        g_kmm_v4_survivor.buckets[i].level0.bitmap = g_kmm_v4_survivor.buckets[i].bitmap0;
        g_kmm_v4_survivor.buckets[i].level0.fmark = g_kmm_v4_survivor.buckets[i].fmark0;
        g_kmm_v4_survivor.buckets[i].level0.slots_count = KMM_V4_SLAB_SLOTS;
        g_kmm_v4_survivor.buckets[i].level0.free_hint = 0;
        g_kmm_v4_survivor.buckets[i].level_count = 1;
        g_kmm_v4_survivor.buckets[i].cur_level = 0;
        g_kmm_v4_survivor.buckets[i].total_slots = KMM_V4_SLAB_SLOTS;
        _off += _bucket_sizes[i] * KMM_V4_SLAB_SLOTS;
        memset(g_kmm_v4_survivor.buckets[i].bitmap0, 0,
               sizeof(g_kmm_v4_survivor.buckets[i].bitmap0));
        memset(g_kmm_v4_survivor.buckets[i].fmark0, 0,
               sizeof(g_kmm_v4_survivor.buckets[i].fmark0));
    }
    g_kmm_v4_survivor.large_base = g_kmm_v4_survivor_storage + _off;
    g_kmm_v4_survivor.large_capacity = KMM_V4_SURVIVOR_REGION_SIZE - _slab_total;
    g_kmm_v4_survivor.large_offset = 0;
    kmm_v4_survivor_mark_initialized();
#else
    for (int i = 0; i < KMM_V4_SLAB_BUCKETS; i++) {
        size_t bs = kmm_v4_slab_bucket_size(i);
        g_kmm_v4_survivor.buckets[i].bucket_size = bs;
        g_kmm_v4_survivor.buckets[i].level0.slots = NULL;  // 懒分配
        g_kmm_v4_survivor.buckets[i].level0_end = NULL;
#if KMM_THREAD_SAFETY_LEVEL >= 1
        __atomic_store_n(&g_kmm_v4_survivor.buckets[i].level0_state, 0, __ATOMIC_RELEASE);
#else
        g_kmm_v4_survivor.buckets[i].level0_state = 0;
#endif
        g_kmm_v4_survivor.buckets[i].level0.bitmap = g_kmm_v4_survivor.buckets[i].bitmap0;
        g_kmm_v4_survivor.buckets[i].level0.fmark = g_kmm_v4_survivor.buckets[i].fmark0;
        g_kmm_v4_survivor.buckets[i].level0.slots_count = kmm_v4_slab_slots_for(bs);
        g_kmm_v4_survivor.buckets[i].level0.free_hint = 0;
        g_kmm_v4_survivor.buckets[i].level_count = 1;
        g_kmm_v4_survivor.buckets[i].cur_level = 0;
        g_kmm_v4_survivor.buckets[i].total_slots = g_kmm_v4_survivor.buckets[i].level0.slots_count;
        memset(g_kmm_v4_survivor.buckets[i].bitmap0, 0,
               sizeof(g_kmm_v4_survivor.buckets[i].bitmap0));
        memset(g_kmm_v4_survivor.buckets[i].fmark0, 0,
               sizeof(g_kmm_v4_survivor.buckets[i].fmark0));
    }
    g_kmm_v4_survivor.large_base = NULL;
    g_kmm_v4_survivor.large_capacity = 0;
    g_kmm_v4_survivor.large_offset = 0;
    kmm_v4_survivor_mark_initialized();
#endif
}

#ifndef KMM_V4_ALLOC_GLOBAL_IMPL
#ifndef KMM_V4_STATIC_POOL
// TLS 最近分配桶缓存：分配尺寸局部性强（同函数内分配相似大小对象），
// 命中后跳过 bucket_index 计算与懒分配检查（O(1) 无分支）。
// 仅动态池使用（静态池无桶缓存路径）。
static KMM_TLS int g_survivor_alloc_bucket = -1;
#endif

static inline void* kmm_v4_alloc_global(size_t size) {
    if (KMM_V4_UNLIKELY(size == 0)) return NULL;
    // D3 修复：对齐前检查 size + mask 溢出（与 alloc_auto/bump 统一口径）
    const size_t mask = KMM_V4_ALIGNMENT - 1;
    if (KMM_V4_UNLIKELY(size > SIZE_MAX - mask)) return NULL;

    // 首次调用时懒初始化 survivor 段。
    // 动态池走 .c 里的双检锁版本（多线程同时初始化 = 数据竞争：
    // 一个线程可能看到 initialized==true 却读到尚未写完的桶元数据，
    // 落错 size class → 越界写）；静态池单线程，直接内联初始化。
#ifndef KMM_V4_STATIC_POOL
    if (KMM_V4_UNLIKELY(!kmm_v4_survivor_initialized())) {
        kmm_v4_survivor_ensure_init();
    }
#else
    if (KMM_V4_UNLIKELY(!kmm_v4_survivor_initialized())) {
        kmm_v4_survivor_lazy_init();
    }
#endif

#ifndef KMM_V4_STATIC_POOL
    // 快路径：TLS 最近桶。size 严格落在该档范围（> 上一档 && ≤ 本档）才命中，
    // 避免向上取整引入额外内部碎片；slots 已就绪则跳过懒分配检查。
    {
        int lb = g_survivor_alloc_bucket;
        if (KMM_V4_LIKELY(lb >= 0 && lb < KMM_V4_SLAB_BUCKETS)) {
            kmm_slab_bucket_t* b = &g_kmm_v4_survivor.buckets[lb];
            if (KMM_V4_LIKELY(kmm_v4_slab_level0_ready(b) && size <= b->bucket_size &&
                              (lb == 0 || size > kmm_v4_slab_bucket_size(lb - 1)))) {
                void* p = kmm_v4_slab_alloc_from_bucket(b);
                if (p) {
                    #ifdef KMM_V4_DEBUG
                    #if KMM_THREAD_SAFETY_LEVEL >= 1
                    KMM_ATOMIC_FETCH_ADD(g_kmm_v4_alloc_count, 1);
                    #else
                    g_kmm_v4_alloc_count++;
                    #endif
                    #endif
                    return p;
                }
                // 桶满：垃圾箱里可能已攒着本档的待归还槽位（分配-立即释放的
                // 典型模式）。先批量归还再重试同档，避免直接升级到更大档直至
                // 页式 malloc：全部桶槽位共 9*256+40*8=2624，小于
                // KMM_V4_GARBAGE_CAP(4096)，不主动归还则稳态必然掉进页式慢路径。
                if (KMM_V4_UNLIKELY(g_kmm_garbage_count > 0)) {
                    kmm_v4_survivor_flush();
                    p = kmm_v4_slab_alloc_from_bucket(b);
                    if (p) {
                        g_survivor_alloc_bucket = lb;  // 保持热桶
                        return p;
                    }
                }
                // 仍满：清缓存，落慢路径（同档增长 / 页式）
                g_survivor_alloc_bucket = -1;
            }
        }
    }
#endif

    // 走 slab 桶（小对象 + 大对象密档；静态池仅 ≤2048）
    int idx = kmm_v4_slab_bucket_index(size);
    if (idx >= 0) {
        kmm_slab_bucket_t* b = &g_kmm_v4_survivor.buckets[idx];
#ifndef KMM_V4_STATIC_POOL
        if (KMM_V4_UNLIKELY(!kmm_v4_slab_level0_ready(b))) {
            if (kmm_v4_survivor_bucket_ensure(idx) != 0) {
                return NULL;  // 桶懒分配失败
            }
        }
#endif
        void* p = kmm_v4_slab_alloc_from_bucket(b);
        if (p) {
            #ifndef KMM_V4_STATIC_POOL
            g_survivor_alloc_bucket = idx;
            #endif
            #ifdef KMM_V4_DEBUG
            #if KMM_THREAD_SAFETY_LEVEL >= 1
            KMM_ATOMIC_FETCH_ADD(g_kmm_v4_alloc_count, 1);
            #else
            g_kmm_v4_alloc_count++;
            #endif
            #endif
            return p;
        }
#ifndef KMM_V4_STATIC_POOL
        // 桶满但垃圾箱非空：先归还再重试同档（见快路径注释：2624 槽位 <
        // GARBAGE_CAP，不归还会一路升级到页式 malloc）
        if (KMM_V4_UNLIKELY(g_kmm_garbage_count > 0)) {
            kmm_v4_survivor_flush();
            p = kmm_v4_slab_alloc_from_bucket(b);
            if (p) {
                g_survivor_alloc_bucket = idx;
                return p;
            }
        }
        // 仍满：**同档增长**——追加一个补充区(level)，对象留在精确 size class。
        //
        // 旧实现在这里"向更大档 fallback"：16B 的对象被塞进 32B/64B/…/1MB 档，
        // 于是 5000 个 16B 对象占用 15.6MB（真实数据仅 80KB），并为 1MB 档
        // memset 掉 256MB——比页式 malloc 还慢，且制造巨大内部碎片。
        // 同档增长后：碎片消失，分配/释放都留在 slab 快路径。
        if (kmm_v4_survivor_bucket_grow(idx) == 0) {
            p = kmm_v4_slab_alloc_from_bucket(b);
            if (p) {
                g_survivor_alloc_bucket = idx;
                return p;
            }
        }
        // 增长失败（内存不足 / 达级数上限）→ fallthrough 到页式（精确大小兜底）
#else
        // 桶满：静态池 fallthrough 到大对象 bump
#endif
    }

#ifdef KMM_V4_STATIC_POOL
    // 静态池：大对象走 bump（仅靠 rewind 回收，单线程无并发风险）
    size_t aligned_size = (size + mask) & ~mask;
#if KMM_THREAD_SAFETY_LEVEL >= 1
    size_t offset = KMM_ATOMIC_LOAD(g_kmm_v4_survivor.large_offset);
    size_t new_offset;
    do {
        if (KMM_V4_UNLIKELY(aligned_size > SIZE_MAX - offset)) return NULL;
        new_offset = offset + aligned_size;
        if (KMM_V4_UNLIKELY(new_offset > g_kmm_v4_survivor.large_capacity)) return NULL;
    } while (KMM_V4_UNLIKELY(!KMM_ATOMIC_CAS_WEAK(g_kmm_v4_survivor.large_offset, offset, new_offset)));
    kmm_v4_survivor_commit(new_offset);
    #ifdef KMM_V4_DEBUG
    KMM_ATOMIC_FETCH_ADD(g_kmm_v4_alloc_count, 1);
    #endif
    KMM_V4_PREFETCH(g_kmm_v4_survivor.large_base + new_offset);
    return g_kmm_v4_survivor.large_base + offset;
#else
    size_t offset = g_kmm_v4_survivor.large_offset;
    if (KMM_V4_UNLIKELY(aligned_size > SIZE_MAX - offset)) return NULL;
    size_t new_offset = offset + aligned_size;
    if (KMM_V4_LIKELY(new_offset <= g_kmm_v4_survivor.large_capacity)) {
        g_kmm_v4_survivor.large_offset = new_offset;
        kmm_v4_survivor_commit(new_offset);
        #ifdef KMM_V4_DEBUG
        g_kmm_v4_alloc_count++;
        #endif
        KMM_V4_PREFETCH(g_kmm_v4_survivor.large_base + new_offset);
        return g_kmm_v4_survivor.large_base + offset;
    }
    return NULL;
#endif
#else
    // 动态池：超大对象（>1MB）或桶满 → 页式独立分配（magic header，per-object free）
    return kmm_v4_survivor_paged_alloc(size);
#endif
}
#endif

// ---- 有界指针 item4：UAF 存活探针（debug 专用）----
// 返回：1 = 活跃幸存段槽位；0 = 已释放槽位（含待 flush 的垃圾箱槽位）；
//       -1 = 非幸存段指针（TLAB/libc/extern，视同存活）。
// 线程安全：bitmap/garbage 原子或 TLS 读；O(桶数+垃圾箱)，仅 debug 探针使用。
// 注意：垃圾箱是延迟批量归还——free 后位图仍为 1，因此必须双查（位图 + 垃圾箱）
// 才能即时检测已释放槽位。
static inline int kmm_v4_survivor_debug_is_live(void* ptr) {
    if (ptr == NULL) return -1;

    // V5 span 登记表：O(log R) 定位（替代扫 50 桶），未命中再退回扫描
#ifndef KMM_V4_STATIC_POOL
    int bi = -1;
    size_t li = 0;
    if (kmm_v4_span_locate(ptr, &bi, &li)) {
        kmm_slab_bucket_t* b = &g_kmm_v4_survivor.buckets[bi];
        kmm_slab_level_t* lv = kmm_v4_slab_level(b, li);
        size_t slot = (size_t)(((uint8_t*)ptr - lv->slots) / b->bucket_size);
        size_t word = slot / 64;
        uint64_t bit = (uint64_t)1 << (slot % 64);
        if ((__atomic_load_n(&lv->bitmap[word], __ATOMIC_RELAXED) & bit) == 0) {
            return 0;
        }
#ifndef KMM_V4_STATIC_POOL
        if (kmm_v4_slab_is_freed(lv, slot)) {
            return 0;
        }
#endif
        return 1;
    }
#endif /* !KMM_V4_STATIC_POOL */

    for (int i = 0; i < KMM_V4_SLAB_BUCKETS; i++) {
        kmm_slab_bucket_t* b = &g_kmm_v4_survivor.buckets[i];
        kmm_slab_hit_t hit = kmm_v4_slab_bucket_locate(b, ptr, 0);
        if (hit.slot == SIZE_MAX) continue;
        const size_t level = hit.level;
        const size_t slot = hit.slot;
        kmm_slab_level_t* lv = kmm_v4_slab_level(b, level);
        size_t word = slot / 64;
        uint64_t bit = (uint64_t)1 << (slot % 64);
        if ((__atomic_load_n(&lv->bitmap[word], __ATOMIC_RELAXED) & bit) == 0) {
            return 0; // 占用位已清：flush 后确认释放
        }
#ifndef KMM_V4_STATIC_POOL
        // 动态池：free 是**延迟归还**——占用位仍置位，但逐槽"已释放"标记已置位。
        // 探针改看标记：O(1)，不再扫 TLS 垃圾箱（原来 O(垃圾箱长度)）。
        if (kmm_v4_slab_is_freed(lv, slot)) {
            return 0; // 已 free、待 flush
        }
#endif
        return 1;
    }
    return -1; // 页式对象/非幸存段：探针无法判定，视同存活
}

// ---- Survivor per-object free ----
// 释放 survivor 段分配的对象。ptr 必须是 kmm_v4_alloc_global/promote 返回的指针。
// 返回 true 表示成功释放，false 表示 ptr 不在 survivor 段或已释放。
// 性能（动态池）：释放降为 TLS 垃圾箱 push（~1ns，无锁），批量归还由
// 阈值 / 函数出口 rewind 触发（kmm_v4_survivor_flush）。
// 静态池：保持 per-object bitmap 释放 + large bump 不可 free。
static KMM_TLS int g_survivor_last_bucket = -1;
#ifndef KMM_V4_STATIC_POOL
// TLS 最近命中级：同一 size class 的补充区按级顺序分配/释放，
// 命中缓存级可把"桶内定位"从 O(级数) 降到 O(1)。
static KMM_TLS size_t g_survivor_last_level = 0;
#endif

// ---- Survivor 所有权判定（悬垂释放守卫） ----
// 背景：epoch 回收等上层路径会把退休指针交给 survivor_free。一旦上游存在
// 悬垂/被腐化的指针（实测：worker 结构内部地址混进退休列表），free 路径
// 的桶扫描虽是区间判定，但野指针仍可能落入某个 span 的地址范围、算出伪
// 槽位并 OOB 写 fmark/位图——轻则腐蚀分配器元数据，重则 SIGSEGV。
// 因此给上层提供一个廉价的"这个指针真的归 kmm 管吗"判定：
//   静态池：所有对象都在 storage 数组内 → 一次区间比较。
//   动态池：桶 span 全部登记在 span 表（level0/grow 均登记）→ 二分查找；
//           页式对象由登记表 magic 识别。调用频率低（回收批量摊销），
//           span 自旋锁开销可接受。
// 返回 false ⇒ ptr 不归 kmm 管，调用方必须拒绝释放（悬垂守卫）。
static inline bool kmm_v4_survivor_owns(const void* ptr) {
    if (ptr == NULL) return false;
#ifdef KMM_V4_STATIC_POOL
    const uint8_t* p = (const uint8_t*)ptr;
    return p >= g_kmm_v4_survivor_storage &&
           p <  g_kmm_v4_survivor_storage + KMM_V4_SURVIVOR_REGION_SIZE;
#else
    int bi = -1;
    size_t li = 0;
    if (kmm_v4_span_locate(ptr, &bi, &li)) return true;
    if (kmm_v4_survivor_paged_contains(ptr)) return true;
    return false;
#endif
}

#ifdef KMM_V4_STATIC_POOL
static inline bool kmm_v4_survivor_free(void* ptr) {
    if (ptr == NULL) return false;
    int last = g_survivor_last_bucket;
    if (KMM_V4_LIKELY(last >= 0 && last < KMM_V4_SLAB_BUCKETS &&
                      kmm_v4_slab_free_from_bucket(&g_kmm_v4_survivor.buckets[last], ptr))) {
        return true;
    }
    for (int i = 0; i < KMM_V4_SLAB_BUCKETS; i++) {
        if (kmm_v4_slab_free_from_bucket(&g_kmm_v4_survivor.buckets[i], ptr)) {
            g_survivor_last_bucket = i;
            return true;
        }
    }
    // 静态池大对象区不支持 per-object free（bump allocator 无 free）
    return false;
}
#else
static inline bool kmm_v4_survivor_free(void* ptr) {
    if (ptr == NULL) return false;
    // TLAB 快路径分配的指针归 scope 回卷管（SCOPE_END），不属于 survivor 段。
    // O(1) 无锁快速失败：编译器对 alloc_auto 对象发射 early free 时命中此路径
    // （本线程 heap 区间检查），避免扫 49 桶 + 页式登记表锁。
    {
        kmm_thread_heap_t* th = &g_kmm_v4_thread_heap;
        if (KMM_V4_UNLIKELY(th->base != NULL &&
                            (const uint8_t*)ptr >= th->base &&
                            (const uint8_t*)ptr <  th->base + th->capacity)) {
            return false;
        }
    }
    // 快速路径：最近命中桶（范围 + 槽位判定后入垃圾箱，内联 push）
    // 绝大多数对象都在 level 0（初始区）——一条区间比较即可定位；只有
    // "桶已增长出补充区"时才需要完整的多级定位。
    int last = g_survivor_last_bucket;
    if (KMM_V4_LIKELY(last >= 0 && last < KMM_V4_SLAB_BUCKETS)) {
        kmm_slab_bucket_t* b = &g_kmm_v4_survivor.buckets[last];
        size_t slot = kmm_v4_slab_level0_slot(b, ptr);
        size_t level = 0;
        if (KMM_V4_UNLIKELY(slot == SIZE_MAX)) {
            if (kmm_v4_slab_level_count(b) <= 1) goto survivor_free_scan;  // 无补充区 → 必不命中
            kmm_slab_hit_t hit = kmm_v4_slab_bucket_locate(b, ptr, g_survivor_last_level);
            if (hit.slot == SIZE_MAX) goto survivor_free_scan;
            slot = hit.slot;
            level = hit.level;
        }
        // 重复释放检测：槽位若已带"已释放"标记 ⇒ 同一指针被 free 过两次。
        // 拒绝这次释放（不压垃圾箱、不清位图）——否则 flush 会把同一槽位归还
        // 两次，可能把在用对象所在的槽位清成空闲（同一槽位发给两个对象）。
        {
            kmm_slab_level_t* lv = kmm_v4_slab_level(b, level);
            // 槽位不能已被释放过：标记已置位 ⇒ 同一指针被 free 两次
            // （标记的语义是"自上次分配以来被释放过"，由分配路径清零）
            if (KMM_V4_UNLIKELY(kmm_v4_slab_is_freed(lv, slot))) {
                kmm_v4_double_free_report(ptr);
                return false;
            }
            kmm_v4_slab_set_freed(lv, slot);
            kmm_v4_slab_debug_poison(lv, slot, b->bucket_size);
        }
        if (KMM_V4_UNLIKELY(g_kmm_garbage_count >= KMM_V4_GARBAGE_CAP)) {
            kmm_v4_survivor_flush();
        }
        g_kmm_garbage[g_kmm_garbage_count].bucket = (uint32_t)last;
        g_kmm_garbage[g_kmm_garbage_count].level = (uint32_t)level;
        g_kmm_garbage[g_kmm_garbage_count].slot = (uint32_t)slot;
        g_kmm_garbage_count++;
        g_survivor_last_level = level;
        return true;
    }
survivor_free_scan:
    // 慢路径：全扫所有 slab 桶（含大对象密档）
    // 全局判定：没有任何桶长出补充区时，只判 level 0 即可（省每桶一次读）
    for (int i = 0; i < KMM_V4_SLAB_BUCKETS; i++) {
        kmm_slab_bucket_t* b = &g_kmm_v4_survivor.buckets[i];
        size_t slot = kmm_v4_slab_level0_slot(b, ptr);
        size_t level = 0;
        if (KMM_V4_UNLIKELY(slot == SIZE_MAX)) {
            // 本桶此刻只有 level 0 → level 0 的判定是充分的（必不命中）。
            // 必须读**本桶**的 level_count（原子、实时）：不能用"全局是否有
            // 桶长出补充区"的快照——快照会在扫描期间过期，导致刚长出补充区
            // 的桶被跳过 → 该桶里的对象 free 不到（槽位永久泄漏）。
            if (kmm_v4_slab_level_count(b) <= 1) continue;
            kmm_slab_hit_t hit = kmm_v4_slab_bucket_locate(b, ptr, 0);
            if (hit.slot == SIZE_MAX) continue;
            slot = hit.slot;
            level = hit.level;
        }
        g_survivor_last_bucket = i;
        g_survivor_last_level = level;
        // 重复释放检测（同上）
        {
            kmm_slab_level_t* lv = kmm_v4_slab_level(b, level);
            if (KMM_V4_UNLIKELY(kmm_v4_slab_is_freed(lv, slot))) {
                kmm_v4_double_free_report(ptr);
                return false;
            }
            kmm_v4_slab_set_freed(lv, slot);
            kmm_v4_slab_debug_poison(lv, slot, b->bucket_size);
        }
        if (KMM_V4_UNLIKELY(g_kmm_garbage_count >= KMM_V4_GARBAGE_CAP)) {
            kmm_v4_survivor_flush();
        }
        g_kmm_garbage[g_kmm_garbage_count].bucket = (uint32_t)i;
        g_kmm_garbage[g_kmm_garbage_count].level = (uint32_t)level;
        g_kmm_garbage[g_kmm_garbage_count].slot = (uint32_t)slot;
        g_kmm_garbage_count++;
        return true;
    }
    // 动态池：不在任何桶 → 页式对象（登记表识别后释放，立即归还不延迟）
    return kmm_v4_survivor_paged_free(ptr);
}
#endif

// ---- Survivor checkpoint/rewind API（兜底批量回收） ----
// 动态池：大对象区已移除（全部 per-object free），rewind 为安全 no-op，
// 保留签名以兼容编译器发射的函数级 checkpoint/rewind，多线程下无害。
// 静态池：保留 large bump 回卷（单线程上下文，无并发风险）。
static inline kmm_survivor_checkpoint_t kmm_v4_survivor_checkpoint(void) {
    kmm_survivor_checkpoint_t cp;
#ifdef KMM_V4_STATIC_POOL
#if KMM_THREAD_SAFETY_LEVEL >= 1
    cp._large_offset = KMM_ATOMIC_LOAD(g_kmm_v4_survivor.large_offset);
#else
    cp._large_offset = g_kmm_v4_survivor.large_offset;
#endif
#else
    cp._large_offset = 0;  // 动态池无大对象区，令牌恒为 0
#endif
    return cp;
}

// 回卷 survivor 段大对象区到 checkpoint，批量释放之后的分配。
// 动态池：无大对象区，rewind 即"批量回收点"——flush 本线程 TLS 垃圾箱
// 中延迟归还的槽位（编译器每个函数出口都发射本调用，零额外调用点）。
// 静态池：回卷 large bump（单线程语义，非线程安全问题不存在）。
static inline void kmm_v4_survivor_rewind(kmm_survivor_checkpoint_t cp) {
#ifdef KMM_V4_STATIC_POOL
#if KMM_THREAD_SAFETY_LEVEL >= 1
    KMM_ATOMIC_STORE(g_kmm_v4_survivor.large_offset, cp._large_offset);
#else
    g_kmm_v4_survivor.large_offset = cp._large_offset;
#endif
#else
    (void)cp;
    // 内联小批量 flush：函数出口 rewind 常见 1~16 槽，逐槽清除（每槽一次
    // bitmap CAS，无聚合固定开销），消除跨 TU 调用；大批量才调 extern
    // 聚合版（按桶 word 掩码、每 word 一次原子清）。
    size_t n = g_kmm_garbage_count;
    if (KMM_V4_LIKELY(n > 0)) {
        if (KMM_V4_LIKELY(n <= KMM_V4_FLUSH_SMALL_N)) {
            g_kmm_garbage_count = 0;
            for (size_t i = 0; i < n; i++) {
                kmm_slab_bucket_t* bk = &g_kmm_v4_survivor.buckets[g_kmm_garbage[i].bucket];
                size_t level = g_kmm_garbage[i].level;
                if (KMM_V4_UNLIKELY(level >= KMM_V4_SLAB_MAX_LEVELS)) continue;  // 防御
                kmm_slab_level_t* lv = kmm_v4_slab_level(bk, level);
                if (KMM_V4_UNLIKELY(lv->slots == NULL)) continue;  // 防御
                size_t slot = g_kmm_garbage[i].slot;
                // 悬垂守卫：陈旧/腐化的垃圾箱条目可能带出越界槽位号，
                // 直接清位会 OOB 写位图/fmark（腐蚀元数据或 SIGSEGV）。
                // 越界条目直接丢弃——槽位本就不再属于任何存活对象。
                if (KMM_V4_UNLIKELY(slot >= __atomic_load_n(&lv->slots_count, __ATOMIC_ACQUIRE))) continue;
                size_t word = slot / 64;
                uint64_t bit = (uint64_t)1 << (slot % 64);
#if KMM_THREAD_SAFETY_LEVEL >= 1
                uint64_t old = __atomic_load_n(&lv->bitmap[word], __ATOMIC_RELAXED);
                for (;;) {
                    uint64_t neu = old & ~bit;
                    if (__atomic_compare_exchange_n(&lv->bitmap[word], &old, neu, 1,
                                                    __ATOMIC_RELEASE, __ATOMIC_RELAXED)) {
                        break;
                    }
                }
#else
                lv->bitmap[word] &= ~bit;
#endif
                kmm_v4_slab_clear_freed(lv, slot);
            }
        } else {
            kmm_v4_survivor_flush();
        }
    }
#endif
}

// 内部：某级已占用槽位数（从位图 popcount 推导——唯一真相源，无计数器漂移）
static inline size_t kmm_v4_slab_level_used(const kmm_slab_level_t* lv) {
    if (lv->slots == NULL || lv->bitmap == NULL) return 0;
    const size_t words = (lv->slots_count + 63) / 64;
    size_t used = 0;
    for (size_t w = 0; w < words; w++) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
        uint64_t bits = __atomic_load_n(&lv->bitmap[w], __ATOMIC_RELAXED);
#else
        uint64_t bits = lv->bitmap[w];
#endif
        used += (size_t)__builtin_popcountll((unsigned long long)bits);
    }
    return used;
}

// survivor 段已用字节数（slab 桶已分配槽位；动态池无大对象区）
// 从位图推导（逐 word popcount）：不依赖计数器，多线程下也不会漂移。
// 成本 O(总槽位/64)——只在用量查询路径调用，不在分配热路径。
static inline size_t kmm_v4_survivor_usage(void) {
    size_t slab_used = 0;
    for (int i = 0; i < KMM_V4_SLAB_BUCKETS; i++) {
        kmm_slab_bucket_t* b = &g_kmm_v4_survivor.buckets[i];
        size_t lc = kmm_v4_slab_level_count(b);
        for (size_t L = 0; L < lc; L++) {
            slab_used += kmm_v4_slab_level_used(kmm_v4_slab_level(b, L)) * b->bucket_size;
        }
    }
#ifdef KMM_V4_STATIC_POOL
#if KMM_THREAD_SAFETY_LEVEL >= 1
    return slab_used + KMM_ATOMIC_LOAD(g_kmm_v4_survivor.large_offset);
#else
    return slab_used + g_kmm_v4_survivor.large_offset;
#endif
#else
    return slab_used;
#endif
}

// survivor 段可用字节数（粗略估算）
static inline size_t kmm_v4_survivor_available(void) {
    size_t slab_total = 0;
    for (int i = 0; i < KMM_V4_SLAB_BUCKETS; i++) {
        kmm_slab_bucket_t* b = &g_kmm_v4_survivor.buckets[i];
        // 容量 = 各级槽位总数之和（桶满时增长，总容量随之上升）
        size_t slots = b->total_slots;
        if (slots == 0) {
            slots = kmm_v4_slab_slots_for(b->bucket_size);
        }
        slab_total += slots * b->bucket_size;
    }
#ifdef KMM_V4_STATIC_POOL
    return slab_total + g_kmm_v4_survivor.large_capacity - kmm_v4_survivor_usage();
#else
    return slab_total - kmm_v4_survivor_usage();
#endif
}

// 判断指针是否在 survivor 段内（供 realloc/free 使用）
static inline bool kmm_v4_survivor_contains(const void* ptr) {
    // slab 桶
    for (int i = 0; i < KMM_V4_SLAB_BUCKETS; i++) {
        if (kmm_v4_slab_bucket_contains(&g_kmm_v4_survivor.buckets[i], ptr)) return true;
    }
    // 大对象区（统一用 g_kmm_v4_survivor.large_base，兼容静态/动态池）
    return g_kmm_v4_survivor.large_base != NULL &&
           (const uint8_t*)ptr >= g_kmm_v4_survivor.large_base &&
           (const uint8_t*)ptr <  g_kmm_v4_survivor.large_base + g_kmm_v4_survivor.large_capacity;
}

// kmm_v4_promote: 将 ptr 指向的 size 字节对象提升到全局幸存段，返回新指针。
// 旧槽位保持原样，随后由所属作用域的 scope_pop 正常回收（无害）。
//
// ⚠ 限制（Bug 2）：本函数是浅拷贝——仅复制 size 字节的裸内存。
// 若对象内部含指针字段，且这些指针指向当前作用域段内的其他对象，
// 提升后这些内部指针仍指向旧作用域段，scope_pop 回卷后即成悬垂指针。
// 对聚合对象（含指针字段）请改用 kmm_v4_promote_deep，由回调负责把
// 内部指针逐个重新提升并改写为幸存段新地址。
static inline void* kmm_v4_promote(void* ptr, size_t size) {
    if (KMM_V4_UNLIKELY(ptr == NULL)) return NULL;
    void* dst = kmm_v4_alloc_global(size);
    if (KMM_V4_LIKELY(dst != NULL && size > 0)) {
        memcpy(dst, ptr, size);
    }
    return dst;
}

// kmm_v4_promote_deep: 深拷贝提升。先浅拷贝 size 字节到幸存段，再调用 cb
// 让调用方遍历对象内部的指针字段，对每个指向作用域段的内部指针调用
// kmm_v4_promote_deep（递归）并把字段改写为新地址。cb 接收提升后的新对象
// 地址，返回 0 表示成功，非 0 表示失败（此时释放已分配的幸存段内存）。
typedef int (*kmm_v4_promote_cb_t)(void* promoted_obj);
extern int kmm_v4_pool_owned(const void* ptr);  // 前置声明（本文件内先于 .c 使用）
static inline void* kmm_v4_promote_deep(void* ptr, size_t size, kmm_v4_promote_cb_t cb) {
    if (KMM_V4_UNLIKELY(ptr == NULL)) return NULL;
    // 护栏：与 kmm_v4_scope_promote_p_deep 保持一致——指针不属于主池/扩展段
    // （即已位于幸存段的长寿命对象，或 malloc/FFI 外部指针）时，直接原样返回，
    // 不做拷贝改写。否则库侧用 kmm_v4_global_alloc/all_global 分配的数组
    // （如 ML 权重）会被按 sizeof(元素) 截断成 8 字节副本，数组元素全部丢失。
    if (KMM_V4_UNLIKELY(!kmm_v4_pool_owned(ptr))) return ptr;
    void* dst = kmm_v4_alloc_global(size);
    if (KMM_V4_UNLIKELY(dst == NULL)) return NULL;
    if (size > 0) memcpy(dst, ptr, size);
    if (cb && cb(dst) != 0) {
        // D12 顺手修复：回调失败时必须回收已分配的 dst。
        // 原注释称"无法回收"是错误的——slab 分配器支持 per-object free，
        // survivor_free 可精确释放 dst；即使 dst 落在 large bump 区，
        // survivor_free 返回 false 也没有副作用（bump 区靠 rewind 兜底回收）。
        (void)kmm_v4_survivor_free(dst);
        return NULL;
    }
    return dst;
}

// kmm_v4_pool_owned：指针是否为 kaula 池自有内存（主池+扩展段）。
// 实现在 kmm_scoped_allocator_v4.c。返回 0 = 外部分配器指针
// （FFI 句柄 / C++ new / malloc / std_malloc），不属于作用域回收范围。
extern int kmm_v4_pool_owned(const void* ptr);

// kmm_v4_scope_promote_p: 原地提升（编译器友好版，配合 sizeof(*var) 使用）。
// 将 *ptr 指向的内容拷贝到幸存段，并把 *ptr 替换为新指针。
//
// ⚠ 限制（Bug 2）：同 kmm_v4_promote，浅拷贝，对含指针字段的聚合对象不安全。
// 编译器 codegen 当前调用此函数做 SOR yield/return 边界提升——仅对扁平对象
// 或内部指针已单独提升的对象安全。聚合对象需由前端生成逐字段提升代码。
// ⚠ 护栏：extern/FFI 返回的外部指针（webview_t、FILE* 等）必须原样透传——
// 拷贝提升会把目标改写成残缺副本（void* 场景 size=1），解引用即访问违例。
static inline void kmm_v4_scope_promote_p(void** ptr, size_t size) {
    if (KMM_V4_UNLIKELY(ptr == NULL || *ptr == NULL)) return;
    if (KMM_V4_UNLIKELY(!kmm_v4_pool_owned(*ptr))) return;  // 外部指针：不拷贝、不改写
    void* dst = kmm_v4_alloc_global(size);
    if (KMM_V4_UNLIKELY(dst == NULL)) return;  // D1 修复：分配失败时保留原指针
    if (size > 0) memcpy(dst, *ptr, size);
    *ptr = dst;  // 仅在成功时替换
}

// kmm_v4_scope_promote_p_deep: 原地深拷贝提升。提升后调用 cb 让调用方
// 改写对象内部的指针字段。失败时 *ptr 保持原值（不替换为半成品）。
static inline int kmm_v4_scope_promote_p_deep(void** ptr, size_t size, kmm_v4_promote_cb_t cb) {
    if (KMM_V4_UNLIKELY(ptr == NULL || *ptr == NULL)) return 0;
    if (KMM_V4_UNLIKELY(!kmm_v4_pool_owned(*ptr))) return 0;  // 外部指针护栏：同 scope_promote_p，不改写
    void* dst = kmm_v4_alloc_global(size);
    if (KMM_V4_UNLIKELY(dst == NULL)) return -1;
    if (size > 0) memcpy(dst, *ptr, size);
    if (cb && cb(dst) != 0) {
        return -1;  // 失败：不替换 *ptr
    }
    *ptr = dst;
    return 0;
}

// ==================== 自动化分配策略 ====================
// 智能选择分配路径（per-thread heap 快速路径 + 全局 CAS 慢路径）
// 修复 #6：所有分配路径统一不加 header，kmm_v4_free 为 no-op

// 悬空指针 fail-fast 护栏：thread heap/全局池状态被并发破坏导致
// alloc 返回低地址时立即中止，避免调用方（含 kl 生成代码，不检查
// 返回值）解引用悬空指针写任意内存。不改变正常分配语义。
static inline void kaula_kmm_fail_fast(const char* path, uintptr_t base, size_t off, size_t cap) {
#if defined(KAULA_FREESTANDING) || defined(KMM_V4_STATIC_POOL)
    (void)path; (void)base; (void)off; (void)cap;
    __builtin_trap();
#else
    fflush(stdout);
    fprintf(stderr, "KMM FATAL: corrupted pointer in %s (base=%p off=%zu cap=%zu)\n",
            path, (void*)base, off, cap);
    abort();
#endif
}

static inline void* kmm_v4_alloc_auto(size_t size) {
    const size_t mask = KMM_V4_ALIGNMENT - 1;
    // 0 字节分配返回有效指针（最小对齐块），与 malloc(0) 语义一致；
    // 调用方未检查返回值时不会因 NULL 解引用崩溃。
    if (KMM_V4_UNLIKELY(size == 0)) size = 1;
    // D3 修复：对齐前检查 size + mask 溢出
    if (KMM_V4_UNLIKELY(size > SIZE_MAX - mask)) return NULL;
    size_t aligned_size = (size + mask) & ~mask;

    // 快速路径：从 per-thread heap 分配（无原子操作，无锁）
    if (KMM_V4_LIKELY(aligned_size <= g_kmm_v4_thread_heap.capacity - g_kmm_v4_thread_heap.offset)) {
        uint8_t* ptr = g_kmm_v4_thread_heap.base + g_kmm_v4_thread_heap.offset;
        g_kmm_v4_thread_heap.offset += aligned_size;

        if (KMM_V4_UNLIKELY((uintptr_t)ptr < 0x10000u)) {
            kaula_kmm_fail_fast("alloc fast-path", (uintptr_t)g_kmm_v4_thread_heap.base,
                                g_kmm_v4_thread_heap.offset, g_kmm_v4_thread_heap.capacity);
        }
#if KMM_V4_DEBUG_MODE
        kmm_v4_free_registry_note_alloc(ptr);  // 地址复用 → 失效旧的"已释放"记录
#endif

        #ifdef KMM_V4_DEBUG
        KMM_ATOMIC_FETCH_ADD(g_kmm_v4_alloc_count, 1);
        #endif

        return ptr;
    }

    // thread heap 耗尽，尝试 refill
    if (KMM_V4_LIKELY(kmm_v4_thread_heap_refill(aligned_size) != NULL)) {
        if (KMM_V4_LIKELY(aligned_size <= g_kmm_v4_thread_heap.capacity - g_kmm_v4_thread_heap.offset)) {
            uint8_t* ptr = g_kmm_v4_thread_heap.base + g_kmm_v4_thread_heap.offset;
            g_kmm_v4_thread_heap.offset += aligned_size;

            if (KMM_V4_UNLIKELY((uintptr_t)ptr < 0x10000u)) {
                kaula_kmm_fail_fast("alloc refill-path", (uintptr_t)g_kmm_v4_thread_heap.base,
                                    g_kmm_v4_thread_heap.offset, g_kmm_v4_thread_heap.capacity);
            }
#if KMM_V4_DEBUG_MODE
            kmm_v4_free_registry_note_alloc(ptr);
#endif

            #ifdef KMM_V4_DEBUG
            KMM_ATOMIC_FETCH_ADD(g_kmm_v4_alloc_count, 1);
            #endif

            return ptr;
        }
    }

    // 慢路径：直接从全局池分配（幸存段，scope_pop 不回卷）
    // 修复 #25：提取为 kmm_v4_alloc_global 复用
    {
        void* p = kmm_v4_alloc_global(aligned_size);
        if (KMM_V4_UNLIKELY(p != NULL && (uintptr_t)p < 0x10000u)) {
            kaula_kmm_fail_fast("alloc global-path", (uintptr_t)p, 0, 0);
        }
        return p;
    }
}

// ==================== 自动化 SIMD 清零 ====================
#if KMM_V4_SIMD_LEVEL >= 2
    #if defined(__AVX2__)
        #include <immintrin.h>
        static inline void kmm_v4_zero_auto(void* ptr, size_t size) {
            __m256i zero = _mm256_setzero_si256();
            uint8_t* p = (uint8_t*)ptr;
            while (size >= 32) {
                _mm256_storeu_si256((__m256i*)p, zero);
                p += 32;
                size -= 32;
            }
            if (size > 0) memset(p, 0, size);
        }
    #endif
#elif KMM_V4_SIMD_LEVEL >= 1
    #if defined(__SSE2__)
        #include <emmintrin.h>
        static inline void kmm_v4_zero_auto(void* ptr, size_t size) {
            __m128i zero = _mm_setzero_si128();
            uint8_t* p = (uint8_t*)ptr;
            while (size >= 16) {
                _mm_storeu_si128((__m128i*)p, zero);
                p += 16;
                size -= 16;
            }
            if (size > 0) memset(p, 0, size);
        }
    #elif defined(__ARM_NEON)
        #include <arm_neon.h>
        static inline void kmm_v4_zero_auto(void* ptr, size_t size) {
            uint8x16_t zero = vdupq_n_u8(0);
            uint8_t* p = (uint8_t*)ptr;
            while (size >= 16) {
                vst1q_u8(p, zero);
                p += 16;
                size -= 16;
            }
            if (size > 0) memset(p, 0, size);
        }
    #endif
#else
    static inline void kmm_v4_zero_auto(void* ptr, size_t size) {
        memset(ptr, 0, size);
    }
#endif

// ==================== 智能宏系统（零成本抽象） ====================
// 类型安全分配宏（自动计算大小）
#ifndef KMM_V4_ALLOC
#define KMM_V4_ALLOC(type) \
    ((type*)kmm_v4_alloc_auto(sizeof(type)))
#endif

// 数组分配（自动计算元素大小和数量）
#ifndef KMM_V4_ALLOC_ARRAY
#define KMM_V4_ALLOC_ARRAY(type, count) \
    ((type*)kmm_v4_alloc_auto(sizeof(type) * (count)))
#endif

// 自动零初始化分配
#ifndef KMM_V4_ALLOC_ZERO
#define KMM_V4_ALLOC_ZERO(type) \
    ({ type* p = KMM_V4_ALLOC(type); \
       if(p) kmm_v4_zero_auto(p, sizeof(type)); \
       p; })
#endif

// 自动批量分配（类型安全）
#define KMM_V4_ALLOC_BATCH(type, count) \
    ((type*)kmm_v4_alloc_auto(sizeof(type) * (count)))

// ==================== 作用域栈操作（嵌套作用域支持） ====================
// 修复 #1/#19：scope_push/pop 只操作 per-thread heap offset，不碰全局 offset。
// 多线程安全：每个线程有独立的 g_kmm_v4_thread_heap，scope 回退互不影响。

// 当前最内层"已命名作用域"的归属（函数名），仅用于作用域栈溢出的可诊断性。
// 常驻 TLS 一个指针，不增加每帧开销；帧仍是 16 字节 {base, offset}。
static KMM_TLS const char* g_kmm_v4_scope_owner = NULL;

static inline void kmm_v4_scope_note_owner(const char* name) {
    g_kmm_v4_scope_owner = name;
}

// 作用域栈溢出时打印归属（最内层命名作用域 = 递归里"每层都分配"的那个函数）
static inline void kmm_v4_dump_scope_backtrace(void) {
    const char* owner = g_kmm_v4_scope_owner;
    if (owner) {
        KMM_V4_DIAGF("  innermost managed scope: %s\n", owner);
    } else {
        KMM_V4_DIAGF("  innermost managed scope: <unnamed> (legacy KMM_V4_SCOPE_START)\n");
    }
}

static inline void kmm_v4_scope_push(void) {
    kmm_scope_stack_t* stack = &g_kmm_v4_scope_stack;

    if (KMM_V4_UNLIKELY(stack->depth >= KMM_V4_MAX_SCOPE_DEPTH)) {
        // D6 修复：深度超限直接 abort。超限一定是程序逻辑 bug（push/pop 不成对
        // 或递归失控）。静默 return 会导致后续对应的 pop 把 depth 减到一个错误的
        // 低值，弹出不匹配的帧，回卷 thread heap 到错误位置——悬垂/错误回收，
        // 后果比立即终止严重得多。
        // 诊断：打印当前实际深度 + 最近一次 push 的调用点提示（见 kmm_v4_scope_push_at）。
        KMM_V4_DIAGF(
                "KMM FATAL: Scope stack overflow (depth %zu >= max %d), aborting\n"
                "  该上限约束的是'使用 KMM 分配器的函数'的嵌套/递归层数；"
                "纯计算函数不受影响。\n"
                "  常见原因：递归函数每层都分配。可选处理：给该函数加 #[no_kmm] "
                "（放弃作用域托管，改用显式释放），或用 -DKMM_V4_MAX_SCOPE_DEPTH=N 放宽。\n",
                stack->depth, KMM_V4_MAX_SCOPE_DEPTH);
        kmm_v4_dump_scope_backtrace();
#ifndef KAULA_FREESTANDING
        abort();
#else
        for (;;) { /* 死循环，避免在 freestanding 无 abort 时继续执行 */ }
#endif
    }
    // 修复 Bug A：保存完整 {base, offset}，而非仅 offset。
    // 若作用域内发生 thread_heap_refill，base 会变，旧 offset 对新 TLAB 无意义。
    stack->frames[stack->depth].base   = g_kmm_v4_thread_heap.base;
    stack->frames[stack->depth].offset = g_kmm_v4_thread_heap.offset;
    stack->depth++;
}

static inline void kmm_v4_scope_pop(void) {
    kmm_scope_stack_t* stack = &g_kmm_v4_scope_stack;
    if (KMM_V4_UNLIKELY(stack->depth == 0)) {
        // D6 修复：下溢同样 abort。push/pop 不成对是程序逻辑 bug，
        // 静默 return 后后续 pop 会继续在 depth=0 上误判并弹出 frames[-1]，
        // 读越界后回卷 thread heap，严重 UB。
        KMM_V4_DIAGF("KMM FATAL: Scope stack underflow (pop without push), aborting\n");
#ifndef KAULA_FREESTANDING
        abort();
#else
        for (;;) { }
#endif
    }

    stack->depth--;
    uint8_t* saved_base   = stack->frames[stack->depth].base;
    size_t   saved_offset = stack->frames[stack->depth].offset;
    // 只有回到最外层才清掉归属标记：块级作用域的 pop 不能抹掉函数级的标记
    if (stack->depth == 0) {
        g_kmm_v4_scope_owner = NULL;
    }
    // 修复 Bug A：若 push 后发生过 refill，当前 base != saved_base。
    // 旧逻辑只把当前 TLAB offset 置 0，保存 base 指向的旧 TLAB 从此被弃用；
    // 现在交给 TLAB 登记表：重新激活 saved_base（若仍登记在 suspended[]），
    // 并把当前已整体死亡的 TLAB 退役到 free_list，供后续 refill 复用。
    // 目标未命中时仍回退到 offset=0（安全：只泄漏容量，不误用存活对象）。
    if (g_kmm_v4_thread_heap.base == saved_base) {
        g_kmm_v4_thread_heap.offset = saved_offset;
    } else {
        kmm_v4_tlab_restore_to(saved_base, saved_offset);
    }
    // 注意：这里不再调用 kmm_v4_pool_trim_tail。全局 offset 是单调递增的
    // 跨段额度计数器，回卷只作用于线程 TLAB，不会让全局 offset 回退；
    // 用当前全局 offset 作水位永远摘不掉任何尾段，反而在 LEVEL 0 的每个
    // 循环/作用域出口做一次无意义段链遍历。扩展段归还统一由 kmm_v4_reset
    // （单线程上下文，offset 归零后 trim_tail(0)）承担。
}

// 作用域自动清理（支持嵌套，每层独立管理）
#define KMM_V4_SCOPE_START \
    kmm_v4_scope_push(); \
    do

// 带归属标记的作用域（函数级使用）：作用域栈溢出时可打印出是哪个函数
// 每层都在 push（"递归 + 分配"超过 KMM_V4_MAX_SCOPE_DEPTH 时定位用）
#define KMM_V4_SCOPE_NAMED(owner) \
    kmm_v4_scope_push(); \
    kmm_v4_scope_note_owner(owner); \
    do

#define KMM_V4_SCOPE_END \
    while (0); \
    kmm_v4_scope_pop()

// 别名：兼容 stdlib 中的命名
#define kmm_v4_scope_enter kmm_v4_scope_push
#define kmm_v4_scope_exit kmm_v4_scope_pop

// ==================== 智能统计（零成本，编译期优化） ====================
#ifdef KMM_V4_STATS
typedef struct {
    size_t total_allocs;
    size_t total_bytes;
    size_t peak_usage;
    size_t alloc_count;
    size_t free_count;
} kmm_v4_stats_t;

static kmm_v4_stats_t g_kmm_v4_stats = {0};

#define KMM_V4_RECORD_ALLOC(size) \
    do { \
        g_kmm_v4_stats.total_allocs++; \
        g_kmm_v4_stats.total_bytes += (size); \
        if (g_kmm_v4_stats.total_bytes > g_kmm_v4_stats.peak_usage) \
            g_kmm_v4_stats.peak_usage = g_kmm_v4_stats.total_bytes; \
    } while(0)
#else
    #define KMM_V4_RECORD_ALLOC(size) ((void)0)
#endif

// ==================== 自动化 API ====================

// KMM 上下文结构（简化版，arena 字段已移除）
typedef struct kmm_context {
#if KMM_ENABLE_THREAD_CACHE
    kmm_thread_cache_t* thread_cache;
#endif
#if KMM_ENABLE_CLEANUP_STACK
    kmm_cleanup_node_t* cleanup_stack;
#endif
#if KMM_ENABLE_UNION_DOMAIN
    kmm_union_node_t* union_rep;
    kmm_union_domain_t* domain;
#endif
    size_t alloc_counter;
    size_t total_bytes;
    size_t peak_usage;
    bool is_initialized;
} kmm_context_t __attribute__((aligned(KMM_CACHE_LINE_SIZE)));

// 全局上下文实例
extern kmm_context_t g_kmm_ctx;

// ==================== 重置与查询 ====================
// 当 memory.h 已提供 extern 声明时，跳过 static inline 定义，避免 static/extern 冲突

#if !defined(KMM_V4_RESET_IMPL) && !defined(KMM_V4_EXTERNAL_DECLS)
// 修复 #5：reset 只在单线程上下文调用，重置全局 offset + 失效所有 thread heap
// 方案 A：同时重置 survivor 段（清空所有 slab 桶 bitmap + 大对象区 offset）
static inline void kmm_v4_reset(void) {
    // 行为与下方 .c 中的 kmm_v4_reset_full 完全一致（单一真相源）。
    // reset 不在热路径，多一次非内联调用无可测量影响。
    kmm_v4_reset_full();
}
#endif

#if !defined(KMM_V4_USAGE_IMPL) && !defined(KMM_V4_EXTERNAL_DECLS)
// 修复 #12：usage 返回全局 offset（实际已分配的字节）
// 方案 A：包含主池 TLAB + survivor 段（slab 桶 + 大对象区）
static inline size_t kmm_v4_usage(void) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    return KMM_ATOMIC_LOAD(g_kmm_v4_offset) + kmm_v4_survivor_usage();
#else
    return g_kmm_v4_offset + kmm_v4_survivor_usage();
#endif
}
#endif

#if !defined(KMM_V4_AVAILABLE_IMPL) && !defined(KMM_V4_EXTERNAL_DECLS)
// 修复 #12：available 用 g_kmm_v4_pool_capacity 而非宏 KMM_V4_POOL_SIZE
// 方案 A：主池剩余 + survivor 段剩余
// Task #17：多段扩容后 g_kmm_v4_offset 为跨段统一额度，可能超过首段容量：
// 首段剩余截断到 0；扩展段已消耗 = max(0, offset - 首段容量)，由 offset 派生。
static inline size_t kmm_v4_available(void) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    size_t _off = KMM_ATOMIC_LOAD(g_kmm_v4_offset);
    size_t _primary_left = (_off < g_kmm_v4_pool_capacity) ? (g_kmm_v4_pool_capacity - _off) : 0;
    size_t _extra_used = (_off > g_kmm_v4_pool_capacity) ? (_off - g_kmm_v4_pool_capacity) : 0;
    size_t _extra_cap = KMM_ATOMIC_LOAD(g_kmm_v4_extra_capacity);
    size_t _extra_left = (_extra_cap > _extra_used) ? (_extra_cap - _extra_used) : 0;
    return _primary_left + _extra_left + kmm_v4_survivor_available();
#else
    size_t _primary_left = (g_kmm_v4_offset < g_kmm_v4_pool_capacity) ? (g_kmm_v4_pool_capacity - g_kmm_v4_offset) : 0;
    size_t _extra_used = (g_kmm_v4_offset > g_kmm_v4_pool_capacity) ? (g_kmm_v4_offset - g_kmm_v4_pool_capacity) : 0;
    size_t _extra_left = (g_kmm_v4_extra_capacity > _extra_used) ? (g_kmm_v4_extra_capacity - _extra_used) : 0;
    return _primary_left + _extra_left + kmm_v4_survivor_available();
#endif
}
#endif

// ==================== 兼容 API: malloc/calloc/free/strdup ====================
// 修复 #6：统一不加 header，kmm_v4_free 为 no-op（靠 scope 回收）
// 动态内存池模式：实现在 kmm_scoped_allocator_v4.c 中
// 静态内存池模式：使用内联版本

#ifdef KMM_V4_STATIC_POOL
static inline void* kmm_v4_malloc(size_t size) {
    return kmm_v4_alloc_auto(size);
}

static inline void* kmm_v4_calloc(size_t num, size_t size) {
    // 修复 Bug 3：补乘法溢出检查，与 kmm_scoped_allocator_v4.c:267 的动态池版对齐。
    // 之前直接 num * size，当 num/size 很大时静默回绕成一个小的 total，
    // 随后分配出过小的缓冲区并被零填充——调用方以为拿到了 num*size 字节，实为堆溢出。
    if (num == 0 || size == 0) return NULL;
    if (size > SIZE_MAX / num) {
        return NULL;  // 溢出
    }
    size_t total = num * size;
    void* p = kmm_v4_alloc_auto(total);
    if (p) kmm_v4_zero_auto(p, total);
    return p;
}

// 修复 #6：free 为 no-op，bump allocator 靠 scope 回收
static inline void kmm_v4_free(void* ptr) {
#if KMM_V4_DEBUG_MODE
    // 调试期：no-op free 的重复释放检测（见 kmm_v4_free_registry_check 注释）
    if (ptr != NULL && kmm_v4_free_registry_check(ptr)) {
        kmm_v4_double_free_report(ptr);
    }
#endif
    (void)ptr;
}

static inline void* kmm_v4_strdup(const char* s) {
    if (!s) return NULL;
    size_t len = strlen(s) + 1;
    void* p = kmm_v4_alloc_auto(len);
    if (p) memcpy(p, s, len);
    return p;
}

static inline void kmm_v4_init_pool(size_t reserved) {
    (void)reserved;
    KMM_ATOMIC_STORE(g_kmm_v4_offset, 0);
    // 方案 A：初始化 survivor slab 桶
    static const size_t bucket_sizes[KMM_V4_SLAB_BUCKETS] = {8,16,32,64,128,256,512,1024,2048};
    size_t slab_total = 0;
    for (int i = 0; i < KMM_V4_SLAB_BUCKETS; i++) {
        size_t bsize = bucket_sizes[i];
        g_kmm_v4_survivor.buckets[i].bucket_size = bsize;
        g_kmm_v4_survivor.buckets[i].level0.slots = g_kmm_v4_survivor_storage + slab_total;
        g_kmm_v4_survivor.buckets[i].level0_end =
            g_kmm_v4_survivor.buckets[i].level0.slots + KMM_V4_SLAB_SLOTS * bsize;
#if KMM_THREAD_SAFETY_LEVEL >= 1
        // 静态池：预分配，直接就绪（原子发布：并发读者用 acquire 读）
        __atomic_store_n(&g_kmm_v4_survivor.buckets[i].level0_state, 2, __ATOMIC_RELEASE);
#else
        g_kmm_v4_survivor.buckets[i].level0_state = 2;  // 静态池：预分配，直接就绪
#endif
        g_kmm_v4_survivor.buckets[i].level0.bitmap = g_kmm_v4_survivor.buckets[i].bitmap0;
        g_kmm_v4_survivor.buckets[i].level0.fmark = g_kmm_v4_survivor.buckets[i].fmark0;
        g_kmm_v4_survivor.buckets[i].level0.slots_count = KMM_V4_SLAB_SLOTS;
        g_kmm_v4_survivor.buckets[i].level_count = 1;
        g_kmm_v4_survivor.buckets[i].cur_level = 0;
        g_kmm_v4_survivor.buckets[i].total_slots = KMM_V4_SLAB_SLOTS;
        slab_total += bsize * KMM_V4_SLAB_SLOTS;
        memset(g_kmm_v4_survivor.buckets[i].bitmap0, 0,
               sizeof(g_kmm_v4_survivor.buckets[i].bitmap0));
        memset(g_kmm_v4_survivor.buckets[i].fmark0, 0,
               sizeof(g_kmm_v4_survivor.buckets[i].fmark0));
#if KMM_THREAD_SAFETY_LEVEL >= 1
        __atomic_store_n(&g_kmm_v4_survivor.buckets[i].level0.free_hint, 0, __ATOMIC_RELAXED);
#else
        g_kmm_v4_survivor.buckets[i].level0.free_hint = 0;
#endif
    }
    // 大对象区：slab 桶之后的剩余空间
    g_kmm_v4_survivor.large_base = g_kmm_v4_survivor_storage + slab_total;
    g_kmm_v4_survivor.large_capacity = KMM_V4_SURVIVOR_REGION_SIZE - slab_total;
    KMM_ATOMIC_STORE(g_kmm_v4_survivor.large_offset, 0);
    kmm_v4_survivor_mark_initialized();
}

static inline void kmm_v4_destroy_pool(void) {
    KMM_ATOMIC_STORE(g_kmm_v4_offset, 0);
    KMM_ATOMIC_STORE(g_kmm_v4_survivor.large_offset, 0);
    kmm_v4_survivor_mark_uninitialized();
}
#else
void* kmm_v4_malloc(size_t size);
void* kmm_v4_calloc(size_t num, size_t size);
void  kmm_v4_free(void* ptr);
void* kmm_v4_realloc(void* ptr, size_t size);
void* kmm_v4_strdup(const char* s);
void  kmm_v4_init_pool(size_t reserved);
void  kmm_v4_destroy_pool(void);
#endif

// ==================== 编译期检查 ====================
_Static_assert(KMM_V4_POOL_SIZE > 0, "Pool size must be positive");
_Static_assert((KMM_V4_ALIGNMENT & (KMM_V4_ALIGNMENT - 1)) == 0, "Alignment must be power of 2");

#ifdef __cplusplus
}
#endif

#endif // KMM_SCOPED_ALLOCATOR_V4_H
