package codegen

import (
	"strings"
	"testing"
)

// KBUG_TREE_BODY_SECOND_STMT / KBUG_TREE_BODY_BARE_PARAM 回归：
//
// 1. tree 体语句循环此前在每条语句后多做一次 nextToken()（解析器），
//    吞掉下一条语句的首个 token：tree 体第 2 条语句的 `std.io.println`
//    被解析成 `io.println`。
// 2. tree 体内对已声明宏参数的裸名引用（不带 $）此前不做参数绑定，
//    调用点内联展开时裸名原样落进 C——`m * 2` 在外层无同名变量时
//    生成 `m * 2;`，clang 报 unary '*'。
//
// 修复后：多语句 tree 体完整解析；裸参数名与 $参数 一样绑定到实参。
func TestTreeBodySecondStatementAndBareParamBinding(t *testing.T) {
	src := "import std.io\n" +
		"#[prefix] fn scoped(m: i64) {\n" +
		"    tree scoped {\n" +
		"        std.io.println(\"a\")\n" +
		"        m * 2\n" +
		"        std.io.println(\"b\")\n" +
		"    }\n" +
		"}\n" +
		"fn main() {\n" +
		"    @scoped(m = 5)\n" +
		"}\n"
	cCode, errs := generateV5(t, src, false)
	if len(errs) > 0 {
		t.Fatalf("编译错误：%v\n生成代码：\n%s", errs, cCode)
	}
	// 三条语句都必须展开（修复前第 2/3 条的 `std` 被解析器吞掉）；
	// 函数形态与内联展开各出现一次
	if strings.Count(cCode, "\"a\"") < 1 || strings.Count(cCode, "\"b\"") < 1 {
		t.Fatalf("tree 体两条 println 都应完整展开；生成代码：\n%s", cCode)
	}
	// 裸参数名 m 必须绑定到实参 5（修复前原样落进 C：m * 2）
	if !strings.Contains(cCode, "(int64_t)(5)") {
		t.Fatalf("裸参数名 m 应绑定到实参 5；生成代码：\n%s", cCode)
	}
}

// tree 体内的模板本地变量与裸参数引用可以混用：
// 本地变量走 alpha 重命名（__kaula_m*），参数走绑定，互不污染。
func TestTreeBodyLocalAndParamCoexist(t *testing.T) {
	src := "import std.io\n" +
		"#[prefix] fn calc(m: i64) {\n" +
		"    tree calc {\n" +
		"        i64 k = m * 2\n" +
		"        std.io.println(k)\n" +
		"        std.io.println(m)\n" +
		"    }\n" +
		"}\n" +
		"fn main() {\n" +
		"    @calc(m = 21)\n" +
		"}\n"
	cCode, errs := generateV5(t, src, false)
	if len(errs) > 0 {
		t.Fatalf("编译错误：%v\n生成代码：\n%s", errs, cCode)
	}
	if !strings.Contains(cCode, "__kaula_m") {
		t.Fatalf("tree 体本地变量应被 alpha 重命名；生成代码：\n%s", cCode)
	}
	// 两处 m 引用（k 的初值与 println 实参）都绑定到实参 21
	if strings.Count(cCode, "(int64_t)(21)") < 2 {
		t.Fatalf("裸参数 m 的所有引用都应绑定到实参 21；生成代码：\n%s", cCode)
	}
}

// KBUG_TREE_BODY_DOLLAR_PARAM 回归：tree 体内 `$参数` 形式（带 $）此前被
// rewriteTreeExpr 的 `!id.IsPrefixVar` 条件排除，调用点内联展开时 `$n` 原样
// 落进 C（`n * 2;`），gcc 报 unknown type name 'n'。与裸名形式行为不一致，
// 违背文档「两种等价写法」的承诺。
//
// 修复后：`$参数` 与裸名在 tree 体内走同一套参数表绑定。
func TestTreeBodyDollarParamBinding(t *testing.T) {
	src := "import std.io\n" +
		"#[prefix] fn draw(m: i64) {\n" +
		"    tree draw {\n" +
		"        $m * 2\n" +
		"        std.io.println(\"x\")\n" +
		"    }\n" +
		"}\n" +
		"fn main() {\n" +
		"    @draw(m = 5)\n" +
		"}\n"
	cCode, errs := generateV5(t, src, false)
	if len(errs) > 0 {
		t.Fatalf("编译错误：%v\n生成代码：\n%s", errs, cCode)
	}
	// $参数 m 必须绑定到实参 5（修复前原样落进 C：m * 2）
	if !strings.Contains(cCode, "(int64_t)(5)") {
		t.Fatalf("$参数 m 应绑定到实参 5；生成代码：\n%s", cCode)
	}
	// 不得残留裸 m 引用（漏绑特征：`m * 2` 原样落进 C）
	if strings.Contains(cCode, "m * 2") {
		t.Fatalf("$参数 m 漏绑，生成代码残留裸 m；生成代码：\n%s", cCode)
	}
}
