package pkgmgr

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"kaula/internal/config"
)

// ResolveResult 单个依赖的解析结果
type ResolveResult struct {
	Name      string
	Version   string
	Dir       string     // 缓存中的包目录（含 src/<version> 子结构，供 pkglib 加载）
	FromLock  bool       // 是否直接命中项目锁（未联网）
	FromPatch bool       // 是否来自本地路径覆盖（patches）
	Source    LockSource // 解析来源
}

// pkgFetchConcurrency 多依赖并发拉取的 worker 并发度。
func pkgFetchConcurrency() int {
	if v := os.Getenv("KAULAC_FETCH_CONCURRENCY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 32 {
			return n
		}
	}
	return 8
}

// fetchResult 单依赖拉取的结果槽。
type fetchResult struct {
	name string
	fr   *FetchResult
	err  error
}

// fetchAllConcurrent 用 worker 池并发执行 fetchFn，返回与 names 同序的结果槽。
// 并发度受 pkgFetchConcurrency 限制；不提前取消（保证已开始的任务收敛），
// 但第一个错误会在全部任务完成后统一返回。
func fetchAllConcurrent(names []string, fetchFn func(name string) (*FetchResult, error)) []fetchResult {
	slots := make([]fetchResult, len(names))
	if len(names) == 0 {
		return slots
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, pkgFetchConcurrency())
	for i, name := range names {
		slots[i].name = name
		wg.Add(1)
		go func(idx int, name string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			fr, err := fetchFn(name)
			slots[idx].fr = fr
			slots[idx].err = err
		}(i, name)
	}
	wg.Wait()
	return slots
}

// firstError 返回结果槽中第一个非 nil 错误。
func firstError(slots []fetchResult) error {
	for _, s := range slots {
		if s.err != nil {
			return s.err
		}
	}
	return nil
}

// PatchConfig 本地路径覆盖配置（与 config.PatchConfig 对应）
type PatchConfig struct {
	Path string
}

// ResolveDependencies 解析全部依赖声明：
//  1. 项目锁 (kaula.lock) 中已锁定且缓存可用的包直接复用（不联网）
//  2. 其余包经 Fetch 联网解析（ls-remote -> semver 匹配 -> 浅克隆 -> 更新锁）
//
// patches 参数为本地路径覆盖（键：包名，值：本地目录路径）。
// offline 为 true 时禁止联网，缓存未命中则报错。
//
// 返回解析结果列表（按键排序）与更新后的项目锁。
// projectDir 用于读写项目 kaula.lock；锁文件不存在则新建。
func ResolveDependencies(registry string, deps map[string]config.Dependency, patches map[string]PatchConfig, offline bool, projectDir string) ([]ResolveResult, *ProjectLock, error) {
	results := []ResolveResult{}
	lock, err := LoadProjectLock(projectDir)
	if err != nil {
		return nil, nil, fmt.Errorf("load kaula.lock: %w", err)
	}
	if len(deps) == 0 {
		return results, lock, nil
	}

	// 按键排序保证确定性
	names := make([]string, 0, len(deps))
	for n := range deps {
		names = append(names, n)
	}
	sort.Strings(names)

	for _, name := range names {
		dep := deps[name]

		// 0. 本地路径覆盖（patches）：优先级最高
		if patch, ok := patches[name]; ok {
			if _, err := os.Stat(patch.Path); err == nil {
				// 验证本地路径是有效的包目录
				results = append(results, ResolveResult{
					Name:      name,
					Version:   "local",
					Dir:       patch.Path,
					FromPatch: true,
					Source:    LockSourceLocal,
				})
				// 更新锁记录为 local
				lock.SetPackage(name, "local:"+patch.Path, LockSourceLocal, "")
				continue
			}
			// 本地路径不存在，报错
			return nil, nil, fmt.Errorf("dependency %s: patch path %q does not exist", name, patch.Path)
		}

		// 1. 项目锁命中且缓存可用 -> 直接复用
		if ver := lock.GetVersion(name); ver != "" {
			// 检查是否是 local: 前缀的锁条目
			if len(ver) > 6 && ver[:6] == "local:" {
				localPath := ver[6:]
				if _, err := os.Stat(localPath); err == nil {
					results = append(results, ResolveResult{Name: name, Version: "local", Dir: localPath, FromLock: true, FromPatch: true, Source: LockSourceLocal})
					continue
				}
				// 本地路径不存在，删除锁条目
				delete(lock.Packages, name)
				delete(lock.Entries, name)
			} else {
				root, err := CacheRoot()
				if err == nil {
					d := pkgDir(root, name)
					if _, statErr := os.Stat(filepath.Join(d, ".git")); statErr == nil {
						results = append(results, ResolveResult{Name: name, Version: ver, Dir: d, FromLock: true, Source: LockSourceLock})
						continue
					}
				}
				// 缓存不可用（被清空）: 删除锁条目，走联网解析
				delete(lock.Packages, name)
				delete(lock.Entries, name)
			}
		}

		// 2. 联网解析
		if offline {
			return nil, nil, fmt.Errorf("dependency %s: not in lock/cache and --offline is set", name)
		}

		var fr *FetchResult
		var err error

		// 根据依赖类型选择不同的获取方式
		if dep.IsGitDependency() {
			// git 依赖：从指定仓库获取
			fr, err = FetchGitDependency(name, dep)
		} else {
			// 版本依赖：从注册表获取
			constraint := dep.GetVersion()
			fr, err = Fetch(registry, name, constraint)
		}

		if err != nil {
			return nil, nil, fmt.Errorf("resolve dependency %s: %w", name, err)
		}
		lock.SetPackage(name, fr.Version, LockSourceFetch, registry)
		results = append(results, ResolveResult{
			Name:    fr.Name,
			Version: fr.Version,
			Dir:     fr.Dir,
			Source:  LockSourceFetch,
		})
	}
	return results, lock, nil
}

// FetchDependencies 强制联网解析所有依赖（忽略锁缓存）。
// 用于 `kaulac pkg fetch` 命令：显式联网拉取最新版本。
// 多依赖并发拉取（worker 池，默认 8 并发），输出按键排序保持确定性。
func FetchDependencies(registry string, deps map[string]config.Dependency, projectDir string) ([]ResolveResult, *ProjectLock, error) {
	results := []ResolveResult{}
	lock, err := LoadProjectLock(projectDir)
	if err != nil {
		return nil, nil, fmt.Errorf("load kaula.lock: %w", err)
	}
	if len(deps) == 0 {
		return results, lock, nil
	}

	names := make([]string, 0, len(deps))
	for n := range deps {
		names = append(names, n)
	}
	sort.Strings(names)

	// 多依赖并发拉取：worker 池 + 有序结果槽
	slots := fetchAllConcurrent(names, func(name string) (*FetchResult, error) {
		dep := deps[name]
		if dep.IsGitDependency() {
			return FetchGitDependency(name, dep)
		}
		return Fetch(registry, name, dep.GetVersion())
	})
	if err := firstError(slots); err != nil {
		return nil, nil, err
	}

	for i, name := range names {
		fr := slots[i].fr
		if fr == nil {
			return nil, nil, fmt.Errorf("fetch dependency %s: no result recorded", name)
		}
		r := ResolveResult{
			Name:    fr.Name,
			Version: fr.Version,
			Dir:     fr.Dir,
			Source:  LockSourceFetch,
		}
		results = append(results, r)
		lock.SetPackage(name, r.Version, LockSourceFetch, registry)
		src := "fetched"
		fmt.Printf("[pkg] %s %s (%s)\n", r.Name, r.Version, src)
	}
	return results, lock, nil
}

// UpdateDependencies 联网更新依赖到满足约束的最新版本。
// 与 FetchDependencies 的区别：Update 会删除旧版本缓存，强制拉取最新匹配版本。
// 多依赖并发拉取（worker 池），输出按键排序保持确定性。
func UpdateDependencies(registry string, deps map[string]config.Dependency, projectDir string) ([]ResolveResult, *ProjectLock, error) {
	results := []ResolveResult{}
	lock, err := LoadProjectLock(projectDir)
	if err != nil {
		return nil, nil, fmt.Errorf("load kaula.lock: %w", err)
	}
	if len(deps) == 0 {
		return results, lock, nil
	}

	root, cacheErr := CacheRoot()
	if cacheErr != nil {
		return nil, nil, fmt.Errorf("resolve cache root: %w", cacheErr)
	}

	names := make([]string, 0, len(deps))
	for n := range deps {
		names = append(names, n)
	}
	sort.Strings(names)

	// 先清空旧缓存（不并发：目录删除与克隆互斥）
	for _, name := range names {
		dst := pkgDir(root, name)
		if locked, _ := LoadResolved(root, name); locked != nil {
			_ = os.Remove(lockFile(root, name))
			_ = os.RemoveAll(dst)
		}
	}

	// 多依赖并发拉取：worker 池 + 有序结果槽
	slots := fetchAllConcurrent(names, func(name string) (*FetchResult, error) {
		dep := deps[name]
		if dep.IsGitDependency() {
			return FetchGitDependency(name, dep)
		}
		return Fetch(registry, name, dep.GetVersion())
	})

	for i, name := range names {
		fr := slots[i].fr
		err := slots[i].err
		if err != nil {
			return nil, nil, fmt.Errorf("update dependency %s: %w", name, err)
		}
		if fr == nil {
			return nil, nil, fmt.Errorf("update dependency %s: no result", name)
		}

		oldVer := lock.GetVersion(name)
		source := LockSourceUpdate
		if oldVer == fr.Version {
			source = LockSourceFetch // 版本没变，不算真正更新
		}
		lock.SetPackage(name, fr.Version, source, registry)

		if oldVer != "" && oldVer != fr.Version {
			fmt.Printf("[pkg] %s: %s -> %s (updated)\n", name, oldVer, fr.Version)
		} else if oldVer == "" {
			fmt.Printf("[pkg] %s %s (new)\n", fr.Name, fr.Version)
		} else {
			fmt.Printf("[pkg] %s %s (up to date)\n", fr.Name, fr.Version)
		}

		results = append(results, ResolveResult{
			Name:    fr.Name,
			Version: fr.Version,
			Dir:     fr.Dir,
			Source:  source,
		})
	}
	return results, lock, nil
}

// readDependsOn 从包的 pkglib 配置 (<name>.json) 中提取 depends_on 列表。
// 也尝试读取 kaula.json 的 dependencies 字段（用于纯 Kaula 包）。
// 返回的条目中，纯名字的条目 Name 即为包名；带 Git URL 的条目会包含完整信息。
func readDependsOn(dir, name string) []config.DependsOnEntry {
	var deps []config.DependsOnEntry

	// 1. 读 <name>.json 的 depends_on 字段（支持字符串和对象两种格式）
	cfgFile := filepath.Join(dir, name+".json")
	if data, err := os.ReadFile(cfgFile); err == nil {
		var raw struct {
			DependsOn []config.DependsOnEntry `json:"depends_on"`
		}
		if err := json.Unmarshal(data, &raw); err == nil && len(raw.DependsOn) > 0 {
			deps = append(deps, raw.DependsOn...)
		}
	}

	// 2. 读 kaula.json 的 dependencies（纯 Kaula 包）
	kaulaFile := filepath.Join(dir, "kaula.json")
	if data, err := os.ReadFile(kaulaFile); err == nil {
		var raw struct {
			Dependencies map[string]config.Dependency `json:"dependencies"`
		}
		if err := json.Unmarshal(data, &raw); err == nil && len(raw.Dependencies) > 0 {
			for depName, dep := range raw.Dependencies {
				// 避免重复添加（已在 depends_on 中）
				found := false
				for _, d := range deps {
					if d.Name == depName {
						found = true
						break
					}
				}
				if !found {
					entry := config.DependsOnEntry{Name: depName}
					if dep.IsGitDependency() {
						entry.Git = dep.Git
						entry.Tag = dep.Tag
						entry.Branch = dep.Branch
						entry.Commit = dep.Commit
					}
					deps = append(deps, entry)
				}
			}
		}
	}

	return deps
}

// CircularDependencyError 表示传递依赖图中存在循环依赖。
//
// 循环依赖属于正确性错误：它让依赖闭包无法确定一个有限的解析顺序，
// 必须作为错误上报给调用方，绝不能被"访问过即跳过"的去重逻辑静默吞掉。
type CircularDependencyError struct {
	Path string // 完整环路径，形如 "A -> B -> C -> A"
}

func (e *CircularDependencyError) Error() string {
	return "circular dependency: " + e.Path
}

// IsCircularDependencyError 判断 err 本身或其包裹链中是否含循环依赖错误。
func IsCircularDependencyError(err error) bool {
	var cyc *CircularDependencyError
	return errors.As(err, &cyc)
}

// buildDependencyGraph 根据已解析的包列表构造依赖邻接表。
//
// 键为包名，值为该包直接依赖的包名列表。读取的是各包本地缓存目录中的
// 配置（<name>.json 的 depends_on 或 kaula.json 的 dependencies），
// 因此不触发任何联网行为，可独立测试。
func buildDependencyGraph(pkgs []ResolveResult) map[string][]string {
	graph := make(map[string][]string, len(pkgs))
	for _, r := range pkgs {
		for _, entry := range readDependsOn(r.Dir, r.Name) {
			graph[r.Name] = append(graph[r.Name], entry.Name)
		}
	}
	return graph
}

// detectCycles 对依赖邻接表做 DFS 三色标记，检测循环依赖。
//
// 三色语义：
//   - 白（0）：未访问
//   - 灰（1）：在当前 DFS 路径上（仍在遍历其依赖）
//   - 黑（2）：已完全闭合（其所有依赖均已检查完毕且无环）
//
// DFS 中若遇到灰色节点，说明撞上了当前路径上的祖先节点，即构成环；
// 此时截取从该祖先回到自身的完整路径，返回 *CircularDependencyError。
// 节点与邻居均按名字排序，保证报错路径确定、可复现。
func detectCycles(graph map[string][]string) error {
	const (
		white = 0
		gray  = 1
		black = 2
	)
	color := make(map[string]uint8, len(graph))
	var path []string

	var visit func(name string) error
	visit = func(name string) error {
		switch color[name] {
		case gray:
			// 命中当前 DFS 路径上的祖先：截取环并闭合为 A -> ... -> A。
			start := 0
			for i, n := range path {
				if n == name {
					start = i
					break
				}
			}
			cycle := make([]string, 0, len(path)-start+1)
			cycle = append(cycle, path[start:]...)
			cycle = append(cycle, name)
			return &CircularDependencyError{Path: strings.Join(cycle, " -> ")}
		case black:
			return nil
		}

		color[name] = gray
		path = append(path, name)

		// 复制后排序：既不改动调用方持有的切片，也保证遍历顺序确定。
		neighbors := append([]string(nil), graph[name]...)
		sort.Strings(neighbors)
		for _, dep := range neighbors {
			if err := visit(dep); err != nil {
				return err
			}
		}

		path = path[:len(path)-1]
		color[name] = black
		return nil
	}

	names := make([]string, 0, len(graph))
	for name := range graph {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := visit(name); err != nil {
			return err
		}
	}
	return nil
}

// ResolveTransitiveClosure 对已解析的直接依赖做传递闭包遍历。
// 读取每个包的 depends_on 声明，自动拉取传递依赖到缓存，
// 并递归处理新引入的包。
//
// 返回新增的解析结果（不含原有的 direct 结果）。
// registry: 注册源 URL（同 ResolveDependencies）。
// direct: 已有的直接依赖解析结果。
func ResolveTransitiveClosure(registry string, direct []ResolveResult) ([]ResolveResult, error) {
	// 已解析集合（按名称去重）
	resolved := make(map[string]bool)
	queue := make([]ResolveResult, 0)
	var allNew []ResolveResult

	// 初始化队列
	for _, r := range direct {
		if !resolved[r.Name] {
			resolved[r.Name] = true
			queue = append(queue, r)
		}
	}

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		subs := readDependsOn(current.Dir, current.Name)
		for _, entry := range subs {
			if resolved[entry.Name] {
				continue
			}
			resolved[entry.Name] = true

			// 先检查缓存是否已有
			root, rootErr := CacheRoot()
			if rootErr != nil {
				return nil, rootErr
			}
			dst := pkgDir(root, entry.Name)
			if locked, lErr := LoadResolved(root, entry.Name); lErr == nil && locked != nil {
				if _, statErr := os.Stat(filepath.Join(dst, ".git")); statErr == nil {
					allNew = append(allNew, ResolveResult{
						Name:    entry.Name,
						Version: locked.Version,
						Dir:     dst,
						Source:  LockSourceLock,
					})
					queue = append(queue, ResolveResult{
						Name: entry.Name, Dir: dst, Version: locked.Version,
					})
					continue
				}
			}

			// 联网拉取：优先使用自定义 Git URL，否则从注册源拉取
			var fr *FetchResult
			var fErr error
			if entry.IsGit() {
				// 从指定的 Git 仓库拉取
				dep := config.Dependency{
					Git:    entry.Git,
					Tag:    entry.Tag,
					Branch: entry.Branch,
					Commit: entry.Commit,
				}
				fmt.Printf("[pkg] transitive: %s <- %s (git: %s)\n", entry.Name, current.Name, entry.Git)
				fr, fErr = FetchGitDependency(entry.Name, dep)
			} else {
				// 从注册源拉取（"*" 表示接受任意版本）
				fmt.Printf("[pkg] transitive: %s <- %s\n", entry.Name, current.Name)
				fr, fErr = Fetch(registry, entry.Name, "*")
			}
			if fErr != nil {
				return nil, fmt.Errorf("transitive dependency %s (required by %s): %w", entry.Name, current.Name, fErr)
			}

			newResult := ResolveResult{
				Name:    fr.Name,
				Version: fr.Version,
				Dir:     fr.Dir,
				Source:  LockSourceFetch,
			}
			allNew = append(allNew, newResult)
			queue = append(queue, newResult)
		}
	}

	// 传递依赖拉取完成后，对完整依赖图统一做环检测。
	// 上面 BFS 中的 resolved 仅用于避免重复下载，不能用来判定环：
	// A -> B -> A 时 A 会因"已解析"被跳过，环就被静默吞掉了。
	// 这里基于所有已解析包（直接 + 传递）的本地配置重建依赖图，
	// 任何环都作为错误上报，由调用方决定终止构建。
	if err := detectCycles(buildDependencyGraph(append(
		append([]ResolveResult(nil), direct...), allNew...,
	))); err != nil {
		return nil, err
	}

	return allNew, nil
}
