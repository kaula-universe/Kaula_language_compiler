# Changelog

本项目遵循 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/) 与语义化版本。

> 说明：v1.1 系列的首个发布版本号为 **v1.1.1**，最后一个为 **v1.1.559**（总提交 999）。
> 仓库历史中不存在、也不会存在任何 `v<minor>.0`（版本基准归档于
> `scripts/version_history.json`，每个 minor 各自持有 base_total，不打 tag）。
> v1.2 归档基准 `base_total = 999`，切版提交（总提交 1000）为 **v1.2.1**，
> minor 切换时 PATCH 重新从 1 计数。CONC = Continuation-Oriented Native Co-runtime；
> KMM 当前为 v4。

## [Unreleased]

### Added
- **`#[wrapping]` 函数属性：函数体内整数算术按回绕语义**（不发射 debug 溢出 /
  窄类型截断护栏）。Kaula debug 给 `+ - *` 与窄类型赋值加了运行期护栏
  （`kaula_add_i64` / `kaula_trunc_chk_u32`…），对业务代码是保护，但对
  哈希/CRC/PRNG/位运算这类**算法本身依赖模 2^N 回绕**的代码是硬阻断（合法运算
  被 abort，只能整体切 `--release`）。属性把「关护栏」精确限定在被标记函数：
  `FunctionGenerator.GenerateFunctionStatement` 入口按 `ast.HasAttribute(stmt.Attributes,
  "wrapping")` 关 `enableOverflowCheck` 并 `defer` 恢复（退出即还原，不污染后续
  函数；嵌套函数随外层）；属性只影响代码生成，不改类型系统与数值表示。
  测试：`codegen/wrapping_attr_test.go`（3 用例：算术护栏关闭/兄弟函数保留、
  窄化截断关闭、四次函数交替标记验证作用域恢复无泄漏）。文档：`docs/attributes.md`
  新增 `#[wrapping]` 章节、`docs/pointer-bounds.md` 兼容性契约补一行。
- **std 自举模块改为一套实现（kaulac 按需编译 std 对象走 `.kl`）**：
  kaulac 收集 std 模块源时，目录内存在 `<dir>.kl`（`std/bitset/bitset.kl` 等）
  即以它生成的 C 代替该目录全部 `.c`（`compileCCodePlan` 新增分支 +
  `cmd/kaulac/std_bootstrap.go`：`stdBootstrapKLPath` / `compileStdBootstrapModuleToC`
  走 parse（跳过 main 检查）→ sema（库模式）→ 同源 AST 优化 → codegen
  `TUMode="definition"`（不生成 main））。生成的 C 落
  `cache/std-objects/.../<module>_<dir>.o.klgen.c`（内容变化才重写），编译命令与
  普通 std 模块 `.c` 完全一致；缓存判据经新增的 `moduleSource.stampSrc` 绑定到
  **`.kl` 的内容摘要**（不是生成的 C，否则改 `.kl` 反而不重建）。
  自举模块函数统一标注 `#[no_kmm]`（显式 `kmm_v4_global_alloc` 管理，不要编译器
  插 KMM 作用域——同时消除原 return-escape 误报）+ `#[wrapping]`（回绕算术），
  因此 **debug 与 --release 双模式都能跑**（`scripts/run_tests.py` 原先为这三份
  语料加的 `RELEASE_TESTS` 特例已删除）。行为差异验证：100 位 bitset
  `set_all(true)` 后 `count` 为 100（自举版），旧 C 版给 128。
  测试：`cmd/kaulac/std_bootstrap_test.go`（`stdBootstrapKLPath` 识别/普通目录
  不误判/不存在目录、三模块独立生成 C 含核心符号且无 `main` 且不发射溢出护栏、
  缺失 `.kl` 报错）；`test/std_bootstrap_*` 三份语料 debug+release 全过；
  `scripts/run_tests.py --quick` 206/206。文档：`docs/std-bootstrap.md` §4/§6
  重写为「一套实现」并补 `#[no_kmm]`+`#[wrapping]` 说明与新增模块清单。
- **标准库纯算法模块自举（std.bitset / std.random / std.hash）**：`bootstrap/std-pure-algo`
  分支把三个模块的纯算法实现改用 Kaula 重写，与原 C 实现逐字对齐 ABI
  （同名符号、同布局结构体、同原型，`size_t`/`int`/`const void*` 经 `adopt`
  套用类型绑定），可互为替换：
  - `std/bitset/bitset.kl`（25 个公开函数）——修掉 C 版 6 处边界缺陷：
    `shift_left` 在 `words_shift == 0` 的 `size_t` 下标回绕越界写、
    `shift_right` 在 `words_shift > word_count` 的 `wc-ws` 回绕、
    `size == 0` 的 UB、`set_all` 把补齐位算进 `count`（100 位集合 `count` 由
    128 修正为 100，建立「补齐位恒 0」不变式）、`and/or/xor` 对 `result` 容量
    不足时不截断直写、以及改走幸存段分配后 `bitset_destroy` 真正归还内存。
  - `std/random/random.kl`（23 个公开函数）——算法不变（splitmix64 + xorshift128+，
    `seed=42` 首输出与 Python 独立参考实现逐位一致）；`random_seed_from_time`
    改用 `time_now_ns()` 高精度混合（原 `time(NULL) ^ (clock()<<32)` 同一秒内
    短进程种子相撞）；独立生成器改走幸存段分配并真正销毁。
  - `std/hash/hash.kl`（21 个公开函数）——SHA-1 / SHA-384 / SHA-512（一次性与流式
    上下文）、CRC-64/XZ、HMAC-SHA512、PBKDF2-HMAC-SHA512、`hash_compute` 分派；
    `bytes_to_hex` 不再手写 `String` 的 SSO 内部结构；上下文销毁清零并真正归还内存。
    SHA512 常量表使用**全局定长数组**（依赖下方 Fixed 段「全局数组字面量初始化」修复）。
  - 语料：`test/std_bootstrap_bitset.kl`（44 断言）、`test/std_bootstrap_random.kl`
    （21 断言）、`test/std_bootstrap_hash.kl`（28 断言，FIPS 180-4 / RFC 8018 向量）。
    生成 C 必须以 `kaulac --release`（debug 溢出护栏会拦截合法回绕运算）。
  - 构建接入：`toolkit_build.py:build_std_lib()` 现在把三个 `.kl` 经 kaulac
    （`--release -no-cache`，空 main 驱动 + `KAULA_TU_EXPORT_DIR` 导出 TU C）
    生成的 C 编进 `libkaula_std.a`，并把被取代的 `bitset.c` / `random.c` /
    `hash_ext.c` 从源列表剔除；缺 kaulac 时退回 C 实现，生成失败则整体失败
    （不静默混用）。kaulac 侧新增可选环境变量 `KAULA_TU_EXPORT_DIR`（多 TU 物化时
    顺带导出各 TU 的 C 源，失败只告警）。
  - 文档：新增 [`docs/std-bootstrap.md`](docs/std-bootstrap.md)（ABI 契约、边界修复、
    构建接入方式、剩余缺口（kaulac 按需编译 std 对象仍走 C）与新增自举模块清单）。
- **自举途中暴露并修复的编译器缺陷**（均已带单元测试与语料，`go test ./...` 全绿）：
  - 跨文件零参 `pub` 函数返回类型推断为空 → 条件位置误报 `condition_type`
    （`sema`：CLI 已收集的 `localImportReturns` 同步注入 sema，
    `inferExpressionType` 回查命中即返回真实类型）。
  - 同族缺陷：`type CI = adopt int` 后的 `const W = 64` 被 `parseTypeStringImpl`
    吞进类型串（W 声明整条消失）、`extern fn` 之后的 `const` 被吞进返回类型。
    `const` 只允许作类型串首限定符；基础类型之后的 IDENT 只接受 C 多词类型
    延续词（`unsigned`/`long`/`short`/`signed`/…），否则结束类型解析；
    附带把「类型串补空格」移到延续词判定之后（否则提前返回的类型串带尾空格，
    sema 查表得到 `'CVoid '` 之类的未知类型）。
  - 返回本文件 struct **值** 的函数不出前置原型 → 同 TU「先调用后定义」报 C 错误
    `call to undeclared function`（`codegen.isUserDefinedType`；跨文件类型仍保守跳过）。
  - `codegen` 测试辅助 `extractFuncC` 只匹配首个签名片段，新原型出现后命中原型行
    （无函数体）→ 改为跳过以分号结尾的声明行。

### Docs
- **文档版本号示例统一改为系列表述（v1.2 系列 / `v1.2.x`）**：`README.md` 版本号
  章节此前仍停留在 v1.0 时代（发布版本示例 `v1.0.42`、"x = 自 v1.0 以来的提交次数"
  的旧计数口径），示例输出停留在 `v1.1.1`；`docs/tools/versioning.md` 版本格式表、
  命令示例与 `version.json` 格式示例、`docs/deployment.md` 真实版本号示例、
  `docs/incremental-cache.md` 落地状态标记与缓存示例，全部改为系列表述
  （`v1.2.x` / "v1.2 系列"），不再硬编码具体补丁号，避免文档随发版频繁过时。
  保留不可变的历史事实表述（切版演算示例 v1.1.1 / v1.2.1、v1.1.559、
  "自 v1.1.378 起修复"、v1.0 历史 tag 等）——这些是版本规则与勘误历史的
  归档记录，改为系列表述会破坏可推导性与信息量。

### Fixed
- **全局定长数组的数组字面量初始化器被静默丢弃为 `{0}`**：全局变量生成路径
  （`codegen.go` 顶层 `VariableDeclaration` 分支）把「非字符串字面量」的初始化器
  无条件替换为 `{0}`，`u64 K[4] = [11, 22, 33, 44]` 生成 `uint64_t K[4] = {0};`
  ——零告警零错误，全部初始值在编译期丢失，运行期读到全 0（`std.hash` 自举的
  `SHA512_K[80]` 常量表实测触发：哈希会被静默算错）。
  修复：数组字面量 → brace 初始化器逐元素生成（与局部定长数组路径对齐），元素
  类型经新增的 `inferArrayTypeElem` 从 `[]i32` 与 `i32[10]` 两种拼写提取；
  短于声明尺寸交给 C 语义零填充，超尺寸由 clang 编译期报错；其余标量初始化值
  照旧降级 `{0}`（无初始化器的全局数组形态不变）。
  回归：`codegen/global_array_init_test.go`（5 断言，含 `> i64max` 大常数与
  短初始化器零填充）、语料 `test/global_array_init.kl`（debug/release 双模式）。
- **含 `adopt` 别名值参数的 `pub` 函数缺失跨 TU 原型**：`isUserDefinedType` 对
  `typeAliasTypes` 命中的值类型参数一律保守跳过前置声明 → `fn bitset_create(size: Size)`
  （`Size = adopt size_t`）不进 TU header，其它 TU 调用时 clang 报
  `call to undeclared function`（C99 无隐式声明；`std.bitset` 自举的跨 TU 调用实测触发）。
  修复：本文件别名 typedef 在 `typeCode` 中先于 `forwardDecls` 输出，值类型参数
  可安全进原型；跨文件别名（`localPubTypes`）仍保守跳过。
  回归：`codegen/tu_header_adopt_proto_test.go`。
- **页式大对象池 `madvise(MADV_FREE)` 100% 静默 EINVAL**：`kmm_v4_survivor_paged_free`
  直接把 `hdr`（`malloc` 返回的地址）交给 `madvise`，但 glibc 的 mmap 大块返回地址是
  页对齐 + `2*SIZE_SZ`（x86-64 上 mod 4096 = 16），动态 mmap 阈值抬高后改从 arena 出时
  更是任意 16B 对齐地址，故 `MADV_FREE` 从未生效，内存压力下无法惰性归还物理页。
  修复：起点取「元数据（hdr + 池节点）末尾所在页的下一页」、终点按块尾向下页对齐，
  既满足页对齐又不把 hdr/magic/size/next 放进可回收页（否则内核零填充会毁掉池栈）。
  实测 12/12 次 `madvise` 从 `EINVAL(22)` 变为成功，模拟回收后 RSS 34MB → 1.7MB，
  复用与 `paged_contains`/`paged_free` 全部正常。
- **多 TU 构建丢 lambda 定义（`use of undeclared identifier _kaula_lambda_N_env`）**：
  定义 TU 的两条组装路径（`tuMode == "definition"` 短路径与无模板 `!hasMain`
  回退路径）此前不输出 `lambdaBlock`（env typedef + static 闭包函数），被导入
  文件内的 lambda（如 `kw_on(btn, "click", fn(...) {...})`）在自身 TU 内只有
  调用表达式没有定义。实测事故：kaulaweb `counter.kl` / `backend_wasm.kl`
  的定义 TU 编译失败。两条路径均补拼 `lambdaBlock` 并计入 funcOffset。
- **pkglib 第三方库 `-I` 落在 `-x none` 之后，多 TU 编译段丢失**：
  `compileCCodePlan` 把 pkglib 的 include 路径追加在链接段参数区（`-x none`
  之后）；多 TU 构建按 `-x none` 切分编译/链接参数（`splitLinkInputs`），
  `-I` 不会传给各 TU 的 `clang -c`，第三方头
  （`webview/core/include/webview.h`）include 失败。单 TU 路径因 clang 的
  `-I` 与位置无关而正常，问题仅在多 TU 暴露。修复：include 路径统一在
  `-x none` 之前注入（`pkgIncludeArgs`），链接段仅保留 `-L` / `-l`。
  实测事故：kaulaweb `backend_smoke.kl` 多 TU 编译 fatal error
  `'webview/core/include/webview.h' file not found`。
- **类型别名字符串吞并下一条语句**：`parseTypeStringImpl` 解析泛型闭合
  （`>`）后按白名单判断终止符，语句起始关键字（如 `const` / `fn`）不在
  白名单内会落入外层循环把下一条语句开头吞进类型串——真实事故：
  `type R = closure<string>` 后跟 `const K = 1024` 时，`UnderlyingType`
  混入 `const K` 且 K 的声明消失。改为泛型闭合后仅允许 `*` 指针后缀延续，
  其余 token 一律结束解析。
- **跨阶段错误计数误伤本轮 Parse**：`Parser.Parse` 以 `HasErrors()` 判定
  解析成败，但错误收集器进入 `Parse` 前可能已带有上一阶段（前一个 TU 的
  sema 等）写入的错误，导致本轮 Parse 误判为「解析失败」跳过 Validate——
  AST 里 import 语句的 `IsLocal`/`LocalPath` 全部为空，多文件编译随机
  undefined reference。改为按「本轮新增错误数」（解析前快照基线）判定。
- **闭包类型解析/调用链修复（kaulaweb 迁移暴露）**：
  - closure 结构体 typedef 独立成 `closureTypeCode` 段并先于 TU prelude
    输出（跨 TU 前置段里的别名 typedef 可能直接引用
    `_kaula_closure_<hash>` 类型名）；
  - `type Handler = closure<...>` 别名解析（sema `resolveTypeAlias` /
    codegen `resolveTypeAlias`）：赋值兼容检查、可调用检查、闭包变量与
    `obj.field` 闭包字段调用均先解析别名再判定，println 对闭包返回值
    的类型推断不再退化为整型强转；
  - closure 类型全局变量零值初始化 `{0}`（`= 0` / `= NULL` 被 clang 拒绝）。
- **class 句柄/数组元素的借用判定（悬垂回收）**：局部 class 句柄由「返回
  同类的普通函数」（池访问器如 `elem_at` / `style_at` / `box_at`）初始化时，
  对象归全局池所有，深释放会回收池对象——现标记为借用指针；`[N]Class`
  数组元素读取同理（元素归数组所有）。构造器调用不在借用之列。
- **PCH 指纹文件系统根护栏在 Windows 失效（遍历整盘挂死）**：护栏此前仅
  比较 `filepath.Abs(root) == "/"`，而 Windows 上 `filepath.Abs("/")` 会
  归一化为当前盘符根（如 `C:\`），护栏永不命中；一旦根目录进入指纹
  roots，`WalkDir` 会递归整盘导致编译在 PCH 指纹阶段挂死（`go test`
  的 `TestPchHeadersFingerprintSkipsFilesystemRoot` 5s 超时暴露）。修复：
  经 `filepath.VolumeName` 识别卷根（`X:\` / `X:/`）与 Unix `/` 一并跳过。
- **codegen 闭包单元测试与 `closureTypeCode` 段拆分脱节**：closure typedef
  独立成 `closureTypeCode` 后，`closure_test.go` 的 `runClosureC` 仍只拼
  `genericTypeCode`，生成的 C 源缺 `_kaula_closure_<hash>` typedef（全部
  报 use of undeclared identifier）。测试拼装补上 `closureTypeCode`，
  与真实管线（TU prelude / entry / 回退路径）保持一致。

### Changed
- **`kmm_v4_alloc` 内联 bump 快路径**：`std/memory/memory.h` 为生成 TU 与 stdlib TU 提供
  `static inline` 快路径（TLS 读 + 指针加法，慢路径走 `kmm_v4_alloc_slow`），消除每次分配跨 TU
  调用与完整慢路径栈帧；16B/64B churn 与纯分配吞吐提速 1.2–1.7x，混合负载达 2.41–2.49x glibc；
- **修复 `std.concurrent.thread_create`/`thread_self` 句柄作用域逃逸**：`pthread_t*` 改由
  `kmm_v4_global_alloc`（幸存段）分配，避免循环迭代作用域回卷导致连续 `thread_create` 返回同址句柄、
  `thread_join` 重复 join 同一线程（4 线程 16B/64B churn 复现校验和随机错误）；
- **KMM V4 性能基准全面更新（KMM vs glibc malloc/free）**：`README.md`、`docs/README.md`、
  `docs/code-generation.md` 三处基准表统一替换为语言层端到端实测（`kmm_v4_alloc`，编译器自动
  作用域回收，无手动释放），场景对齐原表 4 项：16B 小对象分配+回收、64B 对象分配+回收、
  纯分配吞吐量（64B, 1M 次/轮）、混合负载（16~1024B 交替）；双档位、15 轮中位数、
  握手协议剔除启动开销，C 与 Kaula 校验和逐位一致。实测 16B/64B 定长热点慢于 glibc tcache
  （0.28–0.37x），混合负载领先 1.82–1.92x；同步移除"比 malloc 快 2-20x"的旧口径描述，
  并与 `Kaula_benchmark` 的 `kmm` 套件（`T15`～`T18`）一一对应。
- **v1.2 切版（minor 归档 + 严格减法）**：`python scripts/version.py --cut-minor 1.2`
  将 v1.1 最后一个提交的总提交数 999 归档为 v1.2 的 `base_total`，`current_minor`
  切至 `1.2`；切版提交 `PATCH = 1000 − 999 = 1` → **v1.2.1**。v1.1 历史版本号
  全部保持不变，文档 `docs/tools/versioning.md` 同步更新；沿用 v1.1 流程，
  不自动打 tag、不发 Release。

### Added
- **`std.args` 命令行参数访问与入口自动捕获**：
  - 用户态生成的 `main(int argc, char** argv)`、`#[test]` runner 入口以及无 `fn main`
    的模板壳均在入口调用 `kaula_args_init(argc, argv)`；裸机 `kaula_main(void)`
    与 `--boot user` 入口签名保持不变，不链接 `libkaula_std.a`。
  - 新增 `std/args/args.{h,c}` 与 `compiler/stdlib.json` 的 `std.args` 模块登记，
    提供 `kaula_args_count()`、`kaula_args_get(i32)`、`kaula_args_get_i64(i32, i64)`
    三个函数。字符串返回值为拷贝（KMM 管理），不别名 `argv` 进程内存；
    数值解析严格十进制，拒绝空白、尾随字符与 `i64` 溢出/下溢，越界与负索引
    安全降级为空串 / fallback。
  - 验证：`go test ./...` 全绿（新增 `args_entry_test.go` 覆盖用户态/裸机/测试
    runner 三条入口路径）；`test/stdlib_args_test.py` 覆盖无参数、空串、SSO
    临界、4096 字节长参数、i64 上下界、12 类非法数值与 501 参数压测，全部通过；
    现有 `.kl` 回归样本与 `kaulac unittest` 无退化。
  - 文档：新增 [命令行参数 (std.args)](docs/tutorials/command-line-args.md)，
    更新教程索引、标准库使用、标准库集成统计与 [Unreleased] 记录。

### Fixed
- **托管入口未链接 `std.args` 导致链接期 undefined reference `kaula_args_init`**：用户态 `main` 入口无条件捕获 `argc/argv` 并调用 `kaula_args_init`，但 `usedModules` 只来自显式 `import`，程序未 `import std.args` 时 `args.c` 不进入链接清单。按既有隐式依赖模式（按生成代码中是否出现符号补挂模块）将 `kaula_args_init(` → `std.args` 纳入隐式链接依赖；裸机 `kaula_main(void)` 不发射该符号，不受影响。补入口捕获 argv → `std.args` 登记的回归用例；`go test ./...` 与 `-race` 全绿。
- **函数级对象存在性逐个 os.Stat（增量编译链接前开销）**：函数片段复用检查原为对每个 frag 单独 `os.Stat` 对象路径；改为编译前一次性 `ReadDir` 列出 `.o` 基名集合做成员判定，目录缺失与非对象/目录项语义保持不变。补充集合读取的单元用例。
- **本地 import 被重复 parse（前端冷编重复劳动）**：`collectLocalPubFuncs / AllFuncs / PubVars / PubTypes / PubFuncReturns / PrefixDefs` 等收集器各自独立遍历本地 import 闭包并重复词法/语法解析每个导入文件。新增 `localImportRegistry`：遍历闭包时按绝对路径只 parse 一次，按 DFS 前序登记 AST，全部收集器复用同一份 AST；保留既有环检测、解析错误记录与「先到先得」覆盖语义。新增注册表去重 / 符号收集用例。
- **链接指纹重复全目录遍历 + 快照 TU 产物双份落盘（增量/冷编缓存路径固定开销）**：
  - `ComputeLinkFingerprint` 同一进程内被前端上下文指纹与整程序缓存指纹各算一遍，
    两次输入根集合完全相同；新增进程内 memo（根路径归一化排序为键），第二次直接复用
    结果，避免重复递归 stat + 哈希。memo 生命周期 = 进程，源码在编译中途不被改写。
  - 前端快照的多 TU 生成 C 源原本既写一份 `-tu/` 文件，又在 JSON 内嵌一份完整字符串；
    入口 C 源也在 JSON 重复落盘。改为 JSON 只存各 TU 产物内容哈希（`tu_file_hashes`），
    源只落 `-tu/` 目录，回载与物化按哈希校验后从缓存目录复制；旧快照缺哈希保守判未命中。
  - 验证：新增指纹 memo 复用/重算、TU 产物哈希回载物化、篡改产物判未命中等用例；
    `go test ./...` 与 `-race` 全绿，无回归。
- **前端快照无界增长与快照扫描浪费（缓存膨胀 + 增量路径 I/O 税）**：
  - 现象：快照键混入源哈希/导入哈希，每次源码改动都落一条新条目（`.json` + `.c` +
    `<key>-tu/`），但 `Clean()` 只清理主 `.c` 缓存，前端快照目录永不淘汰；连续多轮
    编辑后目录堆积大量历史快照，`FrontendCheck` / `FindEquivalentSnapshot` 逐条读取
    整份生成 C 与 TU 产物并算哈希，磁盘占用随编辑次数线性增长。
  - 修复：新增 `CleanFrontendSnapshots`——按上下文分组（keyExtra|linkFP|path）保留最近
    2 份，全局上限 32 份，超出按最旧优先淘汰；配套删除 `.json`/`.c`/`-tu/` 及已无
    对应快照的 `frontend-run/` 孤儿物化目录；每次落盘后自动淘汰，显式 `cache clean`
  一并覆盖。快照读取拆为「廉价 JSON 元数据比对」与「`.c`/TU 内容校验」两步，字段不
  匹配即跳过，不再为不匹配快照白读大体积产物。
  - 验证：新增分组淘汰、全局上限、孤儿目录清理、上下文隔离、残缺 JSON 容错与 40 轮
    「编辑→存快照」收敛压测用例；`go test ./...` 与 `-race` 全绿，无回归。
- **修复纯空白/注释改动仍触发全量重编译（前端缓存判等的两处漏洞）**：
  - 现象：一万行 `-release` 源码仅追加空行/注释时编译耗时约 330–450 ms
    （与一字未动的 14 ms 相差 20 倍以上），前端快照缓存形同失效。
  - 根因：① 生成 C 头部写入 ` * Generated at: <编译时间戳>`，导致
    `CheckWithCOutput` 的逐字节内容判等必然失败；② 前端快照第一级检查要求源文本
    哈希一致，文本一变即退回运行 parser + 反射式 `CanonicalASTHash` 的慢探针。
  - 修复：新增 `CanonicalCHash` 仅归一化文件头生成时间戳行（不误伤字符串字面量），
    `CheckWithCOutput` 改为比较归一化哈希；新增 `LexicalCanonicalHash` 做剥离
    注释/空白后的 token 流摘要，写入前端快照 `LexHash`/`TULexHashes`，源文本变化时
    先做 O(tokens) 快路径判等，词法流一致即直接命中快照。
  - 验证：新增 `TestCanonicalCHashNormalizesHeaderTimestampOnly`；一万行 5 次采样
    中位数：一字未动 15.31 ms、仅改空白/注释 22.67 ms、改一行计算逻辑 15.10 ms、
    冷编 4854.06 ms；前端缓存 OFF/ON 为 485.12 / 15.97 ms（30.4×），
    各组产物输出均与冷编逐字节一致。
- **致命错误路径补 `fflush(stdout)`，修复管道/重定向下已缓冲 stdout 丢失**：
  - 现象：程序在管道或文件重定向下 stdout 为全缓冲；运行期 FATAL（整数溢出、
    窄类型截断、越界、UAF、KMM double free / 悬空指针）或断言失败调用
    `abort()`/`exit(1)` 时，C 标准不保证刷新 stdio 缓冲，FATAL 之前 `print`
    出的内容会静默丢失。
  - 修复：`src/kaula_runtime.h` 的托管模式 5 处致命/断言路径
    （`kaula_report_fatal`、`kaula_assert_failed`、`kaula_bounds_fail`、
    `kaula_bounds_ptr_idx` 的 UAF 分支、`kaula_trunc_fail`）与
    `src/kmm_scoped_allocator_v4.h` 的 2 处 KMM FATAL 路径在写 stderr 前
    统一 `fflush(stdout)`；裸机模式不受影响（无 libc / stdio）。
  - 验证：u8 溢出 FATAL 用例在重定向下保留 `BEFORE_FATAL_MARKER`，stderr
    正常输出 `KAULA FATAL: integer truncation`。
- **登记 `std.io.flush()`，提供无参刷新 stdout 入口**：
  - 现象：标准库 C 侧已有 `file_flush(File)` 与 `flush(void)`，但
    `compiler/stdlib.json` 未登记 `std.io.flush()`，调用报
    `unknown_stdlib_function`。
  - 修复：`std/io/io.h` 声明 `extern void flush(void)`、`std/io/io.c` 实现
    `fflush(stdout)`，`compiler/stdlib.json` 登记 `"flush": {"args": []}`。
  - 验证：管道下 `print("HELLO"); flush(); print("WORLD")` 输出 `HELLOWORLD`；
    文档 `docs/stdlib-integration.md` 补用法。
- **`-cc gcc` + LTO 路径跳过 lld，修复 `undefined symbol: main`**：
  - 现象：gcc 13 的 LTO 插件与 `ld.lld` 协作存在缺陷，`-cc gcc` 且默认开启
    LTO 时链接报 `ld.lld: error: undefined symbol: main`；gcc+flto+默认 bfd
    ld、clang+flto+lld 均正常。
  - 修复：新增纯函数 `skipLLDForGCCLTO`，当编译器家族为 gcc 且 LTO 开启时
    不注入 `-fuse-ld=lld`，回退 gcc 默认链接器（bfd/gold）；clang 家族与
    `--no-lto`/`--debug` 行为不变。新增 `TestSkipLLDForGCCLTO` 覆盖全部分支。
  - 验证：`-cc gcc` 编译冒泡排序用例通过，输出 `0..9`；文档
    `docs/build-config.md` 补链接器策略。
- **增量缓存补齐运行时头依赖，修复头变更后旧对象被复用**：
  - 现象：函数级增量缓存 ctxKey 只覆盖 ctx 源码与编译参数，不含被所有生成 TU
    无条件包含的 `kaula_runtime.h` / `kmm_scoped_allocator_v4.h`，改头后旧
    `ctx.o` 被复用，导致头里的修复静默不生效；链接指纹 `collectLinkFingerprintRoots`
    的 runtime 文件列表也误指到 kaula 根且漏列上述头。
  - 修复：ctxKey 纳入 `runtimeHeaderDigestFromArgs`（按 `-I` 顺序取关键头首个
    命中的内容摘要）；链接指纹改为从 `src/` 取文件并补列运行时头，同时覆盖
    installed 模式的 `build/include/kaula`。新增 `TestRuntimeHeaderDigestFromArgs`。
- **slab 中/大档 level0 改按字节预算定槽位，修复单对象场景数 MB 级驻留放大**：
  - 现象：某档首次触达时懒分配一次性提交 `slots × bucket_size` 并清零，
    而中档（2KB~64KB）固定 256 槽——一个 44KB 请求落入 48K 密档即提交
    49152×256 ≈ 12MB。spectral-norm 仅 3 个 44KB 向量实测 RSS 14.5MB
    （真实数据 132KB，放大约 100×）；单次 1MB 分配同理提交 8MB。
  - 根因实验：空程序 RSS 1.4MB；分配 3×44KB 后 14.1MB（增量与请求量无关、
    与档宽×256 相关）；3 次 8B 与 1 次 8B 驻留相同，排除分配次数假说。
  - 修复：`kmm_v4_slab_slots_for` 中/大档改按 `KMM_V4_SLAB_LEVEL0_BUDGET`
    （256KB）定槽位，向下取 2 的幂、保底 1 槽（48K/64K 档 4 槽、128K 档
    2 槽、≥256K 档 1 槽）；小档（≤2KB）保持 256 槽不动。批量场景由逐级
    翻倍增长机制按需扩容承接（C 级批量测试 1000×44KB 数据完好、驻留与
    数据量线性）。
  - 验证：`scripts/run_tests.py` 208/208 通过；`go test ./...` 22 包全部
    ok；CLBG 七题输出逐字节一致，RSS 显著下降（spectralnorm 14.5MB →
    ~2MB），耗时无退化；churn 20 万次混合档位分配/释放正确性与修复前
    一致（bad=0），常驻 142MB → 38MB。
  - 文档：`docs/core-runtime.md`（§2.4.0 桶增长、§2.9 常量表、§2.10 已知限制）。
- **多 TU 拆分编译启用 LTO，修复跨 TU 内联缺失导致的性能退化**：
  - 现象：多 TU 模式下每个函数被编成独立 `.c`/`.o`，clang/gcc 不跨 TU 内联，
    内层 O(n²) 循环里每次迭代都 `call` 热点小函数。CLBG spectralnorm 的
    `evalA` 被调约 6 亿次，实测 6.92s；启用 LTO 后 1.36s（约 5× 差距）。
  - 修复：在 `clangArgs` 注入 `-flto`；`compileArgsForTU` 继承除 `-o` 外的全部
    flags，分片编译与最终链接两端一致地带 LTO（仅一端带会导致 LTO 失效或
    bitcode 不匹配）。默认开启，`--no-lto` 可显式关闭，`--debug` 模式自动跳过
    （避免优化干扰行号调试）。
  - 验证：全量 Go 测试通过；CLBG 四题 checksum 逐字节一致；spectralnorm
    6.92s → 1.36s，nbody/fannkuch/mandelbrot 持平无退化。
  - 测试：`compiler/cmd/kaulac/multi_tu_test.go` 新增 `TestLTOEnabled` 覆盖
    默认开启 / `--no-lto` / debug 跳过 / cfg 为 nil 四条分支。
  - 文档：`docs/build-config.md`（LTO 小节）。

### Added
- **有界指针：指针→整数 round-trip 编译期拦截（`pointer_int_roundtrip`）**：
  - 堵住「`i64 addr = as<i64>(p) + N` 再 `as<i32*>(addr)`」这类通过整数强转打平
    指针、算术偏移后转回的越界逃逸——extent 容量信息经算术污染后不可恢复，
    编译期直接报错 `pointer_int_roundtrip`。
  - 无算术的纯传播 round-trip（`as<i32*>(as<i64>(p))`）不误伤：恢复源指针的
    extent，运行期越界护栏继续兜底。
  - 实现：sema 端 `ptrIntTaint` 污点映射 + codegen 端 `ptrIntTaint` 影子恢复，
    仅追踪「标识符」链（保守口径，宁可漏报不误报）。
  - 文档：`docs/pointer-bounds.md`（§5.1/§6）；测试：
    `test/pointer_roundtrip_clean.kl`、`test/errors/p11_pointer_int_roundtrip.kl`。
- **依赖图体检 `kaulac pkg verify` 与智能整理 `kaulac pkg tidy`**：
  - `pkg verify`（只读、不联网）校验四项：循环依赖（复用 DFS 三色标记，error）、
    `dependencies` 声明名与 Git URL 推断名一致性（error）、`depends_on ↔ import` 漂移（warning）、
    `kaula.lock` 残留（warning，transitive 来源不算残留）。有 error 时非零退出。
  - `pkg tidy` 默认 dry-run，`--apply` 才写回：自动删除"已声明未 import"的依赖与锁残留，
    漏声明只报告不自动加（版本/URL 无法可靠推断，需人工 `pkg add`）。写回为原子操作。
  - 关键：import 按 external / stdlib / pkglib drop-in / 本地文件四类区分，
    只有 external 参与 dependencies 比对——避免把 drop-in 库和本地文件误判成漏声明。
  - 新增 `internal/pkgscan`（基于 parser AST 的只读 import 扫描，跳过可解析性检查、
    关闭 verbose 日志）；`internal/pkgmgr/depgraph.go`（分类 + 校验 + tidy 纯逻辑）。
  - 文档：`docs/dependency-verification.md`；测试：`pkgscan/scan_test.go`、
    `pkgmgr/depgraph_test.go`；端到端验证 verify 非零退出与 tidy 写回幂等。

### Fixed
- **传递依赖循环依赖不再被静默吞掉**：`ResolveTransitiveClosure` 原先用「已解析即跳过」的去重遍历传递依赖，
  `A -> B -> A` 这类环会被静默跳过，编译照常成功。现改为闭包拉取完成后重建依赖图，
  用 DFS 三色标记做环检测：命中环返回 `CircularDependencyError`（含完整闭合路径，
  如 `circular dependency: A -> B -> A`），在依赖解析流程中作为错误终止编译；
  其它传递依赖失败仍保持警告行为，正常 DAG 不受影响。
  文档：`docs/dependency-cycle-detection.md`；测试：`internal/pkgmgr/cycle_test.go`
  （12 用例，含万节点环 / 万节点 DAG 压测与本地 git 包端到端闭环）。

### Added
- **`:=` 错误传播增强 L1/L2（must_use + 两档语义）**：
  - L1：语义分析跟踪非 `:=` 绑定的 Result 值，未被消费（match / 检查 /
    解包 / 传播 / return）即给出 `result_must_use` 警告；裸丢弃 Result 调用
    同样告警。`#[unused]` 可显式豁免。
  - L2：`:=` 作为推荐传播档天然消费错误；普通 `=` 绑定 Result 纳入 must_use
    跟踪，形成「传播 / 就地处理」两档。
  - 新增编译选项 `--Werror`，把所有警告（含 `result_must_use`）提升为错误。
  - 文档：`docs/try-assign-enhancements.md`；测试：
    `sema/result_must_use_test.go`（7 用例，含 -Werror 提升验证）。
- **`:=` 错误传播增强 L3（`?wrap` 错误上下文）**：
  - 新增后缀语法 `x := f() ?wrap("上下文")`，Err 传播前通过
    `std.error.error_wrap` 包一层上下文，形成可打印的因果链。
  - 校验 Err 载荷必须为 `Error*`；生成的 C 重建同类型 Result 的 Err
    变体后返回，而不是只返回 `Error*`。
  - 回归修复：枚举变体指针载荷（如 `Err(Error*)`）此前解析时丢 `*`，
    生成的 C 字段变为值类型；match 指针绑定此前会在 case 块外被发射
    `survivor_free` 导致 undeclared identifier。现均修复并加回归测试。
  - 测试：`sema/result_wrap_test.go`、`codegen/result_wrap_test.go`、
    `parser/enum_pointer_field_test.go`；端到端编译运行验证错误链输出。
- **`:=` 错误传播增强 L4（From 错误类型归一）**：
  - 右侧 Result 的 Err 载荷可通过 `fn from_<SrcErr>(e: SrcErr) -> DstErr`
    自动转换成当前函数声明的 Err 载荷；Ok 载荷必须一致。
  - 错误码：`try_assign_ok_mismatch`（Ok 载荷不同）、`try_assign_no_from`
    （缺少转换函数，附应定义的函数签名）。转换只在 Err 分支调用。
  - 测试：`sema/result_convert_test.go`、`codegen/result_convert_test.go`；
    端到端验证 Ok/Err 两条路径（Err(-7) → from_i64 → 99）。
  - 集成语料：`test/try_assign_wrap.kl`、`test/try_assign_convert.kl`。

### Changed
- **版本号方案：minor 切换时 PATCH 重新从 1 计数**：
  `scripts/version.py` 的减法基准从「v1.0 归档提交总数 440 唯一来源」改为
  「每个 minor 各自持有 base_total」。`--cut-minor 1.2` 归档时把旧 minor 最后一个
  提交的总提交数记录为新 minor 的 `base_total`，切版提交即 `v1.2.1`（不再延续
  `总提交数 − 440` 出现 v1.2.560 这类跳号）。`version_history.json` 回填
  v1.1 `base_total = 440`（与 v1.0 相同），故**现有 v1.1.x 版本号全部不变**，
  仅 v1.2 起生效。`get_base_total()` 按 minor 查找，缺失时回退到 v1.0 归档值保持
  向后兼容。文档 `docs/tools/versioning.md` 同步更新。

### Fixed
- **import 校验感知 `-stdlib`/`-pkglib`（修复自定义路径下三方库被误判为模块不存在）**：
  此前 parse 阶段的 `validateImports` 只用自己硬编码的 stdlib.json 候选路径
  （cwd / KAULA_HOME / exeDir 相对），不消费主流程 `findStdlib` 解析出的
  `-stdlib` 路径与 `--pkglib` 目录——典型跨阶段信息断裂。结果：用
  `kaulac -stdlib <自定义>/stdlib.json -pkglib <自定义>/pkglib` 编译时，
  main 已成功分析并链接三方库，parse 却因找不到同一份配置而报
  「导入的模块不存在：<lib>」，只能靠把 stdlib.json 软链到 cwd 绕过。
  修复：main 在 Lex/Parse 前同步解析 `findStdlib` 并通过
  `parser.SetDefaultImportPaths(stdlibPath, pkglibPath)` 注入；Parser 实例
  继承该路径，优先加载主流程同款 stdlib 配置 + pkglib 三方库；注入为空时
  回退原有候选，格式化器等行为不变（无退化）。`SetSkipImportCheck(true)`
  调用方仍完全跳过该检查。
  回归：`parser/import_paths_test.go`（4 用例：三方库识别、全局注入继承、
  未知模块仍拒绝、skipImportCheck 不变）；端到端复现（自定义 stdlib +
  pkglib，cwd 无软链）修复前报模块不存在、修复后前端通过进入代码生成。
  文档：`docs/tools/package-management.md` 搜索路径小节补充 parse 阶段说明。
- **泛型嵌套类型替换（修复泛型函数形参/返回类型里的类型参数不替换）**：
  此前 sema 只对裸 `T` 形参放行（isTypeParameterName 分支），形如
  `Pair<T>`/`Vec<T>`/`Entry<K,V>`/`T*` 的泛型类型构造器不作替换——调用点传
  `Pair<i32>` 时与形参 `Pair<T>` 判不等，导致 `fn swap<T>(p: Pair<T>)` 这类
  签名完全无法使用（误报 arg_type_mismatch / assign_type_mismatch），直接卡死
  容器（Vec<T>/LinkedList<T>/HashMap<K,V>）自举。
  修复：sema 在解析本地函数签名（localFuncSignatureForCall / paramTypeAt）与
  表达式返回类型推断（inferExpressionType）时，用调用点显式类型实参对形参/返回
  类型做标识符边界的递归替换（substituteTypeParams），`Pair<T>` → `Pair<i32>`。
  附带修复：泛型类型实参的空格不再影响类型同一性——`Entry<K, V>` 与
  `Entry<K,V>` 比较前统一规范化（normalizeGenericTypeArgs），否则泛型函数体内
  return 一个泛型 struct 值会因空格差异误报 return_type_mismatch。
  错误类型实参（如 `swap<string>(Pair<i32>)`）照旧在编译期拦截。
  回归：`sema/generic_nested_subst_test.go` 5 用例（struct 形参/返回、多类型
  参数、指针形参、错误类型实参、泛型 struct return）；语料
  `test/generic_nested.kl`（debug/release 双模式）与负向
  `test/errors/p10d_generic_wrong_typearg.kl`。
- **有界指针 malloc-like 名单统一（修复 calloc / kmm5 系分配的编译期漏检）**：
  越界护栏的 malloc-like 识别名单此前在 sema（编译期，release 也生效）、
  codegen 声明路径（C 文本）、codegen 赋值路径（AST）三处不一致，导致
  同一分配在不同路径/构建模式下漏检：
  - `kmm_v4_calloc(count, size)` 是双参（首参为元素个数，非字节数），
    不能进「首参即大小」的单参名单。此前 sema 的 `unwrapMallocLike`
    未单独识别 calloc，使 `mallocLikeConstantBytes` 的 count*size 乘积
    分支成为**死代码**——calloc 分配的常量越界在编译期完全不拦（仅
    debug 护栏兜底，release 漏检）。修复：`unwrapMallocLike` 单独识别
    `kmm_v4_calloc`；codegen 声明路径新增 calloc 乘积提取
    （`extractCallocBytesFromText` + 平衡括号扫描，支持 `sizeof(标量)`
    作为 size 实参）。
  - `kmm5_alloc / kmm5_alloc_zero / kmm5_alloc_in`（V5 分配器，单参或
    首参即 size）此前 sema 与 codegen 声明路径均未登记——release 漏检。
    修复：三处名单统一补入 kmm5 系。
  效果：calloc/kmm5 系的常量越界现在在编译期拦截（`--release` 同样
  生效），debug 下运行期索引走护栏；边界内访问与运行期 count 保守放行，
  零误报。
  回归：`sema/pointer_extent_test.go` 5 用例（calloc 常量越界/边界内/
  运行期 count 放行、kmm5 系越界）、`codegen/pointer_extents_alloc_family_test.go`
  4 用例（calloc/kmm5 护栏容量 + release 零发射）；语料
  `test/pointer_bounds_alloc_family.kl`（双模式）与负向
  `test/errors/p10b_calloc_oob.kl`、`test/errors/p10c_kmm5_alloc_oob.kl`。
- **值约束分派支持 const 编译期开关（修复静默 fallback 走错分支）**：
  comptime 求值器（`evalIdent`）此前只认字面量与内置 true/false/null，
  `const DEBUG = true` 传入前缀调用的值约束（`tree(mode = :true)`）时
  标识符求值失败 → 所有带约束规则不命中 → **静默 fallback 到第一条规则**，
  编译期开关失效且无任何报错。修复：
  - `comptime.Evaluator` 新增 `constants` 表与 `SetConstant`，`evalIdent`
    按变量 → 常量 → 内置字面量顺序解析；
  - codegen 维护与 `constTable` 并行的强类型常量表 `constValues`（顶层与
    局部 const 声明经 comptime 求值登记，按声明顺序支持 const 引用链）；
  - 值约束分派（`ruleMatches`）注入常量表后再求值；超出 comptime 能力的
    const 不注册，回退原 fallback，不引入新的编译失败面。
  - 效果：值约束分派 + const 字面量开关 = 与 `#ifdef` 等价的编译期分支
    剔除，且更类型安全。
  - 回归语料：`test/prefix_const_switch_regression.kl`（const 布尔/字符串
    开关、const 引用链、字面量直传防回归，7 处分派逐一断言）；
    文档：docs/tutorials/prefix-system.md §值约束。
- **KBUG_TREE_BODY_SECOND_STMT（解析器）**：`tree Name { ... }` 体的语句
  循环在每条语句后多做一次无条件 `nextToken()`，吞掉下一条语句的首个
  token——tree 体第 2 条语句的 `std.io.println` 被解析成 `io.println`
  （sem 报 undefined 'io'），`n * 2` 被解析成残缺表达式。修复后与裸块
  （parseBlockStatementIterative）共用同一循环约定。
  回归：`parser/tree_body_second_stmt_test.go` + 语料
  `test/tree_body_multi_stmt.kl`。
- **KBUG_TREE_BODY_BARE_PARAM（宏展开）**：tree 体内对**已声明宏参数**
  的裸名引用（不带 `$`）此前不做参数绑定，调用点内联展开时裸名原样
  落进 C——外层无同名变量时直接崩 clang（`m * 2;` → unary '*'）。
  修复后宏改写器对 tree 体走专用路径：裸参数名与 `$参数` 一样绑定到
  调用点实参（与函数形态 `void draw(int64_t n)` 的裸参数语义一致）；
  模板本地变量已先经 alpha 重命名，不会与之碰撞。
- **KBUG_TREE_BODY_DOLLAR_PARAM（宏展开，补全裸名修复）**：tree 体内
  `$参数` 形式（带 `$`）在 KBUG_TREE_BODY_BARE_PARAM 修复后反而被排除——
  `rewriteTreeExpr` 用 `!id.IsPrefixVar` 只放行裸名，`$n`（IsPrefixVar==true）
  被挡在参数表绑定之外，内联展开时原样落进 C（`n * 2;`），gcc 报
  unknown type name 'n'，与裸名行为不一致，违背文档「两种等价写法」的承诺。
  修复：去掉 `!id.IsPrefixVar` 条件，`$参数` 与裸名在 tree 体内统一走
  参数表绑定（命中参数表才替换，模板本地变量已 alpha 重命名、直引走 Frees，
  不会误伤）。回归：`codegen/tree_body_bare_param_test.go`
  `TestTreeBodyDollarParamBinding`（$参数 绑定到实参、无裸 m 残留）。
- **教程语料校验包装规则（verify_tutorials.py，修复 CI 红）**：顶层声明
  正则 `TOPLEVEL_RE` 此前只认关键字开头（import/fn/struct/enum/...），
  `#[prefix] fn draw(...)` 这类属性注解开头的声明不被识别为顶层，被
  缩进塞进自动 main()，编译报 undefined_prefix。修复：正则补 `#\[[^\]]*\]`
  分支，`#[prefix]`/`#[prefix,tree]`/`#[tree]` 等注解行均按顶层声明处理；
  同时去掉分组外的 `\b`（`#` 后无词边界，原 `\b` 会使属性分支失配）。
  验证：`verify_tutorials.py --only prefix-system` 20/20、全量教程 107/107
  通过（含之前卡住的 prefix-system#12）。

### Added
- **结构宏 `$x.type` 查询（只查不参数化）**：
  模板体可用 `$参数.type` 在展开期查询调用点实参的静态类型名，结果物化为
  字符串字面量（`i64` / `string` / `f64` / `bool` / `char`，静态类型未知为
  `unknown`），不引入类型参数、不实例化模板。类型别名归一与 `tree(类型名)`
  约束同口径（`int`/`int64`→`i64`、`str`→`string`，剥离指针/可空后缀）。
  `$x.type` 在 let 绑定之前物化，兼容 C 函数形态同步处理，生成码不残留
  `x.type` 成员访问。`comptime($x.type == "...")` 的条件在代码生成期求值，
  `if comptime(...) { ... } else { ... }` 只生成命中分支，未命中分支不进入 C。
  回归：`codegen/macro_type_query_test.go`、`parser/tree_body_second_stmt_test.go`
  的解析用例；文档：`docs/tutorials/prefix-system.md`。
- **结构宏展开错误双层定位栈**：
  展开期错误现在附带「展开定位栈（内层 → 外层）」，每层同时给出宏定义处
  与调用点处（`file:line:column`，内联源码为 `line:column`）。嵌套宏调用的
  外层帧在模板改写时就记录，内层宏在外层展开返回后才展开也能接回完整链路，
  不再只报内层一帧；递归超限等诊断也补上调用点。无位置信息的旧诊断保持原样。
  回归：`codegen/macro_type_query_test.go` 单层/嵌套定位用例；文档：
  `docs/tutorials/prefix-system.md`「展开期错误定位」。
- **函数级增量编译缓存（Rust 式源码级缓存）+ 运行时组件版本标识**
  （docs/incremental-cache.md）：
  - 生成 C 按稳定标记切分为「上下文 TU + 逐函数片段 TU」，各自独立编译
    成 .o 并按内容哈希缓存，最后统一链接——**改一行只重编对应函数**；
    类型/全局/签名变化使 ctx 指纹变化（保守全量失效，正确性优先）；
  - 编译器构建戳混入片段/ctx 键——编译器升级后函数对象全部失效；
  - 任一环节失败（跨 TU static 引用、罕见 C 形态）整体回退单 TU 路径
    （自愈，正确性永远有兜底）；原子写入防并行构建交错；
  - **运行时组件缓存带版本标识**：kaulac 版本号 + 二进制构建戳混入
    std/runtime .o 语义指纹与 PCH 判活指纹，并落
    `RUNTIME-STAMP.json`（版本/构建戳/C 编译器/优化级别/目标）——
    编译器升级后 std/runtime .o 与 PCH 全量失效重建，杜绝
    "编译器升级了、链接的还是旧运行时"；
  - 顺带修复 **KBUG_DEFAULT_CTOR_MISSING**：类无显式构造函数时
    `Point()` 调用缺定义缺原型（clang: call to undeclared function
    'Point_new'）——合成零参默认构造；
  - 回归：`funcsplit_test.go` / `runtime_stamp_test.go`（5 字段逐一变异）/
    `default_ctor_regression_test.go` + 语料
    `test/incremental_func_cache.kl`；实测无改动重编 0 编译、单函数改动
    复用 3 编译 1、编译器升级 std/runtime .o 全量重建。

### Added
- **KMM V5 region 自动配对回收（auto region pairing）**（docs/kmm5.md §3.6）：
  `kmm5_region_new`/`kmm5_region_free` 由编译器自动配对——region 句柄变量
  离开声明作用域（作用域出口/return/break/continue）时自动发射
  `kmm5_region_free(v); v = NULL;`，漏写 free 不再泄漏。
  所有权判定保守让路：显式 free 优先（绝不 double free）；句柄或 region
  内存逃逸（return / 别名拷贝 / 写穿容器 / 传给会回收 region 的函数 /
  lambda 捕获 / spawn）不自动回收；借用（`bottomUpTree(depth, region)`）
  不妨碍回收；全局/静态/conc/lambda/类方法内不参与。
  实测：N=21 binary-trees 自动形态 checksum 与手动形态逐字节一致
  （RSS 226MB vs 手动 133MB vs V4 4.06GB）；收敛压测 2 万轮 × 64 对象
  （累计 ~40MB）峰值 RSS 1.4MB。回归：`region_auto_free_test.go` +
  e2e `test/kmm5_region_auto_free.kl`（default/sor 双口径）+
  基准资产 `binary_trees_ptr_v5_auto.kl`。
- **KMM V5 生成码安全三修复（C1/C2/C3）**（见 docs/kmm5.md §3.5）：
  - **C1 释放后置 NULL + 编译期二次释放检测**：语句级 `kmm5_release(p)`
    之后生成 `p = NULL`；同一执行路径二次 release 编译期报错（不跨分支，
    绝不误报）；
  - **C2 分配判空（OOM 兜底可达）**：`kmm5_alloc/alloc_zero/alloc_in/
    region_new` 声明生成 `kaula_oom_die` 判空兜底（region bump 失败返回
    NULL 原本绕过 runtime OOM 路径）；runtime `kmm5_alloc/alloc_scope`
    在 handler 自救后重试一次，仍失败 abort——自定义 OOM handler 真正生效；
  - **C3 promote/free 类型集合对称（struct 悬垂）**：深提升 cb 与
    `isPromotableAggregate` 对称覆盖 class+struct，指针字段子 cb 用
    pointee 裸名判定递归合成——struct 聚合不再被浅提升后悬垂；
  - 回归：`v5_release_alloc_promote_test.go` 9 用例 + 既有全量 codegen
    测试 + test_kmm5_api.c 41 项全过。
- **KMM V5 Phase 6（内存效率 + 安全最终解实验）**：
  - **增长因子 4^L → 2^L**：容量过冲上界 x4 → x2，20 万对象 heap 开销
    x1.83 → x1.40；修复分配慢路径从不复扫 cur 以下级的缺陷（churn 负载
    释放槽位无法复用、RSS 一度翻倍），现全满先复扫再增长，churn 稳定 34MB；
  - **空 span 回收** `kmm_v4_slab_shrink`（接入 kmm5_flush/idle_reclaim）：
    位图全空的补充区级归还 OS——per-level state（active/retiring/dead）+
    分配侧 CAS 后守卫 + grow 锁内双重验证的并发协议；实测 20 万对象峰值
    +33.8MB → flush 后 +1.7MB，V4 的"43MB 常驻"问题解决；
  - **typed handle 实验分支** `KMM5_TYPED_HANDLE`：64 位句柄（generation+
    下标），释放即失效，陈旧指针 UAF 在 deref 层被拒绝——不破坏默认 ABI；
    test_kmm5_handle.c 26 项断言 release/debug/TSan 三口径全绿。
- **CLBG 全量 V5 vs V4 对比**（V5 `a5dca6e` Phase 6 / V4 `2135e0e`）：7 道标准题同源、
  同参数、3 轮中位，checksum 全 PASS；时间比 0.977–1.025、内存逐题相同
  （V5 是零源码改动的路由层，heap 同后端）。binary-trees 指针/region 形态 N=20：
  2.412 s/1984 MB vs 2.694 s/66 MB（内存约 1/30，时间未占优）。
  报告见 `test/bench/clbg/REPORT_KMM5_VS_V4.md`。
- **CLBG runner 兼容 gcc-only 环境**：新增 `KAULA_CC` 透传（`-cc gcc`）、
  缺失 clang 不再阻断版本采集；C 参考补 `-D_GNU_SOURCE` 与 `-include string.h`
  以适配 GCC 14 的隐式声明错误。
- **KMM V5 region 实战 CLBG binary-trees（标准参数首次全量可用）**：新增
  `test/bench/clbg/kaula/binary_trees_ptr_v5.kl`——标准递归指针树，每棵树
  一个 kmm5_region、用完 region_free 整批回收。N=21 checksum 与 C 逐字节
  一致；实测 N=21：V5 3.16s/133MB，V4 指针形态 5.97s/4.06GB（内存 x1/30、
  快 1.9×），C 参考 22.2s/264MB（V5 快 7×）。编译器配套：kmm5_alloc_in 与
  "返回 region 内存的函数"按 region 所有权豁免 promote/deepfree/per-object
  free（codegen.go/stmtgen.go/funcgen.go），防对已 region_free 内存的悬垂
  回收；stdlib.json + std/memory/memory.h 登记 kmm5_region_new/alloc_in/
  region_free。CLBG 全套 7 题（binarytrees/nbody/spectralnorm/fannkuch/
  fasta/mandelbrot/revcomp）--quick 校验全 PASS；go test ./... 全绿。
- **KMM 内存占用对比基准**：新增 `test/bench/kmm5/memory_usage.c`——
  V4 heap / V5 heap / V5 region / scope bump 四口径 RSS 实测（2×10⁵ 个
  128B 写满对象 × 20 轮，每场景独立进程）。结论：V5 heap 与 V4 内存
  行为逐字节一致（x1.83，源于 4^L 几何增长过冲，非元数据）；region
  峰值 x1.00 且归还 OS（残留 0.3 MB）；heap 路径释放不归还（slab 补充
  区常驻）。数据与根因分析见 `docs/kmm5.md` §5.1。
- **KMM V5 Phase 2–5 落地（仍源码零改动）**：
  - **Phase 2 / 5（span 登记表）**：新增 `kmm_v4_span_locate`——每个 slab
    level（level0/补充区）按基址有序登记 `[base,end)`，指针→桶/级定位从
    扫 50 桶降为 O(log R)；`kmm_v4_size_of` 与 debug UAF 探针优先走 span 表。
    实测：slab 2048B 探针 20.1→9.0 ns，TLAB 43.8→32.5 ns（slab 16B 因
    自旋锁 3.3→9.2 ns，仍远低于旧 TLAB 扫描）。
  - **Phase 5（debug 毒化）**：debug 构建下 slab free 时把槽位填 0xDD，
    UAF 读可辨识；release 构建编译为空、零成本。
  - **Phase 3（V5 路由）**：`kmm_v4_global_alloc/free` 在 memory.h/memory.c
    统一路由到 `kmm5_alloc/release`——生成代码无需改名即走 V5 入口，OOM
    可经 `kmm5_set_oom_handler` 诊断；旧 ABI 签名/语义不变。
  - **Phase 4（上层 API 更名）**：`kmm5_*` 为 std.memory 新主名（已登记
    stdlib.json），旧 `kmm_v4_*` 保留兼容。
  - kaulac：hosted 运行时链接清单补齐 `kmm5.o`（`kmm_v4_global_*` 路由
    后的符号依赖）；freestanding 仍不编 kmm5（malloc 后端）。
  - 文档：`docs/kmm5.md` 更新 Phase 状态、V4→V5 前后对比与硬边界
    （无 header ABI 下陈旧指针 free 数学上不可区分；slab 空 span 并发
    回收与无锁分配竞态，未强行引入）。
- **KMM V5 兼容层 Phase 1（源码零改动）**：新增 `src/kmm5.{h,c}` 与
  `docs/kmm5.md`。`kmm5_alloc/alloc_zero/alloc_scope/release/discard/
  size_of/realloc/scope_enter/scope_exit/flush/reset/stats/
  set_oom_handler` 与独立 `kmm5_region_*`（malloc 后端 bump arena，
  region_free 批量回收）。关键语义：不插 header、`kmm5_size_of` 查真实
  大小（V4 新增 `kmm_v4_size_of`：slab 精确档 / 页式请求大小 / 未知=0）、
  `kmm5_realloc` 已知大小精确复制、未知大小拒绝并诊断（R4/R6 第一步）、
  OOM handler 可注册。旧 `kmm_v4_*` 签名与语义不变。
  顺手修正 `stdlib.json` 中 `kmm_v4_free` / `kmm_v4_realloc` 的参数类型
  笔误（`void()` → `void*`），并登记 `kmm5_*` 新 API。
  测试：`test/concurrency/test_kmm5_api.c` 41 项断言全过；并发全量
  35 用例全过；编译器 `go test ./...` 全绿。
- **std.io.read_key：非阻塞单字节按键读取**：TUI / 游戏循环需要「这一帧没按键」
  与「输入结束」都返回 0，且下一帧还能继续读；原有 `read_char()` 走 `getchar`，
  在终端 `VTIME` 超时（`read(2)` 返回 0）后 stdio 会永久置 EOF 标志，之后按键
  再也读不到。`read_key()` 直接 `read(2)` 并临时置 `O_NONBLOCK`（POSIX），
  Windows 走 `_kbhit/_getch` 并丢弃扩展键第二字节，保证永不阻塞、无 EOF 粘滞。
  登记进 `stdlib.json`，新增语料 `test/read_key.kl` 守护无输入路径契约，
  `docs/tutorials/stdlib-usage.md` 补充用法与 raw 模式示例。
- **长编译小游戏（kaulac arcade）**：编译超过阈值（默认 10s）时可在等待期间玩一局
  **纯 Kaula** 编写的 TUI 小游戏；编译在后台继续，日志异步落盘，编译结束时游戏
  自动存档、终端恢复并回放被遮挡的编译日志。
  - 监督器架构：编译在子进程执行（`KAULA_ARCADE_INNER=1`），本进程负责异步日志、
    阈值提示、游戏生命周期与终端恢复；编译器的 `os.Exit`/`panic`/测试退出码均无需改造。
  - 日志先落盘再回显：单写者 + FIFO 屏障（`Sync`）保证零丢行，并精确记录游戏遮挡
    的字节区间用于回放；channel 满时对读端背压，不丢日志。
  - 游戏包复用 `pkglib`：`kaulac arcade install/remove/list/info/play`；包目录必须带
    `kaula-game.json`（`kind = "kaula-game"`）专属标识，入口/名称做穿越与合法性校验。
  - 安装复用 pkglib 的**测速选源**（`pkgmgr.RankGitSources`：并发 `git ls-remote`
    测延迟，最快优先；仅克隆失败才按测速顺序降级），不再固定 Gitee→GitHub 失败回退。
  - 游戏运行时契约：`KAULA_ARCADE_STOP`（停止文件）、`KAULA_ARCADE_SAVE`（存档）、
    `KAULA_ARCADE_STATS`（score/best 等键值）、宽高与随机种子；游戏自行决定存档格式。
  - 终端：Linux/macOS termios raw（`VMIN=0/VTIME=1`）+ `TIOCGWINSZ`，Windows
    Console Mode + VT 输出；非 TTY 自动关闭，未启用时编译路径零变化。
  - 配置：`--arcade` / `--arcade-game` / `--arcade-threshold`，`kaula.json`
    `arcade`/`arcade_game`/`arcade_threshold_sec`，环境变量 `KAULA_ARCADE*`。
  - 官方游戏（独立仓库、按需下载）：`kaula-game-snake`（贪吃蛇）、
    `kaula-game-2048`（2048）、`kaula-game-breakout`（打砖块），均为纯 Kaula、
    零警告（默认/`--sor` 双模式）。
  - 文档：`docs/tools/arcade.md`（原理、命令、包格式、游戏作者契约、排障）；
    `docs/tools/kaulac.md`、`docs/tools/package-management.md` 与 README 增补入口。
  - 测试：`internal/arcade` 覆盖清单发现/校验、日志并发零丢行与终端开关、请求解析、
    监督器提示/跳过/启动失败/快速编译不提示、超大日志回放截断；`-race` 通过。
  - 端到端：`scripts/arcade_smoke.py` 在伪终端里真实跑「安装游戏 → 5s 编译 →
    喂按键 → 自动存档 → 日志回放」，CI Linux job 执行；修复了 `--arcade-game`
    自动开始路径未进入 raw 模式导致按键读不到的问题（失败路径同步恢复终端）。
- **reduction 基准新增动态负载（churn / nodes）**：churn 为 2–8KB 变尺寸
  alloc/free（release 3.09 ms vs C 2.10 ms）；nodes 为 200k 逐节点分配/链接/释放
  （release 79.17 ms vs C 2.90 ms。20 万节点同时存活超出 survivor slab 每档
  256 槽，溢出到页式分配/释放；裸 alloc→free 实测 12 ns/op，与 C 持平）。
  nodes 同时暴露并修复了三处所有权回收缺陷：建链释放旧链头、循环内深释放借用节点、
  幸存段对象重复 promote。
- **reduction 归约混合负载基准（单线程，Kaula vs C）**：`test/bench/reduction/`
  四个模式（compute / memory / mixed / alloc）同事务、同 N、同轮次，C 侧
  `gcc -O2`，Kaula 保留默认检查；输出中位/CV、跨语言 checksum 与两趟 A/A 偏差，
  checksum 不一致直接失败。支持 `--release` 口径（C 同步 -O3）与
  `-DBENCH_STEPS` 编译期对齐。实测：release 四模式 0.986–1.060（与 C 持平）；
  debug 下 alloc 0.03×，拆分确认 97.7% 耗时来自每次 `buf[k]` 的 UAF 存活探针
  （扫 50 个 slab 桶），分配器本身仅 0.3 ms/轮，登记为后续优化项。
- **reduction 归约混合负载压测**：新增 `test/concurrency/test_reduction_load.kl`，
  8 任务并发窗口内混跑纯计算局部归约、`time_sleep` 挂起后归约、逐元素原子合并
  （高竞争归约路径）与空分片边界；判据为 await 返回值逐位等于分片串行参考和、
  全局累加值等于全部参考和、完成计数精确、同参数复跑总量收敛。默认 34424 个任务
  （含 3000 批长稳），由 `test/concurrency/run_tests.py` 自动收录。

### Known issues
- **Gitee 仓库附件配额已满（1 GB），release 构建产物无法同步到 Gitee**：
  attach_files 返回 `{"message":"验证失败：文件大小已超出仓库附件配额：1 GB"}`
  （HTTP 400）。代码镜像与 Gitee release 对象本身正常（v1.1.499 已建成，
  含源码归档）；仅 4 个构建产物（rpm/deb/dmg/exe）被配额拦截。
  同步工作流已可见化该响应并带指数退避重试（本仓库同轮修复）。
  解除前提：仓库所有者在 Gitee 侧清理附件（发行版附件/议题附件）或升级
  配额——需要 Gitee 私有令牌才能盘点/清理，公开 API 查不到占用明细。

### Fixed
- **分配失败在 v4 scope/bump 家族上不报错（段错误而非可诊断的 OOM）**：
  上游 kmm5 的 C2 只给 `kmm5_alloc / alloc_zero / alloc_in / region_new` 生成了
  `if ((p) == NULL) kaula_oom_die(size)` 判空兜底，而 **v4 的 scope/bump 家族**
  （`kmm_v4_alloc / malloc / calloc / bump / alloc_aligned`）没有——池耗尽时
  `kmm_v4_alloc_auto` 返回 NULL，生成码直接解引用 → 段错误，**没有任何 Kaula 级
  报错信息**（正是 security-review §2.5 记的"池耗尽返回 NULL 而生成码不检查"）。
  本轮补齐这一族的判空兜底（calloc 的诊断字节数按 count×size），并把 freestanding
  的 `kaula_oom_die` 桩从"死循环"改成走 runtime 致命错误通道（裸机
  `kaula_fatal` + trap / 托管打印 + abort）——OOM 不再表现为静默卡死。
  验证：生成码实测产出判空；`kmm5_oom_die` 实测打印
  `KMM5 FATAL: out of memory (size=1048576)` 并 abort（exit 134）；
  Go 侧新增 `TestV4ScopeAlloc_NullGuard` 三例，`go test ./...` 全绿。
修复（QQ 分享会话报告，均已精确复现）**：
  1. **KBUG_MACRO_BODY_AT_LOST（致命）**：`$body` 块内第二个 `@宏` 丢失
     `@` 前缀，被降级为普通函数调用（报 undefined_function + undefined_variable）
     ——解析器防死循环兜底用「token 类型+值相同」判停滞，而 `@A(...)` 解析
     完成后下一 token 恰好又是 `@`（下一个宏调用的），被误判为"没前进"吃掉。
     判据改为 token 位置（行+列），全文件 8 处同类兜底一并修复；
  2. **KBUG_PREFIX_FN_CONFLICTING_TYPES**：`#[prefix] fn`（tree 约束）嵌套进
     `$body` 时，前置声明参数类型回退 `void*`、定义侧回退 `int64_t`，两份
     签名不一致 → clang 报 conflicting types for 'Tag'。声明侧回退对齐
     定义侧（int64_t），TU 头文件原型同口径；
  3. **KBUG_VARARG_STRING_CAST**：变参 `$( $item ),*` 的绑定临时
     （__kaula_b{seq}_va{i}，__auto_type 形态）未登记 prefixLetKinds 类型
     提示，inferType 落默认数字口径 → 字符串实参被格式化层强转
     `(int64_t)(String 结构体)`，clang 报 operand of type 'String'。
     现与 §5.5 let 绑定同口径登记提示。
  回归：`macro_three_bug_regression_test.go`（解析/端到端/C 层三视角）+
  语料 `test/macro_body_multi_prefix.kl` / `test/macro_prefix_fn_nested.kl` /
  `test/macro_vararg_string.kl`（default/sor 双口径全过）。

### Fixed
- **KBUG_TREE_TYPE_DISPATCH（宏 tree 类型名约束失效）+ KBUG_TREE_BOOL_INTEGER
  （QQ 分享会话报告，均已精确复现）**：
  `tree(i64)`/`tree(Point)`/`tree(Color)` 这类**类型名约束**此前对变量
  标识符实参一律放行（macroValueHasType："展开期不做类型推断"）——
  多重载全命中第一条规则：`@draw(v=c)`/`@draw(v=n)` 全部错走
  `tree(Point)` 分支；`tree(bool)` 还因 isIntegerTypeName("bool")==true
  对任何整数字面量放行（`@k(v=77)` 命中 bool 分支）。
  修复：codegen 在 sema 之后，标识符的静态类型已登记在符号表——
  展开期从符号表解析实参静态类型并精确匹配（别名归一 int64≡i64/
  float64≡f64、指针/可空剥离、as<T> 转型取目标类型、struct literal
  取自带类型名、类构造调用取类类型；编译期临时 __kaula_*/__auto_type
  与不可归一形态保持放行——宁可不报不误报）。
  修复后：变量与字面量均按静态类型分派，规则顺序打乱仍正确；
  tree(Point) 收到 i64 变量展开期明确报"类型不匹配"（此前静默
  放行走错分支）。
  回归：`tree_type_dispatch_test.go`（乱序分派/自定义 struct/bool vs
  int 字面量/负向报错 4 用例）+ 语料
  `test/macro_tree_type_dispatch.kl`、`test/macro_tree_order_dispatch.kl`
  （default/sor 双口径全过）。

### Fixed
- **KBUG_SOR_DOWHILE_BREAK（严重正确性缺陷）**：scope 模式 KMM 区间用
  `kmm_v4_scope_push(); do { ... } while (0); kmm_v4_scope_pop()` 包裹，
  区间内的用户 break/continue 命中 do-while(0) 而非外层循环——跳过
  scope_pop（作用域栈泄漏，实测 RSS 增长至 3GB）且跳过区间内剩余语句
  （循环自增被跳过 → 外层循环永不推进 → 死循环，--sor 模式必现）。
  修复：循环/switch 生成期登记跳转上下文，目标与语句之间存在 do-while
  区间时改写为「逐层补 pop + goto 目标标签」（continue 标签放在循环收口
  守卫/步进复位之前）；mark 模式（裸块）与 offset 模式语义天然正确，
  不改写。回归：`sor_dowhile_jump_test.go` +
  e2e `test/kmm5_sor_break_scope.kl`（修复前 --sor 必挂死）。

- **发布链路（release → Gitee 镜像）多处静默失败 / 竞态**：
  1. `sync-gitee` 的 Gitee release 创建缺 `target_commitish`（Gitee API 必填项）
     → 返回 `{"messages":["target_commitish is missing"]}` → release id 为空 →
     后续资产上传全部 404，但脚本照样打印 "uploaded: ..."，**CI 显示成功而
     Gitee 上一个产物都没有**（v1.1.430 就是这样丢的）。现补齐该字段，并对
     创建/上传失败**显式判红**。
  2. 镜像同步会把 Gitee 的"快照型 tag"（sync-gitee 造的 orphan 提交）回写
     GitHub，tag 因此不再指向真实发布提交 → 提交数减法算出的版本变成 v1.1.0
     → 产物文件名与 `kaulac --version` 全错，release 的版本校验也必红。
     现：(a) 双向同步跳过快照型 tag；(b) **发布版本以 tag 名为准**
     （`KAULA_RELEASE_VERSION`，仓库约定 v<minor>.<patch>，不受回写影响），
     且必须设在 job 级（`toolkit_build.py --release` 内部会再跑一次
     `version.py --update`）；(c) 版本校验在 tag 指向快照提交时跳过减法校验。
  3. `release.yml` 的 step 级 `outputs` 自引用 `steps.version.outputs.version`
     → GitHub 判定工作流非法 → 工作流名退化成文件路径、触发条件退化成
     "任何 push"、所有 run 无 job 立即失败。改为只在 job 级声明 outputs。
  4. Gitee 资产同步改为**幂等**：同一 tag 被触发多次（push 事件 + dispatch +
     重跑）时，创建返回"该标签已经存在发行版"、同名资产重复上传 → 此前直接
     判失败。现按 tag 从发行版列表取既有 id 继续，上传返回"已存在"视为成功。
  5. `sync-gitee` 同时推快照分支：tag 指向的 orphan 提交若只经 tag 可达，
     Gitee 的 release 页面无法渲染（302 回源码归档）。
- **重复释放（double free）不再把同一槽位发给两个对象**
  （security-review §2.5 / P3 独立项）：
  slab 的 free 是**延迟归还**（进 TLS 垃圾箱，flush 时才批量归还占用位）。
  旧实现不查槽位状态：同一指针 free 两次会把同一个槽位压进垃圾箱两次，
  flush 时占用位被清零两次——若期间该槽位已被重新发放，第二次清零会把
  **在用对象**的槽位标成空闲，同一槽位随后被发给两个对象（静默内存损坏）。
  现每级带一张"逐槽已释放标记"（1 字节/槽，语义=自该槽位上次被分配以来
  已被 free 过）：free 时标记已置位即判定重复释放并**拒绝**（不压垃圾箱、
  不清占用位 → 槽位不会被归还两次）；分配时清标记；flush 只清占用位。
  标记用 relaxed 原子读写（x86 上是普通 load/store，**无 lock 前缀、无 CAS**），
  逐槽 1 字节也不存在位图那种"同 word 互相覆盖"的丢失更新。
  重复释放在**调试期 abort**（`KMM FATAL: double free of ...`），发布期计数
  并拒绝。代价：nodes 负载 +3.6%、紧凑 alloc/free 循环 +2.9%（其余负载
  在噪声带内）。`kmm_v4_free`（显式 no-op，靠作用域回收）同样在调试期用
  小哈希表登记"已逻辑释放"的指针，重复 free 立即报出来（地址被重新分配时
  精确失效旧记录，不会把地址复用误判成重复释放）；发布期零成本。
  回归：`test/concurrency/test_kmm_slab_growth.c` 新增 3 项断言（重复释放被
  拒绝 / 槽位不被重复归还 / 陈旧 free 被拒），debug 与 release 两种构建
  均通过；ASan/UBSan 与 TSan 复核 0 警告。
  已知边界（无 per-object header 就无法消除）：槽位被回收并重新发放后，
  **陈旧指针**的再次 free 与"对新持有者的合法 free"无法区分——彻底解决
  需要对象头里的 generation 号。

- **survivor slab 桶满时回退更大 size class 造成的内部碎片与初始化风暴**
  （reduction bench `nodes` 模式 27× 差距的根因）：
  size class 是**精确**尺寸档（16B 档就是 16B），每档初始固定 256 槽。
  同档存活对象超过 256 个时，旧实现把对象回退到**更大**的档位
  （16B → 32B → … → 1MB 档），于是：
  - 内部碎片：5000 个 16B 对象占用 **15.6MB**（真实数据仅 80KB）；
    20 万节点占用 188MB（真实数据 3.2MB）；
  - 初始化风暴：1MB 档一次性 `memset` 掉 256MB；
  - 释放路径被迫走页式 magic/活跃链表锁/Treiber 池。
  现改为**同档按几何级数增长**（level 0 = 256 槽，level L = 4^L 倍补充区，
  单级上限 1M 槽 / 64MB，级数上限 12），对象始终留在精确 size class：
  - 200k 节点 alloc+free：**49.9~54.2 ms → 5.8 ms（约 9×）**，
    占用 **188MB → 3.2MB**；
  - 1M 次 16B alloc+free：84.8+151.3 ms → 15.7+13.0 ms（8.2×）；
  - 稳态路径零回归（7 轮取最小值）：64KB 大块分配 1.00×、单尺寸 alloc/free
    1.00×、变尺寸 churn 0.96×、16B 批量 1.08×、混合尺寸释放 1.67×
    （C 级 A/B 实测，见 `test/concurrency/test_kmm_slab_growth.c`）。
  同时修掉六处同源缺陷（其中三处是**多线程数据竞争**，TSan 可复现）：
  1. **满级判定不再依赖计数器**：旧实现的"已分配槽位"计数在多线程下必然
     漂移（丢失的更新会把"还有空位"的级误判成已满 → 触发**无谓的级增长**，
     内存只涨不落）。现在满级判定与用量统计一律从位图推导（逐 word 扫描 /
     popcount），位图是 CAS 同步的唯一真相源；
  2. **桶懒分配的双检锁不是原子的**：`kmm_v4_survivor_bucket_ensure` 用
     "load 后 store"双检，两个线程会各自 malloc 一块槽位内存并**互相覆盖**
     对方的指针——位图与槽位内存对不上（同一个槽位号落在两块内存上），
     已释放的槽位永远清不掉（实测残留 2~259 个槽）、活对象可能被复用。
     改为状态位 + CAS 抢占准备权（0=未初始化 / 1=初始化中 / 2=就绪）；
  3. **初始化标志的内存序不足**：`g_pool_init_flag` / `g_survivor_init_flag`
     用 relaxed 存储，等待方看到"=2"却**看不到**初始化写的元数据
     （happens-before 缺失）→ 并发首分配可能读到半初始化的桶，落错
     size class。改为 release 发布 + acquire 等待；
  4. **survivor 段的"已初始化"标志缺发布语义**：读侧可能看到
     `initialized==true` 却读到尚未写完的桶元数据。现用 acquire/release 配对；
  5. **freestanding（静态池）构建此前编译不过**：UAF 存活探针引用了动态池
     专有的 TLS 垃圾箱符号，`-DKMM_V4_STATIC_POOL` 下 `g_kmm_garbage_count`
     未声明 → 编译期报错。探针的垃圾箱查询已按池类型分档，静态池构建恢复；
  6. **flush 的按桶聚合在多级桶下会误清位图**：旧聚合只按 (桶, word) 建掩码，
     桶长出补充区后不同级的同号槽位会互相误清（把在用槽位清成空闲＝静默
     内存损坏）。现按 (桶, 级) 聚合，并用直接映射表 O(1) 查表
     （变尺寸 churn 的 flush 2.69 µs → 0.90 µs/次）。
  新增回归用例 `test/concurrency/test_kmm_slab_growth.c`（38 项断言：精确档
  语义 / 桶增长 / 无内部碎片 / 边界尺寸 / 释放语义 / 记账一致性 / 混合尺寸
  churn / 4 线程并发压力 / 页式阈值），已挂进 CI 的并发内核测试任务。
  并发正确性用 ThreadSanitizer 复核：8 线程 × 20 万次混合尺寸分配/释放，
  **0 警告 / 0 残留槽位**（修复前同一负载报 16 处竞争 + 槽位残留）。

- **借用指针被误回收（形参 `as<T>()` 别名）**：`i64* arr = as<i64*>(data)`
  只是形参的强转别名，编译器却在函数返回时发射 `kmm_v4_survivor_free(arr)`；
  ≤1MB 的 slab 对象延迟回收掩盖了缺陷，>1MB 页式对象立即释放，调用方第二次
  读取拿到被复用内存（reduction bench 的 checksum 漂移）。新增借用指针登记，
  作用域出口 / return / 提前释放三条路径全部跳过；回归
  `pointer_borrow_free_test.go` 与 `test/pointer_borrow_alias.kl`。
- **运行时诊断插桩默认静默**：`DBG zero result`、await 失败现场与 await_into
  三路径计数此前无条件写 stdout，会污染压测与生产输出；现改为仅
  `KAULA_CONC_DEBUG=1` 时输出，诊断能力保留。`docs/core-runtime.md` §1.12 同步说明。

### Documentation
- **KMM V4 改进路线图对齐 KMM V5 实验分支**：路线图写于 `4dfa278`，其后上游并入
  V5 分支（`9a381b9..2f3505e`，`src/kmm5.{h,c}`）——运行时与 API 侧多数条目已由
  V5 覆盖并落地（span 登记表 O(log R) 探针 / debug 毒化 / `size_of` / OOM handler /
  region 批量回收 / 空 span 回收 / typed handle），路线图已逐条标注覆盖状态与实测；
  **代码生成侧三条（分配判空、释放置 NULL、promote-free 对称）V5 未涉及，仍待做**。
  CLBG binary-trees 指针树接入 V5 region 后：N=21 从 5.97 s / 4.06 GB 降到
  3.16 s / 133 MB（内存 30×，见 `test/bench/clbg/REPORT_KMM5_VS_V4.md`）。
- **KMM V4 改进路线图**（`docs/perf/KMM-v4-roadmap.md`）：把运行时、代码生成、
  API 三条线尚未解决的问题收敛成一份带证据的待办清单（22 条，按影响×成本
  排序，分 3 个 sprint 落地）。重点：分配失败无判空→池耗尽即 SIGSEGV；
  slab 补充区永不回收→峰值即常驻；UAF 探针扫 50 个桶→debug 构建慢 33×
  （实测探针 3.3~43.8 ns/次）；`realloc` 对池内指针静默丢数据；释放后不置
  NULL→编译器无法发现二次释放；promote/free 类型集合不对称→struct 悬垂；
  缺子树/arena 回收→指针树 workload OOM；`std.memory` 缺 size 查询 / OOM 策略 /
  细粒度统计。文档同时修掉 `stdlib.json` 里 `kaula_scope_free` 的参数类型笔误
  （`void()` → `void*`，与 C 侧实现对齐）。
- **新增贡献指南与 AI Skill 体系**：根目录新增 `CONTRIBUTING.md`（统一面向人类与
  AI 贡献者的贡献规范，置顶 AI Skill 索引）；`skills/` 新增 4 个 AI 定制 skill——
  `kaula-ai-contribution.md`（AI 贡献总纲，强制入口）、`kaula-output-contract.md`
  （`.kl` 代码输出契约与自检清单）、`kaula-learning-path.md`（语言/运行时/编译器
  分阶段学习路径）、`kaula-toolchain.md`（工具链命令速查）。README 新增
  「参与贡献」一节，docs/README.md 快速导航新增 AI/贡献入口。

### Performance
- **KMM 插入策略 Phase 4：方法闭包 / match SSO / 分配点覆盖补全**：沿用 Phase 3
  「只证明不需要、不猜测不需要」的路线，再收紧三处冗余发射，并补两处判定漏洞。
  1. **类方法纳入分配闭包**：class 方法以方法名入跨函数不动点表，构造器以类名
     入表且恒判分配（`KMM_V4_ALLOC_ZERO`）。`c.twice()` 这类纯方法调用不再让
     裸块白套 `KMM_V4_SCOPE`；同名顶层函数与方法分表，接口动态派发、泛型类、
     同名方法任一分配、未知/extern 一律保守回退。
  2. **修复 Phase 3 两处分配点漏判**：①`std.string.create(...)` 在 AST 中是嵌套
     成员访问，且 stdlib 注册名是 `string_create`——补 `memberAccessPath` 展平 +
     `ResolveChainedFunction` 链式解析；②跨函数扫描中「直接分配点」优先于调用边，
     避免成员形式的堆返回调用被误记成未知调用边。两处均为既有安全漏洞。
  3. **match 值 String 的 SSO-only 判定**：`string s = match p { A => "a", B => "b" }`
     全字面量分支时按 SSO move 处理，省掉函数级 wrapper、`string_clone_global`
     与 survivor free；任一分支含堆返回调用则拉黑回退。
  4. **分配点检测覆盖补全**：`exprMayAllocate` 补齐 IndexExpression、
     MemberExpression、ArrayLiteral、Await、Spawn、PrefixCall、Lambda、Comptime
     与 match 的 Target；`stmtMayAllocate` 补齐 Call/Yield/Extract 语句。闭包、
     spawn、前缀宏等静态不可判定者保守视为分配，消除潜在漏判泄漏。
  实证：纯方法调用的裸块作用域 1 → 0；match 字面量返回的 wrapper/clone 归零。
  回归：`internal/codegen/kmm_precision_phase4_test.go` 新增 10 例（含接口派发、
  同名方法、分配方法、match 堆分支、未知节点等安全下界）；`go test ./...` 全过；
  语料库 148/148 双模式通过；perf 6/6 通过。
- **KMM 插入策略 Phase 3：分配点驱动的精准插入**：37debaa 收紧了定长数组，
  本条把同一思想推广到其余误判与冗余发射（新文件 `kmm_precision.go`）。
  五项改进：
  1. **POD struct 判定表**：传递纯值闭包（字段递归无指针/string/切片/泛型/
     带载荷枚举）的 struct 不再被"未知类型保守 true"误判——`Stats`/`Point`
     这类纯值局部变量不再把整个函数套进 KMM 作用域。
  2. **分配点检测升级**：从"kmm_v4 命名调用"扩展到"stdlib 堆返回调用"
     （std.string.create 等按 std.json return 类型判定，修复形参重赋值
     `s = string_create(...)` 漏判泄漏的既有隐患）；KL 函数跨函数分配
     闭包用不动点传播求解（被调方分配在自己作用域回收、逃逸走 promote，
     调用方无需为不分配的被调方包壳）；未知/extern 调用保守 true。
  3. **裸块按需包壳**：此前所有裸块（含 match 分支体）无条件发射
     `KMM_V4_SCOPE_START/END`；块内无分配点且无 survivor 变量时发射普通块。
  4. **循环 mark_save/restore 门控精细化**：循环体仅含 SSO-only String /
     POD 变量时不再逐轮付 mark_save/restore（随 1/3 的判定收紧自然生效）。
  5. **SSO-only String move**：全程仅被字符串字面量赋值的局部 String
     （含 SSO 变量间赋值的污点不动点传播）返回时按值拷贝即 move，省掉
     `string_clone_global` 深拷贝；survivor free 对其同步省略。
  安全下界（全部保留）：含指针/string 字段的 struct、堆分配调用、非字面量
  String 赋值、未知/extern 调用维持原保守路径；只做"证明不需要"。
  实测（10M 次 match 返回 String + 100M 次 POD 累加，O2）：290ms → 135ms
  （~2.1x）；TaskMan 生成 C 中 KMM 标记 14+ → 6、checkpoint 8 → 3、
  clone 1 → 0，运行输出不变。
  回归：`internal/codegen/kmm_precision_test.go`（POD/嵌套 POD/POD 数组字段/
  string 指针字段下界/无载荷枚举/stdlib 堆返回下界/非字面量拉黑/SSO move/
  match 分支裸块/块内堆分配下界/循环门控，含正反两向）。
  连带登记：①单参 `println(` 纳入隐式链接依赖清单（纯 SSO 程序不再引用
  `string_survivor_free`，println 成为 std.io 的唯一线索——顺带修复单参
  println 未导入时不链接的既有缺口）；②纯 SSO 字面量程序零 std 符号依赖，
  usedModules 可为空；③`kmm_mark_test` 夹具从 `string s = "abc"` 换成
  `i64* p`（SSO-only 字面量不再触发 wrapper，指针保持测试原意）。
  已知边界：无跨函数内联前的调用链闭包按源码名匹配（方法/构造器不参与）；
  KL 函数表中查不到的名字（extern、外部符号）保守视为分配。
- **KMM 插入策略：定长值数组不再触发作用域/幸存回收**：`needsKMMForType` 此前把
  所有 `[` 开头的类型一律判为需要 KMM（注释自承"大数组可能需要 KMM，保守处理"）。
  但定长数组 `[N]T` 在 C 侧是**栈对象**（生成 `int64_t buf[N]` 并带栈预算静态断言），
  本体从不消耗 KMM 池。纯值元素的定长数组（`[16]i64`、`[2][3]f64`、`[N]i64` const 尺寸）
  因此被白白套上 `kmm_v4_survivor_checkpoint` + `KMM_V4_SCOPE` + `survivor_rewind`，
  每次函数调用白付 TLS/作用域元数据开销，循环内还每轮付一次 survivor checkpoint。
  修复：`fixedArrayElementType` 剥离全部定长维度后按元素类型递归判定——纯值元素
  不插入 KMM，含指针/字符串/未知元素（`[N]i64*` / `[N]string` / `[N]Point`）及切片
  `[]T` 维持原保守路径，内存安全性不变。
  回归：`internal/codegen/kmm_fixed_array_scope_test.go`（值数组零 KMM 标记、
  指针/字符串/切片/混合仍保留作用域、循环内值数组无 survivor checkpoint、判定表）；
  148/148 语言语料双模式通过，`test/perf/run_perf.py` 6/6 通过。
  已知边界（未改，保守保留）：纯值**结构体**局部变量仍走 KMM 作用域——字段类型
  解析需跨 TU/泛型/循环引用，风险高于收益；元素为结构体的定长数组同此。

### Added / Fixed（标准库登记与实现缺口清理）
- **有界指针扩展三连：运行期容量影子 / 别名传播 / 成员容器（接续 397e903）**：
  1. 运行期大小分配（`kmm_v4_alloc(n*8)`）声明处发射
     `size_t __kaula_extent_p = ((size_t)(size)/sizeof(elem))` 影子变量，
     护栏查影子——此前运行期大小分配完全无检查；
  2. 别名容量传播：赋值别名/声明即别名/成员读出把源容量**值**复制到目标
     （与指针值拷贝语义一致，源重新分配不影响别名；实测两跳别名越界
     `idx=4 extent=4` FATAL）；
  3. 成员容器指针：class 标量指针字段实例声明处发射成员影子，成员赋值
     登记、`b.data[i]` 访问发射护栏（实测 `idx=7 extent=4` FATAL）。
  配套：影子声明状态按函数复位（funcgen/构造器/方法钩子）、容量登记
  全局根保留局部清理、parseDecimalPrefix 语义修正。
- **UAF 存活探针（item4）**：幸存段指针（kmm_v4_global_alloc/promote/
  别名传播）访问时**总是**发射 kaula_bounds_ptr_idx 探针（不受字面量
  豁免——内存是否释放与索引无关）；分配器新增
  kmm_v4_survivor_debug_is_live（slab 位图 + TLS 垃圾箱**双查**——free
  后位图仍置位、槽位延迟归还，单查会漏检刚释放槽位）；已释放即 FATAL
  `use after free: pointer to freed survivor slot`。识别修正：
  kmm_v4_global_alloc 补入 malloc-like 名单（三处）。TLAB 指针（无
  per-object 元数据）依赖逃逸分析结构性预防，页式对象探针放行。
- **窄类型截断检查（item5，补齐 security-review 在案缺口）**：赋给
  i8/i16/i32/u8/u16/u32 变量或指针元素的 64 位值经 kaula_trunc_chk_*
  验证值域，越界 FATAL `integer truncation: value 300 out of range for u8`；
  单次求值；显式 as<T>() 强转豁免（刻意回绕通道保留，实测 wrap 序列
  正常）；f32 精度损失与 i64/u64 不检查；--release 零发射。
  以上三项 Go 全量测试通过；语料 150/150 双模式零回归。
- **有界指针（Extent-Tracked Raw Pointers）：裸指针安全的根源性解决**：
  裸指针不安全的根源是「分配点的信息在使用点丢失」——kmm_v4_alloc(size)
  的 size 是分配器契约的必要参数，编译器本已知字节数却从未在使用点验证。
  本特性把这条信息穿透到 p[i]：指针保持裸形态（**零胖指针、零 ABI 变化、
  零新语法、零内存布局变化**），编译期将常量字节数 ÷ 标量元素大小换算为
  容量（extent），常量字面量索引直接验证——越界报
  `pointer_index_out_of_bounds` 编译错误（**--release 也生效**，编译期
  保证）；debug（enableOverflowCheck）下不可证明的访问发射
  `kaula_bounds_idx` 运行期护栏（读写同构、负索引捕获、越界 FATAL 打印
  idx/extent；可证明安全的访问连 debug 都零检查）；--release 不发射任何
  护栏，产物与改造前逐字节一致。
  消除误报的保守口径：仅标量基类型指针参与（class 句柄是 SOR 托管引用，
  不参与）；仅 malloc-like 常量分配登记；extern 来源/别名赋值/
  as<T*>(变量) 具化不登记；函数内存在 malloc-like 重新赋值的变量整体跳过
  编译期检查（运行期护栏按赋值顺序动态跟踪最新容量）。
  实现：`internal/sema/pointer_extent.go`、
  `internal/codegen/pointer_extents.go`、`src/kaula_runtime.h`
  （kaula_bounds_idx/kaula_bounds_fail，裸机走弱钩子）。
  回归：sema/codegen 7 项单测、`test/pointer_bounds_safety.kl`（双模式）、
  `test/errors/p10_pointer_oob.kl`（负向 expect-fail）；全量语料
  150/150 通过——现有语料零破坏，证明无误报。设计说明：
  `docs/pointer-bounds.md`。
- **std.logging 从空桩到可用实现**：`std/logging/logging.c` 此前是 0 字节
  空文件，stdlib.json 只登记 `LogLevel`/`LogEntry`/`Logger` 类型，import
  成功但无可调用函数。补齐头文件重写（**定长签名**，无 varargs——Kaula
  前端无法调用 C 变参）与完整实现（19 个函数）：级别过滤、console/文件
  双输出、ANSI 配色、来源位置（file:line）、全局 logger（幂等 init/
  shutdown）。分配走 KMM；单写者假设（与 std.task 队列同级约束）。
  签名登记进 stdlib.json；语料 `test/logging_basic.kl`（级别互转/过滤/
  文件读回逐行校验/全局生命周期，双模式）。
- **std.serialize 签名登记**：C 实现（`serializer_*`/`deserializer_*`
  45 个函数）早已链接进 libkaula_std.a，但 stdlib.json 只登记 header、
  无签名，语言层无法调用。补齐全部签名与类型登记（Serializer/
  Deserializer/SerializeType）；语料 `test/serialize_roundtrip.kl`
  （标量/字符串/二进制/数组/map/tag/文件 IO/peek 边界 23 项，双模式）。
- **删除 std.gui / std.i18n**：两模块实现残缺（gui 116 行、i18n 951 行）
  且长期未登记进 stdlib.json、全仓库零引用（编译器/脚本/语料/头文件均无
  依赖），经评估直接移除源码；`scripts/stdlib_stats.py` 未登记目录
  gui/i18n 清零。若未来需要，按「先实现 → 再登记 → 语料守护」流程重建。
- **标准库函数级核对**：62 个已登记 `std.*` 模块逐函数比对
  `stdlib.json 声明 → std/ 源码 → src/ 运行时库符号`，声明与实现
  一一对应，不存在「登记了但未实现」的链接期缺口；
  `docs/known-limitations.md` §2 已按当下状态复核改写。
  语料 148/148 双模式通过；Go 全量测试通过；valgrind 零错误零泄漏。
- **循环内纯字面量长字符串零分配优化——静态常量别名（Bug1，循环外提）**：
  高频刷新程序（60 FPS 渲染循环）每轮 `String row =
  std.string.create("……")` 都是一次 KMM 分配 + 全量 memcpy + 出口释放。
  循环体内声明的 String 局部变量、初始值为纯字面量（字面量/拼接链编译期
  折叠，含 std.string.create/borrow 包装形态）且折叠长 >SSO 容量（15 字节）
  时，生成 `static const char __kaula_static_str_N[]` + `string_wrap` 别名：
  零堆分配、零拷贝、逐轮零工作。安全性：复用借用视图防护（回收跳过/逃逸
  free 为 no-op/返回自动克隆/字段写 clone-on-write）；变异扫描（整个函数体
  反射遍历：重赋值、set_char_at 两种调用形态、取地址）任一命中即保守回退
  string_create——静态常量不可被改写。压测：30 万轮别名 ~2ms vs 旧路径
  ~8ms，数据收敛一致。已知边界：--sor 模式与 auto 声明保守跳过。
  回归：`internal/codegen/ownership_clone_test.go` 三项单测 +
  `test/loop_string_literal.kl`（双模式）。实现：
  `compiler/internal/codegen/loop_string_lit.go`；文档：
  `docs/string-ownership.md` §8。
- **string_create 的 Move/Copy 语义显式化 + 新增 std.string.borrow 借用视图（Bug2）**：
  `String text = std.string.create(data)` 中 `string_create` 是**复制**语义
  （载荷拷入 SSO 或新 KMM 缓冲区），随后对源缓冲区 `data` 的回收（KMM 来源
  `kmm_v4_survivor_free(data)`；extern 来源按约定跳过）不会产生悬垂指针——
  行为正确，本轮以定向单测与语料锁定。新增 `std.string.borrow(src)`
  （C 符号 `string_borrow`，实现为 `string_wrap` 的语言级暴露）：
  **借用**语义零拷贝视图，长串直接别名源缓冲区；编译器对借用视图变量跳过
  结构性回收（源缓冲区在 survivor 段时提前释放别名指针 = double free），
  借用视图跨函数返回自动 `string_copy` 克隆，赋给聚合字段走 clone-on-write。
  回归：`test/string_ownership_semantics.kl`（std.fs 端到端，双模式）与
  `internal/codegen/ownership_clone_test.go` 三项单测；文档：
  `docs/string-ownership.md` §7、`docs/tutorials/stdlib-usage.md`。
- **聚合结构 String 字段双重释放（double free，静默内存损坏）**：class/struct 的
  String 字段此前与外部 String 变量**浅拷贝共享载荷**。实例在作用域出口触发
  `__kaula_deepfree_T`（P-B 深释放）释放字段载荷后，main 的结构性
  `string_survivor_free(save)` 又对同一堆指针释放一次——survivor slab 路径
  重复入垃圾箱（docs/security-review-2026-10.md：同一槽位可被二次发放，
  静默内存损坏）。四条跨界路径全部中招：构造器参数写入字段、直接字段赋值
  `g.path = s`、字段读入局部变量 `String v = g.path`、`return g.path` /
  `return 形参`。修复（`compiler/internal/codegen/ownership_clone.go`）：
  确立不变量「每个 String 堆载荷任意时刻恰好一个所有者」，所有权跨界一律
  **clone-on-write / clone-on-read / clone-on-return**（`string_copy`，
  SSO 感知 ≤15 字节零堆分配）；临时表达式右值与值语义 struct 字段保持浅赋值
  （其载荷单次释放，克隆反而泄漏）；clone-on-write 先克隆后释放旧自有载荷，
  循环内反复覆盖逐轮释放、数据收敛不增长。回归：
  `test/string_field_ownership.kl`（四路径 + SSO + 循环收敛，双模式）与
  `internal/codegen/ownership_clone_test.go` 六项定向单测；语料 138/138、
  Go 全量测试通过，valgrind 零错误零泄漏。设计说明：`docs/string-ownership.md`。
- **现代语法在 class/lambda 组合下的五处代码生成缺陷**（由三款官方游戏的现代语法重写暴露）：
  1. **lambda 体内错误回收外层变量**：lambda 的 return 清理沿作用域链越过了 lambda
     边界，把外层 `class` 变量生成 `__kaula_deepfree_T(outer)`，在 lambda 作用域内
     引用未声明标识符 → C 编译失败。修复：lambda 生成时把 `survivorStopScope`
     设为自身作用域并在退出时恢复。
  2. **`closure<...>` 类型空格敏感**：`closure<i64,i64,i64>` 与
     `closure<i64, i64, i64>` 被判为不同类型（sema 误报 arg_type_mismatch，
     codegen 还会生成两个不同 typedef）。修复：sema 类型比较与 codegen 类型名
     统一按「去参数两端空格」规范化。
  3. **class 方法内 `match self.dir` 生成裸 case**：目标类型推断只认标识符，
     枚举字段落到 `case Up:`（未限定 `Dir_Kind_Up`）。修复：`inferEnumName`
     支持 `self.<字段>`、class/struct 字段链与方法返回值。
  4. **字符串方法链退化成 `Object_*`**：`s.trim().to_upper()` 只特判了
     `length`/`substring`，其余 `std.string.<fn>` 未映射，且方法返回类型不参与
     链式推断。修复：字符串方法统一映射到 `string_<name>(s, ...)`，并按
     `std.string` 签名跟踪返回类型；`s.trim().length()` 等链式可用。
  5. **方法 return 回收 `self`**：return 清理把方法接收者当局部变量发射
     `survivor_free(self)`/`deepfree_T(self)`。修复：回收时跳过 `self`。
  另修复 `match` 分支裸表达式被误报 `unused_value`（`auto x = match(v){...}`）。
  回归：新增 `test/modern_syntax.kl`（class/interface/enum/lambda/链式/range step）
  与 `internal/codegen/modern_syntax_test.go` 六项定向单测；语料 138/138 双模式通过。
- **org-sync 把「GitHub 新建仓库」误判为 Gitee 已删除并删库**：单侧存在时旧逻辑按
  `PRIMARY=gitee` 直接备份并删除 GitHub 侧，导致「先提交 GitHub、再走流水线同步」
  的新仓库在首次同步时被删（本次三个官方游戏仓库即因此被删后重建）。修复：默认
  **单侧一律在缺失侧补建镜像**，删除必须显式 `--allow-delete`；官方 `kaula-game-*`
  加入 `PROTECT`。已用 dry-run 验证新仓库走 `ADD->GEE`，不再出现 DELETE。
- **小写开头类型名的结构体字面量解析失败**：`struct m000_rec { ... }` 声明合法，但
  `m000_rec r = m000_rec { ... }` 被解析成裸 Identifier + 语句块，报出一串
  `unexpected token: COLON` 级联——parser 的结构体字面量分派硬性要求类型名首字母
  大写。修复：小写名只认无歧义形态（`{ }` / `{ .x = ... }` / `{ x: ... }`，与语句层
  语法无歧义），命中即走字面量分支；大写名保持原判定（含 speculative `field=`
  形态与 blockDepth 防线，守护用例 TestCapitalizedTailOperandIsNotStructLiteral）。
  回归：`internal/parser/lowercase_struct_literal_test.go`。
- **本地 import 文件的解析错误被吞**：collectLocal* 系列助手在语义分析之前解析被
  导入的 .kl 文件，解析失败被静默 `continue`——导入文件的语法错误整体丢弃，主文件
  只报得出 undefined_function，真正的病根一行都看不见。修复：错误暂存
  （noteLocalImportParseErrors）并在 fail-fast gate 之前注入共享收集器
  （flushLocalImportParseErrors），语法错误与语义错误一起呈现。顺带给
  collectLocalImportSymbols 补上其余助手都有的 seen 防护（循环 import 此前会
  无限递归）。
- **struct 字段条件表达式类型为空**：`if (r.active)`（bool 字段）报
  condition_type 且类型显示为空——memberObjectClassName / classFieldType 在
  sema 侧只查 class 不查 struct，struct 字段类型完全解析不出来（return 路径
  只是恰好对空类型宽容）。修复：两者补 structDecls 查询，嵌套 struct 链
  （o.inner.flag）同步打通；非 bool 条件仍受检。回归：
  `internal/sema/struct_field_condition_test.go`。
- **局部二维数组生成的 C 是垃圾**：parser 只消费一组 `[N]`，`i64 g[2][3]` 的
  第二组泄漏成独立 ArrayLiteral 语句，生成 `((int64_t[]){ 3 });`，clang 报
  subscripted value is not an array。三处修复：parser 后缀与前缀形式均循环
  消费多组 `[N]`（类型串按源码顺序，避免逐组前挂的维度翻转）；typegen 的
  `[N]T` 分支一次性收集全部前缀维度（此前单组递归翻转为 int64_t[3][2]，
  m[1][2] 静默越界）；splitArrayCType 改用最外层 `[` 拆分（此前多维尺寸
  "2][3" 被当成 count 误入运行期堆分配路径）。回归：
  `internal/codegen/multi_dim_array_test.go`。
- **嵌套函数提升为文件级定义后跨 TU 重名**：两个 .kl 各自的嵌套函数
  `fn clamp64` 提升后都生成 `int64_t clamp64(...)`（外部链接），multi-TU
  链接报 multiple definition。修复：嵌套函数统一限定名
  （kaula_nested_<父路径>_<名>）+ static 存储；调用点/原型/捕获注册按
  currentNestedPrefix 全路径解析（顶层函数切入 "函数名."，嵌套函数切入
  "父路径.名."，全路径包含顶层祖先，不同父函数的同名嵌套不再撞名）。
  同时修复捕获表 key（此前裸名 key 在不同父函数同名嵌套时互相覆盖）。
  回归：nested_func_hoist_test.go 断言更新 + 既有保护用例全绿。
- **multi-TU 增量编译缺失（touch 一个文件 = 全量重编）**：TU 产物从不落
  持久缓存且每次构建无条件清空 objDir——200 个 TU 的项目改一个文件重编
  26.8s。新增 TU 级对象缓存：键 = SHA256(构建身份 | TU 名 | TU .c 内容哈希)，
  构建身份覆盖 cc/cmdPrefix/编译 flags/编译器构建戳/PCH 内容；命中直接链接
  持久 .o（cache/tu-obj/），未命中照常编译并原子写入缓存（tmp+rename）；
  meta 记录 .o 内容哈希，半写/损坏条目校验时拒绝并回退重编；
  --no-cache / KAULAC_NO_TU_CACHE=1 关断。命中时缓存 .o 拷回 objDir 的
  TU 名路径（缓存 .o 以 key 命名，basename 与 TU 名脱钩会破坏入口对象
  解析与 rest 过滤——Windows CI 实测）。实测 200 模块 33.6k 行项目：
  touch 单文件重建 26.8s → 1.8s（15x）。回归：
  `cmd/kaulac/multi_tu_cache_test.go`（替身执行器，断言只重编变更 TU、
  损坏条目拒绝、flags 变化失效、关断开关、入口 TU 命中缓存仍正确链接）。

### Fixed（历史）
- **missing_return / unused_value / unused_parameter 误伤表达式级 `#[prefix] fn`**：
  前端严格化的三个检查都不认识前缀模板体的特殊语义，教程示例
  prefix-system#12（`#[prefix] fn Lower(c: char) -> i64 { ... base + 'a' }`）
  连续挂掉 CI 的 `verify_tutorials.py`（95/97）：
  - **missing_return**：路径分析把模板体当成普通函数体，尾表达式不构成
    "definitely returns" → 误报错误。修复：`isPrefixFunction(stmt)` 的函数
    整体豁免——模板体是宏骨架而非函数体（表达式级宏的尾表达式就是宏的
    返回值；赋值结尾的骨架由 codegen 直译规则处理，生成的同名 C 函数只是
    "前缀也能当普通函数调用"的兼容壳，真实调用一律走宏展开）。普通函数
    缺 return 仍受检（保护用例 `TestNormalFnStillRequiresReturn`）。
  - **unused_value**：宏值表达式（`base + 'a'`）被当成"结果被丢弃"的纯值
    语句报警告。修复：分析 #[prefix] 函数体时登记"宏值语句"
    （`prefixValueStmt`），ExpressionStatement 分支跳过该语句。
  - **unused_parameter**：`$c` 的解析走 `currentPrefixTable` 提前返回，从不
    经过普通标识符的 Referenced 标记 → 只被 `$name` 引用的形参误报未使用。
    修复：前缀变量解析成功时同步标记同名形参（`markParameterReferenced`，
    仅对 parameter/lambda_param 作用域生效，prefix 语句宏语境下 no-op）。
  回归：`compiler/internal/sema/prefix_fn_sema_test.go`（4 用例）。
- **`docs/tutorials/variables-and-types.md` const 数组尺寸示例自包含性**：
  该示例引用了未定义的 `Student` 结构体且函数从未被使用，触发 tutorial
  检查 variables-and-types#6 编译失败（错误：undefined type）。补齐 struct
  定义、`import std.io` 与 `main` 调用链，97/97 恢复全绿。
- **`const` 常量用作数组尺寸编译失败**：parser 把后缀数组声明 `Student roster[capacity]`
  归一化为前缀类型 `"[capacity]Student"`，数组尺寸**原样透传**进生成的 C；而顶层
  `const` 声明被折叠进编译期常量表、不生成任何 C 定义——clang 阶段报
  `use of undeclared identifier 'capacity'`，报错位置与用户写的声明毫无关系。
  修复两点：`Generate()` 入口对顶层 const **按声明顺序预扫描**注册常量表
  （`tryEvalConstExpr` 结果与语句循环内幂等，const 引用链/编译期算术随之可用，
  "先引用后声明"也能命中）；新增 `CodeGenerator.resolveConstArraySizes`，全局与
  局部数组声明在 `convertType` 之前把尺寸标识符解析为字面值（未命中保持原样，
  多维类型逐段处理）。const 尺寸的局部数组因此正确走**定长栈声明**而非被误判为
  运行期数组生成 `kmm_v4_alloc_global`。回归：`TestConstAsGlobalArraySize` /
  `TestConstAsLocalArraySize`、`test/codegen_member_const_regression.kl`。
  已知边界：尺寸位置仅接受标识符（parser 限制，`[capacity * 2]` 语法不支持），
  const 算术请先聚合成常量（`const double_cap = capacity * 2`）再引用。
- **数组元素的字段访问（`roster[i].name`）类型推断失效**：`memberObjectClassName`
  与 `indexElementKaulaType` 均不处理 `IndexExpression` 基座，成员访问类型回落为
  整数，两类症状：`println(roster[i].name, ...)` 生成 `(int64_t)(String 结构体强转)`
  （clang 报 `operand of type 'String' where arithmetic or pointer type is required`）；
  `roster[i].name == name` 落不到 strcmp 分支，生成非法的 `String == String` 结构体
  比较。修复：两处均补 `*ast.IndexExpression` 分支——先解析索引对象的元素类型
  （`[8]Student` → `Student`），多维嵌套索引（`matrix[i][j]`）逐层剥离。
  回归：`TestArrayElementMemberAccessStringOps`、
  `test/codegen_member_const_regression.kl`。
- **无初始化器全局声明触发 nil 表达式警告**：顶层 `Student roster[8]`（无 `= 初值`）
  把 nil 的 `Value` 直接传给 `generateExpression`，触发
  `[codegen] 警告: 未处理的表达式类型 <nil>，将当作 0 处理`。产物行为不变：
  数组由既有 `{0}` 兜底、标量零初始化，仅消除对 nil 表达式的无效调用。
  回归：`TestGlobalWithoutInitializerNoNilExpression`。
- **源码映射 generated_line 系统性偏移（-5 / global·func 条目 -4）**：两个独立
  bug 叠加——(1) 版本 banner 在映射条目换算**之后**才前置到产物头部，所有条目
  整体少 bannerLines 行；(2) 主分支（hasMain）`globalOffset` 公式多算 1 行
  （forwardDecls 后空行计数），经 `funcOffset` / `mainFirstLine` 传播到
  global/func/main 条目（type 条目因类型输出以注释行起头恰好抵消，掩盖了公式
  错误）。且 `funcOffset` 未计入 globalVars 与 functionCode 之间的 classGlobalVars /
  deepPromoteCBBlock / classImplCode 插入段，含 class 的文件会进一步漂移。
  修复：banner 前置先于映射换算（`generated_line += bannerLines`）；globalOffset
  公式修正；funcOffset 按三个插入段的实际行数补算。修复后映射逐条命中写盘
  文件真实行号。回归：`TestSourceMapGeneratedLinePointsAtRealLines`
  （按 kind 断言每个条目的 generated_line 行确实包含对应 C 结构）。

### Changed
- **`redeclaration` 升级为错误（前端严格化收尾）**：同一可见作用域重复声明
  同名变量从前端警告升级为**错误**（frontend-strictness-plan §3.2.6 验收）。
  由于 Kaula 的 if/while/for 体不创建新符号表作用域，sema 新增**块路径跟踪**
  （`blockPath`/`declBlocks`）区分两种情况：上一次声明在当前块或祖先块 →
  错误（两次声明覆盖同一符号表条目，块结束后引用会拿到新类型，属类型混淆
  隐患）；上一次声明在兄弟控制流块（如两个循环各自声明 i）→ 保留警告（合法
  写法，历史代码大量依赖）。块入口统一 `pushBlock/popBlock`：显式 `{ }` 块、
  if/else 分支、while/for-in 体、prefix/tree 体。正向兼容回归
  `test/redecl_sibling_blocks.kl`；负向用例 `test/errors/p7_redecl.kl`。

### Added
- **`missing_return` 前端错误（frontend-strictness-plan §3.2.3 末段升级）**：
  非 void 函数存在不经过 return 的执行路径时，sema 直接报错并 fail-fast——
  旧流程该错误漏到 clang 只给 `-Wreturn-type` 警告，函数末尾落空、返回值
  未定义。路径分析保守识别：顶层 return、if/else 双分支均返回、match 全
  分支返回且有 `_` 兜底、`while true` 无 break、调用 `#[noreturn]` 函数；
  识别不了的形态按"可能不返回"处理（宁可多报，不放过未定义返回值）。
  豁免 `#[noreturn]` / `#[test]`。负向用例 `test/errors/p9_missing_return.kl`。
- **`docs/frontend-strictness-plan.md` 状态 Draft → Accepted**（2026-11-22
  验收记录）；`docs/error-handling.md` 增补"前端严格化错误码"一节
  （9 个错误码 + 警告码表 + redeclaration/missing_return 判定说明）。
- **全标准库 adopt 胶水层**：为 39 个 std 模块补齐模块级 `.kl` 胶水层（`std/<mod>/<mod>.kl`），
  用 `type X = adopt X*` 包装各模块特有的不透明句柄（JsonValue/Regex/DBConnection/Socket/
  TLSContext/SSHSession/HttpServer 等 70+ 类型），运行时零成本（C 侧即底层指针），编译期
  强类型隔离。`std/ctypes.kl` 同步扩充公共 C 标量别名（CUint/CLong/CFloat/CDouble/BoolT 等）
  与全库句柄类型索引，`import std.ctypes` 即可用全部类型安全句柄。
- **parser 修复**：`parseTypeStringImpl` 在连续标识符 token 间补空格，修复 `adopt unsigned int`、
  `adopt long long` 等多词 C 类型被拼成 `unsignedint`、`longlong` 导致 C 编译失败的 bug。
- **WASM 目标重写为 freestanding 直编**：`--wasm` 不再走 Emscripten（hosted html/js/wasm），
  在 config 层自动 implies `--freestanding` + `TargetTriple=wasm32`，链接路径改为
  `clang --target=wasm32 -ffreestanding -nostdlib` 直链 kaula freestanding runtime（KMM 静态池
  + memset/memcpy/strlen），导出 `_kaula_entry` 与 `kaula_main`，输出纯 `.wasm`（32MB 线性内存），
  可由 wasmtime/wasm3 直接 invoke。新增冒烟测试 `test/freestanding/kl/wasm_smoke.kl`
  （fs_alloc/memset/memcpy/math 端到端，Python wasmtime 断言返回值 0）。`freestanding.c.tmpl`
  在 `__wasm__` 下去掉 noreturn/hlt/wfi，让入口能正常返回。
- **禁用未完成的 `object Type Name self(...)` 语句形式**：旧路径 AST 字段为 `[]Expression`
  （键名丢弃）、sema 只注册符号不做字段检查、codegen 对 `*ObjectStatement` 只返回 Pos
  不生成 `dynobj_create/set`，是个空壳。现在 parser 在变量声明类型解析层检测到
  `object <Ident> <Ident>` 形态时，报清晰错误"该形式尚未实现，请使用 `object { field: value }`"
  并 depth-aware 跳过语句边界，消除原先 COLON 连锁语法错误 + sema 未定义变量连锁。
  已完成的动态对象字面量 `object { x: 10, y: 20 }` / `object()` 不受影响。
- **`examples/xj380/hello_xapi.kl` + `build_xapi.sh`：纯 Kaula 直调 XJ380 XAPI，无 C shim**：
  借助上述 freestanding SSO 修复，纯 `.kl` 程序用 `type CStr = adopt const char*`
  声明 `extern fn enter_syscall`，以 `msg.ptr` 取得 C 字符串指针，链接期用
  `--defsym main=kaula_main` 对齐 XJ380 入口，无需 `xj380_shim.c`、无需任何
  `-cflags`。产物零未定义符号，QEMU 串口输出 `KAULA-XAPI-DIRECT` 并 exit 0。
  `run_qemu_stress.sh` 新增 `MARKER` 变量以复用压测（默认仍为 shim 版标记）。

### Removed
- **移除根目录 `bench/token_efficiency/`（跨语言 token 效率基准，58 个文件）**：该目录是根目录
  下唯一的非测试产物，按仓库约定测试与基准语料统一收在 `test/`，因此整体删除，根目录不再保留
  只含单一子目录的 `bench/`。删除后全仓已无 `token_efficiency` 引用（CI 工作流、`scripts/`、
  `toolkit_build.py`、`.gitignore`、文档均已核对），无构建或测试链路依赖该目录。

### Documentation
- **全量审计文档中的「未完成 / 不可用」声明，去伪存真并集中管理**：
  - 剔除「代码已实现、文档仍写未完成」的过时说法：
    CHANGELOG Known issues 中 struct literal、PCH「v1.1 暂为关闭」一条（两者均已落地，
    struct literal 见 `test/literal_semantics.kl`，PCH 经 `pchUsable` + `-include-pch` 接线）；
    `#[command]`「规划中 / 报未知属性」（已由 `CollectCommands`/`GenerateCommandParser`
    接线并提供示例）；`auto x = match(...)` 表达式赋值「不支持」（`GenerateMatchAssign`
    已实现，语料 `test/stress_enum_match.kl` 在用）；extern 调用符号名 mangling 与
    F17 return 路径回收「修复分支待合并 / 规避写法」（F15、F17 均已修复，
    `return_reclaim_test.go` 守护）；P0 survivor leak「待实现」（已按方案 A' 合入并验证）；
    `docs/tools/kaulafmt.md` 整篇改写为迁移说明（独立二进制已并入 `kaulac fmt`，
    权威文档为 `formatter.md`）。
  - 真实成立的限制集中到新建 `docs/known-limitations.md`（语言语义 / 标准库登记缺口 /
    CLI 工具链 / 运行时平台边界 / 测试质量共 5 节，逐条附替代写法与复核位置）；
    根 README、`stdlib-integration.md` 等处的缺口括注改为指向该清单，教程只保留紧邻
    示例的必要提示；并发内核缺口仍以 `core-runtime.md` 第 5 章为权威表，清单只引用不重复。
- **`docs/known-limitations.md` 同步 freestanding 字符串相关限制**：
  第 1 节 `cstring("...")` 条目补上 `String.ptr` → `string_cdata()` 的可行路径（指向
  `examples/xj380/hello_xapi.kl`）；第 4 节登记 `import std.ctypes` 在
  `--freestanding` / `--wasm` 下因依赖宿主 C 类型（`File` / `ssize_t` / `bool_t`）
  而不可用的既有独立限制，并写明本地 `type CStr = adopt const char*` 替代写法。

### Fixed
- **表达式级 `#[asm]` 扩展形式丢弃输入操作数**：`generateAttributeExpression`
  的 `case "asm"` 分支只读取 `args[2]` 作为输入、`args[3]` 作为破坏列表，第 5 个
  参数之后一律忽略。凡需要一次约束 4 个以上输入的场景（典型如 x86-64 上直接用
  `syscall` 指令发起调用，要同时给 `rdi`/`rsi`/`rdx`/`r10`/`r8`/`r9` 六个寄存器
  定值）都会在无声无息中丢掉其余操作数，生成出来的 asm 只剩前一两个约束，行为
  与源码意图不符且没有任何告警。现在参数多于 4 个时把 `args[2..n-2]` 全部按顺序
  拼成输入列表、最后一个仍作破坏列表；参数 ≤ 4 个时保持原有
  `template : output : input : clobbers` 语义不变，向后兼容。
  新增 `compiler/internal/codegen/asm_attribute_test.go`，覆盖 1/2/3/4 参数各形态
  与六输入 syscall 场景，并单独断言多输入时每个操作数都出现在生成结果中。
  `docs/bare-metal.md` 补充参数归位表与 `syscall` 示例。
- **`examples/xj380/build.sh` freestanding 运行库目标文件定位健壮性**：
  旧写法 `FS=$(echo "$KAULA_ROOT"/cache/std-objects/fs-*)` 在
  `cache/std-objects/` 下存在多个 hash 缓存目录时拼接成空格分隔串，
  随后的 `[ -f "$FS/kaula_fs_runtime.o" ]` 必然失败，误报「缺少 freestanding
  运行库目标文件」，shim 版路线无法构建。改为 `find` 逐个定位
  `kaula_fs_runtime.o` / `kmm_v4_fs.o`（与 `build_xapi.sh` 一致），多目录下仍可构建。
  适配层单元测试按 README 命令单文件编译（`test_xj380_shim.c` 内部
  `#define main` 后 include 被测实现），14 checks / 0 failures。
- **Freestanding `String` 定义与 `string_cdata` 宏自洽性（3 处原位修复）**：
  `--freestanding` 生成的 C 里，`freestanding.c.tmpl` / `user.c.tmpl` 的 `String`
  兜底定义仍是「仅 `ptr`」形态，但 codegen 按 SSO 形态产出
  `(String){.len=..,.sso=".."}` 字面量并用 `string_cdata()` 解包实参，且该兜底宏
  只写在 `codegen.go` 的**非** freestanding 分支。三者叠加使 freestanding 下任何
  用到 Kaula string 的程序都在 clang 阶段失败（`field designator 'sso' does not
  refer to any field in type 'String'` + `call to undeclared function
  'string_cdata'`）；此前只能靠 `-cflags "-include .../freestanding/base/types.h"`
  绕过。
  - `compiler/templates/freestanding.c.tmpl`、`user.c.tmpl`：`String` 兜底定义改为
    与 `std/base/types.h` / `freestanding/base/types.h` 逐字一致的 SSO union
    （`char sso[16]` + `STRING_SSO_CAPACITY 15`），并自带 SSO 感知的
    `string_data` / `string_cdata` 宏。
  - `compiler/internal/codegen/codegen.go`：freestanding 分支的 includes 补一份
    **SSO 感知**的 `string_cdata` 兜底宏（非 `((s).ptr)`，否则短串读未初始化 ptr）。
  - 三处均用 `#ifndef` 幂等保护，外部头 / 模板已定义则跳过，不产生宏重定义。
  - 新增回归测试 `compiler/internal/codegen/freestanding_sso_string_test.go`，
    断言两个模板的 SSO 布局与生成 C 的 SSO 感知兜底宏。
- **`isCScalarType` 白名单补 `bool_t` / `char_t`**：这两个是官方头里的标量 typedef
  （`typedef bool bool_t;` / `typedef char char_t;`），原白名单漏收，导致
  `std/ctypes.kl` 的 `#[transparent] type BoolT = adopt bool_t` 被判成 non-scalar，
  报 `adopt_transparent_non_scalar`，整个 `import std.ctypes` 连语义分析都过不了。
  补齐后托管模式 `import std.ctypes` 编译通过（EXIT 0）；指针仍被拒绝以防放宽过度。
  新增回归测试 `compiler/internal/sema/adopt_scalar_types_test.go`。
- **`extern fn` 调用被误判为非函数**：sema 的调用检查漏了 `sym.Scope ==
  "extern_func"` 豁免（同一文件其它检查已豁免），使所有 FFI 调用报
  `calling_non_callable`（官方 `test/bench` 的 `order_server.kl` 即因此报 11 个错）。
  补上豁免并保留「普通变量被当函数调用仍报错」的回归保护，测试见
  `compiler/internal/sema/extern_func_call_test.go`。

- **清理仓库中误入库的 51 个编译产物并建立内容级卫生门禁**：
  `.gitignore` 对测试产物采取"逐个点名"式规则，而语料 `test/*.kl` 编译出的
  可执行文件**没有扩展名**，每新增一个语料名就漏一次。`8c76dfd` 一次性把
  50 个 ELF（5.0 MB）提交进仓库（`test/binary_trees`、`test/alloc_bench`、
  `test/memMT_large_4t` 等）；另外 `439e276` 曾误提交 `kaula-language-0.3.0.vsix`
  （418 KB，仓库内既无扩展源码也无任何引用）。
  - `git rm --cached` 摘出全部 51 个（磁盘文件保留，不影响本地已编译产物）。
  - `.gitignore` 改为反向白名单：`test/**` 默认忽略 + `!test/**/*.*` 放回带扩展名
    源文件 + `!test/**/` 放行目录（不显式放行目录 git 不会向下递归）。逐条点名规则
    保留在白名单**之后**（.gitignore 后写优先），用于覆盖"带扩展名的产物"
    （`*.o`、`results_*.json`、`ab_*.kl` 等），顺序颠倒会让这些规则失效。
    另补 `*.vsix`。
  - 新增 `scripts/check_no_binaries.py`：按 git 索引对象的**魔数**判定（ELF /
    ar 静态库 / Mach-O / PE / zip / gzip / xz / bzip2 / LLVM bitcode / 含 NUL），
    图片类资源（PNG/JPEG/GIF/ICO/ICNS/WebP/BMP）作为真实资源放行，
    `logo.png` 被 README 与三个打包脚本引用，属必要资源不清理。支持
    `--staged`（pre-commit）与 `--allow <路径>`（显式豁免）。规则挡不住的
    情形（改名、落到别的目录、白名单被删）由这一层内容检查兜底。
  - `test.yml` linux job 新增 `Repository hygiene check` 步骤接入 CI。
  - 验证：清理后索引 873 个文件、0 个二进制构建产物；`.gitignore` 规则经
    探针实测——新建 `test/probe_new_case.kl` / `test/probe_new_case.c` /
    `test/subprobe/deep_case.kl` 均不被忽略，无扩展名的
    `test/probe_new_noext` 与 `test/subprobe/deep_noext` 均被忽略，
    即"不误伤源码、能挡住产物"。`test/` 一层原有 128 个跟踪文件中，
    50 个无扩展名的全部是二进制、78 个带扩展名的全部是 `.kl/.c/.cpp/.py` 源文件，
    不存在"无扩展名的真实源文件"，反向白名单因此安全。

- **修复裸机（freestanding / wasm）下 `object` 全局动态对象声明一路放行、到链接期才炸 `undefined symbol: dynobj_*`**：
  `360bbcc` 补全 ObjectStatement 编译链路时新增了 `test/object_stmt.kl`，但生成的代码依赖
  `dynobj_create / dynobj_set / dynobj_get / dynobj_box_*`（实现在 `std/obj/dynobj.c`，建立在
  `std_malloc` 与 `StringObject` 之上），freestanding 库一个都没有。此前它被 CI 上 Go 单测红灯
  掩盖（linux job 在 Go 步骤就终止，跑不到 freestanding），修好口径红灯后立刻暴露：
  `Freestanding tests (L1-L6)` 的 L5 报
  `[FAIL] L5 object_stmt 非 OS 依赖的缺失符号: ['dynobj_box_cstr','dynobj_box_i64','dynobj_create','dynobj_set']`。
  `dynobj_*` 不在 `OS_ONLY_SYMBOLS` 白名单内，L5 判定正确——这是 freestanding 的真缺口，不是闸门误报。
  - `compiler/internal/sema/sema.go`：新增 `freestanding` 字段 + `SetFreestanding()`（沿用既有
    `SetLibraryMode` 风格）；`analyzeObjectStatement` 在裸机模式下报
    `object_freestanding_unsupported` 语义错误并直接返回，按前端严格化方针
    （`docs/frontend-strictness-plan.md`）把诊断从链接期提前到 sema，不再产出"合法外观的错误二进制"。
  - `compiler/cmd/kaulac/main.go`：`concurrentSemanticAnalysisWithConfig` 加 `freestanding` 参数并
    接线（调用点传 `cfg.Freestanding`）；被 import 库文件分析路径（`localAnalyzer`）同步接线。
    `--wasm` 在 config 里已强制 `Freestanding=true`，因此自然覆盖、无需另接。
  - 未改动同名死代码 `concurrentSemanticAnalysis`（无调用者、无测试引用），避免超出本次范围。
  - `scripts/run_freestanding_tests.py`：`object_stmt` 登记进 `HOSTED_ONLY_TESTS`（附理由注释）。
    必要性：L5 的判据是"无 undefined 符号即视为真失败"，若只改编译器而不登记，该语料会从
    "链接期缺符号"变成"前端拒绝后 undef 为空"仍判红。
  - `docs/known-limitations.md` 第 4 节登记该托管限定特性，写明替代写法与解除条件。
  - 回归测试 `compiler/internal/sema/object_freestanding_test.go`（3 项，TDD 先红后绿）：裸机必须
    报错、托管必须零错误（防这次修复变成新回归）、未调用 setter 时默认按托管处理。
  - 端到端实测（本机构建完整工具链后）：`-freestanding` → 报 `object_freestanding_unsupported`
    且不产出任何产物；托管 → `Status: Success`，产物运行输出 `object stmt compile check`；
    `-wasm` → 自动启用 freestanding 后被同一诊断拦下。

- **修复 `int` 口径统一后遗留的两个过时回归测试，并把口径写成权威文档（阻塞 CI 三天的红灯）**：
  `231dea0 数字类型口径统一（审计 §1.3）`（11-03 21:40）把 `int`→`int32_t`、
  `uint`→`uint32_t`、整数字面量默认类型 `int`→`i64`，但没同步两处早已固化旧口径的
  回归断言，`Go unit tests` 自此在 master 上一直红（`bb8c821`→`360bbcc` 五次提交无人修）：
  - `func_pointer_test.go`：`convertType("void(int,int)int")` 实得
    `int32_t (*)(int32_t, int32_t)`，断言仍要求旧口径 `int64_t` → 期望更新为 `int32_t`。
  - `multi_decl_test.go`：`auto p = 1` 实得 `i64`，断言仍要求 `int` → 期望更新为 `i64`；
    该行注释原写「p 的整数字面量默认 int（int64_t）」，在新口径下已是错述，一并改写。
  - 方向判定依据：新口径三处自洽（`globalTypeMap` int→int32_t、`GetTypeSize("int")`=4、
    `numeric_names.go` int→i32），且审计 §1.3 把「sema 视 int 为 64 位」列为待修病灶；
    按 `231dea0` 收敛，而非回退。字面量取 `i64` 也避免 `auto` 被凭空窄化到 32 位。
  - 新增 `docs/numeric-type-width.md` 作为位宽权威规范（口径表、三处必须同改的实现点、
    回归门禁、以及 §1.3 第 4 条 pkgblib LP64/LLP64 仍未解决的遗留声明），
    并挂入 `docs/README.md` 索引；此前该口径只散落在代码注释与审计文档的「问题陈述」里。
  - 验证：全量 `go test ./...` 20 包全绿（改前 `codegen`/`sema` 两包 FAIL）；
    full 语料 **138/138 通过**（含慢速多线程分配器压测）；C 并发内核 **32 用例 ALL PASS**；
    freestanding 108/115（7 项因本机未装 qemu，属环境缺失，由 CI 覆盖）。

- **修复四类安装包全部缺失 `version.json`，装完后 `kaulac --version` 静默显示 `dev-local`（发布可观测性缺陷）**：
  版本号唯一来源是构建生成的 `compiler/version.json`（生成物、已 gitignore），kaulac
  运行期按 `LookupPaths()` 查找，找不到即降级为 `dev-local`。v1.1.377 及之前的
  `build_deb.py / build_rpm.py / build_dmg.py / kaula.nsi / package_release.py` 只搬运
  `bin lib include std src scripts docs tools`，没有任何一处带上该文件，导致四个平台的
  安装包 `--version` 一律输出 `kaulac dev-local (dev-local)`——语言功能不受影响，但用户
  无法确认已装版本，产物与源码版本不一致时也没有任何信号。
  - `scripts/version_file.py`（新增）：统一负责版本文件落盘与出包前校验。落两处
    （`<安装根>/bin/version.json` 命中 `exeDir/version.json`；`<安装根>/compiler/version.json`
    命中 `exeDir/../compiler/` 与 `KAULA_HOME/compiler/`），源文件缺失、JSON 损坏、
    `version`/`snapshot` 为空、落盘回读不一致一律抛 `VersionFileError` 拒绝出包。
  - `toolkit_build.py`：新增 `install_version_json()`，把版本文件放进 `build/bin`；
    `build_all`、`--target compiler`、`--target package` 三条路径全部调用，失败即构建失败。
  - 四个打包脚本：拷完目录后调用 `stage_into()` + `verify_installed()`；
    `kaula.nsi` 增加 `File "..\..\compiler\version.json"` 与卸载段 `RMDir /r "$INSTDIR\compiler"`。
  - `.github/workflows/release.yml`：三平台构建后各加 `Verify shipped version string` 门禁；
    `test.yml` linux job 新增 `Installer packaging tests` 步骤。
  - 测试：`test/installer_version_file_test.py`（单元层 4 种硬失败 + 守门层静态断言各打包
    入口确已接线 + 症状层把 `build/bin` 拷入临时目录模拟安装后实跑 `--version`，共 14 项）、
    `compiler/internal/version/version_test.go`（锁定 KAULA_HOME 前两位候选路径与安装布局
    依赖的 4 条 `exeDir` 路径，3 项）。本地实测：`go test ./...` 20 包全绿、0 失败；真实
    产出的 `kaula_1.1.377_amd64.deb` 解包后包内 `kaulac --version` = `v1.1.377`。
  - `.gitignore` 补 `release/`（打包产物目录，此前未忽略，`git add -A` 会误提交）。

- **修复 `test.yml` linux job 在 ubuntu-latest 镜像升级后必然挂死（CI 环境漂移）**：
  ubuntu-latest 已切到 Ubuntu 26.04（resolute），`qemu-system-riscv64` 变为
  virtual package（候选 `qemu-system-riscv` / `qemu-system-riscv-hwe`），按旧包名
  `apt-get install -y qemu-system-riscv64` 报 `has no installation candidate` 并
  exit 100 —— 装依赖这一步就在所有测试之前，导致 linux job 全线 skipped、Test
  工作流红。改为先按旧名安装（兼容 22.04 / 24.04 镜像），失败再装真实包名，
  测试覆盖范围不变。

- **修复 PCH 指纹阶段把文件系统根 `/` 纳入递归导致编译挂死（阻塞性）**：
  freestanding 搜索路径为 clang `-I` 前缀解析会经 `filepath.Dir` 逐级上溯父目录，
  该膨胀后的 `validFreePaths` 原先被整体喂给 `pchHeadersFingerprint` 的
  `filepath.WalkDir`；祖先链末端落到 `/` 时会递归遍历整盘（含 `/proc`、`/sys`
  与海量宿主文件），表现为编译卡在 PCH 指纹阶段、CPU 极低且长时间无产物——
  连 `test/binary_trees.kl` 这类 75 行单文件都无法完成编译。
  - `cmd/kaulac/main.go`：在 parent 上溯循环之前先 `os.Stat` 快照
    `validFreeContentRoots`（仅真实存在的库内容根）；`validFreePaths`（含祖先
    目录）保持原样，继续专供 `-I` 搜索与模块解析，语义不变；PCH 指纹根改用
    `validFreeContentRoots`，不再携带祖先链。
  - `cmd/kaulac/pch.go`：`pchHeadersFingerprint` 增加纵深护栏，
    `filepath.Abs(root) == "/"` 直接跳过，作为调用方误用祖先目录时的双保险
    （根目录本就不含 Kaula 库头，跳过不改变指纹判活正确性）。
  - 回归测试：新增 `TestPchHeadersFingerprintSkipsFilesystemRoot`，以 goroutine +
    5s 超时兜底（护栏失效时 `WalkDir("/")` 会挂住，测试必须报失败而非卡住整个
    `go test`），断言显式传入 `/` 不改变指纹。
  - 验证：修复前 `binary_trees` 编译挂死数分钟无产物；修复后 default / sor 两
    模式均约 1s 编译成功，运行 checksum `247 / 416 / 912 / 1920` 一致、退出码 0。
- **测试器仅按英文 `Status: Success` 硬匹配，中文 locale 下把成功编译整片误判失败**：
  编译器按 `LANGUAGE > LC_ALL > LC_MESSAGES > LANG` 自动切中英文；中文宿主
  （如 `LANGUAGE=zh_CN:zh`）输出「状态: 成功」，而 `scripts/run_tests.py` 的
  `compile_one()` 只识别英文标记，导致 quick 122 个运行全部被误标 `COMPILE`
  失败、根本没进入真实运行阶段（产物实际已生成、错误 0）。
  - `scripts/run_tests.py`：编译子进程强制 `LANGUAGE=C`、`LC_ALL=C.UTF-8`、
    `LANG=C.UTF-8`，使输出稳定为英文、判定口径与 CI（ubuntu 默认 C/POSIX → en）
    一致且可重复；成功/失败判定改为双语兼容（`Status: Success` / `状态: 成功`，
    失败同理），作为 locale 边缘配置下的双保险。
  - `test/perf/run_perf.py` 的 `compile_one()`、`scripts/run_freestanding_tests.py`
    的 `compile_kl()` 同步强制 C locale（freestanding 判定维持英文，由 env 保证），
    消除同类隐式依赖宿主语言环境的脆弱点。
  - 验证：quick `122/122 passed`、全量 `136/136 passed`（含 7 个慢压测用例）、
    perf 内存回归 `6/6 passed`（峰值 == 稳态、无单调爬升）、C 内核并发
    `32/32` 通过、`go test ./...` 全绿（含新回归用例）。
- **CLBG 全面基准 8/8 全绿**：`test/bench/clbg` 从 4 题扩到 CLBG 官方 8 题
  （binarytrees / nbody / spectralnorm / fannkuchredux / fasta / mandelbrot /
  revcomp），全部三边（C/Go/Kaula）输出逐字节一致，3 轮取中位数。
  - sema：`typesCompatible` 支持 C 语义的**数组→指针衰减**（`T[N]` 实参可传
    `T*` 形参），修复 nbody（`Planet bodies[5]` → `advance(Planet*, ...)`）等
    CLBG 移植代码的 `arg_type_mismatch` 误报。
  - codegen：`inferType` 对 `[N]char` / `char[N]` 数组判 `cstr`（此前推到 `d`，
    `std.io.print(buf)` 生成 `printf("%d", buf)` 打印地址——fasta 第二段
    `-875404416` 垃圾数字即此根因）；`generatePrintCall` 单参 `cstr` 用 `%s`
    格式（此前生成 `%cstr`，printf 按 `%c` 取指针低字节）。
  - std：新增 `std.io.write_stdout(const void*, size_t)` 二进制写出
    （`fwrite(stdout)` 封装），mandelbrot PBM P4 输出不再依赖裸
    `extern fwrite/stdout`。
  - bench runner：输出统一二进制模式（mandelbrot 输出含 `0x80`，text 解码
    抛 UnicodeDecodeError）；Popen 回退分支轮询期间 drain stdout（fasta 等
    输出 > pipe buffer 时子进程阻塞在 write 导致整轮死锁）；C 边输出
    `write_bytes` 存档（revcomp 的串联输入）。

### Added
- **前端严格化（sema 前置拦截）**：把原本漏到 codegen/clang 才报的错误，提前到
  语义分析阶段报错并 fail-fast，codegen 不再在错误 AST 上白跑。
  - 新增 fail-fast gate：`cmd/kaulac/main.go` 在 sema 结束后、codegen 之前检查
    `errorCollector.HasErrors()`，有错直接打印诊断并 `os.Exit(1)`。
  - 新增 8 个前端错误码：
    - `wrong_arg_count_local`：本地函数/类方法调用实参数量 ≠ 形参数量；
    - `arg_type_mismatch`：实参类型不兼容形参（整数/浮点家族互通，其余报错）；
    - `return_type_mismatch`：return 表达式类型 ≠ 函数声明返回类型；
    - `return_value_in_void_fn`：void 函数 return 带表达式；
    - `no_such_field`：访问 struct/class 不存在的字段/成员（带相似字段提示）；
    - `assign_type_mismatch`：赋值左右类型不兼容；
    - `redeclaration`：同作用域重复声明同名变量（错误，不再是 warning）；
    - `calling_non_callable`：调用一个非函数类型的标识符。
  - 新增 `typesAssignable` 整数/浮点家族宽化规则、`localFuncSignatureForCall`
    本地函数签名查询、`checkFieldExists` struct/class 字段校验、Levenshtein
    相似字段提示。
  - 回归用例：`test/errors/p*.kl`（8 个负向用例，全部前端拦截）。
  - 方案文档：`docs/frontend-strictness-plan.md`。
- **返回链「去逐对象提升」（P3）**：新增返回链逃逸预扫描
  （`compiler/internal/codegen/return_escape_scan.go`），识别
  `bottomUpTree` 这类「整条返回值就是一条新对象链」的构造器。命中后整条链
  留在调用方 bump 区：不建函数级 KMM 作用域、不发射 return promote、不逐
  对象 `survivor_free`、不发块/if 的 `mark_restore`；调用方仍用作用域与循环
  回卷一次性回收。识别为全有或全无的保守集合，任何别名/外部写穿/非借用
  调用/逃逸接收者都会退回原 P-A 路径。
  - 配套 borrow-only 不动点：只读遍历（如 `itemCheck`）可接收链指针；
    空返回类型不会被假设为安全。
  - 调用方接收者按「最内层可见声明」按路径归属，支持兄弟块同名重声明。
  - 文档：`docs/perf/P3-chain-tlab-reclaim.md`；回归单测覆盖扫描、生成形态
    与 C 级 TLAB 行为。
- **TLAB 区域登记表**：KMM V4 新增每线程 `suspended[]` / `free_list[]`
  元数据（`src/kmm_scoped_allocator_v4.{h,c}`），跨 base 回卷时回收旧
  TLAB 容量：命中目标只收缩存活水位、当前 TLAB 原地复用，整体死亡的 TLAB
  退役后由下一次 refill LIFO 复用。元数据只在 TLS，绝不写 TLAB payload。
- **CLBG 三边对比基准套件**（`test/bench/clbg/`）：以 Computer Language Benchmarks Game
  官方标准题目、官方参考算法与参数，对比 **C（手动内存管理）/ Go（自动 GC）/ Kaula
  （自动内存管理）** 三边。
  - `run_bench.py` 统一 runner：三边编译（`kaulac -release`/`clang -O3`、`gcc -O3`、
    `go build`）→ 第 1 轮 stdout 三边 checksum 校验 → `/usr/bin/time -v` 多轮采样取
    中位数（wall clock + peak RSS）→ 生成 `REPORT.md`。
  - 4 题全 PASS：binary-trees N=21、n-body 5M 步、spectral-norm N=5500 三边逐字节
    一致；fannkuch-redux n=12 按行子集口径（C 参考不输出 checksum 行）。
  - Kaula 标准参数侧为 arena 数组形态——标准递归指针形态在 N=21 下受
    「survivor 段只增不减」限制 OOM，arena 是当前可跑完整标准参数的形态
    （1.65s / 65MB，输出与 C/Go 一致）；指针形态另在 N=10 与 C 逐字节一致，
    证明 arena 改写语义等价。
  - 实测（AMD EPYC 9K65，3 轮中位数）：n-body Kaula 0.31s vs C 0.24s vs Go 0.36s；
    spectral-norm 1.35s vs 1.33s vs 3.91s；fannkuch 单线程口径 37.1s vs 34.7s
    （Go 参考 `GOMAXPROCS(4)` 并行 7.0s，并行度差异不可比）；binary-trees arena
    1.65s/65MB vs C 15.9s/257MB vs Go 31.8s/206MB。
- **prefix 宏值约束 `tree(param = :value)`**：`tree(...)` 注解支持冒号前缀的字面量值
  约束，分派时用 comptime 求值实参并按字符串结果选规则——`comptime(shape_of(v))`
  算出的值可直接决定宏展开哪条骨架（值域反哺宏分派的反向跨）。回归用例
  `test/prefix_value_dispatch.kl`。
- **`shape_of(expr)` comptime 形状查询内建**：返回实参的语法形状类别字符串
  （`int`/`float`/`bool`/`string`/`ident`/`binary`/`unary`/`call`/`index`/`field`/
  `paren`/`conditional`/`struct_literal`/`comptime`/`expression`）。**只允许出现在
  `comptime(...)` 上下文**（语义错误码 `shape_of_outside_comptime`），是把展开器
  tree 形状事实开放到 comptime 值域的层间查询接口；codegen 期静态解析为 String 字面量。
  回归用例 `test/shape_of_comptime.kl`。
- **文档**：新增《强制消费流（spend / call）》(`docs/tutorials/spend-and-call.md`)，
  覆盖数组/枚举两种模式、全部编译期错误码、生成的 C 代码形态、运行时 API 与数据结构；
  修正 `docs/code-generation.md` 中与实现不符的 spend 示例
  （`spend_lock(arr, N)` / `spend_destroy` 实为 `spendable_create` + `spend_lock` +
  `spendable_destroy`）。
- **文档**：重写《编译期反射》章节，补全五件套参数/返回值/边界行为（索引从 0 起、
  越界返回空串、未知类型返回 `"unknown"`），并纠正错误的 `comptime auto x = ...`
  写法（正确形式是表达式 `comptime(expr)`）。
- **回归用例**：`test/reflect_builtins.kl`（25 项断言）、`test/spend_and_call.kl`（8 项断言）、
  Go 单测 `TestImplicitStdModuleDeps` / `TestImplicitStdModuleNoDuplicate` /
  `TestAutoIntegerLiteralIsInt`。
- **`std.regex` 引擎 RE2 化（Pike VM 替换回溯 VM）**：
  解析器、AST→指令生成器、公开 API 与 `RxInst` 指令集零改动，匹配内核整体替换为
  Thompson NFA 模拟（Pike VM）。复杂度 O(代码长 × 文本长)，任意输入线性完成，
  `(a+)+b` 式灾难性回溯不再靠步数预算放弃。
  - 工作区（活跃状态列表 / ε 闭包 DFS 栈 / 保存链块池）在 `regex_create` 时按
    指令数预分配，匹配期零堆分配；块池块号引用，realloc 不悬垂。
  - 捕获语义：保存链不可变快照（SAVE prepend 节点、SPLIT/JMP 共享父链），
    命中 MATCH 时沿链回填 `caps[]`；贪婪取「最长命中」（位置单调递增）。
  - 步数预算：显式 `regex_set_step_limit` 原样执行（0=不限）；未显式设置时自适应
    `max(3*(len+1)*code_len, 2_000_000)`，正常输入不再误触 aborted。
  - **修复既有潜伏 bug**：`RegexMatch` 尾部补 `bool_t matched` 字段，与
    `RegexCapture` 步长对齐——此前 `regex_captures` 返回 48B 数组却按
    `regex_free_matches` 的 40B 步长释放，数组错位必崩。公开签名/语义零变化。
  - 差分压测：`test/bench/regex_difftest_tool.c`（手写 323 用例 + 20 万模糊，
    新旧引擎全功能对拍两遍收敛），旧引擎快照 `test/bench/regex_ref/` 仅作参考不发行。
- **`std.regex` 正则引擎重写**：自带引擎（递归下降解析 + 迭代式回溯匹配），
  不再依赖 libc `<regex.h>`，三平台与 freestanding 行为一致。
  - 语法：贪婪/惰性量词、`{n}` `{n,}` `{n,m}`、非捕获组、具名组
    `(?<name>)` / `(?'name')` / `(?P<name>)`、POSIX 字符类 `[:alpha:]`、
    `\b \B \A \z`、`\xHH`、内联开关 `(?i)` / `(?i:...)`
  - 标志：`REGEX_FLAG_IGNORECASE` / `MULTILINE` / `DOTALL` / `EXTENDED`
  - 捕获组：`regex_captures` 返回各组文本与 `matched` 标记；
    `regex_group_count` / `group_name` / `group_index` 查元数据
  - 替换：`$0..$9` / `$&` / `${name}` / `${n}` / `$$`；
    另有 `regex_replace_first`
  - 新增 `regex_search`（非锚定）、`regex_find_first`（带 from 偏移）、
    `regex_split` 支持 `max_parts`、`regex_quote`（元字符转义）
  - 步数预算 `regex_set_step_limit` / `regex_aborted`：灾难性回溯
    （如 `(a+)+b`）从「挂死」降级为「有限步放弃」，`aborted` 可区分
    「无匹配」与「超预算」
  - 匹配器用显式回溯栈而非 C 递归：`a*b` 匹配 10 万字符不再爆栈
  - 模式串在 `regex_create` 时拷贝，调用方可立即释放原串
- **CONC 并发内核端到端落地**：work-stealing 调度器 + 预算机制、IoDriver + suspend/resume、
  阻塞车道 + Worker 撤离、`conc fn` + `spawn` 语法、内核重写与 lowering、IoDriver lowering 端到端。
- **并发语言接缝**：`for..in(range)` 循环体内挂起、`#[hint(blocking)]` 阻塞车道入口。
- **`:=` 错误传播（类 Rust `?`）**：语法 + 泛型返回类型与 mismatch 检查。
- **高级属性**：`#[test]`、`#[derive(Debug,Clone,Eq)]`、`#[command]` + `#[arg]`；
  `assert(cond)` 内置让 `#[test]` 可真实失败。
- **托管自递归尾调用优化（TCO）**：自递归深度 63 → 无限制。
- **String SSO**（≤15 字节零堆分配）；StringBuilder 暴露。
- **空安全 / 静态分析增强**：路径敏感空安全快照恢复、多项空安全优化与静态分析能力。
- **新 stdlib 模块**：algebra / algorithm / db / ipaddress / obj / panic / hash / limit /
  serialize 等（60 个物理 std/ 目录；stdlib.json 共登记 67 个模块键：62 个 `std.*` + 5 个
  `freestanding.*`），1547 个函数签名。
- **跨运行时基准框架**：CONC vs Go GMP vs Rust Tokio（含 F1–F13 实测发现）。
- **公开 ABI 预留字段**：`Spendable`、`FastAllocator`、`KaulaRuntimeConfig`、`KaulaMetrics`、
  `KaulaResumeResult`、`KaulaHandle`、`KaulaTask` 末尾新增 `uint64_t reserved[4]`，后续加字段不破坏栈分配尺寸。
- **C 目标按 `.kl` import 拆分为独立翻译单元（多 TU）并并行编译**：
  每个被 `import` 的本地 `.kl` 现在生成**一份完整合法的 C 源**（自带
  include / 类型 / 原型 / 函数体），由 clang 各自 `-c` 成 `.o` 后统一链接，
  不再走"抠函数塞进单一大 C 文件"的老路。
  - **跨 TU 可见性三支柱**：`prelude`（跨文件类型定义前置到每个 TU，
    按内容哈希加 include guard，避免两个库各自的同名 `struct A` 被错误合并）、
    `header`（extern 变量 / 泛型实例原型 / static 函数原型 / pub+export 函数原型 /
    类构造函数原型）、**泛型实例归属**（同一实例只允许一个 TU 出定义）。
  - **泛型归属规则**：第 1 优先 = 定义泛型模板的文件；第 2 优先 = 实例化者中
    绝对路径最小者；入口 TU 不定义库实例。非归属方只输出原型。
  - **两遍编译**：probe 复用同一条 codegen 流水线收集实例清单与全局接口段，
    第二遍才正式产出 C 源。probe 用**一个共享 state** 递归全部顶层文件
    （每个 `.kl` 只解析+生成一次），避免 O(N²)。
  - **并行度**：默认 `min(CPU, 16)`，可用 `KAULAC_TU_JOBS` 覆盖；
    产物目录按源内容哈希寻址（`<cache>/tmp/kaula-tu/<hash>`），
    内容未变的 TU 源不重写。
  - **失败策略**：任何一个 TU 编译失败都汇总全部失败信息后报错，
    **不静默回退**到单 TU。
  - **验证**：全量 `test/**/*.kl`（116 用例）与改动前基线逐项比对 ——
    编译退出码差异 **0**、运行退出码差异 **0**、16 处 stdout 文本差异
    全部是耗时/线程 ID 等测量值（数值归一后逐字一致）。
- **`pkg add` HTTP(S) 归档多线程并发下载**：新增一条不依赖 git 环境、直接通过
  `pkg add <url>` 加包的路由，底层实现 `pkgmgr` 的 Range 分片并发下载 + 安全解压：
  - **Range 分片**：HEAD 探测 `Content-Length`/`Accept-Ranges`（被拒时回退
    `Range: bytes=0-0` GET 探测），服务器支持 Range 时按并发度切分文件
    （分片对齐 64KB，最大 64 并发），worker 池分别下载到临时文件后按序合并
  - **自动降级**：服务器不支持 Range、长度未知或文件小于 64KB → 自动退化为
    单连接流式下载（功能等价，仅无并发加速）
  - **数据收敛**：每分片独立重试（指数退避），分片大小逐段核对；任一失败
    清理全部临时文件，绝不留半成品
  - **内容校验**：下载完对整文件做 sha256（`ExpectedSHA256`）与文件大小
    （`ExpectedSize`）双重校验，不匹配即失败；先探测再比对，长度不符尽早报错
  - **归档格式**：`tar.gz` / `tgz` / `tar` / `zip`，按内容 magic 优先、扩展名回退识别；
    解压防路径穿越（拒绝 `../`、绝对路径、符号链接逃逸）；单一目录包裹自动上移内容
  - **并发度可配**：`pkg add -j <n>` 或环境变量 `KAULAC_DL_CONCURRENCY`
    （默认 `min(16, GOMAXPROCS)`，上限 64）；`pkgmgr` 新增 `DownloadHTTP` /
    `DownloadArchive` / `MaxHTTPConcurrency` 等公开入口
- **`pkg fetch` / `pkg update` 多依赖并发拉取**：`FetchDependencies`/`UpdateDependencies`
  改用 worker 池并发拉取，结果按声明顺序写入槽位保证确定性；
  并发度默认 8（环境变量 `KAULAC_FETCH_CONCURRENCY`，上限 32），
  任一依赖失败在全部任务收敛后统一报错（`fetchAllConcurrent` / `firstError`）。

### Performance
- **binary-trees 指针形态热态 ~30ms（P3）**：链构造器整条留在调用方 bump
  区后，bt10 从 348ms/5.3MB 降到 29.8ms/2.19MB，bt12 从 1714ms/3.1MB 降到
  30.6ms/2.57MB（Windows，warm 5 次中位数，1ms 采样；首跑含缺页约 290ms）。
  `stress_ptr_tree` 8.35s 全 checksum 对齐；`leak_*` 四例水位 growth=0
  （`after1=afterN=131072`）。
- **移除每轮回卷的 `pool_trim_tail` 空遍历**：`mark_restore` / `scope_pop`
  在 LEVEL 0 不再用单调递增的全局 offset 作水位做无意义段链遍历；扩展段
  归还统一由 `kmm_v4_reset` 的 `trim_tail(0)` 承担。TLAB 容量复用改由新增
  登记表完成。
- **多 TU 并行编译实测**（40 个库串联、42 个 TU、`-O2`）：
  TU 编译阶段 **2.77s → 0.72s（jobs=4 起持平，约 3.8x）**；
  冷启动整链路 1.41s（单 TU）→ 1.80s，热启动 0.42s → 0.63s。
  多出的时间是 probe 那一遍 codegen（≈200ms，与库数量线性）。
  当前沙箱 CPU 配额有限（32 核可见但并行度到 4 后收益饱和），
  真实多核机器上差距会更小。**未做任何"看起来更快"的数字修饰**：
  小规模项目（1–3 个 import）多 TU 比单 TU 慢，这是两遍编译的固定成本。
- **PCH 真正启用（此前只是注释）**：`kaula.h` 的 `.gch` 现在以
  `-include-pch` 显式交给 clang，单 TU 编译 108ms → 73ms。
- **P0**：per-worker Task 复用池 + ws_deque 弱内存变体 + 协作等待自适应退避；
  owner 独占后 12 条原子 store 改普通读写。
- **P1**：spawn 移除冗余清零、首跑直通 enter 省 switch+守卫、Frame 按需瘦身（160B→48B）、
  守卫槽深度自适应、常量实参 + 无 suspend 的 spawn 完全内联、双形态顺序调用 shim 免全帧 memset。
- **P2**：epoch 推进改 Worker 本地计数；批量 work-stealing；IO 完成批量路由注入 inject queue。
- **P3 测量基建**：ab 补 p99/tps 离散度 + metrics 重复采样；新增 p99.9 与峰值内存 VmHWM。
- **调度/定时延迟**：抬系统时钟分辨率、注入后唤醒 Worker、epoll 后端改 timerfd、
  混合场景 timer O(1) + submit 扩容 + epoch 回收限流。
- **编译速度**：`-pipe` + lld 检测；auto-detect CPU 核并行编译。
- **Frame 热/冷字段分区（缓存行对齐）**：stateful Frame 的字段按访问热度三级排序 ——
  rank 0 状态机管理字段（`pc`/`sub[]`/`branch[]`，每次 resume 与每次挂起都读写）、
  rank 1 迭代与数据字段（`loop_i/end/step`、参数、跨 suspend 局部变量）、
  rank 2 冷字段（`result`）。同 rank 内仍按对齐降序消除填充，`sizeof` 不变。
  实测 `K_worker_Frame`：旧布局 `pc@72 / sub[1]@74 / branch[1]@76` 落在 64B 边界之后，
  每轮循环必跨两条缓存行且**每次 resume 必读的 pc/sub 恰在第二行**；
  新布局把管理字段与 `loop_*` 全部收进第 0 行。

### Fixed
- **lambda 返回上下文归属与接口隐式装箱（sema）**：
  - `analyzeLambdaExpression` 分析 body 时切换函数上下文为 lambda 自身
    （返回类型取 `lambda.ReturnType`），`fn main() { fn(x)->T { return v } }`
    不再误报 `return_value_in_void_fn`；
  - 新增 `typesCompatible`：在 `typesAssignable` 基础上承认
    `class X implements I` 的具体类值 → 接口形参/返回隐式装箱；
  - 修复 codegen 单测 `TestClosureReturnedStoredAndNested`、
    `TestIfaceMethodReturnTypeDrivesFloatArithmetic`、`TestIfaceMethodReturnTypeString`；
    `go test ./internal/codegen/ ./internal/sema/` 全绿。
- **C 并发测试 `test_null_handle_probe` 确定性 SIGSEGV（Linux `Test` 工作流
  最后一块红）**：resume 返回 `value=(void*)(intptr_t)input` 把标量强转成
  指针，而契约是 `value` 必须指向返回数据存储（`await_copy_out` 复制它指向
  的内容）——await `memcpy` 读地址 5。改为先落帧字段再交地址
  （与 `test_completion_stamp` 一致）。修复后本机 **32/32 并发用例全过**。
- **仓库分支卫生**：GitHub/Gitee 远程从 43 个分支收敛到仅 `master`。
  - 用 `git cherry`（patch-id）逐一核对：所有 `feat/*`、`fix/*`、`trae/agent-*`、
    `backup/legacy-master`、`develop`、`revert-merge-5-master` 的主体工作
    已全部进入 master，直接删除远程分支。
  - 唯一未合入的 `diag/conc`：cherry-pick 其中 `fix(build): 删除遗留 KMM TU`
    （删除 `src/kmm_scoped_allocator.c`，与 v4 重复定义全局符号，Linux ld 报
    multiple definition）；诊断 workflow commit 不合并。
  - `trae/agent-8DTKQF` 的 8 月老 commit 路径已过时（`kaula-compiler/` →
    现 `compiler/`），不合并。
  - 验证：`toolkit_build` 全绿；memA/recursive_ptr_tree/binary_trees/stress_generics
    2/2 通过。
- **并发内核测试与实现契约脱节（Linux `Test` 工作流长期红）**：两条契约在
  实现侧已演进，测试侧没跟上，CI 因此每 push 必红，release 前置校验形同虚设。
  - `test_ws_deque.c` 仍按早期「批量窃取拿一半」断言，而实现已于
    `3899d71`（F14）重写为「逐槽 CAS、至多 `max_n` 个、永远给 owner 留 ≥1 个」。
    改为断言现行契约：6 项 `max_n=32` 取最老 5 项、末元素归 owner；
    只剩 1 项时批量返回 0，由单偷的 CAS 仲裁取走。
  - `test_task.c` 仍假设 `kaula_handle_from_task` 会加一个 pin，而 pin 已改为
    spawn 在投递 READY **之前**预取（`kaula_conc_scheduler.c`），`from_task`
    不再额外 pin。用例绕过 spawn 直接 alloc/init/complete，故新增
    `test_prepin_like_spawn()` 补等价预 pin；否则 `pin_refs` 恒为 0，
    `release` 只是对 0 做减法再夹回，「归还 pin」的断言会假通过。
  - 验证：`test_ws_deque` 33 passed、`test_task` 全通过（各 `--stress 5`）。
- **Release 正文与产物不一致**：正文曾宣称未构建的 `.zip` / `.tar.gz`，且文件名
  写作 `kaula-v<ver>-…`（安装包脚本一律 `lstrip('v')`，实际产物是
  `kaula-<ver>-…`），下载链接全部指向不存在的文件。现 `release.yml` 只列
  exe/deb/rpm/dmg 四类实际产物，并新增 `ver` 输出去掉 v 前缀；`files:` 同步收敛。
- **Windows 上 `TestDetectCCFamilyCachesResult` 误报**：该用例用 `#!/bin/sh`
  脚本伪造编译器来统计 `--version` 调用次数，Windows 无 `sh`，cmd 执行脚本
  失败后 `detectCCFamily` 回退到 clang，与被测的进程内缓存行为无关。现按
  `runtime.GOOS == "windows"` 跳过，缓存语义仍由 Linux/macOS CI 覆盖。
- **PCH 在 gcc 上未适配（`-cc gcc` 构建直接失败）**：PCH 的生成/消费语法是
  编译器私有的，此前只按 clang 实现：
  - 消费侧 clang 用 `-include-pch <file>` 显式点名 `.gch`；gcc 没有这个选项
    （会被拆成 `-include` + `-pch`，报
    `fatal error: -pch: No such file or directory`），它的 PCH 查找随
    `#include` 搜索路径逐目录进行（每目录先找 `<name>.h.gch`）。
  - 现按家族分派（`cmd/kaulac/pch.go`）：gcc 把 `.gch` 所在目录用 `-I` 插到
    最前，让生成 TU 的 `#include "kaula.h"` 先命中缓存目录里的
    `kaula.h.gch`。该方向天然安全——`.gch` 语义失效时 gcc 静默跳过按普通头
    继续编，不会打挂构建（clang 侧则是硬错误）。
  - 判活从"`.gch` 不比 `kaula.h` 旧"升级为 `.stamp` sidecar 指纹：编译器
    路径 + `--version` 摘要 + 家族 + 优化级 + 生成参数语义项 + 全部 `.h` 的
    内容摘要与 mtime（递归扫描 `src`/`std`/`freestanding`，按"首个根命中"
    去重）。旧判据有三个洞：只扫 `src/` 顶层（漏 `std/io/io.h` 等嵌套头）、
    不含编译器身份（clang 的 `.gch` 会被 `-cc gcc` 放行 → clang 吃错格式
    硬失败）、纯内容指纹对 clang 的 mtime 硬检查失明（bare touch 即
    `fatal error: ... has been modified since the precompiled header ... was built`）。
  - stamp 另绑定 `.gch` 自身身份（内容摘要 + size + mtime）：缓存目录跨进程
    共享，两个并行构建可能交错发布出"gcc 格式 `.gch` 配 clang 指纹 stamp"，
    绑定后必然失配重编（原子写 + rename，不留半个文件）。
  - 验证：gcc 全量语料 120/122（唯一失败 `stress_ptr_tree` 两模式 exit -9，
    沙箱内存限制，clang 基线与旧二进制同结果）；`gcc -H` 输出
    `x ...kaula.h.gch` 正面证实消费；clang/gcc 互切、touch 主头/嵌套头、
    `-O0`/`-O2` 分级缓存均按预期重编或命中，无硬失败。
  - Go 单测 14 条覆盖家族判定/探测缓存/消费参数分派/指纹六类输入/嵌套头/
    mtime/stamp sidecar/`.gch` 换载。
- **递归指针树跨函数返回 UAF（`n.left = l` 写穿点回收子树）**：
  字段写穿不是 `yield`——`l` 没有交出所有权，但 `n.left = l` 这个存储动作
  产生了一个**随宿主 n 存活的字段引用**。词法 liveness 只看到"l 此后不再
  出现在源码里"，看不到该字段引用，于是在写穿点与 return 点回收 l 指向的
  对象 → 宿主字段悬垂。旧判据（ChainLinked）要求"宿主是安全局部容器"，
  而 `return n` 使 n 逃逸，l/r 反而拿不到豁免——宿主逃逸时字段引用最长命，
  恰恰是最需要保活的场景。表现为递归建树 depth>=8 必崩（slab 耗尽后分配
  覆写已回收槽位），depth<=7 因 slab 未耗尽不暴露。
  - `safe_container_scan.go`：ChainLinked 不再要求宿主是安全局部容器，
    所有写穿源对象一律豁免；宿主是否逃逸只影响宿主自身的 promote/回卷
    待遇（ChainEscaping），不波及挂进去的源对象（删除随 safe 收敛的撤销逻辑）。
  - `stmtgen.go`：return 路径回收循环补对称闸门——字段引用的对象跳过
    `survivor_free on return`，回收推迟到宿主。
  - 回归用例 `test/recursive_ptr_tree.kl`（depth=10 单树 + depth=8×20 轮
    反复建弃 + depth=12×3 深树，checksum 精确收敛）；压测
    `test/stress_ptr_tree.kl`（CLBG 标准参数，depth 12..15）。
  - 全量回归：`run_tests.py` 134/134（67 程序 × default/sor 双模式）通过。
- **跨轮 chunk 不重用导致 survivor 段复用断链（P-B）**：块尾 / early-free /
  return 路径的 `kmm_v4_survivor_free(var)` 仅归还根节点，聚合树其余节点
  滞留 survivor 段直到函数级 rewind → 循环体反复建弃树时 `total_usage`
  逐轮单调爬升，GB 级 live-set × 每轮再分配直接 OOM（R3 起）。合成
  `__kaula_deepfree_T` 回调（与深提升同构、动作对称：先递归子树后释放根），
  块尾 / early-free / return 三处升级为「深释放子树 + 浅释放根」。护栏：
  仅递归 class/struct 指针字段；`survivor_free` 对非 survivor 指针安全
  no-op；alive CAS 1→0 幂等防 double-free。`struct` 形态（left/right 指针树）
  为主要受害面，`typegen.getClassFields` 扩展支持 `StructStatement`。
  - 复现 `test/binary_trees.kl` 类形态（btiter）：PEAK_RSS 1360MB→105MB
    （-92%），usage 几乎完全回落，所有 checksum 逐位一致。
  - 回归用例 `test/btree_bench.kl` / `test/binary_trees.kl`。
- **递归构造形态 promote 复制链放大 RSS（P-A）**：`return` 逃逸局部变量经
  `kmm_v4_scope_promote_p` 每帧浅拷贝到 survivor 段，递归构造每返回一层
  复制一份，depth 放大 RSS 呈 1→2→3→3.2× 增长，depth=25 递归版首轮即
  ~3-4GB 被 cgroup OOM 杀。新增**分配点提升**：return 逃逸局部改发
  `kmm_v4_alloc_global`（survivor 段直接分配），消除双份拷贝；
  `scope_promote_p` 对 survivor 段指针自动 no-op 护栏保持不变。
  `safe_container_scan` 识别 return 逃逸局部并维护 `returnEscapedLocals`
  集合，接入 SOR 路由与基础层两条初始化路径。
  - 复现 `test/stress_ptr_tree.kl` / `pa22` 形态：stress_ptr_tree（sor）
    全 checksum 收敛、PEAK_RSS≈38MB 无 OOM；pa22 `check` 值稳定无 UAF。
- **反射五件套此前不可用（生成代码无法编译）**：`type_name` / `type_kind` /
  `field_count` / `field_name` / `field_type` 的代码生成直接返回裸 C 字符串
  `"..."`，与 Kaula 的 `String`（SSO 结构体）不兼容：
  - `String s = type_name(T)` → `initializing 'String' with 'char[6]'`
  - `println(type_name(T))` → `string_cdata("...")` 报
    `member reference base type 'char[4]' is not a structure or union`
  现统一走 `((String){.len=N, .sso="..."})` 复合字面量（与字符串字面量生成同规则）。
  同时补齐数值内建的类型码：`field_count` / `sizeof` / `alignof` / `offsetof`
  返回 `u64`，此前按 `%d` 打印（`-Wformat`），现显式转 `int64_t`。
- **隐式 std 依赖未进链接清单，导致普通程序链接失败**：`usedModules` 只来自
  直接 `import`，但代码生成器无条件产出 `string_survivor_free(...)`（std.string）
  与 `println_multi(...)`（std.io）：
  - `fn main() { auto a = "hello"  println(a) }` → `undefined symbol: string_survivor_free`
  - `fn main() { println(1, 2) }` → `undefined symbol: println_multi`

  既有用例恰好都显式 import 了对应模块，缺陷被掩盖。现按「生成代码里确实出现该符号」
  自动补挂模块，显式 import 时不重复登记。
- **整数字面量 `auto` 推导被收窄为 `uint8_t`，累加静默回绕**：`inferExpressionType` /
  `inferLiteralType` 按数值大小选 `u8/u16/u32/u64`，与文档「`int` = `int64_t`」冲突。
  `auto acc = 0; acc = acc + 1000` 得到 **232**，负数累加直接下溢。现整数字面量
  一律推导为 `int`（64 位有符号），需要窄类型请显式标注。
- **多参数 `println` 相邻值粘连**：`println_multi` 首尾相接输出，`println(n, s)`
  得到 `7i32`、`println(1, 2)` 得到 `12`，两个值都读错。现参数之间插入一个空格
  （仍不做 `%` 格式化替换）。

- **多 TU 构建在 Windows 上 100% 链接失败（multi-TU  regressions，三处叠加）**：
  - **`_fltused` 重复定义**：codegen 给每个生成的 C 都注入 `int _fltused = 0;`
    （单 TU 时代只有一个定义所以没事）。拆成多 TU 后每个 TU 都带一份强定义，
    `lld-link: error: duplicate symbol: _fltused`。改为
    `__declspec(selectany)`（GCC 分支用 `__attribute__((selectany))`）的
    COMDAT 弱定义，链接器任选一份、其余丢弃。
  - **ccache 包装器参数顺序颠倒**：`runMultiTU` 把命令名拼成了
    `[clang, ccache]`（正确应为 `[ccache, clang]`），clang 于是把
    `ccache.exe` 当成输入文件，报 `lld-link: error: ccache.exe: unknown file type`。
    仅在使用 ccache 的环境（如 CI 的 windows runner，Strawberry Perl 提供了
    `ccache.exe`）触发。
  - **`clangPlan.Args` 多带了一份编译器路径**：dry-run 输出里混进了
    `compilerPrefix`，多 TU 侧又拼一次，导致链接命令行里出现
    `clang.exe: unknown file type`。Args 现在只带 `clangArgs`。
  本地验证（Windows + clang）：修复前 `--filter mem` 0/2，修复后
  **20/20**；`run_tests.py --quick` **100/100**。
- **macOS 构建失败：`pthread_condattr_setclock` 未声明**（Darwin 未实现这个
  POSIX 可选接口）。条件变量在 macOS 上改用默认的 `CLOCK_REALTIME`，等待侧新增
  `kaula_p_cond_deadline()` 按 condattr 实际时钟计算绝对截止时间
  （Linux=MONOTONIC / macOS=REALTIME），入参仍是相对 `timeout_ns`，语义不变。
- **`.rpm` 打包脚本 `NameError: name 'datetime' is not defined`**：
  `build_rpm.py` 用了 `datetime.now()` 但没 import。
- **打包脚本版本号来源统一**：`build_deb` / `build_dmg` / `build_rpm` /
  `package_release` 一律改用 `version.py --release --from-file`，且拿不到版本时
  **硬失败**，不再静默退化成 `1.0.0` / `v1.0.0` / `unknown`。
- **`.rpm` 打包必然失败（spec 与脚本不一致）**：spec 声明
  `Source0: kaula-<ver>.tar.gz` 并跑 `%setup -q`，但脚本从未生成该源码包，
  `rpmbuild` 报 `No such file or directory ... (%prep)`。本包是"CI 已构建产物"
  的二进制包，故移除 Source0/`%prep`/`%setup`，并把 `-ba` 改 `-bb`（不再打 SRPM）。
  另修 `%files` 里 `/usr/local/bin/kaula` 与实际创建的符号链接名 `kaulac` 不符。
- **macOS 构建失败：`_SC_NPROCESSORS_ONLN` 未声明**（`kaula_conc.c` 用了
  `sysconf` 但没包含 `<unistd.h>`；Linux 由 pthread.h 间接带入，macOS 不会）。
- **Windows 打不出 NSIS 安装包**：`choco install nsis` 只写机器级 PATH，
  后续步骤不继承，`makensis` 报 "The term 'makensis' is not recognized"。
  现在把 NSIS 目录追加进 `GITHUB_PATH`，并在调用处加 PATH 兜底。
- **NSIS 脚本 `PRODUCT_VERSION already defined`**：脚本内 `!define PRODUCT_VERSION`
  与命令行 `/DPRODUCT_VERSION=` 冲突，makensis 直接中止。脚本改为 `!ifndef` 兜底，
  并由 CI 传齐四个版本宏（MAJOR/MINOR/PATCH 之前根本没传，
  `VIProductVersion` 会填成未展开的占位串）。
- **NSIS 脚本依赖不存在的 EnVar 插件**：`EnVar::AddValue` 在 choco 装的 NSIS 里
  没有，makensis 报 "Plugin not found" 并中止。改为注册表直写 PATH
  （`WriteRegExpandStr` + `WM_SETTINGCHANGE` 广播），零插件依赖；卸载侧不再改 PATH，
  留一条指向已删目录的条目（Windows 会跳过），风险远低于写坏整个 PATH。
- **`.rpm` 的 `%install` 路径写错**：`std/src/scripts/docs/tools/README/LICENSE`
  都写成 `%{_topdir}/X`，实际文件在 `%{_topdir}/BUILD/X`，`cp: cannot stat` 失败。
- **macOS `toolkit_build.py` 用 `-std=c11` 编译运行时失败**：严格 ANSI 方言下
  clang 定义 `__STRICT_ANSI__`，Darwin 头文件随即用 `_ANSI_SOURCE` 把
  `_SC_NPROCESSORS_ONLN` 等 POSIX 符号藏起来（Linux 头文件不这样，所以只有
  macOS 挂）。Darwin 改用 `gnu11`；`kaula_conc.c` 另加 `sysctlbyname("hw.ncpu")`
  兜底，并补上缺失的 `<unistd.h>` / `<sys/sysctl.h>`。
- **PCH 长期未生效，且一开就全量报错（两处叠加）**：
  - **`-I` 猜测 clang 自动命中 `.gch` 不成立**：gch 自动查找要求文件名与
    `#include` 字面量严格对应，而 `kaula.h.gch` 在 `std-objects/` 下、源码写的是
    `#include "kaula.h"`，clang 根本不去那里找。改为显式 `-include-pch`，
    且必须插在输入 `-` **之前**（放在输入之后会被当成追加输入，
    报 `fatal error: '-pch <path>' file not found`）。
  - **PCH 模板与编译命令的语义选项不一致**：生成 gch 时漏了
    `-fwrapv` / `-fno-strict-aliasing`，一旦真的启用，每个 TU 都报
    `signed integer overflow handling differs in PCH file vs. current file`。
    补齐后仍不够——缓存失效只看 `kaula.h` 的 mtime，改 `-D`/加 `-fwrapv`
    而 `.h` 没动时旧 gch 仍被判定可用。现把编译器路径、优化级、
    `poolCapacity`、debug、全部 `-I` 目录算进 gch 文件名（sha256 前 6 字节），
    键变了就是新文件。生成失败或 gch 过旧时静默回退正常头文件解析。
- **CONC 长时压测下的两处内存泄漏（`service3` 基准定位，合计 ≈240 B/请求）**：
  - **IoDriver `io_take_fd` 命中节点不释放**（`src/concurrency/kaula_conc_iodriver.c`）：
    命中分支从桶链表摘下节点后只取走 `p->task`，节点内存既不 `free`
    也无引用 —— 每次 IO 完成泄漏一个 `KaulaIoPending`（32 B，
    glibc 实际 chunk 48 B）。100 连接闭环实测 **49.2 B/req**，
    90s / 490 万请求 → RSS +236 MB，零回收。
    修复后 `libc_uord` 3.3 MB → **225,952 B 恒定**（零增长）。
    详见 `test/bench/service3/KBUG_IODRIVER_TAKE_FD_PENDING_LEAK.md`。
  - **codegen：`kmm_v4_free` 是 no-op + 用户 free 误抑制 survivor 回收 +
    conc 守卫死分配**（`compiler/internal/codegen/`）：三处叠加导致
    `conc fn` 循环体内的 KMM 分配在每次 resume 泄漏一个幸存槽。
    另补 `generateConcReturn` 缺失的 per-object survivor 回收
    （跨挂起点存活的缓冲区按连接泄漏 8192+64 B）。
    修复后生成代码死分配 0 处、`unknown origin` 0 处；
    实测 **184.3 B/req → 0.000 B/req**。
    详见 `test/bench/service3/KBUG_KMM_FREE_NOOP_SURVIVOR_LEAK.md`。
  - **端到端验证**：Kaula 服务 `rss_per_req_b` 由 **49.23 降至 0.08**，
    阶梯压测 120/240/360s（6.5M / 13.3M / **19.9M 请求**）ΔRSS 恒为
    **0.0 MB**，TPS 无退化（≈55.3k）。
  - **回归锁**：`test/concurrency/test_iodriver.c` 新增
    `test_io_completion_no_pending_leak`；`compiler/internal/codegen/`
    新增 `kmm_free_noop_survivor_test.go`（3 个用例，`git stash` 回退
    修复后全部 FAIL，确认为真实回归锁）。
- **`std.regex` 引擎此前不可用（4 处）**：
  - **量词死循环**：`parse_quantifier` 把 `*` 的 `SPLIT` 发射在 body **之后**，
    body 消费失败后跳过分支根本走不到，`a+b` / `a*b` / `[a-c]+` 及
    `regex_replace` 全部挂死。
  - **锚点失效**：`^` / `$` 编译成 `out` 为 NULL 的 `NFA_SPLIT`，等于什么都没匹配；
    `^ab` 对 `"xab"` 会误报命中。
  - **`types` 未登记**：`stdlib.json` 里 `std.regex` 没有 `types` 段，
    `Regex*` / `RegexMatch*` 是未知类型，Kaula 侧连变量都声明不出来。
    同问题也存在于 `std.string`——其 `split` 返回 `String*`，但 `String`
    未登记，那个 API 同样调不通。两处均已补 `types`。
  - **`match` 撞保留字**：`std.regex.match(...)` 被解析成 match 表达式而非函数调用，
    生成的 C 是 `check(std.regex, switch (re) {}, ...)`。Kaula 侧改用
    `std.regex.full_match(...)`。
- **构建阻断：Linux/clang 下运行时编不出来（2 处）**：
  - `kaula_conc_epoch.c`：`g_deferred_lock` 声明成 `_Atomic(uint32_t)` 却用
    `__atomic_*` 内置访问，clang 判「atomic 操作的地址必须指向整型/指针」直接报错。
    改普通 `uint32_t`（与所用内置保持一致），语义不变。
  - `kaula_conc_worker.c`：v1.2.1 把 `do_io` 下沉到 Worker 后漏了
    `kaula_conc_io_backend.h`，`kaula_iodriver_do_io` 成隐式声明（C99 起非法）。
- **spawn 常量特化在 Linux 上确定性编译失败**：`specializeSpawnConsts` 把
  特化版形参列表清空（`clone.Params = nil`），但 spawn 调用点仍按原签名传实参、
  emitter 也仍从 AST 的 `Params` 构造 —— shim 定义成 `(void)`、
  Frame 少了参数字段，clang 报 `too many arguments to function call, expected 0, have 1`。
  只要 `spawn` 的实参全是字面量就必现（`test_for_range_suspend.kl` 的
  `spawn loop_nested(5)`）。改为保留形参列表、只把常量代入函数体。
- **coercion shim 前置声明的空参写法**：`f()` 在 C 里是「参数未指定」而非「无参」，
  声明写 `()` 会让实参个数错误推迟到定义处才报。空参改写成 `(void)`。
- **链接 / 公开 API**：补齐 `tree_create/destroy/set_root/add_node/get_node`、
  `prefix_system_create/destroy/enter/leave` 的 thin wrapper，转发到既有内部实现；
  修复 tree/prefix 递归释放泄漏、NULL 检查、`strtok` 改 `strtok_r`。
- **跨归档 duplicate symbol**：`std/container` 的 `priority_create/destroy` 改内部 static，
  公开实现保留在 `src/queue.c`。
- **公开头 C++ 兼容**：所有安装公开头加 `extern "C"` 包裹。
- **B4**：`kaula_runtime_apply_defaults(NULL)` 不再 `memset(NULL)`；const 配置拷局部再填默认值。
- **B5**：`kaula_task_fail` 改与 `complete` 对称的 CAS，杜绝 complete+fail 并发导致
  `active_task_count` 下溢、背压误触发、await 永久挂起。
- **B6**：`fast_alloc`/`fast_calloc` 失败判空并回滚返回 NULL。
- **B7/H4**：`Task.func` 签名统一为 `void(*)(void*)`，删除返回类型不同的函数指针强转；
  `batch_add` priority clamp；修空队列误判；补 NULL 检查。
- **H13**：IoDriver 定时器 `malloc` 失败改为标记任务 `-ENOMEM` 并恢复 READY，不再静默挂起。
- **Task 池高水位收缩**：非 worker 线程 spawn、任务由 worker 完成后归还 worker 独占池，
  原实现池只增不减导致长跑 RSS 线性上涨直至 OOM；归还时超水位（默认 256/worker，
  环境变量 `KAULA_TASK_POOL_HIGH_WATER` 可配）则彻底回收（销毁 `done_event` + survivor_free）。
- **投递丢任务竞态（F1）**：注入队列 pop 竞态移除 relaxed store；外部线程不写 Worker 本地队列。
- **spawn 先置 READY 再投递**：否则覆盖 DONE 致 await 永久挂死；shutdown 先等监控线程退出。
- **Block Lane 抢名额 CAS 重试到成功**；Handle 复制路径传播类型登记，修漏 release 与 await 悬垂读。
- **POSIX/Linux 首次实编实跑**：`_GNU_SOURCE` 暴露 `MAP_ANONYMOUS`、栈尺寸链接标志平台自适应等。
- **KMM 内存安全**：paged free 小块不入池避免 Treiber 节点越界写；别名感知 liveness 提前释放，
  修 use-after-free 与 double-free。
- **`kaulac fmt` 静默破坏源文件（6 类，共12 处修复）**：
  - **未覆盖 AST 节点被替换成注释占位**：`formatExpression` 的 default 分支对
    `SpawnExpression`/`AwaitExpression`/数组字面量/条件表达式/括号表达式等一律输出
    `/* unknown expression: %T */`。首次格式化把 `Handle h = spawn f()` 变成注释、
    抹掉并发语义；二次格式化再把注释当 token 重解析，散成乱码，源码彻底不可用。
    已补齐7 个表达式分支，并把 `await` 按仓库真实语法输出为**后缀**形式
    `handle.await`（`parseAwaitExpressionIterative` 只在前缀位置构造节点，
    但现存代码全部写作后缀，输出前缀会在 `hs[i].await` 这类下标句柄上丢语句）。
    全仓 `/* unknown expression` 占位数 **119 → 0**。
  - **lexer 遇到无法识别的字节死循环**：`Next()` 的 default 分支报错后 `continue`
    却不推进 `l.pos`，于是在同一字节上无限吐空 token。孤立高位字节（`\x97`）即可触发，
    1 行输入产出 20000 行空白。已改为报错后推进位置。
  - **UTF-8 多字节标识符被拦腰截断**：`scanIdentifier`用
    `unicode.IsLetter(rune(byte))` 逐字节判断，而 `rune(0xE5)` 是字母 'å'、
    `rune(0x9D)` 是控制字符，于是中文标识符在多字节序列中间被切断。
    改为 `utf8.DecodeRuneInString` 按码点解码；`Next()` 中恒真条件
    `char >= 0x80 && (... || char >= 0x80)`（永真，导致任意高位字节都被当标识符首字符）
    一并修正。
  - **块注释 `/* */` 完全不被识别**：`skipComment()` 只认 `//` 与 `#`，
    块注释被拆成「除号 + 星号 + 内容」重新解析，含中文时连锁失败并触发上面的死循环。
    已支持块注释（跨行、含中文、未闭合时报错定位到开启行）。
  - **一元运算符丢括号（语义静默改变）**：`formatUnaryExpression` 无条件输出
    `op + 操作数`，`!(5 < 3)` 被写成 `!5 < 3`，重新解析变成 `(!5) < 3`——
    语义从「5 不小于 3」(false) 变成「-5 小于 3」(true)，**条件恒真**，
    `test/stress_numeric.kl` 的断言全部失效但测试框架报绿。
    已按「操作数是否原子表达式」补括号，`-(a+b)`→`-(a + b)`、`!ready()` 保持原样。
  - **泛型类型参数被写成方括号**：`fn identity<T>` 被格式化成 `fn identity[T]`，
    `[T]` 会被重新解析成「表达式下标」，泛型语义丢失、编译报 4 个 Semantic Error。
    已统一用 `<T>`（`writeTypeParams`）。
- **`kaulac fmt` 护栏补全（fail-fast，不做静默降级）**：
  - **`--write` 静默不落盘**：fmt 参数预扫描按「下一个 token 是否 `-` 开头」划边界，
    排在文件名之后的旗标被整段漏掉——`kaulac fmt file x.kl --write` 与
    `kaulac fmt file --write x.kl` **两种写法都只打印不落盘**，且无任何提示。
    改为按 fmt 子命令关键字（`file`/`stdin`/`check`）划边界。
  - **解析错误仍被格式化**：`kaulafmt` 迁移到 `kaulac fmt` 时漏抄了
    `if p.HasErrors() { exit(1) }`，语法错误文件仍走完格式化并输出——
    而 parser 的错误恢复会产出畸形 AST。已补回该护栏，
    `fmt file`/`fmt stdin`/`fmt check` 三条路径全部覆盖。
  - **import 可解析性检查被误当语法检查**：该检查依赖**运行环境**
    （工作目录、stdlib 清单、`kaula.json`），与源码语法无关。
    formatter 硬编码 `SetFile("<fmt>")` 导致 `filepath.Dir` = `.`，
    换个目录执行 fmt 就会把合法import 判成「导入的模块不存在」并拒绝格式化。
    parser 新增 `SetSkipImportCheck`，formatter 侧显式跳过。
  - **词法错误收集器与语法错误收集器分离**：lexer 与 parser 各持一个独立收集器，
    「未闭合块注释」「无法识别的字节」只进 lexer 侧。已一并采集。
  - **`fmt check` 永久误报**：`--write` 落盘时写 `formatted+"\n"`，
    而 check拿 `formatted` 比对，于是经`--write` 处理过的文件永远报「未格式化」。
    比对改为同一规范形。
- **格式化器丢失语言修饰符与错误传播语义（3 处）**：
  - `conc fn` 的 `conc`、`pub fn` 的 `pub` 全部丢失，并发函数与导出可见性被静默改写；
  - `export fn` 被输出成 `pub export fn`（parser 对 `export fn` 同时置
    `IsExported` 与 `IsPublic`，两者都输出就得到 parser 不接受的组合，
    二次解析失败并把函数体降级成垃圾）；
  - 泛型函数被误加 `export`（`stmt.Generic` 的含义是「是否泛型函数」，
    早期实现错用它当导出标志）；
  - `x := f()` 的错误传播赋值被写成 `auto x = ...`（parser 对 `:=` 同时置
    `IsAuto` 与 `IsTryAssign`），`:=` 语义与类型推断来源一并丢失。
- **新增回归测试（4 个文件、40+ 用例）**：`lexer/comment_test.go`（注释三形态、
  UTF-8 截断、死循环）、`formatter/new_syntax_test.go`（spawn/await/修饰符/
  `:=`/一元括号/幂等）、`formatter/guard_test.go`（解析错误、unknown 护栏、
  输出爆炸上限）、`kaulac/fmtargs_test.go`（`--write` 参数边界）。
- **验证结论**：全仓 114 个 `.kl` 文件格式化 114/114 成功、unknown 占位 0、
  解析错误 0；与基线逐文件A/B 对照中 **19 个此前被破坏的文件（15 个concurrency +
  `stress_concurrent_spawn` / `stress_numeric` / `try_assign`）由 BREAK 转OK，
  零反向回归**；`run_tests.py --quick` 基线与修复版均为 76/90 且失败集合逐项一致
  （`error_handling`/`probe_err`/`probe_panic`/`stdlib_async_safety`/
  `stdlib_parallel_safety`/`stress_option`/`stress_panic`，均为既存失败）。

### Changed
- **格式化入口统一为 `kaulac fmt`，移除独立 `kaulafmt` 二进制（BREAKING）**：
  `compiler/cmd/kaulafmt/` 与 `kaulac fmt` 是同一份格式化逻辑的两份拷贝
  （除构造函数名与少数 API 包装外逐行一致），长期存在改动不同步的漂移风险。
  现删除重复实现，`kaulac fmt` 成为唯一入口。
  迁移：`kaulafmt -w f.kl` → `kaulac fmt file f.kl --write`；
  `kaulafmt f.kl` → `kaulac fmt file f.kl`；
  新增 `kaulac fmt check f.kl`（校验）与 `kaulac fmt stdin`（stdin 管道）。
  已在仓库全部 99 个可解析 `.kl` 文件上验证：新旧入口输出**逐字节一致**，零行为变更。
- **CONC 术语正式定义与统一**：CONC = Continuation-Oriented Native Co-runtime。
- **文档重构**：`concurrency-kernel.md` 改名 `core-runtime.md`，重写为"并发内核与 KMM V4"。
- `for` 语句统一为 `for x in range(...)`，移除 C 风格三段式 for。
- 删除不可调用的 `std.prefix` 模块；`c::` 命名空间改编译器自动推断。
- 公开 `--version` 不再输出 codename 后缀（codename 固定为 `kaula`，不进入版本串）。
- CI：Linux job 由 advisory 转 blocking，接入 `go test ./...`、C 内核 27 用例、
  freestanding L1–L6；拆分重复 `--target`；修复 `--install-dir` 漏更新 `hash_dir`。
- **CI：tag 与 Release 展示的版本号改为取自构建脚本生成的版本文件
  `compiler/version.json`**（`scripts/version.py --from-file`）。
  此前 `actions/checkout` 默认浅克隆（`fetch-depth: 1`）使提交数恒为 1，
  `PATCH = 1 − 440` 被钳位为 0，版本号静默退化成 `v1.1.0`，Release 标题甚至出现
  版本号为空的「Kaula」。修复：三个工作流全部改为 `fetch-depth: 0`；
  tag / Release 一律用 `--from-file` 读版本文件；`release.yml` 新增
  「tag 名 ≠ 版本文件版本即报错终止」的一致性校验；`version.py` 在浅克隆下告警，
  且 `--from-file` 在版本文件缺失/损坏/缺字段时硬失败退出 1。
  打 tag 改为附注 tag，并做幂等保护（同提交跳过、异提交拒绝移动）。
- **CI：auto-tag 打完 tag 后显式触发 `release.yml`**。用 `GITHUB_TOKEN` 推送的 tag
  不会触发 push 事件工作流（GitHub 防递归机制），此前打完 tag 不会自动出 Release；
  现增加 `Trigger release workflow` 步骤（可选 `skip_release` 只打 tag）。

### Deprecated
- `fast_free`：`fast_allocator` 为 bump 分配器不支持逐个释放，`fast_free` 当前为 no-op，
  仅保留符号兼容；内存经 `fast_allocator_reset()` 批量回收。

### Known issues
- F11：`conc=10000` 下仍有低频死锁，成因未定。
- F13：kl 双形态 spawn 在 Windows 上确定性堆损坏。
- `struct KaulaTask` 完整定义仍暴露于安装头，已标注为内部/非稳定 ABI；真正的不透明化推迟到 v1.2。
- LSan 在短生命周期 C 内核测试二进制退出时报 128–320B pthread 描述符小泄漏：测试进程未调用
  `kaula_runtime_shutdown` 即退出，属进程退出 teardown 的良性残留（OS 回收全部资源），非运行期泄漏。
