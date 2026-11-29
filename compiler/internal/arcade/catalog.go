package arcade

import (
	"os"
	"strings"

	"kaula/internal/pkgmgr"
)

// CatalogEntry 是官方游戏目录中的一项。官方游戏独立建仓，按需下载：
// 仓库名固定为 kaula-game-<name>，目录内带 kaula-game.json 标识。
type CatalogEntry struct {
	Name        string
	Title       string
	Description string
}

// OfficialGames 是内置的官方游戏清单。新增官方游戏只需在对应组织下建
// kaula-game-<name> 仓库并在此登记；第三方游戏可直接用 URL 安装。
var OfficialGames = []CatalogEntry{
	{Name: "snake", Title: "贪吃蛇", Description: "经典贪吃蛇：吃果实变长，撞墙/撞自己结束"},
	{Name: "2048", Title: "2048", Description: "滑动合并数字方块，冲 2048"},
	{Name: "breakout", Title: "打砖块", Description: "挡板接球，清空砖墙"},
}

// DefaultRegistry 是官方游戏仓库的默认基地址。默认情况下与 pkglib 依赖
// 拉取共用同一套候选源（Gitee + GitHub 镜像），安装时并发测速选最快。
// 可用 KAULA_ARCADE_REGISTRY 覆盖为单一自定义源，例如：
//
//	KAULA_ARCADE_REGISTRY=https://github.com/kaula-universe
const DefaultRegistry = pkgmgr.DefaultRegistry

// Registry 返回当前生效的注册源基地址。
func Registry() string {
	if v := strings.TrimSpace(os.Getenv("KAULA_ARCADE_REGISTRY")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return DefaultRegistry
}

// RepoURLs 返回某官方游戏仓库的候选 URL。候选源与 pkglib 依赖拉取一致：
// 默认是 Gitee + GitHub 双镜像（安装时并发测速选最快），显式
// KAULA_ARCADE_REGISTRY 时只使用该源。
// 第二个返回值为 false 表示不是官方游戏。
func RepoURLs(name string) ([]string, bool) {
	name = strings.TrimPrefix(name, "kaula-game-")
	for _, g := range OfficialGames {
		if g.Name != name {
			continue
		}
		repo := "kaula-game-" + g.Name + ".git"
		regs := pkgmgr.RegistryCandidates(Registry())
		urls := make([]string, 0, len(regs))
		for _, reg := range regs {
			urls = append(urls, strings.TrimRight(reg, "/")+"/"+repo)
		}
		return urls, true
	}
	return nil, false
}

// LookupOfficial 返回官方目录项。
func LookupOfficial(name string) (CatalogEntry, bool) {
	name = strings.TrimPrefix(name, "kaula-game-")
	for _, g := range OfficialGames {
		if g.Name == name {
			return g, true
		}
	}
	return CatalogEntry{}, false
}
