/* 暴露 BSD 扩展（如 macOS 的 MAP_ANON），需在所有 #include 前定义 */
#ifdef __APPLE__
#ifndef _DARWIN_C_SOURCE
#define _DARWIN_C_SOURCE
#endif
#else
/* glibc 在严格 -std=cNN 下需 _GNU_SOURCE（隐含 _DEFAULT_SOURCE）才暴露 MAP_ANONYMOUS */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#endif

#include "kmm_scoped_allocator_v4.h"

#ifndef KMM_V4_STATIC_POOL
#ifdef _WIN32
#include <windows.h>
#else
#include <sys/mman.h>   // mmap, PROT_READ, MAP_PRIVATE 等
#include <unistd.h>      // sysconf
/* macOS 仅提供 MAP_ANON，无 MAP_ANONYMOUS；在此兼容 */
#ifndef MAP_ANONYMOUS
#ifdef MAP_ANON
#define MAP_ANONYMOUS MAP_ANON
#endif
#endif
#endif
#endif
#ifndef KAULA_FREESTANDING
#include <string.h>
#include <stdlib.h>   // Task #17：扩展段扩容用 malloc / free
#if defined(__linux__) && !defined(KAULA_FREESTANDING)
#include <malloc.h>   // P1：malloc_trim（glibc 动态 mmap 阈值导致 RSS 不回落）
#endif
#endif

// ==================== 按需提交的虚拟内存池 ====================
// 修复 #25：reserve 大小使用 KMM_V4_POOL_SIZE 宏，受 SOR 估算影响
// 修复 #3：pool_ensure_init 使用 call_once / 双检锁保证线程安全

#ifdef KMM_V4_STATIC_POOL
// freestanding 模式：静态数组池，由链接脚本或编译器在 BSS 段分配
uint8_t g_kmm_v4_pool[KMM_V4_POOL_SIZE];
size_t g_kmm_v4_pool_capacity = KMM_V4_POOL_SIZE;
#else
uint8_t* g_kmm_v4_pool = NULL;
size_t g_kmm_v4_pool_capacity = 0;
#endif

// 定义的类型必须与头文件 extern 声明**逐字一致**，且不随 KMM_THREAD_SAFETY_LEVEL
// 变形：std .o 与用户 TU 可能从不同的 -O 推出不同的级别（见头文件
// "KMM_ATOMIC_TYPE 必须与优化级别无关"一节）。级别只影响操作方式。
KMM_ATOMIC_TYPE g_kmm_v4_offset = 0;

KMM_TLS kmm_scope_stack_t g_kmm_v4_scope_stack = { .frames = {{0, 0}}, .depth = 0 };

// 修复 #1：per-thread heap 替代旧的 TLAB
KMM_TLS kmm_thread_heap_t g_kmm_v4_thread_heap = { NULL, 0, 0, 0 };

// TLAB 区域登记表（元数据独立于 payload，绝不向对象区写 header）
KMM_TLS kmm_tlab_registry_t g_kmm_v4_tlab_registry = {0};

// ==================== Survivor 段（方案 A：slab 分配器） ====================
#ifdef KMM_V4_STATIC_POOL
// 静态池：slab 桶 slots + 大对象区统一从一块静态数组划分
__attribute__((aligned(KMM_V4_ALIGNMENT)))
uint8_t g_kmm_v4_survivor_storage[KMM_V4_SURVIVOR_REGION_SIZE];
#else
// 动态池（方案 A）：无大对象 bump 区（slab 密档覆盖 ≤1MB，超大对象页式）。
// large_base/capacity 保留符号兼容（恒 NULL/0，header 不再使用）。
uint8_t* g_kmm_v4_survivor_large_base = NULL;
size_t   g_kmm_v4_survivor_large_capacity = 0;
#endif

// survivor 段全局状态
kmm_survivor_state_t g_kmm_v4_survivor = {0};

#ifdef KMM_V4_DEBUG
KMM_ATOMIC_TYPE g_kmm_v4_peak = 0;
KMM_ATOMIC_TYPE g_kmm_v4_alloc_count = 0;
#endif

kmm_context_t g_kmm_ctx = { .is_initialized = false };

// 已提交的字节数（始终 >= g_kmm_v4_offset）
// Task #25（审计 D2）：LEVEL>=1 时 refill 并发耗尽会并发调用
// pool_commit_up_to 做 read-modify-write，原子化同 survivor 计数器口径。
// 类型固定为 KMM_ATOMIC_TYPE（不随级别变形）：KMM_ATOMIC_STORE 在 level 0 下
// 也只是普通赋值，零开销。
static KMM_ATOMIC_TYPE g_committed_bytes = 0;

// ==================== 多段自动扩容（Task #17） ====================
// 全局池耗尽时通过系统 malloc 追加新段（链式段表，追加到链尾以保持
// 安装顺序），绝不整体 realloc/搬移（池内有大量活跃指针）。
// g_kmm_v4_offset 为跨段统一额度计数器：[0, pool_capacity) 对应首段，
// 超出部分按段链顺序落入扩展段。扩展段内存随段链存活到 destroy_pool。
// 线程安全口径与现状一致：KMM_THREAD_SAFETY_LEVEL>=1 时 grow 用原子标志
// 串行化（双检自旋，同 pool_ensure_init 口径），段链仅在 grow 内修改；
// 单线程模式无额外开销。freestanding（KMM_V4_STATIC_POOL）无 malloc，
// kmm_v4_pool_grow 恒返回 0，行为与旧版一致。
typedef struct kmm_v4_extra_seg {
    uint8_t* base;                    // 段内存起点（KMM_V4_ALIGNMENT 对齐）
    size_t   capacity;                // 段可用字节数
    struct kmm_v4_extra_seg* next;    // 下一段（安装顺序）
} kmm_v4_extra_seg_t;

// Task #25：段链暴露给头文件内联的 kmm_v4_pool_trim_tail（扩展段归还）
kmm_v4_extra_seg_t* g_kmm_v4_extra_head = NULL;  // 段链头（最早安装）
kmm_v4_extra_seg_t* g_kmm_v4_extra_tail = NULL;  // 段链尾（追加/归还用）
#define g_extra_head g_kmm_v4_extra_head
#define g_extra_tail g_kmm_v4_extra_tail

// 类型固定为 KMM_ATOMIC_TYPE（不随级别变形）。
KMM_ATOMIC_TYPE g_kmm_v4_extra_capacity = 0;
/*
 * 互斥标志只在"动态池 + 需要线程安全"时才存在：
 *   - 静态池（裸机）不扩容，trim_tail 也不接管归还，用不到；
 *   - level 0 是单线程口径，Double-Checked Locking 整段被编译掉。
 * 任一条件不成立就只剩一个没人读的 static 变量 —— 除了 -Wunused-variable，
 * 更糟的是它会让读者以为该路径在这个配置下仍然存在。
 * 下面的使用点用同样的条件包着，两边必须一起改。
 */
#if !defined(KMM_V4_STATIC_POOL) && KMM_THREAD_SAFETY_LEVEL >= 1
static KMM_ATOMIC_TYPE g_grow_flag = 0;  // 0=空闲, 1=扩容中
#endif

// 单个扩展段的最小尺寸（默认 1MB，可 -D 覆盖；每次 refill 仅消耗
// KMM_TLS_BUFFER_SIZE，过小的段会放大段链长度）
#ifndef KMM_V4_GROW_SEG_SIZE
#define KMM_V4_GROW_SEG_SIZE (1024 * 1024)
#endif

// 前向声明：扩展段归还主体与水位读取（定义在文件后半部分）。
// P1 · 方案 2 让 kmm_v4_pool_grow 与 kmm_v4_idle_reclaim 能在这两个
// 静态函数定义之前就调用它们。
#ifndef KMM_V4_STATIC_POOL
static size_t pool_trim_tail_locked(size_t watermark);
static inline size_t pool_watermark(void);
#endif

// 修复 #3：线程安全的一次性初始化
// 标志类型固定（不随级别变形），level 0 下整段双检锁被编译掉，
// 标志本身也就没有意义，跟着一起去掉（否则只是 -Wunused-variable）。
#if !defined(KMM_V4_STATIC_POOL) && KMM_THREAD_SAFETY_LEVEL >= 1
// 使用原子标志做双检锁
static KMM_ATOMIC_TYPE g_pool_init_flag = 0;
#endif

// ==================== 平台虚拟内存 ====================

static void pool_ensure_init(void) {
#ifdef KMM_V4_STATIC_POOL
    // freestanding 模式：池已在 BSS 段静态分配，无需 OS 调用
    if (KMM_ATOMIC_LOAD(g_committed_bytes) == 0) {
        KMM_ATOMIC_STORE(g_committed_bytes, 0);
        g_kmm_v4_offset = 0;
    }
#else
    // 修复 #3：双检锁保证多线程下只初始化一次
    if (g_kmm_v4_pool != NULL) return;

#if KMM_THREAD_SAFETY_LEVEL >= 1
    // CAS 标志：0=未初始化, 1=初始化中, 2=已完成
    // ⚠ 内存序：抢到锁的线程用 release 发布"已完成"，等待方用 acquire 读——
    // 否则等待方只看到"标志=2"却看不到初始化写的元数据（数据竞争）。
    size_t expected = 0;
    if (!__atomic_compare_exchange_n(&g_pool_init_flag, &expected, 1, 0,
                                     __ATOMIC_ACQ_REL, __ATOMIC_ACQUIRE)) {
        // 其他线程正在初始化，等待完成
        while (__atomic_load_n(&g_pool_init_flag, __ATOMIC_ACQUIRE) != 2) {
            // 自旋等待
        }
        return;
    }
#endif

    // 修复 #25：使用 KMM_V4_POOL_SIZE 宏，受 SOR 估算影响
    size_t reserve_size = KMM_V4_POOL_SIZE;
#ifdef _WIN32
    g_kmm_v4_pool = (uint8_t*)VirtualAlloc(NULL, reserve_size, MEM_RESERVE, PAGE_READWRITE);
#else
    void* p = mmap(NULL, reserve_size, PROT_READ|PROT_WRITE, MAP_PRIVATE|MAP_ANONYMOUS, -1, 0);
    g_kmm_v4_pool = (p == MAP_FAILED) ? NULL : (uint8_t*)p;
#endif
    if (g_kmm_v4_pool) {
        g_kmm_v4_pool_capacity = reserve_size;
        KMM_ATOMIC_STORE(g_committed_bytes, 0);
    }

#if KMM_THREAD_SAFETY_LEVEL >= 1
    __atomic_store_n(&g_pool_init_flag, 2, __ATOMIC_RELEASE);
#endif
#endif
}

// 提交从 base+committed 到 base+needed 之间的页面
// 优化：使用批量提交粒度，减少 VirtualAlloc 调用频率
static void pool_commit_up_to(size_t needed) {
#ifdef KMM_V4_STATIC_POOL
    // freestanding 模式：静态池已全部"提交"，直接更新计数
    if (needed > g_kmm_v4_pool_capacity) needed = g_kmm_v4_pool_capacity;
    // D2 修复：CAS 循环保证计数器单调不回退
    size_t committed = KMM_ATOMIC_LOAD(g_committed_bytes);
    for (;;) {
        if (needed <= committed) return;
        if (KMM_ATOMIC_CAS_STRONG(g_committed_bytes, committed, needed)) return;
        // CAS 失败：committed 已被其他线程推进，重试
    }
#else
    // D2 修复：CAS 循环保证计数器单调不回退。
    // 线程安全分析：
    //  - 快照 committed → 若 needed ≤ committed 直接返回
    //  - 计算 commit_end → CAS(g_committed_bytes, committed, commit_end)
    //  - CAS 失败说明另一个线程已推进计数器，重读后重试
    //  - Windows VirtualAlloc MEM_COMMIT 对已提交区域是幂等的，并发提交重叠区间安全
    size_t committed = KMM_ATOMIC_LOAD(g_committed_bytes);
    for (;;) {
        if (needed <= committed) return;
        // 对齐到 KMM_BATCH_COMMIT_SIZE 边界（批量提交，减少系统调用）
        size_t commit_end = (needed + KMM_BATCH_COMMIT_SIZE - 1) & ~(KMM_BATCH_COMMIT_SIZE - 1);
        if (commit_end > g_kmm_v4_pool_capacity) commit_end = g_kmm_v4_pool_capacity;
        if (commit_end <= committed) return;
        size_t commit_size = commit_end - committed;
#ifdef _WIN32
        // 先提交页面（幂等），再 CAS 推进计数器
        // 若 CAS 失败说明别的线程已经推进到 >= commit_end，重试时 needed<=committed 即返回
        if (commit_size > 0) {
            VirtualAlloc(g_kmm_v4_pool + committed, commit_size, MEM_COMMIT, PAGE_READWRITE);
        }
#else
        (void)commit_size;  // Linux: mmap 自动按需提交
#endif
        if (KMM_ATOMIC_CAS_STRONG(g_committed_bytes, committed, commit_end)) return;
        // CAS 失败：committed 被更新为当前值，下一轮重试
    }
#endif
}

// 供 header inline 函数调用的提交接口（静态池模式下 header 提供 no-op 内联版）
#ifndef KMM_V4_STATIC_POOL
__attribute__((used))
void kmm_v4_pool_commit(size_t needed) {
    pool_commit_up_to(needed);
}
#endif

// ==================== Survivor 段初始化与提交 ====================

// 重复释放计数（发布期计数并拒绝，调试期 fail-fast）。
// ⚠ 必须定义在 static-pool 排除块**之外**：freestanding（静态池）构建同样
// 会引用它（kmm_v4_slab_free_from_bucket → kmm_v4_double_free_report），
// 放进动态池分支会让 freestanding 链接期缺符号（"undefined symbol:
// g_kmm_v4_double_free_count"）。
KMM_ATOMIC_TYPE g_kmm_v4_double_free_count = 0;
// 重复释放的处置策略：调试期默认 abort（fail-fast），发布期只计数并拒绝。
// 测试可临时置 0 以断言"重复释放被拒绝"这条语义本身。
int kmm_v4_double_free_abort =
#if KMM_V4_DEBUG_MODE
    1;
#else
    0;
#endif

#if !defined(KMM_V4_STATIC_POOL)
// 线程安全的 survivor 段一次性初始化标志。
// level 0（单线程）下双检锁被编译掉，标志同样不需要存在。
#if KMM_THREAD_SAFETY_LEVEL >= 1
static KMM_ATOMIC_TYPE g_survivor_init_flag = 0;
#endif

// 动态池（方案 A）：survivor 元数据由 header 的 kmm_v4_survivor_lazy_init
// 一次性建立（50 档 bucket_size/slots_count，slots=NULL 懒分配）。
// 这里只做线程安全的双检包装，不再 mmap 大对象区、不再预分配桶。
void kmm_v4_survivor_ensure_init(void) {
    if (kmm_v4_survivor_initialized()) return;
#if KMM_THREAD_SAFETY_LEVEL >= 1
    // 内存序同 pool：release 发布 + acquire 等待，保证"看到已初始化"就一定
    // 能看到完整的桶元数据（否则并发首分配会读到半初始化的桶 → 落错档）。
    size_t expected = 0;
    if (!__atomic_compare_exchange_n(&g_survivor_init_flag, &expected, 1, 0,
                                     __ATOMIC_ACQ_REL, __ATOMIC_ACQUIRE)) {
        while (__atomic_load_n(&g_survivor_init_flag, __ATOMIC_ACQUIRE) != 2) {
            // 自旋等待
        }
        return;
    }
#endif
    kmm_v4_survivor_lazy_init();
#if KMM_THREAD_SAFETY_LEVEL >= 1
    __atomic_store_n(&g_survivor_init_flag, 2, __ATOMIC_RELEASE);
#endif
}

// ==================== Span 登记表（KMM V5 Phase 2/5） ====================
// 目标：把"指针 → slab 桶/级"的识别从 O(桶数) 降到 O(log R)。
// 每个已分配的 slab level（level0 或补充区）登记一条 [base,end) 区间；
// 区间只增不删（slot 内存永不搬移），查询用二分定位。
// 用途：debug UAF 探针 / kmm_v4_size_of / 后续 V5 side-table 定位。
// 并发：登记/查询都走自旋锁（登记罕见、查询是 debug 路径，可接受）。
typedef struct kmm_v4_span_entry {
    uint8_t* base;
    uint8_t* end;         // base + slots * bucket_size
    int      bucket_idx;
    size_t   level_idx;
} kmm_v4_span_entry_t;

static kmm_v4_span_entry_t* g_kmm_v4_spans = NULL;
static size_t g_kmm_v4_span_count = 0;
static size_t g_kmm_v4_span_cap = 0;
static KMM_ATOMIC_TYPE g_kmm_v4_span_lock = 0;

static void kmm_v4_span_lock(void) {
    while (KMM_V4_UNLIKELY(__atomic_exchange_n(&g_kmm_v4_span_lock, 1, __ATOMIC_ACQUIRE) != 0)) {
        while (__atomic_load_n(&g_kmm_v4_span_lock, __ATOMIC_RELAXED) != 0) { }
    }
}
static void kmm_v4_span_unlock(void) {
    __atomic_store_n(&g_kmm_v4_span_lock, 0, __ATOMIC_RELEASE);
}

static void kmm_v4_span_register(uint8_t* base, size_t bytes, int bucket_idx, size_t level_idx) {
    if (base == NULL || bytes == 0) return;
    kmm_v4_span_lock();
    if (g_kmm_v4_span_count == g_kmm_v4_span_cap) {
        size_t ncap = g_kmm_v4_span_cap == 0 ? 64 : g_kmm_v4_span_cap * 2;
        kmm_v4_span_entry_t* ns = (kmm_v4_span_entry_t*)realloc(g_kmm_v4_spans, ncap * sizeof(*ns));
        if (ns == NULL) {
            kmm_v4_span_unlock();
            return; // 登记失败仅退化为旧扫描路径，不影响正确性
        }
        g_kmm_v4_spans = ns;
        g_kmm_v4_span_cap = ncap;
    }
    // 按基址有序插入（保持二分不变量）
    size_t lo = 0, hi = g_kmm_v4_span_count;
    while (lo < hi) {
        size_t mid = (lo + hi) / 2;
        if (g_kmm_v4_spans[mid].base < base) lo = mid + 1; else hi = mid;
    }
    memmove(&g_kmm_v4_spans[lo + 1], &g_kmm_v4_spans[lo],
            (g_kmm_v4_span_count - lo) * sizeof(*g_kmm_v4_spans));
    g_kmm_v4_spans[lo].base = base;
    g_kmm_v4_spans[lo].end = base + bytes;
    g_kmm_v4_spans[lo].bucket_idx = bucket_idx;
    g_kmm_v4_spans[lo].level_idx = level_idx;
    g_kmm_v4_span_count++;
    kmm_v4_span_unlock();
}

static void kmm_v4_span_unregister(uint8_t* base) {
    if (base == NULL) return;
    kmm_v4_span_lock();
    for (size_t i = 0; i < g_kmm_v4_span_count; i++) {
        if (g_kmm_v4_spans[i].base == base) {
            memmove(&g_kmm_v4_spans[i], &g_kmm_v4_spans[i + 1],
                    (g_kmm_v4_span_count - i - 1) * sizeof(*g_kmm_v4_spans));
            g_kmm_v4_span_count--;
            break;
        }
    }
    kmm_v4_span_unlock();
}

// 二分定位：命中返回 1 并输出桶/级；未命中返回 0。
int kmm_v4_span_locate(const void* ptr, int* bucket_idx, size_t* level_idx) {
    const uint8_t* p = (const uint8_t*)ptr;
    int found = 0;
    int bi = -1;
    size_t li = 0;
    kmm_v4_span_lock();
    size_t lo = 0, hi = g_kmm_v4_span_count;
    while (lo < hi) {
        size_t mid = (lo + hi) / 2;
        const kmm_v4_span_entry_t* e = &g_kmm_v4_spans[mid];
        if (p < e->base) hi = mid;
        else if (p >= e->end) lo = mid + 1;
        else { bi = e->bucket_idx; li = e->level_idx; found = 1; break; }
    }
    kmm_v4_span_unlock();
    if (found && bucket_idx) *bucket_idx = bi;
    if (found && level_idx) *level_idx = li;
    return found;
}

// 懒分配指定桶的初始区(level 0)槽位内存（首次使用时才分配，50 档不全预分配）
// 线程安全：**状态位 + CAS 独占准备权**（不是"load 后 store"的双检——
// 那种写法下两个线程会各 malloc 一块槽位内存并互相覆盖对方的指针，
// 位图与槽位内存就此对不上：已释放的槽位清不掉、活对象可能被复用）。
// 准备失败（malloc 失败）时状态位回退到 0，等待方据此返回失败而不是死等。
int kmm_v4_survivor_bucket_ensure(int idx) {
    kmm_slab_bucket_t* b = &g_kmm_v4_survivor.buckets[idx];
#if KMM_THREAD_SAFETY_LEVEL >= 1
    size_t st = __atomic_load_n(&b->level0_state, __ATOMIC_ACQUIRE);
    if (st == 2) return 0;                       // 已就绪
    if (st == 1) {                               // 他人正在准备：等它完成
        size_t s;
        while ((s = __atomic_load_n(&b->level0_state, __ATOMIC_ACQUIRE)) == 1) { }
        return (s == 2) ? 0 : -1;                // 准备失败 → 传播失败
    }
    // 抢占准备权（CAS：保证只有一个线程在准备这个桶）
    size_t expected = 0;
    if (!__atomic_compare_exchange_n(&b->level0_state, &expected, 1,
                                     1, __ATOMIC_ACQUIRE, __ATOMIC_RELAXED)) {
        size_t s;
        while ((s = __atomic_load_n(&b->level0_state, __ATOMIC_ACQUIRE)) == 1) { }
        return (s == 2) ? 0 : -1;
    }
#else
    if (b->level0.slots != NULL) return 0;
#endif
    size_t n = b->level0.slots_count;
    if (KMM_V4_UNLIKELY(n == 0)) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
        __atomic_store_n(&b->level0_state, 0, __ATOMIC_RELEASE);  // 允许他人重试
#endif
        return -1;
    }
    size_t bytes = n * b->bucket_size;
    void* p = malloc(bytes);
    if (KMM_V4_UNLIKELY(p == NULL)) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
        __atomic_store_n(&b->level0_state, 0, __ATOMIC_RELEASE);  // 允许他人重试
#endif
        return -1;
    }
    memset(p, 0, bytes);
    // 先写内容再发布（release）：读者以 level0_state 的 acquire 读取，
    // 因此一定看到"slots / end / 位图"三者一致。
    b->level0.slots = (uint8_t*)p;
    b->level0_end = (uint8_t*)p + bytes;
    kmm_v4_span_register((uint8_t*)p, bytes, idx, 0);
#if KMM_THREAD_SAFETY_LEVEL >= 1
    __atomic_store_n(&b->level0_state, 2, __ATOMIC_RELEASE);
#else
    b->level0_state = 2;
#endif
    return 0;
}

// ==================== 桶增长（level 化补充区） ====================
// 背景：size class 是**精确**尺寸档，每档初始固定 256 槽。同一档的存活对象
// 超过初始容量时，旧实现把对象回退到**更大**的档位——16B 的对象被塞进
// 32B…1MB 档，5000 个 16B 对象因此占用 15.6MB（真实数据仅 80KB），
// 并且要为 1MB 档 memset 掉 256MB。这是纯粹的内部碎片 + 无谓的缺页开销。
//
// 现在改为"同档按几何级数增长"：level 0 = 初始 256 槽，level L = 2^L 倍
// 槽位的补充区。对象始终留在精确 size class，分配/释放都走 slab 快路径。
//
// 关键约束：
//  1. 各 level 的槽位内存**永不搬移**——搬移会让已发放的指针悬垂；
//     因此每级都是独立 malloc 区域（补充区永不与其它级共享内存）。
//  2. level 描述符先填完再发布 level_count（release 语义），读侧按
//     acquire 读取，保证"可见的级一定已初始化"。
//  3. 增长走全局自旋锁串行化：避免两个线程同时写同一级描述符。
//  4. 单级字节上限 64MB、单级槽位上限 1M；级数上限 KMM_V4_SLAB_MAX_LEVELS。

static KMM_ATOMIC_TYPE g_slab_grow_lock = 0;

#if KMM_V4_DEBUG_MODE
// ---- kmm_v4_free（no-op）的重复释放检测：调试期哈希表 ----
//
// 直接映射哈希表（1024 槽）：槽位冲突只会"漏检"，不会"误报"——
// 只有槽里记的指针与传入指针完全相同才判为重复释放。
// 地址被重新分配时（kmm_v4_alloc_auto 登记）旧记录失效，因此
// "先 free、后复用地址、再 free"不会被误判。
#define KMM_V4_FREED_REG_CAP 1024   // 2 的幂
static void* g_kmm_v4_freed_reg[KMM_V4_FREED_REG_CAP];

static inline size_t kmm_v4_freed_hash(void* p) {
    uintptr_t v = (uintptr_t)p;
    v ^= v >> 33; v *= (uintptr_t)0xff51afd7ed558ccdULL; v ^= v >> 33;
    return (size_t)(v & (KMM_V4_FREED_REG_CAP - 1));
}

bool kmm_v4_free_registry_check(void* ptr) {
    size_t h = kmm_v4_freed_hash(ptr);
    void** slot = &g_kmm_v4_freed_reg[h];
    if (*slot == ptr) return true;   // 已登记过 → 重复释放
    *slot = ptr;                     // 登记（冲突时覆盖最旧的）
    return false;
}

void kmm_v4_free_registry_note_alloc(void* ptr) {
    size_t h = kmm_v4_freed_hash(ptr);
    if (g_kmm_v4_freed_reg[h] == ptr) g_kmm_v4_freed_reg[h] = NULL;  // 地址复用
}
#endif

static void kmm_v4_slab_grow_lock(void) {
    while (KMM_V4_UNLIKELY(__atomic_exchange_n(&g_slab_grow_lock, 1, __ATOMIC_ACQUIRE) != 0)) {
        while (__atomic_load_n(&g_slab_grow_lock, __ATOMIC_RELAXED) != 0) { }
    }
}
static void kmm_v4_slab_grow_unlock(void) {
    __atomic_store_n(&g_slab_grow_lock, 0, __ATOMIC_RELEASE);
}

int kmm_v4_survivor_bucket_grow(int idx) {
    if (idx < 0 || idx >= KMM_V4_SLAB_BUCKETS) return -1;
    kmm_slab_bucket_t* b = &g_kmm_v4_survivor.buckets[idx];
    kmm_v4_slab_grow_lock();
    size_t lc = kmm_v4_slab_level_count(b);
    if (lc >= KMM_V4_SLAB_MAX_LEVELS) {
        kmm_v4_slab_grow_unlock();
        return -1;
    }
    size_t base_slots = b->level0.slots_count;
    size_t slots = kmm_v4_slab_level_slots(b->bucket_size, base_slots, (int)lc);
    if (slots == 0) {
        kmm_v4_slab_grow_unlock();
        return -1;
    }
    size_t bytes = slots * b->bucket_size;
    uint8_t* mem = (uint8_t*)malloc(bytes);
    if (KMM_V4_UNLIKELY(mem == NULL)) {
        kmm_v4_slab_grow_unlock();
        return -1;
    }
    memset(mem, 0, bytes);
    size_t words = (slots + 63) / 64;
    // kmm_slab_word_t（8 字节对齐类型）：calloc 返回的指针天然 8 字节对齐，
    // 与指针类型携带的对齐信息一致 → 编译器能证明 &bm[word] 对齐，
    // 32 位目标上 8 字节 CAS 内联为 cmpxchg8b（不退化成 libcall）。
    kmm_slab_word_t* bm = (kmm_slab_word_t*)calloc(words, sizeof(kmm_slab_word_t));
    if (KMM_V4_UNLIKELY(bm == NULL)) {
        free(mem);
        kmm_v4_slab_grow_unlock();
        return -1;
    }
    // 逐槽"已释放"标记（重复释放检测用）：1 字节/槽
    uint8_t* fm = (uint8_t*)calloc(slots, sizeof(uint8_t));
    if (KMM_V4_UNLIKELY(fm == NULL)) {
        free(bm);
        free(mem);
        kmm_v4_slab_grow_unlock();
        return -1;
    }
    kmm_slab_level_t* lv = kmm_v4_slab_level(b, lc);
    lv->slots = mem;
    lv->bitmap = bm;
    lv->fmark = fm;
    lv->slots_count = slots;
    lv->free_hint = 0;
    kmm_v4_span_register(mem, bytes, idx, lc);
    b->total_slots += slots;
    // 发布：先填完描述符，再发布级数（release）
    kmm_v4_slab_set_level_count(b, lc + 1);
    kmm_v4_slab_set_cur_level(b, lc);
    kmm_v4_slab_grow_unlock();
    return 0;
}

// ==================== V5 · 空 span 回收（补充区收缩） ====================
// 背景：V4 的 slab 补充区只增不减——一次峰值后 RSS 永久常驻。本协议在
// 显式维护点（kmm5_flush / kmm_v4_idle_reclaim）把"位图全空"的补充区级
// 归还 OS。实测：20 万对象峰值 34MB，flush 后 RSS 回到 +1.8MB。
//
// 并发协议（与无锁分配路径的竞态消解）：
//   1. 收缩端持 slab grow 锁，级状态 CAS active→retiring（ACQ_REL）；
//   2. 复查位图全空（ACQUIRE）——分配方的占用位 CAS 用 ACQ_REL 发布；
//      有位则放弃回收，状态回 active；
//   3. 分配方 CAS 成功后读级状态（ACQUIRE），非 active 则撤销占用位并
//      换级重试（alloc_state_guard）——不会拿到即将释放的槽位；
//   4. 全部候选级标记完后，grow 锁内**二次验证**位图仍全空才真正 free。
//
// level 0 永不回收（初始区内联在桶描述符里，且是分配热路径）。
// 已知边界：级被回收后该槽位编号不复位（slots=NULL，flush 的 NULL 防御
// 跳过陈旧垃圾箱条目；span 表同步注销，UAF 探针/size_of 走回退扫描）。

// 单级是否位图全空（ACQUIRE 读，与分配方的 ACQ_REL CAS 配对）
static bool kmm_v4_slab_level_all_free(const kmm_slab_level_t* lv) {
    const size_t n = __atomic_load_n(&lv->slots_count, __ATOMIC_ACQUIRE);
    if (n == 0) return false;
    const size_t words = (n + 63) / 64;
    const uint64_t last_mask = (n % 64) ? (((uint64_t)1 << (n % 64)) - 1) : ~(uint64_t)0;
    for (size_t w = 0; w < words; w++) {
        uint64_t v = __atomic_load_n(&lv->bitmap[w], __ATOMIC_ACQUIRE);
        if (w == words - 1) v &= last_mask;
        if (v != 0) return false;
    }
    return true;
}

#ifndef KMM_V4_STATIC_POOL
// 把一个补充区级标记为 retiring；返回该级槽位字节数（0=放弃）。
// 调用方必须持有 slab grow 锁。
static size_t kmm_v4_slab_level_try_retire(kmm_slab_bucket_t* b, size_t L) {
    kmm_slab_level_t* lv = kmm_v4_slab_level(b, L);
    if (lv->slots == NULL || lv->slots_count == 0) return 0;
    int expected = KMM_LV_ACTIVE;
    if (!__atomic_compare_exchange_n(&lv->state, &expected, KMM_LV_RETIRING, 1,
                                     __ATOMIC_ACQ_REL, __ATOMIC_RELAXED)) {
        return 0;
    }
    if (!kmm_v4_slab_level_all_free(lv)) {
        // 有并发分配（或残留占用）：回滚状态，放弃本级
        __atomic_store_n(&lv->state, KMM_LV_ACTIVE, __ATOMIC_RELEASE);
        return 0;
    }
    return lv->slots_count * b->bucket_size;
}
#endif

// 收缩全部桶的空补充区。返回归还 OS 的字节数。
size_t kmm_v4_slab_shrink(void) {
#ifndef KMM_V4_STATIC_POOL
    size_t freed_bytes = 0;
    kmm_v4_slab_grow_lock();

    // 阶段 1：标记全部位图全空的补充区级为 retiring
    for (int i = 0; i < KMM_V4_SLAB_BUCKETS; i++) {
        kmm_slab_bucket_t* b = &g_kmm_v4_survivor.buckets[i];
        size_t lc = kmm_v4_slab_level_count(b);
        for (size_t L = 1; L < lc; L++) {
            kmm_v4_slab_level_try_retire(b, L);
        }
    }

    // 阶段 2：二次验证（仍在 grow 锁内）——只有此刻位图仍全空的级才真正释放。
    for (int i = 0; i < KMM_V4_SLAB_BUCKETS; i++) {
        kmm_slab_bucket_t* b = &g_kmm_v4_survivor.buckets[i];
        size_t lc = kmm_v4_slab_level_count(b);
        for (size_t L = 1; L < lc; L++) {
            kmm_slab_level_t* lv = kmm_v4_slab_level(b, L);
            if (lv->slots == NULL) continue;
            int st = __atomic_load_n(&lv->state, __ATOMIC_ACQUIRE);
            if (st != KMM_LV_RETIRING) continue;
            if (!kmm_v4_slab_level_all_free(lv)) {
                __atomic_store_n(&lv->state, KMM_LV_ACTIVE, __ATOMIC_RELEASE);
                continue;
            }
            uint8_t* base = lv->slots;
            size_t slots = lv->slots_count;
            size_t bytes = slots * b->bucket_size;
            free(lv->slots);
            free(lv->bitmap);
            free(lv->fmark);
            lv->slots = NULL;
            lv->bitmap = NULL;
            lv->fmark = NULL;
            __atomic_store_n(&lv->slots_count, (size_t)0, __ATOMIC_RELEASE);
            lv->free_hint = 0;
            __atomic_store_n(&lv->state, KMM_LV_DEAD, __ATOMIC_RELEASE);
            kmm_v4_span_unregister(base);
            if (b->total_slots >= slots) {
                b->total_slots -= slots;
            }
            freed_bytes += bytes;
            // cur_level 指向被释放的级 → 回到 0（分配端会重扫各活动级）
            if (kmm_v4_slab_cur_level(b) == L) {
                kmm_v4_slab_set_cur_level(b, 0);
            }
        }
    }
    kmm_v4_slab_grow_unlock();

#if defined(__linux__) && !defined(KAULA_FREESTANDING)
    if (freed_bytes > 0) malloc_trim(0);
#endif
    return freed_bytes;
#else
    return 0;  // 静态池：内存布局编译期固定，无收缩语义
#endif
}

// 页式超大对象（>1MB 或桶满）：magic header + payload，per-object free。
// payload 16 字节对齐（hdr 16B：magic 4 + pad 4 + size 8，malloc 16 对齐）。
// ⚠ 安全设计：所有页式对象登记到全局链表（g_paged_list）。survivor_free /
// realloc 只按登记表识别页式对象——绝不从任意指针反向读内存，
// 避免误把 TLAB/外部指针当页式对象解引用（见 memory 测试 double_free 崩溃）。
// 性能：Treiber 无锁栈（push 1 次 CAS；遍历无锁）+ 惰性节点（free 置死但
// 节点留链上，purge 统一回收）——消除互斥锁与 free 侧 UAF 风险。
// ==================== 页式超大对象（>1MB 或桶满 fallback）====================
// 设计（池化 + O(1) free）：
// - 登记内嵌头：magic×2 + alive + pooled + size + 双向链（活跃对象集合）。
//   free O(1)：双 magic + 16 对齐 + size 上限校验后 CAS alive 1→0 抢占
//   （double-free 只有一线程成功），随后 O(1) 摘链（prev/next），不再遍历登记表。
// - 大对象池：32 档（1MB 起 2 倍档）Treiber 无锁栈；free 入池（池上限内）、
//   alloc 优先取同档块（浪费 ≤25%）复用——省去每轮 malloc/mmap 往返、
//   页表重建与首次写缺页（池化块物理页保留）。
// - 安全：slab/TLAB 指针不会进入 paged_free（survivor_free 先按地址范围命中
//   桶/垃圾箱）；外部指针误判概率 = 双 magic(2^-64) × alive∈{0,1} × 16 对齐
//   × size≤2GB，工程上可忽略（与 glibc/jemalloc 同级）。活跃链表用极短
//   临界区自旋锁保护（页式对象频率低，锁开销可忽略），池路径保持无锁。
#define KMM_V4_PAGED_MAGIC   0x4B4D4D50u  /* "KMMP" */
#define KMM_V4_PAGED_MAGIC2  0x4B4D4D51u  /* 第二 magic：误判保护 */
#define KMM_V4_PAGED_MAX_SIZE (1ull << 31) /* 防御上限：payload ≤ 2GB */

typedef struct kmm_v4_paged_hdr {
    uint32_t magic;
    uint32_t magic2;
    uint32_t alive;   // 原子 0/1：用户持有=1，池内/已释放=0（free CAS 抢占）
    uint32_t pooled;  // 1=在池中（purge 区分：池内块释放 vs 已归还）
    size_t   size;    // payload 大小（原始分配大小）
    struct kmm_v4_paged_hdr* next;  // 活跃对象双向链表（自旋锁保护）
    struct kmm_v4_paged_hdr* prev;
} kmm_v4_paged_hdr_t;   /* 48 字节，payload 16 字节对齐 */

// 大对象池：节点复用池内块的 payload 前 16 字节（free 后用户不再访问）。
#define KMM_V4_PAGED_POOL_CAP   (64ull * 1024 * 1024)  // 池持有上限（字节）
#define KMM_V4_PAGED_POOL_SLACK 4                      // 浪费容忍：pool_size ≤ size + size/4
#define KMM_V4_PAGED_POOL_BUCKETS 32                   // 1MB..2GB 2 倍档
typedef struct kmm_paged_pool_node {
    struct kmm_paged_pool_node* next;
    size_t size;
} kmm_paged_pool_node_t;

static kmm_v4_paged_hdr_t*      g_paged_active = NULL;      // 活跃对象链表头（锁保护）
static KMM_ATOMIC_TYPE          g_paged_count = 0;          // 有效（alive）页式对象数
KMM_ATOMIC_TYPE g_kmm_v4_paged_bytes = 0;                   // 有效页式对象总字节（std.memory 读取）
static kmm_paged_pool_node_t*   g_paged_pool[KMM_V4_PAGED_POOL_BUCKETS]; // Treiber 栈
static KMM_ATOMIC_TYPE          g_paged_pool_bytes = 0;     // 池内总字节
static KMM_ATOMIC_TYPE          g_paged_lock = 0;           // 活跃链表自旋锁

static inline void kmm_v4_paged_lock(void) {
    while (KMM_V4_UNLIKELY(__atomic_exchange_n(&g_paged_lock, 1, __ATOMIC_ACQUIRE) != 0)) {
        while (__atomic_load_n(&g_paged_lock, __ATOMIC_RELAXED) != 0) { }
    }
}
static inline void kmm_v4_paged_unlock(void) {
    __atomic_store_n(&g_paged_lock, 0, __ATOMIC_RELEASE);
}

// 池档位：sz ∈ [1MB, 2GB] → idx ∈ [0,31]；<1MB 的桶满 fallback 也入 0 档。
static inline int kmm_v4_paged_pool_index(size_t sz) {
    size_t clamped = sz < ((size_t)1 << 20) ? ((size_t)1 << 20) : sz;
    int idx = (int)((sizeof(size_t) * 8) - __builtin_clzll((unsigned long long)(clamped - 1))) - 20;
    if (idx < 0) idx = 0;
    if (idx >= KMM_V4_PAGED_POOL_BUCKETS) idx = KMM_V4_PAGED_POOL_BUCKETS - 1;
    return idx;
}

// hdr 校验（O(1) 快速失败，不读链表）：
// 双 magic + 16 对齐 + alive∈{0,1} + size 上限。
static inline bool kmm_v4_paged_hdr_ok(const kmm_v4_paged_hdr_t* hdr) {
    if (KMM_V4_UNLIKELY(((uintptr_t)hdr & 0xF) != 0)) return false;
    if (KMM_V4_UNLIKELY(__atomic_load_n(&hdr->magic, __ATOMIC_RELAXED) != KMM_V4_PAGED_MAGIC)) return false;
    if (KMM_V4_UNLIKELY(__atomic_load_n(&hdr->magic2, __ATOMIC_RELAXED) != KMM_V4_PAGED_MAGIC2)) return false;
    return true;
}

// 活跃链表插入/摘除（锁保护，O(1)）
static inline void kmm_v4_paged_active_insert(kmm_v4_paged_hdr_t* hdr) {
    kmm_v4_paged_lock();
    hdr->prev = NULL;
    hdr->next = g_paged_active;
    if (g_paged_active) g_paged_active->prev = hdr;
    g_paged_active = hdr;
    kmm_v4_paged_unlock();
}
static inline void kmm_v4_paged_active_remove(kmm_v4_paged_hdr_t* hdr) {
    kmm_v4_paged_lock();
    if (hdr->prev) hdr->prev->next = hdr->next; else g_paged_active = hdr->next;
    if (hdr->next) hdr->next->prev = hdr->prev;
    kmm_v4_paged_unlock();
}

void* kmm_v4_survivor_paged_alloc(size_t size) {
    if (KMM_V4_UNLIKELY(size == 0 || size > KMM_V4_PAGED_MAX_SIZE)) return NULL;
    // 1) 池快路径：同档 Treiber pop（O(1) 无锁），命中且浪费 ≤25% 即复用。
    //    复用块物理页保留：后续写入不再缺页、页表不重建（大对象 churn 主收益）。
    int idx = kmm_v4_paged_pool_index(size);
    for (;;) {
        kmm_paged_pool_node_t* top = __atomic_load_n(&g_paged_pool[idx], __ATOMIC_RELAXED);
        if (KMM_V4_UNLIKELY(top == NULL)) break;
        if (__atomic_compare_exchange_n(&g_paged_pool[idx], &top, top->next, 1,
                                        __ATOMIC_ACQUIRE, __ATOMIC_RELAXED)) {
            kmm_v4_paged_hdr_t* hdr = (kmm_v4_paged_hdr_t*)((uint8_t*)top - sizeof(kmm_v4_paged_hdr_t));
            size_t old_sz = hdr->size;
            if (KMM_V4_LIKELY(old_sz >= size && old_sz <= size + size / KMM_V4_PAGED_POOL_SLACK)) {
                // 命中：重新激活并登记回活跃链表
                __atomic_store_n(&hdr->alive, 1, __ATOMIC_RELEASE);
                __atomic_store_n(&hdr->pooled, 0, __ATOMIC_RELAXED);
                __atomic_fetch_sub(&g_paged_pool_bytes, old_sz, __ATOMIC_RELAXED);
                __atomic_fetch_add(&g_kmm_v4_paged_bytes, old_sz, __ATOMIC_RELAXED);
                __atomic_fetch_add(&g_paged_count, 1, __ATOMIC_RELAXED);
                kmm_v4_paged_active_insert(hdr);
                return (uint8_t*)hdr + sizeof(kmm_v4_paged_hdr_t);
            }
            // 浪费超容忍：放回同档并落 malloc 慢路径（不忙等同一块）
            kmm_paged_pool_node_t* n2 = (kmm_paged_pool_node_t*)((uint8_t*)hdr + sizeof(kmm_v4_paged_hdr_t));
            n2->size = old_sz;
            for (;;) {
                n2->next = __atomic_load_n(&g_paged_pool[idx], __ATOMIC_RELAXED);
                if (__atomic_compare_exchange_n(&g_paged_pool[idx], &n2->next, n2, 1,
                                                __ATOMIC_RELEASE, __ATOMIC_RELAXED)) break;
            }
            break;
        }
    }
    // 2) 慢路径：malloc + 登记（glibc 对 >128KB 内部走 mmap；实测裸 mmap 70 倍
    //    回退，保持 malloc 由 glibc 管理大块复用/归还）。
    kmm_v4_paged_hdr_t* hdr = (kmm_v4_paged_hdr_t*)malloc(sizeof(kmm_v4_paged_hdr_t) + size);
    if (KMM_V4_UNLIKELY(hdr == NULL)) return NULL;
    hdr->magic = KMM_V4_PAGED_MAGIC;
    hdr->magic2 = KMM_V4_PAGED_MAGIC2;
    hdr->alive = 1;
    hdr->pooled = 0;
    hdr->size = size;
    kmm_v4_paged_active_insert(hdr);
    __atomic_fetch_add(&g_paged_count, 1, __ATOMIC_RELAXED);
    __atomic_fetch_add(&g_kmm_v4_paged_bytes, size, __ATOMIC_RELAXED);
    return (uint8_t*)hdr + sizeof(kmm_v4_paged_hdr_t);
}

// 页式对象识别（O(1)：双 magic + alive 校验，不读链表、不遍历）
bool kmm_v4_survivor_paged_contains(const void* ptr) {
    if (KMM_V4_UNLIKELY(ptr == NULL)) return false;
    const kmm_v4_paged_hdr_t* hdr = (const kmm_v4_paged_hdr_t*)((const uint8_t*)ptr - sizeof(kmm_v4_paged_hdr_t));
    if (!kmm_v4_paged_hdr_ok(hdr)) return false;
    return __atomic_load_n(&hdr->alive, __ATOMIC_ACQUIRE) == 1;
}

// P1 · 方案 8：页大小在进程生命周期内恒定，缓存首次查询结果。
// 旧实现每次页式对象释放都调一次 sysconf(_SC_PAGESIZE)，是纯粹的重复
// libc 开销。多线程并发首次写入得到的是同一个值，属良性竞争，无需加锁。
// Windows 无 sysconf：改用 GetSystemInfo（静态页大小，ULONG_MAX = "未知"）。
static size_t g_kmm_v4_page_size_cached = 0;
static size_t kmm_v4_page_size(void) {
    size_t ps = g_kmm_v4_page_size_cached;
    if (KMM_V4_UNLIKELY(ps == 0)) {
#ifdef _WIN32
        SYSTEM_INFO si;
        GetSystemInfo(&si);
        ps = (size_t)si.dwPageSize;
#else
        ps = (size_t)sysconf(_SC_PAGESIZE);
#endif
        if (ps == 0) ps = KMM_V4_PAGE_SIZE;  // 兜底：退回编译期估算值
        g_kmm_v4_page_size_cached = ps;
    }
    return ps;
}

bool kmm_v4_survivor_paged_free(void* ptr) {
    if (KMM_V4_UNLIKELY(ptr == NULL)) return false;
    kmm_v4_paged_hdr_t* hdr = (kmm_v4_paged_hdr_t*)((uint8_t*)ptr - sizeof(kmm_v4_paged_hdr_t));
    // O(1) 快速失败：双 magic + 16 对齐（外部指针/TLAB 误用安全返回）
    if (KMM_V4_UNLIKELY(!kmm_v4_paged_hdr_ok(hdr))) return false;
    size_t sz = __atomic_load_n(&hdr->size, __ATOMIC_RELAXED);
    if (KMM_V4_UNLIKELY(sz == 0 || sz > KMM_V4_PAGED_MAX_SIZE)) return false;
    // CAS alive 1→0 抢占（double-free/并发只有一线程成功）
    if (__atomic_exchange_n(&hdr->alive, 0, __ATOMIC_ACQ_REL) != 1) return false;
    __atomic_fetch_sub(&g_paged_count, 1, __ATOMIC_RELAXED);
    __atomic_fetch_sub(&g_kmm_v4_paged_bytes, sz, __ATOMIC_RELAXED);
    kmm_v4_paged_active_remove(hdr);  // O(1) 摘链（锁保护）
    // 入池（池上限内，同档 Treiber push）或真释放归还 glibc
    //
    // 入池会把 Treiber 节点（16 字节：next + size）写进 payload 前 16 字节，
    // 所以 payload 小于一个节点时不能入池 —— 否则那两发写就越过了块尾，
    // 把相邻堆块的前 12 字节打成 freelist 指针。实测 4 字节的 payload
    // （48 字节 hdr + 4 = 52 字节块）释放即越界 12 字节，ASan 直接报
    // heap-buffer-overflow。小块本来也几乎不可能命中池复用
    // （kmm_v4_paged_pool_index 把 <1MB 全归 0 档，但复用时还有
    // old_sz >= size 的检查兜着），直接还给 glibc 没有任何损失。
    size_t pb = __atomic_load_n(&g_paged_pool_bytes, __ATOMIC_RELAXED);
    /*
     * 容量闸门：当前池字节低于上限才入池，否则直接 free 归还 glibc。
     *
     * 旧写法 `sz <= CAP - pb` 在 pb 因大小混桶记账漂移而超过 CAP 时，
     * CAP-pb 发生 size_t 无符号下溢 → 条件恒真 → 永远入池、永不 free，
     * Treiber 栈无限累积块（soak 下 RSS 随任务数线性上涨的根因）。
     * 改为 `pb < CAP` 闸门：到顶即停池化、超额块直还给 glibc，池量封顶。
     */
    if (sz >= sizeof(kmm_paged_pool_node_t) &&
        KMM_V4_LIKELY(pb < KMM_V4_PAGED_POOL_CAP)) {
        __atomic_store_n(&hdr->pooled, 1, __ATOMIC_RELAXED);
        kmm_paged_pool_node_t* node = (kmm_paged_pool_node_t*)ptr;  // 复用 payload 前 16B
        node->size = sz;
        int pidx = kmm_v4_paged_pool_index(sz);
        for (;;) {
            node->next = __atomic_load_n(&g_paged_pool[pidx], __ATOMIC_RELAXED);
            if (__atomic_compare_exchange_n(&g_paged_pool[pidx], &node->next, node, 1,
                                            __ATOMIC_RELEASE, __ATOMIC_RELAXED)) break;
        }
        __atomic_fetch_add(&g_paged_pool_bytes, sz, __ATOMIC_RELAXED);
#if defined(__linux__) && defined(MADV_FREE)
        // 方案 B：惰性懒释放。告知内核其物理页可回收：内存充裕时保留
        // （继续免缺页/免 mmap 往返），内存压力下由内核回收（不持续占死物理内存）。
        // alloc 复用会重新写入全部内容（池化块语义 = 未初始化新分配），
        // 回收后缺页自动重填零页，安全。
        //
        // 不能假设 hdr 页对齐：glibc 的 mmap 大块返回地址是页对齐 + 2*SIZE_SZ
        // （x86-64 上 mod 4096 = 16），动态 mmap 阈值抬高后 arena 块更是任意
        // 16B 对齐地址；旧写法把 hdr 直接传给 madvise，100% 静默 EINVAL，
        // MADV_FREE 从未生效。
        //
        // 也不能把 hdr 向上取整后的第一页纳入标记区间：hdr(48B) 与池节点
        // （payload 前 16B）必须常驻。MADV_FREE 页在内存压力下可被内核回收并
        // 零填充，若覆盖元数据，复用时 magic/size/next 会被抹成 0，破坏池栈
        // 与对象识别。故起点取"元数据末尾所在页的下一页"，终点按块尾向下页对齐，
        // 保证标记区间完全落在本块内部且不含任何元数据。
        {
            size_t pagesz = kmm_v4_page_size();
            uintptr_t meta_end = (uintptr_t)ptr + sizeof(kmm_paged_pool_node_t);
            uintptr_t start = ((meta_end - 1) & ~(uintptr_t)(pagesz - 1)) + pagesz;
            uintptr_t end = ((uintptr_t)hdr + sizeof(kmm_v4_paged_hdr_t) + (size_t)sz)
                            & ~(uintptr_t)(pagesz - 1);
            if (end > start) {
                madvise((void*)start, end - start, MADV_FREE);  // 失败非致命：退回页保留
            }
        }
#endif
    } else {
        free(hdr);
    }
    return true;
}

// 销毁全部页式对象（destroy_pool 调用；调用方保证无并发）。
// 顺序：先释放活跃对象，再清池——池内块 hdr 仍在（alive=0）可安全跳过；
// 清池释放池内块时活跃链表已清空，无悬垂引用。
void kmm_v4_survivor_paged_purge(void) {
    kmm_v4_paged_hdr_t* h = g_paged_active;
    g_paged_active = NULL;
    while (h != NULL) {
        kmm_v4_paged_hdr_t* hx = h->next;
        if (__atomic_load_n(&h->alive, __ATOMIC_RELAXED)) free(h);
        h = hx;
    }
    for (int i = 0; i < KMM_V4_PAGED_POOL_BUCKETS; i++) {
        kmm_paged_pool_node_t* n = g_paged_pool[i];
        g_paged_pool[i] = NULL;
        while (n != NULL) {
            kmm_paged_pool_node_t* nx = n->next;
            kmm_v4_paged_hdr_t* hdr = (kmm_v4_paged_hdr_t*)((uint8_t*)n - sizeof(kmm_v4_paged_hdr_t));
            free(hdr);
            n = nx;
        }
    }
    __atomic_store_n(&g_paged_count, 0, __ATOMIC_RELAXED);
    __atomic_store_n(&g_kmm_v4_paged_bytes, 0, __ATOMIC_RELAXED);
    __atomic_store_n(&g_paged_pool_bytes, 0, __ATOMIC_RELAXED);
}

// ==================== P1 · 方案 4：页式池冷块清瘦 ====================
// 摘链（atomic exchange）每个桶的整条 Treiber 栈，保留栈顶最近释放的块
// 直到 keep_bytes 预算耗尽，其余真 free 归还 glibc。返回归还字节数。
//
// 为什么能削 RSS：入池块只做了 madvise(MADV_FREE)——惰性标记，内核不施压
// 就永远不回收，RSS 峰值因此被"焊"在高位。真 free 才会让 RSS 回落。
// 实测（12×4MB 分配→释放）：不清池 RSS 稳定在 14.1MB，清池后 1.8MB。
//
// 为什么不损失性能：只保留最近释放的 KEEP 字节（LIFO 栈顶 = 最热块），
// 峰期复用热块免 mmap 的路径完全不变；清掉的只是长期无人复用的冷块，
// 下次真需要时重新 mmap，而调用时机是 idle，不与分配竞争。
//
// 并发安全性：Treiber 栈 push 用 CAS(top→node)。摘链用 atomic exchange
// 把桶头置 NULL：若 push 线程先读到旧 top、随后链被摘走，其 CAS 会因
// 当前值为 NULL 而失败并重试，重试读到的 NULL 或新 keep 链都是合法状态
// → 无丢失更新、无写入已释放节点。摘出的块已不在池中，独占 free 安全。
size_t kmm_v4_paged_pool_drain(size_t keep_bytes) {
    size_t freed_bytes = 0;
    size_t kept_bytes = 0;
    for (int i = 0; i < KMM_V4_PAGED_POOL_BUCKETS; i++) {
        kmm_paged_pool_node_t* n = __atomic_exchange_n(&g_paged_pool[i], NULL, __ATOMIC_ACQ_REL);
        // 保序收集：原栈顶（最近释放）仍是保留链的栈顶
        kmm_paged_pool_node_t* keep_head = NULL;
        kmm_paged_pool_node_t* keep_tail = NULL;
        while (n != NULL) {
            // next 与 size 都必须在 free 之前取出：节点存储复用 payload 前
            // 16 字节，free 后这两个字段所在的内存已归还 glibc。
            kmm_paged_pool_node_t* nx = n->next;
            size_t sz = n->size;
            if (kept_bytes + sz <= keep_bytes) {
                kept_bytes += sz;
                n->next = NULL;
                if (keep_tail) keep_tail->next = n;
                else keep_head = n;
                keep_tail = n;
            } else {
                kmm_v4_paged_hdr_t* hdr = (kmm_v4_paged_hdr_t*)((uint8_t*)n - sizeof(kmm_v4_paged_hdr_t));
                __atomic_store_n(&hdr->pooled, 0, __ATOMIC_RELAXED);
                free(hdr);
                freed_bytes += sz;
            }
            n = nx;
        }
        if (keep_head != NULL) {
            kmm_paged_pool_node_t* top = __atomic_load_n(&g_paged_pool[i], __ATOMIC_RELAXED);
            for (;;) {
                keep_tail->next = top;
                if (__atomic_compare_exchange_n(&g_paged_pool[i], &top, keep_head, 1,
                                                __ATOMIC_RELEASE, __ATOMIC_RELAXED)) break;
                // 失败时 top 已被自动更新为当前值，下一轮重新挂接重试
            }
        }
    }
    if (freed_bytes > 0) {
        __atomic_fetch_sub(&g_paged_pool_bytes, freed_bytes, __ATOMIC_RELAXED);
    }
    return freed_bytes;
}

// ==================== P1 · 方案 1 + 6：idle 回收钩子 ====================
// 由调用方在空闲时调用（async 线程池的 idle worker、请求间隙、显式维护点）。
// 返回本次归还的字节数；0 表示因迟滞未动作或本无可回收内存。
//
// 迟滞（方案 6）防抖：池量未超稳态预算则清零计数直接返回；需连续
// KMM_V4_IDLE_RECLAIM_STREAK 次调用都超预算才真正动作，避免"刚清完又
// 立刻要回来"的 mmap 抖动——那比不清更慢。
static KMM_ATOMIC_TYPE g_idle_reclaim_streak = 0;

size_t kmm_v4_idle_reclaim(void) {
    size_t pool = __atomic_load_n(&g_paged_pool_bytes, __ATOMIC_RELAXED);
    if (pool <= (size_t)KMM_V4_PAGED_POOL_STEADY) {
        __atomic_store_n(&g_idle_reclaim_streak, 0, __ATOMIC_RELAXED);
        return 0;
    }
    size_t streak = __atomic_add_fetch(&g_idle_reclaim_streak, 1, __ATOMIC_RELAXED);
    if (streak < (size_t)KMM_V4_IDLE_RECLAIM_STREAK) return 0;
    __atomic_store_n(&g_idle_reclaim_streak, 0, __ATOMIC_RELAXED);

    size_t freed = kmm_v4_paged_pool_drain(KMM_V4_PAGED_POOL_STEADY);
#ifndef KMM_V4_STATIC_POOL
    kmm_v4_pool_trim_tail(pool_watermark());
    // V5：补充区级位图全空时归还 OS（与页式池同属 idle 维护点）
    freed += kmm_v4_slab_shrink();
#endif
    // glibc 动态 mmap 阈值陷阱：mmap 出来的块被 free 后，glibc 会把
    // M_MMAP_THRESHOLD 上调到该块大小（上限 32MB），此后同等大小的分配
    // 改走 brk 主堆，free **不再归还 OS**。实测第二轮回收 48MB 后 RSS 只
    // 掉 1MB（第一轮掉 11MB）就是它所致。malloc_trim(0) 归还堆顶空闲内存，
    // 补上这一环。只在确实 free 过、且处于 idle 上下文时调用，热路径无关。
#if defined(__linux__) && !defined(KMM_V4_STATIC_POOL) && !defined(KAULA_FREESTANDING)
    if (freed > 0) malloc_trim(0);
#endif
    return freed;
}


// ==================== TLS 垃圾箱：延迟批量归还 slab 槽位 ====================
// 性能优化：per-object free 从"立即 bitmap CAS"降为"TLS 数组 push"（~1ns，
// 无锁无 CAS），批量归还时机为：垃圾箱满阈值 + 函数出口 rewind（编译器
// 每个函数都发射 kmm_v4_survivor_rewind）。线程安全不变：垃圾箱是 TLS，
// flush 只归还本线程释放的槽位（契约上已死），无全局水位回卷。
// 类型/常量/变量定义在 header（动态池分支）——header 的 survivor_free /
// rewind 内联访问，消除跨 TU 调用开销。此处是唯一定义（非 static）。
#ifndef KMM_V4_STATIC_POOL
KMM_TLS kmm_garbage_entry_t g_kmm_garbage[KMM_V4_GARBAGE_CAP];
KMM_TLS size_t              g_kmm_garbage_count = 0;
#endif

// 批量归还垃圾箱内全部槽位。小批量（≤16，见 header KMM_V4_FLUSH_SMALL_N）
// 逐槽清除（每槽一次 CAS，无聚合固定开销——函数出口 rewind 常见 1~16 槽，
// 此路径主导）；大批量按桶聚合 word 掩码、每 word 一次原子清。
// 调用点：阈值满 / 函数出口 rewind（header 内联小批量路径） / destroy_pool。
void kmm_v4_survivor_flush(void) {
    size_t n = g_kmm_garbage_count;
    if (KMM_V4_LIKELY(n == 0)) return;
    g_kmm_garbage_count = 0;

    if (KMM_V4_LIKELY(n <= KMM_V4_FLUSH_SMALL_N)) {
        // 小批量：逐槽清除（复用 slot→bitmap 逻辑，避免聚合数组 memset 开销）
        for (size_t i = 0; i < n; i++) {
            kmm_slab_bucket_t* bk = &g_kmm_v4_survivor.buckets[g_kmm_garbage[i].bucket];
            size_t level = g_kmm_garbage[i].level;
            if (KMM_V4_UNLIKELY(level >= KMM_V4_SLAB_MAX_LEVELS)) continue;  // 防御
            kmm_slab_level_t* lv = kmm_v4_slab_level(bk, level);
            if (KMM_V4_UNLIKELY(lv->slots == NULL)) continue;  // 防御
            size_t slot = g_kmm_garbage[i].slot;
            // 悬垂守卫：陈旧/腐化条目可能带出越界槽位号，直接清位会
            // OOB 写位图/fmark——越界条目直接丢弃（同 header 内 rewind）。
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
            // 标记不在此清：标记语义是"自上次分配以来被释放过"，
            // 由下一次分配（alloc 路径）清零。
        }
        return;
    }

    // 大批量：按 (桶, 级) 聚合 word 掩码（每 word 一次原子清）。
    // 桶可能已经增长出多级补充区，掩码必须按级分开——否则不同级的同号槽位
    // 会互相误清（把仍在用的槽位清成空闲＝静默内存损坏）。
    // 聚合键用小数组 + 线性查找：一次 flush 通常只涉及少数 (桶, 级) 组合，
    // 超过上限则退化为逐槽清除（正确性优先）。
    typedef struct { int bucket; size_t level; uint64_t mask[KMM_V4_SLAB_BITMAP_WORDS]; } kmm_flush_key_t;
    enum { KMM_FLUSH_KEYS_MAX = 64 };
    kmm_flush_key_t keys[KMM_FLUSH_KEYS_MAX];
    size_t key_count = 0;
    bool overflow = false;
    // (桶, 级) → key 序号的直接映射表：O(1) 查表，避免线性搜索。
    // 变尺寸 churn 会让相邻条目落在不同桶上，线性搜索退化成 O(keys)，
    // 实测 flush 耗时 3 倍（2.7µs → 7.2µs/次）。
    uint16_t key_index[KMM_V4_SLAB_BUCKETS][KMM_V4_SLAB_MAX_LEVELS];
    memset(key_index, 0xff, sizeof(key_index));

    for (size_t i = 0; i < n; i++) {
        int b = (int)g_kmm_garbage[i].bucket;
        size_t level = g_kmm_garbage[i].level;
        size_t slot = g_kmm_garbage[i].slot;
        if (KMM_V4_UNLIKELY(level >= KMM_V4_SLAB_MAX_LEVELS)) continue;
        if (KMM_V4_UNLIKELY(slot / 64 >= KMM_V4_SLAB_BITMAP_WORDS)) {
            // 该级槽位数超过内联位图容量（只有 level 0 用内联位图，
            // 补充区位图按实际槽位数单独分配）→ 不能聚合，逐槽处理
            overflow = true;
            break;
        }
        size_t k = key_index[b][level];
        if (k == 0xffff) {
            if (key_count >= KMM_FLUSH_KEYS_MAX) { overflow = true; break; }
            k = key_count;
            keys[key_count].bucket = b;
            keys[key_count].level = level;
            memset(keys[key_count].mask, 0, sizeof(keys[key_count].mask));
            key_index[b][level] = (uint16_t)key_count;
            key_count++;
        }
        keys[k].mask[slot / 64] |= (uint64_t)1 << (slot % 64);
    }

    if (overflow) {
        // 退化路径：逐槽清除（正确性优先，性能不敏感——只在异常形状出现）
        for (size_t i = 0; i < n; i++) {
            int b = (int)g_kmm_garbage[i].bucket;
            size_t level = g_kmm_garbage[i].level;
            if (KMM_V4_UNLIKELY(level >= KMM_V4_SLAB_MAX_LEVELS)) continue;
            kmm_slab_bucket_t* bk = &g_kmm_v4_survivor.buckets[b];
            kmm_slab_level_t* lv = kmm_v4_slab_level(bk, level);
            if (KMM_V4_UNLIKELY(lv->slots == NULL)) continue;
            size_t slot = g_kmm_garbage[i].slot;
            // 悬垂守卫（同小批量路径）：越界槽位直接丢弃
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
            /* 标记由分配路径清零（见 kmm_v4_slab_alloc_from_level） */
        }
        return;
    }

    for (size_t k = 0; k < key_count; k++) {
        kmm_slab_bucket_t* bk = &g_kmm_v4_survivor.buckets[keys[k].bucket];
        kmm_slab_level_t* lv = kmm_v4_slab_level(bk, keys[k].level);
        if (KMM_V4_UNLIKELY(lv->slots == NULL)) continue;  // 防御：理论不可达
        // 本级位图的实际字数（补充区按槽位数单独分配，可能少于内联上限）
        size_t words = (lv->slots_count + 63) / 64;
        if (words > KMM_V4_SLAB_BITMAP_WORDS) words = KMM_V4_SLAB_BITMAP_WORDS;
        for (size_t w = 0; w < words; w++) {
            uint64_t mask = keys[k].mask[w];
            if (mask == 0) continue;
#if KMM_THREAD_SAFETY_LEVEL >= 1
            uint64_t old = __atomic_load_n(&lv->bitmap[w], __ATOMIC_RELAXED);
            for (;;) {
                uint64_t neu = old & ~mask;
                if (__atomic_compare_exchange_n(&lv->bitmap[w], &old, neu, 1,
                                                __ATOMIC_RELEASE, __ATOMIC_RELAXED)) {
                    break;
                }
            }
#else
            lv->bitmap[w] &= ~mask;
#endif
        }
    }
}

// 释放一个 slab 槽位：入 TLS 垃圾箱（延迟归还），满阈值立即 flush。
// 动态池 header 内联路径已直接操作 g_kmm_garbage（省一次跨 TU 调用），
// 此函数保留以兼容外部调用者。
// 兼容说明：签名只有 (bucket, slot)，没有级号——按 level 0 处理
// （历史调用方只操作初始区）。
__attribute__((used))
void kmm_v4_survivor_slab_release(int bucket_idx, size_t slot) {
    if (KMM_V4_UNLIKELY(g_kmm_garbage_count >= KMM_V4_GARBAGE_CAP)) {
        kmm_v4_survivor_flush();
    }
    g_kmm_garbage[g_kmm_garbage_count].bucket = (uint32_t)bucket_idx;
    g_kmm_garbage[g_kmm_garbage_count].level = 0;
    g_kmm_garbage[g_kmm_garbage_count].slot = (uint32_t)slot;
    g_kmm_garbage_count++;
}

// 兼容保留：动态池无大对象 bump，commit 为 no-op
// （静态池下 header 内联为 no-op，不经过这里）。
__attribute__((used))
void kmm_v4_survivor_commit(size_t needed) {
    (void)needed;
    kmm_v4_survivor_ensure_init();  // 顺带保证元数据就绪
}
#endif // !KMM_V4_STATIC_POOL

// ==================== 多段扩容：grow / 地址换算（Task #17） ====================

#ifndef KMM_V4_STATIC_POOL
// 追加新段（至少 min_needed 字节额度），成功返回 1；malloc 失败打一条
// stderr 日志并返回 0（保持现有失败约定：上层返回 NULL）。
// 注意：min_needed 语义为“额外额度缺口”——调用方（refill）已确认
// 已安装额度不足以容纳新块。
__attribute__((used))
int kmm_v4_pool_grow(size_t min_needed) {
    pool_ensure_init();
    if (!g_kmm_v4_pool) return 0;

#if KMM_THREAD_SAFETY_LEVEL >= 1
    // 扩容串行化：CAS 抢占标志，抢不到则自旋等待另一线程完成。
    // 返回 1 表示“有线程已完成一次扩容”，调用方（refill CAS 循环）
    // 会重新检查额度并重试。
    size_t _grow_expected = 0;
    if (!KMM_ATOMIC_CAS_STRONG(g_grow_flag, _grow_expected, 1)) {
        while (KMM_ATOMIC_LOAD(g_grow_flag) == 1) {
            // 自旋等待
        }
        return 1;
    }
    // 抢到标志后复检缺口：等待期间可能已有其他线程扩容满足需求
    {
        size_t _off_now = KMM_ATOMIC_LOAD(g_kmm_v4_offset);
        size_t _used_now = (_off_now > g_kmm_v4_pool_capacity) ? (_off_now - g_kmm_v4_pool_capacity) : 0;
        size_t _cap_now = KMM_ATOMIC_LOAD(g_kmm_v4_extra_capacity);
        if (_cap_now >= _used_now + min_needed) {
            KMM_ATOMIC_STORE(g_grow_flag, 0);
            return 1;
        }
        // 计算实际缺口
        size_t _deficit = _used_now + min_needed - _cap_now;
        if (_deficit > min_needed) min_needed = _deficit;
    }
#endif

    // P1 · 方案 2：扩容前先回收全空尾段。此刻已持有 g_grow_flag（LEVEL>=1）
    // 或处于单线程（LEVEL 0），修改段链安全。水位高时全空段稀少，本调用
    // 几乎总是 no-op（只遍历一条极短段链），开销可忽略；水位已回卷而段链
    // 仍滞留时，则直接省掉这一次 malloc。
    pool_trim_tail_locked(pool_watermark());

    // 新段尺寸：不小于缺口，不小于 KMM_V4_GROW_SEG_SIZE，对齐到页边界
    size_t seg_size = min_needed;
    if (seg_size < KMM_V4_GROW_SEG_SIZE) seg_size = KMM_V4_GROW_SEG_SIZE;
    seg_size = (seg_size + (KMM_V4_PAGE_SIZE - 1)) & ~(size_t)(KMM_V4_PAGE_SIZE - 1);

    // 头结构 + 对齐负载一次 malloc（负载需 KMM_V4_ALIGNMENT 对齐，
    // malloc 仅保证 max_align_t，需多分配后自行对齐）
    const size_t align_mask = KMM_V4_ALIGNMENT - 1;
    size_t total = sizeof(kmm_v4_extra_seg_t) + seg_size + align_mask;
    void* raw = malloc(total);
    if (!raw) {
        fprintf(stderr, "KMM ERROR: pool grow failed (malloc %zu bytes returned NULL)\n", total);
#if KMM_THREAD_SAFETY_LEVEL >= 1
        KMM_ATOMIC_STORE(g_grow_flag, 0);
#endif
        return 0;
    }
    kmm_v4_extra_seg_t* seg = (kmm_v4_extra_seg_t*)raw;
    size_t hdr_off = (sizeof(kmm_v4_extra_seg_t) + align_mask) & ~align_mask;
    seg->base = (uint8_t*)raw + hdr_off;
    seg->capacity = seg_size;
    seg->next = NULL;
    // 追加到链尾，保持安装顺序（refill 按段链顺序消耗额度）
    if (g_extra_tail) g_extra_tail->next = seg;
    else g_extra_head = seg;
    g_extra_tail = seg;

#if KMM_THREAD_SAFETY_LEVEL >= 1
    // 最后原子发布新额度：其他线程观察到新额度前，段链已安装完毕
    KMM_ATOMIC_FETCH_ADD(g_kmm_v4_extra_capacity, seg_size);
    KMM_ATOMIC_STORE(g_grow_flag, 0);
#else
    g_kmm_v4_extra_capacity += seg_size;
#endif
    return 1;
}
#else  // KMM_V4_STATIC_POOL
// freestanding/静态池模式：无 malloc，不支持扩容，恒失败
// （保持旧版行为：refill 返回 NULL → 走 survivor 慢路径）
__attribute__((used))
int kmm_v4_pool_grow(size_t min_needed) { (void)min_needed; return 0; }
#endif // !KMM_V4_STATIC_POOL

// 统一 offset → 实际地址换算：[0, pool_capacity) 对应首段，
// 超出部分按段链顺序定位。仅对已合法推进到的 offset 调用。
static uint8_t* pool_offset_to_addr(size_t offset) {
    if (offset < g_kmm_v4_pool_capacity) return g_kmm_v4_pool + offset;
    size_t extra = offset - g_kmm_v4_pool_capacity;
    for (kmm_v4_extra_seg_t* s = g_extra_head; s != NULL; s = s->next) {
        if (extra < s->capacity) return s->base + extra;
        extra -= s->capacity;
    }
    return NULL;  // 不会发生：offset 推进前已校验额度
}

// kaula 自有内存判定（kmm_v4_scope_promote_p 系列的护栏，声明见头文件）。
// 覆盖主池（静态/动态）与全部扩展段——TLAB 快路径、全局慢路径切块都来自
// 这里，因此池内指针必为 kaula 分配。返回 0 表示指针来自外部分配器
// （C++ new / malloc / FILE* 等 FFI 句柄，或 std_malloc 显式分配）：
// 这类内存不在作用域回收范围内，任何拷贝提升都会把目标改写成残缺副本
// （void* 场景 codegen 发射 sizeof(*v)=sizeof(void)=1，仅复制首字节，
// 后续解引用即访问违例），必须原样透传。已提升到 survivor 的指针同样
// 返回 0：对象本就是全局存活语义，跳过冗余拷贝只会更安全。
int kmm_v4_pool_owned(const void* ptr) {
    if (ptr == NULL) return 0;
    const uint8_t* p = (const uint8_t*)ptr;
    /*
     * 调试开关必须是**编译期**常量，不能在函数体里调 getenv()。
     *
     * 这个文件同时编成托管版与 "*-none-elf" 裸机版。裸机版走
     * -ffreestanding -nostdlib，头文件那头把 libc 的 <stdlib.h>/<stdio.h>
     * 全部屏蔽，函数体里再出现 getenv / fprintf / stderr 就是"隐式声明 +
     * 未定义标识符"的硬错误（C99 起隐式声明不再合法）：
     *
     *     error: call to undeclared function 'getenv'
     *     error: use of undeclared identifier 'stderr'
     *
     * 后果不是"少打一行日志"，而是 kmm_v4_fs.o 编不出来 → 链接期缺
     * g_kmm_v4_scope_stack / g_kmm_v4_survivor / ... 一整套符号，
     * 而驱动方只看到 ld.lld 的 undefined symbol，根因被掩埋。
     *
     * 现在：托管版用环境变量控制（保持原有排障手感），裸机版恒关，
     * 输出统一走 KMM_V4_DIAGF（freestanding 下降级为 ((void)0)）。
     */
#if (defined(KAULA_FREESTANDING) || defined(KAULA_NO_LIBC))
    const int dbg = 0;
#else
    const int dbg = getenv("KMM_DBG_OWNED") != NULL;
#endif
#ifndef KMM_V4_STATIC_POOL
    if (g_kmm_v4_pool != NULL &&
        p >= g_kmm_v4_pool && p < g_kmm_v4_pool + g_kmm_v4_pool_capacity) {
        if (dbg) KMM_V4_DIAGF("[kmm_owned] %p in primary pool\n", ptr);
        return 1;
    }
#else
    if (p >= g_kmm_v4_pool && p < g_kmm_v4_pool + g_kmm_v4_pool_capacity) {
        if (dbg) KMM_V4_DIAGF("[kmm_owned] %p in static pool\n", ptr);
        return 1;
    }
#endif
    for (kmm_v4_extra_seg_t* s = g_extra_head; s != NULL; s = s->next) {
        if (p >= s->base && p < s->base + s->capacity) {
            if (dbg) KMM_V4_DIAGF("[kmm_owned] %p in extra seg\n", ptr);
            return 1;
        }
    }
    if (dbg) KMM_V4_DIAGF("[kmm_owned] %p NOT owned (pool=%p cap=%zu)\n",
                     ptr, (void*)g_kmm_v4_pool, g_kmm_v4_pool_capacity);
    return 0;
}

// 将统一 offset 调整为使 [offset, offset+size) 完整落在单一段内的最小
// 合法起点（跳过段尾部碎片——被跳过的碎片与首段尾部一样不回收，与
// “offset 单调递增”语义一致）。返回调整后的 offset；已安装额度不足
// 时返回 (size_t)-1（调用方触发 grow）。
static size_t pool_fit_offset(size_t offset, size_t size) {
    size_t primary_cap = g_kmm_v4_pool_capacity;
    if (offset < primary_cap) {
        if (size <= primary_cap - offset) return offset;
        offset = primary_cap;  // 块放不下首段剩余 → 跳过首段尾部，整体落扩展段
    }
    size_t extra = offset - primary_cap;  // 相对扩展区起点的额度位置
    size_t seg_begin = 0;
    for (kmm_v4_extra_seg_t* s = g_extra_head; s != NULL; s = s->next) {
        size_t seg_end = seg_begin + s->capacity;
        if (extra < seg_end) {
            if (extra + size <= seg_end) return primary_cap + extra;
            extra = seg_end;  // 本段放不下 → 跳到下一段起点
        }
        seg_begin = seg_end;
    }
    return (size_t)-1;  // 已安装额度不足
}

// ==================== 扩展段归还（Task #25） ====================
// offset 回卷（scope_pop / reset）后归还全空尾段，避免扩展段滞留到
// destroy_pool。
//
// 归还条件：尾段的完整额度区间（按统一 offset 记账，相对扩展区起点
// 的位置为 [seg_begin, seg_begin+capacity)）全部 >= 回卷后的水位
// extra_used = max(0, watermark - primary_capacity)，即该段未承载任何
// 已被消耗的 bump 额度。自首个全空段起至链尾连续摘除并 free，同步
// 扣减 extra_capacity。
//
// 安全性论证：
//  1. 扩展段只承载 bump 分配，生命周期受统一 offset/scope 管辖；水位
//     位于段区间之前 ⇒ 池内无存活对象引用该段内存。
//  2. 长寿命对象走 survivor 段（独立 mmap 区域），与扩展段归还无关。
//  3. pool_offset_to_addr / pool_fit_offset 只换算已消耗 offset
//     （< watermark），摘除段的区间全部 >= watermark，换算不触及。
//  4. 触发时机（保守，LEVEL>=1 下仅在 kmm_v4_reset 调用）：reset 约定
//     单线程上下文（见头文件注释），无并发 refill 遍历段链；scope_pop
//     在 LEVEL>=1 下不调用本函数——回卷仅作用于 thread heap，全局
//     offset 不回退，尾段不可能满足归还条件，且并发 refill 可能在
//     摘除瞬间遍历段链（use-after-free 窗口），故不触发。
//  5. LEVEL>=1 下抢 g_grow_flag 与 grow 互斥段链修改；抢不到（grow
//     进行中）直接放弃本次归还（归还仅为优化，下次回卷重试）。
//
// 静态池（KMM_V4_STATIC_POOL，即裸机 freestanding 模式）下头文件已把
// kmm_v4_pool_trim_tail 定义为 static inline no-op（无扩展段可归还），
// 此处必须跳过定义，否则与头文件的内联定义重复 → 编译失败。
#ifndef KMM_V4_STATIC_POOL
// 水位读取（LEVEL 0 下 g_kmm_v4_offset 是普通变量，无原子宏可用）
static inline size_t pool_watermark(void) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    return KMM_ATOMIC_LOAD(g_kmm_v4_offset);
#else
    return g_kmm_v4_offset;
#endif
}

// 归还主体（无锁）：调用方必须已持有 g_grow_flag，或处于 LEVEL 0 单线程。
// P1 · 方案 2：抽出无锁版本，使 kmm_v4_pool_grow 能在自己已持锁的临界区
// 内顺带回收全空尾段——旧代码只有 kmm_v4_pool_trim_tail 一个入口，它在
// LEVEL>=1 下会重新抢 g_grow_flag，被 grow 自己持有时必然失败（永久 no-op）。
// 返回实际归还的字节数。
static size_t pool_trim_tail_locked(size_t watermark) {
    if (g_extra_head == NULL) return 0;
    size_t primary_cap = g_kmm_v4_pool_capacity;
    size_t extra_used = (watermark > primary_cap) ? (watermark - primary_cap) : 0;

    // 定位首个全空段（seg_begin >= extra_used），其后至链尾全部归还
    kmm_v4_extra_seg_t* cut_prev = NULL;
    kmm_v4_extra_seg_t* cut = g_extra_head;
    size_t seg_begin = 0;
    while (cut != NULL) {
        if (seg_begin >= extra_used) break;
        seg_begin += cut->capacity;
        cut_prev = cut;
        cut = cut->next;
    }
    if (cut != NULL) {
        // 摘除 [cut, tail]
        if (cut_prev) cut_prev->next = NULL;
        else g_extra_head = NULL;
        g_extra_tail = cut_prev;
        size_t freed_bytes = 0;
        while (cut) {
            kmm_v4_extra_seg_t* next = cut->next;
            freed_bytes += cut->capacity;
            free(cut);
            cut = next;
        }
#if KMM_THREAD_SAFETY_LEVEL >= 1
        // 摘链完成后才原子扣减额度：观察者不会拿旧额度 fit 进已摘除段
        KMM_ATOMIC_FETCH_ADD(g_kmm_v4_extra_capacity, (size_t)0 - freed_bytes);
#else
        g_kmm_v4_extra_capacity -= freed_bytes;
#endif
        return freed_bytes;
    }
    return 0;
}

__attribute__((used))
void kmm_v4_pool_trim_tail(size_t watermark) {
    if (g_extra_head == NULL) return;

#if KMM_THREAD_SAFETY_LEVEL >= 1
    // 与 grow 互斥：段链仅允许持标志者修改（见 grow 注释同口径）
    size_t _trim_expected = 0;
    if (!KMM_ATOMIC_CAS_STRONG(g_grow_flag, _trim_expected, 1)) {
        return;  // grow 进行中：放弃本次归还
    }
    pool_trim_tail_locked(watermark);
    KMM_ATOMIC_STORE(g_grow_flag, 0);
#else
    pool_trim_tail_locked(watermark);
#endif
}
#endif /* !KMM_V4_STATIC_POOL */

// ==================== Per-Thread Heap 机制（修复 #1） ====================
// 每个线程从全局池批量获取一块内存，后续分配在 TLS 内完成，无原子操作
// 只有当 thread heap 耗尽时才回退到全局 CAS

// 把当前 TLAB 登记为 suspended（refill 换下但可能仍是活跃 mark 的 base）。
// 登记表满时直接丢弃：该 TLAB 的容量泄漏，但不会影响正确性（目标未命中
// 时 kmm_v4_tlab_restore_to 会回退到 offset=0）。
static void kmm_v4_tlab_suspend_current(void) {
    kmm_thread_heap_t* th = &g_kmm_v4_thread_heap;
    if (th->base == NULL || th->capacity == 0) {
        return;
    }
    kmm_tlab_registry_t* reg = &g_kmm_v4_tlab_registry;
    if (KMM_V4_UNLIKELY(reg->suspended_count >= KMM_V4_TLAB_REGISTRY_CAP)) {
        return;
    }
    reg->suspended[reg->suspended_count].base = th->base;
    reg->suspended[reg->suspended_count].capacity = th->capacity;
    reg->suspended[reg->suspended_count].offset = th->offset;
    reg->suspended[reg->suspended_count].seq = reg->current_seq;
    reg->suspended_count++;
}

// 把一块整体死亡的 TLAB 放入 free_list（LIFO）。表满则丢弃容量：安全泄漏。
static void kmm_v4_tlab_retire(uint8_t* base, size_t capacity) {
    if (base == NULL || capacity == 0) {
        return;
    }
    kmm_tlab_registry_t* reg = &g_kmm_v4_tlab_registry;
    if (KMM_V4_UNLIKELY(reg->free_count >= KMM_V4_TLAB_REGISTRY_CAP)) {
        return;
    }
    reg->free_list[reg->free_count].base = base;
    reg->free_list[reg->free_count].capacity = capacity;
    reg->free_list[reg->free_count].offset = 0;
    reg->free_list[reg->free_count].seq = 0;
    reg->free_count++;
}

// 从 free_list（LIFO）取一块已整体死亡的 TLAB；无可用项返回 {NULL,0}。
static kmm_tlab_region_t kmm_v4_tlab_pop_free(void) {
    kmm_tlab_registry_t* reg = &g_kmm_v4_tlab_registry;
    kmm_tlab_region_t r = { NULL, 0 };
    if (reg->free_count == 0) {
        return r;
    }
    reg->free_count--;
    r = reg->free_list[reg->free_count];
    return r;
}

// 为当前线程填充 thread heap
// min_needed: 最小需要的字节数（用于大对象直接分配）
// 返回 thread heap 的起始地址，如果失败返回 NULL
uint8_t* kmm_v4_thread_heap_refill(size_t min_needed) {
    pool_ensure_init();
#ifndef KMM_V4_STATIC_POOL
    // 动态池：g_kmm_v4_pool 是 mmap 出来的指针，可能还没就位。
    // 静态池下它是 BSS 里的数组，地址恒非空 —— 这个判断会是恒真比较
    // （-Wpointer-bool-conversion），所以只在动态池分支里写。
    if (!g_kmm_v4_pool) return NULL;
#endif

    // thread heap 大小：至少 KMM_TLS_BUFFER_SIZE，或 min_needed（对齐后）
    const size_t mask = KMM_V4_ALIGNMENT - 1;
    size_t aligned_min = (min_needed + mask) & ~mask;
    size_t heap_size = KMM_TLS_BUFFER_SIZE;
    if (aligned_min > heap_size) {
        // 大对象：直接从全局池分配，不放入 thread heap
        // 这种情况下调用者应走全局 CAS 慢路径
        return NULL;
    }

    uint8_t* new_base = NULL;
    size_t   new_capacity = heap_size;

    // 优先复用因回卷整体退役的 TLAB：不推进全局 offset，也不触碰 payload。
    kmm_tlab_region_t reused = kmm_v4_tlab_pop_free();
    if (reused.base != NULL) {
        new_base = reused.base;
        new_capacity = reused.capacity;
    } else {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    // 使用 CAS 从全局池（含扩展段，Task #17）获取一大块内存。
    // thread heap 永远是单次 refill 的完整段块（不跨段拼接），
    // scope push/pop 的 {base, offset} 帧语义因此不变。
    size_t offset = KMM_ATOMIC_LOAD(g_kmm_v4_offset);
    size_t fit = (size_t)-1;
    size_t new_offset;
    for (;;) {
        fit = pool_fit_offset(offset, heap_size);
        if (KMM_V4_LIKELY(fit != (size_t)-1)) {
            new_offset = fit + heap_size;
            if (KMM_ATOMIC_CAS_WEAK(g_kmm_v4_offset, offset, new_offset)) break;
            continue;  // CAS 失败：offset 已被更新为重载值，重试
        }
        // 额度不足：追加新段后重试（另一线程已完成扩容时 grow 返回 1）
        if (!kmm_v4_pool_grow(heap_size)) return NULL;
    }

    // 仅当块落在首段时需要提交页面；扩展段由 malloc 提供，已可访问
    if (new_offset <= g_kmm_v4_pool_capacity) {
        pool_commit_up_to(new_offset);
    }
    new_base = pool_offset_to_addr(fit);
#else
    // 单线程模式：直接分配（Task #17：额度不足时自动扩容）
    size_t offset = g_kmm_v4_offset;
    size_t fit;
    for (;;) {
        fit = pool_fit_offset(offset, heap_size);
        if (fit != (size_t)-1) break;
        if (!kmm_v4_pool_grow(heap_size)) return NULL;
    }
    size_t new_offset = fit + heap_size;

    g_kmm_v4_offset = new_offset;
    if (new_offset <= g_kmm_v4_pool_capacity) {
        pool_commit_up_to(new_offset);
    }
    new_base = pool_offset_to_addr(fit);
#endif
    }

    // 新 TLAB 已就位，再换下当前 TLAB。顺序很重要：全局池分配失败时
    // 直接返回 NULL，当前 TLAB 保持原样，不会在 suspended[] 里留下
    // 指向“仍是 current”的重复登记。
    kmm_v4_tlab_suspend_current();

    kmm_tlab_registry_t* reg = &g_kmm_v4_tlab_registry;
    reg->next_seq++;
    reg->current_seq = reg->next_seq;

    g_kmm_v4_thread_heap.base = new_base;
    g_kmm_v4_thread_heap.offset = 0;
    g_kmm_v4_thread_heap.capacity = new_capacity;
    g_kmm_v4_thread_heap.total_allocated += new_capacity;

    return new_base;
}

// ==================== 跨 base 回卷 / TLAB 复用 ====================
// 把逻辑回卷点恢复为 {base, offset}，并回收被回卷区间内的 TLAB 区域。
//
// 关键取舍：**不抢占当前 TLAB**。若每次回卷到旧 base 都把当前 TLAB 换掉，
// 循环体（每轮开始时重新 mark_save）会在 A/B 两块 TLAB 之间乒乓 refill，
// 实测 bt12 从 220ms 退化到 570ms。因此命中 suspended[] 时：
//   - 目标 TLAB 只收缩存活水位到 offset（其后的分配已死亡）；
//   - 当前 TLAB 的分配全部位于回卷点之后 → offset=0，原地复用；
//   - seq 比目标新的 suspended 条目全部整体死亡 → 退役到 free_list。
// 既回收整块死亡的 TLAB，又让循环稳定落在同一块当前 TLAB 上。
__attribute__((used))
void kmm_v4_tlab_restore_to(uint8_t* base, size_t offset) {
    kmm_thread_heap_t* th = &g_kmm_v4_thread_heap;
    kmm_tlab_registry_t* reg = &g_kmm_v4_tlab_registry;

    if (base == NULL) {
        // 目标 mark 保存于任何 TLAB 之前：本线程现存的所有 TLAB 都在回卷
        // 区间内。但不能销毁当前 TLAB——旧语义（base 不匹配只置 offset=0）
        // 会保留它供下一轮复用；若这里清空 base/capacity，每次循环
        // mark_restore(NULL) 都会重新 refill（flat churn 2000 轮 × 128KB，
        // kmm_v4_usage 线性增长）。
        // suspended[] 中的 TLAB 全部整体死亡，退役到 free_list 供 refill
        // 原地复用；当前 TLAB 保留为 current，offset=0。
        for (size_t i = 0; i < reg->suspended_count; i++) {
            kmm_v4_tlab_retire(reg->suspended[i].base, reg->suspended[i].capacity);
        }
        reg->suspended_count = 0;
        th->offset = 0;
        return;
    }

    if (th->base == base) {
        th->offset = offset;
        return;
    }

    // 目标必须在 suspended[] 中：suspended 按 refill 顺序追加，但这里按
    // seq 判断新旧，不依赖数组顺序（swap/压缩都可能打乱）。
    size_t idx = reg->suspended_count;
    while (idx > 0) {
        if (reg->suspended[idx - 1].base == base) {
            break;
        }
        idx--;
    }
    if (idx == 0) {
        // 目标未命中（登记表满/陈旧 mark）：旧语义，安全但泄漏当前前缀。
        th->offset = 0;
        return;
    }
    idx--;
    kmm_tlab_region_t target = reg->suspended[idx];
    uint64_t target_seq = target.seq;

    // 压缩 suspended：保留比目标更老的条目；比目标新的条目整体死亡，
    // 全部退役到 free_list。目标本身单独处理。
    size_t write = 0;
    for (size_t read = 0; read < reg->suspended_count; read++) {
        if (read == idx) {
            continue;
        }
        kmm_tlab_region_t e = reg->suspended[read];
        if (e.seq > target_seq) {
            kmm_v4_tlab_retire(e.base, e.capacity);
        } else {
            reg->suspended[write++] = e;
        }
    }
    reg->suspended_count = write;

    if (offset == 0 || target.offset == 0) {
        // 目标 TLAB 在回卷点之前没有任何存活对象：整块退役。
        kmm_v4_tlab_retire(target.base, target.capacity);
    } else {
        // 保留 target 的存活前缀：仅把水位收缩到 offset（不回写 payload）。
        target.offset = offset;
        if (reg->suspended_count < KMM_V4_TLAB_REGISTRY_CAP) {
            reg->suspended[reg->suspended_count++] = target;
        } else {
            kmm_v4_tlab_retire(target.base, target.capacity);
        }
    }

    // 当前 TLAB 中的所有分配都在回卷点之后，整体死亡；保留它作为当前
    // TLAB 并从 0 复用，避免下一轮循环再次 refill。
    th->offset = 0;
}

// 失效当前线程的 thread heap（用于 reset 等操作）
__attribute__((used))
void kmm_v4_thread_heap_invalidate(void) {
    g_kmm_v4_thread_heap.base = NULL;
    g_kmm_v4_thread_heap.offset = 0;
    g_kmm_v4_thread_heap.capacity = 0;
    // reset/destroy 后所有 TLAB 归属都已失效，登记表一并清空。这里只清
    // 计数，不写 payload；旧表项残留指针不会被读取。
    g_kmm_v4_tlab_registry.suspended_count = 0;
    g_kmm_v4_tlab_registry.free_count = 0;
    g_kmm_v4_tlab_registry.next_seq = 0;
    g_kmm_v4_tlab_registry.current_seq = 0;
}

// ==================== 核心分配 ====================
// 修复 #6：统一不加 header，kmm_v4_free 为 no-op
// 所有分配路径（malloc/calloc/alloc_auto/bump/strdup）行为一致
// 静态池模式下 malloc/free/calloc/strdup 由 header 提供内联版本（#ifdef KMM_V4_STATIC_POOL）

#ifndef KMM_V4_STATIC_POOL
__attribute__((used))
void* kmm_v4_malloc(size_t size) {
    return kmm_v4_alloc_auto(size);
}

// 修复 #6：free 为 no-op，bump allocator 靠 scope 回收
// 调试期（P3）：no-op free 无法自己发现"同一指针被 free 两次"——
// 第一次什么都没做，第二次也什么都没做，直到作用域回卷把还在用的内存
// 一起回收（静默腐化）。这里用一张哈希表记录"已逻辑释放"的指针，
// 重复 free 立即报出来（abort）。
__attribute__((used))
void kmm_v4_free(void* ptr) {
#if KMM_V4_DEBUG_MODE
    if (ptr != NULL && kmm_v4_free_registry_check(ptr)) {
        kmm_v4_double_free_report(ptr);
    }
#endif
    (void)ptr;
}
#endif

// ==================== 对象大小查询（KMM V5 / R6） ====================
// 语义：
//   - 页式对象：返回 payload 请求大小（header 记录，精确）；
//   - slab 槽位：返回所属桶的精确档尺寸（size class 即精确档，非向上取整）；
//   - 主池 / TLAB / survivor large bump / 外部指针：返回 0（大小未知）。
// 调用方契约：0 = "大小未知"，调用方不得据此复制（kmm5_realloc 拒绝）。
size_t kmm_v4_size_of(const void* ptr) {
    if (ptr == NULL) return 0;

#ifndef KMM_V4_STATIC_POOL
    // 页式对象必须先于 survivor_contains：页式对象不在任何 slab 桶内
    //（与 kmm_v4_realloc 的判序一致）。
    if (kmm_v4_survivor_paged_contains(ptr)) {
        const kmm_v4_paged_hdr_t* hdr =
            (const kmm_v4_paged_hdr_t*)((const uint8_t*)ptr - sizeof(kmm_v4_paged_hdr_t));
        return hdr->size;
    }
#endif

    if (!kmm_v4_survivor_contains(ptr)) return 0;

#ifndef KMM_V4_STATIC_POOL
    // V5 span 登记表：O(log R) 定位，未命中再退回逐桶扫描（静态池/旧路径）
    int bi = -1;
    size_t li = 0;
    if (kmm_v4_span_locate(ptr, &bi, &li)) {
        return g_kmm_v4_survivor.buckets[bi].bucket_size;
    }
#endif
    for (int i = 0; i < KMM_V4_SLAB_BUCKETS; i++) {
        kmm_slab_bucket_t* b = &g_kmm_v4_survivor.buckets[i];
        if (kmm_v4_slab_bucket_contains(b, ptr)) {
            return b->bucket_size;
        }
    }
    return 0;
}

// 修复 #2：realloc 简化为 always-copy + 区间检查
// 修复 #8：检查 ptr 是否在 pool 内
__attribute__((used))
void* kmm_v4_realloc(void* ptr, size_t size) {
    if (!ptr) return kmm_v4_malloc(size);
    if (size == 0) {
        kmm_v4_free(ptr);
        return NULL;
    }

    // 修复 #8：检查 ptr 是否在 pool 区间内
    // 静态池下 g_kmm_v4_pool 是 BSS 里的数组，非空判断恒真且会触发
    // -Wtautological-pointer-compare，所以用一个在两种模式下都成立的
    // 判据：只比区间，不判指针非空（动态池此时已由 pool_ensure_init
    // 建池，未建池时 capacity 为 0，区间判据自然为假）。
    if (g_kmm_v4_pool_capacity > 0 &&
        (uint8_t*)ptr >= g_kmm_v4_pool &&
        (uint8_t*)ptr < g_kmm_v4_pool + g_kmm_v4_pool_capacity) {
        // 审计 §2.5 修复：旧实现"保守复制到池尾"，但池尾可能离 ptr 很远，
        // 中间包含其他对象的数据，导致越界读邻居并复制到新缓冲区。
        // arena 模式下旧内存最后整体释放，这里改为只分配新内存不复制。
        // 调用者（std 容器）已知旧大小，应在外部 memcpy 旧数据。
        void* p = kmm_v4_malloc(size);
        return p;
    }

    // Task #17：检查 ptr 是否在扩展段内（同样不复制，见上方说明）
    for (kmm_v4_extra_seg_t* seg = g_extra_head; seg != NULL; seg = seg->next) {
        if ((uint8_t*)ptr >= seg->base && (uint8_t*)ptr < seg->base + seg->capacity) {
            void* p = kmm_v4_malloc(size);
            return p;
        }
    }

#ifndef KMM_V4_STATIC_POOL
    // 动态池：页式超大对象（登记表识别，安全——不读任意内存）。
    // 须在 survivor_contains 之前：页式对象不在任何 slab 桶内。
    if (kmm_v4_survivor_paged_contains(ptr)) {
        kmm_v4_paged_hdr_t* _hdr = (kmm_v4_paged_hdr_t*)((uint8_t*)ptr - sizeof(kmm_v4_paged_hdr_t));
        size_t _old = _hdr->size;
        void* p = kmm_v4_malloc(size);
        if (p) {
            size_t copy_size = (size < _old) ? size : _old;
            memcpy(p, ptr, copy_size);
            kmm_v4_survivor_free(ptr);  // 登记表识别后释放
        }
        return p;
    }
#endif

    // 方案 A：检查 ptr 是否在 survivor 段内
    if (kmm_v4_survivor_contains(ptr)) {
        // D5 修复：先判断 ptr 是否在 slab 桶内，精确处理：
        //  - new_size <= bucket_size：返回原指针（兑现"不缩小"契约）
        //  - new_size >  bucket_size：分配新指针 + 精确复制 bucket_size 字节
        //    （防止读到相邻槽位）+ survivor_free 释放旧槽位（防泄漏）
        int slab_idx = -1;
        size_t slab_bucket_size = 0;
        for (int i = 0; i < KMM_V4_SLAB_BUCKETS; i++) {
            kmm_slab_bucket_t* b = &g_kmm_v4_survivor.buckets[i];
            // 桶可能已增长出补充区：任一级命中即视为 slab 槽位
            if (kmm_v4_slab_bucket_contains(b, ptr)) {
                slab_idx = i;
                slab_bucket_size = b->bucket_size;
                break;
            }
        }
        if (slab_idx >= 0) {
            // slab 槽位指针
            if (size <= slab_bucket_size) {
                return ptr;  // D5 修复 #1：装得下就返回原指针（不缩小），兑现契约
            }
            // 装不下：分配新内存 + 按 slab 槽位大小精确复制（不越到相邻槽位）
            // + 释放旧槽位
            void* p = kmm_v4_malloc(size);
            if (p) {
                size_t copy_size = (size < slab_bucket_size) ? size : slab_bucket_size;
                memcpy(p, ptr, copy_size);  // D5 修复 #3：只复制 bucket_size 字节，不越界
                // D5 修复 #2：释放旧 slab 槽位，防止每次 realloc 漏一个槽
                kmm_v4_survivor_free(ptr);
            }
            return p;
        }
#ifdef KMM_V4_STATIC_POOL
        // survivor large bump 区域：无 header，保守复制到段尾（bump 固有特性）
        void* p = kmm_v4_malloc(size);
        if (p) {
            size_t avail = 0;
            if (g_kmm_v4_survivor.large_base != NULL) {
                avail = (size_t)(g_kmm_v4_survivor.large_base + g_kmm_v4_survivor.large_capacity - (uint8_t*)ptr);
            }
            size_t copy_size = (size < avail) ? size : avail;
            memcpy(p, ptr, copy_size);
        }
        return p;
#else
        // 动态池：survivor 段内但不在 slab 桶（页式对象已被前置分支拦截，此处不可达）
        return NULL;
#endif
    }

    // 来自 libc fallback 的指针：走 libc realloc
    #if KMM_V4_ENABLE_FALLBACK
        return realloc(ptr, size);
    #else
        // 严格模式：无法处理外部指针，返回新分配
        void* p = kmm_v4_malloc(size);
        if (p) {
            // 无法得知 old size，不复制（调用方需自行处理）
        }
        return p;
    #endif
}

#ifndef KMM_V4_STATIC_POOL
__attribute__((used))
void* kmm_v4_calloc(size_t count, size_t size) {
    // 检查溢出
    if (count == 0 || size == 0) return NULL;
    if (size > SIZE_MAX / count) {
        return NULL;  // 溢出
    }

    size_t total = count * size;
    void* p = kmm_v4_malloc(total);
    if (p) {
        memset(p, 0, total);
    }
    return p;
}

void* kmm_v4_strdup(const char* s) {
    if (!s) return NULL;
    size_t len = strlen(s) + 1;
    void* p = kmm_v4_malloc(len);
    if (p) memcpy(p, s, len);
    return p;
}
#endif

#ifndef KMM_V4_STATIC_POOL
void kmm_v4_init_pool(size_t initial_size) {
    pool_ensure_init();
    kmm_v4_survivor_ensure_init();
    if (initial_size > 0) pool_commit_up_to(initial_size);
    g_kmm_v4_offset = 0;
    kmm_v4_thread_heap_invalidate();
}

void kmm_v4_destroy_pool(void) {
    if (g_kmm_v4_pool) {
#ifdef _WIN32
        VirtualFree(g_kmm_v4_pool, 0, MEM_RELEASE);
#else
        munmap(g_kmm_v4_pool, g_kmm_v4_pool_capacity);
#endif
        g_kmm_v4_pool = NULL;
        g_kmm_v4_pool_capacity = 0;
        KMM_ATOMIC_STORE(g_committed_bytes, 0);
        g_kmm_v4_offset = 0;
        kmm_v4_thread_heap_invalidate();
    }
    // Task #17：释放扩展段链（各段为独立 malloc，逐个 free，无搬移）。
    // 注：Task #25 后 kmm_v4_reset 会经 kmm_v4_pool_trim_tail 归还全空尾段；
    // destroy 无条件释放全链（见头文件 trim 的归还条件与安全性论证）。
    {
        kmm_v4_extra_seg_t* seg = g_extra_head;
        while (seg) {
            kmm_v4_extra_seg_t* next = seg->next;
            free(seg);
            seg = next;
        }
        g_extra_head = NULL;
        g_extra_tail = NULL;
#if KMM_THREAD_SAFETY_LEVEL >= 1
        KMM_ATOMIC_STORE(g_kmm_v4_extra_capacity, 0);
#else
        g_kmm_v4_extra_capacity = 0;
#endif
    }
    // 方案 A：销毁 survivor 段——先 flush 垃圾箱（归还延迟槽位，防旧垃圾箱
    // 污染重建后的池），再释放各桶懒分配的 slots 与全部页式登记对象。
    kmm_v4_survivor_flush();
    for (int i = 0; i < KMM_V4_SLAB_BUCKETS; i++) {
        kmm_slab_bucket_t* b = &g_kmm_v4_survivor.buckets[i];
        // 释放各级槽位内存（level 0 = 初始区，补充区 = 增长出来的级别）
        size_t lc = kmm_v4_slab_level_count(b);
        for (size_t L = 0; L < lc; L++) {
            kmm_slab_level_t* lv = kmm_v4_slab_level(b, L);
            if (lv->slots) {
                free(lv->slots);
                lv->slots = NULL;
            }
            if (L > 0 && lv->bitmap) {
                free(lv->bitmap);
                lv->bitmap = NULL;
            }
            if (L > 0 && lv->fmark) {
                free(lv->fmark);
                lv->fmark = NULL;
            }
            lv->free_hint = 0;
            lv->slots_count = 0;
        }
        b->level0_end = NULL;
#if KMM_THREAD_SAFETY_LEVEL >= 1
        __atomic_store_n(&b->level0_state, 0, __ATOMIC_RELEASE);
#else
        b->level0_state = 0;
#endif
        b->level_count = 0;
        b->cur_level = 0;
        b->total_slots = 0;
    }
    kmm_v4_survivor_paged_purge();
    g_kmm_v4_survivor.large_offset = 0;
    kmm_v4_survivor_mark_uninitialized();
#if KMM_THREAD_SAFETY_LEVEL >= 1
    // Task #17：复位一次性初始化标志，否则 destroy 后 pool/survivor
    // 无法重新初始化（双检锁见状态 2 会直接返回而不重新分配）
#if KMM_THREAD_SAFETY_LEVEL >= 1
    __atomic_store_n(&g_pool_init_flag, 0, __ATOMIC_RELEASE);
    __atomic_store_n(&g_survivor_init_flag, 0, __ATOMIC_RELEASE);
#else
    g_pool_init_flag = 0;
    g_survivor_init_flag = 0;
#endif
#endif
}
#endif

// ==================== 完整重置（P1 · 方案 3：单一真相源） ====================
// 头文件 static inline 的 kmm_v4_reset 与 std/memory 的导出版
// （KMM_V4_RESET_IMPL）都转调本函数。静态池（freestanding）下同样可用：
// trim_tail 为 no-op、thread_heap_invalidate 存在，其余逻辑与 hosted 一致。
void kmm_v4_reset_full(void) {
#if KMM_THREAD_SAFETY_LEVEL >= 1
    KMM_ATOMIC_STORE(g_kmm_v4_offset, 0);
    #ifdef KMM_V4_STATS
    memset(&g_kmm_v4_stats, 0, sizeof(g_kmm_v4_stats));
    #endif
#else
    g_kmm_v4_offset = 0;
    #ifdef KMM_V4_STATS
    memset(&g_kmm_v4_stats, 0, sizeof(g_kmm_v4_stats));
    #endif
#endif
    // 清空 survivor slab 桶 + 大对象区
    for (int i = 0; i < KMM_V4_SLAB_BUCKETS; i++) {
        kmm_slab_bucket_t* b = &g_kmm_v4_survivor.buckets[i];
        // 逐级清位图（桶可能已增长出补充区，每级有独立位图）
        size_t lc = kmm_v4_slab_level_count(b);
        for (size_t L = 0; L < lc; L++) {
            kmm_slab_level_t* lv = kmm_v4_slab_level(b, L);
            if (lv->bitmap && lv->slots) {
                size_t words = (lv->slots_count + 63) / 64;
                memset(lv->bitmap, 0, words * sizeof(uint64_t));
            }
            if (lv->fmark && lv->slots) {
                memset(lv->fmark, 0, lv->slots_count * sizeof(uint8_t));
            }
        #if KMM_THREAD_SAFETY_LEVEL >= 1
            __atomic_store_n(&lv->free_hint, 0, __ATOMIC_RELAXED);
#else
            lv->free_hint = 0;
#endif
        }
        kmm_v4_slab_set_cur_level(b, 0);
    }
#if KMM_THREAD_SAFETY_LEVEL >= 1
    KMM_ATOMIC_STORE(g_kmm_v4_survivor.large_offset, 0);
#else
    g_kmm_v4_survivor.large_offset = 0;
#endif
    // 失效当前线程的 thread heap，强制下次分配时重新填充
    kmm_v4_thread_heap_invalidate();
    // 全局 offset 已归零，所有扩展段额度全部越过水位（全空）：归还整条
    // 扩展段链，避免内存滞留到 destroy_pool。reset 约定单线程上下文
    // （见头文件注释），无并发 refill 遍历段链，归还安全；后续分配从首段
    // 重新开始，额度不足时 refill 会重新触发 grow。
    kmm_v4_pool_trim_tail(0);
}

// KMM 分配器总占用（真实持有内存视图）：TLAB 段 + slab 桶已分配 + 页式对象。
// 供 std.memory.kmm_v4_total_usage() 导出（Kaula 基准内存统计）。
size_t kmm_v4_total_usage(void) {
    size_t t = kmm_v4_usage();
    t += kmm_v4_survivor_usage();
    // 页式超大对象只在非静态池构建里存在（静态池没有 >1MB 路径，
    // 相关全局与增删计数都在 #ifndef KMM_V4_STATIC_POOL 块内）。
#ifndef KMM_V4_STATIC_POOL
#if KMM_THREAD_SAFETY_LEVEL >= 1
    t += (size_t)KMM_ATOMIC_LOAD(g_kmm_v4_paged_bytes);
    t += (size_t)KMM_ATOMIC_LOAD(g_paged_pool_bytes);  // 池内块仍被分配器持有
#else
    t += g_kmm_v4_paged_bytes;
    t += g_paged_pool_bytes;
#endif
#endif
    return t;
}
