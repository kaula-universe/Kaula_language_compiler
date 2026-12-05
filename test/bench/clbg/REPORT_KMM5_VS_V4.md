# CLBG 全量：KMM V5 vs V4（同源、同参数、同工具链）

## 口径

- **V4 基线**：commit `2135e0e`（KMM5 系列提交之前），独立 worktree 构建。
- **V5**：commit `a5dca6e`（KMM5 Phase 1–6，含 2^L 增长/空 span 回收）。
- 同一套 `test/bench/clbg/kaula/*.kl` 源码；`kaulac -release -cc gcc`（gcc 14.2）。
- CLBG 官方标准参数；每边 3 轮取中位，wall clock + peak RSS。
- 两套编译器/缓存完全隔离（V4 在独立 worktree 内跑），避免 std-object 交叉链接。
- 7 题 stdout checksum 在两次运行中均 PASS（C / Go / Kaula 三边一致）。

## 标准套件（7 题）

| 题目 | V4 Kaula | V5 Kaula | 时间 V5/V4 | 内存 V5/V4 | C 漂移（噪声参照） |
|---|---:|---:|---:|---:|---:|
| binarytrees (N=21) | 1.199 s / 65 MB | 1.184 s / 65 MB | 0.987 | 1.000 | -0.1% |
| nbody (steps=5,000,000) | 0.344 s / 1 MB | 0.344 s / 1 MB | 1.000 | 1.000 | 0.0% |
| spectralnorm (N=5500) | 1.534 s / 1 MB | 1.572 s / 1 MB | 1.025 | 1.000 | +0.2% |
| fannkuchredux (n=12) | 36.599 s / 1 MB | 36.544 s / 1 MB | 0.998 | 1.000 | +0.1% |
| fasta (n=250000) | 0.043 s / 1 MB | 0.042 s / 1 MB | 0.977 | 1.000 | 0.0% |
| mandelbrot (N=16000) | 14.862 s / 31 MB | 14.887 s / 31 MB | 1.002 | 1.000 | +1.5% |
| revcomp | 0.042 s / 0 MB | 0.042 s / 3 MB | 1.000 | — | 0.0% |

结论：**标准 7 题上 V5 与 V4 无实质差异**（0.977–1.025，与 C 漂移 ±1.5% 同量级；内存逐题相同，revcomp 的 3 MB 为运行时基线差异）。这与 V5 的设计一致：V5 是零源码改动的路由层，heap 路径仍走同一个 V4 后端，标准套件也没有使用 region。

## binary-trees 指针/region 形态（唯一分叉点）

同一标准递归指针树算法，N=20（避开 V4 在 N=21 的 ~4 GB 驻留）：

| 形态 | wall（3 轮中位） | peak RSS | 说明 |
|---|---:|---:|---|
| V4 指针（`kmm_v4_alloc`，弃树不回收） | 2.412 s | 1984 MB | 节点只增不减 |
| V5 region（`kmm5_alloc_in` + `region_free`） | 2.694 s | 66 MB | 整树批量归还 |

- 时间 V5/V4 = **1.117**（V4 单轮波动 2.41–2.68 s，V5 稳定 2.68–2.69 s；数量级持平，V5 未更快）；
- 内存 V5/V4 = **0.0332**（约 30× 更少）。
- 提交 `5591fdd` 在 N=21 记录的是 5.97 s / 4.06 GB → 3.16 s / 133 MB（1.9× / 30×）；本机 N=20 未复现 1.9× 的时间收益（反而约 1.1× 慢），只稳定复现了 30× 的内存差。

## 判读

1. **“V5 全面超越 V4”不成立**：标准 7 题性能/内存持平，V5 heap 与 V4 heap 是同一后端。
2. V5 的真实增量是 **region 生命周期模型**：整批死亡的对象可把峰值压到 live set 并归还 OS；这解决的是“弃树不回收”，不是通用堆性能。
3. 时间收益依赖工作集规模与内存压力：N=20 没有收益，N=21 在 V4 驻留 4 GB 时文档记录 1.9×（本轮未复现）。
4. 标准套件的 C/Go 列可作为噪声参照：两次运行 C 漂移 ≤1.1%，因此上表 ±5% 内的差异不应解读为真实优劣。

## 复现

```bash
# V5（主工作区）
KAULA_CC=gcc python3 test/bench/clbg/run_bench.py --rounds 3

# V4（V5 之前的 worktree，缓存必须隔离）
git worktree add --detach /path/kaula_v4 2135e0e
cd /path/kaula_v4 && python3 toolkit_build.py --target compiler
KAULA_CC=gcc python3 test/bench/clbg/run_bench.py --rounds 3
```
