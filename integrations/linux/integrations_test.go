// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: The Linux right-click entries: each sends files only, the .deb
// ABOUTME: installs all three, and the Nautilus extension passes its tests.

package linux

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// entry reads the keys of the first group of a desktop-style file.
func entry(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	keys := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			if _, seen := keys[k]; !seen {
				keys[k] = v
			}
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return keys
}

// Every entry hands the selected files to the app, which opens its Send
// dialog, and none shows for a folder: Send takes files.
func TestRightClickEntries_SendFilesOnly(t *testing.T) {
	dolphin := entry(t, filepath.Join("dolphin", "keibidrop-send.desktop"))
	nemo := entry(t, filepath.Join("nemo", "keibidrop-send.nemo_action"))
	for name, got := range map[string]string{"dolphin Exec": dolphin["Exec"], "nemo Exec": nemo["Exec"]} {
		if got != "keibidrop --send %F" {
			t.Errorf("%s = %q, want %q", name, got, "keibidrop --send %F")
		}
	}
	if dolphin["MimeType"] != "application/octet-stream;" {
		t.Errorf("dolphin MimeType = %q: application/octet-stream is every file and no folder", dolphin["MimeType"])
	}
	if nemo["Extensions"] != "nodirs;" || nemo["Selection"] != "notnone" {
		t.Errorf("nemo Extensions = %q, Selection = %q, want nodirs; and notnone", nemo["Extensions"], nemo["Selection"])
	}
	if nemo["Quote"] != "double" {
		t.Errorf("nemo Quote = %q: a path with a space needs double quotes", nemo["Quote"])
	}
}

// The .deb installs the three entries where each file manager reads them for
// every user, and recommends the package that loads the Nautilus extension.
func TestDeb_InstallsTheRightClickEntries(t *testing.T) {
	spec, err := os.ReadFile(filepath.Join("..", "..", "nfpm.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(spec)
	for src, dst := range map[string]string{
		"integrations/linux/dolphin/keibidrop-send.desktop":  "/usr/share/kio/servicemenus/keibidrop-send.desktop",
		"integrations/linux/nemo/keibidrop-send.nemo_action": "/usr/share/nemo/actions/keibidrop-send.nemo_action",
		"integrations/linux/nautilus/keibidrop.py":           "/usr/share/nautilus-python/extensions/keibidrop.py",
	} {
		if !strings.Contains(s, "  - src: "+src+"\n    dst: "+dst+"\n") {
			t.Errorf("nfpm.yaml does not install %s at %s", src, dst)
		}
		if _, err := os.Stat(filepath.Join("..", "..", src)); err != nil {
			t.Errorf("the .deb names %s, which is missing: %v", src, err)
		}
	}
	if !strings.Contains(s, "\n  - python3-nautilus\n") {
		t.Error("nfpm.yaml does not recommend python3-nautilus, so Nautilus would not load the extension")
	}
}

// Every program the tarball carries (the Makefile's package-tar) is in the .deb
// and among the snap's commands too: a program ships everywhere or nowhere.
func TestLinuxPackages_CarryEveryProgramOfTheTarball(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	deb, snap := read("nfpm.yaml"), read(filepath.Join("snap", "snapcraft.yaml"))
	var programs []string
	for line := range strings.SplitSeq(read("Makefile"), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[0] != "cp" || !strings.HasPrefix(f[2], "$(DIST)/tar-staging/") {
			continue
		}
		name := filepath.Base(f[1])
		if !strings.HasSuffix(f[2], "/") {
			name = filepath.Base(f[2])
		}
		programs = append(programs, name)
	}
	if len(programs) < 5 {
		t.Fatalf("read %d programs from package-tar, want at least 5: %v", len(programs), programs)
	}
	for _, p := range programs {
		if !strings.Contains(deb, "    dst: /usr/local/bin/"+p+"\n") {
			t.Errorf("the tarball carries %s and the .deb does not", p)
		}
		if !strings.Contains(snap, "\n  "+p+":\n    command: bin/"+p+"\n") || !strings.Contains(snap, "\n      "+p+": bin/"+p+"\n") {
			t.Errorf("the tarball carries %s and the snap has no command for it", p)
		}
	}
}

// The Nautilus extension's own tests run against stand-ins for gi and
// Nautilus, so they need no GNOME desktop; they need python3.
func TestNautilusExtension(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}
	// On Windows the name can be the Store's stand-in, which is not Python.
	if out, err := exec.Command(py, "-c", "import sys; print(sys.version_info[0])").Output(); err != nil || strings.TrimSpace(string(out)) != "3" {
		t.Skip("python3 on the PATH does not run Python 3")
	}
	cmd := exec.Command(py, "-m", "unittest", "-v", "test_keibidrop")
	cmd.Dir = "nautilus"
	cmd.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the Nautilus extension tests failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "OK") {
		t.Fatalf("no OK from the Nautilus extension tests:\n%s", out)
	}
}
