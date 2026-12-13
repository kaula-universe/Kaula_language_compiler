package sema

import (
	"fmt"
	"strings"
	"testing"

	"kaula/internal/ast"
	"kaula/internal/errors"
	"kaula/internal/lexer"
	"kaula/internal/parser"
)

// parseProgramForBounds 解析源码（sema 包测试专用）
func parseProgramForBounds(src string) *ast.Program {
	p := parser.NewParser(lexer.NewLexer(src))
	prog := p.Parse()
	if p.HasErrors() {
		ec := p.GetErrorCollector()
		if ec != nil {
			for _, e := range ec.Errors() {
				fmt.Println("Parser error:", e.Message)
			}
		}
		panic("parse failed")
	}
	return prog
}

// analyzeForBounds 用与 kaulac 默认流程一致的口径分析源码（parse→sema），
// 返回错误收集器供断言。
func analyzeForBounds(t *testing.T, src string) *errors.ErrorCollector {
	t.Helper()
	prog := parseProgramForBounds(src)
	ec := errors.NewErrorCollector()
	sa := NewSemanticAnalyzerWithConfig("../../stdlib.json", ec)
	sa.Analyze(prog)
	return ec
}

// boundsErrorFound 错误列表中是否包含 pointer_index_out_of_bounds。
func boundsErrorFound(ec *errors.ErrorCollector) bool {
	for _, e := range ec.Errors() {
		if strings.Contains(e.Code, "pointer_index_out_of_bounds") ||
			strings.Contains(e.Message, "索引越界") {
			return true
		}
	}
	return false
}

// TestPointerBounds_CompileTimeOOB 有界指针：常量分配 × 常量越界索引
// 必须在编译期报 pointer_index_out_of_bounds（--release 同样生效，这是
// 编译期保证而非 debug 专属）。
func TestPointerBounds_CompileTimeOOB(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    p[5] = 1\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if !boundsErrorFound(ec) {
		t.Fatalf("常量越界索引必须报 pointer_index_out_of_bounds，实际错误：%+v", ec.Errors())
	}
}

// TestPointerBounds_InBoundsAccepted 边界内的字面量索引不得报错；
// 越界线上的 p[3]（容量 4）合法。
func TestPointerBounds_InBoundsAccepted(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    p[0] = 7\n" +
		"    p[3] = 9\n" +
		"    std.io.println(p[0], p[3])\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if boundsErrorFound(ec) {
		t.Fatalf("边界内索引被误报：%+v", ec.Errors())
	}
}

// TestPointerBounds_ReassignmentSkipsCheck 变量在函数内被重新 malloc-like
// 赋值后，容量随赋值变化、静态不可证 → 编译期检查整体跳过（保守防误报；
// 运行期护栏由 codegen 按赋值顺序动态跟踪）。
func TestPointerBounds_ReassignmentSkipsCheck(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    p = as<i32*>(std.memory.kmm_v4_alloc(64))\n" +
		"    p[20] = 5\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if boundsErrorFound(ec) {
		t.Fatalf("重分配后的字面量索引不得用旧容量做编译期检查（误报）：%+v", ec.Errors())
	}
}

// TestPointerBounds_ClassHandlesExempt class 句柄（Node* 等）不参与
// 有界指针检查——它们是 SOR 托管的引用，不是标量裸指针。
func TestPointerBounds_ClassHandlesExempt(t *testing.T) {
	src := "class Node {\n" +
		"    v: i64\n" +
		"}\n" +
		"fn main() {\n" +
		"    Node* n = Node()\n" +
		"    std.io.println(n)\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if boundsErrorFound(ec) {
		t.Fatalf("class 句柄被误判为裸指针：%+v", ec.Errors())
	}
}

// TestPointerBounds_ConstantPropagatedOOB 常量传播：先 i64 idx = 100 再用
// p[idx] 索引，编译期应识别 idx 的常量值并报越界（--release 同样生效，
// 这是编译期保证而非 debug 专属）。
func TestPointerBounds_ConstantPropagatedOOB(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    i64 idx = 100\n" +
		"    p[idx] = 1\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if !boundsErrorFound(ec) {
		t.Fatalf("常量传播后的越界索引必须报 pointer_index_out_of_bounds，实际错误：%+v", ec.Errors())
	}
}

// TestPointerBounds_ConstantPropagatedInBounds 常量传播的边界内索引不得误报。
func TestPointerBounds_ConstantPropagatedInBounds(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    i64 idx = 2\n" +
		"    p[idx] = 7\n" +
		"    std.io.println(p[idx])\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if boundsErrorFound(ec) {
		t.Fatalf("常量传播的边界内索引被误报：%+v", ec.Errors())
	}
}

// TestPointerBounds_ConstantPropagatedReassignKills 常量传播遇重新赋值即失效：
// idx 声明为 100 后被重新赋值，编译期不再用旧值检查（保守漏报不误报）。
func TestPointerBounds_ConstantPropagatedReassignKills(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    i64 idx = 100\n" +
		"    idx = 2\n" +
		"    p[idx] = 1\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if boundsErrorFound(ec) {
		t.Fatalf("重新赋值后不得用旧常量值检查（误报）：%+v", ec.Errors())
	}
}

// TestPointerBounds_ConstantPropagatedAuto auto 声明 := 整数字面量同样参与传播。
func TestPointerBounds_ConstantPropagatedAuto(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    idx := 100\n" +
		"    p[idx] = 1\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if !boundsErrorFound(ec) {
		t.Fatalf("auto 声明的常量索引越界必须报错，实际：%+v", ec.Errors())
	}
}

// TestPointerBounds_NegativeIndex 负数索引（字面量 -1）必须在编译期报越界。
func TestPointerBounds_NegativeIndex(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    p[-1] = 1\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if !boundsErrorFound(ec) {
		t.Fatalf("负数索引必须报越界，实际：%+v", ec.Errors())
	}
}

// TestPointerBounds_NegativeIndexViaVar 负数索引经变量传播同样报越界。
func TestPointerBounds_NegativeIndexViaVar(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    i64 idx = -1\n" +
		"    p[idx] = 1\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if !boundsErrorFound(ec) {
		t.Fatalf("负数索引经变量传播必须报越界，实际：%+v", ec.Errors())
	}
}

// TestPointerBounds_ArithmeticOOB 常量算术（100 + 1）推导区间后报越界。
func TestPointerBounds_ArithmeticOOB(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    i64 idx = 100 + 1\n" +
		"    p[idx] = 1\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if !boundsErrorFound(ec) {
		t.Fatalf("常量算术越界必须报错，实际：%+v", ec.Errors())
	}
}

// TestPointerBounds_ModuloInBounds 取模按除数收紧到 [0,m-1]，边界内不误报。
func TestPointerBounds_ModuloInBounds(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    i64 n = 10\n" +
		"    p[n % 4] = 1\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if boundsErrorFound(ec) {
		t.Fatalf("n%%4 边界内不得误报：%+v", ec.Errors())
	}
}

// TestPointerBounds_CrossBoundaryNoFalsePositive 区间跨边界（n%8 → [0,7] 覆盖
// 容量 4 又超出）无法静态确定，必须放行而非误报。
func TestPointerBounds_CrossBoundaryNoFalsePositive(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    i64 n = 10\n" +
		"    p[n % 8] = 1\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if boundsErrorFound(ec) {
		t.Fatalf("跨边界区间不得误报：%+v", ec.Errors())
	}
}
