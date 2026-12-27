package codegen

import (
	"strings"
	"testing"

	"kaula/internal/ast"
)

// 回归：类方法跨文件（多 TU）调用时，方法定义必须是外部链接，且
// 接口头登记的原型必须含完整形参。
//
// 两个独立 bug 曾在 ml 库构建时一起爆出：
//   1. 类方法定义/前向声明统一用 static inline（内部链接），符号不出现在
//      .o 外部符号表，跨文件调用处链接期 undefined reference；
//   2. registerTUStatic 登记接口头原型时只写到 "self" 就截断，丢掉全部
//      形参，导致接口头里的原型与定义处签名冲突（重复声明、参数不匹配）。
func TestCrossTUMethodLinkagePrefix(t *testing.T) {
	tg := NewTypeGenerator(newCodeGeneratorForTest(t))

	// 单 TU：保持 static inline（内部链接，允许激进内联、避免符号污染）。
	if got := tg.methodLinkagePrefix(); got != "static inline " {
		t.Fatalf("单 TU 模式 methodLinkagePrefix() = %q, 期望 %q", got, "static inline ")
	}

	// 多 TU：外部链接（无 static），跨文件可引用。
	tg.codegen.tuMode = "split"
	if got := tg.methodLinkagePrefix(); got != "" {
		t.Fatalf("多 TU 模式 methodLinkagePrefix() = %q, 期望空（外部链接）", got)
	}
}

func TestCrossTUMethodFullParamSignature(t *testing.T) {
	cg := newCodeGeneratorForTest(t)
	cg.tuMode = "split"
	tg := NewTypeGenerator(cg)

	m := &ast.MethodStatement{
		Name:       "add",
		Params:     []*ast.Param{{Name: "n", Type: "i32"}, {Name: "m", Type: "i32"}},
		ReturnType: "i32",
		Body:       nil,
	}

	out := tg.GenerateMethodStatement("Calc", m)

	// 定义处必须是外部链接（无 static inline）。
	if strings.Contains(out, "static inline") {
		t.Fatalf("多 TU 模式方法定义不应含 static inline，输出:\n%s", out)
	}
	// 定义处签名含完整形参。
	if !strings.Contains(out, "Calc_add(Calc* self, int32_t n, int32_t m)") {
		t.Fatalf("方法定义签名丢失形参，输出:\n%s", out)
	}

	// 接口头登记的原型也必须含完整形参。
	found := false
	for _, s := range cg.tuClassStatics {
		if strings.Contains(s, "Calc_add(Calc* self, int32_t n, int32_t m);") {
			found = true
		}
	}
	if !found {
		t.Fatalf("接口头原型丢失形参，tuClassStatics = %v", cg.tuClassStatics)
	}
}
