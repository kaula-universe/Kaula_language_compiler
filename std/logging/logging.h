#ifndef STD_LOGGING_LOGGING_H
#define STD_LOGGING_LOGGING_H

#include "../base/types.h"
#include "../string/string.h"
#include "../time/time.h"
#include <stdio.h>

/* 日志级别（顺序即严重度：数值越大越严重，过滤按 min_level <= level 放行） */
typedef enum {
    LOG_LEVEL_DEBUG = 0,
    LOG_LEVEL_INFO = 1,
    LOG_LEVEL_WARN = 2,
    LOG_LEVEL_ERROR = 3,
    LOG_LEVEL_FATAL = 4
} LogLevel;

typedef struct {
    LogLevel level;
    String module;
    String file;
    int line;
    String message;
    i64 timestamp;
} LogEntry;

/*
 * Logger：日志器。
 *
 * == 设计取舍（Bug4 修复：std.logging 从空桩到可用实现）==
 *   - 定长签名，无 varargs：Kaula 前端无法调用 C 变参函数
 *     （docs/known-limitations.md §1），头文件历史上声明的 `...` 形态
 *     从未可用；定长 message 由调用方用 std.string 拼接。
 *   - 模块名/文件名/消息一律 const char*（与 std.fs 同口径，Kaula String
 *     实参自动经 string_cdata 转换）。
 *   - 分配走 KMM（kmm_v4_malloc / kmm_v4_free），随作用域回收。
 *   - 非线程安全：单写者假设（与 std.task 的 LightTaskQueue 同级约束）；
 *     多线程写入请各自持有独立 Logger 或外部分批。
 */
typedef struct {
    LogLevel min_level;        /* 低于该级别的日志被丢弃 */
    char log_file[512];        /* 文件输出路径（enable_file 时使用） */
    FILE* file_handle;         /* 追加模式句柄；NULL = 未打开 */
    bool_t console_output;     /* 是否输出到 stderr */
    bool_t file_output;        /* 是否输出到文件 */
    bool_t color_output;       /* 是否使用 ANSI 级别配色（仅 console） */
} Logger;

/* 生命周期 */
extern Logger* logger_create(void);
extern void logger_destroy(Logger* logger);

/* 配置 */
extern void logger_set_level(Logger* logger, LogLevel level);
extern void logger_set_file(Logger* logger, const char* path);
extern void logger_enable_console(Logger* logger, bool_t enable);
extern void logger_enable_file(Logger* logger, bool_t enable);
extern void logger_enable_color(Logger* logger, bool_t enable);

/* 输出。logger_log_at 附带来源位置（file:line）；logger_log 是简写形式。 */
extern void logger_log_at(Logger* logger, LogLevel level, const char* module,
                          const char* file, int line, const char* message);
extern void logger_log(Logger* logger, LogLevel level, const char* module,
                       const char* message);
extern void logger_debug(Logger* logger, const char* module, const char* message);
extern void logger_info(Logger* logger, const char* module, const char* message);
extern void logger_warn(Logger* logger, const char* module, const char* message);
extern void logger_error(Logger* logger, const char* module, const char* message);
extern void logger_fatal(Logger* logger, const char* module, const char* message);

/* 级别 <-> 字符串（"DEBUG"/"INFO"/"WARN"/"ERROR"/"FATAL"）。
 * to_string 返回静态字符串（零拷贝视图）；from_string 未知输入回退 LOG_LEVEL_INFO。 */
extern const char* log_level_to_string(LogLevel level);
extern LogLevel log_level_from_string(const char* str);

/* 全局默认 logger：log_init 创建（console、INFO 级）；
 * log_global_logger 惰性创建；log_shutdown 销毁并置空。 */
extern Logger* log_global_logger(void);
extern void log_init(void);
extern void log_shutdown(void);

#endif /* STD_LOGGING_LOGGING_H */
