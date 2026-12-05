package arcade

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"kaula/internal/version"
)

// BuildOptions 控制游戏编译。
type BuildOptions struct {
	Exe     string   // kaulac 可执行文件（自编译游戏）
	CC      string   // 透传的 C 编译器（--cc）
	Extra   []string // 透传参数（如 --pkglib <dir>）
	Root    string   // 构建缓存根目录
	Stamp   string   // 编译器构建标识（参与缓存键）
	WorkDir string   // 项目目录（仅用于诊断输出）
	NoCache bool     // 忽略已有产物
}

// BuildResult 描述一次游戏编译的结果。
type BuildResult struct {
	Bin     string // 可执行文件绝对路径
	Dir     string // 构建目录
	LogPath string // 编译日志
	Cached  bool   // 是否命中已有产物
	Output  string // 本次编译输出（未命中时）
}

// CompilerStamp 返回编译器自身构建标识，用于游戏产物缓存失效。
func CompilerStamp(exe string) string {
	stamp := version.GetVersion() + "|" + version.GetSnapshot()
	if exe != "" {
		if st, err := os.Stat(exe); err == nil {
			stamp += fmt.Sprintf("|%d|%d", st.Size(), st.ModTime().UnixNano())
		}
	}
	return stamp
}

// BuildGame 编译游戏包（按内容哈希缓存）。游戏是纯 Kaula 源码，使用当前
// kaulac 自编译；构建目录独立于项目 cache，避免与正在进行的编译争用。
func BuildGame(m *Manifest, opt BuildOptions) (*BuildResult, error) {
	if m == nil {
		return nil, fmt.Errorf("nil manifest")
	}
	if opt.Exe == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("定位 kaulac: %w", err)
		}
		opt.Exe = exe
	}
	if opt.Root == "" {
		opt.Root = BuildDir()
	}
	if opt.Stamp == "" {
		opt.Stamp = CompilerStamp(opt.Exe)
	}

	key, err := packKey(m, opt.Stamp, opt.CC)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(opt.Root, m.Name+"-"+key[:12])
	// 产物名由入口文件名决定（kaulac 以 <entry 基名> 命名输出），
	// 不能用游戏名——2048 这类包名与入口文件名未必一致。
	entryBase := strings.TrimSuffix(filepath.Base(m.EntryPath()), filepath.Ext(m.EntryPath()))
	bin := GameBinPath(dir, entryBase)
	logPath := filepath.Join(dir, "build.log")

	if !opt.NoCache {
		if st, err := os.Stat(bin); err == nil && !st.IsDir() && st.Size() > 0 {
			return &BuildResult{Bin: bin, Dir: dir, LogPath: logPath, Cached: true}, nil
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建游戏构建目录: %w", err)
	}

	args := []string{m.EntryPath(), "--output-dir", dir, "--opt", "O1"}
	if opt.CC != "" {
		args = append(args, "--cc", opt.CC)
	}
	args = append(args, opt.Extra...)

	cmd := exec.Command(opt.Exe, args...)
	cmd.Dir = dir
	cmd.Env = append(cleanArcadeEnv(os.Environ()),
		EnvInner+"=1", // 防止递归监督
		"NO_COLOR=1",  // 构建日志不落 ANSI
		"KAULA_ARCADE_BUILD=1",
	)
	out, runErr := cmd.CombinedOutput()
	if werr := os.WriteFile(logPath, out, 0o644); werr != nil {
		// 日志写失败不掩盖真正的编译失败
		if runErr == nil {
			return nil, fmt.Errorf("写入构建日志 %s: %w", logPath, werr)
		}
	}
	if runErr != nil {
		return nil, fmt.Errorf("游戏 %s 编译失败: %v\n%s", m.Name, runErr, tailLines(string(out), 24))
	}
	st, err := os.Stat(bin)
	if err != nil || st.IsDir() || st.Size() == 0 {
		return nil, fmt.Errorf("游戏 %s 编译产物缺失: %s", m.Name, bin)
	}
	return &BuildResult{Bin: bin, Dir: dir, LogPath: logPath, Output: string(out)}, nil
}

// packKey 计算游戏包内容 + 编译器标识的缓存键。
func packKey(m *Manifest, stamp, cc string) (string, error) {
	h := sha256.New()
	_, _ = io.WriteString(h, "kaula-arcade-v1\n")
	_, _ = io.WriteString(h, stamp+"\n")
	_, _ = io.WriteString(h, "cc="+cc+"\n")
	var files []string
	err := filepath.WalkDir(m.Dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != m.Dir && skipScanDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		switch ext {
		case ".kl", ".json":
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("扫描游戏包: %w", err)
	}
	sort.Strings(files)
	for _, f := range files {
		rel, _ := filepath.Rel(m.Dir, f)
		data, rerr := os.ReadFile(f)
		if rerr != nil {
			return "", fmt.Errorf("读取 %s: %w", rel, rerr)
		}
		_, _ = io.WriteString(h, rel+"\x00")
		h.Write(data)
		_, _ = io.WriteString(h, "\x00")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// tailLines 返回文本末尾 n 行，用于错误摘要。
func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
