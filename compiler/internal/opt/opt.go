// Package opt 实现 Kaula 编译器的**前端 AST 优化 pass**。
//
// 这些 pass 运行在语义分析（sema）与 SOR/逃逸分析之后、C 代码生成（codegen）
// 之前，直接改写 AST。产出的节点必须是 codegen 已支持的构造，这样优化逻辑
// 与庞大的 codegen 解耦：pass 只负责"把 AST 变成更利于分派/循环的形状"，
// 具体的 C 发射仍由 codegen 统一负责。
//
// 设计约束（零回归优先）：
//   - 任何看不透的构造一律放弃改写，保留原 AST，绝不猜测语义；
//   - pass 只在语义等价的前提下改写，不引入新的内存管理路径；
//   - 产出的节点（如 SwitchStatement）与原来 if 分支的作用域/KMM 包裹保持同构。
package opt

import (
	"os"

	"kaula/internal/ast"
)

// Options 前端优化开关。
type Options struct {
	// EnableJumpTable 是否启用「if 链转跳转表」。
	EnableJumpTable bool
	// MinJumpCases 触发跳转表改写所需的最少等值 case 数。
	// 过短的链（1~2 个）改写成 switch 没有收益，还会让 C 侧代码更难读。
	MinJumpCases int
	// EnableLICM 是否启用保守的 AST 层循环不变量外提。
	EnableLICM bool
	// LICMAllowArithmetic 是否允许外提 + - *：仅在 Release（无 debug 溢出检查）下开启，
	// 避免把循环 0 次时本不会触发的溢出检查提前到 preheader。
	LICMAllowArithmetic bool
}

// DefaultOptions 返回默认开关：启用跳转表，最少 3 个 case。
func DefaultOptions() Options {
	return Options{
		EnableJumpTable: true,
		MinJumpCases:    3,
		EnableLICM:      true,
	}
}

// CanConvertIfChain 判定该 if/else-if 链是否满足跳转表改写条件（只判定、不改写）。
//
// 供前端诊断复用：满足条件的链会被自动折叠成一次分派，此时再提示用户
// "建议改用 match" 已无意义（分派已被编译器优化，手工改 match 反而丢掉
// 自动优化）。判定条件与实际改写完全一致（同一套 trySwitch 守卫），
// 因此不会出现"抑制了告警却没优化"的情况。
func CanConvertIfChain(ifs *ast.IfStatement, opts Options) bool {
	if ifs == nil || !opts.EnableJumpTable {
		return false
	}
	if opts.MinJumpCases <= 0 {
		opts.MinJumpCases = DefaultOptions().MinJumpCases
	}
	p := &ifChainOptimizer{opts: opts}
	_, ok := p.trySwitch(ifs)
	return ok
}

// Result 一次优化运行的统计，供构建日志/诊断使用。
type Result struct {
	// JumpTables 被改写成跳转表的 if 链数量。
	JumpTables int
	// LICMHoisted 被外提到 preheader 的循环不变量表达式数量。
	LICMHoisted int
}

// Enabled 返回本轮是否应当运行前端优化。
//
// 与后端优化级别对齐：-O0 表示"不要优化"，此时前端 pass 也一并停掉，
// 方便用 -O0 对比「有无前端优化」的行为差异（排障时非常有用）。
// 另外提供 KAULA_OPT_DISABLE=1 环境变量强行关闭，不必改命令行即可二分定位。
func Enabled(optLevel string) bool {
	if os.Getenv("KAULA_OPT_DISABLE") != "" {
		return false
	}
	return optLevel != "-O0" && optLevel != "O0"
}

// OptimizeProgram 对整棵 AST 运行全部已启用的前端优化 pass。
func OptimizeProgram(program *ast.Program, opts Options) Result {
	var res Result
	if program == nil {
		return res
	}
	if opts.MinJumpCases <= 0 {
		opts.MinJumpCases = DefaultOptions().MinJumpCases
	}

	if opts.EnableJumpTable {
		p := &ifChainOptimizer{opts: opts}
		p.run(program)
		res.JumpTables = p.converted
	}
	licm := &licmOptimizer{opts: opts}
	licm.run(program)
	res.LICMHoisted = licm.hoisted
	return res
}
