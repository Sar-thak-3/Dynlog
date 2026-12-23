package compiler

import (
	"go/ast"
	"go/token"
)

// ownedVariables reports the local variables of fn whose value no other
// goroutine can reach, so DynLog may read their maps in full (the runtime's
// AddOwned). Reading a Go map that another goroutine writes at the same time
// crashes the process, so this analysis is deliberately conservative: when in
// doubt, a variable is not owned, and DynLog records only its map's length.
//
// A variable is owned when all of these hold:
//
//   - it is declared exactly once in the function, in the body (not as a
//     receiver, parameter or result, and no other declaration shadows it);
//   - its declaration creates a fresh value: make(...), a composite literal,
//     or `var m map[K]V` with no value;
//   - every later use only reads or writes its elements (m[k], m[k] = v,
//     delete(m, k), clear(m), len(m), range m), compares it, or returns it;
//   - no closure mentions it.
//
// Anything else, such as passing it to a function, assigning it to another
// variable or field, storing it in a struct or calling a method on it, could
// hand it to another goroutine, and the variable is not owned.
//
// Returning it is allowed: a probe runs before its statement, so while any
// probe in this call can still fire, the caller does not have the map yet.
func ownedVariables(fn *ast.FuncDecl) map[string]bool {
	if fn.Body == nil {
		return nil
	}
	declarations := map[string]int{}
	for _, list := range []*ast.FieldList{fn.Recv, fn.Type.Params, fn.Type.Results} {
		for _, name := range fieldNames(list) {
			declarations[name]++
		}
	}

	candidates := map[string]*ast.Ident{} // name → the identifier that declares it
	declare := func(id *ast.Ident, fresh bool) {
		if id == nil || id.Name == "_" {
			return
		}
		declarations[id.Name]++
		if fresh {
			candidates[id.Name] = id
		}
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.AssignStmt:
			if s.Tok != token.DEFINE {
				return true
			}
			for i, lhs := range s.Lhs {
				id, _ := lhs.(*ast.Ident)
				fresh := len(s.Lhs) == len(s.Rhs) && createsFreshValue(s.Rhs[i])
				declare(id, fresh)
			}
		case *ast.ValueSpec:
			for i, id := range s.Names {
				fresh := false
				if len(s.Values) == 0 {
					_, fresh = s.Type.(*ast.MapType) // var m map[K]V: nil until filled here
				} else if len(s.Values) == len(s.Names) {
					fresh = createsFreshValue(s.Values[i])
				}
				declare(id, fresh)
			}
		case *ast.RangeStmt:
			if s.Tok == token.DEFINE {
				k, _ := s.Key.(*ast.Ident)
				v, _ := s.Value.(*ast.Ident)
				declare(k, false)
				declare(v, false)
			}
		case *ast.TypeSwitchStmt:
			if assign, ok := s.Assign.(*ast.AssignStmt); ok {
				for _, lhs := range assign.Lhs {
					id, _ := lhs.(*ast.Ident)
					declare(id, false)
				}
			}
		case *ast.FuncLit:
			for _, list := range []*ast.FieldList{s.Type.Params, s.Type.Results} {
				for _, name := range fieldNames(list) {
					declarations[name]++
				}
			}
		}
		return true
	})
	for name := range candidates {
		if declarations[name] != 1 {
			delete(candidates, name)
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	// Walk every use, keeping the chain of parents to see how each is used.
	disqualified := map[string]bool{}
	var stack []ast.Node
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		if id, ok := n.(*ast.Ident); ok {
			if decl, isCandidate := candidates[id.Name]; isCandidate && id != decl && !disqualified[id.Name] {
				if !allowedUse(id, stack) {
					disqualified[id.Name] = true
				}
			}
		}
		stack = append(stack, n)
		return true
	})

	owned := map[string]bool{}
	for name := range candidates {
		if !disqualified[name] {
			owned[name] = true
		}
	}
	return owned
}

// createsFreshValue reports whether expr makes a new value that nothing else
// refers to yet.
func createsFreshValue(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.CompositeLit:
		return true
	case *ast.CallExpr:
		fun, ok := e.Fun.(*ast.Ident)
		return ok && fun.Name == "make"
	case *ast.ParenExpr:
		return createsFreshValue(e.X)
	}
	return false
}

// allowedUse reports whether this mention of an owned candidate keeps it
// owned. stack holds the identifier's ancestors, innermost last.
func allowedUse(id *ast.Ident, stack []ast.Node) bool {
	for _, ancestor := range stack {
		if _, ok := ancestor.(*ast.FuncLit); ok {
			return false // a closure may run on another goroutine
		}
	}
	if len(stack) == 0 {
		return false
	}
	switch parent := stack[len(stack)-1].(type) {
	case *ast.SelectorExpr:
		// x.Name where Name happens to match: a field or method name, not the variable.
		// m.Method(): a method could hand the map to anything.
		return parent.Sel == id
	case *ast.IndexExpr:
		return parent.X == id // m[k], read or written; not other[m]
	case *ast.CallExpr:
		if fun, ok := parent.Fun.(*ast.Ident); ok && len(parent.Args) > 0 && parent.Args[0] == id {
			switch fun.Name {
			case "len", "delete", "clear":
				return true
			}
		}
		return false
	case *ast.RangeStmt:
		return parent.X == id
	case *ast.BinaryExpr:
		return true // m == nil
	case *ast.ReturnStmt:
		return true
	case *ast.KeyValueExpr:
		// In a struct literal T{m: v}, the key is a field name.
		return parent.Key == id
	}
	return false
}
