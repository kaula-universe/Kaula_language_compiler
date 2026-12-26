package pkgscan

import (
	"os"
	"path/filepath"
	"testing"
)

func TestScanFile_ClassifiesModuleAndPathImports(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "main.kl")
	src := `import std.io
import somepkg
import "util"
import "lib/math"

fn main() {}
`
	if err := os.WriteFile(f, []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
	refs, err := ScanFile(f)
	if err != nil {
		t.Fatalf("ScanFile: %v", err)
	}
	if len(refs) != 4 {
		t.Fatalf("got %d imports, want 4: %+v", len(refs), refs)
	}

	want := []struct {
		key    string
		isPath bool
	}{
		{"mod:std.io", false},
		{"mod:somepkg", false},
		{"path:util", true},
		{"path:lib/math", true},
	}
	for i, w := range want {
		if refs[i].Key() != w.key {
			t.Errorf("ref[%d].Key = %q, want %q", i, refs[i].Key(), w.key)
		}
		if refs[i].IsPath != w.isPath {
			t.Errorf("ref[%d].IsPath = %v, want %v", i, refs[i].IsPath, w.isPath)
		}
		if refs[i].File != f {
			t.Errorf("ref[%d].File = %q, want %q", i, refs[i].File, f)
		}
		if refs[i].Line < 1 {
			t.Errorf("ref[%d].Line = %d, want >=1", i, refs[i].Line)
		}
	}
}

// TestScanFile_SkipImportCheck 验证依赖未安装时也能扫描（跳过可解析性检查）。
func TestScanFile_SkipImportCheck(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "main.kl")
	// totally-nonexistent 包不存在，正常 parse 会报「模块不存在」，但扫描必须成功。
	src := "import totally_nonexistent_pkg\nfn main() {}\n"
	if err := os.WriteFile(f, []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
	refs, err := ScanFile(f)
	if err != nil {
		t.Fatalf("ScanFile must succeed with skip-import-check: %v", err)
	}
	if len(refs) != 1 || refs[0].Module != "totally_nonexistent_pkg" {
		t.Fatalf("unexpected refs: %+v", refs)
	}
}

// TestScanDir_RecursesAndSkipsBuildDirs 验证递归扫描与跳过构建目录、去重与排序。
func TestScanDir_RecursesAndSkipsBuildDirs(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("main.kl", "import pkgB\nimport pkgA\n")
	write("sub/util.kl", "import pkgA\nimport \"local\"\n")
	// build/ 目录应被跳过
	write("build/generated.kl", "import should_be_skipped\n")

	refs, err := ScanDir(root)
	if err != nil {
		t.Fatalf("ScanDir: %v", err)
	}
	// 期望: mod:pkgA（去重）、mod:pkgB、path:local —— 共 3 条，且不含 should_be_skipped
	if len(refs) != 3 {
		t.Fatalf("got %d refs, want 3: %+v", len(refs), refs)
	}
	keys := map[string]bool{}
	for _, r := range refs {
		keys[r.Key()] = true
	}
	for _, want := range []string{"mod:pkgA", "mod:pkgB", "path:local"} {
		if !keys[want] {
			t.Errorf("missing key %q in %v", want, keys)
		}
	}
	if keys["mod:should_be_skipped"] {
		t.Error("build/ directory import should be skipped")
	}
	// 排序确定性：再扫一次结果应完全一致
	again, err := ScanDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != len(refs) {
		t.Fatal("nondeterministic scan length")
	}
	for i := range refs {
		if refs[i] != again[i] {
			t.Errorf("nondeterministic scan at %d: %+v vs %+v", i, refs[i], again[i])
		}
	}
}

func TestScanDir_EmptyDir(t *testing.T) {
	refs, err := ScanDir(t.TempDir())
	if err != nil {
		t.Fatalf("empty dir should not error: %v", err)
	}
	if len(refs) != 0 {
		t.Fatalf("empty dir refs = %+v, want none", refs)
	}
}
