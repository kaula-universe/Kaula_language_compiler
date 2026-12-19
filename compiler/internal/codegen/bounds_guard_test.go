package codegen

import (
	"strings"
	"testing"

	"kaula/internal/config"
	"kaula/internal/sema"
)

// 越界护栏（kaula_bounds_idx）语义测试。
//
// 语义基线（与 Rust 对齐）：
//   - 默认（debug/release 均）对「编译期无法静态证明安全」的索引发射运行期护栏，
//     越界即 FATAL —— 绝对越界安全；
//   - 字面量索引 / sema 值域分析已证明安全的索引 → 零检查（零开销）；
//   - --no-bounds-check 显式关闭全部护栏（逃生舱，等同 Rust unsafe / C 裸指针）。
//
// 覆盖范围：字符串 s[i]、定长数组 arr[i]、struct 成员数组 s.arr[i]、有界堆指针 p[i]。

func genBounds(src string, cfg *config.Config) string {
	prog := parse(src)
	sa := sema.NewSemanticAnalyzer()
	sa.Analyze(prog)
	cg := NewCodeGenerator(cfg)
	c := cg.Generate(prog)
	if cg.HasErrors() {
		panic(cg.Errors())
	}
	return c
}

// 1. debug 默认发射护栏：字符串 + 定长数组 + 成员数组 + 堆指针。
func TestBoundsGuardEmittedByDefault(t *testing.T) {
	cases := []struct {
		name    string
		src     string
		needle  string
	}{
		{
			"字符串下标",
			`fn main() {
    string s = "hello"
    i64 i = 0
    i = 3
    println(s[i])
}`,
			"string_data(s)[kaula_bounds_idx((uint64_t)(i), (uint64_t)string_length(s))]",
		},
		{
			"定长数组下标",
			`fn main() {
    i32 arr[5] = {1,2,3,4,5}
    i64 i = 0
    i = 100
    println(arr[i])
}`,
			"arr[kaula_bounds_idx((uint64_t)(i), (uint64_t)(5))]",
		},
		{
			"struct 成员数组下标",
			`struct S {
    arr: [5]i32
}
fn main() {
    S s = S{}
    i64 i = 0
    i = 100
    println(s.arr[i])
}`,
			"s.arr[kaula_bounds_idx((uint64_t)(i), (uint64_t)(5))]",
		},
		{
			"有界堆指针下标",
			`fn main() {
    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))
    i64 i = 0
    i = 100
    p[i] = 8
}`,
			"kaula_bounds_idx((uint64_t)(i), (uint64_t)(4))",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := genBounds(tc.src, config.DefaultConfig())
			if !strings.Contains(c, tc.needle) {
				t.Fatalf("默认模式必须发射护栏 %q，得到：\n%s", tc.needle, c)
			}
		})
	}
}

// 2. release 仍发射护栏（护栏与溢出检查解耦，绝对越界安全）。
func TestBoundsGuardEmittedInRelease(t *testing.T) {
	src := `fn main() {
    i32 arr[5] = {1,2,3,4,5}
    i64 i = 0
    i = 100
    println(arr[i])
}`
	cfg := config.DefaultConfig()
	cfg.Release = true
	c := genBounds(src, cfg)
	if !strings.Contains(c, "arr[kaula_bounds_idx((uint64_t)(i), (uint64_t)(5))]") {
		t.Fatalf("release 必须发射越界护栏，得到：\n%s", c)
	}
}

// 3. --no-bounds-check 逃生舱：关闭全部护栏（裸下标）。
func TestBoundsGuardDisabledByNoBoundsCheck(t *testing.T) {
	src := `fn main() {
    i32 arr[5] = {1,2,3,4,5}
    i64 i = 0
    i = 100
    println(arr[i])
}`
	cfg := config.DefaultConfig()
	cfg.NoBoundsCheck = true
	c := genBounds(src, cfg)
	if strings.Contains(c, "kaula_bounds_idx") {
		t.Fatalf("--no-bounds-check 必须关闭全部护栏，得到：\n%s", c)
	}
	if !strings.Contains(c, "arr[i]") {
		t.Fatalf("--no-bounds-check 下应退化为裸下标 arr[i]，得到：\n%s", c)
	}
}

// 4. 字面量索引可静态证明安全 → 零检查（零开销）。
func TestBoundsGuardSkipsLiteralSafe(t *testing.T) {
	src := `fn main() {
    i32 arr[5] = {1,2,3,4,5}
    println(arr[2])
}`
	c := genBounds(src, config.DefaultConfig())
	if strings.Contains(c, "kaula_bounds_idx") {
		t.Fatalf("字面量索引 2<5 应零检查，得到：\n%s", c)
	}
	if !strings.Contains(c, "arr[2]") {
		t.Fatalf("应生成裸下标 arr[2]，得到：\n%s", c)
	}
}

// 5. 切片 []T（类型系统内构造）跨函数边界：C1 字面量登记长度 + C2 隐式长度参数。
func TestSliceBoundsLiteralAndParam(t *testing.T) {
	t.Run("切片字面量下标护栏", func(t *testing.T) {
		src := `fn main() {
    []i32 arr = [1, 3, 1990]
    i64 i = 0
    i = 100
    println(arr[i])
}`
		c := genBounds(src, config.DefaultConfig())
		if !strings.Contains(c, "arr[kaula_bounds_idx((uint64_t)(i), (uint64_t)(3))]") {
			t.Fatalf("切片字面量必须登记长度 3 并发射护栏，得到：\n%s", c)
		}
	})
	t.Run("切片形参跨函数边界", func(t *testing.T) {
		src := `fn sum(arr: []i32) -> i64 {
    i64 i = 0
    i = 100
    return arr[i]
}

fn main() {
    []i32 arr = [1, 3, 1990]
    println(sum(arr))
}`
		c := genBounds(src, config.DefaultConfig())
		// 签名与 forward decl 追加隐式长度参数
		if !strings.Contains(c, "sum(int32_t* arr, size_t __kaula_len_arr)") {
			t.Fatalf("切片形参必须追加隐式长度参数，得到：\n%s", c)
		}
		// 函数体内护栏用隐式长度参数做上界
		if !strings.Contains(c, "arr[kaula_bounds_idx((uint64_t)(i), (uint64_t)(__kaula_len_arr))]") {
			t.Fatalf("切片形参护栏必须用 __kaula_len_arr 做上界，得到：\n%s", c)
		}
		// 调用点自动传长度（切片字面量元素个数）
		if !strings.Contains(c, "sum(arr, 3)") {
			t.Fatalf("调用点必须自动传长度 3，得到：\n%s", c)
		}
	})
	t.Run("裸指针形参不带长度保留C语义", func(t *testing.T) {
		src := `fn f(p: i32*) -> i64 {
    i64 i = 0
    i = 100
    return p[i]
}

fn main() {
    i32* p = as<i32*>(std.memory.kmm_v4_alloc(16))
    println(f(p))
}`
		c := genBounds(src, config.DefaultConfig())
		// 裸指针形参不应追加隐式长度参数（强转通道，类型系统之外）
		if strings.Contains(c, "__kaula_len_p") {
			t.Fatalf("裸指针形参不得追加隐式长度参数（强转通道保留 C 语义），得到：\n%s", c)
		}
	})
}
