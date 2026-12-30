// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package main

import (
	"path/filepath"
	"strings"
)

// sanitizedLogName is where export-logs and sanitize-logs write when no path
// is given.
const sanitizedLogName = "keibidrop-sanitized.log"

// absLocalPaths makes the local path arguments of cmd absolute against cwd, the
// folder kd ran in: the daemon resolves relative paths against its own. Names
// on the friend's side, contacts, notes and addresses stay as typed.
func absLocalPaths(cmd string, args []string, cwd string) []string {
	if cwd == "" {
		return args
	}
	abs := func(p string) string {
		if p == "" || filepath.IsAbs(p) || filepath.VolumeName(p) != "" {
			return p
		}
		return filepath.Join(cwd, p)
	}
	out := append([]string(nil), args...)
	switch cmd {
	case "add", "add-as": // kd add <path>, kd add-as <path> <remote-name>
		if len(out) > 0 {
			out[0] = abs(out[0])
		}
	case "pull": // kd pull <remote-name> [path]
		switch {
		case len(out) == 1:
			// No path: the file lands here under its own name.
			out = append(out, abs(filepath.FromSlash(strings.TrimLeft(out[0], "/"))))
		case len(out) > 1:
			out[1] = abs(out[1])
		}
	case "bench-pull": // kd bench-pull <remote-name> [path]
		if len(out) > 1 {
			out[1] = abs(out[1])
		}
	case "export-logs", "sanitize-logs": // kd export-logs [path]
		if len(out) == 0 {
			out = append(out, abs(sanitizedLogName))
		} else {
			out[0] = abs(out[0])
		}
	case "send": // kd send <contact> <paths...> [--note <text>], parsed as noteFlag does
		contact := false
		for i := 0; i < len(out); i++ {
			switch {
			case out[i] == "--note":
				i++ // the note text
			case strings.HasPrefix(out[i], "--note="):
			case !contact:
				contact = true
			default:
				out[i] = abs(out[i])
			}
		}
	}
	return out
}
