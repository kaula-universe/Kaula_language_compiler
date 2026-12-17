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
