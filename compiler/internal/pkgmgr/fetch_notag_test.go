package pkgmgr

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// makeNoTagRepo 在 root/<name>.git 创建一个无版本 tag 的本地 git 仓库。
// manifest 为 kaula.json 内容；传空字符串表示不写该文件。
func makeNoTagRepo(t *testing.T, root, name, manifest string) string {
	t.Helper()
	dir := filepath.Join(root, name+".git")
	mustRun(t, "git", "init", "-q", dir)
	mustRun(t, "git", "-C", dir, "config", "user.email", "t@t.com")
	mustRun(t, "git", "-C", dir, "config", "user.name", "t")
	if manifest != "" {
		if err := os.WriteFile(filepath.Join(dir, "kaula.json"), []byte(manifest), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, name+".kl"), []byte("pub fn foo() {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "git", "-C", dir, "add", ".")
	mustRun(t, "git", "-C", dir, "commit", "-qm", "init")
	return dir
}

// setTempHome 把 HOME 指向临时目录，隔离全局包缓存，避免污染用户环境。
func setTempHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	old := os.Getenv("HOME")
	if err := os.Setenv("HOME", home); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Setenv("HOME", old) })
	return home
}

// TestFetch_NoTag_FallsBackToDefaultBranch 验证无版本 tag 的新库可按裸名拉取，
// 版本号取 kaula.json 的 version，且第二次调用命中缓存（数据收敛、不重复联网）。
func TestFetch_NoTag_FallsBackToDefaultBranch(t *testing.T) {
	root := t.TempDir()
	makeNoTagRepo(t, root, "jwt", `{"name":"jwt","version":"1.0.0"}`)
	setTempHome(t)

	fr, err := Fetch(root, "jwt", "*")
	if err != nil {
		t.Fatalf("Fetch(no tag): %v", err)
	}
	if fr.Source != "fetched" || fr.Version != "1.0.0" || fr.Tag != "" {
		t.Fatalf("Fetch(no tag) = %+v, want fetched/1.0.0/empty tag", fr)
	}
	if _, err := os.Stat(filepath.Join(fr.Dir, "kaula.json")); err != nil {
		t.Fatalf("kaula.json missing after fallback: %v", err)
	}
	cacheRoot, err := CacheRoot()
	if err != nil {
		t.Fatal(err)
	}
	locked, err := LoadResolved(cacheRoot, "jwt")
	if err != nil || locked == nil || locked.Version != "1.0.0" {
		t.Fatalf("resolved lock = %+v, err = %v", locked, err)
	}

	fr2, err := Fetch(root, "jwt", "*")
	if err != nil {
		t.Fatalf("Fetch(cached): %v", err)
	}
	if fr2.Source != "cache" || fr2.Version != "1.0.0" {
		t.Fatalf("Fetch(cached) = %+v, want cache/1.0.0", fr2)
	}
}

// TestFetch_NoTag_Constraint 验证无 tag 回退仍尊重 semver 约束：
// 匹配的约束通过，不匹配的约束明确报错（不静默接受任意版本）。
func TestFetch_NoTag_Constraint(t *testing.T) {
	root := t.TempDir()
	makeNoTagRepo(t, root, "jwt", `{"name":"jwt","version":"1.0.0"}`)
	home := setTempHome(t)

	fr, err := Fetch(root, "jwt", "^1.0")
	if err != nil || fr.Version != "1.0.0" {
		t.Fatalf("Fetch(^1.0) = %+v, err = %v", fr, err)
	}

	// 清掉缓存与锁，强制走联网回退路径验证约束拒绝。
	cacheRoot, _ := CacheRoot()
	_ = os.RemoveAll(filepath.Join(cacheRoot, "jwt"))
	_, err = Fetch(root, "jwt", "2.0.0")
	if err == nil || !strings.Contains(err.Error(), "does not satisfy constraint") {
		t.Fatalf("Fetch(2.0.0) error = %v, want constraint mismatch", err)
	}
	// 失败后不得留下半成品缓存。
	if _, statErr := os.Stat(filepath.Join(cacheRoot, "jwt", ".git")); statErr == nil {
		t.Fatalf("failed fetch left a cloned cache behind in %s", home)
	}
}

// TestFetch_NoTag_NoManifest 验证无 kaula.json 时版本号以 0.0.0+<shortcommit> 兜底。
func TestFetch_NoTag_NoManifest(t *testing.T) {
	root := t.TempDir()
	makeNoTagRepo(t, root, "bare", "")
	setTempHome(t)

	fr, err := Fetch(root, "bare", "*")
	if err != nil {
		t.Fatalf("Fetch(no manifest): %v", err)
	}
	if !strings.HasPrefix(fr.Version, "0.0.0+") {
		t.Fatalf("version = %q, want 0.0.0+<commit>", fr.Version)
	}
}

// TestFetch_WithTag_Unchanged 验证有版本 tag 的仓库仍走原 semver 路径（零回归）。
func TestFetch_WithTag_Unchanged(t *testing.T) {
	root := t.TempDir()
	dir := makeNoTagRepo(t, root, "tagged", `{"name":"tagged","version":"9.9.9"}`)
	mustRun(t, "git", "-C", dir, "tag", "v1.5.0")
	setTempHome(t)

	fr, err := Fetch(root, "tagged", "*")
	if err != nil {
		t.Fatalf("Fetch(with tag): %v", err)
	}
	if fr.Tag != "v1.5.0" || fr.Version != "1.5.0" {
		t.Fatalf("Fetch(with tag) = %+v, want tag v1.5.0 / version 1.5.0", fr)
	}
}

// TestFetch_NoTag_ConcurrentConverges 对 16 个无 tag 包并发拉取，
// 验证结果全部收敛到同一版本、无交叉污染（压测/数据收敛）。
func TestFetch_NoTag_ConcurrentConverges(t *testing.T) {
	const n = 16
	root := t.TempDir()
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("pkg%02d", i)
		makeNoTagRepo(t, root, name, fmt.Sprintf(`{"name":%q,"version":"1.2.3"}`, name))
	}
	setTempHome(t)

	results := make([]*FetchResult, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := fmt.Sprintf("pkg%02d", i)
			results[i], errs[i] = Fetch(root, name, "*")
		}(i)
	}
	wg.Wait()

	for i := 0; i < n; i++ {
		name := fmt.Sprintf("pkg%02d", i)
		if errs[i] != nil {
			t.Fatalf("Fetch(%s): %v", name, errs[i])
		}
		if results[i] == nil || results[i].Version != "1.2.3" || filepath.Base(results[i].Dir) != name {
			t.Fatalf("Fetch(%s) = %+v, want version 1.2.3 in own dir", name, results[i])
		}
		if _, err := os.Stat(filepath.Join(results[i].Dir, name+".kl")); err != nil {
			t.Fatalf("Fetch(%s) lost its source file: %v", name, err)
		}
	}
}
