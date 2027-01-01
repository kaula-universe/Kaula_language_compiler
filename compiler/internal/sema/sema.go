package sema

import (
	"bytes"
	"encoding/json"
	"fmt"
	"kaula/internal/ast"
	"kaula/internal/astutil"
	"kaula/internal/comptime"
	"kaula/internal/core"
	"kaula/internal/errors"
	"kaula/internal/stdlib"
	"kaula/internal/symbol"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

type SemanticAnalyzer struct {
	symbolTable        *symbol.SymbolTable
	scope              int
	errorCollector     *errors.ErrorCollector
	currentFunction    *ast.FunctionStatement
	sorGlobalEnabled   bool // 全局 SOR 模式（--sor 标志）
	program            *ast.Program
	stdlibConfig       *stdlib.StdlibConfig
	genericStack       []*ast.FunctionStatement
	typeConstraints    map[string][]string
	exportedSymbols    map[string]bool
	treeManager        *core.TreeManager
	prefixManager      *core.PrefixManager
	rootTreeFound      bool
	source             string                         // 源码用于错误上下文
	prefixSymbolTables map[string]*symbol.SymbolTable // 前缀名 -> 前缀符号表
	// analyzingPrefixes 正在分析中的 prefix 语句（指针识别，防止自我调用时无限递归）
	analyzingPrefixes        map[*ast.PrefixStatement]bool
	currentPrefixTable       *symbol.SymbolTable          // 当前 @前缀块 的符号表
	comptime                 *comptime.Evaluator          // 编译期表达式评估器
	importedModules          map[string]bool              // 记录实际导入的模块
	thirdPartyTypeSet        map[string]bool              // 第三方库签名中的类型名缓存（lazy 构建）
	funcReturnTypes          map[string]string            // 函数名 -> 返回类型（用于调用表达式类型推断）
	arrayLens                map[string]int               // 数组变量名 -> 元素个数（用于 spend 全集证明）
	localImportFuncs         map[string]bool              // 本地 import 的 pub 函数名
	localImportReturnTypes   map[string]string            // 本地 import 的 pub 函数名 -> 返回类型（跨文件调用推断）
	localModuleFuncs         map[string]bool              // 本地 import 模块的全部函数名(含非 pub, 导出检查用)
	localModuleFuncsByModule map[string]map[string]bool   // 本地 import 模块名 -> 该模块全部函数名(限定调用检查用)
	localPubVars             map[string]bool              // 本地 import / export 的变量名（跨文件变量引用）
	localPubTypes            map[string]*LocalPubTypeInfo // 本地 import 的类型定义（class 含完整定义）
	inElseIfChain            bool                         // 当前是否在 else-if 链的内层分支 (避免重复的 match 建议警告)
	comptimeDepth            int                          // 嵌套进入 comptime(...) 的层数；shape_of 等仅 comptime 可用的内建据此判定
	usedFunctions            map[string]bool              // 被调用的顶层函数名(unused-function 检查用)
	libraryMode              bool                         // 库文件分析模式(跳过 unused-function 检查)
	freestanding             bool                         // 裸机模式（--freestanding / --wasm）：托管 std 运行时不可用
	localModuleTypes         map[string]bool              // 本地 import 文件的类型名(class/struct, 跨文件可见)
	adoptTypes               map[string]bool              // 套用类型名集合（adopt 声明的类型）
	transparentAdopt         map[string]bool              // 标记 #[transparent] 的套用类型（可比较/可运算）
	adoptUnderlying          map[string]string            // 套用类型名 → 底层类型表达式（如 "c::size_t"、"i64"）
	typeAliasUnderlying      map[string]string            // 普通类型别名名 → 底层类型表达式（用于类型比较/可调用判定）
	mustUseLocals            map[string]*mustUseLocal     // L1/L2: 非 := 绑定的 Result 值，函数末尾检查是否被消费

	// 本地 import 文件里的前缀定义（跨文件可见）。
	// 主程序的 AST 不含被导入文件的语句，查不到就是"静默丢掉整段 @展开"，
	// 因此由 CLI（collectLocalPrefixDefs）收集后注入。
	localPrefixStmts map[string]*ast.PrefixStatement   // prefix Name { ... } 语句
	localPrefixFuncs map[string]*ast.FunctionStatement // #[prefix] / #[prefix,tree] 函数

	// 结构宏（前缀模板）改写栈：自内向外查找 $参数 与「跨层 $""直引」绑定。
	// 顶层分析某个 @调用时压入一层，嵌套展开（前缀体内再 @另一个前缀）自然叠加。
	macroBindings []*MacroScope

	// 顶层 struct 声明索引：struct 字段存在性校验（no_such_field）查表用。
	// 旧实现没有这张表，访问 p.zzz 时 sema 不报错，漏到 clang 才报
	// "'Point' has no member named 'zzz'"。
	structDecls map[string]*ast.StructStatement
	// 顶层 class 声明索引：与 classFieldType 配合，集中避免重复扫 AST。
	classDecls map[string]*ast.ClassStatement

	// 有界指针（Extent-Tracked Raw Pointers）：分配点常量字节数换算的
	// 元素容量（extent），见 pointer_extent.go。
	// local 在每个函数体分析开始时清空（防跨函数同类名污染）；global
	// 在第一遍顶层声明处登记、全程有效。
	pointerExtentsLocal  map[string]int
	pointerExtentsGlobal map[string]int

	// ptrIntTaint 指针→整数 round-trip 污点追踪：`i64 addr = as<i64>(p)` 把
	// 指针打平成整数，再 `i32* q = as<i32*>(addr)` 转回时会绕过 extent 护栏。
	// 记录「整数变量名 → 源指针名 + 是否被算术污染」，见 pointer_extent.go。
	// local 随函数体清空（与 pointerExtentsLocal 一致）；global 顶层登记。
	ptrIntTaintLocal  map[string]ptrIntTaint
	ptrIntTaintGlobal map[string]ptrIntTaint

	// varIntervals 值域追踪（interval / constant propagation）：局部变量名 →
	// 编译期已知的整数区间 [lo, hi]。仅在「声明即整数表达式」且此后未被任何
	// 赋值/取地址触碰时有效；任何赋值（含复合赋值）或取地址都会删除该名字。
	// 函数作用域，在 analyzeFunctionBody 开始时清空（与 pointerExtentsLocal
	// 一致，防跨函数同名污染）。用于把 p[idx] 的变量索引推导为编译期区间，
	// 从而在 --release 下同样拦截越界（含负数索引，见 checkPointerIndexBounds）。
	varIntervals map[string]intInterval

	// 前端严格化（redeclaration / missing_return）：块路径跟踪。
	// Kaula 的 if/while/for 体不创建新符号表作用域（变量函数内全程可见），
	// 仅靠符号表无法区分「同一可见作用域重复声明」（必须报错）和「兄弟控制流块
	// 各自声明同名变量」（C 块作用域下合法，保持警告）。blockPath 是当前正在
	// 分析的语句块 id 栈；declBlocks 记录每个名字最近一次声明所在的块路径，
	// 覆盖语义与 symbolTable.AddSymbol 一致。
	blockCounter int
	blockPath    []int
	declBlocks   map[string][]int

	// 表达式级宏（#[prefix] fn）的"宏值语句"：函数体最后一条表达式语句就是
	// 宏的返回值（教程《前缀系统》§表达式级宏）。分析该函数体期间指向它，
	// 使 ExpressionStatement 分支跳过 unused_value 警告——该表达式的结果
	// 并非被丢弃，而是作为 @调用点的值参与外层表达式。
	prefixValueStmt ast.Statement

	// matchValueDepth > 0 表示正在分析 match 分支体：分支里的裸表达式是
	// match 的值（`auto x = match(v) { 1 => "one", _ => "many" }`），不是
	// 被丢弃的语句，跳过 unused_value 误报。
	matchValueDepth int
}

// MacroScope 前缀展开期的一层绑定环境（语义分析侧）。
//
// Params  : $参数 → 已绑定的表达式（实参或默认值），供分析实参/默认值时解析。
// Declared: 本层前缀声明过的全部 $参数名（用于"只在 @前缀块 中可用"的判定）。
// Frees   : 直引名 → 调用点可见的实际变量名（跨层传递 `$x` 时使用）。
type MacroScope struct {
	Params   map[string]ast.Expression
	Declared map[string]bool
	Frees    map[string]string
}

// pushMacroScope 压入一层前缀绑定环境
func (sa *SemanticAnalyzer) pushMacroScope(scope *MacroScope) {
	if scope == nil {
		scope = &MacroScope{}
	}
	if scope.Params == nil {
		scope.Params = map[string]ast.Expression{}
	}
	if scope.Declared == nil {
		scope.Declared = map[string]bool{}
	}
	if scope.Frees == nil {
		scope.Frees = map[string]string{}
	}
	sa.macroBindings = append(sa.macroBindings, scope)
}

// popMacroScope 弹出最内层前缀绑定环境
func (sa *SemanticAnalyzer) popMacroScope() {
	if n := len(sa.macroBindings); n > 0 {
		sa.macroBindings = sa.macroBindings[:n-1]
	}
}

// lookupMacroParam 自内向外查找 $参数 绑定
func (sa *SemanticAnalyzer) lookupMacroParam(name string) (ast.Expression, bool) {
	for i := len(sa.macroBindings) - 1; i >= 0; i-- {
		if e, ok := sa.macroBindings[i].Params[name]; ok && e != nil {
			return e, true
		}
	}
	return nil, false
}

// macroDeclaresParam 判断某个外层前缀是否声明了该 $参数
func (sa *SemanticAnalyzer) macroDeclaresParam(name string) bool {
	for i := len(sa.macroBindings) - 1; i >= 0; i-- {
		if sa.macroBindings[i].Declared[name] {
			return true
		}
	}
	return false
}

// lookupMacroFree 自内向外查找直引名的调用点实际变量名
func (sa *SemanticAnalyzer) lookupMacroFree(name string) (string, bool) {
	for i := len(sa.macroBindings) - 1; i >= 0; i-- {
		if v, ok := sa.macroBindings[i].Frees[name]; ok && v != "" {
			return v, true
		}
	}
	return "", false
}

// SetLocalModuleTypes 注册本地 import 文件的类型名(class/struct), 使跨文件类型可见
func (sa *SemanticAnalyzer) SetLocalModuleTypes(types map[string]bool) {
	sa.localModuleTypes = types
}

// SetLibraryMode 标记当前分析的是库文件(import 的 .kl), 跳过 unused-function 检查
func (sa *SemanticAnalyzer) SetLibraryMode(mode bool) {
	sa.libraryMode = mode
}

// SetFreestanding 标记本次编译是裸机模式（--freestanding，或 --wasm 隐式启用）。
// 裸机链接路径没有托管 std 运行时，部分语言特性必须在前端就拒绝，
// 不能放行到链接期才以 undefined symbol 的形式暴露。
func (sa *SemanticAnalyzer) SetFreestanding(v bool) {
	sa.freestanding = v
}

// SetLocalImportFuncs 注册本地 import 的 pub 函数（跨文件调用）
func (sa *SemanticAnalyzer) SetLocalImportFuncs(funcs map[string]bool) {
	sa.localImportFuncs = funcs
}

// SetLocalImportReturnTypes 注册本地 import 的 pub 函数返回类型映射。
//
// 为什么需要它：inferExpressionType 对裸名调用查 funcReturnTypes，那里只有
// 「本文件」函数——本地 import 的函数定义在别的 AST 里，查不到返回 ""。
// 空返回类型流入 if/while 条件推断 → condition_type 误报；流入赋值推断 →
// 靠目标类型兜底掩盖。零参函数（如 `fn flag() -> bool`）尤其暴露：无实参
// 类型可借，条件位置直接报错。
func (sa *SemanticAnalyzer) SetLocalImportReturnTypes(m map[string]string) {
	sa.localImportReturnTypes = m
}

// SetLocalModuleFuncs 注册本地 import 模块的全部函数名（导出检查用）
// 调用存在于被 import 模块但非 pub 的函数时, 报"未导出"错误
func (sa *SemanticAnalyzer) SetLocalModuleFuncs(funcs map[string]bool) {
	sa.localModuleFuncs = funcs
}

// SetLocalModuleFuncsByModule 注册本地 import 模块名 -> 函数名映射（限定调用检查用）
func (sa *SemanticAnalyzer) SetLocalModuleFuncsByModule(funcs map[string]map[string]bool) {
	sa.localModuleFuncsByModule = funcs
}

// SetLocalPubVars 注册本地 import / export 的变量名（跨文件变量引用）
func (sa *SemanticAnalyzer) SetLocalPubVars(vars map[string]bool) {
	sa.localPubVars = vars
}

// LocalPubTypeInfo 本地 import 的类型信息（与 cmd/kaulac 中收集器定义对应）。
type LocalPubTypeInfo struct {
	Kind  string
	Class *ast.ClassStatement
}

// SetLocalPubTypes 注册本地 import 的类型定义（跨文件类型引用）。
func (sa *SemanticAnalyzer) SetLocalPubTypes(types map[string]*LocalPubTypeInfo) {
	sa.localPubTypes = types
}

// NewSemanticAnalyzer 创建一个新的语义分析器
// SetSOREnabled 设置是否启用全局 SOR 模式（--sor 标志）
func (sa *SemanticAnalyzer) SetSOREnabled(enabled bool) {
	sa.sorGlobalEnabled = enabled
}

// isFunctionSOR 判断当前函数是否启用了 SOR
// 优先级：--sor 全局标志 > conc fn > #[sor] 函数注解
//
// conc fn 恒定视为 SOR 开启：Frame 要让局部变量跨 suspend 点存活，
// 这正是所有权系统该覆盖的生命周期问题。不开的话 conc fn 只能靠
// conc.AnalyzeBody 单独决定 Frame 形状，跨挂起点的存活变量无人校验。
// 该判定只影响 conc fn 自身的函数体 —— 同一程序里的普通函数不受影响，
// 因此不会把无关代码拖进所有权检查（SOR 错误是致命的）。
func (sa *SemanticAnalyzer) isFunctionSOR() bool {
	if sa.sorGlobalEnabled {
		return true
	}
	if sa.currentFunction != nil {
		if sa.currentFunction.SOREnabled || sa.currentFunction.IsConcurrent {
			return true
		}
	}
	return false
}

func NewSemanticAnalyzer() *SemanticAnalyzer {
	errorCollector := errors.NewErrorCollector()
	return NewSemanticAnalyzerWithConfig("kaula/stdlib.json", errorCollector)
}

// NewSemanticAnalyzerWithConfig 使用指定配置文件和错误收集器创建语义分析器
func NewSemanticAnalyzerWithConfig(configPath string, errorCollector *errors.ErrorCollector) *SemanticAnalyzer {
	globalSymbolTable := symbol.NewSymbolTable(nil, "global")

	globalSymbolTable.AddSymbol("std", "any", false, "global", 0, 0)
	globalSymbolTable.AddSymbol("std.io", "any", false, "global", 0, 0)
	globalSymbolTable.AddSymbol("std.prefix", "any", false, "global", 0, 0)

	// 并发句柄类型：`Handle h = spawn f(x)`
	//
	// spawn 的结果类型是内核的 KaulaHandle（见 src/concurrency/kaula_conc_task.h）。
	// 这里登记成内置类型，使 `auto h = spawn ...` 也能推出类型 ——
	// 否则 spawn 的类型推导无处可去（"cannot deduce type"）。
	globalSymbolTable.AddSymbol("Handle", "Handle", false, "global", 0, 0)
	globalSymbolTable.AddSymbol("handle", "Handle", false, "global", 0, 0)

	stdlibConfig, err := stdlib.LoadStdlibConfig(configPath)
	if err == nil && stdlibConfig != nil {
		// 只添加模块名，不自动添加函数
		// 函数必须通过显式 import 导入
		for moduleName := range stdlibConfig.Modules {
			globalSymbolTable.AddSymbol(moduleName, "module", false, "global", 0, 0)
		}
	} else {
		// stdlib.json 加载失败：不注册任何裸名。语言没有内置裸名——
		// println/print 一律要求限定形式 std.io.println / std.io.print，
		// 裸名调用会得到 undefined_function + 限定名建议（libQualifiedHint）。
		// 加载失败属于环境错误，留待调用方报告，而不是用 any 兜底掩盖。
	}

	// 编译器内置（F12）：assert(cond) 由 codegen 直接生成——测试模式绑定
	// 测试 runner 的失败记录，普通模式失败即 exit(1)；两种模式均无需 import
	// 类型注册为 "function"（而非历史 any 兜底），使 assert(...) 的调用合法
	// 化（codegen 特判生成），同时确保它不是一个可用于赋值的 any 值。
	globalSymbolTable.AddSymbol("assert", "function", false, "global", 0, 0)

	return &SemanticAnalyzer{
		symbolTable:          globalSymbolTable,
		scope:                1,
		errorCollector:       errorCollector,
		currentFunction:      nil,
		stdlibConfig:         stdlibConfig,
		genericStack:         make([]*ast.FunctionStatement, 0),
		typeConstraints:      make(map[string][]string),
		exportedSymbols:      make(map[string]bool),
		treeManager:          core.NewTreeManager(),
		prefixManager:        core.NewPrefixManager(),
		rootTreeFound:        false,
		prefixSymbolTables:   make(map[string]*symbol.SymbolTable),
		analyzingPrefixes:    make(map[*ast.PrefixStatement]bool),
		comptime:             nil,
		importedModules:      make(map[string]bool),
		arrayLens:            make(map[string]int),
		adoptTypes:           make(map[string]bool),
		transparentAdopt:     make(map[string]bool),
		adoptUnderlying:      make(map[string]string),
		typeAliasUnderlying:  make(map[string]string),
		declBlocks:           make(map[string][]int),
		pointerExtentsLocal:  make(map[string]int),
		pointerExtentsGlobal: make(map[string]int),
		ptrIntTaintLocal:     make(map[string]ptrIntTaint),
		ptrIntTaintGlobal:    make(map[string]ptrIntTaint),
		varIntervals:         make(map[string]intInterval),
	}
}

// Analyze 分析程序（两遍分析）
func (sa *SemanticAnalyzer) Analyze(program *ast.Program) {
	// 保存 program 引用以便后续查找
	sa.program = program

	// 从 AST 获取源码
	if program != nil {
		sa.source = program.Source
	}

	// 单语句多变量声明（i64 a = 1, b = 2）先展平为独立声明，
	// 使后续符号表/类型检查与逐条声明的处理完全一致（幂等）
	astutil.FlattenDeclarations(program)

	sa.validateNumericSpellings(program)

	sa.comptime = comptime.NewEvaluator()
	sa.usedFunctions = make(map[string]bool)

	// 注册本地 import 的类型（class/struct/enum/interface/type），
	// 使跨文件类型引用通过 isTypeValid / 方法调用 / 字段访问的类型检查
	sa.registerLocalPubTypes()

	// 第一遍：将所有函数和变量添加到符号表（不分析函数体/方法体/构造函数体）
	sa.funcReturnTypes = make(map[string]string)
	for _, stmt := range program.Statements {
		if funcStmt, ok := stmt.(*ast.FunctionStatement); ok {
			sa.funcReturnTypes[funcStmt.Name] = funcStmt.ReturnType
		}
		sa.analyzeStatement(stmt)
	}

	// 第二遍：分析函数体
	for _, stmt := range program.Statements {
		if funcStmt, ok := stmt.(*ast.FunctionStatement); ok {
			sa.analyzeFunctionBody(funcStmt)
		}
		// 第二遍：分析类的方法体和构造函数体
		if classStmt, ok := stmt.(*ast.ClassStatement); ok {
			sa.analyzeClassMembersBody(classStmt)
		}
	}

	// 第三遍: 未使用的顶层函数警告 (clang -Wunused-function)
	if sa.usedFunctions == nil {
		sa.usedFunctions = make(map[string]bool)
	}
	if !sa.libraryMode {
		sa.checkUnusedFunctions(program)
	}
}

// checkUnusedFunctions 检查未使用的顶层函数 (clang -Wunused-function)。
// 排除: main、pub 导出函数、被调用的函数。
func (sa *SemanticAnalyzer) checkUnusedFunctions(program *ast.Program) {
	if program == nil {
		return
	}
	for _, stmt := range program.Statements {
		fnStmt, ok := stmt.(*ast.FunctionStatement)
		if !ok || fnStmt == nil {
			continue
		}
		if fnStmt.Name == "main" || fnStmt.IsPublic {
			continue
		}
		if sa.usedFunctions[fnStmt.Name] {
			continue
		}
		// #[test] 函数由测试 runner 自动调用，不算未使用
		if ast.HasAttribute(fnStmt.Attributes, "test") {
			continue
		}
		sa.errorCollector.AddSemanticWarning(
			fmt.Sprintf("未使用的函数: '%s'", fnStmt.Name),
			fnStmt.Pos.Line, fnStmt.Pos.Column, "unused_function",
			"如果该函数有意保留未使用, 请添加 pub 导出或删除",
		)
	}
}

// analyzeClassMembersBody 分析类方法体和构造函数体（第二遍调用，类符号已注册）
func (sa *SemanticAnalyzer) analyzeClassMembersBody(classStmt *ast.ClassStatement) {
	fmt.Fprintf(os.Stderr, "[SEMA DEBUG] analyzeClassMembersBody: class=%s, %d ctors, %d methods\n",
		classStmt.Name, len(classStmt.Constructors), len(classStmt.Methods))
	// 分析构造函数
	for _, ctor := range classStmt.Constructors {
		oldSymbolTable := sa.symbolTable
		sa.symbolTable = symbol.NewSymbolTable(sa.symbolTable, "constructor_"+classStmt.Name)
		sa.scope++

		// 注册 self：类型为类的指针类型
		sa.symbolTable.AddSymbol("self", classStmt.Name+"*", false, "local", classStmt.Pos.Line, classStmt.Pos.Column)

		// 类字段不再注册为作用域符号：成员必须通过 self.field 显式访问，
		// 以消除参数/局部变量与字段同名的歧义。

		// 注册构造函数参数
		for _, param := range ctor.Params {
			sa.checkVariableShadow(param.Name, classStmt.Pos.Line, classStmt.Pos.Column)
			sa.symbolTable.AddSymbol(param.Name, param.Type, param.Nullable, "parameter", classStmt.Pos.Line, classStmt.Pos.Column)
		}

		// 分析构造函数体
		for _, bodyStmt := range ctor.Body {
			sa.analyzeStatement(bodyStmt)
		}

		// 未使用检查
		sa.checkUnusedSymbols()

		sa.symbolTable = oldSymbolTable
		sa.scope--
	}

	// 分析方法体
	for _, method := range classStmt.Methods {
		oldSymbolTable := sa.symbolTable
		sa.symbolTable = symbol.NewSymbolTable(sa.symbolTable, "method_"+classStmt.Name+"_"+method.Name)
		sa.scope++

		sa.funcReturnTypes[classStmt.Name+"_"+method.Name] = method.ReturnType

		// 注册 self
		sa.symbolTable.AddSymbol("self", classStmt.Name+"*", false, "local", method.Pos.Line, method.Pos.Column)

		// 类字段不再注册为作用域符号：成员必须通过 self.field 显式访问。

		// 注册方法参数
		for _, param := range method.Params {
			sa.checkVariableShadow(param.Name, method.Pos.Line, method.Pos.Column)
			sa.symbolTable.AddSymbol(param.Name, param.Type, param.Nullable, "parameter", method.Pos.Line, method.Pos.Column)
		}

		// 分析方法体
		for _, bodyStmt := range method.Body {
			sa.analyzeStatement(bodyStmt)
		}

		// 未使用检查
		sa.checkUnusedSymbols()

		sa.symbolTable = oldSymbolTable
		sa.scope--
	}
}

// analyzeFunctionBody 只分析函数体（不重复添加符号）
func (sa *SemanticAnalyzer) analyzeFunctionBody(stmt *ast.FunctionStatement) {
	oldSymbolTable := sa.symbolTable
	sa.symbolTable = symbol.NewSymbolTable(sa.symbolTable, "function_"+stmt.Name)
	sa.scope++
	// 有界指针：清空局部容量表（防上一函数/类的同名局部污染；
	// 全局表不受影响）
	sa.pointerExtentsLocal = make(map[string]int)
	sa.ptrIntTaintLocal = make(map[string]ptrIntTaint)
	sa.varIntervals = make(map[string]intInterval)
	// L1/L2 must_use：每个函数独立跟踪 Result 绑定，末尾统一判定。
	sa.mustUseLocals = make(map[string]*mustUseLocal)

	oldFunction := sa.currentFunction
	sa.currentFunction = stmt

	// 处理泛型类型参数
	if stmt.IsGeneric() {
		sa.genericStack = append(sa.genericStack, stmt)
		typeParams := make([]string, 0, len(stmt.TypeParams))
		for _, tp := range stmt.TypeParams {
			typeParams = append(typeParams, tp.Name)
			sa.symbolTable.AddGenericSymbol(tp.Name, "type", []string{tp.Name}, false, "parameter", tp.Pos.Line, tp.Pos.Column)
			if tp.Constraint != "" && tp.Constraint != "any" {
				sa.typeConstraints[tp.Name] = []string{tp.Constraint}
			}
		}
	}

	paramMap := make(map[string]bool)
	for i, param := range stmt.Params {
		if paramMap[param] {
			sa.error(fmt.Sprintf("duplicate parameter %s in function %s", param, stmt.Name), stmt.Pos.Line, stmt.Pos.Column)
		} else {
			paramMap[param] = true
			// 用参数声明的实际类型注册(而非硬编码 void*)
			paramType := "void*"
			if i < len(stmt.ParamTypes) && stmt.ParamTypes[i] != "" {
				paramType = stmt.ParamTypes[i]
			}
			isNullable := false
			if i < len(stmt.ParamNullables) {
				isNullable = stmt.ParamNullables[i]
			}
			sa.checkVariableShadow(param, stmt.Pos.Line, stmt.Pos.Column)
			sa.symbolTable.AddSymbol(param, paramType, isNullable, "parameter", stmt.Pos.Line, stmt.Pos.Column)
		}
	}

	// 顺序扫描函数体: return 之后的语句不可达 (clang -Wunreachable-code)
	reached := true

	/* 前缀函数（`#[prefix] fn Name(...)`）的函数体会被**展开**到调用点，
	 * 里面的 `$参数` 指向前缀参数，不是运行时形参。若按普通函数体分析，
	 * `$参数` 会被当成"越界使用前缀变量"。这里先把 currentPrefixTable 指向
	 * 本前缀的符号表（形参 + 模板体内所有 $引用），分析完再还原。 */
	oldPrefixTable := sa.currentPrefixTable
	var oldPrefixValueStmt ast.Statement
	fnIsPrefix := isPrefixFunction(stmt)
	if fnIsPrefix {
		table := symbol.NewSymbolTable(nil, "prefix_"+stmt.Name)
		for _, param := range stmt.Params {
			if param != "" {
				table.AddSymbol(param, "", false, "prefix_"+stmt.Name, stmt.Pos.Line, stmt.Pos.Column)
			}
		}
		for _, ref := range ast.CollectPrefixParamRefs(stmt.Body) {
			if table.GetSymbol(ref.Name) == nil {
				table.AddSymbol(ref.Name, "", false, "prefix_"+stmt.Name, ref.Pos.Line, ref.Pos.Column)
			}
		}
		sa.currentPrefixTable = table
		sa.prefixSymbolTables[stmt.Name] = table
		// 表达式级宏：函数体最后一条语句若是表达式，它就是宏的返回值
		// （返回类型非 void 的 #[prefix] fn），不是"结果被丢弃"的语句。
		if len(stmt.Body) > 0 {
			if last, ok := stmt.Body[len(stmt.Body)-1].(*ast.ExpressionStatement); ok && last != nil {
				oldPrefixValueStmt = sa.prefixValueStmt
				sa.prefixValueStmt = last
			}
		}
	}
	for _, bodyStmt := range stmt.Body {
		if !reached {
			sa.errorCollector.AddSemanticWarning(
				"不可达代码: return 之后的语句不会执行",
				bodyStmt.GetPosition().Line, bodyStmt.GetPosition().Column, "unreachable_code",
				"删除该语句, 或调整 return 的位置",
			)
		}
		sa.analyzeStatement(bodyStmt)
		if _, isReturn := bodyStmt.(*ast.ReturnStatement); isReturn {
			reached = false
		}
	}
	sa.currentPrefixTable = oldPrefixTable
	sa.prefixValueStmt = oldPrefixValueStmt

	// 前端严格化：missing_return 检查。
	// 非 void 函数必须保证所有执行路径都以 return 结束，否则 codegen 生成的 C
	// 函数末尾落空，返回值未定义（clang 对此只给 -Wreturn-type 警告，
	// 漏到运行期才是真正的坑）。豁免：#[noreturn]（函数本身不返回）、
	// #[test]（测试函数由 runner 收口）、#[prefix]（前缀模板体是宏骨架而非
	// 函数体：表达式级宏的最后一条表达式语句就是宏的返回值（教程《前缀系统》
	// §表达式级宏），赋值结尾的骨架由 codegen 的直译规则处理——该 C 函数
	// 只是"前缀也能当普通函数调用"的兼容壳，真实调用一律走宏展开）。
	ret := strings.TrimSpace(stmt.ReturnType)
	if ret != "" && ret != "void" &&
		!ast.HasAttribute(stmt.Attributes, "noreturn") &&
		!ast.HasAttribute(stmt.Attributes, "test") &&
		!fnIsPrefix {
		if !sa.blockDefinitelyReturns(stmt.Body) {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("函数 '%s' 声明返回 %s，但存在不经过 return 的执行路径", stmt.Name, ret),
				stmt.Pos.Line, stmt.Pos.Column, "missing_return",
				"为所有执行路径补充 return 语句；确实无返回值的函数请改返回 void 或标注 #[noreturn]",
			)
		}
	}

	// F10 修复：SOR 原语检查改为仅对显式 #[sor] 注解的函数发出警告
	// 全局 --sor 模式下普通函数不强制要求使用原语，SOR 分析器自动处理
	// 显式 #[sor] 注解的函数如果未使用原语，仅警告（提示用户可能忘记）
	if stmt.SOREnabled && !sa.sorGlobalEnabled {
		if !sa.hasSORPrimitives(stmt.Body) {
			sa.errorCollector.AddWarning(
				fmt.Sprintf("函数 '%s' 标注了 #[sor] 但未使用 SOR 原语 (yield/release/extract)", stmt.Name),
				stmt.Pos.Line, stmt.Pos.Column, "",
				"#[sor] 注解会启用所有权分析，原语是可选的；如不需要可移除注解")
		}
	}

	// 弹出泛型函数栈
	if stmt.IsGeneric() {
		sa.genericStack = sa.genericStack[:len(sa.genericStack)-1]
	}

	// L1/L2：先判定 Result 错误值是否被消费，再跑通用未使用检查。
	// checkResultMustUse 会清掉 mustUseLocals，避免跨函数泄漏。
	sa.checkResultMustUse()

	// 未使用检查(warning): 函数带 #[unused] 注解则整体豁免
	if !ast.HasAttribute(stmt.Attributes, "unused") {
		sa.checkUnusedSymbols()
	}

	sa.currentFunction = oldFunction
	sa.symbolTable = oldSymbolTable
	sa.scope--
}

// analyzeStatement 分析语句
func (sa *SemanticAnalyzer) analyzeStatement(s ast.Statement) {
	if s == nil {
		return
	}
	switch s := s.(type) {
	case *ast.SpendStatement:
		sa.analyzeSpendStatement(s)
	case *ast.PrefixStatement:
		sa.analyzePrefixStatement(s)
	case *ast.TreeStatement:
		sa.analyzeTreeStatement(s)
	case *ast.ObjectStatement:
		sa.analyzeObjectStatement(s)
	case *ast.FunctionStatement:
		// 第一遍只添加函数到符号表，不分析函数体
		if s.IsGeneric() {
			sa.symbolTable.AddGenericSymbol(s.Name, "function", make([]string, 0, len(s.TypeParams)), false, "global", s.Pos.Line, s.Pos.Column)
		} else {
			sa.symbolTable.AddSymbol(s.Name, "function", false, "global", s.Pos.Line, s.Pos.Column)
		}
		// 嵌套函数（定义在函数体内）：注册后立即进入其函数作用域分析函数体，
		// 其作用域链 parent 为外层函数作用域，从而支持 nonlocal 绑定与捕获校验
		if sa.currentFunction != nil {
			sa.analyzeFunctionBody(s)
		}
	case *ast.ClassStatement:
		sa.analyzeClassStatement(s)
	case *ast.InterfaceStatement:
		sa.analyzeInterfaceStatement(s)
	case *ast.StructStatement:
		sa.analyzeStructStatement(s)
	case *ast.EnumStatement:
		sa.analyzeEnumStatement(s)
	case *ast.IfStatement:
		sa.analyzeIfStatement(s)
	case *ast.WhileStatement:
		sa.analyzeWhileStatement(s)
	case *ast.ForInStatement:
		sa.analyzeForInStatement(s)
	case *ast.ReturnStatement:
		sa.analyzeReturnStatement(s)
	case *ast.NonLocalStatement:
		sa.analyzeNonLocalStatement(s)
	case *ast.VariableDeclaration:
		if s == nil {
			return
		}
		if s.IsAuto {
			sa.analyzeAutoDeclaration(s)
		} else if s.IsConst && s.Type == "" {
			sa.analyzeAutoDeclaration(s)
		} else if s.Type != "" {
			sa.analyzeVariableDeclaration(s)
		}
	case *ast.TypeAliasStatement:
		sa.analyzeTypeAliasStatement(s)
	case *ast.ExternStatement:
		if s == nil {
			return
		}
		sa.analyzeExternStatement(s)
	case *ast.ImportStatement:
		sa.analyzeImportStatement(s)
	case *ast.ExportStatement:
		sa.analyzeExportStatement(s)
	case *ast.PackageStatement:
		// package 声明：记录包名，不需要额外分析
		// 包名仅用于语义层面，不影响 C 代码生成
	case *ast.ExpressionStatement:
		if s == nil || s.Expression == nil {
			return
		}
		// 检查是否是前缀调用表达式
		if prefixCall, ok := s.Expression.(*ast.PrefixCallExpression); ok {
			sa.analyzePrefixCallExpression(prefixCall)
			return
		}
		// 裸 $param 是 prefix 参数声明（不是待求值表达式），
		// 仍做分析以保留上下文校验，但不产生 unused-value 警告
		isBarePrefixParam := false
		if id, ok := s.Expression.(*ast.Identifier); ok && id.IsPrefixVar {
			isBarePrefixParam = true
		}
		// 纯值表达式语句(无副作用): 结果未使用警告 (clang -Wunused-value)
		// 表达式级宏（#[prefix] fn）的最后一条表达式语句是宏的返回值，
		// 结果并未被丢弃，跳过该警告。
		if !isBarePrefixParam && s != sa.prefixValueStmt && sa.matchValueDepth == 0 && isPureValueExpression(s.Expression) {
			sa.errorCollector.AddSemanticWarning(
				"表达式结果未使用",
				s.Pos.Line, s.Pos.Column, "unused_value",
				"该表达式没有副作用, 结果被丢弃; 请删除该语句或将其赋值给变量",
			)
		}
		sa.analyzeExpression(s.Expression)
		// L1/L2：错误值必须被消费。`:=` 声明不走这里（它是 VariableDeclaration）。
		// 表达式级宏的返回值语句与 match 值上下文不算丢弃，予以豁免。
		if s != sa.prefixValueStmt && sa.matchValueDepth == 0 {
			sa.warnDiscardedResultExpr(s.Expression, s.Pos)
		}
	case *ast.BlockStatement:
		// 代码块：进入新作用域，分析其中的每条语句
		oldSymbolTable := sa.symbolTable
		sa.symbolTable = symbol.NewSymbolTable(sa.symbolTable, "block")
		sa.pushBlock()
		for _, stmt := range s.Statements {
			sa.analyzeStatement(stmt)
		}
		sa.popBlock()
		sa.symbolTable = oldSymbolTable
	case *ast.YieldStatement:
		sa.analyzeYieldStatement(s)
	case *ast.ReleaseStatement:
		sa.analyzeReleaseStatement(s)
	case *ast.ExtractStatement:
		sa.analyzeExtractStatement(s)
	}
}

// markParameterReferenced 在当前作用域链中查找同名形参并标记为已引用。
// 表达式级宏（#[prefix] fn）的模板体通过 `$name` 引用形参，而前缀变量的
// 解析走 currentPrefixTable，不经过普通标识符的引用标记路径——缺了这一步，
// checkUnusedSymbols 会对只被 `$name` 引用的形参误报 unused_parameter。
// 非 `#[prefix] fn` 语境（prefix 语句宏、@调用点）下找不到形参，为 no-op。
func (sa *SemanticAnalyzer) markParameterReferenced(name string) {
	if sym := sa.symbolTable.GetSymbol(name); sym != nil &&
		(sym.Scope == "parameter" || sym.Scope == "lambda_param") {
		sym.Referenced = true
		sym.Read = true
	}
}

// analyzeImportStatement 分析导入语句
func (sa *SemanticAnalyzer) analyzeImportStatement(stmt *ast.ImportStatement) {
	moduleName := stmt.Module
	if moduleName != "" {
		sa.symbolTable.AddSymbol(moduleName, "module", false, "global", stmt.Pos.Line, stmt.Pos.Column)
	}

	if stmt.Path != "" {
		// 路径导入（import "lib" / import "file"）：
		// 跨文件可调用符号由本地文件收集器注册（funcs 的 pub 函数），
		// 不参与 stdlib/第三方库配置解析
		sa.importedModules[stmt.Path] = true
		return
	}

	// 记录实际导入的模块
	sa.importedModules[moduleName] = true

	if sa.stdlibConfig != nil {
		// 检查是否是标准库模块
		// 支持三种导入格式: `io`、`std.io` 和 `freestanding.io`
		stdlibKey := moduleName
		if !strings.HasPrefix(stdlibKey, "std.") && !strings.HasPrefix(stdlibKey, "freestanding.") {
			stdlibKey = "std." + moduleName
		}

		// 记录标准库模块名
		sa.importedModules[stdlibKey] = true

		if mod, ok := sa.stdlibConfig.Modules[stdlibKey]; ok {
			for funcName := range mod.Functions {
				qualifiedName := fmt.Sprintf("%s.%s", stdlibKey, funcName)
				sa.symbolTable.AddSymbol(qualifiedName, "stdlib_function", false, "global", 0, 0)
			}
			// 注册模块中声明的类型
			for typeName := range mod.Types {
				sa.symbolTable.AddSymbol(typeName, "type", false, "global", 0, 0)
			}
		} else if lib := sa.stdlibConfig.GetThirdPartyLibrary(moduleName); lib != nil {
			// 检查是否是第三方库
			for funcName := range lib.Functions {
				qualifiedName := fmt.Sprintf("%s.%s", moduleName, funcName)
				sa.symbolTable.AddSymbol(qualifiedName, "third_party_function", false, "global", 0, 0)
			}
		} else {
			// 未找到库配置，尝试按需分析 pkglib 中的库
			sa.tryAnalyzeMissingPackage(moduleName)
		}
	}
}

// tryAnalyzeMissingPackage 尝试按需分析 pkglib 中存在但尚未生成配置的库
func (sa *SemanticAnalyzer) tryAnalyzeMissingPackage(moduleName string) {
	if sa.stdlibConfig == nil {
		return
	}
	// 尝试在已知 pkglib 路径中查找该库
	exePath, err := os.Executable()
	if err != nil {
		return
	}
	exeDir := filepath.Dir(exePath)
	pkglibPaths := []string{
		filepath.Join(exeDir, "pkglib"),
		filepath.Join(exeDir, "..", "pkglib"),
		"pkglib",
	}

	for _, pkglibPath := range pkglibPaths {
		libDir := filepath.Join(pkglibPath, moduleName)
		if info, err := os.Stat(libDir); err == nil && info.IsDir() {
			// pkglib 中存在该库目录，但没有配置文件，按需分析
			fmt.Printf("Import '%s' not found in config, auto-analyzing from %s...\n", moduleName, libDir)
			result, analyzeErr := stdlib.AnalyzePackage(libDir)
			if analyzeErr != nil {
				fmt.Printf("Warning: Failed to auto-analyze %s: %v\n", moduleName, analyzeErr)
				return
			}
			if writeErr := result.WriteConfig(libDir); writeErr != nil {
				fmt.Printf("Warning: Failed to write config for %s: %v\n", moduleName, writeErr)
				return
			}

			// 重新加载该库配置到 stdlibConfig
			configFile := filepath.Join(libDir, moduleName+".json")
			data, err := os.ReadFile(configFile)
			if err != nil {
				return
			}
			// 剥离 UTF-8 BOM（json.Unmarshal 不识别 BOM）
			data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
			var libConfig stdlib.ThirdPartyLibrary
			if err := json.Unmarshal(data, &libConfig); err != nil {
				return
			}
			if libConfig.Name == "" {
				libConfig.Name = moduleName
			}

			// 添加到 ThirdParty 列表
			sa.stdlibConfig.ThirdParty = append(sa.stdlibConfig.ThirdParty, libConfig)

			// 注册函数到符号表
			for funcName := range libConfig.Functions {
				qualifiedName := fmt.Sprintf("%s.%s", moduleName, funcName)
				sa.symbolTable.AddSymbol(qualifiedName, "third_party_function", false, "global", 0, 0)
			}
			fmt.Printf("Auto-analyzed and loaded: %s (%d functions)\n", moduleName, len(libConfig.Functions))
			return
		}
	}
}

// analyzeExportStatement 分析导出语句
func (sa *SemanticAnalyzer) analyzeExportStatement(stmt *ast.ExportStatement) {
	// 1. 检查符号是否已存在
	symbol := sa.symbolTable.GetSymbol(stmt.Name)
	if symbol == nil {
		// 符号还未定义，可能是前向声明，先添加到符号表
		sa.symbolTable.AddSymbol(stmt.Name, stmt.Type, false, "exported", stmt.Pos.Line, stmt.Pos.Column)
		return
	}

	// 2. 标记符号为导出
	symbol.Scope = "exported"

	// 3. 添加到导出符号列表
	sa.exportedSymbols[stmt.Name] = true
}

// analyzeSpendStatement 分析spend语句 - 强制消费流全集证明
// 保证：target 的所有元素必须被 call 子句恰好覆盖一次；无法在编译期证明全消费则报错
func (sa *SemanticAnalyzer) analyzeSpendStatement(stmt *ast.SpendStatement) {
	if stmt.Target != nil {
		sa.analyzeExpression(stmt.Target)
	}

	// 1. 解析消费目标：确定元素总数（编译期可知）与消费模式
	count, known, enumName := sa.resolveSpendTarget(stmt.Target)
	enumMode := enumName != ""
	if enumName == "" {
		// 首次出现枚举变体时确定枚举模式
		for _, call := range stmt.Calls {
			if call.IsDefault || call.Index == nil {
				continue
			}
			if id, ok := call.Index.(*ast.Identifier); ok {
				if sym := sa.symbolTable.GetSymbol(id.Name); sym != nil &&
					strings.HasPrefix(sym.Type, "enum_variant:") {
					enumName = strings.TrimPrefix(sym.Type, "enum_variant:")
					enumMode = true
					break
				}
			}
		}
	}

	// 2. 逐个子句：索引合法性 + 唯一性
	used := make(map[int]bool) // 已使用的元素序号（1-based）
	hasDefault := false        // 是否存在兜底子句
	maxIndex := 0
	enumVariantOrder := map[string]int{} // 变体名 -> 序号（1-based）
	if enumName != "" {
		enumStmt := sa.program.FindEnum(enumName)
		if enumStmt != nil {
			for i, v := range enumStmt.Variants {
				enumVariantOrder[v.Name] = i + 1
			}
		}
	}

	for i, call := range stmt.Calls {
		if call.IsDefault {
			if hasDefault {
				sa.errorCollector.AddSemanticError(
					"spend 语句中最多只能有一个 call(default) 子句",
					call.Pos.Line, call.Pos.Column, "spend_multiple_default",
					"删除多余的 call(default) 子句",
				)
			}
			if enumMode {
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("枚举消费模式（%s）必须穷尽所有变体，不允许 call(default)", enumName),
					call.Pos.Line, call.Pos.Column, "spend_default_on_enum",
					"为每个枚举变体编写 call 子句",
				)
			}
			hasDefault = true
		} else {
			sa.analyzeCallIndex(call, enumMode, used, enumVariantOrder, &maxIndex)
		}

		// 分析子句体
		for _, bodyStmt := range call.Body {
			sa.analyzeStatement(bodyStmt)
		}
		// 强制消费流：禁止提前退出（跳过剩余元素消费）
		sa.checkSpendBodyExit(i, len(stmt.Calls), call)
	}

	// 3. 全集覆盖证明
	if enumMode {
		// 枚举模式：所有变体必须被覆盖；不支持带数据的变体
		enumStmt := sa.program.FindEnum(enumName)
		if enumStmt != nil {
			for _, v := range enumStmt.Variants {
				if len(v.FieldTypes) > 0 {
					sa.errorCollector.AddSemanticError(
						fmt.Sprintf("spend 枚举模式暂不支持带数据的变体：%s.%s", enumName, v.Name),
						stmt.Pos.Line, stmt.Pos.Column, "spend_enum_with_data",
						"带数据的枚举请使用 match 表达式",
					)
				}
				idx := enumVariantOrder[v.Name]
				if idx == 0 {
					// 变体序列表在循环后才确定时，回退线性查找
					for i, ev := range enumStmt.Variants {
						if ev.Name == v.Name {
							idx = i + 1
							break
						}
					}
				}
				if !used[idx] {
					sa.errorCollector.AddSemanticError(
						fmt.Sprintf("spend 未穷尽枚举 '%s'：变体 %s 未被消费", enumName, v.Name),
						stmt.Pos.Line, stmt.Pos.Column, "spend_missing_variant",
						fmt.Sprintf("添加 call(%s) 子句", v.Name),
					)
				}
			}
		}
		return
	}

	// 数组模式：1..count 必须全部覆盖
	if known {
		if !hasDefault {
			for i := 1; i <= count; i++ {
				if !used[i] {
					sa.errorCollector.AddSemanticError(
						fmt.Sprintf("spend 未全量消费：元素 %d 未被消费（共 %d 个元素）", i, count),
						stmt.Pos.Line, stmt.Pos.Column, "spend_missing_element",
						fmt.Sprintf("添加 call(%d) 子句，或使用 call(default) 兜底", i),
					)
				}
			}
		}
		if maxIndex > count {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("call 索引 %d 超出元素总数 %d", maxIndex, count),
				stmt.Pos.Line, stmt.Pos.Column, "spend_index_out_of_range",
				"call 索引必须是 1..元素总数 范围内的元素",
			)
		}
	} else {
		// 编译期无法确定元素总数：必须有兜底子句
		if !hasDefault {
			sa.errorCollector.AddSemanticError(
				"spend 目标元素数量无法在编译期确定，必须提供 call(default) 子句",
				stmt.Pos.Line, stmt.Pos.Column, "spend_unknown_count",
				"使用数组字面量目标，或添加 call(default) 兜底子句",
			)
		}
	}
}

// resolveSpendTarget 解析 spend 目标的元素总数与模式
// 返回: (count, known, enumName)；known=true 表示 count 有效；enumName 非空表示枚举模式
func (sa *SemanticAnalyzer) resolveSpendTarget(target ast.Expression) (int, bool, string) {
	switch t := target.(type) {
	case *ast.ArrayLiteral:
		return len(t.Elements), true, ""
	case *ast.Identifier:
		sym := sa.symbolTable.GetSymbol(t.Name)
		if sym == nil {
			return 0, false, ""
		}
		if sa.program.FindEnum(sym.Type) != nil {
			enumStmt := sa.program.FindEnum(sym.Type)
			return len(enumStmt.Variants), true, sym.Type
		}
		if n, ok := sa.arrayLens[t.Name]; ok {
			return n, true, ""
		}
		return 0, false, ""
	default:
		return 0, false, ""
	}
}

// analyzeCallIndex 分析单个 call 子句的索引
func (sa *SemanticAnalyzer) analyzeCallIndex(call *ast.CallClause, enumMode bool, used map[int]bool, enumVariantOrder map[string]int, maxIndex *int) {
	if call.Index == nil {
		return
	}
	sa.analyzeExpression(call.Index)

	switch idx := call.Index.(type) {
	case *ast.IntegerLiteral:
		if enumMode {
			sa.errorCollector.AddSemanticError(
				"枚举消费模式必须使用变体名作为索引（如 call(Red)）",
				call.Pos.Line, call.Pos.Column, "spend_int_on_enum",
				"使用枚举变体名替换整数字面量",
			)
			return
		}
		index := int(idx.Value)
		if index < 1 {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("call 索引 %d 必须 >= 1", index),
				call.Pos.Line, call.Pos.Column, "spend_index_less_than_one",
				"call 索引从 1 开始",
			)
			return
		}
		if used[index] {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("call 索引 %d 重复消费", index),
				call.Pos.Line, call.Pos.Column, "spend_duplicate_index",
				"每个元素只能被消费一次，删除重复的 call 子句",
			)
			return
		}
		used[index] = true
		if index > *maxIndex {
			*maxIndex = index
		}
	case *ast.Identifier:
		sym := sa.symbolTable.GetSymbol(idx.Name)
		if sym == nil || !strings.HasPrefix(sym.Type, "enum_variant:") {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("call 索引 '%s' 必须是整数字面量、枚举变体或 default", idx.Name),
				call.Pos.Line, call.Pos.Column, "spend_invalid_index",
				"使用 call(<数字>) 或 call(<枚举变体>)",
			)
			return
		}
		// 枚举变体索引：定位变体序号
		variantEnum := strings.TrimPrefix(sym.Type, "enum_variant:")
		ordinal := enumVariantOrder[idx.Name]
		if ordinal == 0 {
			// 变体所属枚举尚未解析为枚举模式（首个变体），回退查找
			enumStmt := sa.program.FindEnum(variantEnum)
			if enumStmt != nil {
				for i, v := range enumStmt.Variants {
					if v.Name == idx.Name {
						ordinal = i + 1
						break
					}
				}
			}
		}
		if ordinal == 0 {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("枚举变体 '%s' 未找到", idx.Name),
				call.Pos.Line, call.Pos.Column, "spend_unknown_variant",
				"检查枚举定义",
			)
			return
		}
		if used[ordinal] {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("call(%s) 重复消费", idx.Name),
				call.Pos.Line, call.Pos.Column, "spend_duplicate_index",
				"每个变体只能被消费一次",
			)
			return
		}
		used[ordinal] = true
		if ordinal > *maxIndex {
			*maxIndex = ordinal
		}
	default:
		sa.errorCollector.AddSemanticError(
			"call 索引必须是整数字面量、枚举变体或 default",
			call.Pos.Line, call.Pos.Column, "spend_dynamic_index",
			"spend 的强制消费证明需要静态索引；元素数量编译期未知时请使用 call(default)",
		)
	}
}

// checkSpendBodyExit 检查 call 子句体中的提前退出
// 规则：break/continue 禁止；return 只允许出现在最后一个 call 子句（后面没有未消费元素）
func (sa *SemanticAnalyzer) checkSpendBodyExit(clauseIdx, totalClauses int, call *ast.CallClause) {
	lastClause := clauseIdx == totalClauses-1
	for _, bodyStmt := range call.Body {
		switch s := bodyStmt.(type) {
		case *ast.BreakStatement, *ast.ContinueStatement:
			sa.errorCollector.AddSemanticError(
				"spend 消费流内不允许 break/continue（会跳过剩余元素消费）",
				call.Pos.Line, call.Pos.Column, "spend_early_exit",
				"移除 break/continue；spend 必须消费全部元素后才能退出",
			)
		case *ast.ReturnStatement:
			if !lastClause {
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("call 子句 %d 内不允许 return（会跳过后续元素的消费）", clauseIdx+1),
					s.Pos.Line, s.Pos.Column, "spend_early_return",
					"return 只允许出现在最后一个 call 子句中",
				)
			}
		}
	}
}

// analyzePrefixStatement 分析 prefix 语句
// 注册体内全部 $参数 符号（类型留空：参数在调用点才绑定具体值），
// 并在定义体分析期间把 currentPrefixTable 指向本前缀符号表，
// 使定义体内的 $msg 引用可解析（而不是报"只能在 @前缀块 中使用"）。
func (sa *SemanticAnalyzer) analyzePrefixStatement(stmt *ast.PrefixStatement) {
	/*
	 * 重入保护：`prefix Loop { $v  @Loop(v = $v) }` 这类自我调用会让
	 * analyzePrefixCallExpression 发现"表还没登记"而回头再调本函数，
	 * 于是无限递归，最终以 Go 的 `fatal error: stack overflow` 收场——
	 * 用户既看不到是哪个宏、也不知道问题出在自我调用上。
	 *
	 * 判据用语句指针而不是名字：同名模板在嵌套位置可以重名，但一条
	 * prefix 语句正在被分析这件事是明确的。
	 */
	if sa.analyzingPrefixes[stmt] {
		return
	}
	sa.analyzingPrefixes[stmt] = true
	defer delete(sa.analyzingPrefixes, stmt)

	oldSymbolTable := sa.symbolTable
	sa.symbolTable = symbol.NewSymbolTable(sa.symbolTable, "prefix_"+stmt.Name)
	sa.scope++

	for _, ref := range ast.CollectPrefixParamRefs(stmt.Body) {
		sa.symbolTable.AddSymbol(ref.Name, "", false, "prefix_"+stmt.Name, ref.Pos.Line, ref.Pos.Column)
	}

	/* 符号表先登记再分析体内语句：模板体里可能调用自己（或互相调用），
	 * 调用点会来查这张表。提前登记让那种调用直接拿到参数表，不再回头
	 * 触发一次重复分析。 */
	sa.prefixSymbolTables[stmt.Name] = sa.symbolTable

	oldPrefixTable := sa.currentPrefixTable
	sa.currentPrefixTable = sa.symbolTable
	sa.pushBlock() // prefix 体：块路径跟踪（redeclaration 区分用）
	for _, bodyStmt := range stmt.Body {
		sa.analyzeStatement(bodyStmt)
	}
	sa.popBlock()
	sa.currentPrefixTable = oldPrefixTable

	sa.symbolTable = oldSymbolTable
	sa.scope--
}

// analyzePrefixCallExpression 分析前缀调用表达式：
//  1. 查找前缀定义并收集已声明参数（含模板体内隐式引用的 $参数）；
//  2. 把调用体中的 `name = value` 参数赋值收编进 Params（幂等）；
//  3. 在调用方作用域分析实参，校验未知/缺失参数；
//  4. 切换到前缀符号表后分析剩余调用体（$var 解析到前缀参数）。
func (sa *SemanticAnalyzer) analyzePrefixCallExpression(expr *ast.PrefixCallExpression) {
	// @Name(...) 引用即使用：登记进 usedFunctions，避免 #[prefix] fn
	// 只在表达式级宏调用里被引用却误报 unused_function。
	if sa.usedFunctions != nil && expr.Name != "" {
		sa.usedFunctions[expr.Name] = true
	}
	// 查找前缀定义（与 codegen 一致：前缀函数优先，其次 prefix 语句）
	funcDecl := sa.findFunctionDeclaration(expr.Name)
	if funcDecl != nil {
		annotation := funcDecl.GetAnnotation()
		if annotation != ast.TreeAnnotationPrefix &&
			annotation != ast.TreeAnnotationPrefixTree {
			funcDecl = nil
		}
	}
	var prefixStmt *ast.PrefixStatement
	if funcDecl == nil {
		prefixStmt = sa.findPrefixStatement(expr.Name)
	}
	foundDef := funcDecl != nil || prefixStmt != nil

	/*
	 * 找不到前缀定义：必须报错。
	 *
	 * 前缀是**纯编译期展开**——codegen 遇不到模板时只能整条丢弃
	 * （generatePrefixCallBody 返回空串）。不在这里报错，用户看到的就是
	 * "编译成功、程序少了半截逻辑"，报错位置离根因隔着运行时行为，极难定位。
	 *
	 * 跨文件场景曾经正是如此：sema 只查本文件 AST，被导入文件里的 prefix
	 * 定义查不到 → 这里静默通过 → codegen 也查不到 → `@Trace(...)` 无声消失。
	 * 现在两侧都注入了被导入文件的定义（SetLocalExternalPrefixes），
	 * 查不到就是真的没定义。
	 */
	if !foundDef {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("未定义的前缀: '%s'", expr.Name),
			expr.Pos.Line,
			expr.Pos.Column,
			"undefined_prefix",
			"前缀必须先用 `prefix Name { ... }` 或 `#[prefix] fn Name(...)` 定义；跨文件使用时确认已 import 定义所在文件，且定义带 pub",
		)
		// 实参与调用体仍继续分析：它们自身可能还有类型错误，
		// 一并报出比"只报未定义前缀"更有用。
		for _, paramValue := range expr.Params {
			if paramValue != nil {
				sa.analyzeExpression(paramValue)
			}
		}
		for _, bodyStmt := range expr.Body {
			sa.analyzeStatement(bodyStmt)
		}
		return
	}

	// 已声明参数：前缀函数形参 + 模板体内全部 $参数（声明与引用）
	declared := make(map[string]bool)
	if funcDecl != nil {
		for _, param := range funcDecl.Params {
			declared[param] = true
		}
		for name := range ast.DeclaredPrefixParams(funcDecl.Body) {
			declared[name] = true
		}
	} else if prefixStmt != nil {
		for name := range ast.DeclaredPrefixParams(prefixStmt.Body) {
			declared[name] = true
		}
	}

	// 调用体中的 `name = value` 收编为参数绑定（codegen 侧复用同一辅助，幂等）
	if foundDef {
		expr.CollectBodyParams(declared)
	}

	// 实参在调用方作用域中分析（可能引用外层前缀的 $变量）
	for _, paramValue := range expr.Params {
		if paramValue != nil {
			sa.analyzeExpression(paramValue)
		}
	}

	if foundDef {
		// 未知参数校验
		unknown := make([]string, 0, len(expr.Params))
		for name := range expr.Params {
			if !declared[name] {
				unknown = append(unknown, name)
			}
		}
		sort.Strings(unknown)
		for _, name := range unknown {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("前缀 '%s' 未声明参数: '%s'", expr.Name, name),
				expr.Pos.Line,
				expr.Pos.Column,
				"undefined_prefix_param",
				"参数名必须与前缀定义体内的 $参数 一致",
			)
		}

		// 缺失参数校验（容错：只校验表达式中引用且无默认值的参数，
		// 遍历不到的引用按漏报处理，不会误报）
		//
		// prefix 语句与 #[prefix] fn 两种形式统一用 RequiredPrefixParams：
		// 前者 body 里的 `$param` 声明/引用，后者 body 里的 `$param` 引用。
		// #[prefix] fn 的显式形参 tree(...)/struct(...) 约束已被 parser 收编为
		// Attributes（不是运行时形参，不进入 Params），故不参与必填校验；
		// 其余形参在 body 里以 $param 引用，恰好被 RequiredPrefixParams 覆盖。
		// 形参声明了但 body 从未 $引用 的，展开结果不依赖它，按漏报不误报。
		var requiredBody []ast.Statement
		if prefixStmt != nil {
			requiredBody = prefixStmt.Body
		} else if funcDecl != nil {
			requiredBody = funcDecl.Body
		}
		if requiredBody != nil {
			provided := make(map[string]bool, len(expr.Params))
			for name := range expr.Params {
				provided[name] = true
			}
			for _, name := range ast.RequiredPrefixParams(requiredBody) {
				if !provided[name] {
					sa.errorCollector.AddSemanticError(
						fmt.Sprintf("前缀 '%s' 缺少参数: '%s'", expr.Name, name),
						expr.Pos.Line,
						expr.Pos.Column,
						"missing_prefix_param",
						fmt.Sprintf("调用时通过 %s = ... 绑定 $%s", name, name),
					)
				}
			}
		}
	}

	// 前缀符号表：使调用体内的 $var 解析到前缀参数
	prefixTable := sa.prefixSymbolTables[expr.Name]
	if prefixTable == nil {
		if prefixStmt != nil {
			// 前缀定义尚未分析（例如定义出现在调用之后的顶层），补一次分析
			sa.analyzePrefixStatement(prefixStmt)
			prefixTable = sa.prefixSymbolTables[expr.Name]
		} else if funcDecl != nil {
			// 前缀函数：按声明参数构造符号表
			prefixTable = symbol.NewSymbolTable(nil, "prefix_"+expr.Name)
			for name := range declared {
				prefixTable.AddSymbol(name, "", false, "prefix_"+expr.Name, expr.Pos.Line, expr.Pos.Column)
			}
		}
	}

	// 结构宏绑定环境：$参数 的绑定载荷是实参 AST（与 codegen 一致）。
	// 内层展开时外层的 $参数 依然可查（$fwd = $x 这类转发在嵌套模板里成立）。
	scope := &MacroScope{Params: map[string]ast.Expression{}, Declared: declared}
	if prefixStmt != nil {
		for _, d := range ast.DefaultPrefixParams(prefixStmt.Body) {
			if _, bound := expr.Params[d.Name]; !bound && d.Value != nil {
				scope.Params[d.Name] = d.Value
			}
		}
	}
	for name, value := range expr.Params {
		if value != nil {
			scope.Params[name] = value
		}
	}
	sa.pushMacroScope(scope)
	defer sa.popMacroScope()

	oldPrefixTable := sa.currentPrefixTable
	if prefixTable != nil {
		sa.currentPrefixTable = prefixTable
	}
	for _, bodyStmt := range expr.Body {
		sa.analyzeStatement(bodyStmt)
		if funcDecl != nil {
			sa.checkPrefixVariableShadowing(bodyStmt, declared)
		}
	}
	sa.currentPrefixTable = oldPrefixTable
}

// findPrefixStatement 递归查找 prefix 语句（与 codegen 的查找方式一致，
// 覆盖定义在函数体等嵌套位置的情况）
func (sa *SemanticAnalyzer) findPrefixStatement(name string) *ast.PrefixStatement {
	if sa.program != nil {
		if stmt := findPrefixInStmts(sa.program.Statements, name); stmt != nil {
			return stmt
		}
	}
	if sa.localPrefixStmts != nil {
		if stmt, ok := sa.localPrefixStmts[name]; ok {
			return stmt
		}
	}
	return nil
}

func findPrefixInStmts(stmts []ast.Statement, name string) *ast.PrefixStatement {
	for _, stmt := range stmts {
		switch s := stmt.(type) {
		case *ast.PrefixStatement:
			if s.Name == name {
				return s
			}
		case *ast.FunctionStatement:
			if r := findPrefixInStmts(s.Body, name); r != nil {
				return r
			}
		case *ast.IfStatement:
			if r := findPrefixInStmts(s.Body, name); r != nil {
				return r
			}
			if r := findPrefixInStmts(s.Else, name); r != nil {
				return r
			}
		case *ast.WhileStatement:
			if r := findPrefixInStmts(s.Body, name); r != nil {
				return r
			}
		}
	}
	return nil
}

// checkPrefixVariableShadowing 检查前缀调用体内的变量遮蔽
func (sa *SemanticAnalyzer) checkPrefixVariableShadowing(stmt ast.Statement, prefixParams map[string]bool) {
	if stmt == nil {
		return
	}

	switch s := stmt.(type) {
	case *ast.VariableDeclaration:
		// 检查变量名是否与前缀参数相同
		if prefixParams[s.Name] {
			sa.errorCollector.AddSemanticWarning(
				fmt.Sprintf("variable '%s' shadows prefix parameter with same name - use explicit $%s to disambiguate if intended", s.Name, s.Name),
				s.Pos.Line,
				s.Pos.Column,
				"prefix_shadowing",
				"prefix variable with same name",
			)
		}

		// 递归检查初始化表达式
		if s.Value != nil {
			sa.checkExpressionForShadowing(s.Value, prefixParams)
		}

	case *ast.ExpressionStatement:
		if s.Expression != nil {
			sa.checkExpressionForShadowing(s.Expression, prefixParams)
		}

	case *ast.PrefixRepeatStmt:
		// 语句重复占位 `$( <语句> ),*`：片段内的 `$参数` 与局部名同样参与遮蔽检查
		for _, stmt := range s.Body {
			sa.checkPrefixVariableShadowing(stmt, prefixParams)
		}

	case *ast.PrefixVarArgDecl:
		// 匹配声明 `$( $x ),*`：无语句子节点
	}
}

// checkExpressionForShadowing 检查表达式中的变量引用
func (sa *SemanticAnalyzer) checkExpressionForShadowing(expr ast.Expression, prefixParams map[string]bool) {
	if expr == nil {
		return
	}

	switch e := expr.(type) {
	case *ast.Identifier:
		// 检查是否使用了 $ 前缀但没有 $
		if prefixParams[e.Name] && !e.IsPrefixVar {
			sa.errorCollector.AddSemanticWarning(
				fmt.Sprintf("identifier '%s' matches prefix parameter but not using $ prefix - did you mean $%s?", e.Name, e.Name),
				e.Pos.Line,
				e.Pos.Column,
				"missing_prefix_var",
				"use $ prefix to access prefix variable",
			)
		}

	case *ast.CallExpression:
		for _, arg := range e.Args {
			sa.checkExpressionForShadowing(arg, prefixParams)
		}

	case *ast.BinaryExpression:
		sa.checkExpressionForShadowing(e.Left, prefixParams)
		sa.checkExpressionForShadowing(e.Right, prefixParams)

	case *ast.PrefixRepeatExpr:
		// 表达式重复占位 `$( <表达式> ),*`：片段参与遮蔽检查
		sa.checkExpressionForShadowing(e.Fragment, prefixParams)

	case *ast.PrefixCallExpression:
		// 位置实参（变参宏）参与遮蔽检查
		for _, arg := range e.VarArgs {
			sa.checkExpressionForShadowing(arg, prefixParams)
		}
	}
}

// SetLocalExternalPrefixes 注册本地 import 文件中的前缀定义（跨文件可见）。
// stmts: prefix 语句；funcs: #[prefix]/#[prefix,tree] 函数。
// 本文件同名的定义优先，注入的定义只作兜底（与 codegen 的查找顺序一致）。
func (sa *SemanticAnalyzer) SetLocalExternalPrefixes(stmts map[string]*ast.PrefixStatement, funcs map[string]*ast.FunctionStatement) {
	sa.localPrefixStmts = stmts
	sa.localPrefixFuncs = funcs
}

// findFunctionDeclaration 查找函数声明。本地查不到时回落到 import 文件里的
// 同名函数（仅供前缀模板查找；普通调用点的解析仍由 localImportFuncs 负责）。
func (sa *SemanticAnalyzer) findFunctionDeclaration(name string) *ast.FunctionStatement {
	if sa.program != nil {
		for _, stmt := range sa.program.Statements {
			if fnStmt, ok := stmt.(*ast.FunctionStatement); ok {
				if fnStmt.Name == name {
					return fnStmt
				}
			}
		}
	}
	if sa.localPrefixFuncs != nil {
		if fn, ok := sa.localPrefixFuncs[name]; ok {
			return fn
		}
	}
	return nil
}

// analyzeTreeStatement 分析 tree 语句
func (sa *SemanticAnalyzer) analyzeTreeStatement(stmt *ast.TreeStatement) {
	annotation := stmt.GetAnnotation()

	if annotation == ast.TreeAnnotationRoot || annotation == ast.TreeAnnotationRootTree {
		sa.analyzeRootTree(stmt)
	} else if annotation == ast.TreeAnnotationPrefix || annotation == ast.TreeAnnotationPrefixTree {
		sa.analyzePrefixTree(stmt)
	} else if annotation == ast.TreeAnnotationTree {
		sa.analyzeOrphanTree(stmt)
	}

	if stmt.Root != nil {
		sa.analyzeExpression(stmt.Root)
	}

	sa.pushBlock() // tree 体：块路径跟踪（redeclaration 区分用）
	for _, bodyStmt := range stmt.Body {
		sa.analyzeStatement(bodyStmt)
	}
	sa.popBlock()
}

func (sa *SemanticAnalyzer) analyzeRootTree(stmt *ast.TreeStatement) {
	if sa.rootTreeFound {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("root tree 已经存在，只能定义一个 root tree"),
			stmt.Pos.Line,
			stmt.Pos.Column,
			"",
			"删除多余的 root tree 定义，或将其改为普通 tree",
		)
		return
	}

	tree := core.NewTreeWithName("root")
	tree.SetAnnotation(core.AnnotationRootTree)
	if err := sa.treeManager.RegisterTree(tree); err != nil {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("注册 root tree 失败: %v", err),
			stmt.Pos.Line,
			stmt.Pos.Column,
			"",
			"",
		)
	}
	sa.rootTreeFound = true
}

func (sa *SemanticAnalyzer) analyzePrefixTree(stmt *ast.TreeStatement) {
	// 树名优先取 `tree Name { ... }` 的 Name 字段（新语法），
	// 回退 `tree (root) { ... }` 旧语法的根标识符。
	prefixName := stmt.Name
	if prefixName == "" {
		if ident, ok := stmt.Root.(*ast.Identifier); ok {
			prefixName = ident.Name
		}
	}

	tree := core.NewTreeWithName(prefixName)
	tree.SetAnnotation(core.AnnotationPrefixTree)
	if err := sa.treeManager.RegisterTree(tree); err != nil {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("注册 prefix tree '%s' 失败: %v", prefixName, err),
			stmt.Pos.Line,
			stmt.Pos.Column,
			"",
			"",
		)
	}

	if prefixName != "" {
		sa.prefixManager.CreatePrefix(prefixName, core.PrefixAnnotationPrefixTree)
	}
}

func (sa *SemanticAnalyzer) analyzeOrphanTree(stmt *ast.TreeStatement) {
	// 树名优先取 `tree Name { ... }` 的 Name 字段（新语法），
	// 回退 `tree (root) { ... }` 旧语法的根标识符。
	treeName := stmt.Name
	if treeName == "" {
		if ident, ok := stmt.Root.(*ast.Identifier); ok {
			treeName = ident.Name
		}
	}

	tree := core.NewTreeWithName(treeName)
	tree.SetAnnotation(core.AnnotationTree)

	if !sa.rootTreeFound {
		tree.MarkOrphan()
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("孤儿 tree '%s' - 没有定义 root tree，所有 tree 必须匹配 root tree 结构", treeName),
			stmt.Pos.Line,
			stmt.Pos.Column,
			"",
			"定义 #[root,tree] 来指定全局 root tree，或将 tree 包裹在 prefix 或 class 中",
		)
	} else {
		if err := sa.treeManager.RegisterTree(tree); err != nil {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("注册 tree '%s' 失败: %v", treeName, err),
				stmt.Pos.Line,
				stmt.Pos.Column,
				"",
				"",
			)
		}
	}
}

// analyzeObjectStatement 分析 object 语句
func (sa *SemanticAnalyzer) analyzeObjectStatement(stmt *ast.ObjectStatement) {
	// 裸机（--freestanding，或被 --wasm 隐式启用）的链接路径没有托管 std 运行时：
	// object 声明生成的代码依赖 dynobj_create / dynobj_set / dynobj_get /
	// dynobj_box_*，它们实现在 std/obj/dynobj.c，建立在 std_malloc 与 StringObject
	// 之上，freestanding 库里一个都没有。
	//
	// 历史行为是一路放行，直到链接期才炸 "undefined symbol: dynobj_create" ——
	// 用户看到的是一条与自己写的代码毫无关系的 C 链接错误。按前端严格化方针
	// （docs/frontend-strictness-plan.md）把诊断提前到 sema，直接说明原因与出路。
	if sa.freestanding {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("object 声明 '%s' 依赖托管动态对象运行时（dynobj_*），裸机（--freestanding）不支持", stmt.Name),
			stmt.Pos.Line,
			stmt.Pos.Column,
			"object_freestanding_unsupported",
			"改用 class/struct 定义并逐字段初始化，或去掉 --freestanding 走托管编译",
		)
		return
	}
	sa.symbolTable.AddSymbol(stmt.Name, "object", false, "global", stmt.Pos.Line, stmt.Pos.Column)
	// 检查字段重名，分析字段值表达式
	seen := make(map[string]bool)
	for _, field := range stmt.Fields {
		if field == nil {
			continue
		}
		if seen[field.Name] {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("object 声明中字段 '%s' 重复定义", field.Name),
				field.Pos.Line,
				field.Pos.Column,
				"duplicate_object_field",
				"删除重复的字段或改名",
			)
		}
		seen[field.Name] = true
		if field.Value != nil {
			sa.analyzeExpression(field.Value)
		}
	}
	if stmt.Value != nil {
		sa.analyzeExpression(stmt.Value)
	}
}

// analyzeClassStatement 分析 class 语句
// registerLocalPubTypes 把本地 import 的类型注册到符号表。
// class 同时注册字段与方法返回类型，保证跨文件的方法调用/字段访问可被类型检查。
func (sa *SemanticAnalyzer) registerLocalPubTypes() {
	if len(sa.localPubTypes) == 0 {
		return
	}
	if sa.funcReturnTypes == nil {
		sa.funcReturnTypes = make(map[string]string)
	}
	for name, info := range sa.localPubTypes {
		if info == nil || info.Kind != "class" || info.Class == nil {
			kind := "struct"
			if info != nil {
				kind = info.Kind
			}
			// 非 class 类型（struct/enum/interface/type 别名）：仅注册名字
			sa.symbolTable.AddSymbol(name, kind, false, "global", 0, 0)
			continue
		}
		classStmt := info.Class
		sa.symbolTable.AddSymbol(name, "class", false, "global", classStmt.Pos.Line, classStmt.Pos.Column)
		for _, field := range classStmt.Fields {
			if field == nil {
				continue
			}
			sa.symbolTable.AddSymbol(field.Name, field.Type, field.Nullable, "field_"+name, field.Pos.Line, field.Pos.Column)
		}
		for _, m := range classStmt.Methods {
			if m != nil {
				sa.funcReturnTypes[name+"."+m.Name] = m.ReturnType
			}
		}
	}
}

// findClassStmt 查找类定义：优先查主程序 AST，其次查本地 import 的类型。
// 支持跨文件类（import "ml/nn.kl"）的字段类型推断与成员访问解析。
func (sa *SemanticAnalyzer) findClassStmt(name string) *ast.ClassStatement {
	if sa.program != nil {
		if stmt := sa.program.FindClass(name); stmt != nil {
			return stmt
		}
	}
	if info := sa.localPubTypes[name]; info != nil && info.Class != nil {
		return info.Class
	}
	return nil
}

func (sa *SemanticAnalyzer) analyzeClassStatement(stmt *ast.ClassStatement) {
	if stmt.Name == "" {
		sa.errorCollector.AddSemanticError(
			"class 声明必须带有名称",
			stmt.Pos.Line, stmt.Pos.Column, "anonymous_type",
			"当前编译器不支持匿名 class; 请为 class 命名, 如: class Foo { ... }",
		)
		return
	}
	if sa.classDecls == nil {
		sa.classDecls = make(map[string]*ast.ClassStatement)
	}
	sa.classDecls[stmt.Name] = stmt
	sa.symbolTable.AddSymbol(stmt.Name, "class", false, "global", stmt.Pos.Line, stmt.Pos.Column)
	// 注册成员字段（scope=field_<类名>，供方法体 self.xxx / 裸字段名引用）
	for _, field := range stmt.Fields {
		if field == nil {
			continue
		}
		sa.symbolTable.AddSymbol(field.Name, field.Type, field.Nullable, "field_"+stmt.Name, field.Pos.Line, field.Pos.Column)
	}
	// 注册方法返回类型: "类名.方法名" -> 返回类型 (供 v.method() 调用类型推断)
	if sa.funcReturnTypes == nil {
		sa.funcReturnTypes = make(map[string]string)
	}
	for _, m := range stmt.Methods {
		if m != nil {
			sa.funcReturnTypes[stmt.Name+"."+m.Name] = m.ReturnType
		}
	}
}

// analyzeInterfaceStatement 分析 interface 语句
func (sa *SemanticAnalyzer) analyzeInterfaceStatement(stmt *ast.InterfaceStatement) {
	sa.symbolTable.AddSymbol(stmt.Name, "interface", false, "global", stmt.Pos.Line, stmt.Pos.Column)
}

// analyzeStructStatement 分析 struct 语句
func (sa *SemanticAnalyzer) analyzeStructStatement(stmt *ast.StructStatement) {
	if stmt.Name == "" {
		sa.errorCollector.AddSemanticError(
			"struct 声明必须带有名称",
			stmt.Pos.Line, stmt.Pos.Column, "anonymous_type",
			"当前编译器不支持匿名 struct; 请为 struct 命名, 如: struct Point { ... }",
		)
		return
	}
	if sa.structDecls == nil {
		sa.structDecls = make(map[string]*ast.StructStatement)
	}
	sa.structDecls[stmt.Name] = stmt
	sa.symbolTable.AddSymbol(stmt.Name, "struct", false, "global", stmt.Pos.Line, stmt.Pos.Column)

	// 注册 #[derive] 自动生成的方法，避免 sema 报"未定义变量"
	for _, attr := range stmt.Attributes {
		if attr != nil && attr.Name == "derive" {
			for _, trait := range attr.Args {
				trait = strings.TrimSpace(trait)
				switch strings.ToLower(trait) {
				case "debug":
					sa.symbolTable.AddSymbol(stmt.Name+"_debug", "function", false, "global", stmt.Pos.Line, stmt.Pos.Column)
				case "clone":
					sa.symbolTable.AddSymbol(stmt.Name+"_clone", "function", false, "global", stmt.Pos.Line, stmt.Pos.Column)
				case "eq", "equals":
					sa.symbolTable.AddSymbol(stmt.Name+"_equals", "function", false, "global", stmt.Pos.Line, stmt.Pos.Column)
				}
			}
		}
		// 注册 #[command] 自动生成的 parse 函数
		if attr != nil && attr.Name == "command" {
			sa.symbolTable.AddSymbol(stmt.Name+"_parse", "function", false, "global", stmt.Pos.Line, stmt.Pos.Column)
		}
	}
}

func (sa *SemanticAnalyzer) analyzeEnumStatement(stmt *ast.EnumStatement) {
	sa.symbolTable.AddSymbol(stmt.Name, "enum", false, "global", stmt.Pos.Line, stmt.Pos.Column)
	// 注册枚举变体到符号表，存储父枚举名
	for _, variant := range stmt.Variants {
		sa.symbolTable.AddSymbol(variant.Name, "enum_variant:"+stmt.Name, false, "global", stmt.Pos.Line, stmt.Pos.Column)
	}
}

// analyzeNonLocalStatement 分析 nonlocal 语句
// 语义（Python 风格）：绑定外层函数作用域中的同名变量。
//
//	→ 本作用域已声明同名变量：报错；
//	→ 外层函数作用域存在同名变量：校验类型并注册为本作用域符号
//	  （类型取外层真实类型，供后续引用解析），不产生新变量；
//	→ 仅存在于全局作用域：报错提示"全局变量无需 nonlocal"；
//	→ 完全不存在：报错。
func (sa *SemanticAnalyzer) analyzeNonLocalStatement(stmt *ast.NonLocalStatement) {
	if stmt.Name == "" {
		return
	}
	if sa.symbolTable != nil && sa.symbolTable.GetLocalSymbol(stmt.Name) != nil {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("nonlocal 变量 '%s' 已在本作用域声明，nonlocal 只能绑定外层作用域的变量", stmt.Name),
			stmt.Pos.Line, stmt.Pos.Column, "invalid_nonlocal",
			"删除本作用域的同名声明，或给变量改名为其它",
		)
		return
	}

	// 沿作用域链向上查找（跳过当前函数作用域，从外层开始）
	var found *symbol.Symbol
	globalCandidate := false
	for sc := sa.symbolTable.GetParent(); sc != nil; sc = sc.GetParent() {
		if sym := sc.GetLocalSymbol(stmt.Name); sym != nil {
			if sc.GetScopeName() == "global" {
				globalCandidate = true
				break
			}
			if sym.Type == "function" || sym.Type == "type" {
				globalCandidate = false
				break
			}
			found = sym
			break
		}
	}

	if found == nil {
		if globalCandidate {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("变量 '%s' 是全局变量，无需 nonlocal，直接访问即可", stmt.Name),
				stmt.Pos.Line, stmt.Pos.Column, "invalid_nonlocal",
				"删除 nonlocal 声明（全局变量在任意函数中均可直接读写）",
			)
		} else {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("未定义变量 '%s'，nonlocal 必须绑定外层函数作用域中的同名变量", stmt.Name),
				stmt.Pos.Line, stmt.Pos.Column, "invalid_nonlocal",
				"在外层函数中声明该变量，或使用全局变量",
			)
		}
		return
	}

	// 类型一致性校验（宽松：声明类型未给出或与外层类型一致时通过）
	if stmt.Type != "" && stmt.Type != found.Type {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("nonlocal 变量 '%s' 类型不匹配：声明为 '%s'，外层为 '%s'", stmt.Name, stmt.Type, found.Type),
			stmt.Pos.Line, stmt.Pos.Column, "invalid_nonlocal",
			"修正类型声明使其与外层变量一致",
		)
		return
	}

	// 注册为本作用域符号（scope 标记为 nonlocal）：
	// 作用一是后续引用可以正常解析，作用二是让 codegen 识别为捕获目标。
	// 类型一律用外层真实类型，保证后续类型推断一致。
	sa.symbolTable.AddSymbol(stmt.Name, found.Type, found.Nullable, "nonlocal", stmt.Pos.Line, stmt.Pos.Column)

	if stmt.Value != nil {
		sa.analyzeExpression(stmt.Value)
	}
}

// analyzeLambdaExpression 分析 lambda/闭包表达式：
// 在 lambda 参数作用域中分析函数体；检测函数体引用的外层函数局部变量
// （捕获），结果填入 Captures 字段。捕获 lambda 因 C 回调缺少闭包环境
// 传递通道暂不支持，由代码生成阶段拒绝（此处仅做分析与标注）。
func (sa *SemanticAnalyzer) analyzeLambdaExpression(e *ast.LambdaExpression) {
	oldSymbolTable := sa.symbolTable
	sa.symbolTable = symbol.NewSymbolTable(sa.symbolTable, "lambda")
	sa.scope++

	// 注册 lambda 参数（遮蔽捕获判定）
	paramNames := make(map[string]bool, len(e.Params))
	for i, param := range e.Params {
		paramNames[param] = true
		paramType := "int"
		if i < len(e.ParamTypes) && e.ParamTypes[i] != "" {
			paramType = e.ParamTypes[i]
		}
		sa.symbolTable.AddSymbol(param, paramType, false, "lambda_param", e.Pos.Line, e.Pos.Column)
	}

	// 分析函数体：lambda 拥有自己的返回类型上下文——lambda 内的 return
	// 属于 lambda 而不是外层函数，否则 `fn main() {... fn(...)->i64{ return x } }`
	// 会被误报 return_value_in_void_fn（main 是 void）。
	oldFunc := sa.currentFunction
	sa.currentFunction = &ast.FunctionStatement{Name: "", ReturnType: e.ReturnType}
	for _, bodyStmt := range e.Body {
		sa.analyzeStatement(bodyStmt)
	}
	sa.currentFunction = oldFunc

	// 捕获检测：引用的外层函数局部变量（非全局、非参数遮蔽）
	collected := astutil.CollectIdentifiers(e.Body)
	var nested func(reflect.Value)
	nested = func(v reflect.Value) {
		if !v.IsValid() {
			return
		}
		if v.Kind() == reflect.Interface {
			if !v.IsNil() {
				nested(v.Elem())
			}
			return
		}
		if v.Kind() == reflect.Ptr {
			if v.IsNil() {
				return
			}
			if l, ok := v.Interface().(*ast.LambdaExpression); ok {
				for _, n := range l.Captures {
					collected.Refs[n] = true
				}
				return
			}
			nested(v.Elem())
			return
		}
		if v.Kind() == reflect.Struct {
			for i := 0; i < v.NumField(); i++ {
				if v.Type().Field(i).PkgPath == "" {
					nested(v.Field(i))
				}
			}
		}
		if v.Kind() == reflect.Slice {
			for i := 0; i < v.Len(); i++ {
				nested(v.Index(i))
			}
		}
	}
	nested(reflect.ValueOf(e.Body))
	seen := make(map[string]bool)
	var captures []string
	for _, name := range orderedKeys(collected.Refs) {
		if paramNames[name] || collected.Locals[name] {
			continue
		}
		for sc := sa.symbolTable.GetParent(); sc != nil; sc = sc.GetParent() {
			if sym := sc.GetLocalSymbol(name); sym != nil {
				if sc.GetScopeName() == "global" {
					break
				}
				if sym.Type == "function" || sym.Type == "type" {
					break
				}
				if !seen[name] {
					seen[name] = true
					captures = append(captures, name)
				}
				break
			}
		}
	}
	if len(captures) > 0 {
		sort.Strings(captures)
		e.Captures = captures

	}

	sa.symbolTable = oldSymbolTable
	sa.scope--
}

// orderedKeys 返回 map keys 的排序切片
func orderedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// analyzeVariableDeclaration 分析变量声明语句
func (sa *SemanticAnalyzer) analyzeVariableDeclaration(stmt *ast.VariableDeclaration) {
	// 1. 检查类型是否存在
	if !sa.isTypeValid(stmt.Type) {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("未知类型 '%s'，变量声明必须使用已定义的类型", stmt.Type),
			stmt.Pos.Line,
			stmt.Pos.Column,
			"",
			"检查类型名称是否正确，或者是否已定义该类型（类、结构体等）",
		)
	}

	// 1.5 有界指针：登记 malloc-like 常量分配的元素容量（pointer_extent.go）
	sa.registerPointerExtentFromDecl(stmt)

	// 值域追踪：登记「整数类型 × 可推导整数表达式」的编译期区间。
	// 仅声明即整数表达式才记录；此后任何赋值都会在 analyzeBinaryExpression
	// 中删除该名字（宁可漏报不误报）。
	if stmt.Value != nil && isIntegerType(stmt.Type) {
		if iv, ok := sa.intervalOf(stmt.Value); ok {
			sa.varIntervals[stmt.Name] = iv
		}
	}

	// 2. 添加变量到符号表
	// 前端严格化：同作用域重复声明（redeclaration），规则见 checkRedeclaration。
	sa.checkRedeclaration(stmt.Name, stmt.Pos.Line, stmt.Pos.Column)
	sa.checkVariableShadow(stmt.Name, stmt.Pos.Line, stmt.Pos.Column)
	sa.symbolTable.AddSymbol(stmt.Name, stmt.Type, stmt.Nullable, sa.variableDeclScope(), stmt.Pos.Line, stmt.Pos.Column)

	// 声明带初始化视为一次写入(只写不读检测用)
	if stmt.Value != nil {
		if s := sa.symbolTable.GetSymbol(stmt.Name); s != nil {
			s.Written = true
		}
	}

	// 字面量超类型范围警告 (clang -Wliteral-range): 窄整数类型赋超范围字面量
	if stmt.Value != nil && !stmt.IsAuto {
		if lit, ok := stmt.Value.(*ast.IntegerLiteral); ok {
			if msg := integerLiteralRangeWarning(stmt.Type, lit.Value); msg != "" {
				sa.errorCollector.AddSemanticWarning(
					msg,
					stmt.Pos.Line, stmt.Pos.Column, "literal_range",
					"该字面量超出类型范围, 会发生截断; 请使用更大范围的类型或调整数值",
				)
			}
		}
	}

	// L1/L2：显式类型的 Result 绑定（非 :=）同样进入 must_use 跟踪。
	if !sa.symbolTable.IsGlobal() {
		sa.trackResultLocal(stmt.Name, stmt.Type, stmt.Pos, stmt.Attributes)
	}

	// 声明带 #[unused] 注解 → 豁免 unused 检查
	if ast.HasAttribute(stmt.Attributes, "unused") {
		if s := sa.symbolTable.GetSymbol(stmt.Name); s != nil {
			s.Unused = true
		}
	}

	// 记录数组字面量长度，供 spend 全集证明使用
	if arrLit, ok := stmt.Value.(*ast.ArrayLiteral); ok {
		sa.arrayLens[stmt.Name] = len(arrLit.Elements)
	}

	// 3. 分析初始化表达式
	if stmt.Value != nil {
		sa.analyzeExpression(stmt.Value)
		// 指针→整数 round-trip 污点追踪（显式类型声明）
		sa.trackPtrIntTaint(stmt.Name, stmt.Type, stmt.Value, stmt.Pos.Line, stmt.Pos.Column)
		// true/false 右值限布尔语境: 只能赋给布尔变量
		if !stmt.IsAuto {
			declType := stmt.Type
			isDeclBool := declType == "bool" || declType == "boolean"
			if isBoolLiteralValue(stmt.Value) && !isDeclBool {
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("true/false 只能赋给布尔类型变量, 不能赋给 '%s'", declType),
					stmt.Pos.Line, stmt.Pos.Column, "bool_value",
					"布尔值只能用于布尔变量、布尔参数或比较表达式",
				)
			}
			// 套用类型显式转换边界：禁止隐式 adopt/unwrap
			sa.checkAdoptConversion(declType, stmt.Value, stmt.Pos, "变量初始化")
		}
	}

	// 4. const 必须有初始值
	if stmt.IsConst && stmt.Value == nil {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("const 声明 '%s' 必须有初始值", stmt.Name),
			stmt.Pos.Line,
			stmt.Pos.Column,
			"",
			"const name: type = value",
		)
	}

	// 5. 未初始化变量警告 (clang -Wuninitialized): 非全局、非 const 的声明没有初始值
	if stmt.Value == nil && !stmt.IsConst && !sa.symbolTable.IsGlobal() {
		sa.errorCollector.AddSemanticWarning(
			fmt.Sprintf("变量 '%s' 声明未初始化, 使用前请先赋值", stmt.Name),
			stmt.Pos.Line, stmt.Pos.Column, "uninitialized",
			"建议在声明时初始化: "+stmt.Name+" = 初始值",
		)
	}

	// 6. 空指针安全: 可空值未判空即赋给非可空变量
	if stmt.Value != nil && !stmt.IsAuto {
		if id, ok := stmt.Value.(*ast.Identifier); ok {
			if sym := sa.symbolTable.GetSymbol(id.Name); sym != nil && sym.Nullable && !sym.NullChecked && !isNullableTypeName(stmt.Type) {
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("可空变量 '%s' 未判空即赋给非可空变量 '%s'", id.Name, stmt.Name),
					stmt.Pos.Line, stmt.Pos.Column, "nullable_assigned",
					"先判空再赋值, 或将目标声明为可空类型: "+stmt.Name+": "+stmt.Type+"?",
				)
			}
		}
	}
}

// analyzeTypeAliasStatement 分析类型别名声明
func (sa *SemanticAnalyzer) analyzeTypeAliasStatement(stmt *ast.TypeAliasStatement) {
	sa.symbolTable.AddSymbol(stmt.Name, "type", false, "global", stmt.Pos.Line, stmt.Pos.Column)
	// 登记普通类型别名的底层类型：类型兼容检查与「可调用」检查需要解析别名
	// （如 type Handler = closure<string, void> 之后 Handler 变量可调用）。
	if !stmt.IsAdopt && strings.TrimSpace(stmt.UnderlyingType) != "" {
		sa.typeAliasUnderlying[stmt.Name] = strings.TrimSpace(stmt.UnderlyingType)
	}
	if stmt.IsAdopt {
		sa.adoptTypes[stmt.Name] = true
		sa.adoptUnderlying[stmt.Name] = stmt.AdoptUnderlying
		// #[transparent]：编译器验证底层为标量类型时，允许比较和算术
		isTransparent := false
		for _, attr := range stmt.Attributes {
			if attr != nil && attr.Name == "transparent" {
				isTransparent = true
				break
			}
		}
		if isTransparent {
			if isScalarAdoptUnderlying(stmt.AdoptUnderlying) {
				sa.transparentAdopt[stmt.Name] = true
			} else {
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("套用类型 '%s' 标记 #[transparent] 但底层类型 '%s' 不是标量，transparent 仅允许标量底层", stmt.Name, stmt.AdoptUnderlying),
					stmt.Pos.Line, stmt.Pos.Column,
					"adopt_transparent_non_scalar",
					"#[transparent] 要求底层为数值标量类型（i8-i64/u8-u64/f32/f64 或 c:: 整数类型）；指针/结构体/字符串底层不可 transparent",
				)
			}
		}
	}
}

// analyzeExternStatement 分析 extern 外部符号/函数声明
func (sa *SemanticAnalyzer) analyzeExternStatement(stmt *ast.ExternStatement) {
	if stmt.IsFunction {
		// extern fn 函数声明
		// FFI 边界约束：禁止泛型参数外露（void(T) 中 T 为单字母大写 = 疑似泛型参数）
		// extern 对应 C ABI，C 函数非泛型，签名必须全部为具体类型
		if voidSignatureHasGenericParam(stmt.ReturnType) {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("extern fn 返回类型 '%s' 含泛型参数，FFI 边界禁止泛型外露", stmt.ReturnType),
				stmt.Pos.Line, stmt.Pos.Column, "",
				"extern 对应 C ABI，签名必须为具体类型；请用具体类型或 type 别名替换泛型参数",
			)
		}
		// 检查返回类型
		if stmt.ReturnType != "" && stmt.ReturnType != "void" && !sa.isTypeValid(stmt.ReturnType) {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("extern fn 返回类型 '%s' 未知", stmt.ReturnType),
				stmt.Pos.Line,
				stmt.Pos.Column,
				"",
				"检查返回类型名称",
			)
		}
		// 检查参数类型
		for i, pType := range stmt.ParamTypes {
			if voidSignatureHasGenericParam(pType) {
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("extern fn 参数 %d 类型 '%s' 含泛型参数，FFI 边界禁止泛型外露", i+1, pType),
					stmt.Pos.Line, stmt.Pos.Column, "",
					"extern 对应 C ABI，签名必须为具体类型；请用具体类型或 type 别名替换泛型参数",
				)
			}
			if !sa.isTypeValid(pType) {
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("extern fn 参数 %d 类型 '%s' 未知", i+1, pType),
					stmt.Pos.Line,
					stmt.Pos.Column,
					"",
					"检查参数类型名称",
				)
			}
		}
		// 注册为函数符号
		sa.symbolTable.AddSymbol(stmt.Name, stmt.ReturnType, false, "extern_func", stmt.Pos.Line, stmt.Pos.Column)
	} else {
		// extern 变量声明
		// 1. 检查类型是否存在
		if !sa.isTypeValid(stmt.Type) {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("未知类型 '%s'，extern 声明必须使用已定义的类型", stmt.Type),
				stmt.Pos.Line,
				stmt.Pos.Column,
				"",
				"检查类型名称是否正确",
			)
		}

		// 2. 添加外部符号到符号表（标记为 extern）
		sa.symbolTable.AddSymbol(stmt.Name, stmt.Type, stmt.Nullable, "extern", stmt.Pos.Line, stmt.Pos.Column)
	}
}

// analyzeAutoDeclaration 分析 auto 声明（类型推导）
func (sa *SemanticAnalyzer) analyzeAutoDeclaration(stmt *ast.VariableDeclaration) {
	if stmt.Value == nil {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("auto 声明 '%s' 必须有初始值用于类型推导", stmt.Name),
			stmt.Pos.Line,
			stmt.Pos.Column,
			"",
			"auto name = value",
		)
		return
	}

	// 分析表达式
	sa.analyzeExpression(stmt.Value)

	// 值域追踪：auto 声明若右值是可推导整数表达式则记录编译期区间。
	if iv, ok := sa.intervalOf(stmt.Value); ok {
		sa.varIntervals[stmt.Name] = iv
	}

	// 推导类型
	inferredType := sa.inferExpressionType(stmt.Value)
	if inferredType == "" {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("无法推导变量 '%s' 的类型", stmt.Name),
			stmt.Pos.Line,
			stmt.Pos.Column,
			"",
			"使用明确类型的初始值",
		)
		return
	}

	// := 错误传播赋值：右侧必须是 enum Result（含 Ok/Err 变体）
	// 左侧变量类型为 Ok 变体的字段类型
	if stmt.IsTryAssign {
		stmt.TryAssignResultType = inferredType // 保存 Result enum 类型
		enumName := inferredType
		if strings.HasPrefix(enumName, "enum ") {
			enumName = strings.TrimPrefix(enumName, "enum ")
		}
		// 泛型 Result（`Res<i32,i32>`）也要能参与错误传播：FindEnum 只认声明时的
		// 基名，resolveEnumTarget 负责剥离 <...> 并回填类型实参。
		enumStmt, enumTypeArgs := sa.resolveEnumTarget(inferredType)
		if enumStmt == nil {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf(":= 右侧表达式类型 '%s' 不是 enum，无法用于错误传播", inferredType),
				stmt.Pos.Line, stmt.Pos.Column,
				"try_assign_non_enum",
				":= 只能用于返回 Result enum 的表达式",
			)
			return
		}
		// L3：`?wrap("ctx")` 要求 Err 载荷是 Error*（错误链类型）。
		sa.validateTryWrap(stmt, enumStmt, enumTypeArgs, inferredType)
		// 查找 Ok 变体
		okVariant := (*ast.EnumVariant)(nil)
		for _, v := range enumStmt.Variants {
			if v != nil && v.Name == "Ok" {
				okVariant = v
				break
			}
		}
		if okVariant == nil {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("enum '%s' 没有 Ok 变体，无法用于 := 错误传播", enumName),
				stmt.Pos.Line, stmt.Pos.Column,
				"try_assign_no_ok",
				"Result enum 必须包含 Ok(T) 和 Err(E) 变体",
			)
			return
		}
		if len(okVariant.FieldTypes) == 0 {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("enum '%s' 的 Ok 变体没有字段，无法解包赋值", enumName),
				stmt.Pos.Line, stmt.Pos.Column,
				"try_assign_ok_no_field",
				"Ok 变体必须携带一个值字段",
			)
			return
		}
		// return 兼容检查：:= 传播的语义是「Err 时自动 return 当前函数」。
		// L4：允许源 Result 与目标 Result 不同，只要 Ok 载荷一致且 Err 载荷
		// 存在 from_<SrcErr> 转换函数（错误类型归一），否则仍是硬错误。
		if sa.currentFunction != nil && sa.currentFunction.ReturnType != "" && sa.currentFunction.ReturnType != "void" {
			targetType, convertFn, ok := sa.resolveTryAssignConversion(inferredType, sa.currentFunction.ReturnType, stmt.Pos)
			if !ok {
				return
			}
			stmt.TryAssignTargetType = targetType
			stmt.TryAssignErrorConvert = convertFn
		}
		inferredType = okVariant.FieldTypes[0]
		// 泛型 Result 的 Ok 载荷写的是类型参数名（如 `T`），按 <...> 实参替换成
		// 具体类型，否则 `v := ...` 得到的变量类型不可用。
		if len(enumTypeArgs) > 0 {
			for pi, tp := range enumStmt.TypeParams {
				if tp != nil && pi < len(enumTypeArgs) && inferredType == tp.Name {
					inferredType = enumTypeArgs[pi]
					break
				}
			}
		}
	}

	stmt.Type = inferredType

	// 记录数组字面量长度，供 spend 全集证明使用
	if arrLit, ok := stmt.Value.(*ast.ArrayLiteral); ok {
		sa.arrayLens[stmt.Name] = len(arrLit.Elements)
	}

	// 添加到符号表
	// 前端严格化：auto 声明同样做同作用域重复声明检查（规则见 checkRedeclaration）
	sa.checkRedeclaration(stmt.Name, stmt.Pos.Line, stmt.Pos.Column)
	sa.checkVariableShadow(stmt.Name, stmt.Pos.Line, stmt.Pos.Column)
	sa.symbolTable.AddSymbol(stmt.Name, stmt.Type, false, sa.variableDeclScope(), stmt.Pos.Line, stmt.Pos.Column)

	// L1/L2：非 := 的 auto 绑定若拿到 Result，登记 must_use 跟踪。
	// （:= 天然消费错误，不进入跟踪表。）
	if !stmt.IsTryAssign {
		sa.trackResultLocal(stmt.Name, stmt.Type, stmt.Pos, stmt.Attributes)
	}

	// 声明带 #[unused] 注解 → 豁免 unused 检查
	if ast.HasAttribute(stmt.Attributes, "unused") {
		if s := sa.symbolTable.GetSymbol(stmt.Name); s != nil {
			s.Unused = true
		}
	}
}

// isTypeValid 检查类型是否有效
func (sa *SemanticAnalyzer) isTypeValid(typeName string) bool {
	if strings.HasPrefix(typeName, "closure<") && strings.HasSuffix(typeName, ">") {
		for _, t := range splitTopLevelCommasSem(typeName[8 : len(typeName)-1]) {
			if !sa.isTypeValid(strings.TrimSpace(t)) {
				return false
			}
		}
		return true
	}
	// void(T...)R 签名记法：数据指针或函数指针
	// 数据指针 void() / void(T) → 合法（T 仅类型系统跟踪，运行时 void*）
	// 函数指针 void(T1,T2)R → 递归校验参数与返回类型
	if strings.HasPrefix(typeName, "void(") {
		return sa.isVoidSignatureValid(typeName)
	}

	// 基本类型
	basicTypes := map[string]bool{
		"int":    true,
		"i8":     true,
		"i16":    true,
		"i32":    true,
		"i64":    true,
		"int8":   true,
		"int16":  true,
		"int32":  true,
		"int64":  true,
		"u8":     true,
		"u16":    true,
		"u32":    true,
		"u64":    true,
		"uint8":  true,
		"uint16": true,
		"uint32": true,
		"uint64": true,
		"uint":   true,
		"float":  true,
		"f32":    true,
		"f64":    true,
		"double": true,
		"bool":   true,
		"char":   true,
		"byte":   true,
		"sbyte":  true,
		"string": true,
		"void":   true,
		"any":    true,
		"File":   true, // std.io 的文件句柄类型（C FILE*）
		"object": true, // 动态对象类型（Object*）
		// 并发句柄：spawn 的结果类型，映射到内核的 KaulaHandle。
		// 见 src/concurrency/kaula_conc_task.h —— 编译期与运行期必须一致。
		"Handle": true,
		"handle": true,
	}

	// 检查是否是基本类型
	if basicTypes[typeName] {
		return true
	}

	// 检查是否是前缀指针类型（如 *u8）
	if len(typeName) > 0 && typeName[0] == '*' {
		baseType := typeName[1:]
		return sa.isTypeValid(baseType)
	}

	// 检查是否是指针类型（如 int*）
	if len(typeName) > 0 && typeName[len(typeName)-1] == '*' {
		baseType := typeName[:len(typeName)-1]
		return sa.isTypeValid(baseType)
	}

	// 检查是否是数组类型（如 []int）
	if strings.HasPrefix(typeName, "[]") {
		innerType := typeName[2:]
		return sa.isTypeValid(innerType)
	}

	// 检查是否是固定大小数组类型（如 [16]u8）
	if len(typeName) > 0 && typeName[0] == '[' {
		closeBracket := strings.Index(typeName, "]")
		if closeBracket > 0 {
			innerType := typeName[closeBracket+1:]
			return sa.isTypeValid(innerType)
		}
	}

	// 检查是否是const类型（如 const char*）
	if strings.HasPrefix(typeName, "const ") {
		innerType := typeName[6:]
		return sa.isTypeValid(innerType)
	}

	// 检查符号表中是否有该类型（类、结构体、枚举、接口等）
	symbol := sa.symbolTable.GetSymbol(typeName)
	if symbol != nil && (symbol.Type == "class" || symbol.Type == "struct" || symbol.Type == "enum" || symbol.Type == "interface" || symbol.Type == "type") {
		return true
	}

	// 检查是否是本地 import 文件的类型（class/struct, 跨文件可见）
	if sa.localModuleTypes != nil && sa.localModuleTypes[typeName] {
		return true
	}

	// 检查是否是第三方库函数签名中出现的类型（如 C 库 typedef：cJSON、sqlite3 等）
	if sa.thirdPartyTypeSet == nil {
		sa.thirdPartyTypeSet = map[string]bool{}
		if sa.stdlibConfig != nil {
			for _, lib := range sa.stdlibConfig.ThirdParty {
				for _, fn := range lib.Functions {
					sa.collectTypeName(sa.thirdPartyTypeSet, fn.Return)
					for _, arg := range fn.Args {
						sa.collectTypeName(sa.thirdPartyTypeSet, arg)
					}
				}
			}
		}
	}
	if sa.thirdPartyTypeSet[typeName] {
		return true
	}

	// 检查是否是泛型类型（如 Box<int>）
	if idx := strings.Index(typeName, "<"); idx > 0 {
		baseType := typeName[:idx]
		return sa.isTypeValid(baseType)
	}

	return false
}

// voidSignatureHasGenericParam 检测类型字符串中是否含疑似泛型参数：
// void(...)R 记法内的独立单字母大写标识符（如 T、E、A、B）。
// 用于 FFI 边界约束：extern 签名必须为具体类型，禁止泛型参数外露到 C ABI。
// 例：void(T) → true；void(i32) → false；void(A,B)R → true；void(sqlite3) → false。
func voidSignatureHasGenericParam(typeName string) bool {
	isWordChar := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
	}
	for i := 0; i < len(typeName); i++ {
		c := typeName[i]
		if c < 'A' || c > 'Z' {
			continue
		}
		// 检查是否为独立单字母大写标识符（前后非单词字符）
		prev := byte(0)
		if i > 0 {
			prev = typeName[i-1]
		}
		next := byte(0)
		if i+1 < len(typeName) {
			next = typeName[i+1]
		}
		if !isWordChar(prev) && !isWordChar(next) {
			return true
		}
	}
	return false
}

// splitTopLevelCommasSem 在顶层（不计嵌套括号/尖括号/方括号）按逗号分割。
// 用于解析 void(T1,T2,...)R 的参数列表，正确处理嵌套签名 void(void(i32)i32, i32)。
func splitTopLevelCommasSem(s string) []string {
	var parts []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(', '<', '[':
			depth++
		case ')', '>', ']':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

// isVoidSignatureValid 校验 void(T...)R 签名记法。
//
//   - 数据指针 void() / void(T)：合法。T 作为幻影类型标记可为任意标识符
//     （典型用法：void(sqlite3) 中 sqlite3 是不透明类型，无需预先定义）。
//   - 函数指针 void(T1,T2)R：递归校验每个参数类型与返回类型 R 均合法。
//
// 判定：')' 后无返回类型 → 数据指针；有 → 函数指针。
func (sa *SemanticAnalyzer) isVoidSignatureValid(typeName string) bool {
	// 定位匹配 void( 的右括号
	depth := 1
	i := 5 // 跳过 "void("
	for i < len(typeName) {
		switch typeName[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				goto foundClose
			}
		}
		i++
	}
	return false // 括号不匹配

foundClose:
	argsStr := typeName[5:i]
	retStr := strings.TrimSpace(typeName[i+1:])

	// 数据指针：')' 后无返回类型 → 合法（不校验幻影 T）
	if retStr == "" {
		return true
	}

	// 函数指针：递归校验参数类型
	if argsStr != "" {
		for _, part := range splitTopLevelCommasSem(argsStr) {
			if !sa.isTypeValid(strings.TrimSpace(part)) {
				return false
			}
		}
	}
	// 递归校验返回类型
	return sa.isTypeValid(retStr)
}

// collectTypeName 提取类型字符串中的基础类型名（剥 const/指针后缀），
// 用于把第三方库函数签名中的 C typedef 类型登记为合法类型
func (sa *SemanticAnalyzer) collectTypeName(set map[string]bool, typeStr string) {
	t := strings.TrimSpace(typeStr)
	if t == "" {
		return
	}
	set[t] = true
	t = strings.TrimPrefix(t, "const ")
	for strings.HasSuffix(t, "*") || strings.HasSuffix(t, "const") {
		t = strings.TrimSuffix(strings.TrimSpace(t), "*")
		t = strings.TrimSuffix(strings.TrimSpace(t), "const")
		t = strings.TrimSpace(t)
		if t == "" {
			break
		}
		set[t] = true
	}
}

// analyzeIfStatement 分析 if 语句
func (sa *SemanticAnalyzer) analyzeIfStatement(stmt *ast.IfStatement) {
	// 检测 if-else if 链中的连续单变量 == 比较, 建议改用 match
	// 只在链的最外层根 if 检测一次, 内层 else-if 跳过 (避免重复警告)
	if !sa.inElseIfChain {
		sa.checkIfChainForMatch(stmt)
	}
	if stmt.Condition != nil {
		sa.analyzeExpression(stmt.Condition)
		// 条件类型检查: 只允许布尔表达式 (bool 变量/true/false 或比较/逻辑运算)
		sa.validateCondition(stmt.Condition)
	}
	// 空体警告 (clang -Wempty-body)
	if len(stmt.Body) == 0 {
		sa.errorCollector.AddSemanticWarning(
			"if 语句空体, 条件成立时没有任何操作",
			stmt.Pos.Line, stmt.Pos.Column, "empty_body",
			"如果条件不需要处理, 请删除整个 if 语句",
		)
	}

	// ===== 路径敏感空安全 =====
	// 1. 快照当前 NullChecked 状态
	snap := sa.snapshotNullChecked()
	// 2. 从条件中提取 then/else 分支应标记的变量
	thenChecked, elseChecked := sa.extractNullConditions(stmt.Condition)
	// 值域分析：从条件提取 then/else 分支的区间收缩（快照用于分支后恢复）
	ivSnap := sa.snapshotVarIntervals()
	thenIv, elseIv := sa.extractIntervalConditions(stmt.Condition)
	// 3. 应用 then 标记，分析 then 体，记录 then 结束时的状态
	sa.applyNullChecked(thenChecked)
	sa.applyIntervalConditions(thenIv)
	sa.pushBlock() // if then 体：块路径跟踪（redeclaration 区分用）
	for _, bodyStmt := range stmt.Body {
		sa.analyzeStatement(bodyStmt)
	}
	sa.popBlock()
	thenState := sa.collectNullChecked()
	// 4. 恢复快照，应用 else 标记，分析 else 体，记录 else 结束时的状态
	sa.restoreNullChecked(snap)
	sa.restoreVarIntervals(ivSnap)
	hasElse := len(stmt.Else) > 0
	sa.applyNullChecked(elseChecked)
	sa.applyIntervalConditions(elseIv)
	sa.pushBlock() // if else 体：块路径跟踪（redeclaration 区分用）
	for _, elseStmt := range stmt.Else {
		// else-if 嵌套: 作为链的一部分, 跳过独立检测
		if nested, ok := elseStmt.(*ast.IfStatement); ok {
			oldInChain := sa.inElseIfChain
			sa.inElseIfChain = true
			sa.analyzeStatement(nested)
			sa.inElseIfChain = oldInChain
			continue
		}
		sa.analyzeStatement(elseStmt)
	}
	elseState := sa.collectNullChecked()
	sa.popBlock()
	sa.restoreVarIntervals(ivSnap)
	// 5. 恢复快照，合并状态
	//    - 提前返回优化：如果 then 分支以 return 结束，则 if 后的代码一定在 else 路径上，
	//      无 else 时应用 else 标记，有 else 时直接用 elseState
	//    - 否则：有 else 时取 then∩else（两个分支都标记才保留）；
	//      无 else 时直接恢复快照（then 中的标记不保留，因为 else 路径可能不执行）
	sa.restoreNullChecked(snap)
	thenReturns := endsWithReturn(stmt.Body)
	if thenReturns {
		// then 分支以 return 结束，if 后一定在 else 路径上
		if hasElse {
			// 直接用 else 分支结束时的状态
			for name := range elseState {
				if sym := sa.symbolTable.GetSymbol(name); sym != nil && sym.Nullable {
					sym.NullChecked = true
				}
			}
		} else {
			// 无 else 时应用条件的 else 标记（如 x == null 的 else 中 x 非空）
			sa.applyNullChecked(elseChecked)
		}
	} else if hasElse {
		for name := range thenState {
			if elseState[name] {
				if sym := sa.symbolTable.GetSymbol(name); sym != nil && sym.Nullable {
					sym.NullChecked = true
				}
			}
		}
	}
}

// IfChainWillBeOptimized 由编译流水线注入：判定该 if/else-if 链是否会被前端
// 跳转表优化自动折叠。
//
// 用注入而不是直接依赖 opt 包，是为了让 sema 保持"不知道优化 pass 存在"
// 的依赖方向；未注入时（单测、其它调用方）返回 false，行为与改动前一致
// ——所有链照旧告警。
var IfChainWillBeOptimized func(stmt *ast.IfStatement) bool

// checkIfChainForMatch 检测 if-else if 链中的连续单变量 == 比较
// 例如: if (x == a) { ... } else if (x == b) { ... } else if (x == c) { ... }
// 触发 warning, 建议改用 match 表达式
func (sa *SemanticAnalyzer) checkIfChainForMatch(stmt *ast.IfStatement) {
	// 该链会被前端跳转表优化自动折叠成一次分派时，这条建议已无意义：
	// 顺序比较已经被编译器消掉，手工改写成 match 反而丢掉自动优化。
	// 判定由编译流水线注入（见 IfChainWillBeOptimized），未注入或优化关闭
	// （-O0 / KAULA_OPT_DISABLE）时保持原有告警行为。
	if IfChainWillBeOptimized != nil && IfChainWillBeOptimized(stmt) {
		return
	}
	// 收集链上所有分支: 每个分支的条件是否是 同一变量 == 值
	var chainVars []string
	cur := stmt
	for cur != nil {
		varName := ""
		if bin, ok := cur.Condition.(*ast.BinaryExpression); ok && bin.Operator == "==" {
			if id, ok := bin.Left.(*ast.Identifier); ok {
				varName = id.Name
			} else if id, ok := bin.Right.(*ast.Identifier); ok {
				varName = id.Name
			}
		}
		chainVars = append(chainVars, varName)

		// 寻找下一个 else if (Else 中嵌套的 IfStatement)
		var next *ast.IfStatement
		for _, elseStmt := range cur.Else {
			if nested, ok := elseStmt.(*ast.IfStatement); ok {
				next = nested
				break
			}
		}
		cur = next
	}

	// 至少 2 个分支且所有分支都是同一变量的 == 比较
	if len(chainVars) < 2 {
		return
	}
	first := chainVars[0]
	if first == "" {
		return
	}
	for _, v := range chainVars[1:] {
		if v != first {
			return
		}
	}

	sa.errorCollector.AddSemanticWarning(
		fmt.Sprintf("连续 %d 个分支对同一变量 '%s' 做 == 比较, 建议改用 match 表达式", len(chainVars), first),
		stmt.Pos.Line, stmt.Pos.Column,
		"if_chain_should_use_match",
		fmt.Sprintf("建议改写为 match(%s) { ... } 形式, 更清晰且可穷尽所有情况", first),
	)
}

// markNullCheckedInCondition 检测 if 条件中的 null 检查模式
// 支持: if x != null, if null != x, if x == null (else 分支中 x 已检查)
func (sa *SemanticAnalyzer) markNullCheckedInCondition(cond ast.Expression) {
	binExpr, ok := cond.(*ast.BinaryExpression)
	if !ok {
		return
	}
	isNullCheck := false
	var checkedVar string

	// x != null (大写 NULL 兼容)
	if binExpr.Operator == "!=" {
		if ident, ok := binExpr.Left.(*ast.Identifier); ok {
			if right, ok := binExpr.Right.(*ast.Identifier); ok && (right.Name == "null" || right.Name == "NULL") {
				isNullCheck = true
				checkedVar = ident.Name
			}
		}
	}
	// null != x (大写 NULL 兼容)
	if binExpr.Operator == "!=" {
		if left, ok := binExpr.Left.(*ast.Identifier); ok && (left.Name == "null" || left.Name == "NULL") {
			if ident, ok := binExpr.Right.(*ast.Identifier); ok {
				isNullCheck = true
				checkedVar = ident.Name
			}
		}
	}

	if isNullCheck && checkedVar != "" {
		symbol := sa.symbolTable.GetSymbol(checkedVar)
		if symbol != nil && symbol.Nullable {
			symbol.NullChecked = true
		}
	}
}

// ===== 路径敏感空安全（Path-Sensitive Null Safety）=====
// 核心思想：if/while 条件中的 null 检查只在对应分支内有效，
// 分支结束后需要恢复状态；if-else 后取两个分支的交集。

// nullCheckSnapshot 保存一组 Nullable 符号的 NullChecked 状态
type nullCheckSnapshot map[string]bool

// snapshotNullChecked 遍历所有作用域，保存所有 Nullable 符号的 NullChecked 状态
func (sa *SemanticAnalyzer) snapshotNullChecked() nullCheckSnapshot {
	snap := make(nullCheckSnapshot)
	st := sa.symbolTable
	for st != nil {
		for name, sym := range st.GetAllSymbols() {
			if sym.Nullable {
				snap[name] = sym.NullChecked
			}
		}
		st = st.GetParent()
	}
	return snap
}

// restoreNullChecked 恢复 NullChecked 状态到快照
func (sa *SemanticAnalyzer) restoreNullChecked(snap nullCheckSnapshot) {
	st := sa.symbolTable
	for st != nil {
		for name, sym := range st.GetAllSymbols() {
			if sym.Nullable {
				if val, ok := snap[name]; ok {
					sym.NullChecked = val
				} else {
					sym.NullChecked = false
				}
			}
		}
		st = st.GetParent()
	}
}

// extractNullConditions 从 if/while 条件中提取 null 检查信息。
// 返回 thenChecked（条件为真时应标记为已检查的变量名）和
// elseChecked（条件为假时应标记为已检查的变量名）。
// 支持：x != null、x == null、&&、||、!、括号嵌套。
func (sa *SemanticAnalyzer) extractNullConditions(cond ast.Expression) (thenChecked, elseChecked []string) {
	if cond == nil {
		return nil, nil
	}
	switch e := cond.(type) {
	case *ast.BinaryExpression:
		// x != null 或 null != x → then 中 x 已检查
		if e.Operator == "!=" {
			if ident, ok := e.Left.(*ast.Identifier); ok {
				if right, ok := e.Right.(*ast.Identifier); ok && (right.Name == "null" || right.Name == "NULL") {
					if sym := sa.symbolTable.GetSymbol(ident.Name); sym != nil && sym.Nullable {
						return []string{ident.Name}, nil
					}
				}
			}
			if left, ok := e.Left.(*ast.Identifier); ok && (left.Name == "null" || left.Name == "NULL") {
				if ident, ok := e.Right.(*ast.Identifier); ok {
					if sym := sa.symbolTable.GetSymbol(ident.Name); sym != nil && sym.Nullable {
						return []string{ident.Name}, nil
					}
				}
			}
		}
		// x == null 或 null == x → else 中 x 已检查
		if e.Operator == "==" {
			if ident, ok := e.Left.(*ast.Identifier); ok {
				if right, ok := e.Right.(*ast.Identifier); ok && (right.Name == "null" || right.Name == "NULL") {
					if sym := sa.symbolTable.GetSymbol(ident.Name); sym != nil && sym.Nullable {
						return nil, []string{ident.Name}
					}
				}
			}
			if left, ok := e.Left.(*ast.Identifier); ok && (left.Name == "null" || left.Name == "NULL") {
				if ident, ok := e.Right.(*ast.Identifier); ok {
					if sym := sa.symbolTable.GetSymbol(ident.Name); sym != nil && sym.Nullable {
						return nil, []string{ident.Name}
					}
				}
			}
		}
		// &&：两个条件都为真时进入 then，then 标记是两个的并集；
		// else 中至少一个为假，无法确定单个，保守不标记
		if e.Operator == "&&" {
			then1, _ := sa.extractNullConditions(e.Left)
			then2, _ := sa.extractNullConditions(e.Right)
			then := append(append([]string{}, then1...), then2...)
			return then, nil
		}
		// ||：至少一个为真时进入 then，无法确定单个，保守不标记；
		// else 中两个都为假，else 标记是两个的并集
		if e.Operator == "||" {
			_, else1 := sa.extractNullConditions(e.Left)
			_, else2 := sa.extractNullConditions(e.Right)
			elseChecked := append(append([]string{}, else1...), else2...)
			return nil, elseChecked
		}
	case *ast.UnaryExpression:
		// !cond：取反 then 和 else
		if e.Operator == "!" {
			then, elseChecked := sa.extractNullConditions(e.Right)
			return elseChecked, then
		}
	case *ast.ParenExpression:
		return sa.extractNullConditions(e.Inner)
	}
	return nil, nil
}

// applyNullChecked 标记一组 Nullable 变量为已检查
func (sa *SemanticAnalyzer) applyNullChecked(names []string) {
	for _, name := range names {
		if sym := sa.symbolTable.GetSymbol(name); sym != nil && sym.Nullable {
			sym.NullChecked = true
		}
	}
}

// collectNullChecked 收集当前所有 NullChecked 的 Nullable 变量名集合
func (sa *SemanticAnalyzer) collectNullChecked() map[string]bool {
	result := make(map[string]bool)
	st := sa.symbolTable
	for st != nil {
		for name, sym := range st.GetAllSymbols() {
			if sym.Nullable && sym.NullChecked {
				result[name] = true
			}
		}
		st = st.GetParent()
	}
	return result
}

// analyzeWhileStatement 分析 while 语句
func (sa *SemanticAnalyzer) analyzeWhileStatement(stmt *ast.WhileStatement) {
	if stmt.Condition != nil {
		sa.analyzeExpression(stmt.Condition)
		// 条件类型检查：只允许布尔表达式
		sa.validateCondition(stmt.Condition)
	}
	// 空体警告 (clang -Wempty-body)
	if len(stmt.Body) == 0 {
		sa.errorCollector.AddSemanticWarning(
			"while 语句空体, 条件为真时不做任何操作(可能死循环)",
			stmt.Pos.Line, stmt.Pos.Column, "empty_body",
			"如果循环体不需要处理, 请删除整个 while 语句",
		)
	}
	// 路径敏感空安全：循环条件判空在循环体内有效，循环后不保留
	// （循环可能不执行，所以循环体内的标记不应带到循环后）
	snap := sa.snapshotNullChecked()
	thenChecked, _ := sa.extractNullConditions(stmt.Condition)
	sa.applyNullChecked(thenChecked)
	// 值域分析：循环条件为真时收缩区间，循环后恢复（循环可能不执行）
	ivSnap := sa.snapshotVarIntervals()
	thenIv, _ := sa.extractIntervalConditions(stmt.Condition)
	sa.applyIntervalConditions(thenIv)
	sa.pushBlock() // while 体：块路径跟踪（redeclaration 区分用）
	for _, bodyStmt := range stmt.Body {
		sa.analyzeStatement(bodyStmt)
	}
	sa.popBlock()
	sa.restoreNullChecked(snap)
	sa.restoreVarIntervals(ivSnap)
}

// validateCondition 校验 if/while 条件的合法性。
// 规则:
//   - 允许: bool 变量裸名、true/false 字面量、比较表达式(== != < > <= >=)
//   - 比较表达式的左操作数必须是变量/成员/调用等非字面量
//   - 右操作数可以是数字字面量或变量, 但不能是 true/false
//   - 禁止: 非 bool 变量裸名、数字字面量裸名、字面量作比较左值
func (sa *SemanticAnalyzer) validateCondition(cond ast.Expression) {
	if cond == nil {
		return
	}
	switch e := cond.(type) {
	case *ast.Identifier:
		// true / false 字面量直接允许
		if e.Name == "true" || e.Name == "false" {
			return
		}
		// 数字字面量裸名禁止 (如 if (1))
		if _, err := strconv.ParseInt(e.Name, 10, 64); err == nil {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("if/while 条件不能是数字字面量 '%s'", e.Name),
				e.Pos.Line, e.Pos.Column, "condition_type",
				"请使用比较表达式, 如: if (x != 0)、if (x > 0)")
			return
		}
		// bool 变量裸名允许
		t := sa.inferExpressionType(cond)
		if t == "bool" {
			return
		}
		// 其余裸名禁止, 给出改写建议
		suggestion := fmt.Sprintf("请使用比较表达式, 如: if (%s != null)", e.Name)
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("if/while 条件必须是布尔值, 不能直接使用变量 '%s' (类型: %s)", e.Name, t),
			e.Pos.Line, e.Pos.Column, "condition_type",
			suggestion)
	case *ast.BinaryExpression:
		// 比较表达式允许
		switch e.Operator {
		case "==", "!=", "<", ">", "<=", ">=":
			// 左操作数必须是变量/成员/调用等, 不能是字面量
			if isLiteralExpr(e.Left) {
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("比较表达式的左侧不能是字面量 (运算符 '%s')", e.Operator),
					e.Pos.Line, e.Pos.Column, "condition_type",
					"请把字面量放到比较运算符右侧, 如: if (x == 5)")
			}
			// 右操作数不能是 true/false（除非左侧是布尔表达式, 如 if (flag == true))
			if isBoolLiteralValue(e.Right) {
				leftType := sa.inferExpressionType(e.Left)
				if leftType != "bool" {
					sa.errorCollector.AddSemanticError(
						"比较表达式的右侧不能使用 true/false, 直接使用布尔变量或比较结果",
						e.Pos.Line, e.Pos.Column, "condition_type",
						"如: if (flag)、if (a > b)")
				}
			}
		// 逻辑组合 && ||: 两侧递归校验必须是布尔条件
		case "&&", "||":
			if e.Left != nil {
				sa.validateCondition(e.Left)
			}
			if e.Right != nil {
				sa.validateCondition(e.Right)
			}
		default:
			// 算术/赋值等表达式禁止作为条件
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("if/while 条件不能是算术/赋值表达式 (运算符 '%s')", e.Operator),
				e.Pos.Line, e.Pos.Column, "condition_type",
				"请使用比较表达式或布尔变量")
		}
	default:
		// 其他表达式 (函数调用返回非 bool、索引、成员访问等) 需推断类型
		t := sa.inferExpressionType(cond)
		if t == "bool" {
			return
		}
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("if/while 条件必须是布尔值, 当前表达式类型: %s", t),
			e.GetPosition().Line, e.GetPosition().Column, "condition_type",
			"请使用比较表达式或布尔变量")
	}
}

// isLiteralExpr 判断表达式是否为字面量 (数字/字符串/布尔/null)
func isLiteralExpr(expr ast.Expression) bool {
	switch expr.(type) {
	case *ast.IntegerLiteral, *ast.FloatLiteral, *ast.StringLiteral, *ast.BooleanLiteral:
		return true
	case *ast.Identifier:
		id := expr.(*ast.Identifier)
		return id.Name == "true" || id.Name == "false" || id.Name == "null"
	case *ast.LiteralExpression:
		return true
	default:
		return false
	}
}

// isBoolLiteralValue 判断表达式是否为 true/false 字面量
func isBoolLiteralValue(expr ast.Expression) bool {
	switch e := expr.(type) {
	case *ast.BooleanLiteral:
		return true
	case *ast.Identifier:
		return e.Name == "true" || e.Name == "false"
	case *ast.LiteralExpression:
		return e.Kind == "bool" || e.Kind == "boolean"
	default:
		return false
	}
}

// analyzeForInStatement 分析 range-based for 迭代语句
// 支持两种形式：
//   - for x in range(...) { body }：循环变量类型为 int (i64)
//   - for x in arr { body }：从数组/切片类型推断元素类型
func (sa *SemanticAnalyzer) analyzeForInStatement(stmt *ast.ForInStatement) {
	// 注意：不要对 stmt.Variable 调用 analyzeExpression，因为它是被 for-in 声明的循环变量，
	// 在注册到符号表之前不应被当作普通标识符检查。
	if stmt.Iterable != nil {
		sa.analyzeExpression(stmt.Iterable)
	}
	// 推断循环变量类型
	if stmt.Variable != nil && stmt.Iterable != nil {
		if isRangeCallExpr(stmt.Iterable) {
			// range(...) 产生的值为整数类型
			sa.checkVariableShadow(stmt.Variable.Name, stmt.Pos.Line, stmt.Pos.Column)
			sa.symbolTable.AddSymbol(stmt.Variable.Name, "int", false, "local", stmt.Pos.Line, stmt.Pos.Column)
		} else {
			iterType := sa.inferExpressionType(stmt.Iterable)
			elemType := inferElementType(iterType)
			if elemType != "" {
				sa.checkVariableShadow(stmt.Variable.Name, stmt.Pos.Line, stmt.Pos.Column)
				sa.symbolTable.AddSymbol(stmt.Variable.Name, elemType, false, "local", stmt.Pos.Line, stmt.Pos.Column)
			}
		}
	}
	// 路径敏感空安全：for-in 循环体可能不执行，循环体内的标记不应带到循环后
	snap := sa.snapshotNullChecked()
	// 值域分析：range(...) 循环变量在循环体内的编译期区间可证
	ivSnap := sa.snapshotVarIntervals()
	if rv, ok := sa.rangeVariableInterval(stmt.Iterable); ok && stmt.Variable != nil {
		sa.varIntervals[stmt.Variable.Name] = rv
	}
	sa.pushBlock() // for-in 体：块路径跟踪（redeclaration 区分用）
	for _, bodyStmt := range stmt.Body {
		sa.analyzeStatement(bodyStmt)
	}
	sa.popBlock()
	sa.restoreNullChecked(snap)
	sa.restoreVarIntervals(ivSnap)
}

// isRangeCallExpr 判断表达式是否为 range(...) 调用
func isRangeCallExpr(expr ast.Expression) bool {
	call, ok := expr.(*ast.CallExpression)
	if !ok || call == nil {
		return false
	}
	id, ok := call.Function.(*ast.Identifier)
	return ok && id.Name == "range" && len(call.Args) >= 1 && len(call.Args) <= 3
}

// inferElementType 从数组/切片类型字符串中提取元素类型
// [3]i32 → i32, []string → string, []i8 → i8
func inferElementType(typeStr string) string {
	if len(typeStr) > 0 && typeStr[0] == '[' {
		closeBracket := strings.Index(typeStr, "]")
		if closeBracket > 0 {
			return typeStr[closeBracket+1:]
		}
	}
	return ""
}

// analyzeReturnStatement 分析 return 语句
func (sa *SemanticAnalyzer) analyzeReturnStatement(stmt *ast.ReturnStatement) {
	if stmt.Value != nil {
		sa.analyzeExpression(stmt.Value)
		// 套用类型显式转换边界：返回值跨边界需 adopt/unwrap
		if sa.currentFunction != nil && sa.currentFunction.ReturnType != "" {
			sa.checkAdoptConversion(sa.currentFunction.ReturnType, stmt.Value, stmt.Pos, "函数返回")
		}
		// 前端严格化：返回值类型 vs 函数声明返回类型
		if sa.currentFunction != nil {
			declaredRet := sa.currentFunction.ReturnType
			// void 函数不允许返回值
			if declaredRet == "" || declaredRet == "void" {
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("函数 '%s' 声明为无返回值(void)，但 return 带了表达式", sa.currentFunction.Name),
					stmt.Pos.Line, stmt.Pos.Column,
					"return_value_in_void_fn",
					"去掉 return 后的表达式，或将函数返回类型改为对应类型",
				)
			} else {
				actualT := sa.inferExpressionType(stmt.Value)
				_, isAdopt := isAdoptBuiltinCall(stmt.Value)
				if actualT != "" && !isAdopt && !sa.typesCompatible(declaredRet, actualT) {
					sa.errorCollector.AddSemanticError(
						fmt.Sprintf("函数 '%s' 声明返回 '%s'，但 return 表达式类型为 '%s'", sa.currentFunction.Name, declaredRet, actualT),
						stmt.Pos.Line, stmt.Pos.Column,
						"return_type_mismatch",
						castSuggestion(declaredRet),
					)
				}
			}
		}
		// 空指针安全: 可空值从非可空返回类型的函数返回
		if id, ok := stmt.Value.(*ast.Identifier); ok {
			if sym := sa.symbolTable.GetSymbol(id.Name); sym != nil && sym.Nullable && !sym.NullChecked {
				retType := ""
				if sa.currentFunction != nil {
					retType = sa.currentFunction.ReturnType
				}
				if retType != "" && !isNullableTypeName(retType) {
					sa.errorCollector.AddSemanticError(
						fmt.Sprintf("可空变量 '%s' 未判空即从返回类型 '%s' 的函数返回", id.Name, retType),
						stmt.Pos.Line, stmt.Pos.Column, "nullable_returned",
						"先判空再返回, 或将函数返回类型改为可空: "+retType+"?",
					)
				}
			}
		}
	}
}

// analyzeExpression 分析表达式（遍历所有表达式节点并检查）
func (sa *SemanticAnalyzer) analyzeExpression(expr ast.Expression) {
	if expr == nil {
		return
	}
	switch e := expr.(type) {
	case *ast.Identifier:
		sa.analyzeIdentifier(e)
	case *ast.BinaryExpression:
		sa.analyzeBinaryExpression(e)
	case *ast.UnaryExpression:
		sa.analyzeUnaryExpression(e)
	case *ast.CallExpression:
		sa.analyzeCallExpression(e)
	case *ast.SpawnExpression:
		sa.analyzeSpawnExpression(e)
	case *ast.IndexExpression:
		sa.analyzeIndexExpression(e)
	case *ast.MemberExpression:
		sa.analyzeMemberExpression(e)
	case *ast.MemberAccessExpression:
		// 成员访问 (obj.field / obj.method()): 分析 Object, 标记符号为已使用
		if e.Object != nil {
			sa.analyzeExpression(e.Object)
		}
		// 前端严格化：struct/class 字段存在性校验。
		// 历史问题：p.zzz 这种写法 sema 不报错，漏到 clang 才报
		// "'Point' has no member named 'zzz'"。
		sa.checkFieldExists(e.Object, e.Member, e.Pos)
	case *ast.LiteralExpression:
		// 字面量不需要额外分析
	case *ast.ParenExpression:
		sa.analyzeExpression(e.Inner)
	case *ast.ConditionalExpression:
		sa.analyzeExpression(e.Condition)
		sa.analyzeExpression(e.TrueExpr)
		sa.analyzeExpression(e.FalseExpr)
	case *ast.AwaitExpression:
		// await h：h 是对句柄变量的读取。不分析会漏掉 Referenced 标记，
		// 让 `Handle h2 = h1; ... h2.await` 误报 unused_but_set
		// （h2 被赋值但"从未读取"）。顺带让未定义句柄也能在 sema 层报错。
		if e.Handle != nil {
			sa.analyzeExpression(e.Handle)
		}
	case *ast.MatchExpression:
		sa.analyzeMatchExpression(e)
	case *ast.ArrayLiteral:
		for _, elem := range e.Elements {
			sa.analyzeExpression(elem)
		}
	case *ast.ObjectLiteral:
		// 裸机（--freestanding / --wasm）没有托管 std 运行时：object 字面量生成的
		// dynobj_create / dynobj_set / dynobj_box_* 全部实现在 std/obj/dynobj.c，
		// 建立在 std_malloc 与 StringObject 之上。历史行为是前端一路放行、
		// 链接期才炸 undefined symbol；与 object 声明同样提前到 sema 拒绝。
		if sa.freestanding {
			sa.errorCollector.AddSemanticError(
				"object 字面量依赖托管动态对象运行时（dynobj_*），裸机（--freestanding）不支持",
				e.Pos.Line,
				e.Pos.Column,
				"object_freestanding_unsupported",
				"改用 struct 字面量，或去掉 --freestanding 走托管编译",
			)
			return
		}
		// 动态对象字面量：检查字段重名，分析字段值
		seen := make(map[string]bool)
		for _, field := range e.Fields {
			if seen[field.Name] {
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("动态对象字面量中字段 '%s' 重复定义", field.Name),
					field.Pos.Line,
					field.Pos.Column,
					"duplicate_object_field",
					"删除重复的字段或改名",
				)
			}
			seen[field.Name] = true
			if field.Value != nil {
				sa.analyzeExpression(field.Value)
			}
		}
	case *ast.LambdaExpression:
		sa.analyzeLambdaExpression(e)
	case *ast.PrefixCallExpression:
		// 语句位置的前缀调用由 analyzeStatement 先行分派；这里覆盖**表达式位置**
		// （`i64 v = @Max(a = x, b = y)`）：同样要分析实参、校验参数名，
		// 否则表达式级宏里的参数错误会在生成阶段才暴露。
		sa.analyzePrefixCallExpression(e)
	case *ast.SizeOfExpression, *ast.AlignOfExpression, *ast.OffsetOfExpression:
		// 编译期内建函数，类型检查在 inferExpressionType 中处理
	case *ast.ComptimeExpression:
		sa.comptimeDepth++
		sa.analyzeExpression(e.Inner)
		sa.comptimeDepth--
	case *ast.ShapeOfExpression:
		if sa.comptimeDepth == 0 {
			sa.errorCollector.AddSemanticError(
				"shape_of 只能用在 comptime(...) 上下文里",
				e.Pos.Line, e.Pos.Column, "shape_of_outside_comptime",
				"把表达式包进 comptime(...)：comptime(shape_of(x))",
			)
		}
		sa.analyzeExpression(e.Target)
	case *ast.TypeNameExpression, *ast.FieldCountExpression, *ast.TypeKindExpression:
		// 编译期反射函数，不需要额外分析
	case *ast.FieldNameExpression:
		sa.analyzeExpression(e.Index)
	case *ast.FieldTypeExpression:
		sa.analyzeExpression(e.Index)
	case *ast.AttributeExpression:
		// 表达式级属性（#[asm(...)]、#[atomic_load(...)] 等）
		// 参数是字符串字面量或变量引用，由 codegen 负责生成 C 代码
		// 这里做基本的名称校验
		if e.Attr != nil {
			switch e.Attr.Name {
			case "asm", "volatile_load", "volatile_store",
				"atomic_load", "atomic_store", "atomic_cas", "atomic_faa", "fence":
				// 已知的属性表达式，跳过参数分析（参数可以是表达式或字符串）
			default:
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("未知的属性表达式: #[%s]", e.Attr.Name),
					e.Pos.Line,
					e.Pos.Column,
					"",
					"支持的属性表达式: asm, volatile_load, volatile_store, atomic_load, atomic_store, atomic_cas, atomic_faa, fence",
				)
			}
		}
	case *ast.TypeCastExpression:
		sa.analyzeTypeCastExpression(e)
	}
}

// analyzeIdentifier 分析标识符
func (sa *SemanticAnalyzer) analyzeIdentifier(expr *ast.Identifier) {
	if expr == nil {
		return
	}
	if expr.Name == "null" || expr.Name == "NULL" || expr.Name == "true" || expr.Name == "false" {
		return
	}

	// range 是内置迭代器构造，仅在 for-in 上下文中作为 range(...) 使用
	if expr.Name == "range" {
		return
	}

	// 处理前缀变量（$var）
	if expr.IsPrefixVar {
		if sa.currentPrefixTable != nil {
			symbol := sa.currentPrefixTable.GetSymbol(expr.Name)
			if symbol == nil && sa.macroDeclaresParam(expr.Name) {
				// 内层前缀体引用了外层前缀的参数（$fwd = $x 这类转发）：
				// 名字属于外层声明域，本层符号表里没有是正常的。
				// 表达式级宏（#[prefix] fn）里 $name 与函数形参 name 是
				// 同一实体，一并标记形参为已引用（否则 unused_parameter
				// 会对只通过 $name 引用的形参误报）。
				sa.markParameterReferenced(expr.Name)
				return
			}
			if symbol != nil {
				sa.markParameterReferenced(expr.Name)
				return
			}
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("未定义的前缀变量: '$%s'", expr.Name),
				expr.Pos.Line,
				expr.Pos.Column,
				"undefined_variable",
				"请确保前缀变量已声明后再使用",
			)
			return
		}
		// 如果不在 @前缀块 中，$var 引用是不合法的
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("前缀变量 '$%s' 只能在 @前缀块 中使用", expr.Name),
			expr.Pos.Line,
			expr.Pos.Column,
			"undefined_variable",
			"请确保在 @前缀名 { } 块中使用 $ 前缀变量",
		)
		return
	}

	symbol := sa.symbolTable.GetSymbol(expr.Name)
	// 类字段符号只能通过 self.field 显式访问（强制 self 策略）。
	// 字段在 analyzeClassStatement 中以 scope="field_<类名>" 注册到全局符号表，
	// 裸名引用会解析到它，此处拦截并提示改用 self.field。
	if symbol != nil && strings.HasPrefix(symbol.Scope, "field_") {
		className := strings.TrimPrefix(symbol.Scope, "field_")
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("未定义的变量: '%s'", expr.Name),
			expr.Pos.Line,
			expr.Pos.Column,
			"undefined_variable",
			fmt.Sprintf("类 '%s' 的字段必须通过 self.%s 显式访问", className, expr.Name),
		)
		return
	}
	if symbol == nil {
		// 本地 import 的 pub 函数（跨文件调用）不算未定义
		if sa.localImportFuncs[expr.Name] {
			return
		}
		// 本地 import / export 的变量（跨文件变量引用）不算未定义
		if sa.localPubVars[expr.Name] {
			return
		}
		// 函数存在于被 import 模块但未导出(pub): 报"未导出"错误
		if sa.localModuleFuncs[expr.Name] {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("函数 '%s' 存在于被导入的模块, 但未通过 pub 导出", expr.Name),
				expr.Pos.Line,
				expr.Pos.Column,
				"not_exported",
				fmt.Sprintf("发现以下同名函数, 但未使用pub修饰: %s; 添加 pub 修饰符: pub fn %s(...)", expr.Name, expr.Name),
			)
			return
		}
		// 类方法/构造函数作用域内：若该名字恰好是当前类的字段，
		// 提示必须通过 self.field 显式访问（强制 self 策略）。
		if hint := sa.classFieldAccessHint(expr.Name); hint != "" {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("未定义的变量: '%s'", expr.Name),
				expr.Pos.Line,
				expr.Pos.Column,
				"undefined_variable",
				hint,
			)
			return
		}
		// 库函数必须使用限定名调用（如 std.io.println）；裸名一律视为未定义
		if hint := sa.libQualifiedHint(expr.Name); hint != "" {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("未定义的变量: '%s'", expr.Name),
				expr.Pos.Line,
				expr.Pos.Column,
				"undefined_variable",
				fmt.Sprintf("%s 是库函数，必须使用限定形式调用, 例如: %s(...)", expr.Name, hint),
			)
			return
		}
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("未定义的变量: '%s'", expr.Name),
			expr.Pos.Line,
			expr.Pos.Column,
			"undefined_variable",
			sa.undefinedVariableSuggestion(expr.Name),
		)
	}
	// 标记符号为已使用(unused 检查用)
	if symbol != nil {
		symbol.Referenced = true
		symbol.Read = true
	}
}

// undefinedVariableSuggestion 为未定义标识符生成诊断建议：
// 在本地 import 的所有文件中搜索相似函数名(编辑距离<=2), 命中则提示"发现以下相似函数"。
func (sa *SemanticAnalyzer) undefinedVariableSuggestion(name string) string {
	similar := sa.suggestSimilarLocalFunctions(name)
	if len(similar) > 0 {
		return "发现以下相似函数: " + strings.Join(similar, "、")
	}
	return "请确保变量已声明后再使用"
}

// suggestSimilarLocalFunctions 在本地 import 文件(含嵌套)的函数名集合中
// 搜索与 name 编辑距离<=2 的相似函数名(排除同名), 最多返回 5 个, 按字典序。
func (sa *SemanticAnalyzer) suggestSimilarLocalFunctions(name string) []string {
	var similar []string
	seen := make(map[string]bool)
	for fn := range sa.localModuleFuncs {
		if fn == name || seen[fn] {
			continue
		}
		if levenshteinDistance(name, fn) <= 2 {
			similar = append(similar, fn)
			seen[fn] = true
		}
	}
	sort.Strings(similar)
	if len(similar) > 5 {
		similar = similar[:5]
	}
	return similar
}

// levenshteinDistance 计算两个字符串的编辑距离(插入/删除/替换各计 1)。
func levenshteinDistance(a, b string) int {
	la, lb := len(a), len(b)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	cur := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		cur[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			m := prev[j] + 1
			if cur[j-1]+1 < m {
				m = cur[j-1] + 1
			}
			if prev[j-1]+cost < m {
				m = prev[j-1] + cost
			}
			cur[j] = m
		}
		prev, cur = cur, prev
	}
	return prev[lb]
}

// variableDeclScope 返回变量声明所在的 scope 标记(顶层为 global, 其余 local)
func (sa *SemanticAnalyzer) variableDeclScope() string {
	if sa.symbolTable.IsGlobal() {
		return "global"
	}
	return "local"
}

// pushBlock 进入一个新的语句块（if/while/for 体、显式 { } 块等）。
// 用于前端严格化的块路径跟踪，见 SemanticAnalyzer.declBlocks 注释。
func (sa *SemanticAnalyzer) pushBlock() {
	sa.blockCounter++
	sa.blockPath = append(sa.blockPath, sa.blockCounter)
}

// popBlock 离开语句块，与 pushBlock 成对使用。
func (sa *SemanticAnalyzer) popBlock() {
	if len(sa.blockPath) > 0 {
		sa.blockPath = sa.blockPath[:len(sa.blockPath)-1]
	}
}

// declInVisibleScope 判断名字的上一次声明是否位于当前声明点的可见作用域内
// （上一次声明在当前块或其祖先块）。是 → 两次声明覆盖同一个符号表条目且同时
// 可见，属于真正的重复声明；否 → 上一次声明在兄弟块（如前一个循环体）里，
// codegen 生成 C 时落在不同 { } 块中，C 块作用域下合法。
func (sa *SemanticAnalyzer) declInVisibleScope(name string) bool {
	prev, ok := sa.declBlocks[name]
	if !ok {
		return false
	}
	if len(prev) > len(sa.blockPath) {
		return false
	}
	for i, id := range prev {
		if sa.blockPath[i] != id {
			return false
		}
	}
	return true
}

// recordDeclBlock 记录名字最近一次声明所在的块路径（覆盖语义与 AddSymbol 一致）。
func (sa *SemanticAnalyzer) recordDeclBlock(name string) {
	p := make([]int, len(sa.blockPath))
	copy(p, sa.blockPath)
	sa.declBlocks[name] = p
}

// checkRedeclaration 前端严格化：同作用域重复声明检查（redeclaration）。
//   - 上一次声明在可见作用域内 → 错误：两次声明覆盖同一个符号表条目，
//     内层块结束后引用会拿到新声明的类型，属于类型混淆隐患；
//   - 上一次声明在兄弟控制流块（如前一个循环体）→ 警告：历史代码大量依赖
//     这种写法（两个循环各自声明 i/a），保持兼容。
func (sa *SemanticAnalyzer) checkRedeclaration(name string, line, col int) {
	if existing := sa.symbolTable.GetLocalSymbol(name); existing != nil && existing.Line != line {
		if sa.declInVisibleScope(name) {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("变量 '%s' 在同一作用域重复声明（上一次在第 %d 行）", name, existing.Line),
				line, col, "redeclaration",
				"删除或改名其中一个声明；若要在控制流块之间复用变量名，请把声明提到块外",
			)
		} else {
			sa.errorCollector.AddSemanticWarning(
				fmt.Sprintf("变量 '%s' 与第 %d 行的声明位于不同控制流块（合法，但可读性差）", name, existing.Line),
				line, col, "redeclaration",
				"在控制流块之间重用变量名虽合法，但可读性差；建议改名",
			)
		}
	}
	sa.recordDeclBlock(name)
}

// checkVariableShadow 检查变量声明是否遮蔽外层作用域同名符号(clang -Wshadow 语义)。
// 排除类型/类/函数名等非变量符号, 避免误报。
func (sa *SemanticAnalyzer) checkVariableShadow(name string, line, col int) {
	if sa.symbolTable.HasLocalSymbol(name) {
		return // 当前作用域重复声明, 由既有检查处理
	}
	outer := sa.symbolTable.GetSymbol(name)
	if outer == nil {
		return
	}
	switch outer.Type {
	case "class", "struct", "interface", "type", "enum", "function", "extern", "module", "import":
		return // 遮蔽类型/函数名不是 -Wshadow 的范畴
	}
	desc := "外层作用域中的同名符号"
	switch outer.Scope {
	case "global":
		desc = "全局变量"
	case "parameter":
		desc = "函数参数"
	case "lambda_param":
		desc = "lambda 参数"
	case "local":
		desc = "外层局部变量"
	default:
		if strings.HasPrefix(outer.Scope, "field_") {
			desc = "类字段"
		}
	}
	sa.errorCollector.AddSemanticWarning(
		fmt.Sprintf("变量 '%s' 遮蔽了%s", name, desc),
		line, col, "shadowing",
		fmt.Sprintf("考虑重命名, 避免与%s同名", desc),
	)
}

// isUnsignedIntType 判断是否无符号整数类型
func isUnsignedIntType(t string) bool {
	switch t {
	case "u8", "u16", "u32", "u64":
		return true
	}
	return false
}

// isSignedIntType 判断是否有符号整数类型
func isSignedIntType(t string) bool {
	switch t {
	case "i8", "i16", "i32", "i64", "int", "long":
		return true
	}
	return false
}

// isZeroLiteral 判断表达式是否为整数 0 字面量
func isZeroLiteral(expr ast.Expression) bool {
	lit, ok := expr.(*ast.IntegerLiteral)
	return ok && lit.Value == 0
}

// integerLiteralRangeWarning 检查整数字面量是否超出窄整数类型范围。
// 超范围返回警告消息, 正常返回空串。
func integerLiteralRangeWarning(typeName string, value uint64) string {
	switch typeName {
	case "u8":
		if value > 255 {
			return fmt.Sprintf("字面量 %d 超出 u8 范围 (0..255)", value)
		}
	case "u16":
		if value > 65535 {
			return fmt.Sprintf("字面量 %d 超出 u16 范围 (0..65535)", value)
		}
	case "u32":
		if value > 4294967295 {
			return fmt.Sprintf("字面量 %d 超出 u32 范围 (0..4294967295)", value)
		}
	case "i8":
		if value > 127 {
			return fmt.Sprintf("字面量 %d 超出 i8 范围 (-128..127)", value)
		}
	case "i16":
		if value > 32767 {
			return fmt.Sprintf("字面量 %d 超出 i16 范围 (-32768..32767)", value)
		}
	case "i32":
		if value > 2147483647 {
			return fmt.Sprintf("字面量 %d 超出 i32 范围", value)
		}
	case "i64", "int":
		if value > 9223372036854775807 {
			return fmt.Sprintf("字面量 %d 超出 i64 范围", value)
		}
	}
	return ""
}

// isIntegerLiteralExpr 判断表达式是否为整数字面量
func isIntegerLiteralExpr(expr ast.Expression) bool {
	_, ok := expr.(*ast.IntegerLiteral)
	return ok
}

// isLiteralExpr 判断表达式是否为数值字面量(整数/浮点)
func isNumericLiteralExpr(expr ast.Expression) bool {
	switch expr.(type) {
	case *ast.IntegerLiteral, *ast.FloatLiteral:
		return true
	}
	return false
}

// isAssignmentOperator 判断是否为赋值类运算符
func isAssignmentOperator(op string) bool {
	switch op {
	case "=", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "<<=", ">>=":
		return true
	}
	return false
}

// isPureValueExpression 判断表达式是否为无副作用的纯值表达式(用于 unused-value 警告)。
// 函数调用/赋值/自增减等有副作用的表达式不算。
func isPureValueExpression(expr ast.Expression) bool {
	switch e := expr.(type) {
	case *ast.BinaryExpression:
		// 赋值类运算符有副作用
		switch e.Operator {
		case "=", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "<<=", ">>=":
			return false
		}
		return true
	case *ast.IntegerLiteral, *ast.FloatLiteral, *ast.StringLiteral, *ast.BooleanLiteral,
		*ast.Identifier, *ast.MemberAccessExpression, *ast.IndexExpression:
		return true
	case *ast.UnaryExpression:
		// 自增减/赋值有副作用; 正负号/取反/取址/解引用是纯值
		switch e.Operator {
		case "++", "--", "++pre", "--pre":
			return false
		}
		return true
	case *ast.ParenExpression:
		return isPureValueExpression(e.Inner)
	}
	return false
}

// isSameIdentifier 判断两个表达式是否为同一个标识符(自比较检查用)
func isSameIdentifier(a, b ast.Expression) bool {
	la, okA := a.(*ast.Identifier)
	lb, okB := b.(*ast.Identifier)
	return okA && okB && la.Name == lb.Name
}

// sameIdentifierName 返回标识符表达式的名字(自比较检查用)
func sameIdentifierName(expr ast.Expression) string {
	if id, ok := expr.(*ast.Identifier); ok {
		return id.Name
	}
	return ""
}

// checkSignCompare 检查有符号/无符号整数比较(clang -Wsign-compare)。
// 任一侧是整数字面量则跳过(字面量在比较中按上下文提升, 不构成符号性问题)。
func (sa *SemanticAnalyzer) checkSignCompare(left, right ast.Expression, leftType, rightType, op string, pos ast.Position) {
	if isUnsignedIntType(leftType) && isSignedIntType(rightType) &&
		!isIntegerLiteralExpr(right) && !isIntegerLiteralExpr(left) {
		sa.errorCollector.AddSemanticWarning(
			fmt.Sprintf("比较 '%s' 在无符号类型 '%s' 和有符号类型 '%s' 之间进行", op, leftType, rightType),
			pos.Line, pos.Column, "sign_compare",
			"有符号/无符号混比可能产生意外结果, 建议显式转换后比较",
		)
		return
	}
	if isUnsignedIntType(rightType) && isSignedIntType(leftType) &&
		!isIntegerLiteralExpr(left) && !isIntegerLiteralExpr(right) {
		sa.errorCollector.AddSemanticWarning(
			fmt.Sprintf("比较 '%s' 在有符号类型 '%s' 和无符号类型 '%s' 之间进行", op, leftType, rightType),
			pos.Line, pos.Column, "sign_compare",
			"有符号/无符号混比可能产生意外结果, 建议显式转换后比较",
		)
	}
}

// checkAlwaysTrueFalseCompare 检查恒真/恒假比较(clang -Wtype-limits 语义)。
// 无符号类型与 0 比较: >= 0 恒真、< 0 恒假。
func (sa *SemanticAnalyzer) checkAlwaysTrueFalseCompare(leftType, rightType, op string, pos ast.Position, rightIsZero, leftIsZero bool) {
	if isUnsignedIntType(leftType) && rightIsZero {
		if op == ">=" {
			sa.errorCollector.AddSemanticWarning(
				fmt.Sprintf("比较 '%s' 恒为真(无符号类型 '%s' 永远 >= 0)", op, leftType),
				pos.Line, pos.Column, "always_true_compare",
				"该比较结果恒为 true, 可以移除",
			)
		} else if op == "<" {
			sa.errorCollector.AddSemanticWarning(
				fmt.Sprintf("比较 '%s' 恒为假(无符号类型 '%s' 不可能 < 0)", op, leftType),
				pos.Line, pos.Column, "always_false_compare",
				"该比较结果恒为 false, 可以移除",
			)
		}
		return
	}
	if isUnsignedIntType(rightType) && leftIsZero {
		if op == "<=" {
			sa.errorCollector.AddSemanticWarning(
				fmt.Sprintf("比较 '%s' 恒为真(无符号类型 '%s' 永远 >= 0)", op, rightType),
				pos.Line, pos.Column, "always_true_compare",
				"该比较结果恒为 true, 可以移除",
			)
		} else if op == ">" {
			sa.errorCollector.AddSemanticWarning(
				fmt.Sprintf("比较 '%s' 恒为假(无符号类型 '%s' 不可能 < 0)", op, rightType),
				pos.Line, pos.Column, "always_false_compare",
				"该比较结果恒为 false, 可以移除",
			)
		}
	}
}

// classFieldAccessHint 在类方法/构造函数作用域内，若 name 是当前类的字段，
// 返回提示用户改用 self.name 的字符串；否则返回空串。
// libQualifiedHint 查询该裸名是否对应某个库函数；若是，返回其推荐的限定调用形式（如 std.io.println）
func (sa *SemanticAnalyzer) libQualifiedHint(name string) string {
	if sa.stdlibConfig == nil {
		return ""
	}
	if hint := sa.libQualifiedHintIn(name, "std."); hint != "" {
		return hint
	}
	if hint := sa.libQualifiedHintIn(name, "freestanding."); hint != "" {
		return hint
	}
	if hint := sa.libQualifiedHintIn(name, ""); hint != "" {
		return hint
	}
	for _, lib := range sa.stdlibConfig.ThirdParty {
		if _, ok := lib.Functions[name]; ok && lib.Name != "" {
			return fmt.Sprintf("%s.%s", lib.Name, name)
		}
	}
	return ""
}

func (sa *SemanticAnalyzer) libQualifiedHintIn(name, prefix string) string {
	for moduleKey, mod := range sa.stdlibConfig.Modules {
		if !strings.HasPrefix(moduleKey, prefix) {
			continue
		}
		if _, ok := mod.Functions[name]; ok {
			return fmt.Sprintf("%s.%s", moduleKey, name)
		}
	}
	return ""
}

func (sa *SemanticAnalyzer) classFieldAccessHint(name string) string {
	if sa.program == nil {
		return ""
	}
	scopeName := sa.symbolTable.GetScopeName()
	className := ""
	if strings.HasPrefix(scopeName, "method_") {
		rest := scopeName[len("method_"):]
		if idx := strings.LastIndex(rest, "_"); idx > 0 {
			className = rest[:idx]
		}
	} else if strings.HasPrefix(scopeName, "constructor_") {
		className = scopeName[len("constructor_"):]
	}
	if className == "" {
		return ""
	}
	classStmt := sa.findClassStmt(className)
	if classStmt == nil {
		return ""
	}
	for _, f := range classStmt.Fields {
		if f != nil && f.Name == name {
			return fmt.Sprintf("类 '%s' 的字段必须通过 self.%s 显式访问", className, name)
		}
	}
	return ""
}

// checkUnusedSymbols 检查当前函数/方法/构造函数作用域中未被引用的局部变量和参数。
// 产生 warning 级诊断；声明带 #[unused] 注解的符号豁免。
func (sa *SemanticAnalyzer) checkUnusedSymbols() {
	if sa.symbolTable == nil {
		return
	}
	for _, sym := range sa.symbolTable.Symbols() {
		// self 是隐式指针，不检查
		if sym.Name == "self" {
			continue
		}
		// 泛型类型参数/类型符号不检查
		if sym.Type == "type" {
			continue
		}
		// 类字段通过 self.field 访问，不在此检查（裸字段名引用会正常标记）
		if strings.HasPrefix(sym.Scope, "class_field:") {
			continue
		}
		// 全局/外部符号不在函数作用域检查范围内
		if sym.Scope == "global" || sym.Scope == "extern" || sym.Scope == "extern_func" {
			continue
		}
		if sym.Referenced || sym.Unused {
			continue
		}
		// 只写不读: 被赋值过但从未被读取 (clang -Wunused-but-set-variable)
		if sym.Written {
			sa.errorCollector.AddSemanticWarning(
				fmt.Sprintf("变量 '%s' 被赋值但从未被读取", sym.Name),
				sym.Line, sym.Column, "unused_but_set",
				"该变量的值从未被使用, 检查是否遗漏了读取, 或删除赋值",
			)
			continue
		}
		// 参数报"未使用的参数", 局部变量报"未使用的变量"
		msg := fmt.Sprintf("未使用的变量: '%s'", sym.Name)
		code := "unused_variable"
		if sym.Scope == "parameter" || sym.Scope == "lambda_param" {
			msg = fmt.Sprintf("未使用的参数: '%s'", sym.Name)
			code = "unused_parameter"
		}
		sa.errorCollector.AddSemanticWarning(
			msg,
			sym.Line, sym.Column, code,
			"如果该声明有意保留未使用，请添加 #[unused] 注解",
		)
	}
}

// analyzeBinaryExpression 分析二元表达式
func (sa *SemanticAnalyzer) analyzeBinaryExpression(expr *ast.BinaryExpression) {
	if expr == nil {
		return
	}
	if isAssignmentOperator(expr.Operator) {
		// 赋值左值: 标记写入但不标记读取(只写不读检测用)
		if id, ok := expr.Left.(*ast.Identifier); ok {
			// 值域追踪：任何赋值（含复合赋值 += 等）都使该名字的编译期
			// 区间失效（保守：即便右侧仍是字面量也不更新，宁可漏报不误报）。
			delete(sa.varIntervals, id.Name)
			if sym := sa.symbolTable.GetSymbol(id.Name); sym != nil {
				sym.Written = true
				// 自己赋给自己 (clang -Wself-assign)
				if rid, ok := expr.Right.(*ast.Identifier); ok && rid.Name == id.Name {
					sa.errorCollector.AddSemanticWarning(
						fmt.Sprintf("变量 '%s' 被赋值为自身, 该赋值语句没有效果", id.Name),
						expr.Pos.Line, expr.Pos.Column, "self_assign",
						"检查是否拼写错误, 或删除该赋值语句",
					)
				}
			} else {
				sa.analyzeIdentifier(id) // 未定义: 走完整报错路径
			}
		} else {
			sa.analyzeExpression(expr.Left)
		}
	} else {
		sa.analyzeExpression(expr.Left)
	}
	sa.analyzeExpression(expr.Right)
	// 赋值后空安全状态更新：如果左侧是可空变量，且右侧一定非空（字面量/非可空变量/已检查可空变量），
	// 则标记左侧为已检查。仅处理直接赋值 '='，复合赋值 (+=, -= 等) 后值可能仍为空。
	if expr.Operator == "=" {
		if leftId, ok := expr.Left.(*ast.Identifier); ok {
			if leftSym := sa.symbolTable.GetSymbol(leftId.Name); leftSym != nil && leftSym.Nullable {
				if sa.isNonNullExpression(expr.Right) {
					leftSym.NullChecked = true
				}
			}
		}
	}
	// 类型检查
	if expr.Left != nil && expr.Right != nil {
		leftType := sa.inferExpressionType(expr.Left)
		rightType := sa.inferExpressionType(expr.Right)
		// 指针→整数 round-trip 污点追踪（赋值：addr = as<i64>(p) / q = as<i32*>(addr)）
		if isAssignmentOperator(expr.Operator) {
			if leftId, ok := expr.Left.(*ast.Identifier); ok && leftType != "" {
				sa.trackPtrIntTaint(leftId.Name, leftType, expr.Right, expr.Pos.Line, expr.Pos.Column)
			}
		}
		// 赋值运算：套用类型显式转换边界
		if isAssignmentOperator(expr.Operator) && leftType != "" {
			sa.checkAdoptConversion(leftType, expr.Right, expr.Pos, "赋值")
		}
		// 动态对象字段写入（obj.field = v / obj["k"] = v）：字段是无类型的装箱槽，
		// 任何可装箱值都合法，不做静态类型兼容检查（与运行时 dynobj_set 语义一致）。
		isDynObjSlot := sa.isDynamicObjectSlot(expr.Left)
		// 前端严格化：赋值左右类型兼容（= 直接赋值；复合赋值 += 等仍要求同数值家族）
		if isAssignmentOperator(expr.Operator) && leftType != "" && rightType != "" && !isDynObjSlot {
			if !typesAssignable(sa.resolveTypeAlias(leftType), sa.resolveTypeAlias(rightType)) {
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("不能把 '%s' 类型的值赋给 '%s' 类型的变量", rightType, leftType),
					expr.Pos.Line, expr.Pos.Column,
					"assign_type_mismatch",
					castSuggestion(leftType),
				)
			}
		}
		// 套用类型守卫：非 #[transparent] 的套用类型禁止算术和比较
		if leftType != "" && leftType == rightType && sa.adoptTypes[leftType] && !sa.transparentAdopt[leftType] {
			switch expr.Operator {
			case "+", "-", "*", "/", "%":
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("套用类型 '%s' 未标记 #[transparent]，不可使用算术运算符 '%s'", leftType, expr.Operator),
					expr.Pos.Line,
					expr.Pos.Column,
					"adopt_not_transparent",
					"套用类型默认不透明；如需算术运算请添加 #[transparent] 属性，或先 unwrap 为底层类型",
				)
			case "==", "!=", "<", ">", "<=", ">=":
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("套用类型 '%s' 未标记 #[transparent]，不可使用比较运算符 '%s'", leftType, expr.Operator),
					expr.Pos.Line,
					expr.Pos.Column,
					"adopt_not_transparent",
					"套用类型默认不透明；如需比较请添加 #[transparent] 属性，或先 unwrap 为底层类型",
				)
			}
		}
		if leftType != "" && rightType != "" && leftType != rightType {
			switch expr.Operator {
			case "+":
				// 字符串拼接: "a" + x / x + "a" 放行(string_concat 系列)
				isStrConcat := isStringLikeType(leftType) || isStringLikeType(rightType)
				if !isNumericType(leftType) || !isNumericType(rightType) {
					if !isStrConcat {
						sa.errorCollector.AddSemanticError(
							fmt.Sprintf("运算符 '%s' 不能用于类型 '%s' 和 '%s'", expr.Operator, leftType, rightType),
							expr.Pos.Line,
							expr.Pos.Column,
							"type_mismatch",
							"确保运算符两侧的类型兼容",
						)
					}
				}
			case "-", "*", "/", "%":
				if !isNumericType(leftType) || !isNumericType(rightType) {
					sa.errorCollector.AddSemanticError(
						fmt.Sprintf("运算符 '%s' 不能用于类型 '%s' 和 '%s'", expr.Operator, leftType, rightType),
						expr.Pos.Line,
						expr.Pos.Column,
						"type_mismatch",
						"确保运算符两侧的类型兼容",
					)
				}
			case "==", "!=":
				isEquality := true
				isNullCompare := isEquality && (leftType == "null" || rightType == "null")
				isStrCompare := isEquality && isStringLikeType(leftType) && isStringLikeType(rightType)
				isPtrCompare := isEquality && isPointerType(leftType) && isPointerType(rightType)
				if !(isNumericType(leftType) && isNumericType(rightType)) && !isNullCompare && !isStrCompare && !isPtrCompare && !(sa.transparentAdopt[leftType] && sa.transparentAdopt[rightType]) {
					sa.errorCollector.AddSemanticError(
						fmt.Sprintf("比较运算符 '%s' 不能用于类型 '%s' 和 '%s'", expr.Operator, leftType, rightType),
						expr.Pos.Line,
						expr.Pos.Column,
						"type_mismatch",
						"比较运算符两侧的类型必须兼容",
					)
				}
			case "<", ">", "<=", ">=":
				// 关系比较只允许数值类型
				if !(isNumericType(leftType) && isNumericType(rightType)) {
					sa.errorCollector.AddSemanticError(
						fmt.Sprintf("关系运算符 '%s' 只能用于数值类型, 当前 '%s' 和 '%s'", expr.Operator, leftType, rightType),
						expr.Pos.Line,
						expr.Pos.Column,
						"type_mismatch",
						"关系比较仅支持数值; 字符串/指针请用 ==/!= 比较",
					)
				}
			}
		}
	}

	// 编译期除零检查 (clang -Wdivision-by-zero)
	if (expr.Operator == "/" || expr.Operator == "%") && isZeroLiteral(expr.Right) {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("除零错误: 运算符 '%s' 的除数不能为 0", expr.Operator),
			expr.Pos.Line, expr.Pos.Column, "division_by_zero",
			"除数不能为 0; 请检查运算逻辑",
		)
	}

	// 比较运算的符号性/恒真恒假警告 (clang -Wsign-compare / -Wtype-limits 语义)
	switch expr.Operator {
	case "==", "!=", "<", ">", "<=", ">=":
		leftType := sa.inferExpressionType(expr.Left)
		rightType := sa.inferExpressionType(expr.Right)
		if leftType != "" && rightType != "" {
			sa.checkSignCompare(expr.Left, expr.Right, leftType, rightType, expr.Operator, expr.Pos)
			sa.checkAlwaysTrueFalseCompare(leftType, rightType, expr.Operator, expr.Pos,
				isZeroLiteral(expr.Right), isZeroLiteral(expr.Left))
		}
		// 自比较 x == x 恒真 / x != x 恒假 (clang -Wtautological-compare, 报错)
		if isSameIdentifier(expr.Left, expr.Right) {
			if expr.Operator == "==" {
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("比较 '%s' 恒为真(同一变量 '%s' 与自身比较)", expr.Operator, sameIdentifierName(expr.Left)),
					expr.Pos.Line, expr.Pos.Column, "tautological_compare",
					"该比较结果恒为 true, 检查是否拼写错误",
				)
			} else {
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("比较 '%s' 恒为假(同一变量 '%s' 与自身比较)", expr.Operator, sameIdentifierName(expr.Left)),
					expr.Pos.Line, expr.Pos.Column, "tautological_compare",
					"该比较结果恒为 false, 检查是否拼写错误",
				)
			}
		}
		// 浮点 ==/!= 比较警告 (clang -Wfloat-equal): 两侧都是非字面量浮点表达式
		if (expr.Operator == "==" || expr.Operator == "!=") &&
			leftType != "" && rightType != "" &&
			isFloatType(leftType) && isFloatType(rightType) &&
			!isNumericLiteralExpr(expr.Left) && !isNumericLiteralExpr(expr.Right) {
			sa.errorCollector.AddSemanticWarning(
				fmt.Sprintf("浮点类型 '%s' 与 '%s' 使用 '%s' 比较, 浮点精度可能导致意外结果", leftType, rightType, expr.Operator),
				expr.Pos.Line, expr.Pos.Column, "float_compare",
				"建议改用容差比较: 计算差的绝对值并与小阈值比较",
			)
		}
	}
}

// analyzeUnaryExpression 分析一元表达式
func (sa *SemanticAnalyzer) analyzeUnaryExpression(expr *ast.UnaryExpression) {
	if expr == nil {
		return
	}
	// 值域追踪：&x 取地址后，x 可能经指针被改写，编译期区间不再可信，
	// 删除以保守（宁可漏报不误报）。
	if expr.Operator == "&" {
		if id, ok := expr.Right.(*ast.Identifier); ok {
			delete(sa.varIntervals, id.Name)
		}
	}
	sa.analyzeExpression(expr.Right)
}

// analyzeTypeCastExpression 分析类型转换表达式 as<T>(expr)
// 规则: 禁止布尔与其他类型互转 (bool 只能来自布尔字面量/变量/比较表达式)
func (sa *SemanticAnalyzer) analyzeTypeCastExpression(expr *ast.TypeCastExpression) {
	if expr == nil {
		return
	}
	sa.analyzeExpression(expr.Expression)
	targetType := expr.TargetType
	srcType := sa.inferExpressionType(expr.Expression)
	if srcType == "" {
		return
	}
	isTargetBool := targetType == "bool" || targetType == "boolean"
	isSrcBool := srcType == "bool"
	if isTargetBool != isSrcBool {
		// 布尔与非布尔互转一律禁止
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("禁止布尔与其他类型互相转换: as<%s>(%s 类型)", targetType, srcType),
			expr.Pos.Line, expr.Pos.Column, "bool_cast",
			"布尔值只能来自布尔字面量、布尔变量或比较表达式; 请使用 if (x != null)、if (x > 0) 等比较形式",
		)
	}
}

// analyzeCallExpression 分析函数调用表达式
/*
 * analyzeSpawnExpression 分析 spawn 表达式。
 *
 * 语义（设计说明书 §2.2）：spawn 的目标必须是 conc fn。
 * 普通 fn 被 spawn 是合法的 —— 编译器会把它包装成
 * "不可插桩任务"（进预算检测 + 阻塞车道遏制），但那是显式的 escape hatch，
 * 不能静默发生，否则用户会以为普通 fn 有了 IO 挂起能力。
 *
 * 因此规则是：
 *   - 目标是 conc fn        → 通过
 *   - 目标是普通 fn         → 报错并指出 #[hint(blocking)] 的写法
 *   - 目标是未知符号/变量   → 报错（拼写错误或顺序问题）
 */
func (sa *SemanticAnalyzer) analyzeSpawnExpression(expr *ast.SpawnExpression) {
	if expr == nil {
		return
	}

	// 先分析实参：即使目标非法，实参里的错误也该报出来
	for _, arg := range expr.Args {
		sa.analyzeExpression(arg)
	}

	ident, ok := expr.Function.(*ast.Identifier)
	if !ok {
		sa.errorCollector.AddSemanticError(
			"spawn 的目标必须是函数名",
			expr.Pos.Line, expr.Pos.Column,
			"invalid_spawn_target",
			"写成 spawn my_func(args)；不支持 spawn (expr)(args)",
		)
		return
	}

	target := sa.findFunctionDeclaration(ident.Name)
	if target == nil {
		// 可能是变量持有函数指针 —— 那也不能 spawn
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("spawn 目标 '%s' 不是已声明的函数", ident.Name),
			expr.Pos.Line, expr.Pos.Column,
			"spawn_target_not_found",
			"确认函数已声明；函数指针请先包一层 conc fn",
		)
		return
	}

	if !target.IsConcurrent {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("不能 spawn 普通 fn '%s'", ident.Name),
			expr.Pos.Line, expr.Pos.Column,
			"spawn_requires_conc_fn",
			"改成 conc fn，或直接调用（顺序执行等价）",
		)
		return
	}

	// spawn 引用即使用：登记进 usedFunctions，避免 conc fn 只在 spawn
	// 里被引用却误报 unused_function。
	if sa.usedFunctions != nil {
		sa.usedFunctions[ident.Name] = true
	}
}

func (sa *SemanticAnalyzer) analyzeCallExpression(expr *ast.CallExpression) {
	if expr == nil {
		return
	}

	// ===== 链式/平铺标准库调用统一解析 =====
	// 支持 std.<mod>.<seg1>().<seg2>()... 链式与 std.<mod>.<fn>() 平铺两种形式。
	// 解析命中后在此完成 import 检查与实参分析并提前返回，避免内层
	// std.<mod>.<seg1>() 被当作独立调用重复分析而产生误报。
	if modKey, segs, isChain := astutil.ExtractStdlibChain(expr.Function); isChain && sa.stdlibConfig != nil {
		if fn, _, resolved := sa.stdlibConfig.ResolveChainedFunction(modKey, segs); resolved {
			// 报错位置用成员名 token 的位置（CallExpression.Pos 未设置，是零值）
			pos := expr.Pos
			if ma, isMA := expr.Function.(*ast.MemberAccessExpression); isMA {
				pos = ma.Pos
			}

			// 导入检查（支持 "std.string" 与 "string" 两种导入形式）
			moduleName := modKey
			if strings.HasPrefix(modKey, "std.") {
				moduleName = strings.TrimPrefix(modKey, "std.")
			} else if strings.HasPrefix(modKey, "freestanding.") {
				moduleName = strings.TrimPrefix(modKey, "freestanding.")
			}
			if !sa.importedModules[moduleName] && !sa.importedModules[modKey] {
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("模块 '%s' 未导入，请添加 'import %s;' 语句", modKey, modKey),
					pos.Line, pos.Column,
					"missing_import",
					fmt.Sprintf("在文件顶部添加: import %s;", modKey),
				)
			}

			// 分析实参（链式中间段的参数在生成阶段被忽略，只分析最终调用的实参）
			for _, arg := range expr.Args {
				sa.analyzeExpression(arg)
			}

			// 参数个数检查（与 stdlib 签名对齐；varargs 函数只检查下限）
			expected := len(fn.Args)
			// std.testing 断言函数（test_assert_*）：签名末尾的 (file, line)
			// 由 codegen 以 __FILE__/__LINE__ 自动填充，调用方无需显式传入。
			if modKey == "std.testing" && len(segs) > 0 && strings.HasPrefix(segs[len(segs)-1], "test_assert_") {
				expected -= 2
			}
			if fn.VarArgs {
				if len(expr.Args) < expected {
					sa.errorCollector.AddSemanticError(
						fmt.Sprintf("函数调用参数不足: 期望至少 %d 个, 实际 %d 个", expected, len(expr.Args)),
						pos.Line, pos.Column,
						"wrong_arg_count",
						"补充缺失的参数",
					)
				}
			} else {
				if len(expr.Args) != expected {
					sa.errorCollector.AddSemanticError(
						fmt.Sprintf("函数调用参数数量不匹配: 期望 %d 个, 实际 %d 个", expected, len(expr.Args)),
						pos.Line, pos.Column,
						"wrong_arg_count",
						"检查参数数量",
					)
				}
			}
			return
		} else {
			// std.<mod>.<fn> 形式，但解析不到这个函数。必须在语义阶段报错。
			//
			// 此前这里没有任何 else：解析失败就当普通调用继续往下走，codegen 照
			// 原样生成 C 调用，问题一路漏到 clang 才炸：
			//     error: call to undeclared function 'sha1_hex'
			// 用户看到的是 C 编译错误，完全无法判断是 Kaula 侧的模块名/函数名写
			// 错了，还是这个函数其实属于另一个模块。例如 sha1_hex 只登记在
			// std.hash，写成 std.crypto.sha1_hex 就会撞上这条路径。
			sa.reportUnresolvedStdlibCall(expr, modKey, segs)
			for _, arg := range expr.Args {
				sa.analyzeExpression(arg)
			}
			return
		}
	}

	// adopt() / unwrap() / range() 内置运算符：编译期处理，不做函数符号检查
	if ident, ok := expr.Function.(*ast.Identifier); ok {
		if ident.Name == "adopt" || ident.Name == "unwrap" || ident.Name == "range" {
			for _, arg := range expr.Args {
				sa.analyzeExpression(arg)
			}
			// unwrap(x)：x 必须是套用类型
			if ident.Name == "unwrap" && len(expr.Args) > 0 {
				if argIdent, ok := expr.Args[0].(*ast.Identifier); ok {
					if sym := sa.symbolTable.GetSymbol(argIdent.Name); sym != nil && !sa.adoptTypes[sym.Type] {
						// 非套用类型调用 unwrap 只警告，不报错（可能是链式调用的中间结果）
					}
				}
			}
			return
		}
	}

	// 记录被调用的顶层函数(unused-function 检查用)
	if ident, ok := expr.Function.(*ast.Identifier); ok && sa.usedFunctions != nil {
		sa.usedFunctions[ident.Name] = true
	}

	// 检查是否是标准库函数调用，验证是否已导入对应模块
	if memberAccess, ok := expr.Function.(*ast.MemberAccessExpression); ok {
		// 报错位置用成员名 token 的位置(CallExpression.Pos 未设置, 是零值)
		sa.checkStdlibImport(memberAccess, memberAccess.Pos)
		sa.checkLocalModuleCall(memberAccess, memberAccess.Pos)
		// 空指针安全: 可空对象未判空直接调用方法
		sa.checkNullableDereference(memberAccess.Object, memberAccess.Pos.Line, memberAccess.Pos.Column)
	}

	// 跨文件 class 构造调用(Matrix(4,4)): 类型名在 localModuleTypes(class) 中,
	// 不是函数符号, 跳过 analyzeExpression 避免 undefined_variable
	isCrossFileCtor := false
	if ident, ok := expr.Function.(*ast.Identifier); ok && sa.localModuleTypes != nil && sa.localModuleTypes[ident.Name] {
		isCrossFileCtor = true
	}
	if !isCrossFileCtor {
		// F1 修复：函数调用上下文中，未定义的函数名报"未定义的函数"而非"未定义的变量"
		if ident, ok := expr.Function.(*ast.Identifier); ok {
			sym := sa.symbolTable.GetSymbol(ident.Name)
			// range 是 for-in 循环的内建迭代器构造（同 analyzeIdentifier 的放行逻辑），
			// 不作为普通函数名检查
			isKnown := ident.Name == "range" || sym != nil ||
				(sa.localImportFuncs != nil && sa.localImportFuncs[ident.Name]) ||
				(sa.localModuleFuncs != nil && sa.localModuleFuncs[ident.Name]) ||
				(sa.localPubVars != nil && sa.localPubVars[ident.Name])
			if !isKnown {
				// 库函数必须使用限定名调用（如 std.io.println）；裸名调用
				// 报 undefined_function 并附限定名建议，引导用户改写法。
				suggestion := "请检查函数名拼写，或确认函数已声明/导入"
				if hint := sa.libQualifiedHint(ident.Name); hint != "" {
					suggestion = fmt.Sprintf("%s 是库函数，必须使用限定形式调用, 例如: %s(...)", ident.Name, hint)
				}
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("未定义的函数: '%s'", ident.Name),
					ident.Pos.Line, ident.Pos.Column,
					"undefined_function",
					suggestion,
				)
				// 仍然分析参数，但不再分析函数名（避免重复报错）
				for _, arg := range expr.Args {
					sa.analyzeExpression(arg)
				}
				return
			}
			// 前端严格化：调用一个非函数类型的标识符（i32 n = 42; n(1,2)）
			// 豁免：sym.Type 是 class/struct/enum/interface 时，这是构造器调用
			// （如 Counter("tick")），不是把变量当函数调。
			// 豁免：extern fn 声明注册符号时 Type 记的是返回类型（供赋值/表达式
			// 推导使用），Scope 为 "extern_func"。它本身是函数；若只看 Type，
			// 所有 extern 函数调用都会被误判为 calling_non_callable。
			if ident.Name != "range" && sym != nil && sym.Type != "" &&
				sym.Scope != "extern_func" {
				isCtor := sym.Type == "class" || sym.Type == "struct" ||
					sym.Type == "enum" || sym.Type == "interface" ||
					strings.HasPrefix(sym.Type, "enum_variant:")
				symType := sa.resolveTypeAlias(sym.Type)
				if !isCtor &&
					symType != "function" &&
					!strings.HasPrefix(symType, "function") &&
					!strings.HasPrefix(symType, "closure") &&
					!strings.HasPrefix(symType, "fn ") {
					sa.errorCollector.AddSemanticError(
						fmt.Sprintf("'%s' 的类型是 '%s'，不是函数，不能调用", ident.Name, sym.Type),
						ident.Pos.Line, ident.Pos.Column,
						"calling_non_callable",
						"确认是否拼写错误，或确认该标识符确实是函数/函数指针",
					)
				}
			}
		}
		sa.analyzeExpression(expr.Function)
	}

	// 前端严格化：本地函数/类方法调用的参数数量与类型校验。
	// 历史问题：sema 对 stdlib 调用做了 arity 校验，但对本地用户函数完全没做，
	// 错误一路漏到 clang（too few arguments / incompatible type for argument）。
	localParamTypes, _, localDispName, localOK := sa.localFuncSignatureForCall(expr)
	if localOK {
		arityPos := expr.Pos
		if ma, isMA := expr.Function.(*ast.MemberAccessExpression); isMA {
			arityPos = ma.Pos
		} else if ident, isId := expr.Function.(*ast.Identifier); isId {
			arityPos = ident.Pos
		}
		expectedN := len(localParamTypes)
		if len(expr.Args) != expectedN {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("函数 '%s' 接受 %d 个参数，实际传了 %d 个", localDispName, expectedN, len(expr.Args)),
				arityPos.Line, arityPos.Column,
				"wrong_arg_count_local",
				fmt.Sprintf("形参签名: %s", strings.Join(localParamTypes, ", ")),
			)
		}
	}

	for i, arg := range expr.Args {
		sa.analyzeExpression(arg)
		// 套用类型显式转换边界：实参类型必须与形参匹配，跨边界需 adopt/unwrap
		if pt := sa.paramTypeAt(expr, i); pt != "" {
			sa.checkAdoptConversion(pt, arg, arg.GetPosition(), "函数实参传递")
		}
		// 前端严格化：实参类型 vs 形参类型
		if localOK && i < len(localParamTypes) {
			expectedT := localParamTypes[i]
			actualT := sa.inferExpressionType(arg)
			// 实参已是 adopt/unwrap 内建调用时，类型由 checkAdoptConversion 接管
			_, isAdoptBuiltin := isAdoptBuiltinCall(arg)
			if !isAdoptBuiltin && actualT != "" && !sa.typesCompatible(expectedT, actualT) {
				sa.errorCollector.AddSemanticError(
					fmt.Sprintf("函数 '%s' 的第 %d 个参数期望 '%s'，实际传入 '%s'", localDispName, i+1, expectedT, actualT),
					arg.GetPosition().Line, arg.GetPosition().Column,
					"arg_type_mismatch",
					castSuggestion(expectedT),
				)
			}
		}
		// 空指针安全: 可空实参未判空即传给非可空形参
		if id, ok := arg.(*ast.Identifier); ok {
			if sym := sa.symbolTable.GetSymbol(id.Name); sym != nil && sym.Nullable && !sym.NullChecked {
				if pt := sa.paramTypeAt(expr, i); pt != "" && !isNullableTypeName(pt) {
					sa.errorCollector.AddSemanticError(
						fmt.Sprintf("可空变量 '%s' 未判空即作为实参传递, 但形参类型 '%s' 不接受 null", id.Name, pt),
						id.Pos.Line, id.Pos.Column, "nullable_passed",
						"先判空再传递: if "+id.Name+" != null { ... }",
					)
				}
			}
		}
	}
}

// reportUnresolvedStdlibCall 报告「std.<mod>.<fn> 解析不到」的情况。
//
// 分三种：
//  1. 模块本身不存在          -> unknown_stdlib_module
//  2. 模块存在但没这个函数     -> unknown_stdlib_function，并列出同模块里名字
//     相近的候选，以及真正拥有该函数的模块（跨模块写错是最常见的原因）
//  3. 候选都找不到            -> 只说明该模块没有这个函数
func (sa *SemanticAnalyzer) reportUnresolvedStdlibCall(expr *ast.CallExpression, modKey string, segs []string) {
	pos := expr.Pos
	if ma, isMA := expr.Function.(*ast.MemberAccessExpression); isMA {
		pos = ma.Pos
	}
	called := strings.Join(segs, ".")

	mod, modExists := sa.stdlibConfig.Modules[modKey]
	if !modExists {
		// 最接近的模块名
		var names []string
		for k := range sa.stdlibConfig.Modules {
			names = append(names, k)
		}
		sug := closestNames(modKey, names, 3)
		msg := fmt.Sprintf("模块 '%s' 不存在（未在 stdlib.json 中登记）", modKey)
		if len(sug) > 0 {
			msg += "；是否想用: " + strings.Join(sug, ", ")
		}
		sa.errorCollector.AddSemanticError(msg, pos.Line, pos.Column,
			"unknown_stdlib_module",
			"检查模块名拼写，或确认该模块已在 stdlib.json 中登记")
		return
	}

	// 同模块内名字相近的候选
	var modFns []string
	for name := range mod.Functions {
		modFns = append(modFns, name)
	}
	sug := closestNames(called, modFns, 3)

	// 真正拥有这个函数的其它模块
	var owners []string
	for other, om := range sa.stdlibConfig.Modules {
		if other == modKey {
			continue
		}
		if _, ok := om.Functions[called]; ok {
			owners = append(owners, other)
		}
	}

	msg := fmt.Sprintf("模块 '%s' 中没有函数 '%s'", modKey, called)
	var hints []string
	if len(sug) > 0 {
		hints = append(hints, "是否想用: "+strings.Join(sug, ", "))
	}
	if len(owners) > 0 {
		sort.Strings(owners)
		hints = append(hints, "该函数登记在: "+strings.Join(owners, ", "))
	}
	if len(hints) > 0 {
		msg += "；" + strings.Join(hints, "；")
	}
	sa.errorCollector.AddSemanticError(msg, pos.Line, pos.Column,
		"unknown_stdlib_function",
		"确认函数名与所属模块；stdlib.json 里每个模块的可用函数见其 \"functions\" 段")
}

// closestNames 从 candidates 里挑出与 name 最相近的 n 个（编辑距离 + 公共前缀启发式）
func closestNames(name string, candidates []string, n int) []string {
	if len(candidates) == 0 {
		return nil
	}
	type scored struct {
		name string
		sim  float64
	}
	var list []scored
	for _, c := range candidates {
		list = append(list, scored{c, nameSimilarity(name, c)})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].sim != list[j].sim {
			return list[i].sim > list[j].sim
		}
		return list[i].name < list[j].name
	})
	var out []string
	for i := 0; i < len(list) && i < n; i++ {
		if list[i].sim < 0.6 {
			break
		}
		out = append(out, list[i].name)
	}
	return out
}

// nameSimilarity 0..1 的名字相似度：1 - 归一化编辑距离，再叠加公共前缀奖励
func nameSimilarity(a, b string) float64 {
	if a == b {
		return 1
	}
	la, lb := len(a), len(b)
	if la == 0 || lb == 0 {
		return 0
	}
	// Levenshtein（滚动数组）
	prev := make([]int, lb+1)
	cur := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		cur[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			m := prev[j] + 1
			if cur[j-1]+1 < m {
				m = cur[j-1] + 1
			}
			if prev[j-1]+cost < m {
				m = prev[j-1] + cost
			}
			cur[j] = m
		}
		prev, cur = cur, prev
	}
	dist := float64(prev[lb])
	maxLen := float64(la)
	if float64(lb) > maxLen {
		maxLen = float64(lb)
	}
	sim := 1 - dist/maxLen
	// 公共前缀加分（sha1_hex vs sha1_string 这类前缀相同但差异较大的情况）
	p := 0
	for p < la && p < lb && a[p] == b[p] {
		p++
	}
	sim += 0.15 * float64(p) / maxLen
	if sim > 1 {
		sim = 1
	}
	return sim
}

// checkLocalModuleCall 检查本地 import 模块的限定调用 lib.fn:
//
//	pub 函数放行; 模块内存在但非 pub 报 not_exported; 不存在报 undefined + 相似函数建议
func (sa *SemanticAnalyzer) checkLocalModuleCall(memberAccess *ast.MemberAccessExpression, pos ast.Position) {
	if sa.localModuleFuncsByModule == nil {
		return
	}
	ident, ok := memberAccess.Object.(*ast.Identifier)
	if !ok {
		return
	}
	modFuncs, ok := sa.localModuleFuncsByModule[ident.Name]
	if !ok {
		return // 不是本地 import 模块(普通对象/类实例等), 保持现有行为
	}
	fnName := memberAccess.Member
	// pub 函数: 放行
	if sa.localImportFuncs[fnName] {
		return
	}
	if _, exists := modFuncs[fnName]; exists {
		// 模块内存在但非 pub
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("函数 '%s' 存在于被导入的模块, 但未通过 pub 导出", fnName),
			pos.Line, pos.Column,
			"not_exported",
			fmt.Sprintf("发现以下同名函数, 但未使用pub修饰: %s; 添加 pub 修饰符: pub fn %s(...)", fnName, fnName),
		)
		return
	}
	// 模块内不存在: undefined + 在全部 import 函数中搜索相似名
	similar := sa.suggestSimilarLocalFunctions(fnName)
	suggestion := "请确保函数名正确"
	if len(similar) > 0 {
		suggestion = "发现以下相似函数: " + strings.Join(similar, "、")
	}
	sa.errorCollector.AddSemanticError(
		fmt.Sprintf("函数 '%s' 不存在于模块 '%s' 中", fnName, ident.Name),
		pos.Line, pos.Column,
		"undefined_variable",
		suggestion,
	)
}

// checkStdlibImport 检查标准库模块是否已导入
func (sa *SemanticAnalyzer) checkStdlibImport(memberAccess *ast.MemberAccessExpression, pos ast.Position) {
	// 解析模块路径：std.module.function / freestanding.module.function -> module
	var moduleName string
	isFreeModuleCall := false

	// 检查是否是 std.module.function / freestanding.module.function 形式
	if nestedMember, ok := memberAccess.Object.(*ast.MemberAccessExpression); ok {
		if innerIdent, ok := nestedMember.Object.(*ast.Identifier); ok {
			if innerIdent.Name == "std" {
				moduleName = nestedMember.Member
			} else if innerIdent.Name == "freestanding" {
				moduleName = nestedMember.Member
				isFreeModuleCall = true
			}
		}
	}

	// 如果没有找到模块名，不是标准库调用
	if moduleName == "" {
		return
	}

	// 检查模块是否已导入（使用 importedModules 而不是符号表）
	namespace := "std."
	if isFreeModuleCall {
		namespace = "freestanding."
	}
	stdlibKey := namespace + moduleName
	if !sa.importedModules[moduleName] && !sa.importedModules[stdlibKey] {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("%s模块 '%s' 未导入，请添加 'import %s%s;' 语句", namespace, moduleName, namespace, moduleName),
			pos.Line,
			pos.Column,
			"missing_import",
			fmt.Sprintf("在文件顶部添加: import %s%s;", namespace, moduleName),
		)
	}
}

// resolveEnumTarget 从 match 目标的类型字符串解析出枚举声明。
//
// 目标类型可能是泛型实例化形式（如 `Option<i32>`），而 FindEnum 只认声明时用的
// 基名（`Option`）。一并回填 `<...>` 里的类型实参，供调用点把变体字段类型里的
// 类型参数（`T`）替换成具体类型——否则绑定变量落到 `T` 这种既非数值也非指针的
// 类型上，后续任何算术都会报 type_mismatch。
func (sa *SemanticAnalyzer) resolveEnumTarget(typeName string) (*ast.EnumStatement, []string) {
	if sa.program == nil || typeName == "" {
		return nil, nil
	}
	if t := strings.TrimPrefix(typeName, "enum "); t != typeName {
		typeName = t
	}
	base := typeName
	var args []string
	if idx := strings.Index(typeName, "<"); idx > 0 && strings.HasSuffix(typeName, ">") {
		base = strings.TrimSpace(typeName[:idx])
		for _, p := range splitTopLevelCommasSem(typeName[idx+1 : len(typeName)-1]) {
			if p = strings.TrimSpace(p); p != "" {
				args = append(args, p)
			}
		}
	}
	return sa.program.FindEnum(base), args
}

// analyzeMatchExpression 分析 match 表达式, 并做枚举穷尽检查(类似 C switch 语义)。
// 目标为枚举且无通配符/变量绑定臂时, 检查所有变体是否被覆盖。
func (sa *SemanticAnalyzer) analyzeMatchExpression(expr *ast.MatchExpression) {
	if expr == nil {
		return
	}
	if expr.Target != nil {
		sa.analyzeExpression(expr.Target)
	}
	_ = sa.inferExpressionType(expr.Target)
	for _, arm := range expr.Arms {
		if arm == nil || arm.Pattern == nil {
			continue
		}
		// 注册模式绑定变量到当前作用域
		if arm.Pattern != nil && len(arm.Pattern.Bindings) > 0 {
			// 尝试推断绑定变量的类型（从枚举变体字段类型）
			// targetType 可能是泛型实例化形式（如 `Option<i32>`），而 FindEnum
			// 只认声明时用的基名（`Option`）。先拆出基名与类型实参。
			targetType := ""
			if expr.Target != nil {
				targetType = sa.inferExpressionType(expr.Target)
			}
			enumStmt, enumTypeArgs := sa.resolveEnumTarget(targetType)
			variantName := arm.Pattern.VariantName
			if idx := strings.LastIndex(variantName, "."); idx >= 0 {
				variantName = variantName[idx+1:]
			}
			for i, binding := range arm.Pattern.Bindings {
				if binding == "_" {
					continue
				}
				bindType := "auto"
				if enumStmt != nil {
					for _, v := range enumStmt.Variants {
						if v != nil && v.Name == variantName && i < len(v.FieldTypes) {
							bindType = v.FieldTypes[i]
							break
						}
					}
				}
				// 泛型枚举的变体字段类型写的是类型参数名（如 `T`）。拿 <..> 里的
				// 实参做一次替换，绑定变量才是具体类型——否则 `T` 落到一个既非数值
				// 也非指针的类型上，后面任何算术都会报 type_mismatch。
				if enumStmt != nil && len(enumTypeArgs) > 0 {
					for pi, tp := range enumStmt.TypeParams {
						if tp != nil && pi < len(enumTypeArgs) && bindType == tp.Name {
							bindType = strings.TrimSpace(enumTypeArgs[pi])
							break
						}
					}
				}
				sa.symbolTable.AddSymbol(binding, bindType, false, "local", arm.Pos.Line, arm.Pos.Column)
			}
		}
		sa.matchValueDepth++
		for _, bodyStmt := range arm.Body {
			sa.analyzeStatement(bodyStmt)
		}
		sa.matchValueDepth--
	}
	// 枚举穷尽检查 (clang -Wswitch 语义)
	if expr.Target == nil || sa.program == nil {
		return
	}
	// 通配符/变量绑定臂 = 有 default
	hasDefault := false
	covered := make(map[string]bool)
	for _, arm := range expr.Arms {
		if arm == nil || arm.Pattern == nil {
			continue
		}
		switch arm.Pattern.Kind {
		case ast.PatternWildcard, ast.PatternVariable, ast.PatternBoolean:
			hasDefault = true
		case ast.PatternVariant:
			if arm.Pattern.VariantName != "" {
				covered[arm.Pattern.VariantName] = true
			}
		}
	}
	targetType := sa.inferExpressionType(expr.Target)
	enumStmt, _ := sa.resolveEnumTarget(targetType)
	if enumStmt == nil || len(enumStmt.Variants) == 0 {
		// 非枚举目标: 缺少 _ 通配符分支警告 (clang -Wswitch-default 语义)
		if !hasDefault {
			sa.errorCollector.AddSemanticWarning(
				"match 缺少 _ 通配符分支",
				expr.Pos.Line, expr.Pos.Column, "match_no_default",
				"未匹配到任何分支时不会执行任何操作; 建议添加 _ => 分支兜底",
			)
		}
		return
	}
	if hasDefault {
		return
	}
	var missing []string
	for _, v := range enumStmt.Variants {
		if v != nil && !covered[v.Name] {
			missing = append(missing, v.Name)
		}
	}
	if len(missing) > 0 {
		sa.errorCollector.AddSemanticWarning(
			fmt.Sprintf("match 未覆盖枚举 '%s' 的全部变体, 缺少: %s", enumStmt.Name, strings.Join(missing, ", ")),
			expr.Pos.Line, expr.Pos.Column, "non_exhaustive_match",
			"建议添加缺少的变体分支, 或使用 _ 通配符分支",
		)
	}
}

// analyzeIndexExpression 分析索引表达式
func (sa *SemanticAnalyzer) analyzeIndexExpression(expr *ast.IndexExpression) {
	if expr == nil {
		return
	}
	sa.checkNullableDereference(expr.Object, expr.Pos.Line, expr.Pos.Column)
	sa.analyzeExpression(expr.Object)
	sa.analyzeExpression(expr.Index)

	// 编译期常量索引越界检查
	if lit, ok := expr.Index.(*ast.IntegerLiteral); ok {
		objType := sa.inferExpressionType(expr.Object)
		idx := lit.Value
		// 固定大小数组 [N]T：检查索引是否 >= N
		if len(objType) > 0 && objType[0] == '[' {
			closeBracket := strings.Index(objType, "]")
			if closeBracket > 0 {
				sizeStr := objType[1:closeBracket]
				if arraySize, err := strconv.ParseUint(sizeStr, 10, 64); err == nil {
					if uint64(idx) >= arraySize {
						sa.error(fmt.Sprintf("index %d out of bounds for array of size %d", idx, arraySize), expr.Pos.Line, expr.Pos.Column)
					}
				}
			}
		}
	}

	// 有界指针（Extent-Tracked Raw Pointers）：常量分配 × 常量索引的
	// 编译期边界验证（--release 也生效，见 pointer_extent.go）。
	sa.checkPointerIndexBounds(expr)
}

// analyzeMemberExpression 分析成员访问表达式
func (sa *SemanticAnalyzer) analyzeMemberExpression(expr *ast.MemberExpression) {
	if expr == nil {
		return
	}
	// 空指针安全：对 Nullable 类型解引用时发出警告
	sa.checkNullableDereference(expr.Object, expr.Pos.Line, expr.Pos.Column)
	sa.analyzeExpression(expr.Object)
	sa.checkFieldExists(expr.Object, expr.Member, expr.Pos)
}

// checkFieldExists 校验 obj.member 中 member 是否是 obj 类型上存在的字段/方法。
// 仅对本文件 struct / class 做校验；无法确定 obj 类型时放行（保守不报错）。
func (sa *SemanticAnalyzer) checkFieldExists(obj ast.Expression, member string, pos ast.Position) {
	if obj == nil || member == "" {
		return
	}
	// std.<mod>.<fn> 链 / 跨文件 import 模块：已有独立分支处理，放行
	if ma, ok := obj.(*ast.MemberAccessExpression); ok {
		// 嵌套 obj.a.b：只对最后一段查本地 struct/class；中间段交给 stdlib/import 分支
		_ = ma
		return
	}
	ident, ok := obj.(*ast.Identifier)
	if !ok {
		return
	}
	sym := sa.symbolTable.GetSymbol(ident.Name)
	if sym == nil {
		return
	}
	typeName := strings.TrimSuffix(sym.Type, "*")
	// struct
	if sd, ok := sa.structDecls[typeName]; ok {
		for _, f := range sd.Fields {
			if f != nil && f.Name == member {
				return
			}
		}
		// 没找到：报 no_such_field，并给相似字段提示
		suggestion := ""
		for _, f := range sd.Fields {
			if f == nil {
				continue
			}
			if levenshteinClose(member, f.Name) {
				suggestion = fmt.Sprintf("是否想写 '%s'？", f.Name)
				break
			}
		}
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("类型 '%s' 上没有字段 '%s'", typeName, member),
			pos.Line, pos.Column,
			"no_such_field",
			suggestion,
		)
		return
	}
	// class（字段 + 方法都算合法成员）
	if cd, ok := sa.classDecls[typeName]; ok {
		for _, f := range cd.Fields {
			if f != nil && f.Name == member {
				return
			}
		}
		for _, m := range cd.Methods {
			if m.Name == member {
				return
			}
		}
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("类型 '%s' 上没有成员 '%s'", typeName, member),
			pos.Line, pos.Column,
			"no_such_field",
			"",
		)
	}
}

// levenshteinClose 粗略判断两个名字是否"接近"（编辑距离 ≤ 2 或互为前缀/后缀）。
func levenshteinClose(a, b string) bool {
	if a == b {
		return true
	}
	la, lb := len(a), len(b)
	if abs(la-lb) > 2 {
		return false
	}
	// 简单 DP
	dp := make([][]int, la+1)
	for i := range dp {
		dp[i] = make([]int, lb+1)
		dp[i][0] = i
	}
	for j := range dp[0] {
		dp[0][j] = j
	}
	for i := 1; i <= la; i++ {
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			dp[i][j] = min3(
				dp[i-1][j]+1,
				dp[i][j-1]+1,
				dp[i-1][j-1]+cost,
			)
		}
	}
	return dp[la][lb] <= 2
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func min3(a, b, c int) int {
	m := a
	if b < m {
		m = b
	}
	if c < m {
		m = c
	}
	return m
}

// checkNullableDereference 检查是否对 Nullable 类型的值进行了解引用
// 如果 expr 是一个 Nullable 类型的标识符，且未在 if 条件中做过 null 检查，发出警告
func (sa *SemanticAnalyzer) checkNullableDereference(expr ast.Expression, line, column int) {
	if expr == nil {
		return
	}
	ident, ok := expr.(*ast.Identifier)
	if !ok {
		return
	}
	symbol := sa.symbolTable.GetSymbol(ident.Name)
	if symbol == nil {
		return
	}
	if symbol.Nullable && !symbol.NullChecked {
		sa.error(fmt.Sprintf("nullable variable '%s' may be null, add null check before access (e.g., if %s != null { ... })", ident.Name, ident.Name), line, column)
	}
}

// endsWithReturn 判断语句块是否以 return 结束（所有路径都返回）。
// 用于提前返回优化：if then 分支以 return 结束时，if 后的代码一定在 else 路径上。
// 支持：直接 return、if-else 两个分支都 return、嵌套 if-else。
func endsWithReturn(stmts []ast.Statement) bool {
	if len(stmts) == 0 {
		return false
	}
	last := stmts[len(stmts)-1]
	switch s := last.(type) {
	case *ast.ReturnStatement:
		return true
	case *ast.IfStatement:
		// if 语句：then 分支以 return 结束，且有 else 分支且 else 也以 return 结束
		thenReturns := endsWithReturn(s.Body)
		if !thenReturns {
			return false
		}
		if len(s.Else) == 0 {
			return false // 无 else，可能 fall through
		}
		// else 分支可能是多条语句或嵌套 if
		elseReturns := endsWithReturn(s.Else)
		return elseReturns
	}
	return false
}

// blockDefinitelyReturns 判断语句列表是否保证所有执行路径都以 return 结束。
// 与 endsWithReturn 的区别：不要求 return 是最后一条语句——return 之后再
// 有不可达语句时依然成立（不可达由 unreachable_code 警告单独报告）。
// 保守策略：只识别能确定返回的形态，识别不了的按"可能不返回"处理（宁可
// 多报 missing_return，也不放过未定义返回值）：
//   - 语句列表中出现任意顶层 return；
//   - if/else 两个分支各自保证返回；
//   - while true 且循环体内无 break（永不退出）。
//   - 调用 #[noreturn] 函数后视为路径终结。
func (sa *SemanticAnalyzer) blockDefinitelyReturns(stmts []ast.Statement) bool {
	for _, s := range stmts {
		switch st := s.(type) {
		case *ast.ReturnStatement:
			return true
		case *ast.IfStatement:
			if len(st.Else) > 0 &&
				sa.blockDefinitelyReturns(st.Body) &&
				sa.blockDefinitelyReturns(st.Else) {
				return true
			}
		case *ast.WhileStatement:
			if isTrueCondition(st.Condition) && !blockContainsBreak(st.Body) {
				return true
			}
		case *ast.ExpressionStatement:
			if sa.isNoReturnCall(st.Expression) {
				return true
			}
			// match 语句：所有分支体都保证返回，且存在 _ 通配分支兜底
			// （无 _ 时可能存在未覆盖的值落空，保守按"可能不返回"处理）
			if me, ok := st.Expression.(*ast.MatchExpression); ok {
				if sa.matchAllArmsReturn(me) {
					return true
				}
			}
		case *ast.BlockStatement:
			// 裸 { } 块：递归扫描内部语句
			if sa.blockDefinitelyReturns(st.Statements) {
				return true
			}
		}
	}
	return false
}

// matchAllArmsReturn 判断 match 的每个分支体是否都保证返回，且带 _ 通配分支。
func (sa *SemanticAnalyzer) matchAllArmsReturn(me *ast.MatchExpression) bool {
	if me == nil || len(me.Arms) == 0 {
		return false
	}
	hasWildcard := false
	for _, arm := range me.Arms {
		if arm == nil {
			return false
		}
		if arm.Pattern != nil && arm.Pattern.Kind == ast.PatternWildcard {
			hasWildcard = true
		}
		if !sa.blockDefinitelyReturns(arm.Body) {
			return false
		}
	}
	return hasWildcard
}

// isTrueCondition 判断条件表达式是否为字面 true。
func isTrueCondition(cond ast.Expression) bool {
	switch c := cond.(type) {
	case *ast.BooleanLiteral:
		return c.Value
	case *ast.Identifier:
		return c.Name == "true"
	}
	return false
}

// blockContainsBreak 判断语句块内（含嵌套 if 分支）是否出现 break。
// 注意：嵌套循环里的 break 属于内层循环，此处保守地视为"外层可能被跳出"
// ——宁可少认定 noreturn，也不会产生误报方向的错误。
func blockContainsBreak(stmts []ast.Statement) bool {
	for _, s := range stmts {
		switch st := s.(type) {
		case *ast.BreakStatement:
			return true
		case *ast.IfStatement:
			if blockContainsBreak(st.Body) || blockContainsBreak(st.Else) {
				return true
			}
		case *ast.BlockStatement:
			if blockContainsBreak(st.Statements) {
				return true
			}
		}
	}
	return false
}

// isNoReturnCall 判断表达式是否为对 #[noreturn] 函数的裸名调用。
// 用于 missing_return 的路径终结判定（如 fn die() i32 #[noreturn]）。
func (sa *SemanticAnalyzer) isNoReturnCall(expr ast.Expression) bool {
	call, ok := expr.(*ast.CallExpression)
	if !ok || call == nil {
		return false
	}
	id, ok := call.Function.(*ast.Identifier)
	if !ok {
		return false
	}
	if fn := sa.findFunctionDeclaration(id.Name); fn != nil {
		return ast.HasAttribute(fn.Attributes, "noreturn")
	}
	return false
}

// isNonNullExpression 判断表达式是否一定非空（用于赋值后自动标记 NullChecked）。
// 非空的情况：字面量（整数/浮点/布尔/字符串）、非可空变量、已检查的可空变量。
// 保守情况：函数调用、成员访问、索引表达式、二元运算等，可能返回空，不标记。
func (sa *SemanticAnalyzer) isNonNullExpression(expr ast.Expression) bool {
	if expr == nil {
		return false
	}
	switch e := expr.(type) {
	case *ast.IntegerLiteral, *ast.FloatLiteral, *ast.BooleanLiteral, *ast.StringLiteral:
		return true
	case *ast.Identifier:
		sym := sa.symbolTable.GetSymbol(e.Name)
		if sym == nil {
			return false
		}
		if !sym.Nullable {
			return true // 非可空变量一定非空
		}
		return sym.NullChecked // 可空但已检查
	case *ast.ParenExpression:
		return sa.isNonNullExpression(e.Inner)
	}
	return false
}

// isIdentChar 判断字符是否为标识符组成（字母/数字/下划线）。
func isIdentChar(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_'
}

// substituteTypeParams 把类型字符串中的泛型类型参数名替换为调用点提供的类型实参。
// 按标识符边界做替换，避免误伤形如 Pair<T> 中的基名 Pair（T 若与 Pair 前缀重叠
// 不会命中，因为前一个字符 'r' 是标识符字符）。类型参数名按 TypeParams 顺序匹配，
// 结果确定。
// 例：substituteTypeParams("Pair<T>", [T], [i32]) → "Pair<i32>"
//
//	substituteTypeParams("T*", [T], [i32])      → "i32*"
//	substituteTypeParams("HashMap<K,V>", [K,V], [string,i32]) → "HashMap<string,i32>"
func substituteTypeParams(typeStr string, typeParams []*ast.TypeParameter, typeArgs []string) string {
	if len(typeParams) == 0 || len(typeArgs) == 0 {
		return typeStr
	}
	var b strings.Builder
	b.Grow(len(typeStr) + 8)
	i := 0
	for i < len(typeStr) {
		matched := false
		for pi := range typeParams {
			tp := typeParams[pi]
			if tp == nil || tp.Name == "" || pi >= len(typeArgs) {
				continue
			}
			name := tp.Name
			if strings.HasPrefix(typeStr[i:], name) {
				end := i + len(name)
				prevOK := i == 0 || !isIdentChar(typeStr[i-1])
				nextOK := end >= len(typeStr) || !isIdentChar(typeStr[end])
				if prevOK && nextOK {
					b.WriteString(typeArgs[pi])
					i = end
					matched = true
					break
				}
			}
		}
		if !matched {
			b.WriteByte(typeStr[i])
			i++
		}
	}
	return b.String()
}

// substituteTypeParamsList 对形参类型列表逐个做 substituteTypeParams。
func substituteTypeParamsList(paramTypes []string, typeParams []*ast.TypeParameter, typeArgs []string) []string {
	out := make([]string, len(paramTypes))
	for i, pt := range paramTypes {
		out[i] = substituteTypeParams(pt, typeParams, typeArgs)
	}
	return out
}

// localFuncSignatureForCall 解析被调用方的本地签名（仅当被调用方是本文件
// 顶层函数或本文件 class 方法时返回 ok=true）。
//
// 用于前端严格化：对 stdlib 调用已有独立分支校验参数数量；对跨文件 import
// 的函数签名暂时拿不到（TU 边界在 Phase 3 处理），放行；对内建
// range/adopt/unwrap 也放行（调用方已提前 return）。
//
// 返回 (paramTypes, retType, displayName, ok)。
func (sa *SemanticAnalyzer) localFuncSignatureForCall(expr *ast.CallExpression) (paramTypes []string, retType string, displayName string, ok bool) {
	if sa.program == nil {
		return nil, "", "", false
	}
	switch f := expr.Function.(type) {
	case *ast.Identifier:
		for _, stmt := range sa.program.Statements {
			if fn, isFn := stmt.(*ast.FunctionStatement); isFn && fn.Name == f.Name {
				pts := append([]string{}, fn.ParamTypes...)
				ret := fn.ReturnType
				// 泛型函数：用调用点显式类型实参替换形参/返回类型里的类型参数。
				// 否则 fn swap<T>(p: Pair<T>) 的形参保持 Pair<T>，传 Pair<i32>
				// 会被 typesCompatible 误判为 arg_type_mismatch；返回类型同理。
				if fn.IsGeneric() && len(expr.TypeArgs) > 0 {
					pts = substituteTypeParamsList(pts, fn.TypeParams, expr.TypeArgs)
					ret = substituteTypeParams(ret, fn.TypeParams, expr.TypeArgs)
				}
				return pts, ret, fn.Name, true
			}
		}
	case *ast.MemberAccessExpression:
		// obj.method(...) —— 仅当 obj 的类型是本文件 class 时校验
		className := sa.memberObjectClassName(f.Object)
		if className == "" {
			return nil, "", "", false
		}
		cls := sa.program.FindClass(className)
		if cls == nil {
			return nil, "", "", false
		}
		for _, m := range cls.Methods {
			if m.Name == f.Member {
				pts := make([]string, 0, len(m.Params))
				for _, p := range m.Params {
					pts = append(pts, p.Type)
				}
				return pts, m.ReturnType, className + "." + m.Name, true
			}
		}
	}
	return nil, "", "", false
}

// paramTypeAt 返回被调用函数第 i 个参数的类型; 顶层函数用 ParamTypes, 类方法用 Params[i].Type。
// 查不到返回 ""(跳过检查)。
func (sa *SemanticAnalyzer) paramTypeAt(expr *ast.CallExpression, i int) string {
	if sa.program == nil {
		return ""
	}
	switch f := expr.Function.(type) {
	case *ast.Identifier:
		for _, stmt := range sa.program.Statements {
			if fn, ok := stmt.(*ast.FunctionStatement); ok && fn.Name == f.Name && i < len(fn.ParamTypes) {
				pt := fn.ParamTypes[i]
				if fn.IsGeneric() && len(expr.TypeArgs) > 0 {
					pt = substituteTypeParams(pt, fn.TypeParams, expr.TypeArgs)
				}
				return pt
			}
		}
	case *ast.MemberAccessExpression:
		className := sa.memberObjectClassName(f.Object)
		if className == "" {
			return ""
		}
		cls := sa.program.FindClass(className)
		if cls == nil {
			return ""
		}
		for _, m := range cls.Methods {
			if m.Name == f.Member && i < len(m.Params) {
				return m.Params[i].Type
			}
		}
	}
	return ""
}

// isNullableTypeName 判断类型名是否为可空类型(带 ? 后缀)
func isNullableTypeName(typeName string) bool {
	return strings.Contains(typeName, "?")
}

// memberObjectClassName 推断成员访问对象表达式的类名。
// 支持 self（method_<类名>_<方法名>/constructor_<类名> 作用域或符号表）、
// 已声明类类型变量、嵌套成员链 (a.b.c, a/b 均为类类型)。
func (sa *SemanticAnalyzer) memberObjectClassName(obj ast.Expression) string {
	if sa.program == nil {
		return ""
	}
	switch e := obj.(type) {
	case *ast.Identifier:
		if e.Name == "self" {
			if sym := sa.symbolTable.GetSymbol("self"); sym != nil && sym.Type != "" {
				name := strings.TrimSuffix(sym.Type, "*")
				if sa.findClassStmt(name) != nil {
					return name
				}
			}
			// 兜底：从当前作用域名解析（method_<类名>_<方法名> / constructor_<类名>）
			scopeName := sa.symbolTable.GetScopeName()
			if strings.HasPrefix(scopeName, "method_") {
				rest := strings.TrimPrefix(scopeName, "method_")
				if idx := strings.LastIndex(rest, "_"); idx > 0 {
					return rest[:idx]
				}
			} else if strings.HasPrefix(scopeName, "constructor_") {
				return strings.TrimPrefix(scopeName, "constructor_")
			}
			return ""
		}
		if sym := sa.symbolTable.GetSymbol(e.Name); sym != nil && sym.Type != "" {
			name := strings.TrimSuffix(sym.Type, "*")
			if sa.findClassStmt(name) != nil || sa.isKnownStructName(name) {
				return name
			}
		}
	case *ast.MemberAccessExpression:
		fieldType := sa.classFieldType(sa.memberObjectClassName(e.Object), e.Member)
		if fieldType != "" {
			name := strings.TrimSuffix(fieldType, "*")
			if sa.findClassStmt(name) != nil || sa.isKnownStructName(name) {
				return name
			}
		}
	}
	return ""
}

// classFieldType 在已定义类中查找字段的 Kaula 类型名；找不到时返回空串
// structFieldType 在已定义 struct 中查找字段的 Kaula 类型名；找不到时返回空串。
// 与 classFieldType 平行：struct 字段类型此前在 sema 侧完全查不到，
// `if (r.field)`（bool 字段）会因类型为空报 condition_type。
func (sa *SemanticAnalyzer) structFieldType(typeName, fieldName string) string {
	if typeName == "" || sa.structDecls == nil {
		return ""
	}
	st := sa.structDecls[typeName]
	if st == nil {
		return ""
	}
	for _, f := range st.Fields {
		if f != nil && f.Name == fieldName {
			return f.Type
		}
	}
	return ""
}

// isKnownStructName 判断类型名是否是已声明的 struct
func (sa *SemanticAnalyzer) isKnownStructName(name string) bool {
	return sa.structDecls != nil && sa.structDecls[name] != nil
}

// classFieldType 在已定义类中查找字段的 Kaula 类型名；找不到时返回空串。
// class 查不到时回落 struct：struct 声明与 class 声明在 sema 侧的字段
// 类型解析此前只覆盖 class，struct 字段在条件判断等路径类型为空。
func (sa *SemanticAnalyzer) classFieldType(className, fieldName string) string {
	if className == "" {
		return ""
	}
	classStmt := sa.findClassStmt(className)
	if classStmt == nil {
		// class 查不到时回落 struct：struct 字段类型此前在 sema 侧完全
		// 查不到，`if (r.field)`（bool 字段）会因类型为空报 condition_type
		return sa.structFieldType(className, fieldName)
	}
	for _, f := range classStmt.Fields {
		if f != nil && f.Name == fieldName {
			return f.Type
		}
	}
	return ""
}

// inferExpressionType 推断表达式的类型
// isDynamicObjectSlot 判断赋值目标是否为动态对象的字段/索引槽位。
// 动态对象字段是无类型的装箱槽（运行时 dynobj_set），任何可装箱值都可写入。
func (sa *SemanticAnalyzer) isDynamicObjectSlot(expr ast.Expression) bool {
	switch e := expr.(type) {
	case *ast.MemberAccessExpression:
		return sa.inferExpressionType(e.Object) == "object"
	case *ast.IndexExpression:
		return sa.inferExpressionType(e.Object) == "object"
	}
	return false
}

func (sa *SemanticAnalyzer) inferExpressionType(expr ast.Expression) string {
	if expr == nil {
		return ""
	}
	switch e := expr.(type) {
	case *ast.SpawnExpression:
		// spawn 的类型恒为 Handle（对应内核的 KaulaHandle）。
		// 不看被 spawn 的函数返回什么 —— 那是 await 之后才有的东西。
		return "Handle"
	case *ast.AwaitExpression:
		// await 的类型是被等待 Handle 对应任务的返回值类型。
		// 这里取不到 Task 信息（运行时才知道），故返回空 ——
		// 顺序调用 conc fn 的结果类型由具体用法给出，
		// 让它落到"无法推导"比猜错类型更安全。
		return ""
	case *ast.LambdaExpression:
		ps := append([]string(nil), e.ParamTypes...)
		for i := range ps {
			if ps[i] == "" || ps[i] == "auto" {
				ps[i] = "i64"
			}
		}
		r := e.ReturnType
		if r == "" {
			r = "void"
		}
		return "closure<" + strings.Join(append(ps, r), ",") + ">"
	case *ast.Identifier:
		if e.Name == "true" || e.Name == "false" {
			return "bool"
		}
		if e.Name == "null" || e.Name == "NULL" {
			return "null"
		}
		symbol := sa.symbolTable.GetSymbol(e.Name)
		if symbol != nil {
			return symbol.Type
		}
		return ""
	case *ast.MatchExpression:
		// match 表达式的类型取第一个臂返回表达式类型
		for _, arm := range e.Arms {
			if len(arm.Body) > 0 {
				if es, ok := arm.Body[0].(*ast.ExpressionStatement); ok {
					if t := sa.inferExpressionType(es.Expression); t != "" {
						return t
					}
				}
			}
		}
		return ""
	case *ast.ParenExpression:
		return sa.inferExpressionType(e.Inner)
	case *ast.IntegerLiteral:
		/*
		 * 整数字面量的默认类型是 int（= int64_t），与文档
		 * docs/tutorials/variables-and-types.md 的约定一致：
		 *     auto z = 42    # z 类型推导为 int
		 *
		 * 此前按数值大小选 u8/u16/u32/u64，导致最普通的
		 *     auto acc = 0
		 *     acc = acc + 1000
		 * 生成 uint8_t acc，结果回绕成 232 —— 静默给出错误答案，且
		 * `acc = acc - 1` 这类负数累加直接下溢。字面量的“最小位宽”
		 * 不是语言语义，只是编码细节；需要窄类型请显式写 u8/i32。
		 * 负数字面量同样归一到 int，避免 -1 被推断成 i8。
		 */
		// 审计 §1.3：字面量默认类型从 "int" 改成 "i64"，消除 sema/codegen 位宽矛盾。
		return "i64"
	case *ast.FloatLiteral:
		return "f64"
	case *ast.StringLiteral:
		return "string"
	case *ast.BooleanLiteral:
		return "bool"
	case *ast.LiteralExpression:
		return sa.inferLiteralType(e)
	case *ast.BinaryExpression:
		// 比较/逻辑运算符的结果类型是 bool（不是数值）
		switch e.Operator {
		case "==", "!=", "<", ">", "<=", ">=", "&&", "||":
			return "bool"
		}
		leftType := sa.inferExpressionType(e.Left)
		rightType := sa.inferExpressionType(e.Right)
		// 两个相同的 #[transparent] 套用类型做算术，结果保持该套用类型身份
		if leftType != "" && leftType == rightType && sa.transparentAdopt[leftType] {
			return leftType
		}
		if leftType != "" && rightType != "" {
			if isFloatType(leftType) || isFloatType(rightType) {
				return "f64"
			}
			if isIntegerType(leftType) && isIntegerType(rightType) {
				return promoteIntegerType(leftType, rightType)
			}
			if leftType == "string" || rightType == "string" {
				return "string"
			}
			return leftType
		}
		if leftType != "" {
			return leftType
		}
		return rightType
	case *ast.UnaryExpression:
		operandType := sa.inferExpressionType(e.Right)
		if e.Operator == "!" {
			return "bool"
		}
		if e.Operator == "&" {
			// 取地址: T -> T*
			if operandType != "" {
				return operandType + "*"
			}
			return ""
		}
		if e.Operator == "*" {
			// 解引用: T* -> T
			if strings.HasSuffix(operandType, "*") {
				return strings.TrimSuffix(operandType, "*")
			}
			return ""
		}
		if e.Operator == "-" || e.Operator == "+" {
			// 负号/正号运算：确保结果为有符号类型
			if operandType == "u8" || operandType == "u16" || operandType == "u32" || operandType == "u64" {
				// 无符号类型提升为有符号
				switch operandType {
				case "u8":
					return "i8"
				case "u16":
					return "i16"
				case "u32":
					return "i32"
				default:
					return "i64"
				}
			}
		}
		return operandType
	case *ast.CallExpression:
		funcExpr := e.Function
		if ident, ok := funcExpr.(*ast.Identifier); ok {
			// unwrap(x)：返回套用类型 x 的底层类型
			if ident.Name == "unwrap" && len(e.Args) > 0 {
				if argIdent, ok := e.Args[0].(*ast.Identifier); ok {
					if sym := sa.symbolTable.GetSymbol(argIdent.Name); sym != nil {
						if underlying, ok := sa.adoptUnderlying[sym.Type]; ok {
							return underlying
						}
					}
				}
				return sa.inferExpressionType(e.Args[0])
			}
			// adopt(x)：独立推导时取参数类型（目标套用类型由赋值上下文校验）
			if ident.Name == "adopt" && len(e.Args) > 0 {
				return sa.inferExpressionType(e.Args[0])
			}
			if retType, ok := sa.funcReturnTypes[ident.Name]; ok && retType != "" {
				// 泛型函数调用：返回类型里可能含类型参数（如 Vec<T>），
				// 用调用点显式类型实参替换，否则赋值/表达式推导会拿到
				// 未替换的 Vec<T>，与 Vec<i32> 判不等，误报 assign_type_mismatch。
				if len(e.TypeArgs) > 0 {
					if fn := sa.program.FindFunction(ident.Name); fn != nil && fn.IsGeneric() {
						retType = substituteTypeParams(retType, fn.TypeParams, e.TypeArgs)
					}
				}
				return retType
			}
			// 本地 import 的 pub 函数：定义在另一个 AST 里，funcReturnTypes
			// 查不到；用 CLI 注入的返回类型映射回查（零参布尔函数在 if/while
			// 条件位置无实参类型可借，没有这张表就是空类型 → condition_type 误报）。
			if retType, ok := sa.localImportReturnTypes[ident.Name]; ok && retType != "" {
				return retType
			}
			symbol := sa.symbolTable.GetSymbol(ident.Name)
			if symbol != nil && symbol.Type == "function" {
				return "i64" // 审计 §1.3：默认返回 i64 而非 int
			}
		}
		if member, ok := funcExpr.(*ast.MemberAccessExpression); ok {
			if sa.stdlibConfig != nil {
				funcName := member.Member
				for _, mod := range sa.stdlibConfig.Modules {
					if sig, ok := mod.Functions[funcName]; ok && sig.Return != "" {
						return sig.Return
					}
				}
			}
			// class 方法调用 (v.method()): Object 类型是类名, 查 "类名.方法名"
			if objIdent, ok := member.Object.(*ast.Identifier); ok {
				if sym := sa.symbolTable.GetSymbol(objIdent.Name); sym != nil && sym.Type != "" {
					if retType, ok := sa.funcReturnTypes[sym.Type+"."+member.Member]; ok && retType != "" {
						return retType
					}
				}
			}
		}
		return ""
	case *ast.ArrayLiteral:
		if len(e.Elements) > 0 {
			elemType := sa.inferExpressionType(e.Elements[0])
			// C 端数组字面量固定生成 int[]（见 exprgen），小整数类型统一提升为 int
			if elemType == "u8" || elemType == "u16" || elemType == "u32" {
				elemType = "int"
			}
			if elemType != "" {
				return "[]" + elemType
			}
		}
		return "[]any"
	case *ast.ConditionalExpression:
		trueType := sa.inferExpressionType(e.TrueExpr)
		falseType := sa.inferExpressionType(e.FalseExpr)
		if trueType == falseType {
			return trueType
		}
		if trueType != "" {
			return trueType
		}
		return falseType
	case *ast.SizeOfExpression, *ast.AlignOfExpression, *ast.OffsetOfExpression:
		return "u64"
	case *ast.ComptimeExpression:
		return sa.inferExpressionType(e.Inner)
	case *ast.TypeNameExpression, *ast.FieldNameExpression, *ast.FieldTypeExpression, *ast.TypeKindExpression:
		return "string"
	case *ast.ShapeOfExpression:
		return "string"
	case *ast.FieldCountExpression:
		return "u64"
	case *ast.StructLiteral:
		return "struct"
	case *ast.ObjectLiteral:
		// 动态对象字面量：类型为 object
		return "object"
	case *ast.MemberAccessExpression:
		// 动态对象成员访问（obj.field）的类型是 object
		if sa.inferExpressionType(e.Object) == "object" {
			return "object"
		}
		// 类字段访问（self.field / obj.field / 嵌套成员链）: 从类定义查字段类型
		if className := sa.memberObjectClassName(e.Object); className != "" {
			if fieldType := sa.classFieldType(className, e.Member); fieldType != "" {
				return fieldType
			}
		}
		return ""
	case *ast.IndexExpression:
		// 动态对象下标访问（obj["key"]）的类型是 object
		if sa.inferExpressionType(e.Object) == "object" {
			return "object"
		}
		return ""
	case *ast.TypeCastExpression:
		// as<T>(e) / cstring(e) 的类型是目标类型
		return e.TargetType
	default:
		return ""
	}
}

// inferLiteralType 推断字面量的类型
func (sa *SemanticAnalyzer) inferLiteralType(expr *ast.LiteralExpression) string {
	if expr == nil {
		return ""
	}
	switch expr.Kind {
	case "int":
		// 与 inferExpressionType 同口径：整数字面量默认 i64（显式 64 位），
		// 不按数值大小收窄（见 inferExpressionType 中 *ast.IntegerLiteral 分支）。
		// 审计 §1.3：从 "int" 改成 "i64"，消除位宽矛盾。
		return "i64"
	case "float":
		return "f64"
	case "string":
		return "string"
	case "bool":
		return "bool"
	case "char":
		return "char"
	case "null":
		return "null"
	default:
		return ""
	}
}

// isFloatType 检查是否是浮点类型
func isFloatType(typeName string) bool {
	return typeName == "float" || typeName == "f32" || typeName == "f64" ||
		typeName == "double" || typeName == "real" || typeName == "single"
}

// isIntegerType 检查是否是整数类型
func isIntegerType(typeName string) bool {
	return typeName == "int" || typeName == "integer" ||
		typeName == "i8" || typeName == "i16" || typeName == "i32" || typeName == "i64" ||
		typeName == "int8" || typeName == "int16" || typeName == "int32" || typeName == "int64" ||
		typeName == "u8" || typeName == "u16" || typeName == "u32" || typeName == "u64" ||
		typeName == "uint8" || typeName == "uint16" || typeName == "uint32" || typeName == "uint64" ||
		typeName == "uint" || typeName == "uchar" || typeName == "ushort" || typeName == "ulong" ||
		typeName == "byte" || typeName == "sbyte" || typeName == "long" || typeName == "short"
}

// promoteIntegerType 整数类型提升
func promoteIntegerType(left, right string) string {
	precision := map[string]int{
		"i8": 1, "int8": 1, "sbyte": 1, "byte": 1, "u8": 1, "uint8": 1, "uchar": 1,
		"i16": 2, "int16": 2, "short": 2, "u16": 2, "uint16": 2, "ushort": 2,
		"i32": 3, "int32": 3, "int": 3, "integer": 3, "u32": 3, "uint32": 3,
		"i64": 4, "int64": 4, "long": 4,
		"u64": 5, "uint64": 5, "uint": 5, "ulong": 5,
	}
	leftPrec := precision[left]
	rightPrec := precision[right]
	if leftPrec >= rightPrec {
		return left
	}
	return right
}

// isNumericType 检查类型是否为数值类型
func isNumericType(typeName string) bool {
	return typeName == "int" || typeName == "float" || typeName == "i64" ||
		typeName == "i32" || typeName == "i16" || typeName == "i8" ||
		typeName == "u64" || typeName == "u32" || typeName == "u16" ||
		typeName == "u8" || typeName == "f64" || typeName == "f32"
}

// typesAssignable 判断 actual 类型是否可以赋值给 expected 类型（宽化、整数/浮点家族互通）。
// 无法判断时（任一侧为空 / auto / 自定义类型）保守返回 true，避免误报；
// 真正不兼容的标量组合（如 string → i32）返回 false。
// isTypeParameterName 判断类型名是否是泛型类型参数（单大写字母，如 T/K/V/E/R）。
// 这类形参在泛型函数签名里出现，sema 不做实例级约束检查，放行所有实参。
func isTypeParameterName(name string) bool {
	if len(name) == 0 || len(name) > 3 {
		return false
	}
	for _, r := range name {
		if r < 'A' || r > 'Z' {
			return false
		}
	}
	return true
}

// typesCompatible 是 sema 上下文的类型兼容判定：在 typesAssignable 的
// 字面规则之外，还承认"具体类值 → 接口"的隐式装箱——类声明了
// `class X implements I`（或等效写法）时，X 的值可传给 I 形参/返回。
// resolveTypeAlias 把类型别名递归解析到其底层类型表达式。
// 未登记的名字原样返回；带环或过深链（>16 层）时停止，避免死循环。
func (sa *SemanticAnalyzer) resolveTypeAlias(t string) string {
	cur := strings.TrimSpace(t)
	if sa == nil || sa.typeAliasUnderlying == nil || cur == "" {
		return cur
	}
	for i := 0; i < 16; i++ {
		next, ok := sa.typeAliasUnderlying[cur]
		if !ok || next == "" || next == cur {
			break
		}
		cur = next
	}
	return cur
}

func (sa *SemanticAnalyzer) typesCompatible(expected, actual string) bool {
	// 类型别名先解析到底层类型：type Handler = closure<string, void>
	// 时 Handler 实参/形参必须按闭包类型比较，而不是按别名字符面比较。
	expected = sa.resolveTypeAlias(expected)
	actual = sa.resolveTypeAlias(actual)
	if typesAssignable(expected, actual) {
		return true
	}
	// C 语义的数组→指针衰减：T[N] 可传给 T* 形参（数组名退化为首元素
	// 地址）。nbody 等 CLBG 基准（Planet bodies[5] → advance(Planet* ...)）
	// 与大量 C 移植代码依赖此规则，前端不得误报 arg_type_mismatch。
	if typesCompatibleArrayToPointer(expected, actual) {
		return true
	}
	e := strings.TrimSpace(expected)
	a := strings.TrimSpace(actual)
	if e == "" || a == "" {
		return false
	}
	sym := sa.symbolTable.GetSymbol(e)
	if sym == nil || sym.Type != "interface" {
		return false
	}
	cd, ok := sa.classDecls[a]
	if !ok {
		return false
	}
	for _, impl := range cd.Implements {
		if strings.TrimSpace(impl) == e {
			return true
		}
	}
	return false
}

// typesCompatibleArrayToPointer 判断 expected 是否为指针、actual 是否为
// 同元素类型数组：C 语义下 T[N] 可传给 T* 形参（数组名退化为首元素地址）。
func typesCompatibleArrayToPointer(expected, actual string) bool {
	e := strings.TrimSpace(expected)
	a := strings.TrimSpace(actual)
	// 数组类型形如 [N]Elem：以元素类型结尾（不是 ']' 结尾），
	// ']' 在中间。指针形如 T*（以 '*' 结尾）。
	if !strings.HasSuffix(e, "*") || !strings.HasPrefix(a, "[") {
		return false
	}
	closeB := strings.Index(a, "]")
	if closeB < 1 || closeB >= len(a)-1 {
		return false
	}
	aElem := strings.TrimSpace(a[closeB+1:])
	eElem := strings.TrimSpace(strings.TrimSuffix(e, "*"))
	if eElem == "" || aElem == "" {
		return false
	}
	return typesAssignable(eElem, aElem) || eElem == aElem
}

// castSuggestion 生成显式转换建议文案。
//
// `as<T?>` 不是合法语法（as 的类型实参不接受 ? 后缀，parser 报
// "expected '>' to close 'as<...'"），所以当目标类型带可空后缀时
// 不能建议 as<> 转换——那会让用户写出编译器自己拒绝的代码。
// 可空目标的正确路径是经 T? 变量中转（先声明再判空/传递）。
func castSuggestion(target string) string {
	if strings.Contains(target, "?") {
		return fmt.Sprintf("%s 是可空类型，as<%s> 不是合法语法；请用可空变量中转: %s tmp = ... 后判空使用", target, target, target)
	}
	return fmt.Sprintf("考虑显式转换 as<%s>(...)", target)
}

func typesAssignable(expected, actual string) bool {
	e := strings.TrimSpace(expected)
	a := strings.TrimSpace(actual)
	if e == "" || a == "" || e == "auto" || a == "auto" {
		return true
	}
	// null 字面量：兼容所有指针类型、函数（回调）类型与可空类型。
	// `return null`（void* 返回）、`f(cb, null)`（回调形参）等都是合法
	// C 语义，前端不得误报 return_type_mismatch / arg_type_mismatch。
	if a == "null" {
		if strings.HasSuffix(e, "*") {
			return true
		}
		if strings.HasSuffix(e, "?") {
			return true
		}
		// 函数/回调类型形如 void()、void(void())void() 等：含括号且不含赋值
		if strings.Contains(e, "(") && strings.Contains(e, ")") {
			return true
		}
		// 闭包类型 closure<...> 允许用 null 置空（调用前需判空）
		if strings.HasPrefix(e, "closure<") {
			return true
		}
		return false
	}
	// 闭包类型按结构化比较：`closure<i64,i64,i64>` 与
	// `closure<i64, i64, i64>` 是同一类型，空格不得影响赋值/传参判定。
	if strings.HasPrefix(e, "closure<") && strings.HasPrefix(a, "closure<") {
		e = normalizeClosureType(e)
		a = normalizeClosureType(a)
	}
	// 去可空后缀做裸类型比较
	e = strings.TrimSuffix(e, "?")
	a = strings.TrimSuffix(a, "?")
	// 泛型类型实参的空格不影响类型同一性：Entry<K, V> 与 Entry<K,V> 是
	// 同一类型。比较前统一规范化，否则泛型函数体内 return 一个泛型 struct
	// 值（变量类型被记录为 Entry<K,V>）会对不上声明的 Entry<K, V>，误报
	// return_type_mismatch。
	e = normalizeGenericTypeArgs(e)
	a = normalizeGenericTypeArgs(a)
	if e == a {
		return true
	}
	// Kaula 内建 string 关键字与 std.string.String 结构互为别名
	// （string 就是 String 的语言别名，C 端同构，互传合法）。
	if (e == "string" && a == "String") || (e == "String" && a == "string") {
		return true
	}
	// 形参是泛型类型参数（T/K/V/E/R 等单大写字母）时，任何实参都兼容
	// （泛型实例化由后续泛型单态化处理，sema 不做实例级约束检查）。
	if isTypeParameterName(e) {
		return true
	}
	// 两边都是整数家族
	if isIntegerType(e) && isIntegerType(a) {
		return true
	}
	// 两边都是浮点家族
	if isFloatType(e) && isFloatType(a) {
		return true
	}
	// 整数 → 浮点（宽化，C 语义允许）
	if isFloatType(e) && isIntegerType(a) {
		return true
	}
	// 指针：同形式（先放宽，不校验指向类型）
	if strings.HasSuffix(e, "*") && strings.HasSuffix(a, "*") {
		return true
	}
	// 其余情况（string → i32、struct A → struct B 等）保守拒绝
	return false
}

// normalizeGenericTypeArgs 规范化泛型类型实参的空格：Entry<K, V> → Entry<K,V>。
// 仅当字符串以 ">" 结尾且含 "<"（形如 Name<...>）时处理，避免误伤非泛型类型。
// 顶层逗号按 splitTopLevelCommasSem 拆分（< 计入深度，嵌套泛型 Pair<A,B> 不会
// 被误拆）。
func normalizeGenericTypeArgs(t string) string {
	t = strings.TrimSpace(t)
	lt := strings.Index(t, "<")
	if lt <= 0 || !strings.HasSuffix(t, ">") {
		return t
	}
	base := t[:lt]
	inner := t[lt+1 : len(t)-1]
	parts := splitTopLevelCommasSem(inner)
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return base + "<" + strings.Join(parts, ",") + ">"
}

// normalizeClosureType 规范化闭包类型：拆分顶层逗号并去除各参数两端空格，
// 使 `closure<i64, i64, i64>` 与 `closure<i64,i64,i64>` 相等。
func normalizeClosureType(t string) string {
	t = strings.TrimSpace(t)
	if !strings.HasPrefix(t, "closure<") || !strings.HasSuffix(t, ">") {
		return t
	}
	parts := splitTopLevelCommasSem(t[len("closure<") : len(t)-1])
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return "closure<" + strings.Join(parts, ",") + ">"
}

// isCScalarType 检查外部 C 类型名是否为已知标量整数类型
func isCScalarType(cType string) bool {
	t := strings.TrimSpace(cType)
	// 去掉 const 前缀
	t = strings.TrimPrefix(t, "const ")
	t = strings.TrimSpace(t)
	// 指针不是标量
	if strings.HasSuffix(t, "*") {
		return false
	}
	switch t {
	case "size_t", "ssize_t", "intptr_t", "uintptr_t", "ptrdiff_t",
		"int", "unsigned", "unsigned int", "long", "unsigned long",
		"long long", "unsigned long long", "short", "unsigned short",
		"char", "unsigned char", "signed char", "int8_t", "int16_t",
		"int32_t", "int64_t", "uint8_t", "uint16_t", "uint32_t", "uint64_t",
		"float", "double", "long double", "bool", "_Bool",
		// freestanding/base/types.h 与 std/base/types.h 中的标量 typedef：
		// typedef bool bool_t; / typedef char char_t;
		// std/ctypes.kl 的 #[transparent] type BoolT = adopt bool_t 依赖此白名单，
		// 漏掉会让 import std.ctypes 直接报 adopt_transparent_non_scalar。
		"bool_t", "char_t":
		return true
	}
	return false
}

// isScalarAdoptUnderlying 检查套用类型的底层类型表达式是否为标量
// 编译器自动推断：Kaula 数值类型 → 标量；指针 → 非标量；外部 C 类型查已知标量列表
func isScalarAdoptUnderlying(underlying string) bool {
	if underlying == "" {
		return false
	}
	t := strings.TrimSpace(underlying)
	// 指针不是标量
	if strings.HasPrefix(t, "*") || strings.HasSuffix(t, "*") {
		return false
	}
	// Kaula 数值类型
	if isNumericType(t) {
		return true
	}
	// 外部 C 类型：查已知标量列表（编译器无法推断未知 C 类型，保守拒绝）
	return isCScalarType(t)
}

// isAdoptBuiltinCall 判断表达式是否为 adopt(...) 内置转换调用，返回调用节点
func isAdoptBuiltinCall(expr ast.Expression) (*ast.CallExpression, bool) {
	call, ok := expr.(*ast.CallExpression)
	if !ok {
		return nil, false
	}
	ident, ok := call.Function.(*ast.Identifier)
	if !ok || ident.Name != "adopt" {
		return nil, false
	}
	return call, true
}

// isUnwrapBuiltinCall 判断表达式是否为 unwrap(...) 内置转换调用，返回调用节点
func isUnwrapBuiltinCall(expr ast.Expression) (*ast.CallExpression, bool) {
	call, ok := expr.(*ast.CallExpression)
	if !ok {
		return nil, false
	}
	ident, ok := call.Function.(*ast.Identifier)
	if !ok || ident.Name != "unwrap" {
		return nil, false
	}
	return call, true
}

// checkAdoptConversion 套用类型显式转换边界检查。
// 禁止套用类型与其底层类型之间的隐式转换：进入套用类型必须 adopt()，
// 离开套用类型必须 unwrap()，同类型直接传递放行。
// targetType: 赋值/传参/返回位置的目标声明类型；value: 源表达式；context: 场景中文描述（用于报错文案）
func (sa *SemanticAnalyzer) checkAdoptConversion(targetType string, value ast.Expression, pos ast.Position, context string) {
	if value == nil || targetType == "" {
		return
	}
	// 去掉可空标记后再比较类型身份
	target := strings.TrimSuffix(targetType, "?")
	targetIsAdopt := sa.adoptTypes[target]

	// 显式 adopt() 包装：只允许构造套用类型
	if _, ok := isAdoptBuiltinCall(value); ok {
		if !targetIsAdopt {
			sa.errorCollector.AddSemanticError(
				fmt.Sprintf("adopt() 只能用于构造套用类型，但%s的目标类型 '%s' 不是套用类型", context, target),
				pos.Line, pos.Column, "adopt_implicit",
				"移除多余的 adopt()，或将目标声明为对应的套用类型",
			)
		}
		return
	}
	// 显式 unwrap() 解包：结果即底层类型，一律放行
	if _, ok := isUnwrapBuiltinCall(value); ok {
		return
	}

	srcType := sa.inferExpressionType(value)
	srcIsAdopt := srcType != "" && sa.adoptTypes[srcType]

	// 目标是套用类型：源必须是同一套用类型（或无法推导时保守放行）
	if targetIsAdopt {
		if srcType == "" || srcType == target {
			return
		}
		// null 可赋给底层为指针的不透明句柄类型
		if srcType == "null" {
			return
		}
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("套用类型 '%s' 不能从 '%s' 隐式构造，必须使用 adopt() 显式包装", target, srcType),
			pos.Line, pos.Column, "adopt_implicit",
			fmt.Sprintf("改写为 adopt(...) 后再用于%s，跨越套用类型边界必须显式", context),
		)
		return
	}

	// 源是套用类型、目标不是同一套用类型：必须先 unwrap()
	if srcIsAdopt && srcType != target {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("套用类型 '%s' 不能隐式转换为 '%s'，必须使用 unwrap() 显式解包", srcType, target),
			pos.Line, pos.Column, "adopt_implicit",
			fmt.Sprintf("先用 unwrap(...) 取得底层值，再用于%s", context),
		)
	}
}

// isStringLikeType 检查类型是否为字符串类型 (string/cstr/char*)
func isStringLikeType(typeName string) bool {
	return typeName == "string" || typeName == "cstring" || typeName == "cstr" ||
		typeName == "char*" || strings.HasSuffix(typeName, "char*")
}

// isPointerType 检查类型是否为指针类型 (以 * 结尾, 但不含 char* 之类已归为字符串的)
func isPointerType(typeName string) bool {
	if typeName == "" {
		return false
	}
	if isStringLikeType(typeName) {
		return false
	}
	// 排除函数类型 void(...)R 记法
	if strings.HasPrefix(typeName, "void(") {
		return false
	}
	return strings.HasSuffix(typeName, "*") || typeName == "void()" ||
		strings.HasPrefix(typeName, "const ")
}

func (sa *SemanticAnalyzer) error(msg string, line, column int) {
	suggestion := errors.GenerateSuggestion(msg)
	context, sourceLine, lineNumStr := errors.ExtractSourceContext(sa.source, line, column)
	fileName := sa.errorCollector.GetFile()
	err := &errors.Error{
		Type:          errors.ErrorSemantic,
		Message:       msg,
		Line:          line,
		Column:        column,
		File:          fileName,
		Code:          "semantic",
		Suggestion:    suggestion,
		SourceContext: context,
		SourceLine:    sourceLine,
		LineNumberStr: lineNumStr,
		Highlight:     errors.BuildHighlight(sa.source, line, column, 0, "semantic", errors.ErrorSemantic, msg),
	}
	sa.errorCollector.AddErrorInstance(err)
}

// checkTypeConstraint 检查类型约束
func (sa *SemanticAnalyzer) checkTypeConstraint(typeName, constraint string, line, column int) bool {
	if constraint == "" || constraint == "any" {
		return true
	}

	// 标准化类型名：映射 Kaula 类型别名
	normalizedType := typeName
	switch typeName {
	case "i8", "i16", "i32", "i64", "int", "integer", "long":
		normalizedType = "int"
	case "u8", "u16", "u32", "u64", "uint", "uchar", "ushort", "ulong":
		normalizedType = "int" // 无符号整数也是可比较/有序的
	case "f32", "f64", "float", "double", "real", "single":
		normalizedType = "float"
	case "bool", "boolean":
		normalizedType = "bool"
	case "char", "byte", "sbyte":
		normalizedType = "int"
	case "string", "str", "cstring":
		normalizedType = "string"
	}

	// 检查类型是否满足约束
	switch constraint {
	case "comparable":
		// 可比较类型：基本类型、指针等
		switch normalizedType {
		case "int", "float", "string", "bool":
			return true
		default:
			// 指针类型也可比较
			if strings.HasSuffix(typeName, "*") {
				return true
			}
		}
	case "ordered":
		// 有序类型：可以进行大小比较
		switch normalizedType {
		case "int", "float", "string":
			return true
		}
	case "number":
		// 数值类型
		switch normalizedType {
		case "int", "float":
			return true
		}
	case "integer":
		// 整数类型
		if normalizedType == "int" {
			return true
		}
	case "floating":
		// 浮点类型
		if normalizedType == "float" {
			return true
		}
	}

	sa.error(fmt.Sprintf("type %s does not satisfy constraint %s", typeName, constraint), line, column)
	return false
}

// validateGenericInstantiation 验证泛型实例化
// 查找函数的泛型参数定义，检查每个实参类型是否满足对应的约束
func (sa *SemanticAnalyzer) validateGenericInstantiation(funcName string, typeArgs []string, line, column int) bool {
	symbol := sa.symbolTable.GetSymbol(funcName)
	if symbol == nil || !symbol.IsGeneric {
		return false
	}

	if symbol.GenericInst != nil {
		expectedCount := len(symbol.GenericInst.TypeArguments)
		if len(typeArgs) != expectedCount {
			sa.error(fmt.Sprintf("expected %d type arguments, got %d", expectedCount, len(typeArgs)), line, column)
			return false
		}
	}

	// 查找函数定义中的泛型参数约束
	// 从 genericStack 中找到对应的函数定义
	var paramConstraints []map[string][]string
	for _, fn := range sa.genericStack {
		if fn.Name == funcName && fn.IsGeneric() {
			constraints := make(map[string][]string)
			for i, tp := range fn.TypeParams {
				if tp.Constraint != "" && tp.Constraint != "any" {
					constraints[tp.Name] = append(constraints[tp.Name], tp.Constraint)
				}
				// 如果类型参数数量与实参数量匹配，直接按位置对应
				if i < len(typeArgs) && len(constraints[tp.Name]) > 0 {
					for _, c := range constraints[tp.Name] {
						if !sa.checkTypeConstraint(typeArgs[i], c, line, column) {
							return false
						}
					}
				}
			}
			paramConstraints = append(paramConstraints, constraints)
		}
	}

	// 也检查全局类型约束表（兼容旧的注册方式）
	for _, typeArg := range typeArgs {
		if constraints, ok := sa.typeConstraints[typeArg]; ok {
			for _, constraint := range constraints {
				if !sa.checkTypeConstraint(typeArg, constraint, line, column) {
					return false
				}
			}
		}
	}

	return true
}

func (sa *SemanticAnalyzer) ErrorCollector() *errors.ErrorCollector {
	return sa.errorCollector
}

func (sa *SemanticAnalyzer) GetStdlibConfig() *stdlib.StdlibConfig {
	return sa.stdlibConfig
}

func (sa *SemanticAnalyzer) SetStdlibConfig(cfg *stdlib.StdlibConfig) {
	sa.stdlibConfig = cfg
}

func (sa *SemanticAnalyzer) HasErrors() bool {
	return sa.errorCollector.HasErrors()
}

// analyzeYieldStatement 分析 yield 语句
func (sa *SemanticAnalyzer) analyzeYieldStatement(stmt *ast.YieldStatement) {
	if !sa.isFunctionSOR() {
		sa.errorCollector.AddSemanticError(
			"未定义: 'yield' 是 SOR 扩展的原语，需要使用 #[sor] 注解或 --sor 标志才能使用",
			stmt.Pos.Line, stmt.Pos.Column, "",
			"在函数上添加 #[sor] 注解，或使用 'kaulac --sor <文件>' 编译")
		return
	}
	if stmt.Source != nil {
		sa.analyzeExpression(stmt.Source)
	}
}

// analyzeReleaseStatement 分析 release 语句
func (sa *SemanticAnalyzer) analyzeReleaseStatement(stmt *ast.ReleaseStatement) {
	if !sa.isFunctionSOR() {
		sa.errorCollector.AddSemanticError(
			"未定义: 'release' 是 SOR 扩展的原语，需要使用 #[sor] 注解或 --sor 标志才能使用",
			stmt.Pos.Line, stmt.Pos.Column, "",
			"在函数上添加 #[sor] 注解，或使用 'kaulac --sor <文件>' 编译")
		return
	}
	if stmt.Source != nil {
		sa.analyzeExpression(stmt.Source)
	}
}

// analyzeExtractStatement 分析 extract 语句
func (sa *SemanticAnalyzer) analyzeExtractStatement(stmt *ast.ExtractStatement) {
	if !sa.isFunctionSOR() {
		sa.errorCollector.AddSemanticError(
			"未定义: 'extract' 是 SOR 扩展的原语，需要使用 #[sor] 注解或 --sor 标志才能使用",
			stmt.Pos.Line, stmt.Pos.Column, "",
			"在函数上添加 #[sor] 注解，或使用 'kaulac --sor <文件>' 编译")
		return
	}
	if stmt.Source != nil {
		sa.analyzeExpression(stmt.Source)
	}
	if stmt.Index != nil {
		sa.analyzeExpression(stmt.Index)
	}
	// extract 取的是"容器元素的所有权"，而 string/String 在 C 层是 SSO 结构体
	// （std/string/string.h），根本不是可下标数组：放行会在 C 阶段炸
	// "subscripted value is neither array nor pointer nor vector"。
	// 前端必须拦住，并指向正确的字符串子串 API。
	if stmt.Source != nil {
		// parsePrimaryExpression 会把 `s[1]` 解析成 IndexExpression 塞进 Source，
		// 所以类型要看下标的载体（Object），而不是整个 IndexExpression。
		srcExpr := stmt.Source
		if idx, ok := srcExpr.(*ast.IndexExpression); ok {
			srcExpr = idx.Object
		}
		if t := strings.ToLower(sa.inferExpressionType(srcExpr)); t == "string" || t == "str" {
			sa.errorCollector.AddSemanticError(
				"extract 不支持字符串类型：String 不是可下标容器，请改用 std.string.substring(s, start, end)",
				stmt.Pos.Line, stmt.Pos.Column, "",
				"用 std.string.substring(String, size_t, size_t) 取子串；extract 只用于数组/容器元素的所有权提取")
			return
		}
	}
}

// hasSORPrimitives 递归检查函数体中是否使用了 SOR 原语 (yield/release/extract)
func (sa *SemanticAnalyzer) hasSORPrimitives(body []ast.Statement) bool {
	for _, stmt := range body {
		if stmt == nil {
			continue
		}
		switch stmt.(type) {
		case *ast.YieldStatement:
			return true
		case *ast.ReleaseStatement:
			return true
		case *ast.ExtractStatement:
			return true
		case *ast.BlockStatement:
			block := stmt.(*ast.BlockStatement)
			if sa.hasSORPrimitives(block.Statements) {
				return true
			}
		case *ast.IfStatement:
			ifStmt := stmt.(*ast.IfStatement)
			if sa.hasSORPrimitives(ifStmt.Body) || sa.hasSORPrimitives(ifStmt.Else) {
				return true
			}
		case *ast.WhileStatement:
			whileStmt := stmt.(*ast.WhileStatement)
			if sa.hasSORPrimitives(whileStmt.Body) {
				return true
			}
		case *ast.ForStatement:
			forStmt := stmt.(*ast.ForStatement)
			if sa.hasSORPrimitives(forStmt.Body) {
				return true
			}
		case *ast.ForInStatement:
			forInStmt := stmt.(*ast.ForInStatement)
			if sa.hasSORPrimitives(forInStmt.Body) {
				return true
			}
		}
	}
	return false
}

// isPrefixFunction 判断函数声明是否为前缀模板（`#[prefix] fn`）。
func isPrefixFunction(fn *ast.FunctionStatement) bool {
	if fn == nil {
		return false
	}
	ann := fn.GetAnnotation()
	return ann == ast.TreeAnnotationPrefix ||
		ann == ast.TreeAnnotationPrefixTree ||
		ann == ast.TreeAnnotationTree
}
