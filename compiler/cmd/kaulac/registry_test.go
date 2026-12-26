package main

import (
	"os"
	"path/filepath"
	"testing"
)

// 用最小双文件语料验证：注册表只 parse 一次本地 import，且各收集器从同一份 AST 取符号，
// 输出与旧的逐收集器独立解析一致（pub/export 入 pubFuncs，全部函数入 allFuncs，返回类型保留）。
func TestLocalImportRegistryCollectsOnce(t *testing.T) {
	dir := t.TempDir()
	entry := filepath.Join(dir, "entry.kl")
	lib := filepath.Join(dir, "lib.kl")

	if err := os.WriteFile(entry, []byte("import \"lib.kl\"\nfn main() { }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lib, []byte("pub fn pub_one(x: i32) i32 { return x }\nfn hidden_one() { }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	prog, ok := parseKLForIncremental(entry, true)
	if !ok {
		t.Fatal("entry parse failed")
	}
	reg := newLocalImportRegistry(prog, dir)
	if len(reg.order) != 1 {
		t.Fatalf("expected 1 imported TU, got %d: %v", len(reg.order), reg.order)
	}
	if _, present := reg.progs[filepath.Clean(lib)]; !present {
		t.Fatalf("registry missing parsed AST for %s", filepath.Clean(lib))
	}

	pubFuncs := collectLocalPubFuncs(reg)
	allFuncs := collectLocalAllFuncs(reg)
	returns := collectLocalPubFuncReturns(reg)

	if !pubFuncs["pub_one"] {
		t.Fatal("pub_one should be in pubFuncs")
	}
	if pubFuncs["hidden_one"] {
		t.Fatal("hidden_one must not be in pubFuncs")
	}
	if !allFuncs["pub_one"] || !allFuncs["hidden_one"] {
		t.Fatal("allFuncs should include both pub and hidden functions")
	}
	if returns["pub_one"] != "i32" {
		t.Fatalf("pub_one return type = %q, want i32", returns["pub_one"])
	}
	if _, has := returns["hidden_one"]; has {
		t.Fatal("hidden_one should not be in returns")
	}
}

// 重复/成环引用同一文件时注册表按路径去重，不会重复 parse。
func TestLocalImportRegistryDedupCycle(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.kl")
	b := filepath.Join(dir, "b.kl")
	if err := os.WriteFile(a, []byte("import \"b.kl\"\nfn main() { }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("import \"a.kl\"\nfn helper() { }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	prog, ok := parseKLForIncremental(a, true)
	if !ok {
		t.Fatal("a parse failed")
	}
	reg := newLocalImportRegistry(prog, dir)
	if len(reg.order) != 2 {
		t.Fatalf("cycle should dedup to 2 TU, got %d: %v", len(reg.order), reg.order)
	}
}
