package codegen

import (
	"strings"
	"testing"

	"kaula/internal/config"
	"kaula/internal/lexer"
	"kaula/internal/parser"
	"kaula/internal/sema"
)

// 回归：链表节点回收。
//
// 缺陷现场（reduction bench 的 nodes 模式）：
//  1. `head = nd` 前发射 kmm_v4_survivor_free(head)，把上一节点释放掉，
//     而 nd->next 正指向它 → 链被截断；
//  2. 释放循环里 `nx = cur->next` 被当作自有聚合树，块尾发射
//     __kaula_deepfree_DNode(nx)，每轮递归释放剩余整条链 → UAF + O(n²)。
//
// 修复：ChainLinked 的变量不释放旧副本；成员读取得到的指针按借用视图处理。
func TestChainLinkedListNotFreed(t *testing.T) {
	src := `struct DNode {
    value: i64
    next: DNode*
}

fn kernel_nodes(n: i64) -> i64 {
    DNode* head = null
    for i in range(0, n) {
        DNode* nd = as<DNode*>(std.memory.kmm_v4_global_alloc(16))
        nd.value = i % 1024
        nd.next = head
        head = nd
    }
    i64 acc = 0
    DNode* cur = head
    while cur != null {
        acc = (acc + cur.value) % 1000000007
        cur = cur.next
    }
    cur = head
    while cur != null {
        DNode* nx = cur.next
        std.memory.kmm_v4_global_free(cur)
        cur = nx
    }
    return acc
}

fn main() -> i32 {
    return 0
}`

	prog := parser.NewParser(lexer.NewLexer(src)).Parse()
	sema.NewSemanticAnalyzer().Analyze(prog)
	cg := NewCodeGenerator(config.DefaultConfig())
	code := cg.Generate(prog)

	if strings.Contains(code, "kmm_v4_survivor_free(head); /* release previous survivor copy */") {
		t.Errorf("链头 head 不得在推进前释放:\n%s", code)
	}
	if strings.Contains(code, "__kaula_deepfree_DNode(nx)") {
		t.Errorf("借用节点 nx 不得深释放整条剩余链:\n%s", code)
	}
	if strings.Contains(code, "kmm_v4_survivor_free(nx)") {
		t.Errorf("借用节点 nx 不得发射 survivor_free:\n%s", code)
	}
	if strings.Contains(code, "kmm_v4_scope_promote_p((void**)&nd") {
		t.Errorf("幸存段节点 nd 不得重复 promote:\n%s", code)
	}
	if !strings.Contains(code, "skip promote for nd") {
		t.Errorf("缺少 survivor 来源的 promote 跳过注释:\n%s", code)
	}
}
