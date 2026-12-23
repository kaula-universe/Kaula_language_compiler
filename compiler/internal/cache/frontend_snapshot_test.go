package cache

import (
	"os"
	"path/filepath"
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
