# 函数

Kaula 使用 `fn` 关键字定义函数，采用类似 Go 的语法风格。

## 函数定义

**无返回值函数：**

```kaula
import std.io

fn greet(string name) {
    std.io.println("Hello, ", name)
}

fn main() {
    greet("Kaula")
}
```

**有返回值函数：**

```kaula
import std.io

fn add(i64 a, i64 b) i64 {
    return a + b
}

fn main() {
    std.io.println("2 + 3 = ", add(2, 3))
}
```

返回类型写在参数列表之后。

## 参数

函数参数使用 `type name` 的格式声明：

```kaula
import std.io

fn calculate(i64 x, i64 y, string label) i64 {
    std.io.println(label)
    return x + y
}

fn main() {
    calculate(10, 20, "sum = ")
}
```

## 多返回值

> Kaula 目前暂不支持多返回值，可以通过结构体或指针参数实现。
> 其余语言边界（class/数组捕获、嵌套函数逃逸等）汇总见
> [已知限制清单 · §1](../known-limitations.md)。

## 递归

Kaula 支持递归函数调用：

```kaula
import std.io

fn factorial(i64 n) i64 {
    if (n <= 1) {
        return 1
    }
    return n * factorial(n - 1)
}

fn main() {
    std.io.println("5! = ", factorial(5))
}
```

## 嵌套函数与闭包捕获

Kaula 允许在函数体内定义嵌套函数（`fn`），嵌套函数可以**读写**外层函数的局部变量。
对外层变量的引用会自动按引用（指针）传递：嵌套函数被提升为文件级函数，编译器
为其追加隐式捕获参数 `_cap_N`，并在调用点自动传入外层变量的地址。

```kaula
import std.io

fn counter() {
    i64 count = 0
    fn increment() i64 {
        count = count + 1    # 读+写外层局部变量（自动捕获）
        return count
    }
    std.io.println("count = ", increment())   # count = 1
    std.io.println("count = ", increment())   # count = 2
}

fn main() {
    counter()
}
```

### nonlocal 声明

`nonlocal` 用于显式声明嵌套函数绑定外层函数作用域中的同名变量（与 Python 的 `nonlocal` 类似），
便于阅读与静态校验，不影响捕获行为：

```kaula
import std.io

fn outer() {
    i64 x = 10
    fn inner() {
        nonlocal i64 x       # 显式声明绑定外层 x
        x = x + 1
    }
    inner()
    std.io.println("x = ", x)
}

fn main() {
    outer()
}
```

`nonlocal` 的编译期校验规则：

- 同名变量必须先存在**外层函数作用域**中（本作用域内已声明同名变量 → 错误）；
- 仅存在于全局作用域时无需 `nonlocal`（直接读写即可），写成 `nonlocal` 报错；
- 声明的类型必须与外层变量一致（未写类型时自动取外层类型）。

### 支持范围与限制

| 场景 | 支持 |
|---|---|
| 嵌套函数读写外层局部变量 | ✅ 支持（按引用捕获） |
| 深层嵌套（内层捕获外层函数的捕获） | ✅ 支持（指针转发） |
| 在 `if`/`while` 等块内定义嵌套函数 | ✅ 支持 |
| 嵌套函数作为参数传递**给**嵌套函数 | ✅ 支持 |
| lambda 捕获标量 / `String` / 闭包 | ✅ 支持（按值捕获） |
| lambda 捕获 class / 结构体 / 数组 | ❌ 不支持（编译报错），请作为显式参数传入 |
| lambda 作为返回值 / 存入数组（闭包逃逸） | ✅ 支持（环境堆分配，生命周期到进程结束） |
| 嵌套函数捕获逃逸 | ❌ 不支持（按引用捕获，仅限声明作用域） |

> 嵌套函数按引用捕获（`&var`），与 Kotlin/C++ 的引用捕获语义一致，所以只能在
> 声明它的外层函数作用域内被调用；需要跨作用域携带环境时请改用下面的 lambda。

## Lambda 与 closure 类型

lambda 用 `fn(参数: 类型) 返回类型 { ... }` 表达式定义，类型是 `closure<参数..., 返回>`：

```kaula
import std.io

fn apply(closure<i64, i64, i64> f, i64 a, i64 b) i64 {
    return f(a, b)
}

fn main() {
    auto mul = fn(x: i64, y: i64) i64 { return x * y }
    std.io.println(apply(mul, 6, 7))     # 42

    i64 base = 10
    auto addBase = fn(x: i64) i64 { return base + x }   # 捕获标量
    std.io.println(addBase(5))           # 15
}
```

- 捕获按**值**拷贝（标量 / `String` / 闭包），因此可以安全返回、存入数组；
- `closure<i64,i64,i64>` 与 `closure<i64, i64, i64>` 视为同一类型（空格不敏感）；
- 不能捕获 class/结构体/数组，需要时把它们作为显式参数传入；
- 返回闭包：

```kaula
fn makeAdder(i64 base) closure<i64, i64> {
    return fn(x: i64) i64 { return base + x }
}
```

> 说明：`return match(...) { ... }` 暂不支持（match 表达式内部按语句降低），
> 请先声明临时变量再 return；赋值形式 `auto x = match(...) { ... }` 可用。

## 完整示例

参见 [examples/functions.kl](examples/functions.kl)。
