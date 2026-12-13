package syncer

import "testing"

func TestExcludesMatch(t *testing.T) {
	ex := ParseExcludes([]string{"*tmp\n# 注释行忽略\n*.log\nnode_modules\nbuild/*.bin\ntmp/"})

	cases := []struct {
		rel  string
		want bool
	}{
		{"a.tmp", true},                        // *tmp 命中文件名
		{"dirty.tmp", true},                    // 同上
		{"notes.txt", false},                   // 不命中
		{"deep/dir/x.log", true},               // 逐段匹配
		{"node_modules/lodash/index.js", true}, // 目录名命中整棵子树
		{"src/node_modules/a.js", true},
		{"build/lib.bin", true},      // 路径模式前缀匹配
		{"build/sub/lib.bin", false}, // 单级模式不跨层
		{"tmp/whatever", true},       // 尾斜杠写法等同无斜杠
		{"tmpx/file", false},         // 段匹配需要整体相等
		{"./a.tmp", true},            // 前导 ./ 被去掉
		{"", false},
	}
	for _, c := range cases {
		if got := ex.Match(c.rel); got != c.want {
			t.Errorf("Match(%q) = %v, want %v", c.rel, got, c.want)
		}
	}
}

func TestExcludesEmpty(t *testing.T) {
	for _, raw := range [][]string{nil, {}, {"", "  ", "# 只有注释"}} {
		ex := ParseExcludes(raw)
		if !ex.Empty() || ex.Len() != 0 {
			t.Fatalf("ParseExcludes(%v) should be empty, got len=%d", raw, ex.Len())
		}
		if ex.Match("anything") {
			t.Fatalf("empty excludes must match nothing")
		}
	}
	// nil 接收者也安全（旧任务可能没有该字段）。
	var nilEx *Excludes
	if !nilEx.Empty() || nilEx.Match("a.tmp") || nilEx.Len() != 0 {
		t.Fatal("nil Excludes must be inert")
	}
}

func TestExcludesLen(t *testing.T) {
	ex := ParseExcludes([]string{"a\nb", "c"})
	if ex.Len() != 3 {
		t.Fatalf("Len() = %d, want 3", ex.Len())
	}
}
