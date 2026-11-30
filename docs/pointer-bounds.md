# 有界指针（Extent-Tracked Raw Pointers）

> 状态：已实现并通过全量回归。
> 实现：`compiler/internal/sema/pointer_extent.go`（编译期）、
> `compiler/internal/codegen/pointer_extents.go`（登记与发射）、
> `src/kaula_runtime.h`（运行期护栏 `kaula_bounds_idx`）。
> 回归：`test/pointer_bounds_safety.kl`、`test/errors/p10_pointer_oob.kl`、
> `internal/sema/pointer_extent_test.go`、
> `internal/codegen/ownership_clone_test.go`（TestPointerBounds*）。

## 1. 根源：信息已经存在，只是从未被使用

裸指针不安全的根源不是指针本身，而是**分配点的信息在使用点丢失**：

```kaula
i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))   // 16 是分配器契约的必要参数
p[5] = 1                                          // 5 < 16 字节？越界无人知道
```

`kmm_v4_alloc(size)` 的 `size` 是调用的必要参数——编译器在分配点**本来
就知道**这块内存的字节数（`recordAllocSizeHint` 甚至早已把它登记进
`sorInitSizes`，供 promote 使用）。有界指针把这条信息穿透到使用点：

- **编译期**：常量字节数 ÷ 标量元素大小 → 常量容量（extent），
  常量字面量索引直接验证，越界即编译错误；
- **debug 运行期**：不可证明的访问发射 `kaula_bounds_idx` 护栏；
- **--release**：不发射任何护栏（与溢出检查同一开关），编译期保证仍在。

## 2. 与既有方案的对比

| 方案 | 指针形态 | ABI/内存开销 | release 开销 | 覆盖 |
|---|---|---|---|---|
| Rust 胖指针（ptr,len） | 变化（16B） | 有 | 无 | 全 |
| C Bounds checking interfaces | 变化 | 有 | 有 | 全 |
| ASan/UBSan | 不变 | 无（外部） | 巨大 | 全 |
| **Kaula 有界指针** | **不变（裸指针）** | **零** | **零**（编译期保证仍生效） | 标量指针 + KMM/libc 常量分配 |

指针保持裸形态——无胖指针、无 ABI 变化、无新语法、`p[i]` 照写；
安全信息来自分配器契约，因此**不需要任何用户配合**。

## 3. 语义细节

### 3.1 登记口径（缺一即不登记 → 不检查，保守放行）

- 基类型必须是**标量**（i8..i64/u8..u64/f32/f64/bool/char/int）：
  class 句柄（`Node*`）是 SOR 托管引用、struct 指针/adopt 别名/`void`
  基一律不参与；
- 分配必须是 **malloc-like 常量字节数**（`kmm_v4_alloc(16)`、
  `kmm_v4_alloc_auto(sizeof(int64_t))`、`kmm_v4_calloc(n, size)`、
  `std_malloc` 等；`kmm_v4_alloc_global` 亦在列）；
- extern 来源（如 `fs_read_file`）、别名赋值（`q = p`）、
  `as<T*>(变量)` 具化 → 容量未知，不登记。

### 3.2 编译期检查（sema，模式无关）

触发条件全部满足才验证：

1. 标识符对象 + 标量基指针 + 已登记常量容量；
2. 索引是**字面量**；
3. 该变量在函数体内**没有 malloc-like 重新赋值**（反射扫描——容量随
   赋值变化则静态不可证，交给运行期护栏动态跟踪）。

越界 → `pointer_index_out_of_bounds` 编译错误：

```text
bounds_neg.kl:5:7: Semantic Error: pointer_index_out_of_bounds
指针 'p' 索引越界：index 5 超出分配容量 4 个 i32 元素（16 字节）
```

### 3.3 debug 运行期护栏（codegen，`enableOverflowCheck`）

不可证明的访问（运行期索引、重分配后的字面量越界）改写为：

```c
p[kaula_bounds_idx((uint64_t)(idx), (uint64_t)(16))] = 8;
```

- 读写同构：下标表达式仍是合法左值，`p[i] = v` 与 `x = p[i]` 一处挂点
  同时覆盖；
- 负索引：`uint64_t` 转换后变巨大，被同一比较捕获；
- 越界即 FATAL：`KAULA FATAL: pointer index out of bounds: idx=20 extent=16`；
- 裸机模式走既有弱钩子 `kaula_fatal` + trap；
- 可证明安全（`0 <= 字面量 < 容量`）→ **连 debug 都不发射检查**。

### 3.4 --release

与整数溢出检查共用 `enableOverflowCheck = !Release` 开关：不发射任何
护栏，生成的 C 与改造前逐字节一致。编译期保证（§3.2）仍然生效。

### 3.5 容量跟踪的动态正确性

- `p = kmm_v4_alloc(64)`（重新分配）→ 登记更新为 64B 换算的新容量，
  运行期护栏按赋值顺序使用**最新**容量；
- 同名变量重新声明（循环体）→ `ResetLifetimeFlags` 复位后由声明路径
  重新登记；
- 函数间隔离：局部容量表在每个函数体分析开始时清空（防同类名污染）；
  全局变量容量独立登记、全程有效。

## 4. 兼容性契约

- **--release**：产物与改造前逐字节一致；唯一新增错误是真实的常量越界
  bug（原为未定义行为，此后为编译错误）；
- **debug**：合法访问多一次可分支预测的比较；越界访问从未定义行为变为
  带诊断的 FATAL；
- **零语法/零 ABI/零内存布局变化**：不兼容的唯一东西是真实的越界 bug。

## 5. 验证

- Go 单测 7 项：编译期 OOB 拦截、边界内放行、重分配跳过、class 句柄豁免
  （sema）；debug 护栏发射、release 零发射、容量换算（codegen）。
- 语料：`test/pointer_bounds_safety.kl`（双模式 7 组断言）、
  `test/errors/p10_pointer_oob.kl`（负向，expect-fail）。
- 全量回归：150/150（双模式）——**现有语料零破坏**，证明无误报。
