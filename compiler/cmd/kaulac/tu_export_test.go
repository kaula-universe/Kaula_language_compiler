package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// KAULA_TU_EXPORT_DIR：多 TU 物化时顺带把各 TU 的 C 源导出到指定目录。
// 工具链构建（std 自举）依赖该旁路产物：把 .kl 模块生成的 TU C 编进静态库。
func TestWriteTUSourcesExportDir(t *testing.T) {
	base := t.TempDir()
	tuDir := filepath.Join(base, "tu")
	expDir := filepath.Join(base, "export")
	t.Setenv("KAULA_TU_EXPORT_DIR", expDir)

	units := []tuUnit{
		{Name: "alpha_kl.01234567.tu", Src: "int alpha(void) { return 1; }\n"},
		{Name: "beta_kl.89abcdef.tu", Src: "int beta(void) { return 2; }\n"},
		{Name: "empty_kl.deadbeef.tu", Src: ""}, // 空源不应导出
	}
	if err := writeTUSources(tuDir, units); err != nil {
		t.Fatalf("writeTUSources 失败: %v", err)
	}

	for _, name := range []string{"alpha_kl.01234567.tu.c", "beta_kl.89abcdef.tu.c"} {
		// TU 目录原样保留
		if _, err := os.Stat(filepath.Join(tuDir, name)); err != nil {
			t.Errorf("TU 目录缺少 %s: %v", name, err)
		}
		// 导出目录内容逐字节一致
		got, err := os.ReadFile(filepath.Join(expDir, name))
		if err != nil {
			t.Fatalf("导出目录缺少 %s: %v", name, err)
		}
		want := units[0].Src
		if strings.HasPrefix(name, "beta") {
			want = units[1].Src
		}
		if string(got) != want {
			t.Errorf("%s 导出内容不一致: got=%q want=%q", name, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(expDir, "empty_kl.deadbeef.tu.c")); err == nil {
		t.Errorf("空 TU 源不应被导出")
	}
}

// 未设置环境变量时行为与接入前完全一致：只写 TU 目录，不产生导出目录。
func TestWriteTUSourcesWithoutExportEnv(t *testing.T) {
	base := t.TempDir()
	tuDir := filepath.Join(base, "tu")
	t.Setenv("KAULA_TU_EXPORT_DIR", "")

	if err := writeTUSources(tuDir, []tuUnit{{Name: "x.tu", Src: "int x;\n"}}); err != nil {
		t.Fatalf("writeTUSources 失败: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tuDir, "x.tu.c")); err != nil {
		t.Errorf("TU 源未写入: %v", err)
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "tu" {
			t.Errorf("不应产生额外目录/文件: %s", e.Name())
		}
	}
}
