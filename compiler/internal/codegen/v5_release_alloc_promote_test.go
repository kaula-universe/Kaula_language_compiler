package codegen

import (
	"strings"
	"testing"

	"kaula/internal/ast"
	"kaula/internal/config"
	"kaula/internal/sema"
)

// generateV5 走 parse → sema → codegen（非 --sor 默认流程）；
// 允许期望编译错误的用例跳过 HasErrors 断言。
func generateV5(t *testing.T, src string, wantError bool) (string, []string) {
	t.Helper()
	prog := parse(src)

	analyzer := sema.NewSemanticAnalyzer()
	analyzer.Analyze(prog)

	cfg := config.DefaultConfig()
	cg := NewCodeGenerator(cfg)
	cCode := cg.Generate(prog)
	errs := cg.Errors()
	if !wantError && cg.HasErrors() {
		t.Fatalf("codegen errors: %v\n生成代码：\n%s", errs, cCode)
	}
	return cCode, errs
}

// ============================================================
// C1：kmm5_release 释放后置 NULL + 编译期二次释放检测
// ============================================================

// 语句级 kmm5_release(p) 之后必须生成 `p = NULL`：
// 悬垂指针立即可判定（free(NULL) 安全 no-op，解引用 NULL 立刻暴露，
// 而不是静默 UAF），也为二次释放留下运行期与编译期双通道。
func TestV5Release_PostReleaseNull(t *testing.T) {
	src := "fn main() {\n" +
		"    u8* p = as<u8*>(std.memory.kmm5_alloc(32))\n" +
		"    std.memory.kmm5_release(p)\n" +
		"}\n"
	cCode, _ := generateV5(t, src, false)
	if !strings.Contains(cCode, "kmm5_release(p)") {
		t.Fatalf("应生成 kmm5_release(p)；生成代码：\n%s", cCode)
	}
	if !strings.Contains(cCode, "p = NULL; /* kmm5_release: post-release NULL (C1) */") {
		t.Errorf("kmm5_release(p) 之后应生成 p = NULL；生成代码：\n%s", cCode)
	}
}

// 同一执行路径上二次 kmm5_release → 编译期报错（二次释放本可编译期拒绝）。
func TestV5Release_DoubleReleaseCompileError(t *testing.T) {
	src := "fn main() {\n" +
		"    u8* p = as<u8*>(std.memory.kmm5_alloc(32))\n" +
		"    std.memory.kmm5_release(p)\n" +
		"    std.memory.kmm5_release(p)\n" +
		"}\n"
	_, errs := generateV5(t, src, true)
	if len(errs) == 0 {
		t.Fatalf("同一执行路径上的二次 kmm5_release 应产生编译错误；错误列表：%v", errs)
	}
	if !strings.Contains(strings.Join(errs, "\n"), "二次释放") {
		t.Errorf("错误信息应说明二次释放；实际：%v", errs)
	}
}

// 释放后重新赋值 → 登记清除，不算二次释放（不得误报）。
func TestV5Release_ReassignedThenRelease_NoFalsePositive(t *testing.T) {
	src := "fn main() {\n" +
		"    u8* p = as<u8*>(std.memory.kmm5_alloc(32))\n" +
		"    std.memory.kmm5_release(p)\n" +
		"    p = as<u8*>(std.memory.kmm5_alloc(32))\n" +
		"    std.memory.kmm5_release(p)\n" +
		"}\n"
	cCode, _ := generateV5(t, src, false)
	if strings.Count(cCode, "kmm5_release(p)") != 2 {
		t.Errorf("两次合法释放都应保留；生成代码：\n%s", cCode)
	}
}

// 不同分支各自释放 → 直线检测不跨分支，不得误报。
func TestV5Release_BranchIsolation_NoFalsePositive(t *testing.T) {
	src := "fn main() {\n" +
		"    u8* p = as<u8*>(std.memory.kmm5_alloc(32))\n" +
		"    if true {\n" +
		"        std.memory.kmm5_release(p)\n" +
		"    }\n" +
		"    if false {\n" +
		"        std.memory.kmm5_release(p)\n" +
		"    }\n" +
		"}\n"
	cCode, _ := generateV5(t, src, false)
	if strings.Count(cCode, "kmm5_release(p)") != 2 {
		t.Errorf("两个分支内的释放都应保留；生成代码：\n%s", cCode)
	}
}

// 非 V5 释放函数不产生置空尾（不影响既有 *_free 行为）。
func TestV5Release_OnlyKmm5ReleaseTrails(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_global_alloc(16))\n" +
		"    std.memory.kmm_v4_global_free(p)\n" +
		"}\n"
	cCode, _ := generateV5(t, src, false)
	if strings.Contains(cCode, "post-release NULL (C1)") {
		t.Errorf("kmm_v4_global_free 不应触发 C1 置空尾；生成代码：\n%s", cCode)
	}
}

// ============================================================
// C2：kmm5 分配判空（OOM handler 在生成码层真实可达）
// ============================================================

func TestV5Alloc_NullGuard(t *testing.T) {
	cases := []struct {
		name string
		line string
	}{
		{"kmm5_alloc", "    u8* p = as<u8*>(std.memory.kmm5_alloc(64))\n"},
		{"kmm5_alloc_zero", "    u8* p = as<u8*>(std.memory.kmm5_alloc_zero(64))\n"},
		{"kmm5_alloc_in", "    void* rg = std.memory.kmm5_region_new()\n    u8* p = as<u8*>(std.memory.kmm5_alloc_in(64, rg))\n"},
		{"kmm5_region_new", "    void* rg = std.memory.kmm5_region_new()\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := "fn main() {\n" + tc.line + "}\n"
			cCode, _ := generateV5(t, src, false)
			if !strings.Contains(cCode, "kaula_oom_die((size_t)(") {
				t.Errorf("%s 的声明应生成 kaula_oom_die 判空兜底；生成代码：\n%s", tc.name, cCode)
			}
		})
	}
}

// v4 的 scope/bump 分配家族同样要判空：池耗尽时 kmm_v4_alloc_auto 返回
// NULL，生成码若直接解引用就是段错误，且没有任何 Kaula 级报错信息。
func TestV4ScopeAlloc_NullGuard(t *testing.T) {
	cases := []struct {
		name string
		line string
	}{
		{"kmm_v4_alloc", "    i32* p = as<i32*>(std.memory.kmm_v4_alloc(64))\n"},
		{"kmm_v4_malloc", "    i32* p = as<i32*>(std.memory.kmm_v4_malloc(64))\n"},
		{"kmm_v4_calloc", "    i32* p = as<i32*>(std.memory.kmm_v4_calloc(4, 16))\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := "fn main() {\n" + tc.line + "}\n"
			cCode, _ := generateV5(t, src, false)
			if !strings.Contains(cCode, "kaula_oom_die((size_t)(") {
				t.Errorf("%s 的声明应生成 kaula_oom_die 判空兜底；生成代码：\n%s", tc.name, cCode)
			}
		})
	}
}

// kmm_v4_global_alloc 不生成判空兜底：hosted 下它路由到 kmm5_alloc，
// 分配失败已由 runtime 的 OOM 路径 abort（不会返回 NULL 落到生成码）。
func TestV5Alloc_NoGuardForV4(t *testing.T) {
	src := "fn main() {\n" +
		"    i32* p = as<i32*>(std.memory.kmm_v4_global_alloc(16))\n" +
		"}\n"
	cCode, _ := generateV5(t, src, false)
	if strings.Contains(cCode, "kaula_oom_die") {
		t.Errorf("kmm_v4_global_alloc 不应生成 C2 判空兜底；生成代码：\n%s", cCode)
	}
}

// ============================================================
// C3：promote/free 类型集合对称（struct 深提升）
// ============================================================

// 含指针字段的 struct 必须与 class 同等合成深提升 cb——否则浅提升把外壳
// 搬进幸存段、指针字段仍指向已回卷的作用域内存，随后的深释放（EnsureDeepFreeCB
// 覆盖 struct）按"已提升"口径遍历字段释放 → struct 悬垂/UAF。
func TestV5DeepPromote_StructSymmetricWithFree(t *testing.T) {
	cg := newCodeGeneratorForTest(t)
	if cg.typeGenerator == nil {
		t.Fatal("typeGenerator not initialized")
	}
	// struct 注册：structTypes-only（区别于 class 的双表注册）
	cg.typeGenerator.structTypes["Node"] = true
	if cg.program == nil {
		cg.program = &ast.Program{}
	}
	cg.program.Statements = append(cg.program.Statements, &ast.StructStatement{
		Name: "Node",
		Fields: []*ast.FieldDeclaration{
			mkField("value", "i64", false),  // POD
			mkField("left", "Node", true),   // Node* 指针字段
			mkField("right", "Node", true),  // Node* 指针字段
		},
	})

	// C3 修复前：EnsureDeepPromoteCB 只认 classTypes → 对 struct 返回 ""（浅提升悬垂）
	cb := cg.EnsureDeepPromoteCB("Node")
	if cb != "__kaula_deeppromote_Node" {
		t.Fatalf("struct Node 的深提升 cb = %q, want __kaula_deeppromote_Node（promote/free 集合应对称）", cb)
	}
	got := cg.deepPromoteCBCode.String()
	// 指针字段递归提升且子 cb 非 NULL（自引用树：left/right 都要带上 Node 的 cb）
	if !strings.Contains(got, "kmm_v4_promote_deep(self->left, sizeof(Node), __kaula_deeppromote_Node)") {
		t.Errorf("left 指针字段应递归深提升（cb=__kaula_deeppromote_Node）；合成代码：\n%s", got)
	}
	if !strings.Contains(got, "kmm_v4_promote_deep(self->right, sizeof(Node), __kaula_deeppromote_Node)") {
		t.Errorf("right 指针字段应递归深提升（cb=__kaula_deeppromote_Node）；合成代码：\n%s", got)
	}
	// 与深释放同构性：EnsureDeepFreeCB 对同一 struct 也合成 cb（既有行为，防回归）
	if freeCB := cg.EnsureDeepFreeCB("Node"); freeCB != "__kaula_deepfree_Node" {
		t.Errorf("struct Node 的深释放 cb = %q, want __kaula_deepfree_Node", freeCB)
	}
}

// promote 判定入口 isPromotableAggregate 对 struct 必须返回 true（SOR 路由）。
func TestV5DeepPromote_isPromotableAggregate_Struct(t *testing.T) {
	cg := newCodeGeneratorForTest(t)
	cg.typeGenerator.structTypes["Pair"] = true
	if cg.program == nil {
		cg.program = &ast.Program{}
	}
	cg.program.Statements = append(cg.program.Statements, &ast.StructStatement{
		Name:   "Pair",
		Fields: []*ast.FieldDeclaration{mkField("head", "Pair", true)},
	})
	cg.AddSymbol("p", "Pair", false, "local", 1, 1)
	if !cg.statementGenerator.isPromotableAggregate("p") {
		t.Errorf("structTypes-only 类型 Pair 的变量应判定为可深提升聚合（C3 对称化）")
	}
}
