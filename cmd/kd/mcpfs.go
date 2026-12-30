// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: kd mcpfs writes an MCP server out as a folder of files and answers the calls
// ABOUTME: that arrive in it as files. Experimental. The engine is asked only for the Teleport folder.

package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/mailbox"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/argv"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/call"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/catalog"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/client"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/export"
	"github.com/KeibiSoft/KeibiDrop/internal/seam"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
)

const mcpfsHelp = `kd mcpfs - an MCP server as a folder of files (experimental)

One machine writes an MCP (Model Context Protocol) server out as files and
answers the calls. Any machine that sees the folder reads the files and calls
the tools. In the Teleport folder, that is your friend's machine or your own
other machine.

  kd mcpfs mount SERVER DIR [-- PROGRAM ARG...]
      Write SERVER into DIR on this machine and answer calls until Ctrl-C.
      SERVER is an http(s) address, or stdio:// with the program after --.
      Each tool is also a script: DIR/tools/NAME --parameter value

  kd mcpfs share NAME SERVER [--tools all|A,B] [--read-any] [-- PROGRAM ARG...]
      The same, into the Teleport folder, for the machines you are connected
      to. They see the files. They can call only the tools you list with
      --tools, and read only the resources the server lists (--read-any lifts
      that). No script is written: nothing in a shared folder is ever run.

  kd mcpfs call TARGET [--parameter VALUE ...] | '{"json": "object"}' | -
      Call one tool. TARGET is the path of its tools/NAME.json file, or
      DEVICE/SERVER/TOOL for a server in the Teleport folder. --help prints
      the tool's parameters, --pretty indents JSON output.

  kd mcpfs read TARGET ADDRESS     Read one resource by its address (uri).
  kd mcpfs ls [DIR]                The servers in the Teleport folder, or in DIR.
  kd mcpfs search TEXT [DIR]       Tools, resources and skills that name TEXT.

Options of mount and share:
  --bearer-env VAR   Send the token in the environment variable VAR to an
                     http(s) server. A token never goes out over plain http.
  --keep             Leave the files in place at the end.
  --dir DIR          share: write here instead of the Teleport folder.

The layout (tools/, resources/, skills/) follows OpenAI's mcpfs demo. This is
KeibiDrop's own implementation; it needs no mount of its own and no bash.
`

// mcpfsFail is an error with the exit code the kd table gives it.
type mcpfsFail struct {
	exit int
	msg  string
}

func (e *mcpfsFail) Error() string { return e.msg }

func mcpfsErr(exit int, format string, a ...any) error {
	return &mcpfsFail{exit: exit, msg: fmt.Sprintf(format, a...)}
}

// runMcpfs runs `kd mcpfs ...` and returns the exit code.
func runMcpfs(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		_, _ = io.WriteString(stdout, mcpfsHelp)
		return exitOK
	}
	var err error
	switch args[0] {
	case "mount":
		err = mcpfsMount(args[1:], stderr)
	case "share":
		err = mcpfsShare(args[1:], stderr)
	case "call":
		err = mcpfsCall(args[1:], false, stdin, stdout, stderr)
	case "invoke": // what a tool's own script runs
		err = mcpfsCall(args[1:], true, stdin, stdout, stderr)
	case "read":
		err = mcpfsRead(args[1:], stdout)
	case "ls":
		err = mcpfsList(args[1:], stdout)
	case "search":
		err = mcpfsSearch(args[1:], stdout)
	default:
		err = mcpfsErr(exitUnsupported, "unknown command %q (kd mcpfs help)", args[0])
	}
	if err == nil {
		return exitOK
	}
	fmt.Fprintf(stderr, "kd mcpfs: %v\n", err)
	var fail *mcpfsFail
	if errors.As(err, &fail) {
		return fail.exit
	}
	return exitInternal
}

// mcpfsServing is what mount and share have in common.
type mcpfsServing struct {
	spec    client.Spec
	tools   string // "" for none, "all", or names with commas
	readAny bool
	keep    bool
	dir     string
	rest    []string // the words that are not options
}

// mcpfsServeArgs reads the options of mount and share.
func mcpfsServeArgs(args []string) (mcpfsServing, error) {
	var s mcpfsServing
	need := func(i int, opt string) (string, error) {
		if i+1 >= len(args) {
			return "", mcpfsErr(exitInvalidArgument, "%s needs a value", opt)
		}
		return args[i+1], nil
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		var err error
		switch a {
		case "--":
			s.spec.Command = args[i+1:]
			return s, nil
		case "--bearer-env":
			s.spec.BearerEnv, err = need(i, a)
			i++
		case "--tools":
			s.tools, err = need(i, a)
			i++
		case "--dir":
			s.dir, err = need(i, a)
			i++
		case "--read-any":
			s.readAny = true
		case "--keep":
			s.keep = true
		default:
			if strings.HasPrefix(a, "--") {
				return s, mcpfsErr(exitInvalidArgument, "unknown option %s", a)
			}
			s.rest = append(s.rest, a)
		}
		if err != nil {
			return s, err
		}
	}
	return s, nil
}

// server sets the address or the program of the spec from the SERVER word.
func (s *mcpfsServing) server(word string) error {
	if word == "stdio" || strings.HasPrefix(word, "stdio:") {
		if len(s.spec.Command) == 0 {
			return mcpfsErr(exitInvalidArgument, "a stdio server needs its program after --")
		}
		if os.Getenv("SNAP") != "" {
			// A strictly confined snap does not see the programs of the machine.
			return mcpfsErr(exitUnsupported, "the snap cannot run a server program: give an http(s) server, or use the .deb, the AppImage or the Homebrew build")
		}
		return nil
	}
	if len(s.spec.Command) > 0 {
		return mcpfsErr(exitInvalidArgument, "a program after -- goes with stdio://, not with %s", word)
	}
	s.spec.URL = word
	return nil
}

func mcpfsMount(args []string, stderr io.Writer) error {
	s, err := mcpfsServeArgs(args)
	if err != nil {
		return err
	}
	if len(s.rest) != 2 || s.dir != "" || s.tools != "" || s.readAny {
		return mcpfsErr(exitInvalidArgument, "usage: kd mcpfs mount SERVER DIR [--bearer-env VAR] [--keep] [-- PROGRAM ARG...]")
	}
	if err := s.server(s.rest[0]); err != nil {
		return err
	}
	root, err := filepath.Abs(s.rest[1])
	if err != nil {
		return err
	}
	// A folder inside the Teleport folder is one the friend sees: mount would
	// put every tool and its runnable script there, past share's list of tools
	// and its rule that nothing in a shared folder is run.
	if inside, share := mcpfsInsideTeleport(root); inside {
		return mcpfsErr(exitInvalidArgument, "%s is inside the Teleport folder (%s), which your friend sees, and mount puts every tool there with a script that runs it. Share chosen tools with kd mcpfs share NAME SERVER --tools A,B, or mount a folder outside Teleport", root, share)
	}
	driver, err := os.Executable()
	if err != nil {
		return fmt.Errorf("cannot find this program's own path for the tool scripts: %w", err)
	}
	// A folder on this machine, for this machine: every tool and every read.
	all := func(string) bool { return true }
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return mcpfsServe(ctx, root, filepath.Base(root), driver, s, all, all, stderr)
}

func mcpfsShare(args []string, stderr io.Writer) error {
	s, err := mcpfsServeArgs(args)
	if err != nil {
		return err
	}
	if len(s.rest) != 2 {
		return mcpfsErr(exitInvalidArgument, "usage: kd mcpfs share NAME SERVER [--tools all|A,B] [--read-any] [--bearer-env VAR] [--keep] [--dir DIR] [-- PROGRAM ARG...]")
	}
	name := s.rest[0]
	if !mailbox.ValidName(name) {
		return mcpfsErr(exitInvalidArgument, "bad name %q: use letters, digits, '.', '-' and '_'", name)
	}
	if err := s.server(s.rest[1]); err != nil {
		return err
	}
	root := s.dir
	if root == "" {
		share, err := mcpfsTeleport()
		if err != nil {
			return err
		}
		root = filepath.Join(share, "mcp", mcpfsDevice(), name)
	}
	if root, err = filepath.Abs(root); err != nil {
		return err
	}
	if s.dir == "" && !s.keep {
		// The device's folder goes with its last server. Remove takes an
		// empty folder only, so another server of this device keeps it.
		defer func() { _ = os.Remove(filepath.Dir(root)) }()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return mcpfsServe(ctx, root, name, "", s, mcpfsAllow(s.tools), nil, stderr)
}

// mcpfsAllow reads the --tools list: nothing shares no tool.
func mcpfsAllow(list string) func(string) bool {
	switch list {
	case "", "none":
		return nil
	case "all":
		return func(string) bool { return true }
	}
	names := strings.Split(list, ",")
	return func(tool string) bool { return slices.Contains(names, tool) }
}

// mcpfsState is the folder, private to this machine, that holds the markers
// and the call log of one exported folder.
func mcpfsState(root string) string {
	sum := sha256.Sum256([]byte(root))
	return filepath.Join(config.ConfigDir(), "mcpfs", hex.EncodeToString(sum[:8]))
}

// mcpfsServe connects to the server, writes the folder and answers its calls
// until ctx ends. It writes one line on stderr when the folder is ready.
func mcpfsServe(ctx context.Context, root, label, driver string, s mcpfsServing, allow, allowRead func(string) bool, stderr io.Writer) error {
	c, err := client.Dial(ctx, s.spec, client.Options{Name: "keibidrop-mcpfs", Version: common.Version, Stderr: stderr})
	if err != nil {
		return fmt.Errorf("cannot reach the server: %w", err)
	}
	defer c.Close()
	cat, err := catalog.Discover(ctx, c, catalog.Limits{})
	if err != nil {
		return err
	}
	// A share lists only the tools a friend may call: the names and schemas of
	// the others stay on this machine. mount (a driver) lists every tool.
	listed := cat
	if driver == "" {
		shared := *cat
		shared.Tools = nil
		for _, t := range cat.Tools {
			if allow != nil && allow(t.Name) {
				shared.Tools = append(shared.Tools, t)
			}
		}
		listed = &shared
	}
	folder, err := export.Write(ctx, root, listed, c, export.Options{Label: label, Driver: driver})
	if err != nil {
		return err
	}
	if !s.keep {
		defer export.Remove(root, folder.Files)
	}
	if allowRead == nil && !s.readAny {
		// A friend may read what the server lists, and nothing else.
		listed := map[string]bool{}
		for _, r := range cat.Resources {
			listed[r.URI] = true
		}
		allowRead = func(uri string) bool { return listed[uri] }
	} else if allowRead == nil {
		allowRead = func(string) bool { return true }
	}

	state := mcpfsState(root)
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	logFile, err := os.OpenFile(filepath.Join(state, "calls.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()

	shared := "no tool is shared (--tools)"
	if allow != nil {
		shared = "tools shared: " + s.tools
		if driver != "" {
			shared = "every tool can be called"
		}
	}
	fmt.Fprintf(stderr, "kd mcpfs: %s is at %s: %d tools, %d resources, %d skills; %s. Ctrl-C ends it.\n",
		label, root, len(cat.Tools), len(cat.Resources), len(cat.Skills), shared)

	owner := &call.Owner{
		Root: root, State: state, Catalog: cat, Backend: c,
		Allow: allow, AllowRead: allowRead, Log: logFile, Parallel: 4, Pace: mcpfsOwnerPace.Load(),
	}
	return owner.Serve(ctx)
}

// mcpfsEngine sends the running engine one command and returns its data. A
// test replaces it.
var mcpfsEngine = seam.New(func(command string, args ...string) (json.RawMessage, error) {
	sock, err := socketPath()
	if err != nil {
		return nil, err
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return nil, mcpfsErr(exitNotConnected, "KeibiDrop is not running (kd start)")
	}
	defer conn.Close()
	b, _ := json.Marshal(Request{Command: command, Args: args})
	if _, err := fmt.Fprintf(conn, "%s\n", b); err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	if !sc.Scan() {
		return nil, mcpfsErr(exitInternal, "KeibiDrop did not answer")
	}
	var resp Response
	if json.Unmarshal(sc.Bytes(), &resp) != nil || !resp.OK {
		return nil, mcpfsErr(exitInternal, "KeibiDrop did not answer %s", command)
	}
	return resp.Data, nil
})

// mcpfsTeleport asks the engine for the Teleport folder.
func mcpfsTeleport() (string, error) {
	data, err := mcpfsEngine.Load()("mount-info")
	var fail *mcpfsFail
	if errors.As(err, &fail) && fail.exit == exitNotConnected {
		return "", mcpfsErr(exitNotConnected, "%s, so there is no Teleport folder; --dir names a folder", fail.msg)
	}
	if err != nil {
		return "", err
	}
	var info struct {
		SharePath string `json:"share_path"`
		Ready     bool   `json:"ready"`
	}
	if json.Unmarshal(data, &info) != nil {
		return "", mcpfsErr(exitInternal, "KeibiDrop did not say where the Teleport folder is")
	}
	if info.SharePath == "" || !info.Ready {
		return "", mcpfsErr(exitNotConnected, "the Teleport folder is not open: connect to a friend with Teleport on, or use --dir")
	}
	return info.SharePath, nil
}

// mcpfsInsideTeleport reports whether dir is the Teleport folder or a folder
// under it, and the Teleport folder. With no answer from the engine there is no
// Teleport folder: the engine owns the mount.
func mcpfsInsideTeleport(dir string) (bool, string) {
	data, err := mcpfsEngine.Load()("mount-info")
	if err != nil {
		return false, ""
	}
	var info struct {
		SharePath string `json:"share_path"`
	}
	if json.Unmarshal(data, &info) != nil || info.SharePath == "" {
		return false, ""
	}
	share, under := realPathOf(info.SharePath), realPathOf(dir)
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		// Their disks ignore letter case by default: one folder, two spellings.
		share, under = strings.ToLower(share), strings.ToLower(under)
	}
	rel, err := filepath.Rel(share, under)
	if err != nil {
		return false, info.SharePath
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))), info.SharePath
}

// realPathOf resolves the links in the part of p that exists (on macOS /tmp is
// /private/tmp) and keeps the rest, which mount is about to make.
func realPathOf(p string) string {
	p = filepath.Clean(p)
	var rest []string
	for cur := p; ; cur = filepath.Dir(cur) {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(rest) - 1; i >= 0; i-- {
				real = filepath.Join(real, rest[i])
			}
			return real
		}
		if filepath.Dir(cur) == cur {
			return p
		}
		rest = append(rest, filepath.Base(cur))
	}
}

// mcpfsDevice is the name this device has in a folder a friend sees: its
// folder under mcp/, and the sender in the id of each call. It is the name
// friends already see (kd set-name) when there is one. The machine's own name
// is the fallback: on many machines it holds the owner's name, which nobody
// chose to show.
func mcpfsDevice() string {
	var info struct {
		Name string `json:"name"`
	}
	if data, err := mcpfsEngine.Load()("show", "all"); err == nil && json.Unmarshal(data, &info) == nil {
		if label := mcpfsLabel(info.Name); label != "" {
			return label
		}
	}
	return mailbox.HostName()
}

// mcpfsLabel writes a display name as a folder name: what is outside the name
// alphabet becomes '-'. It is "" when nothing of the name is left.
func mcpfsLabel(name string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(name) {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	label := strings.Trim(b.String(), "-.")
	if !mailbox.ValidName(label) || !strings.ContainsFunc(label, func(r rune) bool { return r != '-' && r != '.' && r != '_' }) {
		return ""
	}
	return label
}

// mcpfsTool finds the folder and the tool a TARGET names: the path of a tool
// file (its .json, its script or its .cmd), or DEVICE/SERVER/TOOL in the
// Teleport folder.
func mcpfsTool(target string) (root string, tool catalog.Tool, err error) {
	path := target
	for _, ext := range []string{".json", ".cmd"} {
		path = strings.TrimSuffix(path, ext)
	}
	def := path + ".json"
	if _, statErr := os.Stat(def); statErr != nil {
		parts := strings.Split(filepath.ToSlash(target), "/")
		if len(parts) != 3 {
			return "", tool, mcpfsErr(exitNotFound, "no tool file at %s", target)
		}
		share, err := mcpfsTeleport()
		if err != nil {
			return "", tool, err
		}
		root = filepath.Join(share, "mcp", parts[0], parts[1])
		cat, err := export.Load(root)
		if err != nil {
			return "", tool, mcpfsErr(exitNotFound, "no shared server %s/%s in the Teleport folder", parts[0], parts[1])
		}
		t, found := cat.FindTool(parts[2])
		if !found {
			return "", tool, mcpfsErr(exitNotFound, "the server %s/%s has no tool %s", parts[0], parts[1], parts[2])
		}
		return root, t, nil
	}
	// The tool file may be one a friend's machine wrote: read it with a bound.
	data, err := export.ReadCapped(def, 16<<20)
	if err != nil {
		return "", tool, err
	}
	if err := json.Unmarshal(data, &tool); err != nil || tool.Name == "" {
		return "", tool, mcpfsErr(exitInvalidArgument, "%s is not a tool file", def)
	}
	abs, err := filepath.Abs(def)
	if err != nil {
		return "", tool, err
	}
	return filepath.Dir(filepath.Dir(abs)), tool, nil
}

// isTerminal says whether a stream of this program is a terminal.
func isTerminal(stream any) bool {
	f, ok := stream.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// mcpfsWait is how long a caller waits for an answer: a little over the
// owner's own bound on one call.
const mcpfsWait = 130 * time.Second

// mcpfsPace is how often a caller looks for its answer, and mcpfsOwnerPace
// how often the serving side looks for a request. A test replaces them.
var (
	mcpfsPace      = seam.New(call.Pace{})
	mcpfsOwnerPace = seam.New(call.Pace{})
)

// mcpfsSend sends one request and turns what did not work into an error.
func mcpfsSend(root string, req call.Request) (*call.Result, error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, mcpfsWait)
	defer cancel()
	req.From = mcpfsDevice()
	res, err := call.Send(ctx, root, req, mcpfsPace.Load())
	switch {
	case errors.Is(err, call.ErrNoAnswer):
		return nil, mcpfsErr(exitTimeout, "%v", err)
	case err != nil:
		return nil, err
	}
	switch res.Status {
	case call.StatusOK:
		return res, nil
	case call.StatusRefused:
		return nil, mcpfsErr(exitRefused, "%s", res.Message)
	default:
		return nil, mcpfsErr(exitInternal, "%s", res.Message)
	}
}

// mcpfsCall calls one tool. script is true when the tool's own script ran it:
// the usage then names the script, as the person typed it.
func mcpfsCall(args []string, script bool, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return mcpfsErr(exitInvalidArgument, "usage: kd mcpfs call TARGET [--parameter VALUE ...] (kd mcpfs help)")
	}
	root, tool, err := mcpfsTool(args[0])
	if err != nil {
		return err
	}
	parsed, err := argv.Parse(tool.InputSchema, args[1:], stdin, isTerminal(stdin), stderr)
	var bad *argv.UsageError
	if errors.As(err, &bad) {
		return mcpfsErr(exitInvalidArgument, "%s Run it with --help for usage.", bad.Msg)
	}
	if err != nil {
		return err
	}
	if parsed.Help {
		as := "kd mcpfs call " + args[0]
		if script {
			as = args[0]
		}
		_, _ = io.WriteString(stdout, argv.Help(tool, as))
		return nil
	}
	// What cannot be right is not sent: the owner makes the same check on what arrives.
	if err := call.Check(tool.InputSchema, parsed.Arguments); err != nil {
		return mcpfsErr(exitInvalidArgument, "%v. Run it with --help for usage.", err)
	}
	res, err := mcpfsSend(root, call.Request{Tool: tool.Name, Arguments: parsed.Arguments})
	if err != nil {
		return err
	}
	out, failed, err := argv.Render(res.Tool, parsed.Pretty)
	if err != nil {
		return err
	}
	_, _ = stdout.Write(out)
	// A pipe gets the tool's bytes as they are. A person at a terminal gets a line end.
	if len(out) > 0 && out[len(out)-1] != '\n' && isTerminal(stdout) {
		_, _ = io.WriteString(stdout, "\n")
	}
	if failed {
		return mcpfsErr(exitInternal, "the tool reported an error")
	}
	return nil
}

// mcpfsRoot finds the folder a TARGET names: a folder with a catalog, or
// DEVICE/SERVER in the Teleport folder.
func mcpfsRoot(target string) (string, error) {
	if _, err := os.Stat(filepath.Join(target, export.Catalog)); err == nil {
		return filepath.Abs(target)
	}
	parts := strings.Split(filepath.ToSlash(target), "/")
	if len(parts) != 2 {
		return "", mcpfsErr(exitNotFound, "no server folder at %s", target)
	}
	share, err := mcpfsTeleport()
	if err != nil {
		return "", err
	}
	root := filepath.Join(share, "mcp", parts[0], parts[1])
	if _, err := os.Stat(filepath.Join(root, export.Catalog)); err != nil {
		return "", mcpfsErr(exitNotFound, "no shared server %s in the Teleport folder", target)
	}
	return root, nil
}

func mcpfsRead(args []string, stdout io.Writer) error {
	if len(args) != 2 {
		return mcpfsErr(exitInvalidArgument, "usage: kd mcpfs read TARGET ADDRESS")
	}
	root, err := mcpfsRoot(args[0])
	if err != nil {
		return err
	}
	res, err := mcpfsSend(root, call.Request{Read: args[1]})
	if err != nil {
		return err
	}
	if len(res.Parts) == 1 {
		p := res.Parts[0]
		if p.IsBlob {
			_, err = stdout.Write(p.Blob)
		} else {
			_, err = io.WriteString(stdout, p.Text)
		}
		return err
	}
	out, err := json.Marshal(res.Parts)
	if err != nil {
		return err
	}
	_, err = stdout.Write(append(out, '\n'))
	return err
}

// mcpfsFolders lists the server folders under dir: dir itself when it holds a
// catalog, else every DEVICE/SERVER below it.
func mcpfsFolders(dir string) []string {
	if _, err := os.Stat(filepath.Join(dir, export.Catalog)); err == nil {
		return []string{dir}
	}
	found, _ := filepath.Glob(filepath.Join(dir, "*", "*", export.Catalog))
	sort.Strings(found)
	out := make([]string, 0, len(found))
	for _, f := range found {
		out = append(out, filepath.Dir(f))
	}
	return out
}

// mcpfsDir is the folder ls and search look in: the one named, or the mcp
// folder of the Teleport folder.
func mcpfsDir(args []string) (string, error) {
	if len(args) > 0 {
		return args[0], nil
	}
	share, err := mcpfsTeleport()
	if err != nil {
		return "", err
	}
	return filepath.Join(share, "mcp"), nil
}

func mcpfsList(args []string, stdout io.Writer) error {
	if len(args) > 1 {
		return mcpfsErr(exitInvalidArgument, "usage: kd mcpfs ls [DIR]")
	}
	dir, err := mcpfsDir(args)
	if err != nil {
		return err
	}
	for _, root := range mcpfsFolders(dir) {
		cat, err := export.Load(root)
		if err != nil {
			continue
		}
		fmt.Fprintf(stdout, "%s\t%d tools\t%d resources\t%d skills\t%s\n",
			root, len(cat.Tools), len(cat.Resources), len(cat.Skills), cat.Server.Name)
	}
	return nil
}

func mcpfsSearch(args []string, stdout io.Writer) error {
	if len(args) < 1 || len(args) > 2 {
		return mcpfsErr(exitInvalidArgument, "usage: kd mcpfs search TEXT [DIR]")
	}
	needle := strings.ToLower(args[0])
	dir, err := mcpfsDir(args[1:])
	if err != nil {
		return err
	}
	has := func(texts ...string) bool {
		for _, t := range texts {
			if strings.Contains(strings.ToLower(t), needle) {
				return true
			}
		}
		return false
	}
	for _, root := range mcpfsFolders(dir) {
		cat, err := export.Load(root)
		if err != nil {
			continue
		}
		for _, t := range cat.Tools {
			if has(t.Name, t.Title, t.Description) {
				fmt.Fprintln(stdout, filepath.Join(root, export.Tools, t.File+".json"))
			}
		}
		for _, r := range cat.Resources {
			if has(r.URI, r.Name, r.Description) {
				fmt.Fprintln(stdout, filepath.Join(root, export.Resources, filepath.FromSlash(r.Path)))
			}
		}
		for _, sk := range cat.Skills {
			if has(sk.URI, sk.Name, sk.Description) && len(sk.Files) > 0 {
				fmt.Fprintln(stdout, filepath.Join(root, export.Skills, filepath.FromSlash(sk.Files[0].Path)))
			}
		}
	}
	return nil
}
