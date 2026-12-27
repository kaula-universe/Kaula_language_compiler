package pkgmgr

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"kaula/internal/config"
	"kaula/internal/pkgscan"
)

// ImportClass 表示一条源码 import 的归属类别。
// 只有 external 类归 kaula.json dependencies 管理；其余三类都跳过，
// 否则会把 drop-in 库、本地 .kl 文件和标准库误判成「漏声明」。
type ImportClass string

const (
	ImportExternal ImportClass = "external" // registry/git 包，由 dependencies 管理
	ImportStdlib   ImportClass = "stdlib"   // 标准库模块
	ImportPkglib   ImportClass = "pkglib"   // pkglib drop-in 库（目录库，不进 dependencies）
	ImportLocal    ImportClass = "local"    // 路径导入（本地 .kl 文件 / 目录库）
)

// VerifyCode 依赖图诊断的分类码，便于脚本化消费。
type VerifyCode string

const (
	CodeCircular       VerifyCode = "circular_dependency" // 循环依赖（error）
	CodeNameMismatch   VerifyCode = "name_mismatch"       // 包名与声明不一致（error）
	CodeDependsOnDrift VerifyCode = "depends_on_drift"    // depends_on ↔ import 漂移（warning）
	CodeLockDrift      VerifyCode = "lock_drift"          // kaula.lock 残留（warning）
	CodeMissingDecl    VerifyCode = "missing_declaration" // import 有、dependencies 无（tidy 报告）
	CodeUnusedDecl     VerifyCode = "unused_declaration"  // dependencies 有、无 import（tidy 报告）
)

// Issue 一条依赖图诊断。
type Issue struct {
	Code     VerifyCode // 分类码
	Severity string     // "error" | "warning" | "info"
	Package  string     // 相关包名（可能为空）
	Message  string     // 人类可读描述
	File     string     // 相关源文件（可能为空）
	Line     int        // 行号（0 表示无）

	// fixable 由 tidy 使用：该问题可由 --apply 自动修复。
	fixable bool
	// fixKind 自动修复动作类型。
	fixKind FixKind
}

// Human 返回带分类码与位置的单行描述。
func (i Issue) Human() string {
	loc := ""
	if i.File != "" {
		loc = fmt.Sprintf(" (%s", i.File)
		if i.Line > 0 {
			loc += fmt.Sprintf(":%d", i.Line)
		}
		loc += ")"
	}
	pkg := ""
	if i.Package != "" {
		pkg = "[" + i.Package + "] "
	}
	return fmt.Sprintf("%-20s %s%s%s", "["+string(i.Code)+"]", pkg, i.Message, loc)
}

// FixKind tidy 的修复动作类型。
type FixKind string

const (
	FixRemoveDep   FixKind = "remove_dependency"   // 从 kaula.json dependencies 删除
	FixRemoveLock  FixKind = "remove_lock_entry"   // 从 kaula.lock 删除条目
	FixMissingDecl FixKind = "report_missing_decl" // 仅报告漏声明（不自动加，避免猜版本）
)

// ClassifyInput import 分类所需的上下文。
type ClassifyInput struct {
	StdlibModules map[string]bool              // 标准库模块名集合
	PkglibLibs    map[string]bool              // pkglib drop-in 库名集合
	Dependencies  map[string]config.Dependency // kaula.json 声明的外部依赖
}

// ClassifyImport 将一条源码 import 归类。
//
// 分类优先级（关键：external 是兜底而非默认，避免误判）：
//  1. 路径导入 → local（本地文件/目录库，不归 dependencies 管）
//  2. 标准库模块 → stdlib
//  3. pkglib drop-in 库 → pkglib
//  4. 已在 dependencies 声明 → external（受管包）
//  5. 其余模块名导入 → external（疑似漏声明的 registry 包）
func ClassifyImport(ref pkgscan.ImportRef, in ClassifyInput) ImportClass {
	if ref.IsPath || ref.Path != "" {
		return ImportLocal
	}
	name := ref.Module
	if name == "" {
		return ImportLocal
	}
	if isStdlibModule(name, in.StdlibModules) {
		return ImportStdlib
	}
	if in.PkglibLibs[name] {
		return ImportPkglib
	}
	// external：无论是否已声明都归此类；已声明与否由 tidy/verify 另行判定。
	return ImportExternal
}

// isStdlibModule 判断模块名是否属于标准库。
// 含 std.* 前缀、兼容旧版无前缀基础模块，以及 stdlib.json 提供的模块名。
func isStdlibModule(name string, extra map[string]bool) bool {
	if name == "std" || strings.HasPrefix(name, "std.") {
		return true
	}
	builtin := map[string]bool{
		"io": true, "string": true, "memory": true, "container": true,
		"math": true, "system": true, "prefix": true, "concurrent": true,
		"error": true, "base": true, "syscall": true,
	}
	if builtin[name] || extra[name] {
		return true
	}
	return false
}

// ExternalImports 返回源码中属于 external 类的 import（去重后按包名排序）。
func ExternalImports(refs []pkgscan.ImportRef, in ClassifyInput) []string {
	seen := map[string]bool{}
	for _, r := range refs {
		if ClassifyImport(r, in) == ImportExternal {
			seen[r.Module] = true
		}
	}
	names := make([]string, 0, len(seen))
	for n := range seen {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// VerifyInput verify 的全部输入。刻意做成纯数据，便于独立构造与测试。
type VerifyInput struct {
	ProjectDir  string                       // 项目根（读 kaula.json / kaula.lock）
	Deps        map[string]config.Dependency // kaula.json dependencies
	Lock        *ProjectLock                 // kaula.lock（可为 nil，视为空锁）
	Resolved    []ResolveResult              // 已解析的直接依赖（含 Dir，可读 depends_on）
	SourceRefs  []pkgscan.ImportRef          // 项目源码 import 扫描结果
	Classify    ClassifyInput                // import 分类上下文
	Registry    string                       // 注册源 URL（包名一致性提示用）
	CheckCyclic bool                         // 是否检查循环依赖
}

// Verify 执行依赖图一致性校验，返回全部诊断。
//
// 四项检查：
//  1. 循环依赖：复用 P0 的 detectCycles（error）
//  2. 包名一致性：dependencies key vs git URL 推断名（error）
//  3. depends_on ↔ import 漂移：包声明的依赖 vs 包源码实际 import（warning）
//  4. 锁漂移：kaula.lock 残留但 dependencies 已删除的包（warning）
//
// 注意：verify 只报告 external 类 import 的漂移；stdlib/pkglib/local
// 三类 import 不参与 dependencies 比对，避免把 drop-in 库误判成漏声明。
func Verify(in VerifyInput) []Issue {
	var issues []Issue
	issues = append(issues, verifyCircular(in)...)
	issues = append(issues, verifyNameConsistency(in)...)
	issues = append(issues, verifyDependsOnDrift(in)...)
	issues = append(issues, verifyLockDrift(in)...)
	sortIssues(issues)
	return issues
}

// verifyCircular 复用 P0 的三色标记检测依赖图环。
func verifyCircular(in VerifyInput) []Issue {
	if !in.CheckCyclic {
		return nil
	}
	graph := buildDependencyGraph(in.Resolved)
	err := detectCycles(graph)
	if err == nil {
		return nil
	}
	var cyc *CircularDependencyError
	if asCircular(err, &cyc) {
		return []Issue{{
			Code: CodeCircular, Severity: "error",
			Message: cyc.Error(),
			fixable: false,
		}}
	}
	return []Issue{{
		Code: CodeCircular, Severity: "error",
		Message: err.Error(),
	}}
}

// asCircular 是 errors.As 的小封装，避免重复导入 errors 包命名冲突。
func asCircular(err error, target **CircularDependencyError) bool {
	return IsCircularDependencyError(err) && unwrapCircular(err, target)
}

func unwrapCircular(err error, target **CircularDependencyError) bool {
	for e := err; e != nil; {
		if c, ok := e.(*CircularDependencyError); ok {
			*target = c
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := e.(unwrapper)
		if !ok {
			break
		}
		e = u.Unwrap()
	}
	return false
}

// verifyNameConsistency 检查 dependencies 的 key 与包真实名称是否一致。
// 对 git 依赖，用 URL 推断名与声明 key 比对；不一致通常是复制粘贴错误。
func verifyNameConsistency(in VerifyInput) []Issue {
	var issues []Issue
	names := sortedDepNames(in.Deps)
	for _, name := range names {
		dep := in.Deps[name]
		if !dep.IsGitDependency() {
			continue
		}
		inferred := inferPackageName(dep.GetGitURL())
		if inferred == "" || inferred == name {
			continue
		}
		issues = append(issues, Issue{
			Code: CodeNameMismatch, Severity: "error", Package: name,
			Message: fmt.Sprintf("依赖声明名 %q 与 Git URL 推断名 %q 不一致（%s）",
				name, inferred, dep.GetGitURL()),
		})
	}
	return issues
}

// verifyDependsOnDrift 检查每个已解析包的 depends_on 声明与其源码 import 是否一致。
//
// 对每个包 P：
//   - 声明 drift：depends_on 写了 B，但 P 的源码没有 import B
//   - 使用 drift：P 的源码 import 了外部包 B，但 depends_on 没写 B
//
// 依赖包源码的 .kl import 扫描失败时不报错（可能是纯 C 库），只跳过。
func verifyDependsOnDrift(in VerifyInput) []Issue {
	var issues []Issue
	if len(in.Resolved) == 0 {
		return nil
	}

	// 外部包 import 集合：用与项目源码同一套分类上下文。
	// 对包而言，dependencies 视为其 depends_on 声明（而非项目 deps），
	// 这样外部库 import 不会被误判为 stdlib。
	pkgClassify := in.Classify

	for _, r := range in.Resolved {
		if r.Dir == "" {
			continue
		}
		declared := dependsOnNames(r.Dir, r.Name)
		refs, err := pkgscan.ScanDir(r.Dir)
		if err != nil {
			// 包源码不可扫描（纯 C 库 / 目录缺失），跳过漂移检查。
			continue
		}
		imported := ExternalImports(refs, pkgClassify)

		declaredSet := toStringSet(declared)
		importedSet := toStringSet(imported)

		// 声明了但没 import：warning（可能是给 C 链接用的，未必错误）。
		for _, b := range declared {
			if !importedSet[b] {
				issues = append(issues, Issue{
					Code: CodeDependsOnDrift, Severity: "warning", Package: r.Name,
					Message: fmt.Sprintf("depends_on 声明了 %q，但包源码未 import 它", b),
				})
			}
		}
		// import 了但没声明：warning（运行时靠 pkglib drop-in 也能加载，但声明更严谨）。
		for _, b := range imported {
			if !declaredSet[b] && b != r.Name {
				issues = append(issues, Issue{
					Code: CodeDependsOnDrift, Severity: "warning", Package: r.Name,
					Message: fmt.Sprintf("包源码 import 了 %q，但 depends_on 未声明", b),
				})
			}
		}
	}
	return issues
}

// verifyLockDrift 检查 kaula.lock 中非 transitive 来源的残留条目。
// transitive 来源的条目本就不在 dependencies 声明，不算残留。
func verifyLockDrift(in VerifyInput) []Issue {
	if in.Lock == nil {
		return nil
	}
	var issues []Issue
	names := make([]string, 0, len(in.Lock.Entries))
	for n := range in.Lock.Entries {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		e := in.Lock.Entries[name]
		if e.ResolvedFrom == LockSourceTransitive {
			continue
		}
		if _, ok := in.Deps[name]; ok {
			continue
		}
		issues = append(issues, Issue{
			Code: CodeLockDrift, Severity: "warning", Package: name,
			Message: fmt.Sprintf("kaula.lock 残留条目 %q，但 dependencies 已不再声明（来源 %s）",
				name, e.ResolvedFrom),
			fixable: true, fixKind: FixRemoveLock,
		})
	}
	return issues
}

// --- 辅助函数 ---

func sortIssues(issues []Issue) {
	sort.SliceStable(issues, func(i, j int) bool {
		a, b := issues[i], issues[j]
		if a.Code != b.Code {
			return a.Code < b.Code
		}
		if a.Package != b.Package {
			return a.Package < b.Package
		}
		if a.File != b.File {
			return a.File < b.File
		}
		return a.Line < b.Line
	})
}

func sortedDepNames(deps map[string]config.Dependency) []string {
	names := make([]string, 0, len(deps))
	for n := range deps {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func toStringSet(items []string) map[string]bool {
	s := make(map[string]bool, len(items))
	for _, it := range items {
		s[it] = true
	}
	return s
}

// dependsOnNames 读取包配置里的 depends_on 包名列表（复用 readDependsOn）。
func dependsOnNames(dir, name string) []string {
	entries := readDependsOn(dir, name)
	names := make([]string, 0, len(entries))
	seen := map[string]bool{}
	for _, e := range entries {
		if e.Name != "" && !seen[e.Name] {
			seen[e.Name] = true
			names = append(names, e.Name)
		}
	}
	sort.Strings(names)
	return names
}

// inferPackageName 从 URL / 路径推断包名，与 pkgcmd.inferNameFromURL 行为一致。
func inferPackageName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// 去掉查询串与片段
	if idx := strings.IndexAny(s, "?#"); idx >= 0 {
		s = s[:idx]
	}
	s = strings.TrimRight(s, "/")
	name := filepath.Base(s)
	name = strings.TrimSuffix(name, ".git")
	name = strings.TrimSuffix(name, ".tar.gz")
	name = strings.TrimSuffix(name, ".zip")
	if name == "." || name == "/" || name == "" {
		return ""
	}
	return name
}

// TidyInput tidy 的输入（verify 输入的子集 + 扫描到的源码 import）。
type TidyInput struct {
	Deps          map[string]config.Dependency // kaula.json dependencies（会按需修改）
	StdlibModules map[string]bool
	PkglibLibs    map[string]bool
	SourceRefs    []pkgscan.ImportRef // 项目源码 import 扫描结果
	Lock          *ProjectLock        // kaula.lock（可为 nil）
}

// TidyPlan 一次 tidy 的分析结果。
// 注意：tidy 不自动"添加"缺失依赖——因为无法确定该用哪个版本或 Git URL，
// 猜出来的声明比没有更危险。它只报告漏声明，并规划删除确定无害的冗余。
type TidyPlan struct {
	Issues         []Issue  // 全部诊断
	RemoveDeps     []string // 计划从 dependencies 删除的包名（未使用）
	RemoveLockKeys []string // 计划从 kaula.lock 删除的包名（残留）
	MissingDecls   []string // 疑似漏声明、需人工 pkg add 的包名
	Clean          bool     // 无需任何变更
}

// PlanTidy 分析依赖声明与源码 import 的一致性，生成整理计划（不写文件）。
//
// 规则：
//   - 源码 import 了 external 包、但 dependencies 无声明 → missing（报告，不自动加）
//   - dependencies 声明了、但没有任何源码 import 且不在 lock 的 transitive 链里
//     → 计划删除（未使用）
//   - kaula.lock 有非 transitive 残留条目、dependencies 已无 → 计划删除锁条目
//   - stdlib/pkglib/local 三类 import 一律跳过
func PlanTidy(in TidyInput) *TidyPlan {
	plan := &TidyPlan{}

	classify := ClassifyInput{
		StdlibModules: in.StdlibModules,
		PkglibLibs:    in.PkglibLibs,
		Dependencies:  in.Deps,
	}

	// 源码实际使用的 external 包集合。
	imported := toStringSet(ExternalImports(in.SourceRefs, classify))

	// 1. 漏声明：import 有、dependencies 无。
	for name := range imported {
		if _, ok := in.Deps[name]; !ok {
			plan.MissingDecls = append(plan.MissingDecls, name)
			plan.Issues = append(plan.Issues, Issue{
				Code: CodeMissingDecl, Severity: "warning", Package: name,
				Message: fmt.Sprintf("源码 import 了 %q，但 kaula.json dependencies 未声明（请运行 kaulac pkg add）", name),
				fixable: true, fixKind: FixMissingDecl,
			})
		}
	}
	sort.Strings(plan.MissingDecls)

	// 2. 未使用声明：dependencies 有、源码无 import。
	//    保留被其它包 depends_on 间接需要的包（其名字出现在任一 lock transitive 条目的
	//    depends_on 里无法从 lock 得知，故这里只做保守判断：未 import 即列为候选删除，
	//    由 --apply 执行；这与对话中"所有 .kl 都没 import 它 → --fix 删"一致）。
	for _, name := range sortedDepNames(in.Deps) {
		if !imported[name] {
			plan.RemoveDeps = append(plan.RemoveDeps, name)
			plan.Issues = append(plan.Issues, Issue{
				Code: CodeUnusedDecl, Severity: "warning", Package: name,
				Message: fmt.Sprintf("dependencies 声明了 %q，但源码中没有 import", name),
				fixable: true, fixKind: FixRemoveDep,
			})
		}
	}

	// 3. 锁残留：lock 有非 transitive 条目、dependencies 已无。
	if in.Lock != nil {
		lockNames := make([]string, 0, len(in.Lock.Entries))
		for n := range in.Lock.Entries {
			lockNames = append(lockNames, n)
		}
		sort.Strings(lockNames)
		for _, name := range lockNames {
			e := in.Lock.Entries[name]
			if e.ResolvedFrom == LockSourceTransitive {
				continue
			}
			if _, ok := in.Deps[name]; ok {
				continue
			}
			plan.RemoveLockKeys = append(plan.RemoveLockKeys, name)
			plan.Issues = append(plan.Issues, Issue{
				Code: CodeLockDrift, Severity: "warning", Package: name,
				Message: fmt.Sprintf("kaula.lock 残留条目 %q，dependencies 已无声明", name),
				fixable: true, fixKind: FixRemoveLock,
			})
		}
	}

	sortIssues(plan.Issues)
	plan.Clean = len(plan.RemoveDeps) == 0 && len(plan.RemoveLockKeys) == 0 && len(plan.MissingDecls) == 0
	return plan
}

// ApplyTidy 将 tidy 计划写回项目文件。
//
// 只执行删除动作；missing 声明只报告不改（避免猜测版本）。
// 返回实际修改的文件列表。
func ApplyTidy(projectDir string, in TidyInput, plan *TidyPlan) ([]string, error) {
	var changed []string

	kaulaPath := filepath.Join(projectDir, "kaula.json")
	if len(plan.RemoveDeps) > 0 {
		data, err := readJSONFile(kaulaPath)
		if err != nil {
			return nil, err
		}
		var root map[string]json.RawMessage
		if err := json.Unmarshal(data, &root); err != nil {
			return nil, fmt.Errorf("parse %s: %w", kaulaPath, err)
		}
		var deps map[string]json.RawMessage
		if raw, ok := root["dependencies"]; ok {
			if err := json.Unmarshal(raw, &deps); err != nil {
				return nil, fmt.Errorf("parse dependencies in %s: %w", kaulaPath, err)
			}
		}
		removeSet := toStringSet(plan.RemoveDeps)
		for name := range removeSet {
			delete(deps, name)
		}
		if len(deps) == 0 {
			delete(root, "dependencies")
		} else {
			encoded, err := json.Marshal(deps)
			if err != nil {
				return nil, err
			}
			root["dependencies"] = encoded
		}
		out, err := json.MarshalIndent(root, "", "  ")
		if err != nil {
			return nil, err
		}
		if err := writeAtomicFile(kaulaPath, append(out, '\n')); err != nil {
			return nil, err
		}
		changed = append(changed, kaulaPath)
	}

	if len(plan.RemoveLockKeys) > 0 && in.Lock != nil {
		for _, name := range plan.RemoveLockKeys {
			delete(in.Lock.Entries, name)
			delete(in.Lock.Packages, name)
		}
		if err := SaveProjectLock(projectDir, in.Lock); err != nil {
			return nil, err
		}
		changed = append(changed, filepath.Join(projectDir, "kaula.lock"))
	}

	return changed, nil
}

// readJSONFile 读取 JSON 文件（供 ApplyTidy 使用）。
func readJSONFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return data, nil
}

// writeAtomicFile 原子写小文件（tmp + rename），与 main 包同名辅助行为一致。
func writeAtomicFile(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
