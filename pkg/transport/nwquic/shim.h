// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build darwin && !ios && cgo

// One Network.framework QUIC stream as a C object that Go wraps as a net.Conn.
#include <stddef.h>
#include <stdint.h>

typedef struct nwq_conn nwq_conn;
typedef struct nwq_listener nwq_listener;

#define NWQ_EOF 0
#define NWQ_ERR (-1)
#define NWQ_TIMEOUT (-2)

nwq_conn *nwq_dial(const char *host, const char *port, const char *alpn, long timeout_ms, char *err, size_t errlen);
long nwq_read(nwq_conn *c, void *buf, size_t len); // bytes read, or NWQ_EOF, NWQ_ERR, NWQ_TIMEOUT
void nwq_set_read_deadline(nwq_conn *c, int64_t unix_ns); // 0 = none; ends or prolongs reads that wait
typedef struct nwq_send nwq_send;
nwq_send *nwq_send_start(nwq_conn *c, const void *buf, size_t len);
int nwq_send_wait(nwq_send *s, long timeout_ms); // 1 sent, 0 not yet, -1 failed
void nwq_send_free(nwq_send *s);
void nwq_cancel(nwq_conn *c);
void nwq_free(nwq_conn *c);
int nwq_local(nwq_conn *c, char *host, size_t hostlen, int *port);
int nwq_remote(nwq_conn *c, char *host, size_t hostlen, int *port);
long nwq_handshake_rtt_ms(nwq_conn *c); // the QUIC handshake's RTT, -1 if unknown

nwq_listener *nwq_listen(const char *host, const char *port, const char *alpn, const void *cert_der, size_t cert_len,
                         const void *key_x963, size_t key_len, char *err, size_t errlen);
int nwq_listener_port(nwq_listener *l);
nwq_conn *nwq_accept(nwq_listener *l, long timeout_ms);
void nwq_listener_cancel(nwq_listener *l);

// Test hooks: inert unless set.
void nwq_test_set_delay(long us);
long nwq_test_passed_delays(void);
long nwq_test_alpn_live(void);
