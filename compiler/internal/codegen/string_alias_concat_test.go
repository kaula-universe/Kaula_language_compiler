package codegen

import (
	"strings"
	"testing"
)

// 用户自定义函数返回类型写大写 String（std.string.String 结构，与内建
// string 关键字互为别名）时，其调用结果必须被识别为字符串类（格式码 "s"）。
// 此前 inferType 的 CallExpression 分支在 switch case 里只精确匹配小写
// "string"/"str"，大写 "String" 恒 miss，落到默认整数格式码，于是
// `greet() + " there"` 被生成为 string_concat_int(String, i64)，C 侧
// 实参类型不匹配直接编译失败。
func TestStringAliasReturnTypeDrivesStringConcat(t *testing.T) {
	cCode := nestedFnCode(t, `
fn greet() String {
    return "hi"
}

fn main() {
    string a = greet() + " there"
    string b = greet() + greet()
}
`)
	norm := wsRe.ReplaceAllString(cCode, " ")

	// 不得退化为整数拼接
	if strings.Contains(norm, "string_concat_int") {
		t.Fatalf("大写 String 返回值拼接不得走 string_concat_int；got:\n%s", cCode)
	}
	// 必须走字符串拼接
	if !strings.Contains(norm, "string_concat(") {
		t.Fatalf("大写 String 返回值拼接应走 string_concat；got:\n%s", cCode)
	}
}
