package arcade

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// 环境变量契约（同时供监督器与游戏使用）。
const (
	// EnvInner 标记当前进程已经是监督器拉起的「内层编译器」，禁止再次包装。
	EnvInner = "KAULA_ARCADE_INNER"
	// EnvEnabled 让用户不写 --arcade 也能启用（1/true/yes/on）。
	EnvEnabled = "KAULA_ARCADE"
	// EnvGame 指定默认游戏（等价 --arcade-game）。
	EnvGame = "KAULA_ARCADE_GAME"
	// EnvThreshold 覆盖触发阈值（秒，等价 --arcade-threshold）。
	EnvThreshold = "KAULA_ARCADE_THRESHOLD"

	// 以下由监督器注入给游戏进程。
	EnvStop     = "KAULA_ARCADE_STOP"      // 停止信号文件：存在即保存退出
	EnvSave     = "KAULA_ARCADE_SAVE"      // 进度文件路径
	EnvStats    = "KAULA_ARCADE_STATS"     // 统计文件（key=value）
	EnvGameName = "KAULA_ARCADE_GAME_NAME" // 游戏名
	EnvWidth    = "KAULA_ARCADE_WIDTH"
	EnvHeight   = "KAULA_ARCADE_HEIGHT"
	EnvSeed     = "KAULA_ARCADE_SEED"
	EnvLog      = "KAULA_ARCADE_LOG" // 内层编译器日志路径（只读提示）
)

// DefaultThreshold 是默认触发阈值：编译超过 10s 才值得打断等待。
const DefaultThreshold = 10 * time.Second

// DefaultPromptTimeout 是提示出现后等待用户按键的时长。
const DefaultPromptTimeout = 10 * time.Second

// Request 描述一次需要监督的编译调用。
type Request struct {
	Enabled       bool
	Explicit      bool // 命令行显式要求（--arcade / --arcade-game）
	Game          string
	Threshold     time.Duration
	PromptTimeout time.Duration
	WorkDir       string
	Exe           string
	Args          []string
	CC            string
	Pkglib        string
	Stdin         *os.File
	Stdout        *os.File
	Stderr        *os.File
}

type projectArcade struct {
	Arcade             *bool  `json:"arcade"`
	ArcadeGame         string `json:"arcade_game"`
	ArcadeThresholdSec *int   `json:"arcade_threshold_sec"`
	CCompiler          string `json:"c_compiler"`
	PkglibPath         string `json:"pkglib_path"`
}

// valueFlags 是需要吃掉下一个参数值的旗标（与 config.loadFlags 对齐）。
// 监督器在 flag.Parse 之前扫描 argv，必须跳过这些值，避免把 "gcc"/"O2"
// 误判成输入文件或子命令。
var valueFlags = map[string]bool{
	"-o": true, "--output": true,
	"-output-dir": true, "--output-dir": true,
	"-template": true, "--template": true,
	"-include": true, "--include": true,
	"-stdlib": true, "--stdlib": true,
	"-pkglib": true, "--pkglib": true,
	"-source-dir": true, "--source-dir": true,
	"-target": true, "--target": true,
	"-opt": true, "--opt": true,
	"-target-triple": true, "--target-triple": true,
	"-link-script": true, "--link-script": true,
	"-entry": true, "--entry": true,
	"-output-format": true, "--output-format": true,
	"-boot": true, "--boot": true,
	"-boot-file": true, "--boot-file": true,
	"-boot-arch": true, "--boot-arch": true,
	"-cc": true, "--cc": true,
	"-cflags": true, "--cflags": true,
	"-defines": true, "--defines": true,
	"-libs": true, "--libs": true,
	"-queue": true, "--queue": true,
	"-spendable": true, "--spendable": true,
	"-memory-limit": true, "--memory-limit": true,
	"-timeout": true, "--timeout": true,
	"-debug-level": true, "--debug-level": true,
	"-analyze-pkg": true, "--analyze-pkg": true,
	"-build-pkglib": true, "--build-pkglib": true,
	"-arcade-game": true, "--arcade-game": true,
	"-arcade-threshold": true, "--arcade-threshold": true,
}

// parseRequest 解析 argv，判断是否应当进入小游戏监督模式。
// ok=false 表示按普通编译流程直接执行（零行为变化）。
func parseRequest(args []string, stdin, stdout, stderr *os.File) (Request, bool) {
	req := Request{
		Threshold:     DefaultThreshold,
		PromptTimeout: DefaultPromptTimeout,
		Stdin:         stdin,
		Stdout:        stdout,
		Stderr:        stderr,
	}
	workDir, _ := os.Getwd()
	req.WorkDir = workDir
	if exe, err := os.Executable(); err == nil {
		req.Exe = exe
	}
	req.Args = append([]string{}, args...)

	cfg := readProjectArcade(workDir)

	enabled := false
	if cfg.Arcade != nil {
		enabled = *cfg.Arcade
	}
	if truthy(os.Getenv(EnvEnabled)) {
		enabled = true
	}
	game := cfg.ArcadeGame
	if v := strings.TrimSpace(os.Getenv(EnvGame)); v != "" {
		game = v
	}
	threshold := time.Duration(0)
	if cfg.ArcadeThresholdSec != nil && *cfg.ArcadeThresholdSec > 0 {
		threshold = time.Duration(*cfg.ArcadeThresholdSec) * time.Second
	}
	if v := strings.TrimSpace(os.Getenv(EnvThreshold)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			threshold = time.Duration(n) * time.Second
		}
	}

	hasInput := false
	var positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--arcade" || a == "-arcade":
			enabled = true
			req.Explicit = true
		case strings.HasPrefix(a, "--arcade=") || strings.HasPrefix(a, "-arcade="):
			// Go bool flag 允许 --arcade=true/false；false 必须能覆盖配置文件。
			v := a[strings.IndexByte(a, '=')+1:]
			enabled = truthy(v)
			req.Explicit = enabled
		case a == "--arcade-game" || a == "-arcade-game":
			req.Explicit = true
			enabled = true
			if i+1 < len(args) {
				game = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "--arcade-game="):
			req.Explicit = true
			enabled = true
			game = strings.TrimPrefix(a, "--arcade-game=")
		case a == "--arcade-threshold" || a == "-arcade-threshold":
			if i+1 < len(args) {
				if n, err := strconv.Atoi(args[i+1]); err == nil && n > 0 {
					threshold = time.Duration(n) * time.Second
				}
				i++
			}
		case strings.HasPrefix(a, "--arcade-threshold="):
			if n, err := strconv.Atoi(strings.TrimPrefix(a, "--arcade-threshold=")); err == nil && n > 0 {
				threshold = time.Duration(n) * time.Second
			}
		case a == "--cc" || a == "-cc":
			if i+1 < len(args) {
				req.CC = args[i+1]
				i++
			}
		case a == "--pkglib" || a == "-pkglib":
			if i+1 < len(args) {
				req.Pkglib = args[i+1]
				i++
			}
		case valueFlags[a]:
			if i+1 < len(args) {
				i++
			}
		case strings.HasPrefix(a, "-"):
			// 布尔旗标 / 未知旗标：交给内层 flag.Parse 处理
		default:
			positional = append(positional, a)
			if strings.HasSuffix(strings.ToLower(a), ".kl") {
				hasInput = true
			}
		}
	}
	if threshold <= 0 {
		threshold = DefaultThreshold
	}
	if threshold > time.Hour {
		threshold = time.Hour
	}
	req.Threshold = threshold
	req.Game = strings.TrimSpace(game)
	if req.CC == "" {
		req.CC = cfg.CCompiler
	}
	if req.Pkglib == "" {
		req.Pkglib = cfg.PkglibPath
	}

	if !enabled || !hasInput {
		return req, false
	}
	if len(positional) > 0 && isNonCompileCommand(positional[0]) {
		return req, false
	}
	for _, a := range args {
		switch a {
		case "--version", "-version", "-v", "--init", "--clean-cache", "--purge-cache",
			"--cache-stats", "--analyze-pkg", "--analyze-pkg-all", "--build-pkglib":
			return req, false
		}
	}
	if req.Exe == "" {
		return req, false
	}
	return req, true
}

func isNonCompileCommand(tok string) bool {
	switch tok {
	case "pkg", "arcade", "workspace", "fmt", "unittest", "test":
		return true
	}
	return false
}

func truthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on", "y":
		return true
	}
	return false
}

func readProjectArcade(workDir string) projectArcade {
	var cfg projectArcade
	data, err := os.ReadFile(filepath.Join(workDir, "kaula.json"))
	if err != nil {
		return cfg
	}
	_ = json.Unmarshal(data, &cfg)
	return cfg
}

// FormatThreshold 用于提示文案。
func FormatThreshold(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	return fmt.Sprintf("%.0fs", d.Seconds())
}
