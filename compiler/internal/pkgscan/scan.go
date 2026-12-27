// Package pkgscan 提供基于 parser AST 的源码 import 扫描。
//
// 与编译器主流程不同，扫描刻意跳过 import 目标的可解析性检查
// （SetSkipImportCheck(true)）：verify/tidy 要在「依赖尚未拉取」
// 或「stdlib 路径未配置」的裸项目上工作，只关心源码里写了哪些 import，
// 不关心它当前能否被解析，这样才能检出「漏声明」这类漂移。
package pkgscan

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"kaula/internal/ast"
	"kaula/internal/lexer"
	"kaula/internal/parser"
)

// ImportRef 一条源码 import 的归一化表示。
type ImportRef struct {
	Module string // import X 的 X（如 "std.io"、"somepkg"）；路径导入时为空
	Path   string // import "path" 的 path；模块导入时为空
	IsPath bool   // 是否为路径导入（import "..."）
	File   string // 来源 .kl 文件路径
	Line   int    // 行号，用于诊断定位
}

// Key 返回用于去重的稳定键。
func (r ImportRef) Key() string {
	if r.IsPath {
		return "path:" + r.Path
	}
	return "mod:" + r.Module
}

// skipDirs 扫描项目源码时不进入的目录（构建产物、依赖缓存、版本控制）。
var skipDirs = map[string]bool{
	".git": true, ".kaula": true, "build": true, "output": true,
	"target": true, "node_modules": true, "__pycache__": true,
}

// ScanFile 扫描单个 .kl 文件，返回其中所有 import（按出现顺序）。
func ScanFile(path string) ([]ImportRef, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return scanSource(path, string(data))
}

func scanSource(path, src string) ([]ImportRef, error) {
	l := lexer.NewLexer(src)
	p := parser.NewParser(l)
	// 关键：跳过 import 可解析性检查，纯取 AST。
	p.SetSkipImportCheck(true)
	// 扫描是纯分析，关闭 parser 的逐步 verbose 日志，避免污染 verify/tidy 输出。
	p.EnableLogging(false)
	prog := p.Parse()
	if prog == nil {
		return nil, fmt.Errorf("parse %s: no program returned", path)
	}

	refs := make([]ImportRef, 0, 8)
	for _, stmt := range prog.Statements {
		imp, ok := stmt.(*ast.ImportStatement)
		if !ok {
			continue
		}
		line := imp.Pos.Line
		if imp.Path != "" {
			refs = append(refs, ImportRef{Path: imp.Path, IsPath: true, File: path, Line: line})
		} else if imp.Module != "" {
			refs = append(refs, ImportRef{Module: imp.Module, File: path, Line: line})
		}
	}
	return refs, nil
}

// ScanDir 递归扫描 root 下所有 .kl 文件的 import。
// 结果按 Key 去重（同名的 import 只保留首个出现位置），并按 Key 排序，
// 保证诊断输出确定、可复现。路径导入以 "<file>:<line>" 参与排序与定位。
func ScanDir(root string) ([]ImportRef, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", root, err)
	}
	if !info.IsDir() {
		if strings.HasSuffix(root, ".kl") {
			return ScanFile(root)
		}
		return nil, fmt.Errorf("not a directory or .kl file: %s", root)
	}

	var files []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if path != root && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".kl") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk %s: %w", root, err)
	}
	sort.Strings(files)

	seen := map[string]bool{}
	var refs []ImportRef
	for _, f := range files {
		got, err := ScanFile(f)
		if err != nil {
			return nil, err
		}
		for _, r := range got {
			// 路径导入带文件位置，避免不同目录的同名路径被误去重。
			key := r.Key()
			if r.IsPath {
				key += "@" + r.File
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			refs = append(refs, r)
		}
	}
	sort.Slice(refs, func(i, j int) bool {
		a, b := refs[i], refs[j]
		ka, kb := a.Key(), b.Key()
		if ka != kb {
			return ka < kb
		}
		if a.File != b.File {
			return a.File < b.File
		}
		return a.Line < b.Line
	})
	return refs, nil
}
