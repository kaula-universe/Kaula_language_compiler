package sema

import (
	"strings"
	"testing"

	"kaula/internal/errors"
)

// 泛型嵌套类型替换：泛型函数的形参/返回类型里若含「泛型类型构造器 + 类型
// 参数」（如 Pair<T>、Vec<T>），调用点的显式类型实参必须递归替换进去。
// 此前 sema 只对裸 T 形参放行（isTypeParameterName 分支），Pair<T> 与
// Pair<i32> 被判不等，导致 fn swap<T>(p: Pair<T>) 这类签名完全无法使用
// —— 直接卡死容器（Vec<T>/LinkedList<T>/HashMap<K,V>）自举。

// hasSemanticError 错误列表中是否含指定错误码。
func hasSemanticError(ec *errors.ErrorCollector, code string) bool {
	for _, e := range ec.Errors() {
		if strings.Contains(e.Code, code) {
			return true
		}
	}
	return false
}

// TestGenericNested_StructParamAndReturn 泛型 struct 作形参与返回值：
// swap<T>(Pair<T>) 传 Pair<i32>、返回 Pair<i32> 均不得报类型错。
func TestGenericNested_StructParamAndReturn(t *testing.T) {
	src := "struct Pair<T> {\n" +
		"    first: T,\n" +
		"    second: T\n" +
		"}\n" +
		"fn swap<T>(p: Pair<T>) Pair<T> {\n" +
		"    T tmp = p.first\n" +
		"    p.first = p.second\n" +
		"    p.second = tmp\n" +
		"    return p\n" +
		"}\n" +
		"fn main() {\n" +
		"    Pair<i32> p\n" +
		"    p.first = 1\n" +
		"    p.second = 2\n" +
		"    p = swap<i32>(p)\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if hasSemanticError(ec, "arg_type_mismatch") {
		t.Fatalf("泛型 struct 形参应经类型实参替换后匹配，误报 arg_type_mismatch：%+v", ec.Errors())
	}
	if hasSemanticError(ec, "assign_type_mismatch") {
		t.Fatalf("泛型 struct 返回类型应替换后匹配，误报 assign_type_mismatch：%+v", ec.Errors())
	}
}

// TestGenericNested_MultiParam 多类型参数：HashMap<K,V> 里 K、V 均需替换。
func TestGenericNested_MultiParam(t *testing.T) {
	src := "struct Entry<K, V> {\n" +
		"    key: K,\n" +
		"    val: V\n" +
		"}\n" +
		"fn make_entry<K, V>(k: K, v: V) Entry<K, V> {\n" +
		"    Entry<K, V> e\n" +
		"    e.key = k\n" +
		"    e.val = v\n" +
		"    return e\n" +
		"}\n" +
		"fn main() {\n" +
		"    Entry<string, i32> e = make_entry<string, i32>(\"k\", 42)\n" +
		"    std.io.println(e.key, e.val)\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if hasSemanticError(ec, "arg_type_mismatch") {
		t.Fatalf("多类型参数形参应全部替换，误报 arg_type_mismatch：%+v", ec.Errors())
	}
	if hasSemanticError(ec, "assign_type_mismatch") {
		t.Fatalf("多类型参数返回类型应全部替换，误报 assign_type_mismatch：%+v", ec.Errors())
	}
}

// TestGenericNested_PointerParam 泛型指针：Vec<T> 的 data 字段为 T*，形参
// T* 也应替换为 i32*，索引写入不得报类型错。
func TestGenericNested_PointerParam(t *testing.T) {
	src := "fn write_slot<T>(p: T*, x: T) {\n" +
		"    p[0] = x\n" +
		"}\n" +
		"fn main() {\n" +
		"    i32* arr = as<i32*>(std.memory.kmm5_alloc(16))\n" +
		"    write_slot<i32>(arr, 9)\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if hasSemanticError(ec, "arg_type_mismatch") {
		t.Fatalf("泛型指针形参应替换为 i32*，误报 arg_type_mismatch：%+v", ec.Errors())
	}
}

// TestGenericNested_WrongTypeArgStillRejected 类型实参错误时必须照旧报错：
// swap<string>(Pair<i32>) 的形参替换成 Pair<string>，与 Pair<i32> 不匹配。
func TestGenericNested_WrongTypeArgStillRejected(t *testing.T) {
	src := "struct Pair<T> {\n" +
		"    first: T,\n" +
		"    second: T\n" +
		"}\n" +
		"fn swap<T>(p: Pair<T>) Pair<T> {\n" +
		"    return p\n" +
		"}\n" +
		"fn main() {\n" +
		"    Pair<i32> p\n" +
		"    p.first = 1\n" +
		"    p.second = 2\n" +
		"    p = swap<string>(p)\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if !hasSemanticError(ec, "arg_type_mismatch") {
		t.Fatalf("类型实参错误时必须报 arg_type_mismatch，实际未报：%+v", ec.Errors())
	}
}

// TestGenericNested_ReturnGenericStruct 泛型函数体内 return 泛型 struct 值：
// 变量类型被记录为 Entry<K,V>（无空格），函数声明返回 Entry<K, V>（有空格），
// 二者是同一类型，不得因空格差异误报 return_type_mismatch。
func TestGenericNested_ReturnGenericStruct(t *testing.T) {
	src := "struct Entry<K, V> {\n" +
		"    key: K,\n" +
		"    val: V\n" +
		"}\n" +
		"fn make_entry<K, V>(k: K, v: V) Entry<K, V> {\n" +
		"    Entry<K, V> e\n" +
		"    e.key = k\n" +
		"    e.val = v\n" +
		"    return e\n" +
		"}\n" +
		"fn main() {\n" +
		"    Entry<string, i32> e = make_entry<string, i32>(\"k\", 42)\n" +
		"    std.io.println(e.key, e.val)\n" +
		"}\n"
	ec := analyzeForBounds(t, src)
	if hasSemanticError(ec, "return_type_mismatch") {
		t.Fatalf("泛型 struct 返回类型因空格差异被误报 return_type_mismatch：%+v", ec.Errors())
	}
}
