# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (c) 2026 KeibiSoft S.R.L.
"""Send with KeibiDrop in the right-click menu of Nautilus (GNOME Files).

A nautilus-python extension. The .deb installs it in
/usr/share/nautilus-python/extensions/; Nautilus loads it when python3-nautilus
is installed. The entry shows when the selection holds at least one local
file. It starts the desktop app with the files (keibidrop --send <files>), and
the app opens its Send dialog with them listed: nothing is sent before the
person picks a friend and presses Send. Folders are left out, because Send
takes files.
"""

import shutil
import subprocess

import gi

# Newest first: Nautilus 50 (Ubuntu 26.04) ships only 4.1, Nautilus 43 to 49
# ship 4.0, older ones 3.0.
for _version in ("4.1", "4.0", "3.0"):
    try:
        gi.require_version("Nautilus", _version)
        break
    except ValueError:
        continue
from gi.repository import GObject, Nautilus  # noqa: E402

APP = "keibidrop"


def local_files(files):
    """The local paths of the selected files that are not folders, in order."""
    paths = []
    for f in files:
        if f.is_directory() or f.get_uri_scheme() != "file":
            continue
        location = f.get_location()
        path = location.get_path() if location is not None else None
        if path:
            paths.append(path)
    return paths


class KeibiDropSend(GObject.GObject, Nautilus.MenuProvider):
    """Adds "Send with KeibiDrop" for a selection with files in it."""

    def get_file_items(self, *args):
        # Nautilus 43 and later pass (files); older ones (window, files).
        paths = local_files(args[-1])
        if not paths or shutil.which(APP) is None:
            return []
        item = Nautilus.MenuItem(
            name="KeibiDrop::SendWithKeibiDrop",
            label="Send with KeibiDrop",
            tip="Send the selected files to a friend",
        )
        item.connect("activate", self.send, paths)
        return [item]

    def send(self, _item, paths):
        subprocess.Popen([APP, "--send", *paths], start_new_session=True)
