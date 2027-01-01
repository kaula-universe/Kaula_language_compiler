package codegen

import (
	"strings"
	"testing"

	"kaula/internal/config"
	"kaula/internal/lexer"
	"kaula/internal/parser"
	"kaula/internal/sema"
)

// 回归：含 adopt 别名值参数的 pub 函数不生成跨 TU 原型。
//
// 缺陷现场：isUserDefinedType 对 typeAliasTypes 命中的值类型参数一律保守
// 跳过前置声明 → `fn bitset_create(size: Size)`（Size = adopt size_t，
// 本文件别名）不进 TU header，其它 TU 调用时 clang 报
// "call to undeclared function 'bitset_create'"（C99 无隐式声明）。
// 本文件 adopt/别名 typedef 在 typeCode 中先于 forwardDecls 输出，
// 原型可安全生成；跨文件别名（localPubTypes）仍保守跳过。
func TestTUHeaderProtoForAdoptValueParam(t *testing.T) {
	src := `struct Bitset {
    words: u64*,
    size: u64,
    word_count: u64
}

type Size = adopt size_t

pub fn bitset_create(size: Size) -> Bitset* {
    Bitset* bs = as<Bitset*>(std.memory.kmm_v4_malloc(24))
    if bs == null {
        return null
    }
    bs.size = as<u64>(size)
    return bs
}

fn main() -> i32 {
    return 0
}`

	prog := parser.NewParser(lexer.NewLexer(src)).Parse()
	sema.NewSemanticAnalyzer().Analyze(prog)
	cg := NewCodeGenerator(config.DefaultConfig())
	code := cg.Generate(prog)

	want := "Bitset* bitset_create(Size size);"
	if !strings.Contains(code, want) {
		t.Errorf("本文件 adopt 别名值参数的 pub 函数应生成前置原型 %q，未找到:\n%s", want, code)
	}
}
