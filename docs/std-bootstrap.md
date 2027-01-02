# 标准库自举（纯 Kaula 算法模块）

> 分支：`bootstrap/std-pure-algo`。首批自举模块：**std.bitset**、**std.random**、
> **std.hash / std.hash.ext**（不含 string / container / math，也不含 encoding /
> compress / archive 等仍依赖大量 C 宏与平台细节的模块）。

## 1. 是什么

`std/` 原先全部是 C 实现。自举指把这些模块的**纯算法实现**改用 Kaula 重写，
与 C 版**逐字对齐 ABI**（同名符号、同布局结构体、同原型），使二者互为可直接
替换的实现：

| 模块 | C 原实现（参考） | Kaula 自举实现（唯一参与构建） | 公开函数 |
|---|---|---|---|
| std.bitset | `std/bitset/bitset.c` | `std/bitset/bitset.kl` | 25 |
| std.random | `std/random/random.c` | `std/random/random.kl` | 23 |
| std.hash / std.hash.ext | `std/hash/hash_ext.c` | `std/hash/hash.kl` | 21 |

> 三个模块的 `.c` 文件已**不再参与任何构建**（`libkaula_std.a` 与 kaulac 按需
> 编译的 std 对象都来自 `.kl`），仅作为 ABI/语义参考保留在仓库里。

## 2. ABI 契约（不能改的部分）

自举实现必须与原头文件**逐字对齐**，否则 C 侧调用方会读错内存：

- **符号名**：与头文件原型同名（`bitset_create`、`sha512_hex`、`random_seed` …）。
  Kaula 普通函数生成 C 时**不加 `K_` 前缀**，故符号天然一致。
- **值结构体布局**：`SHA1Digest` / `SHA384Digest` / `SHA512Digest` / `CRC64Digest`
  用 Kaula `struct` 声明，字段名与尺寸与 `hash_ext.h` 一致（`[20]u8` / `[48]u8`
  / `[64]u8` / `u64`），按值返回。
- **不透明句柄**：`Bitset` / `RandomGenerator` / `HashSHA1Context` /
  `HashSHA512Context` 是 `struct X*` 前置声明句柄。Kaula 侧同样只声明
  `struct X { ... }` 并用 `X*` 传参，调用方看不到布局（头文件也不暴露）。
- **标量类型**：`size_t` 与 `int` / `const void*` 必须经 `adopt` 套用类型精确绑定
  （`type Size = adopt size_t`、`type CInt = adopt int`、`type CConstVoid = adopt const void*`）。
  直接写 `u64` / `i64` 会在原型层面产生类型冲突（`size_t` 与 `uint64_t` 是不同 C 类型）。
- **固定尺寸数组参数**（如 `u8 out[64]`）与 `u8 buf[64]` 结构体字段：字段用
  `[64]u8`（前缀风格）；作实参时取首元素地址 `&arr[0]`（Kaula 数组退化规则）。

## 3. 相比原 C 版修掉的缺陷（均有语料守护）

### std.bitset（`test/std_bootstrap_bitset.kl`，44 项断言）

1. `bitset_shift_left` 在 `words_shift == 0`（`n < 64`）时 `size_t` 下标回绕越界写
   （C 版 `for (i = wc - 1; i >= ws; i--)` 在 `i == 0` 后回绕继续循环体）。
2. `bitset_shift_right` 在 `words_shift > word_count` 时 `wc - ws` 回绕成超大循环。
3. `size == 0`（`word_count == 0`）时 `all` / `not` / `shift` 等原为 UB；现为良定义
   （`all` 空位集 = 恒真，与 `std::bitset<0>` 一致）。
4. 建立「补齐位恒 0」不变式：`set_all(true)` 与移位收尾统一清补齐位，
   `count(100 位 set_all)` 由 128 修正为 100。
5. `and`/`or`/`xor` 对 `result` 容量小于输入做防御截断（原版直接越界写）。
6. 内存走幸存段 `kmm_v4_global_alloc` / `kmm_v4_global_free`：逃逸对象不再因作用域
   回卷而悬垂；`bitset_destroy` 真正归还内存（原 C 版 `kmm_v4_free` 为空操作）。

### std.random（`test/std_bootstrap_random.kl`，21 项断言）

1. `random_seed_from_time` 改用 `time_now_ns()` 高精度混合（原 C 版
   `time(NULL) ^ (clock() << 32)` 在同一秒内启动的短进程种子相撞）。
2. `random_generator_create` / `_destroy` 走幸存段分配，`_destroy` 清零状态并真正归还。
3. 算法不变（splitmix64 种子混合 + xorshift128+ 主生成器），`seed = 42` 首输出与
   Python 独立参考实现逐位一致（`12618900322348487378`）。

### std.hash / std.hash.ext（`test/std_bootstrap_hash.kl`，28 项断言）

1. `bytes_to_hex` 不再手工写 `String` 的 SSO 内部结构，统一经
   `std.string.string_create` 从缓冲构造（SSO 感知）。
2. 流式上下文走幸存段分配，`_destroy` 清零敏感状态并真正归还内存。
3. 算法（SHA-1 / SHA-384 / SHA-512 / CRC-64/XZ / HMAC-SHA512 / PBKDF2-HMAC-SHA512）
   与原实现逐位一致，由 FIPS 180-4 与 RFC 8018 向量守护。

## 4. 构建与验证

自举模块的每个函数都带两个属性：`#[no_kmm]`（不发射编译器插入的 KMM
作用域/自动回收——模块自己用 `kmm_v4_global_alloc` / `kmm_v4_global_free`
成套管理内存，与原 C 实现一致）与 `#[wrapping]`（整数算术按模 2^N 回绕，
不发射 debug 溢出/窄化截断护栏——哈希/CRC/PRNG 的算法语义）。

因此 **debug 与 `--release` 两种构建都能直接跑自举模块**：

```bash
# debug（默认）即可，无需 --release
build/bin/kaulac -no-cache test/std_bootstrap_bitset.kl && ./std_bootstrap_bitset
build/bin/kaulac -no-cache test/std_bootstrap_random.kl && ./std_bootstrap_random
build/bin/kaulac -no-cache test/std_bootstrap_hash.kl   && ./std_bootstrap_hash

# 全量语料（含这三份，default + sor 两种模式）
python3 scripts/run_tests.py --filter std_bootstrap
```

三份语料均以相对路径 `import "../std/<mod>/<mod>.kl"` 引入模块本身，所以它们同时
是**自举模块的端到端用例**与**跨文件 `pub` 调用链的回归**。

> `#[wrapping]` 为什么必要：Kaula 在 debug 模式给 `+ - *` 与窄类型赋值加了
> 运行期护栏（`kaula_add_i64` / `kaula_trunc_chk_u32` …），越界即 FATAL；而哈希
> 常数混合、CRC、splitmix64 的回绕是**算法本身语义**。C 版靠 C 的无符号回绕
> 免费获得，Kaula 侧显式声明。护栏属性只作用于被标记的函数，其它代码照旧受保护。

## 5. 自举途中修复的编译器缺陷

这三个模块不是「写写看」就能落地的——过程中挖出并按零容忍原则原地修掉了一批
前端缺陷，均已带单元测试与语料：

| # | 缺陷 | 修复位置 | 回归 |
|---|---|---|---|
| 1 | 全局定长数组的数组字面量初始化器被静默丢弃为 `{0}`（`u64 K[4] = [..]` 编译通过却全零） | `codegen`（顶层 `VariableDeclaration` 分支 + `inferArrayTypeElem`） | `codegen/global_array_init_test.go`、`test/global_array_init.kl` |
| 2 | 含 `adopt` 别名值参数的 `pub` 函数缺失跨 TU 原型（C99 下报 call to undeclared function） | `codegen`（`isUserDefinedType`） | `codegen/tu_header_adopt_proto_test.go` |
| 3 | `parseTypeStringImpl` 把下一条语句吞进类型串（`type CI = adopt int` 后的 `const W = 64` 整条消失；`extern fn` 后的 `const` 同理） | `parser`（`const` 只允许作类型串首限定符；基础类型后仅接受 C 多词类型延续词） | `parser/type_string_statement_swallow_test.go` |
| 4 | 跨文件零参 `pub` 函数返回类型推断为空 → 条件位置误报 `condition_type` | `sema`（`SetLocalImportReturnTypes` 注入 + `inferExpressionType` 回查） | `test/std_bootstrap_random.kl` |
| 5 | 返回本文件 struct **值** 的函数不出前置原型 → 先调用后定义报 C 错误 | `codegen`（`isUserDefinedType`，跨文件类型仍保守跳过） | `codegen/struct_value_proto_test.go` |

## 6. 构建系统接入：一套实现

「只有一套实现」有两层，均已接通——**C 文件不再参与构建**，只作为 ABI/语义参考保留：

### 6.1 kaulac 按需编译的 std 模块对象

用户程序 `import std.bitset` 时，kaulac 原本把 `std/bitset/bitset.c` 现场编译成
`cache/std-objects/<目标指纹>/bitset_bitset.o`。现在模块目录存在
`<dir>.kl`（`std/bitset/bitset.kl`）时改走自举路径
（`cmd/kaulac/std_bootstrap.go`）：

1. `stdBootstrapKLPath(moduleDir)` 只认「目录名同名 `.kl`」，普通模块目录不受影响；
2. `compileStdBootstrapModuleToC(kl, stdlibConfig, cfg)`：parse（跳过 main 检查）
   → sema（`SetLibraryMode(true)`）→ 与主流程同源的 AST 优化
   （`opt.OptimizeProgram`）→ codegen（`TUMode = "definition"`，**不生成 main**）；
3. 生成的 C 落到 `cache/std-objects/.../<module>_<dir>.o.klgen.c`
   （仅内容变化时重写，避免 mtime 抖动引发无意义重编），随后用与普通 std 模块
   `.c` 完全相同的 clang 命令编译成 `.o`；
4. 缓存判据（`moduleSource.stampSrc`）= `.kl` 的内容摘要 + 编译指令指纹
   （不是生成出来的 C——否则改 `.kl` 反而不会触发重建）。

由此用户程序真正执行 Kaula 自举实现。可用行为差异验证：100 位 bitset
`set_all(true)` 后 `count` 为 100（自举版），旧 C 版会给 128。

### 6.2 静态库 `libkaula_std.a`

`toolkit_build.py` 的 `build_std_lib()`：

1. 扫描 `std/<mod>/<name>.kl`，与同目录 `name.c` / `name_*.c` 配对
   （`hash.kl` ↔ `hash_ext.c` 这类实现文件名带后缀的模块靠通配配对）；
2. 对每个模块生成一个**空 main 驱动**（`build/std_bootstrap/drivers/bootstrap_*.kl`），
   以 `--release -no-cache` 调 kaulac；
3. kaulac 多 TU 构建时通过 `KAULA_TU_EXPORT_DIR` 环境变量把各 TU 的 C 源导出到
   `build/std_bootstrap/tu/`，脚本按「TU 文件名 = 净化 basename + 绝对路径 sha256
   前 4 字节」精确取回模块自己的 `*.tu.c`，落盘为
   `build/std_bootstrap/gen_<dir>_<name>.c`；
4. 把该 C 编进 `libkaula_std.a`，并把被取代的 `std/<mod>/<name>.c` 从源列表剔除
   （`ar t build/lib/libkaula_std.a | grep bitset` 只剩
   `build_std_bootstrap_gen_bitset_bitset.c.o`）。

健壮性约定：
- 找不到 `kaulac` 可执行文件时打印提示并**沿用 C 实现**（全新克隆还没构建编译器
  的 `--target all` 流程不会被卡死，行为与接入前完全一致）；
- `kaulac` 存在但生成失败（未导出 TU C / 超时 / 编译报错）时 **std 构建整体失败**，
  不静默混用两套实现。

### 6.3 其它待办

- **encoding / compress / archive / regex 等模块**：仍以 C 实现为主，多数依赖
  可变参数、位域或大量平台宏，需要分别评估后再决定是否自举。

## 7. 新增自举模块的检查清单

1. 先读原 `.c`，逐函数确认「边界语义」——C 版的未定义行为（回绕下标、0 尺寸、
   `realloc` 失败路径）在 Kaula 版必须变成良定义，并在注释里写清楚。
2. 用 `adopt` 套用类型把 `size_t` / `int` / `const void*` 精确绑定到原型。
3. 找指针算术：Kaula **不支持 `p + n`**，一律改成 `p[off + k]` 加偏移参数。
4. 逃逸出函数作用域的对象必须用 `kmm_v4_global_alloc` / `kmm_v4_global_free`
   （作用域分配的 bump 区会在 `return` 时整体回卷）。
5. 函数标注 `#[no_kmm]`（显式内存管理，不要编译器插 KMM 作用域）与
   `#[wrapping]`（回绕算术，debug 可运行）；两者缺一都会在 debug / 独立生成时报错。
6. 写一份 `test/std_bootstrap_<mod>.kl`：标准向量（可离线用 Python 参考实现生成）、
   边界（0 尺寸 / null / 越界）、收敛或确定性断言，debug/release 双跑。
7. 完成后在 `scripts/run_tests.py` 的语料里应直接通过（不需任何特例）。
8. 补文档（本节所在文件）与 CHANGELOG；提交前 `go test ./...` 必须全绿。
