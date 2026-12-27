# 长编译小游戏（arcade）

> `kaulac --arcade main.kl`

Kaula 编译器内置的「长编译小游戏」：当一次编译超过阈值（默认 10 秒）时，
可以在等待期间玩一局终端 TUI 小游戏。**编译在后台继续，日志异步落盘，
编译结束时游戏自动存档并回放被遮挡的编译日志。**

小游戏用**纯 Kaula** 编写，作为独立仓库分发，复用 `pkglib` 包管理按需下载；
编译器只负责调度与终端，不内置任何游戏逻辑。

---

## 1. 快速开始

```bash
# 1) 安装一个官方游戏（复用 pkglib 下载：Gitee/GitHub 并发测速，选最快源）
kaulac arcade install snake

# 2) 照常编译，加上 --arcade
kaulac --arcade main.kl

# 编译超过 10 秒后：
#   [arcade] 编译已超过 10s。按 g 玩《贪吃蛇》……
# 按 g 开玩；编译完成时游戏自动保存进度并退出，终端恢复后回放日志。

# 也可以到阈值直接开始指定游戏，不再询问
kaulac --arcade-game snake main.kl

# 不编译，直接玩
kaulac arcade play snake
```

没有交互式终端（CI、管道、重定向）时功能自动关闭，编译行为与未启用时完全一致。

---

## 2. 工作原理

```
kaulac --arcade main.kl
        │
        ├─ 监督器进程（本进程）
        │    ├─ 拉起内层编译器子进程（真正的编译，stdout/stderr = 管道）
        │    ├─ 异步日志：管道 → 日志文件（始终）+ 终端（无游戏时）
        │    ├─ 到达阈值 → 提示按 g；按 g → 编译好的游戏子进程接管终端
        │    └─ 编译结束 → 写停止文件 → 游戏存档退出 → 恢复终端 → 回放日志
        │
        └─ 内层编译器（KAULA_ARCADE_INNER=1，跳过监督器）
```

设计取舍：

| 决策 | 原因 |
|------|------|
| 编译放在**子进程** | 编译器的 `os.Exit`、`panic`、`kaulac test` 的退出码都无需改造；监督器永远能恢复终端 |
| 日志**先落盘再回显** | 游戏运行时终端归游戏所有；日志文件始终完整，不丢一行 |
| 游戏是**独立进程** | 游戏崩溃/死循环不会影响编译；游戏可用任意 Kaula 版本编译 |
| 停止信号用**文件** | 纯 Kaula 游戏无需信号处理；每帧检查 `KAULA_ARCADE_STOP` 即可 |
| 游戏进度由**游戏自己写** | 编译器不解析游戏内部状态；存档格式由游戏决定 |

---

## 3. 命令一览

| 命令 | 说明 |
|------|------|
| `kaulac arcade list` | 列出已安装游戏、官方目录中未安装的游戏、损坏的包标识 |
| `kaulac arcade install <名称\|URL> [--ref <分支/标签>]` | 下载并校验游戏包（Git 仓库或归档 URL） |
| `kaulac arcade remove <名称>` | 删除已安装游戏（仅允许删除带合法标识的 pkglib 子目录） |
| `kaulac arcade info [名称]` | 查看游戏信息、入口、存档路径与存档时间 |
| `kaulac arcade play [名称]` | 立即开玩（不编译）；省略名称时优先续玩最近存档的游戏 |

编译期旗标：

| 旗标 | 说明 |
|------|------|
| `--arcade` | 启用；超过阈值后提示按 `g` 开玩 |
| `--arcade-game <名称>` | 启用并指定游戏；到阈值**直接开始**，不再询问 |
| `--arcade-threshold <秒>` | 触发阈值，默认 10；`0`/负数按默认处理 |

环境变量：

| 变量 | 说明 |
|------|------|
| `KAULA_ARCADE=1` | 等价 `--arcade` |
| `KAULA_ARCADE_GAME=snake` | 等价 `--arcade-game snake` |
| `KAULA_ARCADE_THRESHOLD=10` | 等价 `--arcade-threshold 10` |
| `KAULA_ARCADE_REGISTRY=<基地址>` | 官方游戏注册源；默认与 pkglib 一致（Gitee+GitHub 双源测速），显式设置则只用该源 |
| `KAULA_ARCADE_SAVE_DIR=<目录>` | 存档目录，默认 `~/.kaula/arcade/saves` |
| `KAULA_ARCADE_BUILD_DIR=<目录>` | 游戏编译缓存，默认 `~/.kaula/arcade/build` |
| `KAULA_ARCADE_LOG_DIR=<目录>` | 编译日志目录，默认 `<项目>/.kaula/logs` |

`kaula.json` 也可以持久化配置：

```json
{
  "arcade": true,
  "arcade_game": "snake",
  "arcade_threshold_sec": 10
}
```

优先级：命令行 > 环境变量 > `kaula.json` > 默认值。

---

## 4. 游戏包格式

游戏是一个普通 `pkglib` 包目录，**必须**包含专属标识文件 `kaula-game.json`：

```json
{
  "kind": "kaula-game",
  "schema": 1,
  "name": "snake",
  "title": "贪吃蛇",
  "version": "1.0.0",
  "entry": "snake.kl",
  "engine": "kaula",
  "author": "kaula-universe",
  "description": "经典贪吃蛇",
  "controls": "WASD/hjkl 移动，Q 退出",
  "min_compiler": "1.1.0"
}
```

| 字段 | 必填 | 说明 |
|------|------|------|
| `kind` | ✅ | 必须为 `"kaula-game"`；防止普通库被误判为游戏 |
| `schema` | ✅ | 标识文件版本，当前仅支持 `1` |
| `name` | ✅ | 小写字母/数字/`_`/`-`，≤64；与目录名可不同 |
| `entry` | ✅ | 入口 `.kl`，相对包目录，禁止 `..` 逃逸 |
| `title` | | 展示名（可中文），缺省用 `name` |
| `version` | | semver，缺省 `0.0.0` |
| `engine` | | 当前仅 `kaula`（缺省即 `kaula`） |
| `min_compiler` | | 最低编译器版本；不满足时 `list` 会报错并拒绝加载 |
| `author` / `description` / `controls` | | 展示信息 |

发现规则：

- 在 `--pkglib`、可执行文件旁 `pkglib/`、项目 `pkglib/`、`~/.kaula/pkglib/` 中递归查找
  `kaula-game.json`，最多 3 层；跳过 `.git`、`cache`、`kbuild`、`build` 等目录；
- 同名游戏按根目录优先级去重；
- 标识文件损坏/入口缺失的包不会让编译器崩溃，只在 `kaulac arcade list` 中报告。

官方游戏独立建仓、按需下载（仓库名 `kaula-game-<name>`）：

| 名称 | 标题 | 仓库 |
|------|------|------|
| `snake` | 贪吃蛇 | `kaula-universe/kaula-game-snake` |
| `2048` | 2048 | `kaula-universe/kaula-game-2048` |
| `breakout` | 打砖块 | `kaula-universe/kaula-game-breakout` |

第三方游戏直接安装 URL 即可：

```bash
kaulac arcade install https://github.com/you/kaula-game-tetris.git
```

---

## 5. 游戏运行时契约（写给游戏作者）

监督器通过环境变量与游戏通信：

| 变量 | 含义 |
|------|------|
| `KAULA_ARCADE_STOP` | 停止信号文件路径；**该文件出现后应尽快存档并退出** |
| `KAULA_ARCADE_SAVE` | 存档文件路径；游戏自行决定格式（建议文本/JSON） |
| `KAULA_ARCADE_STATS` | 统计文件路径；退出前写 `key=value` 行，供编译器汇报 |
| `KAULA_ARCADE_GAME_NAME` | 游戏名 |
| `KAULA_ARCADE_WIDTH` / `KAULA_ARCADE_HEIGHT` | 终端尺寸（字符） |
| `KAULA_ARCADE_SEED` | 随机种子（纳秒时间戳） |

约定：

- 用 `std.io.read_key()` 读键（非阻塞，无输入返回 0）；不要用 `read_line()`/`scanf` 混读；
- 主循环每帧检查 `std.fs.fs_exists(stop)`，命中即保存退出；
- 建议每 2 秒自动存档一次，防止进程被强杀丢进度；
- 用 ANSI 转义进入/退出备用屏幕（`\x1b[?1049h` / `\x1b[?1049l`），退出前恢复光标
  （`\x1b[?25h`）；监督器在异常退出时也会兜底恢复；
- 统计文件示例：

  ```
  score=42
  best=97
  level=3
  status=ok
  ```

最小骨架：

```kaula
import std.io
import std.time
import std.system
import std.fs
import std.string

fn main() {
    String stop = std.string.create(std.system.system_get_env("KAULA_ARCADE_STOP"))
    String save = std.string.create(std.system.system_get_env("KAULA_ARCADE_SAVE"))
    String stats = std.string.create(std.system.system_get_env("KAULA_ARCADE_STATS"))
    i64 score = 0

    std.io.print("\x1b[?1049h\x1b[?25l\x1b[2J")
    while (true) {
        bool stopNow = std.fs.fs_exists(stop)
        if (stopNow) { break }
        i32 k = std.io.read_key()
        if (k == 113) { break }        # q
        if (k != 0) { score = score + 1 }
        std.io.println("\x1b[Hscore=", score)
        std.time.time_sleep(50)
    }

    String text = std.string.create_from_int(score)
    std.fs.fs_write_file(save, text, std.string.length(text))
    String st = std.string.concat(std.string.create("score="), text)
    std.fs.fs_write_file(stats, st, std.string.length(st))
    std.io.print("\x1b[?1049l\x1b[?25h")
}
```

> 注意：`getenv` 返回的 `char*` 必须在**当前作用域**立刻 `std.string.create` 拷贝；
> 不要把临时 `String` 从辅助函数里返回——KMM 会在函数作用域结束时回收其缓冲。

---

## 6. 存档与日志

| 内容 | 位置 |
|------|------|
| 游戏存档 | `~/.kaula/arcade/saves/<name>.save`（游戏自定义格式） |
| 游戏编译缓存 | `~/.kaula/arcade/build/<name>-<内容哈希>/`（含 `build.log`） |
| 编译日志 | `<项目>/.kaula/logs/compile-<时间>-<pid>.log` |

- 游戏产物按「包内容 + 编译器构建标识 + C 编译器」哈希缓存，源码或编译器变化才重编；
- 日志始终完整落盘（含头部参数、退出码与耗时页脚）；游戏遮挡的区间在结束后回放，
  超过 500 行只显示首 60 + 末 400 行，完整内容看文件；
- `.kaula/` 已加入 `.gitignore`，不会误提交。

---

## 7. 平台与故障排查

| 平台 | 状态 |
|------|------|
| Linux / macOS | ✅ 完整支持（termios raw 模式 + `TIOCGWINSZ`） |
| Windows | ✅ 已适配（Console Mode + VT 输出；按键走 `_kbhit/_getch`；Linux/macOS 为完整实测平台） |
| 其他 | 自动关闭小游戏，编译不受影响 |

自动化验证：

```bash
# 伪终端端到端：安装 test/arcade/demo → 生成 ~5s 编译 → 喂按键 →
# 断言游戏启动、得分、自动存档、日志落盘与回放（约 12s）
python scripts/arcade_smoke.py
```

CI 的 Linux job 会在 Go 单测之后执行该冒烟测试；无 `script`（伪终端）的环境自动 SKIP。

常见问题：

- **提示「还没有安装小游戏」**：先 `kaulac arcade install snake`；
- **`arcade list` 显示「损坏的游戏包标识」**：按提示路径检查 `kaula-game.json` 的
  `kind`/`schema`/`entry`；
- **游戏编译失败**：看 `~/.kaula/arcade/build/<name>-*/build.log`，通常是 C 编译器路径问题，
  可在 `kaula.json` 配置 `c_compiler`（如 `"c_compiler": "gcc"`）；
- **CI 中不需要该功能**：不传 `--arcade` 即可；即使配置开启，非 TTY 也会自动跳过。

安全边界：

- 安装只下载到 `pkglib`，不会执行仓库中的脚本；游戏源码在首次游玩时由本地 `kaulac` 编译；
- 删除游戏时只允许删除带合法标识、且位于 pkglib 根目录之下的目录；
- 游戏包标识与入口路径均做穿越校验（拒绝绝对路径与 `..`）。
