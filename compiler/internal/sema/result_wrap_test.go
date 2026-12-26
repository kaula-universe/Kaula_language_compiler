package sema

// L3 ?wrap 测试：错误传播前的上下文包装校验。

import "testing"

const errorResultDecl = `
import std.error
enum R { Ok(i64), Err(Error*) }
fn fail() -> R {
    return R.Err(std.error.error_create(8, 101, "x", "a.kl", 1))
}
`

func TestTryWrapAcceptsErrorPayload(t *testing.T) {
	_, ec := analyzeResultSource(errorResultDecl + `
fn run() -> R {
    v := fail() ?wrap("读取配置失败")
    return R.Ok(v)
}
`)
	if got := countCode(ec, "try_wrap_requires_error"); got != 0 {
		t.Fatalf("Err(Error*) 应允许 ?wrap，实际错误数 %d", got)
	}
}

func TestTryWrapRejectsNonErrorPayload(t *testing.T) {
	_, ec := analyzeResultSource(resultDecl + `
fn run() -> Result {
    v := might_fail(true) ?wrap("ctx")
    return Result.Ok(v)
}
`)
	if got := countCode(ec, "try_wrap_requires_error"); got != 1 {
		t.Fatalf("Err(i64) 使用 ?wrap 应报 1 条 try_wrap_requires_error，实际 %d", got)
	}
}
