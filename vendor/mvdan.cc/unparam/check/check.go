// Copyright (c) 2017, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

// Package check implements the unparam linter. Note that its API is not
// stable.
package check

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
	"golang.org/x/tools/go/types/typeutil"
)

// UnusedParams returns a list of human-readable issues that point out unused
// function parameters.
func UnusedParams(tests, exported, debug bool, args ...string) ([]string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	c := &Checker{
		wd:       wd,
		tests:    tests,
		exported: exported,
	}
	if debug {
		c.debugLog = os.Stderr
	}
	return c.lines(args...)
}

// Checker finds unused parameters in a program. You probably want to use
// [UnusedParams] or [Analyzer] instead, unless you want to supply the
// packages and SSA program directly.
type Checker struct {
	pkgs []*packages.Package
	prog *ssa.Program

	wd string

	tests    bool
	exported bool
	debugLog io.Writer

	issues []Issue

	cachedDeclCounts map[string]map[string]int

	// callByPos maps from a call site position to its CallExpr.
	callByPos map[token.Pos]*ast.CallExpr

	// funcBodyByPos maps from a function position to its body. We can't map
	// to the declaration, as that could be either a FuncDecl or FuncLit.
	funcBodyByPos map[token.Pos]*ast.BlockStmt

	// signRequiredByPos is like signRequiredBy, but keyed by the position of
	// the func's name, which all variants of a package under test share.
	signRequiredByPos map[token.Pos]string

	// localCallSites is a very simple form of a callgraph, only recording
	// direct function calls within a single package.
	localCallSites map[*ssa.Function][]ssa.CallInstruction

	// These three maps record whether an entire func's signature cannot be
	// changed, or only its list of parameters or results.

	signRequiredBy    map[*ssa.Function]string
	paramsRequiredBy  map[*ssa.Function]string
	resultsRequiredBy map[*ssa.Function]string
}

var errorType = types.Universe.Lookup("error").Type()

// lines runs the checker and returns the list of readable issues.
func (c *Checker) lines(args ...string) ([]string, error) {
	cfg := &packages.Config{
		Mode:  packages.LoadSyntax,
		Tests: c.tests,
	}
	pkgs, err := packages.Load(cfg, args...)
	if err != nil {
		return nil, err
	}
	if packages.PrintErrors(pkgs) > 0 {
		return nil, fmt.Errorf("encountered errors")
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("no packages to check")
	}

	prog, _ := ssautil.Packages(pkgs, 0)
	prog.Build()
	c.Packages(pkgs)
	c.ProgramSSA(prog)
	issues, err := c.Check()
	if err != nil {
		return nil, err
	}
	lines := make([]string, 0, len(issues))
	for _, issue := range issues {
		fpos := prog.Fset.Position(issue.Pos()).String()
		fpos = strings.TrimPrefix(fpos, c.wd+string(filepath.Separator))
		lines = append(lines, fmt.Sprintf("%s: %s", fpos, issue.Message()))
	}
	// Deduplicate lines, since we may look at the same package multiple times
	// if tests are involved.
	// TODO: is there a better way to handle this?
	return slices.Compact(lines), nil
}

// Issue identifies a found unused parameter.
type Issue struct {
	pos   token.Pos
	fname string
	msg   string
}

func (i Issue) Pos() token.Pos  { return i.pos }
func (i Issue) Message() string { return i.fname + " - " + i.msg }

// Packages supplies Checker with the loaded packages.
func (c *Checker) Packages(pkgs []*packages.Package) {
	c.pkgs = pkgs
}

// ProgramSSA supplies Checker with the needed *ssa.Program.
// Do not use one from the buildssa analyzer, as it cuts a func body short
// after a call which never returns, which leads to wrong reports.
func (c *Checker) ProgramSSA(prog *ssa.Program) {
	c.prog = prog
}

// CheckExportedFuncs sets whether to inspect exported functions
func (c *Checker) CheckExportedFuncs(exported bool) {
	c.exported = exported
}

func (c *Checker) debug(format string, a ...any) {
	if c.debugLog != nil {
		fmt.Fprintf(c.debugLog, format, a...)
	}
}

// linknameDoc reports whether a doc comment contains a go:linkname directive.
func linknameDoc(doc *ast.CommentGroup) bool {
	if doc == nil {
		return false
	}
	for _, comment := range doc.List {
		if strings.HasPrefix(comment.Text, "//go:linkname ") {
			return true
		}
	}
	return false
}

// eqlConsts reports whether two constant values, possibly nil, are equal.
func eqlConsts(c1, c2 *ssa.Const) bool {
	if c1 == nil || c2 == nil {
		return c1 == c2
	}
	if !types.Identical(c1.Type(), c2.Type()) {
		return false
	}
	if c1.Value == nil || c2.Value == nil {
		return c1.Value == c2.Value
	}
	return constant.Compare(c1.Value, token.EQL, c2.Value)
}

var stdSizes = types.SizesFor("gc", "amd64")

// Check runs the unused parameter check and returns the list of found issues,
// and any error encountered.
func (c *Checker) Check() ([]Issue, error) {
	c.cachedDeclCounts = make(map[string]map[string]int)
	c.callByPos = make(map[token.Pos]*ast.CallExpr)
	c.funcBodyByPos = make(map[token.Pos]*ast.BlockStmt)
	c.signRequiredByPos = make(map[token.Pos]string)

	wantPkg := make(map[*types.Package]*packages.Package)
	genFiles := make(map[string]bool)
	forwardedCalls := make(map[token.Pos]bool) // fn(someFunc()) with multiple results
	for _, pkg := range c.pkgs {
		wantPkg[pkg.Types] = pkg
		for id, inst := range pkg.TypesInfo.Instances {
			// fn[named] or typ[named], as the constraint may have methods
			generic := pkg.TypesInfo.Uses[id].Type().(interface{ TypeParams() *types.TypeParamList })
			for i := range inst.TypeArgs.Len() {
				constraint := generic.TypeParams().At(i).Constraint()
				c.requireMethods(inst.TypeArgs.At(i), constraint.Underlying().(*types.Interface))
			}
		}
		for _, f := range pkg.Syntax {
			if ast.IsGenerated(f) {
				// Ignore line directives, as generated files may have many.
				fname := c.prog.Fset.PositionFor(f.Pos(), false).Filename
				genFiles[fname] = true
			}
			ast.Inspect(f, func(node ast.Node) bool {
				switch node := node.(type) {
				case *ast.ValueSpec:
					if len(node.Values) == 0 || node.Type == nil ||
						len(node.Names) != 1 || node.Names[0].Name != "_" {
						break
					}
					iface, ok := pkg.TypesInfo.TypeOf(node.Type).Underlying().(*types.Interface)
					if !ok {
						break
					}
					// var _ someIface = named
					valTyp := pkg.TypesInfo.Types[node.Values[0]].Type
					c.requireMethods(valTyp, iface)
				case *ast.CallExpr:
					c.callByPos[node.Lparen] = node
					if len(node.Args) == 1 {
						if _, ok := pkg.TypesInfo.TypeOf(node.Args[0]).(*types.Tuple); ok {
							forwardedCalls[node.Lparen] = true
						}
					}
				// ssa.Function.Pos returns the declaring
				// FuncLit.Type.Func or the position of the
				// FuncDecl.Name.
				case *ast.FuncDecl:
					c.funcBodyByPos[node.Name.Pos()] = node.Body
					if linknameDoc(node.Doc) {
						c.signRequiredByPos[node.Name.Pos()] = "go:linkname directive"
					}
				case *ast.FuncLit:
					c.funcBodyByPos[node.Pos()] = node.Body
				}
				return true
			})
		}
	}
	allFuncs := ssautil.AllFunctions(c.prog)

	// ssautil.AllFunctions skips methods of unexported types unless they
	// are reachable via an interface or an exported type, so we could miss
	// call sites or entire functions to check. Add all the source-level
	// funcs and methods from the loaded packages ourselves.
	// We still want ssautil.AllFunctions for the synthetic wrappers it
	// finds, such as those for promoted methods called via an interface,
	// as their bodies record call sites too.
	var addSrcFunc func(fn *ssa.Function)
	addSrcFunc = func(fn *ssa.Function) {
		allFuncs[fn] = true
		for _, anon := range fn.AnonFuncs {
			addSrcFunc(anon)
		}
	}
	for _, pkg := range c.pkgs {
		for _, def := range pkg.TypesInfo.Defs {
			if def, ok := def.(*types.Func); ok {
				if fn := c.prog.FuncValue(def); fn != nil {
					addSrcFunc(fn)
				}
			}
		}
	}

	// Find the function literals behind closure vars in the simpler scenarios.
	freeVars := capturedFuncs(allFuncs)

	c.signRequiredBy = make(map[*ssa.Function]string)
	c.paramsRequiredBy = make(map[*ssa.Function]string)
	c.resultsRequiredBy = make(map[*ssa.Function]string)
	c.localCallSites = make(map[*ssa.Function][]ssa.CallInstruction)
	for curFunc := range allFuncs {
		if strings.HasPrefix(curFunc.Synthetic, "wrapper for func") || curFunc.Origin() != nil {
			// Synthetic func wrappers and generic instances are
			// uninteresting, and can lead to false negatives.
			// Do not skip the wrappers for method expressions, as we do not
			// support the extra receiver argument in calls to them.
			continue
		}
		for _, b := range curFunc.Blocks {
			for _, instr := range b.Instrs {
				if instr, ok := instr.(ssa.CallInstruction); ok {
					if fn := findFunction(freeVars, instr.Common().Value); fn != nil {
						c.localCallSites[fn] = append(c.localCallSites[fn], instr)
						if forwardedCalls[instr.Common().Pos()] {
							// fn(someFunc()) fixes params
							c.paramsRequiredBy[fn] = "forwarded call"
						}
					}
					for _, arg := range instr.Common().Args {
						if fn := findFunction(freeVars, arg); fn != nil {
							// someFunc(fn), also via go or defer
							c.signRequiredBy[fn] = "call"
						}
					}
				}
				switch instr := instr.(type) {
				case *ssa.Phi:
					for _, val := range instr.Edges {
						if fn := findFunction(freeVars, val); fn != nil {
							// nonConstVar = fn
							c.signRequiredBy[fn] = "phi"
						}
					}
				case *ssa.Return:
					results := returnValues(instr)
					for _, val := range results {
						if fn := findFunction(freeVars, val); fn != nil {
							// return fn
							c.signRequiredBy[fn] = "result"
						}
					}
					if call := callExtract(instr, results); call != nil {
						if fn := findFunction(freeVars, call.Call.Value); fn != nil {
							// return fn()
							c.resultsRequiredBy[fn] = "return"
						}
					}
				case *ssa.Store:
					fn := findFunction(freeVars, instr.Val)
					if fn == nil || fn == freeVars[instr.Addr] {
						// a closure var whose calls we follow
						continue
					}
					as := "pointer" // *somePtr = fn
					switch instr.Addr.(type) {
					case *ssa.FieldAddr:
						// x.someField = fn
						as = "field"
					case *ssa.IndexAddr:
						// x[someIndex] = fn
						as = "element"
					case *ssa.Global:
						// someGlobal = fn
						as = "global"
					case *ssa.Alloc, *ssa.FreeVar:
						// someVar = fn
						as = "local variable"
					}
					c.signRequiredBy[fn] = as
				case *ssa.MapUpdate:
					if fn := findFunction(freeVars, instr.Value); fn != nil {
						// someMap[someKey] = fn
						c.signRequiredBy[fn] = "map value"
					}
				case *ssa.Send:
					if fn := findFunction(freeVars, instr.X); fn != nil {
						// someChan <- fn
						c.signRequiredBy[fn] = "channel send"
					}
				case *ssa.Select:
					for _, state := range instr.States {
						if state.Dir != types.SendOnly {
							continue
						}
						if fn := findFunction(freeVars, state.Send); fn != nil {
							// select { case someChan <- fn: }
							c.signRequiredBy[fn] = "channel send"
						}
					}
				case *ssa.MakeInterface:
					// someIface(named)
					iface := instr.Type().Underlying().(*types.Interface)
					c.requireMethods(instr.X.Type(), iface)

					if fn := findFunction(freeVars, instr.X); fn != nil {
						// emptyIface = fn
						c.signRequiredBy[fn] = "interface"
					}
				case *ssa.ChangeType:
					if fn := findFunction(freeVars, instr.X); fn != nil {
						// someType(fn)
						c.signRequiredBy[fn] = "type conversion"
					}
				}
			}
		}
	}

	for fn := range allFuncs {
		switch {
		case fn.Pkg == nil: // builtin?
			continue
		case fn.Name() == "init":
			continue
		case len(fn.Blocks) == 0: // stub
			continue
		}
		pkg := wantPkg[fn.Pkg.Pkg]
		if pkg == nil { // not part of given pkgs
			continue
		}
		if c.exported || fn.Pkg.Pkg.Name() == "main" {
			// we want exported funcs, or this is a main package so
			// nothing is exported
		} else if strings.Contains(fn.Name(), "$") {
			// anonymous function within a possibly exported func
		} else if ast.IsExported(fn.Name()) {
			continue // user doesn't want to change signatures here
		}
		fname := c.prog.Fset.PositionFor(fn.Pos(), false).Filename
		if genFiles[fname] {
			continue // generated file
		}

		c.checkFunc(fn, pkg)
	}
	slices.SortFunc(c.issues, func(a, b Issue) int {
		p1 := c.prog.Fset.Position(a.Pos())
		p2 := c.prog.Fset.Position(b.Pos())
		return cmp.Or(
			cmp.Compare(p1.Filename, p2.Filename),
			cmp.Compare(p1.Offset, p2.Offset),
			cmp.Compare(a.Message(), b.Message()),
		)
	})
	return c.issues, nil
}

// requireMethods records the methods that a type needs to implement an interface.
// Methods promoted from an embedded field are resolved to where they are declared.
func (c *Checker) requireMethods(typ types.Type, iface *types.Interface) {
	for method := range iface.Methods() {
		obj, _, _ := types.LookupFieldOrMethod(typ, true, method.Pkg(), method.Name())
		if obj, ok := obj.(*types.Func); ok {
			c.signRequiredByPos[obj.Pos()] = "interface implementation"
		}
	}
}

// stdMethods holds the methods which the standard library finds via reflection
// or type assertions, so types often have them without their package declaring or
// importing the interface. Methods using types from their package, like those in
// [encoding/xml.Marshaler], can only be implemented by importing it.
const stdMethods = `interface {
	// encoding
	MarshalText() ([]byte, error)
	UnmarshalText([]byte) error
	AppendText([]byte) ([]byte, error)
	MarshalBinary() ([]byte, error)
	UnmarshalBinary([]byte) error
	AppendBinary([]byte) ([]byte, error)
	// encoding/json
	MarshalJSON() ([]byte, error)
	UnmarshalJSON([]byte) error
	// encoding/gob
	GobEncode() ([]byte, error)
	GobDecode([]byte) error
	// database/sql
	Scan(any) error
	// errors, which does not declare types for these
	Is(error) bool
	As(any) bool
}`

// mayImplement reports whether a func is one of [stdMethods], or a method which
// its receiver type needs to implement an interface that the package refers to
// or that a direct import exports, even if we never see a conversion.
func mayImplement(fn *ssa.Function, pkg *packages.Package) bool {
	recv := fn.Signature.Recv()
	if recv == nil {
		return false
	}
	std, err := types.Eval(token.NewFileSet(), nil, token.NoPos, stdMethods)
	if err != nil {
		panic(err)
	}
	for method := range std.Type.(*types.Interface).Methods() {
		if method.Name() == fn.Name() && types.Identical(method.Type(), fn.Signature) {
			return true
		}
	}
	typ := recv.Type()
	if _, ok := types.Unalias(typ).(*types.Pointer); !ok {
		typ = types.NewPointer(typ) // to include all methods
	}
	neededBy := func(ifaceTyp types.Type) bool {
		iface, ok := ifaceTyp.Underlying().(*types.Interface)
		if !ok {
			return false
		}
		method, _, _ := types.LookupFieldOrMethod(iface, false, pkg.Types, fn.Name())
		return method != nil && types.Implements(typ, iface)
	}
	for _, tv := range pkg.TypesInfo.Types {
		if tv.IsType() && neededBy(tv.Type) {
			return true
		}
	}
	for _, imp := range pkg.Types.Imports() {
		scope := imp.Scope()
		for _, name := range scope.Names() {
			obj, ok := scope.Lookup(name).(*types.TypeName)
			if ok && obj.Exported() && neededBy(obj.Type()) {
				return true
			}
		}
	}
	return false
}

func findNamed(typ types.Type) *types.Named {
	switch typ := types.Unalias(typ).(type) {
	case *types.Pointer:
		return findNamed(typ.Elem())
	case *types.Named:
		// Use the generic origin, so that an instantiation like G[int]
		// and the receiver type of G's methods map to the same key.
		return typ.Origin()
	}
	return nil
}

// capturedFuncs finds the functions behind func variables captured by closures,
// keyed by each variable's [ssa.Alloc] and its [ssa.FreeVar] in every closure.
// A variable is only resolved if its address does not escape and it is only
// ever assigned the same function, which may be a copy of another variable.
func capturedFuncs(allFuncs map[*ssa.Function]bool) map[ssa.Value]*ssa.Function {
	// Nested closures bind a free var of the enclosing closure.
	bindings := make(map[*ssa.FreeVar]ssa.Value)
	for fn := range allFuncs {
		for _, b := range fn.Blocks {
			for _, instr := range b.Instrs {
				instr, ok := instr.(*ssa.MakeClosure)
				if !ok {
					continue
				}
				for i, fv := range instr.Fn.(*ssa.Function).FreeVars {
					if ptr, ok := fv.Type().(*types.Pointer); ok {
						if _, ok := ptr.Elem().Underlying().(*types.Signature); ok {
							bindings[fv] = instr.Bindings[i]
						}
					}
				}
			}
		}
	}
	freeVars := make(map[*ssa.Alloc][]ssa.Value)
	for fv := range bindings {
		var val ssa.Value = fv
		for outer, ok := val.(*ssa.FreeVar); ok; outer, ok = val.(*ssa.FreeVar) {
			val = bindings[outer]
		}
		if alloc, ok := val.(*ssa.Alloc); ok {
			if freeVars[alloc] == nil {
				freeVars[alloc] = []ssa.Value{alloc}
			}
			freeVars[alloc] = append(freeVars[alloc], fv)
		}
	}
	funcs := make(map[ssa.Value]*ssa.Function)
	// Repeat until nothing new is resolved, to follow copies of other vars.
	for resolved := true; resolved; {
		resolved = false
	allocs:
		for alloc, vals := range freeVars {
			if funcs[alloc] != nil {
				continue
			}
			var fn *ssa.Function
			for _, val := range vals {
				for _, ref := range *val.Referrers() {
					switch ref := ref.(type) {
					case *ssa.UnOp, *ssa.MakeClosure, *ssa.DebugRef:
						continue // loads, and bindings in nested closures
					case *ssa.Store:
						if ref.Addr != val {
							break
						}
						if _, ok := ref.Val.(*ssa.Const); ok {
							continue // nil
						}
						if f := findFunction(funcs, ref.Val); f != nil && (fn == nil || f == fn) {
							fn = f
							continue
						}
					}
					continue allocs // the address escapes, or another func is assigned
				}
			}
			if fn != nil {
				for _, val := range vals {
					funcs[val] = fn
				}
				resolved = true
			}
		}
	}
	return funcs
}

// findFunction returns the function that is behind a value, if any.
func findFunction(freeVars map[ssa.Value]*ssa.Function, value ssa.Value) *ssa.Function {
	switch value := value.(type) {
	case *ssa.Function:
		// Generic instances and method wrappers share the object of the
		// declared func, which is the one we want.
		if obj, ok := value.Object().(*types.Func); ok {
			return value.Prog.FuncValue(obj.Origin())
		}
		return value // e.g. a closure
	case *ssa.MakeClosure:
		// closure of a func
		return findFunction(freeVars, value.Fn)
	case *ssa.UnOp:
		if value.Op != token.MUL {
			break
		}
		return freeVars[value.X]
	}
	return nil
}

// addIssue records a newly found unused parameter.
func (c *Checker) addIssue(fn *ssa.Function, pkg *packages.Package, pos token.Pos, format string, args ...any) {
	// Only scan for interfaces and alternate implementations if we have
	// something to report.
	if mayImplement(fn, pkg) {
		c.debug("  skip - method may implement an interface\n")
		return
	}
	if c.multipleImpls(fn) {
		c.debug("  skip - multiple implementations via build tags\n")
		return
	}
	c.issues = append(c.issues, Issue{
		pos:   pos,
		fname: fn.RelString(fn.Package().Pkg),
		msg:   fmt.Sprintf(format, args...),
	})
}

// constValueString is cnst.Value.String() without panicking on untyped nils.
func constValueString(cnst *ssa.Const) string {
	if cnst.Value == nil {
		return "nil"
	}
	return cnst.Value.String()
}

// checkFunc checks a single function for unused parameters.
func (c *Checker) checkFunc(fn *ssa.Function, pkg *packages.Package) {
	c.debug("func %s\n", fn.RelString(fn.Package().Pkg))
	if dummyImpl(fn.Blocks[0]) { // panic implementation
		c.debug("  skip - dummy implementation\n")
		return
	}
	if by := c.signRequiredBy[fn]; by != "" {
		c.debug("  skip - func signature required by %s\n", by)
		return
	}
	if by := c.signRequiredByPos[fn.Pos()]; by != "" {
		c.debug("  skip - func signature required by %s\n", by)
		return
	}
	if c.testFunc(fn) {
		c.debug("  skip - func run by go test\n")
		return
	}
	paramsBy := c.paramsRequiredBy[fn]
	resultsBy := c.resultsRequiredBy[fn]
	callSites := c.localCallSites[fn]

	results := fn.Signature.Results()
	sameConsts := make([]*ssa.Const, results.Len())
	numRets := 0
	allRetsExtracting := true
	for _, block := range fn.Blocks {
		if resultsBy != "" {
			continue // we can't change the returns
		}
		last := block.Instrs[len(block.Instrs)-1]
		ret, ok := last.(*ssa.Return)
		if !ok {
			continue
		}
		// Note that we don't use returnValues here, as resolving loads
		// could add reports rather than suppress them; see its doc.
		for i, val := range ret.Results {
			if _, ok := val.(*ssa.Extract); !ok {
				allRetsExtracting = false
			}
			cnst := constValue(val)
			if numRets == 0 {
				sameConsts[i] = cnst
			} else if !eqlConsts(sameConsts[i], cnst) {
				sameConsts[i] = nil
			}
		}
		numRets++
	}
	for i, cnst := range sameConsts {
		if cnst == nil {
			// no consistent returned constant
			continue
		}
		if cnst.Value != nil && numRets == 1 {
			// just one return and it's not untyped nil (too many
			// false positives)
			continue
		}
		res := results.At(i)
		name := paramDesc(i, res)
		c.addIssue(fn, pkg, res.Pos(), "result %s is always %s", name, constValueString(cnst))
	}

resLoop:
	for i := range results.Len() {
		if resultsBy != "" {
			continue // we can't change the returns
		}
		if allRetsExtracting {
			continue
		}
		res := results.At(i)
		if types.Unalias(res.Type()) == errorType {
			// "error is never used" is less useful, and it's up to
			// tools like errcheck anyway.
			continue
		}
		count := 0
		for _, site := range callSites {
			val := site.Value()
			if val == nil { // e.g. go statement
				count++
				continue
			}
			for _, instr := range *val.Referrers() {
				extract, ok := instr.(*ssa.Extract)
				if !ok {
					continue resLoop // direct, real use
				}
				if extract.Index != i {
					continue // not the same result param
				}
				if len(*extract.Referrers()) > 0 {
					continue resLoop // real use after extraction
				}
			}
			count++
		}
		if count < 2 {
			continue // require ignoring at least twice
		}
		if results.Len() == 1 && returnsCallEarly(c.funcBodyByPos[fn.Pos()], pkg.TypesInfo) {
			c.debug("  skip - removing the result would split a return in two\n")
			continue
		}
		name := paramDesc(i, res)
		c.addIssue(fn, pkg, res.Pos(), "result %s is never used", name)
	}

	for i, par := range fn.Params {
		if paramsBy != "" {
			continue // we can't change the params
		}
		if i == 0 && fn.Signature.Recv() != nil { // receiver
			continue
		}
		c.debug("%s\n", par.String())
		if name := par.Object().Name(); name == "" || name[0] == '_' {
			c.debug("  skip - no name or underscore name\n")
			continue
		}
		t := par.Type()
		// asking for the size of a type param would panic, as it is unknowable
		if !containsTypeParam(t) && stdSizes.Sizeof(t) == 0 {
			c.debug("  skip - zero size\n")
			continue
		}
		reason := "is unused"
		if str := c.alwaysReceivedConst(callSites, par, i); str != "" {
			reason = "always receives " + str
		} else if c.anyRealUse(par, i, pkg) {
			str := c.alwaysReceivedDerived(callSites, par, i, pkg)
			if str == "" {
				c.debug("  skip - used somewhere in the func body\n")
				continue
			}
			reason = "always receives " + str
		}
		c.addIssue(fn, pkg, par.Pos(), "%s %s", par.Name(), reason)
	}
}

// returnsCallEarly reports whether a func body has a "return fn()" before its last
// statement, which would likely be split into "fn()" and "return" without the result.
// Conversions and builtins do not count, as they can usually be removed entirely.
func returnsCallEarly(body *ast.BlockStmt, info *types.Info) bool {
	last := body.List[len(body.List)-1]
	found := false
	ast.Inspect(body, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.FuncLit:
			return false // its returns are not ours
		case *ast.ReturnStmt:
			if node == last || len(node.Results) != 1 {
				break
			}
			call, ok := ast.Unparen(node.Results[0]).(*ast.CallExpr)
			if ok && info.Types[call.Fun].IsValue() {
				found = true
			}
		}
		return !found
	})
	return found
}

// containsTypeParam reports whether computing the size of t requires knowing
// the size of a type parameter. It only follows the types that [types.Sizes]
// descends into; the rest have a fixed size.
func containsTypeParam(t types.Type) bool {
	switch t := types.Unalias(t).(type) {
	case *types.TypeParam, *types.Union:
		return true
	case *types.Struct:
		for field := range t.Fields() {
			if containsTypeParam(field.Type()) {
				return true
			}
		}
	case *types.Array:
		return containsTypeParam(t.Elem())
	case *types.Named:
		return containsTypeParam(t.Underlying())
	}
	return false
}

// alwaysReceivedConst checks if a function parameter always receives the same
// constant value, given a list of inbound calls. If it does, a description of
// the value is returned. If not, an empty string is returned.
//
// This function is used to recommend that the parameter be replaced by a direct
// use of the constant. To avoid false positives, the function will return false
// if the number of inbound calls is too low.
func (c *Checker) alwaysReceivedConst(callSites []ssa.CallInstruction, par *ssa.Parameter, pos int) string {
	if len(callSites) < 4 {
		// We can't possibly receive the same constant value enough
		// times, hence a potential false positive.
		return ""
	}
	fn := par.Parent()
	if ast.IsExported(fn.Name()) {
		// we might not have all call sites for an exported func
		return ""
	}
	if _, ok := types.Unalias(par.Type()).(*types.TypeParam); ok {
		// the func body might not be able to use the constant as a T
		return ""
	}
	if fn.Signature.Recv() != nil {
		pos-- // go/ast's CallExpr.Args excludes the receiver
	}
	var seen *ssa.Const
	seenOrig := ""
	for _, site := range callSites {
		call := site.Common()
		// Skip any receiver, which a call via a bound method value does not have.
		args := call.Args[len(call.Args)-fn.Signature.Params().Len():]
		cnst := constValue(args[pos])
		if cnst == nil {
			return "" // not a constant
		}
		origArg := ""
		origCall := c.callByPos[call.Pos()]
		if pos < len(origCall.Args) { // false if a variadic parameter wasn't given
			origArg = types.ExprString(origCall.Args[pos])
		}
		if seen == nil {
			seen = cnst // first constant
			seenOrig = origArg
		} else if !eqlConsts(seen, cnst) {
			return "" // different constants
		} else if origArg != seenOrig {
			seenOrig = ""
		}
	}
	seenStr := constValueString(seen)
	if seenOrig != "" && seenStr != seenOrig {
		return fmt.Sprintf("%s (%s)", seenOrig, seenStr)
	}
	return seenStr
}

// alwaysReceivedDerived is like [Checker.alwaysReceivedConst], but for a value
// derived in the same way from another parameter, such as x.Field or x.Getter()
// alongside x. The result is in terms of the function's own parameters.
//
// Values derived from the receiver are ignored, as methods are often general
// helpers which happen to be given one of the receiver's fields.
func (c *Checker) alwaysReceivedDerived(callSites []ssa.CallInstruction, par *ssa.Parameter, pos int, pkg *packages.Package) string {
	fn := par.Parent()
	if len(callSites) < 4 || ast.IsExported(fn.Name()) {
		return "" // see alwaysReceivedConst
	}
	params := fn.Params
	if fn.Signature.Variadic() {
		params = params[:len(params)-1]
	}
	if pos >= len(params) {
		return "" // variadic
	}
	if fn.Signature.Recv() != nil {
		params = params[1:]
		pos-- // go/ast's CallExpr.Args excludes the receiver
	}
fromLoop:
	for fromPos, from := range params {
		if len(*from.Referrers()) == 0 {
			continue // reported as unused
		}
		seen := ""
		for _, site := range callSites {
			if _, ok := site.(*ssa.Call); !ok {
				// Go and defer statements evaluate the arguments early,
				// so the func body may no longer see the same value.
				return ""
			}
			call := c.callByPos[site.Common().Pos()]
			if call == nil {
				return "" // synthetic wrapper
			}
			fromArg := call.Args[fromPos]
			if !repeatable(fromArg) {
				continue fromLoop // fn(newFoo(), newFoo().Field)
			}
			expr := c.derive(call.Args[pos], fromArg, from, pkg.TypesInfo)
			if expr == "_" || expr == from.Name() || (seen != "" && expr != seen) {
				continue fromLoop
			}
			seen = expr
		}
		// The expression may not be valid in the func, such as if it receives
		// x as an interface, or if the caller used one of its local types.
		body := c.funcBodyByPos[fn.Pos()]
		tv, err := types.Eval(c.prog.Fset, pkg.Types, body.Pos(), seen)
		if err == nil && types.AssignableTo(tv.Type, par.Type()) {
			return seen
		}
	}
	return ""
}

// derive translates a call's argument to be in terms of the parameter from, which
// receives fromArg in the same call. Any part which cannot be derived from it is
// replaced by a blank identifier, so that the result is not a valid expression.
func (c *Checker) derive(arg, fromArg ast.Expr, from *ssa.Parameter, info *types.Info) string {
	arg = ast.Unparen(arg)
	if types.ExprString(arg) == types.ExprString(fromArg) {
		return from.Name()
	}
	// Without a pointer, addresses and methods may refer to the parameter's copy.
	_, isPtr := from.Type().Underlying().(*types.Pointer)

	switch arg := arg.(type) {
	case *ast.SelectorExpr:
		if _, ok := info.Uses[arg.Sel].(*types.Func); ok && !isPtr {
			break
		}
		return c.derive(arg.X, fromArg, from, info) + "." + arg.Sel.Name
	case *ast.UnaryExpr:
		x := c.derive(arg.X, fromArg, from, info)
		if arg.Op == token.AND && isPtr && x != from.Name() {
			return "&" + x
		}
	case *ast.CallExpr:
		if info.Types[arg.Fun].IsType() {
			x := c.derive(arg.Args[0], fromArg, from, info)
			return types.ExprString(arg.Fun) + "(" + x + ")"
		}
		callee := typeutil.StaticCallee(info, arg)
		if callee != nil && len(arg.Args) == 0 && isGetter(c.funcBodyByPos[callee.Pos()]) {
			return c.derive(arg.Fun, fromArg, from, info) + "()"
		}
	}
	return "_"
}

// isGetter reports whether a func's body, if known, only returns a simple value.
func isGetter(body *ast.BlockStmt) bool {
	if body == nil || len(body.List) != 1 {
		return false
	}
	ret, ok := body.List[0].(*ast.ReturnStmt)
	return ok && repeatable(ret)
}

// repeatable reports whether evaluating the expressions in a node twice in a row
// does the same as evaluating them once. For simplicity, it ignores channel receives.
func repeatable(node ast.Node) bool {
	for node := range ast.Preorder(node) {
		switch node.(type) {
		case *ast.CallExpr, *ast.CompositeLit, *ast.FuncLit:
			return false
		}
	}
	return true
}

func constValue(value ssa.Value) *ssa.Const {
	switch x := value.(type) {
	case *ssa.Const:
		return x
	case *ssa.MakeInterface:
		return constValue(x.X)
	}
	return nil
}

// anyRealUse reports whether a parameter has any relevant use within its
// function body. Certain uses are ignored, such as recursive calls where the
// parameter is re-used as itself.
func (c *Checker) anyRealUse(par *ssa.Parameter, pos int, pkg *packages.Package) bool {
	refs := *par.Referrers()
	if len(refs) == 0 {
		// Look for any uses like "_ = par", which are the developer's
		// way to tell they want to keep the parameter. SSA does not
		// keep that kind of statement around.
		body := c.funcBodyByPos[par.Parent().Pos()]
		for node := range ast.Preorder(body) {
			asgn, ok := node.(*ast.AssignStmt)
			if !ok || asgn.Tok != token.ASSIGN || len(asgn.Lhs) != 1 || len(asgn.Rhs) != 1 {
				continue
			}
			if left, ok := asgn.Lhs[0].(*ast.Ident); !ok || left.Name != "_" {
				continue
			}
			if right, ok := asgn.Rhs[0].(*ast.Ident); ok && pkg.TypesInfo.Uses[right] == par.Object() {
				return true
			}
		}
		return false
	}
	for _, ref := range refs {
		switch x := ref.(type) {
		case *ssa.Call:
			if x.Call.Value != par.Parent() || x.Call.Args[pos] != par {
				return true // not reused directly in a recursive call
			}
		case *ssa.Store:
			if insertedStore(x) {
				continue // inserted by go/ssa, not from the code
			}
			return true
		default:
			return true
		}
	}
	return false
}

// insertedStore reports whether a SSA instruction was inserted by the SSA
// building algorithm. That is, the store was not directly translated from an
// original Go statement.
func insertedStore(instr ssa.Instruction) bool {
	if instr.Pos() != token.NoPos {
		return false
	}
	store, ok := instr.(*ssa.Store)
	if !ok {
		return false
	}
	alloc, ok := store.Addr.(*ssa.Alloc)
	// we want exactly one use of this alloc value for it to be
	// inserted by ssa and dummy - the alloc instruction itself.
	return ok && len(*alloc.Referrers()) == 1
}

// rxHarmlessCall matches all the function expression strings which are allowed
// in a dummy implementation.
var rxHarmlessCall = regexp.MustCompile(`(?i)\b(log(ger)?|errors)\b|\bf?print|errorf?$`)

// dummyImpl reports whether a block is a dummy implementation. This is
// true if the block will almost immediately panic, throw or return
// constants only.
func dummyImpl(blk *ssa.BasicBlock) bool {
	var ops [8]*ssa.Value
	for _, instr := range blk.Instrs {
		if insertedStore(instr) {
			continue // inserted by go/ssa, not from the code
		}
		for _, val := range instr.Operands(ops[:0]) {
			switch x := (*val).(type) {
			case nil, *ssa.Const, *ssa.ChangeType, *ssa.Alloc,
				*ssa.MakeInterface, *ssa.MakeMap,
				*ssa.Function, *ssa.Global,
				*ssa.IndexAddr, *ssa.Slice,
				*ssa.UnOp, *ssa.Parameter:
			case *ssa.Call:
				if rxHarmlessCall.MatchString(x.Call.Value.String()) {
					continue
				}
			default:
				return false
			}
		}
		switch x := instr.(type) {
		case *ssa.Alloc, *ssa.Store, *ssa.UnOp, *ssa.BinOp,
			*ssa.MakeInterface, *ssa.MakeMap, *ssa.Extract,
			*ssa.IndexAddr, *ssa.FieldAddr, *ssa.Slice,
			*ssa.Lookup, *ssa.ChangeType, *ssa.TypeAssert,
			*ssa.Convert, *ssa.ChangeInterface:
			// non-trivial expressions in panic/log/print calls
		case *ssa.Return, *ssa.Panic:
			return true
		case *ssa.Call:
			if rxHarmlessCall.MatchString(x.Call.Value.String()) {
				continue
			}
			return x.Call.Value.Name() == "throw" // runtime's panic
		default:
			return false
		}
	}
	return false
}

// declCounts reports how many times a package's functions are declared. This is
// used, for example, to find if a function has many implementations.
//
// Since this function parses all of the package's Go source files on disk, its
// results are cached. The ignored files of an analysis pass cannot be used
// instead, as external test packages have none, and neither do some drivers.
func (c *Checker) declCounts(pkgDir, pkgName string) map[string]int {
	key := pkgDir + ":" + pkgName
	if m, ok := c.cachedDeclCounts[key]; ok {
		return m
	}
	// Some files may fail to parse, such as templates; use the rest.
	pkgs, _ := parser.ParseDir(token.NewFileSet(), pkgDir, nil, parser.SkipObjectResolution)
	count := make(map[string]int)
	if pkg := pkgs[pkgName]; pkg != nil {
		for _, file := range pkg.Files {
			for _, decl := range file.Decls {
				if fd, ok := decl.(*ast.FuncDecl); ok {
					count[recvPrefix(fd.Recv)+fd.Name.Name]++
				}
			}
		}
	}
	c.cachedDeclCounts[key] = count
	return count
}

// recvPrefix returns the string prefix for a receiver field list. Star
// expressions are ignored, so as to conservatively assume that pointer and
// non-pointer receivers may still implement the same function.
//
// For example, for "function (*Foo) Bar()", recvPrefix will return "Foo.".
func recvPrefix(recv *ast.FieldList) string {
	if recv.NumFields() == 0 {
		return ""
	}
	for node := range ast.Preorder(recv.List[0].Type) {
		// The type's name comes first, before any type parameters.
		if name, ok := node.(*ast.Ident); ok {
			return name.Name + "."
		}
	}
	return "" // invalid code in a file excluded from the build
}

// multipleImpls reports whether a function has multiple implementations in the
// source code. For example, if there are different function bodies depending on
// the operating system or architecture. That tends to mean that an unused
// parameter in one implementation may not be unused in another.
func (c *Checker) multipleImpls(fn *ssa.Function) bool {
	if fn.Parent() != nil { // nested func
		return false
	}
	// A line directive may point at a file in another directory.
	path := c.prog.Fset.PositionFor(fn.Pos(), false).Filename
	count := c.declCounts(filepath.Dir(path), fn.Pkg.Pkg.Name())
	name := fn.Name()
	if recv := fn.Signature.Recv(); recv != nil {
		named := findNamed(recv.Type())
		name = named.Obj().Name() + "." + name
	}
	return count[name] > 1
}

// rxTestFunc matches the func names which "go test" runs, such as TestFoo and
// Test, but not Testfoo.
var rxTestFunc = regexp.MustCompile(`^(Test|Benchmark|Fuzz)(\P{Ll}|$)`)

// testFunc reports whether "go test" runs fn given its name, which then
// requires it to have a specific signature.
func (c *Checker) testFunc(fn *ssa.Function) bool {
	// Ignore line directives, as "go test" does.
	return fn.Parent() == nil && fn.Signature.Recv() == nil &&
		rxTestFunc.MatchString(fn.Name()) &&
		strings.HasSuffix(c.prog.Fset.PositionFor(fn.Pos(), false).Filename, "_test.go")
}

// returnValues returns the values of a return instruction. In a function with
// deferred calls, go/ssa stores the results in local variables and loads them
// again after the deferred calls run; see through those stores and loads so
// that patterns like "return fn()" are still recognized.
//
// Note that a deferred call may modify the stored results, so the resolved
// values are only good enough to suppress reports, never to add them.
func returnValues(ret *ssa.Return) []ssa.Value {
	var results []ssa.Value // lazily cloned from ret.Results
	for i, val := range ret.Results {
		if stored := storedValue(ret.Block(), val); stored != nil {
			if results == nil {
				results = slices.Clone(ret.Results)
			}
			results[i] = stored
		}
	}
	if results == nil {
		return ret.Results
	}
	return results
}

// storedValue returns the value most recently stored within a block into the
// local variable that val loads, if any.
func storedValue(block *ssa.BasicBlock, val ssa.Value) ssa.Value {
	load, ok := val.(*ssa.UnOp)
	if !ok || load.Op != token.MUL {
		return nil
	}
	alloc, ok := load.X.(*ssa.Alloc)
	if !ok {
		return nil
	}
	for _, instr := range slices.Backward(block.Instrs) {
		if store, ok := instr.(*ssa.Store); ok && store.Addr == alloc {
			return store.Val
		}
	}
	return nil
}

// callExtract returns the call instruction fn(...) if its results are directly
// the values of a return instruction, such as return fn(...).
func callExtract(ret *ssa.Return, values []ssa.Value) *ssa.Call {
	if len(values) == 1 {
		if call, ok := values[0].(*ssa.Call); ok {
			return call
		}
	}
	var prev *ssa.Call
	for i, val := range values {
		ext, ok := val.(*ssa.Extract)
		if !ok {
			return nil
		}
		if ext.Index != i {
			return nil // not extracted in the same order
		}
		call, ok := ext.Tuple.(*ssa.Call)
		if !ok {
			return nil // not a call
		}
		if prev == nil {
			prev = call
		} else if prev != call {
			return nil // not the same calls
		}
	}
	if prev == nil {
		return nil
	}
	if prev.Call.Signature().Results().Len() != len(values) {
		return nil // not extracting all the results
	}
	if prev.Pos() < ret.Pos() {
		// Of the form:
		//
		//   a, b := fn()
		//   return a, b
		return nil
	}
	return prev
}

// paramDesc returns a string describing a parameter variable. If the parameter
// had no name, the function will fall back to describing the parameter by its
// position within the parameter list and its type.
func paramDesc(i int, v *types.Var) string {
	name := v.Name()
	if name != "" && name != "_" {
		return name
	}
	return fmt.Sprintf("%d (%s)", i, v.Type().String())
}
