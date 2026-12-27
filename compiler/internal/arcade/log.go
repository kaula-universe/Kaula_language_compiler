package arcade

import (
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
)

// logSink 把编译输出异步写入日志文件，并在「没有游戏占用终端」时同步回显到终端。
//
// 为什么用独立 goroutine + channel：编译器子进程的输出是持续流；直接边读边写
// 终端会与游戏画面交错。这里由单写者串行化，切换 terminal 开关只影响后续
// chunk，不会截断半行 ANSI 序列；channel 满时对读端施加背压，保证零丢行。
type logSink struct {
	path string
	f    *os.File
	tty  *ttyWriter

	terminal atomic.Bool // true = 同时回显到终端
	ch       chan logChunk
	wg       sync.WaitGroup

	closeOnce sync.Once
	closed    atomic.Bool
	writeMu   sync.Mutex // 保护 f 的写入（writer goroutine 与 Close 的页脚）

	bytes  atomic.Int64
	lines  atomic.Int64
	header string
}

// newLogSink 创建日志文件并启动异步写者。tty 为 nil 表示只落盘不回显。
func newLogSink(path string, tty *ttyWriter) (*logSink, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, fmt.Errorf("创建编译日志 %s: %w", path, err)
	}
	s := &logSink{
		path: path,
		f:    f,
		tty:  tty,
		ch:   make(chan logChunk, 1024),
	}
	s.terminal.Store(tty != nil)
	s.wg.Add(1)
	go s.writer()
	return s, nil
}

// WriteHeader 写入日志头（不进入 channel，保证文件开头稳定）。
func (s *logSink) WriteHeader(header string) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.header = header
	n, _ := io.WriteString(s.f, header)
	s.bytes.Add(int64(n))
	s.lines.Add(int64(countNewlines([]byte(header))))
}

// logChunk 是 channel 元素：ack 非空表示一次同步屏障。
// 屏障与数据走同一条 FIFO 队列，保证 Sync 返回时此前投递的内容已全部落盘。
type logChunk struct {
	data []byte
	ack  chan int64
}

func (s *logSink) writer() {
	defer s.wg.Done()
	for c := range s.ch {
		if c.ack != nil {
			c.ack <- s.bytes.Load()
			continue
		}
		s.writeChunk(c.data)
	}
}

func (s *logSink) writeChunk(chunk []byte) {
	s.writeMu.Lock()
	n, _ := s.f.Write(chunk)
	s.writeMu.Unlock()
	if n > 0 {
		s.bytes.Add(int64(n))
		s.lines.Add(int64(countNewlines(chunk)))
	}
	if s.terminal.Load() && s.tty != nil {
		_, _ = s.tty.Write(chunk)
	}
}

// Write 实现 io.Writer：拷贝后投递，保证调用方复用缓冲区安全。
func (s *logSink) Write(p []byte) (int, error) {
	if s.closed.Load() {
		return 0, os.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	cp := make([]byte, len(p))
	copy(cp, p)
	s.ch <- logChunk{data: cp}
	return len(p), nil
}

// Pump 持续读取 r 并写入日志，直到 EOF。
func (s *logSink) Pump(r io.Reader) {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			_, _ = s.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// SetTerminal 控制是否回显到终端（游戏运行时关闭）。
func (s *logSink) SetTerminal(on bool) { s.terminal.Store(on) }

// Path 返回日志文件路径。
func (s *logSink) Path() string { return s.path }

// Bytes 返回已写入的字节数。
func (s *logSink) Bytes() int64 { return s.bytes.Load() }

// Lines 返回已写入的行数（按 \n 统计）。
func (s *logSink) Lines() int64 { return s.lines.Load() }

// Sync 等待 channel 中已投递的日志全部落盘，返回当前字节数。
// 用于精确记录「游戏遮挡区间」的起止偏移。
func (s *logSink) Sync() int64 {
	if s.closed.Load() {
		return s.bytes.Load()
	}
	reply := make(chan int64, 1)
	s.ch <- logChunk{ack: reply}
	return <-reply
}

// Close 停止接收、排空 channel、写页脚并关闭文件。可重复调用。
func (s *logSink) Close(footer string) error {
	var err error
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.ch)
		s.wg.Wait()
		s.writeMu.Lock()
		if footer != "" {
			n, _ := io.WriteString(s.f, footer)
			s.bytes.Add(int64(n))
			s.lines.Add(int64(countNewlines([]byte(footer))))
		}
		if serr := s.f.Sync(); serr != nil {
			err = serr
		}
		if cerr := s.f.Close(); cerr != nil && err == nil {
			err = cerr
		}
		s.writeMu.Unlock()
	})
	return err
}

func countNewlines(p []byte) int {
	n := 0
	for _, b := range p {
		if b == '\n' {
			n++
		}
	}
	return n
}
