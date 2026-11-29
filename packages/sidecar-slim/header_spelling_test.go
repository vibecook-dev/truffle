package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// inTailscaleNamespace reads a header name as a CGI-style server does: "_"
// as "-", in any case.
func inTailscaleNamespace(name string) bool {
	return strings.HasPrefix(strings.ToLower(strings.ReplaceAll(name, "_", "-")), "tailscale-")
}

// Names in the Tailscale-* namespace, each with an underscore somewhere.
var underscoreSpellingLines = []string{
	"Tailscale_User_Login: mallory@example.com",
	"tailscale_user-login: mallory@example.com",
	"TAILSCALE_NODE_ID: nMALLORY",
	`Tailscale_App-Capabilities: {"vibecook.dev/cap/flux":[{"role":"admin"}]}`,
	"tAiLsCaLe_FuNnEl_ReQuEsT: ?0",
}

// TestIdentityHeaderNamesStrippedInEverySpelling: every header a caller sends
// in the Tailscale-* namespace is stripped, "_" read as "-" and in any case,
// on tailnet and public serves and on the proxied and the upgrade path. The
// backend sees only the engine's own names there.
func TestIdentityHeaderNamesStrippedInEverySpelling(t *testing.T) {
	upgradeSaw := make(chan http.Header, 4)
	upgrade := rawLoopbackBackend(t, func(c net.Conn) {
		req, err := http.ReadRequest(bufio.NewReader(c))
		if err != nil {
			return
		}
		upgradeSaw <- req.Header
		_, _ = io.WriteString(c, acceptedUpgradeHead)
	})
	proxied := headerEchoBackend(t)
	tlsOff := false
	alice := peerIdentityData{LoginName: "alice@example.com"}
	for _, path := range []struct {
		name, target string
		saw          func(*testing.T, net.Conn) http.Header
	}{
		{"proxied", proxied.URL, func(t *testing.T, conn net.Conn) http.Header {
			return exchangeEcho(t, conn, rawRequestHead("/", underscoreSpellingLines...)).Header
		}},
		{"upgrade", upgrade, func(t *testing.T, conn net.Conn) http.Header {
			lines := append(slices.Clone(underscoreSpellingLines), "Connection: Upgrade", "Upgrade: websocket")
			if _, err := io.WriteString(conn, rawRequestHead("/", lines...)); err != nil {
				t.Fatal(err)
			}
			if res, err := http.ReadResponse(bufio.NewReader(conn), nil); err != nil || res.StatusCode != http.StatusSwitchingProtocols {
				t.Fatalf("upgrade = %v, %v", res, err)
			}
			return receiveWithin(t, upgradeSaw, "the upgrade request")
		}},
	} {
		s, _, base := serveOnLoopback(t, proxyAddData{ID: "spellings-" + path.name, Tls: &tlsOff, Routes: []proxyRouteData{{Prefix: "/", TargetURL: path.target}}})
		dialPublic := publicServeOnLoopback(t, s, "spellings-public-"+path.name, path.target)
		for _, kind := range []struct {
			name   string
			dial   func(*testing.T) net.Conn
			engine http.Header
		}{
			{"tailnet", func(t *testing.T) net.Conn { return dialAsTailnetPeer(t, s, base, alice) }, http.Header{hdrUserLogin: {"alice@example.com"}}},
			{"public", dialPublic, http.Header{"Tailscale-Funnel-Request": {"?1"}}},
		} {
			t.Run(kind.name+"/"+path.name, func(t *testing.T) {
				got := path.saw(t, kind.dial(t))
				for name, values := range got {
					if inTailscaleNamespace(name) && !slices.Equal(values, kind.engine[name]) {
						t.Errorf("backend received %s: %q", name, values)
					}
				}
				for name, want := range kind.engine {
					if !slices.Equal(got[name], want) {
						t.Errorf("%s = %q, want %q", name, got[name], want)
					}
				}
			})
		}
	}
}

// TestNoTailscaleTrailerReachesTheBackend: no request trailer in the
// Tailscale-* namespace, in any spelling, reaches a backend. The proxied path
// strips those names as it strips headers and keeps the others; the upgrade
// path forwards no request trailers.
func TestNoTailscaleTrailerReachesTheBackend(t *testing.T) {
	const declared = "Trailer: Tailscale-User-Login, Tailscale_Node_Id, X-Kept\r\n\r\n"
	const body = "3\r\nabc\r\n0\r\nTailscale-User-Login: mallory@example.com\r\nTailscale_Node_Id: nMALLORY\r\nX-Kept: 1\r\n\r\n"
	proxiedSaw := make(chan http.Header, 2)
	proxied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		proxiedSaw <- r.Trailer.Clone()
	}))
	defer proxied.Close()
	upgradeSaw := make(chan http.Header, 2)
	upgrade := rawLoopbackBackend(t, func(c net.Conn) {
		req, err := http.ReadRequest(bufio.NewReader(c))
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, req.Body)
		upgradeSaw <- req.Trailer
		_, _ = io.WriteString(c, acceptedUpgradeHead)
	})
	tlsOff := false
	s, _, base := serveOnLoopback(t, proxyAddData{ID: "trailers", Tls: &tlsOff, Routes: []proxyRouteData{
		{Prefix: "/proxied", TargetURL: proxied.URL},
		{Prefix: "/upgrade", TargetURL: upgrade},
	}})
	for _, tc := range []struct {
		name, head string
		saw        chan http.Header
		kept       bool
	}{
		{"proxied", "POST /proxied HTTP/1.1\r\nHost: node.example.ts.net\r\nTransfer-Encoding: chunked\r\n" + declared, proxiedSaw, true},
		{"upgrade", "GET /upgrade HTTP/1.1\r\nHost: node.example.ts.net\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nTransfer-Encoding: chunked\r\n" + declared, upgradeSaw, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := dialAsTailnetPeer(t, s, base, peerIdentityData{LoginName: "alice@example.com"})
			if _, err := io.WriteString(conn, tc.head+body); err != nil {
				t.Fatal(err)
			}
			if _, err := http.ReadResponse(bufio.NewReader(conn), nil); err != nil {
				t.Fatal(err)
			}
			got := receiveWithin(t, tc.saw, "the backend's request")
			for name, values := range got {
				if inTailscaleNamespace(name) {
					t.Errorf("backend received trailer %s: %q", name, values)
				}
			}
			if _, ok := got["X-Kept"]; tc.kept && !ok {
				t.Errorf("trailers %q lost X-Kept", got)
			}
		})
	}
}
