// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

// The bundle's manifest is what a client shows a person before it installs kdmcp. It must
// list the tools the server serves, in the same order: a tool added to the server and not to
// the manifest ships unannounced (the four kdlink tools did, until 2026-12-07).
func TestManifest_ListsTheToolsTheServerServes(t *testing.T) {
	testkit.Run(t, func() error {
		raw, err := os.ReadFile(filepath.Join("..", "..", "packaging", "mcpb", "manifest.json"))
		if err != nil {
			return err
		}
		var manifest struct {
			Tools []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(raw, &manifest); err != nil {
			return err
		}
		var listed, served []string
		for _, tool := range manifest.Tools {
			listed = append(listed, tool.Name)
			if strings.TrimSpace(tool.Description) == "" {
				return fp.True("the manifest describes "+tool.Name, false)
			}
		}
		for _, tool := range append(tools(), kdlinkTools()...) {
			served = append(served, tool.Name)
		}
		return fp.Equal("tools in packaging/mcpb/manifest.json against tools/list",
			strings.Join(listed, " "), strings.Join(served, " "))
	})
}
