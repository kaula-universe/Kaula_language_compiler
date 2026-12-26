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

// semaMallocLikeSet 单参 malloc 类分配函数（与 codegen IsMallocLikeCall 同口径）。
// 契约：**首参即字节数**（size）。kmm_v4_calloc 是双参（count, size），
// 首参是元素个数而非字节数，故**不在此集合**，由 unwrapMallocLike 单独识别
// 后交给 mallocLikeConstantBytes 的 calloc 分支做乘积换算。
var semaMallocLikeSet = map[string]bool{
	"std_malloc": true, "kmm_v4_malloc": true, "kmm_v4_alloc": true,
	"kmm_v4_alloc_auto": true, "kmm_v4_bump": true, "kmm_v4_global_alloc": true,
	"kmm5_alloc": true, "kmm5_alloc_zero": true, "kmm5_alloc_in": true,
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

// aliasSourceName 若 expr 是「标识符」（可被 as<T>()/括号包裹），返回该
// 标识符名；否则返回 false。用于 i32* q = p 的 extent 别名继承。
func aliasSourceName(expr ast.Expression) (string, bool) {
	for expr != nil {
		switch e := expr.(type) {
		case *ast.ParenExpression:
			expr = e.Inner
		case *ast.TypeCastExpression:
			expr = e.Expression
		case *ast.Identifier:
			return e.Name, true
		default:
			return "", false
		}
	}
	return "", false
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
			if semaMallocLikeSet[fnName] || fnName == "kmm_v4_calloc" {
				return e
			}
			return nil
		default:
			return nil
		}
	}
	return nil
}

// isReallocCall 检测表达式是否为 libc realloc 调用（穿透 as<T>()/括号）。
//
// realloc 是双参（ptr, size），首参是旧指针而非大小，故**不进入**
// semaMallocLikeSet（该集合契约是「首参即大小」，见 mallocLikeConstantBytes）。
// 但 realloc 会改变指针容量（缩/扩均可能，size 可能为变量 → 静态不可证），
// 因此它属于「容量失效」信号而非「容量来源」：p = realloc(p, N) 后 p 的
// 编译期 extent 不再可信，须跳过静态检查（运行期护栏仍按赋值跟踪兜底）。
func isReallocCall(expr ast.Expression) bool {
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
			return fnName == "realloc"
		default:
			return false
		}
	}
	return false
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
		// 别名传播：i32* q = p / q = as<i32*>(p)，继承 p 的元素容量。
		// 若来源 p 在函数内被 malloc-like 重新赋值，容量随赋值变化、
		// 静态不可证，则不继承（保守漏报不误报）。
		if srcName, ok := aliasSourceName(stmt.Value); ok {
			if srcExt := sa.pointerExtentFor(srcName); srcExt > 0 &&
				!sa.varMayReallocToMallocLike(srcName) {
				if sa.variableDeclScope() == "global" {
					sa.pointerExtentsGlobal[stmt.Name] = srcExt
				} else {
					sa.pointerExtentsLocal[stmt.Name] = srcExt
				}
			}
		}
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
// 容量失效式重赋值——malloc-like 重新赋值（p = kmm_v4_alloc(...) /
// p = as<T*>(alloc(...))）或 libc realloc（p = realloc(p, N)）。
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
					// malloc-like 重分配 或 realloc（双参，容量失效而非来源）
					if unwrapMallocLike(bin.Right) != nil || isReallocCall(bin.Right) {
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

// ==== 指针→整数 round-trip 污点追踪 ====
//
// 「i32* p = alloc(16); i64 addr = as<i64>(p) + 10000; i32* q = as<i32*>(addr)」
// 通过整数强转把指针打平、偏移后转回，绕过了 extent 护栏——q 的容量未知
// （extent=0），运行期护栏直接放行，静默越界写。
//
// 针对性补编译期：在 as<整数>(指针) 处记录污点（源指针名 + 是否被算术污染），
// 在 as<指针>(整数) 处消费污点：
//   - 纯传播（无算术）→ 恢复源指针的 extent（合法代码不丢信息，护栏继续兜）；
//   - 算术污染 → 编译错误 pointer_int_roundtrip（堵住越界逃逸）。
//
// 保守口径：只追踪「标识符」链（as<i64>(p)、addr = as<i64>(p)、
// q = as<i32*>(addr)）；函数调用返回值、成员访问等一律不追踪（漏报不误报）。

// ptrIntTaint 指针→整数 round-trip 的污点信息：srcName 是源指针变量名，
// polluted 表示该整数是否经过了算术运算（污染后 extent 不可恢复）。
type ptrIntTaint struct {
	srcName  string
	polluted bool
}

// analyzePtrToInt 分析「指针→整数」转换链。命中返回源指针变量名与污染态。
//   - as<i64>(p)          → (p, false, true)
//   - as<i64>(p) + 10000  → (p, true, true)
//   - 其他                → ok=false
func analyzePtrToInt(expr ast.Expression) (srcName string, polluted bool, ok bool) {
	switch e := expr.(type) {
	case *ast.ParenExpression:
		return analyzePtrToInt(e.Inner)
	case *ast.TypeCastExpression:
		// as<整数>(指针表达式)：穿透括号/as 到标识符。
		if isIntegerType(e.TargetType) {
			if src, found := aliasSourceName(e.Expression); found {
				return src, false, true
			}
		}
		return "", false, false
	case *ast.BinaryExpression:
		// 算术/位运算：任一操作数是 ptrToInt 链即整体污染。
		if src, _, found := analyzePtrToInt(e.Left); found {
			return src, true, true
		}
		if src, _, found := analyzePtrToInt(e.Right); found {
			return src, true, true
		}
		return "", false, false
	default:
		return "", false, false
	}
}

// intToPtrSource 识别「整数→指针」转换，返回源整数变量名。
//   - as<i32*>(addr) → (addr, true)
func intToPtrSource(expr ast.Expression) (string, bool) {
	switch e := expr.(type) {
	case *ast.ParenExpression:
		return intToPtrSource(e.Inner)
	case *ast.TypeCastExpression:
		if isPointerType(e.TargetType) {
			if id, ok := e.Expression.(*ast.Identifier); ok {
				return id.Name, true
			}
		}
		return "", false
	default:
		return "", false
	}
}

// isTrackedPointerVar 判断 name 是否是有 extent 语义的指针变量（标量基类型
// 指针，见 rawPointerElemBase + kaulaPrimitiveElemSize）。只有这类变量才有
// 「容量」可被整数 round-trip 绕过，才值得追踪。
func (sa *SemanticAnalyzer) isTrackedPointerVar(name string) bool {
	sym := sa.symbolTable.GetSymbol(name)
	if sym == nil {
		return false
	}
	base, ok := rawPointerElemBase(sym.Type)
	if !ok {
		return false
	}
	return kaulaPrimitiveElemSize[base] > 0
}

// setPtrIntTaint 记录/更新整数变量的 round-trip 污点（局部/全局分离）。
func (sa *SemanticAnalyzer) setPtrIntTaint(name, src string, polluted bool) {
	t := ptrIntTaint{srcName: src, polluted: polluted}
	if sa.variableDeclScope() == "global" {
		sa.ptrIntTaintGlobal[name] = t
	} else {
		sa.ptrIntTaintLocal[name] = t
	}
}

// clearPtrIntTaint 清除整数变量的 round-trip 污点（值被覆盖、不再源自指针）。
func (sa *SemanticAnalyzer) clearPtrIntTaint(name string) {
	delete(sa.ptrIntTaintLocal, name)
	delete(sa.ptrIntTaintGlobal, name)
}

// getPtrIntTaint 查询整数变量的 round-trip 污点（局部优先，其次全局）。
func (sa *SemanticAnalyzer) getPtrIntTaint(name string) (ptrIntTaint, bool) {
	if t, ok := sa.ptrIntTaintLocal[name]; ok {
		return t, true
	}
	t, ok := sa.ptrIntTaintGlobal[name]
	return t, ok
}

// trackPtrIntTaint 变量声明/赋值处的统一污点追踪入口。
//   - 整数变量：识别指针→整数链，记录污点（非链则清除旧污点）；
//   - 指针变量：识别整数→指针链，消费污点（污染报错 / 纯传播恢复 extent）。
func (sa *SemanticAnalyzer) trackPtrIntTaint(name, typeName string, value ast.Expression, line, col int) {
	if value == nil {
		return
	}
	if isIntegerType(typeName) {
		if src, polluted, ok := analyzePtrToInt(value); ok && sa.isTrackedPointerVar(src) {
			sa.setPtrIntTaint(name, src, polluted)
		} else {
			sa.clearPtrIntTaint(name)
		}
		return
	}
	if _, ok := rawPointerElemBase(typeName); ok {
		if intName, ok := intToPtrSource(value); ok {
			sa.consumePtrIntTaint(name, intName, line, col)
		}
	}
}

// consumePtrIntTaint 消费整数变量的 round-trip 污点：把整数转回指针时，
// 决定恢复 extent 还是报错。
func (sa *SemanticAnalyzer) consumePtrIntTaint(ptrName, intName string, line, col int) {
	taint, found := sa.getPtrIntTaint(intName)
	if !found {
		return
	}
	if taint.polluted {
		// 算术污染：extent 无法恢复，整数转回指针是危险的 transmute。
		sa.errorCollector.AddSemanticError(
			fmt.Sprintf("指针经整数强转并被算术运算污染后转回（as<指针>(%s)），容量信息已丢失，编译器无法证明越界安全", intName),
			line, col, "pointer_int_roundtrip",
			"不要通过 as<整数>(指针) 打平指针做算术偏移再转回；请用有界指针索引 p[i]（extent 护栏会自动拦截越界）",
		)
		return
	}
	// 纯传播：恢复源指针的 extent（合法代码不丢信息，护栏继续兜底）。
	if srcExt := sa.pointerExtentFor(taint.srcName); srcExt > 0 {
		if sa.variableDeclScope() == "global" {
			sa.pointerExtentsGlobal[ptrName] = srcExt
		} else {
			sa.pointerExtentsLocal[ptrName] = srcExt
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
	case "&":
		// 位与掩码：x & mask（mask 为常量非负）结果落在 [0, mask]。
		// 仅当左区间非负才成立（负数按位与结果仍可能为负，保守放弃）。
		if r.lo == r.hi && r.lo >= 0 && l.lo >= 0 {
			return intInterval{0, r.lo}, true
		}
		return intInterval{}, false
	}
	return intInterval{}, false
}

// intersect 两个区间的交集；为空返回 ok=false。
func (a intInterval) intersect(b intInterval) (intInterval, bool) {
	lo := a.lo
	if b.lo > lo {
		lo = b.lo
	}
	hi := a.hi
	if b.hi < hi {
		hi = b.hi
	}
	if lo > hi {
		return intInterval{}, false
	}
	return intInterval{lo, hi}, true
}

// snapshotVarIntervals 浅拷贝当前值域表（条件收缩前的快照）。
func (sa *SemanticAnalyzer) snapshotVarIntervals() map[string]intInterval {
	snap := make(map[string]intInterval, len(sa.varIntervals))
	for k, v := range sa.varIntervals {
		snap[k] = v
	}
	return snap
}

// restoreVarIntervals 用快照整体恢复值域表。
func (sa *SemanticAnalyzer) restoreVarIntervals(snap map[string]intInterval) {
	sa.varIntervals = make(map[string]intInterval, len(snap))
	for k, v := range snap {
		sa.varIntervals[k] = v
	}
}

// applyIntervalConditions 将分支约束收缩到值域表：
//   - 变量已有区间 → 取交集；交集为空 → 分支不可达，删除该变量（放行）；
//   - 变量无区间   → 用约束构造单侧区间（另一端用 Min/MaxInt64 表示无界）。
//
// 只收紧、绝不扩大（宁可漏报不误报）。
func (sa *SemanticAnalyzer) applyIntervalConditions(conds map[string]intInterval) {
	for name, c := range conds {
		cur, ok := sa.varIntervals[name]
		if !ok {
			sa.varIntervals[name] = c
			continue
		}
		if iv, ok := cur.intersect(c); ok {
			sa.varIntervals[name] = iv
		} else {
			// 交集为空：分支不可达，删除以放行（避免死代码误报）
			delete(sa.varIntervals, name)
		}
	}
}

// extractIntervalConditions 从布尔条件提取 then/else 分支的变量区间收缩。
// 仅处理「变量 比较 常量」与「常量 比较 变量」的单个比较（不含 &&/||）。
// 返回 then 分支收缩、else 分支收缩（else 即条件取反后的区间）。
func (sa *SemanticAnalyzer) extractIntervalConditions(cond ast.Expression) (map[string]intInterval, map[string]intInterval) {
	then := map[string]intInterval{}
	els := map[string]intInterval{}
	bin, ok := cond.(*ast.BinaryExpression)
	if !ok {
		return then, els
	}
	// 提取「标识符」与「常量」两侧；常量用区间收紧必须 lo==hi。
	var idName string
	var c intInterval
	var idLeft bool // id 在左操作数
	if lid, ok := bin.Left.(*ast.Identifier); ok {
		if civ, ok := sa.intervalOf(bin.Right); ok && civ.lo == civ.hi {
			idName, c, idLeft = lid.Name, civ, true
		}
	} else if rid, ok := bin.Right.(*ast.Identifier); ok {
		if civ, ok := sa.intervalOf(bin.Left); ok && civ.lo == civ.hi {
			idName, c, idLeft = rid.Name, civ, false
		}
	}
	if idName == "" {
		return then, els
	}
	n := c.lo
	// 统一为「id 与 n」的比较，按 id 在左/右规整 operator。
	op := bin.Operator
	if !idLeft {
		// 常量在左：翻转方向（N < id 等价 id > N）
		switch op {
		case "<":
			op = ">"
		case "<=":
			op = ">="
		case ">":
			op = "<"
		case ">=":
			op = "<="
		}
	}
	switch op {
	case "<": // id < n → then hi=n-1；else lo=n
		if hi, ok := subI64(n, 1); ok {
			then[idName] = intInterval{math.MinInt64, hi}
			els[idName] = intInterval{n, math.MaxInt64}
		}
	case "<=": // id <= n → then hi=n；else lo=n+1
		if lo, ok := addI64(n, 1); ok {
			then[idName] = intInterval{math.MinInt64, n}
			els[idName] = intInterval{lo, math.MaxInt64}
		}
	case ">": // id > n → then lo=n+1；else hi=n
		if lo, ok := addI64(n, 1); ok {
			then[idName] = intInterval{lo, math.MaxInt64}
			els[idName] = intInterval{math.MinInt64, n}
		}
	case ">=": // id >= n → then lo=n；else hi=n-1
		if hi, ok := subI64(n, 1); ok {
			then[idName] = intInterval{n, math.MaxInt64}
			els[idName] = intInterval{math.MinInt64, hi}
		}
	}
	return then, els
}

// rangeVariableInterval 求 for..in range(...) 循环变量的编译期区间。
// range(N) → [0, N)；range(s, e) → [s, e)；range(s, e, step) 步长可负。
// 仅 start/end/step 均为编译期常量时返回 ok=true。
func (sa *SemanticAnalyzer) rangeVariableInterval(iterable ast.Expression) (intInterval, bool) {
	call, ok := iterable.(*ast.CallExpression)
	if !ok {
		return intInterval{}, false
	}
	id, ok := call.Function.(*ast.Identifier)
	if !ok || id.Name != "range" {
		return intInterval{}, false
	}
	constOf := func(e ast.Expression) (int64, bool) {
		iv, ok := sa.intervalOf(e)
		if !ok || iv.lo != iv.hi {
			return 0, false
		}
		return iv.lo, true
	}
	switch len(call.Args) {
	case 1: // range(N)
		end, ok := constOf(call.Args[0])
		if !ok || end <= 0 || end == math.MinInt64 {
			return intInterval{}, false
		}
		return intInterval{0, end - 1}, true
	case 2, 3: // range(s, e[, step])
		start, ok := constOf(call.Args[0])
		if !ok || start == math.MinInt64 {
			return intInterval{}, false
		}
		end, ok := constOf(call.Args[1])
		if !ok || end == math.MinInt64 {
			return intInterval{}, false
		}
		step := int64(1)
		if len(call.Args) == 3 {
			s, ok := constOf(call.Args[2])
			if !ok || s == 0 {
				return intInterval{}, false
			}
			step = s
		}
		if step > 0 {
			if start >= end {
				return intInterval{}, false // 空区间
			}
			return intInterval{start, end - 1}, true
		}
		// step < 0：倒序 [end+1, start]
		if start <= end {
			return intInterval{}, false
		}
		return intInterval{end + 1, start}, true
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
		// 值域可证安全 → 标注给 codegen，debug 下同样省略护栏（"尽量少插"）。
		expr.BoundsProvenSafe = true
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
