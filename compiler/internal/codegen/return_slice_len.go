package codegen

import (
	"fmt"
	"strings"

	"kaula/internal/ast"
)

// returnSliceLenInfo 返回切片 []T 的长度符号式（C3 方案1：符号传播，零 ABI）。
type returnSliceLenInfo struct {
	isConst     bool   // true 表示 constLen 有效（编译期常量元素数）
	constLen    int    // isConst 时有效：编译期常量元素数（如 return [1,2,3]）
	expr        string // 元素数 C 表达式；形参引用以 §name§（标量形参值）或
	// §len:name§（切片形参长度）占位；constLen<0 时有效
	untrackable bool // 长度依赖函数内部运行时值（C3 ③），编译期不可追踪
	errCode     string       // 定义处错误码：C3-101 / C3-102；空=无错误
	errPos      ast.Position // 定义处报错位置（return 语句）
}

// ScanReturnSliceLens 预扫描全部返回 []T 的用户函数，提取返回切片长度符号式。
// 必须在任何函数体生成之前调用（调用点可能先于函数定义出现）。
func (cg *CodeGenerator) ScanReturnSliceLens(program *ast.Program) {
	if cg.returnSliceLens == nil {
		cg.returnSliceLens = make(map[string]*returnSliceLenInfo)
	}
	program.Traverse(func(n ast.Node) {
		fn, ok := n.(*ast.FunctionStatement)
		if !ok || fn.Name == "" {
			return
		}
		if !isSliceType(fn.ReturnType) {
			return
		}
		base, isPtr := rawPointerTypeBase(fn.ReturnType)
		if !isPtr {
			cg.returnSliceLens[fn.Name] = &returnSliceLenInfo{untrackable: true}
			return
		}
		info := cg.analyzeReturnSliceLen(fn, base)
		cg.returnSliceLens[fn.Name] = info
		if info.errCode != "" {
			cg.reportReturnSliceLenError(fn, info)
		}
	})
}

// analyzeReturnSliceLen 分析单个函数的返回切片长度符号式。
func (cg *CodeGenerator) analyzeReturnSliceLen(fn *ast.FunctionStatement, base string) *returnSliceLenInfo {
	scalarParams := make(map[string]bool)
	sliceParams := make(map[string]bool)
	for i, p := range fn.Params {
		if i < len(fn.ParamTypes) && isSliceType(fn.ParamTypes[i]) {
			sliceParams[p] = true
		} else {
			scalarParams[p] = true
		}
	}
	returns, hasComplex := collectReturns(fn.Body)
	if hasComplex {
		return &returnSliceLenInfo{untrackable: true}
	}
	if len(returns) == 0 {
		return &returnSliceLenInfo{untrackable: true}
	}
	var result *returnSliceLenInfo
	for _, ret := range returns {
		if ret.Value == nil {
			// 裸 return：语义分析已报错，这里静默（不重复报）
			return &returnSliceLenInfo{untrackable: true}
		}
		info := cg.extractReturnSliceLenExpr(ret.Value, scalarParams, sliceParams, base)
		if info.untrackable {
			// C3-101：返回切片长度依赖运行时值，调用点无法追踪。
			info.errCode = "C3-101"
			info.errPos = ret.Pos
			return info
		}
		if result == nil {
			result = info
		} else if !sameReturnSliceLen(result, info) {
			// C3-102：多条 return 的长度符号式不一致，无法统一追踪。
			return &returnSliceLenInfo{untrackable: true, errCode: "C3-102", errPos: ret.Pos}
		}
	}
	return result
}

// extractReturnSliceLenExpr 从 return 的 value 提取长度符号式。
// 强转通道（as<T*>）天然在类型系统之外，不追踪（等同 C 语义）。
func (cg *CodeGenerator) extractReturnSliceLenExpr(v ast.Expression, scalarParams, sliceParams map[string]bool, base string) *returnSliceLenInfo {
	switch e := v.(type) {
	case *ast.ParenExpression:
		return cg.extractReturnSliceLenExpr(e.Inner, scalarParams, sliceParams, base)
	case *ast.ArrayLiteral:
		return &returnSliceLenInfo{isConst: true, constLen: len(e.Elements)}
	case *ast.CallExpression:
		if cg.IsMallocLikeCall(e) {
			return cg.mallocSliceLenInfo(e, scalarParams, base)
		}
		return &returnSliceLenInfo{untrackable: true}
	case *ast.Identifier:
		if sliceParams[e.Name] {
			// 转发切片形参：长度 = 形参的隐式长度（调用点代入实参长度）
			return &returnSliceLenInfo{expr: "§len:" + e.Name + "§"}
		}
		return &returnSliceLenInfo{untrackable: true}
	default:
		return &returnSliceLenInfo{untrackable: true}
	}
}

// mallocSliceLenInfo 从 malloc-like 调用的 size 实参提取元素数符号式。
func (cg *CodeGenerator) mallocSliceLenInfo(call *ast.CallExpression, scalarParams map[string]bool, base string) *returnSliceLenInfo {
	if call == nil || len(call.Args) == 0 {
		return &returnSliceLenInfo{untrackable: true}
	}
	if fnName := callFuncName(call); fnName == "kmm_v4_calloc" {
		// calloc(n, sz) 两参数形态：保守不可追踪（罕见路径）
		return &returnSliceLenInfo{untrackable: true}
	}
	elemSize := codegenPrimitiveElemSize[base]
	if elemSize <= 0 {
		return &returnSliceLenInfo{untrackable: true}
	}
	sizeText, ok := sliceLenSymbolicText(call.Args[0], scalarParams)
	if !ok {
		return &returnSliceLenInfo{untrackable: true}
	}
	return &returnSliceLenInfo{expr: fmt.Sprintf("((size_t)(%s) / (size_t)%d)", sizeText, elemSize)}
}

// sliceLenSymbolicText 把字节数表达式转成符号式 C 文本，标量形参标记为 §name§。
// 引用非形参标识符（函数内部局部变量）→ ok=false（不可追踪）。
func sliceLenSymbolicText(e ast.Expression, scalarParams map[string]bool) (string, bool) {
	switch n := e.(type) {
	case *ast.IntegerLiteral:
		return fmt.Sprintf("%d", n.Value), true
	case *ast.Identifier:
		if scalarParams[n.Name] {
			return "§" + n.Name + "§", true
		}
		return "", false
	case *ast.SizeOfExpression:
		if sz := codegenPrimitiveElemSize[n.TargetType]; sz > 0 {
			return fmt.Sprintf("%d", sz), true
		}
		return "", false
	case *ast.BinaryExpression:
		l, lok := sliceLenSymbolicText(n.Left, scalarParams)
		r, rok := sliceLenSymbolicText(n.Right, scalarParams)
		if !lok || !rok {
			return "", false
		}
		return fmt.Sprintf("(%s %s %s)", l, n.Operator, r), true
	case *ast.UnaryExpression:
		r, rok := sliceLenSymbolicText(n.Right, scalarParams)
		if !rok {
			return "", false
		}
		return fmt.Sprintf("(%s%s)", n.Operator, r), true
	case *ast.ParenExpression:
		return sliceLenSymbolicText(n.Inner, scalarParams)
	default:
		return "", false
	}
}

// sameReturnSliceLen 判断两个符号式是否一致（常量走数值比较，符号式走文本比较）。
func sameReturnSliceLen(a, b *returnSliceLenInfo) bool {
	if a.isConst || b.isConst {
		return a.isConst && b.isConst && a.constLen == b.constLen
	}
	return a.expr == b.expr
}

// collectReturns 递归收集函数体内全部 return 语句；遇到 switch/match 等
// 复杂控制流返回 hasComplex=true（保守不深入，避免漏 return 误判）。
func collectReturns(stmts []ast.Statement) (returns []*ast.ReturnStatement, hasComplex bool) {
	for _, s := range stmts {
		switch n := s.(type) {
		case *ast.ReturnStatement:
			returns = append(returns, n)
		case *ast.BlockStatement:
			r, c := collectReturns(n.Statements)
			returns = append(returns, r...)
			hasComplex = hasComplex || c
		case *ast.IfStatement:
			r1, c1 := collectReturns(n.Body)
			r2, c2 := collectReturns(n.Else)
			returns = append(returns, r1...)
			returns = append(returns, r2...)
			hasComplex = hasComplex || c1 || c2
		case *ast.WhileStatement:
			r, c := collectReturns(n.Body)
			returns = append(returns, r...)
			hasComplex = hasComplex || c
		case *ast.ForStatement:
			r, c := collectReturns(n.Body)
			returns = append(returns, r...)
			hasComplex = hasComplex || c
		case *ast.ForInStatement:
			r, c := collectReturns(n.Body)
			returns = append(returns, r...)
			hasComplex = hasComplex || c
		case *ast.SwitchStatement:
			hasComplex = true
		}
	}
	return returns, hasComplex
}

// returnSliceLenForCall 若 call 是返回切片的用户函数调用，返回其长度符号式与函数定义。
func (cg *CodeGenerator) returnSliceLenForCall(call *ast.CallExpression) (*returnSliceLenInfo, *ast.FunctionStatement) {
	if call == nil || cg.returnSliceLens == nil {
		return nil, nil
	}
	name := callFuncName(call)
	if name == "" {
		return nil, nil
	}
	info := cg.returnSliceLens[name]
	if info == nil {
		return nil, nil
	}
	fn := findUserFunction(cg.program, name)
	if fn == nil {
		return nil, nil
	}
	return info, fn
}

// substituteReturnSliceLen 代入实参，得到调用点可用的元素数 C 表达式与常量容量。
// 返回 (元素数表达式, 常量容量, 是否成功, 调用点错误码)。
// errCode 非空表示调用点代入失败：C3-103 = 转发切片形参的实参长度不可追踪。
func (cg *CodeGenerator) substituteReturnSliceLen(fn *ast.FunctionStatement, info *returnSliceLenInfo, args []ast.Expression) (string, int, bool, string) {
	if info == nil || info.untrackable {
		return "", 0, false, ""
	}
	if info.isConst {
		return fmt.Sprintf("%d", info.constLen), info.constLen, true, ""
	}
	if len(args) != len(fn.Params) {
		return "", 0, false, ""
	}
	text := info.expr
	// 先替换切片形参转发 §len:name§（长度），再替换标量形参 §name§（值）。
	for i, p := range fn.Params {
		mark := "§len:" + p + "§"
		if strings.Contains(text, mark) {
			// C3-103：转发切片形参，但调用点实参长度不可追踪。
			if !cg.expressionGenerator.sliceLenArgTrackable(args[i]) {
				return "", 0, false, "C3-103"
			}
			text = strings.ReplaceAll(text, mark, cg.expressionGenerator.sliceLenArgCode(args[i]))
		}
	}
	for i, p := range fn.Params {
		mark := "§" + p + "§"
		if strings.Contains(text, mark) {
			text = strings.ReplaceAll(text, mark, cg.expressionGenerator.GenerateExpression(args[i]))
		}
	}
	return text, 0, true, ""
}

// reportReturnSliceLenError 报告定义处错误（C3-101 / C3-102）。
func (cg *CodeGenerator) reportReturnSliceLenError(fn *ast.FunctionStatement, info *returnSliceLenInfo) {
	var msg string
	switch info.errCode {
	case "C3-101":
		msg = fmt.Sprintf("C3-101: 返回切片 %s 的长度依赖运行时值，调用点无法追踪 —— 让长度依赖形参、返回字面量，或显式走强转 as<T*> 自行负责安全", fn.ReturnType)
	case "C3-102":
		msg = fmt.Sprintf("C3-102: 返回切片 %s 的多条 return 长度不一致，无法统一追踪 —— 统一各分支返回切片的长度", fn.ReturnType)
	default:
		msg = fmt.Sprintf("%s: 返回切片 %s 的长度无法在编译期确定", info.errCode, fn.ReturnType)
	}
	if loc := posLoc(info.errPos); loc != "" {
		msg += "（" + loc + "）"
	}
	cg.error(msg)
}

// reportCallSiteSliceLenError 报告调用点错误（C3-103）。
func (cg *CodeGenerator) reportCallSiteSliceLenError(errCode string, fn *ast.FunctionStatement, call *ast.CallExpression) {
	msg := fmt.Sprintf("C3-103: 调用 %s 返回切片 %s 时，实参切片长度不可追踪，无法生成越界护栏 —— 实参必须是字面量或长度可追踪的切片", fn.Name, fn.ReturnType)
	if loc := posLoc(call.Pos); loc != "" {
		msg += "（" + loc + "）"
	}
	cg.error(msg)
}

// posLoc 把 AST 位置格式化为 "file:line:col" 或 "line X, column Y"。
func posLoc(p ast.Position) string {
	if p.File != "" {
		return fmt.Sprintf("%s:%d:%d", p.File, p.Line, p.Column)
	}
	if p.Line > 0 {
		return fmt.Sprintf("line %d, column %d", p.Line, p.Column)
	}
	return ""
}

// callFuncName 提取调用表达式的被调函数名（标识符或成员访问）。
func callFuncName(call *ast.CallExpression) string {
	if call == nil || call.Function == nil {
		return ""
	}
	switch f := call.Function.(type) {
	case *ast.Identifier:
		return f.Name
	case *ast.MemberAccessExpression:
		return f.Member
	}
	return ""
}

// findUserFunction 在程序 AST（含嵌套函数）中查找名为 name 的函数定义。
func findUserFunction(prog *ast.Program, name string) *ast.FunctionStatement {
	if prog == nil {
		return nil
	}
	for _, s := range prog.Statements {
		if fn, ok := s.(*ast.FunctionStatement); ok {
			if fn.Name == name {
				return fn
			}
			if r := findNestedFn(fn.Body, name); r != nil {
				return r
			}
		}
	}
	return nil
}

func findNestedFn(stmts []ast.Statement, name string) *ast.FunctionStatement {
	for _, s := range stmts {
		switch n := s.(type) {
		case *ast.FunctionStatement:
			if n.Name == name {
				return n
			}
			if r := findNestedFn(n.Body, name); r != nil {
				return r
			}
		case *ast.BlockStatement:
			if r := findNestedFn(n.Statements, name); r != nil {
				return r
			}
		case *ast.IfStatement:
			if r := findNestedFn(n.Body, name); r != nil {
				return r
			}
			if r := findNestedFn(n.Else, name); r != nil {
				return r
			}
		case *ast.WhileStatement:
			if r := findNestedFn(n.Body, name); r != nil {
				return r
			}
		case *ast.ForStatement:
			if r := findNestedFn(n.Body, name); r != nil {
				return r
			}
		case *ast.ForInStatement:
			if r := findNestedFn(n.Body, name); r != nil {
				return r
			}
		}
	}
	return nil
}
