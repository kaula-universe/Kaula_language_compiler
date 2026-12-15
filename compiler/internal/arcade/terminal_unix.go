//go:build linux || darwin

package arcade

import (
	"fmt"
	"os"
	"syscall"
	"time"
	"unsafe"
)

// unixTerminal 用 /dev/tty 作为输入输出，独立于被重定向的 stdout/stderr。
type unixTerminal struct {
	f     *os.File
	saved *syscall.Termios
	raw   bool
}

// OpenTerminal 打开控制终端。没有控制终端（CI/重定向）时返回错误，
// 调用方据此安静地关闭小游戏功能。
func OpenTerminal() (Terminal, error) {
	f, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("打开 /dev/tty: %w", err)
	}
	return &unixTerminal{f: f}, nil
}

func ioctlPtr(fd uintptr, req uintptr, p unsafe.Pointer) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(p))
	if errno != 0 {
		return errno
	}
	return nil
}

// MakeRaw 进入 raw 模式：关闭 ICANON/ECHO/ISIG/IEXTEN，VMIN=0、VTIME=1。
// 关闭 ISIG 后 Ctrl+C 不再产生信号，而是作为字节 0x03 交给游戏/提示处理。
func (t *unixTerminal) MakeRaw() error {
	if t.raw {
		return nil
	}
	var old syscall.Termios
	if err := ioctlPtr(t.f.Fd(), ioctlGetTermios, unsafe.Pointer(&old)); err != nil {
		return fmt.Errorf("读取终端属性: %w", err)
	}
	raw := old
	raw.Lflag &^= syscall.ICANON | syscall.ECHO | syscall.ISIG | syscall.IEXTEN
	raw.Iflag &^= syscall.IXON | syscall.ICRNL | syscall.BRKINT | syscall.INPCK | syscall.ISTRIP
	raw.Cflag |= syscall.CS8
	raw.Cc[vminIndex] = 0
	raw.Cc[vtimeIndex] = 1
	if err := ioctlPtr(t.f.Fd(), ioctlSetTermios, unsafe.Pointer(&raw)); err != nil {
		return fmt.Errorf("设置终端属性: %w", err)
	}
	t.saved = &old
	t.raw = true
	return nil
}

// Restore 恢复进入 raw 之前的终端属性。
func (t *unixTerminal) Restore() error {
	if !t.raw || t.saved == nil {
		return nil
	}
	err := ioctlPtr(t.f.Fd(), ioctlSetTermios, unsafe.Pointer(t.saved))
	t.raw = false
	t.saved = nil
	if err != nil {
		return fmt.Errorf("恢复终端属性: %w", err)
	}
	return nil
}

func (t *unixTerminal) Write(p []byte) (int, error) { return t.f.Write(p) }

// ReadKey 在 raw 模式下轮询读取一个字节；VTIME=1 让 read 每 100ms 返回一次。
func (t *unixTerminal) ReadKey(timeout time.Duration, cancel <-chan struct{}) (byte, bool) {
	if !t.raw {
		return 0, false
	}
	deadline := time.Now().Add(timeout)
	var buf [1]byte
	for {
		select {
		case <-cancel:
			return 0, false
		default:
		}
		n, err := syscall.Read(int(t.f.Fd()), buf[:])
		if n == 1 {
			return buf[0], true
		}
		if err != nil && err != syscall.EAGAIN && err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			return 0, false
		}
		if time.Now().After(deadline) {
			return 0, false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Size 通过 TIOCGWINSZ 获取终端尺寸；失败回退 80x24。
func (t *unixTerminal) Size() (int, int) {
	var ws struct {
		Row, Col, Xpixel, Ypixel uint16
	}
	if err := ioctlPtr(t.f.Fd(), syscall.TIOCGWINSZ, unsafe.Pointer(&ws)); err == nil {
		if ws.Col > 0 && ws.Row > 0 {
			return int(ws.Col), int(ws.Row)
		}
	}
	return 80, 24
}

func (t *unixTerminal) Files() (in, out *os.File, ok bool) {
	return t.f, t.f, true
}

func (t *unixTerminal) Close() error {
	err := t.Restore()
	if cerr := t.f.Close(); err == nil {
		err = cerr
	}
	return err
}
