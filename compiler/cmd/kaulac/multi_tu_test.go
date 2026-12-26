package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kaula/internal/config"
)

// LTO 默认开启；--no-lto 与 debug 模式各自独立关闭；cfg 为 nil 时兼容旧调用。
func TestLTOEnabled(t *testing.T) {
	cases := []struct {
		name string
		cfg  *config.Config
		want bool
	}{
		{"nil cfg 兼容旧调用", nil, true},
		{"默认开启", &config.Config{}, true},
		{"release 开启", &config.Config{Release: true}, true},
		{"no-lto 关闭", &config.Config{NoLTO: true}, false},
		{"debug 自动跳过", &config.Config{Debug: true}, false},
		{"no-lto 与 debug 同时", &config.Config{NoLTO: true, Debug: true}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ltoEnabled(c.cfg); got != c.want {
				t.Fatalf("ltoEnabled(%+v) = %v, want %v", c.cfg, got, c.want)
			}
		})
	}
}

// gcc 家族 + LTO 时跳过 lld，避免 gcc13 LTO 插件与 ld.lld 组合导致
// "undefined symbol: main"；clang 家族、--no-lto、debug 均保持原行为。
func TestSkipLLDForGCCLTO(t *testing.T) {
	cases := []struct {
		name string
		cc   ccFamily
		cfg  *config.Config
		want bool
	}{
		{"gcc 默认 LTO 跳过 lld", ccFamilyGCC, &config.Config{}, true},
		{"gcc release 跳过 lld", ccFamilyGCC, &config.Config{Release: true}, true},
		{"gcc nil cfg 跳过 lld", ccFamilyGCC, nil, true},
		{"gcc --no-lto 保留 lld", ccFamilyGCC, &config.Config{NoLTO: true}, false},
		{"gcc debug 保留 lld", ccFamilyGCC, &config.Config{Debug: true}, false},
		{"clang 默认 LTO 保留 lld", ccFamilyClang, &config.Config{}, false},
		{"clang release 保留 lld", ccFamilyClang, &config.Config{Release: true}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := skipLLDForGCCLTO(c.cc, c.cfg); got != c.want {
				t.Fatalf("skipLLDForGCCLTO(%v, %+v) = %v, want %v", c.cc, c.cfg, got, c.want)
			}
		})
	}
}

// 关键运行时头变更必须改变函数级增量缓存的 ctxKey，避免旧 ctx.o 被复用
// 导致头里的修复（致命路径 fflush 等）静默不生效。
func TestRuntimeHeaderDigestFromArgs(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("kaula.h", "H1")
	write("kaula_runtime.h", "R1")
	write("kmm_scoped_allocator_v4.h", "K1")

	args := []string{"-O2", "-I", dir}
	d1 := runtimeHeaderDigestFromArgs(dir, args)
	if d1 == "" {
		t.Fatal("empty digest")
	}
	write("kaula_runtime.h", "R2")
	d2 := runtimeHeaderDigestFromArgs(dir, args)
	if d1 == d2 {
		t.Fatal("runtime header change did not alter digest")
	}
	// -I<dir> 合并形式应与 -I <dir> 等价
	if d3 := runtimeHeaderDigestFromArgs(dir, []string{"-I" + dir}); d3 != d2 {
		t.Fatalf("joined -I form mismatch: %s vs %s", d3, d2)
	}
	// 按 -I 顺序取首个命中，前序空目录不遮蔽后续目录
	empty := t.TempDir()
	if d4 := runtimeHeaderDigestFromArgs(dir, []string{"-I", empty, "-I", dir}); d4 != d2 {
		t.Fatalf("first-match fallback broken: %s vs %s", d4, d2)
	}
}

// 链接命令行里出现裸 `-`（stdin 占位符）会让 clang 直接报
// "error: -E or -x required when input is from standard input"。
//
// 这个函数的判定曾经靠"下一个参数不以 - 开头"，而 `-` 自己就以 - 开头，
// 于是入口输入被当成选项漏到链接侧。凡是"-x <lang> <input>"形状的序列，
// 三个 token 必须一起消失。
func TestLinkFlagsForLinkDropsEntryInput(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{
			name: "stdin 占位符",
			in:   []string{"-x", "c", "-", "-o", "out", "-O2", "-pipe"},
			want: []string{"-O2", "-pipe"},
		},
		{
			name: "真实源路径",
			in:   []string{"-x", "c", "a.c", "-O2", "-o", "out"},
			want: []string{"-O2"},
		},
		{
			// 真实形态：-include-pch 插在输入**之前**，-x c 紧邻其输入
			name: "预编译头只对编译有效",
			in:   []string{"-x", "c", "-include-pch", "/tmp/k.h.gch", "-", "-o", "out", "-O2"},
			want: []string{"-O2"},
		},
		{
			// -x 后紧跟的是选项而非输入时，后面的 `-` 不属于 -x 的输入，
			// 但它同样是入口输入，必须被识别出来。
			name: "选项夹在 -x 与输入之间",
			in:   []string{"-x", "c", "-include-pch", "/tmp/k.h.gch", "-"},
			want: []string{},
		},
		{
			name: "合并写法的 -include-pch=",
			in:   []string{"-include-pch=/tmp/k.h.gch", "-O2"},
			want: []string{"-O2"},
		},
	}
	for _, c := range cases {
		got := linkFlagsForLink(c.in)
		if strings.Join(got, " ") != strings.Join(c.want, " ") {
			t.Errorf("%s: linkFlagsForLink(%v) = %v, want %v", c.name, c.in, got, c.want)
		}
	}
}

// splitLinkInputs 必须把入口输入从 compileFlags 里摘干净：链接侧只拿
// `-x none` 之后的真输入，编译侧只拿 flags。入口描述单独返回。
func TestSplitLinkInputsSeparatesEntryInput(t *testing.T) {
	args := []string{"-x", "c", "-", "-o", "prog", "-O2", "-x", "none", "-lm", "lib.a"}
	linkInputs, entryInput, compileFlags := splitLinkInputs(args)

	if got := strings.Join(linkInputs, " "); got != "-lm lib.a" {
		t.Errorf("linkInputs = %q", got)
	}
	if got := strings.Join(entryInput, " "); got != "-x c -" {
		t.Errorf("entryInput = %q", got)
	}
	if got := strings.Join(compileFlags, " "); got != "-o prog -O2" {
		t.Errorf("compileFlags = %q", got)
	}
	// compileFlags 里绝不能残留输入占位符
	for _, f := range compileFlags {
		if f == "-" {
			t.Fatalf("compileFlags 残留 stdin 占位符: %v", compileFlags)
		}
	}
}

// 没有 `-x none` 时退化为"链接只加对象文件"，但入口输入仍必须被摘出来。
func TestSplitLinkInputsWithoutNone(t *testing.T) {
	linkInputs, entryInput, compileFlags := splitLinkInputs([]string{"-x", "c", "-", "-O2"})
	if len(linkInputs) != 0 {
		t.Errorf("linkInputs 应为空, got %v", linkInputs)
	}
	if got := strings.Join(entryInput, " "); got != "-x c -" {
		t.Errorf("entryInput = %q", got)
	}
	if got := strings.Join(compileFlags, " "); got != "-O2" {
		t.Errorf("compileFlags = %q", got)
	}
}

// 每个 TU 的编译参数必须：去掉 -o <exe>、末尾追加自己的源与输出对象，
// 且 `-x c` 紧邻源路径（clang 的 -x 位置敏感）。
func TestCompileArgsForTUPutsSourceLast(t *testing.T) {
	flags := []string{"-o", "prog", "-O2", "-I", "/inc"}
	got := compileArgsForTU(flags, "/tu/a.c", "/tu/a.o")
	want := "-O2 -I /inc -x c /tu/a.c -c -o /tu/a.o"
	if strings.Join(got, " ") != want {
		t.Fatalf("compileArgsForTU = %q, want %q", strings.Join(got, " "), want)
	}
	for i, a := range got {
		if a == "prog" {
			t.Fatalf("残留 -o 的值: %v", got)
		}
		if a == "-x" && (i+1 >= len(got) || got[i+1] != "c") {
			t.Fatalf("-x 后必须是 c: %v", got)
		}
	}
}

// 并行度解析只接受纯十进制；"4x" 之类不能被静默接受成 4。
func TestParsePositiveInt(t *testing.T) {
	for _, ok := range []string{"1", "16", "128"} {
		if _, err := parsePositiveInt(ok); err != nil {
			t.Errorf("parsePositiveInt(%q) 应成功: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "0x10", "4x", "-1", " 4", "99999999999999"} {
		if _, err := parsePositiveInt(bad); err == nil {
			t.Errorf("parsePositiveInt(%q) 应失败", bad)
		}
	}
}

// 并行度不得超过上限：CPU 再多，收益也被 clang 启动开销与峰值内存吃掉。
func TestTUWorkersCapped(t *testing.T) {
	if got := tuWorkers(100000); got > tuMaxJobs {
		t.Fatalf("tuWorkers 超过上限 %d: %d", tuMaxJobs, got)
	}
	if got := tuWorkers(1); got != 1 {
		t.Fatalf("单元数少于 worker 时应等于单元数, got %d", got)
	}
}

// 失败信息必须一次报全、且与完成顺序无关（按名字排序）。
func TestFormatTUFailuresSorted(t *testing.T) {
	failures := []tuFailure{
		{Name: "z.tu", Detail: "boom-z"},
		{Name: "a.tu", Detail: "boom-a"},
	}
	err := formatTUFailures(3, failures)
	if err == nil {
		t.Fatal("有失败时必须返回错误")
	}
	msg := err.Error()
	ai := strings.Index(msg, "a.tu")
	zi := strings.Index(msg, "z.tu")
	if ai < 0 || zi < 0 || ai > zi {
		t.Fatalf("失败信息未按名字排序: %s", msg)
	}
	if !strings.Contains(msg, fmt.Sprintf("%d", 3)) {
		t.Errorf("失败信息应包含 TU 总数: %s", msg)
	}
}
