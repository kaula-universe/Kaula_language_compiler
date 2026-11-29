package codegen

import (
	"strings"
	"testing"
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
