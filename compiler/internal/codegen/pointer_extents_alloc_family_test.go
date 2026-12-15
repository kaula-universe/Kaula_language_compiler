package codegen

import (
	"strings"
	"testing"

	"kaula/internal/config"
	"kaula/internal/sema"
)

// 越界护栏收尾：malloc-like 名单统一后，calloc 与 kmm5 系分配同样参与
// 编译期（sema）与 debug 运行期（codegen）的边界验证，消除此前「声明路径
// 漏检」的不一致。以下测试锁定 codegen 侧容量登记与护栏发射口径。

// calloc(16, 4) = 64 字节 = 16 个 i32 元素；运行期索引访问发射容量 16 的护栏。
func TestPointerBounds_CallocExtentFromCountTimesSize(t *testing.T) {
	cCode := generateWithEscape(t, "fn main() {\n"+
		"    i32* p = as<i32*>(std.memory.kmm_v4_calloc(16, 4))\n"+
		"    i64 idx = 2\n"+
		"    p[idx] = 8\n"+
		"}\n", nil)
	if !strings.Contains(cCode, "kaula_bounds_idx((uint64_t)(idx), (uint64_t)(16))") {
		t.Fatalf("calloc 容量必须按 count*size/sizeof(elem) 换算为 16 元素：\n%s", cCode)
	}
}

// kmm5_alloc(16) = 16 字节 = 4 个 i32 元素；运行期索引发射容量 4 的护栏。
func TestPointerBounds_Kmm5AllocExtent(t *testing.T) {
	cCode := generateWithEscape(t, "fn main() {\n"+
		"    i32* p = as<i32*>(std.memory.kmm5_alloc(16))\n"+
		"    i64 idx = 2\n"+
		"    p[idx] = 8\n"+
		"}\n", nil)
	if !strings.Contains(cCode, "kaula_bounds_idx((uint64_t)(idx), (uint64_t)(4))") {
		t.Fatalf("kmm5_alloc 容量必须按 16B/4B 换算为 4 元素：\n%s", cCode)
	}
}

// kmm5_alloc_zero(8) = 8 字节 = 2 个 i32 元素。
func TestPointerBounds_Kmm5AllocZeroExtent(t *testing.T) {
	cCode := generateWithEscape(t, "fn main() {\n"+
		"    i32* p = as<i32*>(std.memory.kmm5_alloc_zero(8))\n"+
		"    i64 idx = 2\n"+
		"    p[idx] = 8\n"+
		"}\n", nil)
	if !strings.Contains(cCode, "kaula_bounds_idx((uint64_t)(idx), (uint64_t)(2))") {
		t.Fatalf("kmm5_alloc_zero 容量必须按 8B/4B 换算为 2 元素：\n%s", cCode)
	}
}

// --release：calloc/kmm5 同样零发射护栏（与溢出检查同一开关）。
func TestPointerBounds_AllocFamilyReleaseNoGuards(t *testing.T) {
	prog := parse("fn main() {\n" +
		"    i32* a = as<i32*>(std.memory.kmm_v4_calloc(16, 4))\n" +
		"    i32* b = as<i32*>(std.memory.kmm5_alloc(16))\n" +
		"    i64 idx = 2\n" +
		"    a[idx] = 8\n" +
		"    b[idx] = 8\n" +
		"}\n")
	cfg := config.DefaultConfig()
	cfg.Release = true
	analyzer := sema.NewSemanticAnalyzer()
	analyzer.Analyze(prog)
	cg := NewCodeGenerator(cfg)
	cCode := cg.Generate(prog)
	if cg.HasErrors() {
		t.Fatalf("codegen errors: %v", cg.Errors())
	}
	if strings.Contains(cCode, "kaula_bounds_idx") {
		t.Fatalf("--release 不得发射任何护栏：\n%s", cCode)
	}
}
