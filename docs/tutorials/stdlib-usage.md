# 标准库使用

Kaula 标准库通过 `import` 语句导入，按模块组织。

## 导入模块

```kaula
import std.io        # 输入输出
import std.string    # 字符串操作
import std.math      # 数学函数
import std.system    # 系统调用
```

简写形式（省略 `std.` 前缀）：

```kaula
import io
import string
```

## 常用模块

### std.io — 输入输出

| 函数 | 说明 |
|------|------|
| `println(...)` | 打印并换行 |
| `print(...)` | 打印不换行 |
| `read_line()` | 读取一行输入 |
| `read_int()` | 读取整数 |
| `read_float()` | 读取浮点数 |
| `read_key()` | 非阻塞读取单个按键字节（TUI/游戏循环；无输入返回 0） |

`read_key()` 绕过 stdio 缓冲，直接 `read(2)` 单字节；POSIX 下临时置
`O_NONBLOCK`，Windows 下走 `_kbhit/_getch`，因此**永远不会阻塞**。它不会与
`read_line()` / `scanf` 混用（两者缓冲不共享）。终端 TUI 建议由启动器置于
raw 模式（`kaulac arcade` 已内置该处理）：

```kaula
import std.io
import std.time

fn main() {
    for frame in range(100) {
        i32 k = std.io.read_key()
        if (k == 113) {          # 'q'
            std.io.println("bye")
            return
        }
        if (k != 0) {
            std.io.println("key=", k)
        }
        std.time.time_sleep(50)  # 20 FPS
    }
}
```

### std.string — 字符串操作

```kaula
import std.io
import std.string

fn main() {
    string s = std.string.create("hello")
    i64 n = std.string.length(s)
    std.io.println("len = ", n)   # len = 5
    # Kaula 自动内存管理：无需手动 free，作用域结束自动回收
}
```

#### 方法形式与链式调用（`s.trim().to_upper()`）

`string` / `String` 可以直接用方法：编译器把 `s.<name>(...)` 改写成
`string_<name>(s, ...)`，因此 `std.string` 里第一个参数是 `String` 的函数
都可以当方法用，返回 `String` 的还可以继续链式调用：

```kaula
import std.io
import std.string

fn main() {
    String s = std.string.create("  Kaula  ")
    String up = s.trim().to_upper()          # 链式：trim → to_upper
    String head = up.substring(0, 2)         # KA
    i64 n = s.trim().length()                # 5（链式取长度）
    std.io.println(up, " ", head, " ", n)
}
```

等价关系：

| 方法写法 | 实际生成 |
|---|---|
| `s.length()` | `string_length(s)` |
| `s.substring(a, b)` | `string_substring(s, (size_t)a, (size_t)b)` |
| `s.trim()` | `string_trim(s)` |
| `s.trim().to_upper()` | `string_to_upper(string_trim(s))` |

> `std.string.to_upper(s).length()` 这种「模块调用后再接方法」的写法不支持
> （会被解析成链式 std 名 `string_to_upper_length`）；先赋值给 `String` 再链式调用。

> 注意 `s[a:b]` 这种切片写法**还没有**。数组也没有：`xs.length` 不成立，
> 需要显式把长度作为参数传入。`extract` 同样不能用于字符串——它是 SOR 的
> 容器元素所有权提取原语，对 `String` 会报语义错误。

### std.math — 数学函数

`sin`、`cos`、`sqrt`、`pow`、`abs` 等标准数学函数。

## 模块查找机制

Kaula 的 `import` 语句按以下顺序查找模块：

1. **标准库**：`compiler/stdlib.json` 中注册的 67 个模块（62 个 `std.*` + 5 个 `freestanding.*`）
2. **本地文件**：相对路径的 `.kl` 文件（`pub` 函数可见）
3. **第三方库**：`pkglib/` 目录下的扩展库

## 完整示例

参见 [examples/hello.kl](examples/hello.kl) 和 [examples/variables.kl](examples/variables.kl)。
