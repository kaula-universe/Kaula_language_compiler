#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""toolkit_build.py Release LTO 能力探测与边界测试。

覆盖：
  1. 归档器按编译器族选择（gcc -> gcc-ar，clang -> llvm-ar）
  2. LTO 端到端探测（编译 + 归档 + 链接 + 运行）
  3. 无 LTO 感知归档器时安全回退
  4. 非 LTO 目标（freestanding）不携带 .gnu.lto_* 节
"""
import subprocess
import sys
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))
import toolkit_build as tb


class ToolkitLtoTest(unittest.TestCase):
    def test_detect_archiver_prefers_gcc_ar_for_gcc(self):
        ar = tb.ToolDetector.detect_archiver(False, "gcc")
        self.assertEqual(ar, "gcc-ar")

    def test_detect_archiver_prefers_llvm_ar_for_clang(self):
        # 即便本机无 clang/llvm-ar，也应把 llvm-ar 排在首位尝试
        found = []
        orig_run = subprocess.run

        def fake_run(cmd, **kw):
            found.append(cmd[0])
            if cmd[0] == "llvm-ar":
                class R:
                    returncode = 0
                return R()
            return orig_run(cmd, **kw)

        subprocess.run = fake_run
        try:
            ar = tb.ToolDetector.detect_archiver(False, "clang")
        finally:
            subprocess.run = orig_run
        self.assertEqual(ar, "llvm-ar")
        self.assertEqual(found[0], "llvm-ar")

    def test_check_release_lto_end_to_end(self):
        ok, reason = tb.ToolDetector.check_release_lto("gcc", "gcc-ar", False)
        self.assertTrue(ok, reason)

    def test_check_release_lto_fallback_without_lto_ar(self):
        ok, reason = tb.ToolDetector.check_release_lto("gcc", "ar", False)
        self.assertFalse(ok)
        self.assertIn("非 LTO 感知", reason)

    def test_check_release_lto_msvc_disabled(self):
        ok, reason = tb.ToolDetector.check_release_lto("cl", "lib", True)
        self.assertFalse(ok)
        self.assertIn("MSVC", reason)

    def test_freestanding_lib_has_no_lto_sections(self):
        lib = ROOT / "build" / "lib" / "libkaula_freestanding.a"
        if not lib.exists():
            self.skipTest("未构建 freestanding 库")
        try:
            out = subprocess.run(["readelf", "-S", str(lib)],
                                 capture_output=True, text=True, timeout=30)
        except FileNotFoundError:
            self.skipTest("无 readelf")
        self.assertEqual(out.returncode, 0)
        self.assertNotIn(".gnu.lto_", out.stdout)


if __name__ == "__main__":
    unittest.main()
