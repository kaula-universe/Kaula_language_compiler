# 编译配置文件 (kaula.json)

Kaula 编译器支持通过 `kaula.json` 配置文件管理所有编译参数，无需每次都通过命令行指定。

## 快速开始

### 生成默认配置

```bash
kaulac.exe --init
```

这会在当前目录生成 `kaula.json`：

```json
{
  "base_path": "C:\\Users\\you\\project",
  "template_path": "templates",
  "include_path": "../std",
  "target_language": "c",
  "sor": false,
  "queue_size": 100,
  "spendable_size": 10,
  "memory_limit_mb": 4096,
  "timeout_sec": 120
}
```

### 编译项目

```bash
# 使用配置文件编译
kaulac.exe main.kl

# 命令行参数覆盖配置文件
kaulac.exe --release main.kl
kaulac.exe --sor main.kl
```

## 配置参数

### 基础路径

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `base_path` | string | 当前目录 | 项目根目录 |
| `template_path` | string | `"templates"` | 代码生成模板路径 |
| `include_path` | string | `"../std"` | C 头文件包含路径 |
| `stdlib_path` | string | `""` | 标准库路径（自动检测） |
| `pkglib_path` | string | `""` | 第三方库路径（自动检测） |
| `source_dir` | string | `""` | 源文件目录 |
| `output_dir` | string | `""` | 输出目录（默认与源文件同目录） |

### 目标与优化

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `target_language` | string | `"c"` | 目标语言 |
| `opt_level` | string | `""` | 优化级别：`O0`/`O1`/`O2`/`O3` |
| `release` | bool | `false` | Release 模式（等效 `--opt O3`） |

**优化级别优先级**：

```
--opt 手动指定 > --sor > --release > 默认 O2
```

**链接期优化（LTO）**：

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `no_lto` | bool | `false` | 关闭链接期优化（默认开启） |

多 TU 拆分编译模式下，每个函数被编成独立的 `.c`/`.o`。编译器默认向 C 编译器
传入 `-flto`，让链接期把各 TU 的中间表示合并后统一优化——否则 clang/gcc 无法
跨 TU 内联，内层高频循环里的热点小函数会退化为逐次 `call`。实测 CLBG
spectralnorm 在未启用 LTO 时为 6.92s，启用后 1.36s。

- 默认开启，无需手动配置。
- 安装模式链接的预编译 `libkaula_std.a` / `libkaula_runtime.a` 在 Release 下
  同样以 `-O3 -flto` + `gcc-ar`/`llvm-ar` 构建（`toolkit_build.py --release`），
  使 LTO 覆盖范围从用户多 TU 扩展到标准库与运行时；探测失败自动回退 `-O2`。
  注意 toolkit 与 kaulac 需使用同一 C 编译器族（LTO 位不跨 gcc/clang 后端）。
- `--no-lto`（或配置 `no_lto: true`）显式关闭：仅在自定义工具链或链接脚本与
  LTO 冲突时使用。
- `--debug` 模式自动跳过 LTO，避免优化干扰行号调试。
- LTO 会略微增加编译时间（实例中约 0.4s → 0.7s），换取运行期跨 TU 内联收益。
- **链接器与 gcc 家族**：Linux/macOS 下默认优先 `-fuse-ld=lld`（比默认 ld 快
  2–5 倍）。但当 `-cc` 指向 gcc 家族且 LTO 开启时，gcc 13 的 LTO 插件与
  `ld.lld` 协作会报 `undefined symbol: main`；此时编译器自动跳过 lld，回退
  gcc 默认链接器（bfd/gold），因此 `-cc gcc` 可与默认 LTO 正常共存，无需
  手动加 `--no-lto`。clang 家族（含 clang2gcc 翻译器）行为不变。

### 编译模式

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `sor` | bool | `false` | 启用 SOR 编译时所有权分析 |
| `release` | bool | `false` | Release 模式（-O3 优化） |
| `no_cache` | bool | `false` | 禁用增量编译缓存 |

### 运行时配置

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `queue_size` | int | `100` | 任务队列大小 |
| `spendable_size` | int | `10` | 可花费组件大小 |

### 资源限制

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `memory_limit_mb` | int | `4096` | 编译器内存限制 (MB) |
| `timeout_sec` | int | `120` | 编译超时限制 (秒) |

### C 编译器选项

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `c_flags` | string[] | `[]` | 额外的 C 编译器参数 |
| `c_defines` | string[] | `[]` | 额外的 C 宏定义 |
| `c_libs` | string[] | `[]` | 额外的链接库 |

### 裸机/交叉编译

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `freestanding` | bool | `false` | 裸机模式（`-ffreestanding -nostdlib -nostartfiles`） |
| `target_triple` | string | `""` | 目标三元组（如 `x86_64-unknown-elf`、`aarch64-none-elf`） |
| `link_script` | string | `""` | 链接脚本路径（`.lds`） |
| `entry` | string | `""` | 入口函数名（默认 `main`，裸机可为 `_start`） |
| `output_format` | string | `""` | 输出格式：`elf`（默认）/ `bin` / `obj` |

### 其他

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `sourcemap` | bool | `false` | 生成源码映射文件 |
| `verbose` | bool | `false` | 详细输出 |

### 调试

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `debug` | bool | `false` | 生成 DWARF 调试符号（`-g`） |
| `debug_level` | string | `"line-tables"` | 调试级别：`line-tables` / `full` |

### 包依赖

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `dependencies` | map | `{}` | 包依赖声明（支持版本约束或 git 仓库配置） |
| `registry` | string | `"https://gitee.com/kaula-universe"` | 包注册源 URL |
| `patches` | map | `{}` | 本地路径覆盖（`{"name": {"path": "..."}}`） |

依赖格式支持两种：
- **版本约束**：简单字符串（如 `"0.12"` 或 `"^1.0"`），从注册表下载
- **Git 仓库**：对象格式，指定 git URL、标签、分支或 commit

### 离线/在线模式

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `offline` | bool | `false` | 强制离线模式（缓存未命中则报错） |
| `online` | bool | `false` | 强制在线模式（忽略锁缓存） |

### 工作空间

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `workspace` | object | `nil` | 工作空间配置 |
| `workspace.members` | string[] | `[]` | 成员目录列表 |
| `workspace.shared_deps` | map | `{}` | 共享依赖声明 |
| `workspace.exclude` | string[] | `[]` | 排除的目录模式 |

## 完整配置示例

```json
{
  "base_path": ".",
  "template_path": "templates",
  "include_path": "../std",
  "target_language": "c",

  "opt_level": "O3",
  "sor": true,
  "release": false,
  "no_cache": false,

  "queue_size": 200,
  "spendable_size": 20,

  "memory_limit_mb": 8192,
  "timeout_sec": 300,

  "c_flags": ["-Wall", "-Werror"],
  "c_defines": ["DEBUG=1", "PLATFORM_WINDOWS"],
  "c_libs": ["pthread", "m"],

  "sourcemap": true,
  "debug": true,
  "debug_level": "full",

  "dependencies": {
    "webview": "0.12",
    "clay": "^1.0",
    "mylib": {
      "git": "https://github.com/user/repo.git",
      "tag": "v1.0.0"
    }
  },
  "registry": "https://gitee.com/kaula-universe",
  "patches": {
    "webview": { "path": "../webview-dev" }
  },

  "workspace": {
    "members": ["packages/core", "app"],
    "shared_deps": { "testing": "^1.0" }
  }
}
```

## 参数优先级

```
命令行参数 > kaula.json 配置文件 > 默认值
```

例如：

```bash
# kaula.json 中 opt_level = "O2"
kaulac.exe main.kl                    # 使用 O2
kaulac.exe --opt O3 main.kl           # 命令行覆盖，使用 O3
kaulac.exe --release main.kl          # 使用 O3
kaulac.exe --sor main.kl              # SOR 模式，默认 O3
```

## 命令行参数对照

| 命令行参数 | kaula.json 参数 | 说明 |
|-----------|----------------|------|
| `--template <path>` | `template_path` | 模板路径 |
| `--include <path>` | `include_path` | 包含路径 |
| `--stdlib <path>` | `stdlib_path` | 标准库路径 |
| `--pkglib <path>` | `pkglib_path` | 第三方库路径 |
| `--target <lang>` | `target_language` | 目标语言 |
| `--opt <level>` | `opt_level` | 优化级别 |
| `--sor` | `sor` | 启用 SOR |
| `--release` | `release` | Release 模式 |
| `--no-lto` | `no_lto` | 关闭链接期优化（默认开启） |
| `--no-cache` | `no_cache` | 禁用缓存 |
| `--queue <size>` | `queue_size` | 队列大小 |
| `--spendable <size>` | `spendable_size` | 可花费组件大小 |
| `--memory-limit <MB>` | `memory_limit_mb` | 内存限制 |
| `--timeout <sec>` | `timeout_sec` | 超时限制 |
| `--cflags <flags>` | `c_flags` | C 编译器参数 |
| `--defines <macros>` | `c_defines` | C 宏定义 |
| `--libs <libs>` | `c_libs` | 链接库 |
| `--sourcemap` | `sourcemap` | 源码映射 |
| `--debug` | `debug` | 生成调试符号 |
| `--debug-level <level>` | `debug_level` | 调试级别 |
| `--offline` | `offline` | 强制离线模式 |
| `--online` | `online` | 强制在线模式 |
| `--freestanding` | `freestanding` | 裸机模式 |
| `--target-triple <triple>` | `target_triple` | 目标三元组 |
| `--link-script <path>` | `link_script` | 链接脚本路径 |
| `--entry <name>` | `entry` | 入口函数名 |
| `--output-format <fmt>` | `output_format` | 输出格式：elf/bin/obj |

## 场景示例

### 开发环境

```json
{
  "opt_level": "O0",
  "no_cache": true,
  "sourcemap": true,
  "c_defines": ["DEBUG=1"],
  "timeout_sec": 60
}
```

### 发布构建

```json
{
  "opt_level": "O3",
  "release": true,
  "no_cache": false,
  "c_flags": ["-Wall"],
  "timeout_sec": 300
}
```

### SOR 模式

```json
{
  "sor": true,
  "opt_level": "O3",
  "c_defines": ["KMM_THREAD_SAFETY_LEVEL=1"],
  "memory_limit_mb": 8192
}
```

### 交叉编译

```json
{
  "target_language": "c",
  "c_flags": ["--target=x86_64-linux-gnu"],
  "c_libs": ["pthread"]
}
```

### 裸机/系统级开发

```json
{
  "freestanding": true,
  "target_triple": "x86_64-unknown-elf",
  "link_script": "linker.ld",
  "entry": "_start",
  "output_format": "bin"
}
```

详见 [裸机开发指南](bare-metal.md)。

### 调试构建

```json
{
  "opt_level": "O0",
  "debug": true,
  "debug_level": "full",
  "sourcemap": true,
  "no_cache": true
}
```

### 项目依赖管理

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
  "registry": "https://gitee.com/kaula-universe",
  "patches": {
    "webview": { "path": "../webview-dev" }
  }
}
```

### 工作空间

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

## 配置文件位置

编译器按以下顺序查找 `kaula.json`：

1. 当前工作目录
2. 命令行指定的源文件所在目录

配置文件必须命名为 `kaula.json`，位于项目根目录。

## 注意事项

1. **JSON 格式**：配置文件必须是合法的 JSON
2. **路径处理**：相对路径会自动转换为绝对路径
3. **默认值**：未指定的参数使用默认值
4. **命令行优先**：命令行参数总是覆盖配置文件
5. **版本控制**：建议将 `kaula.json` 纳入版本控制
