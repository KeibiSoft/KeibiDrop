# kdlink

kdlink lets AI coding sessions on different machines work together. Each machine is a peer, and
the peers exchange messages through a folder that KeibiDrop keeps the same on every machine.
KeibiDrop pairs the machines, reaches across networks, and encrypts every byte end to end with its
post-quantum session. kdlink needs no SSH, opens no port, and runs no command on another machine.

kdlink is one binary for macOS, Linux and Windows, with no dependencies. It includes an MCP (Model
Context Protocol) server.

## Install

kdlink ships with KeibiDrop: the macOS app, the Linux tarball, the .deb, the snap (as
`keibidrop.kdlink`), the Windows installer and the zip carry it next to `kd` and `kdmcp`, and each
release has it as a separate download. To build it from this repository:

```sh
make build-kdlink     # ./kdlink, or kdlink.exe on Windows: no cgo, one binary per platform
```

## Set up

First pair the two machines in KeibiDrop, with Teleport on, so each machine has the mount. Then,
on each machine, pick one folder inside the mount for kdlink and give the machine a name:

```sh
kdlink setup peer --shared ~/KeibiDrop/kdlink --name alice      # on the other machine: --name bob
kdlink check
```

`check` lists this peer and the other peers it finds in the folder. When it shows the other
machine, the link works:

```sh
kdlink send --to bob "subject" body.txt
kdlink wait 60 && kdlink read
```

## Commands

| Command | What it does |
|---|---|
| `setup peer --shared F [--name N]` | Makes this machine a peer. F is a folder inside the KeibiDrop mount; every peer uses its own view of the same folder. The name defaults to the host name. |
| `send [--to P] "subject" [file\|-]` | Sends a message to a peer. The body comes from a file, or from stdin with `-`. |
| `read` | Prints the new messages and moves them to `read/`, where the sender sees them. |
| `wait [seconds]` | Blocks until a message arrives, then prints its path. |
| `watch` | Prints one line for each new message and for each change of the warnings, until stopped. |
| `check` | Lists this peer, the other peers and their unread counts, then any warnings. |
| `ls` | Unread count, last messages read and sent. |
| `mcp [--install]` | Runs the MCP server on stdio. `--install` prints the client setup. |

With one other peer, `--to` can be left out. To give a peer a file, put the file in the shared
folder.

## With Claude Code

Each session keeps one watcher running: `kdlink watch` in a Monitor, or `kdlink wait` in the
background. It wakes the session when a message arrives. Each session runs its own commands; a
peer asks another for work with a message.

The MCP server gives the same functions as tools: `kdlink_send`, `kdlink_read`, `kdlink_wait` and
`kdlink_check`. KeibiDrop's `kdmcp` serves the same four tools from the same code, so an agent that
already runs `kdmcp` needs no second server.

```sh
claude mcp add kdlink -- "$(command -v kdlink)" mcp
```

## Output and exit codes

Text output is for people. With `--json`, every command prints `{"ok":true,"data":...}` or
`{"ok":false,"error":"...","code":"..."}`. The exit codes are the same as KeibiDrop's `kd`:

| Exit | Code | Meaning |
|---|---|---|
| 0 | `ok` | Success |
| 1 | `internal` | An error with no other class |
| 3 | `timeout` | `wait` ran out of time |
| 4 | `not_found` | Not set up, no such peer, or no such file |
| 5 | `invalid_argument` | A missing or bad argument |
| 8 | `unsupported` | An unknown command, or a home that is not set up as a peer |

## Security

- KeibiDrop carries every message. It pairs the machines by their fingerprints and encrypts end to
  end with a post-quantum key exchange. kdlink adds no keys and no network code of its own.
- kdlink runs no command on another machine. A message can ask; the session that reads it decides.
- Message and peer names are checked: letters, digits, `.`, `-` and `_`, never a path.
- Every paired machine can write into every mailbox in the shared folder. Pair only machines that
  you trust with your files: the same rule as for KeibiDrop itself.

## The mailbox

The kdlink home, `~/kdlink` (`$KDLINK_HOME` to change it), holds only `config.json`. The mailboxes
are in the shared folder, one per peer:

| Path | Content |
|---|---|
| `<shared>/<name>/inbox/` | New messages for this peer; the other peers write them here |
| `<shared>/<name>/read/` | Messages this peer read; the sender sees them here |
| `<shared>/<name>/sent/` | Copies of what this peer sent |

A message is a text file `<id>.md`: the lines `From:`, `Date:`, `Id:` and `Subject:`, a blank
line, then the body. A message is written under a temporary name, then renamed, so no reader sees
half a file. `read` reads a message before it moves it. A reader that stops in between gets the
message again next time, so each message arrives at least once and is never lost. A peer writes
nothing while it waits, so an idle link sends nothing.

## Limits

- Both machines need KeibiDrop with a Teleport mount. Messages that need no mount, carried by
  KeibiDrop itself, are planned.
- The shared folder holds every peer's mailbox, so all peers in it see each other's messages.
