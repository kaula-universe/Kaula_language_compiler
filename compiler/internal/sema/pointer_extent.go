package sema

import (
	"fmt"
	"math"
	"reflect"
	"strings"

	"kaula/internal/ast"
)

/*
 * 有界指针（Extent-Tracked Raw Pointers）——编译期边界验证
 *
 * == 根源 ==
 *
 * Kaula 的裸指针安全问题不在指针本身，而在「分配点的信息在使用点丢失」：
 * 每次 kmm_v4_alloc(64) 的 64 是调用的必要参数（分配器契约），编译器
 * 本来就知道这块内存的字节数——但 p[i] 访问时从未被验证。
 *
 * 本模块在分配点捕获常量字节数、换算为元素容量（extent），在 p[i] 的
 * 常量字面量索引处做编译期验证：
 *   - 越界 → 编译错误 pointer_index_out_of_bounds（--release 也生效，
 *     这是编译期保证而非 debug 专属）；
 *   - 可证明安全 → 不发射任何运行期检查（codegen 侧同规则）。
 *
 * == 消除误报的保守口径（缺一即跳过检查）==
 *   - 只认标量基类型的指针（如 i32*, u8*, char* 等）；class 句柄（Node*）、
 *     struct 指针、adopt 别名一律不参与——它们由 SOR/作用域机制托管；
 *   - 变量在函数体内任何位置被重新 malloc-like 赋值 → 该变量的编译期
 *     检查整体跳过（容量随赋值变化，静态不可证；运行期护栏由 codegen
 *     按赋值顺序动态跟踪最新容量，见 codegen pointerExtents）；
 *   - 仅字面量索引参与编译期验证（运行期索引走 debug 护栏）。
 *
 * 兼容性：--release 不发射任何新指令（运行期护栏与溢出检查共用
 * enableOverflowCheck = !Release 开关）；合法代码零影响。
 */

// kaulaPrimitiveElemSize 标量基类型 → 元素字节数（0 = 非标量/未知）
var kaulaPrimitiveElemSize = map[string]int{
	"i8": 1, "i16": 2, "i32": 4, "i64": 8,
	"u8": 1, "u16": 2, "u32": 4, "u64": 8,
	"f32": 4, "f64": 8,
	"bool": 1, "bool_t": 1, "char": 1,
	"int": 8, "float": 4, "double": 8,
	"i64_t": 8, "u64_t": 8,
}

// semaMallocLikeSet 单参 malloc 类分配函数（与 codegen IsMallocLikeCall 同口径）
var semaMallocLikeSet = map[string]bool{
	"std_malloc": true, "kmm_v4_malloc": true, "kmm_v4_alloc": true,
	"kmm_v4_alloc_auto": true, "kmm_v4_bump": true, "kmm_v4_global_alloc": true,
}

// rawPointerElemBase 若 t 是裸指针类型标注（T* 或 *T），返回基类型名。
// class 句柄/adopt 别名等非标量基类型由调用方按 kaulaPrimitiveElemSize 过滤。
func rawPointerElemBase(t string) (string, bool) {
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
		return "", false // void() 透明指针与 void* 不参与
	}
	return base, true
}

// unwrapMallocLike 穿透 as<T>() / 括号包装，取出 malloc 类调用表达式。
func unwrapMallocLike(expr ast.Expression) *ast.CallExpression {
	for expr != nil {
		switch e := expr.(type) {
		case *ast.ParenExpression:
			expr = e.Inner
		case *ast.TypeCastExpression:
			expr = e.Expression
		case *ast.CallExpression:
			fnName := ""
			switch f := e.Function.(type) {
			case *ast.Identifier:
				fnName = f.Name
			case *ast.MemberAccessExpression:
				fnName = f.Member
			}
			if semaMallocLikeSet[fnName] {
				return e
			}
			return nil
		default:
			return nil
		}
	}
	return nil
}

// mallocLikeConstantBytes 提取 malloc 类调用的常量字节数（0 = 未知）。
// 支持：单参函数的字面量 / sizeof(标量)；kmm_v4_calloc(n, size) 双参乘积。
func (sa *SemanticAnalyzer) mallocLikeConstantBytes(expr ast.Expression) int {
	call := unwrapMallocLike(expr)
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
			return kaulaPrimitiveElemSize[sz.TargetType]
		}
		return 0
	}
	if fnName == "kmm_v4_calloc" {
		if len(call.Args) == 2 {
			n, s := argBytes(call.Args[0]), argBytes(call.Args[1])
			if n > 0 && s > 0 {
				return n * s
			}
		}
		return 0
	}
	return argBytes(call.Args[0])
}

// registerPointerExtentFromDecl 在变量声明处登记元素容量（ extent）。
// 全局变量与局部变量分开登记：函数体分析开始时清空 local 表
// （防止上一函数的同类名容量污染类方法/嵌套函数）。
func (sa *SemanticAnalyzer) registerPointerExtentFromDecl(stmt *ast.VariableDeclaration) {
	if stmt == nil || stmt.Value == nil {
		return
	}
	base, ok := rawPointerElemBase(stmt.Type)
	if !ok {
		return
	}
	elemSize := kaulaPrimitiveElemSize[base]
	if elemSize <= 0 {
		return
	}
	bytes := sa.mallocLikeConstantBytes(stmt.Value)
	if bytes <= 0 || bytes%elemSize != 0 {
		return
	}
	ext := bytes / elemSize
	if ext <= 0 {
		return
	}
	if sa.variableDeclScope() == "global" {
		sa.pointerExtentsGlobal[stmt.Name] = ext
	} else {
		sa.pointerExtentsLocal[stmt.Name] = ext
	}
}

// pointerExtentFor 查询变量的元素容量（局部优先，其次全局；0 = 未知）。
func (sa *SemanticAnalyzer) pointerExtentFor(name string) int {
	if ext, ok := sa.pointerExtentsLocal[name]; ok {
		return ext
	}
	return sa.pointerExtentsGlobal[name]
}

// varMayReallocToMallocLike 反射扫描当前函数体：变量 name 是否存在
// malloc-like 重新赋值（p = kmm_v4_alloc(...) / p = as<T*>(alloc(...))）。
// 命中则容量随赋值变化，编译期静态不可证 → 跳过该变量的编译期检查
// （运行期护栏由 codegen 按赋值顺序动态跟踪，仍能兜底）。
func (sa *SemanticAnalyzer) varMayReallocToMallocLike(name string) bool {
	if sa.currentFunction == nil || sa.currentFunction.Body == nil {
		return false
	}
	hazard := false
	scanMallocReassign(reflect.ValueOf(sa.currentFunction.Body), name, &hazard)
	return hazard
}

// scanMallocReassign 反射式遍历 AST，检测对 name 的 malloc-like 重新赋值。
// 必须在指针值上做节点判定（接口下降到结构体值后 *ast.X 分支不命中），
// 与 codegen 侧 scanStringVarHazards 同一教训。
func scanMallocReassign(v reflect.Value, name string, hazard *bool) {
	if *hazard || !v.IsValid() {
		return
	}
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return
		}
		scanMallocReassign(v.Elem(), name, hazard)
	case reflect.Ptr:
		if v.IsNil() {
			return
		}
		if bin, ok := v.Interface().(*ast.BinaryExpression); ok {
			if bin.Operator == "=" || bin.Operator == "ASSIGN" {
				if id, ok := bin.Left.(*ast.Identifier); ok && id.Name == name {
					if unwrapMallocLike(bin.Right) != nil {
						*hazard = true
						return
					}
				}
			}
		}
		scanMallocReassign(v.Elem(), name, hazard)
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			scanMallocReassign(v.Index(i), name, hazard)
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).PkgPath != "" {
				continue
			}
			scanMallocReassign(v.Field(i), name, hazard)
		}
	}
}

// ==== 值域分析（interval / constant propagation）====
//
// 把 p[idx] 的索引 idx 推导为编译期可证的整数区间 [lo, hi]，使 --release
// 下同样拦截「变量索引」越界（不只字面量 p[100]），并补上负数索引。
//
// 覆盖：字面量（含 -N）、整型变量（varIntervals）、括号、+、-、*、
// %（按除数收紧）。除法/类型转换/函数调用等返回 unknown（放行）。
//
// 保守正确性：所有算术做 int64 溢出检测，溢出即 unknown；区间跨边界
// （如 [0,100] 覆盖 [0,4) 又超出）一律放行——宁可漏报，绝不误报。

// intInterval 编译期整数区间 [lo, hi]（含端点）。
type intInterval struct {
	lo int64
	hi int64
}

// addI64/subI64/mulI64 溢出安全算术：任一溢出返回 ok=false。
func addI64(a, b int64) (int64, bool) {
	s := a + b
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, false
	}
	return s, true
}

func subI64(a, b int64) (int64, bool) {
	if b == math.MinInt64 {
		return 0, false // -MinInt64 溢出
	}
	return addI64(a, -b)
}

func mulI64(a, b int64) (int64, bool) {
	if a == 0 || b == 0 {
		return 0, true
	}
	if a == math.MinInt64 || b == math.MinInt64 {
		return 0, false // 保守：MinInt64 乘法易溢出，证不出即放行
	}
	r := a * b
	if r/b != a {
		return 0, false
	}
	return r, true
}

// intervalOf 递归推导表达式的编译期整数区间；拿不到返回 ok=false。
func (sa *SemanticAnalyzer) intervalOf(expr ast.Expression) (intInterval, bool) {
	switch e := expr.(type) {
	case *ast.IntegerLiteral:
		if e.Value > math.MaxInt64 {
			return intInterval{}, false
		}
		v := int64(e.Value)
		return intInterval{v, v}, true
	case *ast.ParenExpression:
		return sa.intervalOf(e.Inner)
	case *ast.Identifier:
		if iv, ok := sa.varIntervals[e.Name]; ok {
			return iv, true
		}
		return intInterval{}, false
	case *ast.UnaryExpression:
		switch e.Operator {
		case "-":
			in, ok := sa.intervalOf(e.Right)
			if !ok || in.lo == math.MinInt64 {
				return intInterval{}, false
			}
			lo, ok1 := subI64(0, in.hi)
			hi, ok2 := subI64(0, in.lo)
			if !ok1 || !ok2 {
				return intInterval{}, false
			}
			return intInterval{lo, hi}, true
		case "+":
			return sa.intervalOf(e.Right)
		}
		return intInterval{}, false
	case *ast.BinaryExpression:
		return sa.intervalOfBinary(e)
	}
	return intInterval{}, false
}

// intervalOfBinary 二元运算的区间推导（保守，溢出/不支持即 unknown）。
func (sa *SemanticAnalyzer) intervalOfBinary(e *ast.BinaryExpression) (intInterval, bool) {
	l, ok := sa.intervalOf(e.Left)
	if !ok {
		return intInterval{}, false
	}
	r, ok := sa.intervalOf(e.Right)
	if !ok {
		return intInterval{}, false
	}
	switch e.Operator {
	case "+":
		lo, ok1 := addI64(l.lo, r.lo)
		hi, ok2 := addI64(l.hi, r.hi)
		if !ok1 || !ok2 {
			return intInterval{}, false
		}
		return intInterval{lo, hi}, true
	case "-":
		lo, ok1 := subI64(l.lo, r.hi)
		hi, ok2 := subI64(l.hi, r.lo)
		if !ok1 || !ok2 {
			return intInterval{}, false
		}
		return intInterval{lo, hi}, true
	case "*":
		var lo, hi int64
		first := true
		for _, a := range [2]int64{l.lo, l.hi} {
			for _, b := range [2]int64{r.lo, r.hi} {
				p, ok := mulI64(a, b)
				if !ok {
					return intInterval{}, false
				}
				if first {
					lo, hi, first = p, p, false
				} else {
					if p < lo {
						lo = p
					}
					if p > hi {
						hi = p
					}
				}
			}
		}
		return intInterval{lo, hi}, true
	case "%":
		// 取模：结果绝对值 < |除数|。仅除数为常量正数时收紧。
		if r.lo == r.hi && r.lo > 0 {
			m := r.lo
			if l.lo >= 0 {
				return intInterval{0, m - 1}, true
			}
			return intInterval{-(m - 1), m - 1}, true
		}
		return intInterval{}, false
	}
	return intInterval{}, false
}

// checkPointerIndexBounds 有界指针的编译期边界验证（analyzeIndexExpression 调用点）。
// 全部条件都满足才验证：标识符对象 + 标量基指针 + 已登记常量容量 +
// 字面量索引 + 函数内无 malloc-like 重新赋值。任一不满足 → 静默放行
// （运行期护栏兜底或本就不可静态判定）。
func (sa *SemanticAnalyzer) checkPointerIndexBounds(expr *ast.IndexExpression) {
	if expr == nil {
		return
	}
	id, ok := expr.Object.(*ast.Identifier)
	if !ok {
		return
	}
	sym := sa.symbolTable.GetSymbol(id.Name)
	if sym == nil {
		return
	}
	base, ok := rawPointerElemBase(sym.Type)
	if !ok {
		return
	}
	elemSize := kaulaPrimitiveElemSize[base]
	if elemSize <= 0 {
		return
	}
	ext := sa.pointerExtentFor(id.Name)
	if ext <= 0 {
		return
	}
	// 索引取值：值域分析推导编译期区间 [lo, hi]；拿不到 → 静默放行
	// （运行期护栏兜底，见 codegen）。
	iv, ok := sa.intervalOf(expr.Index)
	if !ok {
		return
	}
	if sa.varMayReallocToMallocLike(id.Name) {
		return
	}
	// 区间判定：
	//   [0, hi<ext) → 可证安全，放行
	//   hi < 0      → 负数索引，一定越界
	//   lo >= ext   → 下界已超容量，一定越界
	//   其余（跨边界）→ 无法静态确定，放行（保守漏报不误报）
	if iv.lo >= 0 && iv.hi < int64(ext) {
		return
	}
	if iv.hi < 0 {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("指针 '%s' 索引越界：index 区间 [%d,%d] 为负（数组索引从 0 开始）",
				id.Name, iv.lo, iv.hi),
			expr.Pos.Line, expr.Pos.Column,
			"pointer_index_out_of_bounds",
			"负数索引一定越界；改用非负索引",
		)
		return
	}
	if iv.lo >= int64(ext) {
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("指针 '%s' 索引越界：index 区间 [%d,%d] 超出分配容量 %d 个 %s 元素（%d 字节）",
				id.Name, iv.lo, iv.hi, ext, base, ext*elemSize),
			expr.Pos.Line, expr.Pos.Column,
			"pointer_index_out_of_bounds",
			"分配点容量由 malloc-like 调用的字节数换算（bytes/sizeof(elem)）；加大分配或改小索引",
		)
		return
	}
	// 跨边界：无法确定，放行
}
