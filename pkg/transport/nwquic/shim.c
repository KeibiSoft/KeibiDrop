// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build darwin && !ios && cgo

// One Network.framework QUIC stream per nwq_conn; every callback runs on the
// connection's serial queue. At most one receive is outstanding, and its
// completion parks the bytes in data[off:len], so a timed-out read loses none.
#include "shim.h"

#include <Network/Network.h>
#include <Security/Security.h>
#include <dispatch/dispatch.h>
#include <netdb.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>

// SecIdentityCreate has been in Security.framework since macOS 10.12, and its
// prototype is public only from the macOS 26 SDK. An older SDK needs this one.
extern SecIdentityRef SecIdentityCreate(CFAllocatorRef allocator, SecCertificateRef certificate, SecKeyRef privateKey);

#define NWQ_RECV_MAX (1u << 20)
#define NWQ_BACKLOG 64

struct nwq_listener;

struct nwq_conn {
	nw_connection_t conn;
	dispatch_queue_t q;
	pthread_mutex_t mu;
	pthread_cond_t rcond;      // with mu: a receive landed, or the state or rdeadline changed
	dispatch_semaphore_t ssem; // the state changed
	int pending;               // a receive is outstanding
	char *data;                // received bytes not read yet: data[off:len]
	size_t len, off;
	int64_t rdeadline; // the read deadline, Unix nanoseconds; 0 = none
	int ready, waiting, fin, failed, cancelled, final, enqueued;
	int refs; // the owner (Go), the state handler until its final call, each receive in flight
	struct nwq_listener *listener; // set for accepted connections until enqueued
	nw_connection_group_t group;   // an accepted stream's QUIC connection, or NULL
	char err[256];
};

struct nwq_listener {
	nw_listener_t l;
	dispatch_queue_t q;
	dispatch_semaphore_t pending; // one count per connection in ring
	nwq_conn *ring[NWQ_BACKLOG];
	int head, tail;
	int port;
	volatile int cancelled;
	char err[256];
};

static void describe(nw_error_t e, char *out, size_t n, const char *what) {
	if (!e) {
		snprintf(out, n, "%s", what);
		return;
	}
	snprintf(out, n, "%s: domain %d code %d", what, (int)nw_error_get_error_domain(e), nw_error_get_error_code(e));
}

static nwq_conn *conn_new(nw_connection_t conn, dispatch_queue_t q) {
	nwq_conn *c = calloc(1, sizeof(*c));
	if (!c) {
		return NULL;
	}
	c->conn = conn;
	c->q = q;
	dispatch_retain(q);
	pthread_mutex_init(&c->mu, NULL);
	pthread_cond_init(&c->rcond, NULL);
	c->ssem = dispatch_semaphore_create(0);
	c->refs = 1; // the owner
	return c;
}

// Test hooks, inert unless a test sets them: a delay inside the state handler's
// final call and inside a receive completion, right where a callback still uses
// c after waking a waiter, and a count of callbacks that got past it.
static volatile long nwq_test_delay_us;
static long nwq_test_passed;

void nwq_test_set_delay(long us) { nwq_test_delay_us = us; }
long nwq_test_passed_delays(void) { return __atomic_load_n(&nwq_test_passed, __ATOMIC_ACQUIRE); }

static void test_delay(void) {
	if (nwq_test_delay_us > 0) {
		usleep((useconds_t)nwq_test_delay_us);
	}
}

static void test_passed(void) {
	if (nwq_test_delay_us > 0) {
		__atomic_add_fetch(&nwq_test_passed, 1, __ATOMIC_RELEASE);
	}
}

// The ALPN copies quic_params made and has not freed yet, for a test.
static long nwq_alpn_live;

long nwq_test_alpn_live(void) { return __atomic_load_n(&nwq_alpn_live, __ATOMIC_ACQUIRE); }

static void conn_ref(nwq_conn *c) { __atomic_add_fetch(&c->refs, 1, __ATOMIC_ACQ_REL); }

// conn_unref drops one reference; the last one frees. Every block that touches
// c holds a reference until its last use, so nothing signals a freed semaphore.
static void conn_unref(nwq_conn *c) {
	if (__atomic_sub_fetch(&c->refs, 1, __ATOMIC_ACQ_REL) != 0) {
		return;
	}
	nw_release(c->conn);
	if (c->group) {
		nw_release(c->group);
	}
	dispatch_release(c->q);
	dispatch_release(c->ssem);
	free(c->data);
	pthread_cond_destroy(&c->rcond);
	pthread_mutex_destroy(&c->mu);
	free(c);
}

// enqueue_locked hands a ready accepted connection to nwq_accept. Runs on the
// listener's queue, which serializes the ring.
static void enqueue(nwq_conn *c) {
	struct nwq_listener *L = c->listener;
	int next = (L->tail + 1) % NWQ_BACKLOG;
	if (next == L->head) {
		nw_connection_cancel(c->conn); // backlog full: refuse it
		return;
	}
	L->ring[L->tail] = c;
	L->tail = next;
	dispatch_semaphore_signal(L->pending);
}

static void install_state_handler(nwq_conn *c) {
	conn_ref(c); // dropped after the cancelled state, the handler's final call
	nw_connection_set_state_changed_handler(c->conn, ^(nw_connection_state_t st, nw_error_t e) {
		int hand_over = 0;
		pthread_mutex_lock(&c->mu);
		switch (st) {
		case nw_connection_state_ready:
			c->ready = 1;
			if (c->listener && !c->enqueued) {
				c->enqueued = 1;
				hand_over = 1;
			}
			break;
		case nw_connection_state_waiting:
			describe(e, c->err, sizeof c->err, "waiting");
			c->waiting = 1;
			break;
		case nw_connection_state_failed:
			describe(e, c->err, sizeof c->err, "failed");
			c->failed = 1;
			break;
		case nw_connection_state_cancelled:
			c->final = 1;
			break;
		default:
			pthread_mutex_unlock(&c->mu);
			return;
		}
		pthread_mutex_unlock(&c->mu);
		if (hand_over) {
			enqueue(c);
		}
		dispatch_semaphore_signal(c->ssem);
		if (st == nw_connection_state_cancelled) {
			test_delay();
		}
		pthread_cond_broadcast(&c->rcond);
		if (st == nw_connection_state_cancelled) {
			test_passed();
			conn_unref(c);
		}
	});
}

static nw_parameters_t quic_params(const char *alpn, sec_identity_t identity, dispatch_queue_t q) {
	size_t alpn_len = strlen(alpn);
	char *alpn_copy = strdup(alpn);
	__atomic_add_fetch(&nwq_alpn_live, 1, __ATOMIC_RELEASE);
	__block int configured = 0;
	nw_parameters_t params = nw_parameters_create_quic(^(nw_protocol_options_t opts) {
		nw_quic_add_tls_application_protocol(opts, alpn_copy);
		nw_quic_set_idle_timeout(opts, 20000); // as quic-go's MaxIdleTimeout on the lane
		sec_protocol_options_t sec = nw_quic_copy_sec_protocol_options(opts);
		if (identity) {
			sec_protocol_options_set_local_identity(sec, identity);
		} else {
			sec_protocol_options_set_verify_block(sec, ^(sec_protocol_metadata_t m, sec_trust_t t, sec_protocol_verify_complete_t done) {
				(void)m;
				(void)t;
				done(true); // the QUIC certificate carries no trust: SecureConn above authenticates
			}, q);
		}
		sec_release(sec);
		__atomic_store_n(&configured, 1, __ATOMIC_RELEASE);
	});
	// The options keep their own copy of the ALPN once the block ran. The copy
	// is zeroed before the free, so a kept pointer would fail every handshake.
	if (__atomic_load_n(&configured, __ATOMIC_ACQUIRE)) {
		memset(alpn_copy, 0, alpn_len);
		free(alpn_copy);
		__atomic_sub_fetch(&nwq_alpn_live, 1, __ATOMIC_RELEASE);
	}
	return params;
}

// keep_alive makes the connection ping after a second without traffic. Without
// it Network.framework can lose a message for good: it does not send a lost
// packet again until a later one is acknowledged, and a side that waits for an
// answer sends no later one. Seen on macOS 26 with the first message after the
// handshake, in 1 of 8 dials over a line that loses 1 packet in 10.
static void keep_alive(nw_connection_t conn) {
	nw_protocol_definition_t quic = nw_protocol_copy_quic_definition();
	nw_protocol_metadata_t meta = nw_connection_copy_protocol_metadata(conn, quic);
	nw_release(quic);
	if (meta) {
		nw_quic_set_keepalive_interval(meta, 1);
		nw_release(meta);
	}
}

nwq_conn *nwq_dial(const char *host, const char *port, const char *alpn, long timeout_ms, char *err, size_t errlen) {
	dispatch_queue_t q = dispatch_queue_create("kd.nwquic.conn", DISPATCH_QUEUE_SERIAL);
	nw_parameters_t params = quic_params(alpn, NULL, q);
	nw_endpoint_t ep = nw_endpoint_create_host(host, port);
	nw_connection_t conn = nw_connection_create(ep, params);
	nw_release(ep);
	nw_release(params);
	nwq_conn *c = conn_new(conn, q);
	dispatch_release(q); // conn_new holds its own reference
	if (!c) {
		snprintf(err, errlen, "out of memory");
		nw_release(conn);
		return NULL;
	}
	nw_connection_set_queue(conn, c->q);
	install_state_handler(c);
	nw_connection_start(conn);
	dispatch_time_t until = dispatch_time(DISPATCH_TIME_NOW, (int64_t)timeout_ms * NSEC_PER_MSEC);
	for (;;) {
		pthread_mutex_lock(&c->mu);
		int ready = c->ready, bad = c->waiting || c->failed;
		pthread_mutex_unlock(&c->mu);
		if (ready) {
			keep_alive(conn);
			return c;
		}
		if (bad) {
			break;
		}
		if (dispatch_semaphore_wait(c->ssem, until) != 0) {
			snprintf(c->err, sizeof c->err, "timed out");
			break;
		}
	}
	snprintf(err, errlen, "%s", c->err);
	nwq_cancel(c);
	nwq_free(c);
	return NULL;
}

static void start_receive_locked(nwq_conn *c) {
	c->pending = 1;
	conn_ref(c); // dropped at the end of the completion
	nw_connection_receive(c->conn, 1, NWQ_RECV_MAX, ^(dispatch_data_t content, nw_content_context_t ctx, bool is_complete, nw_error_t e) {
		(void)ctx;
		char *buf = NULL;
		size_t n = content ? dispatch_data_get_size(content) : 0;
		if (n > 0) {
			buf = malloc(n);
			if (buf) {
				dispatch_data_apply(content, ^bool(dispatch_data_t r, size_t off, const void *p, size_t sz) {
					(void)r;
					memcpy(buf + off, p, sz);
					return true;
				});
			} else {
				n = 0;
			}
		}
		pthread_mutex_lock(&c->mu);
		c->pending = 0;
		if (n > 0) {
			c->data = buf;
			c->len = n;
			c->off = 0;
		}
		if (is_complete) {
			c->fin = 1;
		}
		if (e && n == 0 && !is_complete) {
			describe(e, c->err, sizeof c->err, "receive");
			c->failed = 1;
		}
		pthread_mutex_unlock(&c->mu);
		test_delay();
		pthread_cond_broadcast(&c->rcond);
		test_passed();
		conn_unref(c);
	});
}

// left_ns is the time until a deadline: -1 without one, 0 once it has passed.
static int64_t left_ns(int64_t deadline) {
	if (deadline == 0) {
		return -1;
	}
	int64_t left = deadline - (int64_t)clock_gettime_nsec_np(CLOCK_REALTIME);
	return left > 0 ? left : 0;
}

// nwq_read waits for bytes, the end, an error or the deadline. Any number of
// reads may wait at once: each event wakes them all, and each looks again at the
// state and at the deadline in force. A semaphore would wake only one, and a
// read whose wake another one took would wait past its deadline.
long nwq_read(nwq_conn *c, void *buf, size_t len) {
	long got = 0;
	pthread_mutex_lock(&c->mu);
	for (;;) {
		int64_t left = left_ns(c->rdeadline);
		if (left == 0) {
			got = NWQ_TIMEOUT; // a receive stays outstanding; its bytes wait in data
			break;
		}
		if (c->off < c->len) {
			size_t n = c->len - c->off;
			if (n > len) {
				n = len;
			}
			memcpy(buf, c->data + c->off, n);
			c->off += n;
			if (c->off == c->len) {
				free(c->data);
				c->data = NULL;
				c->len = c->off = 0;
			}
			got = (long)n;
			break;
		}
		if (c->fin) {
			got = NWQ_EOF;
			break;
		}
		if (c->failed || c->cancelled) {
			got = NWQ_ERR;
			break;
		}
		if (!c->pending) {
			start_receive_locked(c);
		}
		if (left < 0) {
			pthread_cond_wait(&c->rcond, &c->mu);
		} else {
			struct timespec rel = {.tv_sec = left / NSEC_PER_SEC, .tv_nsec = left % NSEC_PER_SEC};
			pthread_cond_timedwait_relative_np(&c->rcond, &c->mu, &rel);
		}
	}
	pthread_mutex_unlock(&c->mu);
	return got;
}

void nwq_set_read_deadline(nwq_conn *c, int64_t unix_ns) {
	pthread_mutex_lock(&c->mu);
	c->rdeadline = unix_ns;
	pthread_mutex_unlock(&c->mu);
	pthread_cond_broadcast(&c->rcond);
}

// A send is two-phase so a write can stop waiting (deadline, close) while its
// bytes stay handed to Network.framework. Two references: the completion's and
// the caller's; the last one frees it.
struct nwq_send {
	dispatch_semaphore_t sem;
	int done, ok, refs;
};

static void send_unref(nwq_send *s) {
	if (__atomic_sub_fetch(&s->refs, 1, __ATOMIC_ACQ_REL) == 0) {
		dispatch_release(s->sem);
		free(s);
	}
}

nwq_send *nwq_send_start(nwq_conn *c, const void *buf, size_t len) {
	pthread_mutex_lock(&c->mu);
	int bad = c->failed || c->cancelled;
	pthread_mutex_unlock(&c->mu);
	if (bad) {
		return NULL;
	}
	nwq_send *s = calloc(1, sizeof(*s));
	if (!s) {
		return NULL;
	}
	s->sem = dispatch_semaphore_create(0);
	s->ok = 1;
	s->refs = 2;
	dispatch_data_t d = dispatch_data_create(buf, len, NULL, DISPATCH_DATA_DESTRUCTOR_DEFAULT); // copies buf
	nw_connection_send(c->conn, d, NW_CONNECTION_DEFAULT_STREAM_CONTEXT, false, ^(nw_error_t e) {
		if (e) {
			s->ok = 0;
		}
		__atomic_store_n(&s->done, 1, __ATOMIC_RELEASE);
		dispatch_semaphore_signal(s->sem);
		send_unref(s);
	});
	dispatch_release(d);
	return s;
}

int nwq_send_wait(nwq_send *s, long timeout_ms) {
	if (!__atomic_load_n(&s->done, __ATOMIC_ACQUIRE)) {
		dispatch_time_t until = timeout_ms < 0 ? DISPATCH_TIME_FOREVER : dispatch_time(DISPATCH_TIME_NOW, (int64_t)timeout_ms * NSEC_PER_MSEC);
		if (dispatch_semaphore_wait(s->sem, until) != 0) {
			return 0;
		}
	}
	return s->ok ? 1 : -1;
}

void nwq_send_free(nwq_send *s) { send_unref(s); }

void nwq_cancel(nwq_conn *c) {
	pthread_mutex_lock(&c->mu);
	int already = c->cancelled;
	c->cancelled = 1;
	pthread_mutex_unlock(&c->mu);
	if (!already) {
		nw_connection_cancel(c->conn);
		if (c->group) {
			nw_connection_group_cancel(c->group); // one stream per QUIC connection on the lane
		}
	}
	pthread_cond_broadcast(&c->rcond);
}

void nwq_free(nwq_conn *c) {
	// The owner lets go. The state handler (until the cancelled state) and any
	// receive in flight keep c alive until their last use; the last one frees.
	conn_unref(c);
}

// nwq_handshake_rtt_ms returns the handshake's round trip from the
// establishment report: the largest RTT among the protocols that did a
// handshake. -1 when there is none.
long nwq_handshake_rtt_ms(nwq_conn *c) {
	dispatch_semaphore_t done = dispatch_semaphore_create(0);
	dispatch_retain(done);
	__block long rtt = -1;
	nw_connection_access_establishment_report(c->conn, c->q, ^(nw_establishment_report_t report) {
		if (report) {
			nw_establishment_report_enumerate_protocols(report, ^bool(nw_protocol_definition_t p, uint64_t handshake_ms, uint64_t handshake_rtt_ms) {
				(void)p;
				if (handshake_ms > 0 && (long)handshake_rtt_ms > rtt) {
					rtt = (long)handshake_rtt_ms;
				}
				return true;
			});
		}
		dispatch_semaphore_signal(done);
		dispatch_release(done);
	});
	long w = dispatch_semaphore_wait(done, dispatch_time(DISPATCH_TIME_NOW, 2 * NSEC_PER_SEC));
	dispatch_release(done);
	return w == 0 ? rtt : -1;
}

static int endpoint_hostport(nw_endpoint_t ep, char *host, size_t hostlen, int *port) {
	if (!ep) {
		return 0;
	}
	switch (nw_endpoint_get_type(ep)) {
	case nw_endpoint_type_address: {
		const struct sockaddr *sa = nw_endpoint_get_address(ep);
		if (getnameinfo(sa, sa->sa_len, host, (socklen_t)hostlen, NULL, 0, NI_NUMERICHOST) != 0) {
			return 0;
		}
		*port = (int)nw_endpoint_get_port(ep);
		return 1;
	}
	case nw_endpoint_type_host:
		snprintf(host, hostlen, "%s", nw_endpoint_get_hostname(ep));
		*port = (int)nw_endpoint_get_port(ep);
		return 1;
	default:
		return 0;
	}
}

int nwq_remote(nwq_conn *c, char *host, size_t hostlen, int *port) {
	int ok = 0;
	nw_path_t path = nw_connection_copy_current_path(c->conn);
	if (path) {
		nw_endpoint_t ep = nw_path_copy_effective_remote_endpoint(path);
		ok = endpoint_hostport(ep, host, hostlen, port);
		if (ep) {
			nw_release(ep);
		}
		nw_release(path);
	}
	if (!ok) {
		nw_endpoint_t ep = nw_connection_copy_endpoint(c->conn);
		ok = endpoint_hostport(ep, host, hostlen, port);
		if (ep) {
			nw_release(ep);
		}
	}
	return ok;
}

int nwq_local(nwq_conn *c, char *host, size_t hostlen, int *port) {
	int ok = 0;
	nw_path_t path = nw_connection_copy_current_path(c->conn);
	if (path) {
		nw_endpoint_t ep = nw_path_copy_effective_local_endpoint(path);
		ok = endpoint_hostport(ep, host, hostlen, port);
		if (ep) {
			nw_release(ep);
		}
		nw_release(path);
	}
	return ok;
}

static sec_identity_t make_identity(const void *cert_der, size_t cert_len, const void *key, size_t key_len, char *err, size_t errlen) {
	CFDataRef cd = CFDataCreate(NULL, cert_der, (CFIndex)cert_len);
	SecCertificateRef cert = SecCertificateCreateWithData(NULL, cd);
	CFRelease(cd);
	if (!cert) {
		snprintf(err, errlen, "certificate: not DER");
		return NULL;
	}
	const void *keys[] = {kSecAttrKeyType, kSecAttrKeyClass};
	const void *vals[] = {kSecAttrKeyTypeECSECPrimeRandom, kSecAttrKeyClassPrivate};
	CFDictionaryRef attrs = CFDictionaryCreate(NULL, keys, vals, 2, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	CFDataRef kd = CFDataCreate(NULL, key, (CFIndex)key_len);
	CFErrorRef cferr = NULL;
	SecKeyRef priv = SecKeyCreateWithData(kd, attrs, &cferr);
	CFRelease(kd);
	CFRelease(attrs);
	if (!priv) {
		snprintf(err, errlen, "key: SecKeyCreateWithData failed (%ld)", cferr ? (long)CFErrorGetCode(cferr) : 0L);
		if (cferr) {
			CFRelease(cferr);
		}
		CFRelease(cert);
		return NULL;
	}
	SecIdentityRef ident = SecIdentityCreate(NULL, cert, priv);
	CFRelease(cert);
	CFRelease(priv);
	if (!ident) {
		snprintf(err, errlen, "SecIdentityCreate: the key does not match the certificate");
		return NULL;
	}
	sec_identity_t sid = sec_identity_create(ident);
	CFRelease(ident);
	if (!sid) {
		snprintf(err, errlen, "sec_identity_create failed");
	}
	return sid;
}

nwq_listener *nwq_listen(const char *host, const char *port, const char *alpn, const void *cert_der, size_t cert_len,
                         const void *key_x963, size_t key_len, char *err, size_t errlen) {
	sec_identity_t sid = make_identity(cert_der, cert_len, key_x963, key_len, err, errlen);
	if (!sid) {
		return NULL;
	}
	nwq_listener *L = calloc(1, sizeof(*L));
	if (!L) {
		snprintf(err, errlen, "out of memory");
		return NULL;
	}
	L->q = dispatch_queue_create("kd.nwquic.listener", DISPATCH_QUEUE_SERIAL);
	L->pending = dispatch_semaphore_create(0);
	nw_parameters_t params = quic_params(alpn, sid, L->q);
	if (host && host[0]) {
		// A specific address: listen there only (a loopback listen stays on
		// loopback).
		nw_endpoint_t local = nw_endpoint_create_host(host, port);
		nw_parameters_set_local_endpoint(params, local);
		nw_release(local);
		L->l = nw_listener_create(params);
	} else {
		L->l = nw_listener_create_with_port(port, params); // every interface
	}
	nw_release(params);
	if (!L->l) {
		snprintf(err, errlen, "nw_listener_create failed");
		return NULL;
	}
	nw_listener_set_queue(L->l, L->q);
	dispatch_semaphore_t ready = dispatch_semaphore_create(0);
	dispatch_retain(ready);
	__block int ok = 0, signaled = 0;
	nwq_listener *LL = L;
	nw_listener_set_state_changed_handler(L->l, ^(nw_listener_state_t st, nw_error_t e) {
		if (st == nw_listener_state_ready) {
			ok = 1;
			LL->port = (int)nw_listener_get_port(LL->l);
		} else if (st == nw_listener_state_failed || st == nw_listener_state_cancelled) {
			describe(e, LL->err, sizeof LL->err, "listener");
			LL->cancelled = 1;
			dispatch_semaphore_signal(LL->pending);
		} else {
			return;
		}
		if (!signaled) {
			signaled = 1;
			dispatch_semaphore_signal(ready);
			dispatch_release(ready);
		}
	});
	// QUIC is multiplexed: the listener hands over one group per connection,
	// and the group each stream the peer opens. The plain handler's connection
	// carries no bytes.
	nw_listener_set_new_connection_group_handler(L->l, ^(nw_connection_group_t group) {
		nw_retain(group); // released when the group reaches its final state
		nw_connection_group_set_queue(group, LL->q);
		nw_connection_group_set_state_changed_handler(group, ^(nw_connection_group_state_t st, nw_error_t e) {
			(void)e;
			if (st == nw_connection_group_state_cancelled) {
				nw_release(group);
			} else if (st == nw_connection_group_state_failed) {
				nw_connection_group_cancel(group);
			}
		});
		nw_connection_group_set_new_connection_handler(group, ^(nw_connection_t conn) {
			nw_retain(conn);
			nwq_conn *c = conn_new(conn, LL->q);
			if (!c) {
				nw_connection_cancel(conn);
				nw_release(conn);
				return;
			}
			c->listener = LL;
			c->group = group;
			nw_retain(group);
			nw_connection_set_queue(conn, LL->q);
			install_state_handler(c);
			nw_connection_start(conn);
		});
		nw_connection_group_start(group);
	});
	nw_listener_start(L->l);
	dispatch_semaphore_wait(ready, dispatch_time(DISPATCH_TIME_NOW, 10 * NSEC_PER_SEC));
	dispatch_release(ready);
	if (!ok) {
		snprintf(err, errlen, "%s", L->err[0] ? L->err : "the listener did not become ready");
		return NULL;
	}
	return L;
}

int nwq_listener_port(nwq_listener *l) { return l->port; }

nwq_conn *nwq_accept(nwq_listener *L, long timeout_ms) {
	dispatch_time_t until = timeout_ms < 0 ? DISPATCH_TIME_FOREVER : dispatch_time(DISPATCH_TIME_NOW, (int64_t)timeout_ms * NSEC_PER_MSEC);
	if (dispatch_semaphore_wait(L->pending, until) != 0) {
		return NULL;
	}
	__block nwq_conn *c = NULL;
	dispatch_sync(L->q, ^{
		if (L->head != L->tail) {
			c = L->ring[L->head];
			L->ring[L->head] = NULL;
			L->head = (L->head + 1) % NWQ_BACKLOG;
		}
	});
	if (L->cancelled && c == NULL) {
		dispatch_semaphore_signal(L->pending); // wake the next acceptor too
	}
	return c;
}

void nwq_listener_cancel(nwq_listener *L) {
	L->cancelled = 1;
	nw_listener_cancel(L->l);
	dispatch_semaphore_signal(L->pending);
}
