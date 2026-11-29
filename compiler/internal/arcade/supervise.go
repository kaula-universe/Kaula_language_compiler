package arcade

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Supervise 是编译器入口的第一个钩子：当本次调用满足「显式/配置启用小游戏
// + 交互式终端 + 有 .kl 输入 + 非子命令」时，把真正的编译放到子进程里跑，
// 由本进程负责异步日志、阈值提示、游戏进程和终端状态。
//
// handled=false 时调用方必须按原样继续执行，保证未启用时零行为变化。
func Supervise(args []string) (code int, handled bool) {
	if strings.TrimSpace(os.Getenv(EnvInner)) == "1" {
		return 0, false
	}
	req, ok := parseRequest(args, os.Stdin, os.Stdout, os.Stderr)
	if !ok {
		return 0, false
	}
	if !IsCharDevice(req.Stdin) || !IsCharDevice(req.Stdout) {
		if req.Explicit {
			fmt.Fprintln(req.Stderr, "[arcade] 需要交互式终端（stdin/stdout 均为 TTY），已跳过小游戏")
		}
		return 0, false
	}
	term, err := OpenTerminal()
	if err != nil {
		if req.Explicit {
			fmt.Fprintf(req.Stderr, "[arcade] 无法打开控制终端，已跳过小游戏: %v\n", err)
		}
		return 0, false
	}
	return runSupervisor(req, term), true
}

type promptResult struct {
	start       bool
	exit        int
	finished    bool
	interrupted bool
}

func runSupervisor(req Request, term Terminal) int {
	defer term.Close()
	tty := newTTYWriter(term)

	logPath := LogPath(req.WorkDir, time.Now(), os.Getpid())
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		fmt.Fprintf(req.Stderr, "[arcade] 无法创建日志目录，按普通模式编译: %v\n", err)
		return runInnerDirect(req)
	}
	sink, err := newLogSink(logPath, tty)
	if err != nil {
		fmt.Fprintf(req.Stderr, "[arcade] 无法创建编译日志，按普通模式编译: %v\n", err)
		return runInnerDirect(req)
	}
	sink.WriteHeader(fmt.Sprintf("# [arcade] kaulac compile log\n# started: %s\n# args: %s\n",
		time.Now().Format(time.RFC3339), strings.Join(quoteArgs(req.Args), " ")))

	start := time.Now()
	inner := exec.Command(req.Exe, req.Args...)
	inner.Env = append(os.Environ(), EnvInner+"=1", EnvLog+"="+logPath)
	inner.Stdin = req.Stdin
	pr, pw, err := os.Pipe()
	if err != nil {
		sink.Close("")
		return runInnerDirect(req)
	}
	inner.Stdout = pw
	inner.Stderr = pw
	if err := inner.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		sink.Close("")
		fmt.Fprintf(req.Stderr, "[arcade] 启动编译子进程失败: %v\n", err)
		return 1
	}
	_ = pw.Close()

	pumpDone := make(chan struct{})
	go func() {
		sink.Pump(pr)
		_ = pr.Close()
		close(pumpDone)
	}()

	done := make(chan int, 1)
	go func() {
		done <- exitCodeOf(inner.Wait())
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	timer := time.NewTimer(req.Threshold)
	defer timer.Stop()

	var game *gameSession
	var lastPlayed *gameSession
	var exit int
	var interrupted bool
	prompted := false

loop:
	for {
		select {
		case exit = <-done:
			break loop
		case <-sigCh:
			interrupted = true
			if game != nil {
				game.stop(1500 * time.Millisecond)
				game = nil
			}
			if inner.Process != nil {
				_ = inner.Process.Kill()
			}
			exit = <-done
			if exit == 0 {
				exit = 130
			}
			break loop
		case <-timer.C:
			if prompted || game != nil {
				continue
			}
			prompted = true
			roots := PkglibRoots(req.Pkglib, req.WorkDir)
			games, scanErrs := Scan(roots)
			if len(games) == 0 {
				tty.printf("\n[arcade] 编译已超过 %s，但还没有安装小游戏。\n", FormatThreshold(req.Threshold))
				tty.printf("[arcade] 安装: kaulac arcade install snake（或 2048 / breakout）\n")
				if len(scanErrs) > 0 {
					tty.printf("[arcade] 有 %d 个游戏包标识损坏，运行 kaulac arcade list 查看\n", len(scanErrs))
				}
				continue
			}
			target := pickGame(games, req.Game)
			if target == nil {
				tty.printf("\n[arcade] 未找到游戏 %q，可用: %s\n", req.Game, gameNames(games))
				continue
			}

			startGame := false
			if strings.TrimSpace(req.Game) != "" {
				// 用户已显式指定游戏：到阈值直接开，不再二次询问。
				startGame = true
			} else {
				res := promptForGame(req, term, tty, done, sigCh, target)
				if res.finished {
					if res.interrupted {
						interrupted = true
						if inner.Process != nil {
							_ = inner.Process.Kill()
						}
						exit = <-done
						if exit == 0 {
							exit = 130
						}
					} else {
						exit = res.exit
					}
					break loop
				}
				startGame = res.start
			}
			if !startGame {
				continue
			}
			// 编译可能在提示期间结束：开游戏前再确认一次。
			select {
			case exit = <-done:
				break loop
			default:
			}
			g, lerr := launchGame(req, term, tty, sink, target)
			if lerr != nil {
				tty.printf("[arcade] 游戏启动失败（编译不受影响）: %v\n", lerr)
				continue
			}
			game = g
			lastPlayed = g
		}
	}

	if game != nil {
		game.stop(3 * time.Second)
		game = nil
	}
	_ = term.Restore()

	// 排空日志：inner 已退出，pipe 读端会在 EOF 后关闭。若有孙进程仍持有
	// 写端，3s 后强制关闭读端让 Pump 退出，避免 Close 关闭 channel 时与
	// 仍在投递的 Write 竞争。
	select {
	case <-pumpDone:
	case <-time.After(3 * time.Second):
		_ = pr.Close()
		<-pumpDone
	}

	sink.Close(fmt.Sprintf("# [arcade] exit=%d duration=%s\n", exit, time.Since(start).Round(time.Millisecond)))

	// 若游戏遮挡过编译输出，回放被遮挡的区间（完整日志仍在文件里）。
	if lastPlayed != nil {
		to := lastPlayed.hiddenEnd
		if to <= lastPlayed.hiddenAt {
			to = sink.Bytes()
		}
		replayHidden(logPath, lastPlayed.hiddenAt, to, tty)
	}
	tty.printf("[arcade] 编译日志（异步保存）: %s（%d 行 / %d B）\n", logPath, sink.Lines(), sink.Bytes())
	if interrupted {
		tty.printf("[arcade] 编译已被中断\n")
	}
	return exit
}

func promptForGame(req Request, term Terminal, tty *ttyWriter, done <-chan int, sig <-chan os.Signal, m *Manifest) promptResult {
	tty.printf("\n[arcade] 编译已超过 %s。按 g 玩《%s》，编译继续、日志后台保存；%s 内无操作则继续等待。\n",
		FormatThreshold(req.Threshold), m.Title, FormatThreshold(req.PromptTimeout))
	if err := term.MakeRaw(); err != nil {
		tty.printf("[arcade] 无法进入 raw 模式，跳过小游戏: %v\n", err)
		return promptResult{}
	}
	keepRaw := false
	defer func() {
		if !keepRaw {
			_ = term.Restore()
		}
	}()

	deadline := time.Now().Add(req.PromptTimeout)
	for time.Now().Before(deadline) {
		select {
		case code := <-done:
			return promptResult{exit: code, finished: true}
		case <-sig:
			return promptResult{interrupted: true, finished: true}
		default:
		}
		k, ok := term.ReadKey(100*time.Millisecond, nil)
		if !ok {
			continue
		}
		switch k {
		case 'g', 'G':
			keepRaw = true
			return promptResult{start: true}
		case 3: // raw 模式下 Ctrl+C 是字节 0x03
			return promptResult{interrupted: true, finished: true}
		default:
			tty.printf("[arcade] 已跳过（可用 --arcade-game %s 直接指定）\n", m.Name)
			return promptResult{}
		}
	}
	tty.printf("[arcade] 已跳过（可用 --arcade-game %s 直接指定）\n", m.Name)
	return promptResult{}
}

func pickGame(games []*Manifest, want string) *Manifest {
	if len(games) == 0 {
		return nil
	}
	want = strings.TrimPrefix(strings.TrimSpace(want), "kaula-game-")
	if want != "" {
		for _, g := range games {
			if g.Name == want {
				return g
			}
		}
		return nil
	}
	// 未指定：优先选择最近保存过的游戏（续玩），否则取第一个。
	var best *Manifest
	var bestTime time.Time
	for _, g := range games {
		st := StatSave(SavePath(g.Name))
		if st.Exists && st.ModTime.After(bestTime) {
			best, bestTime = g, st.ModTime
		}
	}
	if best != nil {
		return best
	}
	return games[0]
}

func gameNames(games []*Manifest) string {
	var names []string
	for _, g := range games {
		names = append(names, g.Name)
	}
	return strings.Join(names, ", ")
}

func runInnerDirect(req Request) int {
	cmd := exec.Command(req.Exe, req.Args...)
	// 必须带上内层标记：否则子进程会再次进入监督器（日志目录不可用时无限递归）。
	cmd.Env = append(os.Environ(), EnvInner+"=1")
	cmd.Stdin = req.Stdin
	cmd.Stdout = req.Stdout
	cmd.Stderr = req.Stderr
	return exitCodeOf(cmd.Run())
}

func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if code := ee.ExitCode(); code >= 0 {
			return code
		}
		return 1
	}
	return 1
}

func quoteArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if strings.ContainsAny(a, " \t\"") {
			out = append(out, fmt.Sprintf("%q", a))
		} else {
			out = append(out, a)
		}
	}
	return out
}

// replayHidden 回放游戏遮挡的日志区间。超大日志只显示首尾，完整内容在文件里。
func replayHidden(path string, from, to int64, tty *ttyWriter) {
	if from < 0 || to <= from {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return
	}
	data, err := io.ReadAll(io.LimitReader(f, to-from))
	if err != nil || len(data) == 0 {
		return
	}
	const maxLines = 500
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	tty.printf("\n[arcade] ===== 游戏期间的编译日志回放 =====\n")
	if len(lines) <= maxLines {
		tty.printf("%s\n", strings.Join(lines, "\n"))
	} else {
		head := lines[:60]
		tail := lines[len(lines)-400:]
		tty.printf("%s\n", strings.Join(head, "\n"))
		tty.printf("...（省略 %d 行，完整日志见文件）...\n", len(lines)-len(head)-len(tail))
		tty.printf("%s\n", strings.Join(tail, "\n"))
	}
	tty.printf("[arcade] ===== 回放结束 =====\n")
}
