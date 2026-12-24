package opt

import (
	"strings"
	"testing"

	"kaula/internal/ast"
)

func bin(left ast.Expression, op string, right ast.Expression) *ast.BinaryExpression {
	return &ast.BinaryExpression{Left: left, Operator: op, Right: right}
}

func decl(name, typ string, val ast.Expression) *ast.VariableDeclaration {
	return &ast.VariableDeclaration{Name: name, Type: typ, Value: val}
}

func whileCond(cond ast.Expression, body ...ast.Statement) *ast.WhileStatement {
	return &ast.WhileStatement{Condition: cond, Body: body}
}

func exprStmt(e ast.Expression) *ast.ExpressionStatement {
	return &ast.ExpressionStatement{Expression: e}
}

func fnWithBody(name string, body ...ast.Statement) *ast.FunctionStatement {
	return &ast.FunctionStatement{Name: name, Body: body}
}

func runLICM(p *ast.Program, allowArith bool) Result {
	opts := DefaultOptions()
	opts.LICMAllowArithmetic = allowArith
	return OptimizeProgram(p, opts)
}

// 1. 纯不变量比较外提到 while 前；同一表达式只提一次；循环变量不被误提。
func TestLICMHoistsInvariantComparison(t *testing.T) {
	// while (i < mask & 7) { sum = sum + (mask & 7) }
	invariant := bin(idn("mask"), "&", lit(7))
	cond := bin(idn("i"), "<", invariant)
	incI := exprStmt(bin(idn("i"), "=", bin(idn("i"), "+", lit(1))))
	body := exprStmt(bin(bin(idn("sum"), "=", idn("sum")), "+", bin(idn("mask"), "&", lit(7))))
	prog := &ast.Program{Statements: []ast.Statement{
		fnWithBody("f", decl("i", "i64", lit(0)), decl("mask", "i64", lit(255)),
			decl("sum", "i64", lit(0)), whileCond(cond, incI, body)),
	}}
	res := runLICM(prog, false)
	if res.LICMHoisted != 2 {
		t.Fatalf("期望外提 2 处，实际 %d", res.LICMHoisted)
	}
	fn := prog.Statements[0].(*ast.FunctionStatement)
	// 最后一条之前应是 2 条 __kaula_licm_ 声明
	first, ok := fn.Body[len(fn.Body)-2].(*ast.VariableDeclaration)
	if !ok || !strings.HasPrefix(first.Name, "__kaula_licm_") {
		t.Fatalf("while 前应有 LICM 声明，实际 %T %+v", fn.Body[len(fn.Body)-2], fn.Body[len(fn.Body)-2])
	}
	if first.Type != "__auto_type" || !first.IsAuto {
		t.Fatalf("LICM 声明应为 __auto_type，实际 %+v", first)
	}
	w := fn.Body[len(fn.Body)-1].(*ast.WhileStatement)
	c, ok := w.Condition.(*ast.BinaryExpression)
	if !ok || c.Operator != "<" {
		t.Fatalf("循环条件应保持形态，实际 %+v", w.Condition)
	}
	if _, ok := c.Right.(*ast.Identifier); !ok {
		t.Fatalf("循环条件右侧应替换为临时标识符，实际 %+v", c.Right)
	}
}

// 2. 循环内被赋值的操作数绝不外提。
func TestLICMRejectsModifiedOperand(t *testing.T) {
	invariant := bin(idn("k"), "&", lit(7))
	body := exprStmt(bin(idn("k"), "=", bin(idn("k"), "+", lit(1))))
	prog := &ast.Program{Statements: []ast.Statement{
		fnWithBody("f", decl("k", "i64", lit(1)), whileCond(bin(idn("i"), "<", invariant), body)),
	}}
	res := runLICM(prog, true)
	if res.LICMHoisted != 0 {
		t.Fatalf("循环内赋值的操作数不得外提，实际 %d", res.LICMHoisted)
	}
}

// 3. 全局变量 / 调用 / 下标 / 除法 / 取地址全部不得外提。
func TestLICMRejectsUnsafeOperands(t *testing.T) {
	cases := []struct {
		name string
		expr ast.Expression
	}{
		{"全局变量", bin(idn("g"), "&", lit(7))},
		{"函数调用", bin(&ast.CallExpression{Function: idn("get")}, "&", lit(7))},
		{"下标", bin(&ast.IndexExpression{Object: idn("arr"), Index: lit(0)}, "&", lit(7))},
		{"除法", bin(idn("a"), "/", lit(2))},
		{"取地址", bin(&ast.UnaryExpression{Operator: "&", Right: idn("x")}, "==", lit(1))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prog := &ast.Program{Statements: []ast.Statement{
				decl("g", "i64", lit(1)),
				fnWithBody("f", whileCond(bin(idn("i"), "<", tc.expr), exprStmt(idn("i")))),
			}}
			res := runLICM(prog, true)
			if res.LICMHoisted != 0 {
				t.Fatalf("%s 不得外提，实际 %d", tc.name, res.LICMHoisted)
			}
		})
	}
}

// 4. debug 模式不外提带溢出检查的 + - *；Release 模式允许。
func TestLICMArithmeticOnlyInRelease(t *testing.T) {
	makeProg := func() *ast.Program {
		return &ast.Program{Statements: []ast.Statement{
			fnWithBody("f", decl("a", "i64", lit(2)), decl("b", "i64", lit(3)),
				whileCond(bin(idn("i"), "<", bin(idn("a"), "*", idn("b"))), exprStmt(idn("i")))),
		}}
	}
	if res := runLICM(makeProg(), false); res.LICMHoisted != 0 {
		t.Fatalf("debug 不得外提算术（溢出检查），实际 %d", res.LICMHoisted)
	}
	if res := runLICM(makeProg(), true); res.LICMHoisted != 1 {
		t.Fatalf("release 应外提 1 处算术，实际 %d", res.LICMHoisted)
	}
}

// 5. 未知语句/特殊函数整体跳过，避免半改写。
func TestLICMSkipsUnknownConstructs(t *testing.T) {
	fn := fnWithBody("f", decl("a", "i64", lit(2)),
		whileCond(bin(idn("i"), "<", bin(idn("a"), "&", lit(7))), exprStmt(idn("i"))))
	fn.IsConcurrent = true
	prog := &ast.Program{Statements: []ast.Statement{fn}}
	if res := runLICM(prog, true); res.LICMHoisted != 0 {
		t.Fatalf("conc 函数必须整体跳过，实际 %d", res.LICMHoisted)
	}

	fn2 := fnWithBody("g", decl("a", "i64", lit(2)),
		&ast.YieldStatement{},
		whileCond(bin(idn("i"), "<", bin(idn("a"), "&", lit(7))), exprStmt(idn("i"))))
	prog2 := &ast.Program{Statements: []ast.Statement{fn2}}
	if !hasUnknownStmt(fn2.Body) {
		t.Fatalf("YieldStatement 应判为未知语句")
	}
	if res := runLICM(prog2, true); res.LICMHoisted != 0 {
		t.Fatalf("含未知语句的函数必须整体跳过，实际 %d", res.LICMHoisted)
	}
}

// 6. 防撞名：用户已有 __kaula_licm_1 时自动换名。
func TestLICMFreshNameCollision(t *testing.T) {
	prog := &ast.Program{Statements: []ast.Statement{
		fnWithBody("f", decl("a", "i64", lit(2)), decl("__kaula_licm_1", "i64", lit(9)),
			whileCond(bin(idn("i"), "<", bin(idn("a"), "&", lit(7))), exprStmt(idn("i")))),
	}}
	if res := runLICM(prog, true); res.LICMHoisted != 1 {
		t.Fatalf("应外提 1 处，实际 %d", res.LICMHoisted)
	}
	fn := prog.Statements[0].(*ast.FunctionStatement)
	last := fn.Body[len(fn.Body)-2].(*ast.VariableDeclaration)
	if last.Name == "__kaula_licm_1" {
		t.Fatalf("不得与既有符号撞名")
	}
}

// 7. 关闭开关时完全不改 AST。
func TestLICMDisabled(t *testing.T) {
	prog := &ast.Program{Statements: []ast.Statement{
		fnWithBody("f", decl("a", "i64", lit(2)),
			whileCond(bin(idn("i"), "<", bin(idn("a"), "&", lit(7))), exprStmt(idn("i")))),
	}}
	opts := DefaultOptions()
	opts.EnableLICM = false
	if res := OptimizeProgram(prog, opts); res.LICMHoisted != 0 {
		t.Fatalf("关闭 LICM 后不得外提，实际 %d", res.LICMHoisted)
	}
}

//  8. 字符串字面量拼接与 string 变量不参与外提：
//     字面量拼接在 codegen 中有上下文敏感折叠（std.string.create("a" + "b")
//     期待 C const char*），外提会改成 __auto_type String 导致 C 编译失败；
//     string 的 + 还会触发堆分配，不是纯标量运算。
func TestLICMRejectsStringExpressions(t *testing.T) {
	concat := bin(bin(&ast.StringLiteral{Value: "[======"}, "+",
		&ast.StringLiteral{Value: "------"}), "+", &ast.StringLiteral{Value: "======]"})
	call := &ast.CallExpression{
		Function: &ast.MemberAccessExpression{
			Object: &ast.MemberAccessExpression{
				Object: &ast.Identifier{Name: "std"},
				Member: "string",
			},
			Member: "create",
		},
		Args: []ast.Expression{concat},
	}
	strAdd := bin(idn("s1"), "+", idn("s2"))
	prog := &ast.Program{Statements: []ast.Statement{
		fnWithBody("f",
			decl("s1", "string", &ast.StringLiteral{Value: "aa"}),
			decl("s2", "string", &ast.StringLiteral{Value: "bb"}),
			decl("mask", "i64", lit(255)),
			whileCond(bin(idn("i"), "<", lit(2)),
				exprStmt(bin(idn("i"), "=", bin(idn("i"), "+", lit(1)))),
				exprStmt(call),
				exprStmt(bin(idn("sum"), "=", strAdd)),
				exprStmt(bin(idn("x"), "=", bin(idn("mask"), "&", lit(7)))))),
	}}
	res := runLICM(prog, true)
	// 只有 mask & 7 允许外提；字符串拼接与 string 变量加法不得外提
	if res.LICMHoisted != 1 {
		t.Fatalf("期望仅外提 1 处纯算术，实际 %d", res.LICMHoisted)
	}
	w := prog.Statements[0].(*ast.FunctionStatement).Body[len(prog.Statements[0].(*ast.FunctionStatement).Body)-1].(*ast.WhileStatement)
	if e, ok := w.Body[1].(*ast.ExpressionStatement).Expression.(*ast.CallExpression); !ok {
		t.Fatalf("调用语句被误改: %T", w.Body[1])
	} else if _, ok := e.Args[0].(*ast.BinaryExpression); !ok {
		t.Fatalf("字符串字面量拼接被误外提: %T", e.Args[0])
	}
	a, ok := w.Body[2].(*ast.ExpressionStatement).Expression.(*ast.BinaryExpression)
	if !ok {
		t.Fatalf("赋值形态被误改: %T", w.Body[2])
	}
	add, ok := a.Right.(*ast.BinaryExpression)
	if !ok || add.Operator != "+" || !isIdentVal(add.Right, "s2") {
		t.Fatalf("string 变量加法被误外提: %+v", a.Right)
	}
}

func isIdentVal(e ast.Expression, name string) bool {
	id, ok := e.(*ast.Identifier)
	return ok && id.Name == name
}
