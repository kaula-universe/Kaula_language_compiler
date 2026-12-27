#!/usr/bin/env python3
"""std.args 命令行参数访问：边界 + 压测端到端回归。

覆盖：
  - 无参数 / 空串 / SSO 临界（15/16 字节）/ 长参数（4096 字节）
  - 越界与负索引、严格十进制解析（正负零、i64 上下界、空白、尾随字符、溢出、下溢）
  - 压测：500 个参数全量遍历 + 4096 字节长参数 + 大量非法数值

运行：python3 test/stdlib_args_test.py
退出码 0 = 通过；1 = 失败。
"""

import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
SRC = ROOT / "test" / "stdlib_args_edge_cases.kl"


def find_kaulac():
    exe = ROOT / "build" / "bin" / "kaulac"
    if exe.is_file():
        return [str(exe)]
    found = shutil.which("kaulac")
    if found:
        return [found]
    raise RuntimeError("找不到 kaulac，请先运行 python3 toolkit_build.py")


def compile_program(kaulac, work: Path):
    cmd = list(kaulac)
    if not shutil.which("clang"):
        cmd += ["-cc", "gcc"]
    local_src = work / SRC.name
    shutil.copyfile(SRC, local_src)
    cmd += [local_src.name]
    res = subprocess.run(cmd, cwd=work, capture_output=True, text=True, timeout=180)
    if res.returncode != 0:
        raise AssertionError(f"编译失败:\n{res.stdout}\n{res.stderr}")
    exe = work / "stdlib_args_edge_cases"
    if not exe.is_file():
        raise AssertionError("未生成可执行文件")
    return exe


def run(exe: Path, args):
    res = subprocess.run([str(exe)] + list(args), capture_output=True, text=True, timeout=60)
    if res.returncode != 0:
        raise AssertionError(f"运行失败 (rc={res.returncode}):\n{res.stdout}\n{res.stderr}")
    # println 参数间以单空格分隔，归一化便于断言
    return [" ".join(line.split()) for line in res.stdout.splitlines()]


def check_case(name, exe, args, expected_lines):
    lines = run(exe, args)
    for want in expected_lines:
        if want not in lines:
            raise AssertionError(f"[{name}] 缺少期望行 {want!r}\n实际:\n" + "\n".join(lines))
    if ("COUNT " + str(len(args) + 1)) not in lines:
        raise AssertionError(f"[{name}] COUNT 不匹配，期望 {len(args)+1}\n实际:\n" + "\n".join(lines))
    print(f"  ok  {name} ({len(args)} 个用户参数)")


def main():
    kaulac = find_kaulac()
    with tempfile.TemporaryDirectory(prefix="kaula_args_") as tmp:
        work = Path(tmp)
        exe = compile_program(kaulac, work)
        print("[compile] ok")

        # 1) 无用户参数
        check_case("no-args", exe, [], [
            "NEG_STR [ ]", "OOB_STR [ ]", "NEG_I64 -777", "OOB_I64 -888",
        ])

        # 2) 空串 + SSO 边界(15/16) + 合法数值上下界
        s15 = "a" * 15
        s16 = "b" * 16
        check_case("sso-and-numeric", exe,
                   ["", s15, s16, "0", "-0", "+0", "42", "-42",
                    "9223372036854775807", "-9223372036854775808"], [
                       "ARG 1", "ARG 2 " + s15, "ARG 3 " + s16,
                       "PARSE 2 -999", "PARSE 4 0", "PARSE 5 0", "PARSE 6 0",
                       "PARSE 7 42", "PARSE 8 -42",
                       "PARSE 9 9223372036854775807", "PARSE 10 -9223372036854775808",
                   ])

        # 3) 非法数值边界：空白、尾随字符、纯符号、溢出、下溢、非十进制
        bad = ["", " ", " 12", "12 ", "12x", "+", "-", "abc", "0x10",
               "9223372036854775808", "-9223372036854775809",
               "999999999999999999999999999999"]
        check_case("invalid-numeric", exe, bad,
                   ["PARSE " + str(i) + " -999" for i in range(1, len(bad) + 1)])

        # 4) 压测：500 参数 + 4096 字节长串 + 超长数值
        long_arg = "Z" * 4096
        stress = [long_arg] + [str(i) for i in range(-250, 249)] + ["9" * 200]
        check_case("stress", exe, stress, [
            "ARG 1 " + long_arg,
            "PARSE 2 -250",
            "PARSE 251 -1",
            "PARSE 252 0",
            "PARSE 500 248",
            "PARSE 501 -999",
        ])

    print("ALL PASS")


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        print("FAIL:", exc, file=sys.stderr)
        sys.exit(1)
