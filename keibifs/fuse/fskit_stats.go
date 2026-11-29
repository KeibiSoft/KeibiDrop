//go:build darwin && cgo
// +build darwin,cgo

package fuse

import (
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/KeibiSoft/KeibiDrop/keibifs/wire"
)

// With KEIBIFS_STATS=1 the bridge counts requests and answer time per operation
// and serves them as the root's kfs.counters xattr (kfs.reset zeroes them), in
// the null module's format.

type bridgeStats struct {
	calls, work                               [64]int64
	lookupMiss, readBytes, writeBytes, packed int64
	// invSent: cache calls queued for the module; invMerged: calls dropped
	// because an identical one was still queued (notifyID).
	invSent, invMerged int64
}

// statName maps operations onto the null module's counter names.
var statName = map[wire.Op]string{
	wire.OpLookup: "lookup", wire.OpGetAttr: "getattr", wire.OpSetAttr: "setattr", wire.OpEnumerate: "enumerate",
	wire.OpOpen: "open", wire.OpClose: "close", wire.OpRead: "read", wire.OpWrite: "write",
	wire.OpGetXattr: "xattr", wire.OpSetXattr: "xattr", wire.OpListXattrs: "xattr", wire.OpReclaim: "reclaim",
	wire.OpReadLink: "readlink", wire.OpCreate: "create", wire.OpSymlink: "symlink", wire.OpLink: "link",
	wire.OpRemove: "remove", wire.OpRename: "rename", wire.OpAccess: "access", wire.OpStatistics: "statfs",
}

func (b *bridge) count(op wire.Op, t0 time.Time) {
	if int(op) < len(b.stats.calls) {
		atomic.AddInt64(&b.stats.calls[op], 1)
		atomic.AddInt64(&b.stats.work[op], int64(time.Since(t0)))
	}
}

func (b *bridge) countersText() []byte {
	type row struct{ calls, work int64 }
	rows := map[string]*row{}
	var order []string
	for op, name := range statName {
		r := rows[name]
		if r == nil {
			r = &row{}
			rows[name] = r
			order = append(order, name)
		}
		r.calls += atomic.LoadInt64(&b.stats.calls[op])
		r.work += atomic.LoadInt64(&b.stats.work[op])
	}
	var sb strings.Builder
	for _, name := range order {
		fmt.Fprintf(&sb, "%-10s %20d %20d %20d\n", name, rows[name].calls, rows[name].work, 0)
	}
	for _, x := range []struct {
		name string
		v    *int64
	}{{"lookupmiss", &b.stats.lookupMiss}, {"readbytes", &b.stats.readBytes}, {"writebytes", &b.stats.writeBytes}, {"packed", &b.stats.packed}, {"invsent", &b.stats.invSent}, {"invmerged", &b.stats.invMerged}} {
		fmt.Fprintf(&sb, "%-10s %20d %20d %20d\n", x.name, atomic.LoadInt64(x.v), 0, 0)
	}
	return []byte(sb.String())
}

func (b *bridge) resetStats() {
	for i := range b.stats.calls {
		atomic.StoreInt64(&b.stats.calls[i], 0)
		atomic.StoreInt64(&b.stats.work[i], 0)
	}
	for _, v := range []*int64{&b.stats.lookupMiss, &b.stats.readBytes, &b.stats.writeBytes, &b.stats.packed, &b.stats.invSent, &b.stats.invMerged} {
		atomic.StoreInt64(v, 0)
	}
}
