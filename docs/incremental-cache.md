# 函数级增量编译缓存（Rust 式源码级缓存）

> 状态：已落地（v1.1.505+）。目标：**改一行只重编对应函数**，并提供带
> 版本标识的运行时组件缓存，编译器升级自动失效。

## 1. 三层缓存总览

| 层 | 内容 | 粒度 | 失效条件 |
|---|---|---|---|
| 整程序 .c 缓存 | 生成的 C 源码 | 整文件 | 源码/import/链接输入指纹/**编译器构建戳**任一变化 |
| **函数级对象缓存** | ctx.o + frag-\<函数\>-\<哈希\>.o | **函数** | 见 §2 |
| **运行时组件缓存** | std/runtime .o + PCH，RUNTIME-STAMP.json | 模块/组件 | 源码/C 编译器/优化级别/目标/**kaulac 版本标识**任一变化 |

## 2. 函数级对象缓存

生成的 C 用稳定注释标记每个顶层函数（`// __KAULA_FUNC_BEGIN/END`），
编译阶段拆成两部分：

```
ctx-<key>.c / ctx.h   上下文 TU：includes + 类型 + 前置声明 + 全局变量定义
frag-<name>-<key>.c   片段 TU：#include "ctx.h" + 单个函数的定义（含提升的嵌套函数）
```

- **ctxKey** = SHA256(ctx.h 内容 + ctx.c 内容 + 编译器构建戳 + 优化级别 +
  编译命令)；版本 banner（含时间戳）不参与哈希。
- **片段键** = SHA256(片段 C + ctxKey)。改一行只改该函数的键，仅重编该函数。
- 类型/全局/签名任一变化 → ctxKey 变化 → 全部片段失效（保守，正确性优先）。
- 编译器升级 → buildStamp 变化 → 全部失效，绝不复用旧编译器生成的对象。
- **自愈回退**：任一环节失败（跨 TU static 引用如 lambda/类方法、罕见 C
  形态等）整体回退单 TU 编译路径——正确性永远有单 TU 兜底。
- 片段/ctx 对象写入均为原子（tmp + rename），并行构建安全。

### 拆分资格（命中任一即整体回退单 TU）

类 / lambda / 泛型实例化 / 动态对象 / 深提升回调 / static 全局 / class 全局 /
测试模式 / --sourcemap / 无用户 main / freestanding / 多 TU 模式。
（这些形态的 static 定义横跨片段 TU，跨 TU 引用会链接失败——整体让路。）

### 验收记录（--sor，4 函数 + 全局程序）

| 场景 | 行为 |
|---|---|
| 无改动重编 | ctx 复用 + 4 函数全部复用（编译 0）|
| 改一个函数体 | ctx 复用 + 仅该函数重编（复用 3，编译 1）|
| 改全局变量 | ctx 失效 + 4 函数全量重编（保守正确）|
| 类程序 | 资格判定跳过，单 TU 路径 |

## 3. 运行时组件缓存版本标识

`cache/std-objects/<目标指纹>/RUNTIME-STAMP.json`：

```json
{
  "kaulac_version": "v1.1.505",
  "build_stamp": "10289304-1796743934537214577",
  "c_compiler": "/usr/bin/clang",
  "opt_level": "-O3",
  "target": "",
  "updated_at": "2026-12-08T15:33:33Z"
}
```

- kaulac 版本号 + 二进制构建戳同时混入 std/runtime .o 的语义指纹与 PCH
  判活指纹——**编译器升级（版本号或二进制任一变化）后，std/runtime .o 与
  PCH 全量失效重建**，杜绝"编译器升级了、链接的还是旧运行时组件"。
- 标识文件缺失/损坏/字段不一致一律判死重建。
- 实测：重建 kaulac 后重编同一程序 → `Std modules pre-compiled (5 updated,
  0 cached)` + `kmm_v4.o/kmm5.o/allocator.o compiled`（全量重建）。

## 4. 相关测试

- `internal/cache/funcsplit_test.go`：标记切分 / extern 变换 / 残缺标记
- `cmd/kaulac/runtime_stamp_test.go`：版本标识判活/判死（5 字段逐一变异）
- `internal/codegen/default_ctor_regression_test.go`：默认构造函数合成
- 语料 `test/incremental_func_cache.kl`（拆分编译语义一致性）
