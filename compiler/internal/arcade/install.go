package arcade

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"kaula/internal/pkgcmd"
)

// Install 下载并校验一个游戏包。nameOrURL 可以是官方游戏名（snake/2048/
// breakout）或任意 Git/归档 URL。官方游戏按主注册源 → 回退源依次尝试。
func Install(nameOrURL, ref, pkglib string) (*Manifest, error) {
	target, err := pkgcmd.NewPkgTarget(pkglib)
	if err != nil {
		return nil, err
	}

	name := strings.TrimPrefix(strings.TrimSpace(nameOrURL), "kaula-game-")
	urls, official := RepoURLs(name)
	if !official {
		if !isURL(nameOrURL) {
			return nil, fmt.Errorf("未知游戏 %q。官方游戏: %s；也可直接传 Git/归档 URL", nameOrURL, officialNames())
		}
		urls = []string{nameOrURL}
	}

	var lastErr error
	for _, url := range urls {
		pkgName := ""
		if official {
			pkgName = "kaula-game-" + name
		}
		info, err := target.AddGitRepo(url, pkgName, ref)
		if err != nil {
			lastErr = err
			continue
		}
		m, merr := LoadManifest(info.Dir)
		if merr != nil {
			return nil, fmt.Errorf("%s 不是合法的 Kaula 游戏包（缺少/损坏 %s）: %w", url, MarkerFile, merr)
		}
		return m, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("没有可用的下载地址")
	}
	return nil, fmt.Errorf("安装游戏 %s 失败: %w", nameOrURL, lastErr)
}

func isURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") ||
		strings.HasPrefix(s, "git://") || strings.HasSuffix(s, ".git")
}

func officialNames() string {
	var names []string
	for _, g := range OfficialGames {
		names = append(names, g.Name)
	}
	return strings.Join(names, ", ")
}

// Uninstall 删除一个已安装的游戏包。只允许删除带合法标识、且位于 pkglib
// 根目录之下的目录，避免误删任意路径。
func Uninstall(name, pkglib string) (*Manifest, error) {
	roots := PkglibRoots(pkglib, "")
	m, err := Find(roots, name)
	if err != nil {
		return nil, err
	}
	if _, err := LoadManifest(m.Dir); err != nil {
		return nil, fmt.Errorf("拒绝删除非游戏目录 %s: %w", m.Dir, err)
	}
	inside := false
	for _, root := range roots {
		rel, rerr := filepath.Rel(root, m.Dir)
		if rerr == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			inside = true
			break
		}
	}
	if !inside {
		return nil, fmt.Errorf("拒绝删除 pkglib 之外的目录: %s", m.Dir)
	}
	if err := os.RemoveAll(m.Dir); err != nil {
		return nil, fmt.Errorf("删除 %s: %w", m.Dir, err)
	}
	return m, nil
}
