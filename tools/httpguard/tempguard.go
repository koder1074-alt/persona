// Package httpguard enforces safe temporary-file and temporary-directory
// handling across top-level extensions/ using Go's AST parser and a
// shrink-only baseline ratchet. This file is the standalone tempguard
// platform gate; every symbol introduced here carries the tempGuard/
// TempGuard prefix so it cannot collide with the other httpguard guards.
package httpguard

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// TempGuardBaselineFilename is the shrink-only baseline for this gate.
const TempGuardBaselineFilename = "insecure_temp_baseline.json"

const tempGuardBaselineDescription = "Shrink-only baseline of insecure temporary-file usage in extensions/ non-test Go code. Counts may stay the same or decrease, never increase; files not listed allow 0. It covers (1) predictable shared temporary paths derived from os.TempDir() or /tmp, /var/tmp literals passed to os.WriteFile, os.OpenFile with create/unknown flags, os.Create, os.Mkdir or os.MkdirAll, and (2) os.CreateTemp/os.MkdirTemp resources that are neither removed/renamed in the same function nor escaped to an owner. Prefer os.CreateTemp/os.MkdirTemp or the extension's private data directory for shared-path writes, and always defer os.Remove/os.RemoveAll or rename the temp file into place. Entries here are extensions deliberately left untouched (avoided directories, open-PR collisions or compatibility-justified code). Regenerate with UPDATE_TEMPGUARD_BASELINE=1 go -C tools test ./httpguard."

// Finding kinds emitted by the tempguard gate. The identifiers are part of
// the public gate contract; all other symbols in this file are prefixed.
const (
	KindPredictableTempPath FindingKind = "predictable_temp_path"
	KindUnremovedTemp       FindingKind = "unremoved_temp_resource"
)

// tempGuardSinks lists the shared-path write/create calls and the argument
// index holding the path.
var tempGuardSinks = map[string]tempGuardSink{
	"WriteFile": {pathIdx: 0, flagsIdx: -1},
	"Create":    {pathIdx: 0, flagsIdx: -1},
	"Mkdir":     {pathIdx: 0, flagsIdx: -1},
	"MkdirAll":  {pathIdx: 0, flagsIdx: -1},
	"OpenFile":  {pathIdx: 0, flagsIdx: 1},
}

type tempGuardSink struct {
	pathIdx  int
	flagsIdx int // -1 when the call has no flags argument
}

// tempGuardPathRoots are the shared temporary roots unsafe as fixed paths.
var tempGuardPathRoots = []string{"/tmp", "/var/tmp"}

// tempGuardOSFlagValues lists the stable Unix open flags used to decide
// whether O_CREATE is present without depending on platform constants.
var tempGuardOSFlagValues = map[string]int64{
	"O_RDONLY": 0x0,
	"O_WRONLY": 0x1,
	"O_RDWR":   0x2,
	"O_APPEND": 0x400,
	"O_CREATE": 0x40,
	"O_EXCL":   0x80,
	"O_TRUNC":  0x200,
	"O_SYNC":   0x1000,
}

// tempGuardImportInfo records the resolved qualifier names for the standard
// library packages this gate tracks.
type tempGuardImportInfo struct {
	osAliases   map[string]bool
	pathAliases map[string]bool // path/filepath or path
	dotOS       bool
}

func tempGuardParseImports(file *ast.File) tempGuardImportInfo {
	info := tempGuardImportInfo{
		osAliases:   map[string]bool{},
		pathAliases: map[string]bool{},
	}
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		isOS := path == "os"
		isPath := path == "path/filepath" || path == "path"
		if !isOS && !isPath {
			continue
		}
		switch {
		case spec.Name == nil:
			if isOS {
				info.osAliases["os"] = true
			} else if path == "path/filepath" {
				info.pathAliases["filepath"] = true
			} else {
				info.pathAliases["path"] = true
			}
		case spec.Name.Name == ".":
			if isOS {
				info.dotOS = true
			}
		case spec.Name.Name == "_":
			continue
		default:
			if isOS {
				info.osAliases[spec.Name.Name] = true
			} else {
				info.pathAliases[spec.Name.Name] = true
			}
		}
	}
	return info
}

// tempGuardConstEntry is a package-level const expression together with the
// import info of the file that declares it.
type tempGuardConstEntry struct {
	expr ast.Expr
	info tempGuardImportInfo
}

// tempGuardConstEval resolves package-level const expressions lazily.
type tempGuardConstEval struct {
	entries  map[string]tempGuardConstEntry
	strCache map[string]string
	intCache map[string]int64
	busy     map[string]bool
}

func tempGuardNewConstEval(entries map[string]tempGuardConstEntry) *tempGuardConstEval {
	return &tempGuardConstEval{
		entries:  entries,
		strCache: map[string]string{},
		intCache: map[string]int64{},
		busy:     map[string]bool{},
	}
}

func (e *tempGuardConstEval) lookupString(name string) (string, bool) {
	if v, ok := e.strCache[name]; ok {
		return v, true
	}
	ent, ok := e.entries[name]
	if !ok || e.busy[name] {
		return "", false
	}
	e.busy[name] = true
	defer delete(e.busy, name)
	v, known := tempGuardEvalString(ent.expr, &ent.info, e, 0)
	if known {
		e.strCache[name] = v
	}
	return v, known
}

func (e *tempGuardConstEval) lookupInt(name string) (int64, bool) {
	if v, ok := e.intCache[name]; ok {
		return v, true
	}
	ent, ok := e.entries[name]
	if !ok || e.busy[name] {
		return 0, false
	}
	e.busy[name] = true
	defer delete(e.busy, name)
	v, known := tempGuardEvalInt(ent.expr, &ent.info, e, 0)
	if known {
		e.intCache[name] = v
	}
	return v, known
}

func tempGuardFileConstExprs(file *ast.File) map[string]ast.Expr {
	out := map[string]ast.Expr{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if i < len(vs.Values) && vs.Values[i] != nil {
					out[name.Name] = vs.Values[i]
				}
			}
		}
	}
	return out
}

func tempGuardFileConstEntries(file *ast.File, info tempGuardImportInfo) map[string]tempGuardConstEntry {
	out := map[string]tempGuardConstEntry{}
	for name, expr := range tempGuardFileConstExprs(file) {
		out[name] = tempGuardConstEntry{expr: expr, info: info}
	}
	return out
}

// tempGuardEvalString evaluates a string constant expression (literal,
// parenthesized or concatenation), following package-level constants.
func tempGuardEvalString(expr ast.Expr, info *tempGuardImportInfo, consts *tempGuardConstEval, depth int) (string, bool) {
	if expr == nil || depth > 32 {
		return "", false
	}
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(e.Value)
		return s, err == nil
	case *ast.ParenExpr:
		return tempGuardEvalString(e.X, info, consts, depth+1)
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		l, lok := tempGuardEvalString(e.X, info, consts, depth+1)
		r, rok := tempGuardEvalString(e.Y, info, consts, depth+1)
		if !lok || !rok {
			return "", false
		}
		return l + r, true
	case *ast.Ident:
		if consts != nil {
			return consts.lookupString(e.Name)
		}
	}
	return "", false
}

// tempGuardEvalInt evaluates a stable integer flag constant expression.
func tempGuardEvalInt(expr ast.Expr, info *tempGuardImportInfo, consts *tempGuardConstEval, depth int) (int64, bool) {
	if expr == nil || depth > 32 {
		return 0, false
	}
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.INT {
			return 0, false
		}
		v, err := strconv.ParseInt(e.Value, 0, 64)
		return v, err == nil
	case *ast.ParenExpr:
		return tempGuardEvalInt(e.X, info, consts, depth+1)
	case *ast.SelectorExpr:
		id, ok := e.X.(*ast.Ident)
		if !ok || id.Obj != nil {
			return 0, false
		}
		if info.osAliases[id.Name] {
			if v, known := tempGuardOSFlagValues[e.Sel.Name]; known {
				return v, true
			}
		}
		return 0, false
	case *ast.Ident:
		if consts != nil {
			if v, ok := consts.lookupInt(e.Name); ok {
				return v, true
			}
		}
		if info.dotOS && e.Name == "O_CREATE" {
			return 0x40, true
		}
	case *ast.BinaryExpr:
		if e.Op != token.OR {
			return 0, false
		}
		lv, lok := tempGuardEvalInt(e.X, info, consts, depth+1)
		rv, rok := tempGuardEvalInt(e.Y, info, consts, depth+1)
		if !lok || !rok {
			return 0, false
		}
		return lv | rv, true
	}
	return 0, false
}

// tempGuardFileCtx holds lexical scope and initializer information for one
// parsed file. Identifier resolution climbs the parent map so function
// parameters, receivers, results, locals and nested closure parameters
// correctly shadow package qualifiers and package constants.
type tempGuardFileCtx struct {
	info       tempGuardImportInfo
	consts     *tempGuardConstEval
	parent     map[ast.Node]ast.Node
	scopes     map[ast.Node]map[string]bool
	inits      map[ast.Node]map[string][]ast.Expr
	scopeStack []ast.Node
}

func tempGuardBuildCtx(file *ast.File, info tempGuardImportInfo, consts *tempGuardConstEval) *tempGuardFileCtx {
	ctx := &tempGuardFileCtx{
		info:   info,
		consts: consts,
		parent: map[ast.Node]ast.Node{},
		scopes: map[ast.Node]map[string]bool{},
		inits:  map[ast.Node]map[string][]ast.Expr{},
	}
	ast.Walk(&tempGuardScopeVisitor{ctx: ctx}, file)
	return ctx
}

type tempGuardScopeVisitor struct {
	ctx *tempGuardFileCtx
}

func (v *tempGuardScopeVisitor) Visit(n ast.Node) ast.Visitor {
	if n == nil {
		if len(v.ctx.scopeStack) > 0 {
			v.ctx.scopeStack = v.ctx.scopeStack[:len(v.ctx.scopeStack)-1]
		}
		return nil
	}
	if len(v.ctx.scopeStack) > 0 {
		v.ctx.parent[n] = v.ctx.scopeStack[len(v.ctx.scopeStack)-1]
	}
	switch node := n.(type) {
	case *ast.FuncDecl:
		scope := v.declareScope(node)
		v.addFieldNames(scope, node.Recv)
		if node.Type != nil && node.Type.Params != nil {
			v.addFieldNames(scope, node.Type.Params)
		}
		if node.Type != nil && node.Type.Results != nil {
			v.addFieldNames(scope, node.Type.Results)
		}
	case *ast.FuncLit:
		scope := v.declareScope(node)
		if node.Type != nil {
			if node.Type.Params != nil {
				v.addFieldNames(scope, node.Type.Params)
			}
			if node.Type.Results != nil {
				v.addFieldNames(scope, node.Type.Results)
			}
		}
	case *ast.BlockStmt:
		v.declareScope(node)
	case *ast.ValueSpec:
		scope := v.nearestScope()
		if scope != nil {
			for i, name := range node.Names {
				if name.Name == "_" {
					continue
				}
				v.ctx.scopes[scope][name.Name] = true
				switch {
				case i < len(node.Values) && node.Values[i] != nil:
					v.ctx.addInit(scope, name.Name, node.Values[i])
				case len(node.Values) == 1:
					v.ctx.addInit(scope, name.Name, node.Values[0])
				}
			}
		}
	case *ast.AssignStmt:
		scope := v.nearestScope()
		if scope == nil {
			break
		}
		for i, lhs := range node.Lhs {
			id, ok := lhs.(*ast.Ident)
			if !ok || id.Name == "_" {
				continue
			}
			targetScope := scope
			if node.Tok == token.DEFINE {
				v.ctx.scopes[scope][id.Name] = true
			} else if owner := v.ownerScope(id.Name, n); owner != nil {
				targetScope = owner
			}
			switch {
			case i < len(node.Rhs):
				v.ctx.addInit(targetScope, id.Name, node.Rhs[i])
			case len(node.Rhs) == 1:
				v.ctx.addInit(targetScope, id.Name, node.Rhs[0])
			}
		}
	case *ast.RangeStmt:
		if node.Tok == token.DEFINE {
			if scope := v.nearestScope(); scope != nil {
				v.addRangeName(scope, node.Key)
				v.addRangeName(scope, node.Value)
			}
		}
	}
	v.ctx.scopeStack = append(v.ctx.scopeStack, n)
	return v
}

func (v *tempGuardScopeVisitor) declareScope(n ast.Node) ast.Node {
	if _, ok := v.ctx.scopes[n]; !ok {
		v.ctx.scopes[n] = map[string]bool{}
	}
	return n
}

func (v *tempGuardScopeVisitor) addFieldNames(scope ast.Node, fields *ast.FieldList) {
	if fields == nil {
		return
	}
	for _, field := range fields.List {
		for _, name := range field.Names {
			if name.Name != "_" {
				v.ctx.scopes[scope][name.Name] = true
			}
		}
	}
}

func (v *tempGuardScopeVisitor) addRangeName(scope ast.Node, expr ast.Expr) {
	if id, ok := expr.(*ast.Ident); ok && id.Name != "_" {
		v.ctx.scopes[scope][id.Name] = true
	}
}

func (v *tempGuardScopeVisitor) nearestScope() ast.Node {
	for i := len(v.ctx.scopeStack) - 1; i >= 0; i-- {
		n := v.ctx.scopeStack[i]
		if _, ok := v.ctx.scopes[n]; ok {
			return n
		}
	}
	return nil
}

func (v *tempGuardScopeVisitor) ownerScope(name string, from ast.Node) ast.Node {
	n := from
	for n != nil {
		if sc, ok := v.ctx.scopes[n]; ok && sc[name] {
			return n
		}
		n = v.ctx.parent[n]
	}
	return nil
}

func (ctx *tempGuardFileCtx) addInit(scope ast.Node, name string, expr ast.Expr) {
	if ctx.inits[scope] == nil {
		ctx.inits[scope] = map[string][]ast.Expr{}
	}
	ctx.inits[scope][name] = append(ctx.inits[scope][name], expr)
}

// scopeChain returns the scope nodes visible from node, innermost first.
func (ctx *tempGuardFileCtx) scopeChain(node ast.Node) []ast.Node {
	var chain []ast.Node
	n := node
	for n != nil {
		if _, ok := ctx.scopes[n]; ok {
			chain = append(chain, n)
		}
		n = ctx.parent[n]
	}
	return chain
}

// shadows reports whether name is bound by a function/local scope visible at
// node, so a local variable or closure parameter named "os" hides the import.
func (ctx *tempGuardFileCtx) shadows(name string, node ast.Node) bool {
	for _, scope := range ctx.scopeChain(node) {
		if ctx.scopes[scope][name] {
			return true
		}
	}
	return false
}

// localInits returns initializer expressions attached to name in the nearest
// scope that declares it. An empty result means name is not a local binding.
func (ctx *tempGuardFileCtx) localInits(name string, node ast.Node) []ast.Expr {
	for _, scope := range ctx.scopeChain(node) {
		if ctx.scopes[scope][name] {
			return ctx.inits[scope][name]
		}
	}
	return nil
}

func (ctx *tempGuardFileCtx) nearestScopeNode(node ast.Node) ast.Node {
	for _, scope := range ctx.scopeChain(node) {
		return scope
	}
	return nil
}

// declarationScope returns the innermost scope that declares name, used to
// attach bindings so assignments inside nested blocks remain visible to
// later uses in outer blocks.
func (ctx *tempGuardFileCtx) declarationScope(name string, node ast.Node) ast.Node {
	for _, scope := range ctx.scopeChain(node) {
		if ctx.scopes[scope][name] {
			return scope
		}
	}
	return nil
}

// osCall resolves a call to an os function under the file's import aliases,
// honoring local shadowing and dot imports.
func (ctx *tempGuardFileCtx) osCall(call *ast.CallExpr) (string, bool) {
	switch f := call.Fun.(type) {
	case *ast.SelectorExpr:
		id, ok := f.X.(*ast.Ident)
		if !ok {
			return "", false
		}
		if ctx.shadows(id.Name, call) {
			return "", false
		}
		if ctx.info.osAliases[id.Name] {
			return f.Sel.Name, true
		}
	case *ast.Ident:
		if ctx.shadows(f.Name, call) {
			return "", false
		}
		if ctx.info.dotOS {
			return f.Name, true
		}
	}
	return "", false
}

// pathTainted reports whether expr's value is derived from a shared temporary
// root (os.TempDir or a /tmp, /var/tmp literal).
func (ctx *tempGuardFileCtx) pathTainted(expr ast.Expr, node ast.Node, depth int) bool {
	if expr == nil || depth > 32 {
		return false
	}
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return false
		}
		s, err := strconv.Unquote(e.Value)
		if err != nil {
			return false
		}
		return tempGuardIsSharedTempRoot(s)
	case *ast.ParenExpr:
		return ctx.pathTainted(e.X, node, depth+1)
	case *ast.BinaryExpr:
		return ctx.pathTainted(e.X, node, depth+1) || ctx.pathTainted(e.Y, node, depth+1)
	case *ast.Ident:
		// A function-local binding (parameter, result, receiver, local)
		// always wins over a same-named package-level constant.
		if ctx.shadows(e.Name, node) {
			for _, init := range ctx.localInits(e.Name, node) {
				if ctx.pathTainted(init, node, depth+1) {
					return true
				}
			}
			return false
		}
		if ctx.consts != nil {
			if s, ok := ctx.consts.lookupString(e.Name); ok {
				return tempGuardIsSharedTempRoot(s)
			}
		}
		return false
	case *ast.SelectorExpr:
		return ctx.pathTainted(e.X, node, depth+1)
	case *ast.CallExpr:
		if name, ok := ctx.osCall(e); ok {
			switch name {
			case "TempDir":
				return true
			case "CreateTemp", "MkdirTemp":
				// Private unpredictable resource; not a fixed shared path.
				return false
			}
		}
		for _, arg := range e.Args {
			if ctx.pathTainted(arg, node, depth+1) {
				return true
			}
		}
		return false
	case *ast.IndexExpr:
		return ctx.pathTainted(e.X, node, depth+1) || ctx.pathTainted(e.Index, node, depth+1)
	case *ast.IndexListExpr:
		if ctx.pathTainted(e.X, node, depth+1) {
			return true
		}
		for _, idx := range e.Indices {
			if ctx.pathTainted(idx, node, depth+1) {
				return true
			}
		}
	case *ast.SliceExpr:
		return ctx.pathTainted(e.X, node, depth+1) ||
			ctx.pathTainted(e.Low, node, depth+1) ||
			ctx.pathTainted(e.High, node, depth+1) ||
			ctx.pathTainted(e.Max, node, depth+1)
	case *ast.StarExpr:
		return ctx.pathTainted(e.X, node, depth+1)
	case *ast.UnaryExpr:
		return ctx.pathTainted(e.X, node, depth+1)
	case *ast.KeyValueExpr:
		return ctx.pathTainted(e.Value, node, depth+1)
	case *ast.CompositeLit:
		for _, elt := range e.Elts {
			if ctx.pathTainted(elt, node, depth+1) {
				return true
			}
		}
	}
	return false
}

func tempGuardIsSharedTempRoot(p string) bool {
	p = strings.ReplaceAll(p, "\\", "/")
	for _, root := range tempGuardPathRoots {
		if p == root || strings.HasPrefix(p, root+"/") {
			return true
		}
	}
	return false
}

// flagsCreate resolves whether OpenFile flags statically create the file.
// known=false means the flags could not be resolved, in which case the caller
// conservatively reports.
func (ctx *tempGuardFileCtx) flagsCreate(expr ast.Expr, node ast.Node, depth int) (creates bool, known bool) {
	if expr == nil || depth > 32 {
		return false, false
	}
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.INT {
			return false, false
		}
		v, err := strconv.ParseInt(e.Value, 0, 64)
		if err != nil {
			return false, false
		}
		return v&0x40 != 0, true
	case *ast.ParenExpr:
		return ctx.flagsCreate(e.X, node, depth+1)
	case *ast.BinaryExpr:
		if e.Op != token.OR {
			return false, false
		}
		lc, lk := ctx.flagsCreate(e.X, node, depth+1)
		rc, rk := ctx.flagsCreate(e.Y, node, depth+1)
		return lc || rc, lk && rk
	case *ast.SelectorExpr:
		id, ok := e.X.(*ast.Ident)
		if !ok || ctx.shadows(id.Name, node) || !ctx.info.osAliases[id.Name] {
			return false, false
		}
		if v, known := tempGuardOSFlagValues[e.Sel.Name]; known {
			return v&0x40 != 0, true
		}
		return false, false
	case *ast.Ident:
		if ctx.shadows(e.Name, node) {
			var anyKnown, creates bool
			for _, init := range ctx.localInits(e.Name, node) {
				c, k := ctx.flagsCreate(init, node, depth+1)
				if k {
					anyKnown = true
					creates = creates || c
				}
			}
			if anyKnown {
				return creates, true
			}
			return false, false
		}
		if ctx.consts != nil {
			if v, ok := ctx.consts.lookupInt(e.Name); ok {
				return v&0x40 != 0, true
			}
		}
		if ctx.info.dotOS && e.Name == "O_CREATE" {
			return true, true
		}
		return false, false
	}
	return false, false
}

// tempGuardResource identifies one CreateTemp/MkdirTemp binding.
type tempGuardResource struct {
	scope ast.Node
	name  string
	line  int
	kind  string // "file" or "dir"
}

func tempGuardResourceKey(scope ast.Node, name string) string {
	return fmt.Sprintf("%p:%s", scope, name)
}

func (r *tempGuardResource) key() string {
	return tempGuardResourceKey(r.scope, r.name)
}

// tempGuardLeakAnalysis collects ownership evidence for one function body,
// including nested function literals (deferred closures included).
type tempGuardLeakAnalysis struct {
	ctx     *tempGuardFileCtx
	fset    *token.FileSet
	relPath string

	bindings map[string]*tempGuardResource
	derived  map[string]*tempGuardResource
	cleaned  map[string]bool
	escaped  map[string]bool
}

func tempGuardAnalyzeLeak(fset *token.FileSet, relPath string, fn *ast.FuncDecl, ctx *tempGuardFileCtx) []Finding {
	a := &tempGuardLeakAnalysis{
		ctx:      ctx,
		fset:     fset,
		relPath:  relPath,
		bindings: map[string]*tempGuardResource{},
		derived:  map[string]*tempGuardResource{},
		cleaned:  map[string]bool{},
		escaped:  map[string]bool{},
	}

	// Pass 1: bind CreateTemp/MkdirTemp results.
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		name, isOS := ctx.osCall(call)
		if !isOS || (name != "CreateTemp" && name != "MkdirTemp") {
			return true
		}
		lhs, bound := tempGuardBindingLHS(call, ctx)
		if !bound || len(lhs) == 0 {
			return true
		}
		// The first LHS is the file/directory; a second LHS is the error.
		id := lhs[0]
		if id == nil || id.Name == "_" {
			return true
		}
		scope := ctx.declarationScope(id.Name, call)
		if scope == nil {
			scope = ctx.nearestScopeNode(call)
		}
		kind := "file"
		if name == "MkdirTemp" {
			kind = "dir"
		}
		r := &tempGuardResource{
			scope: scope,
			name:  id.Name,
			line:  fset.Position(call.Pos()).Line,
			kind:  kind,
		}
		a.bindings[tempGuardResourceKey(scope, id.Name)] = r
		return true
	})

	// Pass 2: derived path aliases such as tmpName := f.Name().
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for i, rhs := range assign.Rhs {
			id := tempGuardNameCallReceiver(rhs)
			if id == nil {
				continue
			}
			res := a.resolveIdent(id, assign)
			if res == nil {
				continue
			}
			targetIdx := i
			if len(assign.Lhs) == 1 {
				targetIdx = 0
			}
			if targetIdx >= len(assign.Lhs) {
				continue
			}
			lhs, ok := assign.Lhs[targetIdx].(*ast.Ident)
			if !ok || lhs.Name == "_" {
				continue
			}
			scope := ctx.declarationScope(lhs.Name, assign)
			if scope == nil {
				scope = ctx.nearestScopeNode(assign)
			}
			a.derived[tempGuardResourceKey(scope, lhs.Name)] = res
		}
		return true
	})

	// Pass 3: cleanup, transfer and escape evidence.
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			osName, isOS := ctx.osCall(node)
			if isOS && (osName == "Remove" || osName == "RemoveAll") && len(node.Args) >= 1 {
				if res := a.resolveExpr(node.Args[0], node); res != nil {
					a.cleaned[res.key()] = true
				}
			}
			if isOS && osName == "Rename" && len(node.Args) >= 1 {
				if res := a.resolveExpr(node.Args[0], node); res != nil {
					a.cleaned[res.key()] = true
				}
			}
			// append(slice, resource) transfers ownership into a slice.
			if id, ok := node.Fun.(*ast.Ident); ok && !ctx.shadows(id.Name, node) && id.Name == "append" {
				for _, arg := range node.Args {
					if res := a.resolveExpr(arg, node); res != nil {
						a.escaped[res.key()] = true
					}
				}
				return true
			}
			// Passing the resource as an argument to another call is treated
			// as ownership transfer; a method call on the resource itself
			// (f.Write, f.Close, ...) is ordinary use, not transfer.
			var receiver ast.Expr
			if sel, ok := node.Fun.(*ast.SelectorExpr); ok {
				receiver = sel.X
			}
			for _, arg := range node.Args {
				res := a.resolveExpr(arg, node)
				if res == nil {
					continue
				}
				if id, ok := receiver.(*ast.Ident); ok && a.sameResource(id, res, node) {
					continue
				}
				a.escaped[res.key()] = true
			}
		case *ast.ReturnStmt:
			for _, result := range node.Results {
				if res := a.resolveExpr(result, node); res != nil {
					a.escaped[res.key()] = true
				}
			}
		case *ast.AssignStmt:
			for i, lhs := range node.Lhs {
				id, isIdent := lhs.(*ast.Ident)
				if isIdent && id.Name == "_" {
					continue
				}
				store := tempGuardIsStoreTarget(lhs)
				if !store {
					// A bare identifier that is not bound in this function
					// is a package-level variable assignment: an escape.
					if !isIdent || ctx.shadows(id.Name, node) {
						continue
					}
				}
				rhs := tempGuardRHSAt(node, i)
				res := a.resolveExpr(rhs, node)
				if res == nil && isIdent && tempGuardIsCreatorCall(rhs, ctx) {
					// global, _ = os.CreateTemp(...) style: the binding was
					// recorded under the LHS name even though the RHS is the
					// creator call itself.
					res = a.resolveIdent(id, node)
				}
				if res != nil {
					a.escaped[res.key()] = true
				}
			}
		case *ast.CompositeLit:
			for _, elt := range node.Elts {
				value := elt
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					value = kv.Value
				}
				if res := a.resolveExpr(value, node); res != nil {
					a.escaped[res.key()] = true
				}
			}
		}
		return true
	})

	var findings []Finding
	for _, res := range a.bindings {
		k := res.key()
		if a.cleaned[k] || a.escaped[k] {
			continue
		}
		word := "temporary file"
		if res.kind == "dir" {
			word = "temporary directory"
		}
		findings = append(findings, Finding{
			File: relPath,
			Line: res.line,
			Kind: KindUnremovedTemp,
			Detail: fmt.Sprintf("os.%s bound to %q is neither removed/renamed nor escaped in this function; %s leaks after the function returns (use defer os.Remove/os.RemoveAll, os.Rename, or transfer ownership)",
				tempGuardCreateName(res.kind), res.name, word),
		})
	}
	sort.Slice(findings, func(i, j int) bool {
		if findings[i].Line != findings[j].Line {
			return findings[i].Line < findings[j].Line
		}
		return findings[i].Kind < findings[j].Kind
	})
	return findings
}

func tempGuardCreateName(kind string) string {
	if kind == "dir" {
		return "MkdirTemp"
	}
	return "CreateTemp"
}

func tempGuardNameCallReceiver(expr ast.Expr) *ast.Ident {
	if call, ok := expr.(*ast.CallExpr); ok {
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Name" {
			if id, ok := sel.X.(*ast.Ident); ok {
				return id
			}
		}
	}
	if sel, ok := expr.(*ast.SelectorExpr); ok && sel.Sel.Name == "Name" {
		if id, ok := sel.X.(*ast.Ident); ok {
			return id
		}
	}
	return nil
}

func tempGuardRHSAt(stmt *ast.AssignStmt, i int) ast.Expr {
	if i < len(stmt.Rhs) {
		return stmt.Rhs[i]
	}
	if len(stmt.Rhs) == 1 {
		return stmt.Rhs[0]
	}
	return nil
}

func tempGuardIsCreatorCall(expr ast.Expr, ctx *tempGuardFileCtx) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	name, isOS := ctx.osCall(call)
	return isOS && (name == "CreateTemp" || name == "MkdirTemp")
}

// tempGuardBindingLHS walks parents from a CreateTemp/MkdirTemp call to its
// assignment/value spec and returns the declared LHS identifiers.
func tempGuardBindingLHS(call *ast.CallExpr, ctx *tempGuardFileCtx) ([]*ast.Ident, bool) {
	parent := ctx.parent[call]
	for parent != nil {
		switch p := parent.(type) {
		case *ast.AssignStmt:
			for _, rhs := range p.Rhs {
				if rhs == call {
					var ids []*ast.Ident
					for _, lhs := range p.Lhs {
						if id, ok := lhs.(*ast.Ident); ok {
							ids = append(ids, id)
						}
					}
					return ids, true
				}
			}
			return nil, false
		case *ast.ValueSpec:
			for _, val := range p.Values {
				if val == call {
					return p.Names, true
				}
			}
			return nil, false
		case *ast.ExprStmt:
			return nil, false
		}
		parent = ctx.parent[parent]
	}
	return nil, false
}

func tempGuardIsStoreTarget(expr ast.Expr) bool {
	switch expr.(type) {
	case *ast.SelectorExpr, *ast.IndexExpr, *ast.IndexListExpr:
		return true
	}
	return false
}

func (a *tempGuardLeakAnalysis) resolveIdent(id *ast.Ident, node ast.Node) *tempGuardResource {
	scope := a.ctx.nearestScopeNode(id)
	for sc := scope; sc != nil; {
		if res := a.bindings[tempGuardResourceKey(sc, id.Name)]; res != nil {
			return res
		}
		if res := a.derived[tempGuardResourceKey(sc, id.Name)]; res != nil {
			return res
		}
		sc = a.parentScope(sc)
	}
	return nil
}

func (a *tempGuardLeakAnalysis) parentScope(scope ast.Node) ast.Node {
	for n := a.ctx.parent[scope]; n != nil; n = a.ctx.parent[n] {
		if _, ok := a.ctx.scopes[n]; ok {
			return n
		}
	}
	return nil
}

func (a *tempGuardLeakAnalysis) resolveExpr(expr ast.Expr, node ast.Node) *tempGuardResource {
	switch e := expr.(type) {
	case *ast.Ident:
		return a.resolveIdent(e, node)
	case *ast.SelectorExpr:
		if e.Sel.Name == "Name" {
			if id, ok := e.X.(*ast.Ident); ok {
				return a.resolveIdent(id, node)
			}
		}
	case *ast.CallExpr:
		if id := tempGuardNameCallReceiver(e); id != nil {
			return a.resolveIdent(id, node)
		}
	}
	return nil
}

func (a *tempGuardLeakAnalysis) sameResource(receiver *ast.Ident, res *tempGuardResource, node ast.Node) bool {
	got := a.resolveIdent(receiver, node)
	return got != nil && got.key() == res.key()
}

// ScanTempGuardFile parses a single Go source buffer and returns every
// temporary-file security finding.
func ScanTempGuardFile(relPath string, src []byte) ([]Finding, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, relPath, src, 0)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", relPath, err)
	}
	info := tempGuardParseImports(file)
	if len(info.osAliases) == 0 && !info.dotOS {
		return nil, nil
	}
	consts := tempGuardNewConstEval(tempGuardFileConstEntries(file, info))
	ctx := tempGuardBuildCtx(file, info, consts)
	return tempGuardScanParsedFile(fset, relPath, file, ctx), nil
}

func tempGuardScanParsedFile(fset *token.FileSet, relPath string, file *ast.File, ctx *tempGuardFileCtx) []Finding {
	var findings []Finding

	// Package-level var initializers can call sinks but have no function
	// locals; the lexical context still resolves package constants.
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, val := range vs.Values {
				findings = append(findings, tempGuardScanSinkCalls(fset, relPath, val, ctx)...)
			}
		}
	}

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		findings = append(findings, tempGuardScanSinkCalls(fset, relPath, fn.Body, ctx)...)
		findings = append(findings, tempGuardAnalyzeLeak(fset, relPath, fn, ctx)...)
	}

	sort.Slice(findings, func(i, j int) bool {
		if findings[i].Line != findings[j].Line {
			return findings[i].Line < findings[j].Line
		}
		if findings[i].Kind != findings[j].Kind {
			return findings[i].Kind < findings[j].Kind
		}
		return findings[i].Detail < findings[j].Detail
	})
	return findings
}

// tempGuardScanSinkCalls walks node and reports predictable-temp-path sinks.
func tempGuardScanSinkCalls(fset *token.FileSet, relPath string, node ast.Node, ctx *tempGuardFileCtx) []Finding {
	var findings []Finding
	ast.Inspect(node, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		name, isOS := ctx.osCall(call)
		if !isOS {
			return true
		}
		sink, ok := tempGuardSinks[name]
		if !ok || sink.pathIdx >= len(call.Args) {
			return true
		}
		pathArg := call.Args[sink.pathIdx]
		if !ctx.pathTainted(pathArg, call, 0) {
			return true
		}
		if name == "OpenFile" && sink.flagsIdx < len(call.Args) {
			creates, known := ctx.flagsCreate(call.Args[sink.flagsIdx], call, 0)
			if known && !creates {
				// Read-only open that excludes O_CREATE: the predictable
				// path is neither created nor written.
				return true
			}
			// Unknown flags cannot exclude creation; report conservatively.
		}
		findings = append(findings, Finding{
			File: relPath,
			Line: fset.Position(call.Pos()).Line,
			Kind: KindPredictableTempPath,
			Detail: fmt.Sprintf("%s(%s) writes/creates at a predictable shared temporary path; use os.MkdirTemp/os.CreateTemp or a private extension data directory",
				name, tempGuardExprSource(pathArg)),
		})
		return true
	})
	return findings
}

// tempGuardExprSource renders a short source description for the detail.
func tempGuardExprSource(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.BasicLit:
		return e.Value
	case *ast.Ident:
		return e.Name
	case *ast.CallExpr:
		if name, ok := tempGuardCallName(e); ok {
			return name + "(...)"
		}
		return "path expression"
	case *ast.BinaryExpr:
		return "path concatenation"
	}
	return "path expression"
}

func tempGuardCallName(call *ast.CallExpr) (string, bool) {
	switch f := call.Fun.(type) {
	case *ast.SelectorExpr:
		if id, ok := f.X.(*ast.Ident); ok {
			return id.Name + "." + f.Sel.Name, true
		}
	case *ast.Ident:
		return f.Name, true
	}
	return "", false
}

// ScanTempGuardExtensionsDir walks repoRoot/extensions and returns findings
// for all non-test Go files. Package-level constants declared anywhere in
// the same directory/package are shared for path/flag resolution.
func ScanTempGuardExtensionsDir(repoRoot string) ([]Finding, int, error) {
	extRoot := filepath.Join(repoRoot, "extensions")

	type parsed struct {
		rel  string
		dir  string
		pkg  string
		file *ast.File
		fset *token.FileSet
	}
	var files []parsed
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
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, rel, src, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rel, err)
		}
		checked++
		files = append(files, parsed{
			rel:  rel,
			dir:  filepath.ToSlash(filepath.Dir(rel)),
			pkg:  file.Name.Name,
			file: file,
			fset: fset,
		})
		return nil
	})
	if err != nil {
		return nil, checked, err
	}

	type pkgKey struct{ dir, pkg string }
	constEntries := map[pkgKey]map[string]tempGuardConstEntry{}
	for _, pf := range files {
		key := pkgKey{pf.dir, pf.pkg}
		if constEntries[key] == nil {
			constEntries[key] = map[string]tempGuardConstEntry{}
		}
		info := tempGuardParseImports(pf.file)
		for name, expr := range tempGuardFileConstExprs(pf.file) {
			if _, exists := constEntries[key][name]; !exists {
				constEntries[key][name] = tempGuardConstEntry{expr: expr, info: info}
			}
		}
	}

	var findings []Finding
	for _, pf := range files {
		key := pkgKey{pf.dir, pf.pkg}
		consts := tempGuardNewConstEval(constEntries[key])
		info := tempGuardParseImports(pf.file)
		if len(info.osAliases) == 0 && !info.dotOS {
			continue
		}
		ctx := tempGuardBuildCtx(pf.file, info, consts)
		findings = append(findings, tempGuardScanParsedFile(pf.fset, pf.rel, pf.file, ctx)...)
	}

	sort.Slice(findings, func(i, j int) bool {
		if findings[i].File != findings[j].File {
			return findings[i].File < findings[j].File
		}
		if findings[i].Line != findings[j].Line {
			return findings[i].Line < findings[j].Line
		}
		if findings[i].Kind != findings[j].Kind {
			return findings[i].Kind < findings[j].Kind
		}
		return findings[i].Detail < findings[j].Detail
	})
	return findings, checked, nil
}

// tempGuardEvaluateBaseline compares findings against the shrink-only
// baseline. Over-baseline files block; files that improved below baseline
// also block until the baseline is tightened.
func tempGuardEvaluateBaseline(findings []Finding, baseline map[string]int) []string {
	actual := CountByFile(findings)
	byFile := map[string][]Finding{}
	for _, f := range findings {
		byFile[f.File] = append(byFile[f.File], f)
	}

	seen := map[string]bool{}
	var files []string
	for f := range actual {
		seen[f] = true
		files = append(files, f)
	}
	for f := range baseline {
		if !seen[f] {
			files = append(files, f)
		}
	}
	sort.Strings(files)

	var problems []string
	for _, file := range files {
		got := actual[file]
		limit := baseline[file]
		switch {
		case got > limit:
			var details []string
			for _, f := range byFile[file] {
				details = append(details, f.String())
			}
			problems = append(problems, fmt.Sprintf(
				"%s: found %d insecure temporary-file finding(s), baseline allows %d (%s); prefer CreateTemp/MkdirTemp or a private data directory and always clean up temp resources",
				file, got, limit, strings.Join(details, "; "),
			))
		case got < limit:
			problems = append(problems, fmt.Sprintf(
				"%s: improved below baseline (%d -> %d); tighten %s with UPDATE_TEMPGUARD_BASELINE=1 go -C tools test ./httpguard",
				file, limit, got, TempGuardBaselineFilename,
			))
		}
	}
	return problems
}
