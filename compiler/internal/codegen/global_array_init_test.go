package codegen

import (
	"strings"
	"testing"

	"kaula/internal/config"
	"kaula/internal/lexer"
	"kaula/internal/parser"
	"kaula/internal/sema"
)

// 回归：全局定长数组的数组字面量初始化器被静默丢弃。
//
// 缺陷现场：全局变量生成路径把「非字符串字面量」的初始化器无条件替换为
// {0}，数组字面量也不例外——
//
//	u64 K[4] = [11, 22, 33, 44]
//
// 生成 `uint64_t K[4] = {0};`，零告警零错误，编译期丢弃全部初始值，
// 运行期读到全 0（自举 std.hash 的 SHA512_K 常量表触发）。
//
// 修复后与局部路径对齐：数组字面量 → brace 初始化器，逐元素生成；
// 短于声明尺寸时交给 C 语义零填充，超尺寸由 clang 编译期报错。
func TestGlobalArrayLiteralInitializer(t *testing.T) {
	src := `u64 K[4] = [11, 22, 33, 44]
u32 B[3] = [100, 200, 300]
i64 S[2] = [-1, -5]
u64 M[2] = [0x428a2f98d728ae22, 0xab1c5ed5da6d8118]
u64 PART[6] = [1, 2, 3]

fn main() -> i32 {
    return 0
}`

	prog := parser.NewParser(lexer.NewLexer(src)).Parse()
	sema.NewSemanticAnalyzer().Analyze(prog)
	cg := NewCodeGenerator(config.DefaultConfig())
	code := cg.Generate(prog)

	cases := []struct {
		name string
		want string
	}{
		{"u64 全局数组字面量", "uint64_t K[4] = { 11, 22, 33, 44 };"},
		{"u32 全局数组字面量", "uint32_t B[3] = { 100, 200, 300 };"},
		{"i64 负数字面量", "int64_t S[2] = { -1, -5 };"},
		{"u64 大常数", "uint64_t M[2] = { 4794697086780616226, 12329834152419229976 };"},
		{"短初始化器零填充", "uint64_t PART[6] = { 1, 2, 3 };"},
	}
	for _, c := range cases {
		if !strings.Contains(code, c.want) {
			t.Errorf("%s: 期望包含 %q，实际生成中未找到（该缺陷会静默丢数据）", c.name, c.want)
		}
	}
	// 声明处仍不得出现吞初始化器的形态
	if strings.Contains(code, "uint64_t K[4] = {0};") {
		t.Errorf("全局数组字面量初始化器仍被替换为 {0}（静默丢数据）:\n%s", code)
	}
}

// M 表第二项的期望值换算独立校验（0xab1c5ed5da6d8118 的十进制），
// 防止测试自身写错常数。
func TestGlobalArrayLiteralExpectationSanity(t *testing.T) {
	if 0xab1c5ed5da6d8118 != 12329834152419229976 {
		t.Fatalf("期望常数换算错误: %d", uint64(0xab1c5ed5da6d8118))
	}
	if 0x428a2f98d728ae22 != 4794697086780616226 {
		t.Fatalf("期望常数换算错误: %d", uint64(0x428a2f98d728ae22))
	}
}
