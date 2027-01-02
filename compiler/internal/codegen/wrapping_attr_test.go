package codegen

import (
	"strings"
	"testing"
)

// #[wrapping] 函数属性：本函数体内整数算术不发射 debug 溢出/窄化护栏
// （回绕语义），兄弟函数照旧受保护。
//
// 背景（std 自举）：哈希/CRC/PRNG/位运算的算法语义就是模 2^N 回绕，
// debug 护栏会把合法运算 abort 掉。属性把「无护栏」限定在单个函数，
// 不再需要整个构建切 --release 才能跑算法代码。
func TestWrappingAttributeDisablesArithmeticGuards(t *testing.T) {
	src := `#[wrapping]
fn wrap_add(a: u32, b: u32) -> u32 {
    return a + b
}

fn checked_add(a: u32, b: u32) -> u32 {
    return a + b
}

fn main() {
    wrap_add(1, 2)
    checked_add(1, 2)
}
`
	cCode := generateForTest(t, src)

	wrappingBody := extractFuncC(cCode, "wrap_add(")
	checkedBody := extractFuncC(cCode, "checked_add(")
	if wrappingBody == "" || checkedBody == "" {
		t.Fatalf("未找到目标函数定义：\n%s", cCode)
	}
	if strings.Contains(wrappingBody, "kaula_add_") {
		t.Errorf("#[wrapping] 函数体内仍发射溢出护栏：\n%s", wrappingBody)
	}
	if !strings.Contains(checkedBody, "kaula_add_") {
		t.Errorf("未标记 #[wrapping] 的函数应保留 debug 溢出护栏：\n%s", checkedBody)
	}
}

// #[wrapping] 同时关闭窄类型赋值截断护栏（与溢出检查同一开关）。
func TestWrappingAttributeDisablesNarrowTruncGuard(t *testing.T) {
	src := `#[wrapping]
fn wrap_to_u32(a: u64) -> u32 {
    u32 r = a
    return r
}

fn checked_to_u32(a: u64) -> u32 {
    u32 r = a
    return r
}

fn main() {
    wrap_to_u32(1)
    checked_to_u32(1)
}
`
	cCode := generateForTest(t, src)
	if strings.Contains(extractFuncC(cCode, "wrap_to_u32("), "kaula_trunc_chk_u32") {
		t.Errorf("#[wrapping] 函数不应发射窄化截断护栏：\n%s", cCode)
	}
	if !strings.Contains(extractFuncC(cCode, "checked_to_u32("), "kaula_trunc_chk_u32") {
		t.Errorf("普通函数应保留截断护栏：\n%s", cCode)
	}
}

// 属性作用域必须严格限制在被标记的函数内：退出函数后开关恢复，
// 否则 #[wrapping] 会“污染”后续所有函数（静默关闭全程序护栏）。
func TestWrappingAttributeScopeRestores(t *testing.T) {
	src := `#[wrapping]
fn first_wrap(a: u32, b: u32) -> u32 {
    return a + b
}

fn second_plain(a: u32, b: u32) -> u32 {
    return a + b
}

#[wrapping]
fn third_wrap(a: u32, b: u32) -> u32 {
    return a + b
}

fn fourth_plain(a: u32, b: u32) -> u32 {
    return a + b
}

fn main() {
    first_wrap(1, 2)
    second_plain(1, 2)
    third_wrap(1, 2)
    fourth_plain(1, 2)
}
`
	cCode := generateForTest(t, src)
	if strings.Contains(extractFuncC(cCode, "first_wrap("), "kaula_add_") {
		t.Errorf("first_wrap 应无护栏")
	}
	if !strings.Contains(extractFuncC(cCode, "second_plain("), "kaula_add_") {
		t.Errorf("second_plain 应恢复护栏（#[wrapping] 泄漏）")
	}
	if strings.Contains(extractFuncC(cCode, "third_wrap("), "kaula_add_") {
		t.Errorf("third_wrap 应无护栏")
	}
	if !strings.Contains(extractFuncC(cCode, "fourth_plain("), "kaula_add_") {
		t.Errorf("fourth_plain 应恢复护栏（#[wrapping] 泄漏）")
	}
}
