# 有界指针（Extent-Tracked Raw Pointers）与裸指针安全栈

> 状态：已实现并通过全量回归。
> 实现：`compiler/internal/sema/pointer_extent.go`（编译期）、
> `compiler/internal/codegen/pointer_extents.go`（登记与发射）、
> `src/kaula_runtime.h`（运行期护栏）、
> `src/kmm_scoped_allocator_v4.h`（UAF 存活探针）。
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
就知道**这块内存的字节数。有界指针把这条信息穿透到使用点，且**指针保持
裸形态**：零胖指针、零 ABI 变化、零新语法、零内存布局变化，`p[i]` 照写。

## 2. 五层机制总览

| # | 机制 | 覆盖 | 模式 |
|---|---|---|---|
| 1 | 编译期边界验证 | 常量分配 × 常量字面量索引越界 → 编译错误 | **所有模式（含 --release）** |
| 2 | 运行期边界护栏 | 已登记容量指针的运行期索引越界 → FATAL | **debug + release（默认恒开）** |
| 3 | 运行期容量影子变量 | 运行期大小分配（`kmm_v4_alloc(n*8)`）的边界验证 | **debug + release（默认恒开）** |
| 4 | UAF 存活探针 | 幸存段指针（`kmm_v4_global_alloc`/promote）的 use-after-free | **debug + release（默认恒开）** |
| 5 | 窄类型截断检查 | i8..u32 赋值截断（security-review 在案缺口） | debug（与溢出检查同开关） |
| 6 | 字符串/定长数组护栏 | `s[i]`、`arr[i]`、`s.arr[i]` 越界 → FATAL | **debug + release（默认恒开）** |

辅助机制：别名容量传播（`q = p` 复制赋值时刻的容量值）、成员容器指针
（`b.data[i]`）、指针算术禁止（前端拒绝 `p+1`，所有访问必须走 `p[i]`
边界体系）。

## 3. 各机制语义

### 3.1 编译期边界验证（sema，模式无关）

触发条件全部满足才验证（缺一即静默放行，交给运行期护栏）：

1. 标识符对象 + 标量基指针（i8..i64/u8..u64/f32/f64/bool/char/int）+
   已登记**常量**容量（malloc-like 常量字节数 ÷ 元素大小）；
2. 索引是**字面量**，或「声明即整数表达式、此后未被赋值/取地址」的
   整型变量（**值域分析**推导编译期区间，见下）；
3. 该变量在函数体内**没有 malloc-like 重新赋值或 libc realloc 重赋值**
   （反射扫描——容量随赋值变化则静态不可证）。

越界 → `pointer_index_out_of_bounds` 编译错误：

```text
指针 'p' 索引越界：index 5 超出分配容量 4 个 i32 元素（16 字节）
```

**--release 也生效**——这是编译期保证，不是 debug 专属。

**extent 别名继承**：`i32* q = p`（含 `as<T>()`/括号包装）会继承源
指针 `p` 的元素容量，因此 `q[100]` 同样在编译期被拦截；若源指针在
函数内被 malloc-like 重新赋值（容量随赋值变化、静态不可证），则不
继承（保守漏报不误报）。

**libc realloc 容量失效**：`realloc(ptr, size)` 是双参、首参是旧指针
而非大小，故**不进入** malloc-like 容量来源集合（该集合契约是「首参
即大小」）；但 `p = realloc(p, N)` 会改变容量（缩/扩均可能、size 可能
为变量），属于「容量失效」信号——命中后跳过该变量的编译期检查（运行
期护栏仍按赋值跟踪兜底）。realloc **他人**（`q = realloc(q, N)`）不
影响 `p` 的 extent。

**值域分析（interval / constant propagation）**：除字面量外，编译器
还会把索引推导为编译期整数区间 `[lo, hi]`，凡能证明「确定越界」的
都在 --release 下同样报错：

```kaula
i64 idx = 100        // 区间 [100,100]
p[idx] = 1           // → 越界：index 100 超出容量 4

i64 idx = 100 + 1    // 算术区间 [101,101]
p[idx] = 1           // → 越界

p[-1] = 1            // 负数区间 [-1,-1]
i64 n = -1; p[n] = 1 // → 越界：索引为负（数组索引从 0 开始）
```

区间判定（三态，缺一即静默放行交给运行期护栏）：

1. **可证安全** `lo >= 0 && hi < 容量` → 放行，零开销——且 codegen 据此
   **省略运行期护栏**（`BoundsProvenSafe`，见 3.2），做到"尽量少插"；
2. **确定越界** `hi < 0`（负数）或 `lo >= 容量` → 编译错误；
3. **跨边界**（如 `n % 8` 的 `[0,7]` 覆盖容量 4 又超出）→ 无法静态
   确定，放行（宁可漏报，绝不误报）。

推导覆盖：字面量（含 `-N`）、整型变量、括号、`+`/`-`/`*`（均带
int64 溢出检测，溢出即放弃）、`%`（按常量除数收紧到 `[0,m-1]` 或
`[-(m-1),m-1]`）、`&`（位与常量掩码收紧到 `[0,mask]`，仅左区间非负
时成立）；除法/类型转换/函数调用返回「未知」。

**路径敏感收缩**：`if idx < 4 { ... }` 的 then 分支把 `idx` 收缩到
`(-∞,3]`、else 分支收缩到 `[4,+∞)`；while 循环条件同理（循环体按
条件为真收缩，循环后恢复——循环可能一次都不执行）。区间交集为空
（如 `idx=3` 的 else 分支 `idx >= 4`）→ 该分支不可达，删除变量以
放行死代码（绝不误报）。

**range 循环变量**：`for i in range(...)` 的循环变量区间由编译器
推导——`range(N)`→`[0,N)`、`range(s,e)`→`[s,e)`、`range(s,e,step)`
（支持负步长倒序）。因此 `for i in range(100) { p[i] }` 在容量 4 时
编译期报越界，`range(4)` 则零开销放行；`range(100)` + `if i < 4`
组合收缩后同样安全。

保守口径（宁可漏报不误报）：仅记录「声明即整数表达式」的声明（
`i64 idx = 100`、`i64 idx = 100 + 1` 与 `idx := 100`）；**任何**后续
赋值（含 `+=` 等复合赋值）或取地址（`&idx`）都会使该名字失效——即便
赋值右侧仍是字面量也不再追踪。因此它只会「额外拦截」确定越界的代码，
绝不会误报合法代码。

### 3.2 运行期护栏（codegen，`enableBoundsCheck`，debug/release 均发射）

不可证明的访问改写为（读/写同构，下标表达式仍是合法左值）：

```c
p[kaula_bounds_idx((uint64_t)(idx), (uint64_t)(16))] = 8;
```

- 负索引：`uint64_t` 转换后变巨大，被同一比较捕获；
- 越界即 FATAL：`KAULA FATAL: pointer index out of bounds: idx=20 extent=16`；
- 可证明安全 → 连 debug 都不发射检查（"尽量少插"）：字面量
  `0 <= lit < 常量容量`，或 sema 值域分析可证 `[lo,hi] ⊆ [0,容量)` 的
  整型变量（声明初始化常量且后续不修改、range 循环变量等，见 3.1）；
- **实测 clang 二次优化**：循环归纳变量、`% 容量` 结果等可证明形态，
  护栏在 clang -O2 下被整体删除（实测零差异）。

**字符串 / 定长数组护栏（本轮扩展）**：护栏不只覆盖裸指针，也覆盖
编译期可知长度的真容器——字符串 `s[i]`、定长数组 `arr[i]`、struct 成员
数组 `s.arr[i]`：

```c
// 字符串：extent = string_length(s)（SSO 安全的 string_data 取址）
string_data(s)[kaula_bounds_idx((uint64_t)(i), (uint64_t)string_length(s))]
// 定长数组（含成员数组）：extent = 编译期长度 N
arr[kaula_bounds_idx((uint64_t)(i), (uint64_t)(5))]
s.arr[kaula_bounds_idx((uint64_t)(i), (uint64_t)(5))]
```

- 字面量索引 `0 <= lit < N` 可静态证明安全 → 零检查；
- 字符串下标额外支持两类静态消除：`e.BoundsProvenSafe`（sema 值域证明），
  以及「字符串字面量 + 整数字面量索引 `<` 解码后字节长度」；
- 字符串对象表达式可能含副作用（如 `makeBox().s[i]`），此时对象只求值一次：
  用 GNU 语句表达式 `({ String __kaula_str_idx = (obj); string_data(...)[...]; })`
  绑定临时量，末项仍是合法左值，写入侧同样成立；纯对象表达式（标识符 / 字面量
  / 字段链）直接内联，不引入语句表达式开销；
- 变量索引保守发射（绝对越界安全）；
- `[]T` 切片（`[]i32 p = kmm_v4_alloc(n)`）经 `rawPointerTypeBase` 识别
  为裸指针 `T*`，走 3.3 的容量影子变量护栏。

### 3.3 运行期容量影子变量（item1）

`kmm_v4_alloc(n * 8)` 的 n 是运行期值——声明处发射影子：

```c
size_t __kaula_extent_p = ((size_t)((n * 8)) / (size_t)8); /* extent shadow */
...
p[kaula_bounds_idx((uint64_t)(i), (uint64_t)(__kaula_extent_p))]
```

影子随赋值更新（容量跟踪的动态正确性）；运行期容量下字面量豁免不可用
（容量非编译期常量），全部访问走护栏。

### 3.4 别名容量传播（item2）

`q = p`（赋值别名、声明即别名 `i32* q = p`、成员读出 `q = s.samples`）
把源容量的**值**复制到目标——与指针值拷贝语义严格一致：复制的是赋值
时刻指向的分配，源随后重新分配不影响别名（实测：两跳别名 `p→q→r`
后 `r[4]` 越界被 FATAL，`idx=4 extent=4`）。

### 3.5 成员容器指针（item3）

class 的标量指针字段（`samples: i64*`）在**实例声明处**发射成员影子
（`__kaula_extent_b_data = 0`），成员赋值（`b.data = alloc(...)`)登记
容量，`b.data[i]` 访问发射护栏（实测 `idx=7 extent=4` FATAL）。

已知边界：`self.field = alloc(...)`（构造器内分配）与跨实例共享类
（同字段不同实例不同容量）不追踪——构造器容量归 `self.*` 键，按
「同类同容量」假设放行；嵌套成员（`a.b.c`）保守不参与。

### 3.6 UAF 存活探针（item4）

幸存段来源（`kmm_v4_global_alloc` / `kmm_v4_alloc_global` promote 改写 /
别名传播）的标量指针，访问时**总是**发射探针——**不受字面量豁免**
（内存是否已释放与索引是否在界内无关）：

```c
p[kaula_bounds_ptr_idx((const void*)(p), (uint64_t)(0), (uint64_t)(4), 1)]
```

探针判定：slab 位图 + TLS 垃圾箱**双查**（free 后位图仍置位、槽位进
垃圾箱延迟归还——单查位图会漏检刚释放的槽位）。已释放即：

```text
KAULA FATAL: use after free: pointer to freed survivor slot (idx=0 extent=4)
```

覆盖边界：TLAB 指针无 per-object 元数据（作用域回卷回收），依赖逃逸
分析 + 作用域规则结构性预防；页式对象探针返回未知放行；护栏默认 debug/release 均发射，仅 --no-bounds-check 关闭。

### 3.7 窄类型截断检查（item5）

赋给 i8/i16/i32/u8/u16/u32 变量或指针元素的 64 位值经
`kaula_trunc_chk_*` 验证值域，越界即：

```text
KAULA FATAL: integer truncation: value 300 out of range for u8
```

- 单次求值（检查在助手内）；显式 `as<T>()` 强转**豁免**——刻意回绕
  通道保留（实测 wrap 序列 100/200/44/144/244 正常）；
- f32 精度损失与 i64/u64（已有溢出检查）不检查；
- 补齐 security-review-2026-10.md 在案缺口（窄类型截断无检查）。

### 3.8 容量登记口径（缺一即不登记 → 不检查，保守放行）

- malloc-like 函数（`kmm_v4_alloc/alloc_auto/alloc_global/global_alloc/
  malloc/calloc/bump/std_malloc`）且 size 实参可静态确定（常量或
  保留运行期表达式文本）；
- extern 来源（`fs_read_file` 等）、指针算术（已禁止）、未知类型——
  不登记。

### 3.9 返回切片长度跨函数传播（零 ABI，编译期符号传播）

类型系统内的切片 `[]T` 作为返回值时，其元素数必须在编译期可证明，
否则拒编译（C3 错误码）。可追踪的三种情形：

| 情形 | 示例 | 调用点护栏长度 |
|---|---|---|
| 常量字面量 | `return [1,3,1990]` | 常量 `3` |
| 依赖标量形参 | `return kmm_v4_alloc(n*4)` → `make_slice(5)` | 代入实参 `5` |
| 转发切片形参 | `return arr` → `pass_through(src)` | 实参 `src` 已登记的长度 |

编译期错误码：

- `C3-101`：长度依赖函数内部运行时值（`read_input()` → `make(n)`），调用点无法追踪；
- `C3-102`：多条 `return` 的长度符号式不一致；
- `C3-103`：转发切片形参时，调用点实参长度不可追踪。

强转通道 `as<T*>` 天然在类型系统之外，不追踪长度（等同 C 语义，
由用户显式负责安全）。

## 4. 兼容性契约

- **默认（debug/release 均）**：越界护栏与整数溢出检查已解耦，release 不再
  关闭护栏——绝对越界安全；合法访问多一次可分支预测的比较，clang 可证明
  形态（循环归纳变量、`& 容量` 掩码等）直接删除检查，实测零退化；
- **--no-bounds-check**：显式逃生舱，关闭全部运行期护栏（性能敏感场景
  自行承担越界风险，等同 Rust unsafe / C 裸指针语义）；
- **`#[wrapping]` 函数属性**：只关该函数体内的整数溢出/窄化截断检查
  （哈希/PRNG/位运算等**算法本身依赖回绕**的代码需要），作用域精确到函数，
  其它函数与所有越界护栏不受影响。详见 [属性文档](attributes.md#wrapping-回绕算术)；
- **零语法/零 ABI/零内存布局变化**：不兼容的唯一东西是真实的内存 bug。
- 实测性能（release -O3，10 亿次定长数组循环索引累加）：带护栏中位数
  280ms vs 裸下标 284ms——低于测量噪声，护栏被 clang 范围传播消除；
  最坏情形（opaque 随机索引，编译器无法证明范围）相对退化约 12%。

## 5. 裸指针安全能力边界（诚实清单）

### 5.1 编译期保证（所有模式）

| 威胁 | 状态 |
|---|---|
| 常量分配 × 常量索引越界（字面量或传播常量） | ✅ 编译错误 |
| 固定数组 `[N]T` 常量下标越界 | ✅ 编译错误 |
| 指针算术逃离边界体系 | ✅ 前端拒绝 |
| 裸 `void*` 类型擦除 | ✅ 禁止（`void()` 记法） |
| 隐式提升 / transmute | ✅ 禁止（`as<T>()` 唯一通道） |
| 指针经整数强转+算术偏移再转回（`as<i64>(p)+N` → `as<i32*>()`） | ✅ 编译错误（pointer_int_roundtrip） |
| 未判空解引用/传参 | ✅ nullable_passed |

### 5.2 运行期兜底（debug/release 均）

| 威胁 | 状态 |
|---|---|
| 已登记容量的运行期索引越界 | ✅ FATAL（含运行期容量影子） |
| 幸存段指针 use-after-free | ✅ FATAL（存活探针） |
| 负索引 | ✅ 同一比较捕获 |
| 64 位溢出 | ✅ __builtin_*_overflow |
| 窄类型截断 | ✅ kaula_trunc_chk_*（debug，与溢出检查同开关） |

### 5.3 结构性防御（所有模式，allocator/SOR）

| 威胁 | 状态 |
|---|---|
| 忘写释放 | ✅ KMM 作用域回卷自动回收 |
| survivor double free | ✅ alive 位 CAS 幂等 |
| 作用域回卷 UAF | ✅ 逃逸分析 + promote 结构性预防 |
| libc/KMM 域混用 | ✅ origin 追踪 |

### 5.4 不保证（当前）

| 威胁 | 根因 | 去向 |
|---|---|---|
| extern 来源指针越界/UAF | 容量在边界之外 | 文档约定 + 手工管理 |
| TLAB 指针 use-after-rewind | 无 per-object 元数据 | 逃逸分析结构性预防 |
| 构造器内分配的字段容量 | 归 `self.*` 键，同类同容量假设 | 待扩展 |
| 嵌套成员/嵌套索引访问 | 保守不参与 | 待扩展 |
| 数据竞争 | 并发内核职责 | std.concurrent / SOR |

## 6. 验证

- Go 单测 26 项（编译期 OOB/放行/重分配跳过/class 豁免；常量传播 OOB/
  传播边界内/传播重赋值失效/传播 auto 声明；负数索引/变量负数/算术区间
  OOB/取模收紧/跨边界放行；extent 别名继承/位与掩码/if-else 收缩/死分支
  不误报/range 循环变量 OOB·负数·安全·if 组合；realloc 容量失效/realloc
  他人不失效）+ 新增 4 项护栏语义（默认发射 / release 仍发射 / no-bounds-check
  关闭 / 字面量零检查），覆盖字符串·定长数组·成员数组·有界堆指针。
- 语料：`test/pointer_bounds_safety.kl`（双模式）、
  `test/errors/p10_pointer_oob.kl`（负向 expect-fail）、
  `test/pointer_roundtrip_clean.kl`（纯传播 round-trip，正向）、
  `test/errors/p11_pointer_int_roundtrip.kl`（整数强转+算术偏移逃逸，负向 expect-fail）。
- 全量回归：194/194（双模式）——现有语料零破坏，无误报。
- 性能实测：见 §4。
