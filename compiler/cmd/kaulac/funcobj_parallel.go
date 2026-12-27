package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
)

// fragBuildTask 描述一个函数级对象（frag）的构建任务。
type fragBuildTask struct {
	Name     string   // 函数名，仅用于诊断与 verbose 输出
	ObjPath  string   // 目标 .o 路径（内容寻址，唯一）
	FragPath string   // 待编译的 .c 路径（复用时为空）
	FragSrc  string   // 待编译的 .c 内容（复用时为空）
	Args     []string // -c fragPath -o objPath 及其编译旗标（复用时为空）
	Dir      string   // 编译工作目录
	Compiler string   // C 编译器可执行名
	Prefix   []string // 编译器前缀参数
	Reused   bool     // 对象已存在，跳过编译
}

// fragCompileFn 抽象单个 frag 对象的编译落盘，便于单元测试注入。
type fragCompileFn func(cmd *exec.Cmd, objPath string) (string, error)

// compileFragObjects 并发编译函数级对象。
//
// 确定性与安全性约定：
//   - 返回的 objs 与输入 tasks 顺序严格一致（链接命令行因此逐字节确定）；
//   - verbose 日志按输入顺序生成，与 goroutine 调度无关；
//   - 按 ObjPath 去重：同名同内容的重复任务只编译一次，避免并发写同一路径；
//   - 全部待编译任务都会尝试，失败时按输入顺序返回第一个错误（诊断稳定）；
//   - 并行度复用 tuWorkers（KAULAC_TU_JOBS / NumCPU / 上限 16），jobs<=1 时退化为串行；
//   - 每个对象写自己的 .c 并经 compileToObjectAtomic 临时文件 + rename 原子落盘。
func compileFragObjects(tasks []fragBuildTask, jobs int, verboseMode bool, compile fragCompileFn) (objs []string, logs []string, compiled, reused int, err error) {
	if compile == nil {
		compile = compileToObjectAtomic
	}
	if jobs < 1 {
		jobs = 1
	}
	n := len(tasks)
	objs = make([]string, n)
	status := make([]string, n)
	failures := make([]error, n)

	// 先串行确定每个 ObjPath 的代表任务：重复项共享代表的结果，
	// 既避免并发写冲突，又不需要在 worker 间共享可变状态。
	leader := make([]int, n)
	owner := make(map[string]int, n)
	for i := range tasks {
		key := filepath.Clean(tasks[i].ObjPath)
		if j, ok := owner[key]; ok {
			leader[i] = j
		} else {
			owner[key] = i
			leader[i] = i
		}
	}

	var wg sync.WaitGroup
	sem := make(chan struct{}, jobs)
	for i := range tasks {
		if leader[i] != i {
			continue
		}
		t := tasks[i]
		if t.Reused {
			status[i] = "reused"
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, t fragBuildTask) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := os.WriteFile(t.FragPath, []byte(t.FragSrc), 0o644); err != nil {
				failures[idx] = err
				return
			}
			// 显式分配新切片：直接 append(t.Prefix, t.Args...) 在 Prefix
			// 有剩余容量时会写共享底层数组，多 worker 下构成数据竞争。
			args := make([]string, 0, len(t.Prefix)+len(t.Args))
			args = append(args, t.Prefix...)
			args = append(args, t.Args...)
			cmd := compilerCommand(t.Compiler, args...)
			cmd.Dir = t.Dir
			if out, err := compile(cmd, t.ObjPath); err != nil {
				failures[idx] = fmt.Errorf("函数 %s 对象编译失败: %w\n%s", t.Name, err, out)
				return
			}
			status[idx] = "compiled"
		}(i, t)
	}
	wg.Wait()

	if verboseMode {
		logs = make([]string, 0, n)
	}
	for i := range tasks {
		objs[i] = tasks[i].ObjPath
		st := status[i]
		fail := failures[i]
		if leader[i] != i {
			st = status[leader[i]]
			fail = failures[leader[i]]
		}
		if fail != nil {
			return nil, nil, 0, 0, fail
		}
		if st == "compiled" {
			compiled++
			if verboseMode {
				logs = append(logs, fmt.Sprintf("[Incremental] 函数编译: %s\n", tasks[i].Name))
			}
		} else {
			reused++
			if verboseMode {
				logs = append(logs, fmt.Sprintf("[Incremental] 函数复用: %s\n", tasks[i].Name))
			}
		}
	}
	return objs, logs, compiled, reused, nil
}
