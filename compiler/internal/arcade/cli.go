package arcade

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"kaula/internal/config"
)

// RunCLI 实现 `kaulac arcade <subcommand>`。
func RunCLI(args []string) int {
	if len(args) == 0 {
		printArcadeUsage()
		return 1
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "help", "-h", "--help":
		printArcadeUsage()
		return 0
	case "list", "ls":
		return cmdList(rest)
	case "install", "add":
		return cmdInstall(rest)
	case "remove", "rm", "uninstall":
		return cmdRemove(rest)
	case "info":
		return cmdInfo(rest)
	case "play":
		return cmdPlay(rest)
	default:
		fmt.Printf("未知 arcade 子命令: %s\n\n", sub)
		printArcadeUsage()
		return 1
	}
}

func printArcadeUsage() {
	fmt.Println("用法: kaulac arcade <命令> [参数]")
	fmt.Println()
	fmt.Println("长编译小游戏：编译超过阈值时，可在等待期间玩一局纯 Kaula 编写的 TUI 游戏，")
	fmt.Println("编译在后台继续，日志异步保存，游戏结束时自动存档。")
	fmt.Println()
	fmt.Println("命令:")
	fmt.Println("  list                       列出已安装游戏与官方目录")
	fmt.Println("  install <名称|URL> [--ref] 下载并校验游戏包（复用 pkglib 包管理）")
	fmt.Println("  remove <名称>              删除已安装游戏")
	fmt.Println("  info <名称>                查看游戏包信息与存档位置")
	fmt.Println("  play [名称]                立即开玩（不编译）")
	fmt.Println()
	fmt.Println("编译期启用:")
	fmt.Println("  kaulac --arcade main.kl              编译超过 10s 后提示，按 g 开玩")
	fmt.Println("  kaulac --arcade-game snake main.kl   到阈值直接开始指定游戏")
	fmt.Println("  kaulac --arcade-threshold 5 main.kl  自定义阈值（秒）")
	fmt.Println()
	fmt.Println("环境变量: KAULA_ARCADE=1 / KAULA_ARCADE_GAME=snake / KAULA_ARCADE_THRESHOLD=10")
	fmt.Println("注册源:   KAULA_ARCADE_REGISTRY=https://gitee.com/kaula-universe")
}

func cmdList(args []string) int {
	wd, _ := os.Getwd()
	roots := PkglibRoots("", wd)
	games, errs := Scan(roots)
	fmt.Printf("已安装游戏 (%d):\n", len(games))
	if len(games) == 0 {
		fmt.Println("  （无）")
	}
	for _, g := range games {
		fmt.Printf("  %-10s %-14s v%-8s %s\n", g.Name, g.Title, g.Version, g.Dir)
	}
	installed := map[string]bool{}
	for _, g := range games {
		installed[g.Name] = true
	}
	var missing []CatalogEntry
	for _, g := range OfficialGames {
		if !installed[g.Name] {
			missing = append(missing, g)
		}
	}
	if len(missing) > 0 {
		fmt.Printf("\n官方游戏（未安装，%d）:\n", len(missing))
		for _, g := range missing {
			fmt.Printf("  %-10s %-14s %s\n", g.Name, g.Title, g.Description)
		}
		fmt.Println("\n安装: kaulac arcade install <名称>")
	}
	if len(errs) > 0 {
		fmt.Fprintf(os.Stderr, "\n发现 %d 个损坏的游戏包标识:\n", len(errs))
		for _, e := range errs {
			fmt.Fprintf(os.Stderr, "  - %v\n", e)
		}
	}
	return 0
}

func cmdInstall(args []string) int {
	var target, ref string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--ref":
			if i+1 < len(args) {
				ref = args[i+1]
				i++
			}
		default:
			if !strings.HasPrefix(args[i], "-") && target == "" {
				target = args[i]
			}
		}
	}
	if target == "" {
		fmt.Println("用法: kaulac arcade install <名称|URL> [--ref <分支/标签>]")
		fmt.Println("官方游戏: " + officialNames())
		return 1
	}
	m, err := Install(target, ref, "")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	fmt.Printf("[arcade] 已安装 %s（%s v%s）\n", m.Title, m.Name, m.Version)
	fmt.Printf("[arcade] 目录: %s\n", m.Dir)
	fmt.Printf("[arcade] 开始游戏: kaulac arcade play %s\n", m.Name)
	return 0
}

func cmdRemove(args []string) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Println("用法: kaulac arcade remove <名称>")
		return 1
	}
	m, err := Uninstall(args[0], "")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	fmt.Printf("[arcade] 已删除 %s（%s）\n", m.Title, m.Dir)
	return 0
}

func cmdInfo(args []string) int {
	wd, _ := os.Getwd()
	roots := PkglibRoots("", wd)
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	var m *Manifest
	var err error
	if name == "" {
		games, _ := Scan(roots)
		if len(games) == 0 {
			fmt.Println("尚未安装任何游戏。安装: kaulac arcade install snake")
			return 1
		}
		m = pickGame(games, "")
	} else {
		m, err = Find(roots, name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
	}
	fmt.Printf("名称:     %s\n", m.Name)
	fmt.Printf("标题:     %s\n", m.Title)
	fmt.Printf("版本:     %s\n", m.Version)
	fmt.Printf("引擎:     %s\n", m.Engine)
	fmt.Printf("入口:     %s\n", m.EntryPath())
	fmt.Printf("目录:     %s\n", m.Dir)
	fmt.Printf("操作:     %s\n", controlsOf(m))
	if m.Description != "" {
		fmt.Printf("简介:     %s\n", m.Description)
	}
	fmt.Printf("存档:     %s\n", SavePath(m.Name))
	if st := StatSave(SavePath(m.Name)); st.Exists {
		fmt.Printf("存档状态: %d B，最后保存 %s\n", st.Size, st.ModTime.Format(time.RFC3339))
	} else {
		fmt.Println("存档状态: 暂无")
	}
	return 0
}

func cmdPlay(args []string) int {
	wd, _ := os.Getwd()
	roots := PkglibRoots("", wd)
	name := ""
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			name = a
			break
		}
	}
	var m *Manifest
	var err error
	if name == "" {
		games, _ := Scan(roots)
		if len(games) == 0 {
			fmt.Println("尚未安装任何游戏。安装: kaulac arcade install snake")
			return 1
		}
		m = pickGame(games, "")
	} else {
		m, err = Find(roots, name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
	}
	cfg, _ := config.LoadConfigAt(wd)
	cc := ""
	pkglib := ""
	if cfg != nil {
		cc = cfg.CCompiler
		pkglib = cfg.PkglibPath
	}
	return playStandalone(m, cc, pkglib)
}

func playStandalone(m *Manifest, cc, pkglib string) int {
	term, err := OpenTerminal()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: 需要交互式终端: %v\n", err)
		return 1
	}
	defer term.Close()
	tty := newTTYWriter(term)

	br, err := BuildGame(m, BuildOptions{Root: BuildDir(), CC: cc, Extra: pkglibArgs(pkglib)})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	if br.Cached {
		tty.printf("[arcade] 使用缓存产物: %s\n", br.Bin)
	}
	in, out, ok := term.Files()
	if !ok {
		fmt.Fprintln(os.Stderr, "Error: 当前终端不支持启动子进程")
		return 1
	}
	tmpDir, err := os.MkdirTemp("", "kaula-arcade-play-"+m.Name+"-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	defer os.RemoveAll(tmpDir)
	savePath := SavePath(m.Name)
	if err := os.MkdirAll(filepath.Dir(savePath), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	w, h := term.Size()
	cmd := exec.Command(br.Bin)
	cmd.Dir = m.Dir
	cmd.Stdin = in
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.Env = append(os.Environ(),
		EnvStop+"="+filepath.Join(tmpDir, "stop"),
		EnvSave+"="+savePath,
		EnvStats+"="+filepath.Join(tmpDir, "stats.txt"),
		EnvGameName+"="+m.Name,
		fmt.Sprintf("%s=%d", EnvWidth, w),
		fmt.Sprintf("%s=%d", EnvHeight, h),
		fmt.Sprintf("%s=%d", EnvSeed, time.Now().UnixNano()),
		EnvInner+"=0",
	)

	if err := term.MakeRaw(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: 进入 raw 模式失败: %v\n", err)
		return 1
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	if err := cmd.Start(); err != nil {
		_ = term.Restore()
		fmt.Fprintf(os.Stderr, "Error: 启动游戏: %v\n", err)
		return 1
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var runErr error
	select {
	case runErr = <-done:
	case <-sigCh:
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		runErr = <-done
	}
	_ = term.Restore()
	_, _ = term.Write([]byte("\x1b[?1049l\x1b[?25h"))

	stats := LoadStats(filepath.Join(tmpDir, "stats.txt"))
	save := StatSave(savePath)
	line := stats.SummaryLine()
	if line == "" {
		line = "无统计输出"
	}
	tty.printf("[arcade] 《%s》结束：%s\n", m.Title, line)
	if save.Exists {
		tty.printf("[arcade] 进度已保存: %s（%d B）\n", save.Path, save.Size)
	}
	if runErr != nil {
		tty.printf("[arcade] 游戏退出状态: %v\n", runErr)
		return 1
	}
	return 0
}

// sortedNames 便于测试与稳定输出。
func sortedNames(games []*Manifest) []string {
	names := make([]string, 0, len(games))
	for _, g := range games {
		names = append(names, g.Name)
	}
	sort.Strings(names)
	return names
}
