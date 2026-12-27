package sema

// L4 错误类型归一（From 语义）测试。

import "testing"

const conversionDecls = `
enum R1 { Ok(i64), Err(i64) }
enum R2 { Ok(i64), Err(i32) }
fn low() -> R1 { return R1.Ok(1) }
`

func TestTryAssignFromConversion(t *testing.T) {
	_, ec := analyzeResultSource(conversionDecls + `
fn from_i64(e: i64) -> i32 { return 0 }
fn high() -> R2 {
    v := low()
    return R2.Ok(v)
}
`)
	if got := countCode(ec, "try_assign_no_from"); got != 0 {
		t.Fatalf("存在 from_i64 时不应报缺少转换，实际 %d", got)
	}
	if ec.ErrorCount() != 0 {
		t.Fatalf("合法 From 归一不应产生错误：%v", ec.Errors())
	}
}

func TestTryAssignMissingFrom(t *testing.T) {
	_, ec := analyzeResultSource(conversionDecls + `
fn high() -> R2 {
    v := low()
    return R2.Ok(v)
}
`)
	if got := countCode(ec, "try_assign_no_from"); got != 1 {
		t.Fatalf("缺少 from_i64 应报 1 条 try_assign_no_from，实际 %d", got)
	}
}

func TestTryAssignOkPayloadMismatch(t *testing.T) {
	_, ec := analyzeResultSource(`
enum A { Ok(i64), Err(i64) }
enum B { Ok(string), Err(i32) }
fn low() -> A { return A.Ok(1) }
fn from_i64(e: i64) -> i32 { return 0 }
fn high() -> B {
    v := low()
    return B.Ok("x")
}
`)
	if got := countCode(ec, "try_assign_ok_mismatch"); got != 1 {
		t.Fatalf("Ok 载荷不同应报 1 条 try_assign_ok_mismatch，实际 %d", got)
	}
}
