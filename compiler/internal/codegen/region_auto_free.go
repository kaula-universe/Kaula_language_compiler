package codegen

import (
	"fmt"
	"os"
	"strings"

	"kaula/internal/ast"
	"kaula/internal/symbol"
)

/*
 * V5 region 自动配对回收（auto region pairing）。
 *
 * 此前 `kmm5_region_new` 必须与 `kmm5_region_free` 手动配对：漏写 free 就是
 * 永久泄漏（region 是独立 malloc 后端，V4 的 scope_pop/survivor_free 对它
 * 全部无效——survivor_free 只作用于 V4 survivor 段）。本文件让编译器在
 * 「region 句柄变量离开其声明作用域」时自动发射 `kmm5_region_free(v);
 * v = NULL;`，实现 new/free 自动配对。
 *
 * == 所有权契约（与既有行为零冲突） ==
 *
 * 1. 用户在同一函数内显式调用过 `kmm5_region_free(v)` → v 保持现状
 *    （用户手动管理），绝不自动回收（杜绝 double free）。
 * 2. v 的句柄或 region 内存（kmm5_alloc_in / region-return 函数的接收者）
 *    发生以下任一逃逸 → 不自动回收（交给用户/所有权规则处理）：
 *      - 出现在 return 表达式中（返回句柄或 region 内存）；
 *      - 出现在赋值（= 及复合赋值）两侧（别名拷贝 / 写穿容器 / 覆盖句柄）；
 *      - 传给「直接或传递调用 kmm5_region_free 的函数」（可能被被调方回收）；
 *      - 被嵌套函数/lambda 捕获引用（生命周期可能超出本作用域）；
 *      - spawn 实参（跨线程）。
 *    除上述外的传参一律视为**借用**（如 bottomUpTree(depth, region)），
 *    借用不妨碍自动回收——这是 region 模型的核心用法。
 * 3. region 内存指针（alloc_in 接收者）逃逸同样阻止其所属 region 的自动回收：
 *    region 句柄本身没逃、但指向 region 内部的指针逃了，作用域出口回收 region
 *    会造成外部悬垂。
 * 4. 同名重复声明（遮蔽）→ 不自动回收（名字歧义，保守让路）。
 * 5. 仅限普通 fn（含嵌套 fn）的局部变量：全局/静态/conc fn/lambda/
 *    类方法构造函数内的 region 变量不参与自动回收（保持手动配对语义）。
 *
 * == 发射时机 ==
 *
 *   - 作用域出口：generateSurvivorFreeForScope（if/else/while/for/block/
 *     switch/函数体的既有钩子点），只回收登记在**当前作用域**的变量；
 *   - return：generateSurvivorFreeForReturn 沿作用域链逐层回收
 *     （复用 survivorStopScope 函数边界，嵌套函数不越界）；
 *   - break / continue：沿作用域链回收至最近的循环/switch 作用域（含），
 *     循环外的变量不动（break 之后仍然存活）。
 *
 * 所有发射点都是单遍生成中的不同代码路径，回收时同步注销登记，
 * 直线执行不存在 double free；kmm5_region_free(NULL) 本身是安全 no-op
 * （src/kmm5.c），加上 `if (v != NULL)` 双保险。
 */

/*
 * == 函数级预扫描（PlanRegionAutoFree） ==
 *
 * 单遍 AST 遍历收集四类信息：
 *   cand        region_new 接收者（自动回收候选）
 *   depRegion   region 内存接收者（alloc_in / region-return fn）→ 所属句柄
 *   userFreed   显式 kmm5_region_free 的句柄（保持手动管理）
 *   escaped     逃逸的候选/依赖（连带阻止其 region 的自动回收）
 */

type regionPlanScan struct {
	cg         *CodeGenerator
	cand       map[string]bool
	depRegion  map[string]string // region 内存接收者 → 所属 region 句柄变量
	declCounts map[string]int
	userFreed  map[string]bool
	escaped    map[string]bool
}

func (ps *regionPlanScan) isOwned(name string) bool {
	return ps.cand[name] || ps.depRegion[name] != ""
}

func (ps *regionPlanScan) escape(name string) {
	if name == "" {
		return
	}
	ps.escaped[name] = true
	// region 内存逃逸 → 其所属 region 不得自动回收
	if region := ps.depRegion[name]; region != "" {
		ps.escaped[region] = true
	}
}

func (ps *regionPlanScan) walkStmts(stmts []ast.Statement) {
	for _, s := range stmts {
		ps.walkStmt(s)
	}
}

// callInfo 解析表达式的顶层调用：剥 Paren/TypeCast 包装，返回被调名与实参。
func (ps *regionPlanScan) callInfo(expr ast.Expression) (string, []ast.Expression, bool) {
	for i := 0; i < 8 && expr != nil; i++ {
		switch e := expr.(type) {
		case *ast.ParenExpression:
			expr = e.Inner
			continue
		case *ast.TypeCastExpression:
			expr = e.Expression
			continue
		case *ast.CallExpression:
			if e == nil {
				return "", nil, false
			}
			name := ""
			switch fn := e.Function.(type) {
			case *ast.Identifier:
				name = fn.Name
			case *ast.MemberExpression:
				name = fn.Member
			case *ast.MemberAccessExpression:
				name = fn.Member
			}
			return name, e.Args, name != ""
		default:
			return "", nil, false
		}
	}
	return "", nil, false
}

// exprRefs 递归收集表达式中的全部标识符引用（含 lambda/spawn 内部，保守取并集）。
func (ps *regionPlanScan) exprRefs(expr ast.Expression, out map[string]bool) {
	if expr == nil || out == nil {
		return
	}
	switch e := expr.(type) {
	case *ast.Identifier:
		if e.Name != "" {
			out[e.Name] = true
		}
	case *ast.BinaryExpression:
		ps.exprRefs(e.Left, out)
		ps.exprRefs(e.Right, out)
	case *ast.CallExpression:
		ps.exprRefs(e.Function, out)
		for _, arg := range e.Args {
			ps.exprRefs(arg, out)
		}
	case *ast.SpawnExpression:
		ps.exprRefs(e.Function, out)
		for _, arg := range e.Args {
			ps.exprRefs(arg, out)
		}
	case *ast.AwaitExpression:
		ps.exprRefs(e.Handle, out)
	case *ast.IndexExpression:
		ps.exprRefs(e.Object, out)
		ps.exprRefs(e.Index, out)
	case *ast.MemberAccessExpression:
		ps.exprRefs(e.Object, out)
	case *ast.MemberExpression:
		ps.exprRefs(e.Object, out)
	case *ast.UnaryExpression:
		ps.exprRefs(e.Right, out)
	case *ast.PrefixCallExpression:
		for _, param := range e.Params {
			ps.exprRefs(param, out)
		}
		for _, va := range e.VarArgs {
			ps.exprRefs(va, out)
		}
	case *ast.TypeCastExpression:
		ps.exprRefs(e.Expression, out)
	case *ast.ParenExpression:
		ps.exprRefs(e.Inner, out)
	case *ast.ConditionalExpression:
		ps.exprRefs(e.Condition, out)
		ps.exprRefs(e.TrueExpr, out)
		ps.exprRefs(e.FalseExpr, out)
	case *ast.LambdaExpression:
		for _, bodyStmt := range e.Body {
			ps.stmtRefs(bodyStmt, out)
		}
	case *ast.ArrayLiteral:
		for _, elem := range e.Elements {
			ps.exprRefs(elem, out)
		}
	}
}

// stmtRefs 语句级的保守引用收集（lambda/嵌套 fn 捕获检查用）。
func (ps *regionPlanScan) stmtRefs(stmt ast.Statement, out map[string]bool) {
	if stmt == nil || out == nil {
		return
	}
	switch s := stmt.(type) {
	case *ast.VariableDeclaration:
		for _, d := range s.AllDeclarators() {
			if d.Name != "" {
				out[d.Name] = true
			}
			ps.exprRefs(d.Value, out)
		}
	case *ast.ExpressionStatement:
		ps.exprRefs(s.Expression, out)
	case *ast.ReturnStatement:
		ps.exprRefs(s.Value, out)
	case *ast.IfStatement:
		ps.exprRefs(s.Condition, out)
		ps.walkBodyRefs(s.Body, out)
		ps.walkBodyRefs(s.Else, out)
	case *ast.WhileStatement:
		ps.exprRefs(s.Condition, out)
		ps.walkBodyRefs(s.Body, out)
	case *ast.ForStatement:
		ps.stmtRefs(s.Init, out)
		ps.exprRefs(s.Condition, out)
		ps.stmtRefs(s.Update, out)
		ps.walkBodyRefs(s.Body, out)
	case *ast.ForInStatement:
		ps.exprRefs(s.Iterable, out)
		ps.walkBodyRefs(s.Body, out)
	case *ast.BlockStatement:
		ps.walkBodyRefs(s.Statements, out)
	case *ast.CallStatement:
		ps.exprRefs(s.Target, out)
		ps.walkBodyRefs(s.Body, out)
	default:
		// 其余语句类型（yield/release/spend 等）保守跳过：
		// 捕获检查只用它判定「lambda/嵌套 fn 是否引用了候选」，
		// 漏掉极冷门语句类型的最坏后果是多一次自动回收——而那种
		// 语句内部引用候选本身就会走 escape 路径。
	}
}

func (ps *regionPlanScan) walkBodyRefs(stmts []ast.Statement, out map[string]bool) {
	for _, s := range stmts {
		ps.stmtRefs(s, out)
	}
}

func (ps *regionPlanScan) refsIn(expr ast.Expression) map[string]bool {
	out := make(map[string]bool)
	ps.exprRefs(expr, out)
	return out
}

// walkCallsInExpr 递归遍历表达式中的所有调用点，按被调方判定借用/逃逸。
// 调用名白名单（借用）：kmm5_alloc_in / kmm5_region_usage / kmm5_size_of。
// 其余用户函数：仅当其直接或传递调用 kmm5_region_free 时视为逃逸；
// extern/std/其他调用一律视为借用（与显式 region_free 的现状语义一致，
// 保证 bottomUpTree(depth, region) 这类核心用法能自动回收）。
func (ps *regionPlanScan) walkCallsInExpr(expr ast.Expression) {
	if expr == nil {
		return
	}
	switch e := expr.(type) {
	case *ast.CallExpression:
		name, args, ok := ps.callInfo(e)
		if ok {
			argRefs := make(map[string]bool)
			for _, arg := range args {
				ps.exprRefs(arg, argRefs)
			}
			switch name {
			case "kmm5_region_free":
				// 显式回收：句柄 → 手动管理；依赖指针 → 阻止其 region 自动回收
				for r := range argRefs {
					if ps.cand[r] {
						ps.userFreed[r] = true
					} else if ps.depRegion[r] != "" {
						ps.escape(r)
					}
				}
			case "kmm5_alloc_in", "kmm5_region_usage", "kmm5_size_of":
				// 借用白名单
			default:
				if ps.cg.userFuncNames[name] && ps.cg.regionFreeFuncs[name] {
					for r := range argRefs {
						ps.escape(r)
					}
				}
			}
		}
		for _, arg := range e.Args {
			ps.walkCallsInExpr(arg)
		}
	case *ast.SpawnExpression:
		// 跨线程：候选/依赖实参一律视为逃逸
		argRefs := make(map[string]bool)
		for _, arg := range e.Args {
			ps.exprRefs(arg, argRefs)
		}
		for r := range argRefs {
			ps.escape(r)
		}
		for _, arg := range e.Args {
			ps.walkCallsInExpr(arg)
		}
	case *ast.BinaryExpression:
		ps.walkCallsInExpr(e.Left)
		ps.walkCallsInExpr(e.Right)
	case *ast.IndexExpression:
		ps.walkCallsInExpr(e.Object)
		ps.walkCallsInExpr(e.Index)
	case *ast.MemberAccessExpression:
		ps.walkCallsInExpr(e.Object)
	case *ast.MemberExpression:
		ps.walkCallsInExpr(e.Object)
	case *ast.UnaryExpression:
		ps.walkCallsInExpr(e.Right)
	case *ast.TypeCastExpression:
		ps.walkCallsInExpr(e.Expression)
	case *ast.ParenExpression:
		ps.walkCallsInExpr(e.Inner)
	case *ast.ConditionalExpression:
		ps.walkCallsInExpr(e.Condition)
		ps.walkCallsInExpr(e.TrueExpr)
		ps.walkCallsInExpr(e.FalseExpr)
	case *ast.ArrayLiteral:
		for _, elem := range e.Elements {
			ps.walkCallsInExpr(elem)
		}
	case *ast.AwaitExpression:
		ps.walkCallsInExpr(e.Handle)
	case *ast.LambdaExpression:
		// lambda 体内对候选/依赖的任何引用 → 逃逸（生命周期可能超出本作用域）
		lambdaRefs := make(map[string]bool)
		for _, bodyStmt := range e.Body {
			ps.stmtRefs(bodyStmt, lambdaRefs)
		}
		for r := range lambdaRefs {
			ps.escape(r)
		}
	case *ast.PrefixCallExpression:
		for _, param := range e.Params {
			ps.walkCallsInExpr(param)
		}
		for _, va := range e.VarArgs {
			ps.walkCallsInExpr(va)
		}
	}
}

// escapeCondRefs 条件/迭代对象等「只读位置」：只有调用点可能构成逃逸
// （裸引用句柄只是读值），交给 walkCallsInExpr 判定。
func (ps *regionPlanScan) escapeCondRefs(expr ast.Expression) {
	ps.walkCallsInExpr(expr)
}

// rootOwnedRef 返回表达式最左根标识符（穿透 Paren/TypeCast/成员/下标链），
// 根是候选/依赖时返回其名字。
func (ps *regionPlanScan) rootOwnedRef(expr ast.Expression) string {
	for i := 0; i < 16 && expr != nil; i++ {
		switch e := expr.(type) {
		case *ast.Identifier:
			if ps.isOwned(e.Name) {
				return e.Name
			}
			return ""
		case *ast.MemberAccessExpression:
			expr = e.Object
		case *ast.MemberExpression:
			expr = e.Object
		case *ast.IndexExpression:
			expr = e.Object
		case *ast.ParenExpression:
			expr = e.Inner
		case *ast.TypeCastExpression:
			expr = e.Expression
		default:
			return ""
		}
	}
	return ""
}

// isPointerContext 判定接收上下文（声明类型 / 赋值目标类型）是否为指针形态。
// 只有指针语境下「读出依赖指针的成员/元素」才可能把 region 内存指针带出
// region（别名外泄）；数值语境（total + p[0]）拷贝的是标量值，不构成逃逸。
func (ps *regionPlanScan) isPointerContext(typeName string) bool {
	t := strings.TrimSpace(typeName)
	if t == "" {
		return false
	}
	if strings.HasSuffix(t, "*") || strings.HasSuffix(t, "]") {
		return true
	}
	return t == "string" || t == "str"
}

// bareAliasRefs 收集表达式中「拷贝位置」上的候选/依赖引用（别名外泄）：
//   - 裸标识符（可被 Paren/TypeCast/条件/逻辑包裹）——句柄或 region 指针本体被拷贝；
//   - 取址（&p）——地址外泄；
//   - 指针语境下以候选/依赖为根的成员/下标读取——读出的指针可能指向 region 内存。
// 调用实参、纯数值/布尔运算、成员/下标的非根部分不在此列（由调用点/语境判定）。
func (ps *regionPlanScan) bareAliasRefs(expr ast.Expression, ctxPointer bool, out map[string]bool) {
	if expr == nil {
		return
	}
	switch e := expr.(type) {
	case *ast.Identifier:
		if ps.isOwned(e.Name) {
			out[e.Name] = true
		}
	case *ast.ParenExpression:
		ps.bareAliasRefs(e.Inner, ctxPointer, out)
	case *ast.TypeCastExpression:
		ps.bareAliasRefs(e.Expression, ctxPointer, out)
	case *ast.UnaryExpression:
		if e.Operator == "&" {
			// 取址：操作数内所有候选/依赖引用全部视为外泄
			for r := range ps.refsIn(e.Right) {
				if ps.isOwned(r) {
					out[r] = true
				}
			}
			return
		}
		ps.bareAliasRefs(e.Right, ctxPointer, out)
	case *ast.ConditionalExpression:
		ps.bareAliasRefs(e.TrueExpr, ctxPointer, out)
		ps.bareAliasRefs(e.FalseExpr, ctxPointer, out)
	case *ast.BinaryExpression:
		ps.bareAliasRefs(e.Left, ctxPointer, out)
		ps.bareAliasRefs(e.Right, ctxPointer, out)
	case *ast.IndexExpression:
		if root := ps.rootOwnedRef(e); root != "" && ctxPointer {
			out[root] = true
		}
		ps.bareAliasRefs(e.Index, false, out)
	case *ast.MemberAccessExpression:
		if root := ps.rootOwnedRef(e); root != "" && ctxPointer {
			out[root] = true
		}
	case *ast.MemberExpression:
		if root := ps.rootOwnedRef(e); root != "" && ctxPointer {
			out[root] = true
		}
	case *ast.ArrayLiteral:
		for _, elem := range e.Elements {
			ps.bareAliasRefs(elem, ctxPointer, out)
		}
	}
}

// assignWalk 赋值语句（= 及复合赋值）：
//   - 赋值目标是候选/依赖本身（裸标识符）→ 覆盖句柄，逃逸；
//   - RHS 恰为 alloc_in / region-return 调用 → region 实参借用、接收者登记依赖；
//   - 写入以候选/依赖为根的成员/下标（n.left = l）→ 写入 region 内部，不逃逸；
//   - 其余：按拷贝位置 + 指针语境收集别名外泄；调用点交给 walkCallsInExpr。
func (ps *regionPlanScan) assignWalk(expr ast.Expression) {
	be, ok := expr.(*ast.BinaryExpression)
	if !ok || be == nil {
		ps.walkCallsInExpr(expr)
		return
	}
	if !isRegionAssignOp(be.Operator) {
		ps.walkCallsInExpr(be.Left)
		ps.walkCallsInExpr(be.Right)
		return
	}
	// 赋值目标本身是候选/依赖（裸标识符）→ 覆盖句柄，逃逸
	if id, isID := unwrapRegionExpr(be.Left).(*ast.Identifier); isID && ps.isOwned(id.Name) {
		ps.escape(id.Name)
	}
	// 写入 region 内部（n.left = l / p[0] = v）：目标根是候选/依赖 → 不逃逸
	writeIntoRegion := ps.rootOwnedRef(be.Left) != ""
	// RHS 恰为 alloc_in / region-return 调用 → 接收者登记为依赖（借用）
	if name, args, ok := ps.callInfo(be.Right); ok &&
		(name == "kmm5_alloc_in" || ps.cg.IsRegionReturnFunc(name)) {
		regionArg := ""
		for _, arg := range args {
			if id, isID := arg.(*ast.Identifier); isID && ps.cand[id.Name] {
				regionArg = id.Name
				break
			}
		}
		if id, isID := unwrapRegionExpr(be.Left).(*ast.Identifier); isID && !ps.isOwned(id.Name) {
			if regionArg != "" {
				ps.depRegion[id.Name] = regionArg
			}
			ps.walkCallsInExpr(be.Left)
			ps.walkCallsInExpr(be.Right)
			return
		}
	}
	if !writeIntoRegion {
		// 接收语境是否为指针：裸标识符目标查符号类型，容器写不构成指针拷贝
		ctxPointer := false
		if id, isID := unwrapRegionExpr(be.Left).(*ast.Identifier); isID {
			ctxPointer = ps.isPointerContext(ps.cg.GetSymbolType(id.Name))
		}
		alias := make(map[string]bool)
		ps.bareAliasRefs(be.Right, ctxPointer, alias)
		for r := range alias {
			ps.escape(r)
		}
	}
	ps.walkCallsInExpr(be.Left)
	ps.walkCallsInExpr(be.Right)
}

func unwrapRegionExpr(expr ast.Expression) ast.Expression {
	for i := 0; i < 8 && expr != nil; i++ {
		switch e := expr.(type) {
		case *ast.ParenExpression:
			expr = e.Inner
		case *ast.TypeCastExpression:
			expr = e.Expression
		default:
			return expr
		}
	}
	return expr
}

func (ps *regionPlanScan) walkStmt(stmt ast.Statement) {
	if stmt == nil {
		return
	}
	switch s := stmt.(type) {
	case *ast.VariableDeclaration:
		for _, d := range s.AllDeclarators() {
			if d.Name != "" {
				ps.declCounts[d.Name]++
			}
			if d.Value == nil {
				continue
			}
			if name, args, ok := ps.callInfo(d.Value); ok {
				switch {
				case name == "kmm5_region_new":
					ps.cand[d.Name] = true
					continue
				case name == "kmm5_alloc_in" || ps.cg.IsRegionReturnFunc(name):
					// region 内存接收者：登记依赖（region 实参借用）
					for _, arg := range args {
						if id, isID := arg.(*ast.Identifier); isID && ps.cand[id.Name] {
							ps.depRegion[d.Name] = id.Name
							break
						}
					}
					for _, arg := range args {
						ps.walkCallsInExpr(arg)
					}
					continue
				}
			}
			// 其他初始化：按拷贝位置 + 指针语境收集别名外泄；调用点另行判定。
			// （`i64 c = itemCheck(a)` 这类把依赖指针传给只读调用的常见形态
			//   不构成逃逸，交给 walkCallsInExpr 按 regionFreeFuncs 白名单判定。）
			alias := make(map[string]bool)
			ps.bareAliasRefs(d.Value, ps.isPointerContext(d.Type), alias)
			for r := range alias {
				ps.escape(r)
			}
			ps.walkCallsInExpr(d.Value)
		}
	case *ast.ExpressionStatement:
		ps.assignWalk(s.Expression)
	case *ast.ReturnStatement:
		for r := range ps.refsIn(s.Value) {
			ps.escape(r)
		}
		ps.walkCallsInExpr(s.Value)
	case *ast.IfStatement:
		ps.escapeCondRefs(s.Condition)
		ps.walkStmts(s.Body)
		ps.walkStmts(s.Else)
	case *ast.WhileStatement:
		ps.escapeCondRefs(s.Condition)
		ps.walkStmts(s.Body)
	case *ast.ForStatement:
		ps.walkStmt(s.Init)
		ps.escapeCondRefs(s.Condition)
		ps.walkStmt(s.Update)
		ps.walkStmts(s.Body)
	case *ast.ForInStatement:
		ps.escapeCondRefs(s.Iterable)
		ps.walkStmts(s.Body)
	case *ast.BlockStatement:
		ps.walkStmts(s.Statements)
	case *ast.SwitchStatement:
		ps.escapeCondRefs(s.Scrutinee)
		for _, c := range s.Cases {
			for _, v := range c.Values {
				ps.escapeCondRefs(v)
			}
			ps.walkStmts(c.Body)
		}
		ps.walkStmts(s.Default)
	case *ast.CallStatement:
		ps.assignWalk(s.Target)
		ps.walkStmts(s.Body)
	case *ast.NonLocalStatement:
		for r := range ps.refsIn(s.Value) {
			ps.escape(r)
		}
		ps.walkCallsInExpr(s.Value)
	case *ast.FunctionStatement:
		// 嵌套 fn：不收集自己的候选（生成期另有预扫描），
		// 但其体内对外层候选/依赖的引用 → 外层逃逸（捕获生命周期外延）
		nestedRefs := make(map[string]bool)
		ps.walkBodyRefs(s.Body, nestedRefs)
		for r := range nestedRefs {
			ps.escape(r)
		}
	default:
		// 其余语句（yield/release/spend/extract 等）保守跳过：
		// 这些语句类型里持有 region 句柄的形态极其罕见，
		// 漏判的最坏后果是该 region 保持现状（手动配对），不会引入错误回收。
	}
}

// ResetRegionAutoState 清空 region 自动回收的 per-function 状态。
func (cg *CodeGenerator) ResetRegionAutoState() {
	cg.regionAutoVars = nil
	cg.regionAutoScopes = nil
	cg.regionAutoOrder = nil
}

// PlanRegionAutoFree 函数级预扫描：判定哪些 region_new 接收者可以自动配对回收。
// 必须在函数体生成前调用（声明生成时按本集合登记作用域）。
// 判定失败的变量（显式 free / 逃逸 / 遮蔽）保持现状：用户手动管理，绝不误回收。
func (cg *CodeGenerator) PlanRegionAutoFree(body []ast.Statement) {
	cg.ResetRegionAutoState()
	if len(body) == 0 {
		return
	}
	ps := &regionPlanScan{
		cg:         cg,
		cand:       make(map[string]bool),
		depRegion:  make(map[string]string),
		declCounts: make(map[string]int),
		userFreed:  make(map[string]bool),
		escaped:    make(map[string]bool),
	}
	ps.walkStmts(body)
	// 遮蔽：同名声明多次出现 → 名字歧义，保守放弃自动回收
	for name := range ps.cand {
		if ps.declCounts[name] > 1 {
			ps.escaped[name] = true
		}
	}
	auto := make(map[string]bool)
	for name := range ps.cand {
		if ps.userFreed[name] || ps.escaped[name] {
			continue
		}
		auto[name] = true
	}
	if len(auto) > 0 {
		cg.regionAutoVars = auto
	}
	if os.Getenv("KAULA_DEBUG_REGION_AUTO") != "" {
		fmt.Fprintf(os.Stderr, "[REGION-AUTO] plan: cand=%v dep=%v freed=%v escaped=%v auto=%v\n",
			ps.cand, ps.depRegion, ps.userFreed, ps.escaped, auto)
	}
}

// isRegionAssignOp 判断二元运算符是否为赋值类运算符（与 sema 口径一致）。
func isRegionAssignOp(op string) bool {
	switch op {
	case "=", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "<<=", ">>=":
		return true
	}
	return false
}

// registerRegionAutoVar 声明生成期登记：变量名在自动回收集合内时，
// 记录其声明作用域与声明顺序（供作用域出口/return/break 发射与注销）。
// 由 RecordVarOriginFromAST 的 kmm5_region_new 分支调用（所有声明路径共用）。
func (cg *CodeGenerator) registerRegionAutoVar(name string) {
	if name == "" || !cg.regionAutoVars[name] {
		return
	}
	scope := cg.currentScope
	if scope == nil {
		return
	}
	// 全局/形参/静态：生命周期归模块或调用方，绝不自动回收。
	// 注意 main 的局部变量也登记在根符号表上（main 专用生成路径不 EnterScope），
	// 因此按 Symbol.Scope 字段判定，而不是按符号表是否为根判定。
	if sym := scope.GetLocalSymbol(name); sym != nil && sym.Scope != "local" {
		return
	}
	if cg.regionAutoScopes == nil {
		cg.regionAutoScopes = make(map[string]*symbol.SymbolTable)
	}
	if cg.regionAutoOrder == nil {
		cg.regionAutoOrder = make(map[*symbol.SymbolTable][]string)
	}
	if _, dup := cg.regionAutoScopes[name]; dup {
		return // 同名已登记（遮蔽场景已在预扫描排除，此处防御）
	}
	cg.regionAutoScopes[name] = scope
	cg.regionAutoOrder[scope] = append(cg.regionAutoOrder[scope], name)
}

// emitRegionAutoFreeForScope 发射「当前作用域」登记的 region 自动回收代码
// （逆声明序）。keepRegistration=false 时同步注销登记——用于作用域出口钩子
// （防御同一直线路径上的重复发射）；true 时保留登记——用于 return/break/
// continue 路径（这些路径与其后同作用域的出口钩子在执行上互斥：跳转语句
// 之后的钩子文本不可达，钩子必须照常发射给**不走跳转**的路径）。
func (cg *CodeGenerator) emitRegionAutoFreeForScope(scope *symbol.SymbolTable, keepRegistration bool) string {
	// #[no_kmm]：region 自动配对回收是编译器插入的 KMM 生命周期代码
	// （kmm5_region_free），本函数内一律不发射；region 句柄的生命周期
	// 交回给调用者显式管理。
	if cg.IsFuncNoKMM() {
		return ""
	}
	if scope == nil || len(cg.regionAutoOrder) == 0 {
		return ""
	}
	names := cg.regionAutoOrder[scope]
	if len(names) == 0 {
		return ""
	}
	var b strings.Builder
	indent := cg.indentString()
	for i := len(names) - 1; i >= 0; i-- {
		name := names[i]
		if cg.regionAutoScopes[name] != scope {
			continue
		}
		b.WriteString(indent)
		b.WriteString("if (" + name + " != NULL) { kmm5_region_free(" + name + "); } /* region: auto paired reclaim */\n")
		b.WriteString(indent + name + " = NULL;\n")
		if !keepRegistration {
			delete(cg.regionAutoScopes, name)
		}
	}
	if !keepRegistration {
		delete(cg.regionAutoOrder, scope)
	}
	return b.String()
}

// emitRegionAutoFreeChain 沿作用域链由内向外发射自动回收（保留登记，
// 跳转语句之后的出口钩子文本与跳转路径互斥，登记必须留给常规路径）。
// chainStop(scope) 为 true 时在发射完该作用域后停止（含该作用域）；
// 到达函数边界（survivorStopScope，嵌套函数不越界）时自动停止。
func (cg *CodeGenerator) emitRegionAutoFreeChain(chainStop func(*symbol.SymbolTable) bool) string {
	if len(cg.regionAutoScopes) == 0 {
		return ""
	}
	var b strings.Builder
	for scope := cg.currentScope; scope != nil && scope != cg.survivorStopScope; scope = scope.GetParent() {
		b.WriteString(cg.emitRegionAutoFreeForScope(scope, true))
		if chainStop != nil && chainStop(scope) {
			break
		}
	}
	return b.String()
}

// isRegionLoopBoundaryScope 循环/switch 作用域：break/continue 的回收边界（含）。
func isRegionLoopBoundaryScope(scope *symbol.SymbolTable) bool {
	if scope == nil {
		return false
	}
	switch scope.GetScopeName() {
	case "while_body", "forin_body", "forrange_body", "switch_case":
		return true
	}
	return false
}

/*
 * == 程序级预扫描（ScanRegionOwnership） ==
 *
 * 在 Generate 入口（AST 展平后、任何函数体生成前）调用一次，计算两张表：
 *
 * regionFreeFuncs（不动点）:
 *   直接调用 kmm5_region_free，或（传递）调用了其他会回收 region 的用户函数。
 *   候选 region 句柄传给集合内的函数视为逃逸——被调方可能把 region 收掉，
 *   调用方再自动回收就是 double free。
 *
 * regionReturnFuncs（不动点，静态版 MarkRegionReturnFunc）:
 *   返回值是 region 内存（kmm5_alloc_in 结果、region 内存声明、或调用其他
 *   region-return 函数的结果）的函数。静态标记让「被调方定义在调用方之后」
 *   的前向引用也生效（此前只有生成到该函数体时才标记，正向引用会漏）。
 */
type regionFnInfo struct {
	freesRegion bool              // 函数体内直接调用 kmm5_region_free
	calls       map[string]bool   // 调用的用户函数名集合
	returnRefs  map[string]bool   // return 表达式引用的局部标识符
	returnCalls map[string]bool   // return 表达式调用的函数名
	declCallees map[string]string // 局部声明名 → 初始化调用的被调名（alloc_in/其他）
}

// ScanRegionOwnership 程序级 region 所有权预扫描。幂等（同一 CodeGenerator
// 只扫一次）；program 为 nil 时跳过。
func (cg *CodeGenerator) ScanRegionOwnership(program *ast.Program) {
	if program == nil || cg.regionOwnershipScanned {
		return
	}
	cg.regionOwnershipScanned = true

	infos := make(map[string]*regionFnInfo)
	// 嵌套函数与顶层函数统一收集（同名以最后出现为准，与既有 UserFuncCName 口径一致）
	var collect func(fn *ast.FunctionStatement)
	collect = func(fn *ast.FunctionStatement) {
		if fn == nil || fn.Name == "" {
			return
		}
		info := cg.collectRegionFnInfo(fn)
		// 与外层同名信息合并（前缀函数/泛型实例等场景可能出现同名定义）
		if prev, ok := infos[fn.Name]; ok {
			mergeRegionFnInfo(prev, info)
			return
		}
		infos[fn.Name] = info
		// 递归收集嵌套函数（嵌套 fn 的调用面归入自身条目）
		for _, stmt := range fn.Body {
			if nested, ok := stmt.(*ast.FunctionStatement); ok {
				collect(nested)
			}
		}
	}
	program.Traverse(func(n ast.Node) {
		if fn, ok := n.(*ast.FunctionStatement); ok {
			collect(fn)
		}
	})

	// 不动点 1：regionFreeFuncs = 直接 free ∪ 调用了集合内函数
	free := make(map[string]bool)
	changed := true
	for changed {
		changed = false
		for name, info := range infos {
			if free[name] {
				continue
			}
			f := info.freesRegion
			for callee := range info.calls {
				if free[callee] {
					f = true
					break
				}
			}
			if f {
				free[name] = true
				changed = true
			}
		}
	}
	cg.regionFreeFuncs = free

	// 不动点 2：regionReturnFuncs = return 含 alloc_in ∪ return 引用
	// region 内存声明 ∪ return 调用了集合内函数
	returns := make(map[string]bool)
	changed = true
	for changed {
		changed = false
		for name, info := range infos {
			if returns[name] {
				continue
			}
			rr := false
			for ident := range info.returnRefs {
				if callee, isDecl := info.declCallees[ident]; isDecl {
					if callee == "kmm5_alloc_in" || returns[callee] {
						rr = true
						break
					}
				}
			}
			if !rr {
				for callee := range info.returnCalls {
					if callee == "kmm5_alloc_in" || returns[callee] {
						rr = true
						break
					}
				}
			}
			if rr {
				returns[name] = true
				changed = true
			}
		}
	}
	for name := range returns {
		cg.MarkRegionReturnFunc(name)
	}
}

func mergeRegionFnInfo(dst, src *regionFnInfo) {
	if dst == nil || src == nil {
		return
	}
	dst.freesRegion = dst.freesRegion || src.freesRegion
	for k := range src.calls {
		dst.calls[k] = true
	}
	for k := range src.returnRefs {
		dst.returnRefs[k] = true
	}
	for k := range src.returnCalls {
		dst.returnCalls[k] = true
	}
	for k, v := range src.declCallees {
		dst.declCallees[k] = v
	}
}

// collectRegionFnInfo 单函数 AST 扫描（不进入嵌套 fn 体——它们各自有条目）。
func (cg *CodeGenerator) collectRegionFnInfo(fn *ast.FunctionStatement) *regionFnInfo {
	info := &regionFnInfo{
		calls:       make(map[string]bool),
		returnRefs:  make(map[string]bool),
		returnCalls: make(map[string]bool),
		declCallees: make(map[string]string),
	}
	// 本函数直接声明的名字集合（区分「引用局部声明」与「引用形参/外层」）
	localDecls := make(map[string]bool)
	var walkStmts func(stmts []ast.Statement, top bool)
	var walkExpr func(e ast.Expression, inReturn bool)

	noteCall := func(name string, args []ast.Expression, inReturn bool) {
		if name == "" {
			return
		}
		if name == "kmm5_region_free" {
			info.freesRegion = true
			return
		}
		if cg.userFuncNames[name] {
			info.calls[name] = true
			if inReturn {
				info.returnCalls[name] = true
			}
		}
		for _, arg := range args {
			walkExpr(arg, inReturn)
		}
	}

	walkExpr = func(e ast.Expression, inReturn bool) {
		if e == nil {
			return
		}
		switch x := e.(type) {
		case *ast.Identifier:
			if inReturn && localDecls[x.Name] {
				info.returnRefs[x.Name] = true
			}
		case *ast.CallExpression:
			name := ""
			switch fnExpr := x.Function.(type) {
			case *ast.Identifier:
				name = fnExpr.Name
			case *ast.MemberExpression:
				name = fnExpr.Member
			case *ast.MemberAccessExpression:
				name = fnExpr.Member
			}
			noteCall(name, x.Args, inReturn)
			walkExpr(x.Function, inReturn)
		case *ast.SpawnExpression:
			noteCallConcSpawn(info, x)
			for _, arg := range x.Args {
				walkExpr(arg, inReturn)
			}
		case *ast.BinaryExpression:
			walkExpr(x.Left, inReturn)
			walkExpr(x.Right, inReturn)
		case *ast.IndexExpression:
			walkExpr(x.Object, inReturn)
			walkExpr(x.Index, inReturn)
		case *ast.MemberAccessExpression:
			walkExpr(x.Object, inReturn)
		case *ast.MemberExpression:
			walkExpr(x.Object, inReturn)
		case *ast.UnaryExpression:
			walkExpr(x.Right, inReturn)
		case *ast.PrefixCallExpression:
			for _, p := range x.Params {
				walkExpr(p, inReturn)
			}
			for _, va := range x.VarArgs {
				walkExpr(va, inReturn)
			}
		case *ast.TypeCastExpression:
			walkExpr(x.Expression, inReturn)
		case *ast.ParenExpression:
			walkExpr(x.Inner, inReturn)
		case *ast.ConditionalExpression:
			walkExpr(x.Condition, inReturn)
			walkExpr(x.TrueExpr, inReturn)
			walkExpr(x.FalseExpr, inReturn)
		case *ast.LambdaExpression:
			// lambda 体是独立函数体，但闭包捕获使自由变量生命周期外延：
			// lambda 体内 return 的 region 值同样让外层标记保守生效。
			for _, bs := range x.Body {
				walkStmts([]ast.Statement{bs}, false)
			}
		case *ast.ArrayLiteral:
			for _, elem := range x.Elements {
				walkExpr(elem, inReturn)
			}
		}
	}

	// 第一遍：收集局部声明名
	var collectDecls func(stmts []ast.Statement)
	collectDecls = func(stmts []ast.Statement) {
		for _, stmt := range stmts {
			switch s := stmt.(type) {
			case *ast.VariableDeclaration:
				for _, d := range s.AllDeclarators() {
					if d.Name != "" {
						localDecls[d.Name] = true
					}
				}
			case *ast.IfStatement:
				collectDecls(s.Body)
				collectDecls(s.Else)
			case *ast.WhileStatement:
				collectDecls(s.Body)
			case *ast.ForStatement:
				collectDecls(s.Body)
			case *ast.ForInStatement:
				collectDecls(s.Body)
			case *ast.BlockStatement:
				collectDecls(s.Statements)
			}
		}
	}
	collectDecls(fn.Body)

	// 第二遍：调用/free/return 引用收集
	walkStmts = func(stmts []ast.Statement, top bool) {
		for _, stmt := range stmts {
			switch s := stmt.(type) {
			case *ast.VariableDeclaration:
				for _, d := range s.AllDeclarators() {
					if name, args, ok := topLevelCallInfo(d.Value); ok {
						if name == "kmm5_alloc_in" {
							info.declCallees[d.Name] = "kmm5_alloc_in"
						} else if cg.userFuncNames[name] {
							info.declCallees[d.Name] = name
						}
						noteCall(name, args, false)
					} else {
						walkExpr(d.Value, false)
					}
				}
			case *ast.ExpressionStatement:
				walkExpr(s.Expression, false)
			case *ast.ReturnStatement:
				walkExpr(s.Value, true)
			case *ast.IfStatement:
				walkExpr(s.Condition, false)
				walkStmts(s.Body, false)
				walkStmts(s.Else, false)
			case *ast.WhileStatement:
				walkExpr(s.Condition, false)
				walkStmts(s.Body, false)
			case *ast.ForStatement:
				walkStmts([]ast.Statement{s.Init}, false)
				walkExpr(s.Condition, false)
				walkStmts([]ast.Statement{s.Update}, false)
				walkStmts(s.Body, false)
			case *ast.ForInStatement:
				walkExpr(s.Iterable, false)
				walkStmts(s.Body, false)
			case *ast.BlockStatement:
				walkStmts(s.Statements, false)
			case *ast.SwitchStatement:
				walkExpr(s.Scrutinee, false)
				for _, c := range s.Cases {
					for _, v := range c.Values {
						walkExpr(v, false)
					}
					walkStmts(c.Body, false)
				}
				walkStmts(s.Default, false)
			case *ast.CallStatement:
				walkExpr(s.Target, false)
				walkStmts(s.Body, false)
			case *ast.NonLocalStatement:
				walkExpr(s.Value, false)
			}
		}
	}
	walkStmts(fn.Body, true)
	return info
}

func noteCallConcSpawn(info *regionFnInfo, sp *ast.SpawnExpression) {
	if sp == nil {
		return
	}
	if id, ok := sp.Function.(*ast.Identifier); ok && id.Name != "" {
		info.calls[id.Name] = true
	}
}

// topLevelCallInfo 与 planScan.callInfo 同构：剥 Paren/TypeCast 取顶层调用。
func topLevelCallInfo(expr ast.Expression) (string, []ast.Expression, bool) {
	for i := 0; i < 8 && expr != nil; i++ {
		switch e := expr.(type) {
		case *ast.ParenExpression:
			expr = e.Inner
			continue
		case *ast.TypeCastExpression:
			expr = e.Expression
			continue
		case *ast.CallExpression:
			if e == nil {
				return "", nil, false
			}
			name := ""
			switch fn := e.Function.(type) {
			case *ast.Identifier:
				name = fn.Name
			case *ast.MemberExpression:
				name = fn.Member
			case *ast.MemberAccessExpression:
				name = fn.Member
			}
			return name, e.Args, name != ""
		default:
			return "", nil, false
		}
	}
	return "", nil, false
}
