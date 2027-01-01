package codegen

import (
	"strings"
	"testing"
)

// 回归：返回本文件 struct **值** 的函数此前不出前置原型 → 同 TU 内
// 「先调用后定义」在 C 侧报 "call to undeclared function"（C99 无隐式声明）。
//
// 缺陷现场（std 自举 hash.kl 实测触发）：
//
//	struct Digest { d0: u64 }
//	pub fn use_d() -> u64 { Digest d = make_d(); return d.d0 }
//	fn make_d() -> Digest { Digest d; d.d0 = 7; return d }
//
// 修复：isUserDefinedType 对本文件 struct 值类型不再保守跳过
// （typedef 在 typeCode 中先于 forwardDecls 输出，原型引用安全）；
// 跨文件类型（localPubTypes）仍保守跳过。
func TestStructValueReturnGetsPrototype(t *testing.T) {
	src := `struct Digest {
    d0: u64
}

pub fn use_d() -> u64 {
    Digest d = make_d()
    return d.d0
}

fn make_d() -> Digest {
    Digest d
    d.d0 = 7
    return d
}

fn main() {
    use_d()
}
`
	cCode := generateForTest(t, src)

	// 原型必须出现在 make_d 定义之前（forwardDecls 区）
	proto := "Digest make_d();"
	protoIdx := strings.Index(cCode, proto)
	if protoIdx < 0 {
		t.Fatalf("缺少 struct 值返回函数的前置原型 %q：\n%s", proto, cCode)
	}
	defIdx := strings.Index(cCode, "Digest make_d(void) {")
	if defIdx < 0 {
		t.Fatalf("未找到 make_d 定义：\n%s", cCode)
	}
	if protoIdx > defIdx {
		t.Errorf("原型应在定义之前（proto=%d def=%d）", protoIdx, defIdx)
	}
}

// 值类型**参数**同样必须出原型（对称面：`fn f(d: Digest)`）。
func TestStructValueParamGetsPrototype(t *testing.T) {
	src := `struct Digest {
    d0: u64
}

pub fn consume() -> u64 {
    Digest d
    d.d0 = 9
    return sum_d(d)
}

fn sum_d(d: Digest) -> u64 {
    return d.d0
}

fn main() {
    consume()
}
`
	cCode := generateForTest(t, src)
	if !strings.Contains(cCode, "uint64_t sum_d(Digest d);") {
		t.Errorf("缺少 struct 值参数函数的前置原型：\n%s", cCode)
	}
}

// 指针参数/返回仍须出原型（本次改动不得破坏既有行为）。
func TestStructPointerReturnStillGetsPrototype(t *testing.T) {
	src := `struct Digest {
    d0: u64
}

pub fn use_p() -> u64 {
    Digest* p = make_p()
    return p.d0
}

fn make_p() -> Digest* {
    return null
}

fn main() {
    use_p()
}
`
	cCode := generateForTest(t, src)
	if !strings.Contains(cCode, "Digest* make_p();") {
		t.Errorf("缺少 struct 指针返回函数的原型：\n%s", cCode)
	}
}
