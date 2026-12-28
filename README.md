# Kaula 编程语言

<div align="center">

![Kaula Logo](logo.png)

**更现代、更好用的 C**

![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)

![Go Version](https://img.shields.io/badge/Go-1.23+-00ADD8.svg?logo=go)

![Language](https://img.shields.io/badge/runtime-C-A8B9CC.svg?logo=c)

</div>

> **Multi-language Support**：如需阅读英文或其他语言的文档，推荐使用 [docs/tools/translate.py](docs/tools/translate.py) 生成本地化文档方便阅读。Supported languages: English, 日本語, 한국어, Deutsch, Français, Español, Русский.

---

## Kaula 是什么

Kaula 是一门**静态类型的系统级编程语言**，编译到 C，由 Clang 生成原生代码。

核心设计目标：**用更简单的语法，获得接近 Rust 的安全保证**——通过 SOR（Sub-structural Ownership）在编译期消除数据竞争和悬垂指针，而不引入运行时开销。

---

## 快速开始

### 安装

#### Windows

下载并运行安装程序：`kaula-{version}-windows-x64.exe`

安装程序会自动将 Kaula 添加到系统 PATH。

#### Linux

**Debian/Ubuntu:**

```bash
sudo dpkg -i kaula_{version}_amd64.deb
sudo apt-get install -f  # 如有依赖问题
```

**Fedora/RHEL:**

```bash
sudo rpm -i kaula-{version}-1.x86_64.rpm
```

#### macOS

下载并打开 `kaula-{version}-macos-x64.dmg`，将 Kaula 拖入 Applications。

然后将以下内容添加到你的 `~/.zshrc` 或 `~/.bash_profile`：

```bash
export PATH="/Applications/Kaula.app/Contents/MacOS/bin:$PATH"
```

#### 从源码构建

```bash
# 构建编译器
python toolkit_build.py

# 或手动构建（产物须与 stdlib.json 同目录 build/bin/）
cd compiler && go build -o ../build/bin/kaulac ./cmd/kaulac/
```

依赖：Python 3.8+、Go 1.21+、LLVM-mingw 或 MSVC（Windows）/ Clang（Linux/macOS）

### Hello World

```kaula
import std.io

fn main() {
    std.io.println("Hello, Kaula!")
}
```

### 编译运行

```bash
# 基本编译
kaulac main.kl

# 启用调试符号
kaulac --debug main.kl

# Release 模式
kaulac --release main.kl

# 查看版本
kaulac --version
# 输出: kaulac v1.1.1 (26.10.5-master-xxxxxxx)
```

### 长编译小游戏

编译超过 10 秒时，可以在等待期间玩一局纯 Kaula 编写的终端小游戏：
编译在后台继续，日志异步保存，编译结束时自动存档并回放日志。

```bash
kaulac arcade install snake     # 按需下载游戏（复用 pkglib）
kaulac --arcade main.kl         # 超过 10s 后按 g 开玩
kaulac --arcade-game snake main.kl   # 到阈值直接开始
```

游戏包独立建仓、带 `kaula-game.json` 专属标识；非交互式终端下自动关闭。
详见 [docs/tools/arcade.md](docs/tools/arcade.md)。

---

## 版本号

Kaula 使用双版本号系统：

| 类型       | 格式                    | 示例                       | 说明                 |
| -------- | --------------------- | ------------------------ | ------------------ |
| **发布版本** | `v1.0.x`              | `v1.0.42`                | x = 自 v1.0 以来的提交次数 |
| **快照版本** | `YY.M.DD-branch-hash` | `26.8.23-master-67ffac3` | 构建时自动生成            |

版本号自动生成：

```bash
# 查看当前版本
python scripts/version.py
# 输出: kaulac v1.1.1 (+N) (26.10.5-master-xxxxxxx)

# 更新 version.json（构建时自动调用）
python scripts/version.py --update

# 仅输出快照版本
python scripts/version.py --snapshot
# 输出: 26.8.23-master-67ffac3

# 仅输出发布版本
python scripts/version.py --release
# 输出: v1.0.42
```

详见 [docs/tools/versioning.md](docs/tools/versioning.md)。

---

## 包管理

### 添加第三方库

```bash
# 从 Git 仓库添加
kaulac pkg add https://github.com/nicbarker/clay.git

# 从 HTTP(S) 归档添加（多线程并发下载 + 自动解压）
kaulac pkg add https://example.com/releases/mylib-1.2.3.tar.gz

# 从本地路径添加
kaulac pkg add ../my-kaula-lib --name mylib

# 列出已安装的包
kaulac pkg list
```

`pkg add` 自动识别 HTTP(S) 归档（`.tar.gz` / `.tgz` / `.tar` / `.zip`），底层走 **Range 分片并发下载**

（worker 池，默认 `min(16, CPU 核数)`，可用 `-j <n>` 或环境变量 `KAULAC_DL_CONCURRENCY` 调整），

再安全解压、自动分析与构建。服务器不支持 Range 时自动退化为单连接流式下载；分片逐段重试、

失败清理临时文件，保证数据收敛、不留半成品，并做 sha256/大小双重校验。

### 项目依赖

在 `kaula.json` 中声明依赖：

```json
{
  "dependencies": {
    "webview": "0.12",
    "clay": "^1.0",
    "mylib": {
      "git": "https://github.com/user/repo.git",
      "tag": "v1.0.0"
    }
  },
  "registry": "https://gitee.com/kaula-universe"
}
```

支持两种依赖格式：

- **版本约束**：简单字符串（如 `"0.12"` 或 `"^1.0"`），从注册表下载
- **Git 仓库**：对象格式，指定 git URL、标签、分支或 commit

```bash
# 拉取依赖（多依赖并行，默认并发 8）
kaulac pkg fetch

# 更新依赖
kaulac pkg update

# 查看锁状态
kaulac pkg lock

# 依赖图体检（只读、不联网；检出 error 时非零退出）
kaulac pkg verify

# 依赖整理（默认 dry-run；--apply 才写回）
kaulac pkg tidy
kaulac pkg tidy --apply
```

`pkg fetch` / `pkg update` 用 worker 池**并发拉取多个依赖**（默认 8，环境变量

`KAULAC_FETCH_CONCURRENCY` 调整，上限 32），结果仍按声明顺序输出，保证确定性。

`pkg verify` 校验循环依赖、包名一致性、`depends_on ↔ import` 漂移与锁残留；`pkg tidy`
自动删除未使用声明和锁残留，但漏声明只报告、不自动添加（版本无法可靠推断）。
两者都按 external / stdlib / pkglib drop-in / 本地文件四类区分 import，只比对外部包。
详见 [依赖图体检与整理](docs/dependency-verification.md)。

### 本地路径覆盖

用本地目录覆盖远程依赖，适合开发调试：

```json
{
  "patches": {
    "mylib": { "path": "../mylib-dev" }
  }
}
```

### 离线/在线模式

```bash
# CI/CD 中使用离线模式（缓存未命中则报错）
kaulac --offline main.kl

# 强制联网刷新依赖
kaulac --online main.kl
```

详见 [docs/tools/package-management.md](docs/tools/package-management.md)。

---

## 工作空间

多包项目管理：

```bash
# 初始化工作空间
kaulac workspace init packages/core packages/utils app

# 列出成员
kaulac workspace list

# 构建所有成员
kaulac workspace build

# 运行测试
kaulac workspace test
```

在 `kaula.json` 中配置：

```json
{
  "workspace": {
    "members": ["packages/core", "packages/utils", "app"],
    "shared_deps": {
      "testing": "^1.0"
    }
  }
}
```

---

## 调试支持

### DWARF 调试符号

```bash
# 生成调试符号
kaulac --debug main.kl

# 完整调试（含类型信息）
kaulac --debug --debug-level full main.kl

# 配合 GDB 调试
gdb ./main
(gdb) source tools/debug/kaula_pretty_printers.py
(gdb) break main.kl:10
(gdb) run
```

### LLDB 支持

```bash
lldb ./main
(lldb) command script import tools/debug/kaula_lldb_formatters.py
(lldb) breakpoint set --file main.kl --line 10
(lldb) run
```

### 源码映射

```bash
# 生成源码映射文件
kaulac --debug --sourcemap main.kl
```

详见 [docs/tools/debugging.md](docs/tools/debugging.md)。

---

## 代码格式化

```bash
# 格式化文件（输出到 stdout）
kaulac fmt file main.kl

# 格式化并写回原文件
kaulac fmt file main.kl --write

# 批量格式化
kaulac fmt file main.kl utils.kl --write

# 检查文件是否已格式化
kaulac fmt check main.kl
```

格式化特性：

- 4 空格缩进
- Import 自动排序（`std.*` 优先）
- 二元表达式括号保留（基于优先级）
- 支持所有 Kaula 语法结构

详见 [docs/tools/formatter.md](docs/tools/formatter.md)。

---

## 编译选项

| 选项                      | 说明                    |
| ----------------------- | --------------------- |
| `--opt <level>`         | 优化级别 O0/O1/O2/O3      |
| `--release`             | Release 模式（-O3）       |
| `--sor`                 | 启用 SOR 所有权分析          |
| `--debug`               | 生成 DWARF 调试符号         |
| `--debug-level <level>` | 调试级别：line-tables/full |
| `--sourcemap`           | 生成源码映射                |
| `--freestanding`        | 裸机模式                  |
| `--no-cache`            | 禁用增量编译                |
| `--offline`             | 强制离线模式                |
| `--online`              | 强制在线模式                |
| `--verbose`             | 详细输出                  |

### 配置文件

```bash
# 生成默认配置
kaulac --init
```

`kaula.json` 完整示例：

```json
{
  "opt_level": "O3",
  "release": true,
  "debug": true,
  "debug_level": "full",
  "sourcemap": true,
  "dependencies": {
    "webview": "0.12"
  },
  "patches": {
    "webview": { "path": "../webview-dev" }
  },
  "workspace": {
    "members": ["packages/core", "app"]
  }
}
```

详见 [docs/build-config.md](docs/build-config.md)。

---

## 标准库

`std/` 下 60 个物理目录，`compiler/stdlib.json` 共登记 **67 个模块键**（**62 个 `std.*`** + **5 个 `freestanding.*`**）与 **1547 个函数签名**（含 `.ext` 扩展模块），覆盖从系统编程到 Web 开发：

| 分类               | 模块                                                                                                            |
| ---------------- | ------------------------------------------------------------------------------------------------------------- |
| **内存**           | memory（KMM V4 per-thread heap + 编译器自动作用域回收分配器）、bitset                                                 |
| **容器**           | container（Vector/LinkedList/HashMap/Stack）、container.ext、deque、heap、trie、graph                                |
| **字符串**          | string、regex、unicode、template                                                                                 |
| **算法**           | algorithm（排序/查找/遍历）、algebra（bigint/rational/poly/matrix/几何）                                              |
| **I/O**          | io、fs、path、cli                                                                                               |
| **并发**           | concurrent（线程/锁/原子/线程池/Channel/Future）、async、parallel、task                                               |
| **网络**           | net、web、ssh、tls、ipaddress                                                                                   |
| **序列化**          | json、toml、toml.ext、xml、xml.ext、protobuf、msgpack、serialize                                              |
| **数学**           | math、cmath、decimal、random                                                                                     |
| **编码与安全**       | encoding、crypto、hash、hash.ext、compress、archive                                                              |
| **系统**           | system、subprocess、time、datetime、calendar                                                                     |
| **数据**           | db（SQLite/MySQL/PostgreSQL 统一接口）                                                                            |
| **类型与错误**       | option、traits、base、error、panic、limit、obj                                                                   |
| **运行时**          | format、logging、testing、testing.ext                                                                                |
| **Freestanding** | freestanding.base、freestanding.memory、freestanding.string、freestanding.math、freestanding.io（无依赖，弱符号，裸机/托管双环境） |

> 统计口径：模块键与函数签名以 `compiler/stdlib.json` 为准（`python scripts/stdlib_stats.py` 可复核）。`std/` 共 60 个物理目录，其中 57 个目录登记了 62 个 `std.*` 模块（部分目录拆出 `.ext` 子模块）；`prefix` 为编译器内部模块。尚未完整登记 / 仅占位的模块（logging、serialize、gui、i18n 等）以及语言、CLI、平台边界，统一见 [已知限制清单](docs/known-limitations.md)。

---

## 第三方库（pkglib）

**放库即用、零配置**：把任意 C/C++ 库源码目录放进 `pkglib/`，`import` 即可直接调用。

```kaula
import stb_image   // C 库

fn main() {
    void* img = stbi_load("texture.png", &width, &height, &channels, 4)
    stbi_image_free(img)
}
```

特性：

- **自动分析**：Clang 解析头文件生成 JSON 配置
- **自动桥接**：C++ 头自动生成 `*_kbridge.h/.cpp`
- **自动构建**：编译静态库 `lib<name>.a`
- **自愈合并**：重新分析保留人工链接项

---

## KMM V4 内存管理

基于 per-thread heap + bump allocation + scope-based reclamation 的高性能内存分配器。

### 性能基准

以下为 Kaula 语言层的端到端实测（`kmm_v4_alloc`，无需手动释放，编译器在词法作用域出口自动插入
`KMM_V4_SCOPE_START`/`KMM_V4_SCOPE_END` 批量回收），对手为 C `malloc/free` 与 Jalium `Std.Memory.allocate`。
采用握手协议剔除启动开销，两个 workload 档位 v0 / v1，11 轮中位数、握手总耗时（ms），
同档位三语言校验和逐位一致：

| 场景（v0 / v1） | KMM V4 (`kmm_v4_alloc`) | C `malloc/free` | Jalium `Std.Memory` | 相对 malloc |
| --------------- | ----------------------- | --------------- | ------------------- | ----------- |
| 16B 小对象分配+回收（T11） | 33.51 / 44.94 | 18.92 / 24.86 | 170.80 / 236.19 | 0.56x / 0.55x |
| 混合尺寸 8B–512B 分配+回收（T12） | **61.85 / 72.28** | 118.87 / 151.79 | 334.68 / 440.59 | **1.92x / 2.10x** |
| 双块同时存活与释放（T13） | **24.60 / 52.86** | 46.93 / 92.34 | 288.37 / 573.27 | **1.91x / 1.75x** |
| 每批 32 块作用域批量回收（T14） | 46.70 / 88.83 | 27.07 / 53.07 | 158.62 / 312.46 | 0.58x / 0.60x |

- 相对 Jalium：**3.4x–11.7x**，全部 8 条记录领先；T12/T13 同时快于 C `malloc/free` 约 1.8–2.1x。
- T11/T14 慢于 C 约 1.7x：前者每轮迭代、后者每批 32 块各自对应一个回收作用域，包含作用域维护开销；C 侧为裸 `malloc/free` 与静态 bump 复位。
- 口径说明：Jalium `Memory.allocate` 与 `arenaTake` 清零新块，KMM V4 与 `malloc` 不清零；被测读写覆盖全部访问字，校验和不受影响，清零成本计入 Jalium。
- 复现基准见 `Kaula_benchmark` 仓库（`src/alloc/`、`results/alloc_handshake.json`），门禁 `tools/verify.py --results-only`。

### 设计特点

- **Per-Thread Heap**：每个线程从全局池批量获取内存块，无锁
- **Bump Allocation**：分配即指针推进，O(1) 复杂度
- **Scope-based Reclamation**：作用域退出批量回收，无需逐个 free

---

## 项目结构

```
kaula/
├── compiler/                  # 编译器（Go 实现）
│   ├── cmd/kaulac/            # 编译器 CLI
│   ├── version.json           # 版本数据源
│   └── internal/
│       ├── lexer/             # 词法分析
│       ├── parser/            # 语法分析（递归下降）
│       ├── sema/              # 语义分析（两遍、泛型、SOR）
│       ├── codegen/           # C 代码生成 + 源码映射
│       ├── sor/               # SOR 所有权分析引擎
│       ├── formatter/         # 代码格式化器
│       ├── pkgcmd/            # 包管理命令
│       ├── pkgmgr/            # 包管理核心（解析、构建、锁）
│       ├── workspace/         # 工作空间管理
│       ├── config/            # 配置加载
│       ├── stdlib/            # 标准库配置
│       └── version/           # 版本信息读取
├── src/                       # 运行时系统（C 实现）
│   ├── kaula.h                # 跨平台头文件
│   ├── platform.h             # 平台抽象（TLS / 原子 / 时钟 / 睡眠）
│   ├── kmm_scoped_allocator_v4.h  # KMM V4 内存管理
│   ├── concurrency/           # 并发内核（work-stealing 调度器）
│   └── ...
├── test/                      # 测试（.kl 冒烟 / 压力 / C / 内核回归）
├── std/                       # 标准库（C 实现，60 个物理目录）
├── pkglib/                    # 第三方库
├── scripts/
│   ├── version.py             # 版本号生成工具
│   └── stdlib_stats.py        # 标准库统计与登记校验
├── tools/debug/               # GDB/LLDB 调试工具
│   ├── kaula_pretty_printers.py
│   └── kaula_lldb_formatters.py
└── docs/                      # 详细文档
    ├── tools/
    │   ├── kaulac.md          # 命令行参考
    │   ├── package-management.md  # 包管理文档
    │   ├── debugging.md       # 调试文档
    │   ├── formatter.md       # 格式化文档
    │   └── versioning.md      # 版本号管理文档
    └── build-config.md        # 配置文件文档
```

---

## 文档

| 文档                                                                   | 说明                     |
| -------------------------------------------------------------------- | ---------------------- |
| [docs/tools/kaulac.md](docs/tools/kaulac.md)                         | 命令行工具完整参考              |
| [docs/tools/package-management.md](docs/tools/package-management.md) | 包管理指南                  |
| [docs/tools/debugging.md](docs/tools/debugging.md)                   | 调试支持文档                 |
| [docs/tools/formatter.md](docs/tools/formatter.md)                   | 代码格式化文档                |
| [docs/tools/versioning.md](docs/tools/versioning.md)                 | 版本号管理文档                |
| [docs/build-config.md](docs/build-config.md)                         | 配置文件参考                 |
| [docs/stdlib-integration.md](docs/stdlib-integration.md)             | 标准库集成、模块登记与统计口径        |
| [docs/gitee-sync.md](docs/gitee-sync.md)                             | GitHub/Gitee 仓库同步与镜像体系 |
| [docs/tools/translate.py](docs/tools/translate.py)                   | 多语言翻译脚本                |

### 多语言文档

使用翻译脚本生成本地化文档：

```bash
# 生成英文版
python docs/tools/translate.py --lang en

# 生成日文版
python docs/tools/translate.py --lang ja

# 生成所有支持语言
python docs/tools/translate.py --all

# 指定输入目录和输出目录
python docs/tools/translate.py --lang en --input docs --output docs/en
```

支持语言：`zh`（中文，默认）、`en`（英文）、`ja`（日文）、`ko`（韩文）、`de`（德文）、`fr`（法文）

---

## 参与贡献

欢迎贡献！请先阅读 **[CONTRIBUTING.md](CONTRIBUTING.md)**——它同时面向人类与 AI
贡献者，开篇即是本仓库为 AI 定制的 `skills/` 索引（代码输出契约、学习路径、
工具链速查、贡献总纲），AI Agent 应从那里开始。

---

## 许可证

[Apache License 2.0](LICENSE)，附带 [Kaula Exceptions](LICENSE#kaula-exceptions-to-the-apache-20-license)
