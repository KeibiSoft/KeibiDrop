// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: The CLI takes compression from config.toml, as kd and the desktop
// ABOUTME: app do. main reads the terminal, so the test reads main's body.

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/stretchr/testify/require"
)

// main hands its terminal to go-prompt, which opens /dev/tty, so no test can
// run it. The test parses main instead: it must load the config and set the
// codec switch from it, or compression = false would not reach the CLI.
func TestMain_SetsCompressionFromTheConfig(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "keibidrop-cli.go", nil, 0)
	require.NoError(t, err)
	var body *ast.BlockStmt
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "main" {
			body = fd.Body
		}
	}
	require.NotNil(t, body, "keibidrop-cli.go declares main")

	calls := map[string]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		name := pkg.Name + "." + sel.Sel.Name
		if name == "codec.SetEnabled" && len(call.Args) == 1 {
			if arg, ok := call.Args[0].(*ast.SelectorExpr); ok {
				if x, ok := arg.X.(*ast.Ident); ok && x.Name == "cfg" && arg.Sel.Name == "Compression" {
					name += "(cfg.Compression)"
				}
			}
		}
		calls[name] = true
		return true
	})
	require.True(t, calls["config.Load"], "main loads the config")
	require.True(t, calls["common.NewKeibiDrop"], "main builds the engine")
	require.True(t, calls["codec.SetEnabled(cfg.Compression)"], "main must set the codec switch from the config")
}
