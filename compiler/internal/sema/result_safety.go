package sema

// result_safety.go —— `:=` 错误传播的 L1-L4 语义支撑。
//
// 设计原则（与项目路线一致）：
//   - L1 must_use：错误值必须被"消费"（传播 / 检查 / 解包 / 显式 return），
//     否则给出 result_must_use 警告；配上 --Werror 即为硬错误。
//     这里复用语义分析的符号表 Referenced 标记作为"是否被消费"的数据流结论，
//     与 SOR 借用证明共用一套"值是否被正确处理"的思路，不新造引擎。
//   - L2 两档：`:=` 天然消费（不进入 must_use 跟踪），普通 `=` 绑定 Result
//     则进入跟踪，未消费同样告警——让 `:=` 成为默认正确姿势。
//   - L3 ?wrap：错误传播前给 Err 加上下文（复用 std.error.error_wrap 错误链）。
//   - L4 From 归一：允许右侧 Result 的错误载荷经由 from_<Src> 函数转换成
//     当前函数声明的错误载荷，Ok 载荷必须一致。

import (
	"fmt"
	"strings"

	"kaula/internal/ast"
)

// resultMustUseCode 是 L1/L2 丢弃错误值时使用的诊断码。
const resultMustUseCode = "result_must_use"

// mustUseLocal 记录一个"非 := 绑定"的 Result 值，函数末尾统一判定是否被消费。
type mustUseLocal struct {
	name       string
	resultType string
	pos        ast.Position
	exempt     bool // 声明带 #[unused]：用户显式豁免 must_use 检查
}

// resultEnumInfo 判定类型是否为 Result 风格 enum（同时含 Ok 与 Err 变体），
// 并返回枚举声明与泛型实参（供载荷类型替换使用）。
func (sa *SemanticAnalyzer) resultEnumInfo(typeName string) (*ast.EnumStatement, []string, bool) {
	if typeName == "" {
		return nil, nil, false
	}
	enumStmt, args := sa.resolveEnumTarget(typeName)
	if enumStmt == nil {
		return nil, nil, false
	}
	hasOk, hasErr := false, false
	for _, v := range enumStmt.Variants {
		if v == nil {
			continue
		}
		if v.Name == "Ok" {
			hasOk = true
		}
		if v.Name == "Err" {
			hasErr = true
		}
	}
	if !hasOk || !hasErr {
		return nil, nil, false
	}
	return enumStmt, args, true
}

// isResultType 是 resultEnumInfo 的布尔快捷形式。
func (sa *SemanticAnalyzer) isResultType(typeName string) bool {
	_, _, ok := sa.resultEnumInfo(typeName)
	return ok
}

// variantPayload 取指定变体的第一个载荷类型，并按泛型实参把类型参数替换成具体类型。
func variantPayload(enumStmt *ast.EnumStatement, variantName string, args []string) string {
	if enumStmt == nil {
		return ""
	}
	for _, v := range enumStmt.Variants {
		if v == nil || v.Name != variantName || len(v.FieldTypes) == 0 {
			continue
		}
		field := strings.TrimSpace(v.FieldTypes[0])
		if len(args) > 0 {
			for i, tp := range enumStmt.TypeParams {
				if tp != nil && i < len(args) && field == tp.Name {
					return strings.TrimSpace(args[i])
				}
			}
		}
		return field
	}
	return ""
}

// trackResultLocal 把一个 Result 绑定登记进 must_use 跟踪表。
// 同时抑制通用 unused_variable 警告，避免同一变量收到两条重复告警。
func (sa *SemanticAnalyzer) trackResultLocal(name, typeName string, pos ast.Position, attrs []*ast.Attribute) {
	if name == "" || !sa.isResultType(typeName) {
		return
	}
	if sa.mustUseLocals == nil {
		sa.mustUseLocals = make(map[string]*mustUseLocal)
	}
	sa.mustUseLocals[name] = &mustUseLocal{
		name: name, resultType: typeName, pos: pos,
		exempt: ast.HasAttribute(attrs, "unused"),
	}
	if sym := sa.symbolTable.GetSymbol(name); sym != nil {
		sym.Unused = true
	}
}

// checkResultMustUse 在函数体分析末尾运行：未被消费的 Result 绑定给出警告。
// "被消费"的判定来自语义分析阶段对标识符的遍历（analyzeIdentifier 会置
// symbol.Referenced=true）；`x := result` 会消费 result，`match result { ... }`
// 与 result_is_ok / result_unwrap_*  likewise。
func (sa *SemanticAnalyzer) checkResultMustUse() {
	if len(sa.mustUseLocals) == 0 {
		return
	}
	// fixmap: Go map 迭代顺序随机，按名字排序保证诊断输出稳定（数据收敛）。
	names := make([]string, 0, len(sa.mustUseLocals))
	for name := range sa.mustUseLocals {
		names = append(names, name)
	}
	sortStrings(names)
	for _, name := range names {
		local := sa.mustUseLocals[name]
		if local.exempt {
			continue
		}
		sym := sa.symbolTable.GetSymbol(name)
		if sym != nil && sym.Referenced {
			continue
		}
		sa.errorCollector.AddSemanticWarning(
			fmt.Sprintf("错误值被丢弃: 变量 '%s' 的类型 '%s' 是必须处理的错误返回值，但从未被消费", name, local.resultType),
			local.pos.Line, local.pos.Column, resultMustUseCode,
			"使用 := 自动传播错误，或用 match / result_is_ok / result_unwrap_* 显式处理该 Result",
		)
	}
	sa.mustUseLocals = nil
}

// sortStrings 是小型插入排序，避免为诊断排序引入额外依赖。
func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// warnDiscardedResultExpr 检查表达式语句中的错误值丢弃：
//   - `x = f()`（普通赋值）：把 x 登记进 must_use 跟踪（L2）；
//   - `f()`（裸调用）：直接给出 result_must_use 警告（L1）。
func (sa *SemanticAnalyzer) warnDiscardedResultExpr(expr ast.Expression, pos ast.Position) {
	if expr == nil {
		return
	}
	if be, ok := expr.(*ast.BinaryExpression); ok && be.Operator == "=" {
		if id, ok := be.Left.(*ast.Identifier); ok {
			sa.trackResultLocal(id.Name, sa.inferExpressionType(be.Right), pos, nil)
			return
		}
	}
	t := sa.inferExpressionType(expr)
	if t != "" && sa.isResultType(t) {
		sa.errorCollector.AddSemanticWarning(
			fmt.Sprintf("错误值被丢弃: 表达式返回 '%s'，但结果未使用", t),
			pos.Line, pos.Column, resultMustUseCode,
			"使用 := 自动传播错误，或用 match / result_is_ok 显式处理该 Result",
		)
	}
}

// tryWrapBaseName 把 Err 载荷类型名转成 from_<Src> 函数所用的名字片段。
// 例：FileError → FileError；FileError* → FileError；Res<i32,i32> → Res_i32_i32。
func tryWrapBaseName(typeName string) string {
	name := strings.TrimSpace(typeName)
	name = strings.TrimSuffix(name, "*")
	name = strings.TrimPrefix(name, "enum ")
	var b strings.Builder
	for _, r := range name {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// validateTryWrap 校验 L3 `?wrap("ctx")`：Err 载荷必须是 Error*（错误链类型）。
func (sa *SemanticAnalyzer) validateTryWrap(stmt *ast.VariableDeclaration, enumStmt *ast.EnumStatement, args []string, resultType string) {
	if stmt == nil || stmt.TryWrapContext == "" || enumStmt == nil {
		return
	}
	errPayload := variantPayload(enumStmt, "Err", args)
	base := strings.TrimSpace(strings.TrimSuffix(errPayload, "*"))
	if base != "Error" {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("?wrap 要求 Result 的 Err 载荷为 Error*（错误链类型），实际为 '%s'", errPayload),
			stmt.Pos.Line, stmt.Pos.Column, "try_wrap_requires_error",
			"?wrap 通过 std.error.error_wrap 给 Err 加上下文；请把 Err 载荷改为 Error* 或去掉 ?wrap",
		)
		return
	}
	stmt.TryAssignTargetType = resultType // wrap 不改变 Result 类型，目标即源类型
}

// resolveTryAssignConversion 实现 L4 错误类型归一：
//   - 源/目标 Result 类型相同 → identity；
//   - 否则要求 Ok 载荷一致，且存在 fn from_<SrcErr>(e: SrcErr) -> DstErr；
//   - 找不到转换函数 → 报错并给出明确修复建议。
//
// 返回 (目标 Result 类型, 转换函数名, 是否合法)。转换函数名为空表示 identity。
func (sa *SemanticAnalyzer) resolveTryAssignConversion(srcType, dstType string, pos ast.Position) (string, string, bool) {
	if srcType == dstType {
		return dstType, "", true
	}
	srcEnum, srcArgs, srcOK := sa.resultEnumInfo(srcType)
	dstEnum, dstArgs, dstOK := sa.resultEnumInfo(dstType)
	if !srcOK || !dstOK {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf(":= 错误传播要求源类型 '%s' 与目标类型 '%s' 都是 Result enum", srcType, dstType),
			pos.Line, pos.Column, "try_assign_return_mismatch",
			"把函数返回类型改为 Result 类型，或改用显式 match 处理错误",
		)
		return "", "", false
	}
	srcOk := variantPayload(srcEnum, "Ok", srcArgs)
	dstOk := variantPayload(dstEnum, "Ok", dstArgs)
	if srcOk != dstOk {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf(":= 错误归一要求 Ok 载荷一致，源为 '%s'，目标为 '%s'", srcOk, dstOk),
			pos.Line, pos.Column, "try_assign_ok_mismatch",
			"两个 Result 的 Ok 载荷类型必须相同，只有 Err 载荷可以经 from_<Src> 转换",
		)
		return "", "", false
	}
	srcErr := variantPayload(srcEnum, "Err", srcArgs)
	dstErr := variantPayload(dstEnum, "Err", dstArgs)
	if srcErr == dstErr {
		return dstType, "", true
	}
	fnName := sa.findFromConversion(srcErr, dstErr)
	if fnName == "" {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf(":= 无法把错误类型 '%s' 归一为 '%s'：缺少转换函数", srcErr, dstErr),
			pos.Line, pos.Column, "try_assign_no_from",
			fmt.Sprintf("请定义 fn from_%s(e: %s) -> %s", tryWrapBaseName(srcErr), srcErr, dstErr),
		)
		return "", "", false
	}
	return dstType, fnName, true
}

// findFromConversion 查找用户定义的 from_<Src> 转换函数：
// 名字以 from_ 开头、第一个形参类型 == srcErr、返回类型 == dstErr。
func (sa *SemanticAnalyzer) findFromConversion(srcErr, dstErr string) string {
	if sa.program == nil {
		return ""
	}
	wantName := "from_" + tryWrapBaseName(srcErr)
	for _, stmt := range sa.program.Statements {
		fn, ok := stmt.(*ast.FunctionStatement)
		if !ok || fn.Name != wantName {
			continue
		}
		if strings.TrimSpace(fn.ReturnType) != strings.TrimSpace(dstErr) {
			continue
		}
		if len(fn.Params) == 0 || len(fn.ParamTypes) == 0 {
			continue
		}
		if strings.TrimSpace(fn.ParamTypes[0]) == strings.TrimSpace(srcErr) {
			return fn.Name
		}
	}
	return ""
}
