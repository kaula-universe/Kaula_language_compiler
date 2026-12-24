package codegen

import (
	"strings"
	"testing"

	"kaula/internal/ast"
	"kaula/internal/config"
	"kaula/internal/sema"
)

// 越界护栏（kaula_bounds_idx）语义测试。
//
// 语义基线（与 Rust 对齐）：
//   - 默认（debug/release 均）对「编译期无法静态证明安全」的索引发射运行期护栏，
//     越界即 FATAL —— 绝对越界安全；
//   - 字面量索引 / sema 值域分析已证明安全的索引 → 零检查（零开销）；
//   - --no-bounds-check 显式关闭全部护栏（逃生舱，等同 Rust unsafe / C 裸指针）。
//
// 覆盖范围：字符串 s[i]、定长数组 arr[i]、struct 成员数组 s.arr[i]、有界堆指针 p[i]。

func genBounds(src string, cfg *config.Config) string {
	prog := parse(src)
	sa := sema.NewSemanticAnalyzer()
	sa.Analyze(prog)
	cg := NewCodeGenerator(cfg)
	c := cg.Generate(prog)
	if cg.HasErrors() {
		panic(cg.Errors())
	}
	return c
}

// 1. debug 默认发射护栏：字符串 + 定长数组 + 成员数组 + 堆指针。
func TestBoundsGuardEmittedByDefault(t *testing.T) {
	cases := []struct {
		name    string
		src     string
		needle  string
	}{
		{
			"字符串下标",
			`fn main() {
    string s = "hello"
    i64 i = 0
    i = 3
    println(s[i])
}`,
			"string_data(s)[kaula_bounds_idx((uint64_t)(i), (uint64_t)string_length(s))]",
		},
		{
			"定长数组下标",
			`fn main() {
    i32 arr[5] = {1,2,3,4,5}
    i64 i = 0
    i = 100
    println(arr[i])
}`,
			"arr[kaula_bounds_idx((uint64_t)(i), (uint64_t)(5))]",
		},
		{
			"struct 成员数组下标",
			`struct S {
    arr: [5]i32
}
fn main() {
    S s = S{}
    i64 i = 0
    i = 100
    println(s.arr[i])
}`,
			"s.arr[kaula_bounds_idx((uint64_t)(i), (uint64_t)(5))]",
		},
		{
			"有界堆指针下标",
			`fn main() {
    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))
    i64 i = 0
    i = 100
    p[i] = 8
}`,
			"kaula_bounds_idx((uint64_t)(i), (uint64_t)(4))",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := genBounds(tc.src, config.DefaultConfig())
			if !strings.Contains(c, tc.needle) {
				t.Fatalf("默认模式必须发射护栏 %q，得到：\n%s", tc.needle, c)
			}
		})
	}
}

// 2. release 仍发射护栏（护栏与溢出检查解耦，绝对越界安全）。
func TestBoundsGuardEmittedInRelease(t *testing.T) {
	src := `fn main() {
    i32 arr[5] = {1,2,3,4,5}
    i64 i = 0
    i = 100
    println(arr[i])
}`
	cfg := config.DefaultConfig()
	cfg.Release = true
	c := genBounds(src, cfg)
	if !strings.Contains(c, "arr[kaula_bounds_idx((uint64_t)(i), (uint64_t)(5))]") {
		t.Fatalf("release 必须发射越界护栏，得到：\n%s", c)
	}
}

// 3. --no-bounds-check 逃生舱：关闭全部护栏（裸下标）。
func TestBoundsGuardDisabledByNoBoundsCheck(t *testing.T) {
	src := `fn main() {
    i32 arr[5] = {1,2,3,4,5}
    i64 i = 0
    i = 100
    println(arr[i])
}`
	cfg := config.DefaultConfig()
	cfg.NoBoundsCheck = true
	c := genBounds(src, cfg)
	if strings.Contains(c, "kaula_bounds_idx") {
		t.Fatalf("--no-bounds-check 必须关闭全部护栏，得到：\n%s", c)
	}
	if !strings.Contains(c, "arr[i]") {
		t.Fatalf("--no-bounds-check 下应退化为裸下标 arr[i]，得到：\n%s", c)
	}
}

// 4. 字面量索引可静态证明安全 → 零检查（零开销）。
func TestBoundsGuardSkipsLiteralSafe(t *testing.T) {
	src := `fn main() {
    i32 arr[5] = {1,2,3,4,5}
    println(arr[2])
}`
	c := genBounds(src, config.DefaultConfig())
	if strings.Contains(c, "kaula_bounds_idx") {
		t.Fatalf("字面量索引 2<5 应零检查，得到：\n%s", c)
	}
	if !strings.Contains(c, "arr[2]") {
		t.Fatalf("应生成裸下标 arr[2]，得到：\n%s", c)
	}
}

// 5. 切片 []T（类型系统内构造）跨函数边界：C1 字面量登记长度 + C2 隐式长度参数。
func TestSliceBoundsLiteralAndParam(t *testing.T) {
	t.Run("切片字面量下标护栏", func(t *testing.T) {
		src := `fn main() {
    []i32 arr = [1, 3, 1990]
    i64 i = 0
    i = 100
    println(arr[i])
}`
		c := genBounds(src, config.DefaultConfig())
		if !strings.Contains(c, "arr[kaula_bounds_idx((uint64_t)(i), (uint64_t)(3))]") {
			t.Fatalf("切片字面量必须登记长度 3 并发射护栏，得到：\n%s", c)
		}
	})
	t.Run("切片形参跨函数边界", func(t *testing.T) {
		src := `fn sum(arr: []i32) -> i64 {
    i64 i = 0
    i = 100
    return arr[i]
}

fn main() {
    []i32 arr = [1, 3, 1990]
    println(sum(arr))
}`
		c := genBounds(src, config.DefaultConfig())
		// 签名与 forward decl 追加隐式长度参数
		if !strings.Contains(c, "sum(int32_t* arr, size_t __kaula_len_arr)") {
			t.Fatalf("切片形参必须追加隐式长度参数，得到：\n%s", c)
		}
		// 函数体内护栏用隐式长度参数做上界
		if !strings.Contains(c, "arr[kaula_bounds_idx((uint64_t)(i), (uint64_t)(__kaula_len_arr))]") {
			t.Fatalf("切片形参护栏必须用 __kaula_len_arr 做上界，得到：\n%s", c)
		}
		// 调用点自动传长度（切片字面量元素个数）
		if !strings.Contains(c, "sum(arr, 3)") {
			t.Fatalf("调用点必须自动传长度 3，得到：\n%s", c)
		}
	})
	t.Run("裸指针形参不带长度保留C语义", func(t *testing.T) {
		src := `fn f(p: i32*) -> i64 {
    i64 i = 0
    i = 100
    return p[i]
}

fn main() {
    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))
    println(f(p))
}`
		c := genBounds(src, config.DefaultConfig())
		// 裸指针形参不应追加隐式长度参数（强转通道，类型系统之外）
		if strings.Contains(c, "__kaula_len_p") {
			t.Fatalf("裸指针形参不得追加隐式长度参数（强转通道保留 C 语义），得到：\n%s", c)
		}
	})
}

// 6. 返回切片 []T 的长度跨函数传播（C3 方案1：符号传播，零 ABI）。
// 仅覆盖类型系统内的切片返回；强转通道 as<T*> 天然在类型系统之外，
// 不追踪长度（等同 C 语义）。
func TestSliceReturnLenPropagation(t *testing.T) {
	t.Run("返回切片字面量常量长度", func(t *testing.T) {
		src := `fn f() -> []i32 {
    return [1, 3, 1990]
}

fn main() {
    []i32 a = f()
    println(a[100])
}`
		c := genBounds(src, config.DefaultConfig())
		if !strings.Contains(c, "a[kaula_bounds_idx((uint64_t)(100), (uint64_t)(3))]") {
			t.Fatalf("返回切片字面量必须登记常量长度 3，得到：\n%s", c)
		}
	})
	t.Run("返回 malloc 依赖标量形参", func(t *testing.T) {
		src := `fn make_slice(n: i32) -> []i32 {
    return std.memory.kmm_v4_alloc(n * 4)
}

fn main() {
    []i32 a = make_slice(5)
    println(a[100])
}`
		c := genBounds(src, config.DefaultConfig())
		if !strings.Contains(c, "a[kaula_bounds_idx((uint64_t)(100), (uint64_t)(((size_t)((5 * 4)) / (size_t)4)))") {
			t.Fatalf("返回 malloc 长度符号式必须代入实参得 5，得到：\n%s", c)
		}
	})
	t.Run("返回切片转发形参长度", func(t *testing.T) {
		src := `fn pass_through(arr: []i32) -> []i32 {
    return arr
}

fn main() {
    []i32 src = [7, 8, 9]
    []i32 c = pass_through(src)
    println(c[100])
}`
		c := genBounds(src, config.DefaultConfig())
		if !strings.Contains(c, "c[kaula_bounds_idx((uint64_t)(100), (uint64_t)(3))]") {
			t.Fatalf("转发切片形参必须把实参长度 3 传播到调用点，得到：\n%s", c)
		}
	})
}

// 7. 返回切片 []T 长度不可追踪时的编译期报错（C3 方案3）。
// 原则：类型系统内的切片，编译器要么证明长度，要么拒编译，不存在中间态。
// genBoundsErr 返回 codegen 错误列表（genBounds 会在 HasErrors 时 panic，故单独写）。
func genBoundsErr(src string) []string {
	prog := parse(src)
	sa := sema.NewSemanticAnalyzer()
	sa.Analyze(prog)
	cg := NewCodeGenerator(config.DefaultConfig())
	_ = cg.Generate(prog)
	return cg.Errors()
}

func TestSliceReturnLenErrors(t *testing.T) {
	t.Run("C3-101 长度依赖运行时值", func(t *testing.T) {
		src := `fn f(n: i32) -> []i32 {
    let m = n + 1
    return std.memory.kmm_v4_alloc(m * 4)
}

fn main() {}`
		errs := genBoundsErr(src)
		if !containsAny(errs, "C3-101") {
			t.Fatalf("应报 C3-101，得到：%v", errs)
		}
	})
	t.Run("C3-102 多分支长度不一致", func(t *testing.T) {
		src := `fn f(flag: i32) -> []i32 {
    if flag > 0 {
        return [1, 2]
    } else {
        return [1, 2, 3]
    }
}

fn main() {}`
		errs := genBoundsErr(src)
		if !containsAny(errs, "C3-102") {
			t.Fatalf("应报 C3-102，得到：%v", errs)
		}
	})
	t.Run("C3-103 转发切片形参实参不可追踪", func(t *testing.T) {
		src := `fn make_slice(n: i32) -> []i32 {
    return std.memory.kmm_v4_alloc(n * 4)
}

fn pass_through(arr: []i32) -> []i32 {
    return arr
}

fn main() {
    []i32 c = pass_through(make_slice(5))
    println(c[0])
}`
		errs := genBoundsErr(src)
		if !containsAny(errs, "C3-103") {
			t.Fatalf("应报 C3-103，得到：%v", errs)
		}
	})
}

func containsAny(s []string, needle string) bool {
	for _, v := range s {
		if strings.Contains(v, needle) {
			return true
		}
	}
	return false
}

// 8. 字符串下标静态消除（字面量 + 字面量索引 < 字节长度 → 零检查）。
// 直接构造 AST：解析器当前不把字符串字面量后的 [i] 接成后缀链，
// 故此处直接验证 emitStringIndex 的静态消除规则。
func TestStringIndexBoundsElidedForLiteralSafe(t *testing.T) {
	cfg := config.DefaultConfig()
	eg := NewCodeGenerator(cfg).expressionGenerator
	// decode/escape 后 "hello" 为 5 字节
	got := eg.emitStringIndex(&ast.IndexExpression{
		Object: &ast.StringLiteral{Value: "hello"},
		Index:  &ast.IntegerLiteral{Value: 2},
	})
	if got != "" {
		t.Fatalf("字符串字面量安全索引应零检查，得到：%q", got)
	}
	// 边界：最后一字节 4 安全
	got = eg.emitStringIndex(&ast.IndexExpression{
		Object: &ast.StringLiteral{Value: "hello"},
		Index:  &ast.IntegerLiteral{Value: 4},
	})
	if got != "" {
		t.Fatalf("索引 4 < 5 应零检查，得到：%q", got)
	}
}

// 9. 字符串字面量越界索引 / 变量索引仍保留护栏（绝对越界安全）。
func TestStringIndexBoundsKeptForLiteralOOBAndRuntimeIndex(t *testing.T) {
	eg := NewCodeGenerator(config.DefaultConfig()).expressionGenerator
	got := eg.emitStringIndex(&ast.IndexExpression{
		Object: &ast.StringLiteral{Value: "hello"},
		Index:  &ast.IntegerLiteral{Value: 5},
	})
	if !strings.Contains(got, "kaula_bounds_idx") {
		t.Fatalf("越界字面量索引必须保留护栏，得到：%q", got)
	}
	src := `fn main() {
    string s = "hello"
    i64 i = 10
    i64 ch = s[i]
}`
	c := genBounds(src, config.DefaultConfig())
	if !strings.Contains(c, "kaula_bounds_idx") {
		t.Fatalf("变量索引不得静态消除，得到：\n%s", c)
	}
}

// 10. sema 值域分析已证明安全 → 零检查。
func TestStringIndexBoundsElidedBySemaProvenSafe(t *testing.T) {
	eg := NewCodeGenerator(config.DefaultConfig()).expressionGenerator
	got := eg.emitStringIndex(&ast.IndexExpression{
		Object:           &ast.Identifier{Name: "s"},
		Index:            &ast.IntegerLiteral{Value: 1},
		BoundsProvenSafe: true,
	})
	if got != "" {
		t.Fatalf("BoundsProvenSafe 应零检查，得到：%q", got)
	}
}

// 11. 有副作用的对象表达式只求值一次（GNU 语句表达式 + 保留左值语义）。
func TestStringIndexImpureObjectEvaluatedOnce(t *testing.T) {
	src := `struct Box {
    s: string
}
fn makeBox() -> Box {
    Box b = Box{}
    b.s = "hello"
    return b
}
fn main() {
    i64 i = 1
    i64 ch = makeBox().s[i]
}`
	c := genBounds(src, config.DefaultConfig())
	if strings.Contains(c, "string_length(makeBox()") || strings.Contains(c, "string_data(makeBox()") {
		t.Fatalf("对象表达式不得求值两次，得到：\n%s", c)
	}
	if !strings.Contains(c, "({ String __kaula_str_idx = (") {
		t.Fatalf("应生成单次求值语句表达式，得到：\n%s", c)
	}
	if !strings.Contains(c, "string_data(__kaula_str_idx)[kaula_bounds_idx") {
		t.Fatalf("应使用语句表达式临时变量做护栏，得到：\n%s", c)
	}
}
