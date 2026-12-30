# Configuration

Every setting KeibiDrop reads: the config file, the environment, the command-line
flags, and the settings that change or cancel each other. The defaults suit most
people. Change a setting when you know why.

## Precedence and names

Three places, in this order. The first one that sets a value wins:

1. The environment of the process.
2. The config file, `config.toml`.
3. The built-in default.

The config file is `~/.config/keibidrop/config.toml` on every system. Set
`KEIBIDROP_CONFIG_DIR` to use another folder; the folder also holds the
identity, the contacts and the invites. `kd config-path` prints the path in use.

Most settings have one key in the file and two names in the environment:
`KEIBIDROP_<NAME>` (the desktop app and `keibidrop-cli`) and `KD_<NAME>` (the
`kd` daemon). Both prefixes work for every program. A few older names without a
prefix still work too; they are listed at the end.

A switch in the environment is on for any value except `0`, `false`, `no` and
`off` (in any case). So `KD_NO_FUSE=false` keeps the mount. The environment holds
for one run: a setting that you change in the app or with `kd` is saved alone.

## The programs

| Program | What it is | Default ports |
|---|---|---|
| `keibidrop` | The desktop app: window, tray, Teleport mount | 26431, 26432 |
| `kd` | The headless daemon for agents, servers and scripts (`kd start`, then commands over a socket) | 26441, 26442 |
| `kdmcp` | The MCP server: KeibiDrop as tools for an AI assistant | 26451, 26452 |
| `keibidrop-cli` | The interactive terminal client | 26431, 26432 |
| `kdlink` | A message box between AI sessions on several machines, carried by a Teleport folder | none of its own |

Each program has its own pair, so all of them can run on one machine. Peer ports
must be between 26000 and 27000: the handshake and the relay refuse any other.

## Paths

| Setting (file key) | Environment | Default | What it does |
|---|---|---|---|
| `save_path` | `KD_SAVE_PATH` | `~/KeibiDrop/Received` | The folder on disk behind the Teleport mount: the cache of a friend's files, and the files this device shares |
| `mount_path` | `KD_MOUNT_PATH` | `~/KeibiDrop/Mount`; on Windows the drive `T:`, or the next free drive | The mount. A friend's files are in its `Teleport` folder |
| `inbox_path` | `KEIBIDROP_INBOX_PATH`, `KD_INBOX_PATH` | `~/Downloads/KeibiDrop` | Where a friend's send lands |
| `log_file` | `KD_LOG_FILE` | standard error | The log file. `kd log-path` prints it |
| (none) | `KEIBIDROP_CONFIG_DIR` | `~/.config/keibidrop` | Config, identity, contacts, invites. Give each daemon on one machine its own folder: two daemons that share one load the same identity, and a connect between them is refused |
| (none) | `KD_SOCKET` | Linux: `$XDG_RUNTIME_DIR/keibidrop/kd.sock` or `$TMPDIR/keibidrop-<uid>/kd.sock`; macOS: `$TMPDIR/kd.sock`; Windows: `%TEMP%\kd.sock` | The socket the `kd` commands talk to |

Relative paths are made absolute from the folder the program starts in.

## Network

| Setting (file key) | Environment | Default | What it does |
|---|---|---|---|
| `relay` | `KEIBIDROP_RELAY`, `KD_RELAY` | `https://keibidroprelay.keibisoft.com/` | The relay that introduces two devices. It sees encrypted blobs only |
| `bridge_addr` | `KD_BRIDGE` | `bridge.keibisoft.com:26600` | The bridge that carries a session when no direct path works. It forwards encrypted records it cannot read |
| `inbound_port` | `KD_INBOUND_PORT` | per program, see above | The port this device listens on (26000 to 27000) |
| `outbound_port` | `KD_OUTBOUND_PORT` | per program, see above | The port this device dials from (26000 to 27000) |
| `strict_mode` | `KD_STRICT` | off | Never use the bridge. The same speed when a direct path works; without one, connect fails |
| (none) | `KEIBIDROP_LOCAL`, `KD_LOCAL` (`kd` and the desktop app, at start) | off | Local mode. Pairing and sessions stay on the local network, with no relay. It holds for one run. The desktop app also has a Local mode switch in its window |
| `rtc` | `KEIBIDROP_RTC`, `KD_RTC` | on | Offer the WebRTC lane to a friend in a web browser. Off keeps browsers on the bridge |
| `stun` | `KEIBIDROP_STUN`, `KD_STUN` | the build's default | STUN servers for the WebRTC lane, comma separated. `off`: none, so a browser pairs directly only on the same network |
| (none) | `KEIBIDROP_PREFER_IPV4=1` | off | Dial the friend's IPv4 address first, for a network whose IPv6 is present but broken |
| (none) | `KEIBIDROP_NO_NETWATCH=1` | off | Do not watch for network changes (a new Wi-Fi, a new address). Sessions then notice a change only when a lane fails |
| (none) | `KEIBIDROP_NO_QUIC=1` | off | No QUIC lane: every session runs on TCP only |
| (none) | `KEIBIDROP_NO_QUIC_RELAY=1` | off | No QUIC lane over the bridge: a bridged session runs on TCP only |
| (none) | `KEIBIDROP_QUIC_READS=0` | on | Keep cache misses on TCP while the QUIC lane is up. By default a miss rides QUIC on a link of 15 ms or more, and TCP on a nearer one |

## Identity and privacy

| Setting (file key) | Environment | Default | What it does |
|---|---|---|---|
| `incognito` | `KEIBIDROP_INCOGNITO`, `KD_INCOGNITO` | off | A fresh identity for this run, never saved. No contacts, no saved invites |
| `passphrase_protect` | `KEIBIDROP_PASSPHRASE_PROTECT`, `KD_PASSPHRASE_PROTECT` | off | Encrypt the identity on disk with a passphrase (Argon2id). `kd` reads the passphrase from a terminal, so do not set it for a daemon without one |
| (none) | `KD_PASSPHRASE_FROM_STDIN=1` | off | The desktop app's engine reads the passphrase from standard input instead of a prompt |
| `usage` | `KEIBIDROP_USAGE`, `KD_USAGE` | empty (the first-run question asks) | `mine`, `friends` or `work`: the trust level a new contact gets. A device marked mine connects without a prompt |
| (none) | `KD_KIND` | `headless` | `kd` only: what this daemon tells friends it is, for example `nas` |

`kd set-name <name>` sets the name friends see next to your safety words.

## The Teleport mount and its cache

| Setting (file key) | Environment | Default | What it does |
|---|---|---|---|
| `no_fuse` | `KD_NO_FUSE` | off | No mount. Files move with `kd add` and `kd pull`, or with the scan below |
| `mount_read_only` | `KEIBIDROP_MOUNT_READ_ONLY`, `KD_MOUNT_READ_ONLY` | off | Programs on this device can read the mount, not change it |
| `share_read_only` | `KEIBIDROP_SHARE_READ_ONLY`, `KD_SHARE_READ_ONLY` | off | Refuse every change the friend sends to this device's files. This device enforces it |
| `preserve_metadata` | `KEIBIDROP_PRESERVE_METADATA`, `KD_PRESERVE_METADATA` | off | Files saved here keep the origin's times and permissions |
| `read_ahead_window_mb` | `KEIBIDROP_READ_AHEAD_WINDOW_MB` | 64 | Fetch up to this many MB ahead while a file is read in order. Higher: smoother playback over a long link, and data that may never be read. 0 turns read-ahead off (0 to 1024) |
| `prefetch_auto_mb` | `KEIBIDROP_PREFETCH_AUTO_MB` | 0 (off) | Fetch all of each opened file of this many MB or more, in the background |
| `prefetch_on_open` | `KEIBIDROP_PREFETCH_ON_OPEN` | off | Fetch every opened file in full. The most data: programs open files only to preview them |
| `push_on_write` | `KEIBIDROP_PUSH_ON_WRITE` | off | Send each local write to the friend at once, in the background |
| `live_collab` | `KEIBIDROP_LIVE_COLLAB` | off | macOS: check a file's time at each open (macFUSE `auto_cache`), so a friend's same-size edit shows at once. A file written through memory mapping on the mount can be damaged in this mode: do not run git on the mount with it on |
| `scan_shared_on_start` | `KEIBIDROP_SCAN_SHARED_ON_START`, `KD_SCAN_SHARED_ON_START` | off | Offer every file already in the save folder when a session starts (names only, until read) |
| `rescan_shared_seconds` | `KEIBIDROP_RESCAN_SHARED_SECONDS`, `KD_RESCAN_SHARED_SECONDS` | 30 | With the scan on, look for new files this often. 0 is off; else 5 to 86400 |
| (none) | `KEIBIDROP_WARM_SIBLINGS=0` | on | Turn off the warm batch. By default a cold read of a small file fetches its folder's small files in one request |
| (none) | `KEIBIDROP_WARM_HEADS=1` | off | On a link of 15 ms or more, a walk of a folder also fetches the first 2 MiB of its bigger files in that request. Off by default: on a path slower than about 32 MiB/s those bytes take bandwidth from the files being read. `KEIBIDROP_WARM_SIBLINGS=0` turns this off too |
| (none) | `KD_FUSE_BACKEND=fskit` | macFUSE | macOS 27 and later, with the KeibiFS module switched on: mount through FSKit instead of macFUSE |

## Contacts and sends

| Setting (file key) | Environment | Default | What it does |
|---|---|---|---|
| `auto_connect_peer` | `KEIBIDROP_AUTO_CONNECT_PEER`, `KD_AUTO_CONNECT_PEER` | empty | A saved contact (name or code) to connect to at start, with retries |
| `update_check` | (none) | on | Ask keibidrop.com for the newest version number at start, and show a notice when this build is older |

A send to a friend with no session waits up to 60 seconds for the friend to
accept, then says "<name> did not answer." (`kd send` answers with the code
`timeout`). The friend's request goes away at the same time.

## Compression

| Setting (file key) | Environment | Default | What it does |
|---|---|---|---|
| `compression` | `KEIBIDROP_COMPRESSION`, `KD_COMPRESSION` | on | Pack file bytes on the wire for friends that can unpack them, when that is faster than raw bytes and within the CPU budget below. `false` in the file or `off` in the environment turns it off. Off still reads packed bytes a friend sends |
| (none) | `KD_COMPRESSION_BUDGET` | about one core | How much CPU compression may use, in cores: `2` is two cores, `0.5` half of one |

## Command-line flags

The desktop app, `keibidrop`:

| Flag | What it does |
|---|---|
| `--send <file>...` | Open the Send dialog with these files listed. Nothing goes out before you pick a friend and press Send. The right-click menu entries use it |
| `--hidden` | Start in the tray, with no window |
| `--version`, `-V` | Print the version and exit |

An invite link as the only argument opens the invite in the app (Windows and
Linux; macOS hands the app the link itself). The app registers the links
`keibidrop://` and `kd://` on every system, so a click on an invite opens it.

`kd` prints its full command list with `kd help`: start and stop, codes and
invites, connect, share and pull, contacts and trust, requests, sends, the tray
lines, relay credit, logs. Every command answers JSON with a stable `code` and a
matching exit code, and `--timeout=<seconds>` caps any command that waits
(default 60).

`kdmcp` reads `KD_SAVE_PATH` and `KD_MOUNT_PATH`, and `KD_SHARE_ROOT`: the one
folder it may send files from. Empty, the default, means `kdmcp` sends nothing.

`kdlink` has its own commands: `kdlink setup peer --shared <folder> [--name <name>]`,
then `send`, `read`, `wait`, `watch`, `check` and `ls`. `kdlink --help` lists them.

## Settings that change or cancel each other

| When this is set | This has no effect, or changes |
|---|---|
| `no_fuse` | There is no mount, so `prefetch_on_open`, `prefetch_auto_mb`, `live_collab`, `mount_read_only`, `read_ahead_window_mb`, `KEIBIDROP_WARM_SIBLINGS` and `KD_FUSE_BACKEND` do nothing. `share_read_only` is the guarantee that still holds |
| `incognito` | Nothing is saved, so `passphrase_protect` and `auto_connect_peer` do nothing, and contacts, knocks, sends to a contact and saved invites are not there |
| `strict_mode` | The bridge is never used, so `KEIBIDROP_NO_QUIC_RELAY` does nothing, and a pair with no direct path cannot connect |
| `KD_LOCAL`, or Local mode in the app | No relay: no knocks, no presence, no relay invites, no bridge. Pair with nearby discovery or a typed address |
| `mount_read_only` | Nothing on this device writes to the mount, so `push_on_write` does nothing |
| `prefetch_on_open` | Every opened file is fetched in full, so `prefetch_auto_mb` adds nothing |
| `read_ahead_window_mb = 0` | Read-ahead is off, and so are the warm batch's 2 MiB heads of bigger files even with `KEIBIDROP_WARM_HEADS=1`. Video over a long link pauses |
| `KEIBIDROP_WARM_SIBLINGS=0` | No warm batch at all: no small files and no heads, so `KEIBIDROP_WARM_HEADS` does nothing |
| `KEIBIDROP_NO_QUIC=1` | No QUIC lane, so `KEIBIDROP_QUIC_READS` and `KEIBIDROP_NO_QUIC_RELAY` do nothing |
| `rtc = false` | `stun` does nothing |
| `scan_shared_on_start` off | `rescan_shared_seconds` does nothing |
| `live_collab` (macOS) | Safe for reading and for your own edits; do not run git or other memory-mapped writers on the mount |
| `passphrase_protect` with `kd` | `kd start` asks on a terminal; a service without one does not start |
| Two daemons on one machine | Each needs its own `KEIBIDROP_CONFIG_DIR`, its own `KD_SOCKET` and its own ports |

`kd start` and `keibidrop-cli` print a warning at start for two of these: the
mount settings that `no_fuse` cancels, and `live_collab` on macOS.

## Power-user setups

A box that serves files to friends, with no screen:

```sh
KD_NO_FUSE=1 KD_SAVE_PATH=/srv/share KD_SCAN_SHARED_ON_START=1 \
  KD_SHARE_READ_ONLY=1 KD_KIND=nas kd start
```

Friends see every file in `/srv/share` and cannot change one. New files go out
within `rescan_shared_seconds`.

Two daemons on one machine, for tests:

```sh
KEIBIDROP_CONFIG_DIR=/tmp/a KD_SOCKET=/tmp/a.sock KD_INBOUND_PORT=26971 \
  KD_OUTBOUND_PORT=26972 KD_SAVE_PATH=/tmp/a/save KD_NO_FUSE=1 kd start
KEIBIDROP_CONFIG_DIR=/tmp/b KD_SOCKET=/tmp/b.sock KD_INBOUND_PORT=26981 \
  KD_OUTBOUND_PORT=26982 KD_SAVE_PATH=/tmp/b/save KD_NO_FUSE=1 kd start
```

A device of yours that connects by itself, with no prompt: save it as a
contact, then `kd set-trust <contact> mine`. `kd always-accept <contact> on`
does the same for a friend, and `kd block <contact> on` drops everything from
one.

## Measurement and debug settings

For measurements and bug hunts. They are not needed in normal use.

| Environment | What it does |
|---|---|
| `KD_FUSE_OPLOG=1` | Log every mount operation. High volume |
| `KD_QUIC_ENGINE=go` | On a Mac, dial the QUIC lane with quic-go instead of Network.framework, to compare the two or rule one out. Without it the Mac dials with Network.framework and falls back to quic-go by itself; the lane always listens on quic-go |
| `KD_RTC_IFACES` | Network interfaces the WebRTC lane may use, comma separated; `none` for none |
| `KD_RTC_CHUNK_BYTES` | The message size the WebRTC lane writes. A browser takes at most 256 KiB |
| `KD_RTC_SCTP_RECV_BYTES` | The WebRTC lane's receive window, in bytes (pion's default is 1 MiB) |
| `KD_RTC_SCTP_ZERO_CHECKSUM=1` | Offer SCTP zero checksum on the WebRTC lane; used only when both sides offer it |
| `KEIBIDROP_FEEDBACK_URL` | Where `kd feedback` sends its report |
| `KEIBIDROP_SEND_DIALOG=0` | The desktop app opens no Send dialog, so "Send with KeibiDrop" and `--send` show nothing |
| `KD_WINDOW_TITLE` | The desktop app adds this name to its window title, to tell two windows on one machine apart |
| `KD_PPROF`, `KD_REKEY_BYTES`, `KD_REKEY_MSGS`, `KD_CLOCK_OFFSET_MS` | Debug builds only (`go build -tags debug`): a profiling endpoint on a loopback address, rekey thresholds, a clock offset |

## Older names

These still work, so an old script keeps running. Prefer the names above.

| Older name | Same as |
|---|---|
| `TO_SAVE_PATH` | `KD_SAVE_PATH` |
| `TO_MOUNT_PATH` | `KD_MOUNT_PATH` |
| `LOG_FILE` | `KD_LOG_FILE` |
| `INBOUND_PORT`, `OUTBOUND_PORT` | `KD_INBOUND_PORT`, `KD_OUTBOUND_PORT` |
| `BRIDGE_ADDR` | `KD_BRIDGE` |
| `STRICT_MODE` | `KD_STRICT` |
| `NO_FUSE` | `KD_NO_FUSE` |
| `PREFETCH_ON_OPEN_ENV`, `PREFETCH_AUTO_MB_ENV` | `KEIBIDROP_PREFETCH_ON_OPEN`, `KEIBIDROP_PREFETCH_AUTO_MB` |
| `READ_AHEAD_WINDOW_MB_ENV` | `KEIBIDROP_READ_AHEAD_WINDOW_MB` |
| `PUSH_ON_WRITE_ENV`, `LIVE_COLLAB_ENV` | `KEIBIDROP_PUSH_ON_WRITE`, `KEIBIDROP_LIVE_COLLAB` |
