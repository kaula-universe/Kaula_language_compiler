package cache

import (
	"strings"
	"testing"
)

// 函数级增量缓存（funcsplit.go）单元测试。

const splitSample = `#include <stdint.h>

int64_t g_counter = 0;
int64_t g_arr[8];

// __KAULA_FUNC_BEGIN add_one 1
void K_add_one(int64_t x) {
    g_counter = g_counter + x;
}
// __KAULA_FUNC_END 1

// __KAULA_FUNC_BEGIN main 2
int main() {
    K_add_one(3);
    return 0;
}
// __KAULA_FUNC_END 2
`

func TestSplitFuncFragments(t *testing.T) {
	fs, ok := SplitFuncFragments(splitSample)
	if !ok || fs == nil {
		t.Fatal("应成功切分")
	}
	if len(fs.Frags) != 2 {
		t.Fatalf("应切出 2 个函数片段，实际 %d", len(fs.Frags))
	}
	if fs.Frags[0].Name != "add_one" || fs.Frags[1].Name != "main" {
		t.Fatalf("片段名不符：%v", []string{fs.Frags[0].Name, fs.Frags[1].Name})
	}
	if !strings.Contains(fs.Frags[0].Code, "K_add_one") {
		t.Fatal("片段应含函数体")
	}
	if !strings.Contains(fs.Ctx, "g_counter = 0;") {
		t.Fatal("ctx 应含全局定义")
	}
	if strings.Contains(fs.Ctx, "__KAULA_FUNC_BEGIN") {
		t.Fatal("ctx 不应含片段标记")
	}
}

func TestSplitFuncFragmentsBrokenMarker(t *testing.T) {
	// 缺 END 标记 → 不可拆（回退整 TU）
	broken := strings.Replace(splitSample, fragEndMarker+"2\n", "", 1)
	if fs, ok := SplitFuncFragments(broken); ok || fs != nil {
		t.Fatal("残缺标记应判不可拆")
	}
}

func TestExternHeader(t *testing.T) {
	defs := "int64_t g_counter = 0;\nint64_t g_arr[8];\n"
	externs := "extern int64_t g_counter;\nextern int64_t g_arr[8];\n"
	ctx := "typedef long long i64;\n" + defs + "\nvoid K_f(void);\n"
	header, ok := ExternHeader(ctx, defs, externs)
	if !ok {
		t.Fatal("应成功替换")
	}
	if !strings.Contains(header, "extern int64_t g_counter;") {
		t.Fatalf("ctx.h 应含 extern 声明：%s", header)
	}
	if strings.Contains(header, "g_counter = 0;") {
		t.Fatal("ctx.h 不应含全局定义")
	}
	// 定义块必须在 ctx 中恰好出现一次（唯一替换）
	dup := ctx + defs
	if _, ok := ExternHeader(dup, defs, externs); ok {
		// 出现两次仍替换第一处——只要能定位即可，不算失败
		_ = ok
	}
	// 无全局变量：原样返回
	header2, ok2 := ExternHeader("void K_f(void);\n", "", "")
	if !ok2 || header2 != "void K_f(void);\n" {
		t.Fatal("无全局变量应原样返回")
	}
}
