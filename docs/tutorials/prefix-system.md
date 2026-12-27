# 前缀系统

Prefix 是 Kaula 独有的声明式代码复用机制，类似带参数的代码模板，在编译期展开。

## 定义前缀

使用 `prefix` 关键字定义模板，`$` 前缀引用参数：

```kaula
import std.io
prefix Logger {
    $message
    $level
    auto log = $level + ": " + $message
    std.io.println(log)
}

prefix Validate {
    $value
    $min
    if $value < $min {
        std.io.println("validation failed")
    }
}
```

## 调用前缀

使用 `@PrefixName(params)` 语法：

```text
fn main() {
    i32 age = -1

    @Logger(message = "server started", level = "INFO")
    @Validate(value = age, min = 0)
}
// 说明：依赖本页首个代码块中的 Logger / Validate 前缀定义，
// 单独成文件运行请连同定义一起复制；完整版本见 examples/prefix.kl。
```

等价于手动展开：

```kaula
import std.io
fn main() {
    i32 age = -1
    # 展开 Logger
    auto log = "INFO" + ": " + "server started"
    std.io.println(log)
    # 展开 Validate
    if age < 0 {
        std.io.println("validation failed")
    }
}
```

## 实用场景

### 资源管理

```text
prefix with_lock {
    lock($lock)
    $body
    unlock($lock)
}

@with_lock(lock = my_mutex) {
    critical_section()
}
// 说明：lock/unlock/critical_section 均为示意符号；展示前缀模板的
// 参数声明（$lock）、调用体拼接点（$body）与参数替换形态。
```

### 日志包装

```kaula
import std.io
prefix trace {
    std.io.println("[TRACE] ", $msg)
}

@trace(msg = "entering function")
```

## 展开规则（精确语义）

前缀模板体里出现的 `$name` 分三类，展开器按下面的顺序判定：

| 形态 | 判定 | 展开行为 |
|------|------|----------|
| 裸 `$name`（独占一条语句） | 参数**声明** + 调用体拼接点 | 不生成代码；把 `@X(...) { body }` 的 body 拼在这里 |
| `$name = 默认值` | 带默认值的参数声明 | 不生成代码；调用方未传该参数时用默认值绑定 |
| 表达式里的 `$name` | 参数**引用** | 替换为调用方实参（或默认值）生成的 C 表达式 |

调用体的落点规则：第一个**未被绑定的裸 `$param`** 才是拼接点；若模板体里没有这样的
占位符，调用体整体追加在模板体之后。整个展开结果包在一个块作用域里，因此同名变量
多次展开不会重定义。

```kaula
import std.io
prefix Retry {
    $times = 3      // 带默认值：调用方不传就是 3
    $body           // 裸占位符：调用体拼在这里
    std.io.println("[RETRY] budget=", $times)
    $body           // 已经拼过一次，此处不再重复
}

fn do_work() { std.io.println("work done") }

fn main() {
    @Retry {            // 不传 times → 用默认值 3
        do_work()
    }
}
```

## 结构宏：五个"能看到语法"的能力

前缀不只是"替换文本"，它在 **AST 层**工作。下面五条决定了它能写出真正操作语法的宏。

### 1. 参数绑定的是 AST，不是字符串

`$param` 的载荷是调用点传入的**表达式节点**（`ast.Expression`），不是提前生成的 C
代码。展开时才按需生成，因此同一个宏在不同上下文中可以正确地使用实参的语法结构。

```kaula
import std.io

#[prefix]
fn Twice(x: i64) {
    i64 r = $x + $x     // 两次引用 $x：实参求值一次，绑到 __auto_type 临时变量
    r
}

fn main() {
    i64 n = 5
    i64 r = @Twice(x = n + 1)   // → __auto_type __kaula_b1_x = n + 1;
                                //   int64_t r = __kaula_b1_x + __kaula_b1_x
    std.io.println(r)           // 12
}
```

默认值同样是 AST：`$times = 3` 里的 `3` 是字面量节点，只有调用方确实不传时才求值。

#### `$p = expr` 的两种含义

同一个写法有两种用途，判据是**调用点有没有为 `p` 传实参**：

```kaula
import std.io
#[prefix]
fn AddTo(target: i64, value: i64) {
    $target = $target + $value      // $target 有实参 → 这是普通赋值
}

#[prefix]
fn WithDefault(x: i64) {
    $limit = 10                     // $limit 没有实参 → 这是默认值声明，不生成代码
    std.io.println($x + $limit)
}

fn main() {
    i64 acc = 1
    @AddTo(target = acc, value = 41)     // acc = 42
    std.io.println(acc)                   // 42
    @WithDefault(x = 9)                   // 11
}
```

| 调用点 | `$p = expr` 的含义 | 是否生成代码 |
|--------|--------------------|--------------|
| 传了 `p = …` | 普通赋值（左值 `$p` 被替换为实参 AST） | 生成 |
| 没传，且是首次出现 | 参数默认值声明 | 不生成，`$p` 以默认值内联 |
| 没传，但 `$p` 已在前面出现过 | 普通赋值 | 生成 |

所以 `@AddTo(target = acc, value = 42)` 展开后 `acc` 真的会变：

```kaula
import std.io
#[prefix]
fn AddTo(target: i64, value: i64) {
    $target = $target + $value
}

fn main() {
    i64 acc = 100
    @AddTo(target = acc, value = 42)
    std.io.println(acc)          // 142
}
```

`$limit = 10` 则不会在展开结果里留下一条无用赋值，`$limit` 直接以 `10` 内联。

#### 实参只求值一次（let 绑定）

模板骨架里，同一个 `$参数` 被**右值表达式引用 ≥2 次**、且**从未作为赋值左值**
出现时，实参不再被内联多份，而是**只求值一次**，绑到一个 `__auto_type`
临时变量（名为 `__kaula_b{seq}_{param}`），骨架里的引用改指临时变量：

```kaula
import std.io
prefix TwiceEval {
    $x
    std.io.println($x + $x)    // $x 引用两次 → 实参只求值一次
}

i64 calls = 0
fn counter() -> i64 { calls = calls + 1; return calls }

fn main() {
    @TwiceEval(x = counter())   // → __auto_type __kaula_b1_x = counter();
                                //   std.io.println(__kaula_b1_x + __kaula_b1_x)
    std.io.println(calls)              // 1，而不是 2
}
```

**触发条件**（缺一不可）：

| 条件 | 说明 |
|------|------|
| 右值引用 ≥2 次 | 只出现一次时内联即可，无需绑定 |
| 从未作为赋值左值 | `$target = $target + $value` 的左值参数**绝不绑定**——绑定会把赋值目标悄悄改到临时变量上，宏改写调用点变量的语义就错了 |
| 绑定载荷可绑 | 语句级实参（`$body`）、宏调用实参、字面量、无返回值的调用（`println` 等）一律跳过：前者无值可绑，字面量无副作用无需绑定 |

**绑定声明的落点**：展开块的开头——实参在宏体任何语句执行之前求值一次
（等价于 let 绑定在宏入口生效）。

**类型提示**：绑定临时变量以 `__auto_type` 登记符号，作用域出口不会对它生成
`free`（规避 String 浅拷贝的双释放）；它参与 `+`/`println` 等操作时的类型
（字符串拼接 `string_concat`、浮点格式等）由编译器内部的 kind 提示表补全，
行为与内联时完全一致。

**左值参数为什么例外**：`Swap`/`Bump`/`AddTo` 这类宏的 `$target` 必须继续
指向调用点的变量，绑定会把所有赋值落到临时变量副本上，宏等于白写。

#### 变参：`$( $x ),*` 匹配与重复展开

模板用一条裸语句 `$( $x ),*` 声明该宏接受**零个或多个位置实参**，绑定到
参数 `x`。调用点写法是位置实参：`@PrintAll(10, 20, 30)`（不带 `name =`）。
模板体内 `$( ... ),*` 是**重复占位**，按位置实参个数重复展开：

```kaula
import std.io
# 表达式重复：出现在调用实参列表里，重复并以逗号连接
prefix PrintAll {
    $( $x ),*
    std.io.println($( $x ),*)      // @PrintAll(10, 20, 30) → std.io.println(10, 20, 30)
}

# 语句重复：重复整条语句（可嵌套在 if/for/块内；多条语句用 { } 包住）
prefix EmitAll {
    $( $x ),*
    $( std.io.println("v=", $x) ),*    // @EmitAll(1, 2) → std.io.println("v=", 1); std.io.println("v=", 2)
}
```

**求值语义（与 let 绑定一致）**：位置实参在展开块开头**各求值一次**，绑到
`__auto_type` 临时变量（`__kaula_b{seq}_va{i}`），重复片段引用临时变量。
因此 `@Once(counter())` 配合 `$( $x + $x ),*` 时 `counter()` 只执行一次。
模板没有消费变参的重复占位时，位置实参**不求值、不绑定**。

**零个实参**：`@PrintAll()` 合法；所有重复占位展开为空。

**约束（展开器报错）**：

| 写法 | 结果 |
|------|------|
| 模板无 `$( $x ),*` 却收到位置实参 | 报错「不接受位置实参」 |
| 命名参数与位置实参混用（`@F(1, tag = "x")`） | 报错「不支持混用」 |
| `$x` 出现在重复占位之外 | 报错「只能通过 $( $x ),* 引用」 |
| 重复片段内嵌套 `$( ... ),*` | 报错「嵌套重复不支持」 |
| 表达式重复出现在调用实参/数组元素/位置实参之外 | 报错「只能出现在…」 |

注意：语句位置的 `$( $x ),*` 精确形态才是匹配声明；`$( 表达式 ),*` 作为
**裸语句**（如 `$( $x + 1 ),*`）不被接受——表达式重复请放在调用实参里。

### 2. 自动 alpha 重命名（卫生性）

展开时，模板体内**自己声明的局部变量**会被唯一化为 `__kaula_m{seq}_{name}`，
因此宏里的临时变量不会踩到调用方的同名变量：

```kaula
prefix Swap {
    $a
    $b
    i64 tmp = $a
    $a = $b
    $b = tmp
}

fn main() {
    i64 tmp = 100       // 调用方的 tmp
    i64 x = 1
    i64 y = 2
    @Swap(a = x, b = y) // 展开后宏内的 tmp → __kaula_m1_tmp，调用方的 tmp 保持 100
}
```

不同调用点得到不同序号，模板 AST 本身**从不被改写**（每次展开都是克隆）。

### 3. `tree(...)` 结构约束

在 `#[prefix] fn` 的参数位置可以写结构签名，声明"这个参数必须是某种语法结构"。
展开**之前**校验，不满足时给出带期望/实际结构的错误，而不是让生成出的 C 在
clang 阶段炸掉。

```kaula
import std.io
#[prefix]
fn AddTo(target: i64, tree(i64) value: i64) {
    $target = $target + $value
}

fn main() {
    i64 acc = 100
    @AddTo(target = acc, value = 42)          // OK
    // @AddTo(target = acc, value = "text")   // 报错：结构/类型不匹配
    std.io.println(acc)
}
```

可用的结构类型名：

| 写法 | 接受的实参 |
|------|-----------|
| `tree(expression)` / `tree(expr)` | 任意表达式族节点 |
| `tree(statement)` / `tree(stmt)` | 任意语句 |
| `tree(block)` | 语句块 |
| `tree(block<expression, expression>)` | 恰好两条表达式的块（嵌套形状也校验） |
| `tree(literal)` / `tree(call)` / `tree(identifier)` | 对应具体节点类别 |
| `tree(i64)` / `tree(string)` / `tree(Vec<i64>)` | 指定类型名（对字面量做实校验，标识符放行） |
| `tree(generic)` / `tree(any)` | 不限 |
| `tree(mode = :int)` | **值约束**：实参经 comptime 求值后字符串结果须等于 `int` |

结构子类名还有：`binary`、`unary`、`member`、`index`、`prefix_call`、`lambda`、
`match`、`conditional`、`assign`、`declaration`、`if`、`while`、`for`。

#### 值约束：comptime 值反哺规则选择

冒号前缀 `:value` 是**值约束**——与结构约束并列，分派时用 comptime 求值实参，
字符串结果相等才命中。这让 `comptime(shape_of(v))` 算出的形状字符串直接决定宏走哪条骨架：

```text
#[prefix] fn Gen(tree(mode = :int), mode)    { /* int 分支 */ }
#[prefix] fn Gen(tree(mode = :string), mode) { /* string 分支 */ }
#[prefix] fn Gen(mode)                       { /* 兜底 */ }

@Gen(mode = comptime(shape_of(v)))   # 按 shape_of 算出的字符串选规则
// 说明：函数体为注释占位，仅为展示同名多规则签名分派。
```

值约束不限实参结构本身（NodeType 为 generic），只比 comptime 求值结果；与结构约束
可叠加在同一参数上。这是「值域 → 宏分派」的反向跨，与 `shape_of`（形状 → 值域的
正向跨）成对闭合。

**const 当编译期开关**：实参也可以传 `const` 常量，分派时同样正确命中：

```text
const DEBUG = true

#[prefix] fn Log(tree(mode = :false), mode) { /* 关闭分支 */ }
#[prefix] fn Log(tree(mode = :true), mode)  { /* 开启分支 */ }

@Log(mode = DEBUG)   # DEBUG=true，命中 :true 分支（值约束条件编译）
```

const 求值由 codegen 维护的强类型常量表（`constValues`）支持：按声明顺序
经 comptime 求值，const 引用链（`const ALIAS = BOOL_ON`）自然成立；布尔、
整数、字符串字面量均可作为开关。这使值约束分派具备与 `#ifdef` 等价的
**编译期分支剔除**能力——未命中的规则分支不进入生成的 C。求值超出
comptime 能力的 const（如函数调用结果）不参与分派，回退原有兜底行为。

同名 `tree Name { ... }` 声明也可以作为签名来源，其根约束作用到 `$body`。

#### tree 体作为可执行代码：参数绑定规则

`#[prefix] fn` 模板体内可以内嵌块状 `tree Name { ... }`：模板展开时，tree 体
的语句按**可执行代码**生成（调用点内联展开，或跨文件复用时生成同名函数）。
tree 体内引用宏参数有两种等价写法：

```kaula
#[prefix] fn draw(n: i64) {
    tree draw {
        $n * 2      // $参数 形式：参数绑定
        n * 2       // 裸参数名：同样绑定到调用点实参（与函数形态一致）
    }
}

@draw(n = 5)        // 内联展开 → kaula_mul_i64(5, 2)
```

裸名绑定规则：tree 体内既不是模板本地变量（本地变量展开时自动 alpha
重命名，绝不混淆）、也不是 `$参数` 的裸标识符，若与模板**已声明的宏参数**
同名，则按参数绑定展开为调用点实参；其余裸名按直引（跨域引用）解析。
这样 tree 体在"内联展开"与"生成同名函数"两种形态下的裸参数语义完全一致。

#### `$x.type` 查询：让宏"看得到"实参类型

模板体里可以写 `$参数.type`，在**展开期**查询调用点实参的静态类型名。
结果是一个字符串字面量，可以直接打印，也可以交给 `comptime(...)` 做
编译期比较。这是"只查不参数化"的轻量能力：**不引入类型参数、不实例化
模板**，宏仍然只有一份骨架，只是多读了一个编译期已知的事实。

```kaula
import std.io

#[prefix] fn Show(v) {
    std.io.println("type=", comptime($v.type))
}

#[prefix] fn Pick(v) {
    if comptime($v.type == "i64") {
        std.io.println("INT")
    } else {
        std.io.println("OTHER")
    }
}

fn main() {
    i64 n = 42
    string s = "hi"
    f64 f = 1.5
    bool b = true

    @Show(v = n)     // type= i64
    @Show(v = s)     // type= string
    @Show(v = f)     // type= f64
    @Show(v = b)     // type= bool

    @Pick(v = n)     // INT
    @Pick(v = s)     // OTHER
}
```

查询规则：

| 实参 | `$x.type` 结果 |
|------|----------------|
| 整型变量 / 整数字面量 | `"i64"`（别名 `int` / `int64` 同样归一到 `i64`） |
| 字符串变量 / 字面量 | `"string"`（`str` 归一到 `string`） |
| 浮点 / 布尔 / 字符 | `"f64"` / `"bool"` / `"char"` |
| 静态类型无法解析 | `"unknown"`（保守返回，不猜错） |

类型名归一复用 `tree(类型名)` 约束的解析口径：指针 / 可空后缀会剥离，
`int`/`int64`→`i64`、`str`→`string` 等别名统一。查询只发生在展开期，
`$x.type` 会被物化为 `StringLiteral`，不会在生成的 C 里留下 `x.type`
这类成员访问。

`if comptime($x.type == "...") { ... }` 的条件在代码生成阶段求值，
**只生成命中的分支**；未命中的分支完全不进入 C。因此可以把"只有某种
类型才成立"的调用放进对应分支，而不必担心它在 clang 阶段报类型错误。

> 边界：目前分支剔除发生在代码生成期，**语义分析仍会检查模板体**。
> 若分支里写 `$v * 2` 这类依赖实参具体类型的运算，sema 在展开前看到
> 的 `$v` 仍是未知类型，可能提前报错。类型查询适合做"按类型选打印 /
> 选调用 / 选骨架"，不替代泛型实例化。

### 4. 表达式级宏：`@Name(...)` 可以出现在表达式位置

模板体的**最后一条语句**如果是表达式，宏就有值：

```kaula
import std.io
#[prefix]
fn Lower(c: char) -> i64 {
    i64 base = $c - 'A'
    base + 'a'          // 最后一条表达式 = 宏的值
}

fn main() {
    i64 v = @Lower(c = 'C') + 1     // 可以参与算术、作实参、作返回值
    std.io.println(v)                       // 100
}
```

实现上整体包成 GNU 语句表达式 `({ ... })`，宏内局部变量作用域封闭：

```c
int64_t v = ({ int64_t __kaula_m1_base = 67; __kaula_m1_base + 97; }) + 1;
```

#### 返回值的所有权与局部对象回收

当模板体里声明了需要回收的对象（KMM 指针、`string`）时，语句表达式遵守与普通
变量作用域一致的回收边界：

- **局部变量在表达式内回收**：宏内声明、但不作为返回值的对象，会在 `({ ... })`
  结束前释放，不会泄漏到调用方作用域的块尾——它们的名字只在表达式内可见。
- **返回值整体逃逸给调用方**：若最后一条表达式就是某个局部变量（如 `p`），
  该对象随宏的值交给调用方持有者，表达式内**不**回收它；释放由调用方变量在其
  作用域结束时完成。实现上先把返回值用 `__typeof__` 提升到临时变量，再回收
  其余局部对象，最后返回该临时值，避免"先释放后返回"造成悬垂。
- **派生值不携带所有权**：若返回值是从局部变量派生的值（如 `q[0]`、`p + 1`），
  值本身无所有权；局部变量照常在表达式内回收。

```kaula
import std.memory
#[prefix]
fn AllocZeroed(n: i64) -> i32* {
    i32* p = as<i32*>(std.memory.kmm_v4_calloc($n, 4))   // 返回值：逃逸给调用方
    p
}
fn main() {
    i32* a = @AllocZeroed(n = 16)   // a 在 main 退出时释放；p 不在表达式内释放
}
```

**什么时候报错**（不会静默取一个无关的值）：

| 情形 | 结果 |
|------|------|
| 最后一条是变量声明 / 赋值 / `if` / 块 | 报错「没给出返回值」 |
| 最后一条是 void 调用（`println(...)`、`print`、`assert` 等） | 报错，不把 `printf` 的返回值当宏的值 |
| 表达式位置却写了 `{ ... }` 调用体 | 报错（调用体只属于语句位置） |
| 最后一条是 `return expr` / `yield expr` | 取值，不报错 |

### 5. 多规则按结构分派

一个前缀名可以定义**多条规则**，每条用不同的 `tree(...)` 签名声明它接受的实参
结构。展开时按声明顺序选择**第一条**所有约束都命中的规则——这让 `tree(...)`
从「断言」变成「分支」：

```kaula
import std.io
#[prefix]
fn Show(tree(identifier), x) {
    std.io.println("identifier: ", $x)
}

#[prefix]
fn Show(tree(literal), x) {
    std.io.println("literal: ", $x)
}

#[prefix]
fn Show(tree(binary), x) {
    std.io.println("binary: ", $x)
}

fn main() {
    i64 a = 10
    @Show(x = a)        // → identifier: 10
    @Show(x = 42)       // → literal: 42
    @Show(x = a + 1)    // → binary: 11
}
```

| 规则形态 | 分派行为 |
|----------|----------|
| 带 `tree(...)` 约束 | 实参结构命中才选中；按声明顺序取第一条命中的 |
| 无约束（无 `tree`、无形参类型） | **兜底**：所有带约束的规则都不命中时才选中 |
| 所有规则都带约束且都不命中 | 报错「结构/类型不匹配」，指出期望结构 vs 实际结构 |

几条实现细节：

- **子类名是分派的关键**。`identifier`、`literal`、`call`、`binary` 都属于
  `NodeTypeExpression` 这个大类，靠 `Pattern` 里的子类名才能区分。早期
  `tree(identifier)` 与 `tree(literal)` 都会退化成 `tree(expression)`，规则
  之间无法区分。
- **同名前缀规则不生成 C 函数**。`#[prefix] fn` 历史上会额外生成同名 C 函数
  （兼容「前缀也能当普通函数调用」的老写法），但多条同名规则签名不同，逐条
  生成会在 clang 阶段撞 `conflicting types for 'Show'`——报错位置与用户写的
  前缀毫无关系。规则只在调用点展开，本就不该有 C 符号，因此多规则时整组跳过。
- **普通函数仍然拒绝重名**。放宽的只是 `#[prefix]` / `#[prefix,tree]` / `#[tree]`
  函数，同名普通函数照旧报「函数名称重复」。

## 展开期错误定位：宏定义处 + 调用点

结构宏在展开期发现的错误（参数类型不匹配、结构约束不满足、递归超限等）
不再只报一句错误文本，而是附带**展开定位栈**，按「内层 → 外层」列出每一层
宏的**定义位置**与**调用点位置**。报错因此能同时指回「哪条规则写了什么」
和「在哪里被调用」。

单层错误的输出形如：

```text
前缀 'NeedInt' 的参数 '$v' 类型不匹配：期望 i64，实际是 literal（expression）
  展开定位栈（内层 → 外层）：
    #1 宏 'NeedInt'：定义 demo.kl:3:1；调用点 demo.kl:8:6
```

位置带文件名时格式为 `file:line:column`；内联源码（如单测）只显示
`line:column`。定义位置取 `#[prefix] fn` / `prefix` 语句的声明处，调用点取
`@Name(...)` 的书写处。

合法嵌套（宏里调宏）时，栈会保留两层甚至更多：

```text
  展开定位栈（内层 → 外层）：
    #1 宏 'Inner'：定义 demo.kl:3:1；调用点 demo.kl:8:6
    #2 宏 'Outer'：定义 demo.kl:7:1；调用点 demo.kl:12:6
```

内层宏往往在外层宏展开返回之后才真正展开，那时当前展开栈已经出栈；编译器
在改写模板体的嵌套调用节点时就记下外层帧，展开内层时接回，因此嵌套错误的
链路不会断在中间一层。

> 没有位置信息的旧诊断保持原样；只有走结构宏展开路径的错误才带定位栈。

## 跨文件使用

前缀定义的可见性与 `pub` 函数一致：`import "helper.kl"` 之后，helper 里定义的
`prefix` 语句与 `#[prefix]` 函数都能在导入方展开。

```kaula
import std.io
// helper.kl
prefix Trace {
    $msg
    std.io.println("[TRACE] ", $msg)
}
```

```text
// main.kl
import std.io
import "helper.kl"

fn main() {
    @Trace(msg = "cross-file works")   // 展开为 std.io.println("[TRACE] ", "cross-file works")
}
// 说明：跨文件前缀展开需多文件工程（helper.kl 在上一个代码块），
// 无法作为单文件独立编译；自动化验证见 test/prefix_xfile.kl。
```

> **历史缺陷（已修复）**：早期版本的语义分析与代码生成只在**本文件 AST** 里查找
> 前缀定义，跨文件调用既不报错也不展开 —— 编译状态是 `Success`，`@Trace(...)`
> 却被整个丢弃，只在运行时表现为"少了几行输出"。现在两侧都会接收被导入文件的
> 前缀定义（`SetLocalExternalPrefixes`，由 CLI 的 `collectLocalPrefixDefs` 收集），
> 回归用例见 `test/prefix_xfile.kl`。

### `#[prefix]` 函数的参数必须带 `$`

`#[prefix]` 函数是"函数形态的前缀模板"，它的形参在模板体里同样要按 `$param`
引用：

```text
import std.io
#[prefix]
pub fn trace(msg: string) {
    std.io.println("[T] ", $msg)     // 正确：$msg 会被替换为实参
    // std.io.println("[T] ", msg)   // 错误：msg 不是模板参数，生成出未声明的标识符
}
// 说明：$msg 与 msg 的对比教学片段；单独编译会因形参未使用而告警，
// 完整可运行版本见上一节 WithDefault 示例。
```

这与 `prefix Name { ... }` 语句的约定一致——模板参数一律用 `$` 标记，不加 `$`
的标识符就是普通的 Kaula 标识符，展开器不会替换它。

### 前缀函数体也会被生成为一个 C 函数

`#[prefix] fn` 除了在调用点展开，还会生成一个同名的 C 函数，用于兼容"前缀也能
当普通函数调用"的老写法。那个函数体里没有 `$limit` 这种东西，所以直译的条件很窄：

| 模板体形态 | 生成的 C 函数体 |
|-----------|----------------|
| 只用形参（`println($x)`）、或只有裸 `$p` 占位 | 直译，`$x` → 形参 `x`；只有占位时为空函数体 |
| 自声明了 `$参数`（`$limit = 10`） | 不生成函数体，只保留声明 |

```kaula
import std.io
#[prefix]
fn WithDefault(x: i64) {
    $limit = 10              // 模板自声明的 $limit，在 C 里没有对应变量
    std.io.println($x + $limit)
}

fn main() {
    @WithDefault(x = 1)      // 展开：printf("%d\n", 1 + 10)
}
```

> **历史缺陷（已修复）**：早期实现把函数体原样直译，`$limit = 10` 变成
> `limit = 10;`，整个程序在 clang 阶段因 `use of undeclared identifier` 失败，
> 报错位置跟用户写的前缀毫无关系。现在遇到无法直译的模板体就不生成那个函数——
> 模板本来就不会被当普通函数调用，缺实现不影响任何合法调用。
> 回归用例：`TestPrefixBodyEmitsNoUndeclaredIdent`。

## 递归与自引用

前缀模板里可以调用另一个前缀（嵌套展开），但**不能自我调用或互相调用**：

```kaula
prefix Loop {
    $v
    @Loop(v = $v)          // 报错：展开层数超过上限
}
```

编译器在两道位置设了闸门，嵌套上限为 **32 层**：

| 阶段 | 拦截的是什么 | 报错 |
|------|-------------|------|
| 语义分析 | 模板体里调用自己，导致"补分析"路径无限递归 | 重入保护，直接跳过重复分析 |
| 代码生成 | 展开一层的产物里仍含宏调用，生成时又进展开 | `前缀 'X' 展开层数超过上限 32（展开链：…）` |

> **历史缺陷（已修复）**：早期实现没有任何闸门，`@Self(...)` 会让语义阶段栈溢出
> （用户看到 Go runtime 的 `fatal error: stack overflow` 转储），或让生成阶段静默
> 挂死。两道闸门必须都在——只加生成阶段的那道，语义阶段照样先崩。
> 回归用例：`TestMacroSelfRecursionIsBounded`。

合法的嵌套（宏里调宏）不受影响：

```kaula
import std.io
#[prefix]
fn Depth2(v: i64) {
    i64 u = $v
    std.io.println(u)
}

#[prefix]
fn Depth3(v: i64) {
    i64 t = $v
    @Depth2(v = t)         // OK：展开 1 层
}

fn main() {
    @Depth3(v = 41)        // 合法嵌套：展开 Depth3 → 展开 Depth2 → 打印 41
}
```

## 完整示例

参见 [examples/prefix.kl](examples/prefix.kl)，跨文件用例见
[test/prefix_xfile.kl](../../test/prefix_xfile.kl)。

