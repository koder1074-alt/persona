// timerguard.go enforces timer resource-lifecycle invariants across top-level
// extensions/ using Go's AST parser and a shrink-only baseline ratchet. It
// tracks three classes of risk:
//
//   - time.Tick calls, whose underlying timer can never be stopped;
//   - time.NewTicker / time.NewTimer values that are neither Stop()ped nor
//     transferred out of the function (returned, passed onward, stored into a
//     field/index/channel or a package-level variable);
//   - time.After calls inside a loop body, where every iteration allocates a
//     timer that can only be reclaimed after its duration elapses.
//
// The analyzer is deliberately syntactic and scope aware: it resolves the
// "time" package through the file's actual imports and never treats a local
// parameter or variable named "time" as the package. Function literals get an
// independent scope and an independent loop depth, so an outer for loop does
// not taint non-loop code inside a closure.
//
// It is independent of the other guards in this package; every package-level
// symbol it introduces carries the timerGuard/TimerGuard prefix.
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

// TimerGuardKindTimerTick classifies a time.Tick call. The returned channel
// cannot be closed or stopped, so the underlying timer leaks for the process
// lifetime.
const TimerGuardKindTimerTick FindingKind = "time_tick_unstoppable"

// TimerGuardKindTimerUnstopped classifies a time.NewTicker / time.NewTimer
// value that is never Stop()ped and never escapes its declaring function.
const TimerGuardKindTimerUnstopped FindingKind = "timer_without_stop_or_escape"

// TimerGuardKindTimerAfterInLoop classifies a time.After call textually inside
// a for/range body (including select branches inside that loop).
const TimerGuardKindTimerAfterInLoop FindingKind = "time_after_inside_loop"

// TimerGuardBaselineFilename is the shrink-only baseline for timer findings.
const TimerGuardBaselineFilename = "timer_leak_baseline.json"

// TimerGuardBaselinePath is the repository-relative baseline path used by git
// show when comparing against the base revision in tests.
const TimerGuardBaselinePath = "tools/httpguard/" + TimerGuardBaselineFilename

const timerGuardBaselineDescription = "Shrink-only baseline of timer resource leaks in extensions/ non-test Go code: time.Tick calls (never stoppable), time.NewTicker/time.NewTimer values that are neither Stop()ped nor transferred out, and time.After calls inside loop bodies. Counts may stay the same or decrease, never increase; files not listed allow 0. Replace time.Tick with time.NewTicker + Stop, Stop every NewTicker/NewTimer on all paths (including defer and aliases), and reuse a NewTimer with Stop/Reset instead of time.After in loops."

// timerGuardAlloc is one distinct NewTicker/NewTimer allocation.
type timerGuardAlloc struct {
	id      int
	kind    string // "ticker" or "timer"
	line    int
	stopped bool
	escaped bool
}

// timerGuardBinding is the lexical binding of a local name to the timer
// allocation ids currently reachable through it. Aliases share ids. The
// stopped/escaped flags are binding level so a Stop or transfer textually
// before a later reassignment still applies to the allocations bound to the
// name afterwards (conservative "stopped on some path" semantics).
type timerGuardBinding struct {
	timers  []int
	stopped bool
	escaped bool
}

// timerGuardScope is one lexical scope (function, block, if/for/switch/select
// clause). A nil parent is the function scope.
type timerGuardScope struct {
	parent *timerGuardScope
	vars   map[string]*timerGuardBinding
}

func timerGuardNewScope(parent *timerGuardScope) *timerGuardScope {
	return &timerGuardScope{parent: parent, vars: map[string]*timerGuardBinding{}}
}

func (s *timerGuardScope) lookup(name string) *timerGuardBinding {
	for sc := s; sc != nil; sc = sc.parent {
		if b, ok := sc.vars[name]; ok {
			return b
		}
	}
	return nil
}

func (s *timerGuardScope) declare(name string) *timerGuardBinding {
	b := &timerGuardBinding{}
	s.vars[name] = b
	return b
}

// timerGuardAnalyzer holds per-file state.
type timerGuardAnalyzer struct {
	fset      *token.FileSet
	relPath   string
	aliases   map[string]bool // names bound to stdlib "time" by import
	dotImport bool
	pkgDecls  map[string]bool // package-level names (shadow dot imports)

	allocs    map[*ast.CallExpr]int
	allocList []*timerGuardAlloc
	nextID    int

	findings []Finding
}

func timerGuardNewAnalyzer(fset *token.FileSet, relPath string, file *ast.File) *timerGuardAnalyzer {
	a := &timerGuardAnalyzer{
		fset:     fset,
		relPath:  relPath,
		aliases:  map[string]bool{},
		pkgDecls: map[string]bool{},
		allocs:   map[*ast.CallExpr]int{},
	}
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil || importPath != "time" {
			continue
		}
		if spec.Name == nil {
			a.aliases["time"] = true
			continue
		}
		switch spec.Name.Name {
		case "_":
		case ".":
			a.dotImport = true
		default:
			a.aliases[spec.Name.Name] = true
		}
	}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			a.pkgDecls[d.Name.Name] = true
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, name := range vs.Names {
					a.pkgDecls[name.Name] = true
				}
			}
		}
	}
	return a
}

// ScanTimerGuardFile parses a single Go source buffer and returns every timer
// lifecycle finding it contains.
func ScanTimerGuardFile(relPath string, src []byte) ([]Finding, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, relPath, src, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", relPath, err)
	}
	if !timerGuardFileUsesTime(file) {
		return nil, nil
	}
	a := timerGuardNewAnalyzer(fset, relPath, file)
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		a.walkFunc(fd)
	}
	return a.timerGuardFindings(), nil
}

// timerGuardFileUsesTime reports whether the file imports the standard "time"
// package at all. Without it there is nothing this guard can attribute.
func timerGuardFileUsesTime(file *ast.File) bool {
	for _, spec := range file.Imports {
		if p, err := strconv.Unquote(spec.Path.Value); err == nil && p == "time" {
			return true
		}
	}
	return false
}

// ScanTimerGuardExtensionsDir walks extensions/ and scans every non-test Go
// file outside testdata/, mirroring ScanExtensionsDir's traversal rules.
func ScanTimerGuardExtensionsDir(repoRoot string) ([]Finding, int, error) {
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
		fileFindings, err := ScanTimerGuardFile(rel, src)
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

// TimerGuardFindRepoRoot walks upward from the current working directory until
// it finds the repository root (the directory containing both extensions/ and
// tools/httpguard/). os.Getwd keeps this working under -trimpath and regardless
// of the directory the test binary was launched from.
func TimerGuardFindRepoRoot() string {
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	dir := wd
	for {
		if timerGuardIsDir(filepath.Join(dir, "extensions")) &&
			timerGuardIsDir(filepath.Join(dir, "tools", "httpguard")) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return wd
		}
		dir = parent
	}
}

func timerGuardIsDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

// EvaluateTimerGuardBaseline compares scanned findings against the baseline.
// Every over-baseline file is blocking; a file improved below its baseline is
// also blocking until the baseline is tightened so allowance cannot become
// slack.
func EvaluateTimerGuardBaseline(findings []Finding, baseline map[string]int) []string {
	actual := CountByFile(findings)
	byFile := make(map[string][]Finding)
	for _, f := range findings {
		byFile[f.File] = append(byFile[f.File], f)
	}

	seen := make(map[string]bool, len(actual)+len(baseline))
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
				"%s: found %d timer leak finding(s), baseline allows %d (%s); stop every NewTicker/NewTimer, avoid time.Tick, and replace time.After in loops with a reusable timer",
				file, got, limit, strings.Join(details, "; "),
			))
		case got < limit:
			problems = append(problems, fmt.Sprintf(
				"%s: improved below baseline (%d -> %d); tighten %s with UPDATE_TIMERGUARD_BASELINE=1 go -C tools test ./httpguard",
				file, limit, got, TimerGuardBaselineFilename,
			))
		}
	}
	return problems
}

func (a *timerGuardAnalyzer) position(n ast.Node) int {
	return a.fset.Position(n.Pos()).Line
}

// timeCallName resolves the name of a time package call under the current
// lexical scope. It returns ok=false when the root identifier is a local
// shadow (parameter, local, range variable, etc.) rather than the import.
func (a *timerGuardAnalyzer) timeCallName(fun ast.Expr, scope *timerGuardScope) (string, bool) {
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		root, ok := f.X.(*ast.Ident)
		if !ok {
			return "", false
		}
		if scope.lookup(root.Name) != nil {
			return "", false
		}
		if !a.aliases[root.Name] {
			return "", false
		}
		return f.Sel.Name, true
	case *ast.Ident:
		if !a.dotImport || scope.lookup(f.Name) != nil || a.pkgDecls[f.Name] {
			return "", false
		}
		switch f.Name {
		case "After", "NewTicker", "NewTimer", "Tick":
			return f.Name, true
		}
	}
	return "", false
}

func (a *timerGuardAnalyzer) walkFunc(fd *ast.FuncDecl) {
	scope := timerGuardNewScope(nil)
	if fd.Recv != nil {
		for _, field := range fd.Recv.List {
			for _, name := range field.Names {
				scope.declare(name.Name)
			}
		}
	}
	if fd.Type.Params != nil {
		for _, field := range fd.Type.Params.List {
			for _, name := range field.Names {
				scope.declare(name.Name)
			}
		}
	}
	if fd.Type.Results != nil {
		for _, field := range fd.Type.Results.List {
			for _, name := range field.Names {
				scope.declare(name.Name)
			}
		}
	}
	a.walkBlock(fd.Body, scope, 0)
}

func (a *timerGuardAnalyzer) walkBlock(block *ast.BlockStmt, parent *timerGuardScope, loopDepth int) {
	if block == nil {
		return
	}
	scope := timerGuardNewScope(parent)
	for _, stmt := range block.List {
		a.walkStmt(stmt, scope, loopDepth)
	}
}

func (a *timerGuardAnalyzer) walkStmt(stmt ast.Stmt, scope *timerGuardScope, loopDepth int) {
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		a.walkBlock(s, scope, loopDepth)

	case *ast.EmptyStmt:

	case *ast.LabeledStmt:
		a.walkStmt(s.Stmt, scope, loopDepth)

	case *ast.ExprStmt:
		a.walkExpr(s.X, scope, loopDepth)

	case *ast.SendStmt:
		a.walkExpr(s.Chan, scope, loopDepth)
		a.markValueEscaped(s.Value, scope)
		a.walkExpr(s.Value, scope, loopDepth)

	case *ast.IncDecStmt:
		a.walkExpr(s.X, scope, loopDepth)

	case *ast.AssignStmt:
		a.walkAssign(s, scope, loopDepth)

	case *ast.DeclStmt:
		if gen, ok := s.Decl.(*ast.GenDecl); ok {
			a.walkGenDecl(gen, scope, loopDepth)
		}

	case *ast.ReturnStmt:
		for _, r := range s.Results {
			a.markValueEscaped(r, scope)
			a.walkExpr(r, scope, loopDepth)
		}

	case *ast.GoStmt:
		a.walkExpr(s.Call, scope, loopDepth)

	case *ast.DeferStmt:
		a.walkExpr(s.Call, scope, loopDepth)

	case *ast.BranchStmt:

	case *ast.IfStmt:
		child := timerGuardNewScope(scope)
		if s.Init != nil {
			a.walkStmt(s.Init, child, loopDepth)
		}
		if s.Cond != nil {
			a.walkExpr(s.Cond, child, loopDepth)
		}
		a.walkBlock(s.Body, child, loopDepth)
		if s.Else != nil {
			switch elseStmt := s.Else.(type) {
			case *ast.BlockStmt:
				a.walkBlock(elseStmt, child, loopDepth)
			case *ast.IfStmt:
				a.walkStmt(elseStmt, child, loopDepth)
			}
		}

	case *ast.ForStmt:
		child := timerGuardNewScope(scope)
		if s.Init != nil {
			a.walkStmt(s.Init, child, loopDepth)
		}
		if s.Cond != nil {
			a.walkExpr(s.Cond, child, loopDepth)
		}
		a.walkBlock(s.Body, child, loopDepth+1)
		if s.Post != nil {
			a.walkStmt(s.Post, child, loopDepth+1)
		}

	case *ast.RangeStmt:
		child := timerGuardNewScope(scope)
		if s.Key != nil {
			if id, ok := s.Key.(*ast.Ident); ok && id.Name != "_" {
				child.declare(id.Name)
			}
		}
		if s.Value != nil {
			if id, ok := s.Value.(*ast.Ident); ok && id.Name != "_" {
				child.declare(id.Name)
			}
		}
		a.walkExpr(s.X, child, loopDepth)
		a.walkBlock(s.Body, child, loopDepth+1)

	case *ast.SwitchStmt:
		child := timerGuardNewScope(scope)
		if s.Init != nil {
			a.walkStmt(s.Init, child, loopDepth)
		}
		if s.Tag != nil {
			a.walkExpr(s.Tag, child, loopDepth)
		}
		a.walkCaseClauses(s.Body, child, loopDepth)

	case *ast.TypeSwitchStmt:
		child := timerGuardNewScope(scope)
		if s.Init != nil {
			a.walkStmt(s.Init, child, loopDepth)
		}
		if s.Assign != nil {
			a.walkStmt(s.Assign, child, loopDepth)
		}
		a.walkCaseClauses(s.Body, child, loopDepth)

	case *ast.SelectStmt:
		if s.Body != nil {
			for _, comm := range s.Body.List {
				clause, ok := comm.(*ast.CommClause)
				if !ok {
					continue
				}
				child := timerGuardNewScope(scope)
				if clause.Comm != nil {
					a.walkStmt(clause.Comm, child, loopDepth)
				}
				a.walkBlockList(clause.Body, child, loopDepth)
			}
		}
	}
}

func (a *timerGuardAnalyzer) walkBlockList(list []ast.Stmt, scope *timerGuardScope, loopDepth int) {
	for _, stmt := range list {
		a.walkStmt(stmt, scope, loopDepth)
	}
}

func (a *timerGuardAnalyzer) walkCaseClauses(body *ast.BlockStmt, parent *timerGuardScope, loopDepth int) {
	if body == nil {
		return
	}
	for _, stmt := range body.List {
		clause, ok := stmt.(*ast.CaseClause)
		if !ok {
			continue
		}
		scope := timerGuardNewScope(parent)
		for _, expr := range clause.List {
			a.walkExpr(expr, scope, loopDepth)
		}
		a.walkBlockList(clause.Body, scope, loopDepth)
	}
}

func (a *timerGuardAnalyzer) walkGenDecl(gen *ast.GenDecl, scope *timerGuardScope, loopDepth int) {
	for _, spec := range gen.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		// Fully traverse initializers at the current loop depth so time.Tick,
		// in-loop time.After and nested constructors are all observed. This runs
		// before the names are declared, matching the initializer scope.
		for _, value := range vs.Values {
			a.walkExpr(value, scope, loopDepth)
		}
		for i, name := range vs.Names {
			if name.Name == "_" {
				continue
			}
			binding := scope.declare(name.Name)
			if i < len(vs.Values) {
				a.bindValue(vs.Values[i], binding, scope)
			}
		}
	}
}

// bindValue associates a freshly declared name with the timer allocation (or
// alias) produced by its initializer expression.
func (a *timerGuardAnalyzer) bindValue(expr ast.Expr, binding *timerGuardBinding, scope *timerGuardScope) {
	for _, id := range a.timerIDsInExpr(expr, scope) {
		a.bindAlloc(binding, id)
	}
}

// timerIDsInExpr returns every timer allocation id reachable as the value of
// expr: a constructor call, a timer-holding local identifier, or timers nested
// inside a composite literal (struct field, slice or map element). Parentheses
// and address/dereference wrappers are followed.
func (a *timerGuardAnalyzer) timerIDsInExpr(expr ast.Expr, scope *timerGuardScope) []int {
	var ids []int
	seen := map[int]bool{}
	add := func(id int) {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	var walk func(ast.Expr)
	walk = func(e ast.Expr) {
		if e == nil {
			return
		}
		switch x := timerGuardUnwrap(e).(type) {
		case *ast.CompositeLit:
			for _, elt := range x.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					walk(kv.Value)
				} else {
					walk(elt)
				}
			}
		case *ast.Ident:
			if b := scope.lookup(x.Name); b != nil {
				for _, id := range b.timers {
					add(id)
				}
			}
		case *ast.CallExpr:
			if id, ok := a.timerAllocID(x, scope); ok {
				add(id)
			}
		}
	}
	walk(expr)
	return ids
}

// bindAlloc links an allocation id to a binding and propagates any state the
// binding already acquired (Stop/transfer before the allocation was bound).
func (a *timerGuardAnalyzer) bindAlloc(binding *timerGuardBinding, id int) {
	for _, existing := range binding.timers {
		if existing == id {
			return
		}
	}
	binding.timers = append(binding.timers, id)
	if binding.stopped {
		a.markAllocStopped(id)
	}
	if binding.escaped {
		a.markAllocEscaped(id)
	}
}

func (a *timerGuardAnalyzer) stopBinding(b *timerGuardBinding) {
	b.stopped = true
	for _, id := range b.timers {
		a.markAllocStopped(id)
	}
}

func (a *timerGuardAnalyzer) escapeBinding(b *timerGuardBinding) {
	b.escaped = true
	for _, id := range b.timers {
		a.markAllocEscaped(id)
	}
}

func (a *timerGuardAnalyzer) walkAssign(s *ast.AssignStmt, scope *timerGuardScope, loopDepth int) {
	// Walk RHS/LHS first so nested calls (including direct constructor calls)
	// are classified and allocations exist before binding.
	for _, rhs := range s.Rhs {
		a.walkExpr(rhs, scope, loopDepth)
	}
	for _, lhs := range s.Lhs {
		a.walkExpr(lhs, scope, loopDepth)
	}

	// := declares new locals in the current scope, but a name already declared
	// in this same scope is reused (multi-variable short declaration).
	if s.Tok == token.DEFINE {
		for i, lhs := range s.Lhs {
			id, ok := lhs.(*ast.Ident)
			if !ok || id.Name == "_" {
				continue
			}
			binding, declared := scope.vars[id.Name]
			if !declared {
				binding = scope.declare(id.Name)
			}
			if i < len(s.Rhs) {
				a.bindValue(s.Rhs[i], binding, scope)
			}
		}
		return
	}

	// Plain assignment (=): propagate aliases or record ownership transfer.
	for i, lhs := range s.Lhs {
		if i >= len(s.Rhs) {
			continue
		}
		// Assignments to the blank identifier discard a value; they neither
		// alias nor transfer ownership.
		if id, ok := lhs.(*ast.Ident); ok && id.Name == "_" {
			continue
		}
		rhsIDs := a.timerIDsInExpr(s.Rhs[i], scope)
		switch l := lhs.(type) {
		case *ast.Ident:
			if existing := scope.lookup(l.Name); existing != nil {
				// A sequential assignment replaces the binding's current
				// timer set: an overwritten allocation is no longer reachable
				// through this name and is judged on its own lifecycle (only
				// branch-merge joins would union the sets). The binding-level
				// stopped/escaped flags still apply to the new value.
				existing.timers = nil
				for _, id := range rhsIDs {
					a.bindAlloc(existing, id)
				}
			} else if len(rhsIDs) > 0 {
				// Assignment to a package-level or otherwise non-local name:
				// ownership leaves the function.
				for _, id := range rhsIDs {
					a.markAllocEscaped(id)
				}
			}
		case *ast.SelectorExpr, *ast.IndexExpr, *ast.IndexListExpr, *ast.StarExpr:
			a.markValueEscaped(s.Rhs[i], scope)
		}
	}
}

// markValueEscaped marks a timer value as transferred out when it is passed
// as a call argument, returned, sent on a channel, or stored through a
// field/index. Only the timer itself counts: a selector such as t.C (the
// timer's channel) is not the timer and does not transfer ownership. Composite
// literals and nested calls are followed so holders like S{t: t} or
// wrap(t) still count.
func (a *timerGuardAnalyzer) markValueEscaped(expr ast.Expr, scope *timerGuardScope) {
	if expr == nil {
		return
	}
	switch e := timerGuardUnwrap(expr).(type) {
	case *ast.Ident:
		if b := scope.lookup(e.Name); b != nil {
			a.escapeBinding(b)
		}
	case *ast.CallExpr:
		if id, ok := a.timerAllocID(e, scope); ok {
			a.markAllocEscaped(id)
			return
		}
		for _, arg := range e.Args {
			a.markValueEscaped(arg, scope)
		}
	case *ast.CompositeLit:
		for _, elt := range e.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				a.markValueEscaped(kv.Value, scope)
			} else {
				a.markValueEscaped(elt, scope)
			}
		}
	}
}

func (a *timerGuardAnalyzer) walkExpr(expr ast.Expr, scope *timerGuardScope, loopDepth int) {
	if expr == nil {
		return
	}
	switch e := expr.(type) {
	case *ast.CallExpr:
		a.handleCall(e, scope, loopDepth)
		a.walkExpr(e.Fun, scope, loopDepth)
		for _, arg := range e.Args {
			// Passing a timer into any call transfers ownership to that
			// function, which the guard treats as an escape.
			a.markValueEscaped(arg, scope)
			a.walkExpr(arg, scope, loopDepth)
		}

	case *ast.FuncLit:
		fscope := timerGuardNewScope(scope)
		if e.Type.Params != nil {
			for _, field := range e.Type.Params.List {
				for _, name := range field.Names {
					fscope.declare(name.Name)
				}
			}
		}
		if e.Type.Results != nil {
			for _, field := range e.Type.Results.List {
				for _, name := range field.Names {
					fscope.declare(name.Name)
				}
			}
		}
		// Closures have an independent loop depth.
		a.walkBlock(e.Body, fscope, 0)

	case *ast.CompositeLit:
		if e.Type != nil {
			a.walkExpr(e.Type, scope, loopDepth)
		}
		for _, elt := range e.Elts {
			a.walkExpr(elt, scope, loopDepth)
		}

	case *ast.ParenExpr:
		a.walkExpr(e.X, scope, loopDepth)
	case *ast.UnaryExpr:
		a.walkExpr(e.X, scope, loopDepth)
	case *ast.BinaryExpr:
		a.walkExpr(e.X, scope, loopDepth)
		a.walkExpr(e.Y, scope, loopDepth)
	case *ast.KeyValueExpr:
		a.walkExpr(e.Key, scope, loopDepth)
		a.walkExpr(e.Value, scope, loopDepth)
	case *ast.IndexExpr:
		a.walkExpr(e.X, scope, loopDepth)
		a.walkExpr(e.Index, scope, loopDepth)
	case *ast.IndexListExpr:
		a.walkExpr(e.X, scope, loopDepth)
		for _, idx := range e.Indices {
			a.walkExpr(idx, scope, loopDepth)
		}
	case *ast.SliceExpr:
		a.walkExpr(e.X, scope, loopDepth)
		a.walkExpr(e.Low, scope, loopDepth)
		a.walkExpr(e.High, scope, loopDepth)
		a.walkExpr(e.Max, scope, loopDepth)
	case *ast.StarExpr:
		a.walkExpr(e.X, scope, loopDepth)
	case *ast.TypeAssertExpr:
		a.walkExpr(e.X, scope, loopDepth)
	case *ast.SelectorExpr:
		a.walkExpr(e.X, scope, loopDepth)
	case *ast.FuncType, *ast.ArrayType, *ast.MapType, *ast.ChanType,
		*ast.InterfaceType, *ast.StructType, *ast.Ident, *ast.BasicLit:
		// No value-producing subexpressions that need analysis here.
	default:
		// Fallback: inspect children generically without crossing a FuncLit
		// boundary with the caller's loop depth.
		ast.Inspect(expr, func(n ast.Node) bool {
			if lit, ok := n.(*ast.FuncLit); ok {
				a.walkExpr(lit, scope, loopDepth)
				return false
			}
			if call, ok := n.(*ast.CallExpr); ok {
				a.handleCall(call, scope, loopDepth)
			}
			return true
		})
	}
}

func (a *timerGuardAnalyzer) handleCall(call *ast.CallExpr, scope *timerGuardScope, loopDepth int) {
	if name, ok := a.timeCallName(call.Fun, scope); ok {
		switch name {
		case "After":
			if loopDepth > 0 {
				a.addFinding(call, TimerGuardKindTimerAfterInLoop,
					"time.After is created inside a loop body; use a reusable time.NewTimer with Stop/Reset to avoid leaking one timer per iteration")
			}
		case "Tick":
			a.addFinding(call, TimerGuardKindTimerTick,
				"time.Tick cannot be stopped; use time.NewTicker and defer Stop")
		case "NewTicker", "NewTimer":
			kind := "ticker"
			if name == "NewTimer" {
				kind = "timer"
			}
			a.registerAlloc(call, kind)
			// A direct time.NewTicker(d).Stop() is recognized by the
			// Stop-selector branch below, whose receiver is this call.
		}
	}

	// <timer>.Stop() on a tracked local (including an alias or a shadowed name
	// resolved through the scope chain).
	if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Stop" {
		switch x := sel.X.(type) {
		case *ast.CallExpr:
			if id, ok := a.timerAllocID(x, scope); ok {
				a.markAllocStopped(id)
			}
		case *ast.Ident:
			if b := scope.lookup(x.Name); b != nil {
				a.stopBinding(b)
			}
		}
	}
}

func (a *timerGuardAnalyzer) registerAlloc(call *ast.CallExpr, kind string) int {
	if id, ok := a.allocs[call]; ok {
		return id
	}
	id := a.nextID
	a.nextID++
	a.allocs[call] = id
	a.allocList = append(a.allocList, &timerGuardAlloc{
		id:   id,
		kind: kind,
		line: a.position(call),
	})
	return id
}

// timerAllocID returns the allocation id for a time constructor call node,
// registering it if needed. It only resolves when the call is a real time
// package call under scope.
func (a *timerGuardAnalyzer) timerAllocID(call *ast.CallExpr, scope *timerGuardScope) (int, bool) {
	name, ok := a.timeCallName(call.Fun, scope)
	if !ok || (name != "NewTicker" && name != "NewTimer") {
		return 0, false
	}
	kind := "ticker"
	if name == "NewTimer" {
		kind = "timer"
	}
	return a.registerAlloc(call, kind), true
}

func (a *timerGuardAnalyzer) markAllocStopped(id int) {
	if al := a.allocByID(id); al != nil {
		al.stopped = true
	}
}

func (a *timerGuardAnalyzer) markAllocEscaped(id int) {
	if al := a.allocByID(id); al != nil {
		al.escaped = true
	}
}

func (a *timerGuardAnalyzer) allocByID(id int) *timerGuardAlloc {
	for _, al := range a.allocList {
		if al.id == id {
			return al
		}
	}
	return nil
}

func (a *timerGuardAnalyzer) addFinding(call *ast.CallExpr, kind FindingKind, detail string) {
	a.findings = append(a.findings, Finding{
		File:   a.relPath,
		Line:   a.position(call),
		Kind:   kind,
		Detail: detail,
	})
}

func (a *timerGuardAnalyzer) timerGuardFindings() []Finding {
	for _, al := range a.allocList {
		if al.stopped || al.escaped {
			continue
		}
		kind := TimerGuardKindTimerUnstopped
		constructor := "NewTicker"
		if al.kind == "timer" {
			constructor = "NewTimer"
		}
		detail := fmt.Sprintf("time.%s at line %d is never Stop()ped and does not leave the function; add defer t.Stop() or transfer ownership",
			constructor, al.line)
		a.findings = append(a.findings, Finding{
			File:   a.relPath,
			Line:   al.line,
			Kind:   kind,
			Detail: detail,
		})
	}
	sort.Slice(a.findings, func(i, j int) bool {
		if a.findings[i].Line != a.findings[j].Line {
			return a.findings[i].Line < a.findings[j].Line
		}
		return a.findings[i].Kind < a.findings[j].Kind
	})
	return a.findings
}

// timerGuardUnwrap removes parentheses and trivial pointer dereferences so an
// initializer like (*t) or (t) resolves to the underlying expression.
func timerGuardUnwrap(expr ast.Expr) ast.Expr {
	for {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.StarExpr:
			expr = e.X
		case *ast.UnaryExpr:
			if e.Op == token.AND {
				expr = e.X
			} else {
				return expr
			}
		default:
			return expr
		}
	}
}
