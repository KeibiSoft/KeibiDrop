/*
 * backend.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

import (
	"strconv"
	"strings"
)

// A FileSystemHost mounts through FUSE unless the options pick another backend:
// "-o backend=fskit" mounts through FSKit on macOS 27 and later, and "-o
// backend=fuse" picks FUSE explicitly.
const (
	backendFUSE  = "fuse"
	backendFSKit = "fskit"
)

// mountOptions holds the options that Mount reads itself; rest holds the
// options for the backend, in their order.
type mountOptions struct {
	backend     string   // "" or "fuse" for FUSE, "fskit" for FSKit
	fskitAccess bool     // fskit_access: the module checks access on every call
	topFolder   string   // topfolder=NAME: the file system shows under the root's only folder, NAME (topfolder.go)
	uid, gid    int64    // uid=N, gid=N: the owner of every item; -1 when not set
	rest        []string // opts without the host options above
}

// ownerOption reads macFUSE's uid=N or gid=N: the owner every item reports.
// FUSE gets the option unchanged (it stays in rest); FSKit applies it in its
// attribute replies. It returns -1 for a value that is not a number.
func ownerOption(kv, key string) (int64, bool) {
	if !strings.HasPrefix(kv, key+"=") {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(kv, key+"="), 10, 64)
	if err != nil || n < 0 || n > 1<<32-1 {
		return -1, true
	}
	return n, true
}

// isHostOption tells whether kv is an option of the host, not of a backend.
func isHostOption(kv string) bool {
	return strings.HasPrefix(kv, "backend=") || kv == "fskit_access" || strings.HasPrefix(kv, "topfolder=")
}

// parseMountOptions takes the host options out of opts. An option list that
// holds none of them goes to the backend unchanged; a list that holds some
// keeps its other options; a list that holds only host options is dropped.
func parseMountOptions(opts []string) mountOptions {
	m := mountOptions{uid: -1, gid: -1}
	for i := 0; i < len(opts); i++ {
		var list string
		var original []string
		switch o := opts[i]; {
		case o == "-o" && i+1 < len(opts):
			list, original = opts[i+1], opts[i:i+2]
			i++
		case strings.HasPrefix(o, "-o") && len(o) > 2:
			list, original = o[2:], opts[i:i+1]
		default:
			m.rest = append(m.rest, o)
			continue
		}
		kvs := strings.Split(list, ",")
		keep := make([]string, 0, len(kvs))
		for _, kv := range kvs {
			switch {
			case strings.HasPrefix(kv, "backend="):
				m.backend = strings.TrimPrefix(kv, "backend=")
			case kv == "fskit_access":
				m.fskitAccess = true
			case strings.HasPrefix(kv, "topfolder="):
				m.topFolder = strings.TrimPrefix(kv, "topfolder=")
			default:
				if n, ok := ownerOption(kv, "uid"); ok {
					m.uid = n
				} else if n, ok := ownerOption(kv, "gid"); ok {
					m.gid = n
				}
				keep = append(keep, kv)
			}
		}
		switch {
		case len(keep) == len(kvs):
			m.rest = append(m.rest, original...)
		case len(keep) > 0:
			m.rest = append(m.rest, "-o", strings.Join(keep, ","))
		}
	}
	return m
}
