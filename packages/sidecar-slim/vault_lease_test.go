package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"
)

func TestVaultLeaseLiveRevokedAndReplayed(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 32)
	rand.Read(id)
	server, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	port := strconv.Itoa(server.Addr().(*net.TCPAddr).Port)
	raw := "v1." + port + "." + hex.EncodeToString(pub) + "." + hex.EncodeToString(id)
	lease, ok := parseVaultLease(raw)
	if !ok {
		t.Fatal("invalid valid lease")
	}
	for _, b := range []string{"", raw + ".extra", raw[1:], "v1.80." + raw[3:], raw[:len(raw)-1] + "g"} {
		if _, ok := parseVaultLease(b); ok {
			t.Fatal("accepted malformed lease")
		}
	}
	// A responder that saved a successful signature, then one holding a
	// different private key, must both fail on the same loopback port.
	done := make(chan struct{})
	go func() {
		defer close(done)
		var replay []byte
		for i := 0; i < 4; i++ {
			c, e := server.Accept()
			if e != nil {
				return
			}
			c.SetDeadline(time.Now().Add(2 * time.Second))
			frame := make([]byte, 68)
			if _, e = io.ReadFull(c, frame); e != nil || string(frame[:4]) != "VFL1" || string(frame[4:36]) != string(id) {
				c.Close()
				return
			}
			switch i {
			case 0:
				replay = ed25519.Sign(key, frame)
				c.Write(replay)
			case 1:
				c.Write(replay)
			case 2:
				_, wrong, _ := ed25519.GenerateKey(rand.Reader)
				c.Write(ed25519.Sign(wrong, frame))
			}
			c.Close()
		}
	}()
	ctx := context.Background()
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/index.html", nil)
	approved, ok := lease.authorize(recorder, req)
	if !ok {
		t.Fatal("refused active lease")
	}
	if _, err := approved.Write([]byte("verified")); err != nil || recorder.Body.String() != "verified" {
		t.Fatal("lost approved response")
	}
	for _, kind := range []string{"replay", "wrong key", "upgrade"} {
		if kind == "upgrade" {
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "websocket")
		}
		denied := httptest.NewRecorder()
		_, ok = lease.authorize(denied, req)
		if ok || denied.Code != http.StatusServiceUnavailable || denied.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected response for %s", kind)
		}
	}
	if recorder.Code != http.StatusOK {
		t.Fatal("active route failed")
	}
	w := approved
	blocked := httptest.NewRecorder()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	interim := &leasedResponse{ResponseWriter: blocked, ctx: canceled, lease: lease, granted: time.Now()}
	interim.WriteHeader(http.StatusEarlyHints)
	if blocked.Code == http.StatusEarlyHints {
		t.Fatal("sent a revoked interim header")
	}
	w.granted = time.Now().Add(-2 * time.Second)
	if err := w.FlushError(); err != http.ErrAbortHandler || recorder.Flushed {
		t.Fatal("flushed a revoked stream")
	}
	func() {
		defer func() {
			if recover() != http.ErrAbortHandler {
				t.Fatal("did not abort stale stream")
			}
		}()
		w.Write([]byte("must never be sent"))
	}()
	<-done
	server.Close()
	if lease.allow(ctx) {
		t.Fatal("approved after shutdown")
	}
}
func TestVaultLeaseRefusesMalformedAtBind(t *testing.T) {
	bad := "invalid"
	var s shim
	fail := s.bindRoute(&boundRoute{}, proxyAddData{}, proxyRouteData{Prefix: "/", Dir: t.TempDir(), VaultLease: &bad})
	if fail == nil {
		t.Fatal("opened directory with malformed lease")
	}
}

// Optional interoperability test, driven by fieldd's disposable fixture.
func TestFielddVaultChallenge(t *testing.T) {
	raw := os.Getenv("VF_TEST_LEASE")
	if raw == "" {
		t.Skip("fieldd fixture only")
	}
	lease, ok := parseVaultLease(raw)
	if !ok || lease.allow(context.Background()) != (os.Getenv("VF_TEST_ALLOW") == "yes") {
		t.Fatal("unexpected fieldd authorization result")
	}
}
