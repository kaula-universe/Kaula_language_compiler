package codegen

import (
	"strings"
	"testing"

	"kaula/internal/config"
	"kaula/internal/lexer"
	"kaula/internal/parser"
	"kaula/internal/sema"
)

// 回归：形参的 as<T>() / 别名是借用指针，作用域出口与 return 都不得回收。
//
// 缺陷现场：`i64* arr = as<i64*>(data)` 被当成自有 survivor 对象，函数返回时
// 发射 kmm_v4_survivor_free(arr)。≤1MB 的 slab 对象走延迟回收，缺陷被掩盖；
// >1MB 的页式对象立即释放，调用方第二次读数组就拿到被复用的内存
// （reduction bench：同一数组两次归约，第二次 checksum 漂移）。
func TestBorrowedPointerAliasNotFreed(t *testing.T) {
	src := `fn sum_arr(data: void*, n: i64) -> i64 {
    i64* arr = as<i64*>(data)
    i64* q = arr
    i64 acc = 0
    for i in range(0, n) {
        acc = (acc + q[i]) % 1000000007
    }
    return acc
}

fn main() -> i32 {
    return 0
}`

	prog := parser.NewParser(lexer.NewLexer(src)).Parse()
	sema.NewSemanticAnalyzer().Analyze(prog)
	cg := NewCodeGenerator(config.DefaultConfig())
	code := cg.Generate(prog)

	for _, name := range []string{"arr", "q"} {
		if strings.Contains(code, "kmm_v4_survivor_free("+name+")") {
			t.Errorf("借用别名 %s 不得发射 survivor_free:\n%s", name, code)
		}
		if !strings.Contains(code, "borrowed alias") {
			t.Errorf("缺少借用别名的跳过注释（%s）:\n%s", name, code)
		}
	}
	if !strings.Contains(code, "borrowed from caller") {
		t.Errorf("形参 data 的借用跳过注释丢失:\n%s", code)
	}
}

// 对照：形参直接作为返回值（无局部别名）时同样不得回收。
func TestParameterDirectReturnNotFreed(t *testing.T) {
	src := `fn identity(data: void*) -> void* {
    return data
}

fn main() -> i32 {
    return 0
}`

	prog := parser.NewParser(lexer.NewLexer(src)).Parse()
	sema.NewSemanticAnalyzer().Analyze(prog)
	cg := NewCodeGenerator(config.DefaultConfig())
	code := cg.Generate(prog)

	if strings.Contains(code, "kmm_v4_survivor_free(data)") {
		t.Errorf("形参 data 不得回收:\n%s", code)
	}
}
