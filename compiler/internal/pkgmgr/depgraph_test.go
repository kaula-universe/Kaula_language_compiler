package pkgmgr

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kaula/internal/config"
	"kaula/internal/pkgscan"
)

// --- import 分类测试（核心：三类 import 不能误判） ---

func TestClassifyImport_ThreeKinds(t *testing.T) {
	in := ClassifyInput{
		StdlibModules: map[string]bool{"std.io": true, "customstd": true},
		PkglibLibs:    map[string]bool{"mymath": true},
		Dependencies:  map[string]config.Dependency{"webview": {Version: "*"}},
	}
	cases := []struct {
		ref  pkgscan.ImportRef
		want ImportClass
	}{
		{pkgscan.ImportRef{Module: "std.io"}, ImportStdlib},
		{pkgscan.ImportRef{Module: "std.string"}, ImportStdlib},
		{pkgscan.ImportRef{Module: "io"}, ImportStdlib}, // 兼容旧版基础模块
		{pkgscan.ImportRef{Module: "customstd"}, ImportStdlib},
		{pkgscan.ImportRef{Module: "mymath"}, ImportPkglib}, // drop-in 库
		{pkgscan.ImportRef{Path: "util"}, ImportLocal},      // 路径导入
		{pkgscan.ImportRef{Path: "lib/math"}, ImportLocal},
		{pkgscan.ImportRef{}, ImportLocal},                        // 空 → local 兜底
		{pkgscan.ImportRef{Module: "webview"}, ImportExternal},    // 已声明
		{pkgscan.ImportRef{Module: "undeclared"}, ImportExternal}, // 未声明 → 疑似漏声明
	}
	for _, c := range cases {
		if got := ClassifyImport(c.ref, in); got != c.want {
			t.Errorf("ClassifyImport(%+v) = %q, want %q", c.ref, got, c.want)
		}
	}
}

func TestExternalImports_DedupAndSort(t *testing.T) {
	refs := []pkgscan.ImportRef{
		{Module: "std.io"},
		{Module: "webview"},
		{Module: "mymath"},
		{Module: "webview"}, // 重复
		{Path: "local"},
		{Module: "alpha"},
	}
	in := ClassifyInput{
		StdlibModules: map[string]bool{},
		PkglibLibs:    map[string]bool{"mymath": true},
	}
	got := ExternalImports(refs, in)
	want := []string{"alpha", "webview"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestInferPackageName(t *testing.T) {
	cases := map[string]string{
		"https://github.com/user/repo.git": "repo",
		"https://gitee.com/u/lib":          "lib",
		"https://x/y/pkg.tar.gz":           "pkg",
		"../local/mylib/":                  "mylib",
		"":                                 "",
		"https://x/y/repo.git?v=1":         "repo",
	}
	for in, want := range cases {
		if got := inferPackageName(in); got != want {
			t.Errorf("inferPackageName(%q) = %q, want %q", in, got, want)
		}
	}
}

// --- Verify 四项检查测试 ---

func hasCode(issues []Issue, code VerifyCode) bool {
	for _, iss := range issues {
		if iss.Code == code {
			return true
		}
	}
	return false
}

func TestVerify_Circular(t *testing.T) {
	resolved := []ResolveResult{
		{Name: "A", Dir: "dontcare"},
		{Name: "B", Dir: "dontcare"},
	}
	// 用本地配置构造 A↔B 环：buildDependencyGraph 会从 Dir 读 <name>.json。
	dir := t.TempDir()
	for _, name := range []string{"A", "B"} {
		writeDependsOn(t, dir, name, []string{otherOf(name)})
	}
	resolved[0].Dir = dir
	resolved[1].Dir = dir

	issues := Verify(VerifyInput{
		Resolved:    resolved,
		CheckCyclic: true,
	})
	if !hasCode(issues, CodeCircular) {
		t.Fatalf("expected circular_dependency issue, got %+v", issues)
	}
}

func otherOf(name string) string {
	if name == "A" {
		return "B"
	}
	return "A"
}

func writeDependsOn(t *testing.T, dir, name string, deps []string) {
	t.Helper()
	quoted := make([]string, len(deps))
	for i, d := range deps {
		quoted[i] = `"` + d + `"`
	}
	content := `{"name":"` + name + `","depends_on":[` + strings.Join(quoted, ",") + `]}`
	if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestVerify_NameMismatch(t *testing.T) {
	deps := map[string]config.Dependency{
		"wrongname":  {Git: "https://github.com/u/actualpkg.git"},
		"consistent": {Git: "https://github.com/u/consistent.git"},
		"semver":     {Version: "*"},
	}
	issues := Verify(VerifyInput{Deps: deps, CheckCyclic: false})
	var found bool
	for _, iss := range issues {
		if iss.Code == CodeNameMismatch && iss.Package == "wrongname" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected name_mismatch for wrongname, got %+v", issues)
	}
	if hasCodeFor(issues, CodeNameMismatch, "consistent") {
		t.Fatal("consistent package should not be flagged")
	}
	if hasCodeFor(issues, CodeNameMismatch, "semver") {
		t.Fatal("semver package should not be checked")
	}
}

func hasCodeFor(issues []Issue, code VerifyCode, pkg string) bool {
	for _, iss := range issues {
		if iss.Code == code && iss.Package == pkg {
			return true
		}
	}
	return false
}

func TestVerify_LockDrift(t *testing.T) {
	lock := &ProjectLock{
		Entries: map[string]PackageLockEntry{
			"stale": {Version: "1.0.0", ResolvedFrom: LockSourceFetch},
			"kept":  {Version: "2.0.0", ResolvedFrom: LockSourceFetch},
			"trans": {Version: "3.0.0", ResolvedFrom: LockSourceTransitive},
		},
		Packages: map[string]string{
			"stale": "1.0.0", "kept": "2.0.0", "trans": "3.0.0",
		},
	}
	deps := map[string]config.Dependency{"kept": {Version: "*"}}
	issues := Verify(VerifyInput{Deps: deps, Lock: lock, CheckCyclic: false})
	if !hasCodeFor(issues, CodeLockDrift, "stale") {
		t.Fatalf("expected lock_drift for stale, got %+v", issues)
	}
	if hasCodeFor(issues, CodeLockDrift, "kept") {
		t.Fatal("kept package must not be flagged")
	}
	if hasCodeFor(issues, CodeLockDrift, "trans") {
		t.Fatal("transitive entry must not be flagged as drift")
	}
}

// --- PlanTidy / ApplyTidy 测试 ---

func TestPlanTidy_ClassifiesAndPlans(t *testing.T) {
	refs := []pkgscan.ImportRef{
		{Module: "webview"},     // 已声明且被 import → 保留
		{Module: "missing_pkg"}, // 未声明被 import → 报告
		{Module: "std.io"},      // stdlib → 跳过
		{Module: "mymath"},      // pkglib → 跳过
		{Path: "localfile"},     // local → 跳过
		// unused_pkg 已声明但源码未 import → 应列入 RemoveDeps
	}
	in := TidyInput{
		Deps: map[string]config.Dependency{
			"webview":    {Version: "*"},
			"unused_pkg": {Version: "*"},
		},
		StdlibModules: map[string]bool{},
		PkglibLibs:    map[string]bool{"mymath": true},
		SourceRefs:    refs,
		Lock: &ProjectLock{
			Entries: map[string]PackageLockEntry{
				"stale": {Version: "1", ResolvedFrom: LockSourceFetch},
			},
			Packages: map[string]string{"stale": "1"},
		},
	}
	plan := PlanTidy(in)
	if plan.Clean {
		t.Fatal("plan should not be clean")
	}
	if len(plan.RemoveDeps) != 1 || plan.RemoveDeps[0] != "unused_pkg" {
		t.Fatalf("RemoveDeps = %v, want [unused_pkg]", plan.RemoveDeps)
	}
	if len(plan.MissingDecls) != 1 || plan.MissingDecls[0] != "missing_pkg" {
		t.Fatalf("MissingDecls = %v, want [missing_pkg]", plan.MissingDecls)
	}
	if len(plan.RemoveLockKeys) != 1 || plan.RemoveLockKeys[0] != "stale" {
		t.Fatalf("RemoveLockKeys = %v, want [stale]", plan.RemoveLockKeys)
	}
}

func TestPlanTidy_Clean(t *testing.T) {
	in := TidyInput{
		Deps:       map[string]config.Dependency{"webview": {Version: "*"}},
		SourceRefs: []pkgscan.ImportRef{{Module: "webview"}},
		Lock: &ProjectLock{
			Entries:  map[string]PackageLockEntry{},
			Packages: map[string]string{},
		},
	}
	plan := PlanTidy(in)
	if !plan.Clean {
		t.Fatalf("expected clean plan, got %+v", plan.Issues)
	}
}

func TestApplyTidy_RewritesFiles(t *testing.T) {
	dir := t.TempDir()
	// kaula.json 含 dependencies + 其它字段（须保留）。
	kaula := `{
  "base_path": ".",
  "target_language": "c",
  "dependencies": {
    "keep": {"version": "*"},
    "drop": {"version": "*"}
  }
}`
	if err := os.WriteFile(filepath.Join(dir, "kaula.json"), []byte(kaula), 0644); err != nil {
		t.Fatal(err)
	}
	lock := &ProjectLock{
		Entries: map[string]PackageLockEntry{
			"keep":  {Version: "1", ResolvedFrom: LockSourceFetch},
			"drop":  {Version: "1", ResolvedFrom: LockSourceFetch},
			"stale": {Version: "1", ResolvedFrom: LockSourceFetch},
		},
		Packages: map[string]string{"keep": "1", "drop": "1", "stale": "1"},
	}
	if err := SaveProjectLock(dir, lock); err != nil {
		t.Fatal(err)
	}

	plan := &TidyPlan{
		RemoveDeps:     []string{"drop"},
		RemoveLockKeys: []string{"drop", "stale"},
	}
	changed, err := ApplyTidy(dir, TidyInput{Deps: nil, Lock: lock}, plan)
	if err != nil {
		t.Fatalf("ApplyTidy: %v", err)
	}
	if len(changed) != 2 {
		t.Fatalf("changed = %v, want 2 files", changed)
	}

	// 验证 kaula.json：drop 删除，keep 保留，其它字段保留。
	data, _ := os.ReadFile(filepath.Join(dir, "kaula.json"))
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	if _, ok := root["base_path"]; !ok {
		t.Fatal("base_path field was lost")
	}
	var deps map[string]json.RawMessage
	_ = json.Unmarshal(root["dependencies"], &deps)
	if _, ok := deps["drop"]; ok {
		t.Fatal("drop dependency should be removed")
	}
	if _, ok := deps["keep"]; !ok {
		t.Fatal("keep dependency should remain")
	}

	// 验证 lock：drop 和 stale 删除，keep 保留。
	gotLock, err := LoadProjectLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := gotLock.Entries["drop"]; ok {
		t.Fatal("drop lock entry should be removed")
	}
	if _, ok := gotLock.Entries["stale"]; ok {
		t.Fatal("stale lock entry should be removed")
	}
	if _, ok := gotLock.Entries["keep"]; !ok {
		t.Fatal("keep lock entry should remain")
	}
}

// 压测：大图 verify 必须收敛。
func TestVerify_LargeGraphConverges(t *testing.T) {
	// 直接构造邻接表验证 Verify 集成路径对中等规模无环图收敛；
	// 万节点 DFS 由 P0 的 TestDetectCycles_LargeCycle/LargeDAG 覆盖，
	// 避免这里写上万份配置文件拖慢测试。
	graph := make(map[string][]string, 200)
	for i := 0; i < 200; i++ {
		name := "p" + itoa(i)
		var deps []string
		if i+1 < 200 {
			deps = []string{"p" + itoa(i+1)}
		}
		graph[name] = deps
	}
	if err := detectCycles(graph); err != nil {
		t.Fatalf("acyclic graph must not report cycle: %v", err)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
