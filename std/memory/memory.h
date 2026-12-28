/**
 * std/memory/memory.h - Kaula 标准库内存模块
 *
 * 提供 KMM V4 分配器的高级接口，替代 std_malloc
 * KMM V4 是一个作用域感知的 bump allocator，比 malloc/free 快 5-10x
 *
 * 使用方式:
 *   import std.memory
 *   let ptr = std.memory.kmm_v4_alloc(1024)
 *   // ... 使用 ptr ...
 *   // 作用域退出时自动回收，无需手动 free
 *
 * 性能对比:
 *   - kmm_v4_alloc: ~10ns (bump pointer)
 *   - std_malloc:   ~50-100ns (系统 malloc)
 *   - 快 5-10x
 */

#ifndef KAULA_STD_MEMORY_H
#define KAULA_STD_MEMORY_H

/* 标记本头文件提供了 extern 声明，防止 kmm_scoped_allocator_v4.h 中的
   static inline 定义产生 static/extern 冲突（Linux GCC 严格检查） */
#define KMM_V4_EXTERNAL_DECLS

#include <stddef.h>
#include <stdint.h>
#include <stdbool.h>

/* KMM V5 兼容层 API（新入口；旧 kmm_v4_* 保持不变） */
#include "../../src/kmm5.h"

/* ============================================================================
 * KMM V4 核心分配函数
 * ============================================================================ */

/**
 * kmm_v4_alloc - 从 KMM V4 池中分配内存
 * @size: 要分配的字节数
 *
 * 返回: 分配的内存指针，失败返回 NULL
 *
 * 特点:
 *   - 从线程本地 bump pool 分配，无需系统调用
 *   - 分配的内存在作用域退出时自动回收
 *   - 不支持单独 free（bump allocator 设计）
 *   - 8 字节对齐
 *
 * 示例:
 *   int* arr = kmm_v4_alloc(100 * sizeof(int));
 */
/* 慢路径实体（refill / 全局池 / 溢出与诊断处理），供内联快路径回退。
 * 仅 hosted 构建链接 std/memory/memory.c；freestanding（静态池）构建不链接该文件，
 * 其 kmm_v4_alloc 由 src/kaula_freestanding_runtime.c 转发到 kmm_v4_alloc_auto。
 * 因此下面的内联快路径必须同样限定 hosted，否则 freestanding 生成 TU 会引用
 * 不存在的 kmm_v4_alloc_slow 符号（L5 语料链接期 undefined symbol）。 */
#if !defined(KAULA_FREESTANDING) && !defined(KMM_V4_STATIC_POOL)
extern void* kmm_v4_alloc_slow(size_t size);
#endif

/* 导出版 TU（memory.c）定义 KMM_V4_ALLOC_IMPL，避免 static inline 与外部符号冲突。
 * 生成 TU 与 stdlib TU 通过内联快路径省去一次跨 TU 调用 + 完整慢路径栈帧：
 * 16B/64B 定长 churn 等热路径只需 TLS 读 + 指针加法，与 bump 语义完全一致。
 * freestanding / 静态池不走内联，保留 extern，由 kaula_freestanding_runtime.c 提供符号。 */
#if !defined(KAULA_FREESTANDING) && !defined(KMM_V4_STATIC_POOL) && !defined(KMM_V4_ALLOC_IMPL)
static inline void* kmm_v4_alloc(size_t size) {
#if !KMM_V4_DEBUG_MODE && !defined(KMM_V4_DEBUG) && KMM_V4_HAS_TLS
    const size_t mask = KMM_V4_ALIGNMENT - 1;
    if (KMM_V4_LIKELY(size > 0 && size <= SIZE_MAX - mask)) {
        size_t aligned = (size + mask) & ~mask;
        size_t off = g_kmm_v4_thread_heap.offset;
        if (KMM_V4_LIKELY(aligned <= g_kmm_v4_thread_heap.capacity - off)) {
            uint8_t* ptr = g_kmm_v4_thread_heap.base + off;
            g_kmm_v4_thread_heap.offset = off + aligned;
            return ptr;
        }
    }
#endif
    return kmm_v4_alloc_slow(size);
}
#else
void* kmm_v4_alloc(size_t size);
#endif

/**
 * kmm_v4_calloc - 从 KMM V4 池中分配并清零内存
 * @count: 元素数量
 * @size: 每个元素的字节数
 *
 * 返回: 分配的内存指针（已清零），失败返回 NULL
 *
 * 示例:
 *   int* arr = kmm_v4_calloc(100, sizeof(int));  // 分配 100 个 int，全部为 0
 */
void* kmm_v4_calloc(size_t count, size_t size);

/**
 * kmm_v4_realloc - 重新分配内存（有限支持）
 * @ptr: 原内存指针
 * @new_size: 新的大小
 *
 * 返回: 新的内存指针，失败返回 NULL
 *
 * 注意：
 *  - 对 survivor slab 指针（slab 分配器管理的小对象提升）：
 *    若 new_size <= 原槽位 bucket_size，直接返回原指针（不缩小）；
 *    若 new_size > 原槽位，分配新内存并复制，释放旧 slab 槽位（精确回收）。
 *  - 对 bump 区域指针（主池 TLAB/扩展段/survivor 大对象区 bump）：
 *    bump allocator 无 per-object header，无法得知 old_size，因此
 *    new_size <= old_size 返回原指针的契约在此区域**不保证**。
 *    实现采用 always-copy + 保守复制到区域尾（安全但无法精确返回原指针）。
 *  - 非 KMM 区域指针：若开启 KMM_V4_ENABLE_FALLBACK，走 libc realloc；
 *    否则返回新分配（调用方自行承担 old_size 未知的风险）。
 */
void* kmm_v4_realloc(void* ptr, size_t new_size);

/**
 * kmm_v4_free - 释放内存（KMM V4 中为空操作）
 * @ptr: 要释放的内存指针
 *
 * 注意: KMM V4 使用 bump allocator，内存通过作用域退出批量回收
 * 此函数存在是为了 API 兼容性，实际上什么都不做
 *
 * 你不需要调用此函数 - 作用域退出时会自动回收
 */
void kmm_v4_free(void* ptr);

/**
 * kmm_v4_malloc - kmm_v4_alloc 的别名（兼容旧 API）
 * @size: 要分配的字节数
 *
 * 等价于 kmm_v4_alloc
 */
void* kmm_v4_malloc(size_t size);

/**
 * kmm_v4_strdup - 复制字符串（使用 KMM V4 分配器）
 * @s: 源字符串
 *
 * 返回: 新分配的字符串副本，失败返回 NULL
 */
void* kmm_v4_strdup(const char* s);

/* ============================================================================
 * 对齐分配
 * ============================================================================ */

/**
 * kmm_v4_alloc_aligned - 分配指定对齐的内存
 * @size: 要分配的字节数
 * @alignment: 对齐要求（必须是 2 的幂）
 *
 * 返回: 对齐的内存指针，失败返回 NULL
 *
 * 示例:
 *   // 分配 64 字节对齐的内存（用于 SIMD）
 *   void* buf = kmm_v4_alloc_aligned(1024, 64);
 */
void* kmm_v4_alloc_aligned(size_t size, size_t alignment);

/* ============================================================================
 * 幸存段（slab / 页式）分配
 * ============================================================================ */

/**
 * kmm_v4_global_alloc - 从幸存段分配长寿命对象（暴露 kmm_v4_alloc_global）
 * @size: 要分配的字节数
 *
 * 与 kmm_v4_alloc（bump/TLAB，作用域批量回收）不同，此路径按尺寸落 slab 桶，
 * 支持逐对象立即释放（见 kmm_v4_global_free）。
 *
 * 与 kmm_v4_alloc_auto 等热路径一致：当本 TU 已展开 kmm 分配器头（生成的 C
 * 经 kaula.h 展开）时走 static inline，slab 快路径直接内联进调用方，省掉跨
 * TU 调用；纯 std 模块 TU 只拿到 kmm 头，保留 extern 声明，由 memory.c 提供
 * 符号。Kaula 侧通过 stdlib.json 的签名声明调用，两种情况下都能落到实现。
 *
 * 返回: 分配的内存指针，失败返回 NULL
 */
/* V5 路由只在 **hosted** 构建启用：freestanding（静态池）构建不链接 kmm5.o，
 * 走这里的路由会在链接期缺 kmm5_alloc（"undefined symbol: kmm5_alloc"）。
 * freestanding 侧由 kaula_freestanding_runtime.c 提供同名转发
 * （→ kmm_v4_alloc_global）✓。 */
#if defined(KMM_SCOPED_ALLOCATOR_V4_H) && !defined(KAULA_FREESTANDING) && !defined(KMM_V4_STATIC_POOL)
static inline void* kmm_v4_global_alloc(size_t size) {
    /* V5 路由：统一走 kmm5_alloc（HEAP），OOM 可经 kmm5_set_oom_handler 诊断 */
    return kmm5_alloc(size);
}
#else
void* kmm_v4_global_alloc(size_t size);
#endif

/**
 * kmm_v4_global_free - 立即释放幸存段对象
 * @ptr: kmm_v4_global_alloc 返回的指针
 *
 * 返回: true 表示成功释放；false 表示 ptr 不属于幸存段或已释放
 *
 * 注意: 传入 bump 区域（kmm_v4_alloc）的指针会快速失败返回 false，
 *       那类内存仍由作用域退出批量回收。
 */
/* 同上：freestanding 构建不链接 kmm5.o → 保持 extern，由
 * kaula_freestanding_runtime.c 的转发提供（→ kmm_v4_survivor_free）✓ */
#if defined(KMM_SCOPED_ALLOCATOR_V4_H) && !defined(KAULA_FREESTANDING) && !defined(KMM_V4_STATIC_POOL)
static inline bool kmm_v4_global_free(void* ptr) {
    /* V5 路由：精确释放走 kmm5_release（与 kmm_v4_survivor_free 同语义） */
    return kmm5_release(ptr);
}
#else
bool kmm_v4_global_free(void* ptr);
#endif

/* ============================================================================
 * C2 修复：生成码分配判空兜底
 * ============================================================================
 * 生成码对 kmm5 系分配（kmm5_alloc / alloc_zero / alloc_in / region_new）
 * 的结果判空，失败时调用 kaula_oom_die 触发致命路径——保证 OOM handler
 * 在生成码层面真实可达（handler 自救失败不再静默 NULL 解引用）。
 *
 * hosted（链接 kmm5.o）→ 转发 kmm5_oom_die（打印尺寸并 abort）；
 * freestanding / 静态池 → 不链接 kmm5.o，静态池分配语义下不会拿到 NULL，
 * 提供一个不返回的桩保证链接完整（防御性，正常控制流不可达）。 */
#if defined(KMM_SCOPED_ALLOCATOR_V4_H) && !defined(KAULA_FREESTANDING) && !defined(KMM_V4_STATIC_POOL)
static inline void kaula_oom_die(size_t size) {
    kmm5_oom_die(size);
}
#else
static inline void kaula_oom_die(size_t size) {
    /* freestanding / 静态池：无 kmm5 兜底入口。
     * 原来这里是 `for(;;){}` —— 分配失败时**静默死循环**：既不报错也不返回，
     * 程序表现成"卡死"，排障时完全看不出是 OOM。改为走 runtime 的致命错误
     * 通道（裸机：弱钩子 kaula_fatal + trap；托管：打印 + abort），
     * 让 OOM 变成**可诊断的失败**。 */
    (void)size;
    {
        extern void kaula_fatal(const char* msg) __attribute__((weak));
        if (kaula_fatal) kaula_fatal("Kaula: out of memory");
    }
    __builtin_trap();
}
#endif

/* ============================================================================
 * KMM V5 region API（stdlib 桥接）
 * region 是独立 bump arena（malloc 后端），region_free 一次性回收全部内存，
 * 是"对象树/子树生命周期"的批量回收入口。
 * 自动配对回收（编译器侧 region_auto_free.go）：region_new 接收者离开声明
 * 作用域时由生成码自动调用 region_free 并置 NULL；显式 free 优先
 * （同一函数内手写过 region_free 的句柄不再自动回收）；句柄/region 内存
 * 逃逸（return / 别名拷贝 / 写穿容器 / 传给会回收 region 的函数）时
 * 保守让路给手动管理。详见 docs/kmm5.md §3.6。
 * ============================================================================ */
/* KMM V5 region API（stdlib 桥接）。
 * kmm5.h 已在本头文件顶部 include，提供真实声明（kmm5_region_t*）；
 * 此处仅做 void* 形态的薄包装，方便生成代码以不透明句柄调用。 */
static inline void* kaula_region_new(void) {
    return (void*)kmm5_region_new();
}
static inline void* kaula_region_alloc(size_t size, void* region) {
    return kmm5_alloc_in(size, (kmm5_region_t*)region);
}
static inline void kaula_region_free(void* region) {
    kmm5_region_free((kmm5_region_t*)region);
}

/* ============================================================================
 * 作用域管理
 * ============================================================================ */

/**
 * kmm_v4_scope_enter - 进入新的内存作用域
 *
 * 保存当前分配偏移量，之后的所有分配都在这个作用域内
 * 作用域退出时，该作用域内分配的所有内存会被自动回收
 *
 * 典型用法（由 KMM_V4_SCOPE_START/END 宏自动管理）:
 *   KMM_V4_SCOPE_START {
 *       void* p1 = kmm_v4_alloc(100);
 *       void* p2 = kmm_v4_alloc(200);
 *       // ... 使用 p1, p2 ...
 *   } KMM_V4_SCOPE_END;
 *   // p1, p2 指向的内存已自动回收
 */
void kmm_v4_scope_enter(void);

/**
 * kmm_v4_scope_exit - 退出当前内存作用域
 *
 * 回收该作用域内分配的所有内存
 * 必须与 kmm_v4_scope_enter 配对使用
 */
void kmm_v4_scope_exit(void);

/* ============================================================================
 * 状态查询
 * ============================================================================ */

/**
 * kmm_v4_usage - 查询当前内存使用量
 *
 * 返回: 已使用的字节数
 */
size_t kmm_v4_usage(void);
size_t kmm_v4_total_usage(void);

/**
 * kmm_v4_available - 查询剩余可用内存
 *
 * 返回: 剩余可用的字节数
 */
size_t kmm_v4_available(void);

/**
 * kmm_v4_capacity - 查询总池容量
 *
 * 返回: 总池大小（字节）
 */
size_t kmm_v4_capacity(void);

/**
 * kmm_v4_reset - 重置分配器（回收所有内存）
 *
 * 警告: 这会重置整个分配器，所有之前的分配都将失效
 * 仅在确定不再需要任何已分配内存时使用
 */
void kmm_v4_reset(void);

/**
 * kmm_v4_idle_reclaim - 空闲期回收（P1 削峰平谷）
 *
 * 在空闲时调用（异步 idle worker、请求间隙、循环外的显式维护点）：
 *   - 清页式大对象池中的**冷块**（保留最近释放的一小部分热块，
 *     因此"复用免 mmap"的快路径不受影响 —— 无性能损失）
 *   - 归还全空扩展段
 *   - 需要时 malloc_trim(0)，补上 glibc 动态 mmap 阈值导致的"free 不还 OS"
 *
 * 内置迟滞：需连续多次观察到池量超稳态预算才真正动作，避免
 * "刚清完立刻又要回来"的 mmap 抖动。
 *
 * 返回: 本次实际归还的字节数；0 = 因迟滞未动作或无内存可回收
 */
size_t kmm_v4_idle_reclaim(void);

/* ============================================================================
 * 类型安全的便捷宏
 * ============================================================================ */

/**
 * KMM_V4_ALLOC(type) - 类型安全的单对象分配
 *
 * 示例:
 *   int* p = KMM_V4_ALLOC(int);           // 分配 1 个 int
 *   Point* pt = KMM_V4_ALLOC(Point);      // 分配 1 个 Point
 */
#ifndef KMM_V4_ALLOC
#define KMM_V4_ALLOC(type) \
    ((type*)kmm_v4_alloc(sizeof(type)))
#endif

#ifndef KMM_V4_ALLOC_ZERO
#define KMM_V4_ALLOC_ZERO(type) \
    ((type*)kmm_v4_calloc(1, sizeof(type)))
#endif

#ifndef KMM_V4_ALLOC_ARRAY
#define KMM_V4_ALLOC_ARRAY(type, count) \
    ((type*)kmm_v4_alloc(sizeof(type) * (count)))
#endif

/**
 * KMM_V4_ALLOC_ARRAY_ZERO(type, count) - 零初始化的数组分配
 *
 * 示例:
 *   int* arr = KMM_V4_ALLOC_ARRAY_ZERO(int, 100);  // 分配 100 个 int，全部为 0
 */
#define KMM_V4_ALLOC_ARRAY_ZERO(type, count) \
    ((type*)kmm_v4_calloc(count, sizeof(type)))

/* ============================================================================
 * 与 std_malloc 的对比 API
 * ============================================================================ */

/**
 * std_malloc - 系统 malloc 的包装（兼容旧代码）
 * @size: 要分配的字节数
 *
 * 返回: 分配的内存指针，失败返回 NULL
 *
 * 注意: 对于新代码，建议使用 kmm_v4_alloc 替代
 * std_malloc 使用系统 malloc，每次分配/释放都有系统调用开销
 * kmm_v4_alloc 使用 bump allocator，快 5-10x
 */
void* std_malloc(size_t size);

/**
 * std_free - 系统 free 的包装（兼容旧代码）
 * @ptr: 要释放的内存指针
 *
 * 注意: 对于新代码，使用 kmm_v4_alloc 时不需要调用 std_free
 * 只有通过 std_malloc 分配的内存才需要 std_free
 */
void std_free(void* ptr);

/* ============================================================================
 * SOR 所有权操作
 * ============================================================================ */

/**
 * std_yield - 所有权转移（SOR 语义）
 * @src: 源所有权指针
 * @dst: 目标指针
 *
 * 返回: dst 指针
 *
 * 编译器在释放模式下展开为简单的赋值+清零
 * src 失效，dst 获得所有权
 */
void* std_yield(void* src, void* dst);

/**
 * std_release - 所有权分发（SOR 语义）
 * @src: 源所有权指针
 *
 * 返回: src 指针（供后续访问）
 *
 * 将只读访问权分发给多个持有者
 * 编译器在释放模式下展开为零开销操作
 */
void* std_release(void* src);

/* ============================================================================
 * 快速分配器（兼容旧 API）
 * ============================================================================ */

/**
 * fast_alloc - 快速分配（基于栈的 bump allocator）
 * @size: 要分配的字节数
 *
 * 返回: 分配的内存指针
 *
 * 注意: 这是一个更早期的分配器，建议使用 kmm_v4_alloc 替代
 */
void* fast_alloc(size_t size);

/**
 * fast_calloc - 快速零初始化分配
 * @num: 元素数量
 * @size: 每个元素的字节数
 *
 * 返回: 分配的内存指针（已清零）
 */
void* fast_calloc(size_t num, size_t size);

/**
 * fast_free - 快速释放
 * @ptr: 要释放的内存指针
 */
void fast_free(void* ptr);

/* ============================================================================
 * 作用域分配（兼容旧 API）
 * ============================================================================ */

/**
 * kaula_scope_enter - 进入作用域（兼容旧 API）
 *
 * 等价于 kmm_v4_scope_enter
 */
void kaula_scope_enter(void);

/**
 * kaula_scope_exit - 退出作用域（兼容旧 API）
 *
 * 等价于 kmm_v4_scope_exit
 */
void kaula_scope_exit(void);

/**
 * kaula_scope_alloc - 作用域内分配（兼容旧 API）
 * @size: 要分配的字节数
 *
 * 等价于 kmm_v4_alloc
 */
void* kaula_scope_alloc(size_t size);

/**
 * kaula_scope_free - 作用域内释放（兼容旧 API）
 * @ptr: 要释放的内存指针
 *
 * 等价于 kmm_v4_free（空操作）
 */
void kaula_scope_free(void* ptr);

#endif /* KAULA_STD_MEMORY_H */