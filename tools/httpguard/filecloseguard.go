// filecloseguard.go enforces that file handles returned by os.Open,
// os.OpenFile and os.Create are closed (directly or through a deferred
// closure) or ownership is transferred (returned, stored in a host slot or
// global, or handed to a function that takes ownership) across top-level
// extensions/ using Go's AST parser and a shrink-only baseline ratchet.
//
// It is independent of rescloseguard.go (http.Response bodies), tempguard.go
// (CreateTemp) and every other guard in this package. Every package-level
// symbol introduced here carries the fileCloseGuard / FileCloseGuard prefix so
// it cannot collide with sibling guards.
//
// The analyzer is deliberately syntactic and flow-sensitive within a function:
// it keeps a lexical scope chain, tracks each open allocation by its producer
// call position, snapshots all RHS values (including host slots) before
// updating LHS, and joins mutually exclusive branches conservatively. Direct
// close/escape flags are combined with AND across branch exits so a close on
// one branch cannot bleach a leak on another.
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

// FileCloseGuardKindUnclosedFile is the finding kind for an os file handle that
// is not closed and whose ownership does not leave the analyzed function.
const FileCloseGuardKindUnclosedFile FindingKind = "unclosed_file_handle"

// FileCloseGuardBaselineFilename is the shrink-only baseline for unclosed
// file handles.
const FileCloseGuardBaselineFilename = "unclosed_file_baseline.json"

// FileCloseGuardBaselinePath is the repository-relative baseline path.
const FileCloseGuardBaselinePath = "tools/httpguard/" + FileCloseGuardBaselineFilename

// FileCloseGuardBaselineDescription documents the baseline in its JSON file.
const FileCloseGuardBaselineDescription = "Shrink-only baseline of os.Open/os.OpenFile/os.Create handles that are not closed and not ownership-transferred in extensions/ non-test Go code. Counts may stay the same or decrease, never increase; files not listed allow 0. Close every handle with defer f.Close() after checking the open error, or transfer ownership to a function that closes it. CreateTemp is intentionally excluded because tempguard owns it."

// FileCloseGuardFinding describes one unclosed os file handle.
type FileCloseGuardFinding struct {
	File   string
	Line   int
	Kind   FindingKind
	Detail string

	allocID token.Pos // producer call position; used for internal dedup
}

// String renders the finding in the same form as the other guards.
func (f FileCloseGuardFinding) String() string {
	return fmt.Sprintf("%s:%d: %s (%s)", f.File, f.Line, f.Kind, f.Detail)
}

// FileCloseGuardBaseline is the on-disk shrink-only baseline JSON format.
type FileCloseGuardBaseline struct {
	Description string         `json:"description"`
	Files       map[string]int `json:"files"`
}

// fileCloseGuardAlloc is one producer allocation, keyed by the producer call
// position (call.Pos()).
type fileCloseGuardAlloc struct {
	id          token.Pos
	line        int
	producer    string
	external    bool // owned by a caller (parameter/result); never reported here
	closed      bool // direct/deferred close observed on every joined path
	transferred bool // returned or passed to an ownership-taking function
	escaped     bool // currently held in a host slot/global on the current path
	reported    bool
}

// fileCloseGuardScope maps a local name to the allocation ids it may currently
// bind. A name can bind several ids after a branch join (possible aliases).
type fileCloseGuardScope map[string][]token.Pos

// fileCloseGuardFlow is the per-function source-order analyzer.
type fileCloseGuardFlow struct {
	fset       *token.FileSet
	relPath    string
	idx        *fileCloseGuardIndex
	importPath string

	osAliases     map[string]bool
	dotOS         bool
	ioAliases     map[string]bool
	importAliases map[string]string // alias (or ".") -> import path

	findings     []FileCloseGuardFinding
	reported     map[token.Pos]bool
	namedResults map[string]bool
	scopes       []fileCloseGuardScope
	slots        map[string][]token.Pos
	allocs       map[token.Pos]*fileCloseGuardAlloc
	// fileErr maps a producer allocation to the name of its paired error
	// result (for example "err" in f, err := os.Open(...)).
	fileErr map[token.Pos]string
	// suppressed is branch-local: an allocation whose open error is known
	// non-nil on this path is nil there and must not be reported.
	suppressed map[token.Pos]bool
	// outerIDs are allocations owned by an enclosing function flow when this
	// flow analyzes a function literal; the child never reports them itself.
	outerIDs  map[token.Pos]bool
	types     map[string]string // local name -> declared/base type name
	nextSynth int
}

// fileCloseGuardIndex is the package-wide ownership index built from every
// non-test Go file under extensions/. It lets a call to a same-package or
// imported function that takes and closes an *os.File count as ownership
// transfer. It is intentionally conservative: only functions that visibly
// close a file-like parameter are registered.
type fileCloseGuardIndex struct {
	// owners keyed by import path, then function name.
	owners map[string]map[string]bool
	// methods keyed by import path, receiver type name, method name.
	methods map[string]map[string]map[string]bool
	// globals keyed by import path, then package-level variable name.
	globals map[string]map[string]bool
}

// fileCloseGuardSource is one parsed extension file retained for the index
// pass.
type fileCloseGuardSource struct {
	relPath    string
	dirRel     string
	importPath string
	fset       *token.FileSet
	file       *ast.File
}

// ---- public entry points ----------------------------------------------------

// FileCloseGuardScanFile parses a single Go source buffer and returns every
// unclosed os file handle finding. The ownership index is built from the file
// itself so focused unit tests with local owner helpers work standalone.
func FileCloseGuardScanFile(relPath string, src []byte) ([]FileCloseGuardFinding, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, relPath, src, 0)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", relPath, err)
	}
	aliases, dotOS := fileCloseGuardImportAliases(file, "os")
	ioAliases := fileCloseGuardImportAliasesSet(file, "io")
	importAliases := fileCloseGuardImportPaths(file)
	idx := fileCloseGuardBuildIndexFromFiles([]*ast.File{file})
	fl := fileCloseGuardNewFlow(fset, relPath, idx, aliases, dotOS, ioAliases, importAliases)
	fl.scanFile(file)
	return fl.findings, nil
}

// FileCloseGuardScanExtensionsDir walks extensionsDir under repoRoot and
// returns findings for all non-test Go files outside testdata/.
func FileCloseGuardScanExtensionsDir(repoRoot string) ([]FileCloseGuardFinding, int, error) {
	extRoot := filepath.Join(repoRoot, "extensions")
	sources, err := fileCloseGuardCollectSources(repoRoot, extRoot)
	if err != nil {
		return nil, 0, err
	}
	idx := fileCloseGuardBuildIndex(sources, repoRoot)

	var findings []FileCloseGuardFinding
	checked := 0
	for _, src := range sources {
		aliases, dotOS := fileCloseGuardImportAliases(src.file, "os")
		ioAliases := fileCloseGuardImportAliasesSet(src.file, "io")
		importAliases := fileCloseGuardImportPaths(src.file)
		fl := fileCloseGuardNewFlow(src.fset, src.relPath, idx, aliases, dotOS, ioAliases, importAliases)
		fl.importPath = src.importPath
		fl.scanFile(src.file)
		findings = append(findings, fl.findings...)
		checked++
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

// FileCloseGuardCountByFile aggregates findings per repository-relative path.
func FileCloseGuardCountByFile(findings []FileCloseGuardFinding) map[string]int {
	counts := make(map[string]int)
	for _, f := range findings {
		counts[f.File]++
	}
	return counts
}

// FileCloseGuardEvaluateBaseline checks scanned findings against baseline
// counts. Files above their limit are problems; files below are notices.
func FileCloseGuardEvaluateBaseline(findings []FileCloseGuardFinding, baseline map[string]int) (problems []string, notices []string) {
	actual := FileCloseGuardCountByFile(findings)
	byFile := make(map[string][]FileCloseGuardFinding)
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
	sort.Strings(files)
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
				"%s: found %d unclosed os file handle(s), baseline allows %d (%s); close with defer f.Close() after the error check or transfer ownership",
				file, got, limit, strings.Join(details, "; "),
			))
		case got < limit:
			notices = append(notices, fmt.Sprintf(
				"%s: improved below baseline (%d -> %d); tighten %s with UPDATE_FILECLOSEGUARD_BASELINE=1 go -C tools test ./httpguard",
				file, limit, got, FileCloseGuardBaselineFilename,
			))
		}
	}
	return problems, notices
}

// FileCloseGuardRepoRoot walks up from the test working directory until it
// finds the repository root (a directory containing extensions/ and
// tools/httpguard). It works under -trimpath because os.Getwd is unaffected by
// trimmed source paths.
func FileCloseGuardRepoRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		return filepath.Join("..", "..")
	}
	for {
		if fileCloseGuardIsRepoRoot(dir) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	// go test normally runs with cwd tools/httpguard; the relative fallback
	// keeps older checkouts working too.
	return filepath.Join("..", "..")
}

func fileCloseGuardIsRepoRoot(dir string) bool {
	if info, err := os.Stat(filepath.Join(dir, "extensions")); err != nil || !info.IsDir() {
		return false
	}
	if info, err := os.Stat(filepath.Join(dir, "tools", "httpguard")); err != nil || !info.IsDir() {
		return false
	}
	return true
}

// ---- imports ---------------------------------------------------------------

// fileCloseGuardImportAliases returns the set of names bound to package path
// (e.g. "os") plus whether it is dot-imported.
func fileCloseGuardImportAliases(file *ast.File, path string) (map[string]bool, bool) {
	aliases := map[string]bool{}
	dot := false
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil || importPath != path {
			continue
		}
		if spec.Name == nil {
			aliases[path] = true
			continue
		}
		switch spec.Name.Name {
		case "_":
			// Blank import binds no usable name.
		case ".":
			dot = true
		default:
			aliases[spec.Name.Name] = true
		}
	}
	return aliases, dot
}

func fileCloseGuardImportAliasesSet(file *ast.File, path string) map[string]bool {
	aliases, _ := fileCloseGuardImportAliases(file, path)
	return aliases
}

// fileCloseGuardImportPaths maps every imported package alias (or ".") to its
// import path for owner-function resolution.
func fileCloseGuardImportPaths(file *ast.File) map[string]string {
	out := map[string]string{}
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		if spec.Name != nil {
			switch spec.Name.Name {
			case "_":
				continue
			case ".":
				out["."] = path
				continue
			default:
				out[spec.Name.Name] = path
				continue
			}
		}
		out[filepath.Base(path)] = path
	}
	return out
}

// ---- index building --------------------------------------------------------

func fileCloseGuardNewIndex() *fileCloseGuardIndex {
	return &fileCloseGuardIndex{
		owners:  map[string]map[string]bool{},
		methods: map[string]map[string]map[string]bool{},
		globals: map[string]map[string]bool{},
	}
}

// fileCloseGuardCollectSources parses every non-test Go file under extRoot,
// excluding testdata and the shared skip directories.
func fileCloseGuardCollectSources(repoRoot, extRoot string) ([]fileCloseGuardSource, error) {
	var out []fileCloseGuardSource
	err := filepath.WalkDir(extRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if fileCloseGuardSkipDirs[d.Name()] {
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
		file, perr := parser.ParseFile(fset, rel, src, 0)
		if perr != nil {
			return perr
		}
		dirRel := filepath.ToSlash(filepath.Dir(rel))
		out = append(out, fileCloseGuardSource{
			relPath: rel, dirRel: dirRel, fset: fset, file: file,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

var fileCloseGuardSkipDirs = map[string]bool{
	".git": true, ".venv": true, "build": true, "dist": true,
	"node_modules": true, "testdata": true, "vendor": true, "venv": true,
}

// fileCloseGuardBuildIndex builds the ownership/global index from collected
// sources. It resolves each package's import path from the nearest go.mod.
func fileCloseGuardBuildIndex(sources []fileCloseGuardSource, repoRoot string) *fileCloseGuardIndex {
	idx := fileCloseGuardNewIndex()
	moduleRoots := fileCloseGuardFindModuleRoots(sources, repoRoot)
	for i := range sources {
		s := &sources[i]
		s.importPath = fileCloseGuardImportPathFor(s.dirRel, moduleRoots)
		fileCloseGuardIndexFile(idx, s.file, s.importPath)
	}
	return idx
}

// fileCloseGuardBuildIndexFromFiles builds an index for standalone ScanFile
// use. Each file is treated as belonging to the same package ("").
func fileCloseGuardBuildIndexFromFiles(files []*ast.File) *fileCloseGuardIndex {
	idx := fileCloseGuardNewIndex()
	for _, f := range files {
		fileCloseGuardIndexFile(idx, f, "")
	}
	return idx
}

type fileCloseGuardModuleRoot struct {
	dir    string // slash path relative to repo root, e.g. extensions/steam
	module string
}

func fileCloseGuardFindModuleRoots(sources []fileCloseGuardSource, repoRoot string) []fileCloseGuardModuleRoot {
	seen := map[string]bool{}
	var roots []fileCloseGuardModuleRoot
	for _, s := range sources {
		dir := s.dirRel
		for {
			if seen[dir] {
				break
			}
			seen[dir] = true
			goMod := filepath.Join(repoRoot, filepath.FromSlash(dir), "go.mod")
			if module, ok := fileCloseGuardReadModule(goMod); ok {
				roots = append(roots, fileCloseGuardModuleRoot{dir: dir, module: module})
				break
			}
			parent := filepath.Dir(dir)
			if parent == "." || parent == dir {
				break
			}
			dir = parent
		}
	}
	sort.Slice(roots, func(i, j int) bool { return len(roots[i].dir) > len(roots[j].dir) })
	return roots
}

// fileCloseGuardReadModule parses the `module <path>` line of a go.mod file.
func fileCloseGuardReadModule(absPath string) (string, bool) {
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "module ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "module ")), true
		}
	}
	return "", false
}

// fileCloseGuardImportPathFor returns the import path of a package directory.
func fileCloseGuardImportPathFor(dirRel string, roots []fileCloseGuardModuleRoot) string {
	for _, r := range roots {
		if dirRel == r.dir || strings.HasPrefix(dirRel, r.dir+"/") {
			rest := strings.TrimPrefix(dirRel, r.dir)
			return strings.TrimSuffix(r.module+rest, "/")
		}
	}
	return dirRel
}

// fileCloseGuardIndexFile records owner functions/methods and globals in one
// file.
func fileCloseGuardIndexFile(idx *fileCloseGuardIndex, file *ast.File, importPath string) {
	osAliases, _ := fileCloseGuardImportAliases(file, "os")
	ioAliases := fileCloseGuardImportAliasesSet(file, "io")

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			fileCloseGuardIndexFunc(idx, d, importPath, osAliases, ioAliases)
		case *ast.GenDecl:
			if d.Tok != token.VAR {
				continue
			}
			for _, spec := range d.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, name := range vs.Names {
					if name.Name == "_" {
						continue
					}
					if idx.globals[importPath] == nil {
						idx.globals[importPath] = map[string]bool{}
					}
					idx.globals[importPath][name.Name] = true
				}
			}
		}
	}
}

func fileCloseGuardIndexFunc(idx *fileCloseGuardIndex, fn *ast.FuncDecl, importPath string, osAliases, ioAliases map[string]bool) {
	if fn.Body == nil || fn.Type == nil || fn.Type.Params == nil {
		return
	}
	fileParams := map[string]bool{}
	for _, field := range fn.Type.Params.List {
		fileLike := fileCloseGuardIsFileType(field.Type, osAliases, ioAliases)
		if !fileLike {
			continue
		}
		for _, name := range field.Names {
			if name.Name != "_" && name.Name != "" {
				fileParams[name.Name] = true
			}
		}
	}
	if len(fileParams) == 0 || !fileCloseGuardBodyClosesParams(fn.Body, fileParams) {
		return
	}
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		recvType := fileCloseGuardTypeName(fn.Recv.List[0].Type)
		if recvType != "" {
			if idx.methods[importPath] == nil {
				idx.methods[importPath] = map[string]map[string]bool{}
			}
			if idx.methods[importPath][recvType] == nil {
				idx.methods[importPath][recvType] = map[string]bool{}
			}
			idx.methods[importPath][recvType][fn.Name.Name] = true
		}
	}
	if idx.owners[importPath] == nil {
		idx.owners[importPath] = map[string]bool{}
	}
	idx.owners[importPath][fn.Name.Name] = true
}

// fileCloseGuardBodyClosesParams reports whether the body calls Close on any
// of the named file parameters (directly or inside a closure).
func fileCloseGuardBodyClosesParams(body *ast.BlockStmt, params map[string]bool) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Close" {
			if ident, ok := sel.X.(*ast.Ident); ok && params[ident.Name] {
				found = true
			}
		}
		return true
	})
	return found
}

// fileCloseGuardIsFileType reports whether a parameter/result type is a
// tracked file or closer type.
func fileCloseGuardIsFileType(expr ast.Expr, osAliases, ioAliases map[string]bool) bool {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return fileCloseGuardIsFileType(t.X, osAliases, ioAliases)
	case *ast.SelectorExpr:
		if x, ok := t.X.(*ast.Ident); ok {
			if x.Name != "" && osAliases[x.Name] && t.Sel.Name == "File" {
				return true
			}
			if x.Name != "" && ioAliases[x.Name] && t.Sel.Name == "Closer" {
				return true
			}
		}
	case *ast.Ident:
		if t.Name == "File" {
			return true
		}
		if t.Name == "Closer" && len(ioAliases) > 0 {
			return true
		}
	}
	return false
}

// fileCloseGuardTypeName returns the base type name of a receiver expression
// (stripping pointer and generics).
func fileCloseGuardTypeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return fileCloseGuardTypeName(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return fileCloseGuardTypeName(t.X)
	case *ast.IndexListExpr:
		return fileCloseGuardTypeName(t.X)
	case *ast.CompositeLit:
		return fileCloseGuardTypeName(t.Type)
	}
	return ""
}

// ---- flow construction -----------------------------------------------------

func fileCloseGuardNewFlow(fset *token.FileSet, relPath string, idx *fileCloseGuardIndex, osAliases map[string]bool, dotOS bool, ioAliases map[string]bool, importAliases map[string]string) *fileCloseGuardFlow {
	return &fileCloseGuardFlow{
		fset:          fset,
		relPath:       relPath,
		idx:           idx,
		osAliases:     osAliases,
		dotOS:         dotOS,
		ioAliases:     ioAliases,
		importAliases: importAliases,
		scopes:        []fileCloseGuardScope{fileCloseGuardScope{}},
		slots:         map[string][]token.Pos{},
		allocs:        map[token.Pos]*fileCloseGuardAlloc{},
		types:         map[string]string{},
		namedResults:  map[string]bool{},
		reported:      map[token.Pos]bool{},
		fileErr:       map[token.Pos]string{},
		suppressed:    map[token.Pos]bool{},
	}
}

// fileCloseGuardFunctionFlow returns a fresh per-function flow that shares the
// file-level imports and index.
func (fl *fileCloseGuardFlow) fileCloseGuardFunctionFlow() *fileCloseGuardFlow {
	nf := fileCloseGuardNewFlow(fl.fset, fl.relPath, fl.idx, fl.osAliases, fl.dotOS, fl.ioAliases, fl.importAliases)
	nf.importPath = fl.importPath
	return nf
}

func (fl *fileCloseGuardFlow) pushScope() {
	fl.scopes = append(fl.scopes, fileCloseGuardScope{})
}

func (fl *fileCloseGuardFlow) popScope() {
	if len(fl.scopes) > 1 {
		fl.scopes = fl.scopes[:len(fl.scopes)-1]
	}
}

// resolve returns the ids bound to name and the scope depth that owns it.
func (fl *fileCloseGuardFlow) resolve(name string) ([]token.Pos, int, bool) {
	for i := len(fl.scopes) - 1; i >= 0; i-- {
		if ids, ok := fl.scopes[i][name]; ok {
			return append([]token.Pos(nil), ids...), i, true
		}
	}
	return nil, -1, false
}

func (fl *fileCloseGuardFlow) define(name string, ids []token.Pos) {
	if name == "_" || name == "" {
		return
	}
	fl.scopes[len(fl.scopes)-1][name] = append([]token.Pos(nil), ids...)
}

// assign replaces an existing binding. It reports false when the name is not
// declared anywhere (a package global or unresolved identifier).
func (fl *fileCloseGuardFlow) assign(name string, ids []token.Pos) bool {
	for i := len(fl.scopes) - 1; i >= 0; i-- {
		if _, ok := fl.scopes[i][name]; ok {
			fl.scopes[i][name] = append([]token.Pos(nil), ids...)
			return true
		}
	}
	return false
}

func (fl *fileCloseGuardFlow) registerFileParam(name string, typ ast.Expr, namedResult bool) {
	if name == "_" || name == "" {
		return
	}
	if namedResult {
		fl.namedResults[name] = true
	}
	if !fileCloseGuardIsFileType(typ, fl.osAliases, fl.ioAliases) {
		fl.types[name] = fileCloseGuardTypeName(typ)
		return
	}
	id := token.Pos(-fl.nextSynth - 1)
	fl.nextSynth++
	fl.allocs[id] = &fileCloseGuardAlloc{id: id, external: true, producer: "parameter"}
	fl.define(name, []token.Pos{id})
	fl.types[name] = fileCloseGuardTypeName(typ)
}

// ---- cloning and branch merging -------------------------------------------

func (fl *fileCloseGuardFlow) cloneScopes() []fileCloseGuardScope {
	return fileCloseGuardCloneScopesIn(fl.scopes)
}

func (fl *fileCloseGuardFlow) cloneSlots() map[string][]token.Pos {
	return fileCloseGuardCloneSlotsMap(fl.slots)
}

func (fl *fileCloseGuardFlow) cloneAllocs() map[token.Pos]*fileCloseGuardAlloc {
	return fl.cloneAllocsOf(fl.allocs)
}

func fileCloseGuardCloneScopesIn(in []fileCloseGuardScope) []fileCloseGuardScope {
	out := make([]fileCloseGuardScope, len(in))
	for i, s := range in {
		cp := make(fileCloseGuardScope, len(s))
		for name, ids := range s {
			cp[name] = append([]token.Pos(nil), ids...)
		}
		out[i] = cp
	}
	return out
}

func fileCloseGuardCloneSlotsMap(in map[string][]token.Pos) map[string][]token.Pos {
	out := make(map[string][]token.Pos, len(in))
	for k, ids := range in {
		out[k] = append([]token.Pos(nil), ids...)
	}
	return out
}

func (fl *fileCloseGuardFlow) cloneAllocsOf(in map[token.Pos]*fileCloseGuardAlloc) map[token.Pos]*fileCloseGuardAlloc {
	out := make(map[token.Pos]*fileCloseGuardAlloc, len(in))
	for id, a := range in {
		cp := *a
		out[id] = &cp
	}
	return out
}

func fileCloseGuardUnionIDs(a, b []token.Pos) []token.Pos {
	seen := map[token.Pos]bool{}
	var out []token.Pos
	for _, id := range append(append([]token.Pos(nil), a...), b...) {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// fileCloseGuardBranchState captures one mutually exclusive branch exit.
type fileCloseGuardBranchState struct {
	scopes     []fileCloseGuardScope
	allocs     map[token.Pos]*fileCloseGuardAlloc
	slots      map[string][]token.Pos
	suppressed map[token.Pos]bool
}

func (fl *fileCloseGuardFlow) branchState() fileCloseGuardBranchState {
	return fileCloseGuardBranchState{
		scopes:     fl.cloneScopes(),
		allocs:     fl.cloneAllocs(),
		slots:      fl.cloneSlots(),
		suppressed: fl.cloneSuppressed(),
	}
}

func (fl *fileCloseGuardFlow) cloneSuppressed() map[token.Pos]bool {
	out := make(map[token.Pos]bool, len(fl.suppressed))
	for id := range fl.suppressed {
		out[id] = true
	}
	return out
}

// mergeBranch combines mutually exclusive branch exits. Pre-existing
// allocations keep their pre-state as the uncovered (implicit) path and each
// boolean flag is AND-joined across exits. Allocations created inside a branch
// are unioned in. Outer scope bindings are unioned as possible aliases;
// branch-local declarations are dropped by restoring the pre scope chain.
// Findings are emitted live while walking each branch and deduplicated by
// allocation id through fl.reported.
func (fl *fileCloseGuardFlow) mergeBranch(preScopes []fileCloseGuardScope, preAllocs map[token.Pos]*fileCloseGuardAlloc, preSlots map[string][]token.Pos, baseSuppressed map[token.Pos]bool, exits ...fileCloseGuardBranchState) {
	// Collect every allocation seen in the pre-state or any branch exit.
	idSet := map[token.Pos]bool{}
	for id := range preAllocs {
		idSet[id] = true
	}
	for _, ex := range exits {
		for id := range ex.allocs {
			idSet[id] = true
		}
	}
	for id := range idSet {
		base, inPre := preAllocs[id]
		var merged fileCloseGuardAlloc
		if inPre {
			merged = *base
		} else {
			for _, ex := range exits {
				if a, ok := ex.allocs[id]; ok {
					merged = *a
					break
				}
			}
		}
		closed, transferred, escaped := true, true, true
		foundExit := false
		for _, ex := range exits {
			a, ok := ex.allocs[id]
			if !ok {
				continue
			}
			foundExit = true
			// On a path where the open error is non-nil the handle is nil;
			// treat that path as closed for the worst-path join. An outer
			// suppression applies to every path through this conditional.
			closed = closed && (a.closed || ex.suppressed[id] || baseSuppressed[id])
			transferred = transferred && a.transferred
			escaped = escaped && a.escaped
		}
		if !foundExit && inPre {
			closed = base.closed || baseSuppressed[id]
			transferred = base.transferred
			escaped = base.escaped
		}
		merged.closed = closed
		merged.transferred = transferred
		merged.escaped = escaped
		fl.allocs[id] = &merged
	}

	mergedSlots := fileCloseGuardCloneSlotsMap(preSlots)
	for _, ex := range exits {
		for k, ids := range ex.slots {
			mergedSlots[k] = fileCloseGuardUnionIDs(mergedSlots[k], ids)
		}
	}
	fl.slots = mergedSlots

	mergedScopes := fileCloseGuardCloneScopesIn(preScopes)
	for _, ex := range exits {
		for depth := 0; depth < len(preScopes) && depth < len(ex.scopes); depth++ {
			for name, ids := range ex.scopes[depth] {
				if _, ok := preScopes[depth][name]; !ok {
					continue
				}
				mergedScopes[depth][name] = fileCloseGuardUnionIDs(mergedScopes[depth][name], ids)
			}
		}
	}
	fl.scopes = mergedScopes
	// Error-guard suppression is branch-local; restore the set active before
	// this conditional so an outer guard's suppression survives nested ones.
	fl.suppressed = fileCloseGuardCloneBoolMap(baseSuppressed)
}

func fileCloseGuardCloneBoolMap(in map[token.Pos]bool) map[token.Pos]bool {
	out := make(map[token.Pos]bool, len(in))
	for id, v := range in {
		out[id] = v
	}
	return out
}

// ---- file / function entry ------------------------------------------------

func (fl *fileCloseGuardFlow) scanFile(file *ast.File) {
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			if d.Tok != token.VAR {
				continue
			}
			// Package-level var initializers that open files store them in
			// globals; record the sink without treating them as function-local
			// leaks.
			for _, spec := range d.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, value := range vs.Values {
					ids := fl.evalExpr(value)
					for _, id := range ids {
						if a := fl.allocs[id]; a != nil {
							a.escaped = true
						}
						for _, name := range vs.Names {
							fl.slots[name.Name] = fileCloseGuardUnionIDs(fl.slots[name.Name], []token.Pos{id})
						}
					}
				}
			}
		case *ast.FuncDecl:
			if d.Body == nil {
				continue
			}
			fn := fl.fileCloseGuardFunctionFlow()
			fn.analyzeFunc(d.Type, d.Body, d.Recv)
			fl.findings = append(fl.findings, fn.findings...)
		}
	}
}

func (fl *fileCloseGuardFlow) analyzeFunc(typ *ast.FuncType, body *ast.BlockStmt, recv *ast.FieldList) {
	fl.pushScope()
	if recv != nil {
		for _, field := range recv.List {
			for _, name := range field.Names {
				fl.registerFileParam(name.Name, field.Type, false)
			}
		}
	}
	if typ != nil && typ.Params != nil {
		for _, field := range typ.Params.List {
			for _, name := range field.Names {
				fl.registerFileParam(name.Name, field.Type, false)
			}
		}
	}
	if typ != nil && typ.Results != nil {
		for _, field := range typ.Results.List {
			for _, name := range field.Names {
				fl.registerFileParam(name.Name, field.Type, true)
			}
		}
	}
	fl.walkBlock(body)
	fl.popScope()
	fl.finalizeRoot()
}

// ---- statement walker ------------------------------------------------------

func (fl *fileCloseGuardFlow) walkStmt(stmt ast.Stmt) {
	if stmt == nil {
		return
	}
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		fl.walkBlock(s)
	case *ast.IfStmt:
		fl.walkIf(s)
	case *ast.ForStmt:
		fl.walkFor(s)
	case *ast.RangeStmt:
		fl.walkRange(s)
	case *ast.SwitchStmt:
		fl.walkSwitch(s)
	case *ast.TypeSwitchStmt:
		fl.walkTypeSwitch(s)
	case *ast.SelectStmt:
		fl.walkSelect(s)
	case *ast.AssignStmt:
		fl.handleAssign(s)
	case *ast.DeclStmt:
		fl.handleDecl(s.Decl)
	case *ast.IncDecStmt:
		fl.evalExpr(s.X)
	case *ast.ReturnStmt:
		fl.handleReturn(s)
	case *ast.DeferStmt:
		fl.handleDefer(s)
	case *ast.GoStmt:
		fl.handleGo(s)
	case *ast.ExprStmt:
		fl.evalExpr(s.X)
	case *ast.LabeledStmt:
		fl.walkStmt(s.Stmt)
	case *ast.BranchStmt:
		// break/continue/fallthrough do not change allocation state.
	case *ast.SendStmt:
		fl.evalExpr(s.Chan)
		fl.evalExpr(s.Value)
	case *ast.EmptyStmt:
	default:
		// Catch nested calls inside statements not modeled explicitly.
		ast.Inspect(stmt, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				fl.evalCall(call)
			}
			return true
		})
	}
}

func (fl *fileCloseGuardFlow) walkBlock(block *ast.BlockStmt) {
	if block == nil {
		return
	}
	fl.pushScope()
	for _, stmt := range block.List {
		fl.walkStmt(stmt)
	}
	fl.popScope()
}

// ---- branches --------------------------------------------------------------

func (fl *fileCloseGuardFlow) walkIf(stmt *ast.IfStmt) {
	preScopes := fl.cloneScopes()
	preAllocs := fl.cloneAllocs()
	preSlots := fl.cloneSlots()
	preSuppressed := fl.cloneSuppressed()

	fl.pushScope()
	if stmt.Init != nil {
		fl.walkStmt(stmt.Init)
	}
	if stmt.Cond != nil {
		fl.evalExpr(stmt.Cond)
	}
	initScopes := fl.cloneScopes()
	initAllocs := fl.cloneAllocs()
	initSlots := fl.cloneSlots()
	initSuppressed := fl.cloneSuppressed()
	thenErr, elseErr := fileCloseGuardErrorGuardNames(stmt.Cond)
	// An errors.Is(err, target) call (including under !) is only true when err
	// is non-nil; apply it on the then branch unless the condition also admits
	// the err == nil success path through an OR.
	if !fileCloseGuardHasNilEquality(stmt.Cond, token.EQL) {
		for name := range fileCloseGuardErrorsIsNames(stmt.Cond) {
			thenErr[name] = true
		}
	}

	fl.scopes = fileCloseGuardCloneScopesIn(initScopes)
	fl.allocs = fl.cloneAllocsOf(initAllocs)
	fl.slots = fileCloseGuardCloneSlotsMap(initSlots)
	fl.suppressed = fileCloseGuardCloneBoolMap(initSuppressed)
	fl.suppressErrorHandles(thenErr)
	fl.walkBlock(stmt.Body)
	thenState := fl.branchState()

	fl.scopes = fileCloseGuardCloneScopesIn(initScopes)
	fl.allocs = fl.cloneAllocsOf(initAllocs)
	fl.slots = fileCloseGuardCloneSlotsMap(initSlots)
	fl.suppressed = fileCloseGuardCloneBoolMap(initSuppressed)
	if stmt.Else != nil {
		fl.suppressErrorHandles(elseErr)
		fl.walkStmt(stmt.Else)
	}
	elseState := fl.branchState()

	fl.popScope()

	exits := []fileCloseGuardBranchState{thenState}
	if stmt.Else != nil {
		exits = append(exits, elseState)
	} else {
		// Implicit fallthrough path. For `err == nil` with no else, the
		// uncovered path is the error path and is suppressed; otherwise it is
		// the success path carrying the init state.
		implicitSuppressed := fileCloseGuardCloneBoolMap(initSuppressed)
		for name := range elseErr {
			for id, errName := range fl.fileErr {
				if errName == name {
					implicitSuppressed[id] = true
				}
			}
		}
		exits = append(exits, fileCloseGuardBranchState{
			scopes: initScopes, allocs: initAllocs, slots: initSlots, suppressed: implicitSuppressed,
		})
	}
	fl.mergeBranch(preScopes, preAllocs, preSlots, preSuppressed, exits...)
}

// fileCloseGuardErrorGuardNames classifies an if condition into error names
// that are non-nil on the then branch (err != nil / bare err) or on the else
// branch (err == nil). When err != nil, the paired file handle is nil.
func fileCloseGuardErrorGuardNames(cond ast.Expr) (thenErr, elseErr map[string]bool) {
	thenErr = map[string]bool{}
	elseErr = map[string]bool{}
	switch c := fileCloseGuardUnparen(cond).(type) {
	case *ast.Ident:
		if c.Name != "" && c.Name != "nil" {
			thenErr[c.Name] = true
		}
	case *ast.BinaryExpr:
		if c.Op != token.NEQ && c.Op != token.EQL {
			return
		}
		left, leftOK := c.X.(*ast.Ident)
		right, rightOK := c.Y.(*ast.Ident)
		if !leftOK || !rightOK {
			return
		}
		var errName, nilSide string
		switch {
		case right.Name == "nil":
			errName = left.Name
		case left.Name == "nil":
			errName = right.Name
		default:
			return
		}
		if errName == "" || errName == nilSide {
			return
		}
		if c.Op == token.NEQ {
			thenErr[errName] = true
		} else {
			elseErr[errName] = true
		}
	}
	return thenErr, elseErr
}

// fileCloseGuardHasNilEquality reports whether cond compares an identifier
// with nil using op (typically ==). Used to avoid treating an OR-ed success
// condition as an error-only branch.
func fileCloseGuardHasNilEquality(cond ast.Expr, op token.Token) bool {
	found := false
	ast.Inspect(cond, func(n ast.Node) bool {
		bin, ok := n.(*ast.BinaryExpr)
		if !ok || bin.Op != op {
			return true
		}
		if fileCloseGuardIsNilIdent(bin.X) || fileCloseGuardIsNilIdent(bin.Y) {
			found = true
		}
		return true
	})
	return found
}

func fileCloseGuardIsNilIdent(e ast.Expr) bool {
	ident, ok := e.(*ast.Ident)
	return ok && ident.Name == "nil"
}

// fileCloseGuardErrorsIsNames returns the first-argument identifiers of
// errors.Is-style calls in cond (for example errors.Is(err, target)).
func fileCloseGuardErrorsIsNames(cond ast.Expr) map[string]bool {
	names := map[string]bool{}
	ast.Inspect(cond, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		sel, ok := fileCloseGuardUnparen(call.Fun).(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Is" {
			return true
		}
		if ident, ok := call.Args[0].(*ast.Ident); ok && ident.Name != "" {
			names[ident.Name] = true
		}
		return true
	})
	return names
}

func (fl *fileCloseGuardFlow) suppressErrorHandles(names map[string]bool) {
	for id, errName := range fl.fileErr {
		if names[errName] {
			fl.suppressed[id] = true
		}
	}
}

func (fl *fileCloseGuardFlow) walkFor(stmt *ast.ForStmt) {
	preScopes := fl.cloneScopes()
	preAllocs := fl.cloneAllocs()
	preSlots := fl.cloneSlots()
	preSuppressed := fl.cloneSuppressed()

	fl.pushScope()
	if stmt.Init != nil {
		fl.walkStmt(stmt.Init)
	}
	if stmt.Cond != nil {
		fl.evalExpr(stmt.Cond)
	}
	initScopes := fl.cloneScopes()
	initAllocs := fl.cloneAllocs()
	initSlots := fl.cloneSlots()

	fl.scopes = fileCloseGuardCloneScopesIn(initScopes)
	fl.allocs = fl.cloneAllocsOf(initAllocs)
	fl.slots = fileCloseGuardCloneSlotsMap(initSlots)
	if stmt.Body != nil {
		fl.walkBlock(stmt.Body)
	}
	if stmt.Post != nil {
		fl.walkStmt(stmt.Post)
	}
	bodyState := fl.branchState()

	fl.popScope()
	// The loop may execute zero times, so the init state is also an exit path.
	implicit := fileCloseGuardBranchState{scopes: initScopes, allocs: initAllocs, slots: initSlots}
	fl.mergeBranch(preScopes, preAllocs, preSlots, preSuppressed, implicit, bodyState)
}

func (fl *fileCloseGuardFlow) walkRange(stmt *ast.RangeStmt) {
	preScopes := fl.cloneScopes()
	preAllocs := fl.cloneAllocs()
	preSlots := fl.cloneSlots()
	preSuppressed := fl.cloneSuppressed()

	fl.pushScope()
	// The range expression is evaluated before Key/Value are declared.
	if stmt.X != nil {
		fl.evalExpr(stmt.X)
	}
	fl.rangeVar(stmt.Key, stmt.Tok)
	fl.rangeVar(stmt.Value, stmt.Tok)
	if stmt.Body != nil {
		fl.walkBlock(stmt.Body)
	}
	bodyState := fl.branchState()
	fl.popScope()
	implicit := fileCloseGuardBranchState{scopes: preScopes, allocs: preAllocs, slots: preSlots}
	fl.mergeBranch(preScopes, preAllocs, preSlots, preSuppressed, implicit, bodyState)
}

func (fl *fileCloseGuardFlow) rangeVar(expr ast.Expr, tok token.Token) {
	ident, ok := expr.(*ast.Ident)
	if !ok || ident.Name == "_" {
		return
	}
	if tok == token.ASSIGN {
		// Assignment to an existing variable clears its derived binding; old
		// allocation records remain tracked independently.
		fl.assign(ident.Name, nil)
		return
	}
	fl.define(ident.Name, nil)
}

func (fl *fileCloseGuardFlow) walkSwitch(stmt *ast.SwitchStmt) {
	preScopes := fl.cloneScopes()
	preAllocs := fl.cloneAllocs()
	preSlots := fl.cloneSlots()
	preSuppressed := fl.cloneSuppressed()

	fl.pushScope()
	if stmt.Init != nil {
		fl.walkStmt(stmt.Init)
	}
	if stmt.Tag != nil {
		fl.evalExpr(stmt.Tag)
	}
	common := fl.branchState()
	clauses := fileCloseGuardCaseClauses(stmt.Body)

	var exits []fileCloseGuardBranchState
	for _, clause := range clauses {
		fl.scopes = fileCloseGuardCloneScopesIn(common.scopes)
		fl.allocs = fl.cloneAllocsOf(common.allocs)
		fl.slots = fileCloseGuardCloneSlotsMap(common.slots)
		fl.suppressed = fileCloseGuardCloneBoolMap(common.suppressed)
		for _, expr := range clause.List {
			fl.evalExpr(expr)
		}
		fl.pushScope()
		for _, body := range clause.Body {
			fl.walkStmt(body)
		}
		fl.popScope()
		exits = append(exits, fl.branchState())
	}
	if !fileCloseGuardHasDefault(clauses) {
		exits = append(exits, common)
	}
	fl.popScope()
	fl.mergeBranch(preScopes, preAllocs, preSlots, preSuppressed, exits...)
}

func (fl *fileCloseGuardFlow) walkTypeSwitch(stmt *ast.TypeSwitchStmt) {
	preScopes := fl.cloneScopes()
	preAllocs := fl.cloneAllocs()
	preSlots := fl.cloneSlots()
	preSuppressed := fl.cloneSuppressed()

	fl.pushScope()
	if stmt.Init != nil {
		fl.walkStmt(stmt.Init)
	}
	if stmt.Assign != nil {
		switch assign := stmt.Assign.(type) {
		case *ast.AssignStmt:
			for _, rhs := range assign.Rhs {
				fl.evalExpr(rhs)
			}
		case *ast.ExprStmt:
			fl.evalExpr(assign.X)
		}
	}
	common := fl.branchState()
	clauses := fileCloseGuardCaseClauses(stmt.Body)

	var exits []fileCloseGuardBranchState
	for _, clause := range clauses {
		fl.scopes = fileCloseGuardCloneScopesIn(common.scopes)
		fl.allocs = fl.cloneAllocsOf(common.allocs)
		fl.slots = fileCloseGuardCloneSlotsMap(common.slots)
		fl.suppressed = fileCloseGuardCloneBoolMap(common.suppressed)
		for _, expr := range clause.List {
			fl.evalExpr(expr)
		}
		fl.pushScope()
		for _, body := range clause.Body {
			fl.walkStmt(body)
		}
		fl.popScope()
		exits = append(exits, fl.branchState())
	}
	if !fileCloseGuardHasDefault(clauses) {
		exits = append(exits, common)
	}
	fl.popScope()
	fl.mergeBranch(preScopes, preAllocs, preSlots, preSuppressed, exits...)
}

func (fl *fileCloseGuardFlow) walkSelect(stmt *ast.SelectStmt) {
	preScopes := fl.cloneScopes()
	preAllocs := fl.cloneAllocs()
	preSlots := fl.cloneSlots()
	preSuppressed := fl.cloneSuppressed()

	common := fl.branchState()
	var exits []fileCloseGuardBranchState
	for _, comm := range stmt.Body.List {
		clause, ok := comm.(*ast.CommClause)
		if !ok {
			continue
		}
		fl.scopes = fileCloseGuardCloneScopesIn(common.scopes)
		fl.allocs = fl.cloneAllocsOf(common.allocs)
		fl.slots = fileCloseGuardCloneSlotsMap(common.slots)
		fl.suppressed = fileCloseGuardCloneBoolMap(common.suppressed)
		fl.pushScope()
		if clause.Comm != nil {
			fl.walkStmt(clause.Comm)
		}
		for _, body := range clause.Body {
			fl.walkStmt(body)
		}
		fl.popScope()
		exits = append(exits, fl.branchState())
	}
	fl.mergeBranch(preScopes, preAllocs, preSlots, preSuppressed, exits...)
}

func fileCloseGuardCaseClauses(body *ast.BlockStmt) []*ast.CaseClause {
	if body == nil {
		return nil
	}
	var out []*ast.CaseClause
	for _, stmt := range body.List {
		if clause, ok := stmt.(*ast.CaseClause); ok {
			out = append(out, clause)
		}
	}
	return out
}

func fileCloseGuardHasDefault(clauses []*ast.CaseClause) bool {
	for _, clause := range clauses {
		if clause.List == nil {
			return true
		}
	}
	return false
}

// ---- assignments ------------------------------------------------------------

func (fl *fileCloseGuardFlow) handleAssign(stmt *ast.AssignStmt) {
	// Snapshot every RHS value against pre-assignment state, including host
	// slot reads, before mutating any LHS. This makes f, g = g, f swap correctly.
	rhsIDs := make([][]token.Pos, len(stmt.Rhs))
	for i, rhs := range stmt.Rhs {
		rhsIDs[i] = fl.evalExpr(rhs)
	}
	// Pair a producer allocation with its error result (always LHS index 1).
	if len(stmt.Rhs) == 1 {
		if call, ok := fileCloseGuardUnparen(stmt.Rhs[0]).(*ast.CallExpr); ok {
			if _, isProducer := fl.fileProducer(call); isProducer && len(stmt.Lhs) >= 2 && len(rhsIDs[0]) > 0 {
				if errIdent, ok := stmt.Lhs[1].(*ast.Ident); ok && errIdent.Name != "_" {
					fl.fileErr[rhsIDs[0][0]] = errIdent.Name
				}
			}
		}
	}
	// Index/selector expressions on LHS may contain nested producer calls;
	// evaluate them before applying updates.
	for _, lhs := range stmt.Lhs {
		switch l := lhs.(type) {
		case *ast.IndexExpr:
			fl.evalExpr(l.Index)
		case *ast.SelectorExpr:
			fl.evalExpr(l.X)
		}
	}

	for i, lhs := range stmt.Lhs {
		var ids []token.Pos
		switch {
		case len(stmt.Rhs) == len(stmt.Lhs) && i < len(rhsIDs):
			ids = rhsIDs[i]
		case len(stmt.Rhs) == 1 && i == 0:
			// Single multi-return call; result index 0 is the file handle for
			// os.Open/OpenFile/Create.
			ids = rhsIDs[0]
		default:
			ids = nil
		}
		freshProducer := false
		if rhsExpr := fileCloseGuardRHSAt(stmt.Rhs, i); rhsExpr != nil {
			if call, ok := fileCloseGuardUnparen(rhsExpr).(*ast.CallExpr); ok {
				if _, isProd := fl.fileProducer(call); isProd {
					freshProducer = true
				}
			}
		}
		fl.bindLHS(lhs, ids, stmt.Tok, freshProducer)
		if left, ok := lhs.(*ast.Ident); ok && stmt.Tok == token.DEFINE {
			if rhsExpr := fileCloseGuardRHSAt(stmt.Rhs, i); rhsExpr != nil {
				if t := fl.inferExprType(rhsExpr); t != "" {
					fl.types[left.Name] = t
				}
			}
		}
	}
}

// fileCloseGuardRHSAt returns the RHS expression corresponding to LHS index i.
func fileCloseGuardRHSAt(rhs []ast.Expr, i int) ast.Expr {
	if i < len(rhs) {
		return rhs[i]
	}
	if len(rhs) == 1 {
		return rhs[0]
	}
	return nil
}

// inferExprType best-effort infers a named value type from composite literals
// and address-of expressions, used to resolve method owner calls.
func (fl *fileCloseGuardFlow) inferExprType(expr ast.Expr) string {
	switch e := fileCloseGuardUnparen(expr).(type) {
	case *ast.CompositeLit:
		if t := fileCloseGuardTypeName(e.Type); t != "" {
			return t
		}
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			return fileCloseGuardTypeName(e.X)
		}
	case *ast.CallExpr:
		// Constructors such as NewCleaner() are not resolvable without types;
		// leave unknown.
	}
	return ""
}

func (fl *fileCloseGuardFlow) bindLHS(lhs ast.Expr, ids []token.Pos, tok token.Token, freshProducer bool) {
	switch left := lhs.(type) {
	case *ast.Ident:
		if left.Name == "_" {
			// A freshly produced handle discarded at its result position can
			// never be closed. A bare `_ = existingHandle` is just a read.
			if freshProducer {
				for _, id := range ids {
					fl.markDiscarded(id)
				}
			}
			return
		}
		if tok == token.DEFINE {
			fl.define(left.Name, ids)
		} else if !fl.assign(left.Name, ids) {
			// Unresolved bare name is a package global (or an outer symbol not
			// modeled); storing there transfers ownership.
			fl.storeGlobal(left.Name, ids)
		}
	case *ast.SelectorExpr, *ast.IndexExpr, *ast.StarExpr:
		fl.storeSlot(left, ids)
	default:
		// Unsupported LHS; nested calls were evaluated above.
	}
}

func (fl *fileCloseGuardFlow) storeGlobal(name string, ids []token.Pos) {
	fl.storeSlot(&ast.Ident{Name: name}, ids)
}

// storeSlot writes ids into a host slot and invalidates the previous contents
// of that slot and any descendant slots, preserving sibling slots.
func (fl *fileCloseGuardFlow) storeSlot(expr ast.Expr, ids []token.Pos) {
	key := fileCloseGuardSlotKey(expr)
	if key == "" {
		return
	}
	fl.invalidateSlot(key)
	if len(ids) > 0 {
		fl.slots[key] = fileCloseGuardUnionIDs(fl.slots[key], ids)
	}
	for _, id := range ids {
		fl.setSlotEscape(id)
	}
}

// invalidateSlot removes old contents of key and its descendant slots. The old
// allocation records are retained so an orphaned handle can still be reported.
func (fl *fileCloseGuardFlow) invalidateSlot(key string) {
	for oldKey, oldIDs := range fl.slots {
		if oldKey != key && !strings.HasPrefix(oldKey, key+".") && !strings.HasPrefix(oldKey, key+"[") {
			continue
		}
		delete(fl.slots, oldKey)
		for _, id := range oldIDs {
			fl.refreshSlotEscape(id)
		}
	}
}

func (fl *fileCloseGuardFlow) setSlotEscape(id token.Pos) {
	if a := fl.allocs[id]; a != nil {
		a.escaped = true
	}
}

func (fl *fileCloseGuardFlow) refreshSlotEscape(id token.Pos) {
	a := fl.allocs[id]
	if a == nil || a.transferred {
		return
	}
	for _, ids := range fl.slots {
		for _, other := range ids {
			if other == id {
				a.escaped = true
				return
			}
		}
	}
	a.escaped = false
}

// fileCloseGuardSlotKey renders a host-slot expression as a canonical path.
func fileCloseGuardSlotKey(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		base := fileCloseGuardSlotKey(e.X)
		if base == "" {
			return ""
		}
		return base + "." + e.Sel.Name
	case *ast.IndexExpr:
		base := fileCloseGuardSlotKey(e.X)
		if base == "" {
			return ""
		}
		return base + "[" + fileCloseGuardExprKey(e.Index) + "]"
	case *ast.StarExpr:
		return "*" + fileCloseGuardSlotKey(e.X)
	case *ast.ParenExpr:
		return fileCloseGuardSlotKey(e.X)
	default:
		return ""
	}
}

func fileCloseGuardExprKey(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.BasicLit:
		return e.Value
	case *ast.Ident:
		return e.Name
	case *ast.ParenExpr:
		return fileCloseGuardExprKey(e.X)
	default:
		return fmt.Sprintf("%p", expr)
	}
}

func (fl *fileCloseGuardFlow) handleDecl(decl ast.Decl) {
	gen, ok := decl.(*ast.GenDecl)
	if !ok || gen.Tok != token.VAR {
		return
	}
	for _, spec := range gen.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		rhsIDs := make([][]token.Pos, len(vs.Values))
		for i, value := range vs.Values {
			rhsIDs[i] = fl.evalExpr(value)
		}
		if len(vs.Values) == 1 && len(vs.Names) >= 2 {
			if call, ok := fileCloseGuardUnparen(vs.Values[0]).(*ast.CallExpr); ok {
				if _, isProducer := fl.fileProducer(call); isProducer && len(rhsIDs[0]) > 0 {
					if errName := vs.Names[1].Name; errName != "_" {
						fl.fileErr[rhsIDs[0][0]] = errName
					}
				}
			}
		}
		for i, name := range vs.Names {
			var ids []token.Pos
			switch {
			case len(vs.Values) == len(vs.Names) && i < len(rhsIDs):
				ids = rhsIDs[i]
			case len(vs.Values) == 1 && i == 0:
				ids = rhsIDs[0]
			}
			// Register every declared name (even without an initializer) so
			// later `f, err = os.Open(...)` assignments resolve locally instead
			// of being mistaken for a global store.
			fl.define(name.Name, ids)
			if vs.Type != nil {
				fl.types[name.Name] = fileCloseGuardTypeName(vs.Type)
			} else if i < len(vs.Values) {
				if t := fl.inferExprType(vs.Values[i]); t != "" {
					fl.types[name.Name] = t
				}
			}
		}
	}
}

// ---- returns / defer / go --------------------------------------------------

func (fl *fileCloseGuardFlow) handleReturn(stmt *ast.ReturnStmt) {
	if len(stmt.Results) == 0 {
		// Bare return: named result variables carry any file handle.
		for name := range fl.namedResults {
			if ids, _, ok := fl.resolve(name); ok {
				for _, id := range ids {
					fl.markTransferred(id)
				}
			}
		}
	}
	for _, result := range stmt.Results {
		if lit, ok := fileCloseGuardUnparen(result).(*ast.FuncLit); ok {
			// A returned closure owns every outer handle it captures.
			fl.scanFuncLit(lit, false, true, nil)
			continue
		}
		ids := fl.evalExpr(result)
		for _, id := range ids {
			fl.markTransferred(id)
		}
	}
	fl.reportOpen("is not closed on this return path")
}

func (fl *fileCloseGuardFlow) handleDefer(stmt *ast.DeferStmt) {
	if stmt.Call == nil {
		return
	}
	if lit, ok := fileCloseGuardUnparen(stmt.Call.Fun).(*ast.FuncLit); ok {
		for _, arg := range stmt.Call.Args {
			fl.evalExpr(arg)
		}
		// The deferred literal runs when the enclosing function returns, so
		// its captured Close is a real close of the outer handle.
		fl.scanFuncLit(lit, true, false, stmt.Call.Args)
		return
	}
	// defer f.Close() / defer closeFile(f): process like a normal call so both
	// direct Close and owner transfers are recognized.
	fl.evalCall(stmt.Call)
}

func (fl *fileCloseGuardFlow) handleGo(stmt *ast.GoStmt) {
	if lit, ok := fileCloseGuardUnparen(stmt.Call.Fun).(*ast.FuncLit); ok {
		for _, arg := range stmt.Call.Args {
			fl.evalExpr(arg)
		}
		// A goroutine is not guaranteed to close the handle before the
		// enclosing function returns, so do not propagate its close to the
		// outer allocation. The literal is still analyzed for its own leaks.
		fl.scanFuncLit(lit, false, false, stmt.Call.Args)
		return
	}
	fl.evalCall(stmt.Call)
}

// ---- expressions and calls -------------------------------------------------

// evalExpr returns the primary file allocation ids represented by expr. It
// also registers producer allocations and applies close/ownership effects.
func (fl *fileCloseGuardFlow) evalExpr(expr ast.Expr) []token.Pos {
	if expr == nil {
		return nil
	}
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return fl.evalExpr(e.X)
	case *ast.Ident:
		ids, _, _ := fl.resolve(e.Name)
		return ids
	case *ast.SelectorExpr:
		fl.evalExpr(e.X)
		key := fileCloseGuardSlotKey(e)
		if key != "" {
			return append([]token.Pos(nil), fl.slots[key]...)
		}
		return nil
	case *ast.IndexExpr:
		fl.evalExpr(e.X)
		fl.evalExpr(e.Index)
		key := fileCloseGuardSlotKey(e)
		if key != "" {
			return append([]token.Pos(nil), fl.slots[key]...)
		}
		return nil
	case *ast.StarExpr:
		fl.evalExpr(e.X)
		key := fileCloseGuardSlotKey(e)
		if key != "" {
			return append([]token.Pos(nil), fl.slots[key]...)
		}
		return nil
	case *ast.CallExpr:
		return fl.evalCall(e)
	case *ast.CompositeLit:
		for _, elt := range e.Elts {
			switch v := elt.(type) {
			case *ast.KeyValueExpr:
				// Keys may contain nested producer calls; scan them.
				fl.evalExpr(v.Key)
				ids := fl.evalExpr(v.Value)
				fl.markStored(ids)
			default:
				ids := fl.evalExpr(elt)
				fl.markStored(ids)
			}
		}
		return nil
	case *ast.KeyValueExpr:
		fl.evalExpr(e.Key)
		return fl.evalExpr(e.Value)
	case *ast.FuncLit:
		// A literal merely reached as a value is not known to execute; do not
		// let its body close an outer handle. It does not escape on its own
		// unless a return statement marks it.
		fl.scanFuncLit(e, false, false, nil)
		return nil
	case *ast.UnaryExpr:
		return fl.evalExpr(e.X)
	case *ast.BinaryExpr:
		fl.evalExpr(e.X)
		fl.evalExpr(e.Y)
		return nil
	case *ast.TypeAssertExpr:
		fl.evalExpr(e.X)
		return nil
	case *ast.ArrayType, *ast.MapType, *ast.ChanType, *ast.StructType, *ast.InterfaceType, *ast.FuncType:
		return nil
	default:
		// Fall back to walking children so nested producer calls are seen.
		var ids []token.Pos
		ast.Inspect(e, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				ids = append(ids, fl.evalCall(call)...)
			}
			return true
		})
		return ids
	}
}

func (fl *fileCloseGuardFlow) markStored(ids []token.Pos) {
	for _, id := range ids {
		fl.setSlotEscape(id)
	}
}

// evalCall evaluates a call, returning the primary file ids (for a producer).
func (fl *fileCloseGuardFlow) evalCall(call *ast.CallExpr) []token.Pos {
	if call == nil {
		return nil
	}
	// Immediately invoked function literal: the body runs now, so its close
	// effect on a captured outer handle is valid.
	if lit, ok := fileCloseGuardUnparen(call.Fun).(*ast.FuncLit); ok {
		fl.scanFuncLit(lit, true, false, call.Args)
		return nil
	}
	// Producer: os.Open / os.OpenFile / os.Create (and dot-imported names).
	if producer, ok := fl.fileProducer(call); ok {
		id := call.Pos()
		if _, exists := fl.allocs[id]; !exists {
			fl.allocs[id] = &fileCloseGuardAlloc{
				id: id, line: fl.fset.Position(id).Line, producer: producer,
			}
		}
		return []token.Pos{id}
	}

	// Direct method close: f.Close(), including wrapper.Close() that owns the
	// file held in one of the receiver's slots.
	if sel, ok := fileCloseGuardUnparen(call.Fun).(*ast.SelectorExpr); ok && sel.Sel.Name == "Close" {
		ids := fl.closeReceiverIDs(sel.X)
		for _, id := range ids {
			if a := fl.allocs[id]; a != nil {
				a.closed = true
			}
		}
		for _, arg := range call.Args {
			fl.evalExpr(arg)
		}
		return nil
	}

	// Ownership-taking function?
	if fl.isOwnerCall(call) {
		for _, arg := range call.Args {
			for _, id := range fl.evalExpr(arg) {
				if a := fl.allocs[id]; a != nil {
					a.transferred = true
				}
			}
		}
		return nil
	}

	// Any other call (io.ReadAll, bufio.NewScanner, fmt.Fprint*, ...) does not
	// take ownership: evaluate arguments so nested producers are registered
	// but do not mark them escaped.
	fl.evalExpr(call.Fun)
	for _, arg := range call.Args {
		fl.evalExpr(arg)
	}
	return nil
}

// closeReceiverIDs returns the file ids reachable from a Close receiver: the
// receiver binding itself plus every file stored under a slot rooted at it
// (for example store.Close() closing store.f).
func (fl *fileCloseGuardFlow) closeReceiverIDs(expr ast.Expr) []token.Pos {
	ids := fl.evalExpr(expr)
	base := fileCloseGuardSlotKey(expr)
	if base != "" {
		for key, slotIDs := range fl.slots {
			if key == base || strings.HasPrefix(key, base+".") || strings.HasPrefix(key, base+"[") {
				ids = fileCloseGuardUnionIDs(ids, slotIDs)
			}
		}
	}
	return ids
}

// fileProducer identifies os.Open/OpenFile/Create with the file's os import
// aliases (default, custom alias or dot import), respecting local shadowing.
func (fl *fileCloseGuardFlow) fileProducer(call *ast.CallExpr) (string, bool) {
	switch fun := call.Fun.(type) {
	case *ast.SelectorExpr:
		ident, ok := fun.X.(*ast.Ident)
		if !ok || !fl.osAliases[ident.Name] {
			return "", false
		}
		if _, _, shadowed := fl.resolve(ident.Name); shadowed {
			return "", false
		}
		switch fun.Sel.Name {
		case "Open", "OpenFile", "Create":
			return "os." + fun.Sel.Name, true
		}
	case *ast.Ident:
		if !fl.dotOS {
			return "", false
		}
		if _, _, shadowed := fl.resolve(fun.Name); shadowed {
			return "", false
		}
		switch fun.Name {
		case "Open", "OpenFile", "Create":
			return fun.Name, true
		}
	}
	return "", false
}

// fileCloseGuardNonOwningStdlib lists stdlib helpers that consume a file
// (or reader/writer) without closing it. They must never be treated as
// ownership transfer.
var fileCloseGuardNonOwningStdlib = map[string]bool{
	"io.ReadAll": true, "io.Copy": true, "io.CopyBuffer": true,
	"io.ReadFull": true, "io.WriteString": true,
	"bufio.NewScanner": true, "bufio.NewReader": true, "bufio.NewReaderSize": true,
	"bufio.NewWriter": true, "bufio.NewWriterSize": true,
	"json.NewDecoder": true, "json.NewEncoder": true,
	"xml.NewDecoder": true, "csv.NewReader": true,
	"fmt.Fprint": true, "fmt.Fprintf": true, "fmt.Fprintln": true,
	"fmt.Fscan": true, "fmt.Fscanf": true, "fmt.Fscanln": true,
	"os.Stat": true, "os.Fstat": true, "os.ReadFile": true,
}

// isOwnerCall reports whether callee is a function that takes ownership of a
// file handle. Known non-owning stdlib calls are explicitly excluded.
func (fl *fileCloseGuardFlow) isOwnerCall(call *ast.CallExpr) bool {
	fun := fileCloseGuardUnparen(call.Fun)
	switch f := fun.(type) {
	case *ast.Ident:
		// A name bound to a local variable is a function value, not an indexed
		// package/owner function.
		if _, _, local := fl.resolve(f.Name); local {
			return false
		}
		if fileCloseGuardBareNameIsNonOwning(f.Name) {
			return false
		}
		if fl.idx != nil && fl.idx.owners[fl.importPath][f.Name] {
			return true
		}
		// Dot-imported package owner.
		if fl.importAliases["."] != "" {
			if fl.idx != nil && fl.idx.owners[fl.importAliases["."]][f.Name] {
				return true
			}
		}
		return false
	case *ast.SelectorExpr:
		pkg, ok := f.X.(*ast.Ident)
		if !ok {
			return false
		}
		// Method call on a value of known type.
		if typ, known := fl.types[pkg.Name]; known && typ != "" && fl.idx != nil {
			if fl.idx.methods[fl.importPath][typ][f.Sel.Name] {
				return true
			}
			for importPath, byType := range fl.idx.methods {
				if byType[typ] != nil && byType[typ][f.Sel.Name] && fl.packageImports(importPath) {
					return true
				}
			}
		}
		importPath := fl.importPathForAlias(pkg.Name)
		if importPath == "" {
			return false
		}
		if fileCloseGuardNonOwningStdlib[importPath+"."+f.Sel.Name] {
			return false
		}
		if fl.idx != nil && fl.idx.owners[importPath][f.Sel.Name] {
			return true
		}
		return false
	}
	return false
}

func fileCloseGuardBareNameIsNonOwning(name string) bool {
	for qualified := range fileCloseGuardNonOwningStdlib {
		if strings.HasSuffix(qualified, "."+name) {
			return true
		}
	}
	return false
}

// importPathForAlias resolves a package alias used in the current file.
func (fl *fileCloseGuardFlow) importPathForAlias(alias string) string {
	if fl.importAliases == nil {
		return ""
	}
	return fl.importAliases[alias]
}

func (fl *fileCloseGuardFlow) packageImports(importPath string) bool {
	for _, path := range fl.importAliases {
		if path == importPath {
			return true
		}
	}
	return false
}

// ---- closures --------------------------------------------------------------

// scanFuncLit analyzes a function literal. When executed is true (deferred
// closure or immediately invoked), close/transfer effects on captured outer
// allocations are propagated. When escapes is true the literal itself is
// returned and owns any captured outer handles, so those handles transfer to
// the caller. A literal merely stored/passed is analyzed for its own leaks but
// cannot close an outer handle on the caller's path.
func (fl *fileCloseGuardFlow) scanFuncLit(lit *ast.FuncLit, executed, escapes bool, args []ast.Expr) {
	if lit == nil || lit.Body == nil || lit.Type == nil {
		return
	}
	parentAllocs := fl.cloneAllocs()
	closureDepth := len(fl.scopes)

	child := fileCloseGuardNewFlow(fl.fset, fl.relPath, fl.idx, fl.osAliases, fl.dotOS, fl.ioAliases, fl.importAliases)
	child.importPath = fl.importPath
	child.scopes = fl.cloneScopes()
	child.slots = fl.cloneSlots()
	child.allocs = fl.cloneAllocs()
	child.types = fileCloseGuardCloneStringMap(fl.types)
	child.nextSynth = fl.nextSynth
	child.outerIDs = make(map[token.Pos]bool, len(parentAllocs))
	for id := range parentAllocs {
		child.outerIDs[id] = true
	}
	child.pushScope()

	if lit.Type.Params != nil {
		for _, field := range lit.Type.Params.List {
			for _, name := range field.Names {
				child.registerFileParam(name.Name, field.Type, false)
			}
		}
	}
	if lit.Type.Results != nil {
		for _, field := range lit.Type.Results.List {
			for _, name := range field.Names {
				child.registerFileParam(name.Name, field.Type, true)
			}
		}
	}
	child.bindLiteralArgs(lit.Type.Params, args)
	child.walkBlock(lit.Body)
	child.popScope()
	child.finalizeClosure(parentAllocs)

	// Findings produced entirely inside the literal are always real.
	fl.findings = append(fl.findings, child.findings...)

	captured := fl.outerCapturedIDs(closureDepth)
	if escapes {
		// The returned closure owns the captured handles; ownership leaves the
		// enclosing function even if the closure body never calls Close.
		for _, id := range captured {
			if pa := fl.allocs[id]; pa != nil {
				pa.transferred = true
			}
		}
	}
	if !executed {
		return
	}
	// Propagate close/transfer effects on captured outer allocations. Only
	// ids owned at a scope depth below closureDepth are outer captures; a
	// closure-local parameter shares no id with the parent.
	for _, id := range captured {
		ca := child.allocs[id]
		pa := fl.allocs[id]
		if ca == nil || pa == nil {
			continue
		}
		if ca.closed {
			pa.closed = true
		}
		if ca.transferred {
			pa.transferred = true
		}
		if ca.escaped {
			pa.escaped = true
		}
	}
}

func (fl *fileCloseGuardFlow) outerCapturedIDs(closureDepth int) []token.Pos {
	seen := map[token.Pos]bool{}
	var ids []token.Pos
	for depth := 0; depth < closureDepth && depth < len(fl.scopes); depth++ {
		for _, bound := range fl.scopes[depth] {
			for _, id := range bound {
				if !seen[id] {
					seen[id] = true
					ids = append(ids, id)
				}
			}
		}
	}
	return ids
}

func (fl *fileCloseGuardFlow) bindLiteralArgs(params *ast.FieldList, args []ast.Expr) {
	if params == nil || len(args) == 0 {
		return
	}
	names := fileCloseGuardParamNames(params)
	for i, arg := range args {
		if i >= len(names) {
			break
		}
		ids := fl.evalExpr(arg)
		fl.assign(names[i], ids)
	}
}

func fileCloseGuardParamNames(params *ast.FieldList) []string {
	var names []string
	for _, field := range params.List {
		for _, name := range field.Names {
			names = append(names, name.Name)
		}
	}
	return names
}

func fileCloseGuardCloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// finalizeClosure reports allocations created inside the literal that remain
// open. Outer (captured) allocations are reported by the parent based on the
// propagated effect, so they are skipped here.
func (fl *fileCloseGuardFlow) finalizeClosure(parent map[token.Pos]*fileCloseGuardAlloc) {
	for id, a := range fl.allocs {
		if a.external || fl.reported[id] {
			continue
		}
		if _, outer := parent[id]; outer {
			continue
		}
		if a.closed || a.transferred || a.escaped {
			continue
		}
		a.reported = true
		fl.addFinding(a, "opened inside a function literal and not closed")
	}
}

// ---- finalize / findings ---------------------------------------------------

func (fl *fileCloseGuardFlow) markDiscarded(id token.Pos) {
	a := fl.allocs[id]
	if a == nil || a.external || a.closed || a.transferred || a.escaped {
		return
	}
	a.reported = true
	fl.addFinding(a, "result is discarded with the blank identifier and cannot be closed")
}

func (fl *fileCloseGuardFlow) markTransferred(id token.Pos) {
	if a := fl.allocs[id]; a != nil {
		a.transferred = true
	}
}

func (fl *fileCloseGuardFlow) reportOpen(reason string) {
	for id, a := range fl.allocs {
		if a.external || a.reported || fl.reported[id] || fl.suppressed[id] || fl.outerIDs[id] || a.closed || a.transferred || a.escaped {
			continue
		}
		a.reported = true
		fl.addFinding(a, reason)
	}
}

func (fl *fileCloseGuardFlow) finalizeRoot() {
	fl.reportOpen("is not closed before the function returns")
}

func (fl *fileCloseGuardFlow) addFinding(a *fileCloseGuardAlloc, reason string) {
	if fl.reported[a.id] {
		return
	}
	fl.reported[a.id] = true
	line := a.line
	if line == 0 {
		line = fl.fset.Position(a.id).Line
	}
	fl.findings = append(fl.findings, FileCloseGuardFinding{
		File:    fl.relPath,
		Line:    line,
		Kind:    FileCloseGuardKindUnclosedFile,
		Detail:  fmt.Sprintf("%s file handle (opened at line %d) %s", a.producer, line, reason),
		allocID: a.id,
	})
}

func fileCloseGuardUnparen(expr ast.Expr) ast.Expr {
	for {
		p, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = p.X
	}
}
