package compiler

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/format"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type Variable struct {
	Name string `json:"name"`
	Type string `json:"type,omitempty"`
	// Owned: the variable holds a value created in this call that nothing
	// else can reach, so its map is captured in full. Other maps are
	// captured as their length only (see ownedVariables).
	Owned bool `json:"owned,omitempty"`
}

type Probe struct {
	ID        uint64     `json:"id"`
	Function  string     `json:"function"`
	File      string     `json:"file"`
	Line      int        `json:"line"`
	Column    int        `json:"column"`
	Boundary  string     `json:"boundary"`
	Variables []Variable `json:"variables"`
}

type Manifest struct {
	SchemaVersion int    `json:"schema_version"`
	Generator     string `json:"generator"`
	// BuildID identifies this instrumented build: a hash of its probes. The
	// same value is compiled into the binary, so a centralised probe list can
	// say which build each entry is for.
	BuildID   string   `json:"build_id,omitempty"`
	Package   string   `json:"package"`
	Packages  []string `json:"packages,omitempty"`
	BuildMode string   `json:"build_mode"`
	Probes    []Probe  `json:"probes"`
}

type Options struct {
	RuntimeImport string
	PackageImport string
	RootDir       string
	Include       *regexp.Regexp
}

type Result struct {
	Source  []byte
	Probes  []Probe
	Changed bool
}

// InstrumentFile inserts generated probes before supported statement
// boundaries. The original source file is never modified by this function.
func InstrumentFile(filename string, src []byte, opts Options) (Result, error) {
	if opts.RuntimeImport == "" {
		return Result{}, fmt.Errorf("runtime import path is required")
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.ParseComments|parser.AllErrors|parser.SkipObjectResolution)
	if err != nil {
		return Result{}, err
	}

	alias := chooseAlias(file, opts.RuntimeImport)
	typeInfo := inferTypes(file, fset, opts.PackageImport)
	var probes []Probe
	var gateSpecs []ast.Spec
	newDecls := make([]ast.Decl, 0, len(file.Decls)*2)
	changed := false

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || fn.Name.Name == "init" || hasCompilerDirective(fn) {
			newDecls = append(newDecls, decl)
			continue
		}

		function := functionName(fn)
		if opts.Include != nil && !opts.Include.MatchString(function) {
			newDecls = append(newDecls, decl)
			continue
		}
		traced := cloneFuncDecl(fn)
		ensureParameterNames(traced)
		visible := append(fieldNames(traced.Recv), fieldNames(traced.Type.Params)...)
		visible = append(visible, fieldNames(traced.Type.Results)...)
		functionProbes := make([]Probe, 0)
		if !instrumentBlock(traced.Body, visible, function, filename, fset, typeInfo, alias, &functionProbes) {
			newDecls = append(newDecls, decl)
			continue
		}

		markOwnedVariables(fn, traced.Body, functionProbes)

		// Name previously unnamed parameters only when probes were actually
		// generated; this lets the wrapper forward arguments to its traced copy.
		ensureParameterNames(fn)
		functionID := probeID(filepath.ToSlash(filename), function, 0, 0)
		probeIDs := make([]uint64, 0, len(functionProbes))
		for _, probe := range functionProbes {
			probeIDs = append(probeIDs, probe.ID)
		}
		tracedName := fmt.Sprintf("_dynlogTraced_%x", functionID)
		gateName := fmt.Sprintf("_dynlogGate_%x", functionID)
		traced.Name.Name = tracedName
		traced.Doc = nil
		// The traced copy loads its probe table once on entry; every probe
		// check below is then a slice index, which keeps loops cheap.
		loadState := &ast.AssignStmt{
			Lhs: []ast.Expr{ast.NewIdent(stateVar)},
			Tok: token.DEFINE,
			Rhs: []ast.Expr{&ast.CallExpr{Fun: selector(gateName, "Load")}},
		}
		traced.Body.List = append([]ast.Stmt{loadState}, traced.Body.List...)

		// Cold path executes the original body directly. The traced copy is
		// called only when at least one point in this function is enabled.
		fn.Body.List = append([]ast.Stmt{makeDispatchIf(fn, gateName, tracedName)}, fn.Body.List...)
		newDecls = append(newDecls, fn, traced)
		probes = append(probes, functionProbes...)
		gateSpecs = append(gateSpecs, makeGateRegistration(alias, gateName, functionID, probeIDs))
		changed = true
	}

	// Events are written by a background goroutine. Flush them before the
	// program ends, so short-lived commands do not lose their last events.
	if file.Name.Name == "main" {
		for _, decl := range newDecls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "main" && fn.Body != nil {
				flush := &ast.DeferStmt{Call: &ast.CallExpr{Fun: selector(alias, "Flush")}}
				fn.Body.List = append([]ast.Stmt{flush}, fn.Body.List...)
				changed = true
			}
		}
	}

	if !changed {
		return Result{Source: src, Probes: nil, Changed: false}, nil
	}
	file.Decls = newDecls
	if len(gateSpecs) > 0 {
		file.Decls = append(file.Decls, &ast.GenDecl{Tok: token.VAR, Lparen: token.Pos(1), Specs: gateSpecs})
	}
	addRuntimeImport(file, alias, opts.RuntimeImport)
	var out strings.Builder
	if err := format.Node(&out, fset, file); err != nil {
		return Result{}, err
	}
	return Result{Source: []byte(out.String()), Probes: probes, Changed: true}, nil
}

// cloneFuncDecl deep-copies an AST node while preserving token positions. This
// lets the plain and instrumented copies share the original source locations.
func cloneFuncDecl(fn *ast.FuncDecl) *ast.FuncDecl {
	cloned := cloneValue(reflect.ValueOf(fn)).Interface().(*ast.FuncDecl)
	return cloned
}

func cloneValue(value reflect.Value) reflect.Value {
	switch value.Kind() {
	case reflect.Pointer:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		out := reflect.New(value.Type().Elem())
		out.Elem().Set(cloneValue(value.Elem()))
		return out
	case reflect.Interface:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		out := reflect.New(value.Type()).Elem()
		out.Set(cloneValue(value.Elem()))
		return out
	case reflect.Slice:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		out := reflect.MakeSlice(value.Type(), value.Len(), value.Len())
		for i := 0; i < value.Len(); i++ {
			out.Index(i).Set(cloneValue(value.Index(i)))
		}
		return out
	case reflect.Array:
		out := reflect.New(value.Type()).Elem()
		for i := 0; i < value.Len(); i++ {
			out.Index(i).Set(cloneValue(value.Index(i)))
		}
		return out
	case reflect.Struct:
		out := reflect.New(value.Type()).Elem()
		for i := 0; i < value.NumField(); i++ {
			if out.Field(i).CanSet() && value.Field(i).CanInterface() {
				out.Field(i).Set(cloneValue(value.Field(i)))
			} else if out.Field(i).CanSet() {
				out.Field(i).Set(value.Field(i))
			}
		}
		return out
	default:
		return value
	}
}

func ensureParameterNames(fn *ast.FuncDecl) {
	used := map[string]bool{}
	if fn.Recv != nil {
		for _, field := range fn.Recv.List {
			for _, name := range field.Names {
				if name.Name != "_" {
					used[name.Name] = true
				}
			}
		}
	}
	if fn.Type.Params != nil {
		for _, field := range fn.Type.Params.List {
			for _, name := range field.Names {
				if name.Name != "_" {
					used[name.Name] = true
				}
			}
		}
	}
	if fn.Recv != nil {
		for _, field := range fn.Recv.List {
			if len(field.Names) == 0 {
				field.Names = []*ast.Ident{ast.NewIdent(uniqueGeneratedName("_dynlogReceiver", used))}
			} else {
				for i, name := range field.Names {
					if name.Name == "_" {
						field.Names[i] = ast.NewIdent(uniqueGeneratedName(fmt.Sprintf("_dynlogReceiver%d", i), used))
					}
				}
			}
		}
	}
	if fn.Type.Params != nil {
		index := 0
		for _, field := range fn.Type.Params.List {
			if len(field.Names) == 0 {
				base := fmt.Sprintf("_dynlogArg%d", index)
				field.Names = []*ast.Ident{ast.NewIdent(uniqueGeneratedName(base, used))}
			} else {
				for i, name := range field.Names {
					if name.Name == "_" {
						field.Names[i] = ast.NewIdent(uniqueGeneratedName(fmt.Sprintf("_dynlogArg%d", index+i), used))
					}
				}
			}
			index += len(field.Names)
		}
	}
}

func uniqueGeneratedName(base string, used map[string]bool) string {
	candidate := base
	for i := 1; used[candidate]; i++ {
		candidate = fmt.Sprintf("%s_%d", base, i)
	}
	used[candidate] = true
	return candidate
}

func makeDispatchIf(fn *ast.FuncDecl, gateName, tracedName string) ast.Stmt {
	args := fieldNames(fn.Type.Params)
	receiverName := ""
	if fn.Recv != nil && len(fn.Recv.List) > 0 && len(fn.Recv.List[0].Names) > 0 {
		receiverName = fn.Recv.List[0].Names[0].Name
	}
	variadic := false
	if fn.Type.Params != nil && len(fn.Type.Params.List) > 0 {
		_, variadic = fn.Type.Params.List[len(fn.Type.Params.List)-1].Type.(*ast.Ellipsis)
	}
	tracedCall := makeHelperCall(receiverName, fn.Recv != nil, tracedName, args, variadic, typeParameterNames(fn.Type.TypeParams))
	thenBody := []ast.Stmt{}
	if fn.Type.Results != nil && len(fn.Type.Results.List) > 0 {
		thenBody = append(thenBody, &ast.ReturnStmt{Results: []ast.Expr{tracedCall}})
	} else {
		thenBody = append(thenBody, &ast.ExprStmt{X: tracedCall}, &ast.ReturnStmt{})
	}
	condition := &ast.CallExpr{Fun: selector(gateName, "Enabled")}
	return &ast.IfStmt{Cond: condition, Body: &ast.BlockStmt{List: thenBody}}
}

func typeParameterNames(list *ast.FieldList) []string {
	var names []string
	if list == nil {
		return names
	}
	for _, field := range list.List {
		for _, name := range field.Names {
			names = append(names, name.Name)
		}
	}
	return names
}

func makeHelperCall(receiver string, isMethod bool, helper string, args []string, variadic bool, typeArgs []string) *ast.CallExpr {
	var function ast.Expr = ast.NewIdent(helper)
	if isMethod {
		function = &ast.SelectorExpr{X: ast.NewIdent(receiver), Sel: ast.NewIdent(helper)}
	} else if len(typeArgs) == 1 {
		function = &ast.IndexExpr{X: function, Index: ast.NewIdent(typeArgs[0])}
	} else if len(typeArgs) > 1 {
		indices := make([]ast.Expr, 0, len(typeArgs))
		for _, name := range typeArgs {
			indices = append(indices, ast.NewIdent(name))
		}
		function = &ast.IndexListExpr{X: function, Indices: indices}
	}
	callArgs := make([]ast.Expr, 0, len(args))
	for _, arg := range args {
		callArgs = append(callArgs, ast.NewIdent(arg))
	}
	call := &ast.CallExpr{Fun: function, Args: callArgs}
	if variadic {
		call.Ellipsis = token.Pos(1)
	}
	return call
}

func makeGateRegistration(alias, gateName string, functionID uint64, probeIDs []uint64) ast.Spec {
	args := []ast.Expr{
		&ast.BasicLit{Kind: token.INT, Value: strconv.FormatUint(functionID, 10)},
		&ast.CompositeLit{Type: &ast.ArrayType{Elt: ast.NewIdent("uint64")}, Elts: make([]ast.Expr, 0, len(probeIDs))},
	}
	list := args[1].(*ast.CompositeLit)
	for _, id := range probeIDs {
		list.Elts = append(list.Elts, &ast.BasicLit{Kind: token.INT, Value: strconv.FormatUint(id, 10)})
	}
	call := &ast.CallExpr{Fun: selector(alias, "RegisterFunction"), Args: args}
	return &ast.ValueSpec{Names: []*ast.Ident{ast.NewIdent(gateName)}, Values: []ast.Expr{call}}
}

func hasCompilerDirective(fn *ast.FuncDecl) bool {
	if fn.Doc == nil {
		return false
	}
	for _, comment := range fn.Doc.List {
		text := comment.Text
		if strings.Contains(text, "go:linkname") || strings.Contains(text, "go:nosplit") || strings.Contains(text, "go:systemstack") || strings.Contains(text, "go:wasmexport") {
			return true
		}
	}
	return false
}

func inferTypes(file *ast.File, fset *token.FileSet, packagePath string) *types.Info {
	info := &types.Info{Scopes: make(map[ast.Node]*types.Scope), Types: make(map[ast.Expr]types.TypeAndValue), Defs: make(map[*ast.Ident]types.Object), Uses: make(map[*ast.Ident]types.Object)}
	pkg := packagePath
	if pkg == "" {
		pkg = file.Name.Name
	}
	config := &types.Config{Importer: importer.Default(), Error: func(error) {}}
	_, _ = config.Check(pkg, fset, []*ast.File{file}, info)
	return info
}

func typeAt(info *types.Info, pos token.Pos, name string) types.Type {
	if info == nil {
		return nil
	}
	var best *types.Scope
	bestWidth := token.Pos(1 << 62)
	for _, scope := range info.Scopes {
		if scope == nil || pos < scope.Pos() || pos > scope.End() {
			continue
		}
		width := scope.End() - scope.Pos()
		if width > bestWidth {
			continue
		}
		_, obj := scope.LookupParent(name, pos)
		if obj != nil {
			best = scope
			bestWidth = width
		}
	}
	if best == nil {
		return nil
	}
	_, obj := best.LookupParent(name, pos)
	if obj == nil {
		return nil
	}
	return obj.Type()
}

func instrumentBlock(block *ast.BlockStmt, inherited []string, function, filename string, fset *token.FileSet, typeInfo *types.Info, alias string, probes *[]Probe) bool {
	if block == nil {
		return false
	}
	visible := uniqueNames(inherited)
	out := make([]ast.Stmt, 0, len(block.List)*2)
	changed := false
	for _, stmt := range block.List {
		if len(visible) > 0 {
			probe, probeStmt := makeProbe(stmt, visible, function, filename, fset, typeInfo, len(*probes))
			if probeStmt != nil {
				out = append(out, probeStmt)
				*probes = append(*probes, probe)
				changed = true
			}
		}
		if instrumentNested(stmt, visible, function, filename, fset, typeInfo, alias, probes) {
			changed = true
		}
		out = append(out, stmt)
		visible = addDefinedNames(visible, stmt)
	}
	if changed {
		block.List = out
	}
	return changed
}

func instrumentNested(stmt ast.Stmt, visible []string, function, filename string, fset *token.FileSet, typeInfo *types.Info, alias string, probes *[]Probe) bool {
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		return instrumentBlock(s, visible, function, filename, fset, typeInfo, alias, probes)
	case *ast.IfStmt:
		inner := append([]string{}, visible...)
		inner = addDefinedNames(inner, s.Init)
		changed := instrumentBlock(s.Body, inner, function, filename, fset, typeInfo, alias, probes)
		if elseBlock, ok := s.Else.(*ast.BlockStmt); ok {
			if instrumentBlock(elseBlock, inner, function, filename, fset, typeInfo, alias, probes) {
				changed = true
			}
		} else if elseIf, ok := s.Else.(*ast.IfStmt); ok {
			if instrumentNested(elseIf, inner, function, filename, fset, typeInfo, alias, probes) {
				changed = true
			}
		}
		return changed
	case *ast.ForStmt:
		inner := append([]string{}, visible...)
		inner = addDefinedNames(inner, s.Init)
		return instrumentBlock(s.Body, inner, function, filename, fset, typeInfo, alias, probes)
	case *ast.RangeStmt:
		inner := append([]string{}, visible...)
		if s.Tok == token.DEFINE {
			inner = append(inner, namesFromExpr(s.Key)...)
			inner = append(inner, namesFromExpr(s.Value)...)
		}
		return instrumentBlock(s.Body, inner, function, filename, fset, typeInfo, alias, probes)
	case *ast.SwitchStmt:
		inner := append([]string{}, visible...)
		inner = addDefinedNames(inner, s.Init)
		changed := false
		for _, item := range s.Body.List {
			clause := item.(*ast.CaseClause)
			b := &ast.BlockStmt{List: clause.Body}
			if instrumentBlock(b, inner, function, filename, fset, typeInfo, alias, probes) {
				clause.Body = b.List
				changed = true
			}
		}
		return changed
	case *ast.TypeSwitchStmt:
		inner := append([]string{}, visible...)
		inner = addDefinedNames(inner, s.Init)
		changed := false
		for _, item := range s.Body.List {
			clause := item.(*ast.CaseClause)
			caseVars := append([]string{}, inner...)
			if assign, ok := s.Assign.(*ast.AssignStmt); ok && assign.Tok == token.DEFINE {
				for _, lhs := range assign.Lhs {
					caseVars = append(caseVars, namesFromExpr(lhs)...)
				}
			}
			b := &ast.BlockStmt{List: clause.Body}
			if instrumentBlock(b, caseVars, function, filename, fset, typeInfo, alias, probes) {
				clause.Body = b.List
				changed = true
			}
		}
		return changed
	case *ast.SelectStmt:
		changed := false
		for _, item := range s.Body.List {
			clause := item.(*ast.CommClause)
			caseVars := append([]string{}, visible...)
			caseVars = addDefinedNames(caseVars, clause.Comm)
			b := &ast.BlockStmt{List: clause.Body}
			if instrumentBlock(b, caseVars, function, filename, fset, typeInfo, alias, probes) {
				clause.Body = b.List
				changed = true
			}
		}
		return changed
	case *ast.LabeledStmt:
		return instrumentNested(s.Stmt, visible, function, filename, fset, typeInfo, alias, probes)
	default:
		return false
	}
}

// Names of generated locals in traced copies.
const (
	stateVar   = "_dynlogS" // the function's probe table, loaded once on entry
	captureVar = "_dynlogC" // one event, scoped to a single probe
)

// makeProbe builds, before stmt:
//
//	if _dynlogS.On(index) {
//		if _dynlogC := _dynlogS.Begin(index); _dynlogC != nil {
//			_dynlogC.Add("x", x)
//			...
//			_dynlogC.Emit()
//		}
//	}
//
// On (inlined) skips inactive probes without a call. Begin returns nil for a
// rate-limited probe, so nothing inside runs. Add encodes a variable only if
// it was selected; passing it costs a copy into an interface, which happens
// only on admitted events (bounded by the probe's rate). One call per
// variable keeps the generated code, and so the binary, small.
func makeProbe(stmt ast.Stmt, vars []string, function, filename string, fset *token.FileSet, typeInfo *types.Info, index int) (Probe, ast.Stmt) {
	pos := fset.Position(stmt.Pos())
	rel := filename
	if filepath.IsAbs(filename) {
		if cwd, err := os.Getwd(); err == nil {
			if r, err := filepath.Rel(cwd, filename); err == nil {
				rel = r
			}
		}
	}
	id := probeID(rel, function, pos.Line, pos.Column)
	probe := Probe{ID: id, Function: function, File: filepath.ToSlash(rel), Line: pos.Line, Column: pos.Column, Boundary: "before_statement"}
	for _, name := range uniqueNames(vars) {
		variable := Variable{Name: name}
		if typ := typeAt(typeInfo, stmt.Pos(), name); typ != nil {
			variable.Type = typ.String()
		}
		probe.Variables = append(probe.Variables, variable)
	}

	body := make([]ast.Stmt, 0, len(probe.Variables)+1)
	for _, variable := range probe.Variables {
		nameLit := &ast.BasicLit{Kind: token.STRING, Value: strconv.Quote(variable.Name)}
		add := &ast.CallExpr{Fun: selector(captureVar, "Add"), Args: []ast.Expr{nameLit, ast.NewIdent(variable.Name)}}
		body = append(body, &ast.ExprStmt{X: add})
	}
	body = append(body, &ast.ExprStmt{X: &ast.CallExpr{Fun: selector(captureVar, "Emit")}})

	begin := &ast.AssignStmt{
		Lhs: []ast.Expr{ast.NewIdent(captureVar)},
		Tok: token.DEFINE,
		Rhs: []ast.Expr{&ast.CallExpr{
			Fun:  selector(stateVar, "Begin"),
			Args: []ast.Expr{&ast.BasicLit{Kind: token.INT, Value: strconv.Itoa(index)}},
		}},
	}
	notNil := &ast.BinaryExpr{X: ast.NewIdent(captureVar), Op: token.NEQ, Y: ast.NewIdent("nil")}
	capture := &ast.IfStmt{Init: begin, Cond: notNil, Body: &ast.BlockStmt{List: body}}
	// On is inlined by the Go compiler, so the common case (this probe is
	// off) costs no function call even inside a hot loop.
	on := &ast.CallExpr{Fun: selector(stateVar, "On"), Args: []ast.Expr{&ast.BasicLit{Kind: token.INT, Value: strconv.Itoa(index)}}}
	return probe, &ast.IfStmt{Cond: on, Body: &ast.BlockStmt{List: []ast.Stmt{capture}}}
}

// markOwnedVariables switches the capture of owned variables (see
// ownedVariables) from Add to AddOwned, and marks them in the manifest. fn is
// the original function, analysed before any generated code is added to it.
func markOwnedVariables(fn *ast.FuncDecl, traced *ast.BlockStmt, probes []Probe) {
	owned := ownedVariables(fn)
	if len(owned) == 0 {
		return
	}
	for i := range probes {
		for j := range probes[i].Variables {
			probes[i].Variables[j].Owned = owned[probes[i].Variables[j].Name]
		}
	}
	ast.Inspect(traced, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Add" {
			return true
		}
		if x, ok := sel.X.(*ast.Ident); !ok || x.Name != captureVar {
			return true
		}
		if name, ok := call.Args[1].(*ast.Ident); ok && owned[name.Name] {
			sel.Sel = ast.NewIdent("AddOwned")
		}
		return true
	})
}

func probeID(file, function string, line, col int) uint64 {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%s|%s|%d|%d", filepath.ToSlash(file), function, line, col)
	id := h.Sum64()
	if id == 0 {
		return 1
	}
	return id
}

func selector(pkg, name string) ast.Expr {
	return &ast.SelectorExpr{X: ast.NewIdent(pkg), Sel: ast.NewIdent(name)}
}

func fieldNames(list *ast.FieldList) []string {
	var out []string
	if list == nil {
		return out
	}
	for _, field := range list.List {
		for _, name := range field.Names {
			if name.Name != "_" {
				out = append(out, name.Name)
			}
		}
	}
	return out
}

func namesFromExpr(expr ast.Expr) []string {
	var out []string
	switch e := expr.(type) {
	case *ast.Ident:
		if e.Name != "_" {
			out = append(out, e.Name)
		}
	case *ast.ParenExpr:
		out = append(out, namesFromExpr(e.X)...)
	}
	return out
}

func addDefinedNames(visible []string, stmt ast.Stmt) []string {
	if stmt == nil {
		return visible
	}
	switch s := stmt.(type) {
	case *ast.DeclStmt:
		gen, ok := s.Decl.(*ast.GenDecl)
		if !ok || (gen.Tok != token.VAR && gen.Tok != token.CONST) {
			return visible
		}
		for _, spec := range gen.Specs {
			if value, ok := spec.(*ast.ValueSpec); ok {
				for _, name := range value.Names {
					if name.Name != "_" {
						visible = append(visible, name.Name)
					}
				}
			}
		}
	case *ast.AssignStmt:
		if s.Tok == token.DEFINE {
			for _, lhs := range s.Lhs {
				visible = append(visible, namesFromExpr(lhs)...)
			}
		}
	}
	return uniqueNames(visible)
}

func uniqueNames(names []string) []string {
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		if name == "" || name == "_" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func functionName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	return fmt.Sprintf("(%s).%s", expressionString(fn.Recv.List[0].Type), fn.Name.Name)
}

func expressionString(expr ast.Expr) string {
	var b strings.Builder
	_ = format.Node(&b, token.NewFileSet(), expr)
	return b.String()
}

func chooseAlias(file *ast.File, _ string) string {
	// Choose an identifier that does not appear anywhere in the file. This
	// avoids shadowing by local variables as well as package declarations.
	used := map[string]bool{"_": true, ".": true}
	ast.Inspect(file, func(node ast.Node) bool {
		if ident, ok := node.(*ast.Ident); ok {
			used[ident.Name] = true
		}
		return true
	})
	for i := 0; ; i++ {
		candidate := "dynlogrt"
		if i > 0 {
			candidate = fmt.Sprintf("dynlogrt%d", i)
		}
		if !used[candidate] {
			return candidate
		}
	}
}

func addRuntimeImport(file *ast.File, alias, importPath string) {
	spec := &ast.ImportSpec{Name: ast.NewIdent(alias), Path: &ast.BasicLit{Kind: token.STRING, Value: strconv.Quote(importPath)}}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if ok && gen.Tok == token.IMPORT && gen.Lparen.IsValid() {
			gen.Specs = append(gen.Specs, spec)
			file.Imports = append(file.Imports, spec)
			return
		}
	}
	gen := &ast.GenDecl{Tok: token.IMPORT, Specs: []ast.Spec{spec}}
	file.Decls = append([]ast.Decl{gen}, file.Decls...)
	file.Imports = append(file.Imports, spec)
}

// WriteManifest writes a stable, readable probe catalog.
func WriteManifest(path string, manifest Manifest) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

// IsGoSource reports whether the provided file is eligible for the first MVP.
func IsGoSource(info fs.FileInfo) bool {
	return info != nil && !info.IsDir() && strings.HasSuffix(info.Name(), ".go")
}
