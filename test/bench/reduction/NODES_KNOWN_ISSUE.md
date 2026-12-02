# `nodes` 动态链表模式：已登记的所有权回收缺陷

## 最小复现

```kaula
import std.io
import std.memory

struct DNode {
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
    std.io.println("start")
    i64 r = kernel_nodes(1000)
    std.io.println("done r=", r)
    return 0
}
```

现象：`n=1000` 运行超过 30s 未结束（无输出，stdout 缓冲），疑似 UAF + O(n²)。

## 生成的 C（节选）

```c
DNode* nd = (DNode*)(kmm_v4_global_alloc(16));
nd->value = i % 1024;
nd->next = head;
kmm_v4_survivor_free(head);            /* 释放上一节点：链被提前截断 */
kmm_v4_scope_promote_p((void**)&nd, 16);
head = nd;

while (cur != NULL) {
    DNode* nx = cur->next;
    kmm_v4_global_free(cur);
    cur = nx;
    __kaula_deepfree_DNode(nx);        /* 每轮递归释放剩余整条链 */
    kmm_v4_survivor_free(nx);
}
```

## 根因

1. **赋值路径**：`head = nd` 被当作“覆盖上一个自有副本”，先释放旧 `head`；
   但旧 `head` 仍被 `nd->next` 引用，不能回收。
2. **块尾回收**：`nx = cur->next` 只是借用链上下一个节点，却被当作自有
   聚合树，在循环体末尾发射 `__kaula_deepfree_DNode(nx)`，递归释放整条剩余链。

## 影响与状态

- 只影响“结构体指针字段构成链 + 逐节点释放”的写法；数组/单块 arena 不受影响。
- 在修复前，`churn`（变尺寸分配抖动）作为动态负载保留，`nodes` 不进入矩阵。
- 修复方向：成员读取得到的指针默认按借用处理；赋值覆盖自有指针前检查
  该指针是否已被写入其他可达对象（链入），否则不得释放旧值。
