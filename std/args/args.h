#ifndef STD_ARGS_ARGS_H
#define STD_ARGS_ARGS_H

#include "../base/types.h"
#include "../string/string.h"

// 命令行参数访问（由生成的 main 在进程入口自动调用 kaula_args_init 初始化）。
//
// 索引语义与 C 的 argv 一致：
//   index = 0   → 程序名 argv[0]
//   index = 1..kaula_args_count()-1 → 用户传入的位置参数
//
// 未在 main 入口（如测试 runner、库模式）时 kaula_args_count() 返回 0，
// kaula_args_get() 返回空串，kaula_args_get_i64() 返回 fallback。
void    kaula_args_init(int argc, char** argv);
int64_t kaula_args_count(void);

// 取第 index 个参数（拷贝为独立的 Kaula String，由 KMM 作用域管理）。
// 越界、未初始化或 argv[index] 为 NULL 时返回空串。
String  kaula_args_get(int32_t index);

// 取第 index 个参数并按十进制解析为 i64。
// 越界、空串、非数字、含尾随字符或超出 i64 范围时返回 fallback。
int64_t kaula_args_get_i64(int32_t index, int64_t fallback);

#endif /* STD_ARGS_ARGS_H */
