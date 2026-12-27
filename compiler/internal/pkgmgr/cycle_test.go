package pkgmgr

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kaula/internal/config"
)

// TestDetectCycles_NoCycle 无环图（含菱形共享依赖）不应误报。
// 共享依赖 B -> D、C -> D 中 D 被访问两次，但第二次是黑色，
// 不能当成环。
func TestDetectCycles_NoCycle(t *testing.T) {
	graph := map[string][]string{
		"app":     {"webview", "http"},
		"webview": {"core"},
		"http":    {"core"},
		"core":    nil,
		"isolated": {"webview"},
	}
	if err := detectCycles(graph); err != nil {
		t.Fatalf("acyclic graph reported cycle: %v", err)
	}
}

// TestDetectCycles_TwoNodeCycle 两个包互相依赖必须报完整路径。
func TestDetectCycles_TwoNodeCycle(t *testing.T) {
	err := detectCycles(map[string][]string{
		"A": {"B"},
		"B": {"A"},
	})
	if err == nil {
		t.Fatal("expected circular dependency error, got nil")
	}
	if !IsCircularDependencyError(err) {
		t.Fatalf("expected *CircularDependencyError, got %T: %v", err, err)
	}
	if got := err.Error(); !strings.Contains(got, "A -> B -> A") {
		t.Fatalf("cycle path missing or wrong: %v", got)
	}
}

// TestDetectCycles_SelfLoop 自环 A -> A 必须被识别。
func TestDetectCycles_SelfLoop(t *testing.T) {
	err := detectCycles(map[string][]string{
		"A": {"A", "B"},
		"B": nil,
	})
	if err == nil {
		t.Fatal("expected self-loop error, got nil")
	}
	if got := err.Error(); !strings.Contains(got, "A -> A") {
		t.Fatalf("self-loop path missing: %v", got)
	}
}

// TestDetectCycles_ThreeNodeCycle 三节点环路径必须首尾闭合。
func TestDetectCycles_ThreeNodeCycle(t *testing.T) {
	err := detectCycles(map[string][]string{
		"A": {"B"},
		"B": {"C"},
		"C": {"A"},
	})
	if err == nil {
		t.Fatal("expected cycle error, got nil")
	}
	if got := err.Error(); !strings.Contains(got, "A -> B -> C -> A") {
		t.Fatalf("cycle path wrong: %v", got)
	}
}

// TestDetectCycles_DisconnectedGraph 多个连通分量中只要有一个环就要报。
func TestDetectCycles_DisconnectedGraph(t *testing.T) {
	err := detectCycles(map[string][]string{
		"safe1": {"safe2"},
		"safe2": nil,
		"bad1":  {"bad2"},
		"bad2":  {"bad3"},
		"bad3":  {"bad1"},
	})
	if err == nil {
		t.Fatal("expected cycle error in disconnected component, got nil")
	}
	if got := err.Error(); !strings.Contains(got, "bad1 -> bad2 -> bad3 -> bad1") {
		t.Fatalf("cycle path wrong: %v", got)
	}
}

// TestDetectCycles_UnknownNode 依赖指向图中没有配置的包（未被解析）
// 不应误判为环；该节点按白色访问后立即闭合。
func TestDetectCycles_UnknownNode(t *testing.T) {
	err := detectCycles(map[string][]string{
		"A": {"not-fetched"},
	})
	if err != nil {
		t.Fatalf("unknown node must not be reported as cycle: %v", err)
	}
}

// TestDetectCycles_Deterministic 同一张图重复检测结果必须一致，
// 保证报错路径可复现、便于定位。
func TestDetectCycles_Deterministic(t *testing.T) {
	graph := map[string][]string{
		"z": {"a"},
		"a": {"m"},
		"m": {"z"},
	}
	first := detectCycles(graph)
	if first == nil {
		t.Fatal("expected cycle error")
	}
	for i := 0; i < 20; i++ {
		got := detectCycles(graph)
		if got == nil || got.Error() != first.Error() {
			t.Fatalf("run %d: nondeterministic result: %v vs %v", i, got, first)
		}
	}
}

// TestDetectCycles_LargeCycle 压力测试：一万个节点的环必须收敛并报错，
// 不能因递归过深或去重而漏报。
func TestDetectCycles_LargeCycle(t *testing.T) {
	const n = 10000
	graph := make(map[string][]string, n)
	for i := 0; i < n; i++ {
		graph[fmt.Sprintf("p%05d", i)] = []string{fmt.Sprintf("p%05d", (i+1)%n)}
	}
	err := detectCycles(graph)
	if err == nil {
		t.Fatal("expected cycle error in large ring, got nil")
	}
	if !IsCircularDependencyError(err) {
		t.Fatalf("expected *CircularDependencyError, got %T", err)
	}
	// 路径应覆盖全部节点并首尾闭合（n 条边 + 1 个闭合节点）。
	if got := len(strings.Split(err.Error()[len("circular dependency: "):], " -> ")); got != n+1 {
		t.Fatalf("cycle path length = %d, want %d", got, n+1)
	}
}

// TestDetectCycles_LargeDAG 压力测试：一万个节点的宽而深 DAG 不应误报，
// 且应正常收敛。
func TestDetectCycles_LargeDAG(t *testing.T) {
	const n = 10000
	graph := make(map[string][]string, n)
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("p%05d", i)
		var deps []string
		if i+1 < n {
			deps = append(deps, fmt.Sprintf("p%05d", i+1))
		}
		if i+2 < n {
			deps = append(deps, fmt.Sprintf("p%05d", i+2))
		}
		graph[name] = deps
	}
	if err := detectCycles(graph); err != nil {
		t.Fatalf("large DAG reported cycle: %v", err)
	}
}

// TestIsCircularDependencyError 错误类型识别须支持直接、包裹及负例。
func TestIsCircularDependencyError(t *testing.T) {
	cyc := &CircularDependencyError{Path: "A -> A"}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"direct", cyc, true},
		{"wrapped", fmt.Errorf("transitive deps: %w", cyc), true},
		{"unrelated", fmt.Errorf("network timeout"), false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := IsCircularDependencyError(c.err); got != c.want {
			t.Errorf("%s: IsCircularDependencyError = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestBuildDependencyGraph_AndDetectCycle 端到端（离线）验证：
// 从各包本地 kaula.json 构建依赖图，并检测出 A <-> B 环。
func TestBuildDependencyGraph_AndDetectCycle(t *testing.T) {
	dir := t.TempDir()
	pkgA := filepath.Join(dir, "A")
	pkgB := filepath.Join(dir, "B")
	for _, d := range []string{pkgA, pkgB} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	write := func(path, content string) {
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	// kaula.json 的 dependencies 支持纯字符串版本格式。
	write(filepath.Join(pkgA, "kaula.json"), `{"dependencies":{"B":"*"}}`)
	write(filepath.Join(pkgB, "kaula.json"), `{"dependencies":{"A":"*"}}`)

	graph := buildDependencyGraph([]ResolveResult{
		{Name: "A", Dir: pkgA},
		{Name: "B", Dir: pkgB},
	})
	if got := graph["A"]; len(got) != 1 || got[0] != "B" {
		t.Fatalf("graph[A] = %v, want [B]", got)
	}
	if got := graph["B"]; len(got) != 1 || got[0] != "A" {
		t.Fatalf("graph[B] = %v, want [A]", got)
	}
	if err := detectCycles(graph); err == nil {
		t.Fatal("expected cycle detected from local package configs")
	} else if !strings.Contains(err.Error(), "A -> B -> A") {
		t.Fatalf("unexpected cycle path: %v", err)
	}
}

// TestResolveTransitiveClosure_CircularDependency 端到端验证：
// 两个互相依赖的本地 git 包，闭包解析必须返回循环依赖错误，
// 而不是在 BFS 去重处被静默跳过。
func TestResolveTransitiveClosure_CircularDependency(t *testing.T) {
	root := t.TempDir()
	dirA := filepath.Join(root, "libA")
	dirB := filepath.Join(root, "libB")
	for _, d := range []string{dirA, dirB} {
		mustRun(t, "git", "init", "-q", d)
		mustRun(t, "git", "-C", d, "config", "user.email", "t@t.com")
		mustRun(t, "git", "-C", d, "config", "user.name", "t")
	}
	urlA := "file://" + filepath.ToSlash(dirA)
	urlB := "file://" + filepath.ToSlash(dirB)

	// A 依赖 B，B 依赖 A：经典两节点环。
	if err := os.WriteFile(filepath.Join(dirA, "libA.json"),
		[]byte(`{"name":"libA","depends_on":[{"name":"libB","git":"`+urlB+`"}]}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "libB.json"),
		[]byte(`{"name":"libB","depends_on":[{"name":"libA","git":"`+urlA+`"}]}`), 0644); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{dirA, dirB} {
		mustRun(t, "git", "-C", d, "add", ".")
		mustRun(t, "git", "-C", d, "commit", "-qm", "v1.0.0")
		mustRun(t, "git", "-C", d, "tag", "v1.0.0")
	}

	// 隔离缓存，避免污染开发环境。
	oldHome := os.Getenv("HOME")
	os.Setenv("HOME", t.TempDir())
	defer os.Setenv("HOME", oldHome)

	projectDir := t.TempDir()
	results, _, err := FetchDependencies("", map[string]config.Dependency{
		"libA": {Git: urlA},
	}, projectDir)
	if err != nil {
		t.Fatalf("FetchDependencies: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}

	_, err = ResolveTransitiveClosure("", results)
	if err == nil {
		t.Fatal("expected circular dependency error from ResolveTransitiveClosure, got nil")
	}
	if !IsCircularDependencyError(err) {
		t.Fatalf("expected *CircularDependencyError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "libA -> libB -> libA") {
		t.Fatalf("unexpected cycle path: %v", err)
	}
}
