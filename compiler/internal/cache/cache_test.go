package cache

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckRejectsCorruptedC(t *testing.T) {
	dir := t.TempDir()
	m, err := NewCacheManager(dir, "0.1.0-alpha", "")
	if err != nil {
		t.Fatal(err)
	}
	src := "fn main() {}"
	gen := "int main(){return 0;}"
	in := filepath.Join(dir, "a.kl")
	if err := m.Store(in, []byte(src), gen, nil, nil, ""); err != nil {
		t.Fatal(err)
	}
	r := m.Check(in, []byte(src), nil, "")
	if !r.Hit {
		t.Fatalf("expected hit after clean store, got miss")
	}
	// 截断 .c
	c := m.cCodePath(m.GetCacheKey(in))
	os.WriteFile(c, []byte("int m"), 0644)
	r2 := m.Check(in, []byte(src), nil, "")
	if r2.Hit {
		t.Fatalf("corrupted .c must be a miss, got hit (len=%d)", len("int m"))
	}
	_ = strings.TrimSpace
}

// 同一进程内相同根集合复用 memo；清空 memo 后重算；不同根集合指纹不同。
func TestComputeLinkFingerprintMemo(t *testing.T) {
	fpMemoMu.Lock()
	fpMemo = make(map[string]string)
	fpMemoMu.Unlock()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.c"), []byte("int a"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp1 := ComputeLinkFingerprint([]string{dir})

	// memo 命中：即使根目录新增文件，同进程第二次计算仍返回缓存值（memo 生命周期 = 进程）。
	if err := os.WriteFile(filepath.Join(dir, "b.c"), []byte("int b"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp2 := ComputeLinkFingerprint([]string{dir})
	if fp1 != fp2 {
		t.Fatal("memo should return cached fingerprint for same roots")
	}

	// 清空 memo 后重算必须反映新文件。
	fpMemoMu.Lock()
	fpMemo = make(map[string]string)
	fpMemoMu.Unlock()
	fp3 := ComputeLinkFingerprint([]string{dir})
	if fp3 == fp1 {
		t.Fatal("fresh recompute should reflect added file")
	}

	other := t.TempDir()
	if fp4 := ComputeLinkFingerprint([]string{other}); fp4 == fp1 {
		t.Fatal("different roots should produce different fingerprint")
	}
}
