// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package tests

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/stretchr/testify/require"
)

// testPeer wraps a subprocess running the testpeer binary.
type testPeer struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Scanner
	mu     sync.Mutex // serializes command/response pairs
}

// quitDump captures a wedged peer's stacks before the test dies. gdb first
// when present: the observed wedge is a hot spinner that blocks the runtime's
// own stop-the-world, so a SIGQUIT dump hangs with it — ptrace stops threads
// at the kernel level and does not need the runtime's cooperation. Then
// SIGQUIT for the Go-level dump (lands in the .stderr file when it can).
func quitDump(p *testPeer) {
	if runtime.GOOS == "windows" {
		return
	}
	if p.cmd == nil || p.cmd.Process == nil {
		return
	}
	pid := p.cmd.Process.Pid
	if gdb, err := exec.LookPath("gdb"); err == nil {
		if out, ferr := os.Create(fmt.Sprintf("/tmp/kd-gdb-%d.txt", pid)); ferr == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			cmd := exec.CommandContext(ctx, gdb, "-p", strconv.Itoa(pid), "-batch",
				"-ex", "set pagination off", "-ex", "thread apply all bt")
			cmd.Stdout, cmd.Stderr = out, out
			_ = cmd.Run()
			cancel()
			_ = out.Close()
		}
	}
	_ = p.cmd.Process.Signal(syscall.SIGQUIT)
	time.Sleep(1500 * time.Millisecond)
}

// sendMultiLine sends a command and reads response lines until termLine (or a line
// starting with "ERR:") is received. Returns all lines including the terminator.
func (p *testPeer) sendMultiLine(t *testing.T, command string, termLine string, timeout time.Duration) []string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()

	_, err := fmt.Fprintln(p.stdin, command)
	if err != nil {
		t.Fatalf("sendMultiLine: failed to send %q: %v", command, err)
	}

	var lines []string
	deadline := time.Now().Add(timeout)
	for {
		done := make(chan string, 1)
		go func() {
			if p.stdout.Scan() {
				done <- p.stdout.Text()
			} else {
				done <- "ERR:scanner closed"
			}
		}()
		remaining := time.Until(deadline)
		if remaining <= 0 {
			quitDump(p)
			t.Fatalf("sendMultiLine: timeout waiting for %q after command %q (got so far: %v)", termLine, command, lines)
		}
		select {
		case line := <-done:
			lines = append(lines, line)
			if line == termLine || strings.HasPrefix(line, "ERR:") {
				return lines
			}
		case <-time.After(remaining):
			quitDump(p)
			t.Fatalf("sendMultiLine: timeout waiting for %q after command %q (got so far: %v)", termLine, command, lines)
		}
	}
}

// send writes a command and waits for the response line.
func (p *testPeer) send(t *testing.T, command string, timeout time.Duration) string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()

	_, err := fmt.Fprintln(p.stdin, command)
	if err != nil {
		t.Fatalf("failed to send command %q: %v", command, err)
	}

	done := make(chan string, 1)
	go func() {
		if p.stdout.Scan() {
			done <- p.stdout.Text()
		} else {
			done <- "ERR:scanner closed"
		}
	}()

	select {
	case line := <-done:
		return line
	case <-time.After(timeout):
		quitDump(p)
		t.Fatalf("timeout waiting for response to %q", command)
		return ""
	}
}

// sendAsync sends a command without waiting for a response.
// Returns a channel that will receive the response.
func (p *testPeer) sendAsync(t *testing.T, command string) chan string {
	t.Helper()
	p.mu.Lock()

	_, err := fmt.Fprintln(p.stdin, command)
	if err != nil {
		p.mu.Unlock()
		t.Fatalf("failed to send command %q: %v", command, err)
	}

	ch := make(chan string, 1)
	go func() {
		defer p.mu.Unlock()
		if p.stdout.Scan() {
			ch <- p.stdout.Text()
		} else {
			ch <- "ERR:scanner closed"
		}
	}()
	return ch
}

// buildTestPeer compiles the testpeer binary once per test run.
var (
	testPeerBinary     string
	testPeerDir        string
	testPeerBuildOnce  sync.Once
	testPeerBuildError error
)

// removeTestPeerBuild deletes the folder of the testpeer binary (about 43 MB).
// TestMain calls it when the run ends, so that runs do not fill the temp
// folder.
func removeTestPeerBuild() {
	if testPeerDir != "" {
		_ = os.RemoveAll(testPeerDir)
	}
}

func getTestPeerBinary(t *testing.T) string {
	t.Helper()
	testPeerBuildOnce.Do(func() {
		binName := "testpeer"
		if runtime.GOOS == "windows" {
			binName = "testpeer.exe"
		}
		// Build into a package-lifetime temp dir, NOT t.TempDir(): the Once
		// caches this path for the whole run, but t.TempDir() is deleted when
		// the first calling test ends, leaving later spawn-based tests with a
		// missing binary ("fork/exec ...: no such file or directory").
		tmpDir, mkErr := os.MkdirTemp("", "kd-testpeer")
		if mkErr != nil {
			testPeerBuildError = mkErr
			return
		}
		testPeerDir = tmpDir
		binPath := filepath.Join(tmpDir, binName)
		// -buildvcs=false: fleet boxes run from rsynced trees whose git state
		// (ownership, staleness) fails VCS stamping and killed every suite.
		cmd := exec.Command("go", "build", "-buildvcs=false", "-o", binPath, "./tests/cmd/testpeer/") //#nosec G204
		// Use the project root as working directory
		// Find project root by looking for go.mod
		cwd, _ := os.Getwd()
		projectRoot := cwd
		for {
			if _, err := os.Stat(filepath.Join(projectRoot, "go.mod")); err == nil {
				break
			}
			parent := filepath.Dir(projectRoot)
			if parent == projectRoot {
				testPeerBuildError = fmt.Errorf("could not find go.mod")
				return
			}
			projectRoot = parent
		}
		cmd.Dir = projectRoot
		out, err := cmd.CombinedOutput()
		if err != nil {
			testPeerBuildError = fmt.Errorf("build failed: %v\n%s", err, out)
			return
		}
		testPeerBinary = binPath
	})
	if testPeerBuildError != nil {
		t.Fatalf("testpeer build: %v", testPeerBuildError)
	}
	return testPeerBinary
}

// spawnPeer starts a testpeer subprocess with the given config.
func spawnPeer(t *testing.T, binary string, env map[string]string) *testPeer {
	t.Helper()

	cmd := exec.Command(binary)
	cmd.Env = os.Environ()
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	// Peer stderr goes to a FILE, never to our own stderr. A leaked peer
	// holding the inherited go-test output pipe blocks the `go test` tool
	// forever after a timeout panic, and SIGQUIT goroutine dumps of a wedged
	// peer need a destination that survives the test binary's death.
	stderrPath := env["LOG_FILE"]
	if stderrPath == "" {
		stderrPath = filepath.Join(t.TempDir(), "peer.log")
	}
	if f, ferr := os.Create(stderrPath + ".stderr"); ferr == nil {
		cmd.Stderr = f
		t.Cleanup(func() { _ = f.Close() })
	}

	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)

	stdoutPipe, err := cmd.StdoutPipe()
	require.NoError(t, err)

	require.NoError(t, cmd.Start())

	scanner := bufio.NewScanner(stdoutPipe)
	// Allow large response lines (e.g. hex-encoded read_at blocks) — the
	// default 64 KiB token limit is too small for multi-KiB reads.
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	peer := &testPeer{
		cmd:    cmd,
		stdin:  stdin,
		stdout: scanner,
	}

	// Wait for READY
	done := make(chan string, 1)
	go func() {
		if peer.stdout.Scan() {
			done <- peer.stdout.Text()
		} else {
			done <- "ERR:no output"
		}
	}()

	select {
	case line := <-done:
		require.Equal(t, "READY", line, "testpeer should print READY on startup")
	case <-time.After(30 * time.Second):
		cmd.Process.Kill()
		t.Fatal("timeout waiting for testpeer READY")
	}

	return peer
}

// TestFUSEtoFUSE tests two FUSE-enabled peers in separate processes.
// Each peer runs in its own process with its own FUSE mount, communicating
// through a shared mock relay. This tests the path that in-process tests
// cannot: both sides using FUSE simultaneously.
func TestFUSEtoFUSE(t *testing.T) {
	skipIfNoFUSE(t)

	binary := getTestPeerBinary(t)

	// Start mock relay (real HTTP server, accessible from subprocesses).
	relay := NewMockRelay()
	defer relay.Close()

	// Allocate ports (different range from in-process tests to avoid collisions).
	aliceIn := getFreePortInRange(t, 26700, 26749)
	aliceOut := getFreePortInRange(t, 26750, 26799)
	bobIn := getFreePortInRange(t, 26800, 26849)
	bobOut := getFreePortInRange(t, 26850, 26899)

	// Create temp directories.
	aliceMount := t.TempDir()
	aliceSave := t.TempDir()
	bobMount := t.TempDir()
	bobSave := t.TempDir()

	aliceLog := filepath.Join(t.TempDir(), "alice.log")
	bobLog := filepath.Join(t.TempDir(), "bob.log")

	// Spawn Alice (FUSE).
	alice := spawnPeer(t, binary, map[string]string{
		"RELAY_URL":     relay.URL(),
		"INBOUND_PORT":  fmt.Sprintf("%d", aliceIn),
		"OUTBOUND_PORT": fmt.Sprintf("%d", aliceOut),
		"MOUNT_DIR":     aliceMount,
		"SAVE_DIR":      aliceSave,
		"USE_FUSE":      "1",
		"LOG_FILE":      aliceLog,
	})

	// Spawn Bob (FUSE).
	bob := spawnPeer(t, binary, map[string]string{
		"RELAY_URL":     relay.URL(),
		"INBOUND_PORT":  fmt.Sprintf("%d", bobIn),
		"OUTBOUND_PORT": fmt.Sprintf("%d", bobOut),
		"MOUNT_DIR":     bobMount,
		"SAVE_DIR":      bobSave,
		"USE_FUSE":      "1",
		"LOG_FILE":      bobLog,
	})
	// The peers' files show in the share folder of each volume.
	aliceMount, bobMount = filesystem.SharePath(aliceMount), filesystem.SharePath(bobMount)

	// Cleanup: quit both peers, force unmount, kill processes.
	t.Cleanup(func() {
		for _, p := range []*testPeer{alice, bob} {
			fmt.Fprintln(p.stdin, "quit")
			done := make(chan error, 1)
			go func() { done <- p.cmd.Wait() }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				p.cmd.Process.Kill()
				<-done
			}
		}
		for _, dir := range []string{aliceMount, bobMount} {
			if runtime.GOOS == "linux" {
				exec.Command("fusermount", "-u", dir).Run()
			} else {
				exec.Command("/sbin/umount", "-f", dir).Run()
			}
			waitForUnmount(dir, 5*time.Second)
			os.RemoveAll(dir)
		}
	})

	require := require.New(t)

	// Exchange fingerprints.
	aliceFP := alice.send(t, "fingerprint", 5*time.Second)
	require.True(strings.HasPrefix(aliceFP, "FP:"), "expected FP: prefix, got: %s", aliceFP)
	aliceFP = strings.TrimPrefix(aliceFP, "FP:")

	bobFP := bob.send(t, "fingerprint", 5*time.Second)
	require.True(strings.HasPrefix(bobFP, "FP:"), "expected FP: prefix, got: %s", bobFP)
	bobFP = strings.TrimPrefix(bobFP, "FP:")

	t.Logf("Alice FP: %s...", aliceFP[:16])
	t.Logf("Bob   FP: %s...", bobFP[:16])

	resp := alice.send(t, "register "+bobFP, 5*time.Second)
	require.Equal("OK", resp, "Alice register peer")

	resp = bob.send(t, "register "+aliceFP, 5*time.Second)
	require.Equal("OK", resp, "Bob register peer")

	// Connect: Alice creates room, Bob joins (concurrently).
	aliceConn := alice.sendAsync(t, "create")

	// Wait for Alice to register on relay before Bob joins.
	WaitForCondition(t, 10*time.Second, 100*time.Millisecond, func() bool {
		return relay.EntryCount() > 0
	}, "waiting for Alice to register on relay")

	bobConn := bob.sendAsync(t, "join")

	select {
	case resp := <-aliceConn:
		require.Equal("CONNECTED", resp, "Alice create room")
	case <-time.After(30 * time.Second):
		t.Fatal("timeout: Alice create room")
	}

	select {
	case resp := <-bobConn:
		require.Equal("CONNECTED", resp, "Bob join room")
	case <-time.After(30 * time.Second):
		t.Fatal("timeout: Bob join room")
	}

	t.Log("Both peers connected via FUSE")

	// Wait for FUSE mounts to be ready.
	waitForFUSEMount(t, aliceMount, 15*time.Second)
	waitForFUSEMount(t, bobMount, 15*time.Second)
	t.Log("Both FUSE mounts ready")

	t.Run("WriteOnAlice_ReadOnBob", func(t *testing.T) {
		// Alice writes a file to her FUSE mount.
		resp := alice.send(t, "write_file hello.txt Hello from Alice FUSE", 10*time.Second)
		require.Equal("OK", resp, "Alice write_file")

		// Bob should see the file on his FUSE mount.
		resp = bob.send(t, "wait_file hello.txt 15", 20*time.Second)
		require.Equal("OK", resp, "Bob wait_file")

		// Bob reads the file from his FUSE mount.
		resp = bob.send(t, "read_file hello.txt", 10*time.Second)
		require.True(strings.HasPrefix(resp, "DATA:"), "expected DATA: prefix, got: %s", resp)
		// Format: DATA:<len>:<content>
		parts := strings.SplitN(resp, ":", 3)
		require.Len(parts, 3)
		require.Equal("Hello from Alice FUSE", parts[2])
	})

	t.Run("WriteOnBob_ReadOnAlice", func(t *testing.T) {
		// Bob writes a file to his FUSE mount.
		resp := bob.send(t, "write_file world.txt Hello from Bob FUSE", 10*time.Second)
		require.Equal("OK", resp, "Bob write_file")

		// Alice should see the file on her FUSE mount.
		resp = alice.send(t, "wait_file world.txt 15", 20*time.Second)
		require.Equal("OK", resp, "Alice wait_file")

		// Alice reads the file from her FUSE mount.
		resp = alice.send(t, "read_file world.txt", 10*time.Second)
		require.True(strings.HasPrefix(resp, "DATA:"), "expected DATA: prefix, got: %s", resp)
		parts := strings.SplitN(resp, ":", 3)
		require.Len(parts, 3)
		require.Equal("Hello from Bob FUSE", parts[2])
	})

	t.Run("BidirectionalSync", func(t *testing.T) {
		// Both peers write files simultaneously.
		resp := alice.send(t, "write_file alice_bidi.txt AliceData", 10*time.Second)
		require.Equal("OK", resp)

		resp = bob.send(t, "write_file bob_bidi.txt BobData", 10*time.Second)
		require.Equal("OK", resp)

		// Each peer should see the other's file.
		resp = bob.send(t, "wait_file alice_bidi.txt 15", 20*time.Second)
		require.Equal("OK", resp, "Bob should see Alice's file")

		resp = alice.send(t, "wait_file bob_bidi.txt 15", 20*time.Second)
		require.Equal("OK", resp, "Alice should see Bob's file")

		// Verify content.
		resp = bob.send(t, "read_file alice_bidi.txt", 10*time.Second)
		parts := strings.SplitN(resp, ":", 3)
		require.Len(parts, 3)
		require.Equal("AliceData", parts[2])

		resp = alice.send(t, "read_file bob_bidi.txt", 10*time.Second)
		parts = strings.SplitN(resp, ":", 3)
		require.Len(parts, 3)
		require.Equal("BobData", parts[2])
	})
}

// TestFUSEtoFUSE_ReaddirNoPhantoms is the E2E regression test for issue #63.
// Alice creates a nested directory structure on her FUSE mount. Bob's FUSE
// mount must show directory names at the correct hierarchy level — never raw
// file basenames from deeper levels (phantoms).
func TestFUSEtoFUSE_ReaddirNoPhantoms(t *testing.T) {
	t.Skip("Flaky: timing-dependent readdir race — tracked in #117")
	skipIfNoFUSE(t)

	binary := getTestPeerBinary(t)

	relay := NewMockRelay()
	defer relay.Close()

	aliceIn := getFreePortInRange(t, 26700, 26749)
	aliceOut := getFreePortInRange(t, 26750, 26799)
	bobIn := getFreePortInRange(t, 26800, 26849)
	bobOut := getFreePortInRange(t, 26850, 26899)

	aliceMount := t.TempDir()
	aliceSave := t.TempDir()
	bobMount := t.TempDir()
	bobSave := t.TempDir()
	aliceLog := filepath.Join(t.TempDir(), "alice.log")
	bobLog := filepath.Join(t.TempDir(), "bob.log")

	alice := spawnPeer(t, binary, map[string]string{
		"RELAY_URL":     relay.URL(),
		"INBOUND_PORT":  fmt.Sprintf("%d", aliceIn),
		"OUTBOUND_PORT": fmt.Sprintf("%d", aliceOut),
		"MOUNT_DIR":     aliceMount,
		"SAVE_DIR":      aliceSave,
		"USE_FUSE":      "1",
		"LOG_FILE":      aliceLog,
	})

	bob := spawnPeer(t, binary, map[string]string{
		"RELAY_URL":     relay.URL(),
		"INBOUND_PORT":  fmt.Sprintf("%d", bobIn),
		"OUTBOUND_PORT": fmt.Sprintf("%d", bobOut),
		"MOUNT_DIR":     bobMount,
		"SAVE_DIR":      bobSave,
		"USE_FUSE":      "1",
		"LOG_FILE":      bobLog,
	})
	// The peers' files show in the share folder of each volume.
	aliceMount, bobMount = filesystem.SharePath(aliceMount), filesystem.SharePath(bobMount)

	t.Cleanup(func() {
		for _, p := range []*testPeer{alice, bob} {
			fmt.Fprintln(p.stdin, "quit")
			done := make(chan error, 1)
			go func() { done <- p.cmd.Wait() }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				p.cmd.Process.Kill()
				<-done
			}
		}
		for _, dir := range []string{aliceMount, bobMount} {
			if runtime.GOOS == "linux" {
				exec.Command("fusermount", "-u", dir).Run()
			} else {
				exec.Command("/sbin/umount", "-f", dir).Run()
			}
			waitForUnmount(dir, 5*time.Second)
			os.RemoveAll(dir)
		}
	})

	require := require.New(t)

	aliceFP := alice.send(t, "fingerprint", 5*time.Second)
	require.True(strings.HasPrefix(aliceFP, "FP:"))
	aliceFP = strings.TrimPrefix(aliceFP, "FP:")

	bobFP := bob.send(t, "fingerprint", 5*time.Second)
	require.True(strings.HasPrefix(bobFP, "FP:"))
	bobFP = strings.TrimPrefix(bobFP, "FP:")

	require.Equal("OK", alice.send(t, "register "+bobFP, 5*time.Second))
	require.Equal("OK", bob.send(t, "register "+aliceFP, 5*time.Second))

	aliceConn := alice.sendAsync(t, "create")
	WaitForCondition(t, 10*time.Second, 100*time.Millisecond, func() bool {
		return relay.EntryCount() > 0
	}, "waiting for Alice to register on relay")
	bobConn := bob.sendAsync(t, "join")

	select {
	case resp := <-aliceConn:
		require.Equal("CONNECTED", resp)
	case <-time.After(30 * time.Second):
		t.Fatal("timeout: Alice create room")
	}
	select {
	case resp := <-bobConn:
		require.Equal("CONNECTED", resp)
	case <-time.After(30 * time.Second):
		t.Fatal("timeout: Bob join room")
	}

	waitForFUSEMount(t, aliceMount, 15*time.Second)
	waitForFUSEMount(t, bobMount, 15*time.Second)
	t.Log("Both FUSE mounts ready")

	// Alice creates the nested directory structure from the bug report.
	require.Equal("OK", alice.send(t, "mkdir_p test_repo/Documentation", 5*time.Second))
	require.Equal("OK", alice.send(t, "write_file test_repo/Documentation/git.adoc git reference doc", 10*time.Second))
	require.Equal("OK", alice.send(t, "write_file test_repo/README.md readme content", 10*time.Second))
	require.Equal("OK", alice.send(t, "write_file top.txt top level file", 10*time.Second))

	// Wait until Bob can see the deepest file via FUSE stat — proves propagation is complete.
	resp := bob.send(t, "wait_file test_repo/Documentation/git.adoc 20", 25*time.Second)
	require.Equal("OK", resp, "Bob should see nested file via FUSE")

	// List Bob's root — must NOT contain phantom basenames from nested paths.
	rootEntries := listDir(t, bob, "/", 10*time.Second)
	t.Logf("Bob root entries: %v", rootEntries)
	require.NotContains(rootEntries, "git.adoc", "phantom: deep file basename must not appear at root")
	require.NotContains(rootEntries, "README.md", "phantom: nested file basename must not appear at root")
	require.Contains(rootEntries, "test_repo", "directory entry must appear at root")
	require.Contains(rootEntries, "top.txt", "direct file must appear at root")

	// List test_repo/ — must contain Documentation/ and README.md, not git.adoc.
	repoEntries := listDir(t, bob, "test_repo", 10*time.Second)
	t.Logf("Bob test_repo entries: %v", repoEntries)
	require.NotContains(repoEntries, "git.adoc", "phantom: deep file must not appear at test_repo level")
	require.Contains(repoEntries, "Documentation", "subdir must appear at test_repo level")
	require.Contains(repoEntries, "README.md", "direct file must appear at test_repo level")

	// List test_repo/Documentation/ — must contain git.adoc at its correct depth.
	docEntries := listDir(t, bob, "test_repo/Documentation", 10*time.Second)
	t.Logf("Bob test_repo/Documentation entries: %v", docEntries)
	require.Contains(docEntries, "git.adoc", "file must appear at its correct depth")
}

// listDir sends a list_dir command to a testPeer and returns the entry names
// (ENTRY: prefix stripped, terminal END line excluded).
func listDir(t *testing.T, p *testPeer, path string, timeout time.Duration) []string {
	t.Helper()
	raw := p.sendMultiLine(t, "list_dir "+path, "END", timeout)
	var entries []string
	for _, line := range raw {
		if strings.HasPrefix(line, "ENTRY:") {
			entries = append(entries, strings.TrimPrefix(line, "ENTRY:"))
		}
	}
	return entries
}
