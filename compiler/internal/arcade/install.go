package arcade

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"kaula/internal/pkgcmd"
	"kaula/internal/pkgmgr"
)

// Install 下载并校验一个游戏包。nameOrURL 可以是官方游戏名（snake/2048/
// breakout）或任意 Git/归档 URL。
//
// 多源安装复用 pkglib 的测速选源：并发 git ls-remote 测延迟，按最快优先
// 克隆；只有克隆真正失败时才按测速顺序降级到下一源（而不是固定顺序试错）。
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

	ordered, rankErr := rankInstallSources(urls)
	if rankErr != nil {
		return nil, fmt.Errorf("安装游戏 %s 失败: %w", nameOrURL, rankErr)
	}

	var lastErr error
	for _, url := range ordered {
		pkgName := ""
		if official {
			pkgName = "kaula-game-" + name
		}
		info, err := target.AddGitRepo(url, pkgName, ref)
		if err != nil {
			lastErr = err
			fmt.Printf("[arcade] 源 %s 克隆失败: %v\n", url, err)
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

// rankInstallSources 复用 pkglib 的 git 源测速（并发 git ls-remote）：
// 返回按延迟升序的可达源；全部不可达时返回聚合错误。
func rankInstallSources(urls []string) ([]string, error) {
	if len(urls) == 0 {
		return nil, fmt.Errorf("没有可用的下载地址")
	}
	if len(urls) == 1 {
		fmt.Printf("[arcade] 使用源: %s\n", urls[0])
		return urls, nil
	}
	ranks, rankErr := pkgmgr.RankGitSources(urls)
	fmt.Printf("[arcade] 测速选源（并发 git ls-remote）:\n")
	reachable := make([]string, 0, len(ranks))
	for _, r := range ranks {
		if r.Err != nil {
			fmt.Printf("  ✗ %s  %v\n", r.URL, r.Err)
			continue
		}
		fmt.Printf("  ✓ %s  %s\n", r.URL, r.Latency.Round(time.Millisecond))
		reachable = append(reachable, r.URL)
	}
	if len(reachable) == 0 {
		return nil, fmt.Errorf("所有游戏源均不可达: %w", rankErr)
	}
	fmt.Printf("[arcade] 选择最快源: %s\n", reachable[0])
	return reachable, nil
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
