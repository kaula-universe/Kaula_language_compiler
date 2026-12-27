package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadExistingObjectNames(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"ctx-a1b2.o", "frag-add-c3d4.o", "helper.c", "frag-extra.o.stamp"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "sub.o"), 0o755); err != nil {
		t.Fatal(err)
	}

	names := readExistingObjectNames(dir)
	if !names["ctx-a1b2.o"] || !names["frag-add-c3d4.o"] {
		t.Fatalf("expected compiled objects in set, got %v", names)
	}
	if names["helper.c"] {
		t.Fatal("non-.c object must not be listed")
	}
	if names["frag-extra.o.stamp"] {
		t.Fatal("stamp file must not be listed")
	}
	if names["sub.o"] {
		t.Fatal("directory must not be listed as an object")
	}
}

// 目录缺失时集合为空，语义与 os.Stat 失败一致。
func TestReadExistingObjectNamesMissingDir(t *testing.T) {
	names := readExistingObjectNames(filepath.Join(t.TempDir(), "nope"))
	if len(names) != 0 {
		t.Fatalf("expected empty set, got %v", names)
	}
}
