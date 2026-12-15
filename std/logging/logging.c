/* std/logging/logging.c —— Bug4 修复：std.logging 从空桩到可用实现。
 *
 * 历史：logging.c 是 0 字节空文件，stdlib.json 只登记了 LogLevel 等类型，
 * 语言层 import 成功但无任何可调用函数（docs/known-limitations.md §2）。
 * 本实现补齐 logging.h 声明的全部函数，分配走 KMM，随作用域回收。
 *
 * 行为约定：
 *   - 过滤：level < min_level 的记录直接丢弃（含 time 格式化开销）；
 *   - 格式：[时间] [级别] [模块] 消息 (file:line)，级别列宽 5 对齐；
 *   - 配色：ANSI，仅 console 路径且 color_output 开启时；
 *   - 文件：追加模式，logger_set_file 时打开、写后即刷；
 *   - 线程安全：单写者假设（见头文件注释）。
 */
#include "logging.h"
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

/* ANSI 级别配色（console + color_output 时使用） */
static const char* level_color(LogLevel level) {
    switch (level) {
    case LOG_LEVEL_DEBUG: return "\x1b[90m";  /* 亮灰 */
    case LOG_LEVEL_INFO:  return "\x1b[32m";  /* 绿 */
    case LOG_LEVEL_WARN:  return "\x1b[33m";  /* 黄 */
    case LOG_LEVEL_ERROR: return "\x1b[31m";  /* 红 */
    case LOG_LEVEL_FATAL: return "\x1b[35m";  /* 品红 */
    default:              return "\x1b[0m";
    }
}

static const char* level_reset(void) {
    return "\x1b[0m";
}

/* 本地时间字符串，格式 "%Y-%m-%d %H:%M:%S"；失败回退空串。 */
static void format_timestamp(i64 ts_ms, char* out, size_t out_size) {
    out[0] = '\0';
    time_t secs = (time_t)(ts_ms / 1000);
    struct tm tmv;
#if defined(_WIN32)
    if (localtime_s(&tmv, &secs) != 0) return;
#else
    if (localtime_r(&secs, &tmv) == NULL) return;
#endif
    strftime(out, out_size, "%Y-%m-%d %H:%M:%S", &tmv);
}

Logger* logger_create(void) {
    Logger* logger = (Logger*)kmm_v4_malloc(sizeof(Logger));
    if (!logger) return NULL;
    logger->min_level = LOG_LEVEL_INFO;
    logger->log_file[0] = '\0';
    logger->file_handle = NULL;
    logger->console_output = 1;
    logger->file_output = 0;
    logger->color_output = 0;
    return logger;
}

void logger_destroy(Logger* logger) {
    if (!logger) return;
    if (logger->file_handle) {
        fclose(logger->file_handle);
        logger->file_handle = NULL;
    }
    kmm_v4_free(logger);
}

void logger_set_level(Logger* logger, LogLevel level) {
    if (!logger) return;
    if (level < LOG_LEVEL_DEBUG || level > LOG_LEVEL_FATAL) return;
    logger->min_level = level;
}

void logger_set_file(Logger* logger, const char* path) {
    if (!logger || !path || !path[0]) return;
    if (logger->file_handle) {
        fclose(logger->file_handle);
        logger->file_handle = NULL;
    }
    size_t n = strlen(path);
    if (n >= sizeof(logger->log_file)) n = sizeof(logger->log_file) - 1;
    memcpy(logger->log_file, path, n);
    logger->log_file[n] = '\0';
    logger->file_handle = fopen(logger->log_file, "a");
    logger->file_output = (logger->file_handle != NULL);
}

void logger_enable_console(Logger* logger, bool_t enable) {
    if (logger) logger->console_output = enable ? 1 : 0;
}

void logger_enable_file(Logger* logger, bool_t enable) {
    if (!logger) return;
    logger->file_output = enable ? 1 : 0;
    if (enable && !logger->file_handle && logger->log_file[0]) {
        logger->file_handle = fopen(logger->log_file, "a");
        logger->file_output = (logger->file_handle != NULL);
    }
}

void logger_enable_color(Logger* logger, bool_t enable) {
    if (logger) logger->color_output = enable ? 1 : 0;
}

static void logger_write(Logger* logger, LogLevel level, const char* module,
                         const char* file, int line, const char* message) {
    if (!logger || !message) return;
    if (level < logger->min_level || level > LOG_LEVEL_FATAL) return;

    char ts[32];
    format_timestamp(time_now_ms(), ts, sizeof(ts));
    const char* lvl = log_level_to_string(level);
    const char* mod = (module && module[0]) ? module : "app";

    /* console 路径 */
    if (logger->console_output) {
        FILE* out = stderr;
        if (logger->color_output) {
            if (file && file[0]) {
                fprintf(out, "%s[%s] [%-5s] [%s] %s (%s:%d)%s\n",
                        level_color(level), ts, lvl, mod, message, file, line,
                        level_reset());
            } else {
                fprintf(out, "%s[%s] [%-5s] [%s] %s%s\n",
                        level_color(level), ts, lvl, mod, message, level_reset());
            }
        } else {
            if (file && file[0]) {
                fprintf(out, "[%s] [%-5s] [%s] %s (%s:%d)\n",
                        ts, lvl, mod, message, file, line);
            } else {
                fprintf(out, "[%s] [%-5s] [%s] %s\n", ts, lvl, mod, message);
            }
        }
        fflush(out);
    }

    /* 文件路径（无配色） */
    if (logger->file_output && logger->file_handle) {
        if (file && file[0]) {
            fprintf(logger->file_handle, "[%s] [%-5s] [%s] %s (%s:%d)\n",
                    ts, lvl, mod, message, file, line);
        } else {
            fprintf(logger->file_handle, "[%s] [%-5s] [%s] %s\n",
                    ts, lvl, mod, message);
        }
        fflush(logger->file_handle);
    }
}

void logger_log_at(Logger* logger, LogLevel level, const char* module,
                   const char* file, int line, const char* message) {
    logger_write(logger, level, module, file, line, message);
}

void logger_log(Logger* logger, LogLevel level, const char* module,
                const char* message) {
    logger_write(logger, level, module, NULL, 0, message);
}

void logger_debug(Logger* logger, const char* module, const char* message) {
    logger_write(logger, LOG_LEVEL_DEBUG, module, NULL, 0, message);
}

void logger_info(Logger* logger, const char* module, const char* message) {
    logger_write(logger, LOG_LEVEL_INFO, module, NULL, 0, message);
}

void logger_warn(Logger* logger, const char* module, const char* message) {
    logger_write(logger, LOG_LEVEL_WARN, module, NULL, 0, message);
}

void logger_error(Logger* logger, const char* module, const char* message) {
    logger_write(logger, LOG_LEVEL_ERROR, module, NULL, 0, message);
}

void logger_fatal(Logger* logger, const char* module, const char* message) {
    logger_write(logger, LOG_LEVEL_FATAL, module, NULL, 0, message);
}

const char* log_level_to_string(LogLevel level) {
    switch (level) {
    case LOG_LEVEL_DEBUG: return "DEBUG";
    case LOG_LEVEL_INFO:  return "INFO";
    case LOG_LEVEL_WARN:  return "WARN";
    case LOG_LEVEL_ERROR: return "ERROR";
    case LOG_LEVEL_FATAL: return "FATAL";
    default:              return "INFO";
    }
}

LogLevel log_level_from_string(const char* str) {
    if (!str || !str[0]) return LOG_LEVEL_INFO;
    if (strcmp(str, "DEBUG") == 0) return LOG_LEVEL_DEBUG;
    if (strcmp(str, "INFO") == 0)  return LOG_LEVEL_INFO;
    if (strcmp(str, "WARN") == 0)  return LOG_LEVEL_WARN;
    if (strcmp(str, "ERROR") == 0) return LOG_LEVEL_ERROR;
    if (strcmp(str, "FATAL") == 0) return LOG_LEVEL_FATAL;
    return LOG_LEVEL_INFO;
}

/* 全局默认 logger（非线程安全：init/shutdown 与获取需在同一阶段完成） */
static Logger* g_global_logger = NULL;

Logger* log_global_logger(void) {
    if (!g_global_logger) {
        g_global_logger = logger_create();
    }
    return g_global_logger;
}

void log_init(void) {
    if (g_global_logger) return; /* 幂等：重复 init 不重建 */
    g_global_logger = logger_create();
}

void log_shutdown(void) {
    if (g_global_logger) {
        logger_destroy(g_global_logger);
        g_global_logger = NULL;
    }
}
