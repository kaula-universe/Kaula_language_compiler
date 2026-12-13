package parser_test

import (
	"testing"

	"kaula/internal/ast"
	"kaula/internal/lexer"
	"kaula/internal/parser"
)

// KBUG_TREE_BODY_SECOND_STMT 回归：
// parseTreeStatementIterative 的 body 循环在每条语句后多做了一次无条件
// nextToken()，吞掉下一条语句的首个 token。表现为：
//
//	tree twice {
//	    std.io.println("a")
//	    std.io.println("b")   // 第二条被解析成 io.println —— `std` 被吞
//	}
//
// sema 报 undefined_variable 'io'；若第二条是 `n * 2` 这类表达式，
// 则代码生成产出残缺 C（如 `*2;`）在 clang 阶段崩溃。
// 修复：与 parseBlockStatementIterative 的循环约定一致——
// parseStatementIterative 返回后 curTok 已停在语句末尾，不再额外推进。
func parseTreeBodySrc(t *testing.T, src string) *ast.Program {
	t.Helper()
	lx := lexer.NewLexer(src)
	p := parser.NewParser(lx)
	prog := p.Parse()
	if n := p.GetErrorCollector().ErrorCount(); n != 0 {
		for _, e := range p.GetErrorCollector().Errors() {
			t.Logf("parse error %d:%d %s", e.Line, e.Column, e.Message)
		}
		t.Fatalf("解析产生 %d 个错误", n)
	}
	return prog
}

func firstTreeStatement(t *testing.T, prog *ast.Program) *ast.TreeStatement {
	t.Helper()
	var walk func(stmts []ast.Statement) *ast.TreeStatement
	walk = func(stmts []ast.Statement) *ast.TreeStatement {
		for _, s := range stmts {
			switch n := s.(type) {
			case *ast.TreeStatement:
				return n
			case *ast.FunctionStatement:
				if r := walk(n.Body); r != nil {
					return r
				}
			case *ast.BlockStatement:
				if r := walk(n.Statements); r != nil {
					return r
				}
			}
		}
		return nil
	}
	if ts := walk(prog.Statements); ts != nil {
		return ts
	}
	t.Fatal("程序中没有 tree 语句")
	return nil
}

// 逐段下钻 MemberAccessExpression，返回从外到内的 Member 名链
func memberChain(e ast.Expression) []string {
	var chain []string
	for {
		ma, ok := e.(*ast.MemberAccessExpression)
		if !ok {
			if id, isId := e.(*ast.Identifier); isId {
				chain = append(chain, id.Name)
			}
			return chain
		}
		chain = append(chain, ma.Member)
		e = ma.Object
	}
}

// TestTreeBodySecondStatementKeepsLeadingToken：tree 体第二条语句的
// 首个 token 不再被吞，`std.io.println` 完整保留三层限定链。
func TestTreeBodySecondStatementKeepsLeadingToken(t *testing.T) {
	src := "fn main() {\n" +
		"    tree twice {\n" +
		"        std.io.println(\"a\")\n" +
		"        std.io.println(\"b\")\n" +
		"    }\n" +
		"}\n"
	prog := parseTreeBodySrc(t, src)
	ts := firstTreeStatement(t, prog)
	if len(ts.Body) != 2 {
		t.Fatalf("tree 体应有 2 条语句，实际 %d 条", len(ts.Body))
	}
	for i := range ts.Body {
		es, ok := ts.Body[i].(*ast.ExpressionStatement)
		if !ok {
			t.Fatalf("第 %d 条语句不是 ExpressionStatement，是 %T", i+1, ts.Body[i])
		}
		call, ok := es.Expression.(*ast.CallExpression)
		if !ok {
			t.Fatalf("第 %d 条语句不是调用表达式，是 %T", i+1, es.Expression)
		}
		// memberChain 从最外层 Member 开始：println → io → std
		got := memberChain(call.Function)
		if len(got) != 3 || got[0] != "println" || got[1] != "io" || got[2] != "std" {
			t.Errorf("第 %d 条语句限定链 = %v，期望 [println io std]（std.io.println）", i+1, got)
		}
	}
}

// TestTreeBodyMixedStatements：多语句混合（赋值 / while / 调用）时
// 每条语句的完整结构都不被破坏。
func TestTreeBodyMixedStatements(t *testing.T) {
	src := "fn main() {\n" +
		"    tree twice {\n" +
		"        n = n - 1\n" +
		"        while n > 0 { n = n - 1 }\n" +
		"        std.io.println(n)\n" +
		"    }\n" +
		"}\n"
	prog := parseTreeBodySrc(t, src)
	ts := firstTreeStatement(t, prog)
	if len(ts.Body) != 3 {
		t.Fatalf("tree 体应有 3 条语句，实际 %d 条", len(ts.Body))
	}
	// 第 1 条：赋值表达式
	if _, ok := ts.Body[0].(*ast.ExpressionStatement); !ok {
		t.Errorf("第 1 条应为表达式语句，实际 %T", ts.Body[0])
	}
	// 第 2 条：while 语句
	if _, ok := ts.Body[1].(*ast.WhileStatement); !ok {
		t.Errorf("第 2 条应为 while 语句，实际 %T", ts.Body[1])
	}
	// 第 3 条：std.io.println 完整限定链
	es, ok := ts.Body[2].(*ast.ExpressionStatement)
	if !ok {
		t.Fatalf("第 3 条应为表达式语句，实际 %T", ts.Body[2])
	}
	call, ok := es.Expression.(*ast.CallExpression)
	if !ok {
		t.Fatalf("第 3 条应为调用表达式，实际 %T", es.Expression)
	}
	got := memberChain(call.Function)
	if len(got) != 3 || got[0] != "println" || got[1] != "io" || got[2] != "std" {
		t.Errorf("第 3 条语句限定链 = %v，期望 [println io std]（std.io.println）", got)
	}
}

// TestPrefixVarTypeQueryPostfix：$x.type 必须解析成
// MemberAccess(Identifier{IsPrefixVar:true}, "type")，而不是在 $x 处
// 提前 return 导致 `expected ')' got DOT/TYPE`。
func TestPrefixVarTypeQueryPostfix(t *testing.T) {
	src := "fn main() {\n" +
		"    i64 n = 1\n" +
		"    #[prefix] fn Show(v) { std.io.println(comptime($v.type)) }\n" +
		"    @Show(v = n)\n" +
		"}\n"
	prog := parseTreeBodySrc(t, src)
	fn := funcBodyNamed(t, prog, "Show")
	if len(fn) != 1 {
		t.Fatalf("Show 模板体应有 1 条语句，实际 %d", len(fn))
	}
	es, ok := fn[0].(*ast.ExpressionStatement)
	if !ok {
		t.Fatalf("Show 模板体语句类型 %T", fn[0])
	}
	call, ok := es.Expression.(*ast.CallExpression)
	if !ok {
		t.Fatalf("Show 模板体应为调用表达式，实际 %T", es.Expression)
	}
	if len(call.Args) != 1 {
		t.Fatalf("println 实参数量 %d", len(call.Args))
	}
	ce, ok := call.Args[0].(*ast.ComptimeExpression)
	if !ok {
		t.Fatalf("第一个实参应为 comptime，实际 %T", call.Args[0])
	}
	ma, ok := ce.Inner.(*ast.MemberAccessExpression)
	if !ok || ma.Member != "type" {
		t.Fatalf("comptime 内部应为 .type 成员访问，实际 %T %+v", ce.Inner, ce.Inner)
	}
	id, ok := ma.Object.(*ast.Identifier)
	if !ok || !id.IsPrefixVar || id.Name != "v" {
		t.Fatalf(".type 的对象应为 $v，实际 %T %+v", ma.Object, ma.Object)
	}
}

func funcBodyNamed(t *testing.T, prog *ast.Program, name string) []ast.Statement {
	t.Helper()
	var walk func([]ast.Statement) []ast.Statement
	walk = func(stmts []ast.Statement) []ast.Statement {
		for _, s := range stmts {
			switch n := s.(type) {
			case *ast.FunctionStatement:
				if n.Name == name {
					return n.Body
				}
				if r := walk(n.Body); r != nil {
					return r
				}
			case *ast.BlockStatement:
				if r := walk(n.Statements); r != nil {
					return r
				}
			}
		}
		return nil
	}
	if body := walk(prog.Statements); body != nil {
		return body
	}
	t.Fatalf("找不到函数 %s", name)
	return nil
}
