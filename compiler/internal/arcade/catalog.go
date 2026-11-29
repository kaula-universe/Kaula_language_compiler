package arcade

import (
	"os"
	"strings"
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

// DefaultRegistry 是官方游戏仓库的默认基地址（Gitee 优先，国内更快）。
// 可用 KAULA_ARCADE_REGISTRY 覆盖，例如指向 GitHub：
//
//	KAULA_ARCADE_REGISTRY=https://github.com/kaula-universe
const DefaultRegistry = "https://gitee.com/kaula-universe"

// FallbackRegistry 是主注册源不可用时的回退基地址。
const FallbackRegistry = "https://github.com/kaula-universe"

// Registry 返回当前生效的注册源基地址。
func Registry() string {
	if v := strings.TrimSpace(os.Getenv("KAULA_ARCADE_REGISTRY")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return DefaultRegistry
}

// RepoURLs 返回某官方游戏仓库的候选 URL（主源在前，回退源在后）。
// 第二个返回值为 false 表示不是官方游戏。
func RepoURLs(name string) ([]string, bool) {
	name = strings.TrimPrefix(name, "kaula-game-")
	for _, g := range OfficialGames {
		if g.Name != name {
			continue
		}
		repo := "kaula-game-" + g.Name + ".git"
		primary := Registry() + "/" + repo
		var urls []string
		urls = append(urls, primary)
		fallback := FallbackRegistry + "/" + repo
		if fallback != primary {
			urls = append(urls, fallback)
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
