package opt

import (
	"fmt"
	"strings"

	"kaula/internal/ast"
)

/*
 * licmOptimizer 在 AST 层做保守的循环不变量外提（Loop-Invariant Code Motion）。
 *
 * 动机：codegen 是逐表达式拼 C 字符串的发射器，本身没有 IR/CSE/LICM；
 * 而循环体里常夹着 KMM 运行时调用与不透明写，GCC 的别名分析容易卡住，
 * 导致纯算术/比较不变量每轮重复计算。把这类表达式提到 while 的 preheader，
 * 既能直接省掉每轮计算，也让后端更容易做后续优化。
 *
 * 安全边界（零回归优先，任一不满足即整体放弃该函数的 LICM）：
 *  1. 只外提「纯、非陷阱」的 BinaryExpression：比较 / 位运算；
 *     Release 模式额外允许 + - *（debug 下这些运算带溢出检查，若循环 0 次，
 *     外提会把本不会触发的溢出提前触发，故 debug 不外提）；
 *     绝不外提 /、%、移位、调用、下标、成员、字符串、内存分配。
 *     字符串字面量与 string 类型标识符一律排除：字面量拼接在 codegen 里有
 *     上下文敏感的编译期折叠（如 string_create("a" + "b") 期待 C const char*），
 *     外提后会变成 String 结构体，破坏折叠；string 的 + 还会触发堆分配。
 *  2. 操作数只能是字面量，或「整个函数内从未被赋值、未取地址、非全局」的标识符；
 *     这样无论循环里有无 opaque 调用、别名写或并发，都不可能改变其值。
 *  3. 只有完全识别的语句/表达式形态才改写；遇到未知节点直接跳过整个函数，
 *     绝不猜测语义、绝不漏改半个表达式。
 *  4. 外提目标是 preheader 中新声明的 `__kaula_licm_N`（__auto_type 标量），
 *     不引入任何堆分配、不新增内存管理路径；循环 0 次时多做一次纯标量计算，
 *     无副作用、无可见语义差异。
 *  5. 函数若为 conc / prefix / asm / 含 await·spawn·yield 等特殊控制流则整体跳过。
 */
type licmOptimizer struct {
	opts        Options
	usedNames   map[string]bool
	seq         int
	hoisted     int
	skippedFunc bool
}

type licmEnv struct {
	globals    map[string]bool // 顶层变量/常量名（可能被 opaque 调用改写）
	loopAssign map[string]bool // 循环体内被赋值/重声明的标识符
	addrTaken  map[string]bool // 函数内被取地址/解引用的标识符（可能被间接写穿）
	stringVars map[string]bool // string 类型局部/形参，不参与外提运算
	p          *licmOptimizer
}

func (p *licmOptimizer) run(program *ast.Program) {
	if program == nil || !p.opts.EnableLICM {
		return
	}
	p.usedNames = make(map[string]bool)
	// 收集程序里所有已出现标识符，避免合成名碰撞
	collectAllIdentifiers(program, p.usedNames)

	globals := make(map[string]bool)
	for _, s := range program.Statements {
		switch d := s.(type) {
		case *ast.VariableDeclaration:
			globals[d.Name] = true
		case *ast.FunctionStatement:
			if d.Name != "" {
				globals[d.Name] = true
			}
		}
	}

	// 第一遍：对所有函数做一次静态可见性收集（供调用关系之外的保守判定）
	for _, s := range program.Statements {
		fn, ok := s.(*ast.FunctionStatement)
		if !ok {
			continue
		}
		p.optimizeFunction(fn, globals)
	}
}

func (p *licmOptimizer) optimizeFunction(fn *ast.FunctionStatement, globals map[string]bool) {
	if fn == nil || fn.Body == nil || len(fn.Body) == 0 {
		return
	}
	// 特殊函数/控制流整体跳过
	if fn.IsAsm || fn.IsConcurrent || fn.AsmBody != "" || fn.Generic ||
		fn.PrefixName != "" ||
		fn.Annotation == ast.TreeAnnotationPrefix || fn.Annotation == ast.TreeAnnotationRoot {
		return
	}
	if hasAttr(fn.Attributes, "conc") || hasAttr(fn.Attributes, "prefix") ||
		hasAttr(fn.Attributes, "asm") || hasAttr(fn.Attributes, "tree") {
		return
	}

	env := &licmEnv{
		globals:    globals,
		loopAssign: make(map[string]bool),
		addrTaken:  make(map[string]bool),
		stringVars: make(map[string]bool),
		p:          p,
	}
	collectStringVars(fn.Body, env.stringVars)
	if !collectInvariants(fn.Body, false, env.loopAssign, env.addrTaken) {
		return // 含未知语句/表达式形态，放弃整个函数
	}

	fn.Body = p.rewriteStmtList(fn.Body, env)
}

func hasAttr(attrs []*ast.Attribute, name string) bool {
	for _, a := range attrs {
		if a != nil && a.Name == name {
			return true
		}
	}
	return false
}

// collectInvariants 扫描函数体，收集：
//   - loopAssign：循环体内被赋值/重声明/自增的标识符（每次迭代可能变化）；
//   - addrTaken：函数内被取地址或解引用赋值的标识符（可能被 opaque 调用间接改写）。
//
// 循环外一次性初始化的局部变量（如 while 之前的 i64 mask = 255）不属于
// loopAssign，是合法的循环不变量。返回 false 表示遇到未知节点，调用方必须
// 放弃整个函数。
func collectInvariants(stmts []ast.Statement, inLoop bool,
	loopAssign, addrTaken map[string]bool) bool {
	for _, s := range stmts {
		switch st := s.(type) {
		case nil:
			continue
		case *ast.VariableDeclaration:
			if inLoop {
				loopAssign[st.Name] = true
				for _, m := range st.More {
					if m != nil {
						loopAssign[m.Name] = true
					}
				}
			}
			if st.Value != nil && !collectInvariantsExpr(st.Value, inLoop, loopAssign, addrTaken) {
				return false
			}
		case *ast.ExpressionStatement:
			if st.Expression != nil && !collectInvariantsExpr(st.Expression, inLoop, loopAssign, addrTaken) {
				return false
			}
		case *ast.ReturnStatement:
			if st.Value != nil && !collectInvariantsExpr(st.Value, inLoop, loopAssign, addrTaken) {
				return false
			}
		case *ast.IfStatement:
			if st.Condition != nil && !collectInvariantsExpr(st.Condition, inLoop, loopAssign, addrTaken) {
				return false
			}
			if !collectInvariants(st.Body, inLoop, loopAssign, addrTaken) ||
				!collectInvariants(st.Else, inLoop, loopAssign, addrTaken) {
				return false
			}
		case *ast.WhileStatement:
			if st.Condition != nil && !collectInvariantsExpr(st.Condition, inLoop, loopAssign, addrTaken) {
				return false
			}
			if !collectInvariants(st.Body, true, loopAssign, addrTaken) {
				return false
			}
		case *ast.ForInStatement:
			if st.Variable != nil {
				loopAssign[st.Variable.Name] = true
			}
			if st.Iterable != nil && !collectInvariantsExpr(st.Iterable, inLoop, loopAssign, addrTaken) {
				return false
			}
			if !collectInvariants(st.Body, true, loopAssign, addrTaken) {
				return false
			}
		case *ast.ForStatement:
			if st.Init != nil && !collectInvariants([]ast.Statement{st.Init}, inLoop, loopAssign, addrTaken) {
				return false
			}
			if st.Update != nil && !collectInvariants([]ast.Statement{st.Update}, true, loopAssign, addrTaken) {
				return false
			}
			if st.Condition != nil && !collectInvariantsExpr(st.Condition, inLoop, loopAssign, addrTaken) {
				return false
			}
			if !collectInvariants(st.Body, true, loopAssign, addrTaken) {
				return false
			}
		case *ast.BlockStatement:
			if !collectInvariants(st.Statements, inLoop, loopAssign, addrTaken) {
				return false
			}
		case *ast.CallStatement:
			if st.Target != nil && !collectInvariantsExpr(st.Target, inLoop, loopAssign, addrTaken) {
				return false
			}
			if !collectInvariants(st.Body, inLoop, loopAssign, addrTaken) {
				return false
			}
		case *ast.BreakStatement, *ast.ContinueStatement:
			// 无表达式
		default:
			return false // 未知语句，保守放弃整个函数
		}
	}
	return true
}

func collectInvariantsExpr(e ast.Expression, inLoop bool,
	loopAssign, addrTaken map[string]bool) bool {
	switch x := e.(type) {
	case nil:
		return true
	case *ast.Identifier:
		return true
	case *ast.IntegerLiteral, *ast.FloatLiteral, *ast.StringLiteral,
		*ast.BooleanLiteral, *ast.CharLiteral, *ast.TypeNameExpression:
		return true
	case *ast.BinaryExpression:
		if isAssignOp(x.Operator) {
			if id, ok := x.Left.(*ast.Identifier); ok {
				if inLoop {
					loopAssign[id.Name] = true
				}
			} else if !collectInvariantsExpr(x.Left, inLoop, loopAssign, addrTaken) {
				return false
			}
		} else if !collectInvariantsExpr(x.Left, inLoop, loopAssign, addrTaken) {
			return false
		}
		return collectInvariantsExpr(x.Right, inLoop, loopAssign, addrTaken)
	case *ast.UnaryExpression:
		if x.Operator == "&" || x.Operator == "*" || x.Operator == "++" || x.Operator == "--" {
			if id, ok := x.Right.(*ast.Identifier); ok {
				addrTaken[id.Name] = true
				if inLoop && (x.Operator == "++" || x.Operator == "--") {
					loopAssign[id.Name] = true
				}
			}
		}
		return collectInvariantsExpr(x.Right, inLoop, loopAssign, addrTaken)
	case *ast.ParenExpression:
		return collectInvariantsExpr(x.Inner, inLoop, loopAssign, addrTaken)
	case *ast.ConditionalExpression:
		return collectInvariantsExpr(x.Condition, inLoop, loopAssign, addrTaken) &&
			collectInvariantsExpr(x.TrueExpr, inLoop, loopAssign, addrTaken) &&
			collectInvariantsExpr(x.FalseExpr, inLoop, loopAssign, addrTaken)
	case *ast.CallExpression:
		if x.Function != nil && !collectInvariantsExpr(x.Function, inLoop, loopAssign, addrTaken) {
			return false
		}
		for _, a := range x.Args {
			if !collectInvariantsExpr(a, inLoop, loopAssign, addrTaken) {
				return false
			}
		}
		return true
	case *ast.PrefixCallExpression:
		// 前缀宏/模板表达式有独立求值语义，保守放弃整个函数
		return false
	case *ast.IndexExpression:
		return collectInvariantsExpr(x.Object, inLoop, loopAssign, addrTaken) &&
			collectInvariantsExpr(x.Index, inLoop, loopAssign, addrTaken)
	case *ast.MemberAccessExpression:
		return collectInvariantsExpr(x.Object, inLoop, loopAssign, addrTaken)
	case *ast.TypeCastExpression:
		return collectInvariantsExpr(x.Expression, inLoop, loopAssign, addrTaken)
	case *ast.ArrayLiteral:
		for _, el := range x.Elements {
			if !collectInvariantsExpr(el, inLoop, loopAssign, addrTaken) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func isAssignOp(op string) bool {
	switch op {
	case "=", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "<<=", ">>=", "ASSIGN":
		return true
	}
	return false
}

// rewriteStmtList 遍历语句列表；遇到 WhileStatement 时，把其条件与体内的
// 循环不变量表达式提到 while 之前的 preheader，返回新的语句列表。
func (p *licmOptimizer) rewriteStmtList(stmts []ast.Statement, env *licmEnv) []ast.Statement {
	out := make([]ast.Statement, 0, len(stmts))
	for _, s := range stmts {
		switch st := s.(type) {
		case nil:
			continue
		case *ast.WhileStatement:
			preheader := p.hoistLoop(st, env)
			out = append(out, preheader...)
			p.rewriteExpr(&st.Condition, env)
			st.Body = p.rewriteStmtList(st.Body, env)
			out = append(out, st)
		case *ast.VariableDeclaration:
			p.rewriteExpr(&st.Value, env)
			out = append(out, st)
		case *ast.ExpressionStatement:
			p.rewriteExpr(&st.Expression, env)
			out = append(out, st)
		case *ast.ReturnStatement:
			p.rewriteExpr(&st.Value, env)
			out = append(out, st)
		case *ast.IfStatement:
			p.rewriteExpr(&st.Condition, env)
			st.Body = p.rewriteStmtList(st.Body, env)
			st.Else = p.rewriteStmtList(st.Else, env)
			out = append(out, st)
		case *ast.ForInStatement:
			preheader := p.hoistLoopBody(st.Body, env)
			out = append(out, preheader...)
			p.rewriteExpr(&st.Iterable, env)
			st.Body = p.rewriteStmtList(st.Body, env)
			out = append(out, st)
		case *ast.ForStatement:
			if st.Init != nil {
				st.Init = p.rewriteSingleStmt(st.Init, env)
			}
			if st.Update != nil {
				st.Update = p.rewriteSingleStmt(st.Update, env)
			}
			p.rewriteExpr(&st.Condition, env)
			st.Body = p.rewriteStmtList(st.Body, env)
			out = append(out, st)
		case *ast.BlockStatement:
			st.Statements = p.rewriteStmtList(st.Statements, env)
			out = append(out, st)
		case *ast.CallStatement:
			p.rewriteExpr(&st.Target, env)
			st.Body = p.rewriteStmtList(st.Body, env)
			out = append(out, st)
		default:
			out = append(out, st)
		}
	}
	return out
}

func (p *licmOptimizer) rewriteSingleStmt(s ast.Statement, env *licmEnv) ast.Statement {
	list := p.rewriteStmtList([]ast.Statement{s}, env)
	if len(list) == 0 {
		return nil
	}
	return list[0]
}

// rewriteExpr 对循环外已有的表达式也做同样的保守外提（仅遇到 while 时产生 preheader；
// 非 while 上下文只下钻、不外提，避免跨语句边界误提升）。
func (p *licmOptimizer) rewriteExpr(ptr *ast.Expression, env *licmEnv) {
	p.recurseExpr(ptr, func(child *ast.Expression) {
		p.rewriteExpr(child, env)
	})
}

// hoistLoop 提取 while 条件与循环体内的候选表达式，返回插在 while 之前的声明列表。
// 自顶向下匹配「最大」候选：一旦某个 BinaryExpression 被外提，不再下钻其子树。
func (p *licmOptimizer) hoistLoop(w *ast.WhileStatement, env *licmEnv) []ast.Statement {
	preheader := p.hoistLoopBody(w.Body, env)
	p.hoistExpr(&w.Condition, env, &preheader)
	return preheader
}

// hoistLoopBody 提取循环体内的循环不变量表达式，返回插在循环之前的声明列表。
func (p *licmOptimizer) hoistLoopBody(body []ast.Statement, env *licmEnv) []ast.Statement {
	var preheader []ast.Statement
	hoistStmtList(body, func(ptr *ast.Expression) {
		p.hoistExpr(ptr, env, &preheader)
	})
	return preheader
}

func (p *licmOptimizer) hoistExpr(ptr *ast.Expression, env *licmEnv, preheader *[]ast.Statement) {
	e := *ptr
	if e == nil {
		return
	}
	if p.isCandidate(e, env) {
		name := p.freshName()
		decl := &ast.VariableDeclaration{
			Name:   name,
			Type:   "__auto_type",
			IsAuto: true,
			Value:  e,
			Pos:    e.GetPosition(),
		}
		*preheader = append(*preheader, decl)
		*ptr = &ast.Identifier{Name: name, Pos: e.GetPosition()}
		p.hoisted++
		return
	}
	p.recurseExpr(ptr, func(child *ast.Expression) {
		p.hoistExpr(child, env, preheader)
	})
}

func (p *licmOptimizer) freshName() string {
	for {
		p.seq++
		name := fmt.Sprintf("__kaula_licm_%d", p.seq)
		if !p.usedNames[name] {
			p.usedNames[name] = true
			return name
		}
	}
}

// isCandidate 判断表达式是否是可安全外提的顶层 BinaryExpression。
func (p *licmOptimizer) isCandidate(e ast.Expression, env *licmEnv) bool {
	b, ok := e.(*ast.BinaryExpression)
	if !ok || b.Left == nil || b.Right == nil {
		return false
	}
	if !p.isSafeOp(b.Operator) {
		return false
	}
	return isPureInvariant(b.Left, env, p.opts.LICMAllowArithmetic) &&
		isPureInvariant(b.Right, env, p.opts.LICMAllowArithmetic)
}

func (p *licmOptimizer) isSafeOp(op string) bool {
	switch op {
	case "==", "!=", "<", "<=", ">", ">=", "&", "|", "^", "&&", "||":
		return true
	case "+", "-", "*":
		return p.opts.LICMAllowArithmetic // debug 带溢出检查，不外提
	}
	return false
}

// isPureInvariant 判断操作数是否「无副作用、无陷阱、循环内恒定」。
func isPureInvariant(e ast.Expression, env *licmEnv, allowArith bool) bool {
	switch x := e.(type) {
	case *ast.IntegerLiteral, *ast.FloatLiteral, *ast.BooleanLiteral,
		*ast.CharLiteral:
		return true
	case *ast.StringLiteral:
		// 字面量拼接/比较有上下文敏感的代码生成，且可能产生堆 String
		return false
	case *ast.Identifier:
		// 全局可能被 opaque 调用改写；循环内被赋值、取地址、string 类型的均排除
		return !env.globals[x.Name] && !env.loopAssign[x.Name] &&
			!env.addrTaken[x.Name] && !env.stringVars[x.Name]
	case *ast.ParenExpression:
		return isPureInvariant(x.Inner, env, allowArith)
	case *ast.BinaryExpression:
		switch x.Operator {
		case "==", "!=", "<", "<=", ">", ">=", "&", "|", "^", "&&", "||":
		case "+", "-", "*":
			if !allowArith {
				return false
			}
		default:
			return false
		}
		return isPureInvariant(x.Left, env, allowArith) &&
			isPureInvariant(x.Right, env, allowArith)
	}
	return false
}

// recurseExpr 下钻已知表达式形态；未知节点不改写（保守）。
func (p *licmOptimizer) recurseExpr(ptr *ast.Expression, visit func(*ast.Expression)) {
	e := *ptr
	switch x := e.(type) {
	case *ast.BinaryExpression:
		// 赋值左值不得替换
		if !isAssignOp(x.Operator) {
			visit(&x.Left)
		}
		visit(&x.Right)
	case *ast.ParenExpression:
		visit(&x.Inner)
	case *ast.UnaryExpression:
		visit(&x.Right)
	case *ast.ConditionalExpression:
		visit(&x.Condition)
		visit(&x.TrueExpr)
		visit(&x.FalseExpr)
	case *ast.CallExpression:
		if x.Function != nil {
			visit(&x.Function)
		}
		for i := range x.Args {
			visit(&x.Args[i])
		}
	case *ast.IndexExpression:
		visit(&x.Object)
		visit(&x.Index)
	case *ast.MemberAccessExpression:
		visit(&x.Object)
	case *ast.TypeCastExpression:
		visit(&x.Expression)
	case *ast.ArrayLiteral:
		for i := range x.Elements {
			visit(&x.Elements[i])
		}
	}
}

func hoistStmtList(stmts []ast.Statement, visit func(*ast.Expression)) {
	for _, s := range stmts {
		switch st := s.(type) {
		case nil:
			continue
		case *ast.VariableDeclaration:
			visit(&st.Value)
		case *ast.ExpressionStatement:
			visit(&st.Expression)
		case *ast.ReturnStatement:
			visit(&st.Value)
		case *ast.IfStatement:
			visit(&st.Condition)
			hoistStmtList(st.Body, visit)
			hoistStmtList(st.Else, visit)
		case *ast.ForInStatement:
			visit(&st.Iterable)
			hoistStmtList(st.Body, visit)
		case *ast.ForStatement:
			hoistStmtList([]ast.Statement{st.Init, st.Update}, visit)
			visit(&st.Condition)
			hoistStmtList(st.Body, visit)
		case *ast.BlockStatement:
			hoistStmtList(st.Statements, visit)
		case *ast.CallStatement:
			visit(&st.Target)
			hoistStmtList(st.Body, visit)
		}
	}
}

// collectAllIdentifiers 收集 AST 内所有标识符名，用于合成临时变量防撞名。
func collectAllIdentifiers(node interface{}, out map[string]bool) {
	if node == nil {
		return
	}
	switch n := node.(type) {
	case *ast.Program:
		for _, s := range n.Statements {
			collectAllIdentifiers(s, out)
		}
	case *ast.FunctionStatement:
		out[n.Name] = true
		for _, p := range n.Params {
			out[p] = true
		}
		collectAllIdentifiers(n.Body, out)
	case []ast.Statement:
		for _, s := range n {
			collectAllIdentifiers(s, out)
		}
	case *ast.ExpressionStatement:
		collectAllIdentifiers(n.Expression, out)
	case *ast.ReturnStatement:
		collectAllIdentifiers(n.Value, out)
	case *ast.IfStatement:
		collectAllIdentifiers(n.Condition, out)
		collectAllIdentifiers(n.Body, out)
		collectAllIdentifiers(n.Else, out)
	case *ast.VariableDeclaration:
		out[n.Name] = true
		collectAllIdentifiers(n.Value, out)
		for _, m := range n.More {
			if m != nil {
				out[m.Name] = true
				collectAllIdentifiers(m.Value, out)
			}
		}
	case *ast.WhileStatement:
		collectAllIdentifiers(n.Condition, out)
		collectAllIdentifiers(n.Body, out)
	case *ast.ForInStatement:
		if n.Variable != nil {
			out[n.Variable.Name] = true
		}
		collectAllIdentifiers(n.Iterable, out)
		collectAllIdentifiers(n.Body, out)
	case *ast.ForStatement:
		collectAllIdentifiers(n.Init, out)
		collectAllIdentifiers(n.Condition, out)
		collectAllIdentifiers(n.Update, out)
		collectAllIdentifiers(n.Body, out)
	case *ast.BlockStatement:
		collectAllIdentifiers(n.Statements, out)
	case *ast.CallStatement:
		collectAllIdentifiers(n.Target, out)
		collectAllIdentifiers(n.Body, out)
	case *ast.Identifier:
		out[n.Name] = true
	case *ast.BinaryExpression:
		collectAllIdentifiers(n.Left, out)
		collectAllIdentifiers(n.Right, out)
	case *ast.ParenExpression:
		collectAllIdentifiers(n.Inner, out)
	case *ast.UnaryExpression:
		collectAllIdentifiers(n.Right, out)
	case *ast.ConditionalExpression:
		collectAllIdentifiers(n.Condition, out)
		collectAllIdentifiers(n.TrueExpr, out)
		collectAllIdentifiers(n.FalseExpr, out)
	case *ast.CallExpression:
		collectAllIdentifiers(n.Function, out)
		for _, a := range n.Args {
			collectAllIdentifiers(a, out)
		}
	case *ast.PrefixCallExpression:
		for _, a := range n.VarArgs {
			collectAllIdentifiers(a, out)
		}
		for _, a := range n.Params {
			collectAllIdentifiers(a, out)
		}
		collectAllIdentifiers(n.Body, out)
	case *ast.IndexExpression:
		collectAllIdentifiers(n.Object, out)
		collectAllIdentifiers(n.Index, out)
	case *ast.MemberAccessExpression:
		collectAllIdentifiers(n.Object, out)
	case *ast.TypeCastExpression:
		collectAllIdentifiers(n.Expression, out)
	case *ast.ArrayLiteral:
		for _, el := range n.Elements {
			collectAllIdentifiers(el, out)
		}
	}
}

// hasUnknownStmt 供测试使用：检查函数体是否全在已知语句白名单内。
func hasUnknownStmt(stmts []ast.Statement) bool {
	loopAssign, addrTaken := make(map[string]bool), make(map[string]bool)
	return !collectInvariants(stmts, false, loopAssign, addrTaken)
}

func isStringTypeName(t string) bool {
	if t == "" {
		return false
	}
	base := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(t), "?"))
	return base == "string" || base == "str"
}

// collectStringVars 收集函数体内显式声明为 string 类型的变量名。
func collectStringVars(stmts []ast.Statement, out map[string]bool) {
	for _, st := range stmts {
		switch x := st.(type) {
		case *ast.VariableDeclaration:
			if isStringTypeName(x.Type) {
				out[x.Name] = true
			}
			for _, m := range x.More {
				if m != nil && isStringTypeName(m.Type) {
					out[m.Name] = true
				}
			}
		case *ast.IfStatement:
			collectStringVars(x.Body, out)
			collectStringVars(x.Else, out)
		case *ast.WhileStatement:
			collectStringVars(x.Body, out)
		case *ast.ForInStatement:
			collectStringVars(x.Body, out)
		case *ast.ForStatement:
			if x.Init != nil {
				collectStringVars([]ast.Statement{x.Init}, out)
			}
			collectStringVars(x.Body, out)
		case *ast.BlockStatement:
			collectStringVars(x.Statements, out)
		case *ast.CallStatement:
			collectStringVars(x.Body, out)
		}
	}
}
