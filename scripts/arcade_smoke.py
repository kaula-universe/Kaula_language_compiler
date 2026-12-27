#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""kaulac arcade 端到端冒烟测试 / arcade end-to-end smoke test.

覆盖真实链路（不是单元测试）：
  1. 从 test/arcade/demo 安装一个最小游戏包到临时 HOME 的 pkglib；
  2. 生成一个耗时数秒的 .kl，用 `kaulac --arcade-game demo` 编译；
  3. 在伪终端（script）里给游戏喂按键；
  4. 断言：游戏启动、按键计分、编译结束自动存档、日志落盘并回放。

用法 / Usage:
    python scripts/arcade_smoke.py [--kaulac build/bin/kaulac] [--functions 2500]

依赖 util-linux 的 `script`（提供伪终端）。缺失时以 0 退出并打印 SKIP，
方便在无 pty 的 CI 容器里跳过而不是误报失败。
"""

import argparse
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
DEFAULT_KAULAC = ROOT / "build" / "bin" / "kaulac"
FIXTURE = ROOT / "test" / "arcade" / "demo"


def find_kaulac(explicit: str) -> Path:
    if explicit:
        p = Path(explicit)
        if p.is_file():
            return p
        sys.exit(f"error: kaulac not found: {explicit}")
    env = os.environ.get("KAULAC")
    if env and Path(env).is_file():
        return Path(env)
    for cand in (ROOT / "build" / "bin" / "kaulac", ROOT / "bin" / "kaulac"):
        if cand.is_file():
            return cand
    sys.exit("error: kaulac not found; run python toolkit_build.py or pass --kaulac")


def make_slow_program(path: Path, n: int) -> None:
    lines = ["import std.io", ""]
    for i in range(n):
        lines.append(f"fn calc{i}(a: i64) i64 {{ return a + {i} }}")
    lines.append("fn main() {")
    lines.append("    i64 s = 0")
    for i in range(0, n, 100):
        lines.append(f"    s = s + calc{i}(1)")
    lines.append('    std.io.println("sum=", s)')
    lines.append("}")
    path.write_text("\n".join(lines) + "\n", encoding="utf-8")


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--kaulac", default="")
    ap.add_argument("--functions", type=int, default=2500,
                    help="slow.kl 的函数数量（越大编译越久；默认 2500 ≈ 5s）")
    ap.add_argument("--timeout", type=int, default=120)
    args = ap.parse_args()

    if not shutil.which("script"):
        print("SKIP: 未找到 util-linux 的 script（无伪终端）")
        return 0
    kaulac = find_kaulac(args.kaulac)

    tmp = Path(tempfile.mkdtemp(prefix="kaula-arcade-smoke-"))
    home = tmp / "home"
    proj = tmp / "proj"
    pkglib = home / ".kaula" / "pkglib"
    pack = pkglib / "kaula-game-demo"
    proj.mkdir(parents=True)
    pack.mkdir(parents=True)
    for f in ("kaula-game.json", "demo.kl"):
        shutil.copy2(FIXTURE / f, pack / f)
    make_slow_program(proj / "slow.kl", args.functions)

    cc_args = []
    if not shutil.which("clang") and shutil.which("gcc"):
        (proj / "kaula.json").write_text('{"c_compiler":"gcc"}\n', encoding="utf-8")
        cc_args = ["--cc", "gcc"]

    cmd = [str(kaulac), "--arcade-game", "demo", "--arcade-threshold", "1",
           "--no-cache", *cc_args, "slow.kl"]
    quoted = " ".join(shell_quote(c) for c in cmd)

    # 喂键：编译启动后 2.5s 开始（此时游戏已启动），每 0.3s 发 3 个 'a'；
    # 编译约 5~6s 结束，游戏被停止文件叫停并自动存档。
    # 关键：喂键必须写进 script 自身的 stdin（script 再转发到 pty）。
    # 若把管道写在 script -c 的命令串里，kaulac 的 stdin 就变成管道，
    # 监督器会判定「非交互终端」而直接跳过小游戏。
    script_cmd = f"HOME={shell_quote(str(home))} {quoted}"

    env = dict(os.environ)
    env.update({"HOME": str(home), "TERM": "xterm-256color"})
    started = time.time()
    out_path = tmp / "output.txt"
    with open(out_path, "wb") as out_file:
        proc = subprocess.Popen(
            ["script", "-qec", script_cmd, "/dev/null"],
            cwd=str(proj), env=env, stdin=subprocess.PIPE,
            stdout=out_file, stderr=subprocess.STDOUT,
        )
        try:
            # **从一开始就持续喂键**，直到进程退出。
            #
            # 之前是"启动后固定睡 2.5s，再喂 8 次（共 2.4s 窗口）"——这个
            # 窗口相对"游戏实际存活的区间"是错位的，两种漂移都会喂空：
            #   编译很快（CI 上 ~2.5s）：窗口落在游戏**已经退出**之后
            #     → 键全喂给死掉的游戏 → 存档 score=0；
            #   游戏启动晚（runner 慢 → 游戏包编译久）：窗口落在游戏
            #     **还没启动**之前 → 键进了 pty 行缓冲，游戏读不到。
            # 持续喂键让"游戏何时启动/结束"都不再影响结果：键一直在流，
            # 游戏活着的任意时刻都能读到；游戏退出前也会先把已到达的键
            # 读干净（test/arcade/demo/demo.kl 的循环顺序）。
            feed_deadline = time.time() + max(20.0, args.timeout / 2)
            while time.time() < feed_deadline:
                try:
                    proc.stdin.write(b"aaa")
                    proc.stdin.flush()
                except (BrokenPipeError, OSError):
                    # 编译可能已结束、script 已退出；按键不再需要。
                    break
                if proc.poll() is not None:
                    break
                time.sleep(0.3)
            time.sleep(6)
            try:
                proc.stdin.close()
            except (BrokenPipeError, OSError):
                pass
            proc.wait(timeout=args.timeout)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()
            out = out_path.read_text(encoding="utf-8", errors="replace")
            print("FAIL: 超时\n" + out[-3000:])
            shutil.rmtree(tmp, ignore_errors=True)
            return 1

    out = out_path.read_text(encoding="utf-8", errors="replace")
    elapsed = time.time() - started
    failures = []

    def check(name: str, cond: bool, detail: str = "") -> None:
        print(("PASS  " if cond else "FAIL  ") + name + (f"  ({detail})" if detail else ""))
        if not cond:
            failures.append(name)

    check("编译退出码 0", proc.returncode == 0, f"exit={proc.returncode}")
    check("游戏已启动", "《演示小游戏》已启动" in out)
    check("编译日志已回放", "游戏期间的编译日志回放" in out or "编译日志（异步保存）" in out)
    check("编译日志路径输出", "编译日志（异步保存）" in out)

    save = home / ".kaula" / "arcade" / "saves" / "demo.save"
    score = 0
    if save.is_file():
        text = save.read_text(encoding="utf-8", errors="replace").strip()
        m = re.search(r"-?\d+", text)
        score = int(m.group(0)) if m else 0
    check("游戏进度已保存", save.is_file(), str(save))
    check("存档包含得分", score > 0, f"score={score}")

    logs = list((proj / ".kaula" / "logs").glob("*.log"))
    check("编译日志文件存在", len(logs) == 1, f"{len(logs)} file(s)")
    if logs:
        log = logs[0].read_text(encoding="utf-8", errors="replace")
        check("日志含退出页脚", "exit=0" in log)
        check("日志非空", len(log) > 100, f"{len(log)} B")
        print(f"      日志: {logs[0]} ({len(log)} B)")

    print(f"\n耗时 {elapsed:.1f}s；临时目录 {tmp}")
    if failures:
        print("\n--- 失败输出（尾部） ---")
        print(out[-4000:])
        shutil.rmtree(tmp, ignore_errors=True)
        return 1
    shutil.rmtree(tmp, ignore_errors=True)
    print("arcade 冒烟测试通过")
    return 0


def shell_quote(s: str) -> str:
    return "'" + s.replace("'", "'\\''") + "'"


if __name__ == "__main__":
    sys.exit(main())
