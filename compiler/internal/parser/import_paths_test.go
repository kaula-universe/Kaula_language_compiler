package parser_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kaula/internal/lexer"
	"kaula/internal/parser"
)

// writeImportFixture 在 t.TempDir 下搭一个「自定义 stdlib.json + 自定义 pkglib」的
// 最小工程，模拟分享语料里 -stdlib/-pkglib 指向非 cwd 位置的 drop-in 场景。
// 返回 stdlib.json 路径与 pkglib 目录路径。
func writeImportFixture(t *testing.T, libName string) (stdlibPath, pkglibPath string) {
	t.Helper()
	dir := t.TempDir()

	stdlibPath = filepath.Join(dir, "stdlib.json")
	if err := os.WriteFile(stdlibPath, []byte(`{}`), 0644); err != nil {
		t.Fatalf("写 stdlib.json 失败: %v", err)
	}

	libDir := filepath.Join(dir, "pkglib", libName)
	if err := os.MkdirAll(libDir, 0755); err != nil {
		t.Fatalf("建 pkglib/%s 失败: %v", libName, err)
	}
	libJSON := `{"name":"` + libName + `","headers":[],"libraries":[],"functions":{}}`
	if err := os.WriteFile(filepath.Join(libDir, libName+".json"), []byte(libJSON), 0644); err != nil {
		t.Fatalf("写三方库配置失败: %v", err)
	}
	return stdlibPath, filepath.Join(dir, "pkglib")
}

// hasMissingModuleErr 检查错误收集器里是否含「导入的模块不存在」。
func hasMissingModuleErr(p *parser.Parser, module string) bool {
	for _, e := range p.GetErrorCollector().Errors() {
		if strings.Contains(e.Message, "导入的模块不存在") && strings.Contains(e.Message, module) {
			return true
		}
	}
	return false
}

// TestImportPathsPkglibRecognized 是分享语料 bug 的直接回归：
// 主流程用 -stdlib/-pkglib 指定自定义路径时，parse 阶段必须能识别 pkglib 中
// 的第三方库，不得误报「导入的模块不存在」。
func TestImportPathsPkglibRecognized(t *testing.T) {
	stdlibPath, pkglibPath := writeImportFixture(t, "dropinlib")

	src := "import dropinlib\nfn main() {}\n"
	p := parser.NewParser(lexer.NewLexer(src))
	p.EnableLogging(false)
	p.SetImportPaths(stdlibPath, pkglibPath)
	p.Parse()

	if hasMissingModuleErr(p, "dropinlib") {
		t.Fatalf("注入 -stdlib/-pkglib 后 import dropinlib 仍被误判为不存在；错误: %v",
			p.GetErrorCollector().Errors())
	}
}

// TestImportPathsGlobalInjection 验证全局注入（kaulac main 使用的入口）会被
// 之后创建的每个 Parser 实例继承，覆盖被导入文件等由 main 内部创建的 parser。
func TestImportPathsGlobalInjection(t *testing.T) {
	stdlibPath, pkglibPath := writeImportFixture(t, "globallib")

	// 保存并恢复全局状态，避免污染同包其它测试。
	parser.SetDefaultImportPaths(stdlibPath, pkglibPath)
	defer parser.SetDefaultImportPaths("", "")

	src := "import globallib\nfn main() {}\n"
	p := parser.NewParser(lexer.NewLexer(src))
	p.EnableLogging(false)
	p.Parse()

	if hasMissingModuleErr(p, "globallib") {
		t.Fatalf("全局注入 -stdlib/-pkglib 后 import globallib 被误判为不存在；错误: %v",
			p.GetErrorCollector().Errors())
	}
}

// TestImportPathsUnknownModuleStillRejected 确保修复没有放宽校验：
// 注入路径后，pkglib 里根本不存在的模块仍必须被拒绝。
func TestImportPathsUnknownModuleStillRejected(t *testing.T) {
	stdlibPath, pkglibPath := writeImportFixture(t, "knownlib")

	src := "import totally_absent_lib\nfn main() {}\n"
	p := parser.NewParser(lexer.NewLexer(src))
	p.EnableLogging(false)
	p.SetImportPaths(stdlibPath, pkglibPath)
	p.Parse()

	if !hasMissingModuleErr(p, "totally_absent_lib") {
		t.Fatalf("不存在的模块未被拒绝，import 校验被意外放宽；错误: %v",
			p.GetErrorCollector().Errors())
	}
}

// TestImportPathsSkipImportCheck 保证格式化器等 SetSkipImportCheck(true) 的
// 调用方行为不变：即使完全不注入路径，也不应产生 import 解析错误。
func TestImportPathsSkipImportCheck(t *testing.T) {
	parser.SetDefaultImportPaths("", "")
	src := "import whatever_lib\nfn main() {}\n"
	p := parser.NewParser(lexer.NewLexer(src))
	p.EnableLogging(false)
	p.SetSkipImportCheck(true)
	p.Parse()

	if hasMissingModuleErr(p, "whatever_lib") {
		t.Fatalf("SetSkipImportCheck(true) 仍产生了 import 解析错误；错误: %v",
			p.GetErrorCollector().Errors())
	}
}
