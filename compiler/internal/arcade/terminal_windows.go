//go:build windows

package arcade

import (
	"fmt"
	"os"
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32                          = syscall.NewLazyDLL("kernel32.dll")
	procGetConsoleMode                = kernel32.NewProc("GetConsoleMode")
	procSetConsoleMode                = kernel32.NewProc("SetConsoleMode")
	procGetConsoleScreenBufferInfo    = kernel32.NewProc("GetConsoleScreenBufferInfo")
	procGetNumberOfConsoleInputEvents = kernel32.NewProc("GetNumberOfConsoleInputEvents")
	procReadConsoleInputW             = kernel32.NewProc("ReadConsoleInputW")
)

const (
	enableProcessedInput      = 0x0001
	enableLineInput           = 0x0002
	enableEchoInput           = 0x0004
	enableWindowInput         = 0x0008
	enableProcessedOutput     = 0x0001
	enableVirtualTerminalProc = 0x0004
	keyEventType              = 0x0001
)

type winCoord struct {
	X, Y int16
}

type winRect struct {
	Left, Top, Right, Bottom int16
}

type winConsoleInfo struct {
	Size              winCoord
	CursorPosition    winCoord
	Attributes        uint16
	Window            winRect
	MaximumWindowSize winCoord
}

type winInputRecord struct {
	EventType uint16
	_         uint16
	Data      [16]byte
}

type windowsTerminal struct {
	in, out     *os.File
	savedIn     uint32
	savedOut    uint32
	raw         bool
	haveInMode  bool
	haveOutMode bool
}

// OpenTerminal 打开 Windows 控制台（CONIN$/CONOUT$）。
func OpenTerminal() (Terminal, error) {
	in, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("打开 CONIN$: %w", err)
	}
	out, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		_ = in.Close()
		return nil, fmt.Errorf("打开 CONOUT$: %w", err)
	}
	return &windowsTerminal{in: in, out: out}, nil
}

func (t *windowsTerminal) MakeRaw() error {
	if t.raw {
		return nil
	}
	var mode uint32
	if r, _, e := procGetConsoleMode.Call(uintptr(syscall.Handle(t.in.Fd())), uintptr(unsafe.Pointer(&mode))); r == 0 {
		return fmt.Errorf("GetConsoleMode(stdin): %v", e)
	}
	t.savedIn = mode
	t.haveInMode = true
	newIn := mode &^ uint32(enableLineInput|enableEchoInput|enableProcessedInput)
	newIn |= enableWindowInput
	if r, _, e := procSetConsoleMode.Call(uintptr(syscall.Handle(t.in.Fd())), uintptr(newIn)); r == 0 {
		return fmt.Errorf("SetConsoleMode(stdin): %v", e)
	}

	var outMode uint32
	if r, _, e := procGetConsoleMode.Call(uintptr(syscall.Handle(t.out.Fd())), uintptr(unsafe.Pointer(&outMode))); r == 0 {
		return fmt.Errorf("GetConsoleMode(stdout): %v", e)
	}
	t.savedOut = outMode
	t.haveOutMode = true
	if r, _, e := procSetConsoleMode.Call(uintptr(syscall.Handle(t.out.Fd())),
		uintptr(outMode|enableProcessedOutput|enableVirtualTerminalProc)); r == 0 {
		return fmt.Errorf("SetConsoleMode(stdout): %v", e)
	}
	t.raw = true
	return nil
}

func (t *windowsTerminal) Restore() error {
	var first error
	if t.haveInMode {
		if r, _, e := procSetConsoleMode.Call(uintptr(syscall.Handle(t.in.Fd())), uintptr(t.savedIn)); r == 0 && first == nil {
			first = fmt.Errorf("恢复 stdin 控制台模式: %v", e)
		}
		t.haveInMode = false
	}
	if t.haveOutMode {
		if r, _, e := procSetConsoleMode.Call(uintptr(syscall.Handle(t.out.Fd())), uintptr(t.savedOut)); r == 0 && first == nil {
			first = fmt.Errorf("恢复 stdout 控制台模式: %v", e)
		}
		t.haveOutMode = false
	}
	t.raw = false
	return first
}

func (t *windowsTerminal) Write(p []byte) (int, error) { return t.out.Write(p) }

// ReadKey 轮询控制台输入队列，取第一个可打印按键。
func (t *windowsTerminal) ReadKey(timeout time.Duration, cancel <-chan struct{}) (byte, bool) {
	if !t.raw {
		return 0, false
	}
	deadline := time.Now().Add(timeout)
	h := uintptr(syscall.Handle(t.in.Fd()))
	for {
		select {
		case <-cancel:
			return 0, false
		default:
		}
		var n uint32
		if r, _, _ := procGetNumberOfConsoleInputEvents.Call(h, uintptr(unsafe.Pointer(&n))); r == 0 {
			return 0, false
		}
		if n > 0 {
			var rec winInputRecord
			var read uint32
			r, _, _ := procReadConsoleInputW.Call(h, uintptr(unsafe.Pointer(&rec)), 1, uintptr(unsafe.Pointer(&read)))
			if r != 0 && read == 1 && rec.EventType == keyEventType {
				down := *(*int32)(unsafe.Pointer(&rec.Data[0])) != 0
				ch := *(*uint16)(unsafe.Pointer(&rec.Data[10]))
				if down && ch != 0 && ch < 256 {
					return byte(ch), true
				}
			}
			continue
		}
		if time.Now().After(deadline) {
			return 0, false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (t *windowsTerminal) Size() (int, int) {
	var info winConsoleInfo
	if r, _, _ := procGetConsoleScreenBufferInfo.Call(uintptr(syscall.Handle(t.out.Fd())), uintptr(unsafe.Pointer(&info))); r != 0 {
		w := int(info.Window.Right-info.Window.Left) + 1
		h := int(info.Window.Bottom-info.Window.Top) + 1
		if w > 0 && h > 0 {
			return w, h
		}
	}
	return 80, 24
}

func (t *windowsTerminal) Files() (in, out *os.File, ok bool) {
	return t.in, t.out, true
}

func (t *windowsTerminal) Close() error {
	err := t.Restore()
	if cerr := t.in.Close(); err == nil {
		err = cerr
	}
	if cerr := t.out.Close(); err == nil {
		err = cerr
	}
	return err
}
