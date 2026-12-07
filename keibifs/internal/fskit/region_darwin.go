//go:build darwin

// Package fskit is the Go side of the FSKit bridge: it creates the shared
// memory the module calls through, takes the waiting requests and publishes the
// replies.
package fskit

/*
#cgo CFLAGS: -I${SRCDIR}/../../fskit
#include <stdlib.h>
#include "kfs_shm.h"

static kfs_shm *create(const char *name, int owner, int *err) {
	kfs_shm *m = kfs_shm_create(name, owner);
	*err = m ? 0 : errno;
	return m;
}

static void wake_client(kfs_slot *s) {
	os_sync_wake_by_address_any(&s->resp, 4, OS_SYNC_WAKE_BY_ADDRESS_SHARED);
}
*/
import "C"

import (
	"os"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/KeibiSoft/KeibiDrop/keibifs/wire"
)

// Slots is the number of requests that can be in flight at once.
const Slots = C.KFS_SLOTS

// Stop is the bit of Take's result that asks the server to stop.
const Stop = uint64(1) << 63

// Region is one shared memory region: a header and Slots slots.
type Region struct {
	m     *C.kfs_shm
	name  string
	slots [Slots]Slot
}

// Slot is one request in flight. Req and Resp are its request and reply
// areas and Var its variable area, all in shared memory.
type Slot struct {
	s    *C.kfs_slot
	Req  *wire.ReqArea
	Resp *wire.RespArea
	Var  []byte
}

// Create makes a fresh region named name, which must start with the App
// Group the module belongs to and fit in 31 bytes (PSHMNAMLEN). Under sudo the
// region goes to the user who ran sudo, whose FSKit module opens it.
func Create(name string) (*Region, error) {
	cname := C.CString(name)
	defer C.free(unsafe.Pointer(cname))
	owner := -1
	if os.Geteuid() == 0 {
		if uid, err := strconv.Atoi(os.Getenv("SUDO_UID")); err == nil {
			owner = uid
		}
	}
	var errno C.int
	m := C.create(cname, C.int(owner), &errno)
	if m == nil {
		return nil, syscall.Errno(errno)
	}
	r := &Region{m: m, name: name}
	for i := range r.slots {
		s := C.kfs_slot_at(m, C.int(i))
		r.slots[i] = Slot{
			s:    s,
			Req:  (*wire.ReqArea)(unsafe.Pointer(&s.req_area[0])),
			Resp: (*wire.RespArea)(unsafe.Pointer(&s.resp_area[0])),
			Var:  (*[C.KFS_VAR_SIZE]byte)(unsafe.Pointer(&s._var[0]))[:],
		}
	}
	return r, nil
}

// Take returns the slots with a request waiting, one bit each, spinning up
// to spin before parking. Stop in the result means Stop was called.
func (r *Region) Take(spin time.Duration) uint64 {
	return uint64(C.kfs_take(r.m, C.uint64_t(spin)))
}

// Slot returns slot i.
func (r *Region) Slot(i int) *Slot { return &r.slots[i] }

// Op is the operation slot i's request asks for.
func (s *Slot) Op() wire.Op { return wire.Op(s.s.op) }

// ReqVar is how many bytes of the variable area the request uses; a reply's
// variable parts go after them.
func (s *Slot) ReqVar() int { return int(s.s.req_var) }

// Reply publishes the reply with errno (0 for success) and wakes the client
// if it parked; a client still spinning sees it without a system call.
func (s *Slot) Reply(errno int32) {
	s.s.err = C.int32_t(errno)
	atomic.StoreUint32((*uint32)(unsafe.Pointer(&s.s.resp)), atomic.LoadUint32((*uint32)(unsafe.Pointer(&s.s.req))))
	if atomic.LoadUint32((*uint32)(unsafe.Pointer(&s.s.client_parked))) != 0 {
		C.wake_client(s.s)
	}
}

// Stop makes the server's Take return Stop.
func (r *Region) Stop() { C.kfs_stop(r.m) }

// Beat stamps the heartbeat that tells the module this server is alive
// (kfs_shm.h: a client that sees no beat for KFS_DEAD_MS stops waiting).
func (r *Region) Beat() { C.kfs_beat(r.m) }

// MarkDead tells the module that the server is gone, and wakes every client
// that waits on it: from then on its calls fail at once with ENOTCONN.
func (r *Region) MarkDead() { C.kfs_mark_dead(r.m) }

// Close unmaps the region and removes its name.
func (r *Region) Close() error {
	cname := C.CString(r.name)
	defer C.free(unsafe.Pointer(cname))
	C.shm_unlink(cname)
	if _, err := C.munmap(unsafe.Pointer(r.m), C.kfs_shm_size()); err != nil {
		return err
	}
	return nil
}
