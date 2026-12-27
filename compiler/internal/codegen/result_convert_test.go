package codegen

// L4 错误类型归一的代码生成测试。

import (
	"strings"
	"testing"
)

func TestTryAssignFromConversionCodegen(t *testing.T) {
	cCode := nestedFnCode(t, `
enum R1 { Ok(i64), Err(i64) }
enum R2 { Ok(i64), Err(i32) }
fn low() -> R1 { return R1.Ok(1) }
fn from_i64(e: i64) -> i32 { return 0 }
fn high() -> R2 {
    v := low()
    return R2.Ok(v)
}
fn main() {}
`)
	norm := wsRe.ReplaceAllString(cCode, " ")
	if !strings.Contains(norm, "from_i64(") {
		t.Fatalf("L4 应调用 from_i64 转换 Err 载荷；got:\n%s", cCode)
	}
	if !strings.Contains(norm, "R2_Kind_Err") {
		t.Fatalf("L4 应构造目标 Result 的 Err 变体；got:\n%s", cCode)
	}
}
