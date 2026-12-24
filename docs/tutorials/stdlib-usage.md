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

#### `create` 与 `borrow`：复制语义与借用语义（Move/Copy 显式化）

从 C 缓冲区（`char*`）构造 `String` 有两个入口，语义不同：

| 函数 | 语义 | 载荷 | 典型用途 |
|---|---|---|---|
| `std.string.create(src)` | **复制**（Copy） | 拷入 SSO（≤15 字节）或新 KMM 缓冲区，String 独占载荷 | 常规入口；之后释放 `src` 完全安全 |
| `std.string.borrow(src)` | **借用**（零拷贝视图） | 长串直接别名 `src`，不分配、不复制；短串仍拷入 SSO | 「读完即弃」的只读场景，避免一次全量拷贝 |

```kaula
import std.io
import std.string
import std.fs

fn main() {
    String path = std.string.create("/tmp/data.txt")
    u64 size = 0
    char* data = std.fs.fs_read_file(path, &size)

    # 复制语义：text 独占自己的载荷，data 之后被回收是安全的（无悬垂）
    String text = std.string.create(data)

    # 借用语义：view 直接别名 data（零拷贝）。
    # 契约：view 的生命周期不得超过 data；编译器对借用视图变量
    # 跳过结构性回收，载荷由 data 的所有者按原计划释放。
    String view = std.string.borrow(data)

    std.io.println(text, " ", view)
}
```

借用规则（编译器强制）：

- 借用视图变量**不参与**结构性回收（early-free / 作用域出口的
  `string_survivor_free`）——源缓冲区落在 survivor 段时提前释放别名指针
  等于 double free，编译器直接跳过；
- 借用视图**跨函数返回**会被编译器自动克隆（`string_copy`），返回值独占
  载荷，调用方的回收不会触碰源缓冲区；
- 借用视图赋给聚合字段走 clone-on-write（见 `docs/string-ownership.md`），
  字段独占克隆出的载荷。

> `create` 是默认选择；只有热点路径上「确定视图不越过源缓冲区生命周期」时
> 才用 `borrow`。两者内容一致，只是所有权与拷贝开销不同。

### std.math — 数学函数

`sin`、`cos`、`sqrt`、`pow`、`abs` 等标准数学函数。

## 模块查找机制

Kaula 的 `import` 语句按以下顺序查找模块：

1. **标准库**：`compiler/stdlib.json` 中注册的 67 个模块（62 个 `std.*` + 5 个 `freestanding.*`）
2. **本地文件**：相对路径的 `.kl` 文件（`pub` 函数可见）
3. **第三方库**：`pkglib/` 目录下的扩展库

## 完整示例

参见 [examples/hello.kl](examples/hello.kl) 和 [examples/variables.kl](examples/variables.kl)。

### std.serialize — 二进制序列化（Tagged Binary Format）

`Serializer` 写 / `Deserializer` 读，载荷为带类型标签的二进制流
（nil=0xc0、tag=0xc1 等标记，见 `std/serialize/serialize.c` 头注释）。
签名共 45 个（`compiler/stdlib.json` `std.serialize`），覆盖标量、字符串、
二进制、数组、map、tag 与文件 IO。

```kaula
import std.io
import std.string
import std.serialize

fn main() {
    Serializer* s = std.serialize.serializer_create()
    std.serialize.serializer_write_i64(s, 42)
    std.serialize.serializer_write_string(s, "kaula")
    std.serialize.serializer_begin_map(s, 1)
    std.serialize.serializer_write_key(s, "pi")
    std.serialize.serializer_write_f64(s, 3.14)

    u64 len = 0
    u8* buf = std.serialize.serializer_get_buffer(s, &len)
    bool ok = std.serialize.serializer_to_file(s, "/tmp/data.bin")
    std.serialize.serializer_destroy(s)

    Deserializer* d = std.serialize.deserializer_create(buf, len)
    i64 v = std.serialize.deserializer_read_i64(d)
    String text = std.serialize.deserializer_read_string(d)   # 独立载荷，作用域回收
    std.serialize.deserializer_destroy(d)
    std.io.println(v, " ", text, " saved=", ok)
}
```

要点：

- **读出顺序必须与写入顺序严格一致**（流式格式，无字段名索引；map 用
  `deserializer_read_key` 读键、紧随其后的 read_* 读值）；
- `deserializer_read_string` / `read_key` / `read_tag` 返回的 `String`
  拥有独立载荷，作用域出口自动回收；
- `deserializer_is_null` / `peek_type` 是 **peek（不消费游标）**；
  `deserializer_at_end` 判断游标是否到末尾；
- 未知级别/类型回退：`deserializer_peek_type` 对未知 tag 返回
  `SER_NULL`（序数 0），`SerializeType` 各枚举序数见 `serialize.h`。

### std.logging — 日志

19 个函数（`compiler/stdlib.json` `std.logging`）。API 为**定长签名**
（Kaula 无法调用 C varargs，见 known-limitations §1），消息由调用方用
`std.string` 拼接。

```kaula
import std.logging
import std.string

fn main() {
    Logger* logger = std.logging.logger_create()
    std.logging.logger_set_level(logger, 1)               # 0=DEBUG 1=INFO 2=WARN 3=ERROR 4=FATAL
    std.logging.logger_set_file(logger, "/tmp/app.log")   # 打开文件并启用文件输出
    std.logging.logger_enable_color(logger, true)         # console ANSI 配色

    std.logging.logger_info(logger, "net", "server started")
    std.logging.logger_warn(logger, "net", std.string.concat(std.string.create("retry "), std.string.create("x3")))
    std.logging.logger_log_at(logger, 3, "net", "main.kl", 42, "connection refused")

    std.logging.logger_destroy(logger)

    # 全局 logger：log_init 幂等；log_shutdown 销毁并置空
    std.logging.log_init()
    std.logging.logger_info(std.logging.log_global_logger(), "app", "hello")
    std.logging.log_shutdown()
}
```

要点：

- 级别过滤：低于 `min_level` 的记录直接丢弃（`logger_debug` 在默认 INFO
  级下不输出）；
- 输出行格式：`[时间] [级别] [模块] 消息 (file:line)`；级别列宽 5 对齐；
- `logger_set_file` 打开文件并把 `file_output` 置位；`log_level_to_string`
  返回静态字符串（零拷贝视图）；
- **单写者假设**（与 `std.task` 的队列同级约束）：多线程请各自持有独立
  Logger；分配走 KMM，`logger_destroy` 归还（TLAB 载荷随作用域回收）。

### std.args — 命令行参数

入口自动捕获 `argc`/`argv`，无需手写形参。`std.args` 提供 3 个函数：

| 函数 | 说明 |
|------|------|
| `std.args.kaula_args_count()` | 参数总数（含 `argv[0]`） |
| `std.args.kaula_args_get(index)` | 取第 `index` 个参数（`0` 为程序名），越界返回空串 |
| `std.args.kaula_args_get_i64(index, fallback)` | 严格十进制解析为 `i64`，无效时返回 `fallback` |

```kaula
import std.io
import std.args

fn main() {
    i64 n = std.args.kaula_args_get_i64(1, 10)
    std.io.println("N = ", n)
}
```

详见[命令行参数 (std.args)](command-line-args.md)。
