package codegen

import (
	"fmt"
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
 *   - --release：不发射任何护栏（与溢出检查同一开关），编译期保证仍在。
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

// codegenMallocLikeNames malloc-like 分配函数的 C 名（含 std.memory 胶水最终形态）
var codegenMallocLikeNames = []string{
	"kmm_v4_alloc_global(", "kmm_v4_alloc_auto(", "kmm_v4_alloc(",
	"kmm_v4_malloc(", "kmm_v4_bump(", "std_malloc(",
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

// rawPointerTypeBase 若 t 是裸指针类型标注（T* 或 *T）返回基类型。
func rawPointerTypeBase(t string) (string, bool) {
	t = strings.TrimSpace(t)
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

// extractAllocBytesFromText 从生成的 C 初始化文本中提取 malloc-like 调用的
// 常量字节数（0 = 未知）。识别字面量与 sizeof(<C 标量>) 两种实参形态。
func extractAllocBytesFromText(initValue string) int {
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

// parseDecimalPrefix 解析十进制数字前缀。
func parseDecimalPrefix(s string) (int, bool) {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return n, i > 0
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
	if !eg.codegen.enableOverflowCheck {
		return "" // --release：与溢出检查同一开关，不发射任何护栏
	}
	ident, ok := e.Object.(*ast.Identifier)
	if !ok {
		return "" // 成员容器/嵌套索引暂不参与（保守）
	}
	sym := eg.codegen.GetSymbol(ident.Name)
	if sym == nil {
		return ""
	}
	if _, ok := primitivePointerBase(sym.Type); !ok {
		return ""
	}
	count, hasExtent := eg.codegen.pointerExtentCounts[ident.Name]
	if !hasExtent || count <= 0 {
		return ""
	}
	// 字面量索引：可证明安全 → 零检查；越界 → 仍发射护栏（debug 下
	// 运行期 FATAL；编译期错误由 sema 在无重分配场景先行报告）
	if lit, isLit := e.Index.(*ast.IntegerLiteral); isLit {
		if lit.Value < uint64(count) {
			return ""
		}
	}
	extentExpr := eg.codegen.pointerExtentExprs[ident.Name]
	if extentExpr == "" {
		return ""
	}
	idxText := eg.GenerateExpression(e.Index)
	objText := eg.GenerateExpression(e.Object)
	return fmt.Sprintf("%s[kaula_bounds_idx((uint64_t)(%s), (uint64_t)(%s))]",
		objText, idxText, extentExpr)
}
