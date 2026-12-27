package codegen

import (
	"strings"
	"testing"
)

// $x.type 类型查询：宏体把实参静态类型物化为 string 字面量，
// 可用于 comptime 比较与按类型选分支（只查不参数化）。
func TestMacroTypeQueryMaterializesStaticType(t *testing.T) {
	src := "import std.io\n" +
		"#[prefix] fn Show(v) {\n" +
		"    std.io.println(comptime($v.type))\n" +
		"}\n" +
		"fn main() {\n" +
		"    i64 n = 42\n" +
		"    string s = \"hi\"\n" +
		"    f64 f = 1.5\n" +
		"    bool b = true\n" +
		"    @Show(v = n)\n" +
		"    @Show(v = s)\n" +
		"    @Show(v = f)\n" +
		"    @Show(v = b)\n" +
		"    @Show(v = 77)\n" +
		"}\n"
	cCode, errs := generateV5(t, src, false)
	if len(errs) > 0 {
		t.Fatalf("编译错误：%v\n生成代码：\n%s", errs, cCode)
	}
	for _, want := range []string{"i64", "string", "f64", "bool"} {
		if !strings.Contains(cCode, ".sso=\""+want+"\"") {
			t.Errorf("缺少实参类型 %q 的字面量；生成代码：\n%s", want, cCode)
		}
	}
	if strings.Contains(cCode, ".type") {
		t.Fatalf("$x.type 必须物化为字符串，不能残留 C 成员访问；生成代码：\n%s", cCode)
	}
}

// 按实参类型选分支：comptime 条件在生成期求值，只生成命中分支。
func TestMacroTypeBranchPrunedAtCompileTime(t *testing.T) {
	src := "import std.io\n" +
		"#[prefix] fn Pick(v) {\n" +
		"    if comptime($v.type == \"i64\") {\n" +
		"        std.io.println(\"PICK_INT\")\n" +
		"    } else {\n" +
		"        std.io.println(\"PICK_OTHER\")\n" +
		"    }\n" +
		"}\n" +
		"fn main() {\n" +
		"    i64 n = 1\n" +
		"    string s = \"hi\"\n" +
		"    @Pick(v = n)\n" +
		"    @Pick(v = s)\n" +
		"}\n"
	cCode, errs := generateV5(t, src, false)
	if len(errs) > 0 {
		t.Fatalf("编译错误：%v\n生成代码：\n%s", errs, cCode)
	}
	if !strings.Contains(cCode, "PICK_INT") || !strings.Contains(cCode, "PICK_OTHER") {
		t.Fatalf("两个调用点应分别命中不同分支；生成代码：\n%s", cCode)
	}
	// 分支剔除：生成代码里不应保留以 Kwla string 比较为条件的 C if
	for _, pat := range []string{"== ((String){.len=3, .sso=\"i64\"})", ".type =="} {
		if strings.Contains(cCode, pat) {
			t.Fatalf("comptime 条件应被剔除，残留 %q；生成代码：\n%s", pat, cCode)
		}
	}
}

// 展开错误两层定位：错误同时带宏定义处与调用点处。
func TestMacroExpansionErrorHasDefinitionAndCallSite(t *testing.T) {
	src := "import std.io\n" +
		"#[prefix] fn NeedInt(v: i64) {\n" +
		"    std.io.println($v)\n" +
		"}\n" +
		"fn main() {\n" +
		"    @NeedInt(v = \"text\")\n" +
		"}\n"
	_, errs := generateV5(t, src, true)
	if len(errs) == 0 {
		t.Fatal("期望产生展开错误")
	}
	msg := errs[0]
	if !strings.Contains(msg, "展开定位栈") || !strings.Contains(msg, "宏 'NeedInt'") {
		t.Fatalf("错误应附展开定位栈：%s", msg)
	}
	if !strings.Contains(msg, "定义") || !strings.Contains(msg, "调用点") {
		t.Fatalf("定位栈应同时含宏定义处与调用点处：%s", msg)
	}
	if !strings.Contains(msg, "定义 2:1") || !strings.Contains(msg, "调用点 6:6") {
		t.Fatalf("定位应指向真实行号（定义 2:1 / 调用 6:6）：%s", msg)
	}
}

// 嵌套宏错误：栈里保留内层 + 外层两帧，各自带定义/调用点。
func TestMacroExpansionNestedErrorStack(t *testing.T) {
	src := "import std.io\n" +
		"#[prefix] fn Inner(v: i64) {\n" +
		"    std.io.println($v)\n" +
		"}\n" +
		"#[prefix] fn Outer(x) {\n" +
		"    @Inner(v = $x)\n" +
		"}\n" +
		"fn main() {\n" +
		"    @Outer(x = \"bad\")\n" +
		"}\n"
	_, errs := generateV5(t, src, true)
	if len(errs) == 0 {
		t.Fatal("期望产生嵌套展开错误")
	}
	msg := errs[0]
	if strings.Count(msg, "宏 '") != 2 {
		t.Fatalf("嵌套错误应保留两层展开帧（Inner + Outer）：%s", msg)
	}
	if !strings.Contains(msg, "'Inner'") || !strings.Contains(msg, "'Outer'") {
		t.Fatalf("两层帧应分别是 Inner 与 Outer：%s", msg)
	}
}
