// Package arcade 实现「长编译小游戏」：编译超过阈值后，用户可以在编译继续
// 进行的同时玩一局纯 Kaula 编写的终端 TUI 小游戏。
//
// 设计要点（与编译器主流程解耦）：
//   - 游戏以独立 Kaula 包的形式分发，复用 pkglib 包管理下载；包目录必须带
//     kaula-game.json 专属标识（kind = "kaula-game"）才会被识别。
//   - 编译日志由监督器异步落盘；游戏运行时日志不再刷屏，编译结束后回放。
//   - 游戏进度由游戏自身在退出前写入 KAULA_ARCADE_SAVE 指定的文件；
//     监督器只负责触发停止信号（KAULA_ARCADE_STOP）并汇报结果。
package arcade

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"kaula/internal/version"
)

// MarkerFile 是游戏包目录的专属标识文件。只有同时满足「文件名正确」且
// 文件内 kind == "kaula-game" 的目录才会被当作游戏包，避免把普通库误判成游戏。
const MarkerFile = "kaula-game.json"

// MarkerKind 是标识文件的类型判别值。
const MarkerKind = "kaula-game"

// ManifestSchema 是当前支持的标识文件版本。
const ManifestSchema = 1

// Manifest 描述一个游戏包（kaula-game.json）。
type Manifest struct {
	Kind        string `json:"kind"`         // 必须为 "kaula-game"
	Schema      int    `json:"schema"`       // 标识文件版本，当前为 1
	Name        string `json:"name"`         // 包名（小写字母/数字/_/-）
	Title       string `json:"title"`        // 展示名（可中文）
	Version     string `json:"version"`      // 游戏版本（semver）
	Entry       string `json:"entry"`        // 入口 .kl（相对包目录）
	Engine      string `json:"engine"`       // 运行时引擎，当前仅 "kaula"
	Author      string `json:"author"`       // 作者（可选）
	Description string `json:"description"`  // 一句话简介（可选）
	Controls    string `json:"controls"`     // 操作说明（可选）
	MinCompiler string `json:"min_compiler"` // 最低编译器版本（可选，semver）

	// Dir 是包目录绝对路径（不写入 JSON）。
	Dir string `json:"-"`
}

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// LoadManifest 读取并校验 <dir>/kaula-game.json。
func LoadManifest(dir string) (*Manifest, error) {
	path := filepath.Join(dir, MarkerFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", MarkerFile, err)
	}
	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(data))
	// 不拒绝未知字段：后续 schema 增字段时旧编译器仍应能识别并提示升级。
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("解析 %s: %w", MarkerFile, err)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	m.Dir = abs
	if err := m.validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

func (m *Manifest) validate() error {
	if m.Kind != MarkerKind {
		return fmt.Errorf("%s: kind 必须是 %q，实际 %q", MarkerFile, MarkerKind, m.Kind)
	}
	if m.Schema != ManifestSchema {
		return fmt.Errorf("%s: 不支持的 schema %d（当前支持 %d）", MarkerFile, m.Schema, ManifestSchema)
	}
	if !namePattern.MatchString(m.Name) {
		return fmt.Errorf("%s: 非法游戏名 %q（只允许小写字母/数字/_/-，最长 64）", MarkerFile, m.Name)
	}
	if m.Engine == "" {
		m.Engine = "kaula"
	}
	if m.Engine != "kaula" {
		return fmt.Errorf("%s: 不支持的 engine %q（当前仅 kaula）", MarkerFile, m.Engine)
	}
	if m.Title == "" {
		m.Title = m.Name
	}
	if m.Version == "" {
		m.Version = "0.0.0"
	}
	if m.Entry == "" {
		return fmt.Errorf("%s: 缺少 entry", MarkerFile)
	}
	if !strings.HasSuffix(strings.ToLower(m.Entry), ".kl") {
		return fmt.Errorf("%s: entry 必须是 .kl 文件: %q", MarkerFile, m.Entry)
	}
	clean := filepath.Clean(m.Entry)
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%s: entry 不能逃出包目录: %q", MarkerFile, m.Entry)
	}
	entry := filepath.Join(m.Dir, clean)
	info, err := os.Stat(entry)
	if err != nil {
		return fmt.Errorf("%s: entry 不存在: %v", MarkerFile, err)
	}
	if info.IsDir() {
		return fmt.Errorf("%s: entry 是目录: %q", MarkerFile, m.Entry)
	}
	if m.MinCompiler != "" {
		if cmp, ok := compareSemver(version.GetVersion(), m.MinCompiler); ok && cmp < 0 {
			return fmt.Errorf("需要 kaulac >= %s，当前 %s", m.MinCompiler, version.GetVersion())
		}
	}
	return nil
}

// EntryPath 返回入口文件的绝对路径。
func (m *Manifest) EntryPath() string {
	return filepath.Join(m.Dir, filepath.Clean(m.Entry))
}

// Scan 在若干 pkglib 根目录中递归发现游戏包（最多 3 层），按名字去重并排序。
// 非游戏目录、损坏的标识文件会被跳过；返回 error 仅用于报告「发现了但无法加载」
// 的包，调用方可以选择展示。
func Scan(roots []string) ([]*Manifest, []error) {
	var out []*Manifest
	var errs []error
	seen := map[string]bool{}
	for _, root := range roots {
		if root == "" {
			continue
		}
		if st, err := os.Stat(root); err != nil || !st.IsDir() {
			continue
		}
		_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if path != root && skipScanDir(d.Name()) {
					return filepath.SkipDir
				}
				if relDepth(root, path) > 3 {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Name() != MarkerFile {
				return nil
			}
			dir := filepath.Dir(path)
			m, lerr := LoadManifest(dir)
			if lerr != nil {
				errs = append(errs, fmt.Errorf("%s: %w", dir, lerr))
				return nil
			}
			if seen[m.Name] {
				return nil
			}
			seen[m.Name] = true
			out = append(out, m)
			return nil
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, errs
}

func skipScanDir(name string) bool {
	switch name {
	case ".git", ".kaula", "cache", "kbuild", "build", "node_modules", "target", "dist":
		return true
	}
	return strings.HasPrefix(name, ".")
}

func relDepth(root, path string) int {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." {
		return 0
	}
	return len(strings.Split(rel, string(filepath.Separator)))
}

// Find 在 roots 中查找指定名字的游戏；也接受 "kaula-game-" 前缀写法。
func Find(roots []string, name string) (*Manifest, error) {
	want := strings.TrimPrefix(name, "kaula-game-")
	games, _ := Scan(roots)
	for _, g := range games {
		if g.Name == want || g.Name == name {
			return g, nil
		}
	}
	return nil, fmt.Errorf("未安装游戏 %q（可用: kaulac arcade list / kaulac arcade install %s）", name, want)
}

// compareSemver 比较两个版本号，返回 -1/0/1。无法解析时 ok=false。
func compareSemver(a, b string) (int, bool) {
	pa, oka := parseSemver(a)
	pb, okb := parseSemver(b)
	if !oka || !okb {
		return 0, false
	}
	for i := 0; i < 3; i++ {
		if pa[i] < pb[i] {
			return -1, true
		}
		if pa[i] > pb[i] {
			return 1, true
		}
	}
	return 0, true
}

func parseSemver(s string) ([3]int, bool) {
	var out [3]int
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(s, "v"), "V"))
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}
