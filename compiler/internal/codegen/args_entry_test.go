package codegen

import (
	"path/filepath"
	"strings"
	"testing"

	"kaula/internal/config"
)

// 用户态入口必须捕获 argc/argv，否则 std.args 无法读取命令行参数。
func TestGeneratedMainCapturesCommandLineArgs(t *testing.T) {
	cCode := nestedFnCode(t, "fn main() {}\n")
	for _, want := range []string{
		"extern void kaula_args_init(int argc, char** argv);",
		"int main(int argc, char** argv) {",
		"kaula_args_init(argc, argv);",
	} {
		if !strings.Contains(cCode, want) {
			t.Errorf("generated C 缺少 %q", want)
		}
	}
	if strings.Contains(cCode, "\nint main() {") {
		t.Error("用户态入口仍为无参 int main()")
	}
}

// 裸机模式不链接 libkaula_std.a，入口 kaula_main(void) 签名与参数捕获均不得变化。
func TestFreestandingMainDoesNotCaptureCommandLineArgs(t *testing.T) {
	dir := locateTemplatesDir(t)
	cfg := &config.Config{
		BasePath:     filepath.Dir(dir),
		TemplatePath: dir,
		Freestanding: true,
	}
	cg := NewCodeGenerator(cfg)
	prog := parse("fn main() {}\n")
	cCode := cg.Generate(prog)
	if cg.HasErrors() {
		t.Fatalf("codegen: %v", cg.Errors())
	}
	if strings.Contains(cCode, "kaula_args_init") {
		t.Error("freestanding 生成 C 不应包含 kaula_args_init")
	}
	if !strings.Contains(cCode, "int kaula_main() {") {
		t.Error("freestanding 入口签名应仍为 int kaula_main()")
	}
}

// 测试 runner 自带 main，同样需要初始化命令行参数快照。
func TestTestRunnerMainCapturesCommandLineArgs(t *testing.T) {
	cg := NewCodeGenerator(config.DefaultConfig())
	prog := parse("fn main() {}\n#[test] fn t() {}\n")
	cg.TestMode = true
	cCode := cg.Generate(prog)
	if !strings.Contains(cCode, "int main(int argc, char* argv[]) {") {
		t.Error("测试 runner 入口签名异常")
	}
	if !strings.Contains(cCode, "kaula_args_init(argc, argv);") {
		t.Error("测试 runner 未初始化命令行参数快照")
	}
}
