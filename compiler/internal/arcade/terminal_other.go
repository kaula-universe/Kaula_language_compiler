//go:build !linux && !darwin && !windows

package arcade

import "fmt"

// OpenTerminal 在未适配的平台上直接返回错误：小游戏功能自动关闭，
// 编译器主流程不受影响。
func OpenTerminal() (Terminal, error) {
	return nil, fmt.Errorf("当前平台不支持终端小游戏")
}
