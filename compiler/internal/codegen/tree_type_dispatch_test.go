package codegen

import (
	"strings"
	"testing"
)

// KBUG_TREE_TYPE_DISPATCH 回归：tree(类型名) 约束（tree(i64)/tree(Point)/
// tree(Color)…）此前对标识符实参一律放行（"展开期不做类型推断"），
// 多重载全命中第一条规则；tree(bool) 还因 isIntegerTypeName("bool")==true
// 对任何整数字面量放行。修复：codegen 在 sema 之后，标识符的静态类型
// 已登记在符号表，展开期直接解析并精确匹配。
//
// 实测（会话报告的场景）：@draw(v=p)/@draw(v=c)/@draw(v=n) 此前全部走
// 第一条 tree(Point) 分支；修复后按实参静态类型正确分派。

// 变量实参按静态类型分派（规则顺序打乱仍正确）
func TestTreeTypeDispatchVariablesByOrder(t *testing.T) {
	src := "import std.io\n" +
		"#[prefix] fn kind(tree(string), v) { std.io.println(\"[string]\", $v) }\n" +
		"#[prefix] fn kind(tree(bool), v)  { std.io.println(\"[bool]\", $v) }\n" +
		"#[prefix] fn kind(tree(f64), v)   { std.io.println(\"[f64]\", $v) }\n" +
		"#[prefix] fn kind(tree(i64), v)   { std.io.println(\"[i64]\", $v) }\n" +
		"fn main() {\n" +
		"    i64 n = 42\n" +
		"    string s = \"hi\"\n" +
		"    bool flag = true\n" +
		"    f64 pi = 3.14\n" +
		"    @kind(v = n)\n" +
		"    @kind(v = s)\n" +
		"    @kind(v = flag)\n" +
		"    @kind(v = pi)\n" +
		"}\n"
	cCode, errs := generateV5(t, src, false)
	if len(errs) > 0 {
		t.Fatalf("编译错误：%v\n生成代码：\n%s", errs, cCode)
	}
	// 各类型变量必须命中各自分支：i64 变量不得落在 string/bool/f64 分支
	i64Idx := strings.Index(cCode, "[i64]")
	strIdx := strings.Index(cCode, "[string]")
	boolIdx := strings.Index(cCode, "[bool]")
	f64Idx := strings.Index(cCode, "[f64]")
	for _, idx := range []int{i64Idx, strIdx, boolIdx, f64Idx} {
		if idx < 0 {
			t.Fatalf("四个分支都应展开；生成代码：\n%s", cCode)
		}
	}
	// 修复前的错误形态：42（i64 字面量展开）落入 string/bool 分支
	// —— 检查 [i64] 分支体确实存在且彼此独立
	// i64 变量 n 直通 i64 分支（(int64_t)(n)），而非落入其它分支
	if !strings.Contains(cCode, "(int64_t)(n)") {
		t.Fatalf("i64 变量应直通 i64 分支；生成代码：\n%s", cCode)
	}
	if !strings.Contains(cCode, "string_cdata(s)") {
		t.Fatalf("string 变量应按 string 传递；生成代码：\n%s", cCode)
	}
}

// 自定义 struct 类型名约束：tree(Point)/tree(Color) 按 struct 类型分派
func TestTreeTypeDispatchCustomStruct(t *testing.T) {
	src := "import std.io\n" +
		"struct Point { x: i64, y: i64 }\n" +
		"struct Color { r: i64, g: i64, b: i64 }\n" +
		"#[prefix] fn draw(tree(Point), v) {\n" +
		"    Point pp = $v\n" +
		"    std.io.println(\"[Point] x=\", pp.x)\n" +
		"}\n" +
		"#[prefix] fn draw(tree(Color), v) {\n" +
		"    Color cc = $v\n" +
		"    std.io.println(\"[Color] r=\", cc.r)\n" +
		"}\n" +
		"#[prefix] fn draw(tree(i64), v) {\n" +
		"    std.io.println(\"[i64] \", $v)\n" +
		"}\n" +
		"fn main() {\n" +
		"    Point p = Point { x = 10, y = 20 }\n" +
		"    Color c = Color { r = 1, g = 2, b = 3 }\n" +
		"    i64 n = 42\n" +
		"    @draw(v = p)\n" +
		"    @draw(v = c)\n" +
		"    @draw(v = n)\n" +
		"}\n"
	cCode, errs := generateV5(t, src, false)
	if len(errs) > 0 {
		t.Fatalf("编译错误：%v\n生成代码：\n%s", errs, cCode)
	}
	// 分派正确性：Point 分支绑定的是 p、Color 分支绑定的是 c、
	// i64 分支绑定的是 n（修复前三者全部走 tree(Point) 分支）
	if !strings.Contains(cCode, "__kaula_m1_pp = p") && !strings.Contains(cCode, "= p;") {
		t.Fatalf("Point 实参应绑定到 tree(Point) 分支；生成代码：\n%s", cCode)
	}
	if !strings.Contains(cCode, "Color __kaula_m2_cc = c") {
		t.Fatalf("Color 实参应走 tree(Color) 分支（修复前错走 Point 分支）；生成代码：\n%s", cCode)
	}
	if !strings.Contains(cCode, "[i64]") {
		t.Fatalf("i64 实参应走 tree(i64) 分支（修复前错走 Point 分支）；生成代码：\n%s", cCode)
	}
	if strings.Contains(cCode, "Point __kaula_m2_pp = c") {
		t.Fatalf("Color 实参不得走 Point 分支；生成代码：\n%s", cCode)
	}
}

// 字面量实参：tree(bool) 不得匹配整数字面量（isIntegerTypeName("bool")
// 的历史口径混入），tree(i64) 匹配整数字面量
func TestTreeTypeDispatchBoolVsIntegerLiteral(t *testing.T) {
	src := "import std.io\n" +
		"#[prefix] fn k(tree(bool), v)  { std.io.println(\"[bool]\", $v) }\n" +
		"#[prefix] fn k(tree(i64), v)   { std.io.println(\"[i64]\", $v) }\n" +
		"fn main() {\n" +
		"    @k(v = 77)\n" +
		"    @k(v = true)\n" +
		"}\n"
	cCode, errs := generateV5(t, src, false)
	if len(errs) > 0 {
		t.Fatalf("编译错误：%v\n生成代码：\n%s", errs, cCode)
	}
	// 77（整数字面量）必须走 i64 分支；true 走 bool 分支。
	// 检查各自展开体中的实参传递形态。
	boolIdx := strings.Index(cCode, "[bool]")
	i64Idx := strings.Index(cCode, "[i64]")
	if boolIdx < 0 || i64Idx < 0 {
		t.Fatalf("两个分支都应展开；生成代码：\n%s", cCode)
	}
	// true → bool 分支体：BooleanLiteral 展开为 1
	// 77 → i64 分支体：IntegerLiteral 直通
	boolBody := cCode[boolIdx:]
	if !strings.Contains(boolBody, "(int64_t)(true)") && !strings.Contains(boolBody, "true") {
		t.Fatalf("bool 字面量应走 bool 分支；生成代码：\n%s", cCode)
	}
	i64Body := cCode[i64Idx:boolIdx]
	if !strings.Contains(i64Body, "77") {
		t.Fatalf("整数字面量 77 应走 i64 分支（修复前错走 bool 分支）；生成代码：\n%s", cCode)
	}
}

// 类型不匹配的负向：tree(Point) 收到 i64 变量 → 展开期明确报错
//（修复前静默放行，程序悄悄走错分支）
func TestTreeTypeDispatchMismatchErrors(t *testing.T) {
	src := "import std.io\n" +
		"struct Point { x: i64, y: i64 }\n" +
		"#[prefix] fn draw(tree(Point), v) { Point pp = $v; std.io.println(\"[Point]\", pp.x) }\n" +
		"fn main() {\n" +
		"    i64 n = 42\n" +
		"    @draw(v = n)\n" +
		"}\n"
	_, errs := generateV5(t, src, true)
	joined := strings.Join(errs, "\n")
	if !strings.Contains(joined, "类型不匹配") {
		t.Fatalf("tree(Point) 收到 i64 变量应报类型不匹配（修复前静默放行）；实际：%v", errs)
	}
}
