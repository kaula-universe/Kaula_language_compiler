#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""reduction 归约混合负载基准（单线程）—— Kaula vs C 编排器。

同一事务、同一内核、同一轮次，分别测：
  compute  纯计算归约（LCG 现算）
  memory   纯内存归约（顺序扫描）
  mixed    计算+内存混合归约（每元素读数组 + STEPS 轮 LCG）
  alloc    分配抖动归约（alloc/fill/reduce/free 循环）

判据：
  - 跨语言 checksum 逐位一致
  - 同一二进制两趟交错中位偏差 ≤ 10%（A/A 稳定性）

用法:
    python test/bench/reduction/run_reduction_bench.py --smoke
    python test/bench/reduction/run_reduction_bench.py --rounds 7 --passes 2
"""
from __future__ import annotations

import argparse
import json
import os
import re
import shutil
import statistics
import subprocess
import sys
import time
from pathlib import Path

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[2]
BUILD = REPO / "build" / "reduction_bench"
KAULAC = REPO / "build" / "bin" / ("kaulac.exe" if sys.platform.startswith("win") else "kaulac")
EXE = ".exe" if sys.platform.startswith("win") else ""

MODE_NAMES = {0: "compute", 1: "memory", 2: "mixed", 3: "alloc", 4: "churn", 5: "nodes"}

DEFAULT_MATRIX = [
    {"mode": 0, "n": 2_000_000, "steps": 8},
    {"mode": 1, "n": 8_000_000},
    {"mode": 2, "n": 4_000_000, "steps": 8},
    {"mode": 3, "n": 2_000_000, "chunk": 8192},
    {"mode": 4, "n": 100_000},
    {"mode": 5, "n": 200_000},
]

SMOKE_MATRIX = [
    {"mode": 0, "n": 200_000, "steps": 4},
    {"mode": 1, "n": 400_000},
    {"mode": 2, "n": 200_000, "steps": 4},
    {"mode": 3, "n": 131_072, "chunk": 1024},
    {"mode": 4, "n": 10_000},
    {"mode": 5, "n": 20_000},
]

KV_RE = re.compile(r"(\w+)=\s*(-?\d+)")


def log(msg: str) -> None:
    print(f"[reduction-bench] {msg}", flush=True)


def find_cc() -> str:
    for name in (os.environ.get("CC"), "clang", "gcc", "cc"):
        if name and shutil.which(name):
            return shutil.which(name)
    raise SystemExit("找不到 C 编译器（clang/gcc/cc），可用 CC 环境变量指定")


def render(mode: int, cfg: dict, rounds: int) -> str:
    tmpl = (HERE / "reduction_bench.kl.tmpl").read_text(encoding="utf-8")
    repl = {
        "@@MODE@@": str(mode),
        "@@N@@": str(cfg["n"]),
        "@@ROUNDS@@": str(rounds),
        "@@STEPS@@": str(cfg.get("steps", 0)),
        "@@CHUNK@@": str(cfg.get("chunk", 8192)),
    }
    for k, v in repl.items():
        tmpl = tmpl.replace(k, v)
    left = re.findall(r"@@[A-Z_]+@@", tmpl)
    if left:
        raise SystemExit(f"模板占位符未替换干净: {left}")
    return tmpl


def build_kaula(mode: int, cfg: dict, rounds: int, cc: str, release: bool = False) -> Path:
    if not KAULAC.is_file():
        raise SystemExit(f"找不到 {KAULAC}，先构建编译器（python toolkit_build.py --target compiler）")
    src = BUILD / f"gen_m{mode}.kl"
    outdir = BUILD / f"k{mode}"
    src.write_text(render(mode, cfg, rounds), encoding="utf-8")
    outdir.mkdir(parents=True, exist_ok=True)
    exe = outdir / f"gen_m{mode}{EXE}"
    exe.unlink(missing_ok=True)
    cmd = [str(KAULAC)]
    if release:
        cmd.append("--release")
    cmd += ["-cc", cc, "-output-dir", str(outdir), str(src)]
    r = subprocess.run(
        cmd,
        capture_output=True, encoding="utf-8", errors="replace", cwd=str(REPO),
    )
    if r.returncode != 0 or not exe.is_file():
        raise SystemExit(f"kaulac 编译失败 mode={mode}\n{r.stdout[-3000:]}\n{r.stderr[-3000:]}")
    return exe


def build_c(cc: str, release: bool = False, steps: int = 0) -> Path:
    exe = BUILD / f"reduction_bench_c_s{steps}{EXE}"
    exe.unlink(missing_ok=True)
    opt = "-O3" if release else "-O2"
    cmd = [cc, opt, "-std=c11"]
    if steps > 0:
        cmd.append(f"-DBENCH_STEPS={steps}")
    cmd += ["-o", str(exe), str(HERE / "reduction_bench.c")]
    r = subprocess.run(cmd, capture_output=True, encoding="utf-8", errors="replace")
    if r.returncode != 0 or not exe.is_file():
        raise SystemExit(f"C 基准编译失败\n{r.stdout[-3000:]}\n{r.stderr[-3000:]}")
    return exe


def run_one(exe: Path, lang: str, mode: int, cfg: dict, rounds: int, timeout: float) -> dict:
    cmd = [str(exe)]
    if lang == "c":
        cmd += [str(mode), str(cfg["n"]), str(rounds), str(cfg.get("steps", 0)),
                str(cfg.get("chunk", 8192))]
    t0 = time.perf_counter()
    try:
        r = subprocess.run(cmd, capture_output=True, encoding="utf-8", errors="replace",
                           timeout=timeout, cwd=str(exe.parent))
    except subprocess.TimeoutExpired:
        raise SystemExit(f"[{lang}] mode={mode} 超时 {timeout}s（疑似挂起）")
    wall = time.perf_counter() - t0
    out = (r.stdout or "") + (r.stderr or "")
    if r.returncode != 0:
        raise SystemExit(f"[{lang}] mode={mode} 退出码 {r.returncode}\n{out[-3000:]}")

    ref = None
    rows = []
    for line in out.splitlines():
        if line.startswith("REF "):
            kv = dict((k, int(v)) for k, v in KV_RE.findall(line))
            ref = kv.get("checksum")
        elif line.startswith("RESULT "):
            kv = dict((k, int(v)) for k, v in KV_RE.findall(line))
            rows.append(kv)
        elif line.startswith("BENCH_ERROR"):
            raise SystemExit(f"[{lang}] mode={mode} 内部错误: {line}")

    if ref is None or len(rows) != rounds:
        raise SystemExit(f"[{lang}] mode={mode} 结果不完整: ref={ref} rows={len(rows)}/{rounds}\n{out[-2000:]}")
    for row in rows:
        if row.get("checksum") != ref or row.get("errors", 0) != 0:
            raise SystemExit(f"[{lang}] mode={mode} checksum 不一致: {row} ref={ref}")
    return {"lang": lang, "mode": mode, "wall_s": round(wall, 3), "ref": ref, "rows": rows}


def fmt(x: float, nd: int = 2) -> str:
    return f"{x:.{nd}f}"


def summarize(rec: dict) -> dict:
    ns = [r["ns"] for r in rec["rows"]]
    med = statistics.median(ns)
    mean = statistics.mean(ns)
    sd = statistics.pstdev(ns) if len(ns) > 1 else 0.0
    return {
        "median_ns": med, "min_ns": min(ns), "max_ns": max(ns),
        "cv_pct": (sd / mean * 100.0) if mean else 0.0,
        "work": rec["rows"][0]["work"], "checksum": rec["ref"],
    }


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--smoke", action="store_true")
    ap.add_argument("--modes", default="compute,memory,mixed,alloc,churn,nodes")
    ap.add_argument("--rounds", type=int, default=5)
    ap.add_argument("--passes", type=int, default=2)
    ap.add_argument("--timeout", type=float, default=300.0)
    ap.add_argument("--json", default=str(HERE / "results.json"))
    ap.add_argument("--md", default=str(HERE / "RESULTS.md"))
    ap.add_argument("--release", action="store_true", help="Kaula 用 --release（O3/无运行期护栏），C 同步 O3")
    ap.add_argument("--strict", action="store_true")
    args = ap.parse_args()
    if args.release:
        # 不覆盖 debug 口径的结果文件
        if args.json == str(HERE / "results.json"):
            args.json = str(HERE / "results_release.json")
        if args.md == str(HERE / "RESULTS.md"):
            args.md = str(HERE / "RESULTS_release.md")

    matrix = SMOKE_MATRIX if args.smoke else DEFAULT_MATRIX
    want = {m.strip() for m in args.modes.split(",") if m.strip()}
    matrix = [c for c in matrix if MODE_NAMES[c["mode"]] in want]
    if not matrix:
        raise SystemExit("没有可运行的 mode")

    rounds = 2 if args.smoke else args.rounds
    passes = 1 if args.smoke else args.passes
    cc = find_cc()
    BUILD.mkdir(parents=True, exist_ok=True)
    log(f"编译器={cc} 轮数={rounds} 趟数={passes}（单线程，Kaula={'release' if args.release else 'debug'}）")

    exes = {}
    for cfg in matrix:
        st = int(cfg.get("steps", 0))
        if st not in exes:
            exes[st] = build_c(cc, args.release, st)
    for cfg in matrix:
        exes[f"kaula:{cfg['mode']}"] = build_kaula(cfg["mode"], cfg, rounds, cc, args.release)
    log("构建完成")

    records = []
    for p in range(passes):
        order = ["kaula", "c"] if p % 2 == 0 else ["c", "kaula"]
        for cfg in matrix:
            mode = cfg["mode"]
            for lang in order:
                exe = exes[int(cfg.get("steps", 0))] if lang == "c" else exes[f"kaula:{mode}"]
                rec = run_one(exe, lang, mode, cfg, rounds, args.timeout)
                rec["pass"] = p
                records.append(rec)
                log(f"pass{p} {MODE_NAMES[mode]:7s} {lang:5s} "
                    f"median={statistics.median([r['ns'] for r in rec['rows']])/1e6:.2f} ms")

    summary = []
    failures = []
    for cfg in matrix:
        mode = cfg["mode"]
        entry = {"mode": MODE_NAMES[mode], "n": cfg["n"], "lang": {}}
        for lang in ("kaula", "c"):
            recs = [r for r in records if r["mode"] == mode and r["lang"] == lang]
            per_pass = [summarize(r) for r in recs]
            if len({r["ref"] for r in recs}) != 1:
                failures.append(f"{MODE_NAMES[mode]}/{lang}: 跨趟 checksum 不一致")
            # 全轮次聚合：两趟所有轮一起取中位，样本更多、抗单趟漂移
            all_ns = [row["ns"] for r in recs for row in r["rows"]]
            med = statistics.median(all_ns)
            mean = statistics.mean(all_ns)
            sd = statistics.pstdev(all_ns) if len(all_ns) > 1 else 0.0
            entry["lang"][lang] = {
                "median_ms": med / 1e6,
                "min_ms": min(all_ns) / 1e6,
                "max_ms": max(all_ns) / 1e6,
                "cv_pct": (sd / mean * 100.0) if mean else 0.0,
                "checksum": per_pass[0]["checksum"],
                "pass_median_ms": [s["median_ns"] / 1e6 for s in per_pass],
            }
        k, c = entry["lang"]["kaula"], entry["lang"]["c"]
        entry["speedup_c_over_kaula"] = (c["median_ms"] / k["median_ms"]) if k["median_ms"] else 0.0
        entry["kaula_work_per_s"] = cfg["n"] / (k["median_ms"] / 1000.0)
        entry["c_work_per_s"] = cfg["n"] / (c["median_ms"] / 1000.0)
        if MODE_NAMES[mode] in ("memory", "mixed"):
            traffic = cfg["n"] * 8
            entry["kaula_gb_s"] = traffic / (k["median_ms"] / 1000.0) / 1e9
            entry["c_gb_s"] = traffic / (c["median_ms"] / 1000.0) / 1e9
        if k["checksum"] != c["checksum"]:
            failures.append(f"{MODE_NAMES[mode]}: Kaula 与 C checksum 不一致")
        for lang in ("kaula", "c"):
            vals = entry["lang"][lang]["pass_median_ms"]
            if len(vals) > 1:
                delta = 0.0
                for ai in range(len(vals)):
                    for bi in range(ai + 1, len(vals)):
                        d = abs(vals[ai] - vals[bi]) / max(1e-9, min(vals[ai], vals[bi])) * 100.0
                        if d > delta:
                            delta = d
                entry["lang"][lang]["pass_delta_pct"] = delta
                if delta > 10.0:
                    # 共享云实例的轮间噪声；只提示，--strict 才判失败
                    print(f"[warn] {MODE_NAMES[mode]}/{lang}: 两趟偏差 {delta:.1f}% > 10%")
        summary.append(entry)

    payload = {
        "generated_at": time.strftime("%Y-%m-%d %H:%M:%S"),
        "rounds": rounds, "passes": passes,
        "kaula_mode": "release" if args.release else "debug",
        "c_opt": "-O3" if args.release else "-O2",
        "matrix": matrix, "summary": summary,
    }
    Path(args.json).write_text(json.dumps(payload, ensure_ascii=False, indent=2), encoding="utf-8")

    lines = [
        "# reduction 归约混合负载基准（单线程）· Kaula vs C",
        "",
        f"- 生成时间：{payload['generated_at']}",
        f"- 每档轮数：{rounds}；交错趟数：{passes}；均为单线程归约",
        f"- Kaula 口径：{'--release（O3，无运行期护栏）' if args.release else 'debug（默认检查）'}；C：{'-O3' if args.release else '-O2'}",
        "- 判据：跨语言 checksum 逐位一致；两趟中位偏差 >10% 仅提示（--strict 判失败）",
        "",
        "| 模式 | N | Kaula 中位 ms | C 中位 ms | C/Kaula | Kaula Mwork/s | C Mwork/s | Kaula GB/s | C GB/s | CV(K/C) % |",
        "|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|",
    ]
    for e in summary:
        k, c = e["lang"]["kaula"], e["lang"]["c"]
        lines.append(
            f"| {e['mode']} | {e['n']} | {fmt(k['median_ms'])} | {fmt(c['median_ms'])} | "
            f"{fmt(e['speedup_c_over_kaula'], 3)} | {fmt(e['kaula_work_per_s']/1e6)} | {fmt(e['c_work_per_s']/1e6)} | "
            f"{fmt(e.get('kaula_gb_s', 0))} | {fmt(e.get('c_gb_s', 0))} | {fmt(k['cv_pct'], 1)}/{fmt(c['cv_pct'], 1)} |"
        )
    lines += ["", "C/Kaula > 1 表示 Kaula 更快；< 1 表示 C 更快。", ""]
    Path(args.md).write_text("\n".join(lines), encoding="utf-8")

    print("\n".join(lines))
    if failures:
        print("失败：")
        for f in failures:
            print("  -", f)
        return 1
    if args.strict:
        for e in summary:
            for lang in ("kaula", "c"):
                if e["lang"][lang].get("pass_delta_pct", 0) > 10.0:
                    return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
