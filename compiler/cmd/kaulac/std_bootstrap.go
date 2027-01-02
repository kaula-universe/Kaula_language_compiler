package main

// std 自举模块（std/<mod>/<mod>.kl）→ C 源。
//
// # 背景
//
// 标准库里纯算法模块（bitset / random / hash）已用 Kaula 重写。为了让
// 「只有一套实现」，kaulac 在按需编译 std 模块对象时，若模块目录下存在
// `<dir>.kl`（如 std/bitset/bitset.kl），就以它生成的 C 代替目录内的 .c。
//
// # 为什么需要这个函数
//
// std 模块对象的编译发生在用户程序的代码生成之后（compileCCodePlan），
// 此时手上只有 C 编译命令与 stdlib 配置，没有「把另一个 .kl 单独编译成 C」
// 的现成入口：主流程的 .kl→C 生成都要走完整 front-end 且与主程序绑定。
// 本文件把「独立模块 → C」这条最小链路抽出来：parse（跳过 main 检查）→
// sema（库模式）→ codegen（TU definition 模式，不产出 main / 入口）。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"kaula/internal/codegen"
	"kaula/internal/config"
	errors "kaula/internal/errors"
	"kaula/internal/lexer"
	"kaula/internal/opt"
	"kaula/internal/parser"
	"kaula/internal/sema"
	"kaula/internal/stdlib"
)

// stdBootstrapKLPath 返回模块目录下的自举 .kl 路径；不存在返回 ""。
//
// 约定：自举源与模块目录同名（std/bitset/bitset.kl），一个目录一份 .kl
// 覆盖该目录下全部 .c（如 hash.kl 同时覆盖 std.hash 与 std.hash.ext 的
// hash_ext.c）。
func stdBootstrapKLPath(moduleDir string) string {
	base := filepath.Base(moduleDir)
	if base == "" || base == "." || base == string(filepath.Separator) {
		return ""
	}
	kl := filepath.Join(moduleDir, base+".kl")
	if info, err := os.Stat(kl); err == nil && !info.IsDir() {
		return kl
	}
	return ""
}

// compileStdBootstrapModuleToC 把自举模块 .kl 编译成一份完整合法的 C 源
// （含 include / 类型 / 原型 / 函数体，不含 main）。返回的 C 可直接用与
// 普通 std 模块 .c 相同的编译命令编成 .o。
//
// libraryMode 为 true 时 sema 跳过 unused-function 检查（库函数可能只被
// 外部调用）；调用方传 cfg（含 -O 级别 / 目标三元组 / 池大小等语义配置），
// 仅把 TUMode 切到 "definition" 以免生成入口函数。
func compileStdBootstrapModuleToC(klPath string, stdlibConfig *stdlib.StdlibConfig, cfg *config.Config) (string, error) {
	src, err := os.ReadFile(klPath)
	if err != nil {
		return "", fmt.Errorf("读取自举模块失败: %w", err)
	}

	ec := errors.NewErrorCollector()

	lex := lexer.NewLexer(string(src))
	lex.SetErrorCollector(ec)
	p := parser.NewParser(lex)
	p.SetErrorCollector(ec)
	p.SetFile(klPath)
	p.SetSkipMainCheck(true)
	prog := p.Parse()
	if ec.HasErrors() {
		return "", fmt.Errorf("自举模块 %s 解析失败:\n%s", klPath, formatBootstrapErrors(ec))
	}

	sa := sema.NewSemanticAnalyzerWithConfig("kaula/stdlib.json", ec)
	if stdlibConfig != nil {
		sa.SetStdlibConfig(stdlibConfig)
	}
	sa.SetLibraryMode(true)
	sa.Analyze(prog)
	if ec.HasErrors() {
		return "", fmt.Errorf("自举模块 %s 语义分析失败:\n%s", klPath, formatBootstrapErrors(ec))
	}

	// 与主流程同源的 AST 优化（if 链转跳转表 / 保守 LICM）：
	// 缺了它，自举模块与「作为本地 import 编译」时的 C 形态不一致，且会
	// 触发依赖优化后形态的保守检查（实测：`T* p = f(); return p` 未优化时
	// 被 return-escape 判为「分配大小未知」，优化把临时变量折叠掉后无此问题）。
	if opt.Enabled(cfg.ResolveOptLevel(cfg.OptLevel)) {
		optOpts := opt.DefaultOptions()
		optOpts.LICMAllowArithmetic = cfg.Release
		opt.OptimizeProgram(prog, optOpts)
	}

	moduleCfg := *cfg
	// TU definition 模式：不生成 main / _kaula_entry，并让函数级跨 TU 原型
	// 走「定义 TU 的接口」形态（其它代码只引用这些符号，不重复定义）。
	moduleCfg.TUMode = "definition"
	cg := codegen.NewCodeGenerator(&moduleCfg)
	if stdlibConfig != nil {
		cg.SetStdlibConfig(stdlibConfig)
	}
	cg.SetSourceFile(klPath)
	cCode := cg.Generate(prog)
	if cg.HasErrors() {
		return "", fmt.Errorf("自举模块 %s 代码生成失败:\n%s", klPath, strings.Join(cg.Errors(), "\n"))
	}
	if strings.TrimSpace(cCode) == "" {
		return "", fmt.Errorf("自举模块 %s 生成了空 C 源", klPath)
	}
	return cCode, nil
}

// formatBootstrapErrors 把收集到的错误压成一段可读文本（每条一行）。
func formatBootstrapErrors(ec *errors.ErrorCollector) string {
	var b strings.Builder
	for _, e := range ec.Errors() {
		b.WriteString("  ")
		fmt.Fprintf(&b, "%s:%d:%d %s", e.File, e.Line, e.Column, e.Code)
		if e.Message != "" {
			b.WriteString(": ")
			b.WriteString(e.Message)
		}
		b.WriteString("\n")
	}
	return b.String()
}
