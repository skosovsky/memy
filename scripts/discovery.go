//go:build ignore

// Independently enumerate runnable declarations, even when TestMain hides go test -list.
package main

import (
	"encoding/json"
	"go/ast"
	"go/doc"
	"go/parser"
	"go/token"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

func runnable(fn *ast.FuncDecl) bool {
	if fn.Recv != nil {
		return false
	}
	name := fn.Name.Name
	if name == "TestMain" && len(fn.Type.Params.List) == 1 {
		if ptr, ok := fn.Type.Params.List[0].Type.(*ast.StarExpr); ok {
			switch arg := ptr.X.(type) {
			case *ast.SelectorExpr:
				return arg.Sel.Name == "T"
			case *ast.Ident:
				return arg.Name == "T"
			}
		}
	}
	for _, kind := range []string{"Test", "Benchmark", "Fuzz"} {
		if rest, ok := strings.CutPrefix(name, kind); ok {
			initial, _ := utf8.DecodeRuneInString(rest)
			return !unicode.IsLower(initial)
		}
	}
	return false
}

func main() {
	in := json.NewDecoder(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	for {
		var pkg struct {
			Dir, ImportPath           string
			TestGoFiles, XTestGoFiles []string
		}
		if err := in.Decode(&pkg); err == io.EOF {
			return
		} else if err != nil {
			log.Fatal(err)
		}
		for _, names := range [][]string{pkg.TestGoFiles, pkg.XTestGoFiles} {
			for _, name := range names {
				file, err := parser.ParseFile(
					token.NewFileSet(),
					filepath.Join(pkg.Dir, name),
					nil,
					parser.SkipObjectResolution|parser.ParseComments,
				)
				if err != nil {
					log.Fatal(err)
				}
				for _, example := range doc.Examples(file) {
					if example.Output != "" || example.EmptyOutput {
						if err := out.Encode([3]string{pkg.ImportPath, "Example" + example.Name, name}); err != nil {
							log.Fatal(err)
						}
					}
				}
				for _, decl := range file.Decls {
					fn, ok := decl.(*ast.FuncDecl)
					if ok && runnable(fn) {
						if err := out.Encode([3]string{pkg.ImportPath, fn.Name.Name, name}); err != nil {
							log.Fatal(err)
						}
					}
				}
			}
		}
	}
}
