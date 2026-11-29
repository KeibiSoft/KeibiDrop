// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package service

import (
	"log/slog"
	"path/filepath"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
)

// lateAnnounceOfMovedName handles a friend's ADD or EDIT of a name this side
// just renamed away from: the moved version must not bring the old name back,
// and an edit on it lands on the new name. It reports whether it handled req.
func (kd *KeibidropServiceImpl) lateAnnounceOfMovedName(logger *slog.Logger, req *bindings.NotifyRequest) (bool, error) {
	root := kd.FS().Root()
	if req.Attr == nil || root.HasFileEntry(req.Path) {
		return false, nil
	}
	to, versions, ok := root.RenamedAway(req.Path)
	if !ok {
		return false, nil
	}
	moved := func(ns int64) bool { return ns != 0 && (ns == versions[0] || ns == versions[1]) }
	if moved(int64(req.Attr.ModificationTime)) {
		logger.Info("A friend's announce of a name renamed away here: that version is here under its new name",
			"now", to)
		return true, nil
	}
	if req.BaseMtimeNs > 0 && moved(req.BaseMtimeNs) && root.HasFileEntry(to) {
		logger.Info("A friend's edit of a file renamed away here: it lands under the new name", "now", to)
		if err := root.EditRemoteFileWithBase(logger, to, filepath.Base(to), statFromAttr(req.Attr), req.BaseMtimeNs); err != nil {
			return true, err
		}
		kd.upsertRemoteInTracker(&bindings.NotifyRequest{
			Type: req.Type, Path: to, Name: filepath.Base(to), Attr: req.Attr, BaseMtimeNs: req.BaseMtimeNs,
		})
		return true, nil
	}
	return false, nil
}
