package codegen

import (
	"strings"
	"testing"

	"kaula/internal/config"
	"kaula/internal/sema"
	"kaula/internal/stdlib"
)

// 回归：lambda 体内的 return 清理不得越过 lambda 函数边界去释放外层局部
// 变量。此前 class 变量 + lambda 同处一个函数时，lambda 体会生成
// __kaula_deepfree_Box(b)，b 在 lambda 作用域内未声明 → C 编译失败。
func TestLambdaReturnCleanupStopsAtLambdaBoundary(t *testing.T) {
	prog := parse(`
class Box {
    v: i64
    constructor(i64 x) { self.v = x }
    fn get() i64 { return self.v }
}
fn main() {
    Box b = Box(7)
    auto add = fn(x: i64, y: i64) i64 { return x + y }
    i64 r = add(1, 2)
    i64 v = b.get()
}
`)
	sa := sema.NewSemanticAnalyzer()
	sa.Analyze(prog)
	cg := NewCodeGenerator(config.DefaultConfig())
	cg.Generate(prog)
	if cg.HasErrors() {
		t.Fatal(cg.Errors())
	}
	lambda := strings.Join(cg.lambdaDefinitions, "\n")
	if strings.Contains(lambda, "deepfree_Box(b)") || strings.Contains(lambda, "survivor_free(b)") {
		t.Fatalf("lambda body must not reclaim outer variable b:\n%s", lambda)
	}
}

// 回归：closure<...> 类型比较忽略参数两端空格；否则 lambda 传给
// closure<i64, i64, i64> 形参会误报 arg_type_mismatch。
func TestClosureTypeWhitespaceCompatibility(t *testing.T) {
	prog := parse(`
fn apply(closure<i64, i64, i64> f, i64 a, i64 b) i64 {
    return f(a, b)
}
fn main() {
    auto mul = fn(x: i64, y: i64) i64 { return x * y }
    i64 r = apply(mul, 6, 7)
}
`)
	sa := sema.NewSemanticAnalyzer()
	sa.Analyze(prog)
	if sa.ErrorCollector().HasErrors() {
		t.Fatalf("sema: %v", sa.ErrorCollector().Errors())
	}
	cg := NewCodeGenerator(config.DefaultConfig())
	cg.Generate(prog)
	if cg.HasErrors() {
		t.Fatal(cg.Errors())
	}
}

// 回归：class 方法内 match self.dir 必须生成限定 case（Dir_Kind_Up），
// 否则 C 侧 case Up 未声明。
func TestEnumMatchInClassMethodUsesQualifiedLabels(t *testing.T) {
	prog := parse(`
enum Dir { Up, Right, Down, Left }
class Mover {
    dir: Dir
    constructor() { self.dir = Dir.Up }
    fn turn() {
        match self.dir {
            Up => { self.dir = Dir.Right },
            Right => { self.dir = Dir.Down },
            Down => { self.dir = Dir.Left },
            Left => { self.dir = Dir.Up }
        }
    }
}
fn main() {
    Mover m = Mover()
    m.turn()
}
`)
	sa := sema.NewSemanticAnalyzer()
	sa.Analyze(prog)
	cg := NewCodeGenerator(config.DefaultConfig())
	out := cg.Generate(prog)
	if cg.HasErrors() {
		t.Fatal(cg.Errors())
	}
	if !strings.Contains(out, "case Dir_Kind_Up:") {
		t.Fatalf("match label must be qualified, generated:\n%s", out)
	}
	if strings.Contains(out, "case Up:") {
		t.Fatalf("unqualified enum case leaked, generated:\n%s", out)
	}
}

// 回归：字符串方法链 s.trim().to_upper() 必须映射到
// string_to_upper(string_trim(s))，而不是不存在的 Object_trim。
func TestStringMethodChainLowersToStdFunctions(t *testing.T) {
	src := `
fn main() {
    String s = "  kaula  "
    String u = s.trim().to_upper()
}
`
	prog := parse(src)
	sa := sema.NewSemanticAnalyzer()
	sa.Analyze(prog)
	cg := NewCodeGenerator(config.DefaultConfig())
	cg.SetStdlibConfig(&stdlib.StdlibConfig{
		Modules: map[string]stdlib.Module{
			"std.string": {
				Header: "string/string.h",
				Functions: map[string]stdlib.Function{
					"string_trim":     {Args: []string{"String"}, Return: "String"},
					"string_to_upper": {Args: []string{"String"}, Return: "String"},
				},
			},
		},
	})
	out := cg.Generate(prog)
	if cg.HasErrors() {
		t.Fatal(cg.Errors())
	}
	if !strings.Contains(out, "string_to_upper(string_trim(s))") {
		t.Fatalf("string method chain not lowered, generated:\n%s", out)
	}
	if strings.Contains(out, "Object_trim") || strings.Contains(out, "Object_to_upper") {
		t.Fatalf("string method fell back to Object_*, generated:\n%s", out)
	}
}

// 回归：class 方法内定义 lambda 时，lambda 的 env typedef/函数定义必须先于
// classImplCode 输出；否则 G_roll 里使用 _kaula_lambda_0_env 时尚未声明。
func TestLambdaInsideClassMethodDefinedBeforeUse(t *testing.T) {
	prog := parse(`
class G {
    pts: i64
    constructor() { self.pts = 0 }
    fn roll() i64 {
        auto r = fn(n: i64) i64 { return n * 2 }
        return r(3)
    }
}
fn main() {
    G g = G()
    i64 r = g.roll()
}
`)
	sa := sema.NewSemanticAnalyzer()
	sa.Analyze(prog)
	cg := NewCodeGenerator(config.DefaultConfig())
	out := cg.Generate(prog)
	if cg.HasErrors() {
		t.Fatal(cg.Errors())
	}
	lambdaAt := strings.Index(out, "_kaula_lambda_0_env")
	methodAt := strings.Index(out, "G_roll(G* self) {")
	if lambdaAt < 0 || methodAt < 0 {
		t.Fatalf("missing lambda/method in generated C (lambda=%d method=%d)", lambdaAt, methodAt)
	}
	if lambdaAt > methodAt {
		t.Fatalf("lambda definition must precede class method body (lambda=%d method=%d)", lambdaAt, methodAt)
	}
}

// 回归：方法 return 不得把 self 当作局部变量回收（self 是借用接收者）。
func TestMethodReturnDoesNotFreeSelf(t *testing.T) {
	prog := parse(`
class G {
    pts: i64
    constructor() { self.pts = 0 }
    fn get() i64 { return self.pts }
}
fn main() {
    G g = G()
    i64 v = g.get()
}
`)
	sa := sema.NewSemanticAnalyzer()
	sa.Analyze(prog)
	cg := NewCodeGenerator(config.DefaultConfig())
	out := cg.Generate(prog)
	if cg.HasErrors() {
		t.Fatal(cg.Errors())
	}
	for _, bad := range []string{"survivor_free(self)", "deepfree_G(self)"} {
		if strings.Contains(out, bad) {
			t.Fatalf("method return must not reclaim self (%s):\n%s", bad, out)
		}
	}
}
