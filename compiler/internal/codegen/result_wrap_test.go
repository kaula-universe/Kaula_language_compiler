package codegen

// L3 ?wrap 代码生成测试。

import (
	"strings"
	"testing"
)

func TestTryWrapEmitsErrorWrapCall(t *testing.T) {
	cCode := nestedFnCode(t, `
import std.error
enum R { Ok(i64), Err(Error*) }
fn fail() -> R {
    return R.Err(std.error.error_create(8, 101, "x", "a.kl", 1))
}
fn run() -> R {
    v := fail() ?wrap("read config failed")
    return R.Ok(v)
}
fn main() {}
`)
	norm := wsRe.ReplaceAllString(cCode, " ")
	if !strings.Contains(norm, "error_wrap(") {
		t.Fatalf("?wrap 应生成 error_wrap 调用；got:\n%s", cCode)
	}
	if !strings.Contains(norm, `"read config failed"`) {
		t.Fatalf("?wrap 应保留上下文字符串；got:\n%s", cCode)
	}
	if !strings.Contains(norm, "data.Err_val") {
		t.Fatalf("?wrap 应把下层 Err 作为 cause 传入；got:\n%s", cCode)
	}
	if !strings.Contains(norm, "_Kind_Err") {
		t.Fatalf("?wrap 必须重建 Err 变体（而非只返回 Error*）；got:\n%s", cCode)
	}
}

// 回归：match 的指针绑定变量只是 Result 载荷的别名，不能在 case 块外
// 被作用域回卷发射 survivor_free（此前生成 C 报 undeclared identifier）。
func TestMatchPointerBindingNotFreedAtFunctionScope(t *testing.T) {
	cCode := nestedFnCode(t, `
import std.error
enum R { Ok(i64), Err(Error*) }
fn main() {
    R r = R.Err(std.error.error_create(8, 101, "x", "a.kl", 1))
    match r {
        Ok(v) => std.error.error_set_code(null, v),
        Err(e) => std.error.error_print_chain(e),
        _ => std.error.error_set_code(null, 0)
    }
}
`)
	norm := wsRe.ReplaceAllString(cCode, " ")
	if strings.Contains(norm, "survivor_free(e)") {
		t.Fatalf("match 指针绑定 e 是借用别名，不应生成 survivor_free(e)；got:\n%s", cCode)
	}
}

func TestTryAssignWithoutWrapUsesPlainReturn(t *testing.T) {
	cCode := nestedFnCode(t, `
enum R { Ok(i64), Err(i64) }
fn fail() -> R { return R.Err(-1) }
fn run() -> R {
    v := fail()
    return R.Ok(v)
}
fn main() {}
`)
	norm := wsRe.ReplaceAllString(cCode, " ")
	if strings.Contains(norm, "error_wrap(") {
		t.Fatalf("未使用 ?wrap 时不应生成 error_wrap；got:\n%s", cCode)
	}
}
