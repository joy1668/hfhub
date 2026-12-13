package syncer

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// makeTree 建一棵覆盖各种排除情形的目录。
func makeTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := []string{
		"keep.txt",
		"draft.tmp",
		"logs/app.log",
		"src/main.go",
		"node_modules/pkg/index.js",
		"build/artifact.bin",
		"build/sub/nested.bin",
		"docs/readme.md",
	}
	for _, f := range files {
		p := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestCompressDirZipHonorsExcludes(t *testing.T) {
	root := makeTree(t)
	ex := ParseExcludes([]string{"*tmp", "*.log", "node_modules", "build/*.bin"})

	ext, data, excluded, err := compressDir(root, "zip", ex)
	if err != nil {
		t.Fatal(err)
	}
	if ext != ".zip" {
		t.Fatalf("ext = %q", ext)
	}
	if excluded == 0 {
		t.Fatal("expected excluded entries")
	}

	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	sort.Strings(names)
	want := []string{"build/sub/nested.bin", "docs/readme.md", "keep.txt", "src/main.go"}
	if len(names) != len(want) {
		t.Fatalf("zip entries = %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("zip entries = %v, want %v", names, want)
		}
	}
}

func TestCompressDirTarGzHonorsExcludes(t *testing.T) {
	root := makeTree(t)
	ex := ParseExcludes([]string{"*.log", "build"})

	ext, data, excluded, err := compressDir(root, "targz", ex)
	if err != nil {
		t.Fatal(err)
	}
	if ext != ".tar.gz" {
		t.Fatalf("ext = %q", ext)
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	// tar 会把根目录写成 "./"，统一剥掉前导 "./" 再比较。
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, strings.TrimPrefix(h.Name, "./"))
	}
	sort.Strings(names)
	for _, n := range names {
		// 只断言被排除的**文件**不出现；目录条本身不匹配 *.log，留个空目录属正常。
		if n == "logs/app.log" {
			t.Fatalf("excluded log leaked into tar: %v", names)
		}
		// build 是目录级排除 ⇒ 整棵子树（含目录条）都该消失。
		if strings.HasPrefix(n, "build") {
			t.Fatalf("excluded build dir leaked into tar: %v", names)
		}
	}
	if excluded < 2 {
		t.Fatalf("excluded = %d, want >= 2", excluded)
	}
	// 未排除的内容必须在包内。
	for _, want := range []string{"keep.txt", "src/main.go", "node_modules/pkg/index.js"} {
		found := false
		for _, n := range names {
			if n == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("tar missing %q: %v", want, names)
		}
	}
}

// 无规则时压缩包必须包含全部原文件，确保过滤没有误伤。
func TestCompressDirWithoutExcludesKeepsEverything(t *testing.T) {
	root := makeTree(t)
	_, data, excluded, err := compressDir(root, "zip", ParseExcludes(nil))
	if err != nil {
		t.Fatal(err)
	}
	if excluded != 0 {
		t.Fatalf("excluded = %d, want 0", excluded)
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if len(zr.File) != 8 {
		t.Fatalf("zip entries = %d, want 8", len(zr.File))
	}
}
