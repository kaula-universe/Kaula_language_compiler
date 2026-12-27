package codegen

import (
	"strings"
	"testing"
)

// KBUG_DEFAULT_CTOR_MISSING：类没有显式构造函数时，调用点 `Point()`
// 会生成 Point_new() 调用，但既无定义也无原型 → clang 报
// "call to undeclared function 'Point_new'"（C99 无隐式声明）。
// 修复：无显式构造函数时合成零参默认构造（零初始化 + 接口初始化 + 返回 self）。
func TestDefaultConstructorSynthesized(t *testing.T) {
	src := "import std.io\n" +
		"class Point {\n" +
		"    x: i64\n" +
		"    y: i64\n" +
		"    fn get_x() i64 { return self.x }\n" +
		"}\n" +
		"fn main() {\n" +
		"    Point p = Point()\n" +
		"    p.x = 3\n" +
		"    std.io.println(p.get_x())\n" +
		"}\n"
	cCode, errs := generateV5(t, src, false)
	if len(errs) > 0 {
		t.Fatalf("编译错误：%v\n生成代码：\n%s", errs, cCode)
	}
	if !strings.Contains(cCode, "Point* Point_new()") {
		t.Fatalf("应合成默认构造函数 Point_new(void)；生成代码：\n%s", cCode)
	}
}
