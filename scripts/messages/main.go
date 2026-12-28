// Lists the texts of the server (errors, steps, events), one per line as JSON.
// The interface uses it to check that each one is translated: `npm run check:i18n` in deploy-ui.
package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var (
	verb = regexp.MustCompile(`%[-+# 0]*[\d.]*[a-zA-Z]`)
	// at least two words
	sentence = regexp.MustCompile(`^\s*(%\w|"%s"|[A-Za-z]).* .*[A-Za-z]{2}`)
	// SQL, commands, HTTP headers, firewall rules
	technical = regexp.MustCompile(`\n.|\?$|[A-Z]=|\$[A-Z({]?["A-Z]|&&|--|; |^[a-z_.]+, [a-z_.]+, |\b(SELECT|INSERT|UPDATE|DELETE|WHERE|FROM|GROUP BY|LIMIT|PRAGMA|LIKE|IN) |^(GET|POST|ct|meta|iifname|oifname|goto|table|chain|th|redis-cli|cp|pg_\w+|tar|exec|Bearer|Basic|Authorization|AWS4\S*) |/\w+;|(before |^)after( limit)?$|dryRun|filename=`)
)

func main() {
	seen := map[string]string{}
	_ = filepath.WalkDir("internal", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.ImportSpec, *ast.StructType:
				return false
			case *ast.BinaryExpr, *ast.BasicLit:
				if text, ok := flatten(x.(ast.Expr)); ok {
					if _, known := seen[text]; !known {
						seen[text] = fmt.Sprintf("%s:%d", path, fset.Position(n.Pos()).Line)
					}
					return false
				}
			}
			return true
		})
		return nil
	})
	keys := make([]string, 0, len(seen))
	for k := range seen {
		if sentence.MatchString(k) && !technical.MatchString(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	for _, k := range keys {
		_ = enc.Encode([2]string{number(k), seen[k]})
	}
}

// flatten joins "a" + x + "b" into "a%vb". False when no piece is a text.
func flatten(e ast.Expr) (string, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind != token.STRING {
			return "%v", false
		}
		s, err := strconv.Unquote(x.Value)
		return s, err == nil
	case *ast.ParenExpr:
		return flatten(x.X)
	case *ast.BinaryExpr:
		if x.Op != token.ADD {
			return "%v", false
		}
		a, okA := flatten(x.X)
		b, okB := flatten(x.Y)
		return a + b, okA || okB
	}
	return "%v", false
}

func number(s string) string {
	i := -1
	return verb.ReplaceAllStringFunc(s, func(string) string { i++; return "{" + strconv.Itoa(i) + "}" })
}
