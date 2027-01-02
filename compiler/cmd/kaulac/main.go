package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"kaula/internal/arcade"
	"kaula/internal/ast"
	"kaula/internal/cache"
	"kaula/internal/codegen"
	"kaula/internal/config"
	errors "kaula/internal/errors"
	"kaula/internal/formatter"
	"kaula/internal/i18n"
	"kaula/internal/lexer"
	"kaula/internal/opt"
	"kaula/internal/parser"
	"kaula/internal/pkgcmd"
	"kaula/internal/pkgmgr"
	"kaula/internal/pkgscan"
	"kaula/internal/sema"
	"kaula/internal/sor"
	"kaula/internal/stdlib"
	"kaula/internal/testrunner"
	"kaula/internal/timeout"
	"kaula/internal/version"
	"kaula/internal/workspace"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// localImportFiles 返回单个 import 语句覆盖的全部本地 .kl 文件
// 库导入（import "lib"）展开为多个文件；文件导入（import "file"）为单文件
func localImportFiles(imp *ast.ImportStatement) []string {
	if len(imp.LocalPaths) > 0 {
		return imp.LocalPaths
	}
	if imp.IsLocal && imp.LocalPath != "" {
		return []string{imp.LocalPath}
	}
	return nil
}

// isHTTPArchiveURL 判断 URL 是否指向一个 HTTP(S) 归档（而非 git 仓库）。
// 判定规则：http(s) 协议 + 已知归档扩展名（.tar.gz/.tgz/.tar/.zip）。
// git 仓库 URL（.git 结尾或者没有归档扩展名）仍走 git clone 路径。
func isHTTPArchiveURL(s string) bool {
	lower := strings.ToLower(s)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return false
	}
	// 去掉 query/fragment 再看扩展名
	pathPart := s
	if i := strings.IndexAny(pathPart, "?#"); i >= 0 {
		pathPart = pathPart[:i]
	}
	lowerPath := strings.ToLower(pathPart)
	for _, ext := range []string{".tar.gz", ".tgz", ".tar", ".zip"} {
		if strings.HasSuffix(lowerPath, ext) {
			return true
		}
	}
	return false
}

// localImportTU 一个被 import 的 .kl 文件产出的独立 C 翻译单元。
//
// TU 拆分模式下，每个定义文件不再把函数体"文本提取"后注入主 TU，而是保留
// 完整的 C 源（含自己的 #include / 类型 / 原型 / 函数体），由 C 编译器单独
// 编译成 .o，与主 TU 并行编译后统一链接。
//
// 为什么不继续文本提取：提取是"猜"的 —— 它靠大括号计数猜函数边界，丢掉
// 了类型定义、extern 声明、文件作用域 static 函数、`static` 全局变量等
// 一切"看起来不像函数"的东西，只能靠注释逐条打补丁（_fltused /
// _kaula_entry / 跨文件 typedef ...）。任何一个新特性都会再撞一次，
// 而拆 TU 后 C 编译器自己就是判据。
type localImportTU struct {
	// Path .kl 源文件绝对路径（稳定排序与报错定位用）
	Path string
	// Source 完整的 C 源
	Source string
	// Prelude 本 TU 贡献给跨 TU 前置段的类型定义
	Prelude string
	// Header 本 TU 的接口头（extern 变量 / 泛型实例原型 / static 函数原型）
	Header string
	// GenericDefs 本 TU 定义的泛型实例 C 名
	GenericDefs []string
	// UsedModules 本 TU 依赖的 std 模块（链接时合并）
	UsedModules []string
}

// tuSplitResult TU 拆分的中间结果（供入口做归属决策与生成注入）
type tuSplitResult struct {
	TUs     []*localImportTU
	Prelude string
	Headers string
	Owners  map[string]string // 泛型实例 C 名 -> 归属 TU 的 .kl 路径
}

// ownerLookup 泛型实例归属判定：inst 实例是否由路径 tuPath 的 TU 负责定义。
type ownerLookup func(inst, tuPath string) bool

// genericOwnerIndex 泛型实例归属索引。
//
// 为什么需要它：同一个泛型实例（identity<i32>）可能被多个 TU 同时实例化。
// 每个 TU 各写一份函数体 → 链接期重复定义；谁都不写 → 链接期未定义。
//
// 归属规则（确定性，只看文件内容与路径，与遍历/并发顺序无关）：
//
//	第 1 优先：定义了泛型模板（fn f<T>）的那个文件 —— 实例函数体自然属于
//	          模板所在处，符合"模板在哪儿，实例就在哪儿"的直觉；
//	第 2 优先：模板文件自身没实例化时，取全体实例化者中**绝对路径最小**的。
//
// 入口 TU 不参与定义：它只消费库里的实例。这样增删调用点不会引起归属漂移
// （否则主程序删掉一处调用，实例定义就会从"主 TU"漂到"库 TU"或不复存在）。
//
// 两遍编译的代价：第 1 遍（probe）只为知道"每个文件实例化了哪些实例"，
// 不落盘；算出归属后第 2 遍按归属产出定义/原型。相比链接期 duplicate symbol
// 再回头排查，这个代价是划算的 —— 而且 probe 复用正式生成同一条流水线，
// 不存在两套推断规则漂移的风险。
type genericOwnerIndex struct {
	// Defined 泛型函数名 -> 定义它的 .kl 绝对路径
	Defined map[string]string
	// Requesters 泛型实例 C 名 -> 实例化它的 .kl 绝对路径（去重、排序）
	Requesters map[string][]string
	// Owner 泛型实例 C 名 -> 归属 .kl 绝对路径
	Owner map[string]string
	// HeaderBlock 全部 TU 的接口段（类型 prelude + 函数/变量/泛型原型），
	// 由探测顺带收集。每个 TU 生成时前置同一份，长度受 header guard 约束
	// （重复包含无副作用）。
	HeaderBlock string
}

// Lookup 实现 ownerLookup：无归属信息时一律放行（等价单 TU 语义）。
func (idx *genericOwnerIndex) Lookup(inst, tuPath string) bool {
	if idx == nil || len(idx.Owner) == 0 {
		return true
	}
	owner, ok := idx.Owner[inst]
	if !ok {
		return true
	}
	return owner == tuPath
}

// instNameToFuncNames 把 MangleGenericName 产出的 C 名还原成候选函数名。
//
// 修饰规则是 kaula_<fn>_<args...>，且函数名与类型参数里都可能出现下划线，
// 无法唯一切分。这里不追求唯一：给出所有"前缀是某个已知泛型函数名"的候选，
// 并用**最长匹配优先**排序 —— identity 与 identity_pair 同时存在时，
// kaula_identity_pair_i32 属于后者（更长的匹配才解释了整段前缀）。
func instNameToFuncNames(instName string, defined map[string]string) []string {
	const prefix = "kaula_"
	if !strings.HasPrefix(instName, prefix) {
		return nil
	}
	body := instName[len(prefix):]
	var out []string
	for fn := range defined {
		if strings.HasPrefix(body, fn+"_") {
			out = append(out, fn)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

// precompileLocalImports 预解析本地 .kl 文件 import
// 返回: (pub 函数名集合, export 函数名集合, 合并后的 C 函数定义代码, 被导入文件内容哈希表)
// 哈希表覆盖传递闭包内所有实际读取的 .kl 文件（绝对路径 -> SHA256），
// 供增量缓存键校验使用
// precompileLocalImports 单 TU 路径：把各本地 import 的 C 源拼成一段注入代码。
//
// 注意这里必须传 split=true 才能拿到源文本：tuResult() 在 tuSplit==false 时
// 直接返回 nil（见 localCompileState.tuResult），而 TU 的 Source 只在拆分
// 模式下才产出。历史上这里传 false，于是 split==nil → 恒返回空代码，
// 下游"注入本地 import"变成了空操作：跨文件符号（stat_helper.report 之类）
// 在 --freestanding 下凭空消失，报错停在 C 阶段 implicit declaration。
// 托管路径因为走真正的多 TU 编译，不会命中这条分支，所以这个坑只在裸机暴露。
func precompileLocalImports(program *ast.Program, inputDir string, stdlibConfig *stdlib.StdlibConfig, cfg *config.Config, errorCollector *errors.ErrorCollector) (map[string]bool, map[string]bool, string, []string, []string, map[string]string) {
	pubFuncs, exportFuncs, headers, usedModules, fileHashes, split := precompileLocalImportsWithHeader(
		program, inputDir, stdlibConfig, cfg, errorCollector, true, nil, "", true)
	if split == nil {
		return pubFuncs, exportFuncs, "", headers, usedModules, fileHashes
	}
	var allCode strings.Builder
	// prelude 汇总了跨文件类型定义，注入时必须放在各 TU 源之前，
	// 否则源里的类型引用在单 TU 下不可见。
	if split.Prelude != "" {
		allCode.WriteString(split.Prelude)
		allCode.WriteByte('\n')
	}
	for _, tu := range split.TUs {
		allCode.WriteString(tu.Source)
		allCode.WriteByte('\n')
	}
	return pubFuncs, exportFuncs, allCode.String(), headers, usedModules, fileHashes
}

// precompileLocalImportsSplit 统一实现（单 TU / 多 TU 两种模式共用一次遍历）。
//
// split=false：保持历史行为，产出合并后的 C 代码（调用方注入主 TU）。
// split=true ：每个文件产出独立 C 源，且：
//   - prelude 汇总所有跨文件类型定义；
//   - headers 汇总所有接口头；
//   - owners  给出每个泛型实例的归属（第一个实例化它的定义文件，
//     若定义文件本身没实例化则归第一个实例化它的调用方）。
func precompileLocalImportsSplit(program *ast.Program, inputDir string, stdlibConfig *stdlib.StdlibConfig, cfg *config.Config, errorCollector *errors.ErrorCollector, split bool) (pubFuncs map[string]bool, exportFuncs map[string]bool, headers []string, usedModules []string, fileHashes map[string]string, result *tuSplitResult) {
	idx := buildGenericOwnerIndex(program, inputDir, stdlibConfig, cfg, errorCollector)
	return precompileLocalImportsWithOwners(program, inputDir, stdlibConfig, cfg, errorCollector, split, idx.Lookup)
}

// precompileLocalImportsWithOwners 按给定的归属索引产出 TU。
// ownerFn 为 nil 表示"不限制归属"（每个实例化者都定义，单 TU 语义）。
func precompileLocalImportsWithOwners(program *ast.Program, inputDir string, stdlibConfig *stdlib.StdlibConfig, cfg *config.Config, errorCollector *errors.ErrorCollector, split bool, owner ownerLookup) (pubFuncs map[string]bool, exportFuncs map[string]bool, headers []string, usedModules []string, fileHashes map[string]string, result *tuSplitResult) {
	return precompileLocalImportsWithHeader(program, inputDir, stdlibConfig, cfg, errorCollector, split, owner, "", split)
}

// precompileLocalImportsWithHeader 同 precompileLocalImportsWithOwners，额外接受
// 全局接口段（probe 阶段所得）。接口段在每个定义 TU 生成时前置到其 C 源，
// 使库与库之间、库与入口之间的调用都能看到原型。
func precompileLocalImportsWithHeader(program *ast.Program, inputDir string, stdlibConfig *stdlib.StdlibConfig, cfg *config.Config, errorCollector *errors.ErrorCollector, split bool, owner ownerLookup, headerBlock string, collectHeaders bool) (pubFuncs map[string]bool, exportFuncs map[string]bool, headers []string, usedModules []string, fileHashes map[string]string, result *tuSplitResult) {
	state := newLocalCompileState(cfg, stdlibConfig, errorCollector)
	state.tuSplit = split
	state.tuOwner = owner
	state.tuHeaderBlock = headerBlock

	// 多 TU 探针/正式构建都要收集被导入文件依赖的 std 头文件（println_multi 等）：
	// 入口 TU 靠 localImportCode 前置，定义 TU 靠 TUHeaderStubs 前置。
	// 探针不收集时，正式构建拿到的 headers 仍是空，库 TU 编译通过、链接期 undefined。
	state.collectHeaders = collectHeaders
	// AST 增量探测得出的可复用 TU：正式构建须复核全量接口段未变；
	// probe 阶段（headerBlock 为空）仅复用已采集 ProbeGenericDefs 的条目。
	if len(pendingTUReuse) > 0 &&
		(headerBlock == "" ||
			pendingTUBaseline == nil || pendingTUBaseline.TUHeaderBlock == "" ||
			pendingTUBaseline.TUHeaderBlock == cache.HashContent([]byte(headerBlock))) {
		if headerBlock == "" {
			state.tuReuse = make(map[string]cache.TUReuseEntry, len(pendingTUReuse))
			for p, e := range pendingTUReuse {
				if e.ProbeCaptured {
					state.tuReuse[p] = e
				}
			}
		} else {
			state.tuReuse = pendingTUReuse
		}
	}

	var localFiles []string
	for _, stmt := range program.Statements {
		if importStmt, ok := stmt.(*ast.ImportStatement); ok && importStmt.IsLocal {
			localFiles = append(localFiles, localImportFiles(importStmt)...)
		}
	}
	for _, localPath := range localFiles {
		state.compileFile(localPath, inputDir)
	}
	lastLocalReuseLog = state.reuseLog

	return state.pubFuncs, state.exportFuncs, state.localHeaders, state.usedModules, state.fileHashes, state.tuResult()
}

// lastLocalReuseLog 最近一次本地 import 预编译记录的 TU 派生产物，
// 供前端快照缓存落盘（与 tuOwnerIndex 同风格，避免改动多层函数签名）。
var lastLocalReuseLog map[string]cache.TUReuseEntry

// newLocalCompileState 构造一个字段齐备的编译状态。
//
// compileFile 会写 pubFuncs / exportFuncs / compiled / fileHashes /
// localHeaderSet / usedModuleSet 等多个 map，漏初始化任何一个都是运行时
// "assignment to entry in nil map"——而且只在特定输入下才炸（比如库文件里
// 没有 pub 函数时就不会走到那一行）。集中在一处构造，新增字段只改这里。
func newLocalCompileState(cfg *config.Config, stdlibConfig *stdlib.StdlibConfig, ec *errors.ErrorCollector) *localCompileState {
	return &localCompileState{
		pubFuncs:            make(map[string]bool),
		exportFuncs:         make(map[string]bool),
		compiled:            make(map[string]bool),
		fileHashes:          make(map[string]string),
		localHeaderSet:      make(map[string]bool),
		usedModuleSet:       make(map[string]bool),
		definedGenerics:     make(map[string]bool),
		tuGenerics:          make(map[string]bool),
		tuProbeByPath:       make(map[string][]string),
		probeGenericsByPath: make(map[string]string),
		cfg:                 cfg,
		stdlibConfig:        stdlibConfig,
		errorCollector:      ec,
		tuReuse:             make(map[string]cache.TUReuseEntry),
		reuseLog:            make(map[string]cache.TUReuseEntry),
	}
}

// localCompileState 共享本地 import 编译状态（去重 + 依序输出）
type localCompileState struct {
	pubFuncs       map[string]bool
	exportFuncs    map[string]bool // 跨文件 export 函数名（C 侧保持原名，不加 K_ 前缀）
	allCode        string
	localHeaders   []string        // 本地文件依赖的 std 模块头文件（注入到主 TU）
	localHeaderSet map[string]bool // 去重
	usedModules    []string        // 本地文件依赖的 std 模块（链接时合并到主 usedModules）
	usedModuleSet  map[string]bool
	compiled       map[string]bool
	// collectHeaders：多 TU 探针阶段同样收集被导入文件依赖的 std 头文件。
	// 探针只登记泛型归属、不落盘 C 源，早期实现因此不带头文件——多 TU 正式
	// 构建时被导入 TU 缺少 println_multi 等声明，链接期 undefined reference。
	// 头文件集合由主 TU 统一前置，探针多收一遍的成本可忽略（字符串去重）。
	collectHeaders bool
	fileHashes     map[string]string // 已读 .kl 文件内容哈希（绝对路径 -> SHA256）
	stdlibConfig   *stdlib.StdlibConfig
	cfg            *config.Config
	errorCollector *errors.ErrorCollector

	// TU 拆分（tuSplit=true 时有效）
	tuSplit bool
	tus     []*localImportTU
	// tuOwner 泛型实例归属判定（nil = 每个实例化者都定义，单 TU 语义）
	tuOwner ownerLookup
	// tuProbe 探测模式：只收集泛型实例清单，不产出 C 源（归属计算的第一遍）
	tuProbe bool
	// tuProbeByPath 探测结果：绝对路径 -> 该文件实例化出的泛型实例 C 名
	tuProbeByPath map[string][]string
	// probeGenericsByPath 探测结果：泛型函数名 -> 定义它的文件绝对路径
	probeGenericsByPath map[string]string
	// tuGenerics 本文件实例化过的泛型函数名（用于归属第 1 优先规则）
	tuGenerics map[string]bool
	// definedGenerics 本文件定义了哪些泛型函数（fn f<T>），供实例名反解
	definedGenerics map[string]bool
	// tuHeaderBlock 全局接口段（全部 TU 的 prelude + header）。
	//
	// 每个 TU 都要看到所有 TU 的接口，但它必须在**生成时**就注入到正确位置
	// （类型前置段之后、前置声明之前）。而 header 只有在全部文件生成一遍之后
	// 才齐全——第一遍（probe）顺带收集，正式生成时再统一注入。
	tuHeaderBlock string
	// tuPreludeParts probe 阶段收集到的 prelude/header 片段（按文件去重后汇总）
	tuPreludeParts []string
	// tuReuse AST 比对后判定可复用的 TU 派生产物（absPath -> entry）；
	// 命中时跳过该 TU 的语义分析与代码生成，直接恢复符号表与 C 源。
	tuReuse map[string]cache.TUReuseEntry
	// reuseLog 记录本次编译每个 TU 的完整派生产物，供前端快照缓存落盘。
	reuseLog map[string]cache.TUReuseEntry
}

// tuResult 汇总 TU 拆分结果；未开启拆分时返回 nil。
func (s *localCompileState) tuResult() *tuSplitResult {
	if !s.tuSplit {
		return nil
	}
	res := &tuSplitResult{Owners: make(map[string]string)}
	var prelude, headers strings.Builder
	seenGeneric := make(map[string]string)
	for _, tu := range s.tus {
		res.TUs = append(res.TUs, tu)
		if tu.Prelude != "" {
			prelude.WriteString(tu.Prelude)
			prelude.WriteByte('\n')
		}
		if tu.Header != "" {
			guard := codegen.TUHeaderGuard(tu.Path)
			headers.WriteString("#ifndef " + guard + "\n#define " + guard + "\n")
			headers.WriteString(tu.Header)
			headers.WriteString("#endif\n")
		}
		for _, g := range tu.GenericDefs {
			// 归属唯一性：同一个实例只允许一个定义者。若两个定义文件都实例化了
			// 同一个实例（A 与 B 互调泛型），归属第一个处理的文件，另一个文件
			// 在生成时已经按"空归属"只出原型 —— 这里的 map 只用于诊断。
			if _, ok := seenGeneric[g]; !ok {
				seenGeneric[g] = tu.Path
			}
		}
	}
	res.Prelude = prelude.String()
	res.Headers = headers.String()
	res.Owners = seenGeneric
	return res
}

// genericFuncNameOf 从实例 C 名反解出模板函数名；无反解可能时返回空串。
func genericFuncNameOf(instName string, defined map[string]bool) string {
	if len(defined) == 0 {
		return ""
	}
	dm := make(map[string]string, len(defined))
	for fn := range defined {
		dm[fn] = fn
	}
	if cands := instNameToFuncNames(instName, dm); len(cands) > 0 {
		return cands[0]
	}
	return ""
}

// buildGenericOwnerIndex 两遍走：先探测每个文件的实例清单，再算归属。
// 结果同时服务于入口 TU 与各定义 TU 的 codegen（经 codegen.Config.TUGenericOwner）。
func buildGenericOwnerIndex(program *ast.Program, inputDir string, stdlibConfig *stdlib.StdlibConfig, cfg *config.Config, errorCollector *errors.ErrorCollector) *genericOwnerIndex {
	idx := &genericOwnerIndex{
		Defined:    make(map[string]string),
		Requesters: make(map[string][]string),
		Owner:      make(map[string]string),
	}

	var localFiles []string
	for _, stmt := range program.Statements {
		if importStmt, ok := stmt.(*ast.ImportStatement); ok && importStmt.IsLocal {
			localFiles = append(localFiles, localImportFiles(importStmt)...)
		}
	}
	if len(localFiles) == 0 {
		return idx
	}

	// 第 1 遍：探测（只解析 + 生成，不出 C 源，不落盘）
	//
	// 用**一个**共享 state 递归：每个 .kl 只处理一遍。
	// 之前每个顶层文件各建一个 state、各递归整条依赖链 —— 12 个库串成一条链时
	// 同一批文件要被跑 12 遍（O(N²)），代码生成阶段从 18ms 涨到 110ms。
	// 共享 state 后每个文件只处理一次；每个文件的实例清单由 compileFile 在它
	// 自己返回时按绝对路径就地登记（见 tuProbe 分支）。
	pr := newLocalCompileState(cfg, stdlibConfig, errorCollector)
	pr.tuSplit = true
	pr.tuProbe = true
	// AST 增量探测已确认可复用的 TU：probe 阶段只复用采集过 ProbeGenericDefs
	// 的条目，避免旧快照缺少实例清单导致泛型归属丢失。
	if len(pendingTUReuse) > 0 {
		pr.tuReuse = make(map[string]cache.TUReuseEntry, len(pendingTUReuse))
		for p, e := range pendingTUReuse {
			if e.ProbeCaptured {
				pr.tuReuse[p] = e
			}
		}
	}
	// 被导入文件的 std 头文件在这里收集（第 1 遍），传给第 2 次 precompile
	pr.collectHeaders = true
	for _, p := range localFiles {
		abs := p
		if !filepath.IsAbs(abs) {
			if candidate := filepath.Join(inputDir, abs); fileExists(candidate) {
				abs = candidate
			}
		}
		if a, err := filepath.Abs(abs); err == nil {
			abs = a
		}
		pr.compileFile(abs, filepath.Dir(abs))
	}

	// 泛型函数名 -> 定义它的文件
	for fn, path := range pr.probeGenericsByPath {
		if prev, ok := idx.Defined[fn]; !ok || path < prev {
			idx.Defined[fn] = path
		}
	}

	// 实例 C 名 -> 实例化它的文件集合
	reqSet := make(map[string]map[string]bool)
	for path, insts := range pr.tuProbeByPath {
		for _, inst := range insts {
			if reqSet[inst] == nil {
				reqSet[inst] = make(map[string]bool)
			}
			reqSet[inst][path] = true
		}
	}

	// 全局接口段：prelude 与 header 都按内容去重后汇总。
	//
	// prelude 是跨文件类型定义，同一份 typedef 在多处 prelude 里重复出现会被
	// 各自的 include guard 挡住；这里再去一次重，减少 TUPrelude 的体量。
	seenPrelude := make(map[string]bool)
	for _, part := range pr.tuPreludeParts {
		if seenPrelude[part] {
			continue
		}
		seenPrelude[part] = true
		idx.HeaderBlock += part
		if !strings.HasSuffix(idx.HeaderBlock, "\n") {
			idx.HeaderBlock += "\n"
		}
	}

	for inst, set := range reqSet {
		var paths []string
		for p := range set {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		idx.Requesters[inst] = paths
		// 第 1 优先：模板定义文件本身实例化了该实例 → 归它
		owner := ""
		for _, fn := range instNameToFuncNames(inst, idx.Defined) {
			def := idx.Defined[fn]
			if def != "" && set[def] {
				if owner == "" || def < owner {
					owner = def
				}
			}
		}
		// 第 2 优先：全体实例化者里路径最小的那个（确定性）
		if owner == "" && len(paths) > 0 {
			owner = paths[0]
		}
		if owner != "" {
			idx.Owner[inst] = owner
		}
	}
	return idx
}

// entryTUPath 入口 TU 的伪路径：空串表示"主程序"，任何 .kl 文件的绝对路径都不会等于它。
const entryTUPath = ""

// multiTUBuild 多 TU 构建的全部输入/产物。
type multiTUBuild struct {
	// Sources 文件名（稳定） -> C 源
	Sources map[string]string
	// DefModules 定义 TU 依赖的 std 模块
	DefModules []string
	// Prelude 跨 TU 前置段（供诊断）
	Prelude string
}

// assembleMultiTU 把 TU 拆分结果组装成完整的多 TU 构建（不落盘、不编译）。
//
// 入口 TU 的 C 源由 genEntry 回调生成：主流程持有已配置好的 CodeGenerator
// （escape/SOR/局部类型/返回类型注入都在里面），本函数只负责把 TUMode/
// prelude/泛型归属这些"多 TU 专属"配置套上去再调一次 Generate。
//
// 返回 nil 表示没有可用的拆分结果，调用方回退单 TU —— 单 TU 路径的语义是
// 被验证过的基线，回退永远安全。
func assembleMultiTU(split *tuSplitResult, idx *genericOwnerIndex, cfg *config.Config, genEntry func(*codegen.CodeGenerator) string, headerStubs string) *multiTUBuild {
	if split == nil || len(split.TUs) == 0 {
		return nil
	}
	b := &multiTUBuild{Sources: make(map[string]string), DefModules: nil, Prelude: split.Prelude}

	// 定义 TU：文件名取"原名 + 路径哈希"，避免不同目录下的同名 .kl 互相覆盖。
	//
	// 每个定义 TU 都要看到**全部** TU 的 header，不只是自己的：库文件之间可以
	// 互相调用（lib_a 调 libsub 的 sub_value），而 TUPrelude 只在生成时注入
	// 一次。把全量 header 前置到每一份 C 源，等价于"所有接口都在每个 TU 的
	// 顶部可见"。header 自带内容哈希 guard，重复包含无副作用；代价只是编译期
	// 多解析几百行声明。
	//
	// 每个定义 TU 都要看到**所有** TU 的接口（库之间可互相调用；lib_a 调
	// libsub 的 sub_value 就是真实用例），而不只是自己的。接口段在探测阶段
	// 已汇总进 idx.HeaderBlock 并由 compileFile 注入 Prelude —— 这里不再
	// 二次拼接：拼接会绕过 include 顺序（header 用到 int32_t / KAULA_EXPORT，
	// 必须排在 #include 之后）。
	used := make(map[string]bool)
	for _, tu := range split.TUs {
		b.Sources[tuObjectName(tu.Path, used)] = tu.Source
		for _, m := range tu.UsedModules {
			b.DefModules = append(b.DefModules, m)
		}
	}

	// 入口 TU：类型 prelude 与各定义 TU 的接口 header 前置到主 C 的 include 之后，
	// 使主程序能看到跨文件的类型、extern 变量与泛型实例原型。
	entryCfg := *cfg
	entryCfg.TUMode = "entry"
	entryCfg.TUPrelude = split.Prelude + "\n" + split.Headers
	// 被导入文件依赖的 std 头文件：入口 TU 由 localImportCode 前置，
	// 各定义 TU 靠这一项补齐（否则 println_multi 等声明缺失 → 链接失败）。
	entryCfg.TUHeaderStubs = headerStubs
	if idx != nil {
		owner := idx.Lookup
		entryCfg.TUGenericOwner = func(inst string) bool { return owner(inst, entryTUPath) }
	}
	entryCG := codegen.NewCodeGenerator(&entryCfg)
	b.Sources[entryTUBasename+".c"] = genEntry(entryCG)

	// 入口 TU 依赖的 std 模块也要链接（否则只有库 TU 用到的模块被带上）
	b.DefModules = append(b.DefModules, entryCG.GetUsedModules()...)
	return b
}

// hasLocalImports 报告主程序是否 import 了本地 .kl 文件。
// 多 TU 与单 TU 的预编译必须由同一判定驱动，否则两条路径的符号表会不一致。
func hasLocalImports(program *ast.Program) bool {
	if program == nil {
		return false
	}
	for _, stmt := range program.Statements {
		if imp, ok := stmt.(*ast.ImportStatement); ok && imp.IsLocal {
			return true
		}
	}
	return false
}

// tuOwnerIndex 本次构建的泛型实例归属索引。
// 探测（buildGenericOwnerIndex）只跑一次：它要解析并 codegen 所有被 import
// 的文件两遍，成本不低，重复跑纯属浪费。
var tuOwnerIndex *genericOwnerIndex

// tuObjectName 每个 .kl TU 的稳定文件名：<原名>.<短哈希>.c
// 短哈希让不同目录的同名文件互不冲突，同时保留原名的可读性。
func tuObjectName(absPath string, used map[string]bool) string {
	base := sanitizeTUName(filepath.Base(absPath))
	sum := sha256.Sum256([]byte(absPath))
	name := base + "." + hex.EncodeToString(sum[:4]) + ".tu.c"
	if used[name] {
		// 理论上不可能（哈希碰撞到 32 位），留一个确定性的兜底
		name = base + "." + hex.EncodeToString(sum[:]) + ".tu.c"
	}
	used[name] = true
	return name
}

// sanitizeTUName 把任意文件名收敛到 C 标识符友好的字符集（只用于文件名，不影响语义）。
func sanitizeTUName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "tu"
	}
	return b.String()
}

func (s *localCompileState) compileFile(localPath string, inputDir string) {
	if s.compiled[localPath] {
		return
	}
	s.compiled[localPath] = true

	absPath := localPath
	if !filepath.IsAbs(absPath) {
		// 路径导入在解析阶段已解析为相对文件/工作目录的路径，
		// 这里先按输入目录尝试，失败则按 CWD 原样使用
		if candidate := filepath.Join(inputDir, absPath); fileExists(candidate) {
			absPath = candidate
		}
	}

	data, err := os.ReadFile(absPath)
	if err != nil {
		fmt.Printf("[Multi-file] Warning: Failed to read %s: %v\n", localPath, err)
		return
	}

	// 记录内容哈希，纳入增量缓存键校验（内容变化即缓存失效）
	if abs, errAbs := filepath.Abs(absPath); errAbs == nil {
		absPath = abs
	}
	s.fileHashes[absPath] = cache.HashContent(data)

	localSource := string(data)
	s.errorCollector.SetSource(localSource)
	localLex := lexer.NewLexer(localSource)
	localLex.SetErrorCollector(s.errorCollector)
	localParser := parser.NewParser(localLex)
	localParser.SetErrorCollector(s.errorCollector)
	localParser.SetFile(absPath)
	localParser.EnableLogging(false)
	localParser.SetSkipMainCheck(true)
	errCountBefore := len(s.errorCollector.Errors())
	localProgram := localParser.Parse()
	if os.Getenv("KAULA_DEBUG_LOCAL_IMP") == "1" {
		fmt.Printf("[DBG-PARSE] %s hasErr=%v ecErrs=%d lexErrs=%d\n",
			absPath, localParser.HasErrors(), len(s.errorCollector.Errors())-errCountBefore,
			len(localParser.LexerErrorCollector().Errors()))
		if localParser.HasErrors() {
			for _, e := range localParser.LexerErrorCollector().Errors() {
				if e != nil {
					fmt.Printf("[DBG-LEXERR] %s %d:%d %s\n", absPath, e.Line, e.Column, e.Message)
				}
			}
		}
	}

	if len(s.errorCollector.Errors()) > errCountBefore {
		fmt.Printf("[Multi-file] Parse errors in %s\n", localPath)
		for _, e := range s.errorCollector.Errors()[errCountBefore:] {
			if e != nil {
				fmt.Printf("[Multi-file]   %d:%d %s\n", e.Line, e.Column, e.Message)
			}
		}
		return
	}

	// 记录本 TU 的派生产物供快照落盘；defer 覆盖 probe/正式/复用所有返回路径。
	reuseEntry := cache.TUReuseEntry{
		ASTHash: cache.CanonicalASTHash(localProgram),
	}
	for _, stmt := range localProgram.Statements {
		if fn, ok := stmt.(*ast.FunctionStatement); ok {
			if fn.IsPublic {
				reuseEntry.PubFuncs = append(reuseEntry.PubFuncs, fn.Name)
			}
			if fn.IsExported {
				reuseEntry.ExportFuncs = append(reuseEntry.ExportFuncs, fn.Name)
			}
			if fn.Generic || len(fn.TypeParams) > 0 {
				reuseEntry.DefinedGenerics = append(reuseEntry.DefinedGenerics, fn.Name)
			}
		}
	}
	var lastTUProduced *localImportTU
	var lastAllCode string
	s.reuseLog[absPath] = reuseEntry
	defer func() {
		dst := s.reuseLog[absPath]
		if dst.Source == "" && lastTUProduced != nil && lastTUProduced.Path == absPath {
			dst.Source = lastTUProduced.Source
			dst.Prelude = lastTUProduced.Prelude
			dst.Header = lastTUProduced.Header
			dst.GenericDefs = lastTUProduced.GenericDefs
			dst.ProbeGenericDefs = append([]string{}, lastTUProduced.GenericDefs...)
			dst.ProbeCaptured = true
			dst.UsedModules = lastTUProduced.UsedModules
		}
		if dst.AllCode == "" && lastAllCode != "" {
			dst.AllCode = lastAllCode
		}
		if len(dst.LocalHeaders) == 0 {
			dst.LocalHeaders = append([]string{}, s.localHeaders...)
		}
		if len(dst.UsedModules) == 0 {
			dst.UsedModules = append([]string{}, s.usedModules...)
		}
		s.reuseLog[absPath] = dst
	}()

	// 先编译该文件自身的依赖（嵌套本地 import / 路径库导入）。
	// 必须在 AST 级复用之前遍历：TU 复用只跳过本 TU 的语义分析与代码生成，
	// 不能连同它的依赖链一起跳过，否则依赖链上的定义 TU 不会进入 s.tus /
	// s.fileHashes / s.reuseLog，链接期出现 undefined reference（且下一轮
	// 快照的 TU 集合被截断，错误会持续放大）。
	for _, stmt := range localProgram.Statements {
		if importStmt, ok := stmt.(*ast.ImportStatement); ok && importStmt.IsLocal {
			for _, nestedPath := range localImportFiles(importStmt) {
				s.compileFile(nestedPath, filepath.Dir(absPath))
			}
		}
	}

	// AST 级复用：canonical AST 与上次快照一致则跳过语义分析与代码生成，
	// 直接恢复该 TU 的派生产物（符号表、头文件集合、C 源）。
	// 多 TU 正式构建要求复用条目带有 C 源，避免历史损坏快照的空源条目让定义消失。
	reuse, hasReuse := s.tuReuse[absPath]
	reuseValid := hasReuse && reuse.ASTHash != "" &&
		reuse.ASTHash == cache.CanonicalASTHash(localProgram) &&
		(!s.tuSplit || s.tuProbe || reuse.Source != "")
	if reuseValid {
		if os.Getenv("KAULAC_DEBUG_FRONTEND_CACHE") == "1" {
			fmt.Fprintf(os.Stderr, "[FrontendCache] TU reused: %s\n", absPath)
		}
		s.applyTUReuse(absPath, reuse)
		return
	}

	// 收集 pub 函数名
	for _, stmt := range localProgram.Statements {
		if fnStmt, ok := stmt.(*ast.FunctionStatement); ok && fnStmt.IsPublic {
			s.pubFuncs[fnStmt.Name] = true
		}
		if fnStmt, ok := stmt.(*ast.FunctionStatement); ok && s.definedGenerics != nil &&
			(fnStmt.Generic || len(fnStmt.TypeParams) > 0) {
			s.definedGenerics[fnStmt.Name] = true
		}
		// 收集 export 函数名：export 含 pub 语义（跨文件可见 + C 级导出），
		// 调用端必须保持原名（不加 K_ 前缀），与定义端命名一致。
		if fnStmt, ok := stmt.(*ast.FunctionStatement); ok && fnStmt.IsExported {
			s.exportFuncs[fnStmt.Name] = true
		}
	}

	// 语义分析（跳过 main 检查）
	// 关键：复用主 errorCollector，让被 import 文件的 sema 错误也能被 fail-fast gate 捕获。
	// 旧实现 NewSemanticAnalyzer() 自建私有 collector，导致被 import 文件的类型错误
	// 一路绿灯走到 codegen 并产出"合法外观的错误二进制"（审计 §4.2.1）。
	localAnalyzer := sema.NewSemanticAnalyzerWithConfig("kaula/stdlib.json", s.errorCollector)
	if s.stdlibConfig != nil {
		localAnalyzer.SetStdlibConfig(s.stdlibConfig)
	}
	// 本文件依赖的跨文件 pub/export 符号也注册给本地分析器
	depDir := filepath.Dir(absPath)
	localReg := newLocalImportRegistry(localProgram, depDir)
	localPubTypes := collectLocalPubTypes(localReg)
	localAnalyzer.SetLocalImportFuncs(collectLocalPubFuncs(localReg))
	localAnalyzer.SetLocalModuleFuncs(collectLocalAllFuncs(localReg))
	localAnalyzer.SetLocalPubVars(collectLocalPubVars(localReg))
	localAnalyzer.SetLocalPubTypes(localPubTypes)
	if os.Getenv("KAULA_DEBUG_LOCAL_IMP") == "1" && (strings.HasSuffix(absPath, "app.kl") || strings.HasSuffix(absPath, "p67lib.kl")) {
		for idx, st := range localProgram.Statements {
			fmt.Printf("[DBG-STMT] %s[%d] %T\n", absPath, idx, st)
		}
	}
	prefixStmts, prefixFuncs := collectLocalPrefixDefs(localReg)
	if os.Getenv("KAULA_DEBUG_LOCAL_IMP") == "1" {
		dbgFuncs := collectLocalAllFuncs(localReg)
		dbgImports := 0
		for _, st := range localProgram.Statements {
			if im, ok := st.(*ast.ImportStatement); ok {
				dbgImports++
				fmt.Printf("[DBG-IMP] %s: local=%v raw=%q path=%q paths=%v\n",
					absPath, im.IsLocal, im.Path, im.LocalPath, im.LocalPaths)
			}
		}
		fmt.Printf("[DBG] compileFile %s depDir=%s srcLen=%d srcHead=%q stmts=%d nImports=%d order=%v nFuncs=%d has_get_kid=%v\n",
			absPath, depDir, len(localSource), localSource[:40], len(localProgram.Statements), dbgImports, localReg.order, len(dbgFuncs), dbgFuncs["kw_elem_get_kid"])
	}
	flushLocalImportParseErrors(s.errorCollector)
	if len(prefixStmts) > 0 || len(prefixFuncs) > 0 {
		localAnalyzer.SetLocalExternalPrefixes(prefixStmts, prefixFuncs)
	}
	localAnalyzer.SetLibraryMode(true) // 库文件: 跳过 unused-function 检查(函数可能被外部调用)
	localAnalyzer.SetSOREnabled(s.cfg.SOR)
	// 被 import 的库文件里也可能有 object 声明，裸机模式同样要在 sema 拦住，
	// 否则错误符号照样漏到链接期。
	localAnalyzer.SetFreestanding(s.cfg != nil && s.cfg.Freestanding)
	localAnalyzer.Analyze(localProgram)

	// 代码生成（本地文件使用 freestanding 模板，避免注入用户态/宿主入口）
	localCfg := *s.cfg
	localCfg.Boot = "none"
	if s.tuSplit {
		/*
		 * 每个被 import 的文件是一份独立的 C 翻译单元：
		 *   - 入口归属 = definition（不生成 main / _kaula_entry）；
		 *   - 泛型实例归属：由本文件实例化的实例归本文件定义（唯一性由调用方
		 *     通过 tuOwner 复核，见 buildMultiTU）；跨文件调用方 TU 只出原型。
		 */
		localCfg.TUMode = "definition"
		localCfg.TUPrelude = s.tuHeaderBlock
		if s.tuOwner != nil {
			// 归属决策：只有归属本文件的实例才生成函数体，其余只出原型。
			path := absPath
			localCfg.TUGenericOwner = func(inst string) bool { return s.tuOwner(inst, path) }
		}
	}
	localCG := codegen.NewCodeGenerator(&localCfg)
	if s.stdlibConfig != nil {
		localCG.SetStdlibConfig(s.stdlibConfig)
	}
	// 跨文件公共类型同样必须注入本地 codegen：
	// 1) 前置声明阶段按 localPubTypes 跳过引用这些类型的函数原型
	//    （typedef 在被导入文件的段中，本文件内不可见）
	// 2) 变量声明/字面量的 convertType 需要映射 K_ 前缀 C 名
	localCG.SetLocalPubTypes(localPubTypes)
	if len(prefixStmts) > 0 || len(prefixFuncs) > 0 {
		localCG.SetLocalExternalPrefixes(prefixStmts, prefixFuncs)
	}
	localCG.SetLocalImportReturnTypes(collectLocalPubFuncReturns(localReg))
	// 前端 AST 优化（if 链转跳转表 + 保守 LICM）：被导入文件同样要走一遍，
	// 否则本地库与主程序会拿到不同形态的代码。
	if opt.Enabled(s.cfg.ResolveOptLevel(s.cfg.OptLevel)) {
		localOptOpts := opt.DefaultOptions()
		localOptOpts.LICMAllowArithmetic = s.cfg.Release
		opt.OptimizeProgram(localProgram, localOptOpts)
	}
	localOutput := localCG.Generate(localProgram)

	// 收集本地文件依赖的 std 模块头文件（如 math/math.h、memory/memory.h），
	// 注入到主 TU 中，使库内部 import std.xxx 的声明对调用方可见。
	// 探针模式（多 TU 第 1 遍）同样收集，见 collectHeaders 字段说明。
	for _, line := range strings.Split(localOutput, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "#include") {
			continue
		}
		if strings.Contains(trimmed, "<") {
			continue
		}
		if s.tuProbe && !s.collectHeaders {
			continue
		}
		if !s.localHeaderSet[trimmed] {
			s.localHeaderSet[trimmed] = true
			s.localHeaders = append(s.localHeaders, line)
		}
	}

	// 收集本地文件依赖的 std 模块（链接阶段需要对应 .c 实现）
	for _, m := range localCG.GetUsedModules() {
		if !s.usedModuleSet[m] {
			s.usedModuleSet[m] = true
			s.usedModules = append(s.usedModules, m)
		}
	}

	if s.tuSplit {
		art := localCG.TUArtifacts()
		if s.tuProbe {
			/*
			 * 探测模式：登记"本文件"的实例清单 / 泛型定义 / 接口段，不产出 C 源。
			 *
			 * 必须在这里（compileFile 返回前、按 absPath）登记，而不是在
			 * buildGenericOwnerIndex 里事后按"顶层文件"归属：一个库被多个文件
			 * import 时只会编译一次，把它算到哪个调用者头上都会冤枉另一个。
			 * 每个文件自己在返回时落盘，天然一一对应。
			 */
			s.tuProbeByPath[absPath] = append(s.tuProbeByPath[absPath], art.GenericDefs...)
			pe := s.reuseLog[absPath]
			pe.ProbeGenericDefs = append([]string{}, art.GenericDefs...)
			pe.ProbeCaptured = true
			s.reuseLog[absPath] = pe
			for fn := range s.definedGenerics {
				if prev, ok := s.probeGenericsByPath[fn]; !ok || absPath < prev {
					s.probeGenericsByPath[fn] = absPath
				}
			}
			if art.Prelude != "" || art.ClosureDefs != "" {
				s.tuPreludeParts = append(s.tuPreludeParts, art.ClosureDefs+art.Prelude)
			}
			if art.Header != "" {
				guard := codegen.TUHeaderGuard(absPath)
				s.tuPreludeParts = append(s.tuPreludeParts, "#ifndef "+guard+"\n#define "+guard+"\n"+art.Header+"#endif\n")
			}
			return
		}
		s.tus = append(s.tus, &localImportTU{
			Path:        absPath,
			Source:      art.Source,
			Prelude:     art.ClosureDefs + art.Prelude,
			Header:      art.Header,
			GenericDefs: art.GenericDefs,
			UsedModules: art.UsedModules,
		})
		lastTUProduced = s.tus[len(s.tus)-1]
		if verboseMode {
			fmt.Printf("[Multi-file] TU: %s (%d bytes)\n", absPath, len(art.Source))
		}
		return
	}

	// 提取函数定义（去掉 includes 和 main）
	funcCode := extractFunctionDefs(localOutput)
	if funcCode != "" {
		fmt.Printf("[Multi-file] Compiled local import: %s\n", localPath)
		s.allCode += funcCode + "\n"
		lastAllCode = funcCode
	}
}

// applyTUReuse 恢复一个 AST 未变 TU 的全部派生产物。
// 字段与 compileFile 的写入一一对应，漏项会导致跨文件符号表不一致。
func (s *localCompileState) applyTUReuse(absPath string, r cache.TUReuseEntry) {
	// 复用条目本身就是本 TU 的完整派生产物，必须同步写回 reuseLog：
	// defer 会以初始化的空 Source 条目覆盖它，使下一轮快照丢失该 TU 的 C 源。
	s.reuseLog[absPath] = r
	for _, n := range r.PubFuncs {
		s.pubFuncs[n] = true
	}
	for _, n := range r.ExportFuncs {
		s.exportFuncs[n] = true
	}
	for _, n := range r.DefinedGenerics {
		s.definedGenerics[n] = true
		if s.tuProbe {
			if prev, ok := s.probeGenericsByPath[n]; !ok || absPath < prev {
				s.probeGenericsByPath[n] = absPath
			}
		}
	}
	for _, n := range r.ProbeGenerics {
		s.tuGenerics[n] = true
	}
	for _, n := range r.ProbeGenericDefs {
		s.tuProbeByPath[absPath] = append(s.tuProbeByPath[absPath], n)
	}
	for _, n := range r.LocalHeaders {
		if !s.localHeaderSet[n] {
			s.localHeaderSet[n] = true
			s.localHeaders = append(s.localHeaders, n)
		}
	}
	for _, m := range r.UsedModules {
		if !s.usedModuleSet[m] {
			s.usedModuleSet[m] = true
			s.usedModules = append(s.usedModules, m)
		}
	}
	if r.AllCode != "" {
		s.allCode += r.AllCode + "\n"
	}
	if s.tuSplit {
		if s.tuProbe {
			if r.Prelude != "" {
				s.tuPreludeParts = append(s.tuPreludeParts, r.Prelude)
			}
			if r.Header != "" {
				guard := codegen.TUHeaderGuard(absPath)
				s.tuPreludeParts = append(s.tuPreludeParts, "#ifndef "+guard+"\n#define "+guard+"\n"+r.Header+"#endif\n")
			}
			return
		}
		s.tus = append(s.tus, &localImportTU{
			Path:        absPath,
			Source:      r.Source,
			Prelude:     r.Prelude,
			Header:      r.Header,
			GenericDefs: r.GenericDefs,
			UsedModules: r.UsedModules,
		})
	}
	s.reuseLog[absPath] = r
}

// extractFunctionDefs 从 C 代码中提取函数定义（去掉 #include 和 main 函数）
func extractFunctionDefs(cCode string) string {
	lines := strings.Split(cCode, "\n")
	var result []string
	braceDepth := 0     // 当前大括号深度（追踪函数体）
	inFunction := false // 是否在函数体内
	skipMain := false   // 是否在跳过 main 函数

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)

		// 注意: #include 行不再跳过——库文件用到的 std 头(如 "memory/memory.h")
		// 必须保留, 否则 kmm_v4_alloc 等函数在合并后的 C 中未声明。
		// 所有头文件都有 include guard, 重复包含无害。

		// 跳过 Windows 浮点 stub(每个生成 TU 各有一份, 提取会与主文件重复定义)
		if strings.HasPrefix(trimmed, "int _fltused") {
			continue
		}

		// 如果正在跳过 main 函数体
		if skipMain {
			for _, c := range line {
				if c == '{' {
					braceDepth++
				} else if c == '}' {
					braceDepth--
				}
			}
			if braceDepth <= 0 {
				skipMain = false
				inFunction = false
				braceDepth = 0
			}
			continue
		}

		// 检测入口函数开始（不在函数体内时）
		//
		// 不只是 int main(：裸机模板 freestanding.c.tmpl 会额外生成 _kaula_entry，
		// 本地 import 文件用同一模板生成，把整段入口带进片段后注入主 TU，
		// 结果是每个本地 import 都多一份 _kaula_entry → "redefinition of '_kaula_entry'"。
		if !inFunction && (strings.Contains(trimmed, "int main(") ||
			strings.Contains(trimmed, "void _kaula_entry(")) {
			skipMain = true
			inFunction = true
			braceDepth = 0
			for _, c := range trimmed {
				if c == '{' {
					braceDepth++
				} else if c == '}' {
					braceDepth--
				}
			}
			if braceDepth <= 0 && strings.Contains(trimmed, "{") {
				// 单行 main 函数（罕见）
				skipMain = false
				inFunction = false
				braceDepth = 0
			}
			continue
		}

		// 如果在函数体内（非 main），保留行并更新大括号深度
		if inFunction {
			result = append(result, line)
			for _, c := range line {
				if c == '{' {
					braceDepth++
				} else if c == '}' {
					braceDepth--
				}
			}
			if braceDepth <= 0 {
				inFunction = false
				braceDepth = 0
			}
			continue
		}

		// 不在函数体内：检测函数定义开始（包含 { 的非注释行）
		if strings.Contains(trimmed, "{") && !strings.HasPrefix(trimmed, "//") && !strings.HasPrefix(trimmed, "/*") {
			inFunction = true
			braceDepth = 0
			result = append(result, line)
			for _, c := range trimmed {
				if c == '{' {
					braceDepth++
				} else if c == '}' {
					braceDepth--
				}
			}
			if braceDepth <= 0 {
				inFunction = false
				braceDepth = 0
			}
			continue
		}

		// 其他行（前向声明、空行等）保留
		result = append(result, line)
	}

	return strings.Join(result, "\n")
}

// injectLocalCode 将本地导入的函数定义注入到主 C 代码中
// 优先插入到最后一个 #include 之后（早于主文件的函数体），
// 保证主文件中任意函数（不仅是 main）调用导入函数时声明可见。
func injectLocalCode(mainCode, localCode string) string {
	// 首选：最后一个 #include 行之后（主文件函数定义之前）
	if lastInc := strings.LastIndex(mainCode, "#include"); lastInc >= 0 {
		if endOfLine := strings.Index(mainCode[lastInc:], "\n"); endOfLine >= 0 {
			insertAt := lastInc + endOfLine + 1
			return mainCode[:insertAt] + "\n" + localCode + "\n" + mainCode[insertAt:]
		}
	}

	// 兜底 1：找到 "int main" 的位置
	mainIdx := strings.Index(mainCode, "int main(")
	if mainIdx == -1 {
		// 没有 main 函数：优先插入到注入锚点（用户态模板定义在 includes 之后），
		// 确保本地导入的函数原型/定义在类型定义之后、函数使用之前可见
		if anchorIdx := strings.Index(mainCode, "__KAULA_LOCAL_IMPORT_ANCHOR__"); anchorIdx >= 0 {
			endOfLine := strings.Index(mainCode[anchorIdx:], "\n")
			if endOfLine >= 0 {
				insertAt := anchorIdx + endOfLine + 1
				return mainCode[:insertAt] + "\n" + localCode + mainCode[insertAt:]
			}
		}
		if parts := strings.SplitN(mainCode, "\n\n", 2); len(parts) == 2 {
			return parts[0] + "\n\n" + localCode + "\n" + parts[1]
		}
		return mainCode + "\n" + localCode
	}

	// 在 main 函数之前插入本地代码
	before := mainCode[:mainIdx]
	after := mainCode[mainIdx:]
	return before + localCode + "\n" + after
}

// verboseMode 包级开关: ninja 风格默认安静, --verbose 显示完整过程
var verboseMode = false

// kmmMaxScopeDepth 与 KMM 头文件中的 KMM_V4_MAX_SCOPE_DEPTH 保持一致，
// 仅用于编译期诊断文案（运行期上限由 KMM 自身强制）。
const kmmMaxScopeDepth = 1024

// compilerBuildStamp 返回编译器自身的构建标识，用于让代码生成缓存随
// kaulac 二进制变化而失效。
//
// 之前缓存键只含源文件路径/模式/优化等级/池容量，**不含编译器版本**：改了
// codegen 重新构建 kaulac 后，同一份源码仍会命中旧 .c 缓存（版本号是硬编码的
// "0.1.0-alpha"），生成结果静默停留在旧代码上——开发时表现为"改了没效果"。
// 取可执行文件的 size+mtime_ns 作为构建标识：无需改构建脚本重新打戳，
// 重新构建二进制必然改变它。
func compilerBuildStamp() string {
	exe, err := os.Executable()
	if err != nil {
		return "unknown"
	}
	st, err := os.Stat(exe)
	if err != nil {
		return "unknown"
	}
	return fmt.Sprintf("%d-%d", st.Size(), st.ModTime().UnixNano())
}

// hasTestFunctions 报告程序中是否存在带 #[test] 属性的函数。
// 单元测试模式据此拦截「无测试函数」的文件，避免退化成普通 main 静默返回 0。
func hasTestFunctions(program *ast.Program) bool {
	found := false
	if program == nil {
		return false
	}
	program.Traverse(func(n ast.Node) {
		if fn, ok := n.(*ast.FunctionStatement); ok && ast.HasAttribute(fn.Attributes, "test") {
			found = true
		}
	})
	return found
}

// isFmtSubcommand 判断一个 token 是否为 kaulac fmt 的子命令关键字。
//
// fmt 的参数预扫描靠它划边界：`fmt` 之后一路收到下一个子命令之前，
// 这样排在文件名之后的旗标（--write / -w）不会被漏掉。
// 若按「是否 - 开头」判断，`kaulac fmt file x.kl --write` 会只收集到 x.kl，
// --write 被静默丢弃，命令退化成只打印不落盘。
func isFmtSubcommand(tok string) bool {
	switch tok {
	case "file", "stdin", "check":
		return true
	default:
		return false
	}
}

// compilerValueFlags 是需要吃掉「下一个参数当值」的旗标。漏掉任何一个都会把它的值
// 当成输入文件（`--boot pvh` 曾让 pvh 变成 inputFile，boot 模式被静默忽略）。
// 名单必须与 config.loadFlags 里注册的非 bool 旗标保持一致。
// main 的预扫描和 unittest 的参数拆分共用这一份名单。
var compilerValueFlags = map[string]bool{
	"-o": true, "--output": true,
	"-output-dir": true, "--output-dir": true,
	"-template": true, "--template": true,
	"-include": true, "--include": true,
	"-stdlib": true, "--stdlib": true,
	"-pkglib": true, "--pkglib": true,
	"-source-dir": true, "--source-dir": true,
	"-target": true, "--target": true,
	"-opt": true, "--opt": true,
	"-target-triple": true, "--target-triple": true,
	"-link-script": true, "--link-script": true,
	"-entry": true, "--entry": true,
	"-output-format": true, "--output-format": true,
	"-boot": true, "--boot": true,
	"-boot-file": true, "--boot-file": true,
	"-boot-arch": true, "--boot-arch": true,
	"-cc": true, "--cc": true,
	"-cflags": true, "--cflags": true,
	"-defines": true, "--defines": true,
	"-libs": true, "--libs": true,
	"-queue": true, "--queue": true,
	"-spendable": true, "--spendable": true,
	"-memory-limit": true, "--memory-limit": true,
	"-timeout": true, "--timeout": true,
	"-debug-level": true, "--debug-level": true,
	"-analyze-pkg": true, "--analyze-pkg": true,
	"-build-pkglib": true, "--build-pkglib": true,
	"-arcade-game": true, "--arcade-game": true,
	"-arcade-threshold": true, "--arcade-threshold": true,
}

func main() {
	parser.EnableImportEnvCache()
	// kaulac arcade：长编译小游戏（list/install/play/...）。
	// 必须在所有子命令与 flag 预扫描之前拦截。
	if len(os.Args) > 1 && os.Args[1] == "arcade" {
		os.Exit(arcade.RunCLI(os.Args[2:]))
	}
	// 长编译小游戏监督器：启用且满足条件时，把真正的编译放到子进程执行，
	// 本进程负责异步日志、阈值提示与游戏生命周期。未启用时 handled=false，
	// 主流程零变化。
	if code, handled := arcade.Supervise(os.Args); handled {
		os.Exit(code)
	}
	// Test subcommands own their flags and must bypass compiler flag pre-scanning.
	if len(os.Args) > 1 && os.Args[1] == "test" {
		os.Exit(runTestsCLI(os.Args[2:], false))
	}
	if len(os.Args) > 2 && os.Args[1] == "workspace" && os.Args[2] == "test" {
		os.Exit(runTestsCLI(os.Args[3:], true))
	}
	// kaulac pkg publish：发布库到注册源（gitee/github 组织）。
	// 必须在预扫描前拦截：pkg 子命令收集参数到第一个 '-' 旗标即截断，
	// `publish` 的 --target/--org/--tag 等旗标会走丢。
	if len(os.Args) > 2 && os.Args[1] == "pkg" && os.Args[2] == "publish" {
		os.Exit(runPkgPublish(os.Args[3:]))
	}
	// kaulac unittest：单元测试（#[test] runner）。
	// 目标是单个已存在的 .kl 文件时走常规编译流程（下方预扫描会置 testMode）；
	// 无参、传目录或路径不存在时进入批量模式，逐个文件以子进程复用该流程。
	if len(os.Args) > 1 && os.Args[1] == "unittest" {
		// 先把旗标（含取值旗标的值）和位置参数分开再判断：否则
		// `unittest x.kl --verbose` 因参数数 != 1 被当成批量模式，子进程收到同样的
		// 参数又进批量模式，无限自我调用；`--stdlib <path>` 的值也会被当成目标路径。
		positional, flags := splitUnittestArgs(os.Args[2:])
		if !isSingleFileTarget(positional) {
			root := "."
			if len(positional) > 0 {
				root = positional[len(positional)-1]
			}
			os.Exit(runUnittestBatch(root, flags))
		}
	}
	totalStart := time.Now()

	// 初始化本地化系统，检测系统语言
	i18n.Init()

	// ninja 风格: 默认安静, --verbose 显示完整过程
	verbose := false

	// 自定义参数（非 flag 参数，需在 flag.Parse 前手动提取）
	inputFile := ""
	cleanCache := false
	purgeCache := false
	showCacheStats := false
	initConfig := false
	showVersion := false
	workspaceCmd := ""          // workspace 子命令: init, build, list
	workspaceArgs := []string{} // workspace 子命令参数
	pkgCmd := ""                // pkg 子命令: add, build, list, remove, analyze
	pkgArgs := []string{}       // pkg 子命令参数
	fmtCmd := ""                // fmt 子命令: file, stdin, check
	fmtArgs := []string{}       // fmt 子命令参数
	testMode := false           // 测试模式：生成 #[test] 测试 runner

	// 预扫描 os.Args，提取非 flag 参数和自定义 flag
	// 修复：-o/--output 的值不应被误认为输入文件；子命令（compile/run 等）也不是输入文件
	customArgs := []string{}
	positionalArgs := []string{}
	args := os.Args[1:]
	knownSubcommands := map[string]bool{"compile": true, "run": true, "build": true, "check": true, "test": true, "unittest": true}
	valueFlags := compilerValueFlags
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--clean-cache":
			cleanCache = true
		case arg == "--purge-cache":
			purgeCache = true
		case arg == "--cache-stats":
			showCacheStats = true
		case arg == "--init":
			initConfig = true
		case arg == "--version" || arg == "-version" || arg == "-v":
			// 版本旗标：输出版本信息后直接退出（放在 flag.Parse 前处理，
			// 因为 flag 包未注册该旗标，交给 flag.Parse 会报 "flag provided but not defined"）
			showVersion = true
		case arg == "workspace":
			// workspace 子命令
			if i+1 < len(args) {
				workspaceCmd = args[i+1]
				i++
				// 收集 workspace 子命令的其余参数
				for i+1 < len(args) && len(args[i+1]) > 0 && args[i+1][0] != '-' {
					workspaceArgs = append(workspaceArgs, args[i+1])
					i++
				}
			}
		case arg == "pkg":
			// pkg 子命令
			if i+1 < len(args) {
				pkgCmd = args[i+1]
				i++
				// 收集 pkg 子命令的其余参数。
				// 既收集位置参数（包名/路径/URL），也收集带值旗标
				// （--name <v>、--ref <v>、-j <n>）；-j 自身是带值的
				// 但以 '-' 开头，不能用「非 - 开头」一刀切。
				for i+1 < len(args) {
					next := args[i+1]
					if next == "--name" || next == "--ref" || next == "-j" {
						pkgArgs = append(pkgArgs, next)
						i++
						if i+1 < len(args) {
							pkgArgs = append(pkgArgs, args[i+1])
							i++
						}
						continue
					}
					// 独立布尔旗标（如 tidy --apply），无值，直接收集后继续。
					if next == "--apply" || next == "-a" {
						pkgArgs = append(pkgArgs, next)
						i++
						continue
					}
					if len(next) > 0 && next[0] == '-' {
						break
					}
					pkgArgs = append(pkgArgs, next)
					i++
				}
			}
		case arg == "fmt":
			// fmt 子命令
			if i+1 < len(args) {
				fmtCmd = args[i+1]
				i++
				// 收集 fmt 子命令的其余参数。
				// 边界必须按「是否下一个 fmt 子命令」来切，不能按「是否 - 开头」——
				// 后者会让排在文件名之后的旗标（`fmt file x.kl --write`）
				// 被整段漏掉，使 --write 静默失效、只打印不落盘。
				for i+1 < len(args) && !isFmtSubcommand(args[i+1]) {
					fmtArgs = append(fmtArgs, args[i+1])
					i++
				}
			}
		case valueFlags[arg]:
			// 取值旗标：跳过其值，避免被误判为输入文件
			customArgs = append(customArgs, arg)
			if i+1 < len(args) {
				customArgs = append(customArgs, args[i+1])
				i++
			}
		default:
			if len(arg) > 0 && arg[0] != '-' {
				// 位置参数（输入文件/子命令）单独收集，稍后拼接到 flag 之后：
				// Go 的 flag.Parse 遇到第一个位置参数即停止解析，
				// 若保持原顺序，排在输入文件后的旗标（如 -output-dir）会被静默忽略
				positionalArgs = append(positionalArgs, arg)
				// 处理 test 子命令：kaulac test [file.kl]
				// 注意 test 已在 main() 开头被 testrunner 拦截并 return，
				// 真正走「生成 #[test] runner」的是 unittest 子命令。
				if arg == "test" || arg == "unittest" {
					// 单元测试模式：编译后自动运行自动生成的 #[test] runner，
					// runner 以失败测试数决定进程退出码。
					testMode = true
				} else if !knownSubcommands[arg] {
					// 只将非 flag、非子命令的参数视为输入文件候选
					inputFile = arg
				}
			} else {
				customArgs = append(customArgs, arg)
			}
		}
	}

	// 处理 --init 命令
	if initConfig {
		if _, err := os.Stat("kaula.json"); err == nil {
			fmt.Printf("kaula.json already exists. Use --init-force to overwrite.\n")
			os.Exit(1)
		}
		if err := config.GenerateDefaultConfig("kaula.json"); err != nil {
			fmt.Printf("Error: Failed to generate kaula.json: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("Generated kaula.json with default configuration.")
		return
	}

	// 处理 workspace 子命令
	if workspaceCmd != "" {
		switch workspaceCmd {
		case "init":
			if len(workspaceArgs) == 0 {
				fmt.Println("Usage: kaulac workspace init <member1> [member2] ...")
				fmt.Println("  Initialize a workspace with the given member directories.")
				os.Exit(1)
			}
			wd, _ := os.Getwd()
			if err := workspace.InitWorkspace(wd, workspaceArgs); err != nil {
				fmt.Printf("Error: %v\n", err)
				os.Exit(1)
			}
			fmt.Printf("Workspace initialized with %d members.\n", len(workspaceArgs))
			return
		case "list":
			wd, _ := os.Getwd()
			ws, err := workspace.LoadWorkspace(wd)
			if err != nil {
				fmt.Printf("Error: %v\n", err)
				os.Exit(1)
			}
			ws.ListMembers()
			return
		case "build":
			wd, _ := os.Getwd()
			ws, err := workspace.LoadWorkspace(wd)
			if err != nil {
				fmt.Printf("Error: %v\n", err)
				os.Exit(1)
			}
			release := false
			debug := false
			for _, arg := range workspaceArgs {
				if arg == "--release" {
					release = true
				}
				if arg == "--debug" {
					debug = true
				}
			}
			if err := ws.BuildAll(release, debug); err != nil {
				fmt.Printf("Error: %v\n", err)
				os.Exit(1)
			}
			return
		default:
			fmt.Printf("Unknown workspace command: %s\n", workspaceCmd)
			fmt.Println("Available commands: init, list, build, test")
			os.Exit(1)
		}
	}

	// 处理 pkg 子命令
	if pkgCmd != "" {
		switch pkgCmd {
		case "add":
			// kaulac pkg add <git-url | http-archive | local-path | package-name> [--name <name>] [--ref <branch>] [-j <n>]
			if len(pkgArgs) == 0 {
				fmt.Println("Usage: kaulac pkg add <git-url | http(s)-archive-url | local-path | package-name> [--name <name>] [--ref <branch>] [-j <n>]")
				fmt.Println("  Add a package to pkglib from a Git repository, HTTP(S) archive, local path,")
				fmt.Println("  or by bare package name from the built-in registry (gitee/github fastest-source).")
				fmt.Println("  Examples:")
				fmt.Println("    kaulac pkg add https://github.com/user/lib.git")
				fmt.Println("    kaulac pkg add https://github.com/user/lib.git --name mylib --ref main")
				fmt.Println("    kaulac pkg add https://example.com/pkg/mylib-1.2.3.tar.gz")
				fmt.Println("    kaulac pkg add https://example.com/project.zip --name mylib -j 8")
				fmt.Println("    kaulac pkg add ../local-lib --name mylib")
				fmt.Println("    kaulac pkg add tensor")
				fmt.Println("    kaulac pkg add tensor --ref 1.2.3")
				os.Exit(1)
			}
			target, err := pkgcmd.NewPkgTarget("")
			if err != nil {
				fmt.Printf("Error: %v\n", err)
				os.Exit(1)
			}
			source := pkgArgs[0]
			name := ""
			ref := ""
			concurrency := 0 // 0 = 默认
			for i := 1; i < len(pkgArgs); i++ {
				if pkgArgs[i] == "--name" && i+1 < len(pkgArgs) {
					name = pkgArgs[i+1]
					i++
				} else if pkgArgs[i] == "--ref" && i+1 < len(pkgArgs) {
					ref = pkgArgs[i+1]
					i++
				} else if pkgArgs[i] == "-j" && i+1 < len(pkgArgs) {
					if n, perr := strconv.Atoi(pkgArgs[i+1]); perr == nil && n > 0 {
						concurrency = n
					}
					i++
				}
			}

			var info *pkgcmd.PackageInfo
			switch {
			case isHTTPArchiveURL(source):
				// HTTP(S) 归档：多线程并发下载 + 解压
				info, err = target.AddHTTPArchive(source, name, concurrency)
			case strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") ||
				strings.HasPrefix(source, "git://") || strings.HasSuffix(source, ".git"):
				info, err = target.AddGitRepo(source, name, ref)
			default:
				// 裸名或本地路径：先判断 source 是否指向已存在的本地路径。
				// 路径存在（目录或文件）→ 本地安装，保留原有校验语义（非目录报错）；
				// 路径不存在 → 视为包名（裸名），走注册源双源择优解析（与 pkg fetch 对齐），
				// --name 覆盖包名，--ref 作为 semver 版本约束。
				if _, statErr := os.Stat(source); statErr == nil {
					info, err = target.AddLocalPath(source, name)
				} else {
					pkgName := source
					if name != "" {
						pkgName = name
					}
					info, err = target.AddRegistry(pkgName, ref)
				}
			}
			if err != nil {
				fmt.Printf("Error: %v\n", err)
				os.Exit(1)
			}
			fmt.Printf("[pkg] %s installed at %s\n", info.Name, info.Dir)
			if info.HasArchive {
				fmt.Printf("[pkg]   archive: ready\n")
			}
			if info.HasKLSource {
				fmt.Printf("[pkg]   type: kaula source\n")
			} else if info.HasSources {
				fmt.Printf("[pkg]   type: c/c++ library\n")
			} else if info.HasConfig {
				fmt.Printf("[pkg]   type: header-only\n")
			}
			return

		case "build":
			// kaulac pkg build <name> [--force]
			if len(pkgArgs) == 0 {
				fmt.Println("Usage: kaulac pkg build <name> [--force]")
				fmt.Println("  Build a package in pkglib.")
				os.Exit(1)
			}
			target, err := pkgcmd.NewPkgTarget("")
			if err != nil {
				fmt.Printf("Error: %v\n", err)
				os.Exit(1)
			}
			force := false
			for _, arg := range pkgArgs {
				if arg == "--force" {
					force = true
				}
			}
			name := pkgArgs[0]
			_, err = target.Build(name, force)
			if err != nil {
				fmt.Printf("Error: %v\n", err)
				os.Exit(1)
			}
			return

		case "analyze":
			// kaulac pkg analyze <name>
			if len(pkgArgs) == 0 {
				fmt.Println("Usage: kaulac pkg analyze <name>")
				fmt.Println("  Re-analyze a package and regenerate its JSON config.")
				os.Exit(1)
			}
			target, err := pkgcmd.NewPkgTarget("")
			if err != nil {
				fmt.Printf("Error: %v\n", err)
				os.Exit(1)
			}
			_, err = target.Analyze(pkgArgs[0])
			if err != nil {
				fmt.Printf("Error: %v\n", err)
				os.Exit(1)
			}
			return

		case "remove", "rm":
			// kaulac pkg remove <name>
			if len(pkgArgs) == 0 {
				fmt.Println("Usage: kaulac pkg remove <name>")
				fmt.Println("  Remove a package from pkglib.")
				os.Exit(1)
			}
			target, err := pkgcmd.NewPkgTarget("")
			if err != nil {
				fmt.Printf("Error: %v\n", err)
				os.Exit(1)
			}
			if err := target.Remove(pkgArgs[0]); err != nil {
				fmt.Printf("Error: %v\n", err)
				os.Exit(1)
			}
			fmt.Printf("[pkg] %s removed\n", pkgArgs[0])
			return

		case "list", "ls":
			// kaulac pkg list
			target, err := pkgcmd.NewPkgTarget("")
			if err != nil {
				fmt.Printf("Error: %v\n", err)
				os.Exit(1)
			}
			packages, err := target.List()
			if err != nil {
				fmt.Printf("Error: %v\n", err)
				os.Exit(1)
			}
			if len(packages) == 0 {
				fmt.Println("No packages installed.")
			} else {
				fmt.Printf("Installed packages (%d):\n", len(packages))
				for _, pkg := range packages {
					types := []string{}
					if pkg.HasArchive {
						types = append(types, "built")
					}
					if pkg.HasSources {
						types = append(types, "c/c++")
					}
					if pkg.HasKLSource {
						types = append(types, "kaula")
					}
					if pkg.HasConfig {
						types = append(types, "configured")
					}
					if pkg.IsGit {
						types = append(types, "git")
					}
					typeStr := "empty"
					if len(types) > 0 {
						typeStr = strings.Join(types, ", ")
					}
					fmt.Printf("  %-20s %s\n", pkg.Name, typeStr)
				}
			}
			return

		case "fetch":
			// kaulac pkg fetch - 强制联网拉取所有项目依赖
			wd, _ := os.Getwd()
			if err := pkgcmd.FetchProjectDeps(wd); err != nil {
				fmt.Printf("Error: %v\n", err)
				os.Exit(1)
			}
			return

		case "update":
			// kaulac pkg update [name] - 更新依赖（全部或指定包）
			wd, _ := os.Getwd()
			if len(pkgArgs) > 0 {
				// 更新单个包
				for _, name := range pkgArgs {
					if err := pkgcmd.UpdateSingleDep(wd, name); err != nil {
						fmt.Printf("Error: %v\n", err)
						os.Exit(1)
					}
				}
			} else {
				// 更新所有
				if err := pkgcmd.UpdateProjectDeps(wd); err != nil {
					fmt.Printf("Error: %v\n", err)
					os.Exit(1)
				}
			}
			return

		case "lock":
			// kaulac pkg lock - 显示锁状态
			wd, _ := os.Getwd()
			if err := pkgcmd.ShowLockStatus(wd); err != nil {
				fmt.Printf("Error: %v\n", err)
				os.Exit(1)
			}
			return

		case "verify":
			// kaulac pkg verify - 依赖图一致性体检（只读）
			wd, _ := os.Getwd()
			if runPkgVerify(wd) != 0 {
				os.Exit(1)
			}
			return

		case "tidy":
			// kaulac pkg tidy [--apply] - 依赖声明智能整理（默认 dry-run）
			wd, _ := os.Getwd()
			apply := false
			for _, a := range pkgArgs {
				if a == "--apply" || a == "-a" {
					apply = true
				}
			}
			if runPkgTidy(wd, apply) != 0 {
				os.Exit(1)
			}
			return

		default:
			fmt.Printf("Unknown pkg command: %s\n", pkgCmd)
			fmt.Println("Available commands: add, build, analyze, remove, list, fetch, update, lock, verify, tidy")
			os.Exit(1)
		}
	}

	// 处理 fmt 子命令
	if fmtCmd != "" {
		switch fmtCmd {
		case "file":
			// kaulac fmt file <file.kl> [--write]
			if len(fmtArgs) == 0 {
				fmt.Println("Usage: kaulac fmt file <file.kl> [--write]")
				fmt.Println("  Format a Kaula source file.")
				fmt.Println("  Without --write, prints formatted output to stdout.")
				fmt.Println("  With --write, overwrites the file in-place.")
				os.Exit(1)
			}
			writeBack := false
			var files []string
			for _, arg := range fmtArgs {
				if arg == "--write" || arg == "-w" {
					writeBack = true
				} else {
					files = append(files, arg)
				}
			}
			if len(files) == 0 {
				fmt.Println("Error: No input files specified")
				os.Exit(1)
			}
			formatter := formatter.New()
			for _, file := range files {
				if len(file) < 3 || file[len(file)-3:] != ".kl" {
					fmt.Printf("Error: %s is not a .kl file\n", file)
					os.Exit(1)
				}
				if writeBack {
					// FormatFileInPlace 自带护栏：解析失败或遇到未覆盖节点时
					// 拒绝落盘，避免把损坏源码写回。
					if err := formatter.FormatFileInPlace(file); err != nil {
						fmt.Printf("Error formatting %s: %v\n", file, err)
						os.Exit(1)
					}
					fmt.Printf("Formatted %s\n", file)
				} else {
					formatted, err := formatter.FormatFile(file)
					if err != nil {
						fmt.Printf("Error formatting %s: %v\n", file, err)
						os.Exit(1)
					}
					// stdout 模式同样要拦住不可信输出：
					// 解析失败时 parser 的错误恢复会产出畸形 AST，
					// 直接打印等于给出破坏源码的建议。
					if formatter.HasParseError() {
						fmt.Fprintf(os.Stderr, "Error: %s 解析失败，未输出格式化结果：\n", file)
						for _, msg := range formatter.ParseErrorMessages() {
							fmt.Fprintf(os.Stderr, "  %s\n", msg)
						}
						os.Exit(1)
					}
					if formatter.HasUnknown() {
						fmt.Fprintf(os.Stderr,
							"Error: %s 含有格式化器尚未覆盖的语法（%s），未输出结果。\n",
							file, strings.Join(formatter.UnknownNodes(), ", "))
						fmt.Fprintln(os.Stderr, "  请提交 Issue 反馈该语法，格式化器不会输出可能丢语义的代码。")
						os.Exit(1)
					}
					fmt.Println(formatted)
				}
			}
			return
		case "stdin":
			// kaulac fmt stdin - format from stdin
			data, err := os.Stdin.Stat()
			if err != nil {
				fmt.Printf("Error: %v\n", err)
				os.Exit(1)
			}
			if (data.Mode() & os.ModeCharDevice) != 0 {
				fmt.Println("Error: No input piped to stdin")
				fmt.Println("Usage: echo 'code' | kaulac fmt stdin")
				os.Exit(1)
			}
			var buf []byte
			tmp := make([]byte, 1024)
			for {
				n, err := os.Stdin.Read(tmp)
				if n > 0 {
					buf = append(buf, tmp[:n]...)
				}
				if err != nil {
					break
				}
			}
			formatter := formatter.New()
			formatted := formatter.FormatSource(string(buf))
			// stdin 模式同样 fail-fast：宁可报错，也不输出丢语义的代码。
			if formatter.HasParseError() {
				fmt.Fprintf(os.Stderr, "Error: 输入解析失败，未输出格式化结果：\n")
				for _, msg := range formatter.ParseErrorMessages() {
					fmt.Fprintf(os.Stderr, "  %s\n", msg)
				}
				os.Exit(1)
			}
			if formatter.HasUnknown() {
				fmt.Fprintf(os.Stderr,
					"Error: 输入含有格式化器尚未覆盖的语法（%s），未输出结果。\n",
					strings.Join(formatter.UnknownNodes(), ", "))
				fmt.Fprintln(os.Stderr, "  请提交 Issue 反馈该语法，格式化器不会输出可能丢语义的代码。")
				os.Exit(1)
			}
			fmt.Println(formatted)
			return
		case "check":
			// kaulac fmt check <file.kl> - check if file is formatted
			if len(fmtArgs) == 0 {
				fmt.Println("Usage: kaulac fmt check <file.kl>")
				fmt.Println("  Check if a file is properly formatted.")
				fmt.Println("  Exits with 0 if formatted, 1 if not.")
				os.Exit(1)
			}
			formatter := formatter.New()
			for _, file := range fmtArgs {
				if len(file) < 3 || file[len(file)-3:] != ".kl" {
					fmt.Printf("Error: %s is not a .kl file\n", file)
					os.Exit(1)
				}
				data, err := os.ReadFile(file)
				if err != nil {
					fmt.Printf("Error reading %s: %v\n", file, err)
					os.Exit(1)
				}
				formatter.Reset()
				formatted := formatter.FormatSource(string(data))
				// 解析失败 / 未覆盖语法时无法判断是否已格式化，
				// 应当报错退出，而不是谎报 "is not formatted"。
				if formatter.HasParseError() {
					fmt.Fprintf(os.Stderr, "Error: %s 解析失败，无法检查格式：\n", file)
					for _, msg := range formatter.ParseErrorMessages() {
						fmt.Fprintf(os.Stderr, "  %s\n", msg)
					}
					os.Exit(1)
				}
				if formatter.HasUnknown() {
					fmt.Fprintf(os.Stderr,
						"Error: %s 含有格式化器尚未覆盖的语法（%s），无法检查格式。\n",
						file, strings.Join(formatter.UnknownNodes(), ", "))
					os.Exit(1)
				}
				// --write 落盘时末尾追加换行(见 formatter.FormatFileInPlace),
				// 此处须用同一规范形比对,否则经 --write 处理过的文件会被误判为未格式化。
				if string(data) != formatted+"\n" {
					fmt.Printf("%s is not formatted\n", file)
					os.Exit(1)
				}
			}
			fmt.Println("All files are formatted")
			return
		default:
			fmt.Printf("Unknown fmt command: %s\n", fmtCmd)
			fmt.Println("Available commands: file, stdin, check")
			os.Exit(1)
		}
	}

	// 处理 --version / -v 命令：输出编译器版本并退出
	// 注意：不能调用 config.LoadConfig() —— 它内部会 flag.Parse()，
	// 而 --version 未在 flag 包注册，会触发 "flag provided but not defined" 退出。
	// 项目版本直接从 kaula.json 读取 "version" 字段。
	if showVersion {
		fmt.Println(version.Banner())
		if data, rerr := os.ReadFile("kaula.json"); rerr == nil {
			var projCfg struct {
				Version string `json:"version"`
			}
			if json.Unmarshal(data, &projCfg) == nil && projCfg.Version != "" {
				fmt.Printf("project version: %s\n", projCfg.Version)
			}
		}
		return
	}

	// 无参数运行时: 先展示 banner(logo + 版本), 再输出用法
	if len(os.Args) < 2 {
		fmt.Println(version.Banner())
		fmt.Println()
		printUsage(os.Args[0])
		os.Exit(1)
	}

	// 临时修改 os.Args 以供 flag.Parse() 使用（旗标在前，位置参数在后）
	os.Args = append([]string{os.Args[0]}, append(customArgs, positionalArgs...)...)

	// 加载配置（kaula.json + 命令行 flag，会调用 flag.Parse()）
	cfg, err := config.LoadConfig()
	if err != nil {
		fmt.Printf("Warning: Failed to load config: %v, using default\n", err)
	}
	// templates/ 必须能定位到：找不到 main.c.tmpl 时 codegen 会静默降级为
	// "无模板"输出（裸机入口 _kaula_entry 不生成），报错点远离根因。
	cfg.TemplatePath = resolveTemplatePath(cfg.TemplatePath)

	// 让 stdlib 加载默认优先使用 --pkglib 指定的目录
	if cfg.PkglibPath != "" {
		stdlib.SetDefaultPkglibPrefer(cfg.PkglibPath)
	}
	// 配置自愈默认开启；--skip-auto-pkg 显式关闭
	stdlib.SetAutoHealEnabled(!cfg.SkipAutoPkg)
	// ninja 风格: 默认安静; --verbose 显示库加载/构建详情
	verbose = cfg.Verbose
	verboseMode = verbose
	stdlib.SetVerboseEnabled(verbose)
	parser.SetVerboseEnabled(verbose)

	// 处理 --analyze-pkg 命令
	if cfg.AnalyzePkg != "" {
		handleAnalyzePkg(cfg.AnalyzePkg, cfg.PkglibPath)
		return
	}

	// 处理 --analyze-pkg-all 命令
	if cfg.AnalyzePkgAll {
		handleAnalyzePkgAll(cfg.PkglibPath)
		return
	}

	// 处理 --build-pkglib 命令（构建指定库或全部库后退出）
	if cfg.BuildPkglib != "" {
		handleBuildPkg(cfg.BuildPkglib, cfg.ForcePKG, cfg.PkglibPath)
		return
	}

	// 初始化资源限制（从配置读取）
	timeout.Init()
	timeout.SetLimits(uint64(cfg.MemoryLimitMB), uint64(cfg.TimeoutSec))

	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for !timeout.IsTimedOut() {
			<-ticker.C
			if err := timeout.CheckMemory("global"); err != nil {
				fmt.Fprintf(os.Stderr, "FATAL: %v\n", err)
				os.Exit(1)
			}
		}
	}()

	// 如果没有输入文件但有缓存管理命令，也允许执行
	if inputFile == "" && !cleanCache && !purgeCache && !showCacheStats {
		fmt.Printf("Error: No input file specified\n")
		os.Exit(1)
	}

	if inputFile != "" && (len(inputFile) < 4 || inputFile[len(inputFile)-3:] != ".kl") {
		fmt.Printf("Error: Input file must have .kl extension\n")
		os.Exit(1)
	}

	// 初始化缓存管理器
	cwd, _ := os.Getwd()
	cacheDir := filepath.Join(cwd, "cache")
	// C 工具链子进程临时目录的最后回退位置（与中间产物同盘同权限）
	kaulaCacheDir = cacheDir
	// F11：将影响代码生成结果的编译模式折入缓存键，
	// 防止 kaulac test 等命中普通编译缓存、复用不含测试 runner 的旧产物
	var cacheModeParts []string
	if testMode {
		cacheModeParts = append(cacheModeParts, "test")
	}
	if cfg.SOR {
		cacheModeParts = append(cacheModeParts, "sor")
	}
	if cfg.Debug {
		cacheModeParts = append(cacheModeParts, "debug")
	}
	if cfg.Freestanding {
		cacheModeParts = append(cacheModeParts, "freestanding")
	}
	cacheManager, err := cache.NewCacheManager(cacheDir, "0.1.0-alpha", strings.Join(cacheModeParts, ","))
	if err != nil {
		fmt.Printf("Warning: Failed to initialize cache manager: %v\n", err)
	}

	// 处理缓存管理命令
	if cleanCache && cacheManager != nil {
		if err := cacheManager.Clean(7*24*time.Hour, 1024*1024*1024); err != nil {
			fmt.Printf("Error cleaning cache: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("Cache cleaned successfully")
	}

	if purgeCache && cacheManager != nil {
		if err := cacheManager.Purge(); err != nil {
			fmt.Printf("Error purging cache: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("Cache purged successfully")
	}

	if showCacheStats && cacheManager != nil {
		totalEntries, totalSize, oldest, newest := cacheManager.GetStats()
		fmt.Println("=== Cache Statistics ===")
		fmt.Printf("Total entries: %d\n", totalEntries)
		fmt.Printf("Total size: %d bytes (%.2f MB)\n", totalSize, float64(totalSize)/1024/1024)
		if !oldest.IsZero() {
			fmt.Printf("Oldest entry: %v\n", oldest.Format("2006-01-02 15:04:05"))
		}
		if !newest.IsZero() {
			fmt.Printf("Newest entry: %v\n", newest.Format("2006-01-02 15:04:05"))
		}
		if totalEntries == 0 && !cleanCache && !purgeCache && inputFile == "" {
			os.Exit(0)
		}
	}

	// 单元测试模式未指定输入文件：走批量模式，逐个运行发现的测试文件。
	// （`kaulac unittest` 无参已在 main() 开头进入批量；这里兜住其他潜在入口。）
	if testMode && inputFile == "" {
		os.Exit(runUnittestBatch(".", nil))
	}

	// 如果没有输入文件，退出
	if inputFile == "" {
		os.Exit(0)
	}

	// 读取源文件
	data, err := os.ReadFile(inputFile)
	if err != nil {
		fmt.Printf("Error reading file: %v\n", err)
		os.Exit(1)
	}
	input := string(data)

	inputDir := filepath.Dir(inputFile)
	inputBase := filepath.Base(inputFile)
	inputName := inputBase[:len(inputBase)-3]

	// 解析优化级别（优先级：--opt > --sor > --release > 默认 O2）
	optLevel := cfg.ResolveOptLevel(cfg.OptLevel)

	// 前端快照快速路径（AST 增量缓存第 1 级）：
	// 在 Stage 1 之前用「源文件内容 + 全部 .kl 内容 + 上下文代次」判活，
	// 命中则跳过 parse / 语义 / SOR / codegen，直接复用上一次生成的 C 与
	// 派生状态。上下文判活由 kaulac 现有机制负责（编译器构建戳、关键运行时
	// 头内容摘要、目标/语义宏、链接输入指纹），AST 摘要只负责源码维度。
	frontendAbsPath, _ := filepath.Abs(inputFile)
	frontendKeyExtra := frontendContextKey(cwd, optLevel, cacheModeParts, cfg)
	frontendLinkFP := cache.ComputeLinkFingerprint(collectLinkFingerprintRoots(cwd, cfg))
	frontendContextFP := frontendLinkFP
	var frontendSnap *cache.FrontendSnapshot
	var program *ast.Program
	frontendAllowed := cacheManager != nil && !cfg.NoCache && !verbose && !cfg.SourceMap &&
		os.Getenv("KAULAC_DUMP") == "" && os.Getenv("KAULAC_NO_FRONTEND_CACHE") != "1"
	if frontendAllowed {
		// 第 1 级：源文本与自然上下文完全一致 → 直接跳过整个前端。
		frontendSnap = cacheManager.FrontendCheck(frontendAbsPath, data, frontendKeyExtra, frontendContextFP)
		if frontendSnap == nil {
			// 第 2/3 级：AST 等价命中，或按声明 diff + 依赖传播定位可复用 TU。
			var entryProg *ast.Program
			frontendSnap, entryProg, _ = astIncrementalProbe(cacheManager, frontendAbsPath,
				frontendKeyExtra, frontendContextFP, cfg)
			if frontendSnap != nil {
				program = entryProg
			}
		}
	}
	if os.Getenv("KAULAC_DEBUG_FRONTEND_CACHE") == "1" {
		fmt.Fprintf(os.Stderr, "[FrontendCache] context=%s hit=%v\n", frontendContextFP[:12], frontendSnap != nil)
	}

	if verbose {
		fmt.Println("=== Concurrent Compilation Pipeline ===")
		fmt.Printf("Starting at %v\n\n", totalStart.Format("15:04:05.000"))
	}

	errorCollector := errors.NewErrorCollector()
	errorCollector.SetWerror(cfg.Werror)
	errorCollector.SetSource(input)
	errorCollector.SetFile(inputBase) // 错误首行显示文件名（如 student_manager.kl）

	// 解析包依赖（kaula.json "dependencies"）: 缺失的从注册源拉取到 ~/.kaula/pkglib
	// 解析结果写入项目 kaula.lock（记录精确版本, 保证可复现构建）
	if len(cfg.Dependencies) > 0 {
		registry := cfg.Registry
		if registry == "" {
			registry = pkgmgr.DefaultRegistry
		}
		projectDir, _ := filepath.Abs(cfg.BasePath)
		patches := make(map[string]pkgmgr.PatchConfig)
		for name, p := range cfg.Patches {
			patches[name] = pkgmgr.PatchConfig{Path: p.Path}
		}
		results, lock, depErr := pkgmgr.ResolveDependencies(registry, cfg.Dependencies, patches, cfg.Offline, projectDir)
		if depErr != nil {
			fmt.Printf("Error: %v\n", depErr)
			os.Exit(1)
		}
		if saveErr := pkgmgr.SaveProjectLock(projectDir, lock); saveErr != nil {
			fmt.Printf("[pkg] warning: failed to write kaula.lock: %v\n", saveErr)
		}
		for _, r := range results {
			src := "lock"
			if r.FromPatch {
				src = "local"
			} else if !r.FromLock {
				src = "fetched"
			}
			fmt.Printf("[pkg] %s %s (%s)\n", r.Name, r.Version, src)
		}

		// 传递依赖闭包：遍历每个已解析包的 depends_on 声明，
		// 自动拉取间接依赖（如 kaulaweb → webview）
		if transitive, tErr := pkgmgr.ResolveTransitiveClosure(registry, results); tErr != nil {
			// 循环依赖是依赖图的正确性错误，必须默认终止构建，
			// 不能像普通拉取失败那样降级为警告。
			if pkgmgr.IsCircularDependencyError(tErr) {
				fmt.Printf("Error: %v\n", tErr)
				os.Exit(1)
			}
			fmt.Printf("[pkg] warning: transitive deps: %v\n", tErr)
		} else if len(transitive) > 0 {
			results = append(results, transitive...)
			// 也把传递依赖写入项目锁（保证可复现构建）
			for _, t := range transitive {
				lock.SetPackage(t.Name, t.Version, pkgmgr.LockSourceTransitive, registry)
				fmt.Printf("[pkg] %s %s (transitive)\n", t.Name, t.Version)
			}
			if saveErr := pkgmgr.SaveProjectLock(projectDir, lock); saveErr != nil {
				fmt.Printf("[pkg] warning: failed to update kaula.lock: %v\n", saveErr)
			}
		}
	}

	// 路径搜索只是若干 os.Stat，同步解析。必须在 Parse 之前完成并注入 Parser：
	// 否则 validateImports 只走自己的硬编码候选路径，与主流程 findStdlib 看到的
	// stdlib.json / -pkglib 不一致，自定义路径下的三方库会被误判为「模块不存在」。
	stdlibPath := findStdlib(cfg.StdlibPath)
	// 把解析结果写回 cfg：codegen.NewCodeGenerator 内部会自己再查一次
	// stdlib.json，而它的候选列表不含 exeDir（只有 cwd 相对路径），
	// 不回传就会查不到并打印一条误导性的「标准库函数签名将不可用」警告。
	cfg.StdlibPath = stdlibPath
	parser.SetDefaultImportPaths(stdlibPath, cfg.PkglibPath)

	// 并行启动：stdlib 配置加载（含 clang 分析，较慢，与前端解析并行）
	parallelStart := time.Now()
	var stdlibConfig *stdlib.StdlibConfig
	var parallelWg sync.WaitGroup
	parallelWg.Add(1)
	go func() {
		defer parallelWg.Done()
		var err error
		stdlibConfig, err = stdlib.LoadStdlibConfigWithPkglib(stdlibPath, cfg.PkglibPath)
		if err != nil && stdlibPath != "" {
			// 审计 §4.2.2：stdlib.json 加载失败不能静默吞掉。
			// 旧实现 stdlibConfig, _ = 吞掉 err，导致 std 调用检查全熄火、
			// 拼错的 std 函数名不被拦，却打出"编译成功"。
			fmt.Fprintf(os.Stderr, "[WARN] stdlib.json 加载失败（%s）：std 函数签名检查将不可用\n", err)
		}
	}()

	// 前端派生状态：命中快照时由快照恢复，未命中时由完整前端产生。
	var (
		output           string
		usedModules      []string
		localUsedModules []string
		importFileHashes map[string]string
		poolCapacity     int
		tuDir            string
		multiTUEnabled   bool
		cg               *codegen.CodeGenerator
		errorCount       int
		warningCount     int
		frontendWarnings []*errors.Error
		stage1ErrorCount int
		stage1Time       time.Duration
		stage2Time       time.Duration
		sorErrors        []sor.SORError
		stage1Errs       []*errors.Error
		stage2Errs       []*errors.Error
		stage3Start      = time.Now()
		codegenStart     = time.Now()
	)
	if frontendSnap == nil {
		// Stage 1: Lex + Parse（与 stdlib 加载并行）
		if verbose {
			fmt.Println(i18n.T(i18n.MsgStage1))
		}
		stage1Start := time.Now()

		lex := lexer.NewLexer(input)
		lex.SetErrorCollector(errorCollector)

		p := parser.NewParser(lex)
		p.SetErrorCollector(errorCollector)
		p.EnableLogging(verbose)
		if inputFile != "" {
			p.SetFile(inputFile)
		}
		if cfg.Freestanding || testMode {
			p.SetSkipMainCheck(true)
		}

		program = p.Parse()
		stage1Time = time.Since(stage1Start)
		if verbose {
			fmt.Printf(i18n.T(i18n.MsgStage1Completed)+"\n", stage1Time)
		}

		// 单元测试模式必须真的存在 #[test] 函数：否则 runner 不会生成，
		// 程序会退化成普通 main 并以 0 退出，把「没跑任何测试」伪装成「全部通过」。
		if testMode && !hasTestFunctions(program) {
			fmt.Fprintf(os.Stderr, "Error: %s 中没有 #[test] 函数\n", inputFile)
			fmt.Fprintln(os.Stderr, "提示: 用 fn name() { ... } 声明无参无返回值的测试函数并加上 #[test]")
			os.Exit(1)
		}

		// 保存词法分析和语法分析的错误数量
		stage1ErrorCount = len(errorCollector.Errors())

		// 等待 stdlib 配置加载完成
		parallelWg.Wait()
		parallelTime := time.Since(parallelStart)
		if verboseMode {
			fmt.Printf("[Parallel] stdlib config loaded in %v\n", parallelTime)
		}

		// Stage 2: Semantic Analysis (concurrent)
		if verbose {
			fmt.Println(i18n.T(i18n.MsgStage2))
		}
		stage2Start := time.Now()

		localReg := newLocalImportRegistry(program, inputDir)
		localPubFuncs := collectLocalPubFuncs(localReg)
		localAllFuncs := collectLocalAllFuncs(localReg)
		localPubVars := collectLocalPubVars(localReg)
		localPubTypes := collectLocalPubTypes(localReg)
		localImportReturns := collectLocalPubFuncReturns(localReg)

		// 让语义分析知道"哪些 if 链会被前端自动折叠成跳转表"，从而抑制已无意义的
		// "建议改用 match" 告警。只在前端优化确实会运行时注入：-O0 或
		// KAULA_OPT_DISABLE=1 下链不会被优化，告警也就仍然成立。
		if opt.Enabled(optLevel) {
			optOpts := opt.DefaultOptions()
			sema.IfChainWillBeOptimized = func(stmt *ast.IfStatement) bool {
				return opt.CanConvertIfChain(stmt, optOpts)
			}
		}

		localPrefixStmts, localPrefixFuncs := collectLocalPrefixDefs(localReg)

		// 导入文件解析错误在此注入共享收集器：collectLocal* 各自独立解析被导入
		// 文件，此前失败被静默丢弃，主文件只报 undefined_function。注入后
		// fail-fast gate 会把语法错误与语义错误一起呈现。
		flushLocalImportParseErrors(errorCollector)

		concurrentSemanticAnalysisWithConfig(program, stdlibPath, stdlibConfig, errorCollector, cfg.SOR, cfg.Freestanding, localPubFuncs, localAllFuncs, localPubVars, localPubTypes, localPrefixStmts, localPrefixFuncs, localImportReturns)
		stage2Time = time.Since(stage2Start)
		if verbose {
			fmt.Printf(i18n.T(i18n.MsgStage2Completed)+"\n", stage2Time)
		}

		// Stage 2.5: SOR Ownership Analysis (--sor)
		var sorResult map[string]interface{}
		var escapeResult map[string]interface{} // 默认流程的轻量逃逸分析（--sor 时包含在 sorResult 内）
		poolCapacity = 0                        // KMM V4 池容量（0=使用默认值）
		if cfg.SOR {
			fmt.Println(i18n.T(i18n.MsgStage25))
			sorStart := time.Now()
			// 运行完整分析流水线：安全检查 + 内存决策 + 逃逸 + 大小估算 + 活跃性 + 跨函数
			fullResult := sor.AnalyzeFullFromAST(program)
			sorErrors = fullResult.SORErrors
			// 序列化结果供 CodeGen 使用
			sorResult = sor.SerializeFullAnalysisResult(fullResult)
			// 提取静态分析估算的池容量
			poolCapacity = fullResult.PoolCapacity
			sorTime := time.Since(sorStart)
			if verbose {
				fmt.Printf(i18n.T(i18n.MsgStage25Completed)+"\n", sorTime)
			}
			if os.Getenv("KAULA_SOR_DUMP") != "" {
				fmt.Println(sor.FormatDecisionsSummary(fullResult.Decisions))
				fmt.Println(sor.FormatEscapeSummary(fullResult.Escape))
				fmt.Println(sor.FormatInterProcSummary(fullResult.InterProc))
				fmt.Println(sor.FormatExternEscapeWarnings(fullResult.Warnings))
			}
			if poolCapacity > 0 {
				fmt.Printf("         Pool Capacity: %d bytes (%.2f MB)\n", poolCapacity, float64(poolCapacity)/(1024.0*1024.0))
			}

			if len(sorErrors) > 0 {
				fmt.Printf("\n[SOR Ownership Errors] (%d errors)\n", len(sorErrors))
				for i, err := range sorErrors {
					fmt.Printf("  %d. [%s] line %d: %s\n", i+1, err.Kind.String(), err.SourceLine, err.Message)
					if err.Details != "" {
						fmt.Printf("      %s\n", err.Details)
					}
					// 把 SOR 错误并入主 errorCollector，让 fail-fast gate 触发。
					// 旧实现只 print 不进 collector（审计 §4.2.4），导致 SOR 报错但
					// codegen 照跑、C 照进缓存，违反"前端报错 codegen 不得跑"的原则。
					errorCollector.AddSemanticError(
						"SOR: "+err.Message,
						err.SourceLine, 0, "", "")
				}
			}

			// extern 逃逸源浅提升警告（非阻断）：extern 返回值移入 SOR 管理域时显式告知，
			// 避免静默产生悬垂指针
			if len(fullResult.Warnings) > 0 {
				fmt.Printf("\n[SOR Extern-Escape Warnings] (%d warnings)\n", len(fullResult.Warnings))
				for i, w := range fullResult.Warnings {
					fmt.Printf("  %d. [%s] line %d: %s\n", i+1, w.Kind.String(), w.SourceLine, w.Message)
					if w.Details != "" {
						fmt.Printf("      %s\n", w.Details)
					}
				}
			}
		} else {
			// 非 SOR 模式：基于 AST 扫描估算池容量
			poolCapacity = sor.EstimatePoolCapacityFromAST(program)
			if poolCapacity > 0 {
				if verbose {
					fmt.Printf("[Stage 2.5] Pool Capacity Estimate (AST-only): %d bytes (%.2f MB)\n",
						poolCapacity, float64(poolCapacity)/(1024.0*1024.0))
				}
			}
			// 非 SOR 模式同样执行轻量逃逸分析（SOR EscapeAnalyzer，Pass 2.5c）：
			// 逃逸信息是分配路径路由的前提（作用域内使用 → alloc_auto 快速路径，
			// 逃逸 → alloc_global survivor 段）。逃逸分析是单次全程序遍历、代价很低，
			// 不跑完整 SOR 流水线（所有权检查/内存决策/跨函数等仍仅在 --sor 下执行）。
			escapeStart := time.Now()
			escapeResult = sor.SerializeEscapeResult(sor.AnalyzeEscapeFromAST(program))
			if verbose {
				fmt.Printf("[Stage 2.5] Escape Analysis: %v\n", time.Since(escapeStart))
			}
		}

		// Frontend fail-fast gate: 前端（lex/parse/sema）一旦有错，立即打印诊断并
		// 退出，不再进入 codegen。
		//
		// 历史问题：旧流程不区分"前端有错"和"codegen 有错"，codegen 会在错误 AST
		// 上白跑一遍，再由下游跳过 clang。这既浪费，又让 codegen 兜底诊断与前端
		// 错误混在一份输出里，用户分不清根因。本 gate 把"前端错误"变成硬阻断，
		// 后续新增的 sema 检查因此天然就是 error 级别。
		if errorCollector.HasErrors() {
			gateStage1Errs, gateStage1Warns := splitErrorsWarnings(errorCollector.Errors()[:stage1ErrorCount])
			gateStage2Errs, gateStage2Warns := splitErrorsWarnings(errorCollector.Errors()[stage1ErrorCount:])
			gateWarns := append(append([]*errors.Error{}, gateStage1Warns...), gateStage2Warns...)
			gateErrCount := len(gateStage1Errs) + len(gateStage2Errs)

			fmt.Printf("\n%s%s%s\n", errors.ColorRed, i18n.T(i18n.MsgCompilationErrorsWarnings), errors.ColorReset)
			if len(gateStage1Errs) > 0 {
				fmt.Printf("\n%s%s%s\n", errors.ColorRed, i18n.T(i18n.MsgLexParseErrors, len(gateStage1Errs)), errors.ColorReset)
				for _, err := range gateStage1Errs {
					fmt.Print(errors.FormatErrorWithContext(err))
				}
			}
			if len(gateStage2Errs) > 0 {
				fmt.Printf("\n%s%s%s\n", errors.ColorRed, i18n.T(i18n.MsgSemanticAnalysisErrors, len(gateStage2Errs)), errors.ColorReset)
				for _, err := range gateStage2Errs {
					fmt.Print(errors.FormatErrorWithContext(err))
				}
			}
			if len(gateWarns) > 0 {
				fmt.Printf("\n%s%s%s\n", errors.ColorYellow, i18n.T(i18n.MsgWarningsHeader, len(gateWarns)), errors.ColorReset)
				for _, err := range gateWarns {
					fmt.Print(errors.FormatErrorWithContext(err))
				}
			}
			fmt.Printf("\n%s错误: 前端 %d 个错误，已中止代码生成%s\n", errors.ColorRed, gateErrCount, errors.ColorReset)
			os.Exit(1)
		}

		// Stage 3: Code Gen + C Compile (concurrent)
		if verbose {
			fmt.Println(i18n.T(i18n.MsgStage3))
		}
		cg = codegen.NewCodeGenerator(cfg)
		cg.TestMode = testMode
		if stdlibConfig != nil {
			cg.SetStdlibConfig(stdlibConfig)
		}
		if sorResult != nil {
			cg.SetSORResult(sorResult)
		}
		// 默认流程：注入轻量逃逸分析结果，供分配路径路由（TLAB 快路径 / survivor 慢路径）使用
		if escapeResult != nil {
			cg.SetEscapeAnalysis(escapeResult)
		}
		cg.SetSourceFile(inputFile)

		// 本地 import 预编译：收集 pub/export 函数名、被导入文件内容哈希，
		// 并按需产出 TU 拆分（每个 .kl 一份完整 C 源）。
		//
		// 顺序很关键：codegen 靠这些符号表决定跨文件调用的 C 名，所以预编译必须
		// 早于入口 TU 生成；而 TU 拆分本身又要用同一份泛型归属探测结果。因此这里
		// 一次跑完，再分发给后续两步。
		var localImportFuncs, localImportExportFuncs map[string]bool
		var localImportCode string
		var localHeaders []string
		var split *tuSplitResult
		wantMultiTU := hasLocalImports(program)
		/*
		 * 裸机（--freestanding）暂不支持多 TU 拆分：链接走
		 * linkFreestandingDirectly + ld.lld，输入组织与托管路径不同
		 * （见 concurrentCompile 里的门控）。
		 *
		 * 关键在于**必须在这里就退回去**，而不是只在下游选编译函数时挡住：
		 * 这里传 split=true 会让 localCompileState 走 TUArtifacts 路径，
		 * 从而不再产出可注入的 localImportCode；下游再退回单 TU，就成了
		 * "既不拆 TU、也不注入"——跨文件符号（stat_helper.report 等）凭空消失，
		 * 表现是 C 编译期 implicit declaration 或链接期 undefined symbol，
		 * 与"注入这一步被跳过了"隔了好几层（test/memA..memD、memMT_* 全中）。
		 *
		 * 退回后走 split=false，即引入多 TU 之前的单 TU + 注入路径。
		 */
		tuSplitSupported := cfg == nil || !cfg.Freestanding
		if wantMultiTU && tuSplitSupported {
			// 两遍：probe 只算泛型归属并收集接口段，第二遍才真正产出 C 源。
			// 接口段必须先在 probe 里齐备——每个 TU 生成时都要看到全部 TU 的
			// 接口（库之间可互相调用），而它只能在"全部文件都跑过一遍"之后完整。
			tuOwnerIndex = buildGenericOwnerIndex(program, inputDir, stdlibConfig, cfg, errorCollector)
			localImportFuncs, localImportExportFuncs, localHeaders, localUsedModules, importFileHashes, split =
				precompileLocalImportsWithHeader(program, inputDir, stdlibConfig, cfg, errorCollector, true, tuOwnerIndex.Lookup, tuOwnerIndex.HeaderBlock, false)
		} else if wantMultiTU {
			/*
			 * 裸机：不支持多 TU 拆分，走"单 TU + 注入"。
			 *
			 * 必须走 precompileLocalImports（它会拼出可注入的 C 代码），
			 * 而不是上面那条 split=false 的 WithHeader 分支：后者的返回值
			 * tuResult() 在 tuSplit==false 时是 nil，既拿不到 Source 也不产出
			 * 注入代码，等于本地 import 的定义被整个丢掉。
			 */
			localImportFuncs, localImportExportFuncs, localImportCode, localHeaders, localUsedModules, importFileHashes =
				precompileLocalImports(program, inputDir, stdlibConfig, cfg, errorCollector)
		} else {
			localImportFuncs, localImportExportFuncs, localImportCode, localHeaders, localUsedModules, importFileHashes =
				precompileLocalImports(program, inputDir, stdlibConfig, cfg, errorCollector)
		}

		if len(localImportFuncs) > 0 {
			cg.SetLocalImportFuncs(localImportFuncs)
		}
		if len(localImportExportFuncs) > 0 {
			cg.SetLocalImportExportFuncs(localImportExportFuncs)
		}
		if len(localPubTypes) > 0 {
			cg.SetLocalPubTypes(localPubTypes)
		}
		// 跨文件可见的前缀模板：缺失时 @Name(...) 会被静默展开为空（无错误、无代码）
		if len(localPrefixStmts) > 0 || len(localPrefixFuncs) > 0 {
			cg.SetLocalExternalPrefixes(localPrefixStmts, localPrefixFuncs)
		}
		cg.SetLocalImportReturnTypes(localImportReturns)

		// 前端 AST 优化：语义分析与 SOR/逃逸分析都已完成，此处改写 AST 是安全的。
		// pass 只产出 codegen 已支持的节点（如 SwitchStatement / __auto_type 标量声明），
		// 因此 codegen 无需感知优化。
		// 必须早于入口 TU 生成：优化改写的是 AST，两条路径（多 TU / 单 TU）都要看到它。
		if opt.Enabled(optLevel) {
			optOpts := opt.DefaultOptions()
			optOpts.LICMAllowArithmetic = cfg.Release
			optRes := opt.OptimizeProgram(program, optOpts)
			if os.Getenv("KAULAC_VERBOSE") != "" {
				if optRes.JumpTables > 0 {
					fmt.Printf("[opt] if 链转跳转表: %d 处\n", optRes.JumpTables)
				}
				if optRes.LICMHoisted > 0 {
					fmt.Printf("[opt] LICM 外提不变量: %d 处\n", optRes.LICMHoisted)
				}
			}
		}

		// 多 TU：把拆分结果组装成完整构建（入口 TU + 各定义 TU），落盘备编。
		multiTUEnabled = false
		var tuBuild *multiTUBuild
		/*
		 * 裸机（--freestanding）暂不支持多 TU 拆分：它的链接走
		 * linkFreestandingDirectly + ld.lld，输入组织与托管路径完全不同，
		 * 见 concurrentCompile 里的门控。
		 *
		 * 这里必须**在启用时就挡住**，不能只在下游挡：一旦 multiTUEnabled
		 * 为 true，下面"本地 import 函数定义注入"那一步就会被跳过，而定义
		 * TU 又不会被编进裸机链接 —— 结果是 stat_helper.report 这类跨文件
		 * 符号凭空消失，报错是链接期 undefined symbol，与"注入没做"这件事
		 * 隔着好几层，极难定位（test/memA..memD、memMT_* 全部命中）。
		 *
		 * 挡住之后退回单 TU + 注入，行为与引入多 TU 之前完全一致。
		 */
		if wantMultiTU && tuSplitSupported && split != nil && len(split.TUs) > 0 {
			tuBuild = assembleMultiTU(split, tuOwnerIndex, cfg, func(c *codegen.CodeGenerator) string {
				// c 是刻意新建的实例：cg 的 TU 状态字段在 Generate 时复位，
				// 复用会让单 TU 回退路径读到多 TU 残留。注入项这里逐项补齐 ——
				// 漏一项都是静默的语义漂移（escape/SOR 直接影响分配路径）。
				if stdlibConfig != nil {
					c.SetStdlibConfig(stdlibConfig)
				}
				if sorResult != nil {
					c.SetSORResult(sorResult)
				}
				if escapeResult != nil {
					c.SetEscapeAnalysis(escapeResult)
				}
				c.SetSourceFile(inputFile)
				c.SetLocalImportFuncs(localImportFuncs)
				c.SetLocalImportExportFuncs(localImportExportFuncs)
				c.SetLocalPubTypes(localPubTypes)
				c.SetLocalImportReturnTypes(localImportReturns)
				// 跨文件前缀模板：入口 TU 是新建的 codegen 实例，
				// 漏这一项的话 @trace(...) 会静默展开为空（无错误、无代码）
				c.SetLocalExternalPrefixes(localPrefixStmts, localPrefixFuncs)
				c.TestMode = testMode
				return c.Generate(program)
			}, strings.Join(localHeaders, "\n"))
			if tuBuild != nil {
				dir, err := materializeMultiTU(tuBuild)
				if err != nil {
					// 落盘失败不是语义错误：单 TU 路径仍能产出正确结果，如实告知即可
					fmt.Printf("[Multi-TU] 落盘失败，回退单 TU: %v\n", err)
					tuBuild = nil
				} else {
					tuDir = dir
					localUsedModules = tuBuild.DefModules
					multiTUEnabled = true
				}
			}
		}

		// 生成 C 源。多 TU 下"入口 TU"就是主 C：定义代码各自独立，不再注入。
		output = ""
		if multiTUEnabled {
			output = tuBuild.Sources[entryTUBasename+".c"]
		} else {
			output = cg.Generate(program)
		}
		usedModules = cg.GetUsedModules()

		// 将本地导入的函数定义注入到主输出中（在 main 函数之前）。
		// 本地文件依赖的 std 模块头文件（库内部 import std.xxx）随函数一起注入，
		// 保证声明先于函数体可见，且与主程序自身 include 去重（头文件均有守卫）。
		// 多 TU 下每个定义 TU 自带 include，不存在"注入"这一步。
		if !multiTUEnabled {
			if len(localHeaders) > 0 {
				localImportCode = strings.Join(localHeaders, "\n") + "\n" + localImportCode
			}
			if localImportCode != "" {
				output = injectLocalCode(output, localImportCode)
			}
		}
		if os.Getenv("KAULAC_DUMP") != "" {
			os.WriteFile(filepath.Join(os.TempDir(), "klc_final.c"), []byte(output), 0644)
		}

	} else {
		// 前端快照命中：直接恢复上次完整前端的派生状态，不跑 parse/语义/SOR/codegen。
		output = frontendSnap.Output
		usedModules = append([]string{}, frontendSnap.UsedModules...)
		localUsedModules = append([]string{}, frontendSnap.LocalUsedModules...)
		importFileHashes = frontendSnap.MainImportHashes
		poolCapacity = frontendSnap.PoolCapacity
		errorCount = 0
		warningCount = 0
		if frontendSnap.MultiTU {
			multiTUEnabled = true
			tuDir = cacheManager.MaterializeFrontendTUDir(frontendAbsPath, data, frontendSnap, frontendKeyExtra, frontendContextFP, frontendSnap.MainImportHashes)
		}
	}

	// 函数级增量缓存（Rust 式源码级缓存）：按 __KAULA_FUNC_BEGIN/END 标记
	// 把生成的 C 拆成「上下文 + 逐函数片段」，交由编译阶段独立编译 .o 并按
	// 内容哈希缓存——改一行只重编对应函数。拆分资格由代码生成器判定
	//（类/lambda/泛型实例化/static 全局等跨 TU 限制整体回退单 TU 路径）。
	var funcSplit *cache.FuncSplit
	if frontendSnap == nil {
		if !multiTUEnabled {
			if s, ok := cache.SplitFuncFragments(output); ok && s != nil {
				funcSplit = s
				funcSplit.Eligible = cg.ObjectSplitEligible() && !cfg.SourceMap
				// 片段 TU 需要 ctx 头（全局定义 → extern）；main 片段必须存在
				//（无用户 main 的模板壳路径不拆）。
				hasMain := false
				for _, f := range funcSplit.Frags {
					if f.Name == "main" {
						hasMain = true
						break
					}
				}
				if header, ok := cache.ExternHeader(funcSplit.Ctx, cg.GlobalDefsBlock(), cg.GlobalExternBlock()); ok && hasMain {
					funcSplit.CtxHeader = header
				} else {
					funcSplit.Eligible = false
				}
			}
		}
	} else {
		funcSplit = buildFuncSplitFromSnapshot(output, frontendSnap, cfg)
	}
	// 本地文件依赖的 std 模块实现也需要参与链接（如库内部使用 std.math/memory）
	if len(localUsedModules) > 0 {
		seen := make(map[string]bool, len(usedModules)+len(localUsedModules))
		for _, m := range usedModules {
			seen[m] = true
		}
		for _, m := range localUsedModules {
			if !seen[m] {
				seen[m] = true
				usedModules = append(usedModules, m)
			}
		}
	}

	codegenTime := time.Since(codegenStart)
	if verbose {
		fmt.Printf(i18n.T(i18n.MsgStage3aCompleted)+"\n", codegenTime)
	}

	// 检查所有阶段的诊断信息（错误与警告分开统计）
	// 命中前端快照时，上次编译无错误无警告，直接保持 0（快照只缓存干净结果）。
	if frontendSnap == nil {
		var stage1Warns, stage2Warns []*errors.Error
		stage1Errs, stage1Warns = splitErrorsWarnings(errorCollector.Errors()[:stage1ErrorCount])
		stage2Errs, stage2Warns = splitErrorsWarnings(errorCollector.Errors()[stage1ErrorCount:])
		frontendWarnings = append(stage1Warns, stage2Warns...)
		// codegen 诊断并入前端警告：递归 + 每层 KMM 作用域（嵌套深度受
		// KMM_V4_MAX_SCOPE_DEPTH 约束，超出即运行期 FATAL abort）
		for _, fn := range cg.RecursionScopeNotes() {
			frontendWarnings = append(frontendWarnings, &errors.Error{
				Type:    errors.ErrorWarning,
				Code:    "recursion_scope_depth",
				File:    inputFile,
				Message: fmt.Sprintf("函数 '%s' 递归且每层使用 KMM 作用域：嵌套深度上限 %d 层，超出即运行期 FATAL abort", fn, kmmMaxScopeDepth),
				Suggestion: "改用循环/尾调用改写；或给该函数加 #[no_kmm]（放弃作用域托管，" +
					"改用显式释放）；或用 -DKMM_V4_MAX_SCOPE_DEPTH=N 放宽",
			})
		}
		errorCount = len(stage1Errs) + len(stage2Errs) + len(cg.Errors()) + len(sorErrors)
		warningCount = len(frontendWarnings)
	}

	// 增量编译：检查缓存
	var cacheFile string
	var cacheHit bool

	if cacheManager != nil && !cfg.NoCache {
		// 编译参数混入缓存键：optLevel 与 KMM 池容量都会改变产物，
		// 不加进键会导致 -O0/-O3 或不同池容量复用同一产物（静默吞掉参数）。
		// 同时混入编译器自身构建标识：codegen 改动后旧的 .c 缓存必须失效，
		// 否则重装 kaulac（版本号不变）会静默复用旧代码生成结果。
		// freestanding/交叉编译的目标（triple/boot/arch/cflags）也必须入键：
		// 同一份 .kl 编 x86_64 与 riscv64 走的是不同的头文件集合与模板。
		cacheManager.SetKeyExtra(fmt.Sprintf("%s|%d|%s|%t|%s|%s|%s|%s",
			optLevel, poolCapacity, compilerBuildStamp(),
			cfg.Freestanding, cfg.TargetTriple, cfg.Boot, cfg.BootArch,
			strings.Join(append(append([]string{}, cfg.CFlags...), cfg.CDefines...), ",")))
		cacheKey := cacheManager.GetCacheKey(inputFile)
		cacheFile = filepath.Join(cacheDir, cacheKey+".c")

		// 链接输入指纹：标准库/运行时/第三方库任一源码变更，缓存即失效。
		// 覆盖 importFileHashes 的盲区（pkglib 依赖、std 库、runtime 源）。
		linkFpRoots := collectLinkFingerprintRoots(cwd, cfg)
		linkFp := cache.ComputeLinkFingerprint(linkFpRoots)

		// 检查缓存是否命中（校验含被 import 文件的内容哈希与链接输入指纹）
		var cacheResult cache.CacheResult
		if frontendSnap != nil {
			// 前端等价命中：以生成的 C 内容判等，注释/空行变化不再触发 clang 重编译。
			cacheResult = cacheManager.CheckWithCOutput(inputFile, data, output, importFileHashes, linkFp)
		} else {
			cacheResult = cacheManager.Check(inputFile, data, importFileHashes, linkFp)
		}
		if cacheResult.Hit {
			cacheHit = true
			// 缓存命中: 跳过编译, 不显示任何消息
		} else {
			// 缓存未命中, 需要编译
			if verbose {
				fmt.Printf("[Cache] 编译中: %s\n", inputBase)
			}
			// 存储新生成的代码
			if err := cacheManager.Store(inputFile, data, output, usedModules, importFileHashes, linkFp); err != nil {
				fmt.Printf("[Cache] Warning: Failed to store cache: %v\n", err)
			}
			cacheHit = false
			cacheFile = cacheResult.CCodePath
		}
	} else {
		// 无缓存模式，直接使用原来的路径
		cacheFile = filepath.Join(cacheDir, inputName+".c")
		cacheHit = false

		// 保存 C 代码到缓存文件
		if err := os.WriteFile(cacheFile, []byte(output), 0644); err != nil {
			fmt.Printf("Warning: Failed to save C code: %v\n", err)
		}
	}

	// 前端快照写入：仅在完整前端产出且无错误/警告时落盘。
	// 命中路径不产生诊断，因此永远不会掩盖错误或警告。
	if frontendSnap == nil && errorCount == 0 && warningCount == 0 && cg != nil {
		storeFrontendSnapshot(cacheManager, frontendAbsPath, data,
			frontendKeyExtra, frontendContextFP, importFileHashes,
			importFileHashes, program, output, usedModules, localUsedModules,
			poolCapacity, multiTUEnabled, tuDir, entryTUBasename, cg, cfg)
	}

	// 生成 source map
	if cfg.SourceMap && cg != nil {
		sm := cg.GetSourceMap()
		if sm != nil {
			sm.Target = cacheFile
			mapPath := filepath.Join(cacheDir, inputName+".map.json")
			mapJSON, err := sm.ToJSON()
			if err == nil {
				if err := os.WriteFile(mapPath, []byte(mapJSON), 0644); err != nil {
					fmt.Printf("Warning: Failed to write source map: %v\n", err)
				} else {
					fmt.Printf("[SourceMap] Generated: %s\n", mapPath)
				}
			}
		}
	}

	// Concurrent C compilation
	// 前端已有错误时跳过 clang 编译（C 代码可能不完整, 错误总结在 Generated Code 后统一输出）
	var compileResult *compileResult_t
	if errorCount > 0 {
		compileResult = &compileResult_t{
			Error: fmt.Errorf(i18n.T(i18n.MsgFrontendErrorsSkipped), errorCount),
		}
	} else {
		compileResult = concurrentCompile(cacheFile, output, inputDir, inputName, cwd, usedModules, cacheHit, stdlibConfig, optLevel, poolCapacity, cfg, tuDir, funcSplit)
	}
	stage3Time := time.Since(stage3Start)
	if verbose {
		fmt.Printf(i18n.T(i18n.MsgStage3Completed)+"\n", stage3Time)
	}

	totalTime := time.Since(totalStart)

	if verbose {
		fmt.Println("\n" + i18n.T(i18n.MsgGeneratedCode))
		fmt.Print(strings.TrimRight(output, "\n"))
		fmt.Println()
	}

	// 输出所有阶段的诊断信息（错误与警告分开统计）— 放在 Generated Code 之后、Compilation Results 之前
	if frontendSnap == nil && (errorCount > 0 || warningCount > 0) {
		fmt.Printf("\n%s%s%s\n", errors.ColorRed, i18n.T(i18n.MsgCompilationErrorsWarnings), errors.ColorReset)

		// 输出词法分析和语法分析错误（阶段 1 的错误）
		if len(stage1Errs) > 0 {
			fmt.Printf("\n%s%s%s\n", errors.ColorRed, i18n.T(i18n.MsgLexParseErrors, len(stage1Errs)), errors.ColorReset)
			for _, err := range stage1Errs {
				fmt.Print(errors.FormatErrorWithContext(err))
			}
		}

		// 输出语义分析错误（阶段 2 新增的错误）
		if len(stage2Errs) > 0 {
			fmt.Printf("\n%s%s%s\n", errors.ColorRed, i18n.T(i18n.MsgSemanticAnalysisErrors, len(stage2Errs)), errors.ColorReset)
			for _, err := range stage2Errs {
				fmt.Print(errors.FormatErrorWithContext(err))
			}
		}

		// 输出代码生成错误
		if cg.HasErrors() {
			fmt.Printf("\n%s%s%s\n", errors.ColorRed, i18n.T(i18n.MsgCodegenErrors, len(cg.Errors())), errors.ColorReset)
			for i, err := range cg.Errors() {
				fmt.Printf("  %d. %s\n", i+1, err)
			}
		}

		// 输出 promote 跳过诊断（拷贝大小不可静态确定 → 保持借用语义而非截断拷贝）
		if notes := cg.PromoteSkipNotes(); len(notes) > 0 {
			fmt.Printf("\n[SOR promote skipped] (%d)\n", len(notes))
			seenNote := make(map[string]bool, len(notes))
			for _, note := range notes {
				if seenNote[note] {
					continue
				}
				seenNote[note] = true
				fmt.Printf("  - %s\n", note)
			}
		}

		// 输出 SOR 错误
		if len(sorErrors) > 0 {
			fmt.Printf("\n%s%s%s\n", errors.ColorRed, i18n.T(i18n.MsgSorOwnershipErrors, len(sorErrors)), errors.ColorReset)
			for i, err := range sorErrors {
				fmt.Printf("  %d. [%s] line %d: %s\n", i+1, err.Kind.String(), err.SourceLine, err.Message)
				if err.Details != "" {
					fmt.Printf("      %s\n", err.Details)
				}
			}
		}

		// 输出警告（黄色高亮）
		if warningCount > 0 {
			fmt.Printf("\n%s%s%s\n", errors.ColorYellow, i18n.T(i18n.MsgWarningsHeader, warningCount), errors.ColorReset)
			for _, err := range frontendWarnings {
				fmt.Print(errors.FormatErrorWithContext(err))
			}
		}
	}

	// 标题颜色: 成功绿 / 有警告黄 / 失败红
	titleColor := errors.ColorGreen
	if compileResult.Error != nil {
		titleColor = errors.ColorRed
	} else if warningCount > 0 {
		titleColor = errors.ColorYellow
	}
	// ninja 风格: 成功时单行紧凑输出; 失败/警告/verbose 时显示完整汇总
	if verbose || compileResult.Error != nil || warningCount > 0 {
		fmt.Printf("\n%s%s%s\n", titleColor, i18n.T(i18n.MsgCompilationResults), errors.ColorReset)
	}
	if compileResult.Error != nil {
		printSummary(false, warningCount, errorCount)
		fmt.Printf("%s: %v\n", i18n.T(i18n.MsgError), compileResult.Error)
		os.Exit(1)
	}
	printSummary(true, warningCount, errorCount)
	if !verbose {
		// ninja 风格成功输出: 一行内显示产物与耗时
		fmt.Printf("  %s: %s (%v)\n", i18n.T(i18n.MsgOutput), compileResult.OutputFile, totalTime.Round(time.Millisecond))
	} else {
		fmt.Printf("%s: %s\n", i18n.T(i18n.MsgOutput), compileResult.OutputFile)
	}

	if verbose {
		fmt.Printf("\n%s\n", i18n.T(i18n.MsgTimingBreakdown))
		fmt.Printf("Stage 1 (Lex + Parse):         %v\n", stage1Time)
		fmt.Printf("Stage 2 (Semantic):            %v\n", stage2Time)
		fmt.Printf("Stage 3 (Codegen+Compile):    %v\n", stage3Time)
		fmt.Printf("---------------------------------\n")
		fmt.Printf(i18n.T(i18n.MsgTotalTime)+"\n", totalTime)
	}

	// 测试模式：编译成功后自动运行测试
	if testMode && compileResult.Error == nil {
		fmt.Printf("\n%s===== Running Tests =====%s\n", errors.ColorGreen, errors.ColorReset)
		// 仅在产物是裸文件名时补 "./" 让 shell 能找到它。
		// 用 filepath.IsAbs 而非前缀判断：Windows 绝对路径形如 "C:\..."，
		// 不以 "/" 开头，旧的 HasPrefix 检查会给它拼出非法的 "./C:\..."。
		testBin := compileResult.OutputFile
		if !filepath.IsAbs(testBin) && !strings.HasPrefix(testBin, "./") {
			testBin = "./" + testBin
		}
		cmd := exec.Command(testBin)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				os.Exit(exitErr.ExitCode())
			}
			fmt.Printf("Test execution failed: %v\n", err)
			os.Exit(1)
		}
	}
}

func runTestsCLI(args []string, workspaceMode bool) int {
	opts, paths, err := testrunner.Parse(args, os.Stdout)
	if err == flag.ErrHelp {
		return 0
	}
	if err == nil && workspaceMode {
		if len(paths) > 0 {
			err = fmt.Errorf("workspace test does not accept a path")
		} else {
			var cwd string
			cwd, err = os.Getwd()
			if err == nil {
				var ws *workspace.Workspace
				ws, err = workspace.LoadWorkspace(cwd)
				if err == nil {
					err = ws.TestAll(opts)
				}
			}
		}
	} else if err == nil {
		_, err = testrunner.Run(paths, opts)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	return 0
}

// printSummary 输出编译汇总行
func printSummary(success bool, warnCount, errCount int) {
	statusText := i18n.T(i18n.MsgSuccess)
	statusColor := errors.ColorGreen
	if !success {
		statusText = i18n.T(i18n.MsgFailed)
		statusColor = errors.ColorRed
	}
	warnColor := errors.ColorGreen
	if warnCount > 0 {
		warnColor = errors.ColorYellow
	}
	errColor := errors.ColorGreen
	if errCount > 0 {
		errColor = errors.ColorRed
	}
	fmt.Printf("%s: %s%s%s, %s%s%s, %s%s%s\n",
		i18n.T(i18n.MsgStatus),
		statusColor, statusText, errors.ColorReset,
		warnColor, i18n.T(i18n.MsgWarningsCount, warnCount), errors.ColorReset,
		errColor, i18n.T(i18n.MsgErrorsCount, errCount), errors.ColorReset)
}

type compileResult_t struct {
	OutputFile string
	Error      error
}

// isBootMode 判断是否启用编译器内建的裸机引导构建
// 需要: freestanding + boot != none
func isBootMode(cfg *config.Config) bool {
	return cfg != nil && cfg.Freestanding && cfg.Boot != "" && cfg.Boot != "none"
}

// resolveBootArch 推断引导架构（优先级: BootArch > TargetTriple > x86_64）
func resolveBootArch(cfg *config.Config) string {
	if cfg.BootArch != "" {
		return cfg.BootArch
	}
	t := strings.ToLower(cfg.TargetTriple)
	switch {
	case strings.HasPrefix(t, "x86_64"), strings.Contains(t, "amd64"):
		return "x86_64"
	case strings.HasPrefix(t, "i386"), strings.HasPrefix(t, "i686"):
		return "i386"
	case strings.HasPrefix(t, "aarch64"), strings.Contains(t, "arm64"):
		return "aarch64"
	case strings.HasPrefix(t, "riscv64"):
		return "riscv64"
	default:
		return "x86_64"
	}
}

// linkerEmulation 返回对应架构的 lld 仿真模式
func linkerEmulation(arch string) string {
	switch arch {
	case "i386":
		return "elf_i386"
	case "aarch64":
		return "aarch64elf"
	case "riscv64":
		return "elf64lriscv"
	default:
		return "elf_x86_64"
	}
}

// archCodeModel 返回各架构的 clang 代码模型参数
// x86_64/aarch64: large（内核可置于任意地址）
// riscv64: medany（0x80000000 起始，±2GB PC 相对寻址即可达）
// i386: 无代码模型（32 位固定寻址）
func archCodeModel(arch string) []string {
	switch arch {
	case "i386":
		return nil
	case "riscv64":
		return []string{"-mcmodel=medany"}
	default:
		return []string{"-mcmodel=large"}
	}
}

// archDefaultCFlags 返回裸机目标缺失时必须补上的架构参数（仅当用户没显式给）。
//
// riscv64：clang 的 riscv64 默认是 rv64imac + 软浮点 ABI，f64 运算会被 lower 成
// __adddf3/__ledf2/__fixdfsi 等 libcall；裸机没有 compiler-rt，链接期必炸。
// 固定 rv64gc + lp64d（硬件 F/D，QEMU virt 与绝大多数开发板都支持）后零 libcall。
// 用户自己传了 -march/-mabi 就完全不干预（要软浮点内核自己加回去）。
func archDefaultCFlags(arch string, userFlags []string) []string {
	has := func(prefix string) bool {
		for _, f := range userFlags {
			if strings.HasPrefix(f, prefix) {
				return true
			}
		}
		return false
	}
	switch arch {
	case "riscv64":
		var out []string
		if !has("-march=") {
			out = append(out, "-march=rv64gc")
		}
		if !has("-mabi=") {
			out = append(out, "-mabi=lp64d")
		}
		return out
	}
	return nil
}

// resolveBootSource 定位引导汇编源文件
// 优先级: --boot-file > 内置模板 <templates>/boot/<arch>-<boot>.S
func resolveBootSource(cfg *config.Config) (string, error) {
	if cfg.BootFile != "" {
		if _, err := os.Stat(cfg.BootFile); err == nil {
			return cfg.BootFile, nil
		}
		return "", fmt.Errorf("boot file not found: %s", cfg.BootFile)
	}
	if cfg.Boot == "custom" {
		return "", fmt.Errorf("boot=custom requires --boot-file")
	}
	arch := resolveBootArch(cfg)
	candidates := []string{
		filepath.Join(cfg.TemplatePath, "boot", fmt.Sprintf("%s-%s.S", arch, cfg.Boot)),
		filepath.Join(cfg.TemplatePath, "boot", arch+".S"),
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("no built-in boot stub for boot=%s arch=%s (looked in %s). Use --boot-file to provide a custom stub",
		cfg.Boot, arch, filepath.Join(cfg.TemplatePath, "boot"))
}

// resolveBootLinkScript 定位链接脚本
// 优先级: --link-script > 内置模板 <templates>/linker/<arch>.ld
func resolveBootLinkScript(cfg *config.Config) (string, error) {
	if cfg.LinkScript != "" {
		if _, err := os.Stat(cfg.LinkScript); err == nil {
			return cfg.LinkScript, nil
		}
		return "", fmt.Errorf("link script not found: %s", cfg.LinkScript)
	}
	arch := resolveBootArch(cfg)
	p := filepath.Join(cfg.TemplatePath, "linker", arch+".ld")
	if _, err := os.Stat(p); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("no built-in linker script for arch %s (looked in %s). Use --link-script to provide one",
		arch, filepath.Join(cfg.TemplatePath, "linker"))
}

// pkglibCandidateRoots 返回所有可能承载第三方库的目录（存在才列出）。
// 与 stdlib.LoadStdlibConfigWithPkglib 的搜索路径保持一致：
// --pkglib 指定目录、可执行文件旁 pkglib/、工作区及上级 pkglib/、~/.kaula/pkglib。
func pkglibCandidateRoots(workDir string, cfg *config.Config) []string {
	var roots []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" {
			return
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = p
		}
		if seen[abs] {
			return
		}
		seen[abs] = true
		if st, err := os.Stat(abs); err == nil && st.IsDir() {
			roots = append(roots, abs)
		}
	}
	if cfg != nil {
		add(cfg.PkglibPath)
	}
	if exePath, err := os.Executable(); err == nil {
		add(filepath.Join(filepath.Dir(filepath.Clean(exePath)), "pkglib"))
	}
	add(filepath.Join(workDir, "pkglib"))
	add(filepath.Join(workDir, "..", "pkglib"))
	if home, herr := os.UserHomeDir(); herr == nil {
		add(filepath.Join(home, ".kaula", "pkglib"))
	}
	return roots
}

// collectLinkFingerprintRoots 返回链接输入指纹覆盖的根集合：
// std 源目录、kaula src、freestanding、runtime 源文件、pkglib 库目录。
// 任一文件变更都会使依赖它们的缓存条目失效。
func collectLinkFingerprintRoots(workDir string, cfg *config.Config) []string {
	var roots []string
	seen := map[string]bool{}
	addDir := func(p string) {
		if p == "" {
			return
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = p
		}
		if seen[abs] {
			return
		}
		seen[abs] = true
		if st, err := os.Stat(abs); err == nil && st.IsDir() {
			roots = append(roots, abs)
		}
	}
	addFile := func(p string) {
		if p == "" {
			return
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = p
		}
		if seen[abs] {
			return
		}
		seen[abs] = true
		if st, err := os.Stat(abs); err == nil && st.Mode().IsRegular() {
			roots = append(roots, abs)
		}
	}

	// std / src / freestanding 源目录（workDir 及其上级，与 compileCCode 搜索路径一致）
	for _, d := range []string{
		filepath.Join(workDir, "std"),
		filepath.Join(workDir, "..", "std"),
		filepath.Join(workDir, "src"),
		filepath.Join(workDir, "..", "src"),
		filepath.Join(workDir, "freestanding"),
		filepath.Join(workDir, "..", "freestanding"),
	} {
		addDir(d)
	}

	// runtime 头/源文件（kaula.h、kaula_runtime.h、kmm 分配器、spend_call、allocator），
	// 均位于 src/；findBootKaulaSrcPath 返回 kaula根/src。
	// 这些头被所有生成 TU 无条件包含，任一变更都会改变生成产物语义，
	// 必须纳入链接指纹，否则缓存会复用旧对象（如致命路径补 fflush 不生效）。
	if src := findBootKaulaSrcPath(workDir); src != "" {
		kaulaRoot := filepath.Dir(src)
		for _, f := range []string{
			"kaula.h",
			"kaula_runtime.h",
			"kmm_scoped_allocator_v4.h",
			"kmm_scoped_allocator_v4.c",
			"spend_call.c",
			"allocator.c",
		} {
			addFile(filepath.Join(src, f))
		}
		// installed 模式下编译器实际读的是 build/include/kaula/ 下的头拷贝
		addDir(filepath.Join(kaulaRoot, "build", "include", "kaula"))
	}

	// pkglib 第三方库目录
	for _, p := range pkglibCandidateRoots(workDir, cfg) {
		addDir(p)
	}

	return roots
}

// linkInputMtimeRoots 返回 exe 快路径校验的链接输入根：
// std 模块对象缓存目录（std .o + runtime .o）与 pkglib 库目录（.a）。
func linkInputMtimeRoots(workDir string, cfg *config.Config) []string {
	roots := []string{filepath.Join(workDir, "cache", "std-objects")}
	roots = append(roots, pkglibCandidateRoots(workDir, cfg)...)
	return roots
}

// findBootKaulaSrcPath 查找 kaula 源目录（src/kaula.h 所在目录），
// 用于定位 freestanding runtime（kaula_freestanding_runtime.c）
func findBootKaulaSrcPath(workDir string) string {
	candidates := []string{}
	if envHome := os.Getenv("KAULA_HOME"); envHome != "" {
		candidates = append(candidates, filepath.Join(envHome, "src"))
	}
	if exePath, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(filepath.Clean(exePath))
		candidates = append(candidates,
			filepath.Join(exeDir, "..", "src"),
			filepath.Join(exeDir, "..", "..", "src"),
			filepath.Join(exeDir, "src"),
		)
	}
	candidates = append(candidates,
		filepath.Join(workDir, "src"),
		filepath.Join(workDir, "..", "src"),
	)
	for _, p := range candidates {
		if _, err := os.Stat(filepath.Join(p, "kaula.h")); err == nil {
			return p
		}
	}
	return ""
}

// findBootKaulaStdPath 查找 stdlib 头目录（std/io/io.h 所在目录），
// 用于 boot 模式下解析 std.memory 等模块头（如 memory/memory.h）
func findBootKaulaStdPath(workDir string) string {
	candidates := []string{}
	if envHome := os.Getenv("KAULA_HOME"); envHome != "" {
		candidates = append(candidates, filepath.Join(envHome, "std"))
	}
	if exePath, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(filepath.Clean(exePath))
		candidates = append(candidates,
			filepath.Join(exeDir, "..", "std"),
			filepath.Join(exeDir, "..", "..", "std"),
			filepath.Join(exeDir, "std"),
		)
	}
	candidates = append(candidates,
		filepath.Join(workDir, "std"),
		filepath.Join(workDir, "..", "std"),
		filepath.Join(workDir, "..", "..", "std"),
	)
	for _, p := range candidates {
		if _, err := os.Stat(filepath.Join(p, "io", "io.h")); err == nil {
			return p
		}
	}
	return ""
}

// findBootKaulaFreePath 查找 freestanding 库目录（freestanding/freestanding.h 所在目录），
// 用于解析 freestanding.memory 等模块头（如 memory/memory.h）与
// kaula_freestanding_runtime.c 的 unity include（memory/memory.c）
func findBootKaulaFreePath(workDir string) string {
	candidates := []string{}
	if envHome := os.Getenv("KAULA_HOME"); envHome != "" {
		candidates = append(candidates, filepath.Join(envHome, "freestanding"))
	}
	if exePath, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(filepath.Clean(exePath))
		candidates = append(candidates,
			filepath.Join(exeDir, "..", "freestanding"),
			filepath.Join(exeDir, "..", "..", "freestanding"),
			filepath.Join(exeDir, "freestanding"),
		)
	}
	candidates = append(candidates,
		filepath.Join(workDir, "freestanding"),
		filepath.Join(workDir, "..", "freestanding"),
		filepath.Join(workDir, "..", "..", "freestanding"),
	)
	for _, p := range candidates {
		if _, err := os.Stat(filepath.Join(p, "freestanding.h")); err == nil {
			return p
		}
	}
	return ""
}

// effectiveTargetTriple 返回本次构建实际使用的目标三元组。
// 托管模式留空 = 用 clang 宿主默认；裸机模式未显式指定时按 boot 架构推导
// <arch>-none-elf（这也是非 boot 裸机链路能直接产出裸机 ELF 的前提）。
func effectiveTargetTriple(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	if cfg.TargetTriple != "" {
		return cfg.TargetTriple
	}
	if cfg.Freestanding {
		return resolveBootArch(cfg) + "-none-elf"
	}
	return ""
}

// cacheTargetKey 目标指纹：决定 .o 二进制内容的全部输入
// （目标三元组 / 托管或裸机 / 优化级别 / 池容量 / 用户 cflags+cdefines）。
// 指纹进缓存目录名，保证不同目标之间零复用。
func cacheTargetKey(cfg *config.Config, optLevel string, poolCapacity int) string {
	mode := "host"
	target := ""
	var extra []string
	if cfg != nil {
		if cfg.Freestanding {
			mode = "fs"
		}
		target = effectiveTargetTriple(cfg)
		extra = append(extra, cfg.CFlags...)
		extra = append(extra, cfg.CDefines...)
	}
	if target == "" {
		target = "host"
	}
	key := fmt.Sprintf("%s|%s|%s|%d|%s", mode, target, optLevel, poolCapacity, strings.Join(extra, ","))
	sum := sha256.Sum256([]byte(key))
	// 前缀保留可读性（ls 一眼能看出是哪个目标的缓存），后缀保证唯一
	return sanitizeCacheKey(mode+"-"+target+"-"+optLevel) + "-" + hex.EncodeToString(sum[:6])
}

// ==================== 预编译产物的宏语义契约与缓存指纹 ====================
//
// 背景（本文件若干处引用的"两套口径"问题）：
//
//	kaula.h → kmm_scoped_allocator_v4.h 里的 KMM_THREAD_SAFETY_LEVEL 会决定
//	extern 类型、struct 布局与 static inline 副本。它有两个来源：
//	  1) 命令行 -D（优先）；
//	  2) 头文件里由 __OPTIMIZE__ 推出的 KMM_V4_OPT_LEVEL 再推导。
//	- -O0 下 __OPTIMIZE__ 不定义 → 推导出 0；
//	- -O1/-O2/-O3 定义 → 推导出 1。
//	编译器给生成 TU 的命令行是无条件的 -DKMM_THREAD_SAFETY_LEVEL=1，
//	但 -D 只作用于它所属的那个 TU —— 独立的 std .o / runtime .o 会各自重新
//	推导。于是 -O0 构建里同时存在 level 1（生成 TU）与 level 0（std .o）。
//
//	这是"宏口径必须跨 TU 一致"的硬约束：宏本身就该定义在构建系统这一层，
//	由构建系统统一派发，不能留给每个 TU 各自从 -O 猜。
//
// hostSemanticDefines 是构建系统派发给**所有**托管 TU 的那一组宏；源上
// 只有这一处，PCH / std 模块 / runtime 模块 / 生成 TU 都引用它。
var hostSemanticDefines = []string{"-DKMM_THREAD_SAFETY_LEVEL=1"}

// tuSemanticCFlags 是"改变代码语义而非仅影响优化"的编译选项，
// 必须同时出现在 **PCH 生成** 与 **生成 TU 编译** 两侧。
//
// 这不是风格问题：clang 把 -fwrapv 的状态写进 PCH，两侧不一致就直接报
// signed integer overflow handling differs in PCH file vs. current file。
// 而一旦为了"让报错消失"把 -include-pch 关掉，PCH 就等于永久废弃。
// 之前这两侧各写一行字面量，合并/重构时漏掉一侧是迟早的事
// （本次 rebase 就真的漏了一次，表现是 114 个用例全红）。
// 现在两侧都引用这一个切片，从结构上消除漂移。
var tuSemanticCFlags = []string{"-fwrapv", "-fno-strict-aliasing"}

// cfgCFlags 取用户自定义 C 编译参数（cfg 可能为 nil，如库调用路径）。
func cfgCFlags(cfg *config.Config) []string {
	if cfg == nil {
		return nil
	}
	return cfg.CFlags
}

// semanticFingerprint 返回"能改变预处理器输出"的那部分构建语义。
//
// 只取语义项、忽略路径/时间/临时文件等与产物无关的噪声：否则 fingerprints
// 会随 workDir 变动而失效，每次构建都全量重编。
func semanticFingerprint(cc, optLevel, srcPath string, defines []string, cflags []string, sanitizeFlags []string) string {
	var parts []string
	parts = append(parts, "cc="+cc, "opt="+optLevel, "src="+srcContentDigest(srcPath))
	for _, d := range defines {
		parts = append(parts, "D:"+d)
	}
	for _, f := range cflags {
		parts = append(parts, "F:"+f)
	}
	for _, f := range sanitizeFlags {
		parts = append(parts, "S:"+f)
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:12])
}

// srcContentDigest 取源文件内容摘要（含头文件由 mtime 判据兜底）。
//
// 用内容而非 mtime：checkout/rsync/容器镜像会把 mtime 重置为同一时刻，
// 仅靠 mtime 的缓存会在"内容变了但时间没变"时静默复用旧产物。
// 读失败退化为空串（调用方仍有 mtime 判据与真正的编译错误兜底）。
func srcContentDigest(srcPath string) string {
	f, err := os.Open(srcPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// objectStampPath 是 .o 旁边的一份 sidecar，记录"这个 .o 是用哪组语义编出来的"。
//
// 为什么不能只比 mtime：给 std 模块补了 -D 之后，.c 没动、.o 比 .c 新，
// 旧判据会把上一轮（旧宏集）的 .o 直接复用 —— 构建看着"没变化"，
// 二进制却还是两套口径。指纹不匹配即视为过期。
func objectStampPath(objPath string) string { return objPath + ".stamp" }

// runtimeStampInputs 运行时组件缓存版本标识的字段。
// 任一字段与磁盘上的 RUNTIME-STAMP.json 不一致 → 全部 runtime .o 强制重建。
type runtimeStampInputs struct {
	KaulacVersion string `json:"kaulac_version"`
	BuildStamp    string `json:"build_stamp"`
	CCompiler     string `json:"c_compiler"`
	OptLevel      string `json:"opt_level"`
	Target        string `json:"target"`
	UpdatedAt     string `json:"updated_at"`
}

func currentRuntimeStampInputs(cc, optLevel string, cfg *config.Config) runtimeStampInputs {
	target := ""
	if cfg != nil {
		target = effectiveTargetTriple(cfg)
	}
	return runtimeStampInputs{
		KaulacVersion: version.GetVersion(),
		BuildStamp:    compilerBuildStamp(),
		CCompiler:     cc,
		OptLevel:      optLevel,
		Target:        target,
		UpdatedAt:     time.Now().UTC().Format(time.RFC3339),
	}
}

// runtimeStampMatches 判活：RUNTIME-STAMP.json 存在且身份字段全部一致。
// 文件缺失/损坏/身份不一致（典型：编译器升级）一律返回 false → 全量重建。
func runtimeStampMatches(stampPath, cc, optLevel string, cfg *config.Config) bool {
	data, err := os.ReadFile(stampPath)
	if err != nil {
		return false
	}
	var disk runtimeStampInputs
	if json.Unmarshal(data, &disk) != nil {
		return false
	}
	cur := currentRuntimeStampInputs(cc, optLevel, cfg)
	return disk.KaulacVersion == cur.KaulacVersion &&
		disk.BuildStamp == cur.BuildStamp &&
		disk.CCompiler == cur.CCompiler &&
		disk.OptLevel == cur.OptLevel &&
		disk.Target == cur.Target
}

// writeRuntimeStamp 原子写入运行时组件缓存的版本标识。
func writeRuntimeStamp(stampPath, cc, optLevel string, cfg *config.Config) {
	cur := currentRuntimeStampInputs(cc, optLevel, cfg)
	data, err := json.MarshalIndent(cur, "", "  ")
	if err != nil {
		return
	}
	_ = writeAtomicFile(stampPath, append(data, '\n'))
}

// writeAtomicFile 原子写小文件（tmp + rename）。
func writeAtomicFile(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func objectStampMatches(objPath, stamp string) bool {
	b, err := os.ReadFile(objectStampPath(objPath))
	if err != nil {
		return false
	}
	return string(b) == stamp
}

func writeObjectStamp(objPath, stamp string) {
	// 失败不影响正确性：只是下次会重编一次。
	_ = os.WriteFile(objectStampPath(objPath), []byte(stamp), 0644)
}

// readExistingObjectNames 一次性列出目录下已存在的 .o 基名集合，供函数级对象
// 存在性批量检查，替代对每个 frag 逐个 os.Stat（目录缺失时返回空集合，语义同 Stat 失败）。
func readExistingObjectNames(dir string) map[string]bool {
	names := map[string]bool{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return names
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".o") {
			names[e.Name()] = true
		}
	}
	return names
}

// bootArchArgs 返回裸机分支对模块 .o 追加的"目标相关"参数
// （-target / -mcmodel / 架构默认特性）。
//
// 这些参数直接决定产物的机器类型与 ABI，是**编译语义**而非可选项，
// 因此必须同时出现在命令行与指纹里。两处共用本函数是刻意的：
// 一旦哪天再加一个 -march，忘了同步进指纹就会重新引入静默复用旧产物的 bug。
func bootArchArgs(cfg *config.Config) []string {
	if cfg == nil || !cfg.Freestanding {
		return nil
	}
	arch := resolveBootArch(cfg)
	out := []string{"-target", effectiveTargetTriple(cfg)}
	out = append(out, archCodeModel(arch)...)
	out = append(out, archDefaultCFlags(arch, cfg.CFlags)...)
	return out
}

// kaulacRuntimeStamp 运行时组件缓存（std .o / runtime .o / PCH）的
// 编译器版本标识：kaulac 版本号 + 二进制构建戳。
// 混入每个组件的语义指纹——编译器升级（版本号或二进制任一变化）后，
// 全部运行时组件缓存失效重建，杜绝"编译器升级了、链接的还是旧运行时"。
func kaulacRuntimeStamp() string {
	return version.GetVersion() + "-" + compilerBuildStamp()
}

// moduleObjectStamp 计算 std / freestanding 模块 .o 的语义指纹。
func moduleObjectStamp(cc string, prefix []string, optLevel, srcPath string, defines, cflags []string, freestanding bool, archArgs ...string) string {
	flags := append([]string{}, prefix...)
	if freestanding {
		// 这些不是"用户可选项"，而是本分支写死的编译语义，必须计入指纹。
		// -nostdlibinc：隔离 glibc 头链（clang 资源 stdint.h 在裸机目标下
		// include_next 到 /usr/include，ubuntu-24.04/llvm-18 必炸）。
		flags = append(flags, "-ffreestanding", "-nostdlib", "-nostdlibinc", "-fno-pic")
	}
	flags = append(flags, archArgs...)
	defines = append(append([]string{}, defines...), "kaulac="+kaulacRuntimeStamp())
	return semanticFingerprint(cc, optLevel, srcPath, defines, cflags, flags)
}

// runtimeObjectStamp 计算 src/ 下 runtime .o（KMM / spend_call / allocator /
// concurrency 内核）的语义指纹。
func runtimeObjectStamp(cc string, prefix []string, optLevel, srcPath string, defines, cflags []string, freestanding bool, archArgs ...string) string {
	flags := append([]string{}, prefix...)
	if freestanding {
		flags = append(flags, "-ffreestanding", "-nostdlib", "-nostdlibinc", "-fno-pic")
	}
	flags = append(flags, archArgs...)
	defines = append(append([]string{}, defines...), "kaulac="+kaulacRuntimeStamp())
	return semanticFingerprint(cc, optLevel, srcPath, defines, cflags, flags)
}

// atomicObjectPath 为并行构建生成一个独占的目标文件路径。
//
// 缓存目录（cache/std-objects/<目标指纹>/）是跨进程共享的：并行构建（CI 的
// 多任务、测试 runner 的多线程、make -j）时，两个进程同时写同一个 .o 会让
// 对方链到一个写了一半的文件 —— 表现是随机的 undefined symbol / 坏 ELF，
// 单独重跑又好了，极难定位。写临时文件再 rename 可保证读者只看到完整产物。
func atomicObjectPath(obj string) string {
	return fmt.Sprintf("%s.tmp-%d-%d", obj, os.Getpid(), atomic.AddUint64(&objCounter, 1))
}

var objCounter uint64

// compileToObjectAtomic 编译到 objPath（先写临时文件再原子替换）
func compileToObjectAtomic(cmd *exec.Cmd, objPath string) (string, error) {
	tmp := atomicObjectPath(objPath)
	// 把 -o <objPath> 换成 -o <tmp>
	replaced := false
	for i := 0; i+1 < len(cmd.Args); i++ {
		if cmd.Args[i] == "-o" {
			cmd.Args[i+1] = tmp
			replaced = true
			break
		}
	}
	if !replaced {
		return "", fmt.Errorf("internal: compile command has no -o argument")
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		os.Remove(tmp)
		return string(out), err
	}
	if err := renameWithRetry(tmp, objPath); err != nil {
		os.Remove(tmp)
		return string(out), err
	}
	return string(out), nil
}

// renameWithRetry 原子替换 .o。Windows 上目标文件可能正被另一个并行构建的
// 链接步骤打开，MoveFileEx 会返回 ERROR_SHARING_VIOLATION/ACCESS_DENIED；
// 退避重试几次即可（链接是毫秒级的）。
func renameWithRetry(from, to string) error {
	var err error
	for i := 0; i < 10; i++ {
		if err = os.Rename(from, to); err == nil {
			return nil
		}
		time.Sleep(time.Duration(20*(i+1)) * time.Millisecond)
	}
	return err
}

// sanitizeCacheKey 把 arch/triple 变成安全的目录名（去掉路径分隔符与冒号）
func sanitizeCacheKey(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// compileBootKernel 裸机引导构建流水线：
//  1. clang -c 生成 C 代码 -> kernel.o
//  2. clang -c 编译 boot stub -> boot.o
//  3. clang -c 编译 freestanding runtime（如存在）-> runtime.o
//  4. ld.lld -T <linker script> boot.o kernel.o runtime.o -> 可引导 ELF/bin
func compileBootKernel(cacheFile, outputFile, workDir string, optLevel string, cfg *config.Config) error {
	clangPath, err := exec.LookPath("clang")
	if err != nil {
		return fmt.Errorf("clang not found in PATH")
	}
	ldPath, err := exec.LookPath("ld.lld")
	if err != nil {
		return fmt.Errorf("ld.lld not found in PATH (required for bare-metal boot linking)")
	}

	bootSrc, err := resolveBootSource(cfg)
	if err != nil {
		return err
	}
	linkScript, err := resolveBootLinkScript(cfg)
	if err != nil {
		return err
	}

	arch := resolveBootArch(cfg)
	triple := cfg.TargetTriple
	if triple == "" {
		triple = arch + "-none-elf"
	}
	fmt.Printf("[Boot] arch=%s triple=%s boot=%s\n", arch, triple, cfg.Boot)
	fmt.Printf("[Boot] boot stub: %s\n", bootSrc)
	fmt.Printf("[Boot] linker script: %s\n", linkScript)

	workCache := filepath.Dir(cacheFile)
	os.MkdirAll(workCache, 0755)
	base := strings.TrimSuffix(filepath.Base(cacheFile), filepath.Ext(cacheFile))
	// kernelObj 也必须按架构+引导方式分目录：cacheFile 只按 (源码, optLevel, 池容量,
	// 编译器构建标识) 命名，不含目标三元组，同一份 .c 编 x86_64 与 riscv64
	// 会得到同名 .o，链接期报 "xxx.o is incompatible with elf_x86_64"。
	// 引导方式也要进键：x86_64 的 pvh 与 multiboot 共用同一 arch+triple，但 boot stub
	// 不同（.note.Xen vs .multiboot 头）。共用 boot.o 时并行构建会互相覆盖，
	// 产物里可能带着另一种引导方式的头 —— QEMU 报 "Error loading uncompressed
	// kernel without PVH ELF Note"，或多字节引导头缺失直接不启动。
	archCache := filepath.Join(workCache, "boot-"+sanitizeCacheKey(arch+"-"+triple+"-"+cfg.Boot))
	os.MkdirAll(archCache, 0755)
	kernelObj := filepath.Join(archCache, base+".o")
	// boot.o / runtime.o / kmm.o 是与目标架构强相关（不同 arch 的 ELF 机器类型不同），
	// 必须按 arch+triple 分目录：多架构并行构建时共用固定文件名会互相覆盖，
	// 链接期报 "xxx.o is incompatible with elf_i386"。
	bootObj := filepath.Join(archCache, "boot.o")
	runtimeObj := filepath.Join(archCache, "kaula_freestanding_runtime.o")

	// 公共编译参数
	baseArgs := append([]string{"-target", triple, "-c", optLevel}, archDefaultCFlags(arch, cfg.CFlags)...)

	kaulaSrcPath := findBootKaulaSrcPath(workDir)
	kaulaStdPath := findBootKaulaStdPath(workDir)
	kaulaFreePath := findBootKaulaFreePath(workDir)
	// 代码生成中的 freestanding 模块头保留完整前缀（freestanding/xxx/xxx.h），
	// 需要把 freestanding/ 的父目录也加入搜索路径，否则 #include "freestanding/base/types.h"
	// 无法被解析（-I freestanding 只能解析 base/types.h）
	kaulaFreeParentPath := ""
	if kaulaFreePath != "" {
		if parent := filepath.Dir(kaulaFreePath); parent != kaulaFreePath {
			kaulaFreeParentPath = parent
		}
	}

	// 1. 编译 C 代码
	kernelArgs := append(append([]string{}, baseArgs...),
		"-ffreestanding", "-nostdlib", "-nostdlibinc", "-fno-pic",
		"-DKAULA_FREESTANDING", "-DKMM_V4_STATIC_POOL",
	)
	kernelArgs = append(kernelArgs, archCodeModel(arch)...)
	if kaulaSrcPath != "" {
		kernelArgs = append(kernelArgs, "-I", kaulaSrcPath)
	}
	if kaulaStdPath != "" {
		kernelArgs = append(kernelArgs, "-I", kaulaStdPath)
	}
	if kaulaFreeParentPath != "" {
		kernelArgs = append(kernelArgs, "-I", kaulaFreeParentPath)
	}
	if kaulaFreePath != "" {
		kernelArgs = append(kernelArgs, "-I", kaulaFreePath)
	}
	// 添加用户自定义的 C 编译器参数
	for _, flag := range cfg.CFlags {
		kernelArgs = append(kernelArgs, flag)
	}
	for _, define := range cfg.CDefines {
		kernelArgs = append(kernelArgs, "-D"+define)
	}
	kernelArgs = append(kernelArgs, cacheFile, "-o", kernelObj)
	fmt.Printf("[Boot] Compiling kernel C -> %s\n", kernelObj)
	clangCmd := compilerCommand(clangPath, kernelArgs...)
	if out, err := clangCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("kernel C compilation failed: %v\n%s", err, string(out))
	}

	// 2. 编译 boot stub
	// 注意：用户自定义 C 参数必须一并传给 boot stub。此前只有 kernel/runtime/alloc
	// 三个 TU 带了 cfg.CFlags，stub 被漏掉：riscv64 上 kernel 用 -mabi=lp64d 而
	// stub 仍是软浮点，链接期报 "cannot link object files with different floating-point ABI"。
	bootArgs := append(append([]string{}, baseArgs...), bootSrc, "-o", bootObj)
	for _, flag := range cfg.CFlags {
		bootArgs = append(bootArgs, flag)
	}
	for _, define := range cfg.CDefines {
		bootArgs = append(bootArgs, "-D"+define)
	}
	fmt.Printf("[Boot] Compiling boot stub -> %s\n", bootObj)
	bootCmd := compilerCommand(clangPath, bootArgs...)
	if out, err := bootCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("boot stub compilation failed: %v\n%s", err, string(out))
	}

	linkObjs := []string{bootObj, kernelObj}

	// 3. 编译 freestanding runtime（unity 包含 freestanding 库：memset/memcpy 等，
	// 供 LLVM builtin lower 引用）
	// 注意：runtime 通过 #include "memory/memory.c" 等 unity-include freestanding 库，
	// 必须让 -I freestanding 优先于 -I std 解析，否则会错误地包含 std/memory/memory.c
	// （后者依赖 libc <string.h>，在 -nostdlib 下找不到）。
	// runtime 只复用 freestanding 库，不需要 std 头，故不传 -I std。
	if kaulaSrcPath != "" {
		runtimeSrc := filepath.Join(kaulaSrcPath, "kaula_freestanding_runtime.c")
		if _, err := os.Stat(runtimeSrc); err == nil {
			runtimeArgs := append(append([]string{}, baseArgs...),
				"-ffreestanding", "-nostdlib", "-nostdlibinc", "-fno-pic",
				// -DKMM_V4_STATIC_POOL 必须与 KMM 分配器 TU（步骤 3.5）一致：
				// runtime 现在也 include kmm_scoped_allocator_v4.h（为 std.memory
				// 转发 kmm_v4_alloc 等符号），KMM 配置不一致时头里的内联路径会
				// 编出动态池专用符号（kmm_v4_survivor_paged_free / g_kmm_garbage），
				// 而静态池的 KMM .o 里根本没有它们 → 链接期 undefined symbol。
				"-DKAULA_FREESTANDING", "-DKMM_V4_STATIC_POOL", "-I", kaulaSrcPath,
			)
			if kaulaFreePath != "" {
				runtimeArgs = append(runtimeArgs, "-I", kaulaFreePath)
			}
			runtimeArgs = append(runtimeArgs, archCodeModel(arch)...)
			// 添加用户自定义的 C 编译器参数
			for _, flag := range cfg.CFlags {
				runtimeArgs = append(runtimeArgs, flag)
			}
			for _, define := range cfg.CDefines {
				runtimeArgs = append(runtimeArgs, "-D"+define)
			}
			runtimeArgs = append(runtimeArgs, runtimeSrc, "-o", runtimeObj)
			fmt.Printf("[Boot] Compiling freestanding runtime -> %s\n", runtimeObj)
			rtCmd := compilerCommand(clangPath, runtimeArgs...)
			if out, err := rtCmd.CombinedOutput(); err != nil {
				fmt.Printf("[Boot] Warning: runtime compilation failed: %v\n%s\n", err, string(out))
			} else if _, err := os.Stat(runtimeObj); err == nil {
				linkObjs = append(linkObjs, runtimeObj)
			}
		}
	}

	// 3.5 编译 KMM V4 分配器（静态池模式，提供堆分配/作用域回收）
	allocObj := filepath.Join(archCache, "kmm_scoped_allocator_v4.o")
	if kaulaSrcPath != "" {
		allocSrc := filepath.Join(kaulaSrcPath, "kmm_scoped_allocator_v4.c")
		if _, err := os.Stat(allocSrc); err == nil {
			allocArgs := append(append([]string{}, baseArgs...),
				"-ffreestanding", "-nostdlib", "-nostdlibinc", "-fno-pic",
				"-DKAULA_FREESTANDING", "-DKMM_V4_STATIC_POOL", "-I", kaulaSrcPath,
			)
			if kaulaFreePath != "" {
				allocArgs = append(allocArgs, "-I", kaulaFreePath)
			}
			allocArgs = append(allocArgs, archCodeModel(arch)...)
			// 添加用户自定义的 C 编译器参数
			for _, flag := range cfg.CFlags {
				allocArgs = append(allocArgs, flag)
			}
			for _, define := range cfg.CDefines {
				allocArgs = append(allocArgs, "-D"+define)
			}
			allocArgs = append(allocArgs, allocSrc, "-o", allocObj)
			fmt.Printf("[Boot] Compiling KMM allocator -> %s\n", allocObj)
			allocCmd := compilerCommand(clangPath, allocArgs...)
			if out, err := allocCmd.CombinedOutput(); err != nil {
				fmt.Printf("[Boot] Warning: allocator compilation failed: %v\n%s\n", err, string(out))
			} else if _, err := os.Stat(allocObj); err == nil {
				linkObjs = append(linkObjs, allocObj)
			}
		}
	}

	// 4. 链接
	ldArgs := []string{"-m", linkerEmulation(arch), "-T", linkScript}
	ldArgs = append(ldArgs, linkObjs...)
	ldArgs = append(ldArgs, "-o", outputFile)
	if cfg.OutputFormat == "bin" {
		ldArgs = append(ldArgs, "--oformat=binary")
	}
	fmt.Printf("[Boot] Linking -> %s\n", outputFile)
	ldCmd := compilerCommand(ldPath, ldArgs...)
	if out, err := ldCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("linking failed: %v\n%s", err, string(out))
	}
	return nil
}

// compileUserProgram 用户态程序构建流水线：
//  1. clang -c 生成 C 代码 -> prog.o（与 boot 内核同参，含 KMM 静态池）
//  2. ld.lld -T user.ld 链接（入口 user_start，加载地址 0x40000000）
//     输出可在内核 ELF 加载器下运行的用户程序 ELF
func compileUserProgram(cacheFile, outputFile, workDir string, optLevel string, cfg *config.Config) error {
	clangPath, err := exec.LookPath("clang")
	if err != nil {
		return fmt.Errorf("clang not found in PATH")
	}
	ldPath, err := exec.LookPath("ld.lld")
	if err != nil {
		return fmt.Errorf("ld.lld not found in PATH (required for user program linking)")
	}

	arch := resolveBootArch(cfg)
	triple := cfg.TargetTriple
	if triple == "" {
		triple = arch + "-none-elf"
	}
	fmt.Printf("[User] arch=%s triple=%s\n", arch, triple)

	workCache := filepath.Dir(cacheFile)
	os.MkdirAll(workCache, 0755)
	base := strings.TrimSuffix(filepath.Base(cacheFile), filepath.Ext(cacheFile))
	// 同 compileBootKernel：与架构强相关的中间产物按 arch+triple 分目录
	archCache := filepath.Join(workCache, "boot-"+sanitizeCacheKey(arch+"-"+triple+"-"+cfg.Boot))
	os.MkdirAll(archCache, 0755)
	progObj := filepath.Join(archCache, base+".o")
	runtimeObj := filepath.Join(archCache, "kaula_freestanding_runtime.o")
	allocObj := filepath.Join(archCache, "kmm_scoped_allocator_v4.o")

	baseArgs := append([]string{"-target", triple, "-c", optLevel}, archDefaultCFlags(arch, cfg.CFlags)...)

	kaulaSrcPath := findBootKaulaSrcPath(workDir)
	kaulaStdPath := findBootKaulaStdPath(workDir)
	kaulaFreePath := findBootKaulaFreePath(workDir)
	// 见 compileBootKernel 中同样注释：freestanding/ 父目录需加入搜索路径
	kaulaFreeParentPath := ""
	if kaulaFreePath != "" {
		if parent := filepath.Dir(kaulaFreePath); parent != kaulaFreePath {
			kaulaFreeParentPath = parent
		}
	}

	progArgs := append(append([]string{}, baseArgs...),
		"-ffreestanding", "-nostdlib", "-nostdlibinc", "-fno-pic",
		"-DKAULA_FREESTANDING", "-DKMM_V4_STATIC_POOL",
	)
	progArgs = append(progArgs, archCodeModel(arch)...)
	if kaulaSrcPath != "" {
		progArgs = append(progArgs, "-I", kaulaSrcPath)
	}
	if kaulaStdPath != "" {
		progArgs = append(progArgs, "-I", kaulaStdPath)
	}
	if kaulaFreeParentPath != "" {
		progArgs = append(progArgs, "-I", kaulaFreeParentPath)
	}
	if kaulaFreePath != "" {
		progArgs = append(progArgs, "-I", kaulaFreePath)
	}
	// 添加用户自定义的 C 编译器参数
	for _, flag := range cfg.CFlags {
		progArgs = append(progArgs, flag)
	}
	for _, define := range cfg.CDefines {
		progArgs = append(progArgs, "-D"+define)
	}
	progArgs = append(progArgs, cacheFile, "-o", progObj)
	fmt.Printf("[User] Compiling program C -> %s\n", progObj)
	progCmd := compilerCommand(clangPath, progArgs...)
	if out, err := progCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("program C compilation failed: %v\n%s", err, string(out))
	}

	linkObjs := []string{progObj}

	if kaulaSrcPath != "" {
		runtimeSrc := filepath.Join(kaulaSrcPath, "kaula_freestanding_runtime.c")
		if _, err := os.Stat(runtimeSrc); err == nil {
			runtimeArgs := append(append([]string{}, baseArgs...),
				"-ffreestanding", "-nostdlib", "-nostdlibinc", "-fno-pic",
				// -DKMM_V4_STATIC_POOL 必须与 KMM 分配器 TU（步骤 3.5）一致：
				// runtime 现在也 include kmm_scoped_allocator_v4.h（为 std.memory
				// 转发 kmm_v4_alloc 等符号），KMM 配置不一致时头里的内联路径会
				// 编出动态池专用符号（kmm_v4_survivor_paged_free / g_kmm_garbage），
				// 而静态池的 KMM .o 里根本没有它们 → 链接期 undefined symbol。
				"-DKAULA_FREESTANDING", "-DKMM_V4_STATIC_POOL", "-I", kaulaSrcPath,
			)
			if kaulaFreePath != "" {
				runtimeArgs = append(runtimeArgs, "-I", kaulaFreePath)
			}
			runtimeArgs = append(runtimeArgs, archCodeModel(arch)...)
			// 添加用户自定义的 C 编译器参数
			for _, flag := range cfg.CFlags {
				runtimeArgs = append(runtimeArgs, flag)
			}
			for _, define := range cfg.CDefines {
				runtimeArgs = append(runtimeArgs, "-D"+define)
			}
			runtimeArgs = append(runtimeArgs, runtimeSrc, "-o", runtimeObj)
			rtCmd := compilerCommand(clangPath, runtimeArgs...)
			if out, err := rtCmd.CombinedOutput(); err != nil {
				fmt.Printf("[User] Warning: runtime compilation failed: %v\n%s\n", err, string(out))
			} else if _, err := os.Stat(runtimeObj); err == nil {
				linkObjs = append(linkObjs, runtimeObj)
			}
		}

		allocSrc := filepath.Join(kaulaSrcPath, "kmm_scoped_allocator_v4.c")
		if _, err := os.Stat(allocSrc); err == nil {
			allocArgs := append(append([]string{}, baseArgs...),
				"-ffreestanding", "-nostdlib", "-nostdlibinc", "-fno-pic",
				"-DKAULA_FREESTANDING", "-DKMM_V4_STATIC_POOL", "-I", kaulaSrcPath,
			)
			if kaulaFreePath != "" {
				allocArgs = append(allocArgs, "-I", kaulaFreePath)
			}
			allocArgs = append(allocArgs, archCodeModel(arch)...)
			// 添加用户自定义的 C 编译器参数
			for _, flag := range cfg.CFlags {
				allocArgs = append(allocArgs, flag)
			}
			for _, define := range cfg.CDefines {
				allocArgs = append(allocArgs, "-D"+define)
			}
			allocArgs = append(allocArgs, allocSrc, "-o", allocObj)
			allocCmd := compilerCommand(clangPath, allocArgs...)
			if out, err := allocCmd.CombinedOutput(); err != nil {
				fmt.Printf("[User] Warning: allocator compilation failed: %v\n%s\n", err, string(out))
			} else if _, err := os.Stat(allocObj); err == nil {
				linkObjs = append(linkObjs, allocObj)
			}
		}
	}

	userLinkScript := filepath.Join(cfg.TemplatePath, "linker", "user.ld")
	if _, err := os.Stat(userLinkScript); err != nil {
		userLinkScript = filepath.Join(workDir, "user.ld")
	}
	ldArgs := []string{"-m", linkerEmulation(arch), "-T", userLinkScript}
	ldArgs = append(ldArgs, linkObjs...)
	ldArgs = append(ldArgs, "-o", outputFile)
	fmt.Printf("[User] Linking -> %s\n", outputFile)
	ldCmd := compilerCommand(ldPath, ldArgs...)
	if out, err := ldCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("user program linking failed: %v\n%s", err, string(out))
	}
	return nil
}

// concurrentCompile 并发保存缓存并编译 C 代码
func concurrentCompile(cacheFile, cCode, inputDir, inputName, workDir string, usedModules []string, cacheHit bool, stdlibConfig *stdlib.StdlibConfig, optLevel string, poolCapacity int, cfg *config.Config, tuDir string, funcSplit *cache.FuncSplit) *compileResult_t {
	result := &compileResult_t{}
	startTime := time.Now()

	// WASM 目标：强制 freestanding（见 config.go），用 clang --target=wasm32
	// 直接从 C 编到 .wasm，不依赖 emcc/libc/OS。链接 kaula 自带的 freestanding
	// runtime（memset/memcpy/KMM 静态池），导出 _kaula_entry 与 kaula_main，
	// 由 wasmtime/wasm3 等运行时直接 invoke。
	if cfg.WASM {
		outDir := inputDir
		if cfg.OutputDir != "" {
			outDir = cfg.OutputDir
			os.MkdirAll(outDir, 0755)
		}
		outWasm := filepath.Join(outDir, inputName+".wasm")

		// 选择 C 编译器：优先 --cc，否则 PATH 里的 clang
		ccPath := cfg.CCompiler
		if ccPath == "" {
			p, err := exec.LookPath("clang")
			if err != nil {
				result.Error = fmt.Errorf("clang not found in PATH（WASM 目标需要带 wasm32 后端的 clang；可用 --cc 指定）")
				return result
			}
			ccPath = p
		}

		kaulaSrcPath := findBootKaulaSrcPath(workDir)
		kaulaFreePath := findBootKaulaFreePath(workDir)

		wasmArgs := []string{
			"--target=wasm32",
			"-ffreestanding", "-nostdlib", "-nostdlibinc", "-fno-pic",
			"-DKAULA_FREESTANDING", "-DKMM_V4_STATIC_POOL",
			"-O2",
			// wasm 链接：不依赖 _start，导出入口供 runtime invoke
			"-Wl,--no-entry",
			"-Wl,--export=_kaula_entry",
			"-Wl,--export=kaula_main",
			// KMM 静态池 16MB（见 kmm_scoped_allocator_v4.h KMM_V4_POOL_SIZE），
			// 加上代码/栈/BSS，wasm 线性内存至少留 32MB
			"-Wl,--initial-memory=33554432",
			"-Wl,--max-memory=33554432",
			"-Wl,--gc-sections",
		}
		if kaulaSrcPath != "" {
			wasmArgs = append(wasmArgs, "-I", kaulaSrcPath)
			// 生成代码 #include "freestanding/memory/memory.h" 需要 -I 到 kaula 根
			wasmArgs = append(wasmArgs, "-I", filepath.Dir(kaulaSrcPath))
		}
		if kaulaFreePath != "" {
			wasmArgs = append(wasmArgs, "-I", kaulaFreePath)
		}
		// 用户自定义 flags/defines
		for _, f := range cfg.CFlags {
			wasmArgs = append(wasmArgs, f)
		}
		for _, d := range cfg.CDefines {
			wasmArgs = append(wasmArgs, "-D"+d)
		}

		// 输入：生成的 C + KMM 分配器 + freestanding runtime（unity build）
		wasmArgs = append(wasmArgs, cacheFile)
		if kaulaSrcPath != "" {
			if p := filepath.Join(kaulaSrcPath, "kmm_scoped_allocator_v4.c"); fileExists(p) {
				wasmArgs = append(wasmArgs, p)
			}
			if p := filepath.Join(kaulaSrcPath, "kaula_freestanding_runtime.c"); fileExists(p) {
				wasmArgs = append(wasmArgs, p)
			}
		}
		wasmArgs = append(wasmArgs, "-o", outWasm)

		fmt.Printf("[WASM] %s %s\n", ccPath, strings.Join(wasmArgs, " "))
		cmd := exec.Command(ccPath, wasmArgs...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			result.Error = fmt.Errorf("wasm 编译失败: %w", err)
			return result
		}
		result.OutputFile = outWasm
		fmt.Printf("[WASM] 产物: %s\n", outWasm)
		return result
	}

	// 缓存文件由调用方写入（cacheManager.Store 或无缓存模式的 os.WriteFile），
	// 这里不再重复写；cacheHit=false 时 cacheFile 一定是已就绪的完整内容，
	// clang（boot 模式）读取它不存在"写一半"竞态。

	// 输出目录：指定了 -output-dir 则输出到该目录（不存在则创建），
	// 否则保持原行为（落输入目录）
	outDir := inputDir
	if cfg.OutputDir != "" {
		outDir = cfg.OutputDir
		if err := os.MkdirAll(outDir, 0755); err != nil {
			result.Error = fmt.Errorf("failed to create output directory %s: %w", outDir, err)
			return result
		}
	}

	outputExe := filepath.Join(outDir, inputName+".exe")
	if runtime.GOOS != "windows" {
		outputExe = filepath.Join(outDir, inputName)
	}
	if isBootMode(cfg) {
		// 裸机引导模式：输出可引导 ELF（或 raw bin）
		ext := ".elf"
		if cfg.OutputFormat == "bin" {
			ext = ".bin"
		}
		outputExe = filepath.Join(outDir, inputName+ext)
	} else if cfg != nil && cfg.Freestanding {
		// 裸机（无 boot）：产物同样是裸机 ELF，用 ld.lld 直接链接（见 compileCCode
		// 的 freestanding 分支）—— 不能走 clang 默认链路：交叉到 *-none-elf 时
		// clang 会用 gcc 当链接驱动，宿主机上没有交叉 gcc 就直接失败。
		ext := ".elf"
		if cfg.OutputFormat == "bin" {
			ext = ".bin"
		}
		outputExe = filepath.Join(outDir, inputName+ext)
	}

	// 缓存命中且 exe 已存在: 跳过 clang 编译, 直接复用 (大幅提速)
	if cacheHit {
		if exeInfo, exeErr := os.Stat(outputExe); exeErr == nil {
			if cInfo, cErr := os.Stat(cacheFile); cErr == nil && !exeInfo.ModTime().Before(cInfo.ModTime()) {
				// 链接输入校验：exe 必须比所有 std .o / pkglib .a 都新。
				// 否则 std 库已重编（源变更、指纹失效但 exe 快照仍存在）
				// 或 pkglib 归档更新时，不能复用旧 exe。
				if !exeInfo.ModTime().Before(cache.MaxLinkInputMtime(linkInputMtimeRoots(workDir, cfg))) {
					result.OutputFile = outputExe
					return result
				}
			}
		}
		// exe 缺失或比缓存/链接输入旧: 回退到重新编译
	}

	var err error
	if cfg.Boot == "user" {
		// 用户态程序：clang -c + ld.lld 链接到用户区 0x40000000，无 boot stub
		err = compileUserProgram(cacheFile, outputExe, workDir, optLevel, cfg)
	} else if isBootMode(cfg) {
		err = compileBootKernel(cacheFile, outputExe, workDir, optLevel, cfg)
	} else if tuDir != "" && !cfg.Freestanding {
		// 多 TU 拆分路径：每个 .kl 一份 C，各自 -c 成 .o，最后一次性链接。
		// 裸机（Freestanding）暂不覆盖——它的链接由 ld.lld 直连，输入组织
		// 完全不同（见 linkFreestandingDirectly），拆 TU 需要先统一那套链路。
		err = compileMultiTU(cacheFile, outputExe, workDir, tuDir, cCode, usedModules, stdlibConfig, optLevel, poolCapacity, cfg)
	} else {
		err = compileCCode(cacheFile, outputExe, workDir, usedModules, cCode, stdlibConfig, optLevel, poolCapacity, cfg, funcSplit)
	}
	if err != nil {
		result.Error = err
		return result
	}

	result.OutputFile = outputExe

	if result.Error == nil {
		if cacheHit {
			// 缓存命中: 跳过编译, 静默 (不显示 cache 消息)
		} else {
			if verboseMode {
				fmt.Printf("[Compile] Completed in %v\n", time.Since(startTime))
			}
		}
	}

	return result
}

// concurrentSemanticAnalysis 执行语义分析
// 注：原名带 "concurrent" 前缀，但实现是"单 goroutine + 立即 Wait"的假并发
// （并发度恒为 1），已在清理并发误导时改为直接同步调用。
func concurrentSemanticAnalysis(program *ast.Program, stdlibPath string, errorCollector *errors.ErrorCollector, sorEnabled bool) *semaResult_t {
	result := &semaResult_t{ErrorCollector: errorCollector}

	sa := sema.NewSemanticAnalyzerWithConfig(stdlibPath, result.ErrorCollector)
	sa.SetSOREnabled(sorEnabled)
	sa.Analyze(program)

	return result
}

// concurrentSemanticAnalysisWithConfig 执行语义分析（使用已加载的配置）
// 注：原实现为假并发（单 goroutine + 立即 Wait），已改为直接同步调用。
func concurrentSemanticAnalysisWithConfig(program *ast.Program, stdlibPath string, stdlibConfig *stdlib.StdlibConfig, errorCollector *errors.ErrorCollector, sorEnabled bool, freestanding bool, localPubFuncs map[string]bool, localAllFuncs map[string]bool, localPubVars map[string]bool, localPubTypes map[string]*sema.LocalPubTypeInfo, localPrefixStmts map[string]*ast.PrefixStatement, localPrefixFuncs map[string]*ast.FunctionStatement, localImportReturns map[string]string) *semaResult_t {
	result := &semaResult_t{ErrorCollector: errorCollector}

	// stdlibPath 由调用方解析（findStdlib），避免 cwd 不在仓库根时
	// 硬编码相对路径 "kaula/stdlib.json" 加载失败走任何兜底。
	if stdlibPath == "" {
		stdlibPath = findStdlib("")
	}
	sa := sema.NewSemanticAnalyzerWithConfig(stdlibPath, errorCollector)
	if stdlibConfig != nil {
		sa.SetStdlibConfig(stdlibConfig)
	}
	sa.SetLocalImportFuncs(localPubFuncs)
	sa.SetLocalImportReturnTypes(localImportReturns)
	sa.SetLocalModuleFuncs(localAllFuncs)
	sa.SetLocalPubVars(localPubVars)
	sa.SetLocalPubTypes(localPubTypes)
	sa.SetLocalExternalPrefixes(localPrefixStmts, localPrefixFuncs)
	sa.SetSOREnabled(sorEnabled)
	// 裸机模式必须透传给 sema：object 等依赖托管 std 运行时的特性要在前端
	// 就拒绝，而不是放行到链接期报 undefined symbol: dynobj_*。
	sa.SetFreestanding(freestanding)
	sa.Analyze(program)

	return result
}

// collectLocalPubFuncs 扫描本地 import 的 .kl 文件，收集 pub 函数名
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// localImportParseErrs 暂存本地 import 文件的解析错误。
//
// collectLocal* 系列助手在语义分析之前解析被导入的 .kl 文件，此前解析失败
// 被静默 continue——导入文件的语法错误被整体丢弃，主文件侧只报得出
// undefined_function（符号收集为空），真正的病根一行都看不见。
// 这里把每次局部解析的错误暂存，由 flushLocalImportParseErrors 在 fail-fast
// gate 之前注入共享 errorCollector，语法错误与语义错误一起呈现。
// 以 file:line:col:message 为键去重：同一文件会被多个 collect* 助手重复解析。
var localImportParseErrs []*errors.Error

// noteLocalImportParseErrors 把局部 parser 的解析错误暂存进全局列表。
func noteLocalImportParseErrors(localParser *parser.Parser) {
	if localParser.GetErrorCollector() == nil {
		return
	}
	localImportParseErrs = append(localImportParseErrs, localParser.GetErrorCollector().Errors()...)
}

// flushLocalImportParseErrors 把暂存的导入文件解析错误注入共享收集器。
// 调用时机：所有 collectLocal* 完成后、fail-fast gate 之前。
func flushLocalImportParseErrors(ec *errors.ErrorCollector) {
	if len(localImportParseErrs) == 0 || ec == nil {
		return
	}
	seen := make(map[string]bool)
	for _, e := range localImportParseErrs {
		if e == nil {
			continue
		}
		key := fmt.Sprintf("%s:%d:%d:%s", e.File, e.Line, e.Column, e.Message)
		if seen[key] {
			continue
		}
		seen[key] = true
		ec.AddErrorInstance(e)
	}
	localImportParseErrs = nil
}

// localImportRegistry 一次性解析入口程序本地 import 闭包内的全部 .kl 文件，
// 供各 collectLocal* 收集器复用同一份 AST，消除对同一文件的重复词法/语法分析。
// 顺序按 DFS 前序登记，保持各收集器「先到先得」的覆盖语义。
type localImportRegistry struct {
	order []string                // 绝对路径，DFS 前序
	progs map[string]*ast.Program // 绝对路径 -> 已解析 AST（不含入口本身）
}

// newLocalImportRegistry 遍历入口程序的本地 import 闭包，每个绝对路径只 parse 一次。
// 解析失败的文件按既有保守策略跳过并记录诊断，收集器侧视为无该文件符号。
func newLocalImportRegistry(program *ast.Program, inputDir string) *localImportRegistry {
	reg := &localImportRegistry{progs: map[string]*ast.Program{}}
	seen := map[string]bool{}
	var visit func(p *ast.Program, dir string)
	visit = func(p *ast.Program, dir string) {
		for _, stmt := range p.Statements {
			imp, ok := stmt.(*ast.ImportStatement)
			if !ok || !imp.IsLocal {
				continue
			}
			for _, localPath := range localImportFiles(imp) {
				absPath := localPath
				if !filepath.IsAbs(absPath) {
					if candidate := filepath.Join(dir, absPath); fileExists(candidate) {
						absPath = candidate
					}
				}
				absPath = filepath.Clean(absPath)
				if seen[absPath] {
					continue
				}
				seen[absPath] = true
				data, err := os.ReadFile(absPath)
				if err != nil {
					continue
				}
				localLex := lexer.NewLexer(string(data))
				localParser := parser.NewParser(localLex)
				localParser.SetFile(absPath)
				localParser.SetSkipMainCheck(true)
				localParser.EnableLogging(false)
				localProgram := localParser.Parse()
				if localParser.HasErrors() {
					if os.Getenv("KAULA_DEBUG_LOCAL_IMP") == "1" {
						fmt.Printf("[DBG-REG] parse-fail %s\n", absPath)
					}
					noteLocalImportParseErrors(localParser)
					continue
				}
				reg.order = append(reg.order, absPath)
				reg.progs[absPath] = localProgram
				visit(localProgram, filepath.Dir(absPath))
				if os.Getenv("KAULA_DEBUG_LOCAL_IMP") == "1" {
					fmt.Printf("[DBG-REG] parsed %s stmts=%d\n", absPath, len(localProgram.Statements))
				}
			}
		}
	}
	visit(program, inputDir)
	return reg
}

// collectLocalPubFuncs 收集 pub/export 函数名（复用注册表）。
func collectLocalPubFuncs(reg *localImportRegistry) map[string]bool {
	pubFuncs, _ := collectLocalImportSymbols(reg)
	return pubFuncs
}

// collectLocalExportFuncs 只收集被导入文件中标记 export 的函数名。
// 与 pubFuncs 分开：codegen 对两者的处理不同（export 保持原名、pub 加 K_ 前缀）。
func collectLocalExportFuncs(reg *localImportRegistry) map[string]bool {
	_, exportSet := collectLocalImportSymbols(reg)
	return exportSet
}

// collectLocalImportSymbols 一次扫描同时得到 pubFuncs 与 exportSet。
//
// 两个集合在语义上不同（export 含 pub 语义但 C 侧命名保持原名），历史上
// 只扫了 pubFuncs 而从 compileFile 里单独填 exportFuncs，导致"多 TU 下不跑
// compileFile"的路径拿不到 export 集合——这会让跨文件 export 函数被加上
// K_ 前缀，链接期表现为 undefined reference。合并到一处扫描避免再犯。
func collectLocalImportSymbols(reg *localImportRegistry) (pubFuncs, exportSet map[string]bool) {
	pubFuncs = make(map[string]bool)
	exportSet = make(map[string]bool)
	for _, abs := range reg.order {
		localProgram := reg.progs[abs]
		for _, s := range localProgram.Statements {
			if fn, ok := s.(*ast.FunctionStatement); ok && (fn.IsPublic || fn.IsExported) {
				pubFuncs[fn.Name] = true
				if fn.IsExported {
					exportSet[fn.Name] = true
				}
			}
			// export <name> 裸名导出：转发导出本文件 import 的符号（重导出）
			if exp, ok := s.(*ast.ExportStatement); ok && exp.Name != "" {
				pubFuncs[exp.Name] = true
			}
		}
	}
	return pubFuncs, exportSet
}

// collectLocalPubFuncReturns 扫描本地 import 的 .kl 文件，收集 pub/export
// 函数的返回类型（函数名 -> Kaula 返回类型）。主程序的 AST 不含被导入文件
// 的 FunctionStatement，codegen 侧 inferType 对此类调用查不到返回类型，
// 导致 `html + kw_shell_js()` 这类 string 拼接被误判为 int 走 concat_int。
func collectLocalPubFuncReturns(reg *localImportRegistry) map[string]string {
	returns := make(map[string]string)
	for _, abs := range reg.order {
		localProgram := reg.progs[abs]
		for _, s := range localProgram.Statements {
			if fn, ok := s.(*ast.FunctionStatement); ok && (fn.IsPublic || fn.IsExported) && fn.ReturnType != "" {
				returns[fn.Name] = fn.ReturnType
			}
		}
	}
	return returns
}

// collectLocalPrefixDefs 扫描本地 import 的 .kl 文件，收集可跨文件引用的前缀定义：
//   - 顶层 prefix 语句（前缀模板）；
//   - 标注 #[prefix] / #[prefix,tree] 的函数（前缀函数模板）。
//
// 为什么需要它：主程序与被导入文件是两份独立的 AST。sema 与 codegen 都只在
// 「本文件 AST」里找前缀定义，找不到时 @Name(...) 会被静默当成空展开——既不报
// 错也不产生代码（实测 `import "util.kl"` + `@trace(msg=...)` → main 直接
// return 0）。这里按「最近优先」的覆盖顺序收集，由 CLI 注入两侧。
//
// 同名冲突按广度优先决定：先被遍历到的层级（离调用方更近）先写入，深层不覆盖。
func collectLocalPrefixDefs(reg *localImportRegistry) (map[string]*ast.PrefixStatement, map[string]*ast.FunctionStatement) {
	stmts := make(map[string]*ast.PrefixStatement)
	funcs := make(map[string]*ast.FunctionStatement)
	for _, abs := range reg.order {
		localProgram := reg.progs[abs]
		for _, s := range localProgram.Statements {
			switch def := s.(type) {
			case *ast.PrefixStatement:
				if def.Name != "" {
					if _, exists := stmts[def.Name]; !exists {
						stmts[def.Name] = def
					}
				}
			case *ast.FunctionStatement:
				ann := def.GetAnnotation()
				if (ann == ast.TreeAnnotationPrefix || ann == ast.TreeAnnotationPrefixTree) && def.Name != "" {
					if _, exists := funcs[def.Name]; !exists {
						funcs[def.Name] = def
					}
				}
			}
		}
	}
	return stmts, funcs
}

// collectLocalAllFuncs 扫描本地 import 的 .kl 文件, 收集全部函数名(含非 pub)
// 用于调用检查: 当代码调用了被 import 模块但非 pub/export 的函数时, 给"未导出"错误
func collectLocalAllFuncs(reg *localImportRegistry) map[string]bool {
	allFuncs := make(map[string]bool)
	for _, abs := range reg.order {
		localProgram := reg.progs[abs]
		for _, s := range localProgram.Statements {
			if fn, ok := s.(*ast.FunctionStatement); ok {
				allFuncs[fn.Name] = true
			}
			if exp, ok := s.(*ast.ExportStatement); ok && exp.Name != "" {
				allFuncs[exp.Name] = true
			}
		}
	}
	return allFuncs
}

// collectLocalPubVars 扫描本地 import 的 .kl 文件，收集 pub/export 变量名
// （跨文件变量引用不被判为未定义）
func collectLocalPubVars(reg *localImportRegistry) map[string]bool {
	pubVars := make(map[string]bool)
	for _, abs := range reg.order {
		localProgram := reg.progs[abs]
		for _, s := range localProgram.Statements {
			if vd, ok := s.(*ast.VariableDeclaration); ok && (vd.IsPublic || vd.IsExported) {
				// 单语句多变量声明（pub i64 a = 1, b = 2）的每个声明符都导出
				for _, d := range vd.AllDeclarators() {
					pubVars[d.Name] = true
				}
			}
			// export <name> 裸名导出也可能指向变量，一并注册
			if exp, ok := s.(*ast.ExportStatement); ok && exp.Name != "" {
				pubVars[exp.Name] = true
			}
		}
	}
	return pubVars
}

// collectLocalPubTypes 扫描本地 import 的 .kl 文件，收集导出的类型定义
// （class/struct/enum/interface/type 别名），供跨文件类型引用。
// class 含完整字段与方法签名（classFieldType/memberObjectClassName 等需要），
// struct/enum/interface/type 只需注册名称即可参与 isTypeValid / C 类型映射。
func collectLocalPubTypes(reg *localImportRegistry) map[string]*sema.LocalPubTypeInfo {
	types := make(map[string]*sema.LocalPubTypeInfo)
	for _, abs := range reg.order {
		localProgram := reg.progs[abs]
		for _, s := range localProgram.Statements {
			switch t := s.(type) {
			case *ast.ClassStatement:
				types[t.Name] = &sema.LocalPubTypeInfo{Kind: "class", Class: t}
			case *ast.StructStatement:
				types[t.Name] = &sema.LocalPubTypeInfo{Kind: "struct"}
			case *ast.EnumStatement:
				types[t.Name] = &sema.LocalPubTypeInfo{Kind: "enum"}
			case *ast.InterfaceStatement:
				types[t.Name] = &sema.LocalPubTypeInfo{Kind: "interface"}
			case *ast.TypeAliasStatement:
				types[t.Name] = &sema.LocalPubTypeInfo{Kind: "type"}
			}
		}
	}
	return types
}

type semaResult_t struct {
	*errors.ErrorCollector
}

// splitErrorsWarnings 将诊断按严重级别拆分为错误与警告
func splitErrorsWarnings(list []*errors.Error) (errs, warns []*errors.Error) {
	for _, e := range list {
		if e == nil {
			continue
		}
		if e.Type == errors.ErrorWarning {
			warns = append(warns, e)
		} else {
			errs = append(errs, e)
		}
	}
	return errs, warns
}

func (s *semaResult_t) HasErrors() bool {
	return s.ErrorCollector.HasErrors()
}

func findStdlib(overridePath string) string {
	// 0. F3 修复：优先使用 --stdlib 命令行参数指定的路径
	if overridePath != "" {
		if _, err := os.Stat(overridePath); err == nil {
			return overridePath
		}
		// 如果指定的路径不存在，打印警告但继续 fallback
		fmt.Fprintf(os.Stderr, "[WARN] --stdlib 指定的路径不存在: %s，回退到自动查找\n", overridePath)
	}

	// 收集候选路径。按「谁最可能指对」排序：KAULA_HOME > exe 目录 > 工作目录。
	// 三处都要覆盖多种实际布局：
	//   仓库内开发：<root>/compiler/stdlib.json
	//   构建输出：  <root>/build/bin/{kaulac.exe,stdlib.json}（与 exe 同目录）
	//   安装布局：  <prefix>/bin/kaulac.exe + <prefix>/lib|share/kaula/stdlib.json
	//   就地运行：  cwd 下有 compiler/stdlib.json 或 stdlib.json
	//
	// 原先的列表漏掉了 KAULA_HOME 下的 bin/ 与 share/、exe 上溯两级、
	// 以及 cwd 下的 ./compiler/stdlib.json——把 kaulac.exe 单独拷到别处
	// （模拟安装、或 CI 里只缓存二进制）就完全找不到 stdlib.json。
	var candidates []string
	add := func(base string, subs ...string) {
		if base == "" {
			return
		}
		for _, s := range subs {
			candidates = append(candidates, filepath.Join(base, filepath.FromSlash(s)))
		}
	}

	// 1. KAULA_HOME 环境变量
	add(os.Getenv("KAULA_HOME"),
		"compiler/stdlib.json", // 仓库根
		"stdlib.json",          // KAULA_HOME 直接指向 stdlib.json 所在目录
		"bin/stdlib.json",
		"lib/stdlib.json",
		"share/kaula/stdlib.json",
		"../compiler/stdlib.json",
	)

	// 2. 可执行文件目录（及其上溯两级）
	exeDir := ""
	if exePath, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(filepath.Clean(exePath))
	}
	add(exeDir, "stdlib.json", "compiler/stdlib.json")
	add(filepath.Dir(exeDir), // <root>/build
		"stdlib.json", "compiler/stdlib.json", "bin/stdlib.json", "lib/stdlib.json")
	add(filepath.Join(filepath.Dir(exeDir), ".."), // <root>
		"compiler/stdlib.json", "stdlib.json", "bin/stdlib.json",
		"lib/stdlib.json", "share/kaula/stdlib.json")

	// 3. 工作目录相对路径
	add(".",
		"stdlib.json", "compiler/stdlib.json", "kaula/stdlib.json",
		"kaula/compiler/stdlib.json", "build/bin/stdlib.json")
	add("..", "stdlib.json", "compiler/stdlib.json")
	add(filepath.Join("..", ".."), "compiler/stdlib.json", "stdlib.json")

	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}

	// 一个都没找到：明确说出来。找不到时 LoadStdlibConfigWithPkglib 静默返回
	// 空配置，用户看到的报错是 "cannot deduce type for variable 'x'"，
	// 与真实原因（标准库签名表没加载）毫无关系。
	// 诊断里用绝对路径并去重，否则同一路径会重复出现好几次。
	seen := make(map[string]bool, len(candidates))
	var tried []string
	for _, p := range candidates {
		abs := p
		if a, err := filepath.Abs(p); err == nil {
			abs = a
		}
		if !seen[abs] {
			seen[abs] = true
			tried = append(tried, abs)
		}
	}
	cwd := "(未知)"
	if d, err := os.Getwd(); err == nil {
		cwd = d
	}
	if exeDir == "" {
		exeDir = "(未知)"
	}
	fmt.Fprintf(os.Stderr, "[ERROR] 找不到 stdlib.json（标准库函数签名表），标准库函数将不可用。\n")
	fmt.Fprintf(os.Stderr, "        已尝试以下 %d 个路径：\n", len(tried))
	for _, p := range tried {
		fmt.Fprintf(os.Stderr, "          %s\n", p)
	}
	fmt.Fprintf(os.Stderr,
		"        KAULA_HOME=%q\n        可执行文件目录=%s\n        工作目录=%s\n"+
			"        请用 --stdlib <路径> 显式指定，或把 KAULA_HOME 设为包含 stdlib.json 的目录。\n",
		os.Getenv("KAULA_HOME"), exeDir, cwd)

	return "stdlib.json"
}

// pickKaulaRoot 在候选目录里挑 kaula 根目录，两轮匹配：
//
//	第 1 轮: <c>/src/kaula.h            —— 源码布局（.c 源码齐全）
//	第 2 轮: <c>/include/kaula/kaula.h  —— 安装布局（只有头文件）
//
// 必须源码布局优先。仓库里 build/ 目录含 include/kaula/kaula.h，而
// build/bin/kaulac.exe 的 exeDir/.. 正好是 build/：逐候选「先 src 再 include」
// 的单轮匹配会选中 build/，随后 kaulaSrcPath = build/src（空目录）——
// 裸机模式需要的 kaula_freestanding_runtime.c / kmm_scoped_allocator_v4.c
// 全部找不到，链接期报 calloc/memcpy 一堆 undefined symbol，根因却完全
// 不在错误信息里。
func pickKaulaRoot(candidates []string) string {
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(c, "src", "kaula.h")); err == nil {
			return c
		}
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(c, "include", "kaula", "kaula.h")); err == nil {
			return c
		}
	}
	return ""
}

// resolveTemplatePath 定位 templates/ 目录（main.c.tmpl / freestanding.c.tmpl /
// boot/*.S / linker/*.ld）。
//
// config 的默认值是相对路径 "templates"，只有当 cwd 恰好是 compiler/ 时才存在。
// 从仓库根（templates 在 compiler/templates）或从 build/bin（templates 在
// ../../compiler/templates）调用时会静默找不到模板：codegen 的 GetTemplate 失败
// 后走"无模板"分支，裸机入口 _kaula_entry 根本不会生成，链接期才报
// undefined symbol: _kaula_entry —— 报错点离根因极远。
// 这里按 KAULA_HOME → 可执行文件 → cwd 的顺序补齐查找，与 findStdlib 同构。
func resolveTemplatePath(configured string) string {
	hasTemplate := func(dir string) bool {
		if dir == "" {
			return false
		}
		_, err := os.Stat(filepath.Join(dir, "main.c.tmpl"))
		return err == nil
	}

	if hasTemplate(configured) {
		return configured
	}
	if configured != "" {
		fmt.Fprintf(os.Stderr, "[WARN] --template 指定的目录没有 main.c.tmpl: %s，回退到自动查找\n", configured)
	}

	var candidates []string
	if envHome := os.Getenv("KAULA_HOME"); envHome != "" {
		candidates = append(candidates,
			filepath.Join(envHome, "compiler", "templates"),
			filepath.Join(envHome, "templates"))
	}
	workDir, _ := os.Getwd()
	if exePath, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(filepath.Clean(exePath))
		candidates = append(candidates,
			filepath.Join(exeDir, "templates"),                   // compiler/ 布局
			filepath.Join(exeDir, "compiler", "templates"),       // kaula 根布局
			filepath.Join(exeDir, "..", "compiler", "templates"), // build/bin 布局
			filepath.Join(exeDir, "..", "templates"))
	}
	candidates = append(candidates,
		filepath.Join(workDir, "compiler", "templates"),
		filepath.Join(workDir, "templates"),
		filepath.Join(workDir, "..", "compiler", "templates"),
		filepath.Join(workDir, "..", "templates"))
	for _, c := range candidates {
		if hasTemplate(c) {
			return c
		}
	}
	return configured
}

func printErrors(ec *errors.ErrorCollector, stage string) {
	fmt.Printf("Errors found during %s:\n", stage)
	for _, err := range ec.Errors() {
		fmt.Printf("  %s error: %s (line %d, column %d)\n",
			errors.ErrorTypeToString(err.Type), err.Message, err.Line, err.Column)
		if err.Suggestion != "" {
			fmt.Printf("  Suggestion: %s\n", err.Suggestion)
		}
	}
}

// resolveModuleDependencies 自动解析模块传递依赖
// 读取 std/dependencies.json 与 freestanding/dependencies.json，递归展开所有依赖模块，
// 返回去重后的完整模块列表（freestanding 模块保留 freestanding. 前缀）
func resolveModuleDependencies(usedModules []string, validStdPaths []string, validFreePaths []string) []string {
	// 查找 std 依赖声明
	var depsPath string
	for _, stdPath := range validStdPaths {
		candidate := filepath.Join(stdPath, "dependencies.json")
		if _, err := os.Stat(candidate); err == nil {
			depsPath = candidate
			break
		}
	}
	var depsMap map[string][]string
	if depsPath != "" {
		if data, err := os.ReadFile(depsPath); err == nil {
			_ = json.Unmarshal(data, &depsMap)
		}
	}

	// 查找 freestanding 依赖声明
	var freeDepsMap map[string][]string
	for _, freePath := range validFreePaths {
		candidate := filepath.Join(freePath, "dependencies.json")
		if _, err := os.Stat(candidate); err == nil {
			if data, err := os.ReadFile(candidate); err == nil {
				_ = json.Unmarshal(data, &freeDepsMap)
			}
			break
		}
	}
	if depsMap == nil && freeDepsMap == nil {
		return usedModules // 无依赖声明文件，原样返回
	}

	// BFS 递归展开所有依赖
	result := make(map[string]bool)
	queue := make([]string, len(usedModules))
	copy(queue, usedModules)

	for len(queue) > 0 {
		mod := queue[0]
		queue = queue[1:]

		if result[mod] {
			continue // 已处理
		}
		result[mod] = true

		// freestanding 模块：剥离前缀，依赖从 freestanding 声明中查找
		prefix := ""
		if len(mod) > 13 && mod[:13] == "freestanding." {
			prefix = "freestanding."
			mod = mod[13:]
		}

		// 标准化模块名（去掉 std/ 或 std. 前缀）
		normalizedName := mod
		if len(normalizedName) > 4 && normalizedName[:4] == "std/" {
			normalizedName = normalizedName[4:]
		}
		if len(normalizedName) > 4 && normalizedName[:4] == "std." {
			normalizedName = normalizedName[4:]
		}
		normalizedName = strings.ReplaceAll(normalizedName, ".", "/")
		// 只取最后一段（如 "std.io" -> "io"）
		parts := strings.Split(normalizedName, "/")
		if len(parts) > 0 {
			normalizedName = parts[len(parts)-1]
		}

		// 查找该模块的依赖
		var depList []string
		if prefix == "freestanding." {
			if freeDepsMap != nil {
				depList = freeDepsMap[normalizedName]
			}
		} else if depsMap != nil {
			depList = depsMap[normalizedName]
		}
		for _, dep := range depList {
			key := dep
			if prefix == "freestanding." {
				key = "freestanding." + dep
			}
			if !result[key] {
				queue = append(queue, key)
			}
		}
	}

	// 构建有序结果列表
	var resolved []string
	for mod := range result {
		resolved = append(resolved, mod)
	}
	return resolved
}

// compileMultiTU 多 TU 构建：每个 .kl 一份 C，各自编译成 .o 后统一链接。
//
// 参数拼装复用 compileCCode 的 dry-run：-I/-D/-O/-target/库列表与单 TU 路径
// 逐字相同，杜绝"两份配置各自漂移"（KMM 池大小不一致会在链接期以莫名其妙的
// 符号尺寸报错出现）。
func compileMultiTU(cacheFile, outputFile, workDir, tuDir, entrySrc string, usedModules []string, stdlibConfig *stdlib.StdlibConfig, optLevel string, poolCapacity int, cfg *config.Config) error {
	var plan clangPlan
	if err := compileCCodePlan(cacheFile, outputFile, workDir, usedModules, entrySrc, stdlibConfig, optLevel, poolCapacity, cfg, &plan, nil); err != nil {
		return err
	}
	// TU 级对象缓存：--no-cache / KAULAC_NO_TU_CACHE=1 关断
	tuNoCache := cfg != nil && cfg.NoCache
	if os.Getenv("KAULAC_NO_TU_CACHE") == "1" {
		tuNoCache = true
	}
	return runMultiTU(plan.Args, plan.Cmd, plan.Prefix, cacheFile, outputFile, workDir, tuDir, tuExec, tuNoCache, nil)
}

// ltoEnabled 判定本次构建是否注入 -flto。规则：
//   - cfg 为 nil（兼容旧调用点）→ 开启；
//   - --no-lto 显式关闭；
//   - --debug（-O0）自动跳过，避免优化干扰行号调试。
//
// 保持为纯函数以便单测覆盖三条分支。
func ltoEnabled(cfg *config.Config) bool {
	if cfg == nil {
		return true
	}
	return !cfg.NoLTO && !cfg.Debug
}

// skipLLDForGCCLTO 判定是否因 gcc 家族 + LTO 组合跳过 -fuse-ld=lld。
// gcc 13 的 LTO 插件与 ld.lld 协作存在缺陷，链接阶段报 "undefined symbol: main"；
// 回退到 gcc 默认链接器（bfd/gold）后 -cc gcc 与 -flto 可正常共存。
// 保持为纯函数以便单测覆盖 clang/gcc、LTO 开关各分支。
func skipLLDForGCCLTO(cc ccFamily, cfg *config.Config) bool {
	return cc == ccFamilyGCC && ltoEnabled(cfg)
}

func compileCCode(cFile, outputFile, workDir string, usedModules []string, cCodeInMemory string, stdlibConfig *stdlib.StdlibConfig, optLevel string, poolCapacity int, cfg *config.Config, funcSplit *cache.FuncSplit) error {
	return compileCCodePlan(cFile, outputFile, workDir, usedModules, cCodeInMemory, stdlibConfig, optLevel, poolCapacity, cfg, nil, funcSplit)
}

// clangPlan 单 TU 路径最终要执行的 clang 参数（供多 TU 复用）。
type clangPlan struct {
	// Args 完整参数（不含命令名本身，也不含 Prefix——Prefix 由调用方紧跟命令名拼回）
	Args []string
	// Cmd 命令名（可能是 ccache）
	Cmd string
	// Prefix 紧跟命令名之后的参数（ccache 场景下是真实编译器路径）
	Prefix []string
}

// compileCCodePlan 编译主 C 源；sink 非 nil 时只做参数拼装（dry-run）。
func compileCCodePlan(cFile, outputFile, workDir string, usedModules []string, cCodeInMemory string, stdlibConfig *stdlib.StdlibConfig, optLevel string, poolCapacity int, cfg *config.Config, sink *clangPlan, funcSplit *cache.FuncSplit) error {
	// 选择 C 编译器：优先使用 -cc 显式指定的编译器（可为 clang2gcc 翻译器、gcc 等），
	// 否则按名查找 clang（原有行为）。
	var clangPath string
	if cfg != nil && cfg.CCompiler != "" {
		if strings.ContainsAny(cfg.CCompiler, `/\`) {
			// 含路径分隔符：视为可执行文件路径直接使用
			if _, err := os.Stat(cfg.CCompiler); err != nil {
				return fmt.Errorf("specified C compiler not found: %s", cfg.CCompiler)
			}
			clangPath = cfg.CCompiler
		} else {
			p, err := exec.LookPath(cfg.CCompiler)
			if err != nil {
				return fmt.Errorf("C compiler %q not found in PATH", cfg.CCompiler)
			}
			clangPath = p
		}
	} else {
		p, err := exec.LookPath("clang")
		if err != nil {
			return fmt.Errorf("clang not found in PATH (use -cc to specify a C compiler, e.g. the clang2gcc translator or gcc)")
		}
		clangPath = p
	}

	// ccache 集成：如果 ccache 可用，用它包装 clang 以缓存编译结果（大幅提升重复编译速度）
	compilerCmd := clangPath
	compilerPrefix := []string{}
	if ccachePath, err := exec.LookPath("ccache"); err == nil {
		compilerCmd = ccachePath
		compilerPrefix = []string{clangPath}
	}

	// PCH 的生成/消费语法随编译器家族而变（clang: -include-pch；gcc: 搜索
	// 路径里的 .gch）。这里探测一次（进程内缓存），下面 PCH 段按家族分派。
	// 探的是真实编译器（clangPath），ccache 只是包装层。
	ccProbe := detectCCInfo(clangPath)

	// 查找 kaula.h 所在的目录（优先级：KAULA_HOME > 可执行文件路径 > 相对路径）
	var kaulaRoot string

	// 1. 环境变量 KAULA_HOME
	if envHome := os.Getenv("KAULA_HOME"); envHome != "" {
		kaulaRoot = pickKaulaRoot([]string{envHome})
	}

	// 2. 从可执行文件路径推断（kaulac 通常在 compiler/ 或 build/bin/ 下）
	if kaulaRoot == "" {
		if exePath, err := os.Executable(); err == nil {
			exeDir := filepath.Dir(filepath.Clean(exePath))
			kaulaRoot = pickKaulaRoot([]string{
				filepath.Join(exeDir, ".."),       // compiler/ 的上级 = kaula 根
				filepath.Join(exeDir, "..", ".."), // build/bin/ 的上两级 = kaula 根
				exeDir,                            // 可执行文件所在目录就是 kaula 根
			})
		}
	}

	// 3. 从工作目录相对路径回溯
	if kaulaRoot == "" {
		kaulaRoot = pickKaulaRoot([]string{
			workDir,
			filepath.Join(workDir, ".."),
			filepath.Join(workDir, "..", ".."),
			filepath.Join(workDir, "..", "..", ".."),
			filepath.Join(workDir, "..", "..", "..", "kaula"),
		})
	}

	stdLibraryName, runtimeLibraryName := installedLibraryNames()
	installedRoot := ""
	if cfg == nil || !cfg.Freestanding {
		installedCandidates := []string{kaulaRoot}
		if kaulaRoot != "" {
			installedCandidates = append(installedCandidates, filepath.Join(kaulaRoot, "build"))
		}
		for _, candidate := range installedCandidates {
			if candidate == "" {
				continue
			}
			if _, err := os.Stat(filepath.Join(candidate, "include", "kaula", "kaula.h")); err != nil {
				continue
			}
			if _, err := os.Stat(filepath.Join(candidate, "lib", stdLibraryName)); err != nil {
				continue
			}
			if _, err := os.Stat(filepath.Join(candidate, "lib", runtimeLibraryName)); err == nil {
				installedRoot = candidate
				break
			}
		}
	}
	useInstalledLibraries := installedRoot != ""

	var kaulaSrcPath string
	if useInstalledLibraries {
		kaulaSrcPath = filepath.Join(installedRoot, "include", "kaula")
	} else if kaulaRoot != "" {
		kaulaSrcPath = filepath.Join(kaulaRoot, "src")
	}

	srcPaths := []string{}
	if useInstalledLibraries {
		srcPaths = append(srcPaths,
			filepath.Join(installedRoot, "include", "kaula"),
			filepath.Join(installedRoot, "include", "runtime"),
		)
	} else {
		srcPaths = append(srcPaths, filepath.Join(workDir, "src"))
		if kaulaSrcPath != "" {
			srcPaths = append(srcPaths, kaulaSrcPath)
		}
		srcPaths = append(srcPaths, filepath.Join(workDir, "..", "src"))
	}

	stdPaths := []string{}
	if useInstalledLibraries {
		stdPaths = append(stdPaths, filepath.Join(installedRoot, "include", "std"))
	} else if kaulaRoot != "" {
		stdPaths = append(stdPaths, filepath.Join(kaulaRoot, "std"))
	}
	stdPaths = append(stdPaths,
		filepath.Join(workDir, "std"),
		filepath.Join(workDir, "..", "std"),
		filepath.Join(workDir, "..", "..", "std"),
	)

	// freestanding 库目录（freestanding.memory 等模块头/实现所在目录）
	freePaths := []string{}
	if useInstalledLibraries {
		freePaths = append(freePaths, filepath.Join(installedRoot, "include", "freestanding"))
	} else if kaulaRoot != "" {
		freePaths = append(freePaths, filepath.Join(kaulaRoot, "freestanding"))
	}
	freePaths = append(freePaths,
		filepath.Join(workDir, "freestanding"),
		filepath.Join(workDir, "..", "freestanding"),
		filepath.Join(workDir, "..", "..", "freestanding"),
	)
	// PCH 指纹专用的 freestanding 内容根：必须在下面 parent 上溯之前快照。
	// 下面的 parent 祖先目录仅供 clang -I 前缀解析（freestanding/xxx/xxx.h），
	// 绝不能进入指纹的 WalkDir 全量递归——祖先链会一直上溯到仓库根、/workspace
	// 甚至文件系统根 "/"，后者会遍历整盘（含 /proc、/sys）导致编译挂死。
	var validFreeContentRoots []string
	for _, p := range freePaths {
		if _, err := os.Stat(p); err == nil {
			validFreeContentRoots = append(validFreeContentRoots, p)
		}
	}
	// 代码生成中的 freestanding 模块头保留完整前缀（freestanding/xxx/xxx.h），
	// 需要把 freestanding/ 的父目录也加入搜索路径，否则 std 目录下的同名头
	// 文件（如 string/string.h）会被错误解析到 std 版本
	for _, p := range freePaths {
		parent := filepath.Dir(p)
		if parent != p {
			freePaths = append(freePaths, parent)
		}
	}

	// 裸机模式下 freestanding runtime 的 unity 编译产物（5 模块合一的 .o）
	// 与 fsRuntimeCoversLib：该 .o 已包含全部 freestanding 模块符号，
	// 再链接 fs_*.o 会得到 duplicate symbol。
	var fsRuntimeObj string
	fsRuntimeCoversLib := false
	// 裸机链接要带上的预编译对象（runtime + KMM 分配器）
	var fsLinkObjs []string

	// 裸机标志：模块 .o / runtime .o / KMM .o 都要按裸机目标编译并与最终链接一致
	isFreestanding := cfg != nil && cfg.Freestanding

	var validSrcPaths, validStdPaths, validFreePaths []string
	for _, p := range srcPaths {
		if _, err := os.Stat(p); err == nil {
			validSrcPaths = append(validSrcPaths, p)
		}
	}
	for _, p := range stdPaths {
		if _, err := os.Stat(p); err == nil {
			validStdPaths = append(validStdPaths, p)
		}
	}
	for _, p := range freePaths {
		if _, err := os.Stat(p); err == nil {
			validFreePaths = append(validFreePaths, p)
		}
	}

	// 裸机 libc 头替身目录（freestanding/include/）：只放 freestanding 模式下
	// 用来顶替宿主 SDK 头的最小声明集（stdio.h / sys/types.h ...）。
	// 放在 -I 里即可压过系统头，且只在本函数内拼进 clangArgs —— 托管模式不碰。
	var validCompatPaths []string
	if isFreestanding {
		compatRoots := []string{
			filepath.Join(kaulaRoot, "freestanding", "include"),
			filepath.Join(workDir, "freestanding", "include"),
			filepath.Join(workDir, "..", "freestanding", "include"),
		}
		for _, p := range compatRoots {
			if _, err := os.Stat(p); err == nil {
				validCompatPaths = append(validCompatPaths, p)
				break
			}
		}
	}

	// ---- 预编译产物的"宏语义契约" ----
	//
	// std .o / runtime .o 是独立 TU：**生成 TU 上的 -D 传不进来**。
	// 而它们与生成 TU 共用同一批头（kaula.h → kmm_scoped_allocator_v4.h），
	// 头里的 KMM_THREAD_SAFETY_LEVEL 会决定 extern 类型、struct 布局和
	// inline 副本。所以"编译器强制给生成 TU 的宏"必须同时给到每一个
	// 预编译 TU，否则同一个程序里会链进两套口径。
	//
	// 实测（主仓当前代码，clang 18）：
	//   生成 TU   ：-DKMM_THREAD_SAFETY_LEVEL=1（下方 clangArgs），恒为 1
	//   std .o -O0：__OPTIMIZE__ 未定义 → KMM_V4_OPT_LEVEL=0 → 推导出 0
	//   std .o -O1/-O2/-O3：推导出 1
	// 即**缺的总是 -O0 那一侧**：-D 只作用于它所在的 TU，管不到独立 .o。
	//
	// 这里把宏集抽成一份定义，PCH / std 模块 / runtime 模块 / 生成 TU 四处
	// 共用，杜绝"改了一处忘了另一处"。
	semanticDefines := append([]string{}, hostSemanticDefines...)
	if cfg != nil {
		for _, define := range cfg.CDefines {
			semanticDefines = append(semanticDefines, "-D"+define)
		}
	}
	moduleSemanticDefines := append([]string{}, semanticDefines...)
	if isFreestanding {
		moduleSemanticDefines = append(moduleSemanticDefines, "-DKAULA_FREESTANDING", "-DKMM_V4_STATIC_POOL")
		moduleSemanticDefines = append(moduleSemanticDefines, "-target", effectiveTargetTriple(cfg))
	}
	if poolCapacity > 0 {
		moduleSemanticDefines = append(moduleSemanticDefines, fmt.Sprintf("-DKMM_V4_POOL_SIZE=%d", poolCapacity))
	}

	// 预编译对象缓存目录（PCH + std .o 共用）
	//
	// 必须按"目标指纹"分子目录。.o 的机器类型 / 浮点 ABI / 宏集全由目标决定：
	// 同一份 .c 编 x86_64 与 riscv64 产物完全不同，托管版与裸机版更是连
	// 预处理路径都不同（-DKAULA_FREESTANDING / -DKMM_V4_STATIC_POOL）。
	// 共用一个目录时，交叉编译会静默复用上一个目标的 .o，报错要等到链接期
	// 才以 "xxx.o is incompatible with elf_i386" 的形式出现。
	objectCacheDir := filepath.Join(workDir, "cache", "std-objects", cacheTargetKey(cfg, optLevel, poolCapacity))
	// 错误不再丢弃：目录建不出来的话，后面每个模块编译都会报
	// "unable to open output file ...: no such file or directory"，
	// 而真正的原因（这里是哪个）被完全掩盖。
	if err := os.MkdirAll(objectCacheDir, 0755); err != nil {
		return fmt.Errorf("创建 std 模块对象缓存目录失败 (%s): %w", objectCacheDir, err)
	}

	// 预编译头文件 (PCH)：将 kaula.h 预编译为 .gch
	//
	// PCH 是"宏与编译语义的冻结体"：.gch 里存的是预处理之后的 token 流，
	// 生成时生效的每一个宏取值都被固化了。同一份 kaula.h 在 -O0 与 -O2 下
	// 展开出的 KMM_V4_OPT_LEVEL / KMM_THREAD_SAFETY_LEVEL / TLAB 大小完全
	// 不同，所以它的缓存判据不能只看 kaula.h 的 mtime。
	//
	// 现在 PCH **只被生成 TU 消费**（std .o / runtime .o 的 .c 各自位于
	// src/ 或 std/<模块>/ 下，quoted #include "kaula.h" 先命中所在目录的
	// 真身，搜索路径里的 .gch 永远排不上——见下方消费侧注释），所以它的
	// 生成参数直接复用 moduleSemanticDefines，与生成 TU 的语义同源。
	//
	// 判活用 .gch 旁的 stamp 指纹（pchStampValue）：覆盖编译器身份、
	// 优化级别、语义参数与全部 .h 内容摘要。旧实现的 mtime 扫描只覆盖
	// src/ 顶层 .h，漏掉 kaula.h 经 #include "../std/io/io.h" 冻结的
	// std 侧头（改 std/io/io.h 不会判死），也不含编译器身份（clang 的
	// .gch 被后续 -cc gcc 构建放行后，clang 再吃它就是
	// "not a valid precompiled PCH file" 硬错误）。
	pchPath := filepath.Join(objectCacheDir, "kaula.h.gch")
	// pchUsable 决定是否把 PCH 消费参数交给编译器：只有 .gch 存在且判活
	// 通过时才为真。宁可多花一次头解析，也不能拿一份来历不明/半成品的
	// .gch 去编译。
	pchUsable := false
	// PCH 生成参数里的"语义部分"：判活指纹与生成命令共用同一份，防止两侧
	// 漂移（顺序与旧的逐段 append 保持一致：语义 CFlags → 调试 → 语义宏）。
	pchSemanticArgs := append([]string{}, tuSemanticCFlags...)
	if cfg != nil && cfg.Debug {
		pchSemanticArgs = append(pchSemanticArgs, "-g")
		if cfg.DebugLevel == "full" {
			pchSemanticArgs = append(pchSemanticArgs, "-gdwarf-4")
		}
	}
	pchSemanticArgs = append(pchSemanticArgs, moduleSemanticDefines...)
	// PCH 的 target / 用户 cflags 必须与 std .o、runtime .o、生成 TU 同源，
	// 否则 clang 拒绝复用，报 "PCH file was compiled for the target CPU ..."。
	// 这正是 -cflags "-march=native" 时报 target 冲突的根因：std .o 与生成 TU
	// 都带了 cfgCFlags，唯独 PCH 生成漏掉，导致 PCH 锁死在 x86-64 baseline（SSE2）。
	pchSemanticArgs = append(pchSemanticArgs, bootArchArgs(cfg)...)
	pchSemanticArgs = append(pchSemanticArgs, cfgCFlags(cfg)...)
	// PCH 的全部 .h 源头 = 生成命令的 -I 根（顺序固定 src → std → free）。
	// 指纹只扫库内容根；validFreePaths 在此处必须让位给 validFreeContentRoots：
	// 前者已混入 parent 上溯祖先（含仓库根 / 上层目录 / 文件系统根），全量递归会挂死。
	pchHeaderRoots := append(append(append([]string{}, validSrcPaths...), validStdPaths...), validFreeContentRoots...)
	// 判活输入构造一次，判活与生成两处共用（防止两侧漂移）。
	// mtime 与内容都进指纹的理由见 pchStampInputs：clang 对 -include-pch 有
	// mtime 硬检查（bare touch 都会致命），gcc 则要求 .gch 不旧于 .h。
	pchStampIn := pchStampInputs{
		cc:           clangPath,
		versionKey:   ccProbe.versionKey,
		family:       ccProbe.family,
		optLevel:     optLevel,
		semanticArgs: pchSemanticArgs,
		headerRoots:  pchHeaderRoots,
		kaulacStamp:  kaulacRuntimeStamp(),
	}
	if kaulaSrcPath != "" {
		stamp := pchStampValue(pchStampIn)
		if _, err := os.Stat(pchPath); err == nil && pchStampMatches(pchPath, stamp) {
			pchUsable = true
			if verboseMode {
				fmt.Printf("[Compile] PCH cache hit: %s\n", pchPath)
			}
		} else {
			pchArgs := []string{"-x", "c-header", "-c", filepath.Join(kaulaSrcPath, "kaula.h"), "-o", pchPath, optLevel}
			for _, p := range validSrcPaths {
				pchArgs = append(pchArgs, "-I", p)
			}
			for _, p := range validStdPaths {
				pchArgs = append(pchArgs, "-I", p)
			}
			for _, p := range validFreePaths {
				pchArgs = append(pchArgs, "-I", p)
			}
			/*
			 * 语义相关选项必须与真正编译 TU 时**完全一致**，否则 clang 会拒绝
			 * 复用 PCH：
			 *     error: signed integer overflow handling differs in
			 *            PCH file vs. current file
			 * 这正是 PCH 长期只能靠"别打开 -include-pch"来回避的真因 ——
			 * 生成侧漏了 -fwrapv / -fno-strict-aliasing，而生成 TU 的
			 * clangArgs 里是有的（见下方 clangArgs 处），两边一对就炸。
			 *
			 * 顺序不能反过来指望：这些是"构建语义"，不是"用户可选优化"。
			 * 任何人往生成 TU 加语义开关，都必须同步加到这一行，
			 * 否则 -include-pch 一开就是全量报错。
			 */
			pchArgs = append(pchArgs, pchSemanticArgs...)
			// 原子生成：缓存目录是跨进程共享的，两个并行构建同时写同一个
			// .gch 会交出写了一半的文件（.o 侧同一问题的修法是
			// compileToObjectAtomic，这里同源）。先写临时文件再 rename，
			// 读者只会看到完整产物。
			if out, err := compileToObjectAtomic(compilerCommand(clangPath, pchArgs...), pchPath); err == nil {
				pchUsable = true
				writePchStamp(pchPath, stamp)
				if verboseMode {
					fmt.Printf("[Compile] PCH generated: %s\n", pchPath)
				}
			} else {
				// PCH 只是加速手段：失败不影响正确性（找不到可用 .gch 就
				// 正常解析头文件）。这里保留静默降级，但不再掩盖"参数分叉"，
				// 因为参数已经与 std .o 同源。verbose 下带上编译器的真实
				// 输出——裸机交叉目标缺系统头（.gch 生成必然失败）时，
				// 这句话是唯一能看出"为什么没有 PCH"的地方。
				if verboseMode {
					fmt.Printf("[Compile] PCH generation failed, falling back to header parsing\n%s\n", out)
				}
			}
		}
	}

	/*
	 * 输入描述必须放在参数最前面：clang 的 `-x c` 是**位置敏感**的，它只对
	 * 紧随其后的输入生效。历史上这里写 `-x c - -o <out> -O3 ...`，`-` 紧跟
	 * `-x c` 正好成立，于是整条命令能跑；但多 TU 拆分要把 `-` 换成真实文件
	 * 路径，替换点一旦落到别处（比如路径插在 `-o` 后面）就变成
	 * `clang: error: no such file or directory: '<整段源码>'`。
	 * 把"输入 + 语言 + 输出"打包成一个不可拆的前缀，后续任何 flags 追加都
	 * 不会插进这四者之间。
	 */
	clangArgs := []string{"-x", "c", "-", "-o", outputFile}
	clangArgs = append(clangArgs, optLevel)
	/*
	 * LTO（链接期优化）：多 TU 拆分把每个函数编成独立 .c/.o，无 LTO 时
	 * clang/gcc 无法跨 TU 内联，O(n²) 循环里每次迭代都会 call 热点小函数
	 * （实测 spectralnorm 的 evalA 被调约 6 亿次，6.92s vs 1.36s，约 5× 退化）。
	 * -flto 让链接期把各 TU 的 IR 合并后统一优化、内联，消除跨 TU 调用开销。
	 * compileArgsForTU 会继承除 -o 外的全部 flags，因此分片编译与最终链接
	 * 都带 -flto，两端一致（只有一端带会导致 LTO 不生效或链接报 bitcode 不匹配）。
	 * 关闭条件：--no-lto 显式关闭，或 debug 模式（--debug/-O0，避免优化干扰行号）。
	 */
	if ltoEnabled(cfg) {
		clangArgs = append(clangArgs, "-flto")
	}
	// 编译速度优化：使用管道而非临时文件，减少 I/O 开销
	clangArgs = append(clangArgs, "-pipe")
	// 调试符号：--debug 启用 DWARF 生成
	if cfg != nil && cfg.Debug {
		clangArgs = append(clangArgs, "-g")
		if cfg.DebugLevel == "full" {
			clangArgs = append(clangArgs, "-gdwarf-4")
		}
	}
	clangArgs = append(clangArgs, "-I", workDir)
	// §1.3-4：生成 TU 与 pkglib/std 目标文件必须使用同一 ABI 目标，
	// 否则 long/size_t/uintptr_t 宽度在两个阶段静默分叉。
	if tt := effectiveTargetTriple(cfg); tt != "" {
		clangArgs = append(clangArgs, "--target="+tt)
	}
	clangArgs = append(clangArgs, tuSemanticCFlags...)
	// 语义宏（与 std .o / runtime .o 共用同一份定义，杜绝口径分叉）
	clangArgs = append(clangArgs, semanticDefines...)
	// 链接器优化：Windows 强制 lld（MSVC ABI 兼容性）；Linux/macOS 优先 lld（更快），不可用时回退默认
	// 例外：gcc 家族 + -flto 时不得启用 lld —— gcc 13 的 LTO 插件与 ld.lld 协作有缺陷，
	// 链接会报 "undefined symbol: main"（实测 gcc+flto+默认 bfd 正常，clang+flto+lld 正常）。
	// 此时回退到 gcc 默认链接器（bfd/gold），保证 -cc gcc 与 LTO 可以共存。
	gccLTO := skipLLDForGCCLTO(ccProbe.family, cfg)
	if runtime.GOOS == "windows" {
		if !gccLTO {
			clangArgs = append(clangArgs, "-fuse-ld=lld")
		}
		/*
		 * Windows 栈探测阈值：**必须保留 clang 的默认值（4096），不要抬高。**
		 *
		 * 这里原来写的是 -mstack-probe-size=2147483647，理由是
		 * 「避免 ld.lld 报 undefined symbol: __chkstk」。那个理由在
		 * 本机并不成立（实测 lld 能正常解析 __chkstk），而代价是真实的：
		 *
		 * -mstack-probe-size=N 的语义是「帧小于 N 就不生成栈探测」。
		 * 抬到极大值等于对**所有**函数关掉栈探测。局部数组一大，
		 * 分配落在从未触碰过的栈区，会直接跨过保护页 —— 静默破坏内存，
		 * 不是报错。实测：
		 *
		 *     probe=4096（默认）    -> exit 0
		 *     probe=65536          -> 0xC0000005
		 *     probe=1048576        -> 0xC0000005
		 *     probe=2147483647     -> 0xC0000005
		 *
		 * 触发用例是普通到不能再普通的代码：
		 *
		 *     fn main() -> i32 {
		 *         [4000]i64 big;    // 32KB 局部数组
		 *         ...
		 *     }
		 *
		 * 16KB（[2000]i64）正常，32KB（[4000]i64）段错误。
		 * 「栈充足所以安全」这个假设只对内核的小栈帧成立，
		 * 对用户代码不成立 —— 而用户代码才是会写大数组的那一方。
		 */
	} else if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		// 检测 lld 是否可用，可用则使用（比默认 ld 快 2-5 倍）；gcc+LTO 例外见上
		if !gccLTO {
			if _, err := exec.LookPath("ld.lld"); err == nil {
				clangArgs = append(clangArgs, "-fuse-ld=lld")
			}
		}
	}
	if poolCapacity > 0 {
		clangArgs = append(clangArgs, fmt.Sprintf("-DKMM_V4_POOL_SIZE=%d", poolCapacity))
	}
	for _, p := range validSrcPaths {
		clangArgs = append(clangArgs, "-I", p)
	}
	for _, p := range validStdPaths {
		clangArgs = append(clangArgs, "-I", p)
	}
	for _, p := range validFreePaths {
		clangArgs = append(clangArgs, "-I", p)
	}
	/*
	 * 多 TU 并行编译（.kl import 拆分）。
	 *
	 * 触发条件由调用方（concurrentCompile）决定：tuDir 非空即本次构建已按
	 * 多 TU 落盘，且非裸机/非用户态（这两条路径的入口与链接方式完全不同，
	 * 见 compileBootKernel / compileUserProgram，多 TU 暂不覆盖）。
	 *
	 * 失败策略：任何一步失败都直接返回错误，不静默回退 —— 回退到单 TU
	 * 意味着用户以为走的是新路径、实际跑的是旧路径，这种"看起来成功"
	 * 比报错更难排查。
	 */

	/*
	 * PCH：按编译器家族复用上面生成的 kaula.h.gch。
	 *
	 * 原先这里是注释掉的（"暂时禁用 PCH 以调试崩溃问题"），只留一个 -I
	 * objectCacheDir 试图让 clang 自动命中——这不成立：gch 自动查找要求
	 * 文件名与 #include 的字面量严格对应（"kaula.h.gch" 对应 #include
	 * "kaula.h"），而源码里写的是 "kaula.h"，include 路径里却只有
	 * std-objects 目录下的 gch，clang 根本不会去那里找。
	 *
	 * 单 TU 下这点开销只是十几毫秒；多 TU 要乘 TU 数：40 个 TU 各解析一遍
	 * kaula.h，实测每个 TU 因此多花 ~40ms，并行也压不下去。
	 *
	 * 安全性：pchUsable 只在 stamp 判活通过时才为真（编译器身份 / 优化级 /
	 * 语义参数 / 全部 .h 内容，见 pchStampValue）；否则退回正常头文件解析。
	 *
	 * 家族分派（pchConsumeFlags）：
	 *   clang: -include-pch <gch> —— 显式点名，与源码里的 #include "kaula.h"
	 *          并存是 clang 支持的用法（对应头文件已在 PCH 里，后续 #include
	 *          会被跳过）。
	 *   gcc:   -I <gch 所在目录>，且必须插在**其它 -I 之前**。GCC 没有
	 *          -include-pch；它的 PCH 查找随 #include 的搜索路径逐目录进行
	 *          （每目录先找 kaula.h.gch）。生成 TU 的 C 来自 stdin，"文件
	 *          所在目录"不存在，-I 顺序即查找顺序，缓存目录排第一才命得中。
	 *          语义失效时 GCC 静默跳过 .gch 按普通头继续编，不会打挂构建。
	 *
	 * 注意 std .o / runtime .o 不走这里：那些 .c 位于 src/ 或 std/<模块>/
	 * 下，quoted #include "kaula.h" 先命中所在目录的真身，-I 顺序对它们
	 * 无意义（PCH 对模块 .o 的加速要靠显式 -include，那是另一处决策）。
	 */
	if pchUsable {
		/*
		 * 必须插在输入（"-"）**之前**：-include-pch 与 -include/-I 一样是
		 * 驱动层选项，一旦出现在输入之后，clang 会把它当成追加的输入参数处理
		 * 并报 "fatal error: '-pch <path>' file not found"（把选项名当文件名）。
		 * clangArgs 的第 0..4 项是 "-x c - -o <out>"，不能把 PCH 塞进去，
		 * 只能在这里重建前缀。
		 */
		pchPrefix := append([]string{"-x", "c"}, pchConsumeFlags(ccProbe.family, pchPath)...)
		pchPrefix = append(pchPrefix, "-", "-o", outputFile)
		clangArgs = append(pchPrefix, clangArgs[5:]...)
	}

	// 自动解析模块传递依赖（读取 dependencies.json 递归展开）
	usedModules = resolveModuleDependencies(usedModules, validStdPaths, validFreePaths)

	// 预编译 std 模块为 .o 对象文件（增量编译缓存）
	// objectCacheDir 已在 PCH 阶段提前创建

	// 收集所有需要编译的 std / freestanding 模块 .c 文件
	type moduleSource struct {
		cPath        string
		objPath      string
		needsRebuild bool
		// stampSrc 是指纹/缓存判据的“源文件”（空 = 用 cPath）。
		// 自举模块的 cPath 是由 .kl 生成的产物，判据必须是 .kl 本身：
		// 否则上一轮生成的 C 决定指纹，改 .kl 会被静默忽略。
		stampSrc string
	}
	var moduleSources []moduleSource

	for _, moduleName := range usedModules {
		moduleDirName := moduleName
		isFreeModule := false
		if len(moduleDirName) > 13 && moduleDirName[:13] == "freestanding." {
			isFreeModule = true
			moduleDirName = moduleDirName[13:]
		}
		if len(moduleDirName) > 4 && moduleDirName[:4] == "std/" {
			moduleDirName = moduleDirName[4:]
		}
		if len(moduleDirName) > 4 && moduleDirName[:4] == "std." {
			moduleDirName = moduleDirName[4:]
		}
		moduleDirName = strings.ReplaceAll(moduleDirName, ".", "/")

		// 裸机模式只用 freestanding 模块，std.* 一律不编译不链接。
		//
		// std 模块是托管代码：std/concurrent 要 <sys/types.h>，std/io 要 <stdio.h>，
		// std/web 要 socket 头 —— 交叉到 *-none-elf 后宿主 SDK 根本不在搜索路径里，
		// 编译期就报 "'sys/types.h' file not found"。就算能编过，产物也是调用 libc
		// 的托管代码，链进裸机 ELF 没有意义（链接期必然缺一堆 libc 符号）。
		// freestanding 库本身由 runtime unity TU 一次编译全部 5 个模块（见下），
		// 这里跳过 std 模块不会削弱对 freestanding 库的编译校验。
		if isFreestanding && !isFreeModule {
			if verboseMode {
				fmt.Printf("[Compile] freestanding: skipping hosted std module %s\n", moduleName)
			}
			continue
		}

		// freestanding 模块在 freestanding 库目录中查找，std 模块在 stdlib 目录中查找
		searchPaths := validStdPaths
		if isFreeModule {
			searchPaths = validFreePaths
		}
		for _, stdPath := range searchPaths {
			moduleDir := filepath.Join(stdPath, moduleDirName)
			if _, err := os.Stat(moduleDir); err == nil {
				// 自举模块：目录内存在 <dir>.kl（std/bitset/bitset.kl 等）时，
				// 以它生成的 C 代替该目录全部 .c —— 标准库只剩一套实现，
				// 不再依赖「同名 C 与 .kl 两个实现永远保持同步」。
				if klPath := stdBootstrapKLPath(moduleDir); klPath != "" {
					base := filepath.Base(moduleDir)
					objName := moduleDirName + "_" + base + ".o"
					if isFreeModule {
						objName = "fs_" + objName
					}
					objFullPath := filepath.Join(objectCacheDir, objName)
					bootStamp := moduleObjectStamp(compilerCmd, compilerPrefix, optLevel, klPath, moduleSemanticDefines, cfgCFlags(cfg), isFreestanding, bootArchArgs(cfg)...)
					needsRebuild := true
					if kInfo, kErr := os.Stat(klPath); kErr == nil {
						if oInfo, oErr := os.Stat(objFullPath); oErr == nil &&
							!oInfo.ModTime().Before(kInfo.ModTime()) &&
							objectStampMatches(objFullPath, bootStamp) {
							needsRebuild = false
						}
					}
					cPath := klPath
					if needsRebuild {
						cCode, gErr := compileStdBootstrapModuleToC(klPath, stdlibConfig, cfg)
						if gErr != nil {
							return fmt.Errorf("std 自举模块 %s 生成 C 失败: %w", klPath, gErr)
						}
						genPath := objFullPath + ".klgen.c"
						if old, rErr := os.ReadFile(genPath); rErr != nil || string(old) != cCode {
							if wErr := os.WriteFile(genPath, []byte(cCode), 0644); wErr != nil {
								return fmt.Errorf("写入自举生成 C 失败 (%s): %w", genPath, wErr)
							}
						}
						cPath = genPath
					}
					moduleSources = append(moduleSources, moduleSource{
						cPath:        cPath,
						objPath:      objFullPath,
						needsRebuild: needsRebuild,
						stampSrc:     klPath,
					})
					continue
				}
				entries, _ := os.ReadDir(moduleDir)
				for _, entry := range entries {
					if !entry.IsDir() && filepath.Ext(entry.Name()) == ".c" {
						cFullPath := filepath.Join(moduleDir, entry.Name())
						objName := moduleDirName + "_" + strings.TrimSuffix(entry.Name(), ".c") + ".o"
						// freestanding 模块使用独立对象名，避免与同名 std 模块缓存冲突
						if isFreeModule {
							objName = "fs_" + objName
						}
						objFullPath := filepath.Join(objectCacheDir, objName)

						// 缓存判据 = mtime 新于源 + 编译指令指纹一致。
						// 只比 mtime 时，加了/改了 -D 的构建会复用上一轮的 .o
						// （跨 flag 串缓存），这正是两套 KMM 口径能长期并存的原因。
						needsRebuild := true
						cInfo, cErr := os.Stat(cFullPath)
						oInfo, oErr := os.Stat(objFullPath)
						if oErr == nil && cErr == nil {
							if oInfo.ModTime().After(cInfo.ModTime()) || oInfo.ModTime().Equal(cInfo.ModTime()) {
								needsRebuild = false
							}
						}
						if !needsRebuild && !objectStampMatches(objFullPath, moduleObjectStamp(compilerCmd, compilerPrefix, optLevel, cFullPath, moduleSemanticDefines, cfgCFlags(cfg), isFreestanding, bootArchArgs(cfg)...)) {
							needsRebuild = true
						}

						moduleSources = append(moduleSources, moduleSource{
							cPath:        cFullPath,
							objPath:      objFullPath,
							needsRebuild: needsRebuild,
						})
					}
				}
			}
		}
	}

	// 去重：searchPaths 可能包含同一实际目录的多个挂载路径，
	// 导致同一模块 .c 被重复加入。按 objPath 去重（objPath 基于模块名，与搜索路径无关）。
	seenObj := make(map[string]bool)
	var uniqueSources []moduleSource
	for _, ms := range moduleSources {
		if !seenObj[ms.objPath] {
			seenObj[ms.objPath] = true
			uniqueSources = append(uniqueSources, ms)
		}
	}
	moduleSources = uniqueSources

	// 预编译需要更新的 std 模块
	rebuildCount := 0
	for _, ms := range moduleSources {
		if ms.needsRebuild {
			rebuildCount++
		}
	}

	if rebuildCount > 0 {
		if verboseMode {
			fmt.Printf("[Compile] Pre-compiling %d std module(s)...\n", rebuildCount)
		}
		// 并行预编译
		var wg sync.WaitGroup
		sem := make(chan struct{}, runtime.NumCPU()) // 限制并发数
		var rebuildErrors []string
		var errMu sync.Mutex

		for _, ms := range moduleSources {
			if !ms.needsRebuild {
				continue
			}
			wg.Add(1)
			sem <- struct{}{}
			stampSrc := ms.stampSrc
			if stampSrc == "" {
				stampSrc = ms.cPath
			}
			go func(cPath, objPath, stampPath string) {
				defer wg.Done()
				defer func() { <-sem }()

				// 缓存目录是跨进程共享的。缓存刚失效时（本文件头刚改、目标指纹刚变），
				// N 个并行构建进程会同时重建全部 ~70 个 std 模块，也就是同一时刻
				// 有 N×70 个 clang 往同一个目录写。Windows 上偶发
				//     error: unable to open output file '<dir>/xxx.o': no such file or directory
				// 单独重跑又好了。这里做两件事把这一类瞬时失败吃掉：
				//   1) 每次编译前确保目录还在（开头只 MkdirAll 过一次）
				//   2) 失败后退避重试两次
				objStamp := moduleObjectStamp(compilerCmd, compilerPrefix, optLevel, stampPath, moduleSemanticDefines, cfgCFlags(cfg), isFreestanding, bootArchArgs(cfg)...)
				// 保留真正执行的最后一条命令，失败时原样打出来。
				// 这里不能再自己拼一个"看起来差不多"的命令：之前是
				// compilerCommand(cmd, "-c", optLevel, cPath, "-o", objPath)，
				// 把 -target / -ffreestanding / -D / -I 全丢了，
				// 排障时看到的命令与实际执行的不一致（裸机下甚至看不到
				// -target，会误判成"没传目标三元组"而白查一轮）。
				var ranCmd *exec.Cmd
				output, err := func() (string, error) {
					var lastOut string
					var lastErr error
					for attempt := 0; attempt < 3; attempt++ {
						if attempt > 0 {
							_ = os.MkdirAll(filepath.Dir(objPath), 0755)
							time.Sleep(time.Duration(attempt) * 150 * time.Millisecond)
						}
						cmd := compilerCommand(compilerCmd, append(compilerPrefix, "-c", optLevel, cPath, "-o", objPath)...)
						if runtime.GOOS == "windows" {
							cmd.Args = append(cmd.Args, "-mstack-probe-size=2147483647")
						}
						// 裸机：模块 .o 必须与最终链接同目标（机器类型 / 浮点 ABI /
						// 静态池宏）。少了 -target 就会编出 COFF 目标文件，链接 ELF 时报
						// "xxx.o is incompatible with elf_x86_64"。
						// 与指纹同源（bootArchArgs），避免"改了命令行忘了改指纹"。
						cmd.Args = append(cmd.Args, bootArchArgs(cfg)...)
						for _, flag := range cfgCFlags(cfg) {
							cmd.Args = append(cmd.Args, flag)
						}
						// 与生成 TU 完全同一组"语义宏"（-DKMM_THREAD_SAFETY_LEVEL=1、
						// 用户 -D、池容量、裸机 -target/-DKAULA_FREESTANDING/-DKMM_V4_STATIC_POOL）。
						// 缺了它们，-O0 构建出的 std .o 会从头文件推导出
						// KMM_THREAD_SAFETY_LEVEL=0，与生成 TU 的 1 并存两套口径。
						cmd.Args = append(cmd.Args, moduleSemanticDefines...)
						for _, p := range validSrcPaths {
							cmd.Args = append(cmd.Args, "-I", p)
						}
						for _, p := range validStdPaths {
							cmd.Args = append(cmd.Args, "-I", p)
						}
						for _, p := range validFreePaths {
							cmd.Args = append(cmd.Args, "-I", p)
						}
						// 裸机 libc 头替身（freestanding/include/）：与 clangArgs 组装处
						// 同一契约。缺了这一组，模块 .o 的 <stdint.h> / <stdio.h> 会
						// include 到 clang 资源头再 include_next 到宿主 glibc 头，
						// 裸机目标下必报 bits/libc-header-start.h not found。
						for _, p := range validCompatPaths {
							cmd.Args = append(cmd.Args, "-I", p)
						}
						if kaulaSrcPath != "" {
							cmd.Args = append(cmd.Args, "-I", objectCacheDir)
						}
						if poolCapacity > 0 {
							cmd.Args = append(cmd.Args, fmt.Sprintf("-DKMM_V4_POOL_SIZE=%d", poolCapacity))
						}
						lastOut, lastErr = compileToObjectAtomic(cmd, objPath)
						ranCmd = cmd
						if lastErr == nil {
							// 记下"这批宏编出来的"，下次改宏集就失配重编。
							writeObjectStamp(objPath, objStamp)
							return lastOut, nil
						}
					}
					return lastOut, lastErr
				}()
				if err != nil {
					errMu.Lock()
					// 含完整命令行 / cwd / 临时目录：std 模块是并发编译的，
					// 缺少上下文时"unable to make temporary file"这类报错无法定位
					rebuildErrors = append(rebuildErrors, formatCommandFailure(
						"  "+filepath.Base(cPath), ranCmd, err, []byte(output)))
					errMu.Unlock()
				}
			}(ms.cPath, ms.objPath, stampSrc)
		}
		wg.Wait()

		if len(rebuildErrors) > 0 {
			return fmt.Errorf("std module pre-compilation failed:\n%s", strings.Join(rebuildErrors, "\n"))
		}
		if verboseMode {
			fmt.Printf("[Compile] Std modules pre-compiled (%d updated, %d cached)\n", rebuildCount, len(moduleSources)-rebuildCount)
		}
	} else {
		if verboseMode {
			fmt.Printf("[Compile] All %d std modules cached, skipping pre-compilation\n", len(moduleSources))
		}
	}

	// 裸机模式：预先单独编译 freestanding runtime（5 模块 unity build）成 .o。
	//
	// 必须单独编译、且 freestanding 的 -I 排在 std 之前：
	// runtime 通过 #include "memory/memory.c" 等 unity-include freestanding 库，
	// 而生成代码那次调用的 -I 顺序是 src → std → freestanding，short 形式的 include
	// 会先命中 std/memory/memory.c（依赖 libc <string.h>，-nostdlib 下直接失败），
	// std/io/io.c 还会把 <stdio.h> 拉进来（hosted 语义，裸机不存在）。
	// boot 路径（compileBootKernel）本来就单独编译，顺序正确。
	//
	// 成功后 fsRuntimeCoversLib=true：下面的 moduleSources（fs_*.o）不再链接，
	// 否则同一批 fs_* 符号会被定义两次。
	if cfg != nil && cfg.Freestanding {
		// 裸机默认参数（如 riscv64 的 rv64gc/lp64d，见 archDefaultCFlags）
		clangArgs = append(clangArgs, archDefaultCFlags(resolveBootArch(cfg), cfg.CFlags)...)
		clangArgs = append(clangArgs, archCodeModel(resolveBootArch(cfg))...)
		runtimeSrc := filepath.Join(kaulaSrcPath, "kaula_freestanding_runtime.c")
		if _, err := os.Stat(runtimeSrc); err == nil {
			rtObj := filepath.Join(objectCacheDir, "kaula_fs_runtime.o")
			rtArgs := append([]string{}, compilerPrefix...)
			rtArgs = append(rtArgs, "-c", optLevel, "-ffreestanding", "-nostdlib", "-nostdlibinc", "-fno-pic")
			// 与最终链接同目标：机器类型 / 浮点 ABI 必须一致（-target 在 bootArchArgs 内）
			rtArgs = append(rtArgs, bootArchArgs(cfg)...)
			for _, p := range validSrcPaths {
				rtArgs = append(rtArgs, "-I", p)
			}
			// 关键：freestanding 目录必须排在 std 之前
			for _, p := range validFreePaths {
				rtArgs = append(rtArgs, "-I", p)
			}
			for _, p := range validStdPaths {
				rtArgs = append(rtArgs, "-I", p)
			}
			if poolCapacity > 0 {
				rtArgs = append(rtArgs, fmt.Sprintf("-DKMM_V4_POOL_SIZE=%d", poolCapacity))
			}
			for _, flag := range cfgCFlags(cfg) {
				rtArgs = append(rtArgs, flag)
			}
			// 语义宏与托管路径同源（含 -DKAULA_FREESTANDING / -DKMM_V4_STATIC_POOL /
			// -DKMM_THREAD_SAFETY_LEVEL=1 / 用户 -D / 池容量）。
			rtArgs = append(rtArgs, moduleSemanticDefines...)
			rtArgs = append(rtArgs, runtimeSrc, "-o", rtObj)
			if runtime.GOOS == "windows" {
				rtArgs = append(rtArgs, "-mstack-probe-size=2147483647")
			}
			if out, err := compileToObjectAtomic(compilerCommand(compilerCmd, rtArgs...), rtObj); err != nil {
				return fmt.Errorf("freestanding runtime compilation failed: %v\n%s", err, out)
			}
			fsRuntimeObj = rtObj
			fsRuntimeCoversLib = true
			if verboseMode {
				fmt.Printf("[Compile] Freestanding runtime -> %s\n", rtObj)
			}
		} else {
			return fmt.Errorf("freestanding runtime not found: %s\n"+
				"裸机模式需要 Kaula 源码布局（含 src/ 的完整安装），当前只找到头文件布局。\n"+
				"请设置 KAULA_HOME 指向仓库根目录，或在源码树内直接运行 kaulac。", runtimeSrc)
		}
	}

	// 非安装模式下需要链接的运行时对象（kmm_v4：KMM 分配器；allocator：fast_alloc 系列符号）
	// spend_call.o 按需链接：只有程序用了 spend 语法才加（见下方 UsesSpend 判断）。
	// 裸机模式用 _fs 后缀的独立产物：KMM 的静态池/无 libc 变体与托管版不是同一个 .o，
	// 共用缓存路径会互相覆盖（先编裸机再跑普通程序，就会链接到没有 calloc 的版本）。
	runtimeObjs := []string{"kmm_v4.o", "kmm5.o", "allocator.o"}
	if isFreestanding {
		// 裸机只需要 KMM（见下方循环的跳过逻辑）
		runtimeObjs = []string{"kmm_v4_fs.o"}
	}

	// 编译 KMM V4 runtime（src/kmm_scoped_allocator_v4.c）— std 模块依赖其符号
	// allocator.c（fast_alloc 系列）是 std.memory 的运行时依赖，始终链接。
	// spend_call.c（Spend/Call 强制消费流）按需链接：只有程序用了 spend 语法才编。
	if kaulaSrcPath != "" && !useInstalledLibraries {
		runtimeSources := []struct {
			cName string
			oName string
		}{
			{"kmm_scoped_allocator_v4.c", "kmm_v4.o"},
			{"kmm5.c", "kmm5.o"},
			{"allocator.c", "allocator.o"},
		}

		/*
		 * spend_call 按需链接：用户写了 spend 语法（数组模式消费）才需要
		 * spendable_create/add/call/destroy 这些符号。不用 spend 的程序
		 * 不应该带上这 ~5KB 的运行时代码。
		 */
		if codegen.UsesSpend() {
			runtimeSources = append(runtimeSources, struct{ cName, oName string }{
				"spend_call.c", "spend_call.o",
			})
			runtimeObjs = append(runtimeObjs, "spend_call.o")
			if verboseMode {
				fmt.Println("[Compile] spend_call: 程序使用了 spend 语法，链接消费流运行时")
			}
		}

		/*
		 * 并发内核：只有程序里真的用了 conc fn / spawn 才编。
		 *
		 * 这是设计说明书 §2.7 推论二的实现：
		 * 无人使用 spawn 时，调度器代码一个字节都不进最终二进制 ——
		 * 对裸机与嵌入式是硬需求，不是优化项。
		 */
		if codegen.UsesConcurrency() {
			for _, name := range []string{
				"kaula_conc_io_primitives", "kaula_conc_io_backend",
				"kaula_conc_task", "kaula_conc_epoch", "kaula_conc_completion",
				"kaula_conc_budget", "kaula_conc_metrics", "kaula_conc_worker",
				"kaula_conc_scheduler", "kaula_conc_iodriver",
				"kaula_conc_block_lane", "kaula_conc_evict", "kaula_conc",
			} {
				runtimeSources = append(runtimeSources, struct{ cName, oName string }{
					"concurrency/" + name + ".c", "conc_" + name + ".o",
				})
				/*
				 * 必须同时登记到链接列表。
				 * 只加进编译列表是不够的 —— 那样会编出 .o 但不链接，
				 * 表现为 "undefined symbol: kaula_spawn" 这类链接错误，
				 * 而 C 编译阶段完全通过，排查方向会被误导到代码生成上。
				 */
				runtimeObjs = append(runtimeObjs, "conc_"+name+".o")
			}
			if verboseMode {
				fmt.Println("[Compile] 并发内核: 程序使用了 conc fn / spawn，编译并链接调度器")
			}
		}

		// 运行时组件缓存版本标识（RUNTIME-STAMP.json）：
		// 记录 kaulac 版本 + 构建戳 + C 编译器 + 优化级别 + 目标三元组。
		// 编译器升级（任一变化）→ 标识不匹配 → 全部 runtime .o 强制重建，
		// 杜绝"编译器升级了、链接的还是旧运行时组件"。
		rtStampPath := filepath.Join(objectCacheDir, "RUNTIME-STAMP.json")
		rtStampValid := runtimeStampMatches(rtStampPath, compilerCmd, optLevel, cfg)

		for _, rs := range runtimeSources {
			// 裸机只需要 KMM 分配器：spend_call.c / allocator.c 依赖 libc
			//（fwrite/abort），在 -nostdlib 下必然编译失败 —— boot 路径同样不编它们。
			if isFreestanding && rs.cName != "kmm_scoped_allocator_v4.c" {
				continue
			}
			oName := rs.oName
			if isFreestanding {
				oName = strings.TrimSuffix(rs.oName, ".o") + "_fs.o"
			}
			rsSrc := filepath.Join(kaulaSrcPath, rs.cName)
			rsObj := filepath.Join(objectCacheDir, oName)
			needsRebuild := true
			if cInfo, cErr := os.Stat(rsSrc); cErr == nil {
				if oInfo, oErr := os.Stat(rsObj); oErr == nil {
					if oInfo.ModTime().After(cInfo.ModTime()) || oInfo.ModTime().Equal(cInfo.ModTime()) {
						needsRebuild = false
					}
				}
			}
			if !needsRebuild && !objectStampMatches(rsObj, runtimeObjectStamp(compilerCmd, compilerPrefix, optLevel, rsSrc, moduleSemanticDefines, cfgCFlags(cfg), isFreestanding, bootArchArgs(cfg)...)) {
				needsRebuild = true
			}
			if !needsRebuild && !rtStampValid {
				needsRebuild = true
			}
			if needsRebuild {
				rsCmd := compilerCommand(compilerCmd, append(compilerPrefix, "-c", optLevel, rsSrc, "-o", rsObj)...)
				if runtime.GOOS == "windows" {
					rsCmd.Args = append(rsCmd.Args, "-mstack-probe-size=2147483647")
				}
				for _, p := range validSrcPaths {
					rsCmd.Args = append(rsCmd.Args, "-I", p)
				}
				for _, p := range validStdPaths {
					rsCmd.Args = append(rsCmd.Args, "-I", p)
				}
				for _, p := range validFreePaths {
					rsCmd.Args = append(rsCmd.Args, "-I", p)
				}
				if isFreestanding {
					// 静态池 + 无 libc + 同目标：与 boot 路径 (compileBootKernel 3.5) 保持一致。
					// bootArchArgs 含 -target：漏掉它，kmm_v4_fs.o 会按宿主默认三元组
					// （x86_64-linux-gnu）编，链接 aarch64/riscv64 时直接 incompatible。
					rsCmd.Args = append(rsCmd.Args, "-ffreestanding", "-nostdlib", "-nostdlibinc", "-fno-pic")
					rsCmd.Args = append(rsCmd.Args, bootArchArgs(cfg)...)
				}
				for _, flag := range cfgCFlags(cfg) {
					rsCmd.Args = append(rsCmd.Args, flag)
				}
				// 与生成 TU / std .o 同一组语义宏：
				// KMM 分配器（g_kmm_v4_offset 等）的类型与 inline 副本必须同口径，
				// 否则 -O0 构建下生成 TU（level 1）与 runtime .o（推导 level 0）分叉。
				rsCmd.Args = append(rsCmd.Args, moduleSemanticDefines...)
				if output, err := compileToObjectAtomic(rsCmd, rsObj); err != nil {
					fmt.Printf("[Compile] Warning: %s compilation failed: %v\n%s\n", oName, err, output)
				} else {
					writeObjectStamp(rsObj, runtimeObjectStamp(compilerCmd, compilerPrefix, optLevel, rsSrc, moduleSemanticDefines, cfgCFlags(cfg), isFreestanding, bootArchArgs(cfg)...))
					fmt.Printf("[Compile] %s compiled\n", oName)
				}
			}

			// 运行时组件全部就绪后写新版本标识
			writeRuntimeStamp(rtStampPath, compilerCmd, optLevel, cfg)
		}
	}

	// 使用预编译的 .o 文件链接，而不是重新编译 .c 文件
	// 注意：必须在 .o 文件前用 -x none 重置语言类型，否则前面的 -x c 会让 clang 把 .o 当作 C 源码
	// 安装模式下 std/freestanding 模块符号已在 kaula_std.lib / kaula_freestanding.lib 中，
	// 不再单独链接 .o，否则与静态库中的同名符号产生 LNK2005 重复定义。
	// 裸机模式下在此链接 moduleSources（下方 else 分支仅处理非裸机）
	directLink := isFreestanding && cfg.Boot == "" // 裸机无 boot：走 ld.lld 直连，.o 不进 clangArgs
	if !directLink {
		if fsRuntimeCoversLib && fsRuntimeObj != "" {
			clangArgs = append(clangArgs, "-x", "none", fsRuntimeObj)
		} else if len(moduleSources) > 0 && !useInstalledLibraries && cfg != nil && cfg.Freestanding {
			clangArgs = append(clangArgs, "-x", "none")
			for _, ms := range moduleSources {
				clangArgs = append(clangArgs, ms.objPath)
			}
		}
		// KMM 分配器等运行时对象：托管模式在下方 std.lib 分支里链接，裸机模式必须在这里补上
		// （否则 g_kmm_v4_survivor / g_kmm_v4_scope_stack / g_kmm_v4_thread_heap 无定义）。
		if isFreestanding && !useInstalledLibraries {
			clangArgs = append(clangArgs, "-x", "none")
			for _, objName := range runtimeObjs {
				runtimeObj := filepath.Join(objectCacheDir, objName)
				if _, err := os.Stat(runtimeObj); err == nil {
					clangArgs = append(clangArgs, runtimeObj)
				}
			}
		}
	} else {
		// ld.lld 直连：收集要链的预编译对象
		if fsRuntimeCoversLib && fsRuntimeObj != "" {
			fsLinkObjs = append(fsLinkObjs, fsRuntimeObj)
		} else {
			for _, ms := range moduleSources {
				fsLinkObjs = append(fsLinkObjs, ms.objPath)
			}
		}
		for _, objName := range runtimeObjs {
			runtimeObj := filepath.Join(objectCacheDir, objName)
			if _, err := os.Stat(runtimeObj); err == nil {
				fsLinkObjs = append(fsLinkObjs, runtimeObj)
			}
		}
	}

	// pkglib 第三方库的 include 路径必须落在 `-x none` 标记之前：
	// 多 TU 构建按 `-x none` 把参数切分为编译段/链接段（multi_tu.go
	// splitLinkInputs），排在其后的 -I 只进链接命令行，不会传给各 TU 的
	// clang -c，第三方头（如 webview/core/include/webview.h）include 失败。
	// 实测事故：backend_smoke 多 TU 编译报 fatal error: 'webview/.../webview.h'
	// file not found，而单 TU 同参数正常（clang 的 -I 本身与位置无关）。
	pkgIncludeArgs := []string{}
	if stdlibConfig != nil && (cfg == nil || !cfg.Freestanding) {
		for _, lib := range stdlibConfig.ThirdParty {
			used := false
			for _, mod := range usedModules {
				if mod == lib.Name {
					used = true
					break
				}
			}
			if !used || lib.IncludePath == "" {
				continue
			}
			incPath := lib.IncludePath
			// 跨平台兼容：json 中记录的绝对路径在当前机器不存在时，
			// 回退到工作目录下的 pkglib 目录（与下方链接段逻辑一致）
			if _, err := os.Stat(incPath); err != nil {
				fallbackInc := filepath.Join(workDir, "pkglib")
				if _, fbErr := os.Stat(fallbackInc); fbErr == nil {
					incPath = fallbackInc
				}
			}
			pkgIncludeArgs = append(pkgIncludeArgs, "-I", incPath)
		}
	}

	// 合并所有 std .o 为单个 std.lib（减少链接器处理的文件数）
	// 裸机模式下跳过 std.lib（使用 -nostdlib，不需要标准库）
	// Windows 下直接链接 .o 文件，避免 llvm-lib 产生的 COFF 库损坏
	if cfg == nil || !cfg.Freestanding {
		// 第三方 include 先于 -x none：保证多 TU 切分后仍在编译段
		clangArgs = append(clangArgs, pkgIncludeArgs...)
		if useInstalledLibraries {
			clangArgs = append(clangArgs,
				"-x", "none",
				filepath.Join(installedRoot, "lib", stdLibraryName),
				filepath.Join(installedRoot, "lib", runtimeLibraryName),
			)
			if verboseMode {
				fmt.Printf("[Compile] Using installed static libraries: %s, %s\n", stdLibraryName, runtimeLibraryName)
			}
			// 使用 freestanding 模块时链接 libkaula_freestanding.a（安装模式下）
			for _, mod := range usedModules {
				if strings.HasPrefix(mod, "freestanding.") {
					freeLibPath := filepath.Join(installedRoot, "lib", "libkaula_freestanding.a")
					if runtime.GOOS == "windows" {
						freeLibPath = filepath.Join(installedRoot, "lib", "kaula_freestanding.lib")
					}
					if _, err := os.Stat(freeLibPath); err == nil {
						clangArgs = append(clangArgs, "-x", "none", freeLibPath)
						if verboseMode {
							fmt.Printf("[Compile] Linked installed freestanding library: %s\n", freeLibPath)
						}
					}
					break
				}
			}
		} else {
			// Windows 下直接链接所有 .o 文件，避免 llvm-lib 问题
			// 同样需要 -x none 重置语言：本分支可能在无 std 模块源（如仅用
			// 第三方库）时执行，此时前面的 -x c 会把 .o 当作 C 源码编译失败
			if verboseMode {
				fmt.Printf("[Compile] Linking %d .o files directly\n", len(moduleSources)+len(runtimeObjs))
			}
			clangArgs = append(clangArgs, "-x", "none")
			for _, ms := range moduleSources {
				clangArgs = append(clangArgs, ms.objPath)
			}
			for _, objName := range runtimeObjs {
				runtimeObj := filepath.Join(objectCacheDir, objName)
				if _, err := os.Stat(runtimeObj); err == nil {
					clangArgs = append(clangArgs, runtimeObj)
				}
			}
		}
	} // end if !cfg.Freestanding

	clangArgs = append(clangArgs, tuSemanticCFlags...)

	// 添加 Windows 系统库链接（裸机模式跳过）
	if runtime.GOOS == "windows" && (cfg == nil || !cfg.Freestanding) {
		clangArgs = append(clangArgs, "-lws2_32")
		clangArgs = append(clangArgs, "-lwininet")
		clangArgs = append(clangArgs, "-lgdi32")
		clangArgs = append(clangArgs, "-luser32")
		// winmm: timeBeginPeriod/timeEndPeriod。并发内核用它把系统时钟
		// 分辨率抬到 1ms —— 默认 15.625ms 的节拍会把所有亚毫秒超时
		// 抬成一个节拍，挂起往返多付约 20ms 固定税。
		clangArgs = append(clangArgs, "-lwinmm")
		clangArgs = append(clangArgs, "-ladvapi32")
	}

	// 非 Windows 平台链接 libm（pow/sqrt 等数学函数；Windows 在 CRT 中提供）
	if runtime.GOOS != "windows" && (cfg == nil || !cfg.Freestanding) {
		clangArgs = append(clangArgs, "-lm")
	}

	// 消费 pkglib 第三方库的 libraries/include_path/library_path 字段
	if stdlibConfig != nil {
		var extraLibs []string // 自动构建/桥接产生的额外链接库（如 stdc++）
		for _, lib := range stdlibConfig.ThirdParty {
			// 检查是否使用了此库（通过 usedModules）
			used := false
			for _, mod := range usedModules {
				if mod == lib.Name {
					used = true
					break
				}
			}
			if !used {
				continue
			}
			// 编译时显示第三方库版本（pkglib 配置的 "version" 字段，可为空）
			if lib.Version != "" {
				fmt.Printf("[Pkg] %s %s\n", lib.Name, lib.Version)
			}
			// 解析库目录（含回退），并支持按需自动构建（增强：从源码构建缺失/过期的静态库）
			libForce := cfg != nil && cfg.ForcePKG
			resolvedLibDir := lib.LibraryPath
			if resolvedLibDir == "" || !dirExists(resolvedLibDir) {
				fallbackDir := filepath.Join(workDir, "pkglib", lib.Name)
				if dirExists(fallbackDir) {
					resolvedLibDir = fallbackDir
				}
			}
			if resolvedLibDir != "" && (cfg == nil || !cfg.SkipAutoPkg) {
				// 先完整构建：库编译产物（lib<name>.a）优先就绪。
				// 构建只依赖源码扫描，无需函数签名；解析（提取调用签名、
				// 生成桥接）在后执行，避免"解析先行"在签名提取失败时
				// 连构建都被跳过。
				result, bErr := ensureLibrary(resolvedLibDir, libForce, effectiveTargetTriple(cfg))
				if bErr != nil {
					fmt.Printf("[Warn] Auto-build failed for %s: %v (continuing)\n", lib.Name, bErr)
				} else if result != nil && result.HasLibraries {
					// 构建产生的额外链接库（如 C++ 运行时 stdc++）稍后与 -L 一起追加，
					// 保证 -L 出现在 -l 之前（ld 按顺序解析搜索路径）
					for _, extra := range result.Libraries {
						already := false
						for _, l := range lib.Libraries {
							if l == extra {
								already = true
								break
							}
						}
						if !already {
							extraLibs = append(extraLibs, extra)
						}
					}
				}
				// 再解析：配置过期时重新分析（生成桥接/新签名），
				// 并合并旧配置里的人工库列表，
				// 避免重新分析丢掉人工链接项；缺失配置的库由导入阶段的按需分析自动处理。
				if stdlib.ConfigStale(resolvedLibDir, lib.Name) {
					fmt.Printf("[Info] Config for %s is stale, re-analyzing...\n", lib.Name)
					if aRes, aErr := stdlib.AnalyzePackage(resolvedLibDir); aErr == nil {
						// 合并旧配置的人工链接库/额外目录，防止自动分析丢项
						if merged, mErr := stdlib.MergeLibrariesInto(resolvedLibDir, aRes); mErr == nil {
							lib = *merged
						} else {
							fmt.Printf("[Warn] Merge config for %s failed: %v\n", lib.Name, mErr)
						}
					} else {
						fmt.Printf("[Warn] Re-analyze %s failed: %v\n", lib.Name, aErr)
					}
				}
			}
			// include 路径已在上方（-x none 之前）统一添加，保证多 TU
			// 切分后仍处于编译段；这里只负责 -L / -l 等链接段参数。
			// 添加库搜索路径
			if resolvedLibDir != "" {
				libPath := resolvedLibDir
				if _, err := os.Stat(libPath); err != nil {
					fallbackLib := filepath.Join(workDir, "pkglib", lib.Name)
					if _, fbErr := os.Stat(fallbackLib); fbErr == nil {
						libPath = fallbackLib
					}
				}
				clangArgs = append(clangArgs, "-L", libPath)
			}
			// 添加链接库（先追加构建产物产生的额外库，再追加配置声明的库）
			for _, extra := range extraLibs {
				clangArgs = append(clangArgs, "-l"+extra)
			}
			extraLibs = extraLibs[:0]
			for _, libName := range lib.Libraries {
				clangArgs = append(clangArgs, "-l"+libName)
			}
		}
	}

	// 添加用户自定义的 C 编译器参数
	if cfg != nil {
		for _, flag := range cfg.CFlags {
			clangArgs = append(clangArgs, flag)
		}
		for _, define := range cfg.CDefines {
			clangArgs = append(clangArgs, "-D"+define)
		}
		for _, lib := range cfg.CLibs {
			clangArgs = append(clangArgs, "-l"+lib)
		}

		// ====== 裸机/交叉编译模式 ======
		if cfg.Freestanding {
			clangArgs = append(clangArgs,
				"-ffreestanding",
				"-nostdlib",
				"-nostartfiles",
				"-DKMM_V4_STATIC_POOL",
				"-DKAULA_FREESTANDING",
			)
			// 目标三元组：未显式指定时按 boot 架构推导 <arch>-none-elf。
			// 不推导就会退回 clang 的宿主默认（Windows 上 = x86_64-pc-windows-msvc），
			// 产物是 PE、模块 .o 也是 COFF：既不能引导，也没法和交叉目标共用缓存。
			// 推导后 L2 那种"四架构各自零依赖 ELF"对非 boot 链路同样成立。
			clangArgs = append(clangArgs, "-target", effectiveTargetTriple(cfg))
			// 裸机 libc 头替身（freestanding/include）：std.* 的头文件仍会 include
			// <stdio.h> / <sys/types.h>，而交叉目标没有宿主 SDK。加在 -I 里即可
			// 压过系统头（-I 永远先于系统目录），托管模式不受影响。
			for _, p := range validCompatPaths {
				clangArgs = append(clangArgs, "-I", p)
			}
			// 裸机入口是 _kaula_entry（freestanding.c.tmpl），裸机 ELF 链接器不会
			// 自动找它，必须显式 -e。
			if cfg.Entry == "" {
				clangArgs = append(clangArgs, "-Wl,-e,_kaula_entry")
			}
		}
		if cfg.TargetTriple != "" {
			clangArgs = append(clangArgs, "-target", cfg.TargetTriple)
		}
		if cfg.LinkScript != "" {
			clangArgs = append(clangArgs, "-T", cfg.LinkScript)
		}
		if cfg.Entry != "" {
			clangArgs = append(clangArgs, "-e", cfg.Entry)
		}
		if cfg.OutputFormat != "" && cfg.OutputFormat != "elf" {
			switch cfg.OutputFormat {
			case "bin":
				// raw binary 输出：让链接器直接输出 binary 格式
				// 裸机内核、镜像文件常用格式
				clangArgs = append(clangArgs, "-Wl,--oformat=binary")
			case "obj":
				// 仅编译不链接，生成 .o 目标文件
				// 用于后续手工链接或集成到其他构建系统
				clangArgs = append(clangArgs, "-c")
				// obj 模式下不输出可执行文件，输出文件改为 .o 后缀
				// （由调用方通过 -o 控制，这里仅确保不链接）
			default:
				fmt.Printf("[Warning] Unknown output format: %s, using default (elf)\n", cfg.OutputFormat)
			}
		}
		// elf 格式：clang 默认行为，无需额外参数
	}

	// ccache 集成：使用 ccache 包装 clang（如果可用）
	mainArgs := append(compilerPrefix, clangArgs...)
	cmd := compilerCommand(compilerCmd, mainArgs...)

	// dry-run：调用方（多 TU 构建）只要这份参数拼装结果，不要真的编译。
	// 放在这里而不是另写一份拼装函数，是为了让多 TU 与单 TU 的 -I/-D/-O/
	// -target/库列表逐字相同——两份实现迟早会漂移，而漂移的后果（宏不一致
	// 导致链接期符号尺寸不匹配）离真正原因太远。
	if sink != nil {
		*sink = clangPlan{
			// 只带 clangArgs：命令名（Cmd）与紧跟其后的 Prefix 由 runMultiTU 拼回，
			// 这里再塞一份 compilerPrefix 会让编译器路径变成链接/编译的输入文件。
			Args:   append([]string(nil), clangArgs...),
			Cmd:    compilerCmd,
			Prefix: append([]string(nil), compilerPrefix...),
		}
		return nil
	}

	// 通过 stdin pipe 将 C 代码传递给 clang（内存编译，避免磁盘 I/O）
	cSource := cCodeInMemory
	if cSource == "" {
		data, err := os.ReadFile(cFile)
		if err != nil {
			return fmt.Errorf("failed to read C source file %s: %v", cFile, err)
		}
		cSource = string(data)
	}

	// 调试辅助：KAULA_DUMP_C=<path> 时把生成的 C 落盘。
	// 生成的 C 默认只经 stdin 传给 clang，崩溃类问题（access violation）没有任何
	// 可读现场，定位只能靠反复二分 .kl 源码。
	if dump := os.Getenv("KAULA_DUMP_C"); dump != "" {
		if err := os.WriteFile(dump, []byte(cSource), 0644); err != nil {
			fmt.Fprintf(os.Stderr, "[WARN] KAULA_DUMP_C 写入失败: %v\n", err)
		} else if verboseMode {
			fmt.Printf("[Compile] C source dumped: %s\n", dump)
		}
	}

	// 函数级增量缓存（Rust 式源码级缓存）：
	// ctx（类型/全局/前置声明）+ 逐函数片段各自编译成 .o，按内容哈希缓存，
	// 改一行只重编对应函数，其余片段复用缓存对象，最后统一链接。
	// 任一环节失败（跨 TU static 引用、罕见 C 形态等）整体回退下面的
	// 单 TU 路径——自愈，绝不牺牲正确性。
	if funcSplit != nil && funcSplit.Eligible && sink == nil && !isFreestanding && cfg.Boot == "" {
		if err := tryFuncObjectSplit(funcSplit, clangArgs,
			compilerCmd, compilerPrefix, outputFile, workDir, optLevel, poolCapacity, cfg, verboseMode); err == nil {
			return nil
		} else if verboseMode {
			fmt.Printf("[Incremental] 函数级缓存不可用，回退整 TU 编译：%v\n", err)
		}
	}

	// 裸机（无 boot）：clang 只负责编译成 .o，链接交给 ld.lld 直连。
	//
	// 不能走 clang 默认链接：交叉到 *-none-elf 时 clang 会挑 gcc 当链接驱动
	//（-### 里能看到 `"gcc" "-nostdlib" ... -fuse-ld=lld`），宿主机上没有交叉
	// gcc 就直接 "unable to execute command: program not executable"。
	// 直连 ld.lld 顺带保证产物零外部工具链依赖（与 boot 路径、L2 独立链接一致）。
	if isFreestanding && cfg.Boot == "" {
		return linkFreestandingDirectly(cfg, clangArgs, outputFile, cSource, usedModules, fsLinkObjs, compilerPrefix, compilerCmd)
	}

	cmd.Stdin = strings.NewReader(cSource)
	if verboseMode {
		fmt.Printf("[Compile] Clang: memory mode (stdin), %d bytes C code\n", len(cSource))
	}
	if verboseMode {
		fmt.Printf("[Compile] Used modules: %v\n", usedModules)
	}
	output, err := cmd.CombinedOutput()
	if err != nil {
		// 失败 C 源码落到已解析的可写目录（%TEMP% 不可写时 os.TempDir() 也会失败）
		failDir := compilerTempDir()
		if failDir == "" {
			failDir = os.TempDir()
		}
		failPath := filepath.Join(failDir, "kaula_gen_fail.c")
		os.WriteFile(failPath, []byte(cSource), 0644)
		// 诊断信息含完整命令行 / cwd / 临时目录，避免"unable to make temporary file"
		// 这类无定位信息的报错再次出现
		return fmt.Errorf("%s\n  C source: %s", formatCommandFailure("clang compilation failed", cmd, err, output), failPath)
	}
	if verboseMode {
		fmt.Printf("[Compile] Successfully compiled: %s\n", outputFile)
	}
	return nil
}

// runtimeHeaderDigestFromArgs 汇总被生成 TU 无条件包含的关键运行时头内容摘要。
// 函数级增量缓存的 ctxKey 此前只覆盖 ctx 源码与编译参数，不含被 #include 的
// 运行时头；改了 kaula_runtime.h / kmm_scoped_allocator_v4.h 后旧 ctx.o 会被直接
// 复用，导致头里的修复（如致命路径补 fflush）静默不生效。把头内容纳入 ctxKey 后，
// 任一关键头变更都会让 ctx.o 与全部函数对象失效重编。
// 按 -I 顺序取每个头的首个命中，与编译器搜索顺序一致。
func runtimeHeaderDigestFromArgs(workDir string, compileArgs []string) string {
	var incDirs []string
	for i := 0; i < len(compileArgs); i++ {
		if compileArgs[i] == "-I" && i+1 < len(compileArgs) {
			incDirs = append(incDirs, compileArgs[i+1])
			i++
		} else if strings.HasPrefix(compileArgs[i], "-I") && len(compileArgs[i]) > 2 {
			incDirs = append(incDirs, compileArgs[i][2:])
		}
	}
	h := sha256.New()
	for _, name := range []string{"kaula.h", "kaula_runtime.h", "kmm_scoped_allocator_v4.h"} {
		for _, dir := range incDirs {
			if !filepath.IsAbs(dir) {
				dir = filepath.Join(workDir, dir)
			}
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				continue
			}
			h.Write([]byte(name))
			h.Write([]byte{0})
			h.Write(data)
			break
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// tryFuncObjectSplit 函数级增量编译（Rust 式源码级缓存）：
//
//	split.Ctx       → ctx TU（includes/类型/前置声明/全局定义），按内容哈希缓存 ctx-<key>.o
//	split.Frags[*]  → 逐函数 TU（#include "ctx.h" + 函数定义），按
//	                  SHA256(片段 C + ctxKey) 缓存 frag-<name>-<key>.o
//	最后把 ctx.o + 全部片段 .o 交给 clang 链接（参数与单 TU 路径同源，
//	去掉 "-x c -" 输入前缀、换上对象文件清单）。
//
// 一行改动 → 只有该函数片段的哈希变化 → 仅重编该函数；类型/全局/签名
// 变化 → ctxKey 变化 → 全部函数对象失效（保守，正确性优先）。
// 编译器升级（compilerBuildStamp 变化）→ ctxKey 变化 → 全量失效，
// 不会复用旧编译器生成的对象。
//
// 任一步失败返回 error，调用方回退单 TU 路径（自愈）。
func tryFuncObjectSplit(split *cache.FuncSplit, clangArgs []string,
	compilerCmd string, compilerPrefix []string, outputFile, workDir, optLevel string,
	poolCapacity int, cfg *config.Config, verboseMode bool) error {

	// 片段/ctx 编译参数：从单 TU 链接参数里剥掉链接专属项
	//（输入 "-x c -"、-o、-Wl、库路径/库名、-x none 对象清单）。
	compileArgs := make([]string, 0, len(clangArgs))
	inNoneSection := false // "-x none" 之后是链接输入清单（.o/.a/库）
	for i := 0; i < len(clangArgs); {
		a := clangArgs[i]
		if a == "-" {
			// stdin 输入占位（单 TU 路径 "-x c -"，含 -include-pch 之后落位的形态）：
			// 片段/ctx 以真实文件为输入，占位一律丢弃
			i++
			continue
		}
		if a == "-x" && i+2 < len(clangArgs) && clangArgs[i+1] == "c" && clangArgs[i+2] == "-" {
			i += 3 // 跳过输入 "-x c -"
			continue
		}
		if a == "-o" {
			i += 2 // 丢掉 "-o <file>"，片段/链接各自给
			continue
		}
		if strings.HasPrefix(a, "-Wl,") {
			i++
			continue
		}
		if a == "-x" && i+1 < len(clangArgs) && clangArgs[i+1] == "none" {
			i += 2
			inNoneSection = true // 链接输入区开始：丢弃 .o/.a/库，保留其后的 -D/-f 旗标
			continue
		}
		if a == "-x" && i+1 < len(clangArgs) {
			i += 2 // 其余 -x <lang> 保留配对
			continue
		}
		if strings.HasPrefix(a, "-l") || strings.HasPrefix(a, "-L") {
			i++
			continue
		}
		if inNoneSection {
			// 链接输入清单：跳过对象/归档文件，其余（-D/-f 等编译旗标）保留
			if strings.HasSuffix(a, ".a") || strings.HasSuffix(a, ".o") ||
				strings.HasSuffix(a, ".lib") || strings.HasSuffix(a, ".so") ||
				filepath.IsAbs(a) {
				i++
				continue
			}
		}
		compileArgs = append(compileArgs, a)
		i++
	}
	incDir := filepath.Join(workDir, "cache", "incremental", cacheTargetKey(cfg, optLevel, poolCapacity))
	if err := os.MkdirAll(incDir, 0o755); err != nil {
		return err
	}

	// ctxKey：ctx.h + ctx.c 内容 + 编译器身份 + 编译参数。
	// 编译器升级（buildStamp 变化）→ ctxKey 变化 → 全部函数对象失效。
	// 注意必须剥离版本 banner（含 "Generated at" 时间戳）：banner 每次
	// 编译都不同，不剥离会让 ctxKey 每次都变，函数级缓存永远全量失效。
	ctxKeyPayload := stripGenBanner(split.CtxHeader) + "\x00" + stripGenBanner(split.Ctx) + "\x00" +
		compilerBuildStamp() + "\x00" + optLevel + "\x00" +
		compilerCmd + "\x00" + strings.Join(compileArgs, "\x00") + "\x00" +
		runtimeHeaderDigestFromArgs(workDir, compileArgs)
	ctxKey := cache.HashContent([]byte(ctxKeyPayload))

	ctxHeaderPath := filepath.Join(incDir, "ctx-"+ctxKey[:16]+".h")
	ctxSrcPath := filepath.Join(incDir, "ctx-"+ctxKey[:16]+".c")
	ctxObj := filepath.Join(incDir, "ctx-"+ctxKey[:16]+".o")

	if _, err := os.Stat(ctxObj); err != nil {
		if err := os.WriteFile(ctxHeaderPath, []byte(split.CtxHeader), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(ctxSrcPath, []byte(split.Ctx), 0o644); err != nil {
			return err
		}
		ctxCmd := compilerCommand(compilerCmd, append(compilerPrefix,
			append(append([]string{}, compileArgs...), "-c", ctxSrcPath, "-o", ctxObj)...)...)
		ctxCmd.Dir = workDir
		if out, err := compileToObjectAtomic(ctxCmd, ctxObj); err != nil {
			if os.Getenv("KAULA_DEBUG_INCR") != "" {
				fmt.Fprintf(os.Stderr, "[INCR-DEBUG] compileArgs: %v\n", compileArgs)
			}
			return fmt.Errorf("ctx 对象编译失败: %w\n%s", err, out)
		}
		if verboseMode {
			fmt.Printf("[Incremental] ctx 编译: %s\n", filepath.Base(ctxObj))
		}
	} else if verboseMode {
		fmt.Printf("[Incremental] ctx 复用: %s\n", filepath.Base(ctxObj))
	}

	// 用户显式指定 strict-aliasing 相关旗标时，尊重用户意图，跳过自动开关。
	userControlsAliasing := false
	for _, f := range cfgCFlags(cfg) {
		if f == "-fstrict-aliasing" || f == "-fno-strict-aliasing" {
			userControlsAliasing = true
			break
		}
	}
	tasks := make([]fragBuildTask, 0, len(split.Frags))
	existingObjs := readExistingObjectNames(incDir)
	toCompile := 0
	for _, frag := range split.Frags {
		fKey := cache.HashContent([]byte(frag.Code + "\x00" + ctxKey))
		objPath := filepath.Join(incDir, fmt.Sprintf("frag-%s-%s.o", frag.Name, fKey[:16]))
		fragPath := filepath.Join(incDir, fmt.Sprintf("frag-%s-%s.c", frag.Name, fKey[:16]))
		if existingObjs[filepath.Base(objPath)] {
			tasks = append(tasks, fragBuildTask{
				Name:    frag.Name,
				ObjPath: objPath,
				Reused:  true,
			})
			continue
		}
		toCompile++
		// 无 pun cast 的函数（NeedsNoStrictAliasing=false）不再追加
		// -fno-strict-aliasing，让 gcc/clang 默认 strict aliasing 生效，
		// 纯数值函数可追平手写 C。有 pun 或用户显式控制的 frag 保持原样。
		fragArgs := compileArgs
		if !userControlsAliasing && !frag.NeedsNoStrictAliasing {
			fragArgs = removeFlag(compileArgs, "-fno-strict-aliasing")
		}
		fragCmdArgs := append([]string{}, fragArgs...)
		fragCmdArgs = append(fragCmdArgs, "-c", fragPath, "-o", objPath)
		tasks = append(tasks, fragBuildTask{
			Name:     frag.Name,
			ObjPath:  objPath,
			FragPath: fragPath,
			FragSrc:  "#include \"" + ctxHeaderPath + "\"\n\n" + frag.Code,
			Args:     fragCmdArgs,
			Dir:      workDir,
			Compiler: compilerCmd,
			Prefix:   compilerPrefix,
		})
	}
	fragObjs, fragLogs, compiled, reused, fragErr := compileFragObjects(tasks, tuWorkers(toCompile), verboseMode, nil)
	if fragErr != nil {
		return fragErr
	}
	if verboseMode {
		// 日志按 frag 顺序一次性输出，与 worker 完成顺序无关。
		for _, line := range fragLogs {
			fmt.Print(line)
		}
	}

	// 链接：对象清单替换单 TU 的 "-x c -" 输入，其余参数与单 TU 完全同源
	//（"-o <out>"、优化/目标/语义宏、-x none 库清单）。
	if verboseMode {
		fmt.Printf("[Incremental] 链接 %d 个对象（复用 %d，编译 %d）\n",
			len(fragObjs)+1, reused, compiled)
	}
	linkArgs := append([]string{}, compilerPrefix...)
	linkArgs = append(linkArgs, ctxObj)
	linkArgs = append(linkArgs, fragObjs...)
	// 尾部参数过滤：stdin 占位 "-"、C 输入 "-x c"、"-include-pch <pch>"
	// 都是编译期概念，链接阶段没有 C 输入，保留会让 clang 报
	// "-E or -x required when input is from standard input"。
	// 注意不能硬编码从 index 3 起步：gcc 的 PCH 消费形态会插入
	// "-I <gch 目录>"（见 pchConsumeFlags），把 "-x c" 与 "-" 撑开，
	// 硬编码偏移会把 gch 目录当成链接输入（ld 报 file format not recognized）。
	for i := 0; i < len(clangArgs); i++ {
		a := clangArgs[i]
		if a == "-" {
			continue
		}
		if a == "-x" && i+1 < len(clangArgs) && clangArgs[i+1] == "c" {
			i++ // 连同语言标记 "c" 一起丢弃（后面的输入 "-" 交给下一轮跳过）
			continue
		}
		if a == "-include-pch" {
			i++ // 连同 pch 路径一起丢弃
			continue
		}
		linkArgs = append(linkArgs, a)
	}
	linkCmd := compilerCommand(compilerCmd, linkArgs...)
	linkCmd.Dir = workDir
	if out, err := linkCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("函数级链接失败: %w\n%s", err, out)
	}
	return nil
}

// stripGenBanner 剥离生成 C 头部的版本 banner 注释块
// （"/* Generated by kaulac ... */"）。banner 携带每次编译的时间戳，
// 参与缓存键哈希会让函数级缓存永久失效。
func stripGenBanner(code string) string {
	if !strings.HasPrefix(code, "/*\n * Generated by kaulac") {
		return code
	}
	idx := strings.Index(code, " */\n")
	if idx < 0 {
		return code
	}
	return code[idx+len(" */\n"):]
}

// linkFreestandingDirectly 裸机（无 boot）链接：clang -c → ld.lld。
// 见调用处注释：clang 交叉链接需要 gcc 驱动，宿主机上没有。
func linkFreestandingDirectly(cfg *config.Config, clangArgs []string, outputFile, cSource string,
	usedModules []string, fsObjs []string, compilerPrefix []string, compilerCmd string) error {

	ldPath, err := exec.LookPath("ld.lld")
	if err != nil {
		return fmt.Errorf("ld.lld not found in PATH (required for freestanding linking)")
	}

	// 1) clang -c：把 clangArgs 里的链接相关参数剥掉，只留编译参数
	objFile := strings.TrimSuffix(outputFile, filepath.Ext(outputFile)) + ".o"
	compileArgs := append([]string{}, clangArgs...)
	filtered := make([]string, 0, len(compileArgs))
	for i := 0; i < len(compileArgs); i++ {
		a := compileArgs[i]
		switch {
		case a == "-o":
			i++ // 丢掉 "-o <file>"，下面自己给
			continue
		case strings.HasPrefix(a, "-Wl,"):
			continue
		case a == "-x" && i+1 < len(compileArgs) && compileArgs[i+1] == "none":
			i++ // 丢掉 "-x none <obj...>"：那些 .o 由下面的链接步骤处理
			continue
		case strings.HasSuffix(a, ".o") && filepath.IsAbs(a):
			continue
		}
		filtered = append(filtered, a)
	}
	// clangArgs 以 "-x c -" 开头（源码走 stdin）：filtered 里已保留那个 "-"，
	// 这里只补 -c 与输出，不要再加第二个输入（会变成"multiple output files"）
	ccArgs := append(compilerPrefix, filtered...)
	ccArgs = append(ccArgs, "-c", "-o", objFile)
	ccCmd := compilerCommand(compilerCmd, ccArgs...)
	ccCmd.Stdin = strings.NewReader(cSource)
	if verboseMode {
		fmt.Printf("[Compile] Clang: freestanding -c, %d bytes C code\n", len(cSource))
		fmt.Printf("[Compile] Used modules: %v\n", usedModules)
	}
	if out, err := ccCmd.CombinedOutput(); err != nil {
		failDir := compilerTempDir()
		if failDir == "" {
			failDir = os.TempDir()
		}
		failPath := filepath.Join(failDir, "kaula_gen_fail.c")
		os.WriteFile(failPath, []byte(cSource), 0644)
		return fmt.Errorf("%s\n  C source: %s", formatCommandFailure("freestanding C compilation failed", ccCmd, err, out), failPath)
	}

	// 2) ld.lld 链接
	linkArgs := []string{"-e", "_kaula_entry", "--gc-sections", "-o", outputFile}
	if cfg.Entry != "" {
		linkArgs = []string{"-e", cfg.Entry, "--gc-sections", "-o", outputFile}
	}
	if cfg.LinkScript != "" {
		linkArgs = append(linkArgs, "-T", cfg.LinkScript)
	}
	if cfg.OutputFormat == "bin" {
		linkArgs = append(linkArgs, "--oformat=binary")
	}
	linkArgs = append(linkArgs, objFile)
	// 预编译好的裸机对象：freestanding runtime（5 模块 unity build）+ KMM 分配器
	linkArgs = append(linkArgs, fsObjs...)
	for _, extra := range cfg.CLibs {
		linkArgs = append(linkArgs, "-l"+extra)
	}
	ldCmd := compilerCommand(ldPath, linkArgs...)
	if verboseMode {
		fmt.Printf("[Compile] ld.lld: %s\n", outputFile)
	}
	if out, err := ldCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s", formatCommandFailure("freestanding linking failed", ldCmd, err, out))
	}
	if verboseMode {
		fmt.Printf("[Compile] Successfully linked: %s\n", outputFile)
	}
	return nil
}

func installedLibraryNames() (string, string) {
	if runtime.GOOS == "windows" {
		return "kaula_std.lib", "kaula_runtime.lib"
	}
	return "libkaula_std.a", "libkaula_runtime.a"
}

// findPkglibPath 查找 pkglib 目录路径（prefer 优先：--pkglib 命令行指定的目录）
func findPkglibPath(prefer string) string {
	if prefer != "" {
		if info, err := os.Stat(prefer); err == nil && info.IsDir() {
			absPath, _ := filepath.Abs(prefer)
			return absPath
		}
	}
	// 1. KAULA_HOME 环境变量
	if envHome := os.Getenv("KAULA_HOME"); envHome != "" {
		p := filepath.Join(envHome, "pkglib")
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			absPath, _ := filepath.Abs(p)
			return absPath
		}
	}

	// 2. 可执行文件路径
	if exePath, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(filepath.Clean(exePath))
		candidates := []string{
			filepath.Join(exeDir, "pkglib"),
			filepath.Join(exeDir, "..", "pkglib"),
			filepath.Join(exeDir, "..", "..", "pkglib"),
		}
		for _, p := range candidates {
			if info, err := os.Stat(p); err == nil && info.IsDir() {
				absPath, _ := filepath.Abs(p)
				return absPath
			}
		}
	}

	// 3. 工作目录
	cwd, _ := os.Getwd()
	candidates := []string{
		filepath.Join(cwd, "pkglib"),
		filepath.Join(cwd, "..", "pkglib"),
		"pkglib",
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			absPath, _ := filepath.Abs(p)
			return absPath
		}
	}
	return ""
}

func printUsage(exe string) {
	fmt.Printf("Usage: %s [options] <input file>\n\n", exe)
	fmt.Printf("Options:\n")
	fmt.Printf("  --version               显示编译器版本并退出 (版本号来源 version.json)\n")
	fmt.Printf("  --init                  生成默认 kaula.json 配置文件\n")
	fmt.Printf("  --clean-cache           清理过期缓存 (7 天以上)\n")
	fmt.Printf("  --purge-cache           清空所有缓存\n")
	fmt.Printf("  --cache-stats           显示缓存统计信息\n")
	fmt.Printf("  --no-cache              禁用增量编译缓存\n")
	fmt.Printf("  --sor                   启用 SOR 编译时所有权分析（默认 -O3）\n")
	fmt.Printf("  --release               Release 模式 (-O3)\n")
	fmt.Printf("  --opt <level>           优化级别 (O0/O1/O2/O3)，覆盖所有默认值\n")
	fmt.Printf("  --debug                 生成 DWARF 调试符号 (-g)\n")
	fmt.Printf("  --debug-level <level>   调试级别: line-tables (默认) / full (完整 DWARF)\n")
	fmt.Printf("  --sourcemap             生成源码映射文件 (.kl.map.json)\n")
	fmt.Printf("  --offline               强制离线模式（缓存未命中则报错）\n")
	fmt.Printf("  --online                强制在线模式（忽略锁缓存）\n")
	fmt.Printf("  --memory-limit <MB>     内存限制 (默认 4096 MB)\n")
	fmt.Printf("  --timeout <sec>         编译超时限制 (默认 120 秒)\n")
	fmt.Printf("  --template <path>       代码生成模板路径\n")
	fmt.Printf("  --include <path>        C 头文件包含路径\n")
	fmt.Printf("  --stdlib <path>         标准库路径\n")
	fmt.Printf("  --pkglib <path>         第三方库路径\n")
	fmt.Printf("  --output-dir <dir>      输出目录\n")
	fmt.Printf("  --target <lang>         目标语言 (默认 c)\n")
	fmt.Printf("  --cflags <flags>        额外的 C 编译器参数\n")
	fmt.Printf("  --defines <macros>      额外的 C 宏定义 (逗号分隔)\n")
	fmt.Printf("  --libs <libs>           额外的链接库 (逗号分隔)\n")
	fmt.Printf("  --analyze-pkg <name>    分析指定包并生成配置文件\n")
	fmt.Printf("  --analyze-pkg-all       分析所有 pkglib 中的包\n")
	fmt.Printf("  --build-pkglib <name>   构建指定 pkglib 库（all=全部），含缺失配置自动分析\n")
	fmt.Printf("  --force-pkg             强制重新构建/重新分析 pkglib 库\n")
	fmt.Printf("  --skip-auto-pkg         禁止编译按需的自动构建\n")
	fmt.Printf("  --boot <mode>           裸机引导方式：pvh/multiboot/custom/none (默认 none，需配合 --freestanding)\n")
	fmt.Printf("  --boot-file <path>      自定义引导汇编文件 (boot=custom 时使用)\n")
	fmt.Printf("  --boot-arch <arch>      引导架构：x86_64/i386/riscv64/aarch64 (默认从 --target-triple 推断)\n")
	fmt.Printf("\nConfiguration File (kaula.json):\n")
	fmt.Printf("  在项目根目录创建 kaula.json 文件配置编译参数。\n")
	fmt.Printf("  命令行参数优先级高于配置文件。\n")
	fmt.Printf("  使用 --init 生成默认配置文件。\n")
	fmt.Printf("\nPatches (Local Path Override):\n")
	fmt.Printf("  在 kaula.json 中用 patches 字段覆盖远程依赖：\n")
	fmt.Printf("  \"patches\": { \"mylib\": { \"path\": \"../mylib-dev\" } }\n")
	fmt.Printf("\nWorkspace:\n")
	fmt.Printf("  kaulac workspace init <members...>  初始化多包工作空间\n")
	fmt.Printf("  kaulac workspace list              列出工作空间成员\n")
	fmt.Printf("  kaulac workspace build [--release] [--debug]  构建所有成员\n")
	fmt.Printf("  kaulac workspace test              运行所有成员的测试\n")
	fmt.Printf("\nPackage Management (pkglib):\n")
	fmt.Printf("  kaulac pkg add <url-or-path-or-name> [--name <name>] [--ref <branch>]\n")
	fmt.Printf("                                    添加包到 pkglib（Git 仓库或本地路径）\n")
	fmt.Printf("  kaulac pkg build <name> [--force]  构建指定包（C/C++ 库）\n")
	fmt.Printf("  kaulac pkg analyze <name>          重新分析包并生成 JSON 配置\n")
	fmt.Printf("  kaulac pkg remove <name>           从 pkglib 移除包\n")
	fmt.Printf("  kaulac pkg list                    列出已安装的包\n")
	fmt.Printf("  kaulac pkg fetch                   强制联网拉取所有项目依赖\n")
	fmt.Printf("  kaulac pkg update [name]           更新依赖到最新版本（全部或指定包）\n")
	fmt.Printf("  kaulac pkg lock                    显示 kaula.lock 锁状态\n")
	fmt.Printf("\n长编译小游戏 (arcade):\n")
	fmt.Printf("  kaulac arcade list                 列出已安装游戏与官方目录\n")
	fmt.Printf("  kaulac arcade install <name|URL>   下载游戏包（复用 pkglib）\n")
	fmt.Printf("  kaulac arcade play [name]          立即开玩\n")

	// F2 修复：补充语言语法文档，特别是 pub/export 的区别
	fmt.Printf("\n语言语法 (Language Syntax):\n")
	fmt.Printf("  变量声明: <type> <name> = <value>          例: i64 x = 42\n")
	fmt.Printf("  函数声明: fn <name>(<params>) <ret> { }    例: fn add(a: i64, b: i64) i64\n")
	fmt.Printf("  结构体:   struct <name> { <field>: <type> } 例: struct Point { x: f64, y: f64 }\n")
	fmt.Printf("  类:       class <name> { ... }\n")
	fmt.Printf("  导入:     import <module>                  例: import std.io\n")
	fmt.Printf("\n可见性修饰符 (Visibility):\n")
	fmt.Printf("  pub     模块级可见性：跨文件/跨模块可调用（Kaula 内部可见性）\n")
	fmt.Printf("          用法: pub fn name() { ... } / pub struct Name { ... }\n")
	fmt.Printf("  export  C 级 FFI 导出：生成可被 C 代码直接调用的符号\n")
	fmt.Printf("          用法: export fn name() { ... }（自动包含 pub 语义）\n")
	fmt.Printf("          也支持裸名转发: export <name>（导出已声明或导入的符号）\n")
	fmt.Printf("  区别:   pub 仅控制 Kaula 模块间可见性；export 额外生成 C ABI 导出符号\n")
	fmt.Printf("          跨文件调用 Kaula 函数用 pub；需要 C 互操作时用 export\n")
}

// ensureLibrary 按需确保库：force 为 true 或归档缺失/源码更新时重建，
// 否则直接返回现有状态（含 C++ 运行时库项，链接时依然需要）
func ensureLibrary(libDir string, force bool, targetTriple string) (*stdlib.BuildResult, error) {
	name := filepath.Base(libDir)
	if !force && !stdlib.LibNeedsBuild(libDir) {
		sources, err := stdlib.ScanPackageSources(libDir)
		if err != nil {
			return nil, err
		}
		if len(sources) == 0 {
			// 纯头文件库（无源码，实现宏内联进用户代码）：无可链接归档
			return &stdlib.BuildResult{Name: name}, nil
		}
		hasCpp := false
		for _, s := range sources {
			if s.IsCpp() {
				hasCpp = true
				break
			}
		}
		libraries := []string{name}
		libraries = append(libraries, stdlib.CppRuntimeLibraries(hasCpp)...)
		return &stdlib.BuildResult{
			Name:         name,
			ArchivePath:  stdlib.LibArchivePath(libDir),
			HasCpp:       hasCpp,
			Libraries:    libraries,
			HasLibraries: true,
		}, nil
	}
	return stdlib.BuildLibrary(libDir, targetTriple)
}

// dirExists 判断路径是否存在且为目录
func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// handleAnalyzePkg 处理 --analyze-pkg 命令，手动分析指定包
func handleAnalyzePkg(pkgName, pkglibPrefer string) {
	pkglibPath := findPkglibPath(pkglibPrefer)
	if pkglibPath == "" {
		fmt.Printf("Error: pkglib directory not found\n")
		os.Exit(1)
	}

	libDir := filepath.Join(pkglibPath, pkgName)
	if info, err := os.Stat(libDir); err != nil || !info.IsDir() {
		fmt.Printf("Error: package '%s' not found in %s\n", pkgName, pkglibPath)
		os.Exit(1)
	}

	fmt.Printf("Analyzing package: %s (%s)\n", pkgName, libDir)
	result, err := stdlib.AnalyzePackage(libDir)
	if err != nil {
		fmt.Printf("Error: failed to analyze %s: %v\n", pkgName, err)
		os.Exit(1)
	}

	if err := result.WriteConfig(libDir); err != nil {
		fmt.Printf("Error: failed to write config: %v\n", err)
		os.Exit(1)
	}

	configFile := filepath.Join(libDir, pkgName+".json")
	fmt.Printf("Config generated: %s\n", configFile)
	fmt.Printf("  Type: %s\n", result.Type)
	fmt.Printf("  Header: %s\n", result.Header)
	fmt.Printf("  Functions: %d\n", len(result.Functions))
	if result.ImplementMacro != "" {
		fmt.Printf("  Implement macro: %s\n", result.ImplementMacro)
	}
	if len(result.Libraries) > 0 {
		fmt.Printf("  Libraries: %v\n", result.Libraries)
	}
}

// handleBuildPkg 处理 --build-pkglib 命令，构建指定库或全部库
func handleBuildPkg(target string, force bool, pkglibPrefer string) {
	pkglibPath := findPkglibPath(pkglibPrefer)
	if pkglibPath == "" {
		fmt.Printf("Error: pkglib directory not found\n")
		os.Exit(1)
	}

	// 若库无配置或配置过期（auto_generated 且落后于头/源码），先重新分析：
	// 统一的自愈入口：放库 -> 本条命令自动 分析/桥接 -> 编译归档
	ensureFresh := func(libDir, libName string) {
		cfgPath := filepath.Join(libDir, libName+".json")
		if _, err := os.Stat(cfgPath); err != nil {
			fmt.Printf("  [auto-analyze] %s has no config, analyzing...\n", libName)
			if result, aErr := stdlib.AnalyzePackage(libDir); aErr == nil {
				_ = result.WriteConfig(libDir)
			} else {
				fmt.Printf("  [warn] auto-analyze %s failed: %v\n", libName, aErr)
			}
			return
		}
		if stdlib.ConfigStale(libDir, libName) {
			fmt.Printf("  [re-analyze] %s config is stale, re-analyzing...\n", libName)
			if aRes, aErr := stdlib.AnalyzePackage(libDir); aErr == nil {
				// 合并旧配置的人工链接库/额外目录，防止自动分析丢项
				if _, mErr := stdlib.MergeLibrariesInto(libDir, aRes); mErr != nil {
					fmt.Printf("  [warn] merge config for %s failed: %v\n", libName, mErr)
				}
			} else {
				fmt.Printf("  [warn] re-analyze %s failed: %v\n", libName, aErr)
			}
		}
	}

	if target == "all" {
		entries, rErr := os.ReadDir(pkglibPath)
		if rErr != nil {
			fmt.Printf("Error: failed to read pkglib directory: %v\n", rErr)
			os.Exit(1)
		}
		ok, failed := 0, 0
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			libName := e.Name()
			libDir := filepath.Join(pkglibPath, libName)
			ensureFresh(libDir, libName)
			if !force && !stdlib.LibNeedsBuild(libDir) {
				continue
			}
			fmt.Printf("\nBuilding: %s\n", libName)
			if _, err := buildOnePackage(libDir, libName, force, ""); err != nil {
				fmt.Printf("  失败: %v\n", err)
				failed++
				continue
			}
			ok++
		}
		fmt.Printf("\n构建完成: %d 个重建, %d 个失败\n", ok, failed)
		return
	}

	libDir := filepath.Join(pkglibPath, target)
	if info, err := os.Stat(libDir); err != nil || !info.IsDir() {
		fmt.Printf("Error: package '%s' not found in %s\n", target, pkglibPath)
		os.Exit(1)
	}
	ensureFresh(libDir, target)
	fmt.Printf("Build package: %s\n", target)
	if res, err := buildOnePackage(libDir, target, force, ""); err != nil {
		fmt.Printf("Error: failed to build %s: %v\n", target, err)
		os.Exit(1)
	} else {
		fmt.Printf("  Archive: %s\n", res.ArchivePath)
		fmt.Printf("  Sources compiled: %d\n", res.Built)
		fmt.Printf("  Link libraries: %v\n", res.Libraries)
	}
}

// buildOnePackage 构建单个包；up-to-date 时提示并返回空结果
func buildOnePackage(libDir, libName string, force bool, targetTriple string) (*stdlib.BuildResult, error) {
	if !force && !stdlib.LibNeedsBuild(libDir) {
		fmt.Printf("  Up to date (no rebuild needed)\n")
		return &stdlib.BuildResult{Name: libName, ArchivePath: stdlib.LibArchivePath(libDir)}, nil
	}
	return stdlib.BuildLibrary(libDir, targetTriple)
}

// handleAnalyzePkgAll 处理 --analyze-pkg-all 命令，手动分析所有包
func handleAnalyzePkgAll(pkglibPrefer string) {
	pkglibPath := findPkglibPath(pkglibPrefer)
	if pkglibPath == "" {
		fmt.Printf("Error: pkglib directory not found\n")
		os.Exit(1)
	}

	entries, err := os.ReadDir(pkglibPath)
	if err != nil {
		fmt.Printf("Error: failed to read pkglib directory: %v\n", err)
		os.Exit(1)
	}

	successCount := 0
	failCount := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		libName := entry.Name()
		libDir := filepath.Join(pkglibPath, libName)

		fmt.Printf("\nAnalyzing: %s\n", libName)
		result, err := stdlib.AnalyzePackage(libDir)
		if err != nil {
			fmt.Printf("  失败: %v\n", err)
			failCount++
			continue
		}

		if err := result.WriteConfig(libDir); err != nil {
			fmt.Printf("  写入配置失败: %v\n", err)
			failCount++
			continue
		}

		configFile := filepath.Join(libDir, libName+".json")
		fmt.Printf("  Generated: %s (type=%s, functions=%d)\n", configFile, result.Type, len(result.Functions))
		if result.ImplementMacro != "" {
			fmt.Printf("  Implement macro: %s\n", result.ImplementMacro)
		}
		successCount++
	}

	fmt.Printf("\nAnalysis complete: %d succeeded, %d failed\n", successCount, failCount)
}

// --- kaulac pkg verify / tidy 命令胶水 ---

// pkgAnalysisContext 汇总 verify/tidy 所需的只读上下文。
type pkgAnalysisContext struct {
	deps       map[string]config.Dependency
	registry   string
	lock       *pkgmgr.ProjectLock
	classify   pkgmgr.ClassifyInput
	sourceRefs []pkgscan.ImportRef
	resolved   []pkgmgr.ResolveResult
	projectDir string
}

// loadPkgAnalysisContext 从项目目录加载依赖、锁、stdlib 分类集合，并扫描源码 import。
// 全程只读、不联网；已解析包仅从本地缓存构造（供 depends_on 漂移检查）。
func loadPkgAnalysisContext(projectDir string) (*pkgAnalysisContext, error) {
	ctx := &pkgAnalysisContext{projectDir: projectDir}

	deps, registry, err := pkgcmd.LoadProjectDeps(projectDir)
	if err != nil {
		return nil, err
	}
	ctx.deps = deps
	ctx.registry = registry

	ctx.lock, err = pkgmgr.LoadProjectLock(projectDir)
	if err != nil {
		return nil, err
	}

	// stdlib 模块 + pkglib drop-in 库名集合（决定哪些 import 跳过依赖管理）。
	// 静默查找：verify/tidy 是只读分析命令，stdlib 缺失只影响分类精度，
	// 不应像编译流程那样打印大段 [ERROR] 噪音。
	stdModules := map[string]bool{}
	pkgLibs := map[string]bool{}
	stdlibPath := findStdlibSilent(projectDir)
	if stdlibPath != "" {
		// pkglib 优先取命令行 -pkglib 未解析时的默认候选；这里用 LoadPkgLibraries
		// 汇总项目/缓存 pkglib 目录，保证 drop-in 库被识别。
		pkgLibDir := findPkglibPath("")
		if cfg, cerr := stdlib.LoadStdlibConfigWithPkglib(stdlibPath, pkgLibDir); cerr == nil && cfg != nil {
			for name := range cfg.Modules {
				stdModules[name] = true
			}
			for _, lib := range cfg.ThirdParty {
				pkgLibs[lib.Name] = true
			}
		}
	}
	ctx.classify = pkgmgr.ClassifyInput{
		StdlibModules: stdModules,
		PkglibLibs:    pkgLibs,
		Dependencies:  deps,
	}

	// 扫描项目源码 import（跳过 build/.kaula 等目录）。
	ctx.sourceRefs, err = pkgscan.ScanDir(projectDir)
	if err != nil {
		return nil, err
	}

	// 从锁 + 本地缓存构造已解析包（不联网）。
	cacheRoot, cerr := pkgmgr.CacheRoot()
	if cerr == nil {
		for _, name := range ctx.lock.SortedNames() {
			ver := ctx.lock.GetVersion(name)
			if strings.HasPrefix(ver, "local:") {
				localPath := strings.TrimPrefix(ver, "local:")
				if _, statErr := os.Stat(localPath); statErr == nil {
					ctx.resolved = append(ctx.resolved, pkgmgr.ResolveResult{
						Name: name, Version: "local", Dir: localPath, FromLock: true,
						Source: pkgmgr.LockSourceLocal,
					})
				}
				continue
			}
			dst := filepath.Join(cacheRoot, name)
			if _, statErr := os.Stat(filepath.Join(dst, ".git")); statErr == nil {
				ctx.resolved = append(ctx.resolved, pkgmgr.ResolveResult{
					Name: name, Version: ver, Dir: dst, FromLock: true,
					Source: pkgmgr.LockSourceLock,
				})
			}
		}
	}

	return ctx, nil
}

// runPkgVerify 执行依赖图体检，返回进程退出码（0=无 error 级问题）。
func runPkgVerify(projectDir string) int {
	ctx, err := loadPkgAnalysisContext(projectDir)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return 1
	}

	issues := pkgmgr.Verify(pkgmgr.VerifyInput{
		ProjectDir:  projectDir,
		Deps:        ctx.deps,
		Lock:        ctx.lock,
		Classify:    ctx.classify,
		SourceRefs:  ctx.sourceRefs,
		Resolved:    ctx.resolved,
		Registry:    ctx.registry,
		CheckCyclic: true,
	})

	if len(issues) == 0 {
		fmt.Println("[pkg verify] OK: 依赖图未发现问题")
		return 0
	}

	errors, warnings := 0, 0
	for _, iss := range issues {
		fmt.Printf("  %s\n", iss.Human())
		if iss.Severity == "error" {
			errors++
		} else {
			warnings++
		}
	}
	fmt.Printf("[pkg verify] 完成：%d error, %d warning\n", errors, warnings)
	if errors > 0 {
		return 1
	}
	return 0
}

// runPkgTidy 执行依赖整理，返回进程退出码。
func runPkgTidy(projectDir string, apply bool) int {
	ctx, err := loadPkgAnalysisContext(projectDir)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return 1
	}

	plan := pkgmgr.PlanTidy(pkgmgr.TidyInput{
		Deps:          ctx.deps,
		StdlibModules: ctx.classify.StdlibModules,
		PkglibLibs:    ctx.classify.PkglibLibs,
		SourceRefs:    ctx.sourceRefs,
		Lock:          ctx.lock,
	})

	if plan.Clean {
		fmt.Println("[pkg tidy] OK: 依赖声明与源码 import 一致，无需变更")
		return 0
	}

	for _, iss := range plan.Issues {
		fmt.Printf("  %s\n", iss.Human())
	}

	if !apply {
		auto := len(plan.RemoveDeps) + len(plan.RemoveLockKeys)
		manual := len(plan.MissingDecls)
		fmt.Printf("[pkg tidy] dry-run（未修改文件）：%d 项可自动删除（加 --apply 执行），%d 项需人工 pkg add。\n",
			auto, manual)
		return 0
	}

	changed, err := pkgmgr.ApplyTidy(projectDir, pkgmgr.TidyInput{
		Deps: ctx.deps, Lock: ctx.lock,
	}, plan)
	if err != nil {
		fmt.Printf("Error: apply tidy: %v\n", err)
		return 1
	}
	if len(changed) == 0 {
		fmt.Println("[pkg tidy] 无需写回文件")
	} else {
		for _, f := range changed {
			fmt.Printf("[pkg tidy] 已更新 %s\n", f)
		}
	}
	if len(plan.MissingDecls) > 0 {
		fmt.Printf("[pkg tidy] %d 项漏声明需人工处理（kaulac pkg add）\n", len(plan.MissingDecls))
	}
	return 0
}

// findStdlibSilent 静默查找 stdlib.json，找不到返回空串（不打印任何诊断）。
// 供 pkg verify/tidy 等只读分析命令使用——它们不该因缺 stdlib 而刷屏。
func findStdlibSilent(projectDir string) string {
	var candidates []string
	add := func(base string, subs ...string) {
		if base == "" {
			return
		}
		for _, s := range subs {
			candidates = append(candidates, filepath.Join(base, filepath.FromSlash(s)))
		}
	}
	add(os.Getenv("KAULA_HOME"), "compiler/stdlib.json", "stdlib.json", "bin/stdlib.json", "share/kaula/stdlib.json")
	if exePath, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(filepath.Clean(exePath))
		add(exeDir, "stdlib.json", "compiler/stdlib.json")
		add(filepath.Dir(exeDir), "stdlib.json", "compiler/stdlib.json", "bin/stdlib.json")
		add(filepath.Join(filepath.Dir(exeDir), ".."), "compiler/stdlib.json", "stdlib.json")
	}
	add(projectDir, "stdlib.json", "compiler/stdlib.json", "kaula/stdlib.json")
	add(".", "stdlib.json", "compiler/stdlib.json")

	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			abs, _ := filepath.Abs(p)
			return abs
		}
	}
	return ""
}

// removeFlag 返回一个新切片，剔除所有等于 target 的参数（保留其余顺序）。
// 用于按函数粒度从 frag 编译参数中移除 -fno-strict-aliasing。
func removeFlag(args []string, target string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if a != target {
			out = append(out, a)
		}
	}
	return out
}

// ===== 前端快照缓存（AST 增量编译第 1 级：跳过完整前端）=====

// frontendContextKey 汇总「AST 之外」的全部上下文维度。
// 与 AST 摘要正交：运行时头 / stdlib.json / 语义宏 / flags / 编译器构建戳
// 任一变化都会让前端快照失效，确保上下文永远自动取最新。
func frontendContextKey(cwd, optLevel string, cacheModeParts []string, cfg *config.Config) string {
	var flags []string
	flags = append(flags, cfg.CFlags...)
	flags = append(flags, cfg.CDefines...)
	var incArgs []string
	if src := findBootKaulaSrcPath(cwd); src != "" {
		incArgs = append(incArgs, "-I"+src)
	}
	if std := findBootKaulaStdPath(cwd); std != "" {
		incArgs = append(incArgs, "-I"+std)
	}
	// runtimeHeaderDigestFromArgs 从 -I 参数解析搜索目录，按编译器搜索顺序取首个命中。
	headerDigest := runtimeHeaderDigestFromArgs(cwd, incArgs)
	return fmt.Sprintf("fe1|%s|%s|%s|%t|%s|%s|%s|%s|%s",
		optLevel, compilerBuildStamp(), strings.Join(cacheModeParts, ","),
		cfg.Freestanding, cfg.TargetTriple, cfg.Boot, cfg.BootArch,
		strings.Join(flags, ","), headerDigest)
}

// buildFuncSplitFromSnapshot 在前端命中路径上从缓存的 C 与快照元信息重建拆分标记，
// 与全量路径使用完全相同的判据，避免两条路径的对象缓存行为漂移。
func buildFuncSplitFromSnapshot(output string, snap *cache.FrontendSnapshot, cfg *config.Config) *cache.FuncSplit {
	if snap == nil || snap.MultiTU {
		return nil
	}
	s, ok := cache.SplitFuncFragments(output)
	if !ok || s == nil {
		return nil
	}
	s.Eligible = snap.SplitEligible && !cfg.SourceMap
	if !s.Eligible {
		return s
	}
	hasMain := false
	for _, f := range s.Frags {
		if f.Name == "main" {
			hasMain = true
			break
		}
	}
	if header, ok := cache.ExternHeader(s.Ctx, snap.GlobalDefsBlock, snap.GlobalExternBlock); ok && hasMain {
		s.CtxHeader = header
	} else {
		s.Eligible = false
	}
	return s
}

// storeFrontendSnapshot 把一次成功编译的前端派生状态写入快照缓存。
// 仅 errorCount == 0 且无警告时调用：有诊断的结果不缓存，保证命中路径不会吞掉诊断。
func storeFrontendSnapshot(cm *cache.CacheManager, absPath string, data []byte,
	keyExtra, contextFP string, klHashes map[string]string,
	mainImportHashes map[string]string, program *ast.Program, output string,
	usedModules, localUsedModules []string, poolCapacity int,
	multiTUEnabled bool, tuDir, entryTUBasename string,
	cg *codegen.CodeGenerator, cfg *config.Config) {
	if cm == nil || program == nil || cfg.NoCache || cfg.SourceMap {
		return
	}
	snap := cache.SnapshotOfProgram(program, output)
	// 第 2/3 级元数据：全部 .kl 的 canonical AST / 声明摘要 / 依赖图，
	// 以及多 TU 的派生产物，供下次 AST 比对与 TU 局部复用。
	// 参与编译的源文件 = 入口 + 编译器实际解析的本地 import。
	allKLFiles := make(map[string]string, len(klHashes)+1)
	allKLFiles[absPath] = cache.HashContent(data)
	for p, h := range klHashes {
		allKLFiles[p] = h
	}
	snap.LexHash = cache.LexicalCanonicalHash(string(data))
	snap.TULexHashes = make(map[string]string, len(allKLFiles))
	snap.TUASTs = make(map[string]string, len(allKLFiles))
	snap.TUDecls = make(map[string][]cache.DeclDigest, len(allKLFiles))
	snap.TUDeps = make(map[string][]cache.Dependency, len(allKLFiles))
	snap.TUExports = make(map[string]string)
	// 复用 astIncrementalProbe 已算出的未变 TU 事实；仅当源内容哈希与基线
	// 快照逐字节一致时复用，避免重复 parse / LexicalCanonicalHash / 声明提取。
	klPaths := make([]string, 0, len(allKLFiles))
	for p := range allKLFiles {
		klPaths = append(klPaths, p)
	}
	sort.Strings(klPaths)
	for _, p := range klPaths {
		srcBytes := data
		if p != absPath {
			srcBytes, _ = os.ReadFile(p)
		}
		reused := false
		if pendingTUFacts != nil && pendingTUBaseline != nil &&
			pendingTUBaseline.ImportHashes[p] == allKLFiles[p] {
			if astHash, ok := pendingTUFacts.ASTs[p]; ok {
				snap.TUASTs[p] = astHash
				snap.TUDecls[p] = pendingTUFacts.Decls[p]
				snap.TUDeps[p] = pendingTUFacts.Deps[p]
				if lexHash, ok := pendingTUBaseline.TULexHashes[p]; ok {
					snap.TULexHashes[p] = lexHash
				} else {
					snap.TULexHashes[p] = cache.LexicalCanonicalHash(string(srcBytes))
				}
				reused = true
			}
		}
		if !reused {
			prog := program
			if p != absPath {
				var ok bool
				prog, ok = parseKLForIncremental(p, true)
				if !ok {
					return // 有解析问题则不落快照，保守正确
				}
			}
			snap.TULexHashes[p] = cache.LexicalCanonicalHash(string(srcBytes))
			snap.TUASTs[p] = cache.CanonicalASTHash(prog)
			snap.TUDecls[p] = cache.ExtractDeclDigests(prog)
			snap.TUDeps[p] = cache.ExtractDependencies(prog)
		}
		for _, d := range snap.TUDecls[p] {
			if _, exists := snap.TUExports[d.Name]; !exists {
				snap.TUExports[d.Name] = p
			}
		}
	}
	pendingTUFacts = nil
	if multiTUEnabled && tuOwnerIndex != nil {
		snap.TUHeaderBlock = cache.HashContent([]byte(tuOwnerIndex.HeaderBlock))
	}
	if multiTUEnabled && len(lastLocalReuseLog) > 0 {
		snap.TUREuse = make(map[string]cache.TUReuseEntry, len(lastLocalReuseLog))
		for p, e := range lastLocalReuseLog {
			snap.TUREuse[p] = e
		}
	}
	snap.UsedModules = append([]string{}, usedModules...)
	snap.LocalUsedModules = append([]string{}, localUsedModules...)
	snap.MainImportHashes = mainImportHashes
	snap.PoolCapacity = poolCapacity
	snap.MultiTU = multiTUEnabled
	snap.EntryTUBasename = entryTUBasename
	if multiTUEnabled {
		snap.EntrySource = output
		snap.TUFiles = make(map[string]string)
		if tuDir != "" {
			entries, err := os.ReadDir(tuDir)
			if err == nil {
				for _, de := range entries {
					if de.IsDir() || !strings.HasSuffix(de.Name(), ".c") {
						continue
					}
					b, rerr := os.ReadFile(filepath.Join(tuDir, de.Name()))
					if rerr == nil {
						snap.TUFiles[de.Name()] = string(b)
					}
				}
			}
		}
	} else if cg != nil {
		snap.SplitEligible = cg.ObjectSplitEligible()
		snap.GlobalDefsBlock = cg.GlobalDefsBlock()
		snap.GlobalExternBlock = cg.GlobalExternBlock()
	}
	if err := cm.FrontendStore(absPath, data, snap, keyExtra, contextFP, klHashes); err != nil {
		fmt.Printf("[FrontendCache] Warning: failed to store snapshot: %v\n", err)
	}
}

// pendingTUReuse 是 AST 增量探测得出的一批可复用 TU 派生产物。
// 在 precompileLocalImportsWithHeader 构造 localCompileState 时注入，
// 命中 TU 直接跳过语义分析与代码生成。
var pendingTUReuse map[string]cache.TUReuseEntry
var pendingTUBaseline *cache.FrontendSnapshot
var pendingTUFacts *tuIncrementalFacts

// parseKLForIncremental 仅做词法+语法分析，使用私有错误收集器，
// 不污染主编译流程的诊断输出。
func parseKLForIncremental(path string, skipMainCheck bool) (*ast.Program, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	ec := errors.NewErrorCollector()
	lex := lexer.NewLexer(string(data))
	lex.SetErrorCollector(ec)
	p := parser.NewParser(lex)
	p.SetErrorCollector(ec)
	p.SetFile(path)
	p.EnableLogging(false)
	p.SetSkipMainCheck(skipMainCheck)
	prog := p.Parse()
	if len(ec.Errors()) > 0 {
		return nil, false
	}
	return prog, true
}

// tuIncrementalFacts 是增量探测得到的各 TU 的 AST/声明/依赖事实集合。
type tuIncrementalFacts struct {
	ASTs        map[string]string
	Decls       map[string][]cache.DeclDigest
	Deps        map[string][]cache.Dependency
	Exports     map[string]string
	AllASTEqual bool
	Parsed      int // 实际调用 parseTU 的次数（不含入口）
	Reused      int // 由源内容哈希直接复用、未重新解析的 TU 数
}

// probeTUIncrementalFacts 用快照登记的源文件内容哈希跳过未变更 TU 的解析与摘要提取：
// 源码逐字节相同 ⇒ canonical AST、声明摘要、依赖图必然一致，直接复用快照事实。
// srcHash 返回文件当前内容哈希；parseTU 在内容哈希缺失或不匹配时才被调用。
// entryAST 来自已解析的入口程序，避免入口重复 parse；entryFacts 仅在入口 AST 变化时调用。
func probeTUIncrementalFacts(cand *cache.FrontendSnapshot, absPath string, entryAST string,
	srcHash func(string) (string, bool), parseTU func(string) (*ast.Program, bool),
	entryFacts func() ([]cache.DeclDigest, []cache.Dependency)) *tuIncrementalFacts {

	klPaths := make([]string, 0, len(cand.TUASTs))
	for p := range cand.TUASTs {
		klPaths = append(klPaths, p)
	}
	facts := &tuIncrementalFacts{
		ASTs:        make(map[string]string, len(klPaths)),
		Decls:       make(map[string][]cache.DeclDigest, len(klPaths)),
		Deps:        make(map[string][]cache.Dependency, len(klPaths)),
		Exports:     make(map[string]string),
		AllASTEqual: entryAST == cand.ASTHash,
	}
	parseAndExtract := func(p string) bool {
		prog, ok := parseTU(p)
		if !ok {
			return false
		}
		facts.ASTs[p] = cache.CanonicalASTHash(prog)
		facts.Decls[p] = cache.ExtractDeclDigests(prog)
		facts.Deps[p] = cache.ExtractDependencies(prog)
		facts.Parsed++
		return true
	}
	for _, p := range klPaths {
		if p == absPath {
			// 入口已解析：AST 等价时声明/依赖也等价，否则从入口程序重新提取。
			facts.ASTs[p] = entryAST
			if entryAST == cand.TUASTs[p] {
				facts.Decls[p] = cand.TUDecls[p]
				facts.Deps[p] = cand.TUDeps[p]
			} else {
				facts.Decls[p], facts.Deps[p] = entryFacts()
			}
		} else if want, ok := cand.ImportHashes[p]; ok {
			if got, okHash := srcHash(p); okHash && got == want {
				facts.ASTs[p] = cand.TUASTs[p]
				facts.Decls[p] = cand.TUDecls[p]
				facts.Deps[p] = cand.TUDeps[p]
				facts.Reused++
			} else if !parseAndExtract(p) {
				return nil
			}
		} else if !parseAndExtract(p) {
			return nil
		}
		for _, d := range facts.Decls[p] {
			if _, exists := facts.Exports[d.Name]; !exists {
				facts.Exports[d.Name] = p
			}
		}
		if snapHash, exists := cand.TUASTs[p]; !exists || snapHash != facts.ASTs[p] {
			facts.AllASTEqual = false
		}
	}
	return facts
}

func fileContentHash(p string) (string, bool) {
	b, err := os.ReadFile(p)
	if err != nil {
		return "", false
	}
	return cache.HashContent(b), true
}

// astIncrementalProbe 在 Stage 1 之前用 AST 比对推进增量缓存：
//   - 源码文本变了但 canonical AST 未变（注释/空白/位置）→ 整程序前端快照命中；
//   - AST 有局部变动 → 用声明摘要 diff 与依赖传播算出「可复用 TU 集合」，
//     只重跑失效 TU 与入口 TU，接口未变的依赖方不传播失效。
//
// 返回 hit != nil 时调用方可直接跳过 Stage 1..3a；
// 返回 hit == nil 时 plan 仍可能给出可复用的 TU（写入 pendingTUReuse）。
func astIncrementalProbe(cm *cache.CacheManager, absPath string, keyExtra, contextFP string,
	cfg *config.Config) (hit *cache.FrontendSnapshot, entryProg *ast.Program, plan *cache.TUPlan) {
	if cm == nil {
		return nil, nil, nil
	}
	cand := cm.FindEquivalentSnapshot(keyExtra, contextFP, absPath)
	if cand == nil {
		return nil, nil, nil
	}
	entryProg, ok := parseKLForIncremental(absPath, cfg.Freestanding)
	if !ok {
		return nil, nil, nil
	}
	entryAST := cache.CanonicalASTHash(entryProg)
	facts := probeTUIncrementalFacts(cand, absPath, entryAST, fileContentHash,
		func(p string) (*ast.Program, bool) { return parseKLForIncremental(p, true) },
		func() ([]cache.DeclDigest, []cache.Dependency) {
			return cache.ExtractDeclDigests(entryProg), cache.ExtractDependencies(entryProg)
		})
	if facts == nil {
		return nil, nil, nil
	}
	pendingTUFacts = facts
	if os.Getenv("KAULAC_DEBUG_FRONTEND_CACHE") == "1" {
		fmt.Fprintf(os.Stderr, "[FrontendCache] TU facts parsed=%d reused=%d astEqual=%v\n",
			facts.Parsed, facts.Reused, facts.AllASTEqual)
	}
	if facts.AllASTEqual && entryProg != nil {
		return cand, entryProg, &cache.TUPlan{Reason: "ast-equivalent"}
	}

	// 部分 TU 变动：按接口摘要隔离 + 依赖传播计算可复用 TU 集合。
	// 全量接口段是否变化在 tuOwnerIndex 算出后再复核（见 applyPendingTUReuse）。
	pendingTUBaseline = cand
	candForPlan := *cand
	candForPlan.TUExports = facts.Exports
	plan = cache.PlanTUInvalidation(&candForPlan, cand.TUHeaderBlock, facts.ASTs, facts.Decls, facts.Deps)
	if len(plan.Reusable) > 0 {
		pendingTUReuse = make(map[string]cache.TUReuseEntry)
		for _, tu := range plan.Reusable {
			if e, ok := cand.TUREuse[tu]; ok {
				e.ASTHash = facts.ASTs[tu]
				pendingTUReuse[tu] = e
			}
		}
	}
	if os.Getenv("KAULAC_DEBUG_FRONTEND_CACHE") == "1" && plan != nil {
		fmt.Fprintf(os.Stderr, "[FrontendCache] TUPlan reusable=%d stale=%d reason=%s iface=%v body=%v\n",
			len(plan.Reusable), len(plan.Stale), plan.Reason, plan.Diff.InterfaceChanged, plan.Diff.BodyOnlyChanged)
	}
	return nil, nil, plan
}
