package codegen

import (
	"strings"
	"testing"

	"kaula/internal/config"
	"kaula/internal/sema"
)

// KBUG_SOR_DOWHILE_BREAK：scope 模式 do-while(0) KMM 区间内的 break/continue
// 必须改写为「逐层补 kmm_v4_scope_pop + goto 目标标签」，否则会命中
// do-while(0) 而不是外层循环——跳过 scope_pop（作用域栈泄漏）且跳过区间内
// 剩余语句（循环条件永不推进 → 死循环，实测 3GB 级内存增长）。

// sorGenerate 走 parse → sema → codegen（--sor 流程）
func sorGenerate(t *testing.T, src string) (string, []string) {
	t.Helper()
	prog := parse(src)
	analyzer := sema.NewSemanticAnalyzer()
	analyzer.Analyze(prog)
	cfg := config.DefaultConfig()
	cfg.SOR = true
	cg := NewCodeGenerator(cfg)
	cCode := cg.Generate(prog)
	return cCode, cg.Errors()
}

// 直接单元测试：scope 模式（fnMark 空）下，循环体 do-while 区间内的
// break/continue 改写为「逐层补 pop + goto 目标标签」
func TestSORDoWhileBreak_Rewritten(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.SOR = true
	cg := NewCodeGenerator(cfg)
	cg.userFuncNames = map[string]bool{}
	brk, cont := cg.PushKMMJump("loop", 0)
	if brk == "" || cont == "" {
		t.Fatalf("应返回 break/continue 目标标签")
	}
	cg.EnterKMMScope() // 模拟循环体的 do-while(0) 区间
	breakCode, ok := cg.RewriteBreakStatement()
	if !ok || !strings.Contains(breakCode, "kmm_v4_scope_pop();") || !strings.Contains(breakCode, "goto "+brk+";") {
		t.Fatalf("break 应改写为补 pop + goto %s；实际：%q", brk, breakCode)
	}
	contCode, ok := cg.RewriteContinueStatement()
	if !ok || !strings.Contains(contCode, "goto "+cont+";") {
		t.Fatalf("continue 应改写为 goto %s；实际：%q", cont, contCode)
	}
	// 嵌套区间：深度 2 → 补两层 pop
	cg.EnterKMMScope()
	nested, ok := cg.RewriteBreakStatement()
	if !ok || strings.Count(nested, "kmm_v4_scope_pop();") != 2 {
		t.Fatalf("双层区间应补两次 pop；实际：%q", nested)
	}
	cg.PopKMMJump()
	cg.PopKMMJump()
	cg.PopKMMJump()
}

// mark 模式（递归环内函数）：KMM 区间是裸块，绝不改写
func TestKMMJumpRewrite_MarkModeUntouched(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.SOR = true
	cg := NewCodeGenerator(cfg)
	cg.userFuncNames = map[string]bool{}
	cg.PushKMMJump("loop", 0)
	cg.SetKMMUseMark(true)
	cg.kmmFnMark = "__kmm_fnmark"
	cg.EnterKMMScope()
	if _, ok := cg.RewriteBreakStatement(); ok {
		t.Fatalf("mark 模式（裸块）不应改写 break")
	}
	cg.PopKMMJump()
}

// 无区间（pops == 0）→ 不改写，普通 break 语义正确
func TestKMMJumpRewrite_NoScopeNoRewrite(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.SOR = true
	cg := NewCodeGenerator(cfg)
	cg.userFuncNames = map[string]bool{}
	cg.PushKMMJump("loop", 0)
	if _, ok := cg.RewriteBreakStatement(); ok {
		t.Fatalf("目标与语句之间无 do-while 区间时不应改写")
	}
	if _, ok := cg.RewriteContinueStatement(); ok {
		t.Fatalf("目标与语句之间无 do-while 区间时不应改写 continue")
	}
	cg.PopKMMJump()
}

// 无分配的循环体（裸块）→ 普通 break 语义正确，不改写
func TestSORDoWhileBreak_PlainBreakUnchanged(t *testing.T) {
	src := "fn main() {\n" +
		"    i64 j = 0\n" +
		"    while j < 50 {\n" +
		"        if j == 10 {\n" +
		"            break\n" +
		"        }\n" +
		"        j = j + 1\n" +
		"    }\n" +
		"    std.io.println(\"done\")\n" +
		"}\n"
	cCode, errs := sorGenerate(t, src)
	if len(errs) > 0 {
		t.Fatalf("编译错误：%v\n生成代码：\n%s", errs, cCode)
	}
	if strings.Contains(cCode, "scope-aware jump") {
		t.Fatalf("裸块内的 break 不应改写；生成代码：\n%s", cCode)
	}
	if !strings.Contains(cCode, "break;") {
		t.Fatalf("应保留普通 break；生成代码：\n%s", cCode)
	}
}


// continue 同样改写，且标签放在循环收口（条件重新求值之前）
