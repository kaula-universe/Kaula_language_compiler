#include "args.h"
#include <errno.h>
#include <limits.h>
#include <stdlib.h>

static int32_t g_kaula_args_argc = 0;
static char** g_kaula_args_argv = NULL;

void kaula_args_init(int argc, char** argv) {
    g_kaula_args_argc = argc > 0 ? argc : 0;
    g_kaula_args_argv = (argc > 0) ? argv : NULL;
}

int64_t kaula_args_count(void) {
    return (int64_t)g_kaula_args_argc;
}

String kaula_args_get(int32_t index) {
    if (index < 0 || index >= g_kaula_args_argc || !g_kaula_args_argv) {
        return STRING_EMPTY;
    }
    const char* arg = g_kaula_args_argv[index];
    if (!arg) {
        return STRING_EMPTY;
    }
    // 拷贝而非借用：argv 内存不属于 KMM，返回值要参与作用域回收。
    return string_create(arg);
}

int64_t kaula_args_get_i64(int32_t index, int64_t fallback) {
    if (index < 0 || index >= g_kaula_args_argc || !g_kaula_args_argv) {
        return fallback;
    }
    const char* arg = g_kaula_args_argv[index];
    if (!arg) {
        return fallback;
    }
    // 严格十进制：拒绝空串、前后空白、尾随垃圾与溢出。
    char c = arg[0];
    if (c != '+' && c != '-' && (c < '0' || c > '9')) {
        return fallback;
    }
    errno = 0;
    char* end = NULL;
    long long value = strtoll(arg, &end, 10);
    if (errno == ERANGE || end == arg || *end != '\0') {
        return fallback;
    }
    return (int64_t)value;
}
