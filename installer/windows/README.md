# Windows installer

`keibidrop-<version>-windows-amd64-setup.exe`: one signed Inno Setup installer
with the WinFsp installer inside. It is the primary
Windows download; the zip stays as the secondary one for people who want it.

What it does:

- installs `keibidrop.exe`, `kd.exe`, `keibidrop-cli.exe`, `kdmcp.exe` and
  `kdlink.exe` into `Program Files\KeibiDrop`, with the licences and
  `THIRD-PARTY.txt`;
- registers `keibidrop://` and `kd://` (`HKLM\Software\Classes\<scheme>`), so
  an invite link opens the app; the uninstaller removes the keys;
- runs `winfsp-2.2.26323.msi` silently (`/qn /norestart`, the default feature
  level, which is the core) when WinFsp is missing or older than 2.2.26323;
  a WinFsp at that version or newer is left alone; the uninstaller never
  touches WinFsp;
- adds "Send with KeibiDrop" to the right-click menu of Explorer for files,
  when that task is chosen (on by default). Send takes files, so a folder shows
  no entry. On Windows 11 the same task also puts the entry in the first level
  of the menu: it registers the sparse package `keibidrop-explorer-menu.msix`,
  whose COM class is `keibidrop_explorer_command.dll`. The classic entry stays
  for Windows 10 and for "Show more options". The uninstaller removes both;
- drops a marker file, `installed-by-setup`, beside `keibidrop.exe`. The app
  reads only that it exists and then posts its notifications under the
  shortcuts' AppUserModelID; the zip has no marker. The uninstaller removes it;
- gives the Start menu and desktop shortcuts the AppUserModelID
  `KeibiSoft.KeibiDrop`, which Windows needs before it shows the app's
  notifications with Accept and Decline;
- adds the folder to the PATH when the "kd command" task is chosen and takes it
  out on uninstall;
- adds Windows Firewall rules for the four executables that listen
  (`keibidrop.exe`, `kd.exe`, `kdmcp.exe`, `keibidrop-cli.exe`), named
  `KeibiDrop (<exe>)`. The rules allow inbound on Private and on Public
  networks, from the local subnet only, on KeibiDrop's ports only: TCP and UDP
  26000 to 27000, and UDP 5353 for discovery. Windows then never asks, and Local (LAN)
  mode works on any network; Windows 11 marks a new network Public. On a
  public network such as a cafe, other devices on that network can reach the
  listener. What protects you there is the pairing prompt: a device that is
  not one of your contacts pairs only after you accept it on the prompt, which
  shows both devices' safety words. The uninstaller removes the rules; the zip
  adds none;
- closes a running KeibiDrop before an upgrade (the Restart Manager asks, the
  app quits cleanly) and does not start it again: open it when ready.

A fresh WinFsp install needs no restart: the driver loads on first use. The MSI
asks for one (exit 3010) only when a WinFsp too old to be unloaded is still
running; the installer then offers the restart on its last page.

## Upgrade

Run the new installer over the old one; nothing is uninstalled first. The
AppId is the same for every version, so Apps & features keeps one entry and
the uninstall log grows (Inno Setup appends to it). On Windows Server 2022
(silent run, the app running) the Restart Manager found
the running app ("KeibiDrop", from the version resource), asked it to close,
the app quit cleanly (its log: "Windows asks KeibiDrop to close (an
installer): quitting.", "Quit, shutting down...", "KeibiDrop stopped."; the
`ui-lock` and `ui-endpoint` files gone), Setup replaced the files and wrote the
marker, exit code 0 after 6 seconds, no restart; WinFsp was not touched; the
link keys, the Explorer verb, the PATH entry and the Start menu shortcut came
back the same. The app is not started again by Setup.

The app answers the Restart Manager through a hidden window of its own
(`rust/src/urlopen.rs`, the session-end window): yes to WM_QUERYENDSESSION,
and on WM_ENDSESSION the same quit as the tray's Quit. Before that window, the
same silent upgrade waited 30 seconds, printed "Setup was unable to
automatically close all applications", aborted with exit code 5 and rolled
back; `CloseApplications=force` would end an app that ignores the request,
and is one word away if an older build without the window must be closed.

Two more cases:

- A running `kd` daemon is closed too. The Restart Manager sends it Ctrl+C
  and the daemon stops as it does on `kd stop`; Setup exits with code 0 after
  6 seconds.
- The clean quit of the app needs Setup on the same desktop as the app, which
  is the case when a person opens the installer. When Setup runs somewhere
  else (a remote shell in another logon session was the test), the Restart
  Manager cannot reach the app's windows. The app is a console program
  (`keibidrop.exe`), so the Restart Manager sends it Ctrl+C instead. The app
  then ends at once, without its clean quit, and the upgrade still goes
  through with exit code 0.

## Build (Windows, Git Bash)

```
choco install innosetup -y
make build-rust-windows build-explorer-command build-cli build-kd build-kdmcp build-kdlink VERSION=<version>
make package-explorer-menu
installer/windows/build.sh <version>
```

Besides Go, Rust (target `x86_64-pc-windows-gnu`) and MinGW gcc, the build
needs Git for Windows (the script runs under Git Bash: `envsubst`, `cygpath`,
`sha256sum`, `curl`) and LLVM (`libclang.dll` for the Rust build script's
bindgen; the Makefile points `LIBCLANG_PATH` at `C:\Program Files\LLVM\bin`).
The release runners have both.

The script stages the executables, downloads the WinFsp MSI once into `dist/`
and checks its SHA256 against the hash the WinFsp project published, fills
`keibidrop.iss.tmpl` and runs ISCC. The result is `dist/keibidrop-<version>-windows-amd64-setup.exe`.
On the release runner the executables and the Explorer DLL are signed before
this step and the setup.exe after it (`release.yml`). On macOS or Linux, `--stage-only` does
everything but ISCC, to check the template.

Silent install, the line the Chocolatey package runs:

```
keibidrop-<version>-windows-amd64-setup.exe /VERYSILENT /SUPPRESSMSGBOXES /NORESTART /SP- /TASKS="addtopath,explorermenu"
```

`/TASKS` selects only the tasks it names, so the line names both tasks that
are on by default. With `addtopath` alone the Explorer entry is left out.
winget runs the same line without `/TASKS`, its own
switches for an Inno Setup installer, and the installer's defaults then select
the same two tasks.

## Check on a clean Windows 11 machine

1. Run the installer. Note the SmartScreen text, if any (the signed file shows
   the publisher; an unsigned build shows "Unknown publisher").
2. `reg query HKLM\Software\Classes\keibidrop\shell\open\command` names
   `keibidrop.exe`; the same for `kd`.
3. With the app closed, Win+R: `kd://join/test`. The app starts (it drops the
   junk code silently; a real invite link prefills the join screen).
4. `reg query HKLM\SOFTWARE\WOW6432Node\WinFsp /v InstallDir` exists;
   `Get-Service WinFsp.Launcher` is running. Connect to a friend with Teleport
   on: the folder appears with no other download and no restart.
5. `reg query "HKLM\Software\Classes\*\shell\KeibiDrop\command"` names
   `keibidrop.exe --send "%1"`; there is no `Classes\Directory\shell\KeibiDrop`
   key. Right-click a file, "Show more options": "Send with KeibiDrop" is there
   with the app's icon; right-click a folder: no entry. Select 20 files: the
   verb is still there. Click it with the app closed and count the
   `keibidrop.exe` processes that start (one, or one per file): write the count
   down; the app joins them into one Send dialog with the 20 names.
6. From a desktop session (not over ssh, where it hangs):
   `Get-StartApps | Where-Object Name -eq KeibiDrop` shows the AppID
   `KeibiSoft.KeibiDrop`. In PowerShell, query the `*` verb key with
   `-LiteralPath`; as a wildcard it walks every key under `Classes`.
7. `installed-by-setup` sits in `Program Files\KeibiDrop`; a notification
   from the app (a friend's request) shows as KeibiDrop. The Properties of
   `keibidrop.exe` say KeibiDrop, KeibiSoft SRL and the release version.
8. With the app running, run the installer again: the Preparing page lists
   "KeibiDrop", Next closes it and the install goes through without an error
   box; the app is not started again.
9. Uninstall from Apps & features: the two `Classes` keys and the
   `shell\KeibiDrop` verb are gone, the folder with the marker is gone, the
   PATH entry is gone, WinFsp is still installed.

## winget and Chocolatey

`winget/` holds the manifest templates for the installer form of the package
(`InstallerType: inno`, no WinFsp dependency, since the installer carries it).
`scripts/update-packages.sh` fills them into `dist/winget/` after a release;
they go into a `winget-pkgs` branch under
`manifests/k/KeibiSoft/KeibiDrop/<version>/`. The Chocolatey package
(`choco/`) downloads this installer from the release and runs it silently.
