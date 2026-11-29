package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tailscale.com/ipn"
)

// testFunnelVisitors stands in for tsnet's Funnel listener. Each test dialer
// first writes one line, read here a byte at a time so no TLS bytes are taken:
// a visitor address, carried as FunnelConn.Src the way Tailscale's relay
// does, or the name of a connection shape the real listener should never
// return.
type testFunnelVisitors struct {
	net.Listener
	cfg *tls.Config
}

func (l testFunnelVisitors) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, err := readTestPreamble(c)
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("test preamble: %w", err)
	}
	switch line {
	case "plain":
		return c, nil
	case "no-funnel":
		return tls.Server(c, l.cfg), nil
	case "no-source":
		return tls.Server(&ipn.FunnelConn{Conn: c}, l.cfg), nil
	}
	src, err := netip.ParseAddrPort(line)
	if err != nil {
		c.Close()
		return nil, err
	}
	return tls.Server(&ipn.FunnelConn{Conn: c, Src: src}, l.cfg), nil
}

func readTestPreamble(c net.Conn) (string, error) {
	var line []byte
	b := make([]byte, 1)
	for len(line) < 64 {
		if _, err := c.Read(b); err != nil {
			return "", err
		}
		if b[0] == '\n' {
			return string(line), nil
		}
		line = append(line, b[0])
	}
	return "", errors.New("preamble too long")
}

// dialTestVisitor opens a connection as visitor (or a named odd shape) and
// sends nothing more.
func dialTestVisitor(t *testing.T, addr, visitor string) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if _, err := io.WriteString(c, visitor+"\n"); err != nil {
		t.Fatal(err)
	}
	return c
}

// readClosed reads from a connection that sent no ClientHello. The door
// closing it at accept gives io.EOF at once; a TLS handshake would wait.
func readClosed(c net.Conn) error {
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err := c.Read(make([]byte, 1))
	return err
}

// testVisitorClient is a browser at visitor: each connection it dials first
// names that address to the fake Funnel listener.
func testVisitorClient(certs *httptest.Server, visitor string, h2 bool) *http.Client {
	transport := certs.Client().Transport.(*http.Transport).Clone()
	transport.ForceAttemptHTTP2 = h2
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if _, err := io.WriteString(c, visitor+"\n"); err != nil {
			c.Close()
			return nil, err
		}
		return c, nil
	}
	return &http.Client{Transport: transport, Timeout: 3 * time.Second}
}

// startTestFunnel serves routes publicly through the real proxy path, on a
// loopback listener that plays tsnet's Funnel listener.
func startTestFunnel(t *testing.T, id string, routes []proxyRouteData) (*shim, *funnelListener, string, *httptest.Server) {
	t.Helper()
	certs := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(certs.Close)
	cfg := &tls.Config{Certificates: certs.TLS.Certificates, NextProtos: []string{"h2", "http/1.1"}}
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	l := &funnelListener{Listener: testFunnelVisitors{raw, cfg}, cfg: cfg, slots: make(chan struct{}, funnelConnLimit), done: make(chan struct{}), configMu: &mu}
	s := newTestShim()
	t.Cleanup(s.handleStop)
	s.setDNSName("test.example.ts.net")
	d := proxyAddData{ID: id, ListenPort: 443, Funnel: true, Routes: routes}
	s.startProxyAdd(nil, nil, d, func(bool, string) (net.Listener, error) { return l, nil })
	waitForProxyEntry(t, s, id)
	return s, l, raw.Addr().String(), certs
}

func echoHeadersBackend(t *testing.T) *httptest.Server {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { json.NewEncoder(w).Encode(r.Header) }))
	t.Cleanup(backend.Close)
	return backend
}

type testLogBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *testLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *testLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func captureTestLog(t *testing.T) *testLogBuffer {
	logs := &testLogBuffer{}
	prev := log.Writer()
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(prev) })
	return logs
}

// waitForCloseLine waits for the one line a public listener logs on closing,
// and checks that nothing was logged per connection.
func waitForCloseLine(t *testing.T, logs *testLogBuffer, id string) string {
	t.Helper()
	want := "Funnel listener " + id + " closed with "
	deadline := time.Now().Add(5 * time.Second)
	for {
		var found []string
		text := logs.String()
		for _, line := range strings.Split(text, "\n") {
			if strings.Contains(line, want) {
				found = append(found, line)
			}
		}
		if strings.Contains(text, "TLS handshake error") {
			t.Fatalf("a connection was logged on its own:\n%s", text)
		}
		switch {
		case len(found) > 1:
			t.Fatalf("more than one close line:\n%s", text)
		case len(found) == 1:
			return found[0]
		case time.Now().After(deadline):
			t.Fatalf("no close line:\n%s", text)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// One address must not be able to hold the public door, which every app the
// node shares publicly goes through. While it holds funnelConnLimit
// connections, a second visitor is still served, and the first visitor's
// further connections are closed at accept, before any TLS work.
func TestFunnelOneVisitorCannotHoldTheDoor(t *testing.T) {
	logs := captureTestLog(t)
	backend := echoHeadersBackend(t)
	s, _, addr, certs := startTestFunnel(t, "door", []proxyRouteData{{Prefix: "/", TargetURL: backend.URL}})
	// Connections that never begin TLS: each keeps whatever it was given.
	for i := range funnelConnLimit {
		dialTestVisitor(t, addr, fmt.Sprintf("198.51.100.7:%d", 1000+i))
	}
	client := testVisitorClient(certs, "203.0.113.9:443", true)
	defer client.CloseIdleConnections()
	res, err := client.Get("https://" + addr + "/")
	if err != nil {
		t.Fatalf("one visitor holding %d connections kept another out: %v", funnelConnLimit, err)
	}
	var h http.Header
	err = json.NewDecoder(res.Body).Decode(&h)
	res.Body.Close()
	if err != nil || res.ProtoMajor != 2 || h.Get("X-Forwarded-For") != "203.0.113.9" {
		t.Fatalf("%s %v headers: %v", res.Proto, err, h)
	}
	more := dialTestVisitor(t, addr, "198.51.100.7:2000")
	if err := readClosed(more); !errors.Is(err, io.EOF) {
		t.Fatalf("a further connection from the full visitor was not closed at accept: %v", err)
	}
	s.handleStop()
	if line := waitForCloseLine(t, logs, "door"); !strings.Contains(line, " connections over the per-visitor limit") {
		t.Fatalf("close line: %q", line)
	}
}

// A connection the Funnel listener should never return is closed and counted,
// and the door stays open for the next visitor.
func TestFunnelMalformedConnectionIsDropped(t *testing.T) {
	logs := captureTestLog(t)
	backend := echoHeadersBackend(t)
	s, _, addr, certs := startTestFunnel(t, "odd", []proxyRouteData{{Prefix: "/", TargetURL: backend.URL}})
	client := testVisitorClient(certs, "203.0.113.9:443", true)
	defer client.CloseIdleConnections()
	shapes := []string{"plain", "no-funnel", "no-source"}
	for _, shape := range shapes {
		if err := readClosed(dialTestVisitor(t, addr, shape)); !errors.Is(err, io.EOF) {
			t.Fatalf("%s connection was not closed: %v", shape, err)
		}
		// A fresh connection, so the request is accepted after the odd one.
		client.CloseIdleConnections()
		res, err := client.Get("https://" + addr + "/")
		if err != nil {
			t.Fatalf("after a %s connection the next visitor was not served: %v", shape, err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("after a %s connection: %s", shape, res.Status)
		}
	}
	s.handleStop()
	if line := waitForCloseLine(t, logs, "odd"); !strings.Contains(line, fmt.Sprintf("%d malformed connections", len(shapes))) {
		t.Fatalf("close line: %q", line)
	}
}

// openByVisitor reads the listener's accounting: open connections per visitor
// key, and the slots held.
func openByVisitor(l *funnelListener) (map[string]int, int) {
	l.visitorMu.Lock()
	defer l.visitorMu.Unlock()
	open := make(map[string]int, len(l.visitors))
	for key, n := range l.visitors {
		open[key.String()] = n
	}
	return open, len(l.slots)
}

// waitForOpen waits until the listener counts exactly want, with one slot per
// open connection plus the one an Accept waiting for the next takes first.
func waitForOpen(t *testing.T, l *funnelListener, want map[string]int, waiting int) {
	t.Helper()
	slots := waiting
	for _, n := range want {
		slots += n
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		open, held := openByVisitor(l)
		if maps.Equal(open, want) && held == slots {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("open %v with %d slots, want %v with %d", open, held, want, slots)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The per-visitor limit counts an IPv4 address (IPv4-mapped included) or an
// IPv6 /64, refuses over it at accept, and gets each count back exactly once.
func TestFunnelVisitorLimit(t *testing.T) {
	if funnelVisitorConnLimit != 32 || funnelConnLimit != 256 {
		t.Fatalf("limits: %d per visitor, %d in all", funnelVisitorConnLimit, funnelConnLimit)
	}
	base, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	l := &funnelListener{Listener: testFunnelVisitors{base, &tls.Config{}}, cfg: &tls.Config{}, slots: make(chan struct{}, funnelConnLimit), done: make(chan struct{}), configMu: &mu}
	defer l.Close()
	accepted := make(chan net.Conn)
	stopped := make(chan error, 1)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				stopped <- err
				return
			}
			accepted <- c
		}
	}()
	addr := base.Addr().String()
	var held []net.Conn
	admit := func(visitor string) net.Conn {
		t.Helper()
		dialTestVisitor(t, addr, visitor)
		select {
		case c := <-accepted:
			held = append(held, c)
			return c
		case <-time.After(2 * time.Second):
			t.Fatalf("%s was not admitted", visitor)
			return nil
		}
	}
	refuse := func(visitor string) {
		t.Helper()
		before := l.refused.Load()
		if err := readClosed(dialTestVisitor(t, addr, visitor)); !errors.Is(err, io.EOF) {
			t.Fatalf("%s was not closed at accept: %v", visitor, err)
		}
		if got := l.refused.Load(); got != before+1 {
			t.Fatalf("%s: refused %d, want %d", visitor, got, before+1)
		}
	}

	var first []net.Conn
	for i := range funnelVisitorConnLimit {
		first = append(first, admit(fmt.Sprintf("198.51.100.7:%d", 1000+i)))
	}
	refuse("198.51.100.7:2000")
	refuse("[::ffff:198.51.100.7]:2001")
	admit("198.51.100.8:1000")
	for i := range funnelVisitorConnLimit {
		admit(fmt.Sprintf("[2001:db8:1:2:%x::1]:443", i))
	}
	refuse("[2001:db8:1:2:ffff:ffff:ffff:ffff]:443")
	admit("[2001:db8:1:3::1]:443")
	open := map[string]int{"198.51.100.7/32": 32, "198.51.100.8/32": 1, "2001:db8:1:2::/64": 32, "2001:db8:1:3::/64": 1}
	waitForOpen(t, l, open, 1)

	// A malformed connection is counted, and the next visitor still gets in.
	if err := readClosed(dialTestVisitor(t, addr, "no-source")); !errors.Is(err, io.EOF) || l.malformed.Load() != 1 {
		t.Fatalf("malformed connection: %v, counted %d", err, l.malformed.Load())
	}
	admit("198.51.100.9:1000")
	open["198.51.100.9/32"] = 1

	// Closing twice gives back once, whether through TLS or beneath it.
	first[0].Close()
	first[0].Close()
	first[1].(*tls.Conn).NetConn().Close()
	first[1].Close()
	open["198.51.100.7/32"] = 30
	waitForOpen(t, l, open, 1)
	admit("198.51.100.7:3000")
	admit("198.51.100.7:3001")
	refuse("198.51.100.7:3002")
	open["198.51.100.7/32"] = 32
	waitForOpen(t, l, open, 1)

	// Closing the listener leaves open connections counted until they close.
	l.Close()
	select {
	case err := <-stopped:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Accept after close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("closing the listener did not end Accept")
	}
	waitForOpen(t, l, open, 0)
	for _, c := range held {
		c.Close()
	}
	waitForOpen(t, l, nil, 0)
}

type testRepeatListener struct {
	calls atomic.Int64
	next  func() (net.Conn, error)
}

func (l *testRepeatListener) Accept() (net.Conn, error) { l.calls.Add(1); return l.next() }
func (l *testRepeatListener) Close() error              { return nil }
func (l *testRepeatListener) Addr() net.Addr            { return testListenerAddr("repeat") }

// Accept neither spins on a listener that keeps returning malformed
// connections nor hides the listener's own errors, and a closing listener
// ends an Accept that waits for a slot.
func TestFunnelAcceptNeitherSpinsNorSwallows(t *testing.T) {
	newListener := func(ln net.Listener, slots int) *funnelListener {
		var mu sync.Mutex
		return &funnelListener{Listener: ln, cfg: &tls.Config{}, slots: make(chan struct{}, slots), done: make(chan struct{}), configMu: &mu}
	}
	acceptAsync := func(l *funnelListener) <-chan error {
		result := make(chan error, 1)
		go func() {
			c, err := l.Accept()
			if c != nil {
				c.Close()
			}
			result <- err
		}()
		return result
	}

	odd := &testRepeatListener{next: func() (net.Conn, error) { c, _ := net.Pipe(); return c, nil }}
	l := newListener(odd, funnelConnLimit)
	result := acceptAsync(l)
	time.Sleep(300 * time.Millisecond)
	select {
	case err := <-result:
		t.Fatalf("Accept returned %v for a malformed connection", err)
	default:
	}
	l.Close()
	select {
	case err := <-result:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Accept after close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("closing did not end an Accept backing off")
	}
	if calls := odd.calls.Load(); calls > 20 || l.malformed.Load() != uint64(calls) || len(l.slots) != 0 {
		t.Fatalf("%d accepts, %d counted, %d slots held in 300 ms", calls, l.malformed.Load(), len(l.slots))
	}

	failed := errors.New("listener failed")
	l = newListener(&testRepeatListener{next: func() (net.Conn, error) { return nil, failed }}, funnelConnLimit)
	if c, err := l.Accept(); c != nil || err != failed || len(l.slots) != 0 {
		t.Fatalf("listener error came back as %v, %v with %d slots", c, err, len(l.slots))
	}

	idle := &testRepeatListener{next: func() (net.Conn, error) { return nil, errors.New("unreachable") }}
	l = newListener(idle, 1)
	l.slots <- struct{}{}
	result = acceptAsync(l)
	select {
	case err := <-result:
		t.Fatalf("Accept returned %v with no free slot", err)
	case <-time.After(50 * time.Millisecond):
	}
	l.Close()
	select {
	case err := <-result:
		if !errors.Is(err, net.ErrClosed) || idle.calls.Load() != 0 {
			t.Fatalf("Accept after close: %v, %d accepts", err, idle.calls.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("closing did not end an Accept waiting for a slot")
	}
}

// openTestWebSocket upgrades /ws over HTTP/1.1 as visitor.
func openTestWebSocket(t *testing.T, addr string, certs *httptest.Server, visitor string) *tls.Conn {
	t.Helper()
	cfg := certs.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	cfg.ServerName, _, _ = net.SplitHostPort(addr)
	cfg.NextProtos = []string{"http/1.1"}
	c := tls.Client(dialTestVisitor(t, addr, visitor), cfg)
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(4 * time.Second))
	fmt.Fprint(c, "GET /ws HTTP/1.1\r\nHost: test\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil || res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade %v %v", res, err)
	}
	return c
}

func getAsVisitor(t *testing.T, client *http.Client, url string) (*http.Response, http.Header) {
	t.Helper()
	res, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	var h http.Header
	if err == nil {
		err = json.Unmarshal(body, &h)
	}
	if err != nil {
		t.Fatal(err)
	}
	return res, h
}

// Every way a public connection ends gives its slot and its visitor's count
// back exactly once: the HTTP server's own close on HTTP/1.1 and HTTP/2, a
// failed TLS handshake, a hijacked WebSocket closed by the visitor or by
// proxy:update retiring its route, and the listener closing with connections
// open.
func TestFunnelSlotsReturnOnEveryClose(t *testing.T) {
	socket := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		fmt.Fprint(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		rw.Flush()
		io.Copy(io.Discard, c)
	}))
	defer socket.Close()
	backend := echoHeadersBackend(t)
	routes := []proxyRouteData{{Prefix: "/ws", TargetURL: socket.URL}, {Prefix: "/", TargetURL: backend.URL}}
	s, l, addr, certs := startTestFunnel(t, "count", routes)
	const serving = 1 // the slot taken by Serve's Accept waiting for the next

	// An IPv6 visitor is counted by its /64 and forwarded as itself.
	for _, proto := range []int{1, 2} {
		client := testVisitorClient(certs, "[2001:db8:1:2::1]:443", proto == 2)
		res, h := getAsVisitor(t, client, "https://"+addr+"/")
		if res.ProtoMajor != proto || h.Get("X-Forwarded-For") != "2001:db8:1:2::1" {
			t.Fatalf("%s headers: %v", res.Proto, h)
		}
		waitForOpen(t, l, map[string]int{"2001:db8:1:2::/64": 1}, serving)
		client.CloseIdleConnections()
		waitForOpen(t, l, nil, serving)
	}

	// Failed handshakes: plaintext HTTP, which net/http answers and then
	// closes beneath TLS and through it, and a visitor gone before TLS.
	plain := dialTestVisitor(t, addr, "198.51.100.7:1000")
	io.WriteString(plain, "GET / HTTP/1.1\r\nHost: test\r\n\r\n")
	_ = plain.SetReadDeadline(time.Now().Add(3 * time.Second))
	if reply, err := io.ReadAll(plain); err != nil || !strings.HasPrefix(string(reply), "HTTP/1.0 400") {
		t.Fatalf("plaintext reply %q, %v", reply, err)
	}
	dialTestVisitor(t, addr, "198.51.100.7:1001").Close()
	waitForOpen(t, l, nil, serving)

	// A hijacked WebSocket, closed by the visitor, then one closed by
	// retiring its route.
	ws := openTestWebSocket(t, addr, certs, "198.51.100.8:1000")
	waitForOpen(t, l, map[string]int{"198.51.100.8/32": 1}, serving)
	ws.Close()
	waitForOpen(t, l, nil, serving)
	ws = openTestWebSocket(t, addr, certs, "198.51.100.8:1001")
	waitForOpen(t, l, map[string]int{"198.51.100.8/32": 1}, serving)
	updateTestRoutes(t, s, "count", routes[1:])
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := ws.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("retired WebSocket read %v", err)
	}
	waitForOpen(t, l, nil, serving)

	// The listener closing with a WebSocket, an HTTP/2 connection and one
	// before its handshake open.
	updateTestRoutes(t, s, "count", routes)
	openTestWebSocket(t, addr, certs, "198.51.100.8:1002")
	client := testVisitorClient(certs, "[2001:db8:1:2::2]:443", true)
	defer client.CloseIdleConnections()
	getAsVisitor(t, client, "https://"+addr+"/")
	dialTestVisitor(t, addr, "198.51.100.7:1002")
	waitForOpen(t, l, map[string]int{"198.51.100.8/32": 1, "2001:db8:1:2::/64": 1, "198.51.100.7/32": 1}, serving)
	s.handleStop()
	waitForOpen(t, l, nil, 0)
}

func TestFunnelCloseCounts(t *testing.T) {
	logger, l := &funnelErrorLog{}, &funnelListener{}
	if got := logger.closeCounts(l); got != "" {
		t.Fatalf("nothing to report, got %q", got)
	}
	logger.Write([]byte("http: TLS handshake error from test"))
	l.refused.Add(3)
	if got := logger.closeCounts(l); got != "1 failed TLS handshakes, 3 connections over the per-visitor limit" {
		t.Fatalf("got %q", got)
	}
	l.malformed.Add(2)
	if got := logger.closeCounts(l); got != "1 failed TLS handshakes, 3 connections over the per-visitor limit, 2 malformed connections" {
		t.Fatalf("got %q", got)
	}
	if got := logger.closeCounts(newTrackingListener()); got != "1 failed TLS handshakes" {
		t.Fatalf("a private listener: %q", got)
	}
}
