// kfs_shm.h: the shared memory of the FSKit module and the Go core: one slot
// per request, a 64-bit doorbell (atomic OR to ring, swap to take), spin then
// park on os_sync. No wakeup is lost: a waiter flags that it parks first.
#pragma once
#include <errno.h>
#include <fcntl.h>
#include <mach/mach_time.h>
#include <os/os_sync_wait_on_address.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <unistd.h>

#include "gen/kfs_wire.h"

#define KFS_SHM_MAGIC 0x31736d68736b666bull // "kfkshms1"
#define KFS_SHM_VERSION 2
#define KFS_SLOTS 63                        // bit 63 of the doorbell asks the server to stop
// Liveness: the server stamps heartbeat every 100 ms. A waiting client that
// sees no beat for KFS_DEAD_MS marks the region dead, and every call fails with
// ENOTCONN; kfs_acquire then returns the reserved last slot.
#define KFS_DEAD_SLOT (KFS_SLOTS - 1)
#define KFS_DEAD_MS 2000
#define KFS_WAIT_NS (250ull * 1000 * 1000)
#define KFS_STOP (1ull << 63)
#define KFS_VAR_SIZE ((1u << 20) + (64u << 10)) // FSKit moves at most 1 MiB per read or write
#define KFS_AREA(n) (((n) + 63) & ~63)

typedef struct {
	uint64_t magic;
	uint32_t version, slots;
	uint64_t slot_size, var_size;
	uint32_t req_size, resp_size;
	uint64_t heartbeat; // the server's kfs_now_ns in ms, stamped every 100 ms
	uint32_t dead;      // set once the server is gone; never cleared
	uint8_t pad0[12];
	uint64_t doorbell; // line 1: one bit per slot with a request waiting
	uint8_t pad1[56];
	uint32_t server_parked; // line 2: the server announces it parks
	uint8_t pad2[60];
	uint64_t free;          // line 3: one bit per free slot
	uint32_t free_waiters;  // clients parked for a free slot
	uint8_t pad3[52];
} kfs_shm;
_Static_assert(sizeof(kfs_shm) == 256, "kfs_shm is four cache lines");

typedef struct {
	uint32_t req;  // line 0, the client's: request sequence, bumped to post
	uint16_t op;   // enum kfs_op
	uint16_t pad0;
	uint32_t req_var; // bytes of the variable area the request uses
	uint8_t pad1[52];
	uint32_t resp; // line 1, the server's: equals req once the reply is ready
	int32_t err;   // the reply's errno, 0 for success
	uint32_t client_parked;
	uint8_t pad2[52];
	uint8_t req_area[KFS_AREA(KFS_REQ_SIZE)];
	uint8_t resp_area[KFS_AREA(KFS_RESP_SIZE)];
	uint8_t var[KFS_VAR_SIZE];
} kfs_slot;
_Static_assert(offsetof(kfs_slot, resp) == 64, "reply line");
_Static_assert(offsetof(kfs_slot, req_area) == 128, "areas start on line 2");
_Static_assert(sizeof(kfs_slot) % 64 == 0, "slots stay cache-line aligned");

#define KFS_LOAD(p) __atomic_load_n((p), __ATOMIC_SEQ_CST)
#define KFS_STORE(p, v) __atomic_store_n((p), (v), __ATOMIC_SEQ_CST)

static inline size_t kfs_shm_size(void) { return sizeof(kfs_shm) + KFS_SLOTS * sizeof(kfs_slot); }

static inline kfs_slot *kfs_slot_at(kfs_shm *m, int i) {
	return (kfs_slot *)((char *)m + sizeof(kfs_shm) + (size_t)i * sizeof(kfs_slot));
}

static inline uint64_t kfs_now_ns(void) {
	static mach_timebase_info_data_t tb;
	if (tb.denom == 0)
		mach_timebase_info(&tb);
	return mach_absolute_time() * tb.numer / tb.denom;
}

static inline void kfs_relax(void) {
#if defined(__x86_64__)
	__builtin_ia32_pause();
#else
	__builtin_arm_yield();
#endif
}

// kfs_shm_create makes a fresh region named name (the server's side), or
// returns NULL with errno set. owner, unless -1, takes the region, so a server
// run with sudo keeps mode 0600.
static inline kfs_shm *kfs_shm_create(const char *name, int owner) {
	shm_unlink(name);
	int fd = shm_open(name, O_RDWR | O_CREAT | O_EXCL, 0600);
	if (fd < 0)
		return NULL;
	if (owner >= 0 && fchown(fd, (uid_t)owner, (gid_t)-1) != 0) {
		int e = errno;
		close(fd);
		shm_unlink(name);
		errno = e;
		return NULL;
	}
	if (ftruncate(fd, (off_t)kfs_shm_size()) != 0) {
		int e = errno;
		close(fd);
		shm_unlink(name);
		errno = e;
		return NULL;
	}
	void *p = mmap(NULL, kfs_shm_size(), PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
	close(fd);
	if (p == MAP_FAILED)
		return NULL;
	kfs_shm *m = p;
	m->version = KFS_SHM_VERSION;
	m->slots = KFS_SLOTS;
	m->slot_size = sizeof(kfs_slot);
	m->var_size = KFS_VAR_SIZE;
	m->req_size = KFS_REQ_SIZE;
	m->resp_size = KFS_RESP_SIZE;
	m->free = ((1ull << KFS_SLOTS) - 1) & ~(1ull << KFS_DEAD_SLOT);
	m->heartbeat = kfs_now_ns() / 1000000;
	KFS_STORE(&m->magic, KFS_SHM_MAGIC);
	return m;
}

// kfs_shm_open maps a region the server made (the module's side), or returns
// NULL with errno set; EPROTO if its layout differs from this header's.
static inline kfs_shm *kfs_shm_open(const char *name) {
	int fd = shm_open(name, O_RDWR);
	if (fd < 0)
		return NULL;
	void *p = mmap(NULL, kfs_shm_size(), PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
	close(fd);
	if (p == MAP_FAILED)
		return NULL;
	kfs_shm *m = p;
	if (KFS_LOAD(&m->magic) != KFS_SHM_MAGIC || m->version != KFS_SHM_VERSION || m->slot_size != sizeof(kfs_slot) ||
	    m->req_size != KFS_REQ_SIZE || m->resp_size != KFS_RESP_SIZE) {
		munmap(p, kfs_shm_size());
		errno = EPROTO;
		return NULL;
	}
	return m;
}

// kfs_server_dead reports a region whose server is gone: marked dead, or no
// heartbeat for KFS_DEAD_MS. It marks the region dead the first time it sees
// that.
static inline int kfs_server_dead(kfs_shm *m) {
	if (KFS_LOAD(&m->dead))
		return 1;
	uint64_t now = kfs_now_ns() / 1000000, beat = KFS_LOAD(&m->heartbeat);
	if (now > beat && now - beat > KFS_DEAD_MS) {
		KFS_STORE(&m->dead, 1);
		return 1;
	}
	return 0;
}

// kfs_beat stamps the heartbeat (the server's side).
static inline void kfs_beat(kfs_shm *m) { KFS_STORE(&m->heartbeat, kfs_now_ns() / 1000000); }

// kfs_mark_dead tells every client that the server is gone and wakes the parked
// ones (the server's side, as it stops).
static inline void kfs_mark_dead(kfs_shm *m) {
	KFS_STORE(&m->dead, 1);
	os_sync_wake_by_address_all(&m->free, 8, OS_SYNC_WAKE_BY_ADDRESS_SHARED);
	for (int i = 0; i < KFS_SLOTS; i++)
		os_sync_wake_by_address_all(&kfs_slot_at(m, i)->resp, 4, OS_SYNC_WAKE_BY_ADDRESS_SHARED);
}

// kfs_acquire takes a free slot, parking while none is free. Once the server
// is gone it returns KFS_DEAD_SLOT, whose kfs_call fails with ENOTCONN.
static inline int kfs_acquire(kfs_shm *m) {
	for (;;) {
		if (KFS_LOAD(&m->dead))
			return KFS_DEAD_SLOT;
		uint64_t f = KFS_LOAD(&m->free);
		while (f) {
			if (__atomic_compare_exchange_n(&m->free, &f, f & (f - 1), 0, __ATOMIC_SEQ_CST, __ATOMIC_SEQ_CST))
				return __builtin_ctzll(f);
		}
		__atomic_fetch_add(&m->free_waiters, 1, __ATOMIC_SEQ_CST);
		if (KFS_LOAD(&m->free) == 0)
			os_sync_wait_on_address_with_timeout(&m->free, 0, 8, OS_SYNC_WAIT_ON_ADDRESS_SHARED,
							     OS_CLOCK_MACH_ABSOLUTE_TIME, KFS_WAIT_NS);
		__atomic_fetch_sub(&m->free_waiters, 1, __ATOMIC_SEQ_CST);
		if (kfs_server_dead(m))
			return KFS_DEAD_SLOT;
	}
}

static inline void kfs_release(kfs_shm *m, int i) {
	if (i == KFS_DEAD_SLOT)
		return;
	__atomic_fetch_or(&m->free, 1ull << i, __ATOMIC_SEQ_CST);
	if (KFS_LOAD(&m->free_waiters))
		os_sync_wake_by_address_any(&m->free, 8, OS_SYNC_WAKE_BY_ADDRESS_SHARED);
}

// kfs_call posts slot i's request and waits for the reply, spinning up to
// spin_ns before parking. It returns the reply's errno, or ENOTCONN when the
// server is gone (before or while it waits).
static inline int kfs_call(kfs_shm *m, int i, uint16_t op, uint32_t req_var, uint64_t spin_ns) {
	if (i == KFS_DEAD_SLOT || KFS_LOAD(&m->dead))
		return ENOTCONN;
	kfs_slot *s = kfs_slot_at(m, i);
	uint32_t seq = s->req + 1; // only the slot's holder writes req
	s->op = op;
	s->req_var = req_var;
	KFS_STORE(&s->req, seq);
	__atomic_fetch_or(&m->doorbell, 1ull << i, __ATOMIC_SEQ_CST);
	if (KFS_LOAD(&m->server_parked))
		os_sync_wake_by_address_any(&m->doorbell, 8, OS_SYNC_WAKE_BY_ADDRESS_SHARED);
	uint64_t end = kfs_now_ns() + spin_ns;
	while (KFS_LOAD(&s->resp) != seq) {
		if (kfs_now_ns() < end) {
			kfs_relax();
			continue;
		}
		KFS_STORE(&s->client_parked, 1);
		uint32_t cur = KFS_LOAD(&s->resp);
		if (cur != seq)
			os_sync_wait_on_address_with_timeout(&s->resp, cur, 4, OS_SYNC_WAIT_ON_ADDRESS_SHARED,
							     OS_CLOCK_MACH_ABSOLUTE_TIME, KFS_WAIT_NS);
		KFS_STORE(&s->client_parked, 0);
		if (KFS_LOAD(&s->resp) != seq && kfs_server_dead(m))
			return ENOTCONN;
	}
	return s->err;
}

// kfs_take returns the slots with a request waiting, spinning up to spin_ns
// before parking; KFS_STOP in the result asks the server to stop.
static inline uint64_t kfs_take(kfs_shm *m, uint64_t spin_ns) {
	uint64_t end = kfs_now_ns() + spin_ns;
	for (;;) {
		if (KFS_LOAD(&m->doorbell))
			return __atomic_exchange_n(&m->doorbell, 0, __ATOMIC_SEQ_CST);
		if (kfs_now_ns() < end) {
			kfs_relax();
			continue;
		}
		KFS_STORE(&m->server_parked, 1);
		if (KFS_LOAD(&m->doorbell) == 0)
			os_sync_wait_on_address(&m->doorbell, 0, 8, OS_SYNC_WAIT_ON_ADDRESS_SHARED);
		KFS_STORE(&m->server_parked, 0);
	}
}

// kfs_reply publishes slot i's reply and wakes its client if it parked.
static inline void kfs_reply(kfs_shm *m, int i, int32_t err) {
	kfs_slot *s = kfs_slot_at(m, i);
	s->err = err;
	KFS_STORE(&s->resp, KFS_LOAD(&s->req));
	if (KFS_LOAD(&s->client_parked))
		os_sync_wake_by_address_any(&s->resp, 4, OS_SYNC_WAKE_BY_ADDRESS_SHARED);
}

// kfs_stop asks the server to return from its loop.
static inline void kfs_stop(kfs_shm *m) {
	__atomic_fetch_or(&m->doorbell, KFS_STOP, __ATOMIC_SEQ_CST);
	os_sync_wake_by_address_any(&m->doorbell, 8, OS_SYNC_WAKE_BY_ADDRESS_SHARED);
}
