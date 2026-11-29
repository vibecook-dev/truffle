package main

import (
	"bufio"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// rawLoopbackBackend accepts connections on loopback and hands each to serve.
func rawLoopbackBackend(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(15 * time.Second))
				serve(c)
			}()
		}
	}()
	return "http://" + l.Addr().String()
}

// rawRequestHead is an HTTP/1.1 request head, its lines exactly as given.
func rawRequestHead(target string, lines ...string) string {
	return "GET " + target + " HTTP/1.1\r\nHost: node.example.ts.net\r\n" + strings.Join(append(lines, ""), "\r\n") + "\r\n"
}

// dialAsTailnetPeer opens a connection to a loopback serve whose caller WhoIs
// resolves to identity (empty: an anonymous caller).
func dialAsTailnetPeer(t *testing.T, s *shim, base string, identity peerIdentityData) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(base, "http://"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	// Supply the verified identity at the WhoIs cache seam.
	s.storeCachedIdentity(conn.LocalAddr().String(), identity, time.Now())
	return conn
}

// publicServeOnLoopback adds a public serve of target to s on a loopback TLS
// listener whose connections carry the Funnel visitor 192.0.2.45, and returns
// a dialer for it.
func publicServeOnLoopback(t *testing.T, s *shim, id, target string) func(*testing.T) net.Conn {
	t.Helper()
	certs := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(certs.Close)
	cfg := &tls.Config{Certificates: certs.TLS.Certificates, NextProtos: []string{"http/1.1"}}
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d := proxyAddData{ID: id, ListenPort: 443, Funnel: true, Routes: []proxyRouteData{{Prefix: "/", TargetURL: target}}}
	s.startProxyAdd(nil, nil, d, func(bool, string) (net.Listener, error) { return testFunnelTLS{raw, cfg}, nil })
	waitForProxyEntry(t, s, id)
	clientTLS := certs.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	clientTLS.NextProtos = []string{"http/1.1"}
	return func(t *testing.T) net.Conn {
		t.Helper()
		conn, err := tls.Dial("tcp", raw.Addr().String(), clientTLS)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		return conn
	}
}

func receiveWithin[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

// TestWebSocketBridgedOnlyAfterBackendAccepts: the engine joins the caller's
// connection to the backend only after a 101 with Upgrade: websocket. Any
// other answer reaches the caller as one complete response, then both
// connections close, and nothing the caller sends afterwards reaches the
// backend. Each answer is checked on a tailnet serve and on a public one.
func TestWebSocketBridgedOnlyAfterBackendAccepts(t *testing.T) {
	const refusal = "HTTP/1.1 200 OK\r\nContent-Length: 15\r\n\r\nno upgrade here"
	for _, tc := range []struct {
		name, answer, want string
	}{
		{"200 kept alive", refusal, refusal},
		{"chunked refusal", "HTTP/1.1 426 Upgrade Required\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n",
			"HTTP/1.1 426 Upgrade Required\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n"},
		{"refusal and more bytes", refusal + "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nextra", refusal},
		{"101 to another protocol", "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n",
			"HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type seenRequest struct{ path, login, funnel string }
			seen := make(chan seenRequest, 8)
			// Reads requests for as long as the connection carries them.
			backend := rawLoopbackBackend(t, func(c net.Conn) {
				br := bufio.NewReader(c)
				for {
					req, err := http.ReadRequest(br)
					if err != nil {
						return
					}
					seen <- seenRequest{req.URL.Path, req.Header.Get(hdrUserLogin), req.Header.Get("Tailscale-Funnel-Request")}
					if _, err := io.WriteString(c, tc.answer); err != nil {
						return
					}
				}
			})
			tlsOff := false
			s, _, base := serveOnLoopback(t, proxyAddData{ID: "ws-tailnet", Tls: &tlsOff, Routes: []proxyRouteData{{Prefix: "/", TargetURL: backend}}})
			dialPublic := publicServeOnLoopback(t, s, "ws-public", backend)
			for _, kind := range []struct {
				name  string
				dial  func(*testing.T) net.Conn
				first seenRequest
			}{
				{"tailnet", func(t *testing.T) net.Conn {
					return dialAsTailnetPeer(t, s, base, peerIdentityData{LoginName: "alice@example.com"})
				}, seenRequest{"/chat", "alice@example.com", ""}},
				{"public", dialPublic, seenRequest{"/chat", "", "?1"}},
			} {
				t.Run(kind.name, func(t *testing.T) {
					conn := kind.dial(t)
					if _, err := io.WriteString(conn, rawRequestHead("/chat", "Connection: Upgrade", "Upgrade: websocket")); err != nil {
						t.Fatal(err)
					}
					got := make([]byte, len(tc.want))
					if _, err := io.ReadFull(conn, got); err != nil || string(got) != tc.want {
						t.Fatalf("answer = %q, %v; want %q", got, err, tc.want)
					}
					// The caller keeps writing on the same connection.
					_, _ = io.WriteString(conn, rawRequestHead("/admin", "Tailscale-User-Login: mallory@example.com"))
					_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
					if rest, err := io.ReadAll(conn); len(rest) > 0 || isTimeout(err) {
						t.Errorf("after the answer the caller read %q, %v; want the connection closed", rest, err)
					}
					if first := receiveWithin(t, seen, "the upgrade request"); first != kind.first {
						t.Errorf("upgrade request reached the backend as %+v, want %+v", first, kind.first)
					}
					select {
					case later := <-seen:
						t.Errorf("backend received a request after the answer: %+v", later)
					default:
					}
				})
			}
		})
	}
}

// TestAcceptedWebSocketUpgradeRelaysEveryByte: an interim 1xx, the backend's
// own 101 head and the bytes behind it in the same write reach the caller
// exactly as sent, and the two connections then carry data both ways.
func TestAcceptedWebSocketUpgradeRelaysEveryByte(t *testing.T) {
	const answer = "HTTP/1.1 103 Early Hints\r\nLink: </app.css>; rel=preload\r\n\r\n" +
		"HTTP/1.1 101 Switching Protocols\r\nupgrade: websocket\r\nconnection: Upgrade\r\nX-Odd:  kept as sent\r\n\r\n" +
		"first frame"
	backend := rawLoopbackBackend(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		if _, err := http.ReadRequest(br); err != nil {
			return
		}
		if _, err := io.WriteString(c, answer); err != nil {
			return
		}
		_, _ = io.Copy(c, br)
	})
	tlsOff := false
	s, _, base := serveOnLoopback(t, proxyAddData{ID: "ws-tailnet", Tls: &tlsOff, Routes: []proxyRouteData{{Prefix: "/", TargetURL: backend}}})
	dialPublic := publicServeOnLoopback(t, s, "ws-public", backend)
	for _, kind := range []struct {
		name string
		dial func(*testing.T) net.Conn
	}{
		{"tailnet", func(t *testing.T) net.Conn { return dialAsTailnetPeer(t, s, base, peerIdentityData{}) }},
		{"public", dialPublic},
	} {
		t.Run(kind.name, func(t *testing.T) {
			conn := kind.dial(t)
			if _, err := io.WriteString(conn, rawRequestHead("/socket", "Connection: Upgrade", "Upgrade: websocket")); err != nil {
				t.Fatal(err)
			}
			got := make([]byte, len(answer))
			if _, err := io.ReadFull(conn, got); err != nil || string(got) != answer {
				t.Fatalf("relayed %q, %v; want %q", got, err, answer)
			}
			for _, message := range []string{"ping", "and a longer second message"} {
				if _, err := io.WriteString(conn, message); err != nil {
					t.Fatal(err)
				}
				echo := make([]byte, len(message))
				if _, err := io.ReadFull(conn, echo); err != nil || string(echo) != message {
					t.Fatalf("bridged echo = %q, %v; want %q", echo, err, message)
				}
			}
		})
	}
}

// TestRetiredRouteClosesAWaitingUpgrade: a route replaced while its backend
// has not yet answered an upgrade closes both connections at once.
func TestRetiredRouteClosesAWaitingUpgrade(t *testing.T) {
	asked := make(chan struct{}, 1)
	backendClosed := make(chan error, 1)
	backend := rawLoopbackBackend(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		if _, err := http.ReadRequest(br); err != nil {
			return
		}
		asked <- struct{}{}
		_, err := br.ReadByte()
		backendClosed <- err
	})
	tlsOff := false
	s, _, base := serveOnLoopback(t, proxyAddData{ID: "ws-retired", Tls: &tlsOff, Routes: []proxyRouteData{{Prefix: "/", TargetURL: backend}}})
	conn := dialAsTailnetPeer(t, s, base, peerIdentityData{})
	if _, err := io.WriteString(conn, rawRequestHead("/socket", "Connection: Upgrade", "Upgrade: websocket")); err != nil {
		t.Fatal(err)
	}
	receiveWithin(t, asked, "the upgrade request")
	updateTestRoutes(t, s, "ws-retired", []proxyRouteData{})
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if rest, err := io.ReadAll(conn); len(rest) > 0 || isTimeout(err) {
		t.Errorf("caller read %q, %v; want its connection closed", rest, err)
	}
	if err := receiveWithin(t, backendClosed, "the backend connection to close"); err == nil || isTimeout(err) {
		t.Errorf("backend read = %v; want its connection closed", err)
	}
}

// TestUnansweredUpgradeClosesAtTheDeadline: a backend that takes the upgrade
// request and never answers holds neither connection past the answer
// deadline, and nothing the caller sends meanwhile reaches it.
func TestUnansweredUpgradeClosesAtTheDeadline(t *testing.T) {
	withUpgradeAnswerTimeout(t, 300*time.Millisecond)
	type held struct {
		extra int64
		err   error
	}
	results := make(chan held, 4)
	asked := make(chan struct{}, 4)
	backend := rawLoopbackBackend(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		if _, err := http.ReadRequest(br); err != nil {
			return
		}
		asked <- struct{}{}
		// Never answers; counts what else arrives until the connection ends.
		n, err := io.Copy(io.Discard, br)
		results <- held{n, err}
	})
	tlsOff := false
	s, _, base := serveOnLoopback(t, proxyAddData{ID: "ws-unanswered", Tls: &tlsOff, Routes: []proxyRouteData{{Prefix: "/", TargetURL: backend}}})
	dialPublic := publicServeOnLoopback(t, s, "ws-unanswered-public", backend)
	for _, kind := range []struct {
		name string
		dial func(*testing.T) net.Conn
	}{
		{"tailnet", func(t *testing.T) net.Conn { return dialAsTailnetPeer(t, s, base, peerIdentityData{}) }},
		{"public", dialPublic},
	} {
		t.Run(kind.name, func(t *testing.T) {
			conn := kind.dial(t)
			if _, err := io.WriteString(conn, rawRequestHead("/socket", "Connection: Upgrade", "Upgrade: websocket")); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			receiveWithin(t, asked, "the upgrade request")
			_, _ = io.WriteString(conn, "bytes the caller sends while it waits")
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			rest, err := io.ReadAll(conn)
			waited := time.Since(start)
			conn.Close()
			if len(rest) > 0 || isTimeout(err) {
				t.Errorf("caller read %q, %v after %v; want its connection closed at the deadline", rest, err, waited)
			}
			if waited < 200*time.Millisecond {
				t.Errorf("caller's connection closed after %v, before the deadline", waited)
			}
			got := receiveWithin(t, results, "the backend connection to end")
			if got.extra != 0 || isTimeout(got.err) {
				t.Errorf("backend received %d more bytes, %v; want none and its connection closed", got.extra, got.err)
			}
		})
	}
}
