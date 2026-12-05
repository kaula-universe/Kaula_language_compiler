package codegen

import (
	"fmt"
	"reflect"

	"kaula/internal/ast"
)

/*
 * Bug1 修复：循环内纯字面量长字符串的零分配优化（静态常量别名）
 *
 * == 问题 ==
 *
 * 贪吃蛇这类高频刷新（60 FPS）的程序，渲染循环里每轮迭代都会执行
 * `String row = std.string.create("……")`（或字面量拼接链）：每轮一次
 * KMM 分配 + 全量 memcpy + 作用域出口一次 string_survivor_free（对 TLAB
 * 载荷是 no-op）。单次开销虽小，但纯字面量的内容在编译期已知，逐轮
 * 「分配-拷贝-放弃」完全是浪费。
 *
 * == 优化 ==
 *
 * 当一个 String 局部变量**在循环体内声明**、初始值是**纯字符串字面量**
 * （字面量本身或字面量拼接链）且**总长度超过 SSO 容量（15 字节，SSO 本来
 * 就零分配）**时，把载荷编译为 `static const char` 数组，用 `string_wrap`
 * 直接别名——零堆分配、零拷贝、逐轮零工作（static 初始化一次）。
 *
 * == 安全性 ==
 *
 * 静态别名与 std.string.borrow 同属「载荷不归变量所有」的形态，复用
 * 借用视图的全部防护（MarkBorrowedString）：
 *   - 结构性回收（early-free / 作用域出口 string_survivor_free）跳过；
 *   - 即便逃逸分析误判、变量真的逃出作用域，对其的 free 也是安全 no-op
 *     （静态数据指针不在任何 KMM 区间），不会崩溃；
 *   - 跨函数返回自动 string_copy 克隆（返回值独占载荷）；
 *   - 写入聚合字段走 clone-on-write（字段独占克隆）。
 *
 * 唯一的风险是**变异**：string_set_char_at 改写静态常量会污染共享字面量。
 * 生成前对整个函数体做变异/重赋值扫描（含 lambda/嵌套块），发现以下任一
 * 形态即放弃优化、回退 string_create：
 *   - 对该变量的任何赋值（= 及全部复合赋值运算符）；
 *   - name.set_char_at(...) / string_set_char_at(name, ...)；
 *   - 对该变量取地址（&name）。
 *
 * 已知边界：优化在默认模式的显式 String 声明路径生效；--sor 模式下 String
 * 声明走 SOR 智能分配路由（GenerateSmartVarAlloc），维持 string_create
 * 路径不变；auto 推导声明同此（保守跳过）。
 */

// compoundAssignOps 全部复合赋值运算符（变异扫描用）
var compoundAssignOps = map[string]bool{
	"+=": true, "PLUS_ASSIGN": true,
	"-=": true, "MINUS_ASSIGN": true,
	"*=": true, "MULTIPLY_ASSIGN": true,
	"/=": true, "DIVIDE_ASSIGN": true,
	"%=": true, "MOD_ASSIGN": true,
	"&=": true, "BITAND_ASSIGN": true,
	"|=": true, "BITOR_ASSIGN": true,
	"^=": true, "XOR_ASSIGN": true,
	"<<=": true, "LSHIFT_ASSIGN": true,
	">>=": true, "RSHIFT_ASSIGN": true,
}

// staticStringLiteralValue 若 expr 是纯字符串字面量表达式（字面量、括号包装、
// 字面量拼接链，或包在 std.string.create/borrow 包装调用里的上述形态），
// 返回其拼接后的值；否则返回 false。
// 拼接链在编译期直接折叠成单个字面量，不产生运行时求值。
func staticStringLiteralValue(expr ast.Expression) (string, bool) {
	switch e := expr.(type) {
	case *ast.StringLiteral:
		return e.Value, true
	case *ast.ParenExpression:
		return staticStringLiteralValue(e.Inner)
	case *ast.BinaryExpression:
		if e.Operator != "+" && e.Operator != "PLUS" {
			return "", false
		}
		l, okL := staticStringLiteralValue(e.Left)
		r, okR := staticStringLiteralValue(e.Right)
		if okL && okR {
			return l + r, true
		}
		return "", false
	case *ast.CallExpression:
		// std.string.create("lit") / std.string.borrow("lit")（或 string_ 前缀
		// 直接调用形态）：包装的是纯字面量 → 编译期取值。注意 borrow 语义
		// 与静态别名一致（不拥有载荷），create 复制一份静态常量也无副作用。
		member := ""
		switch f := e.Function.(type) {
		case *ast.Identifier:
			member = f.Name
		case *ast.MemberAccessExpression:
			member = f.Member
		}
		if member == "create" || member == "string_create" ||
			member == "borrow" || member == "string_borrow" ||
			member == "wrap" || member == "string_wrap" {
			if len(e.Args) == 1 {
				return staticStringLiteralValue(e.Args[0])
			}
		}
		return "", false
	}
	return "", false
}

// stringVarHazardsInFunction 扫描当前函数体：变量 name 是否存在变异风险
// （重赋值 / set_char_at / 取地址）。无函数体上下文时保守返回 true
//（放弃优化）。
func (sg *StatementGenerator) stringVarHazardsInFunction(name string) bool {
	if sg.codegen.currentFunctionBody == nil {
		return true
	}
	hazard := false
	scanStringVarHazards(reflect.ValueOf(sg.codegen.currentFunctionBody), name, &hazard)
	return hazard
}

// scanStringVarHazards 反射式遍历 AST，检测对 name 的变异形态。
// 与 astutil.CollectIdentifiers 的泛遍历不同，这里需要运算符/成员名信息，
// 故单独实现（仍走反射，避免为每种 AST 节点写分支）。
// 注意：必须在**指针**值上做节点类型判定——先看 v.Interface() 是否为目标
// 节点指针，再向 Elem 递归；否则下降到结构体值后接口退化为值类型，
// *ast.Xxx 分支永不命中（该 bug 曾使 set_char_at 扫描静默失效）。
func scanStringVarHazards(v reflect.Value, name string, hazard *bool) {
	if *hazard || !v.IsValid() {
		return
	}
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return
		}
		scanStringVarHazards(v.Elem(), name, hazard)
	case reflect.Ptr:
		if v.IsNil() {
			return
		}
		switch node := v.Interface().(type) {
		case *ast.BinaryExpression:
			if isAssignOperator(node.Operator) {
				if id, ok := node.Left.(*ast.Identifier); ok && id.Name == name {
					*hazard = true
					return
				}
			}
		case *ast.MemberAccessExpression:
			if node.Member == "set_char_at" || node.Member == "string_set_char_at" {
				if o, ok := node.Object.(*ast.Identifier); ok && o.Name == name {
					*hazard = true
					return
				}
			}
		case *ast.CallExpression:
			// string_set_char_at(name, ...) 两种调用形态：
			//   a) 裸标识符调用 string_set_char_at(name, ...)
			//   b) 模块限定调用 std.string.string_set_char_at(name, ...)
			fnMember := ""
			if id, ok := node.Function.(*ast.Identifier); ok {
				fnMember = id.Name
			} else if m, ok := node.Function.(*ast.MemberAccessExpression); ok {
				fnMember = m.Member
			}
			if fnMember == "string_set_char_at" && len(node.Args) > 0 {
				if a, ok := node.Args[0].(*ast.Identifier); ok && a.Name == name {
					*hazard = true
					return
				}
			}
		case *ast.UnaryExpression:
			// &name：取地址后可能被间接改写
			if (node.Operator == "&" || node.Operator == "AMPERSAND") && node.Right != nil {
				if id, ok := node.Right.(*ast.Identifier); ok && id.Name == name {
					*hazard = true
					return
				}
			}
		}
		scanStringVarHazards(v.Elem(), name, hazard)
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			scanStringVarHazards(v.Index(i), name, hazard)
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).PkgPath != "" {
				continue // 未导出字段跳过
			}
			scanStringVarHazards(v.Field(i), name, hazard)
		}
	}
}

func isAssignOperator(op string) bool {
	return op == "=" || op == "ASSIGN" || compoundAssignOps[op]
}

// tryStaticLiteralStringAlias 判定并生成循环内纯字面量长字符串的静态别名。
// 返回 (初始化代码, 静态声明行, 是否命中)。未命中时返回 ("", "", false)，
// 调用方回退 string_create 路径。
func (sg *StatementGenerator) tryStaticLiteralStringAlias(name string, value ast.Expression) (string, string, bool) {
	// 仅循环体内生效（循环外声明只分配一次，无优化收益）
	if sg.codegen.loopBodyDepth == 0 {
		return "", "", false
	}
	// 显式 String 类型声明（isStringTyped 基于已登记符号）
	if !sg.isStringTyped(name) {
		return "", "", false
	}
	lit, ok := staticStringLiteralValue(value)
	if !ok {
		return "", "", false
	}
	// SSO 容量以内本来就零分配，交给既有 SSO 路径
	if len(lit) <= 15 {
		return "", "", false
	}
	// 变异/重赋值扫描：命中即放弃优化（静态常量不可变）
	if sg.stringVarHazardsInFunction(name) {
		return "", "", false
	}
	sg.codegen.staticLitSeq++
	tag := fmt.Sprintf("__kaula_static_str_%d", sg.codegen.staticLitSeq)
	decl := "static const char " + tag + "[] = \"" + escapeCString(lit) + "\"; /* Bug1: loop literal → static alias (zero alloc) */\n"
	init := "string_wrap(" + tag + ")"
	// 载荷不归变量所有 → 复用借用视图防护（回收跳过 / 返回克隆 / 字段写克隆）
	sg.codegen.MarkBorrowedString(name)
	return init, decl, true
}
