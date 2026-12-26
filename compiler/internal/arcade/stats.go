package arcade

import (
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// GameStats 是游戏退出前写入 KAULA_ARCADE_STATS 的键值对。
// 约定键：score / best / level / status；其余键原样保留并在 info 中展示。
type GameStats struct {
	Values map[string]string
	Order  []string
}

// ParseStats 解析 "key=value" 行格式。空行与 # 注释会被忽略。
func ParseStats(data string) GameStats {
	st := GameStats{Values: map[string]string{}}
	for _, line := range strings.Split(data, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.IndexByte(line, '=')
		if i <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:i])
		v := strings.TrimSpace(line[i+1:])
		if k == "" {
			continue
		}
		if _, ok := st.Values[k]; !ok {
			st.Order = append(st.Order, k)
		}
		st.Values[k] = v
	}
	sort.Strings(st.Order)
	return st
}

// Get 读取一个键，缺失返回空串。
func (s GameStats) Get(key string) string { return s.Values[key] }

// Int 读取一个整数键，失败返回 def。
func (s GameStats) Int(key string, def int64) int64 {
	if v, ok := s.Values[key]; ok {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

// LoadStats 读取 stats 文件；不存在或为空时返回空统计。
func LoadStats(path string) GameStats {
	if path == "" {
		return GameStats{Values: map[string]string{}}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return GameStats{Values: map[string]string{}}
	}
	return ParseStats(string(data))
}

// SaveInfo 描述游戏进度文件的状态。
type SaveInfo struct {
	Path    string
	Size    int64
	ModTime time.Time
	Exists  bool
}

// StatSave 返回进度文件信息。
func StatSave(path string) SaveInfo {
	info := SaveInfo{Path: path}
	st, err := os.Stat(path)
	if err != nil {
		return info
	}
	info.Exists = true
	info.Size = st.Size()
	info.ModTime = st.ModTime()
	return info
}

// SummaryLine 生成一行人类可读的统计摘要（只展示约定键 + 自定义键）。
func (s GameStats) SummaryLine() string {
	if len(s.Values) == 0 {
		return ""
	}
	var parts []string
	for _, k := range []string{"score", "best", "level", "status"} {
		if v, ok := s.Values[k]; ok {
			parts = append(parts, k+"="+v)
		}
	}
	for _, k := range s.Order {
		switch k {
		case "score", "best", "level", "status":
			continue
		}
		parts = append(parts, k+"="+s.Values[k])
	}
	return strings.Join(parts, " ")
}
