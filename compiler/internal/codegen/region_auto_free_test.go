package codegen

import (
	"strings"
	"testing"
)

// region 自动配对回收（region_auto_free.go）单元测试。

// 基本形态：region_new 后无显式 free → 函数出口自动发射 kmm5_region_free + 置 NULL
func TestRegionAutoFree_BasicScopeEnd(t *testing.T) {
	src := "fn main() {\n" +
		"    void* r = std.memory.kmm5_region_new()\n" +
		"    u8* p = as<u8*>(std.memory.kmm5_alloc_in(16, r))\n" +
		"    p[0] = 1\n" +
		"}\n"
	cCode, _ := generateV5(t, src, false)
	if !strings.Contains(cCode, "if (r != NULL) { kmm5_region_free(r); }") {
		t.Fatalf("作用域出口应自动发射 kmm5_region_free(r)；生成代码：\n%s", cCode)
	}
	if !strings.Contains(cCode, "r = NULL;") {
		t.Fatalf("自动回收后应置 r = NULL；生成代码：\n%s", cCode)
	}
}

// 显式 free → 保持现状（用户手动管理），绝不自动回收（防 double free）
func TestRegionAutoFree_ExplicitFreeWins(t *testing.T) {
	src := "fn main() {\n" +
		"    void* r = std.memory.kmm5_region_new()\n" +
		"    u8* p = as<u8*>(std.memory.kmm5_alloc_in(16, r))\n" +
		"    p[0] = 1\n" +
		"    std.memory.kmm5_region_free(r)\n" +
		"}\n"
	cCode, _ := generateV5(t, src, false)
	if strings.Contains(cCode, "auto paired reclaim") {
		t.Fatalf("显式 free 的 region 不应再自动回收（double free）；生成代码：\n%s", cCode)
	}
	if !strings.Contains(cCode, "kmm5_region_free(r);") {
		t.Fatalf("显式 free 必须保留；生成代码：\n%s", cCode)
	}
}

// 句柄写入全局变量 → 不自动回收（句柄生命周期外延到模块）
func TestRegionAutoFree_GlobalEscape(t *testing.T) {
	src := "void* g_r\n" +
		"fn main() {\n" +
		"    void* r = std.memory.kmm5_region_new()\n" +
		"    g_r = r\n" +
		"    use(g_r)\n" +
		"}\n" +
		"fn use(p: void*) {\n" +
		"}\n"
	cCode, _ := generateV5(t, src, false)
	if strings.Contains(cCode, "auto paired reclaim") {
		t.Fatalf("句柄写入全局后不应自动回收；生成代码：\n%s", cCode)
	}
}

// region 内存逃逸（返回 alloc_in 结果，依赖变量）→ 所属 region 不自动回收
func TestRegionAutoFree_MemoryReturnEscape(t *testing.T) {
	src := "fn make(r: void*) u8* {\n" +
		"    u8* p = as<u8*>(std.memory.kmm5_alloc_in(16, r))\n" +
		"    return p\n" +
		"}\n" +
		"fn main() {\n" +
		"    usep(f())\n" +
		"}\n" +
		"fn f() u8* {\n" +
		"    void* r = std.memory.kmm5_region_new()\n" +
		"    u8* p = make(r)\n" +
		"    return p\n" +
		"}\n" +
		"fn usep(p: u8*) {\n" +
		"}\n"
	cCode, _ := generateV5(t, src, false)
	if strings.Contains(cCode, "auto paired reclaim") {
		t.Fatalf("region 内存被返回（逃逸）时不应自动回收所属 region；生成代码：\n%s", cCode)
	}
}

// 借用形态（树递归 bump）：借用不妨碍自动回收——region 模型核心用法
func TestRegionAutoFree_BorrowStillAuto(t *testing.T) {
	src := "fn bump(r: void*) u8* {\n" +
		"    u8* n = as<u8*>(std.memory.kmm5_alloc_in(16, r))\n" +
		"    n[0] = 65\n" +
		"    return n\n" +
		"}\n" +
		"fn main() {\n" +
		"    void* r = std.memory.kmm5_region_new()\n" +
		"    u8* p = bump(r)\n" +
		"    i64 x = p[0]\n" +
		"    use64(x)\n" +
		"}\n" +
		"fn use64(x: i64) {\n" +
		"}\n"
	cCode, _ := generateV5(t, src, false)
	if !strings.Contains(cCode, "if (r != NULL) { kmm5_region_free(r); }") {
		t.Fatalf("借用（bump(r) + 数值读取）不应阻止自动回收；生成代码：\n%s", cCode)
	}
}

// 循环体声明的 region：每轮迭代结束自动回收（循环体作用域出口）
func TestRegionAutoFree_LoopIteration(t *testing.T) {
	src := "fn main() {\n" +
		"    i64 i = 0\n" +
		"    while i < 4 {\n" +
		"        void* r = std.memory.kmm5_region_new()\n" +
		"        u8* p = as<u8*>(std.memory.kmm5_alloc_in(16, r))\n" +
		"        p[0] = 1\n" +
		"        i = i + 1\n" +
		"    }\n" +
		"}\n"
	cCode, _ := generateV5(t, src, false)
	if !strings.Contains(cCode, "if (r != NULL) { kmm5_region_free(r); }") {
		t.Fatalf("循环体作用域出口应自动回收；生成代码：\n%s", cCode)
	}
}

// break 路径：循环内声明的 region 在 break 时回收
func TestRegionAutoFree_BreakPath(t *testing.T) {
	src := "fn main() {\n" +
		"    i64 i = 0\n" +
		"    while i < 4 {\n" +
		"        void* r = std.memory.kmm5_region_new()\n" +
		"        u8* p = as<u8*>(std.memory.kmm5_alloc_in(16, r))\n" +
		"        p[0] = 1\n" +
		"        if i == 2 {\n" +
		"            break\n" +
		"        }\n" +
		"        i = i + 1\n" +
		"    }\n" +
		"}\n"
	cCode, _ := generateV5(t, src, false)
	// break 前发射回收（region: auto paired reclaim 注释 + break）
	breakIdx := strings.Index(cCode, "break;")
	if breakIdx < 0 {
		t.Fatalf("应生成 break；生成代码：\n%s", cCode)
	}
	head := cCode[:breakIdx]
	if !strings.Contains(head, "kmm5_region_free(r)") {
		t.Fatalf("break 路径应先回收循环内声明的 region；生成代码：\n%s", cCode)
	}
}

// return 路径：提前 return 时回收已登记的 region
func TestRegionAutoFree_ReturnPath(t *testing.T) {
	src := "fn f(flag: i64) i64 {\n" +
		"    void* r = std.memory.kmm5_region_new()\n" +
		"    u8* p = as<u8*>(std.memory.kmm5_alloc_in(16, r))\n" +
		"    p[0] = 1\n" +
		"    if flag == 1 {\n" +
		"        return 1\n" +
		"    }\n" +
		"    return 0\n" +
		"}\n" +
		"fn main() {\n" +
		"    use64(f(0))\n" +
		"}\n" +
		"fn use64(x: i64) {\n" +
		"}\n"
	cCode, _ := generateV5(t, src, false)
	if strings.Count(cCode, "kmm5_region_free(r)") < 2 {
		t.Fatalf("return 路径与作用域出口都应回收 r；生成代码：\n%s", cCode)
	}
}

// 别名拷贝（把句柄赋给另一个变量）→ 不自动回收
func TestRegionAutoFree_AliasCopyEscape(t *testing.T) {
	src := "fn main() {\n" +
		"    void* r = std.memory.kmm5_region_new()\n" +
		"    void* r2 = r\n" +
		"    use(r2)\n" +
		"}\n" +
		"fn use(p: void*) {\n" +
		"}\n"
	cCode, _ := generateV5(t, src, false)
	if strings.Contains(cCode, "auto paired reclaim") {
		t.Fatalf("句柄别名拷贝后不应自动回收；生成代码：\n%s", cCode)
	}
}

// 传给会回收 region 的函数 → 不自动回收（防被调方 free + 本方 double free）
func TestRegionAutoFree_FreeingCalleeEscape(t *testing.T) {
	src := "fn destroy(r: void*) {\n" +
		"    std.memory.kmm5_region_free(r)\n" +
		"}\n" +
		"fn main() {\n" +
		"    void* r = std.memory.kmm5_region_new()\n" +
		"    destroy(r)\n" +
		"}\n"
	cCode, _ := generateV5(t, src, false)
	count := strings.Count(cCode, "auto paired reclaim")
	if count != 0 {
		t.Fatalf("传给会回收 region 的函数不应自动回收（防 double free）；命中 %d 处；生成代码：\n%s", count, cCode)
	}
}
