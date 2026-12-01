# reduction 归约 · 计算/内存混合负载基准（单线程）

回答一个问题：**同一个归约内核，在纯计算、纯内存、计算+内存混合、分配抖动四种负载下，Kaula 与 C 各要多久。**

- 单线程，不使用 spawn / 线程池 / 并发窗口；
- Kaula 与 C 跑**同一事务、同一工作量、同一轮次**；
- 输出中位数、CV、跨语言 checksum 与两趟 A/A 偏差；
- checksum 不一致直接失败，避免“算错了还很快”。

## 事务定义（两边逐位一致）

对 `[0, N)` 求和，最终 `checksum = Σ v(i) mod 1000000007`：

```
mix64(x)   = ((x % 1048576) * 1103515245 + 12345) % 2147483647 % 4096
mix_steps(x, s) = 对 x 连续迭代 s 轮 mix64
```

| 模式 | 每个元素的负载 |
|---|---|
| `compute` | `mix_steps(i, STEPS)`，纯算术，不访问数组 |
| `memory` | 读取预建数组 `arr[i]`（`arr[i]=mix64(i)`），顺序扫描 |
| `mixed` | 读 `arr[i]` 后做 `mix_steps(arr[i], STEPS)`，内存 + 计算混合 |
| `alloc` | 按 `CHUNK` 反复 `alloc → 填充 → 归约 → free`，分配 + 内存 |

`mixed` 是本次要看的核心模式：同一循环里既有内存读取，又有算术计算，
不是“一半任务算、一半任务读”的并发混合。

## 公平性契约

- 两边同一 `N`、`STEPS`、`ROUNDS`，每轮都跑完整内核；预热轮不计时。
- C 侧：`gcc -O2 -std=c11`，`malloc/free`。
- Kaula 侧：`kaulac -cc <cc>`，默认 **debug 口径**（整数溢出检查、指针边界护栏
  仍开启）。因此 Kaula 与 C 持平，已经是在“带安全检查”的前提下取得的；
  这不是把 Kaula 调到 release 再比。
- 数组构建、串行参考值、结果打印都在计时区之外。

## 运行

```bash
# 快速冒烟（小 N、2 轮、1 趟）
python test/bench/reduction/run_reduction_bench.py --smoke

# 完整矩阵（5 轮 × 2 趟，交错执行）
python test/bench/reduction/run_reduction_bench.py

# 只跑部分模式 / 调整轮数
python test/bench/reduction/run_reduction_bench.py --modes compute,memory --rounds 7

# 稳定性超阈值也判失败
python test/bench/reduction/run_reduction_bench.py --strict
```

产物：

- `RESULTS.md`：人读表格（每次运行覆盖）
- `results.json`：原始汇总（中位/最小/最大/CV/两趟偏差）

## 判据

1. **跨语言 checksum 逐位一致**：同一模式两边必须相同，否则直接失败；
2. **同二进制两趟交错中位偏差 ≤ 10%**：超阈值列入失败清单（`--strict` 时退出码非 0）；
3. **轮内 CV** 仅作参考：共享云实例噪声大，CV 高时结论只当方向。

## 本机实测（Linux x86_64 / gcc 14.2 / 单线程）

| 模式 | N | Kaula 中位 ms | C 中位 ms | C/Kaula | Kaula Mwork/s | C Mwork/s | Kaula GB/s | C GB/s | CV(K/C) % |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| compute | 2,000,000 | 49.93 | 50.04 | 1.002 | 40.05 | 39.97 | — | — | 4.3 / 9.1 |
| memory | 8,000,000 | 28.52 | 27.97 | 0.981 | 280.50 | 286.07 | 2.24 | 2.29 | 4.0 / 0.9 |
| mixed | 4,000,000 | 101.89 | 100.62 | 0.988 | 39.26 | 39.76 | 0.31 | 0.32 | 2.2 / 3.5 |
| alloc | 2,000,000 | 352.45 | 10.52 | 0.030 | 5.67 | 190.17 | — | — | 0.5 / 0.1 |

（数据来自 `RESULTS.md`，为一次 5 轮 × 2 趟交错运行；不同机器绝对值会变，比例关系可复现。）

## 结论与已知发现

- **计算归约**：与 C 基本持平（1.00×），说明逐元素 LCG + 归约的代码生成没有额外税。
- **内存归约**：0.98×，顺序扫描受带宽限制，两边同量级。
- **计算+内存混合**：0.99×，混合没有引入额外退化。
- **分配抖动**：Kaula 慢约 33×。原因不在归约，而在分配路径：64KB 块超过 slab
  档位（≤2048B）走页式分配，每次 `alloc/free` 要进出页式活跃链表（自旋锁），
  而 C 的 `malloc` 直接从 arena 复用。这是后续可优化项，不影响前三种归约结论。

## 这次基准顺手修掉的编译器缺陷

`i64* arr = as<i64*>(data)` 中 `arr` 只是形参 `data` 的强转别名，编译器却在
函数返回时发射 `kmm_v4_survivor_free(arr)`，把调用方的数组释放掉：

- ≤1MB 的 slab 对象走延迟回收，缺陷被掩盖；
- >1MB 的页式对象立即释放，第二次归约读到被复用的内存 → checksum 漂移。

修复：新增“借用指针”登记（`recordPointerBorrowFromAST`），形参（含 `self`）及
其 `as<T>()` / 别名链在作用域出口、`return`、提前释放三条路径都不回收。
回归用例：

- `compiler/internal/codegen/pointer_borrow_free_test.go`（代码生成单测）
- `test/pointer_borrow_alias.kl`（1.2MB 数组连续归约两次，运行时回归）

## 文件

| 文件 | 职责 |
|---|---|
| `reduction_bench.kl.tmpl` | Kaula 单线程基准（由编排器渲染 MODE/N/ROUNDS/STEPS/CHUNK） |
| `reduction_bench.c` | C 单线程基准（同事务、同内核） |
| `run_reduction_bench.py` | 构建、运行、校验、聚合、出表 |
| `RESULTS.md` / `results.json` | 最近一次完整运行的结果 |