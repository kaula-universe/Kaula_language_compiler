package codegen

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"kaula/internal/ast"
)

/*
 * 有界指针（Extent-Tracked Raw Pointers）——codegen 侧
 *
 * 与 sema/pointer_extent.go 同一根源：分配点已知字节数，使用点从未验证。
 * 本文件在代码生成侧完成三件事：
 *
 *  1. 登记：指针变量声明/赋值处，从 malloc-like 初始化式提取常量字节数，
 *     按标量元素大小换算为元素容量（extent）。仅标量基类型参与——
 *     class 句柄（Node*）由 SOR/作用域机制托管，不在此列。
 *  2. 跟踪：普通赋值 p = <malloc-like> 与重新声明都会更新/复位登记，
 *     保证运行期检查用的容量与当前分配一致（防误报）。
 *  3. 发射：p[i] 访问处，若容量已知且索引不可证明安全，且
 *     enableOverflowCheck（debug）开启 → 下标改写为
 *     kaula_bounds_idx((uint64_t)(i), (uint64_t)(EXTENT))。
 *     该形态读写同构（下标表达式仍是合法左值），一处挂点覆盖两种访问。
 *
 * 分层安全：
 *   - 编译期（sema）：常量索引 × 常量容量，越界直接编译错误（release 也生效）；
 *   - debug 运行期：本文件的护栏（越界即 FATAL，打印 idx/extent）；
 *   - 运行期护栏（越界即 FATAL，打印 idx/extent）默认 debug/release 均发射（绝对越界安全）；
 *   - 逃生舱 --no-bounds-check 显式关闭全部运行期护栏（性能敏感场景自行承担越界风险）。
 *
 * 兼容性：指针形态不变（无胖指针/无 ABI 变化/无新语法）；范围外
 * （extern 来源、别名赋值、类句柄、成员容器）一律不登记不发射。
 */

// codegenPrimitiveElemSize 标量基类型 → 元素字节数（sema 同表）
var codegenPrimitiveElemSize = map[string]int{
	"i8": 1, "i16": 2, "i32": 4, "i64": 8,
	"u8": 1, "u16": 2, "u32": 4, "u64": 8,
	"f32": 4, "f64": 8,
	"bool": 1, "bool_t": 1, "char": 1,
	"int": 8, "float": 4, "double": 8,
}

// codegenMallocLikeNames malloc-like 分配函数的 C 名（含 std.memory 胶水最终形态）。
// 契约：**首参即字节数**（size）。kmm_v4_calloc 是双参（count, size），首参是
// 元素个数而非字节数，故不在此表——由 extractAllocBytesFromText 单独处理乘积。
var codegenMallocLikeNames = []string{
	"kmm_v4_alloc_global(", "kmm_v4_global_alloc(", "kmm_v4_alloc_auto(", "kmm_v4_alloc(",
	"kmm_v4_malloc(", "kmm_v4_bump(", "std_malloc(",
	"kmm5_alloc_zero(", "kmm5_alloc_in(", "kmm5_alloc(",
}

// primitivePointerBase 若 kaulaType 是标量基类型的指针（i32*/char* 等），
// 返回基类型名。class/struct/adopt/void 基一律不命中。
func primitivePointerBase(kaulaType string) (string, bool) {
	base, ok := rawPointerTypeBase(kaulaType)
	if !ok {
		return "", false
	}
	if codegenPrimitiveElemSize[base] <= 0 {
		return "", false
	}
	return base, true
}

// rawPointerTypeBase 若 t 是裸指针类型标注（T* 或 *T）或切片标注（[]T）返回基类型。
// 切片 []T 在 C 侧同样是裸指针 T*，故一并识别，使 `[]i32 p = kmm_v4_alloc(n)`
// 这类堆切片也能登记容量、发射护栏。
func rawPointerTypeBase(t string) (string, bool) {
	t = strings.TrimSpace(t)
	// 切片标注 []T（空维度）：C 侧是 T*，基类型 T。
	if strings.HasPrefix(t, "[]") {
		base := strings.TrimSpace(t[2:])
		if base == "" || base == "void" {
			return "", false
		}
		return base, true
	}
	var base string
	if strings.HasPrefix(t, "*") {
		base = strings.TrimSpace(t[1:])
	} else if strings.HasSuffix(t, "*") {
		base = strings.TrimSpace(strings.TrimSuffix(t, "*"))
	} else {
		return "", false
	}
	if base == "" || base == "void" {
		return "", false
	}
	return base, true
}

// isSliceType 判断 Kaula 类型标注是否为切片 []T（类型系统内构造的动态数组）。
// 区别于裸指针 T*：T* 可能来自强转 as<T*>()，位于类型系统之外、长度不可信，
// 不参与隐式长度参数传播（保留 C 语义）。
func isSliceType(t string) bool {
	t = strings.TrimSpace(t)
	t = strings.TrimSuffix(t, "?")
	return strings.HasPrefix(t, "[]") && len(t) > 2
}

// sliceLenParamName 切片形参的隐式长度参数名（C2 跨函数边界长度传播）。
func sliceLenParamName(param string) string {
	return "__kaula_len_" + param
}

// extractAllocBytesFromText 从生成的 C 初始化文本中提取 malloc-like 调用的
// 常量字节数（0 = 未知）。识别字面量与 sizeof(<C 标量>) 两种实参形态。
func extractAllocBytesFromText(initValue string) int {
	// calloc 双参：首参是元素个数（count），须与 size 相乘才得到字节数。
	// 单独走乘积路径，不能落入下方「首参即大小」的单参通用逻辑。
	if idx := strings.Index(initValue, "kmm_v4_calloc("); idx >= 0 {
		start := idx + len("kmm_v4_calloc(")
		end := matchingCloseParen(initValue, start)
		if end >= 0 {
			return extractCallocBytesFromText(initValue[start:end])
		}
		return 0
	}
	for _, fn := range codegenMallocLikeNames {
		idx := strings.Index(initValue, fn)
		if idx < 0 {
			continue
		}
		argStart := idx + len(fn)
		argEnd := strings.Index(initValue[argStart:], ")")
		if argEnd < 0 {
			continue
		}
		arg := strings.TrimSpace(initValue[argStart : argStart+argEnd])
		if arg == "" {
			continue
		}
		if n, ok := parseDecimalPrefix(arg); ok && n > 0 {
			return n
		}
		if sz, ok := cSizeofBytes(arg); ok && sz > 0 {
			return sz
		}
		return 0 // 非常量实参（运行期大小）：本实现不追踪，保守放行
	}
	return 0
}

// matchingCloseParen 从 openIdx（已指向左括号之后）起扫描，返回与之匹配的
// 右括号下标；找不到返回 -1。用于 calloc 这类实参内可含 sizeof(...) 的提取。
func matchingCloseParen(s string, openIdx int) int {
	depth := 1
	for i := openIdx; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// topLevelCommaIndex 找平衡括号之外的第一个顶层逗号下标；找不到返回 -1。
func topLevelCommaIndex(s string) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// extractCallocBytesFromText 从 calloc 的实参文本（"count, size"，不含外层括号）
// 提取常量字节数 count*size；任一实参无法静态确定即返回 0（保守放行）。
func extractCallocBytesFromText(argsText string) int {
	argsText = strings.TrimSpace(argsText)
	if argsText == "" {
		return 0
	}
	comma := topLevelCommaIndex(argsText)
	if comma < 0 {
		return 0
	}
	countArg := strings.TrimSpace(argsText[:comma])
	sizeArg := strings.TrimSpace(argsText[comma+1:])
	count, ok := parseDecimalPrefix(countArg)
	if !ok || count <= 0 {
		return 0
	}
	size := 0
	if n, ok := parseDecimalPrefix(sizeArg); ok && n > 0 {
		size = n
	} else if sz, ok := cSizeofBytes(sizeArg); ok && sz > 0 {
		size = sz
	} else {
		return 0
	}
	return count * size
}

// parseDecimalPrefix 解析十进制数字前缀；bool = 是否整个字符串都是数字。
func parseDecimalPrefix(s string) (int, bool) {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return n, false
		}
		n = n*10 + int(s[i]-'0')
	}
	return n, len(s) > 0
}

// cSizeofBytes "sizeof(<C 标量类型>)" → 字节数。
func cSizeofBytes(arg string) (int, bool) {
	if !strings.HasPrefix(arg, "sizeof(") || !strings.HasSuffix(arg, ")") {
		return 0, false
	}
	t := strings.TrimSpace(arg[len("sizeof(") : len(arg)-1])
	switch t {
	case "int8_t", "uint8_t", "char", "bool", "int8":
		return 1, true
	case "int16_t", "uint16_t", "int16":
		return 2, true
	case "int32_t", "uint32_t", "float", "int32":
		return 4, true
	case "int64_t", "uint64_t", "double", "size_t", "int64", "intptr_t", "uintptr_t", "long":
		return 8, true
	}
	return 0, false
}

// registerPointerExtentFromText 从生成的初始化文本登记容量。
// kaulaType 是 Kaula 侧类型标注（如 "i32*"）。
func (cg *CodeGenerator) registerPointerExtentFromText(name, kaulaType, initValue string) {
	if name == "" || initValue == "" {
		return
	}
	base, ok := primitivePointerBase(kaulaType)
	if !ok {
		return
	}
	cg.registerPointerExtent(name, base, extractAllocBytesFromText(initValue))
}

// registerPointerExtentFromAST 从 malloc-like 调用 AST 登记容量
// （赋值路径：p = kmm_v4_alloc(64)，声明路径走 Text 版本）。
func (cg *CodeGenerator) registerPointerExtentFromAST(name, kaulaType string, expr ast.Expression) {
	if name == "" || expr == nil {
		return
	}
	base, ok := primitivePointerBase(kaulaType)
	if !ok {
		return
	}
	call := cg.unwrapMallocLikeAST(expr)
	if call == nil || len(call.Args) == 0 {
		return
	}
	fnName := ""
	switch f := call.Function.(type) {
	case *ast.Identifier:
		fnName = f.Name
	case *ast.MemberAccessExpression:
		fnName = f.Member
	}
	bytes := 0
	if lit, ok := call.Args[0].(*ast.IntegerLiteral); ok {
		bytes = int(lit.Value)
	} else if sz, ok := call.Args[0].(*ast.SizeOfExpression); ok {
		bytes = codegenPrimitiveElemSize[sz.TargetType]
	}
	if fnName == "kmm_v4_calloc" && bytes > 0 && len(call.Args) == 2 {
		if lit, ok := call.Args[1].(*ast.IntegerLiteral); ok {
			bytes *= int(lit.Value)
		} else if sz, ok := call.Args[1].(*ast.SizeOfExpression); ok {
			if es := codegenPrimitiveElemSize[sz.TargetType]; es > 0 {
				bytes *= es
			} else {
				bytes = 0
			}
		} else {
			bytes = 0
		}
	}
	if bytes <= 0 {
		return
	}
	cg.registerPointerExtent(name, base, bytes)
}

// unwrapMallocLikeAST 穿透 as<T>()/括号，取出 malloc-like 调用（复用既有判定）。
func (cg *CodeGenerator) unwrapMallocLikeAST(expr ast.Expression) *ast.CallExpression {
	for expr != nil {
		switch e := expr.(type) {
		case *ast.ParenExpression:
			expr = e.Inner
		case *ast.TypeCastExpression:
			expr = e.Expression
		case *ast.CallExpression:
			if cg.IsMallocLikeCall(e) {
				return e
			}
			return nil
		default:
			return nil
		}
	}
	return nil
}

// registerPointerExtent 登记元素容量（字节数按标量元素大小换算；不整除则
// 以 C 表达式形式保留精确截断语义：bytes / sizeof(elem)，由 clang 常量折叠）。
func (cg *CodeGenerator) registerPointerExtent(name, base string, bytes int) {
	if name == "" || bytes <= 0 {
		return
	}
	elemSize := codegenPrimitiveElemSize[base]
	if elemSize <= 0 {
		return
	}
	count := bytes / elemSize
	if bytes%elemSize == 0 {
		cg.pointerExtentExprs[name] = fmt.Sprintf("%d", count)
	} else {
		cg.pointerExtentExprs[name] = fmt.Sprintf("(%d / (size_t)%d)", bytes, elemSize)
	}
	cg.pointerExtentCounts[name] = count
}

// emitPointerBoundsCheck 在 p[i] 访问处发射有界指针护栏。
// 返回改写后的访问表达式；"" = 不改写（可证明安全 / 容量未知 / release）。
func (eg *ExpressionGenerator) emitPointerBoundsCheck(e *ast.IndexExpression) string {
	if !eg.codegen.enableBoundsCheck {
		return "" // --no-bounds-check：显式逃生舱，不发射任何护栏
	}
	// 登记键：标识符对象 → 变量名；成员对象（s.samples）→ "s.samples"
	var extentKey string
	switch o := e.Object.(type) {
	case *ast.Identifier:
		extentKey = o.Name
		sym := eg.codegen.GetSymbol(o.Name)
		if sym == nil {
			return ""
		}
		if _, ok := primitivePointerBase(sym.Type); !ok {
			return ""
		}
	case *ast.MemberAccessExpression:
		objIdent, ok := o.Object.(*ast.Identifier)
		if !ok {
			return "" // 嵌套成员（a.b.c）保守不参与
		}
		extentKey = memberExtentKey(objIdent.Name, o.Member)
	default:
		return "" // 嵌套索引（p[i][j]）保守不参与
	}
	count, hasExtent := eg.codegen.pointerExtentCounts[extentKey]
	if !hasExtent {
		return ""
	}
	// item4 UAF 存活探针：幸存段来源的指针（kmm_v4_global_alloc/promote）
	// 在访问前验证槽位仍活跃。注意：探针**不受字面量豁免**——内存是否已
	// 释放与索引是否在界内无关，p[0] 照样可能是 use-after-free。
	if eg.codegen.pointerExtentSurvivor[extentKey] {
		extentExpr := eg.codegen.pointerExtentExprs[extentKey]
		if extentExpr == "" {
			return ""
		}
		idxText := eg.GenerateExpression(e.Index)
		objText := eg.GenerateExpression(e.Object)
		return fmt.Sprintf("%s[kaula_bounds_ptr_idx((const void*)(%s), (uint64_t)(%s), (uint64_t)(%s), 1)]",
			objText, objText, idxText, extentExpr)
	}
	// 字面量索引：可证明安全（仅常量容量可判定）→ 零检查
	if lit, isLit := e.Index.(*ast.IntegerLiteral); isLit && count > 0 {
		if lit.Value < uint64(count) {
			return ""
		}
	}
	// sema 值域分析已证明安全（变量索引但区间 [lo,hi] ⊆ [0,count)）→ 同样
	// 省略护栏（"尽量少插"）。仅常量容量（count>0）生效——运行期容量
	// （count==0）sema 侧不置位，照旧走影子护栏。
	if e.BoundsProvenSafe && count > 0 {
		return ""
	}
	extentExpr := eg.codegen.pointerExtentExprs[extentKey]
	if extentExpr == "" {
		return ""
	}
	idxText := eg.GenerateExpression(e.Index)
	objText := eg.GenerateExpression(e.Object)
	return fmt.Sprintf("%s[kaula_bounds_idx((uint64_t)(%s), (uint64_t)(%s))]",
		objText, idxText, extentExpr)
}

// emitStringIndex 对字符串下标 s[i] 发射运行期越界护栏。
// extent 即 string_length(s)。以下两类场景可静态省略护栏（与定长数组口径一致）：
//   1. sema 值域分析已证明安全（BoundsProvenSafe）；
//   2. 字符串字面量 + 非负整数字面量索引，且索引 < 字面量解码后的字节长度。
// 其余场景一律保守发射护栏 —— 绝对越界安全。
//
// 对象表达式求值：objCode 同时用于 string_data 与 string_length。
// 纯对象表达式（标识符 / 字面量 / 字段链）重复求值无副作用，直接内联；
// 含副作用的对象表达式（如函数调用、赋值）用 GNU 语句表达式求值一次，
// 语句表达式的末项是 string_data(...)[...]，仍是合法左值，写入 s[0]='x' 同样成立。
func (eg *ExpressionGenerator) emitStringIndex(e *ast.IndexExpression) string {
	if !eg.codegen.enableBoundsCheck {
		return "" // --no-bounds-check：裸访问
	}
	if e.BoundsProvenSafe {
		return ""
	}
	if idxLit, ok := e.Index.(*ast.IntegerLiteral); ok {
		if strLit, ok := e.Object.(*ast.StringLiteral); ok {
			slen := decodedCStringLen(escapeCString(strLit.Value))
			if idxLit.Value < uint64(slen) {
				return ""
			}
		}
	}
	idxCode := eg.GenerateExpression(e.Index)
	objCode := eg.GenerateExpression(e.Object)
	if !isPureStringIndexObject(e.Object) {
		// 语句表达式内局部名独立作用域，嵌套下标访问互相遮蔽但不影响外层。
		return "({ String __kaula_str_idx = (" + objCode + "); " +
			"string_data(__kaula_str_idx)[kaula_bounds_idx((uint64_t)(" + idxCode +
			"), (uint64_t)string_length(__kaula_str_idx))]; })"
	}
	return "string_data(" + objCode + ")[kaula_bounds_idx((uint64_t)(" + idxCode +
		"), (uint64_t)string_length(" + objCode + "))]"
}

// isPureStringIndexObject 判断字符串下标的对象表达式是否无副作用且可安全重复求值。
// 白名单之外的表达式（调用、赋值、自增、条件等）一律走语句表达式单次求值。
func isPureStringIndexObject(expr ast.Expression) bool {
	switch e := expr.(type) {
	case *ast.Identifier, *ast.StringLiteral, *ast.IntegerLiteral,
		*ast.FloatLiteral, *ast.BooleanLiteral, *ast.CharLiteral:
		return true
	case *ast.ParenExpression:
		return isPureStringIndexObject(e.Inner)
	case *ast.MemberAccessExpression:
		return isPureStringIndexObject(e.Object)
	default:
		return false
	}
}

// emitFixedArrayBoundsCheck 对定长数组下标 arr[i] / s.arr[i] 发射护栏。
// 长度 [N]T 编译期已知，字面量索引可静态证明安全 → 零检查；变量索引保守
// 发射（绝对越界安全）。
func (eg *ExpressionGenerator) emitFixedArrayBoundsCheck(e *ast.IndexExpression) string {
	if !eg.codegen.enableBoundsCheck {
		return ""
	}
	n, ok := eg.fixedArrayLengthOf(e.Object)
	if !ok {
		return ""
	}
	// 字面量索引可静态证明安全 → 零检查
	if lit, ok := e.Index.(*ast.IntegerLiteral); ok {
		if lit.Value < uint64(n) {
			return ""
		}
	}
	// sema 值域分析已证明安全 → 零检查
	if e.BoundsProvenSafe {
		return ""
	}
	idxCode := eg.GenerateExpression(e.Index)
	objCode := eg.GenerateExpression(e.Object)
	return objCode + "[kaula_bounds_idx((uint64_t)(" + idxCode + "), (uint64_t)(" +
		strconv.Itoa(n) + "))]"
}

// fixedArrayLengthOf 返回定长数组表达式的编译期长度 N：
//   - 标识符 arr：查符号类型 [N]T；
//   - 成员访问 s.arr：查成员字段 Kaula 类型（struct/class 字段）。
//
// 切片 []T、非数组、长度非编译期常量返回 (0, false)。
func (eg *ExpressionGenerator) fixedArrayLengthOf(expr ast.Expression) (int, bool) {
	var typeStr string
	switch obj := expr.(type) {
	case *ast.Identifier:
		typeStr = eg.codegen.GetSymbolType(obj.Name)
	case *ast.MemberAccessExpression:
		typeStr = eg.memberFieldKaulaType(obj)
	default:
		return 0, false
	}
	return parseFixedArrayLen(typeStr)
}

// parseFixedArrayLen 从类型字符串 [N]T 提取编译期长度 N；非定长数组返回 (0,false)。
func parseFixedArrayLen(t string) (int, bool) {
	t = strings.TrimSpace(t)
	if len(t) == 0 || t[0] != '[' {
		return 0, false
	}
	closeBracket := strings.Index(t, "]")
	if closeBracket <= 1 {
		return 0, false // []T 切片：运行期无长度
	}
	n, err := strconv.Atoi(strings.TrimSpace(t[1:closeBracket]))
	if err != nil || n <= 0 {
		return 0, false // 长度不是编译期整型常量
	}
	return n, true
}

// ---------------------------------------------------------------------------
// 容量跟踪扩展：运行期大小影子变量、别名传播、成员容器指针
// ---------------------------------------------------------------------------

// extentShadowDeclared 已发射影子变量声明的名字集（局部 "<var>" 与成员
// "<obj>.<field>"）。赋值路径只有在影子已声明时才发射影子赋值——
// 否则引用未声明的 C 标识符。随函数体生成复位（funcgen 钩子）。
var _ = fmt.Sprintf

// emitShadowDecl 发射影子变量声明行（`= 0` 初始化；运行期分配的声明路径
// 直接以容量表达式初始化）。
func shadowDeclLine(shadowVar, expr string, indent string) string {
	return fmt.Sprintf("%ssize_t %s = %s; /* extent shadow */\n", indent, shadowVar, expr)
}

// memberExtentShadowVar 成员容量的影子变量名（g.samples → __kaula_extent_g_samples）
func memberExtentShadowVar(obj, field string) string {
	return fmt.Sprintf("__kaula_extent_%s_%s", obj, field)
}

// memberExtentKey 成员容量的登记键（g.samples → "g.samples"）
func memberExtentKey(obj, field string) string {
	return obj + "." + field
}

// registerPointerExtentRuntime 运行期大小分配的容量登记：
// extent 是影子表达式（数值未知，count=0 表示运行期决定）。
func (cg *CodeGenerator) registerPointerExtentRuntime(name, base, sizeText string) {
	elemSize := codegenPrimitiveElemSize[base]
	if elemSize <= 0 || sizeText == "" {
		return
	}
	cg.pointerExtentExprs[name] = fmt.Sprintf("((size_t)(%s) / (size_t)%d)", sizeText, elemSize)
	cg.pointerExtentCounts[name] = 0
}

// registerMemberPointerExtent 成员容量登记（常量或影子表达式）。
func (cg *CodeGenerator) registerMemberPointerExtent(obj, field, expr string, count int) {
	if expr == "" {
		return
	}
	cg.pointerExtentExprs[memberExtentKey(obj, field)] = expr
	cg.pointerExtentCounts[memberExtentKey(obj, field)] = count
}

// copyPointerExtent 别名/成员读出传播：把源容量的表达式与数值复制到目标。
// 返回需要发射的影子赋值行（源是影子变量且目标影子已声明时）——复制的是
// 赋值时刻的容量**值**，源随后重新分配不影响目标（与指针值拷贝语义一致）。
func (cg *CodeGenerator) copyPointerExtent(dst, src string) string {
	expr, ok := cg.pointerExtentExprs[src]
	if !ok || expr == "" {
		return ""
	}
	count := cg.pointerExtentCounts[src]
	// 目标影子已声明 → 发射值拷贝（影子可能随后被独立更新）
	shadowVar := extentShadowVarFor(dst)
	if shadowVar != "" && cg.extentShadowDeclared[shadowVar] {
		if count == 0 {
			return fmt.Sprintf("%s = %s; /* extent shadow copy */\n", shadowVar, expr)
		}
	}
	cg.pointerExtentExprs[dst] = expr
	cg.pointerExtentCounts[dst] = count
	return ""
}

// extentShadowVarFor 局部指针的影子变量名（非成员）。
func extentShadowVarFor(name string) string {
	if strings.Contains(name, ".") {
		parts := strings.SplitN(name, ".", 2)
		return memberExtentShadowVar(parts[0], parts[1])
	}
	return "__kaula_extent_" + name
}

// extractAllocSizeArgText 从生成的初始化文本提取 malloc-like 调用的
// size 实参 C 文本（平衡括号扫描）。常量实参返回 ("", false)——走常量路径；
// 非常量实参返回表达式文本（运行期影子跟踪）。
func extractAllocSizeArgText(initValue string) (string, bool) {
	for _, fn := range codegenMallocLikeNames {
		idx := strings.Index(initValue, fn)
		if idx < 0 {
			continue
		}
		start := idx + len(fn)
		depth := 1
		k := start
		for k < len(initValue) && depth > 0 {
			switch initValue[k] {
			case '(':
				depth++
			case ')':
				depth--
			}
			k++
		}
		if depth != 0 {
			return "", false
		}
		arg := strings.TrimSpace(initValue[start : k-1])
		if arg == "" {
			return "", false
		}
		if n, ok := parseDecimalPrefix(arg); ok && n > 0 {
			return "", false // 纯字面量 → 常量路径
		}
		if _, ok := cSizeofBytes(arg); ok {
			return "", false // sizeof(标量) → 常量路径
		}
		return arg, true
	}
	return "", false
}

// isRuntimeMallocInit 判断初始化文本是否为「运行期大小」的 malloc-like 分配。
func isRuntimeMallocInit(initValue string) bool {
	text, ok := extractAllocSizeArgText(initValue)
	return ok && text != ""
}

// allocSizeArgTextOf 同 extractAllocSizeArgText（别名，语义明确）。
func allocSizeArgTextOf(initValue string) (string, bool) {
	return extractAllocSizeArgText(initValue)
}

// hasSurvivorOrigin 判断初始化文本是否来自幸存段分配（alloc_global /
// kmm_v4_global_alloc，含 return-escape 提升的改写产物）——供 UAF 存活
// 探针（item4）使用。
func hasSurvivorOrigin(initValue string) bool {
	return strings.Contains(initValue, "kmm_v4_alloc_global(") ||
		strings.Contains(initValue, "kmm_v4_global_alloc(")
}

// clearExtentsForFunctionScope 函数体生成开始时清理容量登记：
// 局部变量的容量与函数绑定（跨函数同名会污染）；成员键（"obj.field"）
// 的宿主是局部对象时同样绑定函数；全局变量（含全局对象的成员）保留。
func (cg *CodeGenerator) clearExtentsForFunctionScope() {
	isGlobalRoot := func(key string) bool {
		root := key
		if i := strings.Index(key, "."); i >= 0 {
			root = key[:i]
		}
		sym := cg.GetSymbol(root)
		if sym == nil {
			return false
		}
		// 形参（C2 隐式长度参数）：容量在本函数内有效，不得随作用域清理删除。
		// 形参指向调用方内存，其 extent 由 __kaula_len_<param> 承载，跨函数边界传播。
		return sym.Scope == "global" || sym.Scope == "parameter"
	}
	for key := range cg.pointerExtentExprs {
		if !isGlobalRoot(key) {
			delete(cg.pointerExtentExprs, key)
			delete(cg.pointerExtentCounts, key)
			delete(cg.pointerExtentSurvivor, key)
		}
	}
	// 影子声明状态整体复位（局部影子随函数消失）
	cg.extentShadowDeclared = make(map[string]bool)
}

// clearExtentsForMemberInstance 类实例声明/重声明时清理该实例的成员容量
// （新实例的成员容量未登记，旧登记会误报）。
func (cg *CodeGenerator) clearExtentsForMemberInstance(obj string) {
	prefix := obj + "."
	for key := range cg.pointerExtentExprs {
		if strings.HasPrefix(key, prefix) {
			delete(cg.pointerExtentExprs, key)
			delete(cg.pointerExtentCounts, key)
			delete(cg.pointerExtentSurvivor, key)
		}
	}
}

// registerPointerExtentFromDeclFull 声明路径的统一登记入口：
//   - 标量指针：发影子声明（=0），常量分配登记常量容量；运行期分配登记
//     影子表达式并发射影子初始化；别名初始化（q = p / q = s.samples）
//     拷贝源容量值；
//   - class 句柄：为每个标量指针字段发射成员影子声明（=0），并清理该
//     实例名的旧成员登记。
//
// 返回需要前置的声明行（"" = 无）。
func (cg *CodeGenerator) registerPointerExtentFromDeclFull(name, kaulaType string, initValue string, value ast.Expression, indent string) string {
	var lines strings.Builder
	// class 句柄：成员影子声明
	if cg.typeGenerator != nil && cg.typeGenerator.classTypes[kaulaType] {
		cg.clearExtentsForMemberInstance(name)
		for _, f := range cg.typeGenerator.getClassFields(kaulaType) {
			if f == nil {
				continue
			}
			if _, ok := primitivePointerBase(f.Type); ok {
				shadow := memberExtentShadowVar(name, f.Name)
				lines.WriteString(shadowDeclLine(shadow, "0", indent))
				cg.extentShadowDeclared[shadow] = true
			}
		}
		return lines.String()
	}
	// 标量指针
	base, ok := primitivePointerBase(kaulaType)
	if !ok {
		return ""
	}
	elemSize := codegenPrimitiveElemSize[base]
	shadow := extentShadowVarFor(name)
	cg.extentShadowDeclared[shadow] = true
	// 别名初始化：q = p / q = s.samples —— 拷贝源容量（赋值时刻的值）
	if src := declAliasSource(value); src != "" {
		// 指针→整数→指针 round-trip：src 是整数中间变量（i64 addr = as<i64>(p)），
		// 追一层污点映射到真正的源指针，恢复 extent 影子变量。
		if _, has := cg.pointerExtentExprs[src]; !has {
			if realSrc, ok := cg.ptrIntTaint[src]; ok {
				src = realSrc
			}
		}
		if expr, has := cg.pointerExtentExprs[src]; has && expr != "" {
			count := cg.pointerExtentCounts[src]
			lines.WriteString(shadowDeclLine(shadow, expr, indent))
			cg.pointerExtentExprs[name] = expr
			cg.pointerExtentCounts[name] = count
			if cg.pointerExtentSurvivor[src] {
				cg.pointerExtentSurvivor[name] = true
			}
			return lines.String()
		}
	}
	// C1：切片字面量 []T arr = [a,b,c,...] —— 元素个数编译期已知，直接登记容量。
	// 此前只识别 malloc-like 初始值，复合字面量 (T[]){...} 不在范围内，
	// 导致 `[]i32 arr = [1,3,1990]` 的 arr[i] 裸奔。这里按声明基类型
	// 的元素大小换算字节数登记（与 emitPointerBoundsCheck 的计数口径一致）。
	if lit, ok := value.(*ast.ArrayLiteral); ok && len(lit.Elements) > 0 {
		cg.registerPointerExtent(name, base, len(lit.Elements)*elemSize)
		lines.Reset()
		lines.WriteString(shadowDeclLine(shadow, fmt.Sprintf("%d", len(lit.Elements)), indent))
		return lines.String()
	}
	// C3 方案1：返回切片调用 let x = f(args) —— 代入实参登记长度（符号传播）。
	// 仅覆盖类型系统内的切片返回（强转 as<T*> 已在 return 侧标记 untrackable）。
	callVal := value
	for {
		if pe, ok := callVal.(*ast.ParenExpression); ok {
			callVal = pe.Inner
			continue
		}
		break
	}
	if call, ok := callVal.(*ast.CallExpression); ok {
		if info, fn := cg.returnSliceLenForCall(call); info != nil && !info.untrackable {
			if lenText, count, ok, errCode := cg.substituteReturnSliceLen(fn, info, call.Args); ok {
				cg.pointerExtentExprs[name] = lenText
				cg.pointerExtentCounts[name] = count
				lines.Reset()
				lines.WriteString(shadowDeclLine(shadow, lenText, indent))
				return lines.String()
			} else if errCode != "" {
				// C3-103：转发切片形参的实参长度不可追踪，调用点报错。
				cg.reportCallSiteSliceLenError(errCode, fn, call)
			}
		}
	}
	lines.WriteString(shadowDeclLine(shadow, "0", indent))
	if initValue != "" {
		cg.registerPointerExtentFromText(name, kaulaType, initValue)
		if isRuntimeMallocInit(initValue) {
			// 运行期大小：影子以容量表达式初始化（覆盖上面的 0）
			if arg, ok := allocSizeArgTextOf(initValue); ok {
				lines.Reset()
				lines.WriteString(shadowDeclLine(shadow,
					fmt.Sprintf("((size_t)(%s) / (size_t)%d)", arg, elemSize), indent))
				cg.registerPointerExtentRuntime(name, base, arg)
				if hasSurvivorOrigin(initValue) {
					cg.pointerExtentSurvivor[name] = true
				}
			}
		} else if hasSurvivorOrigin(initValue) {
			cg.pointerExtentSurvivor[name] = true
		}
	}
	return lines.String()
}

// pointerExtentAssignPrefix 赋值语句的容量跟踪前缀（stmtgen 调用点：
// generateAssignEscapeStatement 之后、普通赋值生成之前/之后组合）。
// 覆盖三种 RHS 形态：
//  1. malloc-like 常量分配 → 直接登记常量容量（无前缀行）；
//  2. malloc-like 运行期分配 → 影子赋值 + 影子表达式登记；
//  3. 别名（标识符/成员读出）→ 源容量值拷贝（复制赋值时刻的容量）。
//
// 前缀行发射后由调用方拼接正常的赋值生成（不截断既有机制）。
func (sg *StatementGenerator) pointerExtentAssignPrefix(stmt *ast.ExpressionStatement) string {
	bin, ok := stmt.Expression.(*ast.BinaryExpression)
	if !ok || (bin.Operator != "=" && bin.Operator != "ASSIGN") {
		return ""
	}
	if os.Getenv("KAULA_DEBUG_EXT") != "" {
		fmt.Fprintf(os.Stderr, "[EXT] assign stmt op=%s\n", bin.Operator)
	}
	indent := sg.codegen.indentString()

	switch lhs := bin.Left.(type) {
	case *ast.Identifier:
		return sg.pointerExtentAssignIdentPrefix(lhs.Name, bin.Right, indent)
	case *ast.MemberAccessExpression:
		objIdent, ok := lhs.Object.(*ast.Identifier)
		if !ok {
			return ""
		}
		// 字段标量基类型
		className := sg.codegen.GetSymbolType(objIdent.Name)
		fieldType := ""
		if sg.codegen.typeGenerator != nil {
			for _, f := range sg.codegen.typeGenerator.getClassFields(className) {
				if f != nil && f.Name == lhs.Member {
					fieldType = f.Type
				}
			}
		}
		base, ok := primitivePointerBase(fieldType)
		if os.Getenv("KAULA_DEBUG_EXT") != "" {
			fmt.Fprintf(os.Stderr, "[EXT] member assign obj=%s field=%s type=%s base=%v\n",
				objIdent.Name, lhs.Member, fieldType, base)
		}
		if !ok {
			return ""
		}
		key := memberExtentKey(objIdent.Name, lhs.Member)
		shadow := memberExtentShadowVar(objIdent.Name, lhs.Member)
		elemSize := codegenPrimitiveElemSize[base]
		if call := cgUnwrapMalloc(sg.codegen, bin.Right); call != nil {
			bytes := constMallocBytes(sg.codegen, call)
			if bytes > 0 {
				if bytes%elemSize == 0 {
					sg.codegen.registerMemberPointerExtent(objIdent.Name, lhs.Member,
						fmt.Sprintf("%d", bytes/elemSize), bytes/elemSize)
				} else {
					sg.codegen.registerMemberPointerExtent(objIdent.Name, lhs.Member,
						fmt.Sprintf("(%d / (size_t)%d)", bytes, elemSize), 0)
				}
				if hasSurvivorOriginExpr(bin.Right, sg.codegen) {
					sg.codegen.pointerExtentSurvivor[key] = true
				}
				return ""
			}
			// 运行期大小：影子赋值
			if !sg.codegen.extentShadowDeclared[shadow] {
				return ""
			}
			sizeText := cgMallocSizeText(sg.codegen, call)
			if sizeText == "" {
				return ""
			}
			sg.codegen.registerMemberPointerExtent(objIdent.Name, lhs.Member,
				fmt.Sprintf("((size_t)(%s) / (size_t)%d)", sizeText, elemSize), 0)
			if hasSurvivorOriginExpr(bin.Right, sg.codegen) {
				sg.codegen.pointerExtentSurvivor[key] = true
			}
			return indent + fmt.Sprintf("%s = ((size_t)(%s) / (size_t)%d); /* extent shadow */\n",
				shadow, sizeText, elemSize)
		}
		// 别名：源是标识符（局部指针）或另一成员
		if src, ok := unwrapAssignSource(bin.Right); ok && !sg.isStringTyped(src.Name) {
			srcKey := src.Name
			if expr, has := sg.codegen.pointerExtentExprs[srcKey]; has {
				count := sg.codegen.pointerExtentCounts[srcKey]
				if count == 0 && sg.codegen.extentShadowDeclared[shadow] {
					sg.codegen.registerMemberPointerExtent(objIdent.Name, lhs.Member, expr, 0)
					return indent + fmt.Sprintf("%s = %s; /* extent shadow copy */\n", shadow, expr)
				}
				sg.codegen.registerMemberPointerExtent(objIdent.Name, lhs.Member, expr, count)
			}
		}
		return ""
	}
	return ""
}

// pointerExtentAssignIdentPrefix 标量指针赋值的容量跟踪（同上，局部指针键）。
func (sg *StatementGenerator) pointerExtentAssignIdentPrefix(name string, rhs ast.Expression, indent string) string {
	base, ok := primitivePointerBase(sg.codegen.GetSymbolType(name))
	if !ok {
		return ""
	}
	elemSize := codegenPrimitiveElemSize[base]
	shadow := extentShadowVarFor(name)

	if call := cgUnwrapMalloc(sg.codegen, rhs); call != nil {
		bytes := constMallocBytes(sg.codegen, call)
		if bytes > 0 {
			if bytes%elemSize == 0 {
				sg.codegen.pointerExtentExprs[name] = fmt.Sprintf("%d", bytes/elemSize)
				sg.codegen.pointerExtentCounts[name] = bytes / elemSize
			} else {
				sg.codegen.pointerExtentExprs[name] = fmt.Sprintf("(%d / (size_t)%d)", bytes, elemSize)
				sg.codegen.pointerExtentCounts[name] = 0
			}
			if hasSurvivorOriginExpr(rhs, sg.codegen) {
				sg.codegen.pointerExtentSurvivor[name] = true
			}
			return ""
		}
		// 运行期大小：影子赋值（影子必须已在声明处发射）
		if !sg.codegen.extentShadowDeclared[shadow] {
			return ""
		}
		sizeText := cgMallocSizeText(sg.codegen, call)
		if sizeText == "" {
			return ""
		}
		sg.codegen.pointerExtentExprs[name] = fmt.Sprintf("((size_t)(%s) / (size_t)%d)", sizeText, elemSize)
		sg.codegen.pointerExtentCounts[name] = 0
		if hasSurvivorOriginExpr(rhs, sg.codegen) {
			sg.codegen.pointerExtentSurvivor[name] = true
		}
		return indent + fmt.Sprintf("%s = ((size_t)(%s) / (size_t)%d); /* extent shadow */\n",
			shadow, sizeText, elemSize)
	}
	// 别名：q = p / q = s.samples
	if src, ok := unwrapAssignSource(rhs); ok && !sg.isStringTyped(src.Name) {
		expr, has := sg.codegen.pointerExtentExprs[src.Name]
		if has && expr != "" {
			count := sg.codegen.pointerExtentCounts[src.Name]
			survivor := sg.codegen.pointerExtentSurvivor[src.Name]
			if count == 0 && sg.codegen.extentShadowDeclared[shadow] {
				sg.codegen.pointerExtentExprs[name] = expr
				sg.codegen.pointerExtentCounts[name] = 0
				if survivor {
					sg.codegen.pointerExtentSurvivor[name] = true
				}
				return indent + fmt.Sprintf("%s = %s; /* extent shadow copy */\n", shadow, expr)
			}
			sg.codegen.pointerExtentExprs[name] = expr
			sg.codegen.pointerExtentCounts[name] = count
			if survivor {
				sg.codegen.pointerExtentSurvivor[name] = true
			}
		}
	}
	return ""
}

// cgUnwrapMalloc / constMallocBytes / cgMallocSizeText / hasSurvivorOriginExpr
// ——赋值路径的辅助（与声明路径共用判定）。
func cgUnwrapMalloc(cg *CodeGenerator, expr ast.Expression) *ast.CallExpression {
	return cg.unwrapMallocLikeAST(expr)
}

// constMallocBytes 常量字节数（0 = 运行期/未知）。
func constMallocBytes(cg *CodeGenerator, call *ast.CallExpression) int {
	if call == nil || len(call.Args) == 0 {
		return 0
	}
	fnName := ""
	switch f := call.Function.(type) {
	case *ast.Identifier:
		fnName = f.Name
	case *ast.MemberAccessExpression:
		fnName = f.Member
	}
	argBytes := func(e ast.Expression) int {
		if lit, ok := e.(*ast.IntegerLiteral); ok {
			return int(lit.Value)
		}
		if sz, ok := e.(*ast.SizeOfExpression); ok {
			return codegenPrimitiveElemSize[sz.TargetType]
		}
		return 0
	}
	if fnName == "kmm_v4_calloc" {
		if len(call.Args) == 2 {
			n, sz := argBytes(call.Args[0]), argBytes(call.Args[1])
			if n > 0 && sz > 0 {
				return n * sz
			}
		}
		return 0
	}
	return argBytes(call.Args[0])
}

// cgMallocSizeText 运行期 size 实参的 C 文本（GenerateExpression 求文本）。
func cgMallocSizeText(cg *CodeGenerator, call *ast.CallExpression) string {
	if call == nil || len(call.Args) == 0 {
		return ""
	}
	return cg.expressionGenerator.GenerateExpression(call.Args[0])
}

// hasSurvivorOriginExpr RHS 是否为幸存段分配（alloc_global）。
func hasSurvivorOriginExpr(expr ast.Expression, cg *CodeGenerator) bool {
	if call := cg.unwrapMallocLikeAST(expr); call != nil {
		fnName := ""
		switch f := call.Function.(type) {
		case *ast.Identifier:
			fnName = f.Name
		case *ast.MemberAccessExpression:
			fnName = f.Member
		}
		return fnName == "kmm_v4_alloc_global" || fnName == "kmm_v4_global_alloc"
	}
	return false
}

// declAliasSource 声明初始化式的别名源容量键：
//
//	q = p        → "p"
//	q = s.samples → "s.samples"
//
// 非别名（malloc-like/表达式）返回 ""。
func declAliasSource(value ast.Expression) string {
	expr := value
	for expr != nil {
		switch e := expr.(type) {
		case *ast.ParenExpression:
			expr = e.Inner
		case *ast.TypeCastExpression:
			expr = e.Expression
		case *ast.Identifier:
			return e.Name
		case *ast.MemberAccessExpression:
			if obj, ok := e.Object.(*ast.Identifier); ok {
				return memberExtentKey(obj.Name, e.Member)
			}
			return ""
		default:
			return ""
		}
	}
	return ""
}

// ptrToIntCastSource 识别「指针→整数」纯传播强转 as<整数>(标识符)，返回源
// 指针名。仅处理无算术的纯转换：as<i64>(p) → "p"；as<i64>(p) + N 等算术
// 形式返回 ""（该逃逸已被 sema 端 pointer_int_roundtrip 拦截，不会到 codegen）。
func ptrToIntCastSource(value ast.Expression) string {
	switch e := value.(type) {
	case *ast.ParenExpression:
		return ptrToIntCastSource(e.Inner)
	case *ast.TypeCastExpression:
		if isIntegerTypeName(e.TargetType) {
			if id, ok := e.Expression.(*ast.Identifier); ok {
				return id.Name
			}
		}
		return ""
	default:
		return ""
	}
}

// RecordPtrIntTaintFromAST 记录指针→整数 round-trip 污点（整数变量 → 源指针）。
// 仅「纯传播」登记；非链或带算术的初始化清除旧污点（保守，不漏追旧值）。
func (cg *CodeGenerator) RecordPtrIntTaintFromAST(name, typeName string, value ast.Expression) {
	if !isIntegerTypeName(typeName) {
		return
	}
	if src := ptrToIntCastSource(value); src != "" {
		cg.ptrIntTaint[name] = src
	} else {
		delete(cg.ptrIntTaint, name)
	}
}

// ---------------------------------------------------------------------------
// 窄类型截断检查（item5，debug 模式；与溢出检查同一开关）
// ---------------------------------------------------------------------------

// narrowTruncHelper 目标窄类型 → 截断检查助手名（"" = 不检查）。
// f32 的精度损失是有意行为、i64/u64 无截断问题，均不检查。
func narrowTruncHelper(target string) string {
	switch target {
	case "i8":
		return "kaula_trunc_chk_i8"
	case "i16":
		return "kaula_trunc_chk_i16"
	case "i32":
		return "kaula_trunc_chk_i32"
	case "u8":
		return "kaula_trunc_chk_u8"
	case "u16":
		return "kaula_trunc_chk_u16"
	case "u32":
		return "kaula_trunc_chk_u32"
	}
	return ""
}

// isExplicitNarrowCast 判断 value 是否为显式 as<T>() 强转且目标与 target
// 一致——用户自担截断意图，不发射检查（否则 as<u8> 通道失去意义）。
func isExplicitNarrowCast(value ast.Expression, target string) bool {
	cast, ok := value.(*ast.TypeCastExpression)
	if !ok {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(cast.TargetType), target)
}

// wrapNarrowTruncCheck 对赋给窄类型变量的值表达式发射截断检查。
// 返回包装后的值表达式（单次求值——检查在助手内，不重复求值）。
func (eg *ExpressionGenerator) wrapNarrowTruncCheck(target, valueCode string, value ast.Expression) string {
	if !eg.codegen.enableOverflowCheck {
		return valueCode
	}
	helper := narrowTruncHelper(target)
	if helper == "" {
		return valueCode
	}
	if isExplicitNarrowCast(value, target) {
		return valueCode
	}
	unsigned := strings.HasPrefix(helper, "kaula_trunc_chk_u")
	if unsigned {
		return fmt.Sprintf("%s((uint64_t)(%s))", helper, valueCode)
	}
	return fmt.Sprintf("%s((int64_t)(%s))", helper, valueCode)
}
