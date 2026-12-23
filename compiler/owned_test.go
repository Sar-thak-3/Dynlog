package compiler

import (
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strings"
	"testing"
)

func ownedIn(t *testing.T, body string) []string {
	t.Helper()
	source := "package sample\n\ntype T struct{ M map[string]int }\n\nfunc (s *T) F(param map[string]int) {\n" + body + "\n}\n"
	file, err := parser.ParseFile(token.NewFileSet(), "sample.go", source, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, source)
	}
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			var names []string
			for name := range ownedVariables(fn) {
				names = append(names, name)
			}
			sort.Strings(names)
			return names
		}
	}
	t.Fatal("no function")
	return nil
}

func TestOwnedVariables(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		owned string // comma-separated, sorted
	}{
		{"make, filled and read", `m := make(map[string]int); m["a"] = 1; m["a"]++; _ = m["a"]; delete(m, "a"); _ = len(m); for k := range m { _ = k }`, "m"},
		{"literal", `m := map[string]int{"a": 1}; _ = m`, ""}, // `_ = m` assigns it: not owned
		{"literal, element use", `m := map[string]int{"a": 1}; _ = m["a"]`, "m"},
		{"nil map var", `var m map[string]int; _ = len(m)`, "m"},
		{"var with make", `var m = make(map[string]int); m["x"] = 1`, "m"},
		{"compared and returned", `m := make(map[string]int); if m == nil { return }; clear(m)`, "m"},
		{"parameter", `param["a"] = 1`, ""},
		{"receiver field", `m := s.M; m["a"] = 1`, ""},
		{"passed to a function", `m := make(map[string]int); fill(m)`, ""},
		{"assigned to another variable", `m := make(map[string]int); other := m; _ = other`, ""},
		{"stored in a struct", `m := make(map[string]int); s.M = m`, ""},
		{"struct literal value", `m := make(map[string]int); _ = T{M: m}`, ""},
		{"captured by a closure", `m := make(map[string]int); go func() { m["a"] = 1 }()`, ""},
		{"address taken", `m := make(map[string]int); p := &m; _ = p`, ""},
		{"reassigned", `m := make(map[string]int); m = s.M`, ""},
		{"declared twice", `m := make(map[string]int); m["a"] = 1; if true { m := s.M; _ = m["a"] }`, ""},
		{"shadows a parameter", `param := make(map[string]int); param["a"] = 1`, ""},
		{"from a function call", `m := build(); m["a"] = 1`, ""},
		{"range variable", `for _, m := range []map[string]int{} { m["a"] = 1 }`, ""},
		{"method call", `m := make(Counts); m.Reset()`, ""},
		{"one owned, one not", `a := make(map[string]int); b := make(map[string]int); a["x"] = 1; use(b)`, "a"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := strings.Join(ownedIn(t, c.body), ",")
			if got != c.owned {
				t.Errorf("owned = %q, want %q\nbody: %s", got, c.owned, c.body)
			}
		})
	}
}

func TestOwnedMapIsCapturedWithAddOwned(t *testing.T) {
	source := `package sample

func Handle(params map[string]string) int {
	tags := map[string]int{"login": 1}
	tags["seen"]++
	return len(tags) + len(params)
}
`
	result, err := InstrumentFile("sample.go", []byte(source), Options{RuntimeImport: "example.com/dynlog/runtime"})
	if err != nil {
		t.Fatal(err)
	}
	src := string(result.Source)
	if !strings.Contains(src, `_dynlogC.AddOwned("tags", tags)`) {
		t.Errorf("tags should be captured with AddOwned:\n%s", src)
	}
	if !strings.Contains(src, `_dynlogC.Add("params", params)`) || strings.Contains(src, `AddOwned("params"`) {
		t.Errorf("params (a parameter) must use plain Add:\n%s", src)
	}
	for _, probe := range result.Probes {
		for _, v := range probe.Variables {
			if v.Owned != (v.Name == "tags") {
				t.Errorf("manifest line %d: %s owned=%v", probe.Line, v.Name, v.Owned)
			}
		}
	}
}
