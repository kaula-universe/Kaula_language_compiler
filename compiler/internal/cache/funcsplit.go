package cache

import (
	"fmt"
	"strings"
)

/*
 * 函数级增量缓存（Rust 式源码级缓存）——把一次编译拆成
 *
 *   ctx.o   上下文 TU：includes + 类型 + 前置声明 + 全局变量定义
 *   f-*.o   函数片段 TU：#include "ctx.h" + 单个函数的定义（含其提升的
 *           嵌套函数），按「片段 C 文本 + ctx 指纹」哈希缓存
 *
 * 改一行只重编对应函数的 .o，其余函数复用缓存对象，最后统一链接。
 * 与 Rust 的差别：交叉引用粒度保守——类型/全局/签名任一变化，ctx 指纹
 * 变化使全部函数对象失效（正确性优先）。
 *
 * 代码侧配合（codegen.go）：每个顶层函数的 C 用
 *   // __KAULA_FUNC_BEGIN <name> <seq>
 *   ...
 *   // __KAULA_FUNC_END <seq>
 * 稳定注释包裹，这里按标记切分。
 */

const (
	fragBeginMarker = "// __KAULA_FUNC_BEGIN "
	fragEndMarker   = "// __KAULA_FUNC_END "
)

// FuncFragment 是一个顶层函数的生成 C 片段。
type FuncFragment struct {
	Name string // Kaula 函数名（main 亦为一个片段）
	Seq  int    // 稳定序号（同一文件内唯一）
	Code string // 含 BEGIN/END 标记的完整 C 文本
	// NeedsNoStrictAliasing：该函数体含「非字符/void 指针 cast」，可能违反
	// C strict aliasing，编译此 frag TU 时需保留 -fno-strict-aliasing。
	// 缺省 true（保守）；仅当 BEGIN 标记第三字段明确为 0 时才为 false。
	NeedsNoStrictAliasing bool
}

// FuncSplit 是一次编译的可拆分结果。
type FuncSplit struct {
	Eligible bool // 代码生成器判定可拆（无类/lambda/static 全局等跨 TU 限制）
	Ctx      string
	CtxHeader string // 全局定义替换为 extern 声明后的片段 TU 头（main.go 填充）
	Frags    []FuncFragment
}

// SplitFuncFragments 按 BEGIN/END 标记把生成的 C 切成 ctx 与函数片段。
// 标记之间（片段之后）的文本全部归入 ctx（derive 实现等追加段）。
func SplitFuncFragments(cCode string) (*FuncSplit, bool) {
	fs := &FuncSplit{Eligible: true}
	var ctx strings.Builder
	pos := 0
	for {
		bi := strings.Index(cCode[pos:], fragBeginMarker)
		if bi < 0 {
			ctx.WriteString(cCode[pos:])
			break
		}
		bi += pos
		ctx.WriteString(cCode[pos:bi])
		// BEGIN 行：解析 name 与 seq
		lineEnd := strings.IndexByte(cCode[bi:], '\n')
		if lineEnd < 0 {
			return nil, false // 残缺标记：不可拆
		}
		header := cCode[bi+beginPrefixLen : bi+lineEnd]
		fields := strings.Fields(header)
		if len(fields) < 2 || len(fields) > 3 {
			return nil, false
		}
		name, seqStr := fields[0], fields[1]
		var seq int
		if _, err := fmt.Sscanf(seqStr, "%d", &seq); err != nil {
			return nil, false
		}
		// 第三字段（可选）pun：缺省按保守处理（视为含 pun，保留 -fno-strict-aliasing）。
		needsNoStrictAliasing := true
		if len(fields) == 3 {
			var pun int
			if _, err := fmt.Sscanf(fields[2], "%d", &pun); err != nil {
				return nil, false
			}
			needsNoStrictAliasing = pun != 0
		}
		// 找配对的 END
		endMark := fragEndMarker + seqStr
		ei := strings.Index(cCode[bi:], endMark)
		if ei < 0 {
			return nil, false
		}
		ei += bi
		eLineEnd := strings.IndexByte(cCode[ei:], '\n')
		if eLineEnd < 0 {
			return nil, false
		}
		ei += eLineEnd + 1 // 含 END 行换行
		fs.Frags = append(fs.Frags, FuncFragment{
			Name:                  name,
			Seq:                   seq,
			Code:                  cCode[bi:ei],
			NeedsNoStrictAliasing: needsNoStrictAliasing,
		})
		pos = ei
	}
	if len(fs.Frags) == 0 {
		return nil, false
	}
	fs.Ctx = ctx.String()
	return fs, true
}

const beginPrefixLen = len(fragBeginMarker)

// ExternHeader 用 extern 声明替换 ctx 文本中的全局变量定义块，
// 得到片段 TU 使用的 ctx.h 内容。globalDefsBlock 为定义原文拼接
// （codegen 按生成顺序记录），externBlock 为对应 extern 声明拼接。
// 程序没有全局变量时两个块为空，原样返回。
func ExternHeader(ctxRaw, globalDefsBlock, externBlock string) (string, bool) {
	if globalDefsBlock == "" {
		return ctxRaw, true
	}
	idx := strings.Index(ctxRaw, globalDefsBlock)
	if idx < 0 {
		// 定义块在 ctx 中找不到（被注入/改写）→ 不可拆
		return "", false
	}
	return ctxRaw[:idx] + externBlock + ctxRaw[idx+len(globalDefsBlock):], true
}
