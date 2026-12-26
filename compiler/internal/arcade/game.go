package arcade

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// gameSession 表示一局正在运行的游戏进程。
type gameSession struct {
	m    *Manifest
	cmd  *exec.Cmd
	done chan struct{}

	stopPath  string
	savePath  string
	statsPath string
	tmpDir    string

	term Terminal
	tty  *ttyWriter
	sink *logSink

	started   time.Time
	hiddenAt  int64 // 游戏开始时的日志字节偏移
	hiddenEnd int64 // 游戏结束时的日志字节偏移
	once      sync.Once

	stats GameStats
	save  SaveInfo
	err   error
}

// launchGame 编译并启动游戏进程。编译失败时返回错误（不影响正在进行的编译）。
func launchGame(req Request, term Terminal, tty *ttyWriter, sink *logSink, m *Manifest) (*gameSession, error) {
	in, out, ok := term.Files()
	if !ok {
		return nil, fmt.Errorf("当前终端不支持启动子进程")
	}
	// 构建期间保持终端可控（Ctrl+C 仍能中断编译）；只有真正要交棒给游戏时
	// 才进入 raw。提示路径已进入 raw 时下面的 MakeRaw 是幂等的。
	// 任何失败都必须恢复终端：raw 下 Ctrl+C 不再产生信号。
	fail := func(err error) (*gameSession, error) {
		_ = term.Restore()
		return nil, err
	}
	tty.printf("\n[arcade] 正在准备《%s》...\n", m.Title)
	br, err := BuildGame(m, BuildOptions{
		Exe:   req.Exe,
		CC:    req.CC,
		Root:  BuildDir(),
		Extra: pkglibArgs(req.Pkglib),
	})
	if err != nil {
		return fail(err)
	}
	if br.Cached {
		tty.printf("[arcade] 使用缓存产物: %s\n", br.Bin)
	}

	tmpDir, err := os.MkdirTemp("", "kaula-arcade-"+m.Name+"-")
	if err != nil {
		return fail(fmt.Errorf("创建会话目录: %w", err))
	}
	stopPath := filepath.Join(tmpDir, "stop")
	statsPath := filepath.Join(tmpDir, "stats.txt")
	savePath := SavePath(m.Name)
	if err := os.MkdirAll(filepath.Dir(savePath), 0o755); err != nil {
		_ = os.RemoveAll(tmpDir)
		return fail(fmt.Errorf("创建进度目录: %w", err))
	}

	w, h := term.Size()
	cmd := exec.Command(br.Bin)
	cmd.Dir = m.Dir
	cmd.Stdin = in
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.Env = append(cleanArcadeEnv(os.Environ()),
		EnvStop+"="+stopPath,
		EnvSave+"="+savePath,
		EnvStats+"="+statsPath,
		EnvGameName+"="+m.Name,
		fmt.Sprintf("%s=%d", EnvWidth, w),
		fmt.Sprintf("%s=%d", EnvHeight, h),
		fmt.Sprintf("%s=%d", EnvSeed, time.Now().UnixNano()),
	)
	// 子进程不继承监督器标记，避免游戏内部调用 kaulac 时被跳过（无害但明确）。
	cmd.Env = append(cmd.Env, EnvInner+"=0")

	hiddenAt := sink.Sync()
	if err := term.MakeRaw(); err != nil {
		_ = os.RemoveAll(tmpDir)
		return fail(fmt.Errorf("进入 raw 模式失败: %w", err))
	}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(tmpDir)
		return fail(fmt.Errorf("启动游戏: %w", err))
	}
	sink.SetTerminal(false)

	g := &gameSession{
		m:         m,
		cmd:       cmd,
		done:      make(chan struct{}),
		stopPath:  stopPath,
		savePath:  savePath,
		statsPath: statsPath,
		tmpDir:    tmpDir,
		term:      term,
		tty:       tty,
		sink:      sink,
		started:   time.Now(),
		hiddenAt:  hiddenAt,
		stats:     GameStats{Values: map[string]string{}},
	}
	go func() {
		g.err = cmd.Wait()
		close(g.done)
		g.finalize()
	}()
	tty.printf("[arcade] 《%s》已启动：%s\n", m.Title, controlsOf(m))
	tty.printf("[arcade] 编译继续在后台进行；编译完成会自动保存进度并恢复日志。\n")
	return g, nil
}

// stop 请求游戏保存退出；超时未退出则强制结束。可重复调用。
func (g *gameSession) stop(grace time.Duration) {
	if g == nil {
		return
	}
	_ = os.WriteFile(g.stopPath, []byte("stop\n"), 0o644)
	select {
	case <-g.done:
	case <-time.After(grace):
		if g.cmd.Process != nil {
			_ = g.cmd.Process.Kill()
		}
		<-g.done
	}
	g.finalize()
}

// finalize 恢复终端、读回统计/进度并打印一行摘要（只执行一次）。
func (g *gameSession) finalize() {
	g.once.Do(func() {
		_ = g.term.Restore()
		// 防御性收尾：游戏异常退出时也要离开备用屏幕、恢复光标。
		_, _ = g.tty.Write([]byte("\x1b[?1049l\x1b[?25h"))
		g.sink.SetTerminal(true)
		g.hiddenEnd = g.sink.Sync()

		g.stats = LoadStats(g.statsPath)
		g.save = StatSave(g.savePath)
		dur := time.Since(g.started).Round(time.Second)

		summary := g.stats.SummaryLine()
		if summary == "" {
			summary = "无统计输出"
		}
		g.tty.printf("[arcade] 《%s》结束（本局 %s）：%s\n", g.m.Title, dur, summary)
		if g.save.Exists {
			g.tty.printf("[arcade] 游戏进度已保存: %s（%d B）\n", g.save.Path, g.save.Size)
		} else {
			g.tty.printf("[arcade] 本局未写入进度文件（游戏可能不支持存档）\n")
		}
		if g.err != nil {
			g.tty.printf("[arcade] 游戏退出状态: %v\n", g.err)
		}
		_ = os.RemoveAll(g.tmpDir)
	})
}

func controlsOf(m *Manifest) string {
	if strings.TrimSpace(m.Controls) != "" {
		return m.Controls
	}
	return "WASD/hjkl 操作，Q 退出"
}

// cleanArcadeEnv 去掉父进程已有的 KAULA_ARCADE_* 变量，避免重复键在
// getenv 中「先到先得」导致子进程读到上一次会话的停止/存档路径。
func cleanArcadeEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		if strings.HasPrefix(e, "KAULA_ARCADE") {
			continue
		}
		out = append(out, e)
	}
	return out
}

func pkglibArgs(pkglib string) []string {
	if strings.TrimSpace(pkglib) == "" {
		return nil
	}
	return []string{"--pkglib", pkglib}
}
