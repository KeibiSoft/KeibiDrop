<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="logo.svg">
    <source media="(prefers-color-scheme: light)" srcset="logo-dark.svg">
    <img alt="KeibiDrop" src="logo-dark.svg" width="400">
  </picture>
</p>

<p align="center">
  <a href="https://keibidrop.com">Website</a> · <a href="https://github.com/KeibiSoft/KeibiDrop/releases">Download</a> · <a href="https://keibidrop.com/docs/">Docs</a> · <a href="https://keibisoft.com/blog/keibidrop-architecture-map.html">Architecture map</a> · <a href="https://keibisoft.com/blog.html">Blog</a>
</p>

<h2 align="center">Open files on another computer without downloading them first</h2>

<p align="center">
  <a href="https://www.youtube.com/watch?v=9Wt0NMx2_I8">
    <img src="demo-photos/keibidrop-demo.gif" alt="KeibiDrop demo, Mac and Windows side by side. Click to watch on YouTube with sound." width="900">
  </a>
  <br><sub><b>Mac to Windows, one folder, nothing to download first.</b> Click to watch on YouTube, with sound.</sub>
</p>

- Teleport your files and folders and access them across continents, with no cloud.
- Big files open right away, because only the parts you read cross the network.
- End-to-end encrypted, with protection against future quantum computers.
- Runs on Mac, Windows, Linux, Android and the web. Open source under the AGPL-3.0.

**Get it:** [Mac](https://github.com/KeibiSoft/KeibiDrop/releases/download/v0.5.1/keibidrop-0.5.1-darwin-arm64.dmg) · [Windows](https://github.com/KeibiSoft/KeibiDrop/releases/download/v0.5.1/keibidrop-0.5.1-windows-amd64.zip) · [Linux](https://github.com/KeibiSoft/KeibiDrop/releases/download/v0.5.1/keibidrop_0.5.1_amd64.deb) · [Android](https://keibidrop.com/install.html#android) · [every click, per computer](https://keibidrop.com/install.html) · or [try it on the web](https://web.keibidrop.com)

**Workflows:** [Post-production](#post-production-handoff) · [Remote DFIR triage](#remote-dfir-triage) · [NAS or home server](#an-always-on-box-such-as-a-nas) · [Datasets on a GPU box](#datasets-on-a-rented-gpu-box) · [AI agents](#agents-and-the-data-they-work-on)

**Jump to:** [Quick start](#quick-start) · [Install](#install) · [Run it on a NAS](#run-it-on-a-nas) · [Encryption](#connection-and-encryption) · [Architecture map](https://keibisoft.com/blog/keibidrop-architecture-map.html) · [Troubleshooting](#troubleshooting)

---

## Workflows

### Post-production handoff

<p align="center">
  <a href="https://www.youtube.com/watch?v=k8b_6quIqx0">
    <img src="demo-photos/resolve-nas-demo.gif" alt="DaVinci Resolve playing a clip that lives on a NAS 400 km away, then jumping to the next clip, which is there when the playhead lands on it. Click to watch the two minute demo on YouTube." width="700">
  </a>
  <br><sub>Your footage stays on the studio NAS, and DaVinci Resolve opens it on demand while you travel, with no download or upload to wait for. Click for the two minute demo.</sub>
</p>

[Mount the camera originals](https://keibidrop.com/for/post-production.html) and skip the proxy transcode before the handoff and the relink after it. The [Resolve setup](https://keibidrop.com/docs/how-to/edit-from-a-nas-in-davinci-resolve.html) goes step by step.

### Remote DFIR triage

[![Remote triage without a VPN: 20 GB mounted, 606 MB moved](https://keibidrop.com/media/dfir-remote-triage-video.jpg)](https://youtu.be/Y_4PZcqr4U4)

Mount an evidence share read only across NAT and extract the artifact set you need, with no inbound port, native on Windows, and no kernel driver on the evidence machine. There is a [write-up](https://keibidrop.com/blog/triage-a-remote-machine-without-a-vpn.html) and a [DFIR page](https://keibidrop.com/for/dfir.html).

### An always-on box, such as a NAS

<p align="center">
  <img src="demo-photos/nas-demo.gif" alt="Two terminals. Left: a container on a NAS prints its code and Peer connected. Right: a laptop adds the box as a contact, connects, lists the shared folder and hashes one photo through the mount" width="900">
</p>

Your laptop mounts the folder from anywhere and reads on demand. The setup steps are in [Run it on a NAS](#run-it-on-a-nas).

### Datasets on a rented GPU box

[Mount the workstation that holds the data](https://keibidrop.com/for/ml.html), with no bucket and no upload before the first batch.

### Agents, and the data they work on

<p align="center">
  <img src="demo-photos/agents-mcp-demo.gif" alt="Two agents pairing over MCP: the laptop offers a 2,184 file dataset in place, the gpu box lists it and reads shards off the mount" width="900">
</p>

Two agents, one per machine, each drive a KeibiDrop peer through the MCP server. In that run 88,581 bytes crossed the network out of 6,784,286 on disk, and the whole thing, pairing included, took 12.5 seconds.

Build it with `make build-kdmcp`, then `kdmcp install` prints the config snippet for your MCP client. Sending stays off until `KD_SHARE_ROOT` names one directory to send from.

---

## Quick start

**On the same network:**
1. You and your friend both open KeibiDrop and turn on Local mode.
2. Your computers find each other.
3. Click your friend's computer to connect.
4. Share files.

**Over the internet** ([two minute video](https://www.youtube.com/watch?v=2fIOOnN9HhQ)):
1. You and your friend both open KeibiDrop.
2. Copy your code and send it to your friend in any chat.
3. Paste each other's codes and both press Connect.
4. Share files.

Save your friend as a contact to skip the code exchange next time. Each step has a [short clip](https://keibidrop.com/how-to-use.html), and the clips are also a [YouTube playlist](https://www.youtube.com/playlist?list=PLB-moSLYtzF0).

KeibiDrop works through firewalls, so you need no port forwarding and no router setup. Direct transfer needs nothing extra, and Teleport needs a driver installed once: [macFUSE](https://macfuse.github.io/) on a Mac, [fuse3](https://github.com/libfuse/libfuse) on Linux or [WinFsp](https://winfsp.dev/) on Windows.

---

## Install

### macOS

```bash
brew tap keibisoft/keibidrop
brew trust keibisoft/keibidrop
brew install keibidrop
```

### Linux (Debian/Ubuntu)

```bash
wget -O keibidrop.deb $(curl -s https://api.github.com/repos/KeibiSoft/KeibiDrop/releases/latest \
  | grep -o 'https://[^"]*_amd64\.deb')
sudo apt install ./keibidrop.deb
```

The package adds the line `user_allow_other` to `/etc/fuse.conf` when it is not there, and says so
when it does. Teleport mounts with `allow_other`, so that programs that run as another user can
read its folder, and a normal user may do that only with this line. The line stays when you remove
the package. The `.tar.gz` has no install step: add the line yourself with
`echo user_allow_other | sudo tee -a /etc/fuse.conf`.

### Windows

```bash
choco install keibidrop
```

Or download from [GitHub Releases](https://github.com/KeibiSoft/KeibiDrop/releases).

### Android

We host our own F-Droid repository. Open [fdroid.keibisoft.com](https://fdroid.keibisoft.com) on your phone, scan the code, and check the fingerprint before you add it.

To add it by hand, use `https://fdroid.keibisoft.com/fdroid/repo` in F-Droid under Settings, Repositories. The fingerprint to check is on the same page.

### NAS or home server

On Unraid, open the Apps tab and search for KeibiDrop in Community Applications. On Synology Container Manager, QNAP Container Station or any other Docker host, use `keibisoft/keibidrop` from Docker Hub, or `ghcr.io/keibisoft/keibidrop`. The setup is in [Run it on a NAS](#run-it-on-a-nas).

### Build from source

```bash
git clone https://github.com/KeibiSoft/KeibiDrop.git
cd KeibiDrop
make build-kd       # CLI daemon
make build-cli      # Interactive CLI
make build-rust     # Desktop UI (needs Rust + Slint)
```

---

## Run it on a NAS

The box runs the KeibiDrop container. Your computer opens the box's folder with Teleport, from anywhere, and reads only what it opens.

1. On your computer, install KeibiDrop and the Teleport driver. Open the app, keep Local mode off and press **Copy my code**.
2. On the box, save [docker-compose.yml](docker/docker-compose.yml), set the folder to share and paste your computer's code into `KD_PEER`.
3. Run `docker compose up -d`, then `docker compose logs -f`. The log prints the box's code.
4. On your computer, turn on **Teleport**, paste the box's code and press **Connect**.
5. Press **Save contact** and turn on **Auto** on the contact's row. From then on both sides reconnect by themselves.
6. The box's files now show in the Teleport folder: `~/KeibiDrop/Mount/Teleport` by default on macOS and Linux, `T:\Teleport` on Windows (or the next free drive letter). **Open Folder** in the app goes there. For DaVinci Resolve, follow the [Resolve setup](https://keibidrop.com/docs/how-to/edit-from-a-nas-in-davinci-resolve.html).

The container's settings and the limits are in [docker/README.md](docker/README.md), and the full guide is [Run KeibiDrop on a NAS](https://keibidrop.com/docs/how-to/run-on-a-nas.html).

---

## Connection and encryption

1. The two computers exchange codes, or find each other on the local network.
2. KeibiDrop picks the fastest path: the local network, a direct connection or the encrypted relay.
3. Files cross an encrypted channel that the relay cannot read.
4. Keys rotate during the session for forward secrecy.

The encryption is post-quantum (ML-KEM-1024 + X25519) with AES-256-GCM or ChaCha20-Poly1305. Full protocol details in [Security.md](./Security.md).

<details>
<summary><strong>Interfaces</strong></summary>

**Desktop UI** (Rust/Slint)
```bash
./keibidrop
```

**Interactive CLI** (terminal REPL)
```bash
./keibidrop-cli
```

**Agent CLI** (for scripts and AI agents, all output is JSON)
```bash
./kd start                           # Start daemon
./kd show fingerprint                # Get your fingerprint
./kd register <peer-fingerprint>     # Register peer
./kd create                          # Create room (or: kd join)
./kd add /path/to/file.zip           # Share a file
./kd list                            # List shared files
./kd pull file.zip ~/Downloads/      # Download a file
```

See [docs/kd-agent-guide.md](./docs/kd-agent-guide.md).

</details>

<details>
<summary><strong>Configuration</strong></summary>

KeibiDrop reads `~/.config/keibidrop/config.toml`. Environment variables override the config.

| Setting | Env var | Default |
|--|--|--|
| Relay server | `KD_RELAY` | `https://keibidroprelay.keibisoft.com/` |
| Bridge relay | `KD_BRIDGE` | `bridge.keibisoft.com:26600` |
| Save folder | `KD_SAVE_PATH` | `~/KeibiDrop/Received/` |
| Teleport Folder | `KD_MOUNT_PATH` | `~/KeibiDrop/Mount/` (Windows: `T:`, or the next free drive letter); the files are in its `Teleport` folder |
| Inbound port | `KD_INBOUND_PORT` | 26431 |
| Teleport off | `KD_NO_FUSE` | false |

Every setting, every flag, and the settings that cancel each other: [docs/configuration.md](./docs/configuration.md).

</details>

---

## Troubleshooting

See [TROUBLESHOOTING.md](./TROUBLESHOOTING.md).

## Contributing

See [CONTRIBUTING.md](./CONTRIBUTING.md).

## License

From version 0.5.0 the engine, CLI, mobile bindings and desktop UI are licensed under the [GNU Affero General Public License v3.0](./LICENSE) (AGPL-3.0-only). A closed-source product that embeds or links them needs a commercial license.

Mobile apps and brand assets: Proprietary - see [LICENSING.md](./LICENSING.md)

Desktop UI built with [Slint](https://slint.dev)

Built by [KeibiSoft SRL](https://keibisoft.com).

## Links

- [Website](https://keibidrop.com)
- [Documentation](https://keibidrop.com/docs/)
- [Compared with sshfs](https://keibidrop.com/compare/sshfs.html) - measured on a 200 ms link
- [Compared with other tools](https://keibidrop.com/compare/), such as LucidLink, Syncthing, Resilio Sync, rclone, WeTransfer, LocalSend, PairDrop and KDE Connect, one table each
- [Technical deep dive](https://keibisoft.com/tools/keibidrop.html)
- [Architecture map](https://keibisoft.com/blog/keibidrop-architecture-map.html) - an interactive map of every part between two devices
- [Video and audio guide](https://keibidrop.com/docs/how-to/video-audio-projects.html)
- [Engineering blog](https://keibisoft.com/blog.html)
- [FAQ](https://keibisoft.com/tools/keibidrop-faq.html)
- [Comparison with alternatives](https://keibisoft.com/tools/keibidrop-vs-alternatives.html)
- [About and credentials](https://keibidrop.com/about.html)
