package export_sandbox_guard_executor

// checkNesting bounds how deep any syntax tree of code can be, before
// go/parser, go/types, go/ssa or yaegi recurse over it. They recurse once per
// level of nesting, and the wasm call stack runs out long before their own
// limits (go/parser allows 100000): 2000 nested parentheses trap the whole
// instance. The scan is iterative (go/scanner), so it cannot trap itself.
//
// Two measures bound the tree depth:
//   - bracket depth: (, [ and { nesting;
//   - chain length: within one expression segment (reset at , ; : and
//     assignments), every operator, keyword and closed bracket group adds a
//     level. This catches the shapes that nest without brackets: binary
//     chains (1+1+...), unary runs (!!!x, ****T), postfix chains
//     ([][]T, f()(), a.b.c), func() func() ... types and else-if chains.

import (
	"fmt"
	"go/scanner"
	"go/token"
)

const (
	maxBracketDepth = 256
	maxChainLength  = 512
	// maxTopLevelDecls bounds package-level declarations (counting each spec
	// of a grouped var/const/type): yaegi's eval mode loads them in time
	// quadratic in their number (20000 vars: 13 s; 60000: 119 s), and the
	// load is CPU-bound, so no deadline can stop it.
	maxTopLevelDecls = 2000
)

func checkNesting(code string) error {
	fset := token.NewFileSet()
	file := fset.AddFile("main.go", -1, len(code))
	var s scanner.Scanner
	// Syntax errors are left to go/parser, which reports them properly.
	s.Init(file, []byte(code), func(token.Position, string) {}, 0)
	var stack []int // chain length of the enclosing segments
	chain := 0
	decls := 0            // top-level declarations and grouped specs
	pendingGroup := false // a top-level var/const/type/import keyword was just seen
	inGroup := false      // inside its parenthesized group (depth 1)
	for {
		pos, tok, _ := s.Scan()
		if len(stack) == 0 {
			switch tok {
			case token.VAR, token.CONST, token.TYPE, token.FUNC, token.IMPORT:
				decls++
				pendingGroup = tok != token.FUNC
			case token.LPAREN:
				inGroup = pendingGroup
				pendingGroup = false
			default:
				pendingGroup = false
			}
		} else if len(stack) == 1 && inGroup && tok == token.SEMICOLON {
			decls++
		}
		if len(stack) == 1 && tok == token.RPAREN {
			inGroup = false
		}
		if decls > maxTopLevelDecls {
			return fmt.Errorf("%s: more than %d package-level declarations", fset.Position(pos), maxTopLevelDecls)
		}
		switch {
		case tok == token.EOF:
			return nil
		case tok == token.LPAREN || tok == token.LBRACK || tok == token.LBRACE:
			if len(stack) >= maxBracketDepth {
				return fmt.Errorf("%s: brackets nested more than %d deep", fset.Position(pos), maxBracketDepth)
			}
			stack = append(stack, chain)
			chain = 0
			continue
		case tok == token.RPAREN || tok == token.RBRACK || tok == token.RBRACE:
			if len(stack) > 0 {
				chain = stack[len(stack)-1]
				stack = stack[:len(stack)-1]
			}
			chain++ // the closed group is one more link of the outer chain
		case tok == token.COMMA || tok == token.SEMICOLON || tok == token.COLON ||
			tok == token.ASSIGN || tok == token.DEFINE || (tok >= token.ADD_ASSIGN && tok <= token.AND_NOT_ASSIGN):
			chain = 0
			continue
		case tok == token.IDENT || tok.IsLiteral() || tok == token.IF || tok == token.ELSE:
			// else-if arms nest once each: the closing brace of every arm
			// already counts.
			continue
		default: // operators, '.', keywords (func, chan, map, else, if, ...)
			chain++
		}
		if chain > maxChainLength {
			return fmt.Errorf("%s: expression or type chain longer than %d elements", fset.Position(pos), maxChainLength)
		}
	}
}
