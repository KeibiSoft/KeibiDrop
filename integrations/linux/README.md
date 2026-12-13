# KeibiDrop in the right-click menu on Linux

"Send with KeibiDrop" for the three common file managers. Each entry starts
the desktop app with the selected files (`keibidrop --send <files>`); the app
opens its Send dialog with the files listed, you pick the friend and press
Send. Nothing is sent before you press Send. Send takes files, so the entries
offer files only; to send a folder, zip it first or share it in Teleport.

The .deb installs `keibidrop` in `/usr/local/bin`, where the shell finds it.
For another install, write the app's full path into the snippet.

## With the .deb: nothing to do

The .deb installs the entries for every user:

| File manager | File | Installed at |
|---|---|---|
| Nautilus (GNOME Files) | `nautilus/keibidrop.py`, a nautilus-python extension | `/usr/share/nautilus-python/extensions/` |
| Dolphin (KDE) | `dolphin/keibidrop-send.desktop` | `/usr/share/kio/servicemenus/` |
| Nemo (Cinnamon) | `nemo/keibidrop-send.nemo_action` | `/usr/share/nemo/actions/` |

Nautilus loads the extension when `python3-nautilus` is installed; the .deb
recommends it, so apt installs it unless recommends are turned off. Nautilus
reads extensions when it starts: run `nautilus -q` once, or log out and in.
With the .deb, skip the Nautilus script below, or the menu shows the entry
twice. Thunar has no folder for every user; set it up by hand (below).

The sections below are for other installs, for one user.

## Nautilus (GNOME Files)

Nautilus runs any executable file in its scripts folder from the right-click
menu, under "Scripts". The file name is the menu entry:

```sh
mkdir -p ~/.local/share/nautilus/scripts
install -m 755 nautilus/send-with-keibidrop ~/.local/share/nautilus/scripts/"Send with KeibiDrop"
```

The entry appears at the next right-click. Nautilus lists scripts for every
selection, folders included; the script passes the files on and skips the
folders. With only folders selected it shows a notification and starts
nothing.

## Dolphin (KDE)

Dolphin reads service menus from `~/.local/share/kio/servicemenus/`. The file
must be executable, or Dolphin ignores it:

```sh
mkdir -p ~/.local/share/kio/servicemenus
install -m 755 dolphin/keibidrop-send.desktop ~/.local/share/kio/servicemenus/
```

`MimeType=application/octet-stream;` is the base type of every file and of no
folder, so the entry shows for files only. KDE Frameworks older than 5.85 read
`~/.local/share/kservices5/ServiceMenus/` instead and need one more line in
the first group, `ServiceTypes=KonqPopupMenu/Plugin`.

## Thunar (Xfce)

Edit, Configure custom actions, the plus button, then three fields:

- Name: `Send with KeibiDrop`
- Command: `keibidrop --send %F`
- Appearance Conditions: tick every file type and leave Directories unticked.

## Check

Right-click one file: the entry is there, and the app opens with that file
listed. Right-click a folder: Dolphin and Thunar show no entry; Nautilus shows
the entry, and the script answers with a notification.
