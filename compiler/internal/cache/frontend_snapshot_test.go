package cache

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"kaula/internal/ast"
)

func testProgram(helperBody int, mainBody int, posLine int) *ast.Program {
	p := ast.Position{Line: posLine, Column: 3, File: "test.kl"}
	return &ast.Program{
		Statements: []ast.Statement{
			&ast.FunctionStatement{
				Name:       "helper",
				IsPublic:   true,
				ReturnType: "i64",
				Pos:        p,
				Body: []ast.Statement{
					&ast.ReturnStatement{Value: &ast.IntegerLiteral{Value: uint64(helperBody)}, Pos: p},
				},
			},
			&ast.FunctionStatement{
				Name:       "main",
				ReturnType: "i64",
				Pos:        p,
				Body: []ast.Statement{
					&ast.ReturnStatement{
						Value: &ast.CallExpression{
							Function: &ast.Identifier{Name: "helper", Pos: p},
						},
						Pos: p,
					},
				},
			},
		},
	}
}

// canonical AST 必须剥离 Pos；文件开头加空行不应改变摘要。
func TestCanonicalASTHashIgnoresPositions(t *testing.T) {
	a := testProgram(7, 0, 1)
	b := testProgram(7, 0, 20)
	if CanonicalASTHash(a) != CanonicalASTHash(b) {
		t.Fatal("canonical AST hash changed with position-only difference")
	}
	// 字面量变化必须改变摘要。
	c := testProgram(9, 0, 1)
	if CanonicalASTHash(a) == CanonicalASTHash(c) {
		t.Fatal("canonical AST hash did not detect literal change")
	}
}

// 接口摘要剔除 Body：仅函数体变化不触发依赖方失效；接口变化才传播。
func TestDeclDiffAndPropagation(t *testing.T) {
	oldProg := testProgram(7, 0, 1)
	bodyChanged := testProgram(9, 0, 1)
	d := DiffDeclDigests(ExtractDeclDigests(oldProg), ExtractDeclDigests(bodyChanged))
	if len(d.InterfaceChanged) != 0 {
		t.Fatalf("body-only change reported interface change: %v", d.InterfaceChanged)
	}
	if len(d.BodyOnlyChanged) != 1 || d.BodyOnlyChanged[0] != "helper" {
		t.Fatalf("unexpected body-only diff: %v", d.BodyOnlyChanged)
	}
	deps := ExtractDependencies(oldProg)
	prop := PropagateInvalidation(d, deps)
	if !prop["helper"] || prop["main"] {
		t.Fatalf("body-only change should not propagate to callers: %v", prop)
	}

	ifaceChanged := testProgram(7, 0, 1)
	ifaceChanged.Statements[0].(*ast.FunctionStatement).ReturnType = "i32"
	d2 := DiffDeclDigests(ExtractDeclDigests(oldProg), ExtractDeclDigests(ifaceChanged))
	if len(d2.InterfaceChanged) != 1 || d2.InterfaceChanged[0] != "helper" {
		t.Fatalf("interface change not detected: %v", d2.InterfaceChanged)
	}
	prop2 := PropagateInvalidation(d2, deps)
	if !prop2["helper"] || !prop2["main"] {
		t.Fatalf("interface change must propagate to callers: %v", prop2)
	}
}

func TestPlanTUInvalidation(t *testing.T) {
	tuA := "/tmp/a.kl"
	tuB := "/tmp/b.kl"
	oldProg := testProgram(7, 0, 1)
	snap := &FrontendSnapshot{
		TUHeaderBlock: "same-header",
		TUASTs:        map[string]string{tuA: CanonicalASTHash(oldProg), tuB: "hash-b"},
		TUDecls:       map[string][]DeclDigest{tuA: ExtractDeclDigests(oldProg)},
		TUDeps:        map[string][]Dependency{tuA: ExtractDependencies(oldProg)},
		TUExports:     map[string]string{"helper": tuA, "main": tuA},
	}
	// 仅 helper 函数体变化：入口 TU 失效，其他 TU 可复用。
	newProg := testProgram(9, 0, 1)
	plan := PlanTUInvalidation(snap, "same-header",
		map[string]string{tuA: CanonicalASTHash(newProg), tuB: "hash-b"},
		map[string][]DeclDigest{tuA: ExtractDeclDigests(newProg)},
		map[string][]Dependency{tuA: ExtractDependencies(newProg)})
	if plan.Reason != "" || len(plan.Reusable) != 1 || plan.Reusable[0] != tuB ||
		len(plan.Stale) != 1 || plan.Stale[0] != tuA {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	// 全量接口段变化：全量失效。
	plan2 := PlanTUInvalidation(snap, "different-header",
		map[string]string{tuA: CanonicalASTHash(newProg), tuB: "hash-b"},
		map[string][]DeclDigest{tuA: ExtractDeclDigests(newProg)},
		map[string][]Dependency{tuA: ExtractDependencies(newProg)})
	if plan2.Reason != "interface-header-changed" {
		t.Fatalf("expected interface-header-changed, got %+v", plan2)
	}
}

func TestFrontendSnapshotStoreCheckAndContextIsolation(t *testing.T) {
	dir := t.TempDir()
	cm, err := NewCacheManager(dir, "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "main.kl")
	imp := filepath.Join(dir, "helper.kl")
	if err := os.WriteFile(src, []byte("fn main() {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imp, []byte("pub fn helper() {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	imports := map[string]string{imp: HashContent([]byte("pub fn helper() {}"))}
	snap := SnapshotOfProgram(testProgram(7, 0, 1), "/* generated C */")
	snap.UsedModules = []string{"std.io"}
	snap.PoolCapacity = 4096
	if err := cm.FrontendStore(src, []byte("fn main() {}"), snap, "ctx-A", "fp-A", imports); err != nil {
		t.Fatal(err)
	}
	hit := cm.FrontendCheck(src, []byte("fn main() {}"), "ctx-A", "fp-A")
	if hit == nil || hit.Output != snap.Output || hit.PoolCapacity != 4096 {
		t.Fatalf("expected snapshot hit with derived state, got %+v", hit)
	}
	// 上下文代次变化（如运行时头更新）必须失效，即使源码一字未动。
	if cm.FrontendCheck(src, []byte("fn main() {}"), "ctx-A", "fp-B") != nil {
		t.Fatal("stale context must invalidate snapshot")
	}
	// 参与编译的本地 import 内容变化必须失效。
	if err := os.WriteFile(imp, []byte("pub fn helper() { return 9 }"), 0o644); err != nil {
		t.Fatal(err)
	}
	if cm.FrontendCheck(src, []byte("fn main() {}"), "ctx-A", "fp-A") != nil {
		t.Fatal("changed import content must invalidate snapshot")
	}
}

func TestFindEquivalentSnapshot(t *testing.T) {
	dir := t.TempDir()
	cm, err := NewCacheManager(dir, "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "main.kl")
	data := []byte("fn main() {} // v1")
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}
	snap := SnapshotOfProgram(testProgram(7, 0, 1), "/* generated C */")
	snap.Path = src
	snap.TUASTs = map[string]string{src: snap.ASTHash}
	snap.TUDecls = map[string][]DeclDigest{src: snap.Decls}
	snap.TUDeps = map[string][]Dependency{src: snap.Deps}
	snap.TUExports = map[string]string{"helper": src, "main": src}
	if err := cm.FrontendStore(src, data, snap, "ctx-A", "fp-A", nil); err != nil {
		t.Fatal(err)
	}
	// 源码文本改变但 AST 等价 → 可找到等价快照。
	if cm.FindEquivalentSnapshot("ctx-A", "fp-A", src) == nil {
		t.Fatal("expected equivalent snapshot")
	}
	if cm.FindEquivalentSnapshot("ctx-A", "fp-B", src) != nil {
		t.Fatal("must not reuse snapshot across contexts")
	}
}

// 前端等价命中时，源码文本可变（注释/空行）但生成 C 一致，应复用下游产物。
func TestCheckWithCOutputReusesEquivalentC(t *testing.T) {
	dir := t.TempDir()
	cm, err := NewCacheManager(dir, "test", "")
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "main.kl")
	v1 := []byte("fn main() {} // v1")
	cCode := "int main(void){return 0;}"
	if err := cm.Store(src, v1, cCode, nil, nil, "fp-A"); err != nil {
		t.Fatal(err)
	}
	v2 := []byte("fn main() {} // v2\n// comment\n")
	if cm.Check(src, v2, nil, "fp-A").Hit {
		t.Fatal("text-changed source must miss ordinary Check")
	}
	if !cm.CheckWithCOutput(src, v2, cCode, nil, "fp-A").Hit {
		t.Fatal("identical generated C must hit CheckWithCOutput")
	}
	if cm.CheckWithCOutput(src, v2, "int main(void){return 1;}", nil, "fp-A").Hit {
		t.Fatal("different generated C must miss CheckWithCOutput")
	}
	if cm.CheckWithCOutput(src, v2, cCode, nil, "fp-B").Hit {
		t.Fatal("link fingerprint change must invalidate")
	}
	if cm.CheckWithCOutput(src, v2, cCode, map[string]string{"/tmp/x.kl": "h"}, "fp-A").Hit {
		t.Fatal("import hash change must invalidate")
	}
}

// 生成头时间戳不同但语义一致的 C 应判等价，且不能误伤字符串字面量中的相似文本。
func TestCanonicalCHashNormalizesHeaderTimestampOnly(t *testing.T) {
	hdr := "/*\n * Generated by kaulac dev-local\n * Generated at: 2026-12-23 13:24:32\n * Do not edit this file directly.\n */\nint main(void){return 0;}"
	hdr2 := strings.Replace(hdr, "13:24:32", "13:24:36", 1)
	if CanonicalCHash(hdr) != CanonicalCHash(hdr2) {
		t.Fatal("timestamp-only difference must normalize to same hash")
	}
	if HashContent([]byte(hdr)) == HashContent([]byte(hdr2)) {
		t.Fatal("raw hashes should differ")
	}
	lit := "const char *s = \" * Generated at: 2026-12-23 13:24:32\";"
	lit2 := "const char *s = \" * Generated at: 2026-12-23 13:24:36\";"
	if CanonicalCHash(lit) == CanonicalCHash(lit2) {
		t.Fatal("string literal content must not be normalized")
	}
}

func storeTestSnapshot(t *testing.T, cm *CacheManager, src, data, ctx, fp string, tuFiles map[string]string) {
	t.Helper()
	snap := SnapshotOfProgram(testProgram(7, 0, 1), "C-code-"+data)
	snap.TUFiles = tuFiles
	if err := cm.FrontendStore(src, []byte(data), snap, ctx, fp, nil); err != nil {
		t.Fatal(err)
	}
}

func listFrontendSnapshots(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "frontend"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// 同一上下文分组连续改动多次后，只保留最近 frontendSnapPerGroup 份，旧快照的
// .c 与 -tu 产物一并删除；最新一条仍可正常命中。
func TestFrontendSnapshotEvictionKeepsLatestPerGroup(t *testing.T) {
	dir := t.TempDir()
	cm, err := NewCacheManager(dir, "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "main.kl")
	for i := 1; i <= 5; i++ {
		data := fmt.Sprintf("v%d", i)
		tu := map[string]string{"main.kl.tu.c": "tu-code-" + data}
		storeTestSnapshot(t, cm, src, data, "ctx-A", "fp-A", tu)
	}
	kept := listFrontendSnapshots(t, dir)
	if len(kept) != frontendSnapPerGroup {
		t.Fatalf("expected %d snapshots kept, got %d: %v", frontendSnapPerGroup, len(kept), kept)
	}
	hit := cm.FrontendCheck(src, []byte("v5"), "ctx-A", "fp-A")
	if hit == nil {
		t.Fatal("newest snapshot should still hit")
	}
	if hit.Output != "C-code-v5" {
		t.Fatalf("newest C code mismatch: %q", hit.Output)
	}
	// 已淘汰条目的 -tu 目录必须已删除；保留条目则各自保留一份。
	frontendDir := filepath.Join(dir, "frontend")
	entries, err := os.ReadDir(frontendDir)
	if err != nil {
		t.Fatal(err)
	}
	var tuDirs int
	for _, e := range entries {
		if e.IsDir() && strings.HasSuffix(e.Name(), "-tu") {
			tuDirs++
		}
	}
	if tuDirs != len(kept) {
		t.Fatalf("expected %d TU dirs for kept snapshots, got %d", len(kept), tuDirs)
	}
}

// 全局条目数超过上限时，在分组保留集合之外按最旧优先继续淘汰。
func TestFrontendSnapshotEvictionGlobalCap(t *testing.T) {
	defer func() { frontendSnapPerGroup = 2; frontendSnapMaxTotal = 32 }()
	frontendSnapPerGroup = 2
	frontendSnapMaxTotal = 2

	dir := t.TempDir()
	cm, err := NewCacheManager(dir, "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	srcA := filepath.Join(dir, "a.kl")
	srcB := filepath.Join(dir, "b.kl")
	for i := 1; i <= 3; i++ {
		storeTestSnapshot(t, cm, srcA, fmt.Sprintf("a%d", i), "ctx", "fp", nil)
		storeTestSnapshot(t, cm, srcB, fmt.Sprintf("b%d", i), "ctx", "fp", nil)
	}
	kept := listFrontendSnapshots(t, dir)
	if len(kept) != frontendSnapMaxTotal {
		t.Fatalf("expected %d by global cap, got %d: %v", frontendSnapMaxTotal, len(kept), kept)
	}
}

// 已无对应快照的 frontend-run 物化目录视为孤儿并删除；当前保留快照对应的目录保留。
func TestFrontendSnapshotOrphanRunDirsRemoved(t *testing.T) {
	dir := t.TempDir()
	cm, err := NewCacheManager(dir, "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "main.kl")
	storeTestSnapshot(t, cm, src, "v1", "ctx-A", "fp-A", nil)
	kept := listFrontendSnapshots(t, dir)
	if len(kept) != 1 {
		t.Fatalf("expected 1 snapshot, got %d", len(kept))
	}
	keptKey := strings.TrimSuffix(kept[0], ".json")
	runDir := filepath.Join(dir, "frontend-run")
	orphan := filepath.Join(runDir, "orphan-key")
	if err := os.MkdirAll(orphan, 0o755); err != nil {
		t.Fatal(err)
	}
	keptRun := filepath.Join(runDir, keptKey)
	if err := os.MkdirAll(keptRun, 0o755); err != nil {
		t.Fatal(err)
	}
	cm.CleanFrontendSnapshots()
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("orphan run dir should be removed")
	}
	if _, err := os.Stat(keptRun); err != nil {
		t.Fatal("kept run dir should remain")
	}
}

// 连续多轮「编辑 → 存快照」压测：快照条目数应收敛到稳定上限，不随轮次单调增长，
// 且每轮最新快照都可命中（数据收敛、无累积膨胀）。
func TestFrontendSnapshotStressConverges(t *testing.T) {
	defer func() { frontendSnapPerGroup = 2; frontendSnapMaxTotal = 32 }()
	frontendSnapPerGroup = 2
	frontendSnapMaxTotal = 8

	dir := t.TempDir()
	cm, err := NewCacheManager(dir, "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	const projects = 4
	srcs := make([]string, projects)
	for p := 0; p < projects; p++ {
		srcs[p] = filepath.Join(dir, fmt.Sprintf("proj%d.kl", p))
	}

	var prevCount int
	for round := 0; round < 40; round++ {
		for p := 0; p < projects; p++ {
			data := fmt.Sprintf("round-%d-proj%d", round, p)
			storeTestSnapshot(t, cm, srcs[p], data, "ctx", "fp", nil)
		}
		count := len(listFrontendSnapshots(t, dir))
		if count > frontendSnapMaxTotal {
			t.Fatalf("round %d: snapshot count %d exceeds cap %d", round, count, frontendSnapMaxTotal)
		}
		if round >= 20 && prevCount != 0 && count > prevCount {
			t.Fatalf("round %d: snapshot count grew %d -> %d after convergence", round, prevCount, count)
		}
		prevCount = count
	}
	// 最后一轮每个项目的最新快照必须仍可命中。
	for p := 0; p < projects; p++ {
		data := fmt.Sprintf("round-39-proj%d", p)
		hit := cm.FrontendCheck(srcs[p], []byte(data), "ctx", "fp")
		if hit == nil {
			t.Fatalf("project %d final snapshot should hit", p)
		}
		if hit.Output != "C-code-"+data {
			t.Fatalf("project %d final C mismatch: %q", p, hit.Output)
		}
	}
}
func TestFrontendSnapshotCheapContextIsolation(t *testing.T) {
	dir := t.TempDir()
	cm, err := NewCacheManager(dir, "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "main.kl")
	storeTestSnapshot(t, cm, src, "v1", "ctx-A", "fp-A", nil)
	if cm.FrontendCheck(src, []byte("v1"), "ctx-B", "fp-A") != nil {
		t.Fatal("keyExtra change must invalidate snapshot")
	}
	if cm.FrontendCheck(src, []byte("v1"), "ctx-A", "fp-B") != nil {
		t.Fatal("link fingerprint change must invalidate snapshot")
	}
	// 直接放一条残缺 JSON，不应被当作命中。
	if err := os.WriteFile(filepath.Join(dir, "frontend", "broken.json"), []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if cm.FrontendCheck(src, []byte("v1"), "ctx-A", "fp-A") == nil {
		t.Fatal("valid snapshot should still hit alongside broken entry")
	}
}

// 多 TU 产物源只落 -tu/ 目录，JSON 内只存哈希；回载后不内嵌源，物化目录仍能还原完整 C。
func TestFrontendSnapshotRoundTripTUHashesNotEmbedded(t *testing.T) {
	dir := t.TempDir()
	cm, err := NewCacheManager(dir, "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "main.kl")
	tu := map[string]string{"a.tu.c": "/* TU A */ int a();", "b.tu.c": "/* TU B */ int b();"}
	storeTestSnapshot(t, cm, src, "v1", "ctx-A", "fp-A", tu)

	jsonEntries, err := filepath.Glob(filepath.Join(dir, "frontend", "*.json"))
	if err != nil || len(jsonEntries) != 1 {
		t.Fatalf("want 1 json, got %d", len(jsonEntries))
	}
	raw, err := os.ReadFile(jsonEntries[0])
	if err != nil {
		t.Fatal(err)
	}
	for want := range tu {
		if strings.Contains(string(raw), tu[want]) {
			t.Fatalf("TU source embedded in JSON: %q", tu[want])
		}
	}

	hit := cm.FrontendCheck(src, []byte("v1"), "ctx-A", "fp-A")
	if hit == nil {
		t.Fatal("hit expected")
	}
	if hit.Output != "C-code-v1" {
		t.Fatalf("entry output mismatch: %q", hit.Output)
	}
	if len(hit.TUFileHashes) != len(tu) {
		t.Fatalf("want %d TU hashes, got %d", len(tu), len(hit.TUFileHashes))
	}
	if len(hit.TUFiles) != 0 {
		t.Fatal("loaded snapshot must not embed TU source")
	}

	runDir := cm.MaterializeFrontendTUDir(src, []byte("v1"), hit, "ctx-A", "fp-A", hit.MainImportHashes)
	if runDir == "" {
		t.Fatal("materialize failed")
	}
	for name, want := range tu {
		b, err := os.ReadFile(filepath.Join(runDir, name))
		if err != nil || string(b) != want {
			t.Fatalf("TU %s materialize mismatch", name)
		}
	}
}

// 残缺/被篡改的 TU 产物按未命中处理，不得回退到不完整快照。
func TestFrontendSnapshotRejectsTamperedTU(t *testing.T) {
	dir := t.TempDir()
	cm, err := NewCacheManager(dir, "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "main.kl")
	tu := map[string]string{"a.tu.c": "int a();"}
	storeTestSnapshot(t, cm, src, "v1", "ctx-A", "fp-A", tu)

	frontendDir := filepath.Join(dir, "frontend")
	entries, _ := os.ReadDir(frontendDir)
	for _, e := range entries {
		if e.IsDir() && strings.HasSuffix(e.Name(), "-tu") {
			p := filepath.Join(frontendDir, e.Name(), "a.tu.c")
			if err := os.WriteFile(p, []byte("int tampered();"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if cm.FrontendCheck(src, []byte("v1"), "ctx-A", "fp-A") != nil {
		t.Fatal("tampered TU artifact must be a miss")
	}
}
