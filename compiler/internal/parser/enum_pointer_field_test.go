package parser

// 回归：枚举变体的指针载荷此前会丢掉 '*'（Err(Error*) → "Error"），
// 导致生成的 C 字段为值类型，Error* 无法装入，错误链完全不可用。

import (
	"testing"

	"kaula/internal/ast"
	"kaula/internal/lexer"
)

func TestEnumVariantPointerFieldKeepsStar(t *testing.T) {
	p := NewParser(lexer.NewLexer(`
enum R { Ok(i64), Err(Error*) }
fn main() {}
`))
	program := p.Parse()
	if program == nil || len(program.Statements) == 0 {
		t.Fatal("parse returned no statements")
	}
	enumStmt, ok := program.Statements[0].(*ast.EnumStatement)
	if !ok || enumStmt.Name != "R" {
		t.Fatalf("first statement should be enum R, got %T", program.Statements[0])
	}
	if len(enumStmt.Variants) != 2 {
		t.Fatalf("expected 2 variants, got %d", len(enumStmt.Variants))
	}
	if got := enumStmt.Variants[1].FieldTypes; len(got) != 1 || got[0] != "Error*" {
		t.Fatalf("Err 载荷应为 Error*，实际 %v", got)
	}
}
