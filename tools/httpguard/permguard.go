// Package httpguard enforces safe file and directory permission bits across
// top-level extensions/ using Go's AST parser and a shrink-only baseline
// ratchet. This file is the standalone permguard platform gate; every symbol
// introduced here carries the PermGuard/permGuard prefix so it cannot collide
// with the other httpguard guards.
package httpguard

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// PermGuardBaselineFilename is the shrink-only baseline for this gate.
const PermGuardBaselineFilename = "insecure_file_perm_baseline.json"

const permGuardBaselineDescription = "Shrink-only baseline of insecure filesystem permission bits in extensions/ non-test Go code. Counts may stay the same or decrease, never increase; files not listed allow 0. It covers (1) world-writable permissions (perm & 002) on os.WriteFile, os.OpenFile that creates the file, os.Chmod, os.Mkdir, os.MkdirAll and pluginkit.WriteFileAtomic, and (2) group/other-readable permissions (perm & 077) on paths that name credentials, tokens, sessions, cookies, keys or databases. Tighten regular sensitive files to 0600 and sensitive directories to 0700. Entries here are extensions deliberately left untouched (avoided directories or open-PR collisions). Regenerate with UPDATE_PERMGUARD_BASELINE=1 go -C tools test ./httpguard."

// Finding kinds emitted by the permguard gate.
const (
	// PermGuardKindWorldWritable marks a call granting world-write access.
	PermGuardKindWorldWritable FindingKind = "world_writable_file_perm"
	// PermGuardKindSensitiveFile marks a group/other-readable sensitive path.
	PermGuardKindSensitiveFile FindingKind = "insecure_sensitive_file_perm"
)

// permGuardOSFlags is a small table of stable os.O_* flag values used to
// decide whether a statically known flag set excludes O_CREATE. Detection of
// O_CREATE itself is done by identifier name and does not depend on these
// platform values.
var permGuardOSFlags = map[string]int64{
	"O_RDONLY": 0x0,
	"O_WRONLY": 0x1,
	"O_RDWR":   0x2,
	"O_APPEND": 0x400,
	"O_CREATE": 0x40,
	"O_EXCL":   0x80,
	"O_TRUNC":  0x200,
	"O_SYNC":   0x1000,
}

// permGuardSink describes one permission-taking call.
type permGuardSink struct {
	// pathIdx is the argument index holding the file/directory path.
	pathIdx int
	// permIdx is the argument index holding the permission mode.
	permIdx int
	// flagsIdx is the argument index holding open flags (-1 when absent).
	flagsIdx int
	// openFile is true for os.OpenFile, whose create semantics gate reporting.
	openFile bool
}

func permGuardOSSink(name string) (permGuardSink, bool) {
	switch name {
	case "WriteFile":
		return permGuardSink{pathIdx: 0, permIdx: 2}, true
	case "OpenFile":
		return permGuardSink{pathIdx: 0, permIdx: 2, flagsIdx: 1, openFile: true}, true
	case "Chmod":
		return permGuardSink{pathIdx: 0, permIdx: 1}, true
	case "Mkdir":
		return permGuardSink{pathIdx: 0, permIdx: 1}, true
	case "MkdirAll":
		return permGuardSink{pathIdx: 0, permIdx: 1}, true
	}
	return permGuardSink{}, false
}

// ScanPermGuardFile parses a single Go source buffer and returns every
// insecure permission finding. Package-level consts declared in the same file
// are available for mode evaluation.
func ScanPermGuardFile(relPath string, src []byte) ([]Finding, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, relPath, src, 0)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", relPath, err)
	}
	return permGuardScanParsedFile(fset, relPath, file, nil), nil
}

// ScanPermGuardExtensionsDir walks repoRoot/extensions and returns findings
// for all non-test Go files. Package-level consts declared anywhere in the
// same directory/package are shared so cross-file const modes resolve.
func ScanPermGuardExtensionsDir(repoRoot string) ([]Finding, int, error) {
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

	// Build merged const entries per directory/package. Each entry keeps the
	// import info of the file that defines it so qualifier validation stays
	// file-correct even when a const is referenced from another file.
	type pkgKey struct{ dir, pkg string }
	constEntries := map[pkgKey]map[string]permGuardConstEntry{}
	for _, pf := range files {
		key := pkgKey{pf.dir, pf.pkg}
		if constEntries[key] == nil {
			constEntries[key] = map[string]permGuardConstEntry{}
		}
		info := permGuardParseImports(pf.file)
		for name, expr := range permGuardFileConstExprs(pf.file) {
			if _, exists := constEntries[key][name]; !exists {
				constEntries[key][name] = permGuardConstEntry{expr: expr, info: info}
			}
		}
	}

	var findings []Finding
	for _, pf := range files {
		key := pkgKey{pf.dir, pf.pkg}
		pkgConsts := permGuardNewConstEval(constEntries[key])
		fileFindings := permGuardScanParsedFile(pf.fset, pf.rel, pf.file, pkgConsts)
		findings = append(findings, fileFindings...)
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

// permGuardConstEntry is one package-level const expression together with
// the import info of the file that declares it.
type permGuardConstEntry struct {
	expr ast.Expr
	info permGuardImportInfo
}

// permGuardConstEval resolves package-level const expressions lazily.
type permGuardConstEval struct {
	entries  map[string]permGuardConstEntry
	cache    map[string]int64
	strCache map[string]string
	busy     map[string]bool
}

func permGuardNewConstEval(entries map[string]permGuardConstEntry) *permGuardConstEval {
	return &permGuardConstEval{
		entries:  entries,
		cache:    map[string]int64{},
		strCache: map[string]string{},
		busy:     map[string]bool{},
	}
}

func (e *permGuardConstEval) entry(name string) (permGuardConstEntry, bool) {
	ent, ok := e.entries[name]
	return ent, ok
}

func (e *permGuardConstEval) lookup(name string) (int64, bool) {
	if v, ok := e.cache[name]; ok {
		return v, true
	}
	ent, ok := e.entries[name]
	if !ok || e.busy[name] {
		return 0, false
	}
	e.busy[name] = true
	defer delete(e.busy, name)
	v, known := permGuardEval(ent.expr, &ent.info, e, nil, 0)
	if known {
		e.cache[name] = v
	}
	return v, known
}

// lookupString evaluates a package-level string constant (including simple
// concatenation), used to recover path literals declared in another file.
func (e *permGuardConstEval) lookupString(name string) (string, bool) {
	if v, ok := e.strCache[name]; ok {
		return v, true
	}
	ent, ok := e.entries[name]
	if !ok || e.busy[name] {
		return "", false
	}
	e.busy[name] = true
	defer delete(e.busy, name)
	v, known := permGuardEvalString(ent.expr, &ent.info, e, 0)
	if known {
		e.strCache[name] = v
	}
	return v, known
}

// permGuardImportInfo records the resolved qualifier names for the os,
// io/fs and pluginkit packages plus dot-import flags.
type permGuardImportInfo struct {
	osAliases map[string]bool
	fsAliases map[string]bool
	pkAliases map[string]bool
	dotOS     bool
	dotFS     bool
	dotPK     bool
}

func permGuardParseImports(file *ast.File) permGuardImportInfo {
	info := permGuardImportInfo{
		osAliases: map[string]bool{},
		fsAliases: map[string]bool{},
		pkAliases: map[string]bool{},
	}
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		var alias string
		dot := false
		switch {
		case spec.Name == nil:
			switch path {
			case "os":
				alias = "os"
			case "io/fs":
				alias = "fs"
			case "github.com/nwverse/persona-extensions/pluginkit":
				alias = "pluginkit"
			}
		case spec.Name.Name == ".":
			dot = true
		case spec.Name.Name == "_":
			continue
		default:
			alias = spec.Name.Name
		}
		switch path {
		case "os":
			if dot {
				info.dotOS = true
			} else if alias != "" {
				info.osAliases[alias] = true
			}
		case "io/fs":
			if dot {
				info.dotFS = true
			} else if alias != "" {
				info.fsAliases[alias] = true
			}
		case "github.com/nwverse/persona-extensions/pluginkit":
			if dot {
				info.dotPK = true
			} else if alias != "" {
				info.pkAliases[alias] = true
			}
		}
	}
	return info
}

func permGuardScanParsedFile(fset *token.FileSet, relPath string, file *ast.File, pkgConsts *permGuardConstEval) []Finding {
	info := permGuardParseImports(file)
	if len(info.osAliases) == 0 && len(info.pkAliases) == 0 &&
		!info.dotOS && !info.dotPK {
		return nil
	}
	if pkgConsts == nil {
		pkgConsts = permGuardNewConstEval(permGuardFileConstEntries(file, info))
	}

	var findings []Finding

	// Package-level var initializers are scanned with no function scope.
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
				findings = append(findings, permGuardScanExprCalls(fset, relPath, val, info, pkgConsts, nil)...)
			}
		}
	}

	// Each function gets its own stable local-variable map.
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		scope := permGuardFunctionScope(fn)
		findings = append(findings, permGuardScanExprCalls(fset, relPath, fn.Body, info, pkgConsts, scope)...)
	}

	return findings
}

// permGuardFuncScope describes identifiers bound inside one function:
// parameters/results and local var/const declarations, their initializers and
// assignment expressions. A name bound to this scope must never resolve to a
// same-named package-level constant or dot-imported identifier.
type permGuardFuncScope struct {
	// inits holds the initializer expression for names assigned exactly once.
	inits map[string]ast.Expr
	// bound is every name declared in this function scope (params, results,
	// receiver, locals, range vars and nested closure params).
	bound map[string]bool
	// opaque names must never be constant-folded even when an assignment RHS
	// is present: parameters/results/receiver/range variables, closure params,
	// compound-assignment targets and multi-return unpacking LHS.
	opaque map[string]bool
	// assigns holds every simple assignment RHS expression per name, used to
	// resolve a reassigned local when all of its assignments are the same const.
	assigns map[string][]ast.Expr
}

// permGuardFunctionScope collects the scope bindings of a function declaration.
func permGuardFunctionScope(fn *ast.FuncDecl) *permGuardFuncScope {
	scope := &permGuardFuncScope{
		inits:   map[string]ast.Expr{},
		bound:   map[string]bool{},
		opaque:  map[string]bool{},
		assigns: map[string][]ast.Expr{},
	}
	// Parameters, results and the receiver are always opaque: their runtime
	// value is not known from a same-named package constant or a later branch
	// assignment.
	markFieldList := func(fl *ast.FieldList, isOpaque bool) {
		if fl == nil {
			return
		}
		for _, field := range fl.List {
			for _, name := range field.Names {
				if name.Name != "_" {
					scope.bound[name.Name] = true
					if isOpaque {
						scope.opaque[name.Name] = true
					}
				}
			}
		}
	}
	markFieldList(fn.Type.Params, true)
	markFieldList(fn.Type.Results, true)
	markFieldList(fn.Recv, true)

	assignCount := map[string]int{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.FuncLit:
			// Nested closures introduce their own parameter/result scope;
			// register them here as opaque bindings so they cannot fall back to
			// an outer/package constant of the same name.
			markFieldList(node.Type.Params, true)
			markFieldList(node.Type.Results, true)
		case *ast.AssignStmt:
			// Compound assignment (`|=`, `+=`, ...) or multi-return unpacking
			// (`a, b = f()`) cannot be mapped to a per-name constant, so mark
			// every LHS opaque and do not fold it.
			compound := node.Tok != token.ASSIGN && node.Tok != token.DEFINE
			multiReturn := len(node.Lhs) > len(node.Rhs)
			for i, lhs := range node.Lhs {
				id, ok := lhs.(*ast.Ident)
				if !ok || id.Name == "_" {
					continue
				}
				scope.bound[id.Name] = true
				if compound || multiReturn {
					scope.opaque[id.Name] = true
					continue
				}
				assignCount[id.Name]++
				if i < len(node.Rhs) {
					scope.assigns[id.Name] = append(scope.assigns[id.Name], node.Rhs[i])
				}
				if node.Tok == token.DEFINE && assignCount[id.Name] == 1 && i < len(node.Rhs) {
					scope.inits[id.Name] = node.Rhs[i]
				}
			}
		case *ast.ValueSpec:
			// Covers both `var x = ...` and function-local `const x = ...`.
			for i, name := range node.Names {
				if name.Name == "_" {
					continue
				}
				scope.bound[name.Name] = true
				assignCount[name.Name]++
				if i < len(node.Values) && node.Values[i] != nil {
					scope.inits[name.Name] = node.Values[i]
					scope.assigns[name.Name] = append(scope.assigns[name.Name], node.Values[i])
				}
			}
		case *ast.RangeStmt:
			for _, v := range []ast.Expr{node.Key, node.Value} {
				if id, ok := v.(*ast.Ident); ok && id.Name != "_" {
					scope.bound[id.Name] = true
					scope.opaque[id.Name] = true
				}
			}
		}
		return true
	})

	// Keep an initializer only when the name has a single assignment and is
	// not an opaque binding.
	for name := range scope.inits {
		if assignCount[name] != 1 || scope.opaque[name] {
			delete(scope.inits, name)
		}
	}
	return scope
}

// permGuardLocalConstant resolves a function-local name that was reassigned,
// but only when every simple assignment RHS evaluates to the same constant.
// It never consults package scope and refuses opaque bindings (parameters,
// results, receiver, range vars, closure params, compound/multi-return LHS).
func (s *permGuardFuncScope) permGuardLocalConstant(name string, info *permGuardImportInfo, consts *permGuardConstEval, depth int) (int64, bool) {
	if s.opaque[name] {
		return 0, false
	}
	exprs := s.assigns[name]
	if len(exprs) == 0 || depth > 32 {
		return 0, false
	}
	var want int64
	for i, expr := range exprs {
		value, ok := permGuardEval(expr, info, consts, s, depth+1)
		if !ok {
			return 0, false
		}
		if i == 0 {
			want = value
		} else if value != want {
			return 0, false
		}
	}
	return want, true
}

// permGuardScanExprCalls walks a node and appends findings for sink calls.
func permGuardScanExprCalls(fset *token.FileSet, relPath string, node ast.Node, info permGuardImportInfo, consts *permGuardConstEval, scope *permGuardFuncScope) []Finding {
	var findings []Finding
	ast.Inspect(node, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		pkg, fn, recognized := permGuardResolveCall(call.Fun, info)
		if !recognized {
			return true
		}
		sink, ok := permGuardOSSink(fn)
		if pkg == "pluginkit" {
			if fn != "WriteFileAtomic" {
				return true
			}
			sink = permGuardSink{pathIdx: 0, permIdx: 2}
		}
		if sink.pathIdx >= len(call.Args) || sink.permIdx >= len(call.Args) {
			return true
		}

		pathAtoms := permGuardExprAtoms(call.Args[sink.pathIdx], scope, consts, 0)
		pathText := permGuardAtomsText(pathAtoms)
		permVal, permKnown := permGuardEval(call.Args[sink.permIdx], &info, consts, scope, 0)

		// OpenFile create semantics. World-writable is reported when O_CREATE
		// is statically present, or when creation cannot be excluded while
		// the mode is explicitly non-zero. The sensitive rule is stricter and
		// always requires a statically present O_CREATE.
		hasCreate := false
		flagsKnown := true
		if sink.openFile && sink.flagsIdx < len(call.Args) {
			flagsExpr := call.Args[sink.flagsIdx]
			hasCreate = permGuardExprRefsOSCreate(flagsExpr, info, scope, consts, 0)
			_, flagsKnown = permGuardEval(flagsExpr, &info, consts, scope, 0)
		}

		worldEligible := !sink.openFile
		sensitiveEligible := !sink.openFile
		if sink.openFile {
			switch {
			case hasCreate:
				worldEligible = true
				sensitiveEligible = true
			case flagsKnown:
				// Flags resolve without O_CREATE: creation is excluded.
				worldEligible = false
				sensitiveEligible = false
			default:
				// Unknown flags: creation cannot be excluded.
				worldEligible = permKnown && permVal != 0
				sensitiveEligible = false
			}
		}

		if permKnown && permVal&0o002 != 0 && worldEligible {
			findings = append(findings, Finding{
				File:   relPath,
				Line:   fset.Position(call.Pos()).Line,
				Kind:   PermGuardKindWorldWritable,
				Detail: fmt.Sprintf("%s.%s(%s) grants world-writable mode %s (perm & 002)", pkg, fn, pathText, permGuardOctal(permVal)),
			})
		}

		if permKnown && permVal&0o077 != 0 && sensitiveEligible &&
			permGuardPathSensitive(pathAtoms) && !permGuardIsPublicArtifact(pathAtoms) {
			findings = append(findings, Finding{
				File:   relPath,
				Line:   fset.Position(call.Pos()).Line,
				Kind:   PermGuardKindSensitiveFile,
				Detail: fmt.Sprintf("%s.%s(%s) grants group/other access to a sensitive path with mode %s (perm & 077); restrict to 0600 for files or 0700 for directories", pkg, fn, pathText, permGuardOctal(permVal)),
			})
		}
		return true
	})
	return findings
}

// permGuardResolveCall maps a call function expression to its package and
// function name, honoring default names, custom aliases and dot imports.
func permGuardResolveCall(fun ast.Expr, info permGuardImportInfo) (pkg, fn string, ok bool) {
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		ident, isIdent := f.X.(*ast.Ident)
		if !isIdent || ident.Obj != nil {
			return "", "", false
		}
		if info.osAliases[ident.Name] {
			if _, ok := permGuardOSSink(f.Sel.Name); ok {
				return "os", f.Sel.Name, true
			}
		}
		if info.pkAliases[ident.Name] && f.Sel.Name == "WriteFileAtomic" {
			return "pluginkit", f.Sel.Name, true
		}
	case *ast.Ident:
		if f.Obj != nil {
			return "", "", false
		}
		if info.dotOS {
			if _, known := permGuardOSSink(f.Name); known {
				return "os", f.Name, true
			}
		}
		if info.dotPK && f.Name == "WriteFileAtomic" {
			return "pluginkit", f.Name, true
		}
	}
	return "", "", false
}

// permGuardExprRefsOSCreate walks an expression for an os.O_CREATE selector
// (or dot-imported O_CREATE identifier), following same-function local
// initializers and package-level const definitions so aliased flags resolve.
func permGuardExprRefsOSCreate(expr ast.Expr, info permGuardImportInfo, scope *permGuardFuncScope, consts *permGuardConstEval, depth int) bool {
	if expr == nil || depth > 32 {
		return false
	}
	switch e := expr.(type) {
	case *ast.SelectorExpr:
		if id, ok := e.X.(*ast.Ident); ok && id.Obj == nil &&
			info.osAliases[id.Name] && e.Sel.Name == "O_CREATE" {
			return true
		}
		return permGuardExprRefsOSCreate(e.X, info, scope, consts, depth+1)
	case *ast.Ident:
		if scope != nil && scope.bound[e.Name] {
			if scope.opaque[e.Name] {
				return false
			}
			if init, ok := scope.inits[e.Name]; ok {
				return permGuardExprRefsOSCreate(init, info, scope, consts, depth+1)
			}
			// Param/reassigned local: do not follow a same-named package const.
			return false
		}
		if consts != nil {
			if ent, ok := consts.entry(e.Name); ok {
				return permGuardExprRefsOSCreate(ent.expr, ent.info, nil, consts, depth+1)
			}
		}
		if e.Obj == nil && info.dotOS && e.Name == "O_CREATE" {
			return true
		}
		return false
	case *ast.BinaryExpr:
		return permGuardExprRefsOSCreate(e.X, info, scope, consts, depth+1) ||
			permGuardExprRefsOSCreate(e.Y, info, scope, consts, depth+1)
	case *ast.ParenExpr:
		return permGuardExprRefsOSCreate(e.X, info, scope, consts, depth+1)
	case *ast.CallExpr:
		for _, arg := range e.Args {
			if permGuardExprRefsOSCreate(arg, info, scope, consts, depth+1) {
				return true
			}
		}
	}
	return false
}

// permGuardEval statically evaluates an integer mode/flags expression. The
// second return is false when any operand cannot be resolved, in which case
// callers must not report. The qualifier/dot-import info of the file that
// defines the expression is required so same-named constants or conversions
// from unrelated packages are not mistaken for os/io-fs values.
func permGuardEval(expr ast.Expr, info *permGuardImportInfo, consts *permGuardConstEval, scope *permGuardFuncScope, depth int) (int64, bool) {
	if expr == nil || depth > 32 {
		return 0, false
	}
	if info == nil {
		info = &permGuardImportInfo{}
	}
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.INT {
			return 0, false
		}
		v, err := strconv.ParseInt(e.Value, 0, 64)
		if err != nil {
			return 0, false
		}
		return v, true
	case *ast.ParenExpr:
		return permGuardEval(e.X, info, consts, scope, depth+1)
	case *ast.CallExpr:
		// os.FileMode(...) / fs.FileMode(...) conversion wrapper, also under
		// a custom alias or dot import; unrelated X.FileMode is not evaluated.
		switch f := e.Fun.(type) {
		case *ast.SelectorExpr:
			if f.Sel.Name != "FileMode" {
				return 0, false
			}
			id, ok := f.X.(*ast.Ident)
			if !ok || id.Obj != nil || (!info.osAliases[id.Name] && !info.fsAliases[id.Name]) {
				return 0, false
			}
		case *ast.Ident:
			if f.Name != "FileMode" || f.Obj != nil || (!info.dotOS && !info.dotFS) {
				return 0, false
			}
		default:
			return 0, false
		}
		if len(e.Args) != 1 {
			return 0, false
		}
		return permGuardEval(e.Args[0], info, consts, scope, depth+1)
	case *ast.SelectorExpr:
		id, ok := e.X.(*ast.Ident)
		if !ok || id.Obj != nil {
			return 0, false
		}
		if info.osAliases[id.Name] {
			if v, ok := permGuardOSFlags[e.Sel.Name]; ok {
				return v, true
			}
			if e.Sel.Name == "ModePerm" {
				return 0o777, true
			}
		}
		if info.fsAliases[id.Name] && e.Sel.Name == "ModePerm" {
			return 0o777, true
		}
		return 0, false
	case *ast.Ident:
		// Function-bound identifiers never fall back to a same-named package
		// const or dot-imported constant. Resolve a stable initializer, or a
		// reassigned local whose every assignment is one constant value;
		// parameters and divergent locals stay unknown.
		if scope != nil && scope.bound[e.Name] {
			if scope.opaque[e.Name] {
				return 0, false
			}
			if init, ok := scope.inits[e.Name]; ok {
				return permGuardEval(init, info, consts, scope, depth+1)
			}
			return scope.permGuardLocalConstant(e.Name, info, consts, depth)
		}
		if consts != nil {
			if v, ok := consts.lookup(e.Name); ok {
				return v, true
			}
		}
		// Dot-imported os/fs constants.
		if info.dotOS {
			if v, ok := permGuardOSFlags[e.Name]; ok {
				return v, true
			}
			if e.Name == "ModePerm" {
				return 0o777, true
			}
		}
		if info.dotFS && e.Name == "ModePerm" {
			return 0o777, true
		}
		return 0, false
	case *ast.BinaryExpr:
		lv, lok := permGuardEval(e.X, info, consts, scope, depth+1)
		rv, rok := permGuardEval(e.Y, info, consts, scope, depth+1)
		if !lok || !rok {
			return 0, false
		}
		switch e.Op {
		case token.OR:
			return lv | rv, true
		case token.AND:
			return lv & rv, true
		case token.XOR:
			return lv ^ rv, true
		case token.ADD:
			return lv + rv, true
		case token.SUB:
			return lv - rv, true
		case token.SHL:
			return lv << rv, true
		}
		return 0, false
	case *ast.UnaryExpr:
		v, ok := permGuardEval(e.X, info, consts, scope, depth+1)
		if !ok {
			return 0, false
		}
		switch e.Op {
		case token.XOR:
			return ^v, true
		case token.SUB:
			return -v, true
		}
		return 0, false
	}
	return 0, false
}

// permGuardFileConstExprs returns package-level const expressions declared in
// one file, keyed by name.
func permGuardFileConstExprs(file *ast.File) map[string]ast.Expr {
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

// permGuardFileConstEntries maps const names to their expression and the
// import info of the file that declares them.
func permGuardFileConstEntries(file *ast.File, info permGuardImportInfo) map[string]permGuardConstEntry {
	out := map[string]permGuardConstEntry{}
	for name, expr := range permGuardFileConstExprs(file) {
		out[name] = permGuardConstEntry{expr: expr, info: info}
	}
	return out
}

// permGuardPathAtoms is the structured result of inspecting a path argument:
// literal string fragments (which may contain "/" or "\\" separators) and
// identifier/field name tokens. Generic path-constructor function names are
// deliberately absent so a trailing "Join" can never corrupt a basename check.
type permGuardPathAtoms struct {
	literals []string
	words    []string
}

func permGuardExprAtoms(expr ast.Expr, scope *permGuardFuncScope, consts *permGuardConstEval, depth int) permGuardPathAtoms {
	var a permGuardPathAtoms
	if expr == nil || depth > 32 {
		return a
	}
	add := func(x permGuardPathAtoms) {
		a.literals = append(a.literals, x.literals...)
		a.words = append(a.words, x.words...)
	}
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			if s, err := strconv.Unquote(e.Value); err == nil {
				a.literals = append(a.literals, s)
			}
		}
	case *ast.ParenExpr:
		add(permGuardExprAtoms(e.X, scope, consts, depth+1))
	case *ast.BinaryExpr:
		add(permGuardExprAtoms(e.X, scope, consts, depth+1))
		add(permGuardExprAtoms(e.Y, scope, consts, depth+1))
	case *ast.Ident:
		// Always keep the identifier word: the parser leaves package-level
		// const/var references with Obj == nil, so dropping it would lose
		// cross-file names such as a sibling-file tokenFile constant.
		a.words = append(a.words, e.Name)
		if scope != nil && scope.bound[e.Name] {
			// Function-bound name: follow only a stable, non-opaque local
			// initializer; never substitute a same-named package constant.
			if !scope.opaque[e.Name] {
				if init, ok := scope.inits[e.Name]; ok {
					add(permGuardExprAtoms(init, scope, consts, depth+1))
				}
			}
		} else if consts != nil {
			if s, ok := consts.lookupString(e.Name); ok {
				a.literals = append(a.literals, s)
			}
		}
	case *ast.SelectorExpr:
		add(permGuardExprAtoms(e.X, scope, consts, depth+1))
		a.words = append(a.words, e.Sel.Name)
	case *ast.CallExpr:
		// Only arguments carry path data. Constructor function names such as
		// Join/Clean/Abs/Dir/Base/Sprintf are intentionally not collected.
		for _, arg := range e.Args {
			add(permGuardExprAtoms(arg, scope, consts, depth+1))
		}
	case *ast.IndexExpr:
		add(permGuardExprAtoms(e.X, scope, consts, depth+1))
		add(permGuardExprAtoms(e.Index, scope, consts, depth+1))
	case *ast.StarExpr:
		add(permGuardExprAtoms(e.X, scope, consts, depth+1))
	}
	return a
}

func permGuardAtomsText(a permGuardPathAtoms) string {
	parts := make([]string, 0, len(a.literals)+len(a.words))
	parts = append(parts, a.literals...)
	parts = append(parts, a.words...)
	return strings.Join(parts, " ")
}

// permGuardEvalString evaluates a string constant expression (literal,
// parenthesized or simple concatenation), following package-level constants.
func permGuardEvalString(expr ast.Expr, info *permGuardImportInfo, consts *permGuardConstEval, depth int) (string, bool) {
	if expr == nil || depth > 32 {
		return "", false
	}
	if info == nil {
		info = &permGuardImportInfo{}
	}
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(e.Value)
		return s, err == nil
	case *ast.ParenExpr:
		return permGuardEvalString(e.X, info, consts, depth+1)
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		l, lok := permGuardEvalString(e.X, info, consts, depth+1)
		r, rok := permGuardEvalString(e.Y, info, consts, depth+1)
		if !lok || !rok {
			return "", false
		}
		return l + r, true
	case *ast.Ident:
		if consts != nil {
			return consts.lookupString(e.Name)
		}
		return "", false
	}
	return "", false
}

// permGuardWords splits a path string into lowercase word tokens, honoring
// separators and camelCase boundaries.
func permGuardWords(text string) []string {
	var words []string
	var cur []rune
	runes := []rune(text)

	flush := func() {
		if len(cur) > 0 {
			words = append(words, strings.ToLower(string(cur)))
			cur = nil
		}
	}
	for i, r := range runes {
		isAlpha := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		isDigit := r >= '0' && r <= '9'
		if !isAlpha && !isDigit {
			flush()
			continue
		}
		if isAlpha && r >= 'A' && r <= 'Z' && len(cur) > 0 {
			prev := cur[len(cur)-1]
			prevLower := prev >= 'a' && prev <= 'z'
			prevDigit := prev >= '0' && prev <= '9'
			// Boundary before an uppercase when the previous rune is a
			// lowercase letter/digit, or when this uppercase starts the
			// last capital of an acronym followed by a lowercase.
			nextLower := i+1 < len(runes) && runes[i+1] >= 'a' && runes[i+1] <= 'z'
			if prevLower || prevDigit || (prev >= 'A' && prev <= 'Z' && nextLower) {
				flush()
			}
		}
		if isAlpha {
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			}
		}
		cur = append(cur, r)
	}
	flush()
	return words
}

// permGuardSensitiveKeywords are exact word matches after tokenization. The
// list follows the high-confidence contract: standalone "key" is deliberately
// absent because it commonly names cache/worktree keys rather than secrets;
// key material is matched via api_key/private_key/privkey and the .key/.pem
// extensions instead.
var permGuardSensitiveKeywords = map[string]bool{
	"token":       true,
	"tokens":      true,
	"secret":      true,
	"secrets":     true,
	"cred":        true,
	"creds":       true,
	"credential":  true,
	"credentials": true,
	"auth":        true,
	"oauth":       true,
	"cookie":      true,
	"cookies":     true,
	"session":     true,
	"sessions":    true,
	"password":    true,
	"passwd":      true,
	"privkey":     true,
	"sqlite":      true,
	"sqlite3":     true,
}

// permGuardSensitiveCompounds are separator-stripped substrings matched on the
// normalized path (e.g. api_key -> apikey).
var permGuardSensitiveCompounds = []string{
	"apikey",
	"privatekey",
	"privkey",
	"password",
	"passwd",
	"credentials",
}

// permGuardPublicSegments mark non-sensitive public/test/asset path segments
// that suppress the sensitive finding.
// permGuardPublicExts are documentation/image/metadata extensions that hold
// public artifacts rather than credentials.
var permGuardPublicExts = map[string]bool{
	".md": true, ".markdown": true, ".rst": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true,
	".svg": true, ".webp": true, ".ico": true, ".bmp": true,
	".pdf": true, ".html": true, ".css": true,
}

// permGuardPathSensitive reports whether any literal fragment, path segment
// or identifier word names a credential, secret, token, session, cookie, key or
// database by segment/word boundary. Each literal fragment is checked
// independently so a trailing constructor name can never mask a basename.
func permGuardPathSensitive(atoms permGuardPathAtoms) bool {
	var joined strings.Builder
	for _, lit := range atoms.literals {
		joined.WriteString(lit)
		joined.WriteByte(' ')
	}
	for _, word := range atoms.words {
		joined.WriteString(word)
		joined.WriteByte(' ')
	}
	lowerJoined := strings.ToLower(joined.String())
	normalized := strings.NewReplacer("_", "", "-", "", ".", "", " ", "", "/", "", "\\", "").Replace(lowerJoined)

	for _, compound := range permGuardSensitiveCompounds {
		if strings.Contains(normalized, compound) {
			return true
		}
	}

	for _, lit := range atoms.literals {
		lower := strings.ToLower(lit)
		clean := strings.ReplaceAll(lower, "\\", "/")
		base := permGuardBaseName(clean)
		switch {
		case strings.HasSuffix(base, ".pem"),
			strings.HasSuffix(base, ".key"),
			strings.HasSuffix(base, ".db"),
			strings.HasSuffix(base, ".sqlite"),
			strings.HasSuffix(base, ".sqlite3"):
			return true
		}
		for _, seg := range strings.Split(clean, "/") {
			if seg == "state.json" || seg == "store.json" {
				return true
			}
		}
		for _, word := range permGuardWords(lit) {
			if permGuardSensitiveKeywords[word] {
				return true
			}
		}
	}

	for _, raw := range atoms.words {
		for _, word := range permGuardWords(raw) {
			if permGuardSensitiveKeywords[word] {
				return true
			}
		}
	}
	return false
}

// permGuardLastLiteralBase returns the basename of the final path literal.
// Identifiers without a literal do not yield a filename for extension checks.
func permGuardLastLiteralBase(atoms permGuardPathAtoms) string {
	for i := len(atoms.literals) - 1; i >= 0; i-- {
		if base := strings.ToLower(permGuardBaseName(atoms.literals[i])); base != "" {
			return base
		}
	}
	return ""
}

// permGuardIsPublicArtifact suppresses findings only when the file itself is
// intrinsically public: documentation, images or a README/SKILL-style name.
// A parent directory such as cache, export, report, test or assets never
// exempts an explicitly sensitive filename (for example token.json inside a
// cache directory is still a real leak); test fixtures are excluded at the
// directory/file walker level instead.
func permGuardIsPublicArtifact(atoms permGuardPathAtoms) bool {
	base := permGuardLastLiteralBase(atoms)
	if base == "" {
		return false
	}
	if ext := filepath.Ext(base); ext != "" && permGuardPublicExts[ext] {
		return true
	}
	for _, prefix := range []string{"readme", "skill", "changelog", "license", "notice"} {
		if strings.HasPrefix(base, prefix) {
			return true
		}
	}
	return false
}

func permGuardBaseName(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		p = p[i+1:]
	}
	return p
}

func permGuardOctal(v int64) string {
	return fmt.Sprintf("0o%03o", v&0o7777)
}

// permGuardEvaluateBaseline compares findings against the shrink-only
// baseline. Over-baseline files block; files that improved below baseline
// also block until the baseline is tightened with UPDATE_PERMGUARD_BASELINE=1.
func permGuardEvaluateBaseline(findings []Finding, baseline map[string]int) []string {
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
	slices.Sort(files)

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
				"%s: found %d insecure file-permission finding(s), baseline allows %d (%s); tighten sensitive files to 0600, sensitive directories to 0700 and never use world-writable modes",
				file, got, limit, strings.Join(details, "; "),
			))
		case got < limit:
			problems = append(problems, fmt.Sprintf(
				"%s: improved below baseline (%d -> %d); tighten %s with UPDATE_PERMGUARD_BASELINE=1 go -C tools test ./httpguard",
				file, limit, got, PermGuardBaselineFilename,
			))
		}
	}
	return problems
}
