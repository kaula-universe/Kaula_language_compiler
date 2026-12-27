package codegen

import (
	"regexp"
	"strings"
	"testing"
)

// 本组用例锁定 #[no_kmm] 的强化语义：
//
//	被标注的函数体内，编译器不发射任何 KMM 生命周期代码——
//	函数级/块级作用域（scope_push/pop、survivor checkpoint/rewind）、
//	per-object 回收（survivor_free / deepfree / string_survivor_free）、
//	跨作用域提升（promote / string_clone_global）、region 自动配对回收。
//
// 旧语义只关函数级 scope，块级作用域、survivor_free、promote 仍照发，
// 于是"我只要一段和 C 库对接、生命周期我自己管"的函数里仍然混进 KMM
// 记账代码。函数片段用 `// __KAULA_FUNC_BEGIN <name> <seq>` /
// `// __KAULA_FUNC_END <seq>` 标记切出（函数级增量缓存标记）。

// noKMMTokenRe 匹配 KMM 记号；属性名本身（#[no_kmm]）不算代码。
var noKMMTokenRe = regexp.MustCompile(`(?i)kmm\w*`)

// funcSnippet 截出某个函数的生成片段（含 BEGIN/END 标记之间）。
func funcSnippet(t *testing.T, c, name string) string {
	t.Helper()
	marker := "// __KAULA_FUNC_BEGIN " + name + " "
	i := strings.Index(c, marker)
	if i < 0 {
		t.Fatalf("生成的 C 里找不到函数 %q 的起始标记，实际：\n%s", name, c)
	}
	rest := c[i:]
	if j := strings.Index(rest, "\n// __KAULA_FUNC_END"); j >= 0 {
		return rest[:j]
	}
	t.Fatalf("生成的 C 里找不到函数 %q 的结束标记，实际：\n%s", name, rest)
	return ""
}

// assertNoKMMCode 断言片段里没有任何 KMM 记号。
func assertNoKMMCode(t *testing.T, label, snippet string) {
	t.Helper()
	cleaned := strings.ReplaceAll(snippet, "#[no_kmm]", "")
	if bad := noKMMTokenRe.FindAllString(cleaned, -1); len(bad) > 0 {
		t.Errorf("%s: #[no_kmm] 函数体内不应出现 KMM 代码，实际命中 %v\n%s", label, bad, snippet)
	}
}

// TestNoKMMBranchesClean 分支内的块级作用域、survivor 回收、String 回收
// 都不得出现。
func TestNoKMMBranchesClean(t *testing.T) {
	src := `import std.memory
#[no_kmm]
fn pick(bool flag) i64 {
    auto total = 0
    if flag {
        void* buf = std.memory.std_malloc(32)
        String s = "hello" + "world"
        total = s.length()
    } else {
        total = 2
    }
    return total
}
fn main() { auto v = pick(true) }
`
	c := generateForTest(t, src)
	snippet := funcSnippet(t, c, "pick")
	assertNoKMMCode(t, "if/else", snippet)
	// 系统 malloc 语义保留：std_malloc 原样调用（hosted 模式不重写）。
	if !strings.Contains(snippet, "std_malloc(32)") {
		t.Errorf("应保留 std_malloc(32) 调用，实际：\n%s", snippet)
	}
}

// TestNoKMMLoopsClean 循环体（while/for）内的作用域与回收同样不得出现。
func TestNoKMMLoopsClean(t *testing.T) {
	src := `#[no_kmm]
fn loops(i64 n) i64 {
    auto acc = 0
    auto i = 0
    while i < n {
        String s = "aaaaaaaaaaaaaaaaaaaaaaaa" + "bbbbbbbbbbbbbbbbbbbbbbbb"
        acc = acc + s.length()
        i = i + 1
    }
    for j in range(0, n) {
        acc = acc + j
    }
    return acc
}
fn main() { auto v = loops(3) }
`
	c := generateForTest(t, src)
	assertNoKMMCode(t, "while/for", funcSnippet(t, c, "loops"))
}

// TestNoKMMClassInstanceNoDeepFree 函数内新建的 class 实例不做深释放、
// 不做 per-object 回收（内存交回用户）。
func TestNoKMMClassInstanceNoDeepFree(t *testing.T) {
	src := `class Point {
    x: i64
    constructor() {
        self.x = 0
    }
    fn get() i64 {
        return self.x
    }
}
#[no_kmm]
fn use_class(i64 n) i64 {
    Point p = Point()
    p.x = n
    return p.get()
}
fn main() { auto v = use_class(3) }
`
	c := generateForTest(t, src)
	snippet := funcSnippet(t, c, "use_class")
	assertNoKMMCode(t, "class instance", snippet)
	if strings.Contains(snippet, "deepfree") {
		t.Errorf("class 实例不应生成深释放回调调用，实际：\n%s", snippet)
	}
}

// TestNoKMMStringReturnNoPromote 返回 String 时不发射 string_clone_global
// （promote）——没有 KMM 作用域会在返回时回卷，无需提升。
func TestNoKMMStringReturnNoPromote(t *testing.T) {
	src := `#[no_kmm]
fn join(String a, String b) String {
    String s = a + b
    String t = s + a
    return t
}
fn main() { String v = join("a", "b") }
`
	c := generateForTest(t, src)
	assertNoKMMCode(t, "String return", funcSnippet(t, c, "join"))
}

// TestNoKMMPointerReturnNoEscapeError 由 std_malloc 分配的局部指针返回是
// 合法的手动管理场景：不得因为"分配大小未知"报 return escape 错误。
// （改造前该写法直接编译失败，提示改用 kmm_v4_global_alloc。）
func TestNoKMMPointerReturnNoEscapeError(t *testing.T) {
	src := `import std.memory
#[no_kmm]
fn make() i64* {
    i64* buf = as<i64*>(std.memory.std_malloc(8))
    buf[0] = 7
    return buf
}
fn main() { i64* p = make() }
`
	// generateForTest 在 codegen 报错时直接 Fatal，这里能走到下面即说明
	// 没有 return escape 误报。
	c := generateForTest(t, src)
	assertNoKMMCode(t, "pointer return", funcSnippet(t, c, "make"))
}

// TestNoKMMOnMainClean 主函数也可以标 #[no_kmm]。
func TestNoKMMOnMainClean(t *testing.T) {
	src := `#[no_kmm]
fn main() {
    String s = "aaaaaaaaaaaaaaaaaaaaaaaa" + "bbbbbbbbbbbbbbbbbbbbbbbb"
    i64 n = s.length()
}
`
	c := generateForTest(t, src)
	assertNoKMMCode(t, "no_kmm main", funcSnippet(t, c, "main"))
}

// TestNormalFunctionKeepsKMMScope 反向保护：普通函数仍必须套 KMM 骨架，
// 避免 #[no_kmm] 的闸门误伤其它函数。
func TestNormalFunctionKeepsKMMScope(t *testing.T) {
	src := `import std.memory
fn keep(i64 n) i64 {
    if n > 0 {
        void* buf = std.memory.std_malloc(16)
        String s = "hello" + "world"
        return s.length()
    }
    return 0
}
fn main() { auto v = keep(1) }
`
	c := generateForTest(t, src)
	snippet := funcSnippet(t, c, "keep")
	if !strings.Contains(snippet, "kmm_v4_survivor_checkpoint()") {
		t.Errorf("普通函数应保留 survivor checkpoint，实际：\n%s", snippet)
	}
	if !strings.Contains(snippet, "KMM_V4_SCOPE") {
		t.Errorf("普通函数应保留 KMM 作用域，实际：\n%s", snippet)
	}
}
