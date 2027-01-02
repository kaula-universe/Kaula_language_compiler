package main

import (
	"path/filepath"
	"strings"
	"testing"

	"kaula/internal/config"
	"kaula/internal/stdlib"
)

// repoRoot 从 cmd/kaulac 上溯到仓库根（go test 的 cwd 是包目录）。
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// stdBootstrapKLPath 只认「目录名同名 .kl」（std/bitset/bitset.kl）；
// 目录里没有 .kl 时必须返回空（避免误把普通模块当自举模块）。
func TestStdBootstrapKLPath(t *testing.T) {
	root := repoRoot(t)
	for _, mod := range []string{"bitset", "random", "hash"} {
		dir := filepath.Join(root, "std", mod)
		got := stdBootstrapKLPath(dir)
		if got == "" {
			t.Errorf("std/%s 应识别为自举模块目录", mod)
			continue
		}
		if filepath.Base(got) != mod+".kl" {
			t.Errorf("std/%s 识别到错误的 .kl: %s", mod, got)
		}
	}
	// 无 .kl 的普通模块目录
	if got := stdBootstrapKLPath(filepath.Join(root, "std", "algorithm")); got != "" {
		t.Errorf("std/algorithm 不应识别为自举模块，却得到 %s", got)
	}
	// 不存在的目录
	if got := stdBootstrapKLPath(filepath.Join(root, "std", "no_such_module")); got != "" {
		t.Errorf("不存在的目录应返回空，却得到 %s", got)
	}
}

// 三个自举模块必须都能独立编译成「无 main 的完整 C 源」，
// 且带有各自的核心公开符号（这是 kaulac 按需编译 std 对象的新路径）。
func TestCompileStdBootstrapModulesToC(t *testing.T) {
	root := repoRoot(t)
	stdlibJSON := filepath.Join(root, "compiler", "stdlib.json")
	sc, err := stdlib.LoadStdlibConfig(stdlibJSON)
	if err != nil {
		t.Fatalf("加载 stdlib.json 失败: %v", err)
	}
	cfg := config.DefaultConfig() // debug：enableOverflowCheck=true，见下面断言

	cases := []struct {
		mod      string
		contains []string
	}{
		{"bitset", []string{"bitset_create", "bitset_count", "bitset_shift_left"}},
		{"random", []string{"random_seed", "random_u64", "random_generator_create"}},
		{"hash", []string{"sha1_hex", "sha512_hex", "crc64_compute", "pbkdf2_sha512"}},
	}
	for _, tc := range cases {
		kl := filepath.Join(root, "std", tc.mod, tc.mod+".kl")
		cCode, err := compileStdBootstrapModuleToC(kl, sc, cfg)
		if err != nil {
			t.Errorf("%s 自举模块编译失败: %v", tc.mod, err)
			continue
		}
		if strings.Contains(cCode, "int main(") {
			t.Errorf("%s 自举模块的 C 不应含 main（definition TU）", tc.mod)
		}
		for _, sym := range tc.contains {
			if !strings.Contains(cCode, sym) {
				t.Errorf("%s 自举模块生成 C 缺少符号 %s", tc.mod, sym)
			}
		}
		// #[no_kmm] + #[wrapping]：自举模块的函数不带 KMM 作用域包装，
		// 也不发射 debug 溢出护栏（带 guard 的加法/乘法一律不该出现）。
		if strings.Contains(cCode, "kaula_add_") || strings.Contains(cCode, "kaula_mul_") {
			t.Errorf("%s 自举模块不应发射溢出护栏（缺少 #[wrapping]？）", tc.mod)
		}
	}
}

// 自举模块引用不存在的 .kl 时必须报错（不返回半成品 C）。
func TestCompileStdBootstrapMissingFile(t *testing.T) {
	sc, _ := stdlib.LoadStdlibConfig(filepath.Join(repoRoot(t), "compiler", "stdlib.json"))
	cfg := config.DefaultConfig()
	if _, err := compileStdBootstrapModuleToC(filepath.Join(repoRoot(t), "std", "bitset", "nope.kl"), sc, cfg); err == nil {
		t.Error("不存在的 .kl 应返回错误")
	}
}
