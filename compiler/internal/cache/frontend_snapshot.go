package cache

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"kaula/internal/ast"
	"kaula/internal/lexer"
)

// 前端快照缓存（AST 增量编译的基础设施）。
//
// 背景：旧的整程序 .c 缓存命中点在「生成 C 之后」——即使源码一字未改，
// parse → 语义 → SOR → codegen 仍会完整跑一遍，只省掉 C 编译。
// 本文件提供两类能力：
//
//  1. CanonicalASTHash / DeclDigest / DiffDeclDigests / PropagateInvalidation：
//     剥离 Pos 等位置信息的规范化 AST 摘要、顶层声明级 diff、接口摘要隔离与
//     依赖图失效传播（函数体改动不向调用方传播，接口改动才传播）。
//  2. FrontendSnapshot：在 Stage 1 之前命中即跳过整个前端，直接复用已生成的 C
//     及其 TU 产物、usedModules、poolCapacity 等派生状态。
//
// 上下文判活（运行时头 / stdlib.json / 语义宏 / flags / 编译器构建戳 / 链接输入）
// 由调用方通过 KeyExtra 与 LinkFingerprint 传入并按内容比对；AST 摘要只负责
// 「源码这一维」，两者正交，避免 AST 不变却复用旧上下文。

const frontendSnapshotVersion = "1"

// FrontendSnapshot 是一次成功前端编译的完整可复用结果。
type FrontendSnapshot struct {
	Version          string            `json:"version"`
	KeyExtra         string            `json:"key_extra"`
	Path             string            `json:"path"`
	SourceHash       string            `json:"source_hash"`
	LexHash          string            `json:"lex_hash,omitempty"` // 剥离注释/空白后的 token 流摘要
	LinkFingerprint  string            `json:"link_fingerprint"`
	ImportHashes     map[string]string `json:"import_hashes,omitempty"`      // 快照键用：全部 .kl 文件内容摘要
	MainImportHashes map[string]string `json:"main_import_hashes,omitempty"` // 恢复给主 .c 缓存 Check 的 importFileHashes
	CHash            string            `json:"c_hash"`
	Output           string            `json:"-"` // 存于独立 .c 文件，避免 JSON 膨胀

	// 前端派生状态：命中后须原样恢复，保证下游与全量编译一致。
	UsedModules       []string          `json:"used_modules,omitempty"`
	LocalUsedModules  []string          `json:"local_used_modules,omitempty"`
	PoolCapacity      int               `json:"pool_capacity,omitempty"`
	MultiTU           bool              `json:"multi_tu,omitempty"`
	EntryTUBasename   string            `json:"entry_tu_basename,omitempty"`
	TUFiles           map[string]string `json:"-"`                        // 多 TU 生成 C 源（仅内存态；落盘到 -tu/ 目录，不进 JSON）
	TUFileHashes      map[string]string `json:"tu_file_hashes,omitempty"` // 多 TU 产物名 → 内容哈希
	EntrySource       string            `json:"-"`                        // 入口生成 C 已存独立 .c 文件，不进 JSON 重复落盘
	ErrorCount        int               `json:"error_count,omitempty"`    // 恒为 0；仅成功结果入快照
	SplitEligible     bool              `json:"split_eligible,omitempty"`
	GlobalDefsBlock   string            `json:"global_defs_block,omitempty"`
	GlobalExternBlock string            `json:"global_extern_block,omitempty"`

	// AST 维度（第 2/3 级：声明级 diff 与 TU 级失效传播）。
	TUHeaderBlock string                  `json:"tu_header_block,omitempty"` // 全量接口段摘要；变化则所有 TU 的 TUPrelude 变化
	TUASTs        map[string]string       `json:"tu_asts,omitempty"`         // TU 绝对路径 → canonical AST hash
	TULexHashes   map[string]string       `json:"tu_lex_hashes,omitempty"`   // TU 绝对路径 → token 流摘要
	TUDecls       map[string][]DeclDigest `json:"tu_decls,omitempty"`
	TUDeps        map[string][]Dependency `json:"tu_deps,omitempty"`
	TUExports     map[string]string       `json:"tu_exports,omitempty"` // 导出/顶层声明名 → 所属 TU 绝对路径
	TUREuse       map[string]TUReuseEntry `json:"tu_reuse,omitempty"`   // TU 绝对路径 → 可复用的派生产物

	// AST 维度：用于跨次构建的声明级 diff 与依赖传播。
	ASTHash string       `json:"ast_hash,omitempty"`
	Decls   []DeclDigest `json:"decls,omitempty"`
	Deps    []Dependency `json:"deps,omitempty"`
}

// DeclDigest 是单个顶层声明的规范化摘要。
// InterfaceHash 覆盖签名/布局/初值等对外可见部分（函数剔掉 Body）；
// BodyHash 只覆盖函数体。两者分离使得「改实现」不触发依赖方失效。
type DeclDigest struct {
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	InterfaceHash string `json:"interface_hash"`
	BodyHash      string `json:"body_hash,omitempty"`
}

// Dependency 记录一条「声明 → 它引用的顶层声明」依赖边。
type Dependency struct {
	From string   `json:"from"`
	To   []string `json:"to,omitempty"`
}

// ASTDiff 描述两次 AST 比对结果。
type ASTDiff struct {
	ChangedNames     []string // 任意部分发生变化的声明名
	InterfaceChanged []string // 对外接口发生变化的声明名
	BodyOnlyChanged  []string // 仅函数体变化的声明名
	Unchanged        []string
}

// IsEmpty 报告 AST 是否没有任何声明级变化。
func (d *ASTDiff) IsEmpty() bool {
	return d == nil || (len(d.ChangedNames) == 0 && len(d.InterfaceChanged) == 0 && len(d.BodyOnlyChanged) == 0)
}

// 反射序列化时跳过的位置/元信息字段。这些字段只用于报错定位，
// 不影响生成 C；不剥离的话在文件开头加一空行就会令所有缓存失效。
var skipCanonicalFields = map[string]bool{
	"Pos": true, "EndPos": true, "Source": true, "File": true,
	"Line": true, "Column": true, "Offset": true, "Filename": true,
	"StartLine": true, "StartCol": true, "EndLine": true, "EndCol": true,
}

func isPositionType(t reflect.Type) bool {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	return t.PkgPath() == "kaula/internal/ast" && t.Name() == "Position"
}

// writeCanonical 以确定性顺序写出任意 AST 值，剥掉位置信息并消除指针地址影响。
func writeCanonical(w io.Writer, v reflect.Value, seen map[uintptr]bool) {
	if !v.IsValid() {
		io.WriteString(w, "<nil>")
		return
	}
	switch v.Kind() {
	case reflect.Ptr, reflect.Interface:
		if v.IsNil() {
			io.WriteString(w, "<nil>")
			return
		}
		if v.Kind() == reflect.Interface {
			io.WriteString(w, "["+v.Elem().Type().String()+"]")
			writeCanonical(w, v.Elem(), seen)
			return
		}
		addr := v.Pointer()
		if seen[addr] {
			io.WriteString(w, "<cycle>")
			return
		}
		seen[addr] = true
		defer delete(seen, addr)
		io.WriteString(w, "*")
		writeCanonical(w, v.Elem(), seen)
	case reflect.Struct:
		if isPositionType(v.Type()) {
			io.WriteString(w, "<pos>")
			return
		}
		io.WriteString(w, "{"+v.Type().String())
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			f := t.Field(i)
			if f.PkgPath != "" && !f.IsExported() {
				// 未导出字段同样承载 AST 语义（如字面量），不能跳过；
				// 反射读取基本类型值是安全的。
			}
			if skipCanonicalFields[f.Name] {
				continue
			}
			io.WriteString(w, "|"+f.Name+":")
			writeCanonical(w, v.Field(i), seen)
		}
		io.WriteString(w, "}")
	case reflect.Slice, reflect.Array:
		fmt.Fprintf(w, "[%d:", v.Len())
		for i := 0; i < v.Len(); i++ {
			writeCanonical(w, v.Index(i), seen)
			io.WriteString(w, ",")
		}
		io.WriteString(w, "]")
	case reflect.Map:
		fmt.Fprintf(w, "map[%d:{", v.Len())
		keys := v.MapKeys()
		// key 可能是非字符串类型：按规范化文本排序，保证顺序确定。
		type kv struct {
			key  reflect.Value
			text string
		}
		pairs := make([]kv, 0, len(keys))
		for _, k := range keys {
			var sb strings.Builder
			writeCanonical(&sb, k, map[uintptr]bool{})
			pairs = append(pairs, kv{key: k, text: sb.String()})
		}
		sort.Slice(pairs, func(i, j int) bool { return pairs[i].text < pairs[j].text })
		for i := range pairs {
			io.WriteString(w, pairs[i].text+":")
			writeCanonical(w, v.MapIndex(pairs[i].key), seen)
			io.WriteString(w, ",")
		}
		io.WriteString(w, "}")
	case reflect.String:
		s := v.String()
		fmt.Fprintf(w, "s%d:%s", len(s), s)
	case reflect.Bool:
		if v.Bool() {
			io.WriteString(w, "b1")
		} else {
			io.WriteString(w, "b0")
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		fmt.Fprintf(w, "i%d", v.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		fmt.Fprintf(w, "u%d", v.Uint())
	case reflect.Float32, reflect.Float64:
		fmt.Fprintf(w, "f%v", v.Float())
	default:
		// func / chan / unsafe.Pointer 等不承载源码语义。
		io.WriteString(w, "<opaque:"+v.Type().String()+">")
	}
}

func canonicalText(v interface{}) string {
	var sb strings.Builder
	writeCanonical(&sb, reflect.ValueOf(v), map[uintptr]bool{})
	return sb.String()
}

func sha256Text(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// LexicalCanonicalHash 计算剥离注释/空白后的 token 流摘要。
// 词法流一致 ⇒ 语法树必然一致，可作为前端快照 O(tokens) 快速判等，
// 避免对纯注释/空白改动重复跑 parser + 反射式 CanonicalASTHash。
func LexicalCanonicalHash(src string) string {
	l := lexer.NewLexer(src)
	h := sha256.New()
	var buf [8]byte
	for {
		tk := l.Next()
		if tk.Type == lexer.TOKEN_EOF {
			break
		}
		binary.LittleEndian.PutUint64(buf[:], uint64(tk.Type))
		h.Write(buf[:])
		h.Write([]byte(tk.Value))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// CanonicalASTHash 返回剥离位置信息后的整棵 AST 稳定摘要。
func CanonicalASTHash(program *ast.Program) string {
	if program == nil {
		return sha256Text("<nil-program>")
	}
	return sha256Text(canonicalText(program))
}

func declName(stmt ast.Statement) string {
	if stmt == nil {
		return ""
	}
	v := reflect.ValueOf(stmt)
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return ""
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return ""
	}
	f := v.FieldByName("Name")
	if !f.IsValid() {
		return ""
	}
	for f.Kind() == reflect.Ptr || f.Kind() == reflect.Interface {
		if f.IsNil() {
			return ""
		}
		f = f.Elem()
	}
	if f.Kind() == reflect.Struct {
		if n := f.FieldByName("Name"); n.IsValid() && n.Kind() == reflect.String {
			return n.String()
		}
	}
	if f.Kind() == reflect.String {
		return f.String()
	}
	return ""
}

func declKind(stmt ast.Statement) string {
	t := reflect.TypeOf(stmt)
	if t == nil {
		return ""
	}
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	return t.Name()
}

func hasBodyField(stmt ast.Statement) bool {
	v := reflect.ValueOf(stmt)
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return false
		}
		v = v.Elem()
	}
	return v.Kind() == reflect.Struct && v.FieldByName("Body").IsValid()
}

// bodyStrippedCopy 返回把 Body 字段置零的语句副本（仅用于接口摘要）。
func bodyStrippedCopy(stmt ast.Statement) ast.Statement {
	v := reflect.ValueOf(stmt)
	if v.Kind() != reflect.Ptr || v.IsNil() {
		return stmt
	}
	clone := reflect.New(v.Elem().Type())
	clone.Elem().Set(v.Elem())
	if body := clone.Elem().FieldByName("Body"); body.IsValid() && body.CanSet() {
		body.Set(reflect.Zero(body.Type()))
	}
	return clone.Interface().(ast.Statement)
}

func bodyCanonicalHash(stmt ast.Statement) string {
	v := reflect.ValueOf(stmt)
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return ""
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return ""
	}
	f := v.FieldByName("Body")
	if !f.IsValid() {
		return ""
	}
	var sb strings.Builder
	writeCanonical(&sb, f, map[uintptr]bool{})
	return sha256Text(sb.String())
}

// ExtractDeclDigests 为每个顶层声明生成 (接口摘要, 函数体摘要)。
func ExtractDeclDigests(program *ast.Program) []DeclDigest {
	if program == nil {
		return nil
	}
	out := make([]DeclDigest, 0, len(program.Statements))
	for _, stmt := range program.Statements {
		name := declName(stmt)
		if name == "" {
			name = fmt.Sprintf("#%s", declKind(stmt))
		}
		d := DeclDigest{
			Name:          name,
			Kind:          declKind(stmt),
			InterfaceHash: sha256Text(canonicalText(bodyStrippedCopy(stmt))),
		}
		if hasBodyField(stmt) {
			d.BodyHash = bodyCanonicalHash(stmt)
		}
		out = append(out, d)
	}
	return out
}

// ExtractDependencies 收集每个顶层声明直接引用的顶层声明名，构成依赖图。
// 依赖图用于「接口变化时的失效传播」，而不是全量重编。
func ExtractDependencies(program *ast.Program) []Dependency {
	if program == nil {
		return nil
	}
	names := make(map[string]bool)
	decls := make([]string, 0, len(program.Statements))
	for _, stmt := range program.Statements {
		name := declName(stmt)
		if name == "" {
			name = fmt.Sprintf("#%s", declKind(stmt))
		}
		names[name] = true
		decls = append(decls, name)
	}
	out := make([]Dependency, 0, len(program.Statements))
	for _, stmt := range program.Statements {
		name := declName(stmt)
		if name == "" {
			name = fmt.Sprintf("#%s", declKind(stmt))
		}
		refs := make(map[string]bool)
		collectIdentifiers(reflect.ValueOf(stmt), names, refs, map[uintptr]bool{})
		var to []string
		for r := range refs {
			if r != name {
				to = append(to, r)
			}
		}
		sort.Strings(to)
		out = append(out, Dependency{From: name, To: to})
	}
	_ = decls
	return out
}

func collectIdentifiers(v reflect.Value, names map[string]bool, out map[string]bool, seen map[uintptr]bool) {
	if !v.IsValid() {
		return
	}
	switch v.Kind() {
	case reflect.Ptr:
		if v.IsNil() {
			return
		}
		addr := v.Pointer()
		if seen[addr] {
			return
		}
		seen[addr] = true
		defer delete(seen, addr)
		collectIdentifiers(v.Elem(), names, out, seen)
	case reflect.Interface:
		if !v.IsNil() {
			collectIdentifiers(v.Elem(), names, out, seen)
		}
	case reflect.Struct:
		if v.Type().PkgPath() == "kaula/internal/ast" && v.Type().Name() == "Identifier" {
			if n := v.FieldByName("Name"); n.IsValid() && n.Kind() == reflect.String && names[n.String()] {
				out[n.String()] = true
			}
		}
		for i := 0; i < v.NumField(); i++ {
			if skipCanonicalFields[v.Type().Field(i).Name] {
				continue
			}
			collectIdentifiers(v.Field(i), names, out, seen)
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			collectIdentifiers(v.Index(i), names, out, seen)
		}
	case reflect.Map:
		for _, k := range v.MapKeys() {
			collectIdentifiers(k, names, out, seen)
			collectIdentifiers(v.MapIndex(k), names, out, seen)
		}
	}
}

// DiffDeclDigests 比较两次构建的顶层声明摘要，区分「接口变化」与「仅函数体变化」。
func DiffDeclDigests(old, cur []DeclDigest) *ASTDiff {
	d := &ASTDiff{}
	oldByName := make(map[string]DeclDigest, len(old))
	for _, x := range old {
		oldByName[x.Name] = x
	}
	curByName := make(map[string]DeclDigest, len(cur))
	for _, x := range cur {
		curByName[x.Name] = x
	}
	seen := make(map[string]bool)
	for _, name := range sortedKeys(curByName) {
		seen[name] = true
		n, o := curByName[name], oldByName[name]
		if o.Name == "" || o.InterfaceHash != n.InterfaceHash || o.Kind != n.Kind {
			d.ChangedNames = append(d.ChangedNames, name)
			d.InterfaceChanged = append(d.InterfaceChanged, name)
		} else if o.BodyHash != n.BodyHash {
			d.ChangedNames = append(d.ChangedNames, name)
			d.BodyOnlyChanged = append(d.BodyOnlyChanged, name)
		} else {
			d.Unchanged = append(d.Unchanged, name)
		}
	}
	for _, name := range sortedKeys(oldByName) {
		if !seen[name] {
			d.ChangedNames = append(d.ChangedNames, name)
			d.InterfaceChanged = append(d.InterfaceChanged, name)
		}
	}
	sort.Strings(d.ChangedNames)
	sort.Strings(d.InterfaceChanged)
	sort.Strings(d.BodyOnlyChanged)
	return d
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// PropagateInvalidation 按「接口变化才传播」的规则计算需要重编的声明集合。
// deps 为 From → 它引用的声明列表；本函数反向求闭包。
func PropagateInvalidation(diff *ASTDiff, deps []Dependency) map[string]bool {
	out := make(map[string]bool)
	if diff == nil || diff.IsEmpty() {
		return out
	}
	for _, n := range diff.InterfaceChanged {
		out[n] = true
	}
	for _, n := range diff.BodyOnlyChanged {
		out[n] = true
	}
	// 反向边：被依赖者 → 依赖者。接口变化沿反向边传播；
	// 仅函数体变化不传播（调用方生成的 C 不含被调函数体）。
	reverse := make(map[string][]string)
	for _, d := range deps {
		for _, to := range d.To {
			reverse[to] = append(reverse[to], d.From)
		}
	}
	queue := append([]string{}, diff.InterfaceChanged...)
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, dep := range reverse[cur] {
			if !out[dep] {
				out[dep] = true
				queue = append(queue, dep)
			}
		}
	}
	return out
}

// snapshotKey 将所有上下文维度与源码维度一次混入键，避免各级缓存各维护一份清单。
func snapshotKey(keyExtra, absPath, sourceHash, linkFingerprint string, importHashes map[string]string) string {
	var sb strings.Builder
	sb.WriteString(frontendSnapshotVersion)
	sb.WriteByte('|')
	sb.WriteString(keyExtra)
	sb.WriteByte('|')
	sb.WriteString(absPath)
	sb.WriteByte('|')
	sb.WriteString(sourceHash)
	sb.WriteByte('|')
	sb.WriteString(linkFingerprint)
	sb.WriteByte('|')
	for _, k := range sortedKeys(importHashes) {
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(importHashes[k])
		sb.WriteByte(';')
	}
	return sha256Text(sb.String())
}

// FRONTEND_DIR 是前端快照的固定子目录名。
const frontendDirName = "frontend"

// frontend-run 是快照命中后物化多 TU 产物的独立运行目录（内容寻址）。
const frontendRunDirName = "frontend-run"

var (
	// frontendSnapPerGroup 同一上下文分组（keyExtra|linkFP|path）下保留的最新快照数。
	// 快照键混入源哈希，每次源码改动都会生成一条新条目；旧条目对当前构建不可达，
	// 只保留最近若干份，避免缓存目录随编辑次数线性膨胀。
	frontendSnapPerGroup = 2
	// frontendSnapMaxTotal 全部前端快照条目数上限；超出后按最旧优先淘汰。
	frontendSnapMaxTotal = 32
)

func (m *CacheManager) frontendEntries() []os.FileInfo {
	if m == nil {
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(m.dir, frontendDirName))
	if err != nil {
		return nil
	}
	out := make([]os.FileInfo, 0, len(entries))
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		if info, err := de.Info(); err == nil {
			out = append(out, info)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ModTime().After(out[j].ModTime()) })
	return out
}

// readSnapshotJSON 只读取并解析快照清单 JSON（不读大体积的 .c 与 -tu 产物）。
// 残缺/半写/版本不符的条目返回 nil，由调用方按未命中处理。廉价元数据比对优先走
// 这一层，避免为上下文/源码都不匹配的快照白读整份生成 C 与全部 TU 产物。
func (m *CacheManager) readSnapshotJSON(jsonPath string) *FrontendSnapshot {
	raw, err := os.ReadFile(jsonPath)
	if err != nil {
		return nil
	}
	var snap FrontendSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil
	}
	if snap.Version != frontendSnapshotVersion {
		return nil
	}
	return &snap
}

// verifySnapshotContent 在廉价元数据比对通过后，读取并校验配套的 .c 与多 TU 产物。
// 校验通过时把生成 C 填入 snap.Output；任一产物残缺/哈希不符返回 false。
func (m *CacheManager) verifySnapshotContent(base string, snap *FrontendSnapshot) bool {
	cCode, err := os.ReadFile(base + ".c")
	if err != nil || snap.CHash != HashContent(cCode) {
		return false
	}
	snap.Output = string(cCode)
	// 多 TU 的产物逐个按内容哈希校验，防止残缺缓存导致链接期 undefined symbol。
	// 产物源只落在 -tu/ 目录，JSON 里只存哈希，不重复内嵌完整 C 源。
	for name, wantHash := range snap.TUFileHashes {
		b, err := os.ReadFile(filepath.Join(base+"-tu", name))
		if err != nil || HashContent(b) != wantHash {
			return false
		}
	}
	return true
}

// FrontendCheck 在 Stage 1 之前检查前端快照是否可复用（第 1 级：纯文件哈希，零 parse）。
// 只读取上次快照登记的参与编译的 .kl 文件并核对内容哈希；
// 只要入口源文本 + 参与编译的全部 .kl + 上下文代次一致，就跳过整个前端。
func (m *CacheManager) FrontendCheck(absPath string, data []byte, keyExtra, contextFP string) *FrontendSnapshot {
	if m == nil {
		return nil
	}
	srcHash := HashContent(data)
	dataLex := LexicalCanonicalHash(string(data))
	for _, info := range m.frontendEntries() {
		base := filepath.Join(m.dir, frontendDirName, strings.TrimSuffix(info.Name(), ".json"))
		snap := m.readSnapshotJSON(base + ".json")
		if snap == nil {
			continue
		}
		// 廉价元数据先比对：上下文/路径不匹配时直接跳过，避免读取大体积 C 与 TU 产物。
		if snap.KeyExtra != keyExtra || snap.LinkFingerprint != contextFP || snap.Path != absPath {
			continue
		}
		if snap.SourceHash != srcHash {
			// 源文本不同：仅当 token 流（剥离注释/空白）与快照登记的所有 TU 一致时才快路径命中；
			// 旧快照无 LexHash 时退回第 2/3 级 AST 探针。
			if snap.LexHash == "" || snap.LexHash != dataLex {
				continue
			}
			lexOK := true
			for p, want := range snap.TULexHashes {
				b, err := os.ReadFile(p)
				if err != nil || want != LexicalCanonicalHash(string(b)) {
					lexOK = false
					break
				}
			}
			if !lexOK {
				continue
			}
		}
		// 廉价字段通过后再读 .c / -tu 做内容指纹校验。
		if !m.verifySnapshotContent(base, snap) {
			continue
		}
		cur := make(map[string]string, len(snap.ImportHashes))
		ok := true
		for p, want := range snap.ImportHashes {
			b, err := os.ReadFile(p)
			if err != nil || HashContent(b) != want {
				ok = false
				break
			}
			cur[p] = want
		}
		if !ok {
			continue
		}
		return snap
	}
	return nil
}

// FrontendStore 原子写入前端快照与生成的 C（以及多 TU 产物）。
func (m *CacheManager) FrontendStore(absPath string, data []byte, snap *FrontendSnapshot, keyExtra, contextFP string, importHashes map[string]string) error {
	if m == nil || snap == nil {
		return nil
	}
	key := snapshotKey(keyExtra, absPath, HashContent(data), contextFP, importHashes)
	dir := filepath.Join(m.dir, frontendDirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	cCode := snap.Output
	snap.Version = frontendSnapshotVersion
	snap.KeyExtra = keyExtra
	snap.Path = absPath
	snap.SourceHash = HashContent(data)
	snap.LinkFingerprint = contextFP
	snap.ImportHashes = importHashes
	snap.MainImportHashes = importHashes
	snap.CHash = HashContent([]byte(cCode))
	if err := writeAtomic(filepath.Join(dir, key+".c"), []byte(cCode), 0o644); err != nil {
		return err
	}
	if len(snap.TUFiles) > 0 {
		tuDir := filepath.Join(dir, key+"-tu")
		if err := os.MkdirAll(tuDir, 0o755); err != nil {
			return err
		}
		snap.TUFileHashes = make(map[string]string, len(snap.TUFiles))
		for name, src := range snap.TUFiles {
			if err := writeAtomic(filepath.Join(tuDir, name), []byte(src), 0o644); err != nil {
				return err
			}
			snap.TUFileHashes[name] = HashContent([]byte(src))
		}
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(dir, key+".json"), raw, 0o644); err != nil {
		return err
	}
	// 落盘后顺手淘汰不可达的旧快照，避免缓存随连续编辑无限增长。
	m.CleanFrontendSnapshots()
	return nil
}

// frontendSnapRef 是一条前端快照的轻量登记信息（只读 JSON，不读大体积 C 产物）。
type frontendSnapRef struct {
	base  string
	mtime time.Time
	group string
}

// frontendSnapGroupKey 以「影响复用上下文」的维度分组快照；源码哈希/导入哈希不同
// 但属于同一项目上下文的条目归为一组，组内按时间淘汰。
func frontendSnapGroupKey(snap *FrontendSnapshot) string {
	return snap.KeyExtra + "\x00" + snap.LinkFingerprint + "\x00" + snap.Path
}

// CleanFrontendSnapshots 淘汰不可达的旧前端快照：
//  1. 同一上下文分组只保留最近 frontendSnapPerGroup 份；
//  2. 总条目超过 frontendSnapMaxTotal 时，在分组保留集合之外按最旧优先继续淘汰；
//  3. 配套的 .c、-tu/ 产物目录与已无对应快照的 frontend-run/ 物化目录一并删除。
//
// 任何残缺/半写条目都按未命中处理，不淘汰其产物（保守保留，等下一轮再校验）。
func (m *CacheManager) CleanFrontendSnapshots() {
	if m == nil {
		return
	}
	dir := filepath.Join(m.dir, frontendDirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	refs := make([]frontendSnapRef, 0, len(entries))
	byGroup := make(map[string][]frontendSnapRef)
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		jsonPath := filepath.Join(dir, de.Name())
		snap := m.readSnapshotJSON(jsonPath)
		if snap == nil {
			continue
		}
		info, _ := de.Info()
		ref := frontendSnapRef{
			base:  filepath.Join(dir, strings.TrimSuffix(de.Name(), ".json")),
			mtime: info.ModTime(),
			group: frontendSnapGroupKey(snap),
		}
		refs = append(refs, ref)
		byGroup[ref.group] = append(byGroup[ref.group], ref)
	}

	keep := make(map[string]bool, len(refs))
	for _, list := range byGroup {
		sort.Slice(list, func(i, j int) bool { return list[i].mtime.After(list[j].mtime) })
		for i := 0; i < len(list) && i < frontendSnapPerGroup; i++ {
			keep[list[i].base] = true
		}
	}

	// 总数超限：分组保留集合内按时间从新到旧排序，超出上限的最旧条目淘汰。
	if len(refs) > frontendSnapMaxTotal {
		survivors := make([]frontendSnapRef, 0, len(refs))
		for _, r := range refs {
			if keep[r.base] {
				survivors = append(survivors, r)
			}
		}
		sort.Slice(survivors, func(i, j int) bool { return survivors[i].mtime.After(survivors[j].mtime) })
		for i := frontendSnapMaxTotal; i < len(survivors); i++ {
			keep[survivors[i].base] = false
		}
	}

	keptKeys := make(map[string]bool)
	for _, r := range refs {
		if keep[r.base] {
			keptKeys[filepath.Base(r.base)] = true
			continue
		}
		m.removeFrontendSnapshot(r.base)
	}
	m.cleanupOrphanRunDirs(keptKeys)
}

// removeFrontendSnapshot 删除一条快照的 JSON、生成 C 与配套 TU 产物目录。
func (m *CacheManager) removeFrontendSnapshot(base string) {
	_ = os.Remove(base + ".json")
	_ = os.Remove(base + ".c")
	_ = os.RemoveAll(base + "-tu")
}

// cleanupOrphanRunDirs 删除已无对应快照的 frontend-run/<key> 物化目录。
// key 与快照文件名同源（snapshotKey 的十六进制），缺失对应快照即视为孤儿。
func (m *CacheManager) cleanupOrphanRunDirs(keptKeys map[string]bool) {
	runDir := filepath.Join(m.dir, frontendRunDirName)
	entries, err := os.ReadDir(runDir)
	if err != nil {
		return
	}
	for _, de := range entries {
		if !de.IsDir() {
			continue
		}
		if !keptKeys[de.Name()] {
			_ = os.RemoveAll(filepath.Join(runDir, de.Name()))
		}
	}
}

// MaterializeFrontendTUDir 把快照中的多 TU 产物物化到独立运行目录再交给链接器。
// 不能直接复用快照目录：runMultiTU 会在 tuDir 下创建 obj/ 并重写 TU 源，
// 直接复用会污染缓存并与并发构建冲突。
func (m *CacheManager) MaterializeFrontendTUDir(absPath string, data []byte, snap *FrontendSnapshot, keyExtra, linkFingerprint string, importHashes map[string]string) string {
	if m == nil || snap == nil || len(snap.TUFileHashes) == 0 {
		return ""
	}
	key := snapshotKey(keyExtra, absPath, HashContent(data), linkFingerprint, importHashes)
	runDir := filepath.Join(m.dir, "frontend-run", key)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return ""
	}
	// 产物源只存快照 -tu/ 目录（JSON 内只存哈希），物化时从这里复制到运行目录。
	srcDir := filepath.Join(m.dir, frontendDirName, key+"-tu")
	for name, wantHash := range snap.TUFileHashes {
		// 跳过路径穿越，防止异常缓存条目写出目录外。
		if filepath.Base(name) != name || !strings.HasSuffix(name, ".tu.c") {
			continue
		}
		p := filepath.Join(runDir, name)
		if b, err := os.ReadFile(p); err == nil && HashContent(b) == wantHash {
			continue
		}
		b, err := os.ReadFile(filepath.Join(srcDir, name))
		if err != nil || HashContent(b) != wantHash {
			return ""
		}
		if err := writeAtomic(p, b, 0o644); err != nil {
			return ""
		}
	}
	return runDir
}

// SnapshotOfProgram 从 AST 与派生状态构造可写入的前端快照。
func SnapshotOfProgram(program *ast.Program, output string) *FrontendSnapshot {
	return &FrontendSnapshot{
		Output:      output,
		ASTHash:     CanonicalASTHash(program),
		Decls:       ExtractDeclDigests(program),
		Deps:        ExtractDependencies(program),
		EntrySource: output,
	}
}

// ContentDigestOfKLFiles 返回若干目录下全部 .kl 源文件的内容摘要。
//
// 设计取舍：不复制 parser 的本地导入解析规则（相对路径 / 库目录 / kaula.json），
// 而是直接对相关目录内所有 .kl 文件取内容哈希。任何源码改动都必然体现到这个
// 摘要里，杜绝「漏扫某个导入文件导致错误命中」；成本只是读若干文本文件，
// 远小于完整前端。
func ContentDigestOfKLFiles(dirs ...string) (map[string]string, string) {
	files := make(map[string]string)
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			continue
		}
		_ = filepath.Walk(abs, func(path string, info os.FileInfo, err error) error {
			if err != nil || info == nil {
				return nil
			}
			if info.IsDir() {
				if info.Name() == "cache" || info.Name() == ".git" || info.Name() == "build" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".kl") {
				return nil
			}
			data, rerr := os.ReadFile(path)
			if rerr != nil {
				return nil
			}
			files[path] = HashContent(data)
			return nil
		})
	}
	var sb strings.Builder
	for _, k := range sortedKeys(files) {
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(files[k])
		sb.WriteByte(';')
	}
	return files, sha256Text(sb.String())
}

// TUPlan 描述基于 AST diff 与接口摘要隔离的多 TU 失效计划。
type TUPlan struct {
	Reusable []string // 可直接复用上次生成 C 的 TU（绝对路径）
	Stale    []string // 需要重跑语义与代码生成的 TU（绝对路径）
	Diff     *ASTDiff // 声明级 diff 摘要（诊断用）
	Reason   string   // 整体失效原因（空表示按 Reusable/Stale 局部更新）
}

// PlanTUInvalidation 计算哪些 TU 可以跳过前端、哪些必须重生成。
//
// 规则（由保守到精细）：
//  1. 全量接口段（TUHeaderBlock）变化 → 所有 TU 的 TUPrelude 都变，全量失效；
//  2. 某个 TU 的 canonical AST 完全一致 → 直接复用；
//  3. 某个 TU 的 AST 有变化：
//     - 仅函数体变化（接口摘要不变）→ 只该 TU 失效，不向依赖它的 TU 传播；
//     - 导出接口/类型布局变化 → 该 TU 失效，并沿「声明依赖 + 跨 TU 导出引用」
//     反向传播给所有依赖方。
func PlanTUInvalidation(snap *FrontendSnapshot, curHeaderBlock string,
	curASTs map[string]string, curDecls map[string][]DeclDigest, curDeps map[string][]Dependency) *TUPlan {
	plan := &TUPlan{Diff: &ASTDiff{}}
	if snap == nil || len(snap.TUASTs) == 0 {
		plan.Reason = "no-snapshot"
		return plan
	}
	// 快照集合与当前集合不一致（增删 TU）→ 保守全量失效。
	if len(snap.TUASTs) != len(curASTs) {
		plan.Reason = "tu-set-changed"
		return plan
	}
	for tu := range curASTs {
		if _, ok := snap.TUASTs[tu]; !ok {
			plan.Reason = "tu-set-changed"
			return plan
		}
	}
	if snap.TUHeaderBlock != curHeaderBlock {
		plan.Reason = "interface-header-changed"
		return plan
	}

	// 跨 TU 反向依赖：若 TU A 引用了 TU B 导出的声明，则 A 依赖 B。
	ownerOf := snap.TUExports
	reverseTU := make(map[string][]string)
	for tu, deps := range curDeps {
		for _, d := range deps {
			for _, to := range d.To {
				if owner, ok := ownerOf[to]; ok && owner != "" && owner != tu {
					reverseTU[owner] = append(reverseTU[owner], tu)
				}
			}
		}
	}

	staleSet := make(map[string]bool)
	for tu, astHash := range curASTs {
		if snap.TUASTs[tu] == astHash {
			continue
		}
		staleSet[tu] = true
		d := DiffDeclDigests(snap.TUDecls[tu], curDecls[tu])
		plan.Diff.ChangedNames = append(plan.Diff.ChangedNames, d.ChangedNames...)
		plan.Diff.InterfaceChanged = append(plan.Diff.InterfaceChanged, d.InterfaceChanged...)
		plan.Diff.BodyOnlyChanged = append(plan.Diff.BodyOnlyChanged, d.BodyOnlyChanged...)
		// 仅当本 TU 的对外接口变化时，才向依赖它的其他 TU 传播。
		if len(d.InterfaceChanged) > 0 {
			prop := PropagateInvalidation(d, curDeps[tu])
			for name := range prop {
				if owner, ok := ownerOf[name]; ok && owner != "" {
					staleSet[owner] = true
				}
			}
			for _, depTU := range reverseTU[tu] {
				staleSet[depTU] = true
			}
		}
	}
	sort.Strings(plan.Diff.ChangedNames)
	sort.Strings(plan.Diff.InterfaceChanged)
	sort.Strings(plan.Diff.BodyOnlyChanged)
	for tu := range curASTs {
		if staleSet[tu] {
			plan.Stale = append(plan.Stale, tu)
		} else {
			plan.Reusable = append(plan.Reusable, tu)
		}
	}
	sort.Strings(plan.Stale)
	sort.Strings(plan.Reusable)
	return plan
}

// TUReuseEntry 是单个本地 TU 的可复用派生产物，足以在 AST 未变时
// 跳过其语义分析与代码生成，同时保持 localCompileState 的符号表一致。
type TUReuseEntry struct {
	ASTHash          string   `json:"ast_hash"`
	Source           string   `json:"source,omitempty"`   // TU 模式完整 C 源
	AllCode          string   `json:"all_code,omitempty"` // 单 TU 注入模式函数定义
	Prelude          string   `json:"prelude,omitempty"`
	Header           string   `json:"header,omitempty"`
	GenericDefs      []string `json:"generic_defs,omitempty"`
	UsedModules      []string `json:"used_modules,omitempty"`
	LocalHeaders     []string `json:"local_headers,omitempty"`
	PubFuncs         []string `json:"pub_funcs,omitempty"`
	ExportFuncs      []string `json:"export_funcs,omitempty"`
	DefinedGenerics  []string `json:"defined_generics,omitempty"`
	ProbeGenerics    []string `json:"probe_generics,omitempty"`
	ProbeGenericDefs []string `json:"probe_generic_defs,omitempty"`
	ProbeCaptured    bool     `json:"probe_captured,omitempty"` // 已采集 probe 所需的实例清单，可供 probe 阶段复用
	TUGenerics       []string `json:"tu_generics,omitempty"`
}

// FindEquivalentSnapshot 在当前上下文（keyExtra + contextFP）下查找最新的前端快照。
// 用于源码文本变动但 AST 未变（注释/空白/位置变化），以及 AST 部分变动时的
// TU 级失效传播：只看上下文一致的快照，绝不跨上下文复用。
func (m *CacheManager) FindEquivalentSnapshot(keyExtra, contextFP, entryPath string) *FrontendSnapshot {
	if m == nil {
		return nil
	}
	for _, info := range m.frontendEntries() {
		base := filepath.Join(m.dir, frontendDirName, strings.TrimSuffix(info.Name(), ".json"))
		snap := m.readSnapshotJSON(base + ".json")
		if snap == nil {
			continue
		}
		if snap.KeyExtra != keyExtra || snap.LinkFingerprint != contextFP {
			continue
		}
		if len(snap.TUASTs) == 0 || snap.Path != entryPath {
			continue
		}
		if _, ok := snap.TUASTs[entryPath]; !ok {
			continue
		}
		if !m.verifySnapshotContent(base, snap) {
			continue
		}
		return snap
	}
	return nil
}
