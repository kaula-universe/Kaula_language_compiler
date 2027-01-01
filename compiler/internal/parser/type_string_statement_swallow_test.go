package parser_test

import (
	"strings"
	"testing"

	"kaula/internal/ast"
	"kaula/internal/lexer"
	"kaula/internal/parser"
)

// 回归：类型串解析器曾把下一条语句吞进类型串。
//
// 缺陷现场（std 自举语料实测触发）：
//
//	type CI = adopt int
//	const W = 64
//
// parseTypeStringImpl 在接到基础类型 int 后继续吞后续 IDENT —— `const`
// 被当作类型限定符写进类型串（"int const W"），W 的声明整条消失，
// 后续引用 W 报 undefined_variable；同族还有 extern fn 之后的语句被吞
// （导致 `const` 声明被吞成 extern 的返回类型片段）。
//
// 修复：基础类型之后只允许 C 多词类型的延续词（unsigned/long/...），
// 且 const 只允许出现在类型串开头。下面三条断言覆盖该族三个入口。

// parseTypeStmts 解析 src，返回顶层语句。
func parseTypeStmts(t *testing.T, src string) []ast.Statement {
	t.Helper()
	p := parser.NewParser(lexer.NewLexer(src))
	prog := p.Parse()
	if ec := p.GetErrorCollector(); ec != nil && len(ec.Errors()) > 0 {
		var msgs []string
		for _, e := range ec.Errors() {
			msgs = append(msgs, e.Message)
		}
		t.Fatalf("解析不应报错，实际: %s", strings.Join(msgs, "\n"))
	}
	if prog == nil {
		t.Fatal("程序为 nil")
	}
	return prog.Statements
}

// TestTypeAliasDoesNotSwallowFollowingConst：type ... = adopt int 后紧跟 const
// 声明，const 必须存活且别名底层类型不得夹带 "const"。
func TestTypeAliasDoesNotSwallowFollowingConst(t *testing.T) {
	stmts := parseTypeStmts(t, "type CI = adopt int\nconst W = 64\nfn main() {}\n")

	var alias *ast.TypeAliasStatement
	var constDecl *ast.VariableDeclaration
	for _, s := range stmts {
		switch v := s.(type) {
		case *ast.TypeAliasStatement:
			alias = v
		case *ast.VariableDeclaration:
			if v.IsConst && v.Name == "W" {
				constDecl = v
			}
		}
	}
	if alias == nil {
		t.Fatal("未解析出 TypeAliasStatement")
	}
	if constDecl == nil {
		t.Fatal("const W 声明被类型串吞并（应作为独立语句存在）")
	}
	if strings.Contains(alias.UnderlyingType, "const") {
		t.Errorf("别名底层类型被污染: %q（const 是下一条语句的关键字）", alias.UnderlyingType)
	}
	if strings.Contains(alias.UnderlyingType, "W") {
		t.Errorf("别名底层类型吞掉了下一条语句标识符: %q", alias.UnderlyingType)
	}
}

// TestExternFnDoesNotSwallowFollowingConst：extern fn 声明后紧跟 const，
// const 声明必须存活（std 自举 bitset.kl 的声明顺序即此形态）。
func TestExternFnDoesNotSwallowFollowingConst(t *testing.T) {
	src := "type Size = adopt size_t\nextern fn memcpy(dst: void*, n: Size) -> void*\nconst WORD_BITS = 64\nfn main() {}\n"
	stmts := parseTypeStmts(t, src)

	foundConst := false
	for _, s := range stmts {
		if c, ok := s.(*ast.VariableDeclaration); ok && c.IsConst && c.Name == "WORD_BITS" {
			foundConst = true
		}
	}
	if !foundConst {
		t.Fatal("extern fn 之后的 const 声明丢失（返回类型解析吞并了下一条语句）")
	}
}

// TestMultiWordCTypeStillParsed：修复不得破坏 C 多词类型
// （"unsigned int"/"long long"）与 const 限定符（"const void*"）的既有解析。
func TestMultiWordCTypeStillParsed(t *testing.T) {
	stmts := parseTypeStmts(t, "type A = adopt unsigned int\ntype B = adopt const void*\ntype C = adopt long long\nfn main() {}\n")
	got := map[string]string{}
	for _, s := range stmts {
		if a, ok := s.(*ast.TypeAliasStatement); ok {
			got[a.Name] = a.UnderlyingType
		}
	}
	if len(got) != 3 {
		t.Fatalf("应解析出 3 个别名，实际 %d 个: %v", len(got), got)
	}
	if !strings.Contains(got["A"], "unsigned") || !strings.Contains(got["A"], "int") {
		t.Errorf("unsigned int 解析异常: %q", got["A"])
	}
	if !strings.Contains(got["B"], "const") || !strings.Contains(got["B"], "void") {
		t.Errorf("const void* 解析异常: %q", got["B"])
	}
	if !strings.Contains(got["C"], "long") {
		t.Errorf("long long 解析异常: %q", got["C"])
	}
}
