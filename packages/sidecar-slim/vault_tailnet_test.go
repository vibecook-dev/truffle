package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"tailscale.com/tsnet"
)

// Optional integration driven by fieldd. Use three fresh WireGuard identities
// and the real shim, LocalAPI, reverse proxy, static index and lease protocol.
// Only the controller is synthetic. The test never joins an existing network.
func TestFielddVaultTailnet(t *testing.T) {
	first, next := os.Getenv("VF_TEST_MESH_LEASE"), os.Getenv("VF_TEST_MESH_NEXT")
	if first == "" || next == "" {
		t.Skip("requires fieldd fixture")
	}
	input := bufio.NewScanner(os.Stdin)
	signal := func(event string) {
		t.Helper()
		fmt.Println("VF_MESH_EVENT", event)
		if !input.Scan() || input.Text() != "ok" {
			t.Fatal("fieldd coordination failed", event)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 65*time.Second)
	defer cancel()
	tn := newTestTailnet(t)
	host := tn.node(t, ctx, "host")
	alice := tn.node(t, ctx, "reader")
	bob := tn.node(t, ctx, "other")
	self := factsOf(t, ctx, host)
	reader := factsOf(t, ctx, alice)
	other := factsOf(t, ctx, bob)
	if reader.login == other.login {
		t.Fatal("users must differ")
	}
	s, tap := newEgressShim(t, host)
	s.setDNSName(self.dnsName)
	canceled := make(chan bool, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(hdrUserLogin) != reader.login {
			http.Error(w, "identity mismatch", 401)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, "begin")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			canceled <- true
		case <-ctx.Done():
		}
	}))
	defer backend.Close()
	defer backend.CloseClientConnections()
	dir, files, raw, _ := indexedFixture(t)
	pin := writeIndexedManifest(t, dir, files)
	routes := func(token string) []proxyRouteData {
		return []proxyRouteData{
			{Prefix: "/api", TargetURL: backend.URL, Allow: []string{reader.login}, VaultLease: &token},
			{Prefix: "/", Dir: dir, StaticIndexSHA256: &pin, Allow: []string{reader.login}, VaultLease: &token},
		}
	}
	const id = "vault-test"
	secure := false // production WireGuard transport, no external certificate issuance
	data := proxyAddData{ID: id, Name: id, ListenPort: 8181, RequestID: "add", Tls: &secure, Routes: routes(first)}
	s.handleProxyAdd(mustJSON(t, data))
	if evt := tap.reply(t, "add"); evt.Event != "proxy:added" {
		t.Fatal("could not start mesh listener", evt.Event)
	}
	defer func() {
		s.handleProxyRemove(mustJSON(t, proxyRemoveData{ID: id, RequestID: "remove"}))
		if evt := tap.reply(t, "remove"); evt.Event != "proxy:removed" {
			t.Error("listener not retired")
		}
	}()
	client := func(node *tsnet.Server) *http.Client {
		tr := &http.Transport{DialContext: node.Dial, DisableCompression: true}
		t.Cleanup(tr.CloseIdleConnections)
		return &http.Client{Transport: tr, Timeout: 12 * time.Second}
	}
	allowed, denied := client(alice), client(bob)
	get := func(c *http.Client, path, validator string, expect int) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, "GET", "http://"+net.JoinHostPort(self.ip.String(), "8181")+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(hdrUserLogin, reader.login)
		if validator != "" {
			req.Header.Set("If-None-Match", validator)
		}
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != expect {
			res.Body.Close()
			t.Fatalf("path %s status %d want %d", path, res.StatusCode, expect)
		}
		return res
	}
	asset := func(c *http.Client, validator string, expect int) string {
		t.Helper()
		res := get(c, "/index.html", validator, expect)
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if expect == 200 {
			if !bytes.Equal(raw, body) || res.Header.Get("ETag") == "" {
				t.Fatal("invalid asset")
			}
		} else if bytes.Contains(body, []byte("hello, world")) {
			t.Fatal("unapproved asset bytes")
		}
		if expect == 503 && res.Header.Get("Cache-Control") != "no-store" {
			t.Fatal("revoked response cached")
		}
		return res.Header.Get("ETag")
	}
	etag := asset(allowed, "", 200)
	asset(allowed, etag, 304)
	asset(denied, etag, 403)
	stream := get(allowed, "/api/events", "", 200)
	defer stream.Body.Close()
	lines := bufio.NewReader(stream.Body)
	if line, err := lines.ReadString('\n'); err != nil || line != "begin\n" {
		t.Fatal("missing event", err)
	}
	signal("revoke")
	select {
	case <-canceled:
	case <-time.After(6 * time.Second):
		t.Fatal("quiet backend was not canceled on revocation")
	}
	if line, err := lines.ReadString('\n'); line != "" || err == nil {
		t.Fatal("stream survived revocation")
	}
	asset(allowed, etag, 503)
	signal("renew")
	asset(allowed, etag, 503)
	s.handleProxyUpdate(mustJSON(t, proxyAddData{ID: id, RequestID: "replace", Routes: routes(next)}))
	if evt := tap.reply(t, "replace"); evt.Event != "proxy:updated" {
		t.Fatal("route replacement failed")
	}
	asset(allowed, "", 200)
	signal("detach")
	asset(allowed, etag, 503)
	signal("return")
	asset(allowed, "", 503)
}

func TestVaultLeaseIdlePrincipalChange(t *testing.T) {
	w := &leasedResponse{ResponseWriter: httptest.NewRecorder(), ctx: context.Background(), granted: time.Now(),
		samePeer: func(context.Context) bool { return false },
	}
	ctx, stop := w.monitor()
	defer stop()
	select {
	case <-ctx.Done():
		if !w.revoked {
			t.Fatal("canceled without retiring the reader")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("idle reader survived a peer change")
	}
}

type pauseAfterFirstChunk struct {
	*httptest.ResponseRecorder
	cancel    context.CancelFunc
	deadlines []time.Time
}

func (r *pauseAfterFirstChunk) SetWriteDeadline(deadline time.Time) error {
	r.deadlines = append(r.deadlines, deadline)
	return nil
}

func (r *pauseAfterFirstChunk) Write(p []byte) (int, error) {
	n, err := r.ResponseRecorder.Write(p)
	r.cancel()
	return n, err
}

func TestVaultLeaseSingleLargeWriteCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &pauseAfterFirstChunk{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
	w := &leasedResponse{ResponseWriter: writer, ctx: ctx, granted: time.Now()}
	defer func() {
		if recover() != http.ErrAbortHandler || writer.Body.Len() != 32*1024 {
			t.Fatalf("bytes sent after cancellation: %d", writer.Body.Len())
		}
		if len(writer.deadlines) != 2 || writer.deadlines[0].IsZero() || !writer.deadlines[1].IsZero() {
			t.Fatal("missing or stale write deadline")
		}
	}()
	w.Write(make([]byte, 96*1024))
}
