package agent

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// Minimal .gitignore matching for the project file surface (@file
// mentions, model reads, the tree listing). Gitignored files are
// usually local config, build output or secrets the user kept out
// of version control; the model does not need them and must not be
// handed them by accident. This is not a full git implementation:
// root and ancestor .gitignore files inside the project are read,
// comments/negations/directory patterns/anchoring/** are honoured,
// and the last matching pattern wins, as in git.

type ignoreRule struct {
	base    string // slash dir the .gitignore lives in, "" = root
	negate  bool
	dirOnly bool
	re      *regexp.Regexp
}

func compileIgnorePattern(base, line string) (ignoreRule, bool) {
	negate := false
	if strings.HasPrefix(line, "!") {
		negate, line = true, line[1:]
	} else if strings.HasPrefix(line, `\!`) || strings.HasPrefix(line, `\#`) {
		line = line[1:]
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return ignoreRule{}, false
	}
	dirOnly := strings.HasSuffix(line, "/")
	line = strings.TrimSuffix(line, "/")
	anchored := strings.HasPrefix(line, "/") ||
		strings.Contains(strings.TrimSuffix(line, "/"), "/")
	line = strings.TrimPrefix(line, "/")
	if line == "" {
		return ignoreRule{}, false
	}
	var b strings.Builder
	b.WriteString("^")
	if !anchored {
		b.WriteString("(?:.*/)?")
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch c {
		case '*':
			if i+1 < len(line) && line[i+1] == '*' {
				// ** crosses directories; **/ also matches none.
				if i+2 < len(line) && line[i+2] == '/' {
					b.WriteString("(?:.*/)?")
					i += 2
				} else {
					b.WriteString(".*")
					i++
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '[':
			j := i + 1
			if j < len(line) && (line[j] == '!' || line[j] == '^') {
				j++
			}
			if j < len(line) && line[j] == ']' {
				j++
			}
			for j < len(line) && line[j] != ']' {
				j++
			}
			if j >= len(line) {
				b.WriteString(`\[`)
			} else {
				class := line[i+1 : j]
				class = strings.ReplaceAll(class, `\`, `\\`)
				if strings.HasPrefix(class, "!") {
					class = "^" + class[1:]
				}
				b.WriteString("[" + class + "]")
				i = j
			}
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	// A pattern matching a directory ignores everything under it.
	b.WriteString("(?:/.*)?$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return ignoreRule{}, false
	}
	return ignoreRule{base: base, negate: negate, dirOnly: dirOnly, re: re}, true
}

func loadIgnoreRules(root, relSlash string) []ignoreRule {
	dirs := []string{""}
	parts := strings.Split(path.Dir(relSlash), "/")
	if path.Dir(relSlash) != "." {
		for i := range parts {
			dirs = append(dirs, strings.Join(parts[:i+1], "/"))
		}
	}
	var rules []ignoreRule
	for _, dir := range dirs {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(dir), ".gitignore"))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSuffix(line, "\r")
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			if r, ok := compileIgnorePattern(dir, line); ok {
				rules = append(rules, r)
			}
		}
	}
	return rules
}

// Gitignored reports whether rel (inside root) is ignored by the
// project's .gitignore files. The .gitignore file itself is never
// treated as ignored, so it stays readable.
func Gitignored(root, rel string, isDir bool) bool {
	relSlash := path.Clean(strings.ReplaceAll(rel, "\\", "/"))
	if relSlash == "." || relSlash == ".gitignore" ||
		strings.HasSuffix(relSlash, "/.gitignore") {
		return false
	}
	ignored := false
	for _, r := range loadIgnoreRules(root, relSlash) {
		sub := relSlash
		if r.base != "" {
			if !strings.HasPrefix(relSlash, r.base+"/") {
				continue
			}
			sub = strings.TrimPrefix(relSlash, r.base+"/")
		}
		if r.dirOnly && !isDir && !strings.Contains(sub, "/") {
			// dir/ does not ignore a same-named file, but does
			// ignore files under that directory (handled by the
			// (?:/.*)?$ suffix when sub has a slash).
			continue
		}
		if r.re.MatchString(sub) {
			ignored = !r.negate
		}
	}
	return ignored
}
