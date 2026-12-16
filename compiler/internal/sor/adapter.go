package sor

import (
	"fmt"
	"kaula/internal/ast"
	"strings"
)

// ASTProgramAdapter 将 Kaula AST 适配为 SOR 分析器所需的接口
type ASTProgramAdapter struct {
	program *ast.Program
	stmts   []Stmt
}

// NewASTProgramAdapter 从 AST 创建适配器，提取 SOR 语句
func NewASTProgramAdapter(program *ast.Program) *ASTProgramAdapter {
	return &ASTProgramAdapter{
		program: program,
		stmts:   extractStmtsFromAST(program),
	}
}

// GetStmts 返回 SOR 语句列表
func (a *ASTProgramAdapter) GetStmts() []Stmt {
	return a.stmts
}

// GetProgram 返回原始 AST
func (a *ASTProgramAdapter) GetProgram() *ast.Program {
	return a.program
}

// AnalyzeAST 从 Kaula AST 中提取 SOR 相关语句并进行分析
func AnalyzeAST(program *ast.Program) ([]SORError, []string) {
	analyzer := NewSORAnalyzer()
	stmts := extractStmtsFromAST(program)
	errors := analyzer.Analyze(stmts)
	return errors, analyzer.GetExecLog()
}

// AnalyzeFullFromAST 从 Kaula AST 运行完整 SOR 分析流水线
func AnalyzeFullFromAST(program *ast.Program) *FullAnalysisResult {
	adapter := NewASTProgramAdapter(program)
	return AnalyzeFullWithAST(adapter, program)
}

// EscapeResult 轻量逃逸分析结果
type EscapeResult struct {
	Escape        map[string]EscapeLevel // 变量名 → 逃逸级别
	ExternOrigins map[string]string      // 变量名 → 来源 extern 函数
}

// AnalyzeEscapeFromAST 仅运行轻量逃逸分析（Pass 2.5c），不跑完整 SOR 流水线
// （所有权检查 / 内存决策 / 大小路由 / 活跃性 / 跨函数）。
//
// 用途：默认编译流程（未开启 --sor）不产生 SOR 决策，但分配路径路由需要逃逸信息
// ——"只在本作用域内使用"（EscNone）走 alloc_auto 的 TLAB 快速路径，
// 逃逸对象（Arg/Return/CrossScope/Global/Heap）必须走 alloc_global 的
// survivor 段（scope_pop 不回卷）。逃逸分析本身代价很低（全程序一次遍历），
// 因此默认流程也执行。
func AnalyzeEscapeFromAST(program *ast.Program) *EscapeResult {
	if program == nil {
		return nil
	}
	adapter := NewASTProgramAdapter(program)
	ea := NewEscapeAnalyzer()
	return &EscapeResult{
		Escape:        ea.AnalyzeEscape(adapter.GetStmts()),
		ExternOrigins: ea.GetExternOrigins(),
	}
}

// SerializeEscapeResult 序列化逃逸分析结果，键位与 SerializeFullAnalysisResult 一致
// （escape / extern_origins），供 CodeGen 侧适配器消费
func SerializeEscapeResult(r *EscapeResult) map[string]interface{} {
	if r == nil {
		return nil
	}
	escapeMap := make(map[string]interface{}, len(r.Escape))
	for name, level := range r.Escape {
		escapeMap[name] = level.String()
	}
	out := map[string]interface{}{"escape": escapeMap}
	if len(r.ExternOrigins) > 0 {
		origins := make(map[string]interface{}, len(r.ExternOrigins))
		for varName, fn := range r.ExternOrigins {
			origins[varName] = fn
		}
		out["extern_origins"] = origins
	}
	return out
}

// RegisterStructsFromAST 遍历 AST，将所有结构体和类的字段类型注册到 TypeSizer
// 使 SizeOf 能正确估算自定义结构体大小，从而精确路由到 KMM arena
func RegisterStructsFromAST(program *ast.Program, ts *TypeSizer) {
	if program == nil || ts == nil {
		return
	}
	for _, s := range program.Statements {
		if s == nil {
			continue
		}
		switch stmt := s.(type) {
		case *ast.StructStatement:
			if stmt.Name == "" || len(stmt.Fields) == 0 {
				continue
			}
			fieldTypes := make([]string, 0, len(stmt.Fields))
			for _, f := range stmt.Fields {
				if f != nil {
					fieldTypes = append(fieldTypes, f.Type)
				}
			}
			ts.RegisterStructFields(stmt.Name, fieldTypes)
		case *ast.ClassStatement:
			if stmt.Name == "" || len(stmt.Fields) == 0 {
				continue
			}
			fieldTypes := make([]string, 0, len(stmt.Fields))
			for _, f := range stmt.Fields {
				if f != nil {
					fieldTypes = append(fieldTypes, f.Type)
				}
			}
			ts.RegisterStructFields(stmt.Name, fieldTypes)
		}
	}
}

// extractStmtsFromAST 从 Kaula AST 中提取 SOR 语句
func extractStmtsFromAST(program *ast.Program) []Stmt {
	var stmts []Stmt
	if program == nil {
		return stmts
	}
	// 预扫描 extern 函数声明（opaque C 函数）：名字 -> 返回类型。
	// 其返回值对 SOR 不透明，需作为外部逃逸来源追踪。
	externFns := collectExternFuncs(program)
	// 预扫描套用类型（adopt）：套用类型不进入 SOR 借用/所有权系统，
	// 其变量不注册为 SORObject，避免 C 侧不透明句柄被误纳入生命周期管理。
	adoptTypes := collectAdoptTypes(program)
	// 预扫描返回借用指针的函数（跨函数返回值借用传播）：
	// 这些函数返回指向已有内存的指针，调用点结果同样不应分配/释放。
	borrowReturnFns := collectBorrowReturnFns(program)
	caller := "" // 修复 #25：追踪当前所在函数名（跨函数转移定位）
	for _, s := range program.Statements {
		if s != nil {
			extractStatement(s, &stmts, &caller, externFns, adoptTypes, borrowReturnFns)
		}
	}
	return stmts
}

// collectAdoptTypes 收集程序中所有套用类型名（type X = adopt ...）
func collectAdoptTypes(program *ast.Program) map[string]bool {
	adoptTypes := make(map[string]bool)
	for _, s := range program.Statements {
		if ta, ok := s.(*ast.TypeAliasStatement); ok && ta != nil && ta.IsAdopt && ta.Name != "" {
			adoptTypes[ta.Name] = true
		}
	}
	return adoptTypes
}

// collectExternFuncs 收集程序中所有 extern 函数声明（名字 -> 返回类型）
func collectExternFuncs(program *ast.Program) map[string]string {
	externFns := make(map[string]string)
	for _, s := range program.Statements {
		if ext, ok := s.(*ast.ExternStatement); ok && ext != nil && ext.IsFunction && ext.Name != "" {
			externFns[ext.Name] = ext.ReturnType
		}
	}
	return externFns
}

// externCallName 若表达式是对 extern 函数的调用，返回函数名；否则返回 ""
func externCallName(expr ast.Expression, externFns map[string]string) string {
	if len(externFns) == 0 {
		return ""
	}
	call, ok := expr.(*ast.CallExpression)
	if !ok || call == nil {
		return ""
	}
	if ident, ok := call.Function.(*ast.Identifier); ok && ident != nil {
		if _, isExtern := externFns[ident.Name]; isExtern {
			return ident.Name
		}
	}
	return ""
}

// isBorrowExpr 判断初始化表达式是否"定位已有内存"的借用指针——不产生新堆分配。
// 覆盖：指针算术（ptr +/- int）、取址（&x）、解引用（*p）、成员访问（obj.field）、
// 数组下标（arr[i]），以及这些形式的强转/括号包装。
// 刻意排除 CallExpression（alloc / new / 构造是真实分配，不是借用）与字面量。
// 与 codegen 侧 initProvidesPointer 的差别：那里把"分配调用/别名"也视为"已提供
// 指针"，这里只识别"视图/别名"——两者分工不同，不可互相替代。
func isBorrowExpr(expr ast.Expression) bool {
	switch e := expr.(type) {
	case nil:
		return false
	case *ast.TypeCastExpression:
		return isBorrowExpr(e.Expression)
	case *ast.ParenExpression:
		return isBorrowExpr(e.Inner)
	case *ast.BinaryExpression:
		// 指针算术：ptr + int / int + ptr / ptr - int 产出指向已有内存的指针。
		// ptr - ptr 产出整数（ptrdiff），不算借用。
		if e.Operator == "+" || e.Operator == "PLUS" {
			return isBorrowExpr(e.Left) || isBorrowExpr(e.Right)
		}
		if e.Operator == "-" || e.Operator == "MINUS" {
			return isBorrowExpr(e.Left)
		}
		return false
	case *ast.UnaryExpression:
		// 取址 &x 与解引用 *p 都指向已有内存；取负/取反不是。
		return e.Operator == "&" || e.Operator == "*"
	case *ast.MemberAccessExpression:
		return true
	case *ast.MemberExpression:
		return true
	case *ast.IndexExpression:
		return true
	default:
		return false
	}
}


// ============================================================================
// 跨函数返回值借用传播
// ============================================================================

// collectBorrowReturnFns 迭代到不动点，识别所有"返回借用指针"的本地函数。
// 传播规则：若 fnA 的 return 值是"调用返回借用的函数 fnB 的结果"，则 fnA 也返回借用，
// 调用点结果同样不分配不释放。
// 对 DAG 依赖自底向上收敛；对递归/循环依赖保守地不标记（安全，宁漏勿错）。
func collectBorrowReturnFns(program *ast.Program) map[string]bool {
	result := make(map[string]bool)
	if program == nil {
		return result
	}
	// 收集本地函数（extern 函数不在 AST 函数定义里，天然排除）
	allFns := make(map[string]*ast.FunctionStatement)
	for _, s := range program.Statements {
		if fn, ok := s.(*ast.FunctionStatement); ok && fn != nil {
			allFns[fn.Name] = fn
		}
	}
	// 不动点迭代：反复扫描，直到没有新函数被标记。
	// 已标记集合逐步扩张，覆盖跨越多层的调用链（wrapper → helper → base）。
	for {
		changed := false
		for name, fn := range allFns {
			if result[name] {
				continue
			}
			if funcReturnsBorrow(fn, result) {
				result[name] = true
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return result
}

// funcReturnsBorrow 判断函数是否返回借用指针（指向已有内存、不产生新分配）。
// known 是"已确认返回借用"的函数集合（迭代中逐步扩张），用于跨函数调用链传播。
// 判定：返回类型含 "*"，且所有非空 return 值都指向已有内存——
//   1. 借用表达式（指针算术 / 取址 / 解引用 / 成员访问 / 索引）；
//   2. 函数体内由借用表达式或借用函数调用初始化的局部指针变量；
//   3. 指针类型的形参（透传借用）；
//   4. 调用 known 中返回借用的函数（跨函数传播）。
// 存在任何非借用 return（如 return alloc(...)）则保守地不标记。
func funcReturnsBorrow(fn *ast.FunctionStatement, known map[string]bool) bool {
	if fn == nil || !strings.Contains(fn.ReturnType, "*") {
		return false
	}
	borrowLocals := collectBorrowLocals(fn.Body, known)
	params := make(map[string]bool)
	for i, p := range fn.Params {
		if i < len(fn.ParamTypes) && strings.Contains(fn.ParamTypes[i], "*") {
			params[p] = true
		}
	}
	returns := collectReturnExprs(fn.Body)
	if len(returns) == 0 {
		return false
	}
	for _, rv := range returns {
		if rv == nil {
			continue
		}
		if isBorrowExpr(rv) {
			continue
		}
		if id, ok := rv.(*ast.Identifier); ok && id != nil {
			if borrowLocals[id.Name] || params[id.Name] {
				continue
			}
		}
		if call, ok := rv.(*ast.CallExpression); ok && call != nil && call.Function != nil {
			if known[extractFuncName(call.Function)] {
				continue
			}
		}
		return false // 存在非借用 return
	}
	return true
}

// collectBorrowLocals 递归收集函数体内"由借用来源初始化的指针局部变量"。
// 借用来源：借用表达式（指针算术/取址/成员访问/索引），或调用返回借用的函数（known）。
func collectBorrowLocals(body []ast.Statement, known map[string]bool) map[string]bool {
	locals := make(map[string]bool)
	var walk func([]ast.Statement)
	walk = func(stmts []ast.Statement) {
		for _, s := range stmts {
			if s == nil {
				continue
			}
			switch st := s.(type) {
			case *ast.VariableDeclaration:
				if st != nil && strings.HasSuffix(st.Type, "*") {
					if isBorrowExpr(st.Value) {
						locals[st.Name] = true
					} else if call, ok := st.Value.(*ast.CallExpression); ok && call != nil && call.Function != nil {
						if known[extractFuncName(call.Function)] {
							locals[st.Name] = true
						}
					}
				}
			case *ast.IfStatement:
				if st != nil {
					walk(st.Body)
					walk(st.Else)
				}
			case *ast.WhileStatement:
				if st != nil {
					walk(st.Body)
				}
			case *ast.ForStatement:
				if st != nil {
					walk(st.Body)
				}
			case *ast.BlockStatement:
				if st != nil {
					walk(st.Statements)
				}
			}
		}
	}
	walk(body)
	return locals
}

// collectReturnExprs 递归收集函数体内所有 return 语句的返回值表达式。
func collectReturnExprs(body []ast.Statement) []ast.Expression {
	var rets []ast.Expression
	var walk func([]ast.Statement)
	walk = func(stmts []ast.Statement) {
		for _, s := range stmts {
			if s == nil {
				continue
			}
			switch st := s.(type) {
			case *ast.ReturnStatement:
				if st != nil {
					rets = append(rets, st.Value)
				}
			case *ast.IfStatement:
				if st != nil {
					walk(st.Body)
					walk(st.Else)
				}
			case *ast.WhileStatement:
				if st != nil {
					walk(st.Body)
				}
			case *ast.ForStatement:
				if st != nil {
					walk(st.Body)
				}
			case *ast.BlockStatement:
				if st != nil {
					walk(st.Statements)
				}
			}
		}
	}
	walk(body)
	return rets
}

func extractStatement(s ast.Statement, stmts *[]Stmt, caller *string, externFns map[string]string, adoptTypes map[string]bool, borrowReturnFns map[string]bool) {
	if s == nil {
		return
	}

	// 使用 nil-safe 的类型断言
	switch stmt := s.(type) {
	case nil:
		return

	case *ast.VariableDeclaration:
		if stmt == nil {
			return
		}
		// 套用类型（adopt）不进入 SOR 借用/所有权系统：
		// C 侧不透明句柄的生命周期不受 Kaula 管理，强行纳入会导致误报。
		if stmt.Type != "" && adoptTypes[stmt.Type] {
			return
		}
		isComposite := false
		typeName := ""
		if stmt.Type != "" {
			typeName = stmt.Type
			isComposite = strings.HasPrefix(typeName, "[]") || isCompositeType(typeName)
		}
		// 检查初始值表达式是否包含索引访问（用于 extract 追踪）
		srcName := stmt.Name
		if stmt.Value != nil {
			if _, ok := stmt.Value.(*ast.ArrayLiteral); ok {
				isComposite = true
			}
		}
		_ = typeName
		letStmt := LetStmt(stmt.Pos.Line, stmt.Name+" = ...", srcName, stmt.Type, isComposite)
		// 记录声明所在函数（顶层声明为空串）：决策表按 (函数, 变量名) 定位，
		// 否则函数 A 的同名局部变量会命中函数 B 的决策
		letStmt.CallerName = *caller
		// 初始化表达式是 extern 函数调用时，标记为外部逃逸来源
		if fn := externCallName(stmt.Value, externFns); fn != "" {
			letStmt.IsExternCall = true
			letStmt.FuncName = fn
		}
		// 借用指针：声明类型是指针，且初始化表达式定位已有内存
		// （指针算术/取址/解引用/成员访问/索引）→ 不分配不释放。
		// 数组类型后缀是 "]"、值类型不是 "*"，天然被 HasSuffix("*") 排除。
		// 跨函数：调用返回借用指针的函数，结果同样是借用（不分配不释放）。
		if strings.HasSuffix(typeName, "*") {
			if isBorrowExpr(stmt.Value) {
				letStmt.IsBorrow = true
			} else if call, ok := stmt.Value.(*ast.CallExpression); ok && call != nil && call.Function != nil {
				if borrowReturnFns[extractFuncName(call.Function)] {
					letStmt.IsBorrow = true
				}
			}
		}
		*stmts = append(*stmts, letStmt)

	case *ast.YieldStatement:
		if stmt == nil {
			return
		}
		srcName := getExprName(stmt.Source)
		*stmts = append(*stmts, YieldStmt(stmt.Pos.Line,
			"yield "+srcName+" -> "+stmt.Target, srcName, stmt.Target))

	case *ast.ReleaseStatement:
		if stmt == nil {
			return
		}
		srcName := getExprName(stmt.Source)
		*stmts = append(*stmts, ReleaseStmt(stmt.Pos.Line,
			"release "+srcName, srcName, stmt.Holders...))

	case *ast.ExtractStatement:
		if stmt == nil {
			return
		}
		// 从 Source 表达式中提取真正的对象名和索引
		srcName := ""
		childPath := "[0]"
		// parsePrimaryExpressionIterative 会将 data[2] 解析为 IndexExpression
		if idxExpr, ok := stmt.Source.(*ast.IndexExpression); ok {
			srcName = getExprName(idxExpr.Object)
			if idxExpr.Index != nil {
				if idxLit, ok := idxExpr.Index.(*ast.IntegerLiteral); ok {
					childPath = fmt.Sprintf("[%d]", idxLit.Value)
				} else if ident, ok := idxExpr.Index.(*ast.Identifier); ok {
					childPath = "[" + ident.Name + "]"
				}
			}
		} else {
			srcName = getExprName(stmt.Source)
			if stmt.Index != nil {
				if idxLit, ok := stmt.Index.(*ast.IntegerLiteral); ok {
					childPath = fmt.Sprintf("[%d]", idxLit.Value)
				} else if ident, ok := stmt.Index.(*ast.Identifier); ok {
					childPath = "[" + ident.Name + "]"
				}
			}
		}
		*stmts = append(*stmts, ExtractStmt(stmt.Pos.Line,
			"extract "+srcName+childPath+" -> "+stmt.Target, srcName, childPath, stmt.Target))

	case *ast.ExpressionStatement:
		extractExprStmt(stmt, stmts, *caller, externFns)

	case *ast.IfStatement:
		if stmt == nil {
			return
		}
		// 插入分支入口标记
		*stmts = append(*stmts, BranchEnterStmt(stmt.Pos.Line, "if (...)"))
		for _, bodyStmt := range stmt.Body {
			extractStatement(bodyStmt, stmts, caller, externFns, adoptTypes, borrowReturnFns)
		}
		if len(stmt.Else) > 0 {
			// 插入 else 标记
			*stmts = append(*stmts, BranchElseStmt(stmt.Pos.Line, "else"))
			for _, elseStmt := range stmt.Else {
				extractStatement(elseStmt, stmts, caller, externFns, adoptTypes, borrowReturnFns)
			}
		}
		// 插入分支出口标记
		*stmts = append(*stmts, BranchExitStmt(stmt.Pos.Line, "endif"))

	case *ast.WhileStatement:
		if stmt == nil {
			return
		}
		// 插入循环入口标记（迭代次数未知，传 0）
		*stmts = append(*stmts, LoopEnterStmt(stmt.Pos.Line, "while (...)", 0))
		for _, bodyStmt := range stmt.Body {
			extractStatement(bodyStmt, stmts, caller, externFns, adoptTypes, borrowReturnFns)
		}
		// 插入循环出口标记
		*stmts = append(*stmts, LoopExitStmt(stmt.Pos.Line, "endwhile"))

	case *ast.ForStatement:
		if stmt == nil {
			return
		}
		if stmt.Init != nil {
			extractStatement(stmt.Init, stmts, caller, externFns, adoptTypes, borrowReturnFns)
		}
		// 尝试静态推断迭代次数
		iterCount := estimateForLoopIterCount(stmt)
		// 插入循环入口标记
		*stmts = append(*stmts, LoopEnterStmt(stmt.Pos.Line, "for (...)", iterCount))
		for _, bodyStmt := range stmt.Body {
			extractStatement(bodyStmt, stmts, caller, externFns, adoptTypes, borrowReturnFns)
		}
		// 插入循环出口标记
		*stmts = append(*stmts, LoopExitStmt(stmt.Pos.Line, "endfor"))

	case *ast.FunctionStatement:
		if stmt == nil {
			return
		}
		// 修复 #25：进入函数体后更新当前调用方函数名（退出时恢复）
		savedCaller := *caller
		if stmt.Name != "" {
			*caller = stmt.Name
		}
		for _, bodyStmt := range stmt.Body {
			extractStatement(bodyStmt, stmts, caller, externFns, adoptTypes, borrowReturnFns)
		}
		*caller = savedCaller

	case *ast.PrefixStatement:
		if stmt == nil {
			return
		}
		// 模板体里的 $参数 是占位符，不是作用域里已存在的变量：
		// 先按首次出现顺序声明（否则后续 release/yield/读写会报"变量未找到"），
		// 再提取体内语句；裸 `$param` 与 `$param = 默认值` 本身是参数声明，
		// 不产生读/写访问。
		seenParams := make(map[string]bool)
		for _, ref := range ast.CollectPrefixParamRefs(stmt.Body) {
			if seenParams[ref.Name] {
				continue
			}
			seenParams[ref.Name] = true
			letStmt := LetStmt(ref.Pos.Line, "$"+ref.Name, ref.Name, "", false)
			letStmt.CallerName = *caller
			*stmts = append(*stmts, letStmt)
		}
		for _, bodyStmt := range stmt.Body {
			if _, _, ok := ast.PrefixParamDefaultDecl(bodyStmt); ok {
				continue
			}
			if _, ok := ast.BarePrefixParamName(bodyStmt); ok {
				continue
			}
			extractStatement(bodyStmt, stmts, caller, externFns, adoptTypes, borrowReturnFns)
		}

	default:
		// 未知语句类型，安全跳过
		return
	}
}

func extractExprStmt(stmt *ast.ExpressionStatement, stmts *[]Stmt, caller string, externFns map[string]string) {
	if stmt == nil || stmt.Expression == nil {
		return
	}
	switch expr := stmt.Expression.(type) {
	case nil:
		return
	case *ast.CallExpression:
		extractCallExpr(expr, stmts, caller)
	case *ast.BinaryExpression:
		extractBinaryExpr(expr, stmts, externFns)
	case *ast.Identifier:
		*stmts = append(*stmts, ReadStmt(stmt.Pos.Line, expr.Name, expr.Name))
	case *ast.IndexExpression:
		if expr != nil && expr.Object != nil {
			if ident, ok := expr.Object.(*ast.Identifier); ok {
				*stmts = append(*stmts, ReadStmt(stmt.Pos.Line, ident.Name+"[...]", ident.Name))
			}
		}
	}
}

func extractCallExpr(expr *ast.CallExpression, stmts *[]Stmt, caller string) {
	if expr == nil || expr.Function == nil {
		return
	}
	funcName := ""
	switch fn := expr.Function.(type) {
	case *ast.Identifier:
		funcName = fn.Name
	case *ast.MemberAccessExpression:
		if fn != nil {
			funcName = fn.Member
		}
	}

	// 检查是否是 SOR 原语调用
	switch funcName {
	case "yield":
		if len(expr.Args) >= 2 {
			if src, ok := expr.Args[0].(*ast.Identifier); ok {
				if dst, ok := expr.Args[1].(*ast.Identifier); ok {
					*stmts = append(*stmts, YieldStmt(expr.Pos.Line, "yield "+src.Name+" -> "+dst.Name, src.Name, dst.Name))
				}
			}
		}
	case "release":
		if len(expr.Args) >= 2 {
			if src, ok := expr.Args[0].(*ast.Identifier); ok {
				var holders []string
				if arr, ok := expr.Args[1].(*ast.ArrayLiteral); ok {
					for _, elem := range arr.Elements {
						if ident, ok := elem.(*ast.Identifier); ok {
							holders = append(holders, ident.Name)
						}
					}
				}
				*stmts = append(*stmts, ReleaseStmt(expr.Pos.Line, "release "+src.Name, src.Name, holders...))
			}
		}
	case "union":
		// union release src -> [holders...]
		if len(expr.Args) >= 3 {
			if src, ok := expr.Args[1].(*ast.Identifier); ok {
				var holders []string
				if arr, ok := expr.Args[2].(*ast.ArrayLiteral); ok {
					for _, elem := range arr.Elements {
						if ident, ok := elem.(*ast.Identifier); ok {
							holders = append(holders, ident.Name)
						}
					}
				}
				if len(holders) > 0 {
					*stmts = append(*stmts, UnionReleaseStmt(expr.Pos.Line, "union release "+src.Name, src.Name, holders...))
				}
			}
		}
	case "extract":
		if len(expr.Args) >= 3 {
			if src, ok := expr.Args[0].(*ast.Identifier); ok {
				childPath := "[0]"
				if idx, ok := expr.Args[1].(*ast.IntegerLiteral); ok {
					childPath = fmt.Sprintf("[%d]", idx.Value)
				}
				if dst, ok := expr.Args[2].(*ast.Identifier); ok {
					*stmts = append(*stmts, ExtractStmt(expr.Pos.Line, "extract "+src.Name+childPath+" -> "+dst.Name, src.Name, childPath, dst.Name))
				}
			}
		}
	default:
		// 普通函数调用
		if funcName != "" && len(expr.Args) > 0 {
			var argNames []string
			for _, arg := range expr.Args {
				if ident, ok := arg.(*ast.Identifier); ok {
					argNames = append(argNames, ident.Name)
				}
			}
			if len(argNames) > 0 {
				// 修复 #25：携带调用方函数名，跨函数转移定位不再依赖 "main" 占位
				*stmts = append(*stmts, CallStmtIn(expr.Pos.Line, funcName+"(...)", funcName, caller, argNames, nil))
			}
		}
	}
}

func extractBinaryExpr(expr *ast.BinaryExpression, stmts *[]Stmt, externFns map[string]string) {
	if expr == nil {
		return
	}
	if expr.Operator == "=" || expr.Operator == "ASSIGN" {
		if left, ok := expr.Left.(*ast.Identifier); ok {
			writeStmt := WriteStmt(expr.Pos.Line, left.Name+" = ...", left.Name)
			// 右值为 extern 函数调用时，重新将该变量标记为外部逃逸来源
			if fn := externCallName(expr.Right, externFns); fn != "" {
				writeStmt.IsExternCall = true
				writeStmt.FuncName = fn
			}
			*stmts = append(*stmts, writeStmt)
		}
	}
}

func isCompositeType(typeName string) bool {
	compositeTypes := map[string]bool{
		"Array": true, "[]": true,
	}
	return compositeTypes[typeName] || strings.HasPrefix(typeName, "[]")
}

// estimateForLoopIterCount 尝试从 ForStatement 的 Condition 静态推断迭代次数
// 支持模式：for i := 0; i < N; i++  其中 N 为整数字面量
// 返回 0 表示无法确定
func estimateForLoopIterCount(stmt *ast.ForStatement) int {
	if stmt == nil || stmt.Condition == nil {
		return 0
	}
	// 期望 Condition 是 i < N 的比较表达式
	binExpr, ok := stmt.Condition.(*ast.BinaryExpression)
	if !ok {
		return 0
	}
	// 操作符必须是 < 或 <=
	if binExpr.Operator != "<" && binExpr.Operator != "LT" &&
		binExpr.Operator != "<=" && binExpr.Operator != "LE" {
		return 0
	}
	// 右侧应为整数字面量
	if rightLit, ok := binExpr.Right.(*ast.IntegerLiteral); ok {
		if rightLit.Value > 0 {
			n := int(rightLit.Value)
			// 如果是 <=，迭代次数为 N+1
			if binExpr.Operator == "<=" || binExpr.Operator == "LE" {
				n++
			}
			return n
		}
	}
	return 0
}

// getExprName 从表达式 AST 节点提取可读名称
func getExprName(expr ast.Expression) string {
	if expr == nil {
		return ""
	}
	switch e := expr.(type) {
	case *ast.Identifier:
		if e != nil {
			return e.Name
		}
	case *ast.IndexExpression:
		if e != nil && e.Object != nil {
			if obj, ok := e.Object.(*ast.Identifier); ok {
				if e.Index != nil {
					if idx, ok := e.Index.(*ast.IntegerLiteral); ok {
						return fmt.Sprintf("%s[%d]", obj.Name, idx.Value)
					}
				}
				return obj.Name + "[?]"
			}
		}
	case *ast.MemberAccessExpression:
		if e != nil {
			return e.Member
		}
	}
	return "expr"
}
