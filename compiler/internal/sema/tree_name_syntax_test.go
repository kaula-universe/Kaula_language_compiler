package sema

import (
	"strings"
	"testing"
)

// TestPrefixTreeNamedSyntax 回归：`tree Name { ... }` 命名语法。
//
// 解析器已支持 `tree Name { ... }`（树名写入 TreeStatement.Name，
// Root 为 nil）。此前 analyzePrefixTree / analyzeOrphanTree 仍从
// stmt.Root 的 Identifier 取树名，导致 Root 为 nil 时树名为空，
// 报 "tree must have a name"，`#[prefix,tree] tree Name {...}`
// 这种签名声明无法通过前端。
func TestPrefixTreeNamedSyntax(t *testing.T) {
	src := `import std.io

#[prefix,tree]
tree Log {
    call
}

#[prefix]
fn Log(tree(call), x) {
    std.io.println("[call] ", $x)
}

fn foo(i32 n) i32 { return n + 1 }

fn main() {
    @Log(x = foo(1))
}
`
	prog := parseForSema(t, src)
	sa := NewSemanticAnalyzer()
	sa.Analyze(prog)

	summary := sa.errorCollector.GetErrorSummary()
	if strings.Contains(summary, "tree must have a name") {
		t.Fatalf("`tree Name {}` 命名语法被误判为空树名:\n%s", summary)
	}
	if sa.errorCollector.HasErrors() {
		t.Fatalf("命名 tree 不应产生语义错误，实际:\n%s", summary)
	}
	// 树名应注册为 "Log"（而非空串）。
	if sa.treeManager.GetPrefixTree("Log") == nil {
		t.Fatalf("命名 tree 未以名字 'Log' 注册到 prefixTrees")
	}
}

// TestOrphanTreeNamedSyntax 回归：orphan tree 的 `tree Name {}` 语法。
// 即使没有 root tree，也应正确取出树名（报「孤儿 tree 'Name'」而非空名）。
func TestOrphanTreeNamedSyntax(t *testing.T) {
	// #[tree] 注解触发 analyzeOrphanTree（无 root tree 时标孤儿并报错）。
	src := `#[tree]
tree Foo {
    call
}

fn main() {
}
`
	prog := parseForSema(t, src)
	sa := NewSemanticAnalyzer()
	sa.Analyze(prog)

	summary := sa.errorCollector.GetErrorSummary()
	if strings.Contains(summary, "tree must have a name") {
		t.Fatalf("orphan `tree Name {}` 被误判为空树名:\n%s", summary)
	}
	// 孤儿 tree 应带上名字报错，而非空串。
	if !strings.Contains(summary, "Foo") {
		t.Fatalf("孤儿 tree 报错应包含树名 'Foo'，实际:\n%s", summary)
	}
}

// TestLegacyRootTreeSyntax 保护：旧语法 `tree (root) { ... }` 仍能取到名字。
func TestLegacyRootTreeSyntax(t *testing.T) {
	src := `#[prefix,tree]
tree (root) {
    call
}

fn main() {
}
`
	prog := parseForSema(t, src)
	sa := NewSemanticAnalyzer()
	sa.Analyze(prog)

	summary := sa.errorCollector.GetErrorSummary()
	if strings.Contains(summary, "tree must have a name") {
		t.Fatalf("旧语法 tree (root) 被误判为空树名:\n%s", summary)
	}
}
