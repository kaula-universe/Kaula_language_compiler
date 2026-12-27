package codegen

// 回归：表达式级结构宏里，模板局部变量的 survivor 回收边界。
//
// 语句表达式 `({ ... })` 内的局部变量只在该表达式内可见，因此：
//   - 局部变量的回收必须留在表达式内部，不能落到调用方作用域的块尾；
//   - 返回值若就是某个局部变量，其所有权随返回值交给调用方，不能在表达式
//     内被回收（否则调用方拿到已释放对象）；
//   - 返回值若是从局部变量派生的值（q[0]、p+1），值已被提升到临时变量，
//     局部变量应照常在表达式内回收，避免泄漏。
//
// 这些用例直接断言生成的 C 文本，因为缺陷只体现在"回收代码落在哪一侧"。

import (
	"strings"
	"testing"

	"kaula/internal/config"
	"kaula/internal/lexer"
	"kaula/internal/parser"
	"kaula/internal/sema"
)

// macroExprC 解析 + 语义 + 生成，返回完整 C 源码。
func macroExprC(t *testing.T, src string) string {
	t.Helper()
	p := parser.NewParser(lexer.NewLexer(src))
	prog := p.Parse()
	if p.HasErrors() {
		t.Fatalf("parse errors: %v", p.GetErrorCollector().Errors())
	}
	sa := sema.NewSemanticAnalyzer()
	sa.Analyze(prog)
	cg := NewCodeGenerator(config.DefaultConfig())
	c := cg.Generate(prog)
	if len(cg.Errors()) > 0 {
		t.Fatalf("生成失败: %v", cg.Errors())
	}
	return c
}

// splitMacroStmtExpr 把 main 函数体里的语句表达式拆成"表达式内"与"表达式后"
// 两段，便于断言回收代码落在哪一侧。
func splitMacroStmtExpr(t *testing.T, body string) (inside, after string) {
	t.Helper()
	open := strings.Index(body, "({")
	close := strings.LastIndex(body, "})")
	if open < 0 || close < open {
		t.Fatalf("main 函数体里找不到语句表达式：\n%s", body)
	}
	return body[open : close+2], body[close+2:]
}

// 指针返回值：宏局部变量 __kaula_m1_p 只在 ({...}) 内声明，回收不得落到外部；
// 返回值逃逸给 a 后仅由调用方释放一次。
func TestMacroExprPointerReturnReclaimStaysInside(t *testing.T) {
	src := `
#[prefix]
fn AllocZeroed(n: i64) -> i32* {
    i32* p = as<i32*>(std.memory.kmm_v4_calloc($n, 4))
    p
}

fn main() {
    i32* a = @AllocZeroed(n = 16)
    println(a[0])
}`
	body := survivorFuncBody(t, macroExprC(t, src), "main")
	inside, after := splitMacroStmtExpr(t, body)

	if !strings.Contains(inside, "__typeof__(__kaula_m1_p) __kaula_macro_ret") {
		t.Fatalf("返回值应先提升到临时变量，表达式内实际：\n%s", inside)
	}
	if strings.Contains(after, "__kaula_m1_p") {
		t.Fatalf("宏局部变量 %s 的回收/引用落到了语句表达式外：\n%s", "__kaula_m1_p", after)
	}
	if n := strings.Count(after, "kmm_v4_survivor_free(a)"); n != 1 {
		t.Fatalf("返回值 a 应由调用方释放恰好一次，实际 %d 次：\n%s", n, after)
	}
}

// 多局部变量：返回的 p 逃逸，非返回的 q 必须在表达式内回收。
func TestMacroExprNonEscapeLocalReclaimedInside(t *testing.T) {
	src := `
#[prefix]
fn Pair(n: i64) -> i32* {
    i32* q = as<i32*>(std.memory.kmm_v4_calloc($n, 4))
    i32* p = as<i32*>(std.memory.kmm_v4_calloc($n, 4))
    q[0] = 7
    p
}

fn main() {
    i32* a = @Pair(n = 16)
    println(a[0])
}`
	body := survivorFuncBody(t, macroExprC(t, src), "main")
	inside, after := splitMacroStmtExpr(t, body)

	if !strings.Contains(inside, "kmm_v4_survivor_free(__kaula_m1_q)") {
		t.Fatalf("非逃逸局部变量 q 应在表达式内回收：\n%s", inside)
	}
	if !strings.Contains(inside, "assign-escaped") || !strings.Contains(inside, "__kaula_m1_p") {
		t.Fatalf("返回值 p 应跳过表达式内回收：\n%s", inside)
	}
	if strings.Contains(after, "__kaula_m1_q") || strings.Contains(after, "__kaula_m1_p") {
		t.Fatalf("宏局部变量不应出现在语句表达式外：\n%s", after)
	}
}

// 派生值返回：q[0] 只取标量值，q 仍应在表达式内回收，不能被误判成逃逸而泄漏。
func TestMacroExprDerivedValueReclaimsLocal(t *testing.T) {
	src := `
#[prefix]
fn ScalarFrom(p: i64) -> i64 {
    i32* q = as<i32*>(std.memory.kmm_v4_calloc(16, 4))
    q[0] = $p
    q[0]
}

fn main() {
    i64 v = @ScalarFrom(p = 9)
    println(v)
}`
	body := survivorFuncBody(t, macroExprC(t, src), "main")
	inside, after := splitMacroStmtExpr(t, body)

	if !strings.Contains(inside, "__typeof__(__kaula_m1_q[0]) __kaula_macro_ret") {
		t.Fatalf("派生值应先提升到临时变量：\n%s", inside)
	}
	if !strings.Contains(inside, "kmm_v4_survivor_free(__kaula_m1_q)") {
		t.Fatalf("派生值返回时局部变量 q 仍应回收，避免泄漏：\n%s", inside)
	}
	if strings.Contains(inside, "skip survivor_free for __kaula_m1_q") {
		t.Fatalf("q 不应被误判为逃逸而跳过回收：\n%s", inside)
	}
	if strings.Contains(after, "__kaula_m1_q") {
		t.Fatalf("宏局部变量不应出现在语句表达式外：\n%s", after)
	}
}

// String 返回值：与指针同样遵循"表达式内不回收返回值、调用方回收一次"。
func TestMacroExprStringReturnReclaimStaysInside(t *testing.T) {
	src := `
#[prefix]
fn MakeStr() -> string {
    string s = "hello world this is long enough to heap"
    s
}

fn main() {
    string v = @MakeStr()
    println(v)
}`
	body := survivorFuncBody(t, macroExprC(t, src), "main")
	inside, after := splitMacroStmtExpr(t, body)

	if !strings.Contains(inside, "__typeof__(__kaula_m1_s) __kaula_macro_ret") {
		t.Fatalf("String 返回值应先提升到临时变量：\n%s", inside)
	}
	if strings.Contains(after, "__kaula_m1_s") {
		t.Fatalf("宏局部变量 s 的回收不应落到语句表达式外：\n%s", after)
	}
	if n := strings.Count(after, "string_survivor_free(v)"); n != 1 {
		t.Fatalf("返回值 v 应由调用方释放恰好一次，实际 %d 次：\n%s", n, after)
	}
}
