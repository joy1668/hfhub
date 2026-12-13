package syncer

import (
	"path"
	"strings"
)

// Excludes 一组排除规则，按行声明（每行一个模式）。
//
// 两种匹配方式：
//   - 不含斜杠的模式（*tmp、*.log、node_modules）逐段匹配相对路径，
//     命中任意一段即排除该项及其下属文件；
//   - 含斜杠的模式（tmp/*.bin、build/cache）按相对路径的各级前缀匹配。
//
// 模式大小写敏感，遵循 path.Match 的通配语义（* 不跨 /）。尾随斜杠只作
// 书写提示被忽略。语法非法的行被静默跳过。
type Excludes struct {
	patterns []string
}

// ParseExcludes 把多行文本（或数组）拆成规则；空行与 # 注释被忽略，
// 这样用户可以在文本框里分组注释。
func ParseExcludes(raw []string) *Excludes {
	e := &Excludes{}
	for _, line := range raw {
		for _, part := range strings.Split(line, "\n") {
			p := strings.TrimSpace(part)
			if p == "" || strings.HasPrefix(p, "#") {
				continue
			}
			e.patterns = append(e.patterns, p)
		}
	}
	return e
}

// Empty 没有规则时调用方可跳过逐段匹配。
func (e *Excludes) Empty() bool {
	return e == nil || len(e.patterns) == 0
}

// Len 规则条数（列表展示用）。
func (e *Excludes) Len() int {
	if e == nil {
		return 0
	}
	return len(e.patterns)
}

// Match 判断本地相对路径（斜杠分隔）是否被排除。目录命中时其下的文件
// 同样被排除，因为文件的相对路径里必然含有该目录段。
func (e *Excludes) Match(rel string) bool {
	if e.Empty() || rel == "" {
		return false
	}
	rel = strings.TrimPrefix(rel, "./")
	segs := strings.Split(rel, "/")

	for _, raw := range e.patterns {
		pat := strings.TrimSuffix(strings.TrimPrefix(raw, "./"), "/")

		if !strings.Contains(pat, "/") {
			for _, s := range segs {
				if ok, err := path.Match(pat, s); err == nil && ok {
					return true
				}
			}
			continue
		}

		for i := 1; i <= len(segs); i++ {
			if ok, err := path.Match(pat, strings.Join(segs[:i], "/")); err == nil && ok {
				return true
			}
		}
	}
	return false
}
