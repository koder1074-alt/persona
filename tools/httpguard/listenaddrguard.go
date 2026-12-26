// listenaddrguard.go enforces that extension listeners bind to loopback
// addresses unless an extension explicitly owns a network-facing service.
// It recognizes net.Listen, net.ListenConfig.Listen, http.ListenAndServe and
// http.ListenAndServeTLS, keyed http.Server.Addr fields, and assignments to
// srv.Addr on a provably http.Server value.
//
// The scanner follows the file's real net, net/http and fmt import aliases,
// dot imports and lexical shadowing. It keeps abstract address values through
// local assignments, net.JoinHostPort and simple fmt.Sprintf constructions,
// merges branch paths conservatively, and never writes a value observed
// inside a closure back to an outer scope.
package httpguard

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	// ListenAddrGuardKindWildcard classifies a listener bound to an unspecified host.
	ListenAddrGuardKindWildcard FindingKind = "listenaddrguard_wildcard_listen"

	// ListenAddrGuardBaselineFilename is the shrink-only baseline file name.
	ListenAddrGuardBaselineFilename = "wildcard_listen_baseline.json"

	// ListenAddrGuardBaselinePath is the repository-relative baseline path.
	ListenAddrGuardBaselinePath = "tools/httpguard/" + ListenAddrGuardBaselineFilename

	listenAddrGuardUpdateEnv = "UPDATE_LISTENADDRGUARD_BASELINE"
)

const listenAddrGuardBaselineDescription = "Shrink-only baseline of wildcard or empty-host listeners in extensions/ non-test Go code: net.Listen and net.ListenConfig.Listen for TCP/UDP/IP networks, http.ListenAndServe/ListenAndServeTLS, http.Server literals with Addr, and proven http.Server Addr assignments. Loopback addresses (127.0.0.0/8, ::1 and localhost) and runtime-only configuration or function parameters without a wildcard fallback are allowed. Entries here are deliberately retained for explicitly network-facing services, avoided directories or open-PR collisions. Counts may stay the same or decrease, never increase; files not listed allow 0."

type listenAddrGuardAddressClass int

const (
	listenAddrGuardAddressUnknown listenAddrGuardAddressClass = iota
	listenAddrGuardAddressWildcard
	listenAddrGuardAddressLoopback
	listenAddrGuardAddressOther
)

type listenAddrGuardAddress struct {
	class listenAddrGuardAddressClass
	text  string
}

type listenAddrGuardServerType int

const (
	listenAddrGuardTypeUnknown listenAddrGuardServerType = iota
	listenAddrGuardTypeHTTPServer
	listenAddrGuardTypeNetListenConfig
)

type listenAddrGuardScope struct {
	parent  *listenAddrGuardScope
	objects map[*ast.Object]bool
	names   map[string]*ast.Object
}

type listenAddrGuardImports struct {
	names map[string]string
	dot   map[string]bool
}

type listenAddrGuardFlow struct {
	fset    *token.FileSet
	relPath string

	imports listenAddrGuardImports

	findings []Finding
	seen     map[string]bool

	scope *listenAddrGuardScope

	values map[*ast.Object]listenAddrGuardAddress
	types  map[*ast.Object]listenAddrGuardServerType
}

// ScanListenAddrGuardFile parses one Go source buffer and returns every
// wildcard-listener finding.
func ScanListenAddrGuardFile(relPath string, src []byte) ([]Finding, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, relPath, src, 0)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", relPath, err)
	}
	return listenAddrGuardScanAST(fset, relPath, file), nil
}

// ScanListenAddrGuardExtensionsDir walks extensions/ under repoRoot and
// returns findings for all non-test Go files, excluding testdata directories.
func ScanListenAddrGuardExtensionsDir(repoRoot string) ([]Finding, int, error) {
	extRoot := filepath.Join(repoRoot, "extensions")
	var findings []Finding
	checked := 0

	err := filepath.WalkDir(extRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(repoRoot, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		checked++
		fileFindings, err := ScanListenAddrGuardFile(rel, src)
		if err != nil {
			return err
		}
		findings = append(findings, fileFindings...)
		return nil
	})
	if err != nil {
		return nil, checked, err
	}

	sort.Slice(findings, func(i, j int) bool {
		if findings[i].File != findings[j].File {
			return findings[i].File < findings[j].File
		}
		if findings[i].Line != findings[j].Line {
			return findings[i].Line < findings[j].Line
		}
		return findings[i].Kind < findings[j].Kind
	})
	return findings, checked, nil
}

// EvaluateListenAddrGuardBaseline compares findings with a shrink-only
// baseline. Both excess findings and stale allowance are blocking.
func EvaluateListenAddrGuardBaseline(findings []Finding, baseline map[string]int) []string {
	actual := CountByFile(findings)
	byFile := make(map[string][]Finding)
	for _, finding := range findings {
		byFile[finding.File] = append(byFile[finding.File], finding)
	}

	seen := make(map[string]bool, len(actual)+len(baseline))
	var files []string
	for file := range actual {
		seen[file] = true
		files = append(files, file)
	}
	for file := range baseline {
		if !seen[file] {
			files = append(files, file)
		}
	}
	slices.Sort(files)

	var problems []string
	for _, file := range files {
		got := actual[file]
		limit := baseline[file]
		switch {
		case got > limit:
			var details []string
			for _, finding := range byFile[file] {
				details = append(details, finding.String())
			}
			problems = append(problems, fmt.Sprintf(
				"%s: found %d wildcard listener(s), baseline allows %d (%s); bind loopback (127.0.0.1 or ::1) unless the service is explicitly network-facing and recorded in %s",
				file, got, limit, strings.Join(details, "; "), ListenAddrGuardBaselineFilename,
			))
		case got < limit:
			problems = append(problems, fmt.Sprintf(
				"%s: improved below baseline (%d -> %d); tighten %s with UPDATE_LISTENADDRGUARD_BASELINE=1 go -C tools test ./httpguard",
				file, limit, got, ListenAddrGuardBaselineFilename,
			))
		}
	}
	return problems
}

func listenAddrGuardScanAST(fset *token.FileSet, relPath string, file *ast.File) []Finding {
	flow := &listenAddrGuardFlow{
		fset:    fset,
		relPath: relPath,
		imports: listenAddrGuardImports{
			names: map[string]string{},
			dot:   map[string]bool{},
		},
		seen:   map[string]bool{},
		values: map[*ast.Object]listenAddrGuardAddress{},
		types:  map[*ast.Object]listenAddrGuardServerType{},
		scope: &listenAddrGuardScope{
			objects: map[*ast.Object]bool{},
			names:   map[string]*ast.Object{},
		},
	}
	flow.collectImports(file)

	// Package-level functions occupy the file scope even when declared after
	// the current function. Local identifiers still obey declaration order.
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name != nil && fn.Name.Obj != nil {
			flow.declareObject(fn.Name.Obj, fn.Name.Name, listenAddrGuardAddress{}, listenAddrGuardTypeUnknown)
		}
	}

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Body != nil {
				flow.scanFuncDecl(d)
			}
		case *ast.GenDecl:
			flow.scanGenDecl(d)
		}
	}
	return flow.findings
}

func (f *listenAddrGuardFlow) collectImports(file *ast.File) {
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		switch importPath {
		case "fmt", "net", "net/http":
		default:
			continue
		}

		name := filepath.Base(importPath)
		if spec.Name != nil {
			switch spec.Name.Name {
			case "_":
				continue
			case ".":
				f.imports.dot[importPath] = true
				continue
			default:
				name = spec.Name.Name
			}
		}
		f.imports.names[name] = importPath
	}
}

func (f *listenAddrGuardFlow) scanGenDecl(decl *ast.GenDecl) {
	for _, spec := range decl.Specs {
		valueSpec, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}

		values := make([]listenAddrGuardAddress, len(valueSpec.Values))
		for i, value := range valueSpec.Values {
			f.walkExpr(value)
			values[i] = f.evalExpr(value)
		}

		explicitType := f.typeFromAST(valueSpec.Type)
		for i, name := range valueSpec.Names {
			if name == nil || name.Name == "_" || name.Obj == nil {
				continue
			}
			value := listenAddrGuardAddress{}
			if i < len(values) {
				value = values[i]
			}
			serverType := explicitType
			if serverType == listenAddrGuardTypeUnknown && i < len(valueSpec.Values) {
				serverType = f.inferType(valueSpec.Values[i])
			}
			f.declareObject(name.Obj, name.Name, value, serverType)
		}
	}
}

func (f *listenAddrGuardFlow) scanFuncDecl(fn *ast.FuncDecl) {
	savedValues := cloneListenAddrGuardValues(f.values)
	savedTypes := cloneListenAddrGuardTypes(f.types)

	f.pushScope()
	if fn.Recv != nil {
		f.addFieldList(fn.Recv)
	}
	if fn.Type.Params != nil {
		f.addFieldList(fn.Type.Params)
	}
	if fn.Type.Results != nil {
		f.addFieldList(fn.Type.Results)
	}
	if fn.Body != nil {
		f.walkBlock(fn.Body)
	}
	f.popScope()

	f.values = savedValues
	f.types = savedTypes
}

func (f *listenAddrGuardFlow) addFieldList(fields *ast.FieldList) {
	if fields == nil {
		return
	}
	for _, field := range fields.List {
		serverType := f.typeFromAST(field.Type)
		for _, name := range field.Names {
			if name == nil || name.Name == "_" || name.Obj == nil {
				continue
			}
			f.declareObject(name.Obj, name.Name, listenAddrGuardAddress{}, serverType)
		}
	}
}

func (f *listenAddrGuardFlow) pushScope() {
	f.scope = &listenAddrGuardScope{
		parent:  f.scope,
		objects: map[*ast.Object]bool{},
		names:   map[string]*ast.Object{},
	}
}

func (f *listenAddrGuardFlow) popScope() {
	if f.scope == nil || f.scope.parent == nil {
		return
	}
	for obj := range f.scope.objects {
		delete(f.values, obj)
		delete(f.types, obj)
	}
	f.scope = f.scope.parent
}

func (f *listenAddrGuardFlow) declareObject(obj *ast.Object, name string, value listenAddrGuardAddress, serverType listenAddrGuardServerType) {
	if obj == nil {
		return
	}
	f.scope.objects[obj] = true
	f.scope.names[name] = obj
	f.values[obj] = value
	f.types[obj] = serverType
}

func (f *listenAddrGuardFlow) lookupObject(obj *ast.Object) *listenAddrGuardScope {
	if obj == nil {
		return nil
	}
	for scope := f.scope; scope != nil; scope = scope.parent {
		if scope.objects[obj] {
			return scope
		}
	}
	return nil
}

func (f *listenAddrGuardFlow) lookupName(name string) *ast.Object {
	for scope := f.scope; scope != nil; scope = scope.parent {
		if obj := scope.names[name]; obj != nil {
			return obj
		}
	}
	return nil
}

func (f *listenAddrGuardFlow) walkBlock(block *ast.BlockStmt) {
	if block == nil {
		return
	}
	f.pushScope()
	defer f.popScope()
	for _, stmt := range block.List {
		f.walkStmt(stmt)
	}
}

func (f *listenAddrGuardFlow) walkStmt(stmt ast.Stmt) {
	if stmt == nil {
		return
	}
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		f.walkBlock(s)
	case *ast.ExprStmt:
		f.walkExpr(s.X)
	case *ast.ReturnStmt:
		for _, expr := range s.Results {
			f.walkExpr(expr)
		}
	case *ast.AssignStmt:
		f.walkAssign(s)
	case *ast.DeclStmt:
		if gen, ok := s.Decl.(*ast.GenDecl); ok {
			f.scanGenDecl(gen)
		}
	case *ast.IfStmt:
		f.walkIf(s)
	case *ast.ForStmt:
		f.walkFor(s)
	case *ast.RangeStmt:
		f.walkRange(s)
	case *ast.SwitchStmt:
		f.walkSwitch(s)
	case *ast.TypeSwitchStmt:
		f.walkTypeSwitch(s)
	case *ast.SelectStmt:
		f.walkSelect(s)
	case *ast.GoStmt:
		f.walkExpr(s.Call)
	case *ast.DeferStmt:
		f.walkExpr(s.Call)
	case *ast.SendStmt:
		f.walkExpr(s.Chan)
		f.walkExpr(s.Value)
	case *ast.IncDecStmt:
		f.walkExpr(s.X)
	case *ast.LabeledStmt:
		f.walkStmt(s.Stmt)
	case *ast.BranchStmt:
	case *ast.EmptyStmt:
	default:
		// Keep unknown statement nodes covered while still isolating closures.
		f.walkNode(stmt)
	}
}

func (f *listenAddrGuardFlow) walkNode(node ast.Node) {
	if node == nil {
		return
	}
	ast.Inspect(node, func(n ast.Node) bool {
		if n == nil {
			return true
		}
		if lit, ok := n.(*ast.FuncLit); ok {
			f.analyzeFuncLit(lit)
			return false
		}
		if call, ok := n.(*ast.CallExpr); ok {
			f.checkCall(call)
		}
		if composite, ok := n.(*ast.CompositeLit); ok {
			f.checkComposite(composite)
		}
		return true
	})
}

func (f *listenAddrGuardFlow) walkExpr(expr ast.Expr) {
	f.walkNode(expr)
}

func (f *listenAddrGuardFlow) walkAssign(stmt *ast.AssignStmt) {
	values := make([]listenAddrGuardAddress, len(stmt.Rhs))
	for i, rhs := range stmt.Rhs {
		f.walkExpr(rhs)
		values[i] = f.evalExpr(rhs)
	}

	for i, lhs := range stmt.Lhs {
		f.walkExpr(lhs)
		value := listenAddrGuardAddress{}
		if i < len(values) {
			value = values[i]
		}

		switch target := lhs.(type) {
		case *ast.Ident:
			if target.Name == "_" || target.Obj == nil {
				continue
			}
			rhsExpr := listenAddrGuardRHSAt(stmt.Rhs, i)
			if stmt.Tok == token.DEFINE {
				serverType := f.inferType(rhsExpr)
				f.declareObject(target.Obj, target.Name, value, serverType)
			} else if scope := f.lookupObject(target.Obj); scope != nil {
				f.values[target.Obj] = value
				if serverType := f.inferType(rhsExpr); serverType != listenAddrGuardTypeUnknown {
					f.types[target.Obj] = serverType
				}
			} else {
				f.declareObject(target.Obj, target.Name, value, f.inferType(rhsExpr))
			}
		case *ast.SelectorExpr:
			if stmt.Tok == token.ASSIGN {
				f.checkAddrAssignment(target, stmt.Rhs, i, value)
			}
		}
	}
}

func listenAddrGuardRHSAt(rhs []ast.Expr, index int) ast.Expr {
	if index < len(rhs) {
		return rhs[index]
	}
	return nil
}

func (f *listenAddrGuardFlow) checkAddrAssignment(sel *ast.SelectorExpr, rhs []ast.Expr, index int, value listenAddrGuardAddress) {
	if sel.Sel == nil || sel.Sel.Name != "Addr" {
		return
	}
	if f.typeOfExpr(sel.X) != listenAddrGuardTypeHTTPServer {
		return
	}
	if value.class != listenAddrGuardAddressWildcard {
		return
	}
	pos := sel.Sel.Pos()
	if index < len(rhs) {
		pos = rhs[index].Pos()
	}
	f.addFinding(pos, fmt.Sprintf("srv.Addr assignment %q", value.text))
}

func (f *listenAddrGuardFlow) walkIf(stmt *ast.IfStmt) {
	outerValues := cloneListenAddrGuardValues(f.values)
	outerTypes := cloneListenAddrGuardTypes(f.types)

	f.pushScope()
	if stmt.Init != nil {
		f.walkStmt(stmt.Init)
	}
	f.walkExpr(stmt.Cond)

	beforeValues := cloneListenAddrGuardValues(f.values)
	beforeTypes := cloneListenAddrGuardTypes(f.types)

	f.values = cloneListenAddrGuardValues(beforeValues)
	f.types = cloneListenAddrGuardTypes(beforeTypes)
	f.walkBlock(stmt.Body)
	thenValues := cloneListenAddrGuardValues(f.values)
	thenTypes := cloneListenAddrGuardTypes(f.types)

	f.values = cloneListenAddrGuardValues(beforeValues)
	f.types = cloneListenAddrGuardTypes(beforeTypes)
	if stmt.Else != nil {
		switch elseStmt := stmt.Else.(type) {
		case *ast.BlockStmt:
			f.walkBlock(elseStmt)
		case *ast.IfStmt:
			f.walkIf(elseStmt)
		}
	}
	elseValues := cloneListenAddrGuardValues(f.values)
	elseTypes := cloneListenAddrGuardTypes(f.types)

	f.values = mergeListenAddrGuardMaps(outerValues, beforeValues, thenValues, elseValues)
	f.types = mergeListenAddrGuardTypeMaps(outerTypes, beforeTypes, thenTypes, elseTypes)
	f.popScope()
}

func (f *listenAddrGuardFlow) walkFor(stmt *ast.ForStmt) {
	outerValues := cloneListenAddrGuardValues(f.values)
	outerTypes := cloneListenAddrGuardTypes(f.types)

	f.pushScope()
	if stmt.Init != nil {
		f.walkStmt(stmt.Init)
	}
	f.walkExpr(stmt.Cond)

	beforeValues := cloneListenAddrGuardValues(f.values)
	beforeTypes := cloneListenAddrGuardTypes(f.types)

	f.values = cloneListenAddrGuardValues(beforeValues)
	f.types = cloneListenAddrGuardTypes(beforeTypes)
	f.walkBlock(stmt.Body)
	bodyValues := cloneListenAddrGuardValues(f.values)
	bodyTypes := cloneListenAddrGuardTypes(f.types)

	if stmt.Post != nil {
		f.walkStmt(stmt.Post)
	}
	postValues := cloneListenAddrGuardValues(f.values)
	postTypes := cloneListenAddrGuardTypes(f.types)

	f.values = mergeListenAddrGuardMaps(outerValues, beforeValues, bodyValues, postValues)
	f.types = mergeListenAddrGuardTypeMaps(outerTypes, beforeTypes, bodyTypes, postTypes)
	f.popScope()
}

func (f *listenAddrGuardFlow) walkRange(stmt *ast.RangeStmt) {
	outerValues := cloneListenAddrGuardValues(f.values)
	outerTypes := cloneListenAddrGuardTypes(f.types)

	f.pushScope()
	f.walkExpr(stmt.X)
	if key, ok := stmt.Key.(*ast.Ident); ok && key.Name != "_" && key.Obj != nil {
		f.declareObject(key.Obj, key.Name, listenAddrGuardAddress{}, listenAddrGuardTypeUnknown)
	}
	if value, ok := stmt.Value.(*ast.Ident); ok && value.Name != "_" && value.Obj != nil {
		f.declareObject(value.Obj, value.Name, listenAddrGuardAddress{}, listenAddrGuardTypeUnknown)
	}

	beforeValues := cloneListenAddrGuardValues(f.values)
	beforeTypes := cloneListenAddrGuardTypes(f.types)

	f.values = cloneListenAddrGuardValues(beforeValues)
	f.types = cloneListenAddrGuardTypes(beforeTypes)
	f.walkBlock(stmt.Body)
	bodyValues := cloneListenAddrGuardValues(f.values)
	bodyTypes := cloneListenAddrGuardTypes(f.types)

	f.values = mergeListenAddrGuardMaps(outerValues, beforeValues, bodyValues)
	f.types = mergeListenAddrGuardTypeMaps(outerTypes, beforeTypes, bodyTypes)
	f.popScope()
}

func (f *listenAddrGuardFlow) walkSwitch(stmt *ast.SwitchStmt) {
	outerValues := cloneListenAddrGuardValues(f.values)
	outerTypes := cloneListenAddrGuardTypes(f.types)

	f.pushScope()
	if stmt.Init != nil {
		f.walkStmt(stmt.Init)
	}
	f.walkExpr(stmt.Tag)
	baseValues := cloneListenAddrGuardValues(f.values)
	baseTypes := cloneListenAddrGuardTypes(f.types)

	var branches []map[*ast.Object]listenAddrGuardAddress
	var branchTypes []map[*ast.Object]listenAddrGuardServerType
	for _, item := range stmt.Body.List {
		clause, ok := item.(*ast.CaseClause)
		if !ok {
			continue
		}
		f.values = cloneListenAddrGuardValues(baseValues)
		f.types = cloneListenAddrGuardTypes(baseTypes)
		f.pushScope()
		for _, expr := range clause.List {
			f.walkExpr(expr)
		}
		for _, bodyStmt := range clause.Body {
			f.walkStmt(bodyStmt)
		}
		f.popScope()
		branches = append(branches, cloneListenAddrGuardValues(f.values))
		branchTypes = append(branchTypes, cloneListenAddrGuardTypes(f.types))
	}

	f.values = mergeListenAddrGuardMaps(append([]map[*ast.Object]listenAddrGuardAddress{outerValues, baseValues}, branches...)...)
	f.types = mergeListenAddrGuardTypeMaps(append([]map[*ast.Object]listenAddrGuardServerType{outerTypes, baseTypes}, branchTypes...)...)
	f.popScope()
}

func (f *listenAddrGuardFlow) walkTypeSwitch(stmt *ast.TypeSwitchStmt) {
	outerValues := cloneListenAddrGuardValues(f.values)
	outerTypes := cloneListenAddrGuardTypes(f.types)

	f.pushScope()
	if stmt.Init != nil {
		f.walkStmt(stmt.Init)
	}
	if assign, ok := stmt.Assign.(*ast.AssignStmt); ok {
		f.walkAssign(assign)
	} else if exprStmt, ok := stmt.Assign.(*ast.ExprStmt); ok {
		f.walkExpr(exprStmt.X)
	} else {
		f.walkStmt(stmt.Assign)
	}
	baseValues := cloneListenAddrGuardValues(f.values)
	baseTypes := cloneListenAddrGuardTypes(f.types)

	var branches []map[*ast.Object]listenAddrGuardAddress
	var branchTypes []map[*ast.Object]listenAddrGuardServerType
	for _, item := range stmt.Body.List {
		clause, ok := item.(*ast.CaseClause)
		if !ok {
			continue
		}
		f.values = cloneListenAddrGuardValues(baseValues)
		f.types = cloneListenAddrGuardTypes(baseTypes)
		f.pushScope()
		for _, expr := range clause.List {
			f.walkExpr(expr)
		}
		for _, bodyStmt := range clause.Body {
			f.walkStmt(bodyStmt)
		}
		f.popScope()
		branches = append(branches, cloneListenAddrGuardValues(f.values))
		branchTypes = append(branchTypes, cloneListenAddrGuardTypes(f.types))
	}

	f.values = mergeListenAddrGuardMaps(append([]map[*ast.Object]listenAddrGuardAddress{outerValues, baseValues}, branches...)...)
	f.types = mergeListenAddrGuardTypeMaps(append([]map[*ast.Object]listenAddrGuardServerType{outerTypes, baseTypes}, branchTypes...)...)
	f.popScope()
}

func (f *listenAddrGuardFlow) walkSelect(stmt *ast.SelectStmt) {
	outerValues := cloneListenAddrGuardValues(f.values)
	outerTypes := cloneListenAddrGuardTypes(f.types)
	baseValues := cloneListenAddrGuardValues(f.values)
	baseTypes := cloneListenAddrGuardTypes(f.types)

	var branches []map[*ast.Object]listenAddrGuardAddress
	var branchTypes []map[*ast.Object]listenAddrGuardServerType
	for _, item := range stmt.Body.List {
		clause, ok := item.(*ast.CommClause)
		if !ok {
			continue
		}
		f.values = cloneListenAddrGuardValues(baseValues)
		f.types = cloneListenAddrGuardTypes(baseTypes)
		f.pushScope()
		if clause.Comm != nil {
			f.walkStmt(clause.Comm)
		}
		for _, bodyStmt := range clause.Body {
			f.walkStmt(bodyStmt)
		}
		f.popScope()
		branches = append(branches, cloneListenAddrGuardValues(f.values))
		branchTypes = append(branchTypes, cloneListenAddrGuardTypes(f.types))
	}

	f.values = mergeListenAddrGuardMaps(append([]map[*ast.Object]listenAddrGuardAddress{outerValues, baseValues}, branches...)...)
	f.types = mergeListenAddrGuardTypeMaps(append([]map[*ast.Object]listenAddrGuardServerType{outerTypes, baseTypes}, branchTypes...)...)
}

func (f *listenAddrGuardFlow) analyzeFuncLit(lit *ast.FuncLit) {
	savedValues := cloneListenAddrGuardValues(f.values)
	savedTypes := cloneListenAddrGuardTypes(f.types)

	f.pushScope()
	if lit.Type != nil {
		f.addFieldList(lit.Type.Params)
		f.addFieldList(lit.Type.Results)
	}
	f.walkBlock(lit.Body)
	f.popScope()

	// Writes inside a closure are analyzed for findings but never mutate the
	// outer frame's concrete values.
	f.values = savedValues
	f.types = savedTypes
}

func (f *listenAddrGuardFlow) checkComposite(lit *ast.CompositeLit) {
	if !f.isHTTPType(lit.Type) {
		return
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok || key.Name != "Addr" {
			continue
		}
		address := f.evalExpr(kv.Value)
		if address.class != listenAddrGuardAddressWildcard {
			continue
		}
		f.addFinding(kv.Value.Pos(), fmt.Sprintf("http.Server Addr %q", address.text))
	}
}

func (f *listenAddrGuardFlow) checkCall(call *ast.CallExpr) {
	switch fn := call.Fun.(type) {
	case *ast.SelectorExpr:
		switch {
		case f.isPackageSelector(fn.X, "net") && fn.Sel.Name == "Listen":
			f.checkNetListen(call, 0, 1)
		case f.isPackageSelector(fn.X, "net/http") && fn.Sel.Name == "ListenAndServe":
			f.checkHTTPListen(call, 0, "http.ListenAndServe")
		case f.isPackageSelector(fn.X, "net/http") && fn.Sel.Name == "ListenAndServeTLS":
			f.checkHTTPListen(call, 0, "http.ListenAndServeTLS")
		case fn.Sel.Name == "Listen" && f.typeOfExpr(fn.X) == listenAddrGuardTypeNetListenConfig:
			f.checkNetListen(call, 1, 2)
		}
	case *ast.Ident:
		switch {
		case f.isDotImported("net", fn.Name) && fn.Name == "Listen":
			f.checkNetListen(call, 0, 1)
		case f.isDotImported("net/http", fn.Name) && fn.Name == "ListenAndServe":
			f.checkHTTPListen(call, 0, "ListenAndServe")
		case f.isDotImported("net/http", fn.Name) && fn.Name == "ListenAndServeTLS":
			f.checkHTTPListen(call, 0, "ListenAndServeTLS")
		}
	}
}

func (f *listenAddrGuardFlow) checkNetListen(call *ast.CallExpr, networkIndex, addressIndex int) {
	if len(call.Args) <= addressIndex {
		return
	}
	network := listenAddrGuardAddress{}
	if networkIndex < len(call.Args) {
		network = f.evalExpr(call.Args[networkIndex])
	}
	if !listenAddrGuardIsTCPNetwork(network) {
		return
	}
	address := f.evalExpr(call.Args[addressIndex])
	if address.class != listenAddrGuardAddressWildcard {
		return
	}
	f.addFinding(call.Args[addressIndex].Pos(), fmt.Sprintf("net.Listen(%q, %q)", network.text, address.text))
}

func (f *listenAddrGuardFlow) checkHTTPListen(call *ast.CallExpr, addressIndex int, sink string) {
	if len(call.Args) <= addressIndex {
		return
	}
	address := f.evalExpr(call.Args[addressIndex])
	if address.class != listenAddrGuardAddressWildcard {
		return
	}
	f.addFinding(call.Args[addressIndex].Pos(), fmt.Sprintf("%s(%q)", sink, address.text))
}

func (f *listenAddrGuardFlow) isPackageSelector(expr ast.Expr, importPath string) bool {
	ident, ok := expr.(*ast.Ident)
	if !ok {
		return false
	}
	if ident.Obj != nil && f.lookupObject(ident.Obj) != nil {
		return false
	}
	if f.lookupName(ident.Name) != nil {
		return false
	}
	return f.imports.names[ident.Name] == importPath
}

func (f *listenAddrGuardFlow) isDotImported(importPath, name string) bool {
	if f.lookupName(name) != nil {
		return false
	}
	return f.imports.dot[importPath]
}

func (f *listenAddrGuardFlow) isHTTPType(expr ast.Expr) bool {
	return f.typeFromAST(expr) == listenAddrGuardTypeHTTPServer
}

func (f *listenAddrGuardFlow) typeFromAST(expr ast.Expr) listenAddrGuardServerType {
	for {
		switch t := expr.(type) {
		case *ast.ParenExpr:
			expr = t.X
		case *ast.StarExpr:
			expr = t.X
		case *ast.SelectorExpr:
			if f.isPackageSelector(t.X, "net/http") && t.Sel.Name == "Server" {
				return listenAddrGuardTypeHTTPServer
			}
			if f.isPackageSelector(t.X, "net") && t.Sel.Name == "ListenConfig" {
				return listenAddrGuardTypeNetListenConfig
			}
			return listenAddrGuardTypeUnknown
		case *ast.Ident:
			if f.isDotImported("net/http", t.Name) && t.Name == "Server" {
				return listenAddrGuardTypeHTTPServer
			}
			if f.isDotImported("net", t.Name) && t.Name == "ListenConfig" {
				return listenAddrGuardTypeNetListenConfig
			}
			return listenAddrGuardTypeUnknown
		default:
			return listenAddrGuardTypeUnknown
		}
	}
}

func (f *listenAddrGuardFlow) typeOfExpr(expr ast.Expr) listenAddrGuardServerType {
	switch e := expr.(type) {
	case *ast.Ident:
		if e.Obj != nil {
			return f.types[e.Obj]
		}
	case *ast.ParenExpr:
		return f.typeOfExpr(e.X)
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			return f.typeOfExpr(e.X)
		}
	case *ast.CompositeLit:
		return f.typeFromAST(e.Type)
	case *ast.CallExpr:
		if ident, ok := e.Fun.(*ast.Ident); ok && ident.Name == "new" && len(e.Args) == 1 {
			return f.typeFromAST(e.Args[0])
		}
	case *ast.TypeAssertExpr:
		return f.typeFromAST(e.Type)
	}
	return listenAddrGuardTypeUnknown
}

func (f *listenAddrGuardFlow) inferType(expr ast.Expr) listenAddrGuardServerType {
	return f.typeOfExpr(expr)
}

func (f *listenAddrGuardFlow) evalExpr(expr ast.Expr) listenAddrGuardAddress {
	switch e := expr.(type) {
	case nil:
		return listenAddrGuardAddress{}
	case *ast.ParenExpr:
		return f.evalExpr(e.X)
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			if raw, err := strconv.Unquote(e.Value); err == nil {
				return listenAddrGuardClassifyAddress(raw)
			}
		}
		return listenAddrGuardAddress{}
	case *ast.Ident:
		if e.Obj != nil {
			return f.values[e.Obj]
		}
		return listenAddrGuardAddress{}
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return listenAddrGuardAddress{}
		}
		left := f.evalExpr(e.X)
		if left.class == listenAddrGuardAddressUnknown && left.text == "" {
			return listenAddrGuardAddress{}
		}
		right := f.evalExpr(e.Y)
		return listenAddrGuardClassifyAddress(left.text + right.text)
	case *ast.CallExpr:
		return f.evalCall(e)
	case *ast.SelectorExpr:
		return f.evalSelector(e)
	case *ast.TypeAssertExpr:
		return f.evalExpr(e.X)
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			return f.evalExpr(e.X)
		}
	}
	return listenAddrGuardAddress{}
}

func (f *listenAddrGuardFlow) evalSelector(sel *ast.SelectorExpr) listenAddrGuardAddress {
	if ident, ok := sel.X.(*ast.Ident); ok && f.isPackageSelector(ident, "net") {
		switch sel.Sel.Name {
		case "IPv4zero":
			return listenAddrGuardClassifyAddress("0.0.0.0")
		case "IPv6zero":
			return listenAddrGuardClassifyAddress("::")
		case "IPv4loopback":
			return listenAddrGuardClassifyAddress("127.0.0.1")
		case "IPv6loopback":
			return listenAddrGuardClassifyAddress("::1")
		}
	}
	return listenAddrGuardAddress{}
}

func (f *listenAddrGuardFlow) evalCall(call *ast.CallExpr) listenAddrGuardAddress {
	if f.isNetFunc(call, "JoinHostPort") {
		host := listenAddrGuardAddress{}
		if len(call.Args) > 0 {
			host = f.evalExpr(call.Args[0])
		}
		switch host.class {
		case listenAddrGuardAddressWildcard:
			return listenAddrGuardClassifyAddress(":0")
		case listenAddrGuardAddressLoopback:
			return listenAddrGuardClassifyAddress("127.0.0.1:0")
		case listenAddrGuardAddressOther:
			return host
		default:
			return listenAddrGuardAddress{}
		}
	}
	if f.isFmtSprintf(call) {
		return f.evalSprintf(call)
	}
	return listenAddrGuardAddress{}
}

func (f *listenAddrGuardFlow) isNetFunc(call *ast.CallExpr, name string) bool {
	switch fn := call.Fun.(type) {
	case *ast.SelectorExpr:
		return fn.Sel.Name == name && f.isPackageSelector(fn.X, "net")
	case *ast.Ident:
		return fn.Name == name && f.isDotImported("net", fn.Name)
	}
	return false
}

func (f *listenAddrGuardFlow) isFmtSprintf(call *ast.CallExpr) bool {
	switch fn := call.Fun.(type) {
	case *ast.SelectorExpr:
		return fn.Sel.Name == "Sprintf" && f.isPackageSelector(fn.X, "fmt")
	case *ast.Ident:
		return fn.Name == "Sprintf" && f.isDotImported("fmt", fn.Name)
	}
	return false
}

func (f *listenAddrGuardFlow) evalSprintf(call *ast.CallExpr) listenAddrGuardAddress {
	if len(call.Args) == 0 {
		return listenAddrGuardAddress{}
	}
	format := f.evalExpr(call.Args[0])
	if format.text == "" {
		return listenAddrGuardAddress{}
	}

	args := make([]listenAddrGuardAddress, len(call.Args)-1)
	for i, arg := range call.Args[1:] {
		args[i] = f.evalExpr(arg)
	}

	var builder strings.Builder
	argIndex := 0
	unknownString := false
	runes := []rune(format.text)
	for i := 0; i < len(runes); i++ {
		if runes[i] != '%' {
			builder.WriteRune(runes[i])
			continue
		}
		if i+1 < len(runes) && runes[i+1] == '%' {
			builder.WriteByte('%')
			i++
			continue
		}

		j := i + 1
		for j < len(runes) && !listenAddrGuardIsFormatVerb(runes[j]) {
			j++
		}
		if j >= len(runes) {
			builder.WriteRune('%')
			continue
		}
		verb := runes[j]
		if verb == 's' {
			if argIndex >= len(args) || args[argIndex].text == "" {
				unknownString = true
				argIndex++
				break
			}
			builder.WriteString(args[argIndex].text)
			argIndex++
		} else {
			// Numeric and width verbs carry the port or another non-host value.
			builder.WriteByte('0')
			if argIndex < len(args) {
				argIndex++
			}
		}
		i = j
	}
	if unknownString {
		return listenAddrGuardAddress{}
	}

	text := builder.String()
	if scheme := strings.Index(text, "://"); scheme >= 0 {
		text = text[scheme+3:]
	}
	return listenAddrGuardClassifyAddress(text)
}

func listenAddrGuardIsFormatVerb(r rune) bool {
	switch r {
	case 'v', 's', 'T', 't', 'b', 'c', 'd', 'o', 'O', 'x', 'X', 'U', 'e', 'E', 'f', 'F', 'g', 'G', 'p', 'q', 'w':
		return true
	default:
		return false
	}
}

func listenAddrGuardClassifyAddress(raw string) listenAddrGuardAddress {
	text := strings.TrimSpace(raw)
	if text == "" {
		return listenAddrGuardAddress{class: listenAddrGuardAddressWildcard, text: text}
	}

	host := text
	if parsedHost, _, err := net.SplitHostPort(text); err == nil {
		host = parsedHost
	} else {
		host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	}

	if ip := net.ParseIP(host); ip != nil {
		switch {
		case ip.IsUnspecified():
			return listenAddrGuardAddress{class: listenAddrGuardAddressWildcard, text: text}
		case ip.IsLoopback():
			return listenAddrGuardAddress{class: listenAddrGuardAddressLoopback, text: text}
		default:
			return listenAddrGuardAddress{class: listenAddrGuardAddressOther, text: text}
		}
	}

	switch strings.ToLower(host) {
	case "localhost":
		return listenAddrGuardAddress{class: listenAddrGuardAddressLoopback, text: text}
	case "", "0.0.0.0", "::":
		return listenAddrGuardAddress{class: listenAddrGuardAddressWildcard, text: text}
	default:
		return listenAddrGuardAddress{class: listenAddrGuardAddressUnknown, text: text}
	}
}

func listenAddrGuardIsTCPNetwork(address listenAddrGuardAddress) bool {
	switch strings.ToLower(strings.TrimSpace(address.text)) {
	case "tcp", "tcp4", "tcp6", "udp", "udp4", "udp6", "ip", "ip4", "ip6":
		return true
	default:
		return false
	}
}

func (f *listenAddrGuardFlow) addFinding(pos token.Pos, detail string) {
	position := f.fset.Position(pos)
	key := fmt.Sprintf("%d:%d:%s", position.Offset, position.Line, detail)
	if f.seen[key] {
		return
	}
	f.seen[key] = true
	f.findings = append(f.findings, Finding{
		File:   f.relPath,
		Line:   position.Line,
		Kind:   ListenAddrGuardKindWildcard,
		Detail: detail,
	})
}

func cloneListenAddrGuardValues(in map[*ast.Object]listenAddrGuardAddress) map[*ast.Object]listenAddrGuardAddress {
	out := make(map[*ast.Object]listenAddrGuardAddress, len(in))
	for obj, value := range in {
		out[obj] = value
	}
	return out
}

func cloneListenAddrGuardTypes(in map[*ast.Object]listenAddrGuardServerType) map[*ast.Object]listenAddrGuardServerType {
	out := make(map[*ast.Object]listenAddrGuardServerType, len(in))
	for obj, value := range in {
		out[obj] = value
	}
	return out
}

func mergeListenAddrGuardMaps(maps ...map[*ast.Object]listenAddrGuardAddress) map[*ast.Object]listenAddrGuardAddress {
	out := map[*ast.Object]listenAddrGuardAddress{}
	for _, state := range maps {
		for obj, value := range state {
			existing, ok := out[obj]
			if !ok {
				out[obj] = value
				continue
			}
			out[obj] = mergeListenAddrGuardAddress(existing, value)
		}
	}
	return out
}

func mergeListenAddrGuardTypeMaps(maps ...map[*ast.Object]listenAddrGuardServerType) map[*ast.Object]listenAddrGuardServerType {
	out := map[*ast.Object]listenAddrGuardServerType{}
	for _, state := range maps {
		for obj, value := range state {
			existing, ok := out[obj]
			if !ok || existing == listenAddrGuardTypeUnknown {
				out[obj] = value
				continue
			}
			if value != listenAddrGuardTypeUnknown && value != existing {
				out[obj] = listenAddrGuardTypeUnknown
			}
		}
	}
	return out
}

func mergeListenAddrGuardAddress(a, b listenAddrGuardAddress) listenAddrGuardAddress {
	if a.class == listenAddrGuardAddressWildcard || b.class == listenAddrGuardAddressWildcard {
		text := a.text
		if text == "" {
			text = b.text
		}
		return listenAddrGuardAddress{class: listenAddrGuardAddressWildcard, text: text}
	}
	if a.class == listenAddrGuardAddressLoopback && b.class == listenAddrGuardAddressLoopback {
		return a
	}
	if a.class == listenAddrGuardAddressOther && b.class == listenAddrGuardAddressOther {
		return a
	}
	return listenAddrGuardAddress{}
}
