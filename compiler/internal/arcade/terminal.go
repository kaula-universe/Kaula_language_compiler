package arcade

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// Terminal 抽象终端操作，便于在测试里注入假终端（不触碰真实 termios）。
//
// 约定：
//   - MakeRaw 进入非规范模式（无回显、无信号、VMIN=0/VTIME=1），可重复调用；
//   - Restore 必须恢复到 MakeRaw 之前的状态；
//   - ReadKey 只在 raw 状态下使用，超时/取消返回 ok=false；
//   - Size 返回 (宽, 高)，未知时返回 (80, 24)。
type Terminal interface {
	io.Writer
	MakeRaw() error
	Restore() error
	ReadKey(timeout time.Duration, cancel <-chan struct{}) (key byte, ok bool)
	Size() (width, height int)
	// Files 返回底层输入/输出文件，供 exec.Cmd 继承；假终端返回 ok=false。
	Files() (in, out *os.File, ok bool)
	Close() error
}

// ttyWriter 串行化「编译日志」与「游戏/提示」对终端的写入，避免 ANSI 序列
// 被另一个 goroutine 从中间截断。日志 sink 与提示输出共用同一个实例。
type ttyWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func newTTYWriter(w io.Writer) *ttyWriter { return &ttyWriter{w: w} }

func (t *ttyWriter) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.w.Write(p)
}

func (t *ttyWriter) printf(format string, args ...any) {
	// 提示信息量很小，直接格式化后一次写入，避免多次 Write 交错。
	t.mu.Lock()
	defer t.mu.Unlock()
	_, _ = io.WriteString(t.w, fmt.Sprintf(format, args...))
}

// IsCharDevice 判断文件是否连接字符设备（终端）。
func IsCharDevice(f *os.File) bool {
	if f == nil {
		return false
	}
	st, err := f.Stat()
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeCharDevice != 0
}
