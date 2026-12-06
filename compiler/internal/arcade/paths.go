package arcade

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"time"
)

// PkglibRoots 返回游戏发现使用的 pkglib 候选目录（顺序即优先级）。
// 与编译器主流程的 pkglib 搜索保持一致：显式配置 > 可执行文件旁 >
// 项目目录 > 用户目录。
func PkglibRoots(prefer, workDir string) []string {
	var roots []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" {
			return
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = p
		}
		if seen[abs] {
			return
		}
		seen[abs] = true
		if st, err := os.Stat(abs); err == nil && st.IsDir() {
			roots = append(roots, abs)
		}
	}
	add(prefer)
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(filepath.Clean(exe))
		add(filepath.Join(exeDir, "pkglib"))
		add(filepath.Join(exeDir, "..", "pkglib"))
	}
	if workDir != "" {
		add(filepath.Join(workDir, "pkglib"))
		add(filepath.Join(workDir, "..", "pkglib"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		add(filepath.Join(home, ".kaula", "pkglib"))
	}
	return roots
}

// SaveDir 返回游戏进度目录。
func SaveDir() string {
	if v := os.Getenv("KAULA_ARCADE_SAVE_DIR"); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "kaula-arcade", "saves")
	}
	return filepath.Join(home, ".kaula", "arcade", "saves")
}

// BuildDir 返回游戏编译产物目录。
func BuildDir() string {
	if v := os.Getenv("KAULA_ARCADE_BUILD_DIR"); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "kaula-arcade", "build")
	}
	return filepath.Join(home, ".kaula", "arcade", "build")
}

// LogDir 返回编译日志目录（默认项目内 .kaula/logs，便于随项目清理）。
func LogDir(workDir string) string {
	if v := os.Getenv("KAULA_ARCADE_LOG_DIR"); v != "" {
		return v
	}
	if workDir == "" {
		workDir, _ = os.Getwd()
	}
	return filepath.Join(workDir, ".kaula", "logs")
}

// SavePath 返回某个游戏的进度文件路径。
func SavePath(game string) string {
	return filepath.Join(SaveDir(), game+".save")
}

// LogPath 生成一次编译日志的路径。
func LogPath(workDir string, now time.Time, pid int) string {
	name := "compile-" + now.Format("20060102-150405") + "-" + strconv.Itoa(pid) + ".log"
	return filepath.Join(LogDir(workDir), name)
}

// GameBinPath 返回编译后的游戏可执行文件路径。
func GameBinPath(dir, name string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(dir, name+".exe")
	}
	return filepath.Join(dir, name)
}
