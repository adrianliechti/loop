package docker

import (
	"bufio"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
)

// IgnoreMatcher decides which files of a build context to leave out, following
// the rules of .dockerignore: the last matching pattern wins, a pattern that
// matches a directory covers everything below it, and "!" makes an exception.
type IgnoreMatcher struct {
	rules      []ignoreRule
	exceptions bool
}

type ignoreRule struct {
	pattern *regexp.Regexp
	exclude bool
}

// ParseIgnore reads patterns in the format of a .dockerignore file.
func ParseIgnore(r io.Reader) (*IgnoreMatcher, error) {
	m := new(IgnoreMatcher)

	scanner := bufio.NewScanner(r)

	for first := true; scanner.Scan(); first = false {
		line := scanner.Text()

		if first {
			line = strings.TrimPrefix(line, "\ufeff")
		}

		// Comments are only recognized at the very start of a line.
		if strings.HasPrefix(line, "#") {
			continue
		}

		line = strings.TrimSpace(line)
		line, exception := strings.CutPrefix(line, "!")
		line = strings.TrimSpace(line)

		if line == "" {
			continue
		}

		// Patterns are relative to the context, with or without a leading slash.
		line = strings.TrimPrefix(path.Clean(line), "/")

		if line == "" || line == "." {
			continue
		}

		pattern, err := compileIgnore(line)

		if err != nil {
			return nil, fmt.Errorf("invalid ignore pattern %q: %w", line, err)
		}

		m.rules = append(m.rules, ignoreRule{pattern: pattern, exclude: !exception})
		m.exceptions = m.exceptions || exception
	}

	return m, scanner.Err()
}

// Match reports whether the slash-separated path, relative to the root of the
// context, is ignored.
func (m *IgnoreMatcher) Match(name string) bool {
	ignored := false

	for _, rule := range m.rules {
		if rule.pattern.MatchString(name) {
			ignored = rule.exclude
		}
	}

	return ignored
}

// compileIgnore translates a pattern into a regular expression that matches the
// path itself and everything below it.
func compileIgnore(pattern string) (*regexp.Regexp, error) {
	var sb strings.Builder

	sb.WriteString("^")

	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; {
		case strings.HasPrefix(pattern[i:], "**/"):
			sb.WriteString("(.*/)?")
			i += 2

		case strings.HasPrefix(pattern[i:], "**"):
			sb.WriteString(".*")
			i++

		case c == '*':
			sb.WriteString("[^/]*")

		case c == '?':
			sb.WriteString("[^/]")

		case c == '[':
			end := strings.IndexByte(pattern[i:], ']')

			if end < 0 {
				return nil, path.ErrBadPattern
			}

			sb.WriteString(pattern[i : i+end+1])
			i += end

		case c == '\\' && i+1 < len(pattern):
			i++
			sb.WriteString(regexp.QuoteMeta(string(pattern[i])))

		default:
			sb.WriteString(regexp.QuoteMeta(string(c)))
		}
	}

	sb.WriteString("(/.*)?$")

	return regexp.Compile(sb.String())
}
