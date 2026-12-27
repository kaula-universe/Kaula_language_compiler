package codegen

import (
	"crypto/sha256"
	"fmt"
	"kaula/internal/ast"
	"strings"
)

// Closures capture values. Environments are translation-unit owned and live until
// process exit: copying a closure never leaves a pointer into a returned C frame.
// This conservative lifetime also permits arbitrary aggregate/array storage.
const closureRuntime = `
#ifndef KAULA_CLOSURE_RUNTIME
#define KAULA_CLOSURE_RUNTIME
#include <stdlib.h>
#include <string.h>
typedef struct _kaula_closure_allocation { struct _kaula_closure_allocation *next; } _kaula_closure_allocation;
static _kaula_closure_allocation *_kaula_closure_allocations;
static void _kaula_closure_cleanup(void) {
    while (_kaula_closure_allocations) {
        _kaula_closure_allocation *p = _kaula_closure_allocations;
        _kaula_closure_allocations = p->next;
        free(p);
    }
}
static void *_kaula_closure_alloc(size_t n) {
    if (!_kaula_closure_allocations && atexit(_kaula_closure_cleanup)) abort();
    _kaula_closure_allocation *p = malloc(sizeof(*p) + n);
    if (!p) abort();
    p->next = _kaula_closure_allocations;
    _kaula_closure_allocations = p;
    return p + 1;
}
#endif
`

func closureParts(t string) ([]string, bool) {
	if !strings.HasPrefix(t, "closure<") || !strings.HasSuffix(t, ">") {
		return nil, false
	}
	parts := splitTopLevelCommas(t[8 : len(t)-1])
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts, true
}

// canonicalClosureType 规范化闭包类型字符串（去除参数两端空格），用于
// 生成稳定的 C 结构体名。sema 侧已按同一规则比较类型，代码生成侧必须
// 一致，否则 `closure<i64,i64,i64>` 与 `closure<i64, i64, i64>` 会生成
// 两个不同的 typedef，导致「类型检查通过、C 编译失败」。
func canonicalClosureType(t string) string {
	parts, ok := closureParts(t)
	if !ok {
		return t
	}
	return "closure<" + strings.Join(parts, ",") + ">"
}
func lambdaType(e *ast.LambdaExpression) string {
	p := append([]string(nil), e.ParamTypes...)
	for i := range p {
		if p[i] == "" || p[i] == "auto" {
			p[i] = "i64"
		}
	}
	r := e.ReturnType
	if r == "" {
		r = "void"
	}
	return "closure<" + strings.Join(append(p, r), ",") + ">"
}
func (tg *TypeGenerator) closureType(t string) (string, bool) {
	p, ok := closureParts(t)
	if !ok {
		return "", false
	}
	canonical := canonicalClosureType(t)
	name := fmt.Sprintf("_kaula_closure_%x", sha256.Sum256([]byte(canonical)))[:31]
	args := []string{"void*"}
	for _, a := range p[:len(p)-1] {
		args = append(args, tg.MapKaulaTypeToC(strings.TrimSpace(a)))
	}
	ret := tg.MapKaulaTypeToC(strings.TrimSpace(p[len(p)-1]))
	if tg.codegen != nil {
		marker := "#ifndef " + name + "_DEFINED"
		if !strings.Contains(tg.codegen.closureTypeCode.String(), marker) {
			tg.codegen.closureTypeCode.WriteString(fmt.Sprintf("%s\n#define %s_DEFINED\ntypedef struct { %s (*call)(%s); void *env; } %s;\n#endif\n", marker, name, ret, strings.Join(args, ", "), name))
		}
	}
	return name, true
}
func (eg *ExpressionGenerator) GenerateLambdaExpression(e *ast.LambdaExpression) string {
	cg := eg.codegen
	if cg.IsFreestanding() {
		cg.error("capturing closures require hosted allocation")
		return "0"
	}
	if !strings.Contains(cg.genericTypeCode.String(), "#define KAULA_CLOSURE_RUNTIME") {
		cg.genericTypeCode.WriteString(closureRuntime)
	}
	ct := cg.typeGenerator.MapKaulaTypeToC(lambdaType(e))
	name := fmt.Sprintf("_kaula_lambda_%d", cg.lambdaCounter)
	cg.lambdaCounter++
	fields, values := []string{}, []string{}
	for _, n := range e.Captures {
		s := cg.GetSymbol(n)
		if s == nil {
			cg.error("unknown closure capture: " + n)
			continue
		}
		t := cg.typeGenerator.convertType(s.Type, false)
		if t != "String" && !strings.HasPrefix(t, "_kaula_closure_") && !isClosureScalar(s.Type) {
			cg.error("closure capture requires a scalar, string, or closure value: " + n)
			continue
		}
		fields = append(fields, formatCVarDecl(t, n)+";")
		value := eg.GenerateExpression(&ast.Identifier{Name: n})
		values = append(values, fmt.Sprintf("%s_created->%s = %s;", name, n, value))
		if t == "String" {
			values = append(values, fmt.Sprintf("{ char *copy = _kaula_closure_alloc(%[1]s_created->%[2]s.len + 1); memcpy(copy, %[1]s_created->%[2]s.ptr, %[1]s_created->%[2]s.len); copy[%[1]s_created->%[2]s.len] = 0; %[1]s_created->%[2]s.ptr = copy; }", name, n))
		}
	}
	if len(fields) == 0 {
		fields = append(fields, "char unused;")
	}
	// Environment declarations precede nested lambda definitions.
	cg.lambdaDefinitions = append(cg.lambdaDefinitions, fmt.Sprintf("typedef struct { %s } %s_env;\n", strings.Join(fields, " "), name))
	// Lambda bodies are emitted as standalone C functions. Do not inherit the
	// enclosing function's runtime KMM scope bookkeeping: a return in this body
	// must only pop scopes opened by the lambda itself.
	savedKmmDepth := cg.kmmScopeDepth
	savedEmitsPromote := cg.funcEmitsPromote
	savedHasCheckpoint := cg.funcHasKMMCheckpoint
	savedStopScope := cg.survivorStopScope
	// #[no_kmm] 同理不跨作用域继承：lambda 体是独立 C 函数，按自己的
	// 生命周期管理规则处理（默认开启常规 KMM 骨架），生成完恢复外层状态。
	savedNoKMM := cg.SetFuncNoKMM(false)
	cg.kmmScopeDepth = 0
	cg.funcEmitsPromote = false
	cg.funcHasKMMCheckpoint = false

	cg.EnterScope("lambda")
	// lambda 是独立的函数边界：return 路径的 per-object 回收不得越过它去
	// 释放外层函数的局部变量（否则 lambda 体里会生成 __kaula_deepfree_<外层类型>(外层变量)，
	// 在外层作用域之外引用未声明标识符，C 编译直接失败）。
	cg.survivorStopScope = cg.GetCurrentScope()
	// V5 region 自动配对回收是 per-function 状态：lambda 体内不做自动回收
	// （保守让路给手动配对，防外层函数的自动回收集合泄漏进 lambda 上下文），
	// 生成完恢复外层状态——外层已登记的变量在后续作用域出口照常回收。
	savedRegionAutoVars := cg.regionAutoVars
	savedRegionAutoScopes := cg.regionAutoScopes
	savedRegionAutoOrder := cg.regionAutoOrder
	cg.ResetRegionAutoState()
	previous := cg.currentCaptureSet
	cg.currentCaptureSet = nil
	oldAliases := eg.closureAliases
	eg.closureAliases = map[string]string{}
	for _, n := range e.Captures {
		eg.closureAliases[n] = "env->" + n
	}
	params := []string{"void *_environment"}
	for i, n := range e.Params {
		t := "i64"
		if i < len(e.ParamTypes) && e.ParamTypes[i] != "auto" && e.ParamTypes[i] != "" {
			t = e.ParamTypes[i]
		}
		cg.AddSymbol(n, t, false, "lambda_param", 0, 0)
		params = append(params, formatCVarDecl(cg.typeGenerator.convertType(t, false), n))
		delete(eg.closureAliases, n)
	}
	oldRet := cg.currentFunctionReturnType
	cg.currentFunctionReturnType = e.ReturnType
	var body strings.Builder
	for _, s := range e.Body {
		body.WriteString(cg.statementGenerator.GenerateStatement(s))
	}
	cg.currentFunctionReturnType = oldRet
	cg.currentCaptureSet = previous
	eg.closureAliases = oldAliases
	cg.ExitScope()
	cg.survivorStopScope = savedStopScope
	// 恢复外层函数的 region 自动回收状态（lambda 内登记已随 Reset 清空）
	cg.regionAutoVars = savedRegionAutoVars
	cg.regionAutoScopes = savedRegionAutoScopes
	cg.regionAutoOrder = savedRegionAutoOrder
	cg.SetFuncNoKMM(savedNoKMM)
	cg.kmmScopeDepth = savedKmmDepth
	cg.funcEmitsPromote = savedEmitsPromote
	cg.funcHasKMMCheckpoint = savedHasCheckpoint
	ret := "void"
	if e.ReturnType != "" {
		ret = cg.typeGenerator.convertType(e.ReturnType, false)
	}
	cg.lambdaDefinitions = append(cg.lambdaDefinitions, fmt.Sprintf("static %s %s(%s) { %s_env *env = _environment;\n%s\n}\n", ret, name, strings.Join(params, ", "), name, body.String()))
	return fmt.Sprintf("({ %[1]s_env *%[1]s_created = _kaula_closure_alloc(sizeof(%[1]s_env)); %[2]s (%[3]s){%[1]s, %[1]s_created}; })", name, strings.Join(values, " "), ct)
}
func isClosureScalar(t string) bool {
	switch t {
	case "i8", "i16", "i32", "i64", "u8", "u16", "u32", "u64", "f32", "f64", "bool", "char":
		return true
	}
	return false
}
func (eg *ExpressionGenerator) closureExpressionType(e ast.Expression) string {
	switch x := e.(type) {
	case *ast.LambdaExpression:
		return lambdaType(x)
	case *ast.Identifier:
		if eg.codegen.currentScope == nil {
			return ""
		}
		if s := eg.codegen.GetSymbol(x.Name); s != nil {
			return eg.codegen.resolveTypeAlias(s.Type)
		}
	case *ast.MemberAccessExpression:
		// obj.field 作为闭包字段调用：字段类型经别名解析后若是 closure<...>
		// 则走闭包调用，否则方法调用路径会退化成 Object_field(...)。
		if t := eg.memberFieldKaulaType(x); t != "" {
			return eg.codegen.resolveTypeAlias(t)
		}
	case *ast.ParenExpression:
		return eg.closureExpressionType(x.Inner)
	case *ast.CallExpression:
		if p, ok := closureParts(eg.closureExpressionType(x.Function)); ok {
			return strings.TrimSpace(p[len(p)-1])
		}
		if id, ok := x.Function.(*ast.Identifier); ok {
			if eg.codegen.program == nil {
				return ""
			}
			if f := eg.codegen.program.FindFunction(id.Name); f != nil {
				return f.ReturnType
			}
		}
	}
	return ""
}
func (eg *ExpressionGenerator) generateClosureCall(e *ast.CallExpression) (string, bool) {
	if _, ok := closureParts(eg.closureExpressionType(e.Function)); !ok {
		return "", false
	}
	name := fmt.Sprintf("_closure_call_%d", eg.codegen.lambdaCounter)
	eg.codegen.lambdaCounter++
	args := []string{name + ".env"}
	for _, a := range e.Args {
		args = append(args, eg.GenerateExpression(a))
	}
	return fmt.Sprintf("({ __auto_type %s = %s; %s.call(%s); })", name, eg.GenerateExpression(e.Function), name, strings.Join(args, ", ")), true
}
