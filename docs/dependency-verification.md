# 依赖图体检与整理（pkg verify / pkg tidy）

Kaula 的 `import` 能指向四类目标，**只有外部 registry/git 包归 `kaula.json` 的 `dependencies` 管理**。
依赖治理命令必须先正确分类，否则会把 drop-in 库、本地文件、标准库误判成「漏声明」。

| import 形式 | 类别 | 由谁管理 | 是否参与 dependencies 比对 |
| --- | --- | --- | --- |
| `import somepkg`（外部包） | `external` | `kaula.json` `dependencies` | ✅ 是 |
| `import std.io` / `import io` | `stdlib` | 标准库 | ❌ 跳过 |
| `import mymath`（pkglib drop-in 库） | `pkglib` | `pkglib/` 目录 + `-pkglib` | ❌ 跳过 |
| `import "util"` / `import "lib/x"` | `local` | 本地 `.kl` 文件 / 目录库 | ❌ 跳过 |

分类优先级：路径导入 → local；标准库模块 → stdlib；pkglib 三方库 → pkglib；其余模块名 → external。
external 是兜底而非默认，且是否「已声明」由 verify/tidy 另行判定。

## `kaulac pkg verify`

依赖图一致性体检，**只读、不联网**。检出 error 级问题以非零状态退出。

```sh
kaulac pkg verify
```

校验四项：

| 分类码 | 级别 | 说明 |
| --- | --- | --- |
| `circular_dependency` | error | 循环依赖，复用 P0 的 DFS 三色标记，报完整环路径 `A -> B -> A` |
| `name_mismatch` | error | `dependencies` 的 key 与 Git URL 推断名不一致（如声明 `foo` 却指向 `repo.git`） |
| `depends_on_drift` | warning | 包的 `depends_on` 声明与其源码 `import` 不一致（声明未用 / 用未声明） |
| `lock_drift` | warning | `kaula.lock` 残留条目但 `dependencies` 已删除；`transitive` 来源不算残留 |

只对 `external` 类 import 做漂移比对；stdlib/pkglib/local 三类一律跳过，避免误判。
输出形如：

```
  [name_mismatch]  [wrongname] 依赖声明名 "wrongname" 与 Git URL 推断名 "actualpkg" 不一致
[pkg verify] 完成：1 error, 1 warning
```

## `kaulac pkg tidy`

依赖声明智能整理。**默认 dry-run，只报告不写文件**；加 `--apply`（或 `-a`）才执行删除。

```sh
kaulac pkg tidy            # dry-run：报告问题，不改文件
kaulac pkg tidy --apply    # 执行：删除确定无害的冗余
```

三类动作：

| 分类码 | 处理 | 说明 |
| --- | --- | --- |
| `unused_declaration` | 自动删除（`--apply`） | `dependencies` 声明了但所有源码都没 import |
| `lock_drift` | 自动删除（`--apply`） | `kaula.lock` 残留的非 transitive 条目 |
| `missing_declaration` | **仅报告，不自动加** | 源码 import 了外部包但 `dependencies` 无声明；版本/Git URL 无法可靠推断，需人工 `kaulac pkg add` |

设计取舍：**tidy 绝不自动"添加"依赖**。猜出来的版本声明比没有声明更危险——它会在可复现构建里锁死一个错误来源。
删除动作则限定在"确定无人使用"的冗余上，且保留 `kaula.json` 的其它字段与排序稳定。

`--apply` 写回 `kaula.json` 与 `kaula.lock` 均为原子写（tmp + rename），失败不留半成品。

## 隔离性与依赖

- verify/tidy 全程只读项目文件，不联网、不修改缓存；tidy 仅在 `--apply` 时写两个清单文件。
- 源码 import 由独立扫描器基于 parser AST 提取，并关闭 import 可解析性检查——
  这样在「依赖尚未拉取」或「stdlib 未配置」的裸项目上也能工作。
- 分析命令静默查找 stdlib 配置；缺失只降低分类精度（stdlib 模块可能被当作 external），
  不打印编译流程那种大段错误。

## 实现位置

- `compiler/internal/pkgscan/`：AST import 扫描（递归、去重、跳过构建目录）。
- `compiler/internal/pkgmgr/depgraph.go`：import 分类、四项校验、tidy 规划与写回（纯逻辑，可单测）。
- `compiler/cmd/kaulac/main.go`：`pkg verify` / `pkg tidy` 子命令胶水。

## 测试覆盖

`compiler/internal/pkgscan/scan_test.go`、`compiler/internal/pkgmgr/depgraph_test.go`：

| 场景 | 预期 |
| --- | --- |
| 四类 import 分类 | external/stdlib/pkglib/local 各归其位，drop-in 库与本地文件不误判 |
| 循环依赖 | 复用 P0，报完整环路径 |
| 包名一致性 | git URL 推断名不等则 error；semver 依赖不检查 |
| 锁残留 | 非 transitive 残留告警；transitive 不误报 |
| depends_on ↔ import 漂移 | 双向检测 |
| tidy 规划 | 删未用、报漏声明、删锁残留、clean 判定 |
| tidy --apply | 写回正确、保留其它字段、幂等 |
| 大图收敛 | 万节点 DFS（P0）+ 无环图收敛 |

端到端验证：`kaulac pkg verify` 检出 error 时非零退出；`kaulac pkg tidy --apply` 正确写回且二次运行 clean。
