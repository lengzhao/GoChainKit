package compiler

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"slices"
	"strconv"
	"strings"

	cc "github.com/lengzhao/vm/cap/compiler"
	"github.com/lengzhao/vm/gosource"

	"github.com/lengzhao/GoChainKit/contract/asset"
	"github.com/lengzhao/GoChainKit/contract/crosschain"
	"github.com/lengzhao/GoChainKit/contract/object"
)

// CrossChainImport is the import path of the cross-chain base library.
const CrossChainImport = "github.com/lengzhao/GoChainKit/contract/crosschain"

const contractAPIImport = "github.com/lengzhao/vm/contractapi"

// link resolves the library imports a contract may use beyond the vm's own
// API. The vm builds one source file and allows no package-level variables,
// so an import of CrossChainImport is replaced by the library itself: every
// selector name.F on the import becomes a call of the unexported function
// crosschainF appended to the source. Unexported functions are not contract
// entry points, so the library adds nothing to the ABI. Sources without the
// import are returned unchanged. Linking is part of the compiled source, so
// the package digest and therefore the contract address cover it.
const AssetImport = "github.com/lengzhao/GoChainKit/contract/asset"

const ObjectImport = "github.com/lengzhao/GoChainKit/contract/object"

func link(source string) (string, error) {
	s, err := linkLibrary(source, CrossChainImport, "crosschain", crosschain.Source())
	if err != nil {
		return "", err
	}
	s, err = linkLibrary(s, ObjectImport, "object", object.Source())
	if err != nil {
		return "", err
	}
	linked, err := linkLibrary(s, AssetImport, "asset", asset.Source())
	if err != nil || linked == s {
		return linked, err
	}
	f, err := parser.ParseFile(token.NewFileSet(), "linked.go", linked, parser.SkipObjectResolution)
	if err != nil {
		return "", err
	}
	if err := checkState(f); err != nil {
		return "", err
	}
	return linked, nil
}

func checkState(f *ast.File) error {
	if err := gosource.CheckPackageState(f); err != nil {
		return &cc.SourceError{Code: cc.SourcePolicy, Cause: err}
	}
	return nil
}
func linkLibrary(source, importPath, prefix, librarySource string) (string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "contract.go", source, parser.SkipObjectResolution|parser.ParseComments)
	if err != nil {
		return "", &cc.SourceError{Code: cc.SourceSyntax, Cause: err}
	}
	if err := checkState(file); err != nil {
		return "", err
	}
	var (
		name     string
		imp      [2]int
		group    bool
		haveAPI  bool
		imported bool
	)
	for _, spec := range file.Imports {
		path, _ := strconv.Unquote(spec.Path.Value)
		switch {
		case path == contractAPIImport && (spec.Name == nil || spec.Name.Name == "contractapi"):
			haveAPI = true
		case path == importPath:
			if imported {
				return "", &cc.SourceError{Code: cc.SourcePolicy, Cause: fmt.Errorf("contract: %s imported twice", importPath)}
			}
			imported, name = true, prefix
			if spec.Name != nil {
				name = spec.Name.Name
			}
			if name == "_" || name == "." {
				return "", &cc.SourceError{Code: cc.SourcePolicy, Cause: fmt.Errorf("contract: %s must be imported by name", importPath)}
			}
			var node ast.Node = spec
			for _, d := range file.Decls {
				if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.IMPORT && g.Pos() <= spec.Pos() && spec.End() <= g.End() {
					if group = g.Lparen.IsValid(); !group {
						node = g
					}
				}
			}
			imp = [2]int{fset.Position(node.Pos()).Offset, fset.Position(node.End()).Offset}
		}
	}
	if !imported {
		return source, nil
	}
	lib, names, err := library(prefix, librarySource)
	if err != nil {
		return "", err
	}
	// Selectors on the import name, outside the import itself. Without object
	// resolution a local variable with the same name would also match, but
	// the import name is then shadowed and Go rejects the original source.
	type edit struct {
		from, to int
		text     string
	}
	edits := []edit{{imp[0], imp[1], ""}}
	if !haveAPI {
		// The library needs contractapi under its own name.
		text := `contractapi "` + contractAPIImport + `"`
		if !group {
			text = "import " + text
		}
		edits[0].text = text
	}
	var bad error
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok || id.Name != name {
			return true
		}
		if !names[sel.Sel.Name] {
			bad = fmt.Errorf("contract: %s has no function %s", prefix, sel.Sel.Name)
			return false
		}
		edits = append(edits, edit{fset.Position(sel.Pos()).Offset, fset.Position(sel.End()).Offset, prefix + sel.Sel.Name})
		return false
	})
	if bad != nil {
		return "", &cc.SourceError{Code: cc.SourceType, Cause: bad}
	}
	slices.SortFunc(edits, func(a, b edit) int { return a.from - b.from })
	var out strings.Builder
	at := 0
	// Both edits and comments are in source order. Never erase a misplaced directive.
	next := 0
	for _, group := range file.Comments {
		for _, c := range group.List {
			if !strings.HasPrefix(c.Text, "//vm:") {
				continue
			}
			pos := fset.Position(c.Pos()).Offset
			for next < len(edits) && edits[next].to <= pos {
				next++
			}
			if next < len(edits) && edits[next].from <= pos {
				return "", &cc.SourceError{Code: cc.SourcePolicy, Cause: fmt.Errorf("%s: misplaced VM directive", fset.Position(c.Pos()))}
			}
		}
	}
	for _, e := range edits {
		out.WriteString(source[at:e.from])
		out.WriteString(e.text)
		at = e.to
	}
	out.WriteString(source[at:])
	out.WriteString("\n\n// Linked " + importPath + ".\n")
	out.WriteString(lib)
	return out.String(), nil
}

// library renders the embedded library with every function F renamed to
// crosschainF and returns the names it defines.
func library(prefix, librarySource string) (string, map[string]bool, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, prefix+".go", librarySource, 0)
	if err != nil {
		return "", nil, err
	}
	if err := checkState(file); err != nil {
		return "", nil, err
	}
	names := map[string]bool{}
	var b bytes.Buffer
	for _, d := range file.Decls {
		if prefix == "object" {
			if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.TYPE {
				names["Handle"] = true
				ast.Inspect(file, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok && id.Name == "Handle" {
						id.Name = "objectHandle"
					}
					return true
				})
				if err := printer.Fprint(&b, fset, g); err != nil {
					return "", nil, err
				}
				b.WriteString("\n")
				continue
			}
		}
		f, ok := d.(*ast.FuncDecl)
		if !ok {
			continue
		}
		if f.Recv != nil && prefix == "object" {
			if err := printer.Fprint(&b, fset, f); err != nil {
				return "", nil, err
			}
			b.WriteString("\n")
			continue
		}
		if !f.Name.IsExported() || f.Recv != nil {
			return "", nil, fmt.Errorf("contract: crosschain library may only declare exported functions")
		}
		names[f.Name.Name] = true
		f.Name = ast.NewIdent(prefix + f.Name.Name)
		b.WriteString("\n")
		if err := printer.Fprint(&b, fset, f); err != nil {
			return "", nil, err
		}
		b.WriteString("\n")
	}
	return b.String(), names, nil
}
