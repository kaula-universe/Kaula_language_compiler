# toolkit_build.py — 一键构建脚本

Kaula 的单一构建入口：以一条命令构建编译器、标准库、freestanding 无依赖库、运行时与格式化工具。基于 SHA256 增量缓存，未变更源文件秒级跳过。

## 用法

```
usage: python toolkit_build.py [-h] [--release] [--clean]
                               [--target {all,std,freestanding,runtime,compiler,headers}]
                               [--install-dir INSTALL_DIR] [--cc CC]
```

## 参数

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `--release` | 关 | Release 模式（默认 Debug） |
| `--clean` | 关 | 清理所有构建产物后退出 |
| `--target <t>` | `all` | 只构建指定目标 |
| `--install-dir <dir>` | `build/` | 自定义输出目录 |
| `--cc <compiler>` | `clang` | 指定 C 编译器（如 gcc） |
| `-h` / `--help` | — | 显示帮助 |

`--target` 取值：

| 目标 | 产物 |
|------|------|
| `all` | 全部（std + freestanding + runtime + compiler + headers） |
| `std` | 标准库（kaula_std） |
| `freestanding` | freestanding 无依赖标准库（kaula_freestanding） |
| `runtime` | 运行时（kaula_runtime） |
| `compiler` | Go 编译器 `kaulac`（含 `fmt` 子命令） |
| `headers` | 头文件 |

## 示例

```bash
python toolkit_build.py                        # 全量构建 (Debug, 默认 clang)
python toolkit_build.py --release              # Release 模式
python toolkit_build.py --target std           # 只构建标准库
python toolkit_build.py --target freestanding  # 只构建 freestanding 库
python toolkit_build.py --target compiler      # 只构建编译器与格式化工具
python toolkit_build.py --cc gcc               # 使用 gcc 替代默认 clang
python toolkit_build.py --install-dir D:/kaula # 自定义输出目录
python toolkit_build.py --clean                # 清理所有构建产物
```

## Release LTO

`--release` 构建时，脚本会先做一次端到端能力探测（编译 `-O3 -flto` 目标 → 用
LTO 感知归档器打包 → 用同一编译器链接并运行验证），通过才启用：

| 组件 | Release 编译参数 | 归档器 |
|------|------------------|--------|
| `std`、`runtime` | `-O3 -DNDEBUG -flto` | `gcc-ar`（gcc）/ `llvm-ar`（clang） |
| `freestanding` | `-O3 -DNDEBUG`（**不含 `-flto`**） | 同上 |

原因：kaulac 的用户代码在 Release 下带 `-flto`，而预编译的 `libkaula_std.a` /
`libkaula_runtime.a` 原先只有 `-O2` 机器码，跨「用户代码 ↔ 运行时」无法内联
（`kmm_v4_alloc`、`string_length` 等热点每次都是真实 call）。开启 LTO 后链接期
可以把运行时小函数一并内联进调用点。

边界与回退：

- 没有 `gcc-ar`/`llvm-ar`、MSVC 工具链或探测失败时自动回退 `-O2 -DNDEBUG`，
  不交付无法链接的库；`flags` 参与 SHA256 增量哈希，切换自动触发全量重建。
- 归档器按编译器族匹配：`gcc` 优先 `gcc-ar`，`clang` 优先 `llvm-ar`，避免普通
  `ar` 产生 `plugin needed to handle lto object`。
- `freestanding` 库面向 `-nostdlib` 裸机流水线（kaulac 现场编译裸机 runtime 时
  不保证携带相同 LTO 后端），因此强制不带 LTO 位。
- **toolkit 与 kaulac 需使用同一 C 编译器族**：LTO 中间表示不跨 gcc/clang 后
  端；用 gcc 构建的 LTO 静态库请配 `-cc gcc` 编译用户代码。链接端已有
  `skipLLDForGCCLTO` 保证 gcc + `-flto` 时不启用 `ld.lld`。

## 依赖

- Python 3.8+
- Go 1.21+
- Clang（或 `--cc gcc` 指定其他编译器）

## 产物位置

默认输出到 `build/`：

```
build/
├── bin/
│   ├── kaulac.exe          # 编译器
│   └── stdlib.json         # 标准库配置（随编译器输出）
├── include/                # 头文件（headers 目标）
└── lib/                    # 标准库/运行时静态库
```

编译器运行时自动检测 `stdlib.json`、`pkglib/` 的位置，无需手动指定。

## 相关文档

- 工具索引：[README.md](README.md)
- 编译配置：[build-config.md](../build-config.md)
- 编译器使用：[kaulac.md](kaulac.md)