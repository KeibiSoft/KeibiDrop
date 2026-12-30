// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// Package linuxpkg holds the scripts of the Linux packages and their tests.
package linuxpkg

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

// stockUbuntu is /etc/fuse.conf in the form the fuse3 package of Ubuntu ships:
// the option is there as a comment only. The wording of the comments changes
// a little from release to release; what matters is the commented option.
const stockUbuntu = `# The file /etc/fuse.conf allows for the following parameters:
#
# user_allow_other - Using the allow_other mount option works fine as root, in
# order to have it work as user you need user_allow_other in /etc/fuse.conf as
# well. (This option allows users to use the allow_other option.) You need
# allow_other if you want users other than the owner to access a mounted fuse.
# This option must appear on a line by itself. There is no value, just the
# presence of the option.

#user_allow_other


# mount_max = n - this option sets the maximum number of mounts.
# Currently (2014) it must be typed exactly as shown
# (with a single space before and after the equals sign).

#mount_max = 1000
`

const added = "# Added by the keibidrop package: Teleport mounts with allow_other.\nuser_allow_other\n"

// install runs the script on one file and returns what it printed.
func install(t *testing.T, conf string) (string, error) {
	t.Helper()
	cmd := exec.Command("sh", "postinstall.sh")
	cmd.Env = append(os.Environ(), "KEIBIDROP_FUSE_CONF="+conf)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// The install adds user_allow_other where it is not active, and changes
// nothing else: every byte that was in the file stays, in its place.
func TestPostinstall_AppendsTheLineOnlyWhereItIsMissing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a shell script of the Linux packages")
	}
	type tc struct {
		name   string
		before *string // nil: the file is not there
		want   string
		says   bool
	}
	s := func(v string) *string { return &v }
	cases := []tc{
		{"no file yet", nil, added, true},
		{"an empty file", s(""), added, true},
		{"the file Ubuntu ships, the option as a comment", s(stockUbuntu), stockUbuntu + "\n" + added, true},
		{"a last line with no line end", s("mount_max = 100"), "mount_max = 100\n" + added, true},
		{"the option is set", s("user_allow_other\n"), "user_allow_other\n", false},
		{"the option is set, with spaces and a comment", s("mount_max = 100\n  user_allow_other   # for the scanner\n"),
			"mount_max = 100\n  user_allow_other   # for the scanner\n", false},
		{"another option that only starts the same way", s("user_allow_other_things\n"),
			"user_allow_other_things\n\n" + added, true},
	}
	testkit.RunTable(t, cases, func(c tc) string { return c.name }, func(t *testing.T, c tc) error {
		conf := filepath.Join(t.TempDir(), "fuse.conf")
		if c.before != nil {
			if err := os.WriteFile(conf, []byte(*c.before), 0o644); err != nil {
				return err
			}
		}
		said, err := install(t, conf)
		if err != nil {
			return err
		}
		first, _ := os.ReadFile(conf)
		// A second install, as an upgrade does, changes nothing more.
		saidAgain, err := install(t, conf)
		if err != nil {
			return err
		}
		second, _ := os.ReadFile(conf)
		return fp.All(
			fp.Equal("the file after the install", string(first), c.want),
			fp.Equal("the file after a second install", string(second), c.want),
			fp.Equal("the install says what it added", strings.Contains(said, "added the line user_allow_other to "+conf), c.says),
			fp.Equal("a second install says nothing", saidAgain, ""),
		)
	})
}

// The package runs the script and says in its description what the install
// changes. A package that adds the line and does not say so is the fault this
// test is for.
func TestPackage_RunsTheScriptAndSaysSo(t *testing.T) {
	testkit.Run(t, func() error {
		raw, err := os.ReadFile(filepath.Join("..", "..", "nfpm.yaml"))
		if err != nil {
			return err
		}
		pkg := string(raw)
		_, rest, _ := strings.Cut(pkg, "\ndescription:")
		description, _, _ := strings.Cut(rest, "\nhomepage:")
		return fp.All(
			fp.True("nfpm.yaml runs packaging/linux/postinstall.sh after the install",
				strings.Contains(pkg, "\nscripts:\n  postinstall: packaging/linux/postinstall.sh\n")),
			fp.True("the description names the line and the file",
				strings.Contains(description, "user_allow_other") && strings.Contains(description, "/etc/fuse.conf")),
		)
	})
}
