package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Each table pins a fresh ID and the daemon's ephemeral verification key.
// A stale listener cannot be revived by an unrelated process reusing a port.
// Only fixed-size random values cross this channel. No request or file names.
type vaultLease struct {
	address string
	public  ed25519.PublicKey
	id      []byte
}

func parseVaultLease(raw string) (*vaultLease, bool) {
	if len(raw) > 138 {
		return nil, false
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 4 || parts[0] != "v1" || len(parts[2]) != 64 || len(parts[3]) != 64 {
		return nil, false
	}
	port, err := strconv.Atoi(parts[1])
	if err != nil || port < 1024 || port > 65535 || strconv.Itoa(port) != parts[1] {
		return nil, false
	}
	public, e1 := hex.DecodeString(parts[2])
	id, e2 := hex.DecodeString(parts[3])
	if e1 != nil || e2 != nil {
		return nil, false
	}
	return &vaultLease{address: "127.0.0.1:" + parts[1], public: public, id: id}, true
}

var vaultProbes = make(chan struct{}, 128)

func (l *vaultLease) allow(parent context.Context) bool {
	select {
	case vaultProbes <- struct{}{}:
		defer func() { <-vaultProbes }()
	default:
		return false
	}
	ctx, cancel := context.WithTimeout(parent, 1500*time.Millisecond)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", l.address)
	if err != nil {
		return false
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if conn.SetDeadline(deadline) != nil {
		return false
	}
	var frame [68]byte
	copy(frame[:], "VFL1")
	copy(frame[4:], l.id)
	if _, err = rand.Read(frame[36:]); err != nil {
		return false
	}
	if n, err := conn.Write(frame[:]); err != nil || n != len(frame) {
		return false
	}
	var reply [ed25519.SignatureSize]byte
	_, err = io.ReadFull(conn, reply[:])
	return err == nil && ctx.Err() == nil && ed25519.Verify(l.public, frame[:], reply[:])
}

func (l *vaultLease) authorize(w http.ResponseWriter, r *http.Request) (*leasedResponse, bool) {
	// A hijacked connection could escape subsequent authorization checks.
	if !isProxyWebSocketRequest(r) && l.allow(r.Context()) {
		return &leasedResponse{ResponseWriter: w, ctx: r.Context(), lease: l, granted: time.Now()}, true
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "Unavailable", http.StatusServiceUnavailable)
	return nil, false
}

// Revalidate delayed headers and long responses. Never append an error body to
// a partly delivered asset. Incoming requests always start with a fresh nonce.
type leasedResponse struct {
	http.ResponseWriter
	ctx     context.Context
	lease   *vaultLease
	mu      sync.Mutex
	revoked bool
	granted time.Time
}

// ReverseProxy may flush from a timer goroutine. Serialize checks with
// writes and never panic outside the HTTP serving goroutine.
func (w *leasedResponse) validLocked() bool {
	if w.revoked || w.ctx.Err() != nil {
		return false
	}
	if time.Since(w.granted) >= time.Second {
		if !w.lease.allow(w.ctx) {
			w.revoked = true
			return false
		}
		w.granted = time.Now()
	}
	return true
}
func (w *leasedResponse) WriteHeader(code int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.validLocked() {
		// ReverseProxy forwards 1xx from its transport read loop, outside
		// net/http's serving goroutine. Suppress it and keep the latch.
		if code >= 100 && code < 200 {
			return
		}
		panic(http.ErrAbortHandler)
	}
	w.ResponseWriter.WriteHeader(code)
}
func (w *leasedResponse) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.validLocked() {
		panic(http.ErrAbortHandler)
	}
	return w.ResponseWriter.Write(p)
}
func (w *leasedResponse) FlushError() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.validLocked() {
		return http.ErrAbortHandler
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}
func (w *leasedResponse) Flush() { _ = w.FlushError() }
