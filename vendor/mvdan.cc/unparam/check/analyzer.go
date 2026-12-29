// Copyright (c) 2026, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package check

import (
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
)

// Analyzer reports unused function parameters and results in a package.
//
// Each package is checked on its own, without knowing how other packages use
// its funcs. With the "exported" flag, that leads to missed and wrong reports;
// [UnusedParams] and the unparam command check all packages at once.
var Analyzer = &analysis.Analyzer{
	Name: "unparam",
	Doc:  "report unused function parameters and results",
	URL:  "https://pkg.go.dev/mvdan.cc/unparam/check",
	Run:  runAnalyzer,
}

var analyzerExported bool

func init() {
	Analyzer.Flags.BoolVar(&analyzerExported, "exported", false, "inspect exported functions")
}

func runAnalyzer(pass *analysis.Pass) (any, error) {
	// Do not use the buildssa analyzer; see [Checker.ProgramSSA].
	prog := ssa.NewProgram(pass.Fset, 0)
	for _, pkg := range pass.Pkg.Imports() {
		prog.CreatePackage(pkg, nil, nil, true)
	}
	prog.CreatePackage(pass.Pkg, pass.Files, pass.TypesInfo, false).Build()

	c := &Checker{exported: analyzerExported}
	c.Packages([]*packages.Package{{
		Syntax:    pass.Files,
		Types:     pass.Pkg,
		TypesInfo: pass.TypesInfo,
	}})
	c.ProgramSSA(prog)
	issues, err := c.Check()
	if err != nil {
		return nil, err
	}
	for _, issue := range issues {
		pass.Reportf(issue.Pos(), "%s", issue.Message())
	}
	return nil, nil
}
