package codegen

import (
	"strings"
	"testing"

	"kaula/internal/config"
)

// Bug3 回归：聚合结构（class/struct）的 String 字段与外部 String 变量共享载荷，
// __kaula_deepfree_T 与作用域出口 string_survivor_free 会对同一堆指针各释放一次
// （survivor slab 路径重复入垃圾箱 → 槽位二次发放 → 静默内存损坏）。
// 修复口径：所有权跨界一律 clone（string_copy，SSO 感知）——见 ownership_clone.go。

const ownershipFieldLongSrc = "import std.io\n" +
	"import std.string\n" +
	"class SnakeGame {\n" +
	"    savePath: String\n" +
	"    statsPath: String\n" +
	"    title: String\n" +
	"    score: i64\n" +
	"    constructor(String save, String stats, String t) {\n" +
	"        self.savePath = save\n" +
	"        self.statsPath = stats\n" +
	"        self.title = t\n" +
	"        self.score = 0\n" +
	"    }\n" +
	"}\n" +
	"fn main() {\n" +
	"    String save = std.string.create(\"savefile_for_the_whole_game_progress_and_checkpoints.dat\")\n" +
	"    String stats = std.string.create(\"statistics_file_long_name_for_the_game_storage.dat\")\n" +
	"    String t = std.string.create(\"a_very_long_snake_game_title_exceeding_sso\")\n" +
	"    SnakeGame g = SnakeGame(save, stats, t)\n" +
	"    std.io.println(g.title)\n" +
	"}\n"

// 构造器体内 param → String 字段赋值必须是 clone-on-write（先克隆、再释放旧载荷、
// 后写入），而不是浅指针拷贝。
func TestStringFieldOwnership_ConstructorCloneOnWrite(t *testing.T) {
	cCode := generateWithEscape(t, ownershipFieldLongSrc, nil)
	if !strings.Contains(cCode, "string_copy(save)") ||
		!strings.Contains(cCode, "string_copy(stats)") ||
		!strings.Contains(cCode, "string_copy(t)") {
		t.Fatalf("构造器 String 字段赋值必须 clone-on-write（string_copy）:\n%s", cCode)
	}
	if strings.Contains(cCode, "self->savePath = save;") {
		t.Fatalf("构造器字段赋值不得浅拷贝共享载荷（double free 根因）:\n%s", cCode)
	}
	// clone-on-write 的顺序不变量：先克隆后释放（自赋值 g.f = g.f 场景安全）。
	// 只在构造器函数体内检查——deepfree 回调定义里也有 string_survivor_free
	// (self->savePath) 字样，会干扰全局索引比较。
	ctorIdx := strings.Index(cCode, "SnakeGame* SnakeGame_new(")
	ctorBody := cCode[ctorIdx:]
	cwIdx := strings.Index(ctorBody, "String __kaula_field_clone = string_copy(save);")
	freeIdx := strings.Index(ctorBody, "string_survivor_free(self->savePath);")
	if cwIdx < 0 || freeIdx < 0 || cwIdx > freeIdx {
		t.Fatalf("clone-on-write 必须先克隆后释放旧载荷:\n%s", cCode)
	}
}

// 直接字段写入 obj.field = s 同样必须 clone-on-write。
func TestStringFieldOwnership_DirectFieldWriteClones(t *testing.T) {
	src := "import std.io\n" +
		"import std.string\n" +
		"class SnakeGame {\n" +
		"    savePath: String\n" +
		"    score: i64\n" +
		"    constructor() {\n        self.score = 0\n    }\n" +
		"}\n" +
		"fn main() {\n" +
		"    String save = std.string.create(\"savefile_for_the_whole_game_progress_and_checkpoints.dat\")\n" +
		"    SnakeGame g = SnakeGame()\n" +
		"    g.savePath = save\n" +
		"    std.io.println(g.savePath)\n" +
		"}\n"
	cCode := generateWithEscape(t, src, nil)
	if !strings.Contains(cCode, "string_copy(save)") {
		t.Fatalf("直接字段写入必须 clone-on-write:\n%s", cCode)
	}
	if strings.Contains(cCode, "g->savePath = save;") {
		t.Fatalf("字段写入不得浅拷贝共享载荷:\n%s", cCode)
	}
}

// 临时表达式右值（std.string.create 的返回值）保持浅赋值：其载荷仅由字段持有，
// 浅赋值恰好单次释放；克隆反而会造成载荷泄漏。
func TestStringFieldOwnership_TempRHSStaysShallow(t *testing.T) {
	src := "import std.io\n" +
		"import std.string\n" +
		"class SnakeGame {\n" +
		"    title: String\n" +
		"    constructor() {\n    }\n" +
		"}\n" +
		"fn main() {\n" +
		"    SnakeGame g = SnakeGame()\n" +
		"    g.title = std.string.create(\"a_very_long_snake_game_title_exceeding_sso\")\n" +
		"    std.io.println(g.title)\n" +
		"}\n"
	cCode := generateWithEscape(t, src, nil)
	if strings.Contains(cCode, "string_copy(string_create(") {
		t.Fatalf("临时表达式右值必须保持浅赋值（克隆会泄漏临时载荷）:\n%s", cCode)
	}
	if !strings.Contains(cCode, "g->title = string_create(") {
		t.Fatalf("临时右值浅赋值路径被破坏:\n%s", cCode)
	}
}

// 字段读入局部变量（声明与赋值两种形态）必须 clone-on-read。
func TestStringFieldOwnership_FieldReadClones(t *testing.T) {
	src := "import std.io\n" +
		"import std.string\n" +
		"class SnakeGame {\n" +
		"    savePath: String\n" +
		"    constructor() {\n    }\n" +
		"}\n" +
		"fn main() {\n" +
		"    SnakeGame g = SnakeGame()\n" +
		"    g.savePath = std.string.create(\"savefile_for_the_whole_game_progress_and_checkpoints.dat\")\n" +
		"    String local = g.savePath\n" +
		"    local = g.savePath\n" +
		"    std.io.println(local)\n" +
		"}\n"
	cCode := generateWithEscape(t, src, nil)
	if strings.Contains(cCode, "String local = g->savePath;") {
		t.Fatalf("字段读入局部变量不得浅拷贝共享载荷:\n%s", cCode)
	}
	if strings.Count(cCode, "string_copy(g->savePath)") < 2 {
		t.Fatalf("声明与赋值两处字段读取都必须 clone-on-read:\n%s", cCode)
	}
}

// return 聚合 String 字段 / return String 形参必须 clone-on-return；
// return String 局部变量不受影响（return 路径已排除其回收，载荷单次释放）。
func TestStringFieldOwnership_ReturnClones(t *testing.T) {
	src := "import std.io\n" +
		"import std.string\n" +
		"class SnakeGame {\n" +
		"    savePath: String\n" +
		"    constructor() {\n    }\n" +
		"}\n" +
		"fn pick(g: SnakeGame) String {\n" +
		"    return g.savePath\n" +
		"}\n" +
		"fn passthrough(s: String) String {\n" +
		"    return s\n" +
		"}\n" +
		"fn fromLocal() String {\n" +
		"    String local = std.string.create(\"a_very_long_snake_game_title_exceeding_sso\")\n" +
		"    return local\n" +
		"}\n" +
		"fn main() {\n" +
		"    SnakeGame g = SnakeGame()\n" +
		"    g.savePath = std.string.create(\"savefile_for_the_whole_game_progress_and_checkpoints.dat\")\n" +
		"    String a = pick(g)\n" +
		"    String b = passthrough(a)\n" +
		"    String c = fromLocal()\n" +
		"    std.io.println(a)\n" +
		"    std.io.println(b)\n" +
		"    std.io.println(c)\n" +
		"}\n"
	cCode := generateWithEscape(t, src, nil)
	if !strings.Contains(cCode, "return string_copy(g->savePath);") {
		t.Fatalf("return 聚合 String 字段必须 clone-on-return:\n%s", cCode)
	}
	if !strings.Contains(cCode, "return string_copy(s);") {
		t.Fatalf("return String 形参必须 clone-on-return:\n%s", cCode)
	}
	// return 局部变量保持原路径（无克隆）
	if strings.Contains(cCode, "return string_copy(local);") {
		t.Fatalf("return String 局部变量不得克隆（return 路径已排除其回收，载荷单次释放）:\n%s", cCode)
	}
}

// 循环内反复 clone-on-write 必须释放旧载荷——数据收敛（不随迭代数增长）。
func TestStringFieldOwnership_LoopCloneReleasesPrevious(t *testing.T) {
	src := "import std.io\n" +
		"import std.string\n" +
		"class SnakeGame {\n" +
		"    title: String\n" +
		"    constructor() {\n    }\n" +
		"}\n" +
		"fn main() {\n" +
		"    SnakeGame g = SnakeGame()\n" +
		"    for i in range(4) {\n" +
		"        String t = std.string.create(\"iteration_payload_long_enough_for_heap\")\n" +
		"        g.title = t\n" +
		"    }\n" +
		"    std.io.println(g.title)\n" +
		"}\n"
	cCode := generateWithEscape(t, src, nil)
	if !strings.Contains(cCode, "string_copy(t)") {
		t.Fatalf("循环内字段写入必须 clone-on-write:\n%s", cCode)
	}
	if !strings.Contains(cCode, "string_survivor_free(g->title); /* release previous owned payload") {
		t.Fatalf("循环内反复写入必须释放旧自有载荷（否则 survivor 段随迭代线性增长）:\n%s", cCode)
	}
}

// ---------------------------------------------------------------------------
// Bug2：string_create 的 Move/Copy 语义 + std.string.borrow 借用视图
// ---------------------------------------------------------------------------

// string_create 是**复制**语义：`String text = std.string.create(data)` 生成
// string_create(data)（载荷拷入 SSO/新缓冲区），随后对源缓冲区 data 的回收
// （kmm 来源 → kmm_v4_survivor_free）不会造成悬垂——这是有意为之的正确行为。
func TestStringCreateCopySemantics_SourceReclaimSafe(t *testing.T) {
	// 单测环境无法解析 std.fs 模块目录，源缓冲区用 extern fn 声明；
	// std.fs.fs_read_file（KMM 来源）场景由 test/string_ownership_semantics.kl
	// 端到端覆盖：生成的 C 为 string_create(data) + kmm_v4_survivor_free(data)。
	src := "extern fn ext_data() -> char*\n" +
		"import std.io\n" +
		"import std.string\n" +
		"fn main() {\n" +
		"    char* data = ext_data()\n" +
		"    String text = std.string.create(data)\n" +
		"    std.io.println(text)\n" +
		"}\n"
	cCode := generateWithEscape(t, src, nil)
	if !strings.Contains(cCode, "String text = string_create(data);") {
		t.Fatalf("string_create 必须是复制语义（string_create(data) 拷贝载荷）:\n%s", cCode)
	}
	// extern 来源按其所有权约定跳过回收；KMM 来源（std.fs.fs_read_file 的
	// kmm_v4_malloc 缓冲区）在端到端语料中生成 kmm_v4_survivor_free(data)。
	if !strings.Contains(cCode, "skip survivor_free for data (extern-origin") {
		t.Fatalf("extern 来源源缓冲区按约定跳过回收:\n%s", cCode)
	}
}

// std.string.borrow 是**借用**语义（零拷贝视图）：长串直接别名源缓冲区。
// 编译器对借用视图变量必须跳过结构性回收（string_survivor_free），否则
// 源缓冲区在 survivor 段时会被视图提前释放 → 源所有者再释放 → double free。
func TestStringBorrow_SkipsStructuralFree(t *testing.T) {
	src := "extern fn ext_data() -> char*\n" +
		"import std.io\n" +
		"import std.string\n" +
		"fn main() {\n" +
		"    char* data = ext_data()\n" +
		"    String view = std.string.borrow(data)\n" +
		"    std.io.println(view)\n" +
		"}\n"
	cCode := generateWithEscape(t, src, nil)
	if !strings.Contains(cCode, "String view = string_borrow(data);") {
		t.Fatalf("std.string.borrow 必须生成零拷贝 string_borrow:\n%s", cCode)
	}
	if strings.Contains(cCode, "string_survivor_free(view)") {
		t.Fatalf("借用视图变量不得被结构性回收（载荷归源缓冲区所有）:\n%s", cCode)
	}
	if !strings.Contains(cCode, "borrowed view, payload owned by source buffer") {
		t.Fatalf("借用视图跳过必须带可审计注释:\n%s", cCode)
	}
}

// 借用视图跨函数返回：返回值独占克隆（string_copy），调用方的结构性回收
// 不会释放仍归源缓冲区所有者所有的内存。
func TestStringBorrow_ReturnClones(t *testing.T) {
	src := "extern fn ext_data() -> char*\n" +
		"import std.io\n" +
		"import std.string\n" +
		"fn view() String {\n" +
		"    char* data = ext_data()\n" +
		"    String v = std.string.borrow(data)\n" +
		"    return v\n" +
		"}\n" +
		"fn main() {\n" +
		"    String out = view()\n" +
		"    std.io.println(out)\n" +
		"}\n"
	cCode := generateWithEscape(t, src, nil)
	// F17 求值提升会把克隆挂到 __typeof__ 临时变量上，两种形态都接受
	if !strings.Contains(cCode, "return string_copy(v);") &&
		!strings.Contains(cCode, "= string_copy(v);") {
		t.Fatalf("借用视图跨函数返回必须克隆（string_copy），否则调用方回收释放源缓冲区:\n%s", cCode)
	}
}

// ---------------------------------------------------------------------------
// Bug1：循环内纯字面量长字符串 → 静态常量别名（零堆分配、零拷贝）
// ---------------------------------------------------------------------------

// 循环体内的纯字面量（含 std.string.create 包装与拼接链）生成
// static const char 数组 + string_wrap 别名，不再逐轮 string_create。
func TestLoopStringLiteral_StaticAlias(t *testing.T) {
	src := "import std.io\n" +
		"import std.string\n" +
		"fn main() {\n" +
		"    for i in range(4) {\n" +
		"        String border = std.string.create(\"+----------------------------------------+\")\n" +
		"        std.io.println(border, \" row \", i)\n" +
		"    }\n" +
		"    for i in range(2) {\n" +
		"        String sep = std.string.create(\"[======\" + \"------\" + \"======]\")\n" +
		"        std.io.println(sep)\n" +
		"    }\n" +
		"}\n"
	cCode := generateWithEscape(t, src, nil)
	if !strings.Contains(cCode, "static const char __kaula_static_str_") {
		t.Fatalf("循环内纯字面量长字符串必须生成静态常量别名:\n%s", cCode)
	}
	if strings.Count(cCode, "string_wrap(__kaula_static_str_") != 2 {
		t.Fatalf("两处循环字面量都应走 string_wrap 别名（拼接链折叠）:\n%s", cCode)
	}
	if strings.Contains(cCode, "string_create(\"+----") {
		t.Fatalf("循环内字面量不得再走 string_create（每轮堆分配+拷贝）:\n%s", cCode)
	}
}

// 变异场景（string_set_char_at）保守回退 string_create，防止污染共享静态常量。
func TestLoopStringLiteral_MutationFallsBackToCreate(t *testing.T) {
	src := "import std.io\n" +
		"import std.string\n" +
		"fn main() {\n" +
		"    for i in range(2) {\n" +
		"        String mutableLit = std.string.create(\"abcdefghijklmnopqrstuvwxyz\")\n" +
		"        std.string.string_set_char_at(mutableLit, 0, 'Z')\n" +
		"        std.io.println(mutableLit)\n" +
		"    }\n" +
		"}\n"
	cCode := generateWithEscape(t, src, nil)
	if strings.Contains(cCode, "string_wrap(__kaula_static_str_") {
		t.Fatalf("被变异的循环字面量必须保守回退 string_create（静态常量不可变）:\n%s", cCode)
	}
	if !strings.Contains(cCode, "string_create(\"abcdefghijklmnopqrstuvwxyz\")") {
		t.Fatalf("变异场景应保持既有 string_create 路径:\n%s", cCode)
	}
}

// 循环内重赋值场景同样保守回退；短字面量（≤SSO）走既有 SSO 路径不别名。
func TestLoopStringLiteral_ReassignAndShortLiteral(t *testing.T) {
	src := "import std.io\n" +
		"import std.string\n" +
		"fn main() {\n" +
		"    String kept = \"\"\n" +
		"    for i in range(2) {\n" +
		"        kept = std.string.create(\"outer_scope_visible_long_literal\")\n" +
		"    }\n" +
		"    std.io.println(kept)\n" +
		"    for i in range(3) {\n" +
		"        String dot = std.string.create(\".\")\n" +
		"        std.io.println(dot)\n" +
		"    }\n" +
		"}\n"
	cCode := generateWithEscape(t, src, nil)
	if strings.Contains(cCode, "string_wrap(__kaula_static_str_") {
		t.Fatalf("赋值目标（非循环内声明）不得别名:\n%s", cCode)
	}
	if !strings.Contains(cCode, "string_create(\"outer_scope_visible_long_literal\")") {
		t.Fatalf("重赋值场景应保持既有路径:\n%s", cCode)
	}
}

// ---------------------------------------------------------------------------
// 有界指针（Extent-Tracked Raw Pointers）——debug 护栏发射 / 可证明豁免 /
// release 零发射
// ---------------------------------------------------------------------------

// debug（enableOverflowCheck）下：运行期索引访问发射 kaula_bounds_idx 护栏；
// 字面量可证明安全的访问零检查（读与写同构）。
func TestPointerBounds_DebugGuardEmitted(t *testing.T) {
	// 注意：不用「i64 idx = 2」——声明初始化常量会被 sema 值域分析证明
	// 恒为 2（<4），从而省略护栏。这里用「重新赋值」使值域失效，模拟真正的
	// 运行期不可证索引。
	cCode := generateWithEscape(t, "fn main() {\n"+
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n"+
		"    i64 idx = 0\n"+
		"    idx = 2\n"+
		"    p[idx] = 8\n"+
		"    std.io.println(p[idx])\n"+
		"}\n", nil)
	if !strings.Contains(cCode, "kaula_bounds_idx((uint64_t)(idx), (uint64_t)(4))") {
		t.Fatalf("debug 下运行期索引必须发射护栏（容量 16B/4 元素）：\n%s", cCode)
	}
	// 字面量可证明安全（p[3] < 4）→ 零检查
	if strings.Contains(cCode, "kaula_bounds_idx((uint64_t)(3)") {
		t.Fatalf("可证明安全的字面量访问不得发射护栏：\n%s", cCode)
	}
}

// --release：护栏与溢出检查已解耦，release 仍发射护栏（绝对越界安全）。
func TestPointerBounds_ReleaseStillGuards(t *testing.T) {
	prog := parse("fn main() {\n"+
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n"+
		"    i64 idx = 0\n"+
		"    idx = 2\n"+
		"    p[idx] = 8\n"+
		"}\n")
	cfg := config.DefaultConfig()
	cfg.Release = true
	cg := NewCodeGenerator(cfg)
	cCode := cg.Generate(prog)
	if cg.HasErrors() {
		t.Fatalf("codegen errors: %v", cg.Errors())
	}
	if !strings.Contains(cCode, "kaula_bounds_idx((uint64_t)(idx), (uint64_t)(4))") {
		t.Fatalf("--release 必须发射越界护栏（绝对越界安全）：\n%s", cCode)
	}
}

// --no-bounds-check：显式逃生舱，关闭全部运行期护栏。
func TestPointerBounds_NoBoundsCheckDisables(t *testing.T) {
	prog := parse("fn main() {\n"+
		"    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))\n"+
		"    i64 idx = 0\n"+
		"    idx = 2\n"+
		"    p[idx] = 8\n"+
		"}\n")
	cfg := config.DefaultConfig()
	cfg.NoBoundsCheck = true
	cg := NewCodeGenerator(cfg)
	cCode := cg.Generate(prog)
	if cg.HasErrors() {
		t.Fatalf("codegen errors: %v", cg.Errors())
	}
	if strings.Contains(cCode, "kaula_bounds_idx") {
		t.Fatalf("--no-bounds-check 必须关闭全部护栏：\n%s", cCode)
	}
}

// 容量登记必须来自 malloc-like 分配的常量字节数（16 字节 / sizeof(i32)=4）。
func TestPointerBounds_ExtentFromAllocationBytes(t *testing.T) {
	cCode := generateWithEscape(t, "fn main() {\n"+
		"    i64* q = as<i64*>(std.memory.kmm_v4_alloc(64))\n"+
		"    q[8] = 1\n"+
		"}\n", nil)
	// 64/8 = 8 元素；q[8] 越界线外 → debug 护栏发射，容量为 8
	if !strings.Contains(cCode, "(uint64_t)(8))") {
		t.Fatalf("容量必须按分配字节数换算（64B/8B=8 元素）：\n%s", cCode)
	}
}
