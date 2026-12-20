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

	"github.com/lengzhao/GoChainKit/contract/asset"
	"github.com/lengzhao/GoChainKit/contract/crosschain"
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

func link(source string) (string, error) {
	s, err := linkLibrary(source, CrossChainImport, "crosschain", crosschain.Source())
	if err != nil {
		return "", err
	}
	return linkLibrary(s, AssetImport, "asset", asset.Source())
}
func linkLibrary(source, importPath, prefix, librarySource string) (string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "contract.go", source, parser.SkipObjectResolution)
	if err != nil {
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
				return "", fmt.Errorf("contract: %s imported twice", importPath)
			}
			imported, name = true, prefix
			if spec.Name != nil {
				name = spec.Name.Name
			}
			if name == "_" || name == "." {
				return "", fmt.Errorf("contract: %s must be imported by name", importPath)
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
		return "", bad
	}
	slices.SortFunc(edits, func(a, b edit) int { return a.from - b.from })
	var out strings.Builder
	at := 0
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
	names := map[string]bool{}
	var b bytes.Buffer
	for _, d := range file.Decls {
		f, ok := d.(*ast.FuncDecl)
		if !ok {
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
