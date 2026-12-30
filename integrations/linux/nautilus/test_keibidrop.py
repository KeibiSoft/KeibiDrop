# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (c) 2026 KeibiSoft S.R.L.
"""Tests for the Nautilus extension, with stand-ins for gi and Nautilus.

Run: python3 -m unittest -v test_keibidrop (integrations_test.go does).
"""

import importlib.util
import os
import sys
import types
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))


class _MenuItem:
    def __init__(self, **props):
        self.props = props
        self.handlers = []

    def connect(self, signal, handler, *data):
        self.handlers.append((signal, handler, data))

    def activate(self):
        for signal, handler, data in self.handlers:
            if signal == "activate":
                handler(self, *data)


def _load(nautilus_versions):
    """Loads keibidrop.py against a gi that knows nautilus_versions."""
    gi = types.ModuleType("gi")

    gi.selected = []

    def require_version(name, version):
        if name == "Nautilus" and version not in nautilus_versions:
            raise ValueError("Namespace Nautilus not available for version " + version)
        gi.selected.append((name, version))

    gi.require_version = require_version
    repo = types.ModuleType("gi.repository")
    repo.GObject = types.SimpleNamespace(GObject=type("GObject", (), {}))
    repo.Nautilus = types.SimpleNamespace(MenuProvider=type("MenuProvider", (), {}), MenuItem=_MenuItem)
    gi.repository = repo
    with mock.patch.dict(sys.modules, {"gi": gi, "gi.repository": repo}):
        spec = importlib.util.spec_from_file_location("keibidrop_ext", os.path.join(HERE, "keibidrop.py"))
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
    module.selected = gi.selected
    return module


class _File:
    def __init__(self, path, folder=False, scheme="file"):
        self.path, self.folder, self.scheme = path, folder, scheme

    def is_directory(self):
        return self.folder

    def get_uri_scheme(self):
        return self.scheme

    def get_location(self):
        return types.SimpleNamespace(get_path=lambda: self.path)


class NautilusExtensionTest(unittest.TestCase):
    def setUp(self):
        self.ext = _load({"4.0", "3.0"})
        self.which = mock.patch.object(self.ext.shutil, "which", return_value="/usr/local/bin/keibidrop")
        self.which.start()
        self.addCleanup(self.which.stop)

    def test_files_get_one_entry_that_sends_only_the_files(self):
        files = [_File("/home/a/report.pdf"), _File("/home/a/Photos", folder=True), _File("/home/a/my notes.txt")]
        items = self.ext.KeibiDropSend().get_file_items(files)
        self.assertEqual(len(items), 1)
        self.assertEqual(items[0].props["label"], "Send with KeibiDrop")
        with mock.patch.object(self.ext.subprocess, "Popen") as popen:
            items[0].activate()
        popen.assert_called_once()
        self.assertEqual(popen.call_args.args[0], ["keibidrop", "--send", "/home/a/report.pdf", "/home/a/my notes.txt"])

    def test_the_older_nautilus_call_with_a_window_works_too(self):
        items = self.ext.KeibiDropSend().get_file_items(object(), [_File("/home/a/x.bin")])
        self.assertEqual(len(items), 1)

    def test_no_entry_for_folders_or_remote_files(self):
        provider = self.ext.KeibiDropSend()
        self.assertEqual(provider.get_file_items([_File("/home/a/Photos", folder=True)]), [])
        self.assertEqual(provider.get_file_items([_File("/x.bin", scheme="sftp")]), [])

    def test_no_entry_without_the_app(self):
        with mock.patch.object(self.ext.shutil, "which", return_value=None):
            self.assertEqual(self.ext.KeibiDropSend().get_file_items([_File("/home/a/x.bin")]), [])

    def test_it_asks_for_the_newest_nautilus_there_is(self):
        # Ubuntu 26.04 (Nautilus 50) ships only the 4.1 typelib; 43 to 49 4.0.
        for available, want in (({"4.1"}, "4.1"), ({"4.0"}, "4.0"), ({"3.0"}, "3.0"), ({"4.1", "4.0", "3.0"}, "4.1")):
            ext = _load(available)
            self.assertEqual(ext.selected, [("Nautilus", want)], available)
            self.assertTrue(hasattr(ext, "KeibiDropSend"))


if __name__ == "__main__":
    unittest.main()
