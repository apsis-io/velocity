package velocity_test

// for_llm.md is the contract LLM agents code against: "Prefer this over
// guessing method signatures or semantics". These tests keep its two halves
// honest. The §5 recipes are mirrored line-for-line by the recipes package —
// compiled on every build, vetted for lost handles by velocityvet, and here
// pinned to the markdown — so a recipe can never rot into code that does not
// compile, fails the analyzer, or quietly stops being what the doc shows.

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"

	"github.com/apsis-io/velocity/mem"
	"github.com/apsis-io/velocity/recipes"
)

// TestRecipesRun executes the recipes that are self-contained, so the shape
// is proven at runtime as well as compile time: the pooled buffer returns to
// the pool when the frozen value is released.
func TestRecipesRun(t *testing.T) {
	frozen, err := recipes.PooledBufferToFrozen(context.Background())
	if err != nil {
		t.Fatalf("PooledBufferToFrozen: %v", err)
	}

	defer frozen.Close()

	if _, err := frozen.View(func(ro mem.RO) (mem.RO, error) { return ro, nil }); err != nil {
		t.Fatalf("frozen.View: %v", err)
	}
}

// TestForLLMRecipesMatchMarkdown pins each §5 recipe in for_llm.md to the
// corresponding recipes package body: every markdown line must appear, in
// order, in the body. Extra body lines (signatures, fixtures, a trailing
// return) are allowed; changed or missing ones are not, because an agent
// copies the recipe verbatim and the compiled body is the source of truth.
func TestForLLMRecipesMatchMarkdown(t *testing.T) {
	doc, err := os.ReadFile("for_llm.md")
	if err != nil {
		t.Fatal(err)
	}

	src, err := os.ReadFile("recipes/recipes.go")
	if err != nil {
		t.Fatal(err)
	}

	fset := token.NewFileSet()

	file, err := parser.ParseFile(fset, "recipes/recipes.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		heading string
		fnName  string
	}{
		{"### Pooled buffer", "PooledBufferToFrozen"},
		{"### Staged", "StagedShardMapSpan"},
	} {
		t.Run(tc.fnName, func(t *testing.T) {
			block, ok := goFenceAfter(string(doc), tc.heading)
			if !ok {
				t.Fatalf("no ```go fence after %q in for_llm.md", tc.heading)
			}

			body, ok := funcBodyLines(src, fset, file, tc.fnName)
			if !ok {
				t.Fatalf("recipes.%s not found in recipes/recipes.go", tc.fnName)
			}

			missing := subsequenceGap(block, body)
			if missing != "" {
				t.Errorf("for_llm.md recipe line not in recipes.%s (in order):\n%s", tc.fnName, missing)
			}
		})
	}
}

// goFenceAfter returns the contents of the first fenced ```go block that
// follows heading in doc.
func goFenceAfter(doc, heading string) ([]string, bool) {
	at := strings.Index(doc, heading)
	if at < 0 {
		return nil, false
	}

	rest := doc[at:]

	open := strings.Index(rest, "```go")
	if open < 0 {
		return nil, false
	}

	rest = rest[open+len("```go"):]

	close := strings.Index(rest, "```")
	if close < 0 {
		return nil, false
	}

	return strings.Split(rest[:close], "\n"), true
}

// funcBodyLines returns the source lines strictly inside the named
// function's body braces.
func funcBodyLines(src []byte, fset *token.FileSet, file *ast.File, name string) ([]string, bool) {
	var (
		lines []string
		found bool
	)

	ast.Inspect(file, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Name.Name != name || fn.Body == nil {
			return true
		}

		found = true

		start := fset.Position(fn.Body.Lbrace).Line
		end := fset.Position(fn.Body.Rbrace).Line

		all := strings.Split(string(src), "\n")
		if start-1 < len(all) && end-1 <= len(all) {
			lines = all[start : end-1] // braces excluded: lines start+1 .. end-1
		}

		return false
	})

	return lines, found
}

// subsequenceGap returns the first doc line that is not present, in order, in
// body, or "" when the doc is fully covered.
func subsequenceGap(doc, body []string) string {
	i := 0

	for _, line := range doc {
		if norm(line) == "" {
			continue
		}

		found := false

		for ; i < len(body); i++ {
			if norm(body[i]) == norm(line) {
				i++
				found = true

				break
			}
		}

		if !found {
			return line
		}
	}

	return ""
}

// norm strips a line down for comparison: comments dropped, no leading or
// trailing space, runs of internal space collapsed, tabs widened first so
// gofmt tabs compare equal to the markdown's four-space indents.
func norm(line string) string {
	if at := strings.Index(line, "//"); at >= 0 {
		line = line[:at]
	}

	line = strings.ReplaceAll(line, "\t", "    ")
	line = strings.TrimSpace(line)

	for strings.Contains(line, "  ") {
		line = strings.ReplaceAll(line, "  ", " ")
	}

	return line
}
