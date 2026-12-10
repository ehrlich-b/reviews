package chunk

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
)

// goDecl is one top-level declaration of a Go file: its extent runs from its doc comment to its end, in lines.
type goDecl struct {
	Kind   string // func, method, type or decl
	Symbol string
	Start  int
	End    int
	Nth    int // 0 for the first declaration of this kind and symbol in the file, 1 for the second, ...
}

func (d goDecl) key() string { return fmt.Sprintf("%s\x00%s\x00%d", d.Kind, d.Symbol, d.Nth) }

// goDecls parses src and lists its top-level declarations, imports left out (they are file-level lines).
func goDecls(src []byte) ([]goDecl, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	seen := map[string]int{}
	var out []goDecl
	for _, d := range f.Decls {
		var kind, symbol string
		var doc *ast.CommentGroup
		switch d := d.(type) {
		case *ast.FuncDecl:
			doc = d.Doc
			kind, symbol = "func", d.Name.Name
			if d.Recv != nil && len(d.Recv.List) > 0 {
				kind, symbol = "method", "("+recvName(d.Recv.List[0].Type)+")."+d.Name.Name
			}
		case *ast.GenDecl:
			doc = d.Doc
			switch d.Tok {
			case token.IMPORT:
				continue
			case token.TYPE:
				kind = "type"
			default:
				kind = "decl"
			}
			symbol = genDeclName(d)
		default:
			return nil, fmt.Errorf("unexpected declaration at line %d", fset.Position(d.Pos()).Line)
		}
		start := d.Pos()
		if doc != nil {
			start = doc.Pos()
		}
		g := goDecl{Kind: kind, Symbol: symbol, Start: fset.Position(start).Line, End: fset.Position(d.End()).Line}
		k := kind + "\x00" + symbol
		g.Nth = seen[k]
		seen[k]++
		out = append(out, g)
	}
	return out, nil
}

// recvName is the receiver's type as written, without type parameters: "*Server", "List".
func recvName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.StarExpr:
		return "*" + recvName(t.X)
	case *ast.ParenExpr:
		return recvName(t.X)
	case *ast.IndexExpr:
		return recvName(t.X)
	case *ast.IndexListExpr:
		return recvName(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.SelectorExpr:
		return recvName(t.X) + "." + t.Sel.Name
	}
	return "?"
}

// genDeclName names a type, var or const declaration by the first name it declares. A block keeps that name when a
// later name is added or removed, so its base and head sides stay one chunk with one id.
func genDeclName(d *ast.GenDecl) string {
	for _, s := range d.Specs {
		switch s := s.(type) {
		case *ast.TypeSpec:
			return s.Name.Name
		case *ast.ValueSpec:
			if len(s.Names) > 0 {
				return s.Names[0].Name
			}
		}
	}
	return ""
}

// declIndex maps each line of a file to the declaration that contains it (-1: none).
func declIndex(decls []goDecl, lines int) []int {
	idx := make([]int, lines+2)
	for i := range idx {
		idx[i] = -1
	}
	for i, d := range decls {
		for l := d.Start; l <= d.End && l < len(idx); l++ {
			idx[l] = i
		}
	}
	return idx
}
