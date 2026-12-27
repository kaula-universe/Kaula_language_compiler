# 命令行参数（std.args）

Kaula 程序入口 `fn main()` 不需要（也不能）手写 `argc`/`argv` 形参：编译器生成的 C `main(int argc, char** argv)` 会在入口处调用 `kaula_args_init(argc, argv)`，把参数快照保存给 `std.args`。

## 快速上手

```kaula
import std.io
import std.args

fn main() {
    i64 count = std.args.kaula_args_count()
    std.io.println("参数个数（含程序名）=", count)

    i64 i = 0
    while i < count {
        std.io.println("argv[", i, "] = ", std.args.kaula_args_get(as<i32>(i)))
        i = i + 1
    }

    # 取第一个用户参数，缺省或非法时用 100 兜底
    i64 n = std.args.kaula_args_get_i64(1, 100)
    std.io.println("N = ", n)
}
```

编译运行：

```bash
kaulac app.kl
./app 42 hello
```

输出：

```
参数个数（含程序名）= 3
argv[ 0 ] = ./app
argv[ 1 ] = 42
argv[ 2 ] = hello
N = 42
```

## API

| 函数 | 签名 | 说明 |
|------|------|------|
| `std.args.kaula_args_count()` | `() -> i64` | 参数总数（含 `argv[0]`）；未初始化时为 `0` |
| `std.args.kaula_args_get(index)` | `(i32) -> string` | 取第 `index` 个参数（拷贝为独立 String）；越界或空指针返回空串 |
| `std.args.kaula_args_get_i64(index, fallback)` | `(i32, i64) -> i64` | 按严格十进制解析为 `i64`；无效时返回 `fallback` |

### 索引与边界

- 索引与 C 的 `argv` 一致：`0` 是程序名，`1..count-1` 是用户参数
- `index < 0` 或 `index >= count` 一律安全返回空串 / `fallback`，不越界、不 panic
- `kaula_args_get()` 返回**拷贝**，由 KMM 作用域管理生命周期；不会别名 `argv` 指向的进程内存
- 空参数（`""`）与不存在的参数是两回事：`kaula_args_get()` 都返回空串，但 `kaula_args_count()` 能区分；`kaula_args_get_i64()` 两者都走 `fallback`

### 数值解析口径

`kaula_args_get_i64()` 是严格十进制解析，以下输入全部返回 `fallback`：

- 空串、纯空白、前导/尾随空白（`" 12"`、`"12 "`）
- 纯符号（`+`、`-`）、非数字（`abc`、`0x10`）、尾随字符（`12x`）
- 超出 `i64` 范围（`9223372036854775808`、`-9223372036854775809`）

合法范围：`-9223372036854775808` ~ `9223372036854775807`，允许前导 `+`/`-`、`-0`/`+0`。

### 与 `#[command]` / `std.cli` 的关系

- `#[command]` 属性生成的是 `--flag value` 风格解析器，适合带命名选项的命令行工具，见[属性注解与编译期反射](attributes-and-compiletime.md)
- `std.cli` 提供完整的子命令与 flag 解析，其 `cli_parse(app, argc, argv)` 的 `argc`/`argv` 可配合 `std.args` 使用（后续版本将提供直接读取快照的便捷入口）
- 只取位置参数（如跑基准测试传入 `N`）时直接用 `std.args` 最省事

### 特殊模式

- 裸机（`--freestanding`）与 `--boot user` 不链接标准库，入口仍是 `kaula_main(void)`，不生成参数捕获
- `kaulac unittest` 的测试 runner 自带 `int main(int argc, char* argv[])`，同样会初始化参数快照，`#[test]` 函数内可直接调用 `std.args`

## 回归测试

```bash
python3 test/stdlib_args_test.py
```

覆盖无参数、空串、SSO 临界（15/16 字节）、4096 字节长参数、负索引/越界、数值上下界与非法输入、500 参数压测。
