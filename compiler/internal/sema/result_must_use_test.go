package sema

// L1/L2 must_use 测试：错误值必须被消费，否则告警；可用 -Werror 升级为错误。

import (
	"strings"
	"testing"

	"kaula/internal/ast"
	"kaula/internal/errors"
	"kaula/internal/lexer"
	"kaula/internal/parser"
)

const resultDecl = `
enum Result { Ok(i64), Err(i64) }
fn might_fail(ok: bool) -> Result {
    if ok { return Result.Ok(42) }
    return Result.Err(-1)
}
`

func analyzeResultSource(src string) (*SemanticAnalyzer, *errors.ErrorCollector) {
	lx := lexer.NewLexer(src)
	p := parser.NewParser(lx)
	program := p.Parse()
	ec := errors.NewErrorCollector()
	sa := NewSemanticAnalyzerWithConfig("kaula/stdlib.json", ec)
	sa.Analyze(program)
	return sa, ec
}

func countCode(ec *errors.ErrorCollector, code string) int {
	n := 0
	for _, e := range ec.Errors() {
		if e.Code == code {
			n++
		}
	}
	return n
}

func TestResultMustUseDeclaredButUnused(t *testing.T) {
	sa, ec := analyzeResultSource(resultDecl + `
fn f() -> Result {
    Result r = might_fail(true)
    return Result.Ok(0)
}
`)
	_ = sa
	if got := countCode(ec, resultMustUseCode); got != 1 {
		t.Fatalf("未消费的 Result 变量应产生 1 条 result_must_use，实际 %d（错误 %d）", got, ec.ErrorCount())
	}
}

func TestResultMustUseConsumedByMatch(t *testing.T) {
	_, ec := analyzeResultSource(resultDecl + `
fn f() -> Result {
    Result r = might_fail(true)
    match r {
        Ok(v) => return Result.Ok(v),
        Err(e) => return Result.Err(e)
    }
    return Result.Ok(0)
}
`)
	if got := countCode(ec, resultMustUseCode); got != 0 {
		t.Fatalf("被 match 消费的 Result 不应告警，实际 %d", got)
	}
}

func TestResultMustUseBareCallDiscarded(t *testing.T) {
	_, ec := analyzeResultSource(resultDecl + `
fn f() -> Result {
    might_fail(true)
    return Result.Ok(0)
}
`)
	if got := countCode(ec, resultMustUseCode); got != 1 {
		t.Fatalf("丢弃 Result 调用应产生 1 条 result_must_use，实际 %d", got)
	}
}

func TestResultMustUseTryAssignIsClean(t *testing.T) {
	_, ec := analyzeResultSource(resultDecl + `
fn f() -> Result {
    v := might_fail(true)
    return Result.Ok(v)
}
`)
	if got := countCode(ec, resultMustUseCode); got != 0 {
		t.Fatalf(":= 天然消费错误，不应告警，实际 %d", got)
	}
}

func TestResultMustUseAutoUnused(t *testing.T) {
	_, ec := analyzeResultSource(resultDecl + `
fn f() -> Result {
    auto r = might_fail(true)
    return Result.Ok(0)
}
`)
	if got := countCode(ec, resultMustUseCode); got != 1 {
		t.Fatalf("auto 绑定的未消费 Result 应告警，实际 %d", got)
	}
}

func TestResultMustUseAttrExempt(t *testing.T) {
	_, ec := analyzeResultSource(resultDecl + `
fn f() -> Result {
    #[unused] Result r = might_fail(true)
    return Result.Ok(0)
}
`)
	if got := countCode(ec, resultMustUseCode); got != 0 {
		t.Fatalf("#[unused] 应豁免 must_use，实际 %d", got)
	}
}

func TestWerrorPromotesMustUseToError(t *testing.T) {
	lx := lexer.NewLexer(resultDecl + `
fn f() -> Result {
    Result r = might_fail(true)
    return Result.Ok(0)
}
`)
	p := parser.NewParser(lx)
	program := p.Parse()
	ec := errors.NewErrorCollector()
	ec.SetWerror(true)
	sa := NewSemanticAnalyzerWithConfig("kaula/stdlib.json", ec)
	sa.Analyze(program)
	found := 0
	for _, e := range ec.Errors() {
		if e.Code != resultMustUseCode {
			continue
		}
		found++
		if e.Type != errors.ErrorSemantic {
			t.Fatalf("-Werror 下 must_use 应提升为 ErrorSemantic，实际 %v", e.Type)
		}
		if !strings.Contains(e.Message, "错误值被丢弃") {
			t.Fatalf("提升后的诊断应保留 must_use 文案，实际 %q", e.Message)
		}
	}
	if found != 1 {
		t.Fatalf("应恰好有 1 条 must_use 诊断被提升，实际 %d", found)
	}
	if ec.WarningCount() != 0 {
		t.Fatalf("-Werror 下不应再有警告计数，实际 %d", ec.WarningCount())
	}
}

// 保证 ast 包被引用（将来扩展节点检查时使用），避免编译器优化掉 import。
var _ = ast.Position{}
