//go:build linux

package arcade

import "syscall"

const (
	ioctlGetTermios = syscall.TCGETS
	ioctlSetTermios = syscall.TCSETS
	// Linux termios Cc 下标：VMIN=6、VTIME=5（与 glibc 一致）。
	vminIndex  = 6
	vtimeIndex = 5
)
