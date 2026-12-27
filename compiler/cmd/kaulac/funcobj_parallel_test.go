package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func makeFragTasks(dir string, n int) []fragBuildTask {
	tasks := make([]fragBuildTask, 0, n)
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("f_%03d", i)
		tasks = append(tasks, fragBuildTask{
			Name:     name,
			ObjPath:  filepath.Join(dir, fmt.Sprintf("frag-%s.o", name)),
			FragPath: filepath.Join(dir, fmt.Sprintf("frag-%s.c", name)),
			FragSrc:  "int " + name + "(int x) { return x + 1; }\n",
			Args:     []string{"-c", filepath.Join(dir, fmt.Sprintf("frag-%s.c", name)), "-o", filepath.Join(dir, fmt.Sprintf("frag-%s.o", name))},
			Dir:      dir,
			Compiler: "clang",
		})
	}
	return tasks
}

// 并发完成时，对象顺序与 verbose 日志必须严格与输入顺序一致。
func TestCompileFragObjectsDeterministicOrder(t *testing.T) {
	dir := t.TempDir()
	tasks := makeFragTasks(dir, 12)
	var concurrent atomic.Int32
	var peak atomic.Int32
	gotArgs := make([][]string, len(tasks))

	compile := func(cmd *exec.Cmd, objPath string) (string, error) {
		cur := concurrent.Add(1)
		for {
			p := peak.Load()
			if cur <= p || peak.CompareAndSwap(p, cur) {
				break
			}
		}
		defer concurrent.Add(-1)
		// 倒序延迟制造乱序完成
		idx := -1
		for i, tk := range tasks {
			if tk.ObjPath == objPath {
				idx = i
				break
			}
		}
		if idx < 0 {
			t.Errorf("unexpected objPath %s", objPath)
			return "", errors.New("unexpected objPath")
		}
		gotArgs[idx] = append([]string(nil), cmd.Args...)
		time.Sleep(time.Duration(12-idx) * time.Millisecond)
		return "", nil
	}

	objs, logs, compiled, reused, err := compileFragObjects(tasks, 4, true, compile)
	if err != nil {
		t.Fatal(err)
	}
	if compiled != len(tasks) || reused != 0 {
		t.Fatalf("compiled=%d reused=%d, want %d/0", compiled, reused, len(tasks))
	}
	if peak.Load() < 2 {
		t.Fatalf("expected real parallelism, peak=%d", peak.Load())
	}
	wantObjs := make([]string, len(tasks))
	wantLogs := make([]string, 0, len(tasks))
	for i, tk := range tasks {
		wantObjs[i] = tk.ObjPath
		wantLogs = append(wantLogs, fmt.Sprintf("[Incremental] 函数编译: %s\n", tk.Name))
	}
	if !reflect.DeepEqual(objs, wantObjs) {
		t.Fatalf("objs order mismatch:\n got %v\nwant %v", objs, wantObjs)
	}
	if !reflect.DeepEqual(logs, wantLogs) {
		t.Fatalf("logs order mismatch:\n got %v\nwant %v", logs, wantLogs)
	}
	for i, args := range gotArgs {
		if len(args) < 4 || args[len(args)-1] != tasks[i].ObjPath {
			t.Fatalf("task %d args tail = %v", i, args)
		}
	}
}

// 复用对象不触发编译；日志按输入顺序标注复用/编译。
func TestCompileFragObjectsReuseAndSerial(t *testing.T) {
	dir := t.TempDir()
	tasks := makeFragTasks(dir, 4)
	tasks[1].Reused = true
	tasks[3].Reused = true
	calls := 0
	compile := func(cmd *exec.Cmd, objPath string) (string, error) {
		calls++
		return "", nil
	}
	objs, logs, compiled, reused, err := compileFragObjects(tasks, 1, true, compile)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || compiled != 2 || reused != 2 {
		t.Fatalf("calls=%d compiled=%d reused=%d, want 2/2/2", calls, compiled, reused)
	}
	want := []string{
		"[Incremental] 函数编译: f_000\n",
		"[Incremental] 函数复用: f_001\n",
		"[Incremental] 函数编译: f_002\n",
		"[Incremental] 函数复用: f_003\n",
	}
	if !reflect.DeepEqual(logs, want) {
		t.Fatalf("logs mismatch:\n got %v\nwant %v", logs, want)
	}
	if len(objs) != 4 {
		t.Fatalf("objs len = %d", len(objs))
	}
}

// 相同 ObjPath 的重复任务只编译一次（避免并发写同一路径），
// 且所有重复项共享同一结果对象。
func TestCompileFragObjectsDedup(t *testing.T) {
	dir := t.TempDir()
	tasks := makeFragTasks(dir, 3)
	tasks = append(tasks, tasks[1], tasks[0])
	var calls atomic.Int32
	compile := func(cmd *exec.Cmd, objPath string) (string, error) {
		calls.Add(1)
		return "", nil
	}
	objs, _, compiled, reused, err := compileFragObjects(tasks, 4, false, compile)
	if err != nil {
		t.Fatal(err)
	}
	// 实际 clang 调用按唯一 ObjPath 去重为 3；统计口径与 verbose 日志按任务计（5 个编译、0 个复用）。
	if calls.Load() != 3 || compiled != 5 || reused != 0 {
		t.Fatalf("calls=%d compiled=%d reused=%d, want 3/5/0", calls.Load(), compiled, reused)
	}
	want := []string{tasks[0].ObjPath, tasks[1].ObjPath, tasks[2].ObjPath, tasks[1].ObjPath, tasks[0].ObjPath}
	if !reflect.DeepEqual(objs, want) {
		t.Fatalf("objs mismatch:\n got %v\nwant %v", objs, want)
	}
}

// 多个任务失败时，稳定返回输入顺序中第一个失败者的诊断。
func TestCompileFragObjectsFailureOrder(t *testing.T) {
	dir := t.TempDir()
	tasks := makeFragTasks(dir, 4)
	compile := func(cmd *exec.Cmd, objPath string) (string, error) {
		if strings.Contains(objPath, "f_001") {
			time.Sleep(15 * time.Millisecond)
			return "err-1", errors.New("boom-1")
		}
		if strings.Contains(objPath, "f_002") {
			return "err-2", errors.New("boom-2")
		}
		return "", nil
	}
	for i := 0; i < 10; i++ {
		_, _, _, _, err := compileFragObjects(tasks, 4, true, compile)
		if err == nil || !strings.Contains(err.Error(), "函数 f_001 对象编译失败") || !strings.Contains(err.Error(), "err-1") {
			t.Fatalf("iteration %d: expected first failure f_001, got %v", i, err)
		}
	}
}

// 真实 clang 并发编译：原子落盘与 .c 内容正确，无半成品对象。
func TestCompileFragObjectsRealClang(t *testing.T) {
	if _, err := exec.LookPath("clang"); err != nil {
		t.Skip("clang unavailable")
	}
	dir := t.TempDir()
	tasks := makeFragTasks(dir, 8)
	objs, _, compiled, reused, err := compileFragObjects(tasks, 4, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if compiled != 8 || reused != 0 {
		t.Fatalf("compiled=%d reused=%d", compiled, reused)
	}
	for i, obj := range objs {
		if data, err := os.ReadFile(obj); err != nil || len(data) < 64 {
			t.Fatalf("object %s invalid: err=%v size=%d", obj, err, len(data))
		}
		src, err := os.ReadFile(tasks[i].FragPath)
		if err != nil || !strings.Contains(string(src), tasks[i].Name) {
			t.Fatalf("frag source %s invalid: err=%v", tasks[i].FragPath, err)
		}
	}
}
