package codegen

import (
	"strings"
	"testing"

	"kaula/internal/ast"
)

// QQ 分享会话报告的三个宏系统 bug 回归（小 Q 对话 2026-12）：
//   Bug1  同一 $body 块里第二个 @宏 丢失 @ 前缀 → 报 undefined_function
//   Bug2  #[prefix] fn 嵌套 $body → C 层 conflicting types for 'Tag'
//   Bug3  变参 $( $item ),* 传字符串 → (int64_t) 强转 String 结构体

// Bug1：宏调用体块内连续多个 @宏 调用必须全部解析为 PrefixCallExpression。
// 根因：parsePrefixCallStatementIterative 的块体循环用「token 类型+值相同」
// 判定死循环——@A(...) 解析完后下一个 token 又是 @（@B 的），类型与值都与
// prevTok 相同 → 误判"没前进"，把 @B 的 @ 吃掉，B(bb=...) 被降级成普通
// 函数调用。修复后判定改用 token 位置（行+列）。
func TestMacroBodyMultiplePrefixCallsAllParsed(t *testing.T) {
	src := "fn main() {\n" +
		"    @Box {\n" +
		"        @A(a = 1)\n" +
		"        @B(b = 2)\n" +
		"        @C(c = 3)\n" +
		"    }\n" +
		"}\n"
	prog := parse(src)
	var found []string
	var walkStmts func(stmts []ast.Statement)
	walkStmts = func(stmts []ast.Statement) {
		for _, s := range stmts {
			switch st := s.(type) {
			case *ast.ExpressionStatement:
				if pc, ok := st.Expression.(*ast.PrefixCallExpression); ok {
					found = append(found, pc.Name)
					walkStmts(pc.Body)
				}
			case *ast.FunctionStatement:
				walkStmts(st.Body)
			}
		}
	}
	walkStmts(prog.Statements)
	joined := strings.Join(found, ",")
	if !strings.Contains(joined, "Box,A,B,C") {
		t.Fatalf("块内三个 @宏 都应解析为 PrefixCallExpression，实际：[%s]", joined)
	}
}

// Bug1 端到端：多宏并列不再报 undefined_function / undefined_variable
func TestMacroBodyMultiplePrefixCallsEndToEnd(t *testing.T) {
	src := "import std.io\n" +
		"prefix Box { std.io.println(\"[box]\"); $body; std.io.println(\"[/box]\") }\n" +
		"prefix A { $aa; std.io.println(\"[A] \", $aa) }\n" +
		"prefix B { $bb; std.io.println(\"[B] \", $bb) }\n" +
		"fn main() {\n" +
		"    @Box {\n" +
		"        @A(aa = \"first\")\n" +
		"        @B(bb = \"second\")\n" +
		"    }\n" +
		"}\n"
	cCode, errs := generateV5(t, src, false)
	if strings.Contains(strings.Join(errs, "\n"), "undefined_function") {
		t.Fatalf("不应报 undefined_function：%v", errs)
	}
	if !strings.Contains(cCode, "[B] ") {
		t.Fatalf("第二个宏 @B 应正常展开；生成代码：\n%s", cCode)
	}
}

// Bug2：#[prefix] fn（含 tree 约束）嵌套进 $body —— 前置声明与定义的
// 参数类型回退必须一致（此前声明回退 void*、定义回退 int64_t → C 层
// conflicting types for 'Tag'）。
func TestPrefixFnNestedNoConflictingTypes(t *testing.T) {
	src := "import std.io\n" +
		"prefix Box { std.io.println(\"[box]\"); $body; std.io.println(\"[/box]\") }\n" +
		"#[prefix]\n" +
		"fn Tag(tree(literal), x) { std.io.println(\"[tag] \", $x) }\n" +
		"fn main() {\n" +
		"    @Box {\n" +
		"        @Tag(x = \"hello\")\n" +
		"    }\n" +
		"}\n"
	cCode, errs := generateV5(t, src, false)
	if len(errs) > 0 {
		t.Fatalf("编译错误：%v\n生成代码：\n%s", errs, cCode)
	}
	// 生成的 C 里 Tag 的声明与定义签名必须一致：不允许 void* 与 int64_t 并存
	if strings.Contains(cCode, "void Tag(void* x)") && strings.Contains(cCode, "void Tag(int64_t x)") {
		t.Fatalf("Tag 的前置声明与定义类型冲突（conflicting types）；生成代码：\n%s", cCode)
	}
}

// Bug3：变参 `$( $item ),*` 绑定字符串实参不得被强转 (int64_t)。
// 变参绑定临时（__kaula_b{seq}_va{i}）与 §5.5 let 绑定同形态（__auto_type），
// 必须登记 prefixLetKinds 类型提示，让格式化层按 String 传递。
func TestVarArgStringArgsNotIntCast(t *testing.T) {
	src := "import std.io\n" +
		"prefix prices {\n" +
		"    $( $item ),*\n" +
		"    std.io.println(\"<prices>\")\n" +
		"    $( std.io.println(\"<price>\", $item, \"</price>\") ),*\n" +
		"    std.io.println(\"</prices>\")\n" +
		"}\n" +
		"fn main() {\n" +
		"    @prices(\"苹果\", \"香蕉\", \"橙子\")\n" +
		"}\n"
	cCode, errs := generateV5(t, src, false)
	if len(errs) > 0 {
		t.Fatalf("编译错误：%v\n生成代码：\n%s", errs, cCode)
	}
	if strings.Contains(cCode, "(int64_t)(__kaula_b") {
		t.Fatalf("变参绑定的 String 实参不得被强转 (int64_t)；生成代码：\n%s", cCode)
	}
	// 变参临时按 String 语义传递（string_cdata 取载荷），而非算术强转
	if !strings.Contains(cCode, "string_cdata(__kaula_b1_va0)") {
		t.Fatalf("字符串实参应按 String 传递；生成代码：\n%s", cCode)
	}
}
