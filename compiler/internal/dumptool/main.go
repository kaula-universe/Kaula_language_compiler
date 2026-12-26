package main

import (
	"fmt"
	"os"

	"kaula/internal/ast"
	"kaula/internal/lexer"
	"kaula/internal/parser"
)

func dumpStmt(s ast.Statement, ind string) {
	switch st := s.(type) {
	case *ast.ExpressionStatement:
		fmt.Println(ind, "ExprStmt:")
		if st.Expression != nil {
			dumpExpr(st.Expression, ind+"  ")
		}
	case *ast.PrefixStatement:
		fmt.Println(ind, "PrefixStatement:", st.Name)
		for _, b := range st.Body {
			dumpStmt(b, ind+"  ")
		}
	case *ast.FunctionStatement:
		fmt.Println(ind, "FunctionStatement:", st.Name, "attrs:", len(st.Attributes))
		for i, pt := range st.ParamTypes {
			if i < len(st.Params) {
				fmt.Println(ind, "  param", i, "name:", st.Params[i], "type:", pt)
			}
		}
		for _, b := range st.Body {
			dumpStmt(b, ind+"  ")
		}
	default:
		fmt.Printf("%s %T\n", ind, s)
	}
}

func dumpExpr(e ast.Expression, ind string) {
	switch ex := e.(type) {
	case *ast.PrefixCallExpression:
		fmt.Println(ind, "PrefixCall:", ex.Name, "params:", len(ex.Params), "varargs:", len(ex.VarArgs), "body:", len(ex.Body))
		for _, b := range ex.Body {
			dumpStmt(b, ind+"  ")
		}
	case *ast.CallExpression:
		fmt.Println(ind, "CallExpr:")
		dumpExpr(ex.Function, ind+"  ")
	case *ast.Identifier:
		fmt.Println(ind, "Ident:", ex.Name)
	case *ast.LiteralExpression:
		fmt.Println(ind, "Literal:", ex.Kind, ex.Value)
	default:
		fmt.Printf("%s %T\n", ind, e)
	}
}

func main() {
	src, _ := os.ReadFile(os.Args[1])
	l := lexer.NewLexer(string(src))
	p := parser.NewParser(l)
	prog := p.Parse()
	_ = prog
	for _, s := range prog.Statements {
		dumpStmt(s, "")
	}
}
