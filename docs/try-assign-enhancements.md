# `:=` 错误传播增强（L1–L4）

`:=` 负责「怎么传」：右侧必须是含 `Ok`/`Err` 的 Result enum，`Err` 时自动
`return` 当前函数，`Ok` 时解包赋值。本增强补齐「必须传」与进阶能力。

## L1：错误值 must_use 检测

- 语义分析跟踪所有**非 `:=` 绑定**的 Result 值（显式类型声明、auto 声明、
  普通 `=` 赋值）。
- 「消费」判定复用语义分析的符号引用信息：被 `match`、`result_is_ok` /
  `result_unwrap_*`、`x := result` 或显式 `return` 引用过即视为已消费。
- 未消费的 Result 值产生 `result_must_use` 警告；裸调用丢弃 Result
  （`might_fail(x);`）同样告警。
- 声明带 `#[unused]` 注解可显式豁免。
- 编译选项 `--Werror` 会把所有警告（含 `result_must_use`）提升为错误。

示例：

```kaula
fn f() -> Result {
    Result r = might_fail(true)   # result_must_use：错误值从未处理
    return Result.Ok(0)
}
```

## L2：`:=` 与 `=` 两档语义

- `x := f()`：传播档，天然消费错误，不进入 must_use 跟踪，是推荐写法。
- `x = f()` / `Result x = f()` / `auto x = f()`：就地接住档，必须显式处理；
  否则与 L1 一样告警。

两档各司其职：需要就地重试、降级、记录日志时用 `=` 并显式处理；
希望错误向上冒泡时用 `:=`。

## L3：`?wrap` 错误上下文包装

```kaula
v := fallible() ?wrap("读取配置失败")
```

- 传播前给 `Err` 包一层上下文，复用 `std.error.error_wrap` 错误链：
  顶层错误 message 为上下文，`cause` 指向下层错误。
- 要求 Result 的 `Err` 载荷为 `Error*`，否则报 `try_wrap_requires_error`。
- 需要 `import std.error`（生成 C 中 `error_wrap` 声明来自该模块头文件）。
- 生成的 C 会重建同类型 Result 的 Err 变体后 `return`，不是只返回 `Error*`。

运行时错误链示例：

```
Error: Unknown error (code: 0)
Message: outer context
  caused by:
Error: Runtime error (code: 101)
Message: inner failure
```

## L4：多错误类型归一（From 语义）

右侧 Result 的错误类型不必与当前函数返回的错误类型完全相同：

```kaula
enum R1 { Ok(i64), Err(i64) }
enum R2 { Ok(i64), Err(i32) }

fn from_i64(e: i64) -> i32 { ... }   // From 约定：from_<源错误类型>

fn high() -> R2 {
    v := low()      // low() 返回 R1，自动把 Err(i64) 归一为 Err(i32)
    return R2.Ok(v)
}
```

规则：

1. 两个 Result 的 **Ok 载荷必须一致**（否则 `try_assign_ok_mismatch`）。
2. Err 载荷相同则直接传播；不同时查找 `fn from_<SrcErr>(e: SrcErr) -> DstErr`。
3. 找不到转换函数报 `try_assign_no_from`，并给出应定义的函数签名。
4. 类型名中的非字母数字字符（如 `FileError*` 的 `*`）在函数名中替换为 `_`：
   `from_FileError_` 对应 `FileError*` 载荷。
5. 转换函数只在 Err 分支调用；Ok 分支继续按原载荷解包。

完整可运行语料：`test/try_assign_wrap.kl`（L3）、`test/try_assign_convert.kl`（L4）。
