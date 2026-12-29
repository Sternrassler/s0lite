package integration

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

type exportCheckImporter struct {
	stdlib types.Importer
	pkgs   map[string]*types.Package
}

func (c *exportCheckImporter) Import(path string) (*types.Package, error) {
	if p, ok := c.pkgs[path]; ok {
		return p, nil
	}
	p, err := c.stdlib.Import(path)
	if err == nil {
		c.pkgs[path] = p
	}
	return p, err
}

// TestArchitectureInternalExportSurface erzwingt Information Hiding unter internal/:
// Exportierte Top-Level-Funktionen und -Typen müssen entweder direkt von außerhalb
// ihres Pakets (Produktions- oder Testcode) referenziert werden oder transitiv Teil
// der genutzten öffentlichen API-Oberfläche (Parameter, Rückgabewerte, exportierte
// Methoden oder exportierte Struct-Felder) eines extern genutzten Symbols sein.
func TestArchitectureInternalExportSurface(t *testing.T) {
	t.Parallel()

	root := findRepoRoot(t)
	violations, err := findUnusedInternalExports(root)
	if err != nil {
		t.Fatalf("analyze internal export surface: %v", err)
	}
	if len(violations) > 0 {
		t.Fatalf("unused exported top-level symbols under internal/ (%d found; de-export pure package-internal symbols):\n%s",
			len(violations), strings.Join(violations, "\n"))
	}
}

func findUnusedInternalExports(root string) ([]string, error) {
	type pkgFiles struct {
		importPath string
		dir        string
		prodFiles  []string
		testFiles  []string
		xtestFiles []string
		otherFiles []string
	}

	pkgsByPath := make(map[string]*pkgFiles)
	bctx := build.Default
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() {
			return nil
		}
		name := d.Name()
		if path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" || name == "node_modules") {
			return filepath.SkipDir
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		var goNames []string
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") {
				goNames = append(goNames, e.Name())
			}
		}
		if len(goNames) == 0 {
			return nil
		}
		relDir, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		relDir = filepath.ToSlash(relDir)
		impPath := modulePrefix
		if relDir != "." {
			impPath = modulePrefix + "/" + relDir
		}
		pf := &pkgFiles{importPath: impPath, dir: path}
		for _, fName := range goNames {
			ok, err := bctx.MatchFile(path, fName)
			if err != nil {
				return err
			}
			if !ok {
				pf.otherFiles = append(pf.otherFiles, fName)
				continue
			}
			if strings.HasSuffix(fName, "_test.go") {
				fsetTmp := token.NewFileSet()
				af, err := parser.ParseFile(fsetTmp, filepath.Join(path, fName), nil, parser.PackageClauseOnly)
				if err != nil {
					return err
				}
				if strings.HasSuffix(af.Name.Name, "_test") {
					pf.xtestFiles = append(pf.xtestFiles, fName)
				} else {
					pf.testFiles = append(pf.testFiles, fName)
				}
			} else {
				pf.prodFiles = append(pf.prodFiles, fName)
			}
		}
		pkgsByPath[impPath] = pf
		return nil
	})
	if err != nil {
		return nil, err
	}

	fset := token.NewFileSet()
	imp := &exportCheckImporter{
		stdlib: importer.ForCompiler(fset, runtime.Compiler, nil),
		pkgs:   make(map[string]*types.Package),
	}

	type parsedPkg struct {
		pf         *pkgFiles
		prodASTs   []*ast.File
		testASTs   []*ast.File
		xtestASTs  []*ast.File
		otherASTs  []*ast.File
		fileByAST  map[*ast.File]string
		prodTypes  *types.Package
		prodInfo   *types.Info
		fullInfo   *types.Info
		xtestInfo  *types.Info
		otherInfos []*types.Info
	}

	parsed := make(map[string]*parsedPkg, len(pkgsByPath))
	for impPath, pf := range pkgsByPath {
		pp := &parsedPkg{pf: pf, fileByAST: make(map[*ast.File]string)}
		parseList := func(names []string) ([]*ast.File, error) {
			out := make([]*ast.File, 0, len(names))
			for _, n := range names {
				full := filepath.Join(pf.dir, n)
				af, err := parser.ParseFile(fset, full, nil, 0)
				if err != nil {
					return nil, fmt.Errorf("parse %s: %w", full, err)
				}
				pp.fileByAST[af] = full
				out = append(out, af)
			}
			return out, nil
		}
		if pp.prodASTs, err = parseList(pf.prodFiles); err != nil {
			return nil, err
		}
		if pp.testASTs, err = parseList(pf.testFiles); err != nil {
			return nil, err
		}
		if pp.xtestASTs, err = parseList(pf.xtestFiles); err != nil {
			return nil, err
		}
		if pp.otherASTs, err = parseList(pf.otherFiles); err != nil {
			return nil, err
		}
		parsed[impPath] = pp
	}

	allPaths := make([]string, 0, len(parsed))
	for p := range parsed {
		allPaths = append(allPaths, p)
	}
	slices.Sort(allPaths)

	checkedProd := make(map[string]bool, len(allPaths))
	var checkProd func(impPath string) error
	checkProd = func(impPath string) error {
		if checkedProd[impPath] {
			return nil
		}
		pp, ok := parsed[impPath]
		if !ok || len(pp.prodASTs) == 0 {
			checkedProd[impPath] = true
			return nil
		}
		checkedProd[impPath] = true
		for _, af := range pp.prodASTs {
			for _, im := range af.Imports {
				dep := strings.Trim(im.Path.Value, `"`)
				if strings.HasPrefix(dep, modulePrefix+"/") {
					if err := checkProd(dep); err != nil {
						return err
					}
				}
			}
		}
		info := &types.Info{
			Defs: make(map[*ast.Ident]types.Object),
			Uses: make(map[*ast.Ident]types.Object),
		}
		conf := types.Config{Importer: imp}
		tpkg, err := conf.Check(impPath, fset, pp.prodASTs, info)
		if err != nil {
			return fmt.Errorf("typecheck %s: %w", impPath, err)
		}
		pp.prodTypes = tpkg
		pp.prodInfo = info
		imp.pkgs[impPath] = tpkg
		return nil
	}
	for _, p := range allPaths {
		if err := checkProd(p); err != nil {
			return nil, err
		}
	}

	otherGOOS := "darwin"
	if runtime.GOOS == "darwin" {
		otherGOOS = "linux"
	}
	altCtx := build.Default
	altCtx.GOOS = otherGOOS
	altCtx.GOARCH = "arm64"
	altImp := &exportCheckImporter{
		stdlib: importer.ForCompiler(fset, runtime.Compiler, nil),
		pkgs:   make(map[string]*types.Package, len(imp.pkgs)),
	}
	maps.Copy(altImp.pkgs, imp.pkgs)

	for _, impPath := range allPaths {
		pp := parsed[impPath]
		if len(pp.testASTs) > 0 {
			allInPkg := append(slices.Clone(pp.prodASTs), pp.testASTs...)
			info := &types.Info{
				Defs: make(map[*ast.Ident]types.Object),
				Uses: make(map[*ast.Ident]types.Object),
			}
			conf := types.Config{Importer: imp}
			if _, err := conf.Check(impPath, fset, allInPkg, info); err != nil {
				return nil, fmt.Errorf("typecheck tests %s: %w", impPath, err)
			}
			pp.fullInfo = info
		} else {
			pp.fullInfo = pp.prodInfo
		}

		if len(pp.xtestASTs) > 0 {
			info := &types.Info{
				Defs: make(map[*ast.Ident]types.Object),
				Uses: make(map[*ast.Ident]types.Object),
			}
			conf := types.Config{Importer: imp}
			if _, err := conf.Check(impPath+"_test", fset, pp.xtestASTs, info); err != nil {
				return nil, fmt.Errorf("typecheck xtests %s: %w", impPath, err)
			}
			pp.xtestInfo = info
		}

		if len(pp.pf.otherFiles) > 0 {
			entries, _ := os.ReadDir(pp.pf.dir)
			var altFiles []*ast.File
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
					continue
				}
				if ok, _ := altCtx.MatchFile(pp.pf.dir, e.Name()); !ok {
					continue
				}
				full := filepath.Join(pp.pf.dir, e.Name())
				for af, p := range pp.fileByAST {
					if p == full && !strings.HasSuffix(af.Name.Name, "_test") {
						altFiles = append(altFiles, af)
						break
					}
				}
			}
			if len(altFiles) > 0 {
				info := &types.Info{
					Defs: make(map[*ast.Ident]types.Object),
					Uses: make(map[*ast.Ident]types.Object),
				}
				conf := types.Config{
					Importer: altImp,
					Error:    func(error) {},
				}
				_, _ = conf.Check(impPath, fset, altFiles, info)
				pp.otherInfos = append(pp.otherInfos, info)
			}
		}
	}

	type symKey struct {
		pkg  string
		name string
	}
	reachable := make(map[symKey]bool)
	var queue []symKey
	mark := func(pkgPath, name string) {
		if !strings.HasPrefix(pkgPath, modulePrefix+"/internal/") {
			return
		}
		r, _ := utf8.DecodeRuneInString(name)
		if !unicode.IsUpper(r) {
			return
		}
		k := symKey{pkg: pkgPath, name: name}
		if !reachable[k] {
			reachable[k] = true
			queue = append(queue, k)
		}
	}

	scanUses := func(callerPkg string, info *types.Info) {
		if info == nil {
			return
		}
		for _, obj := range info.Uses {
			if obj == nil || obj.Pkg() == nil {
				continue
			}
			targetPkg := obj.Pkg().Path()
			if targetPkg == callerPkg {
				continue
			}
			if pp, ok := parsed[targetPkg]; ok && pp.prodTypes != nil {
				if pp.prodTypes.Scope().Lookup(obj.Name()) != nil {
					mark(targetPkg, obj.Name())
				}
			}
		}
	}

	for _, impPath := range allPaths {
		pp := parsed[impPath]
		scanUses(impPath, pp.fullInfo)
		scanUses(impPath+"_test", pp.xtestInfo)
		for _, oinfo := range pp.otherInfos {
			scanUses(impPath, oinfo)
		}
	}

	visitedTypes := make(map[types.Type]bool)
	var walkType func(homePkg string, t types.Type)
	walkType = func(homePkg string, t types.Type) {
		if t == nil || visitedTypes[t] {
			return
		}
		visitedTypes[t] = true
		switch tt := t.(type) {
		case *types.Pointer:
			walkType(homePkg, tt.Elem())
		case *types.Slice:
			walkType(homePkg, tt.Elem())
		case *types.Array:
			walkType(homePkg, tt.Elem())
		case *types.Chan:
			walkType(homePkg, tt.Elem())
		case *types.Map:
			walkType(homePkg, tt.Key())
			walkType(homePkg, tt.Elem())
		case *types.Tuple:
			for v := range tt.Variables() {
				walkType(homePkg, v.Type())
			}
		case *types.Signature:
			if tp := tt.TypeParams(); tp != nil {
				for tparam := range tp.TypeParams() {
					walkType(homePkg, tparam.Constraint())
				}
			}
			walkType(homePkg, tt.Params())
			walkType(homePkg, tt.Results())
		case *types.Struct:
			for f := range tt.Fields() {
				if f.Exported() {
					walkType(homePkg, f.Type())
				}
			}
		case *types.Interface:
			for m := range tt.Methods() {
				if m.Exported() {
					walkType(homePkg, m.Type())
				}
			}
		case *types.Alias:
			if obj := tt.Obj(); obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == homePkg {
				mark(homePkg, obj.Name())
			}
			if ta := tt.TypeArgs(); ta != nil {
				for t := range ta.Types() {
					walkType(homePkg, t)
				}
			}
			walkType(homePkg, types.Unalias(tt))
		case *types.Named:
			if obj := tt.Obj(); obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == homePkg {
				mark(homePkg, obj.Name())
			}
			if ta := tt.TypeArgs(); ta != nil {
				for t := range ta.Types() {
					walkType(homePkg, t)
				}
			}
		}
	}

	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		pp := parsed[curr.pkg]
		if pp == nil || pp.prodTypes == nil {
			continue
		}
		obj := pp.prodTypes.Scope().Lookup(curr.name)
		if obj == nil {
			continue
		}
		walkType(curr.pkg, obj.Type())
		if tn, ok := obj.(*types.TypeName); ok {
			t := tn.Type()
			walkType(curr.pkg, t.Underlying())
			mset := types.NewMethodSet(types.NewPointer(t))
			for sel := range mset.Methods() {
				if sel.Obj().Exported() {
					walkType(curr.pkg, sel.Obj().Type())
				}
			}
		}
	}

	var violations []string
	for _, impPath := range allPaths {
		if !strings.HasPrefix(impPath, modulePrefix+"/internal/") {
			continue
		}
		pp := parsed[impPath]
		seen := make(map[string]string)
		scanASTs := func(asts []*ast.File) {
			for _, af := range asts {
				if strings.HasSuffix(pp.fileByAST[af], "_test.go") {
					continue
				}
				for _, decl := range af.Decls {
					switch d := decl.(type) {
					case *ast.FuncDecl:
						if d.Recv == nil && ast.IsExported(d.Name.Name) {
							seen[d.Name.Name] = "func"
						}
					case *ast.GenDecl:
						if d.Tok != token.TYPE {
							continue
						}
						for _, spec := range d.Specs {
							if ts, ok := spec.(*ast.TypeSpec); ok && ast.IsExported(ts.Name.Name) {
								seen[ts.Name.Name] = "type"
							}
						}
					}
				}
			}
		}
		scanASTs(pp.prodASTs)
		scanASTs(pp.otherASTs)

		var names []string
		for n := range seen {
			names = append(names, n)
		}
		slices.Sort(names)
		relPkg := strings.TrimPrefix(impPath, modulePrefix+"/")
		for _, n := range names {
			if !reachable[symKey{pkg: impPath, name: n}] {
				violations = append(violations, fmt.Sprintf("%s: %s %s", relPkg, seen[n], n))
			}
		}
	}
	return violations, nil
}
