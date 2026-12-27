package codegen

import (
	"strings"

	"kaula/internal/ast"
)

/*
 * String 载荷所有权边界（Bug3 修复：聚合结构 String 字段双重释放）
 *
 * == 不变量 ==
 *
 * 每个 String 载荷（len>15 时的堆指针）在任何时刻**恰好一个所有者**：
 * 要么是某个局部变量（作用域出口 string_survivor_free 回收），
 * 要么是某个堆聚合实例的字段（__kaula_deepfree_T 回收），绝不同时属于两者。
 *
 * == 违反不变量的四条跨界路径（修复前全部为浅拷贝） ==
 *
 *  1. 写入：obj.field = s          —— s 的作用域出口回收 + deepfree(obj) 释放字段
 *     → 同一载荷两次 string_survivor_free（survivor slab 路径重复入垃圾箱，
 *       同一槽位可能被二次发放，见 docs/security-review-2026-10.md）；
 *  2. 读出：String v = obj.field   —— deepfree(obj) 释放字段 + v 的作用域出口回收；
 *  3. 赋值：v = obj.field          —— 同上；
 *  4. 返回：return obj.field / return param —— 调用方持有的返回值与字段/实参
 *     载荷共享，双重释放。
 *
 * == 修复口径：所有权跨界一律 clone（string_copy，SSO 感知零分配） ==
 *
 *   1. 写入 obj.field = s   → { String __tmp = string_copy(s);
 *                               string_survivor_free(obj.field);  // 释放旧自有载荷
 *                               obj.field = __tmp; }
 *      （先克隆后释放：s 即字段自身的自赋值场景也安全）
 *   2/3. 读出/赋值 v = obj.field → v = string_copy(obj.field)
 *   4. return obj.field / return s(形参) → return string_copy(...)
 *
 * 明确**不**克隆的场景（保持浅赋值，避免性能退化与泄漏）：
 *   - 右值是临时表达式（std.string.create/concat 等的返回值）：
 *     其载荷目前仅由赋值目标持有，浅赋值恰好单次释放；
 *   - 值语义 struct（栈上复合字面量）的字段：不参与 deepfree，字段与源共享
 *     载荷恰为单次释放；
 *   - String 局部变量之间的赋值/声明：由别名组（GetVarAliasGroup）去重回收。
 *
 * clone 采用 string_copy（SSO 感知：len<=15 零堆分配），因此对短字符串
 * 该修复零开销；长字符串多一次拷贝，换来确定性的单次释放。
 */

// isStringFieldType 判断 Kaula 字段类型是否为 String。
func isStringFieldType(t string) bool {
	switch t {
	case "string", "str", "String":
		return true
	}
	return false
}

// fieldIsString 查询聚合类型（class/struct）className 是否存在名为 field 的
// String 字段。非聚合、字段不存在或字段非 String 均返回 false。
func (sg *StatementGenerator) fieldIsString(className, field string) bool {
	if className == "" || field == "" || sg.codegen.typeGenerator == nil {
		return false
	}
	for _, f := range sg.codegen.typeGenerator.getClassFields(className) {
		if f != nil && f.Name == field {
			return isStringFieldType(f.Type)
		}
	}
	return false
}

// stringFieldAccessC 若 expr 是「堆聚合 String 字段读取」（obj.field 且 obj 为
// 指针类型的聚合实例），返回其 C 访问式 "obj->field"。嵌套成员（a.b.c）与
// 值语义 struct 字段（栈上、无 deepfree）均不命中，保持既有浅语义。
func (sg *StatementGenerator) stringFieldAccessC(expr ast.Expression) (string, bool) {
	ma, ok := expr.(*ast.MemberAccessExpression)
	if !ok {
		return "", false
	}
	objIdent, ok := ma.Object.(*ast.Identifier)
	if !ok {
		return "", false
	}
	if !sg.isPointerTyped(objIdent.Name) {
		return "", false
	}
	className := sg.codegen.GetSymbolType(objIdent.Name)
	if !sg.fieldIsString(className, ma.Member) {
		return "", false
	}
	return objIdent.Name + "->" + ma.Member, true
}

// stringOwnedElsewhere 判断 String 表达式的载荷是否「另有其主」——即除了本次
// 赋值目标之外，还有别处会对该载荷做结构性释放（作用域出口回收或聚合深释放）：
//   - 标识符（局部变量/形参）：作用域出口 string_survivor_free；
//   - 另一聚合的字段读取：该聚合的 __kaula_deepfree_*。
func (sg *StatementGenerator) stringOwnedElsewhere(expr ast.Expression) bool {
	if id, ok := unwrapAssignSource(expr); ok {
		return sg.isStringTyped(id.Name)
	}
	_, ok := sg.stringFieldAccessC(expr)
	return ok
}

// ownedStringSourceC 生成「另有其主」String 源的 C 读取式（标识符名或字段访问）。
func (sg *StatementGenerator) ownedStringSourceC(expr ast.Expression) (string, bool) {
	if id, ok := unwrapAssignSource(expr); ok && sg.isStringTyped(id.Name) {
		return id.Name, true
	}
	return sg.stringFieldAccessC(expr)
}

// emitCloneOnWrite 生成聚合字段写入的 clone-on-write 语句块。
// 顺序必须是「先克隆 → 再释放旧载荷 → 后写入」：src 即字段自身的自赋值
// （g.title = g.title）场景下，克隆发生在释放之前才不会读到已释放内存。
func (sg *StatementGenerator) emitCloneOnWrite(dst, src string) string {
	indent := sg.codegen.indentString()
	var b strings.Builder
	b.WriteString(indent)
	b.WriteString("{ /* clone-on-write: aggregate owns its String payload (double-free fix) */\n")
	b.WriteString(indent)
	b.WriteString("    String __kaula_field_clone = string_copy(" + src + ");\n")
	b.WriteString(indent)
	b.WriteString("    string_survivor_free(" + dst + "); /* release previous owned payload (owned solely by field) */\n")
	b.WriteString(indent)
	b.WriteString("    " + dst + " = __kaula_field_clone;\n")
	b.WriteString(indent)
	b.WriteString("}\n")
	return b.String()
}

// generateStringFieldCloneAssign 处理 String 载荷跨所有权边界的赋值语句：
//  1. obj.field = <另有其主的 String>   → clone-on-write（含释放旧自有载荷）
//  2. v = obj.field（String 局部变量）  → clone-on-read
//
// 命中返回生成的 C 语句；未命中返回 ""（调用方回退既有路径）。
func (sg *StatementGenerator) generateStringFieldCloneAssign(stmt *ast.ExpressionStatement) string {
	bin, ok := stmt.Expression.(*ast.BinaryExpression)
	if !ok || (bin.Operator != "=" && bin.Operator != "ASSIGN") {
		return ""
	}

	// 借用视图赋值（v = std.string.borrow(...)）：仅登记回收豁免标记，
	// 生成走普通赋值路径（返回 "" 不拦截）。
	if id, ok := bin.Left.(*ast.Identifier); ok && sg.isStringTyped(id.Name) {
		sg.recordStringBorrowFromAST(id.Name, bin.Right)
	}

	// Case 1: 写入堆聚合的 String 字段
	if ma, ok := bin.Left.(*ast.MemberAccessExpression); ok {
		objIdent, ok := ma.Object.(*ast.Identifier)
		if !ok || !sg.isPointerTyped(objIdent.Name) {
			return ""
		}
		className := sg.codegen.GetSymbolType(objIdent.Name)
		if !sg.fieldIsString(className, ma.Member) {
			return ""
		}
		src, ok := sg.ownedStringSourceC(bin.Right)
		if !ok {
			return "" // 临时表达式右值：浅赋值即单次释放，保持既有行为
		}
		return sg.emitCloneOnWrite(objIdent.Name+"->"+ma.Member, src)
	}

	// Case 2: String 局部变量 ← 堆聚合字段读取
	if id, ok := bin.Left.(*ast.Identifier); ok && sg.isStringTyped(id.Name) {
		if access, ok := sg.stringFieldAccessC(bin.Right); ok {
			return sg.codegen.indentString() + id.Name +
				" = string_copy(" + access + "); /* clone-on-read: local owns its own payload (double-free fix) */\n"
		}
	}
	return ""
}

// stringCloneCall 把表达式包装为 string_copy(<expr>) 调用（返回值所有权克隆）。
func (sg *StatementGenerator) stringCloneCall(expr ast.Expression) ast.Expression {
	return &ast.CallExpression{
		Function: &ast.Identifier{Name: "string_copy"},
		Args:     []ast.Expression{expr},
		Pos:      expr.GetPosition(),
	}
}

// rewriteReturnForStringOwnership 对 return 值做所有权边界改写：
//   - return obj.field（堆聚合 String 字段）；
//   - return s（String 形参——形参是借用，载荷归调用方实参所有）。
//
// 二者的载荷在函数返回后仍被原所有者（聚合 deepfree / 调用方实参作用域回收）
// 持有并释放，浅返回会让调用方返回值与原所有者共享载荷 → 双重释放。
// 改写为 return string_copy(...) 后返回值独占新克隆的载荷。
// 局部变量 return 不改写：return 路径已排除其回收（returnVarName），
// 载荷唯一所有者是调用方持有的返回值，本来就是单次释放。
func (sg *StatementGenerator) rewriteReturnForStringOwnership(stmt *ast.ReturnStatement) *ast.ReturnStatement {
	if stmt == nil || stmt.Value == nil {
		return stmt
	}
	needClone := false
	if _, ok := sg.stringFieldAccessC(stmt.Value); ok {
		needClone = true
	} else if id, ok := unwrapAssignSource(stmt.Value); ok && sg.isStringTyped(id.Name) {
		if sym := sg.codegen.GetSymbol(id.Name); sym != nil &&
			(sym.Scope == "parameter" || sym.Scope == "param") {
			needClone = true
		}
		// 借用视图返回：视图载荷归源缓冲区所有，跨函数返回必须克隆，
		// 否则调用方对返回值的结构性回收会释放仍归源所有者所有的缓冲区。
		if sg.codegen.IsBorrowedString(id.Name) {
			needClone = true
		}
	}
	if !needClone {
		return stmt
	}
	return &ast.ReturnStatement{Value: sg.stringCloneCall(stmt.Value), Pos: stmt.Pos}
}

// rewriteStringFieldReadInit 对「String 变量声明 = 堆聚合字段读取」的初始化式
// 做克隆改写（clone-on-read），返回改写后的 C 初始化代码；未命中返回 ""。
func (sg *StatementGenerator) rewriteStringFieldReadInit(value ast.Expression) string {
	access, ok := sg.stringFieldAccessC(value)
	if !ok {
		return ""
	}
	return "string_copy(" + access + ")"
}

// ---------------------------------------------------------------------------
// std.string.borrow（借用视图 / Bug2 修复：Move 与 Copy 语义的显式化）
//
// string_create(src) 是**复制**语义（载荷拷入 SSO 或新 KMM 缓冲区），返回的
// String 独占载荷——调用后释放 src 完全安全，这正是代码生成器在
// `String text = std.string.create(data)` 之后对 data 发射回收没有悬垂风险的
// 原因。string_borrow(src) 是**借用**语义（零拷贝视图）：长串直接别名源
// 缓冲区。借用视图的载荷归源缓冲区所有，因此编译器对借用视图变量**跳过**
// 结构性回收（early-free / 作用域出口的 string_survivor_free）——否则源缓冲区
// 落在 survivor 段时会被视图提前释放、源所有者再释放 → double free。
// ---------------------------------------------------------------------------

// recordStringBorrowFromAST 若声明初始值是 std.string.borrow(...)（或 string_wrap）
// 调用，把目标变量登记为借用视图；若初始值是另一借用视图标识符则传播标记
// （String w = v 与 v 同为视图，载荷都归源缓冲区）。
func (sg *StatementGenerator) recordStringBorrowFromAST(name string, expr ast.Expression) {
	if name == "" || expr == nil {
		return
	}
	// 穿透 as<T>() / 括号包装（不改变对象身份）
	if cast, ok := expr.(*ast.TypeCastExpression); ok {
		expr = cast.Expression
	}
	if paren, ok := expr.(*ast.ParenExpression); ok {
		expr = paren.Inner
	}
	switch e := expr.(type) {
	case *ast.CallExpression:
		if e.Function == nil {
			return
		}
		member := ""
		switch f := e.Function.(type) {
		case *ast.Identifier:
			member = f.Name
		case *ast.MemberAccessExpression:
			member = f.Member
		default:
			return
		}
		if member == "borrow" || member == "string_borrow" ||
			member == "wrap" || member == "string_wrap" {
			sg.codegen.MarkBorrowedString(name)
		}
	case *ast.Identifier:
		// 借用视图的局部别名传播：w 与 v 同为视图，谁都不拥有载荷
		if sg.codegen.IsBorrowedString(e.Name) {
			sg.codegen.MarkBorrowedString(name)
		}
	}
}

// declVarType 取局部变量声明的 Kaula 类型（去空白）。
func (sg *StatementGenerator) declVarType(name string) string {
	if name == "" || sg.codegen == nil {
		return ""
	}
	return strings.TrimSpace(sg.codegen.GetSymbolType(name))
}

// declIsClassTyped 目标变量声明的类型是否为 class（C 侧为指针的类句柄）。
// class 类型在 Kaula 中无 "*" 后缀，convertType 才补"*"，因此不能用
// isPointerDeclType 判定。
func (sg *StatementGenerator) declIsClassTyped(name string) bool {
	t := strings.TrimRight(sg.declVarType(name), "*")
	if t == "" {
		return false
	}
	if sg.codegen.typeGenerator != nil && sg.codegen.typeGenerator.classTypes[t] {
		return true
	}
	return sg.codegen.IsClassType(t)
}

// fnDeclReturnType 查询本地或跨文件导入函数的声明返回类型（Kaula 类型串）。
func (sg *StatementGenerator) fnDeclReturnType(fname string) string {
	if fname == "" {
		return ""
	}
	if sg.codegen.program != nil {
		if fn := sg.codegen.program.FindFunction(fname); fn != nil {
			return strings.TrimSpace(fn.ReturnType)
		}
	}
	if sg.codegen.localImportReturns != nil {
		if rt, ok := sg.codegen.localImportReturns[fname]; ok {
			return strings.TrimSpace(rt)
		}
	}
	return ""
}

// recordPointerBorrowFromAST 若指针声明的初始值是借用来源——形参（含 self）、
// 已登记的借用指针，或它们的 as<T>() / 括号包装——把目标变量标记为借用。
//
// 背景（reduction bench 暴露）：`i64* arr = as<i64*>(data)` 中 arr 只是形参
// data 的强转别名，却被作用域出口当成自有 survivor 对象
// kmm_v4_survivor_free(arr)。≤1MB 的 slab 对象是延迟回收，缺陷被掩盖；
// >1MB 的页式对象立即释放，第二次归约就读到被复用的内存。
func (sg *StatementGenerator) recordPointerBorrowFromAST(name string, expr ast.Expression) {
	if name == "" || expr == nil {
		return
	}
	for {
		if cast, ok := expr.(*ast.TypeCastExpression); ok {
			expr = cast.Expression
			continue
		}
		if paren, ok := expr.(*ast.ParenExpression); ok {
			expr = paren.Inner
			continue
		}
		break
	}
	// 聚合字段读取（`DNode* n = cur->next`）：字段归宿主所有，
	// 局部变量只是借用视图，作用域出口不得深释放整棵子树。
	switch e := expr.(type) {
	case *ast.MemberAccessExpression:
		if obj, ok := e.Object.(*ast.Identifier); ok && sg.isPointerTyped(obj.Name) {
			sg.codegen.MarkBorrowedPointer(name)
		}
		return
	case *ast.MemberExpression:
		if obj, ok := e.Object.(*ast.Identifier); ok && sg.isPointerTyped(obj.Name) {
			sg.codegen.MarkBorrowedPointer(name)
		}
		return
	case *ast.BinaryExpression:
		// 指针算术（ptr + int / int + ptr / ptr - int）派生的指针仍指向
		// 宿主内存内部，属于借用视图，作用域出口不得释放。
		if e.Operator == "+" || e.Operator == "PLUS" || e.Operator == "-" || e.Operator == "MINUS" {
			if sg.exprDerivesFromBorrowed(e.Left) || sg.exprDerivesFromBorrowed(e.Right) {
				sg.codegen.MarkBorrowedPointer(name)
			}
		}
		return
	case *ast.CallExpression:
		// 调用返回借用指针的函数（跨函数借用返回传播，default 模式）：
		// 结果指向已有内存，标记借用，作用域出口不 free、return 不 promote。
		fname := calledFuncName(e.Function)
		if sg.codegen.IsBorrowReturnFunc(fname) {
			sg.codegen.MarkBorrowedPointer(name)
			return
		}
		// class 句柄借用：class 类型变量（C 侧指针）由「返回同类的普通函数」
		// 初始化时，对象可能归模块池/全局容器所有（如 elem_at/style_at/box_at
		// 返回池内对象），局部变量只是句柄别名，深释放会回收全局池对象。
		// 构造器调用（ClassName(...) → ClassName_new）新分配对象，归本作用域，
		// 不在借用之列（fname != 目标类名 已排除构造器）。
		if sg.declIsClassTyped(name) {
			declT := sg.declVarType(name)
			if fname != declT &&
				strings.TrimRight(sg.fnDeclReturnType(fname), "*") == declT {
				sg.codegen.MarkBorrowedPointer(name)
			}
		}
		return
	case *ast.IndexExpression:
		// 数组元素读取（G_POOL[h] / arr[i]）：元素对象归数组所有，局部变量
		// 只是指向数组元素的句柄别名，作用域出口不得深释放 / survivor_free。
		if sg.declIsClassTyped(name) || sg.isPointerTyped(name) {
			sg.codegen.MarkBorrowedPointer(name)
		}
		return
	}
	id, ok := expr.(*ast.Identifier)
	if !ok {
		return
	}
	if id.Name == "self" || sg.codegen.IsBorrowedPointer(id.Name) {
		sg.codegen.MarkBorrowedPointer(name)
		return
	}
	if sym := sg.codegen.GetSymbol(id.Name); sym != nil && sym.Scope == "parameter" {
		sg.codegen.MarkBorrowedPointer(name)
	}
}

// exprDerivesFromBorrowed 判断表达式是否派生自借用指针——形参（含 self）、
// 已登记的借用指针，或它们的成员访问 / 指针算术 / 强转 / 括号包装。
// 与 recordPointerBorrowFromAST 的"借用来源"判定保持一致，但递归穿透
// 二元表达式，用于把 `as<T*>(ptr + offset)` 这类指针算术派生的指针
// 同样标记为借用，避免作用域出口错误释放指向宿主内存内部的指针。
func (sg *StatementGenerator) exprDerivesFromBorrowed(expr ast.Expression) bool {
	if expr == nil {
		return false
	}
	switch e := expr.(type) {
	case *ast.TypeCastExpression:
		return sg.exprDerivesFromBorrowed(e.Expression)
	case *ast.ParenExpression:
		return sg.exprDerivesFromBorrowed(e.Inner)
	case *ast.BinaryExpression:
		return sg.exprDerivesFromBorrowed(e.Left) || sg.exprDerivesFromBorrowed(e.Right)
	case *ast.MemberAccessExpression:
		if obj, ok := e.Object.(*ast.Identifier); ok && sg.isPointerTyped(obj.Name) {
			return true
		}
		return sg.exprDerivesFromBorrowed(e.Object)
	case *ast.MemberExpression:
		if obj, ok := e.Object.(*ast.Identifier); ok && sg.isPointerTyped(obj.Name) {
			return true
		}
		return sg.exprDerivesFromBorrowed(e.Object)
	case *ast.Identifier:
		if e.Name == "self" || sg.codegen.IsBorrowedPointer(e.Name) {
			return true
		}
		if sym := sg.codegen.GetSymbol(e.Name); sym != nil && sym.Scope == "parameter" {
			return true
		}
		return false
	default:
		return false
	}
}
