package compose

import (
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Interpolation as in docker compose: $VAR, ${VAR}, ${VAR:-default}, ${VAR-default},
// ${VAR:?message}, ${VAR:+value} and $$ for a literal "$". Values come from the
// shared variables of the project.

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*`)

func Interpolate(s string, vars map[string]string) (string, error) {
	if !strings.Contains(s, "$") {
		return s, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] != '$' || i+1 >= len(s) {
			b.WriteByte(s[i])
			i++
			continue
		}
		rest := s[i+1:]
		switch {
		case rest[0] == '$':
			b.WriteByte('$')
			i += 2
		case rest[0] == '{':
			end := matchBrace(rest)
			if end < 0 {
				return "", fmt.Errorf(`unclosed brace after "$" (write $$ for a literal "$")`)
			}
			v, err := expand(rest[1:end], vars)
			if err != nil {
				return "", err
			}
			b.WriteString(v)
			i += end + 2
		default:
			name := identRe.FindString(rest)
			if name == "" {
				b.WriteByte('$')
				i++
				continue
			}
			b.WriteString(vars[name])
			i += 1 + len(name)
		}
	}
	return b.String(), nil
}

func matchBrace(s string) int { // s starts with '{'
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return -1
}

func expand(expr string, vars map[string]string) (string, error) {
	name := identRe.FindString(expr)
	if name == "" {
		return "", fmt.Errorf("unreadable variable: ${%s}", expr)
	}
	op := expr[len(name):]
	val, set := vars[name]
	if op == "" {
		return val, nil
	}
	nonEmpty := strings.HasPrefix(op, ":")
	op = strings.TrimPrefix(op, ":")
	if op == "" {
		return "", fmt.Errorf("unreadable variable: ${%s}", expr)
	}
	ok := set && (!nonEmpty || val != "")
	alt, err := Interpolate(op[1:], vars)
	if err != nil {
		return "", err
	}
	switch op[0] {
	case '-':
		if ok {
			return val, nil
		}
		return alt, nil
	case '?':
		if ok {
			return val, nil
		}
		if alt == "" {
			alt = "required variable"
		}
		return "", fmt.Errorf("%s: %s", name, alt)
	case '+':
		if ok {
			return alt, nil
		}
		return "", nil
	}
	return "", fmt.Errorf("unreadable variable: ${%s}", expr)
}

// interpolateNode replaces variables in every value (n is a resolved copy).
func interpolateNode(n *yaml.Node, vars map[string]string, path string, add func(n *yaml.Node, path, msg string)) {
	switch n.Kind {
	case yaml.ScalarNode:
		v, err := Interpolate(n.Value, vars)
		if err != nil {
			add(n, path, err.Error())
			return
		}
		if v != n.Value {
			n.Value = v
			if n.Style == 0 { // a bare value becomes a number or a boolean again if it looks like one
				n.Tag = ""
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			interpolateNode(n.Content[i+1], vars, join(path, n.Content[i].Value), add)
		}
	default:
		for i, c := range n.Content {
			interpolateNode(c, vars, fmt.Sprintf("%s[%d]", path, i), add)
		}
	}
}

var refRe = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*[^}]*\}|\$`)

// Escape prepares a value typed in a form: a lone "$" is literal (doubled in the YAML),
// a ${VARIABLE} reference stays a reference.
func Escape(s string) string {
	return refRe.ReplaceAllStringFunc(s, func(m string) string {
		if m == "$" {
			return "$$"
		}
		return m
	})
}

// Unescape is the matching display.
func Unescape(s string) string { return strings.ReplaceAll(s, "$$", "$") }
