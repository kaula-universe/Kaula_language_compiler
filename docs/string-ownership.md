# String 载荷所有权（clone-on-write / clone-on-read / clone-on-return）

> 适用版本：本文描述的行为自本次修复起生效。
> 实现：`compiler/internal/codegen/ownership_clone.go`；
> 回归：`test/string_field_ownership.kl`、
> `compiler/internal/codegen/ownership_clone_test.go`。

## 1. 问题背景（Bug3）

Kaula 的 `String` 是 `{ len, ptr/sso }` 结构体，按值传递时**结构体本身**
是浅拷贝——`len` 与载荷指针被逐位复制。当载荷长度 > 15（超出 SSO）时，
两个 String 结构体共享同一块堆载荷：

```kaula
String save = std.string.create("savefile_for_the_whole_game.dat")   // 载荷 P
SnakeGame g = SnakeGame(save)        // self.savePath 与 save 共享 P（修复前）
```

而 P-B 深释放（`__kaula_deepfree_T`，见 `codegen.go` `EnsureDeepFreeCB`）把
聚合实例视为**其全部 String 字段的所有者**，在实例作用域出口释放字段载荷；
与此同时，源变量 `save` 的作用域出口结构性回收（`string_survivor_free(save)`）
也会释放 P —— 同一指针两次释放。

后果不是崩溃，而是更糟的**静默内存损坏**：survivor slab 路径的释放只按地址
入垃圾箱、不查占用位图（见 `docs/security-review-2026-10.md`），同一槽位被
二次入箱后可能被发放给两个不同的后续分配。

## 2. 受影响的四条边界路径（修复前均为浅拷贝）

| # | 代码形态 | 双重释放来源 |
|---|----------|--------------|
| 1 | `obj.field = s`（含构造器体内 `self.field = 形参`） | `deepfree(obj)` + `s` 的作用域出口回收 |
| 2 | `String v = obj.field` | `deepfree(obj)` + `v` 的作用域出口回收 |
| 3 | `v = obj.field`（已有 String 局部变量） | 同上 |
| 4 | `return obj.field` / `return 形参` | `deepfree(obj)` / 调用方实参回收 + 调用方对返回值的回收 |

## 3. 修复口径：单一所有者不变量

**每个 String 堆载荷在任意时刻恰好一个所有者**——要么是某个局部变量
（作用域出口 `string_survivor_free` 回收），要么是某个堆聚合实例的字段
（`__kaula_deepfree_T` 回收），绝不同时属于两者。

跨所有权边界一律克隆（`string_copy`，SSO 感知：≤15 字节零堆分配）：

| 边界 | 生成代码 |
|------|----------|
| 写入字段 | `{ String __kaula_field_clone = string_copy(src); string_survivor_free(obj.field); obj.field = __kaula_field_clone; }` |
| 读入局部 | `String v = string_copy(obj.field);`（声明与赋值同） |
| 返回 | `return string_copy(obj.field);` / `return string_copy(param);` |

关键细节：

- **先克隆后释放**：`g.title = g.title` 这类自赋值下，克隆发生在释放旧载荷
  之前，不会读到已释放内存；随后释放的是克隆前字段自有的旧载荷。
- **循环收敛**：循环内反复覆盖字段时，每轮先释放上一轮的自有载荷再挂新克隆，
  存活载荷数恒为 1，不随迭代数增长。
- **SSO 零开销**：≤15 字节的字符串 `string_copy` 只拷贝内联载荷，
  不产生堆分配；长字符串多一次拷贝，换取确定性的单次释放。

## 4. 明确不克隆的场景（避免性能退化与泄漏）

1. **临时表达式右值**：`g.title = std.string.create(...)` / `g.title = a + b`。
   临时载荷当前仅由字段持有，浅赋值恰好单次释放；克隆反而会让临时载荷
   无人回收。
2. **值语义 struct（栈上复合字面量）的字段**：不参与 deepfree，字段与源共享
   载荷恰为单次释放。
3. **String 局部变量之间**：`String a = b` 由别名组（`GetVarAliasGroup`）
   去重回收，维持既有机制。
4. **return String 局部变量**：return 路径已将其排除出回收（`returnVarName`），
   载荷唯一所有者即调用方持有的返回值。

## 5. 已知边界

- 嵌套成员写入 `a.b.c = s`（`a.b` 为指针字段）与数组元素字段写入
  `arr[i].field = s` 不在克隆范围内，保持既有浅语义；这两类目标当前也
  不参与聚合深释放（POD 指针字段浅释放口径），故无双重释放风险。
- SOR 模式（`--sor`）下 String 变量声明若走 `GenerateSmartVarAlloc` 路由，
  初始化式克隆同样生效（该路由在生成 initValue 前已由声明路径改写）；
  语料双模式通过。
- 释放类调用（如 `std.memory.string_free(s)`）与克隆边界的交互沿用
  「用户显式释放优先」既有规则，未做改动。

## 6. 验证

- Go 定向单测：`internal/codegen/ownership_clone_test.go`（构造器克隆、
  直接写入克隆、临时右值保持浅赋值、读入克隆、return 克隆、循环释放旧载荷）。
- 语言语料：`test/string_field_ownership.kl`（四路径 + SSO + 循环收敛 +
  克隆后源变量独立可用），default 与 `--sor` 双模式。
- 全量回归：`python scripts/run_tests.py --quick` 138/138（双模式）；
  `go test ./...` 全部通过。
- 内存验证：全部复现程序与语料在 valgrind 下
  `ERROR SUMMARY: 0 errors`、`in use at exit: 0 bytes`。

## 7. Bug2：`string_create` 的 Move/Copy 语义与 `std.string.borrow` 借用视图

外部缓冲区（如 `std.fs.fs_read_file` 返回的 `char*`）转 `String` 有两条路径，
语义在运行时与编译器两侧均已显式化：

| API | 语义 | 载荷所有权 | 编译器行为 |
|-----|------|-----------|-----------|
| `std.string.create(src)` | 复制（Copy） | String 独占（SSO 或新 KMM 缓冲区） | 创建后对源缓冲区按 origin 正常回收（KMM → `kmm_v4_survivor_free(data)`；extern → 按约定跳过）——copy 后 free 无悬垂，是正确行为 |
| `std.string.borrow(src)`（本轮新增） | 借用（零拷贝视图） | 载荷归**源缓冲区**所有 | 借用视图变量跳过结构性回收（early-free / 作用域出口 `string_survivor_free`）；跨函数返回自动 `string_copy` 克隆；写入聚合字段走 clone-on-write |

`borrow` 的实现是 `string_wrap`（`std/string/string.h`）的语言级暴露
（C 符号 `string_borrow`，`stdlib.json` 登记）：≤15 字节拷入 SSO（与 create
一致），长串 `ptr` 直接别名源缓冲区。契约：**视图生命周期不得超过源缓冲区**。

设计取舍：没有引入 Rust 式 `From`/`Into` trait 机制——`String` 是值类型结构体，
浅拷贝即隐式借用，本轮已用 clone-on-write 把「聚合字段」这一最大的共享源堵住；
对剩余的显式跨界场景，`create`（复制、独占）与 `borrow`（零拷贝、豁免回收）
两个入口即可把所有权表达清楚，且编译器对借用视图做的是**确定性豁免**
（结构化回收跳过 + 返回克隆），不依赖用户自律。

回归：`internal/codegen/ownership_clone_test.go`（复制语义 + 源回收安全、
借用视图豁免结构性回收、借用视图返回克隆）与
`test/string_ownership_semantics.kl`（std.fs 端到端：create/borrow 内容一致、
视图返回克隆）。

## 8. Bug1：循环内纯字面量长字符串的零分配优化（静态常量别名）

高频刷新（60 FPS）程序的渲染循环里，每轮 `String row =
std.string.create("……")` 都是一次 KMM 分配 + 全量 memcpy + 出口释放。
当循环体内声明的 String 局部变量满足以下全部条件时，编译器把载荷编译为
`static const char __kaula_static_str_N[]` 并用 `string_wrap` 直接别名：

1. 初始值是**纯字面量表达式**：字符串字面量、括号包装、字面量拼接链
   （编译期折叠），或包在 `std.string.create(...)` / `std.string.borrow(...)`
   里的上述形态；
2. 折叠后总长 > SSO 容量（15 字节——以内本来零分配，走既有 SSO 路径）；
3. **变异扫描通过**：对整个函数体（含嵌套块/lambda）做反射扫描，
   无对该变量的重赋值（`=` 与全部复合赋值）、无
   `set_char_at` / `string_set_char_at`（两种调用形态）、无取地址。
   任一命中即保守回退 `string_create`——静态常量不可被改写。

收益（30 万轮压测，同一字面量）：别名路径 ~2ms vs 旧路径 ~8ms，
逐轮零堆分配、零拷贝，数据收敛一致。

安全性：静态别名复用借用视图防护（`MarkBorrowedString`）——结构性回收
跳过；即便逃逸，free 是安全 no-op；跨函数返回自动克隆；写入聚合字段走
clone-on-write。唯一语义差异是「不可变异」，由扫描强制。

已知边界：优化在默认模式的显式 String 声明路径生效；`--sor` 模式 String
声明走 SOR 智能分配路由、auto 推导声明同此，均维持 `string_create` 路径
（保守跳过）。回归：`internal/codegen/ownership_clone_test.go` 三项单测 +
`test/loop_string_literal.kl`（内容/拼接折叠/SSO/变异回退/重赋值，双模式）。
