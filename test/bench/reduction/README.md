# reduction 归约 / 动态负载基准（单线程，Kaula vs C）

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
- C 侧：默认 `gcc -O2`；`--release` 对照时同步 `-O3`。
- Kaula 侧：默认 **debug 口径**（整数溢出检查、指针边界护栏开启）；
  `--release` 对照时使用 `kaulac --release`（O3、无运行期护栏）。
- **STEPS 必须两边都是编译期常量**：Kaula 模板里是字面量，C 侧由编排器用
  `-DBENCH_STEPS=<n>` 固定。否则 C 的内层 mix 循环不会展开，compute 会凭空
  慢一倍（这是早期版本的实际教训）。
- 数组构建、串行参考值、结果打印都在计时区之外。

## 运行

```bash
# 快速冒烟（小 N、2 轮、1 趟）
python test/bench/reduction/run_reduction_bench.py --smoke

# 完整矩阵（5 轮 × 2 趟，交错执行）
python test/bench/reduction/run_reduction_bench.py

# release 口径（Kaula O3 无护栏，C 同步 O3）
python test/bench/reduction/run_reduction_bench.py --release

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

## 本机实测

同机、单线程、9 轮 × 2 趟交错。

### debug 口径（默认检查，Kaula 与 C 同 -O2）

| 模式 | N | Kaula 中位 ms | C 中位 ms | C/Kaula | Kaula Mwork/s | C Mwork/s | Kaula GB/s | C GB/s | CV(K/C) % |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| compute | 2,000,000 | 50.24 | 50.34 | 1.002 | 39.81 | 39.73 | — | — | 4.8 / 2.8 |
| memory | 8,000,000 | 32.17 | 31.33 | 0.974 | 248.67 | 255.36 | 1.99 | 2.04 | 4.2 / 4.0 |
| mixed | 4,000,000 | 104.71 | 102.11 | 0.975 | 38.20 | 39.17 | 0.31 | 0.31 | 3.8 / 3.1 |
| alloc | 2,000,000 | 358.45 | 10.56 | 0.029 | 5.58 | 189.33 | — | — | 1.8 / 8.4 |
| churn | 100,000 | 124.37 | 2.12 | 0.017 | 0.80 | 47.13 | — | — | 3.3 / 1.6 |
| nodes | 200,000 | 80.58 | 3.11 | 0.039 | 2.48 | 64.38 | — | — | 4.5 / 3.7 |

### release 口径（Kaula `--release`，C 同步 -O3）

| 模式 | N | Kaula 中位 ms | C 中位 ms | C/Kaula | Kaula Mwork/s | C Mwork/s | Kaula GB/s | C GB/s | CV(K/C) % |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| compute | 2,000,000 | 21.58 | 21.54 | 0.998 | 92.68 | 92.83 | — | — | 0.9 / 3.1 |
| memory | 8,000,000 | 30.01 | 31.82 | 1.060 | 266.61 | 251.41 | 2.13 | 2.01 | 8.4 / 2.8 |
| mixed | 4,000,000 | 102.22 | 103.27 | 1.010 | 39.13 | 38.73 | 0.31 | 0.31 | 4.2 / 5.0 |
| alloc | 2,000,000 | 10.72 | 10.56 | 0.986 | 186.61 | 189.34 | — | — | 0.4 / 0.9 |
| churn | 100,000 | 3.09 | 2.10 | 0.679 | 32.36 | 47.66 | — | — | 1.1 / 0.8 |
| nodes | 200,000 | 79.17 | 2.90 | 0.037 | 2.53 | 68.95 | — | — | 1.0 / 1.3 |

（`RESULTS.md` = debug，`RESULTS_release.md` = release。不同机器绝对值会变，比例关系可复现。）

### 两套口径对比

| 模式 | debug ms | release ms | release 收益 | 说明 |
|---|---:|---:|---:|---|
| compute | 50.24 | 21.58 | 2.33× | 逐步 `kaula_add_i64/kaula_mul_i64` 溢出检查被去掉 |
| memory | 32.17 | 30.01 | 1.07× | 访问经 `void*` 形参，本来就不发射护栏 |
| mixed | 104.71 | 102.22 | 1.02× | 内存带宽主导 |
| alloc | 358.45 | 10.72 | 33.4× | 每次 `buf[k]` 的 UAF 存活探针（扫 50 个 slab 桶）被去掉 |
| churn | 124.37 | 3.09 | 40.2× | 变尺寸分配抖动；release 仍比 C 慢 1.47×（页式分配路径） |
| nodes | 80.58 | 79.17 | 1.02× | 逐对象分配/释放；**表中为修复前口径**——根因是 survivor slab 桶满后回退更大 size class，已在运行时修复（见下） |

## 结论与已知发现

- **release 口径**：四个模式全部与 C 持平（0.986–1.060，差异在噪声带内），
  Kaula 的归约代码生成没有额外税。
- **debug 口径**：compute 的 2.33× 差距来自逐运算溢出检查；memory/mixed 因
  数组经 `void*` 形参访问、本就不发射指针护栏，差距可以忽略。
- **动态对象（nodes，逐节点 16B 分配/链接/释放）**：debug 80.58 ms、
  release 79.17 ms，C 为 3.11/2.90 ms。release 的 27× 不在归约、也不在护栏
  （debug/release 几乎相同），而在**对象生命周期画像**：20 万个节点同时存活，
  超出 KMM survivor slab 每档 256 槽的容量，而桶满后的回退策略是
  **更大的 size class**——16B 的节点被塞进 32B…1MB 档（5000 个 16B 对象
  占 15.6MB，真实数据仅 80KB），并为 1MB 档一次性 memset 掉 256MB；
  释放侧同样被迫走页式 magic/活跃链表锁/Treiber 池。C 的 glibc
  arena/tcache 正是为大量存活小对象设计的。裸分配器（alloc→free 立即
  回收）实测 12 ns/op，与 C 持平；节点数扫描显示 n≤1024 时 build
  9–75 ns/node、free 2 ns/node，n≥4096 后跳升到数百 ns～µs 级。

  > **已修复（运行时层）**：survivor slab 改为**同档按几何级数增长**
  > （level 0 = 256 槽，level L = 4^L 倍补充区），不再回退到更大 size
  > class；满级判定改从位图推导（不再依赖会漂移的计数器）。C 级 A/B
  > 实测（同一负载，gcc -O2，`src/kmm_scoped_allocator_v4.c` 直接调用）：
  > 200k 节点 alloc+free **48.6 ms → 5.7 ms（8.5×）**，slab 占用
  > **188 MB → 3.2 MB**；1M 次 16B alloc+free 84.8+151.3 ms →
  > 15.7+13.0 ms（8.2×）。单尺寸 alloc/free、变尺寸 churn、64KB 大块
  > 分配三条稳态路径实测持平（无退化）。表中的 Kaula 侧数字仍是修复前
  > 口径，需在完整工具链下重测。回归用例：
  > `test/concurrency/test_kmm_slab_growth.c`。
- **动态分配（churn，2–8KB 变尺寸）**：debug 124.37 ms、release 3.09 ms，
  C 为 2.10/2.16 ms。debug 的 35× 同样主要是护栏；release 剩 1.67×，
  来自页式分配路径（header + 活跃链表自旋锁 + Treiber 池）对 glibc tcache 的差距。
- **alloc 的 33× 是 debug 护栏，不是分配器**：拆分实测中，64KB 的
  `global_alloc/global_free` 本身只占 0.3 ms/轮；剩下约 350 ms/轮来自每次
  `buf[k]` 触发的 UAF 存活探针（`kmm_v4_survivor_debug_is_live` 扫 50 个
  slab 桶，64KB 页式对象每次都要扫完才返回）。`--release` 一关即回到 10.7 ms。
  后续优化方向：O(1) 快速判定（页式头/段范围）或把探针提到循环外。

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

## `nodes` 所有权缺陷（已修复）

逐节点链表曾触发三处错误回收，n=1000 即挂死：

1. `head = nd` 前发射 `kmm_v4_survivor_free(head)`，把上一节点释放掉，
   而 `nd->next` 正指向它 → 链被截断；
2. 循环内 `nx = cur->next` 被当作自有聚合树，块尾发射
   `__kaula_deepfree_DNode(nx)`，每轮递归释放剩余整条链；
3. 节点已由 `kmm_v4_global_alloc` 分配在幸存段，`head = nd` 仍每轮
   promote 一份 16B 副本。

修复：

- `canReleasePreviousSurvivorCopy` 增加 ChainLinked 豁免（链上对象不释放旧副本）；
- 成员读取得到的指针登记为借用视图，作用域出口/return 不再深释放；
- `kmm_v4_global_alloc` 直接分配的对象登记为 survivor-origin，跳过冗余 promote。

回归：`compiler/internal/codegen/chain_linked_free_test.go`、
`test/linked_list_ownership.kl`（5000 节点，校验和精确匹配）。

## 文件
## 文件

| 文件 | 职责 |
|---|---|
| `reduction_bench.kl.tmpl` | Kaula 单线程基准（由编排器渲染 MODE/N/ROUNDS/STEPS/CHUNK） |
| `reduction_bench.c` | C 单线程基准（同事务、同内核） |
| `run_reduction_bench.py` | 构建、运行、校验、聚合、出表 |
| `RESULTS.md` / `results.json` | 最近一次完整运行的结果 |