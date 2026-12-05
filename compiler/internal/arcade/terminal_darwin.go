//go:build darwin

package arcade

import "syscall"

const (
	ioctlGetTermios = syscall.TIOCGETA
	ioctlSetTermios = syscall.TIOCSETA
	// Darwin termios Cc 下标：VMIN=16、VTIME=17（与 <sys/termios.h> 一致）。
	vminIndex  = 16
	vtimeIndex = 17
)
