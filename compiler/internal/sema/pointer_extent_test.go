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

// TestPointerBounds_ExtentAlias 别名继承：i32* q = p 后 q[100] 应继承 p 的容量并报越界。
func TestPointerBounds_ExtentAlias(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    i32* q = p\n" +
		"    q[100] = 1\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if !boundsErrorFound(ec) {
		t.Fatalf("别名继承后越界必须报错，实际：%+v", ec.Errors())
	}
}

// TestPointerBounds_BitwiseMask 位与掩码 idx&3 收紧到 [0,3]，容量 4 内不误报。
func TestPointerBounds_BitwiseMask(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    i64 idx = 10\n" +
		"    p[idx & 3] = 7\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if boundsErrorFound(ec) {
		t.Fatalf("idx&3 边界内不得误报：%+v", ec.Errors())
	}
}

// TestPointerBounds_IfElseNarrow 路径敏感收缩：idx=100 的 else 分支越界必须报。
func TestPointerBounds_IfElseNarrow(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    i64 idx = 100\n" +
		"    if idx < 4 {\n" +
		"        p[idx] = 1\n" +
		"    } else {\n" +
		"        p[idx] = 2\n" +
		"    }\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if !boundsErrorFound(ec) {
		t.Fatalf("else 分支越界必须报错，实际：%+v", ec.Errors())
	}
}

// TestPointerBounds_DeadBranchNoFalsePositive 不可达分支不误报：idx=3 的 else 分支收缩后为空。
func TestPointerBounds_DeadBranchNoFalsePositive(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    i64 idx = 3\n" +
		"    if idx < 4 {\n" +
		"        p[idx] = 1\n" +
		"    } else {\n" +
		"        p[idx] = 2\n" +
		"    }\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if boundsErrorFound(ec) {
		t.Fatalf("不可达分支不得误报：%+v", ec.Errors())
	}
}

// TestPointerBounds_ForInRangeOOB range(4,10) 循环变量区间 [4,9] 起点越界必须报。
func TestPointerBounds_ForInRangeOOB(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    for i in range(4, 10) {\n" +
		"        p[i] = i\n" +
		"    }\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if !boundsErrorFound(ec) {
		t.Fatalf("range 循环变量越界必须报错，实际：%+v", ec.Errors())
	}
}

// TestPointerBounds_ForInRangeNeg range(-3,-1) 负数区间必须报越界。
func TestPointerBounds_ForInRangeNeg(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    for i in range(-3, -1) {\n" +
		"        p[i] = i\n" +
		"    }\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if !boundsErrorFound(ec) {
		t.Fatalf("range 负数循环变量必须报越界，实际：%+v", ec.Errors())
	}
}

// TestPointerBounds_ForInRangeSafe range(4) 循环变量 [0,3] 边界内不误报。
func TestPointerBounds_ForInRangeSafe(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    for i in range(4) {\n" +
		"        p[i] = i\n" +
		"    }\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if boundsErrorFound(ec) {
		t.Fatalf("range(4) 边界内不得误报：%+v", ec.Errors())
	}
}

// TestPointerBounds_RangeIfCombo range(100)+if i<4 组合收缩后安全，不误报。
func TestPointerBounds_RangeIfCombo(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    for i in range(100) {\n" +
		"        if i < 4 {\n" +
		"            p[i] = i\n" +
		"        }\n" +
		"    }\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if boundsErrorFound(ec) {
		t.Fatalf("range+if 收缩后不得误报：%+v", ec.Errors())
	}
}

// TestPointerBounds_ReallocInvalidatesExtent libc realloc（双参）不属于
// malloc-like 容量来源，但会使容量静态不可证：p = realloc(p, 64) 后
// 编译期不得再用旧 extent 检查（宁可漏报不误报）。
func TestPointerBounds_ReallocInvalidatesExtent(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    p = realloc(p, 64)\n" +
		"    p[100] = 1\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if boundsErrorFound(ec) {
		t.Fatalf("realloc 重赋值后不得用旧容量检查（误报）：%+v", ec.Errors())
	}
}

// TestPointerBounds_ReallocOtherVarNoEffect realloc 别的指针不影响 p 的
// extent——p 仍按原始容量检查。
func TestPointerBounds_ReallocOtherVarNoEffect(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n" +
		"    i32* q = as<i32*>(std.memory.kmm_v4_alloc(64))\n" +
		"    q = realloc(q, 128)\n" +
		"    p[100] = 1\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if !boundsErrorFound(ec) {
		t.Fatalf("realloc 他人不影响 p，p[100] 越界必须报：%+v", ec.Errors())
	}
}

// TestPointerBounds_CallocCompileTimeOOB calloc(count, size) 的常量越界必须在
// 编译期拦截：kmm_v4_calloc(16, 4) = 64 字节 = 16 个 i32，p[20] 越界。
// 此前 unwrapMallocLike 未识别 calloc，导致 mallocLikeConstantBytes 的乘积
// 分支成为死代码（编译期漏检，仅 debug 护栏兜底）。
func TestPointerBounds_CallocCompileTimeOOB(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_calloc(16, 4))\n" +
		"    p[20] = 1\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if !boundsErrorFound(ec) {
		t.Fatalf("calloc 常量越界必须报 pointer_index_out_of_bounds，实际错误：%+v", ec.Errors())
	}
}

// TestPointerBounds_CallocInBoundsAccepted calloc 边界内索引（p[15] 为最后
// 合法槽）不得误报。
func TestPointerBounds_CallocInBoundsAccepted(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_calloc(16, 4))\n" +
		"    p[0] = 1\n" +
		"    p[15] = 9\n" +
		"    std.io.println(p[0], p[15])\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if boundsErrorFound(ec) {
		t.Fatalf("calloc 边界内索引被误报：%+v", ec.Errors())
	}
}

// TestPointerBounds_CallocNonConstCountsPassthrough calloc 运行期 count
// （kmm_v4_calloc(n, 4)，n 为变量）无法静态确定字节数，必须保守放行不误报。
func TestPointerBounds_CallocNonConstCountsPassthrough(t *testing.T) {
	src := "fn main() {\n" +
		"    i64 n = 16\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_calloc(n, 4))\n" +
		"    p[20] = 1\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if boundsErrorFound(ec) {
		t.Fatalf("calloc 运行期 count 不得静态误报：%+v", ec.Errors())
	}
}

// TestPointerBounds_Kmm5AllocCompileTimeOOB kmm5_alloc（单参 size）的常量越界
// 必须在编译期拦截：kmm5_alloc(16) = 4 个 i32，p[5] 越界。
func TestPointerBounds_Kmm5AllocCompileTimeOOB(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm5_alloc(16))\n" +
		"    p[5] = 1\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if !boundsErrorFound(ec) {
		t.Fatalf("kmm5_alloc 常量越界必须报 pointer_index_out_of_bounds，实际错误：%+v", ec.Errors())
	}
}

// TestPointerBounds_Kmm5AllocZeroCompileTimeOOB kmm5_alloc_zero 常量越界拦截。
func TestPointerBounds_Kmm5AllocZeroCompileTimeOOB(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm5_alloc_zero(8))\n" +
		"    p[2] = 1\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if !boundsErrorFound(ec) {
		t.Fatalf("kmm5_alloc_zero 常量越界必须报 pointer_index_out_of_bounds，实际错误：%+v", ec.Errors())
	}
}
