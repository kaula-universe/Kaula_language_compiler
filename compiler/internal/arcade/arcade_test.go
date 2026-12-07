package arcade

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func writePack(t *testing.T, root, name, kind, entry string) string {
	t.Helper()
	dir := filepath.Join(root, "kaula-game-"+name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{"kind":%q,"schema":1,"name":%q,"title":%q,"version":"1.0.0","entry":%q,"engine":"kaula"}`,
		kind, name, name, entry)
	if err := os.WriteFile(filepath.Join(dir, MarkerFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if entry != "" {
		entryPath := filepath.Join(dir, entry)
		if err := os.MkdirAll(filepath.Dir(entryPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(entryPath, []byte("import std.io\nfn main() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestScanFindsValidPacksAndSkipsBroken(t *testing.T) {
	root := t.TempDir()
	writePack(t, root, "snake", MarkerKind, "snake.kl")
	writePack(t, root, "2048", MarkerKind, "game.kl")
	// 损坏：kind 不对
	writePack(t, root, "bogus", "not-a-game", "bogus.kl")
	// 损坏：entry 不存在
	badDir := filepath.Join(root, "kaula-game-missing")
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(badDir, MarkerFile),
		[]byte(`{"kind":"kaula-game","schema":1,"name":"missing","entry":"nope.kl"}`), 0o644)

	games, errs := Scan([]string{root})
	if len(games) != 2 {
		t.Fatalf("want 2 games, got %d: %v", len(games), gameNames(games))
	}
	if games[0].Name != "2048" || games[1].Name != "snake" {
		t.Fatalf("unexpected order: %v", gameNames(games))
	}
	if len(errs) != 2 {
		t.Fatalf("want 2 broken packs reported, got %d: %v", len(errs), errs)
	}
}

func TestScanDepthLimitAndDedupe(t *testing.T) {
	root := t.TempDir()
	writePack(t, root, "snake", MarkerKind, "snake.kl")
	// 第二个根目录里同名游戏：必须去重（先扫描的根优先）。
	other := t.TempDir()
	writePack(t, other, "snake", MarkerKind, "snake.kl")
	// 超深目录（>3 层）不扫描
	deep := filepath.Join(root, "a", "b", "c", "d")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(deep, MarkerFile),
		[]byte(`{"kind":"kaula-game","schema":1,"name":"deep","entry":"x.kl"}`), 0o644)
	os.WriteFile(filepath.Join(deep, "x.kl"), []byte("fn main() {}\n"), 0o644)

	games, _ := Scan([]string{root, other})
	if len(games) != 1 || games[0].Name != "snake" {
		t.Fatalf("want deduped snake only, got %v", gameNames(games))
	}
}

func TestManifestRejectsTraversalAndBadName(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, MarkerFile),
		[]byte(`{"kind":"kaula-game","schema":1,"name":"x","entry":"../evil.kl"}`), 0o644)
	if _, err := LoadManifest(dir); err == nil {
		t.Fatal("path traversal entry must be rejected")
	}
	os.WriteFile(filepath.Join(dir, MarkerFile),
		[]byte(`{"kind":"kaula-game","schema":1,"name":"Bad Name","entry":"x.kl"}`), 0o644)
	os.WriteFile(filepath.Join(dir, "x.kl"), []byte("fn main() {}\n"), 0o644)
	if _, err := LoadManifest(dir); err == nil {
		t.Fatal("illegal name must be rejected")
	}
}

func TestSemverCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v1.1.436", "1.1.0", 1},
		{"1.0.0", "1.0.0", 0},
		{"1.0.0-beta", "1.0.0", 0},
		{"0.9.9", "1.0.0", -1},
	}
	for _, c := range cases {
		got, ok := compareSemver(c.a, c.b)
		if !ok || got != c.want {
			t.Fatalf("compareSemver(%q,%q)=%d,%v want %d", c.a, c.b, got, ok, c.want)
		}
	}
	if _, ok := compareSemver("x.y", "1.0.0"); ok {
		t.Fatal("invalid semver must report !ok")
	}
}

func TestParseStats(t *testing.T) {
	st := ParseStats("# comment\nscore=12\nbest = 30\n\nlevel=3\nscore=99\n")
	if st.Int("score", -1) != 99 {
		t.Fatalf("later key must win, got %v", st.Values)
	}
	if st.Int("best", -1) != 30 || st.Int("level", -1) != 3 {
		t.Fatalf("bad parse: %v", st.Values)
	}
	if st.Int("missing", 7) != 7 {
		t.Fatal("default not applied")
	}
	if !strings.Contains(st.SummaryLine(), "score=99") {
		t.Fatalf("summary missing score: %q", st.SummaryLine())
	}
}

func TestLogSinkOrderingAndTerminalToggle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log.txt")
	var ttyBuf bytes.Buffer
	tty := newTTYWriter(&ttyBuf)
	s, err := newLogSink(path, tty)
	if err != nil {
		t.Fatal(err)
	}
	s.WriteHeader("# header\n")
	s.Write([]byte("one\n"))
	s.Write([]byte("two\n"))
	if got := s.Sync(); got == 0 {
		t.Fatal("sync returned zero bytes")
	}
	s.SetTerminal(false)
	s.Sync() // 等开关生效后再投递隐藏区间，避免与写者竞态
	s.Write([]byte("hidden\n"))
	s.Sync()
	s.SetTerminal(true)
	s.Write([]byte("three\n"))
	if err := s.Close("# footer\n"); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	text := string(data)
	for _, want := range []string{"# header\n", "one\ntwo\n", "hidden\n", "three\n", "# footer\n"} {
		if !strings.Contains(text, want) {
			t.Fatalf("log missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(ttyBuf.String(), "hidden") {
		t.Fatalf("terminal must not receive hidden chunk: %q", ttyBuf.String())
	}
	if !strings.Contains(ttyBuf.String(), "three") {
		t.Fatalf("terminal should resume after toggle: %q", ttyBuf.String())
	}
	if s.Lines() != 6 { // header + one + two + hidden + three + footer
		t.Fatalf("line count = %d, want 6", s.Lines())
	}
}

func TestLogSinkConcurrentWritersNoLoss(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log.txt")
	s, err := newLogSink(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	const writers, per = 8, 250
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				_, _ = fmt.Fprintf(s, "w%d-%d\n", w, i)
			}
		}(w)
	}
	wg.Wait()
	s.Sync()
	if err := s.Close(""); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != writers*per {
		t.Fatalf("lost lines: got %d want %d", len(lines), writers*per)
	}
	seen := map[string]bool{}
	for _, ln := range lines {
		seen[ln] = true
	}
	if len(seen) != writers*per {
		t.Fatalf("duplicate lines: %d unique of %d", len(seen), writers*per)
	}
}

// ---- fake terminal ----

type fakeTerm struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	keys     []byte
	raw      bool
	rawCount int
	restores int
	filesOK  bool
	inFile   *os.File
	outFile  *os.File
}

func (f *fakeTerm) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.buf.Write(p)
}

func (f *fakeTerm) MakeRaw() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.raw = true
	f.rawCount++
	return nil
}

func (f *fakeTerm) Restore() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.raw {
		f.raw = false
		f.restores++
	}
	return nil
}

func (f *fakeTerm) ReadKey(timeout time.Duration, cancel <-chan struct{}) (byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.keys) == 0 {
		return 0, false
	}
	k := f.keys[0]
	f.keys = f.keys[1:]
	return k, true
}

func (f *fakeTerm) Size() (int, int) { return 80, 24 }

func (f *fakeTerm) Files() (*os.File, *os.File, bool) {
	return f.inFile, f.outFile, f.filesOK
}

func (f *fakeTerm) Close() error { return nil }

func (f *fakeTerm) output() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.buf.String()
}

func helperReq(t *testing.T, workDir string, pkglib string) Request {
	t.Helper()
	// 隔离用户目录：避免本机 ~/.kaula/pkglib 里的真实游戏影响断言。
	t.Setenv("HOME", workDir)
	t.Setenv("USERPROFILE", workDir)
	return Request{
		Enabled:       true,
		Explicit:      true,
		Threshold:     30 * time.Millisecond,
		PromptTimeout: 300 * time.Millisecond,
		WorkDir:       workDir,
		Exe:           os.Args[0],
		Args:          []string{"-test.run=TestArcadeHelperProcess", "--"},
		Pkglib:        pkglib,
	}
}

// TestArcadeHelperProcess 是 runSupervisor 拉起的「内层编译器」替身。
func TestArcadeHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_ARCADE_HELPER") != "1" {
		return
	}
	fmt.Print(os.Getenv("ARCADE_HELPER_OUT"))
	time.Sleep(200 * time.Millisecond)
	os.Exit(0)
}

func TestSupervisorNoGameHint(t *testing.T) {
	t.Setenv("GO_WANT_ARCADE_HELPER", "1")
	t.Setenv("ARCADE_HELPER_OUT", "COMPILE-OK\n")
	dir := t.TempDir()
	req := helperReq(t, dir, filepath.Join(dir, "empty-pkglib"))
	term := &fakeTerm{}
	code := runSupervisor(req, term)
	if code != 0 {
		t.Fatalf("exit code = %d", code)
	}
	out := term.output()
	if !strings.Contains(out, "还没有安装小游戏") {
		t.Fatalf("missing install hint: %q", out)
	}
	if term.rawCount != 0 {
		t.Fatalf("must not enter raw mode without games (rawCount=%d)", term.rawCount)
	}
	logs, _ := filepath.Glob(filepath.Join(dir, ".kaula", "logs", "*.log"))
	if len(logs) != 1 {
		t.Fatalf("want one log, got %v", logs)
	}
	data, _ := os.ReadFile(logs[0])
	if !strings.Contains(string(data), "COMPILE-OK") {
		t.Fatalf("log missing compile output: %q", data)
	}
	if !strings.Contains(string(data), "exit=0") {
		t.Fatalf("log missing footer: %q", data)
	}
}

func TestSupervisorSkipAndLaunchFailure(t *testing.T) {
	t.Setenv("GO_WANT_ARCADE_HELPER", "1")
	t.Setenv("ARCADE_HELPER_OUT", "COMPILE-OK\n")
	dir := t.TempDir()
	pkglib := filepath.Join(dir, "pkglib")
	writePack(t, pkglib, "demo", MarkerKind, "demo.kl")

	t.Run("skip", func(t *testing.T) {
		req := helperReq(t, dir, pkglib)
		term := &fakeTerm{keys: []byte{'x'}}
		if code := runSupervisor(req, term); code != 0 {
			t.Fatalf("exit = %d", code)
		}
		if term.rawCount != 1 || term.restores < 1 {
			t.Fatalf("raw=%d restores=%d", term.rawCount, term.restores)
		}
		if !strings.Contains(term.output(), "已跳过") {
			t.Fatalf("missing skip message: %q", term.output())
		}
	})

	t.Run("launch-failure", func(t *testing.T) {
		req := helperReq(t, dir, pkglib)
		term := &fakeTerm{keys: []byte{'g'}}
		if code := runSupervisor(req, term); code != 0 {
			t.Fatalf("exit = %d", code)
		}
		if !strings.Contains(term.output(), "游戏启动失败") {
			t.Fatalf("missing launch failure message: %q", term.output())
		}
	})
}

func TestLaunchGameRawLifecycleOnBuildFailure(t *testing.T) {
	dir := t.TempDir()
	pack := writePack(t, filepath.Join(dir, "pkglib"), "demo", MarkerKind, "demo.kl")
	m, err := LoadManifest(pack)
	if err != nil {
		t.Fatal(err)
	}
	in, _ := os.CreateTemp(dir, "in")
	out, _ := os.CreateTemp(dir, "out")
	defer in.Close()
	defer out.Close()
	req := Request{Exe: filepath.Join(dir, "missing-kaulac"), WorkDir: dir, Threshold: time.Second}

	// 自动开始路径：构建失败时不应进入 raw（构建期间 Ctrl+C 仍可用）。
	term := &fakeTerm{filesOK: true, inFile: in, outFile: out}
	sink, _ := newLogSink(filepath.Join(dir, "log1.txt"), nil)
	if _, err := launchGame(req, term, newTTYWriter(term), sink, m); err == nil {
		t.Fatal("expected build failure with missing kaulac")
	}
	sink.Close("")
	if term.rawCount != 0 {
		t.Fatalf("auto-start path must not enter raw before spawn (rawCount=%d)", term.rawCount)
	}

	// 提示路径：用户按 g 时已进入 raw；构建失败必须恢复，避免把用户留在
	// raw 模式（Ctrl+C 失效）。
	term2 := &fakeTerm{filesOK: true, inFile: in, outFile: out}
	if err := term2.MakeRaw(); err != nil {
		t.Fatal(err)
	}
	sink2, _ := newLogSink(filepath.Join(dir, "log2.txt"), nil)
	if _, err := launchGame(req, term2, newTTYWriter(term2), sink2, m); err == nil {
		t.Fatal("expected build failure with missing kaulac")
	}
	sink2.Close("")
	if term2.restores == 0 {
		t.Fatal("prompt path must restore terminal when launch fails")
	}
}

func TestSupervisorFastCompileNoPrompt(t *testing.T) {
	t.Setenv("GO_WANT_ARCADE_HELPER", "1")
	t.Setenv("ARCADE_HELPER_OUT", "FAST\n")
	dir := t.TempDir()
	req := helperReq(t, dir, "")
	req.Threshold = 2 * time.Second
	req.PromptTimeout = 10 * time.Millisecond
	term := &fakeTerm{}
	start := time.Now()
	if code := runSupervisor(req, term); code != 0 {
		t.Fatalf("exit = %d", code)
	}
	if time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("supervisor did not return promptly: %v", time.Since(start))
	}
	if term.rawCount != 0 {
		t.Fatalf("fast compile must not prompt")
	}
	if strings.Contains(term.output(), "编译已超过") {
		t.Fatalf("unexpected prompt: %q", term.output())
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func TestReplayHiddenCapsLargeLogs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log.txt")
	var b strings.Builder
	for i := 0; i < 1000; i++ {
		fmt.Fprintf(&b, "line-%d\n", i)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	replayHidden(path, 0, int64(b.Len()), newTTYWriter(&buf))
	out := buf.String()
	if !strings.Contains(out, "省略") {
		t.Fatalf("large replay should be capped: %q", out[:minInt(len(out), 200)])
	}
	if !strings.Contains(out, "line-0") || !strings.Contains(out, "line-999") {
		t.Fatal("replay should keep head and tail")
	}
}

func TestOfficialCatalog(t *testing.T) {
	t.Setenv("KAULA_ARCADE_REGISTRY", "")
	seen := map[string]bool{}
	for _, g := range OfficialGames {
		if g.Name == "" || g.Title == "" {
			t.Fatalf("empty catalog entry: %+v", g)
		}
		if seen[g.Name] {
			t.Fatalf("duplicate official game %q", g.Name)
		}
		seen[g.Name] = true
		urls, ok := RepoURLs(g.Name)
		if !ok || len(urls) == 0 {
			t.Fatalf("RepoURLs(%q) missing", g.Name)
		}
		if !strings.HasSuffix(urls[0], "/kaula-game-"+g.Name+".git") {
			t.Fatalf("unexpected repo url: %v", urls)
		}
		if _, ok := LookupOfficial("kaula-game-" + g.Name); !ok {
			t.Fatalf("LookupOfficial prefix form failed for %q", g.Name)
		}
	}
	if _, ok := RepoURLs("no-such-game"); ok {
		t.Fatal("unknown game must not resolve")
	}

	// 显式注册源只保留单一候选（尊重用户覆盖）。
	t.Setenv("KAULA_ARCADE_REGISTRY", "https://github.com/kaula-universe")
	urls, ok := RepoURLs("snake")
	if !ok || len(urls) != 1 || !strings.Contains(urls[0], "github.com") {
		t.Fatalf("custom registry must stay single: %v ok=%v", urls, ok)
	}
}

func TestRankInstallSourcesSingle(t *testing.T) {
	ordered, err := rankInstallSources([]string{"https://example.invalid/kaula-game-x.git"})
	if err != nil || len(ordered) != 1 {
		t.Fatalf("single source must pass through: %v %v", ordered, err)
	}
	if _, err := rankInstallSources(nil); err == nil {
		t.Fatal("empty candidates must error")
	}
}

func TestParseRequestFlagsAndConfig(t *testing.T) {
	dir := t.TempDir()
	oldwd, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(oldwd)

	t.Setenv(EnvEnabled, "")
	t.Setenv(EnvGame, "")
	t.Setenv(EnvThreshold, "")

	// 默认关闭
	if _, ok := parseRequest([]string{"main.kl"}, nil, nil, nil); ok {
		t.Fatal("arcade must be off by default")
	}
	// 显式启用 + 默认阈值
	req, ok := parseRequest([]string{"--arcade", "main.kl"}, nil, nil, nil)
	if !ok || req.Threshold != DefaultThreshold || req.Game != "" || !req.Explicit {
		t.Fatalf("unexpected request: %+v ok=%v", req, ok)
	}
	// 指定游戏 + 阈值 + cc
	req, ok = parseRequest([]string{"--arcade-game", "snake", "--arcade-threshold", "5", "--cc", "gcc", "main.kl"}, nil, nil, nil)
	if !ok || req.Game != "snake" || req.Threshold != 5*time.Second || req.CC != "gcc" {
		t.Fatalf("unexpected request: %+v ok=%v", req, ok)
	}
	// --arcade=false 覆盖配置文件
	os.WriteFile(filepath.Join(dir, "kaula.json"), []byte(`{"arcade":true}`), 0o644)
	if _, ok := parseRequest([]string{"--arcade=false", "main.kl"}, nil, nil, nil); ok {
		t.Fatal("--arcade=false must disable arcade")
	}
	os.Remove(filepath.Join(dir, "kaula.json"))

	// 子命令 / 非编译命令不包装
	for _, args := range [][]string{
		{"--arcade", "pkg", "add", "x"},
		{"--arcade", "arcade", "list"},
		{"--arcade", "--version"},
		{"--arcade", "--init"},
		{"--arcade", "--cache-stats"},
	} {
		if _, ok := parseRequest(args, nil, nil, nil); ok {
			t.Fatalf("must not supervise %v", args)
		}
	}
	// 没有 .kl 输入不包装
	if _, ok := parseRequest([]string{"--arcade"}, nil, nil, nil); ok {
		t.Fatal("must not supervise without .kl input")
	}

	// 环境变量
	t.Setenv(EnvEnabled, "1")
	t.Setenv(EnvGame, "2048")
	t.Setenv(EnvThreshold, "3")
	req, ok = parseRequest([]string{"main.kl"}, nil, nil, nil)
	if !ok || req.Game != "2048" || req.Threshold != 3*time.Second {
		t.Fatalf("env not applied: %+v ok=%v", req, ok)
	}

	// kaula.json
	t.Setenv(EnvEnabled, "")
	t.Setenv(EnvGame, "")
	t.Setenv(EnvThreshold, "")
	os.WriteFile(filepath.Join(dir, "kaula.json"), []byte(`{"arcade":true,"arcade_game":"breakout","arcade_threshold_sec":7}`), 0o644)
	req, ok = parseRequest([]string{"main.kl"}, nil, nil, nil)
	if !ok || req.Game != "breakout" || req.Threshold != 7*time.Second {
		t.Fatalf("config not applied: %+v ok=%v", req, ok)
	}
}

// chunkReader 按可变块大小返回数据，模拟管道分片。
type chunkReader struct {
	data  []byte
	pos   int
	sizes []int
	idx   int
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := r.sizes[r.idx%len(r.sizes)]
	r.idx++
	if n > len(p) {
		n = len(p)
	}
	if r.pos+n > len(r.data) {
		n = len(r.data) - r.pos
	}
	copy(p, r.data[r.pos:r.pos+n])
	r.pos += n
	return n, nil
}

func TestLogSinkByteConvergence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log.txt")
	s, err := newLogSink(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.WriteHeader("# header\n")
	var body bytes.Buffer
	for i := 0; i < 40000; i++ {
		fmt.Fprintf(&body, "line-%d: 编译日志 convergence check 0123456789\n", i)
	}
	r := &chunkReader{data: body.Bytes(), sizes: []int{1, 7, 4096, 33, 65536, 511}}
	s.Pump(r)
	s.Sync()
	if err := s.Close("# footer\n"); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	text := string(data)
	if !strings.HasPrefix(text, "# header\n") {
		t.Fatal("missing header")
	}
	if !strings.HasSuffix(text, "# footer\n") {
		t.Fatal("missing footer")
	}
	got := strings.TrimSuffix(strings.TrimPrefix(text, "# header\n"), "# footer\n")
	if got != body.String() {
		t.Fatalf("log body diverged: got %d bytes, want %d", len(got), body.Len())
	}
	if s.Bytes() != int64(len(text)) {
		t.Fatalf("byte counter = %d, file = %d", s.Bytes(), len(text))
	}
}

func TestPackKeyStableAndContentSensitive(t *testing.T) {
	root := t.TempDir()
	pack := writePack(t, root, "demo", MarkerKind, "demo.kl")
	m, err := LoadManifest(pack)
	if err != nil {
		t.Fatal(err)
	}
	k1, err := packKey(m, "stamp", "clang")
	if err != nil {
		t.Fatal(err)
	}
	k2, _ := packKey(m, "stamp", "clang")
	if k1 != k2 {
		t.Fatal("packKey must be deterministic")
	}
	k3, _ := packKey(m, "stamp2", "clang")
	if k3 == k1 {
		t.Fatal("compiler stamp must affect key")
	}
	if err := os.WriteFile(filepath.Join(pack, "demo.kl"), []byte("import std.io\nfn main() { }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	k4, _ := packKey(m, "stamp", "clang")
	if k4 == k1 {
		t.Fatal("source change must affect key")
	}
}

func TestCleanArcadeEnvDropsStaleSessionKeys(t *testing.T) {
	in := []string{"PATH=/bin", EnvStop + "=/old/stop", EnvSave + "=/old/save", "KAULA_ARCADE=1", "TERM=xterm"}
	out := cleanArcadeEnv(in)
	joined := strings.Join(out, "\n")
	for _, bad := range []string{"/old/stop", "/old/save", "KAULA_ARCADE="} {
		if strings.Contains(joined, bad) {
			t.Fatalf("stale key survived: %s", joined)
		}
	}
	if !strings.Contains(joined, "PATH=/bin") || !strings.Contains(joined, "TERM=xterm") {
		t.Fatalf("unrelated env lost: %v", out)
	}
}
