#include "math.h"
#include <stdlib.h>

f64 math_modf(f64 x, f64* int_part) {
    return modf(x, int_part);
}

// 随机数函数（依赖 rand()/srand() 的内部状态，无法内联）
void math_srand(unsigned int seed) {
    srand(seed);
}

int math_rand() {
    return rand();
}

f64 math_randf() {
    return (f64)rand() / RAND_MAX;
}

f64 math_rand_range(f64 min, f64 max) {
    return min + (max - min) * math_randf();
}
