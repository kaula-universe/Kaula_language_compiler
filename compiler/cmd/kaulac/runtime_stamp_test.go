package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"kaula/internal/config"
)

// 运行时组件缓存版本标识（RUNTIME-STAMP.json）：
// 编译器升级（版本号或二进制构建戳任一变化）→ 标识不匹配 → 全量重建，
// 杜绝"编译器升级了、链接的还是旧运行时组件"。

func writeTestStamp(t *testing.T, dir string, cc, opt string) string {
	t.Helper()
	p := filepath.Join(dir, "RUNTIME-STAMP.json")
	writeRuntimeStamp(p, cc, opt, &config.Config{})
	return p
}

func TestRuntimeStampRoundtrip(t *testing.T) {
	dir := t.TempDir()
	p := writeTestStamp(t, dir, "/usr/bin/clang", "O2")
	if !runtimeStampMatches(p, "/usr/bin/clang", "O2", &config.Config{}) {
		t.Fatal("同身份应判活")
	}
}

func TestRuntimeStampCompilerUpgradeInvalidates(t *testing.T) {
	dir := t.TempDir()
	p := writeTestStamp(t, dir, "/usr/bin/clang", "O2")

	// 篡改磁盘 stamp 的身份字段（模拟旧编译器留下的缓存）：
	// 版本号 / 构建戳 / C 编译器 / 优化级别 / 目标任一不一致都判死
	mutations := []func(*runtimeStampInputs){
		func(s *runtimeStampInputs) { s.KaulacVersion = "v0.0.1-old" },
		func(s *runtimeStampInputs) { s.BuildStamp = "111-222" },
		func(s *runtimeStampInputs) { s.CCompiler = "/usr/bin/gcc" },
		func(s *runtimeStampInputs) { s.OptLevel = "O0" },
		func(s *runtimeStampInputs) { s.Target = "riscv64-unknown-elf" },
	}
	for i, mutate := range mutations {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var disk runtimeStampInputs
		if json.Unmarshal(data, &disk) != nil {
			t.Fatal(err)
		}
		mutate(&disk)
		mutated, _ := json.MarshalIndent(disk, "", "  ")
		if err := os.WriteFile(p, mutated, 0o644); err != nil {
			t.Fatal(err)
		}
		if runtimeStampMatches(p, "/usr/bin/clang", "O2", &config.Config{}) {
			t.Fatalf("变更 %d 后应判死（全量重建）", i)
		}
		// 恢复，供下一轮变更
		writeTestStamp(t, dir, "/usr/bin/clang", "O2")
	}
	_ = time.Now
}

func TestRuntimeStampMissingFileInvalid(t *testing.T) {
	if runtimeStampMatches(filepath.Join(t.TempDir(), "absent.json"), "/usr/bin/clang", "O2", &config.Config{}) {
		t.Fatal("缺失的 stamp 文件应判死")
	}
}
