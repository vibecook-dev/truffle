package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The request headers the engine sets for a tailnet serve's backend.
var tailnetEngineHeaders = []string{hdrUserLogin, hdrUserName, hdrProfilePic, hdrNodeID, hdrNodeName, hdrAppCapabilities, "X-Forwarded-Proto"}

// What a backend received, as headerEchoBackend reports it.
type echoedRequest struct {
	Host     string
	Path     string
	RawQuery string
	Header   http.Header
}

func headerEchoBackend(t *testing.T) *httptest.Server {
	t.Helper()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(echoedRequest{r.Host, r.URL.Path, r.URL.RawQuery, r.Header})
	}))
	t.Cleanup(b.Close)
	return b
}

// exchangeEcho writes head and decodes headerEchoBackend's answer.
func exchangeEcho(t *testing.T, conn net.Conn, head string) echoedRequest {
	t.Helper()
	if _, err := io.WriteString(conn, head); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	var v echoedRequest
	if err := json.NewDecoder(res.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func compareHeaderValues(t *testing.T, got, want http.Header, names []string) {
	t.Helper()
	for _, name := range names {
		if g, w := got.Values(name), want.Values(name); !slices.Equal(g, w) {
			t.Errorf("%s = %q, want %q", name, g, w)
		}
	}
}

var aliceIdentity = peerIdentityData{
	LoginName: "alice@example.com", DisplayName: "Alice", ProfilePicURL: "https://example.com/alice.png",
	NodeID: "nALICE", DNSName: "alice-laptop.tail1234.ts.net",
	CapMap: map[string][]json.RawMessage{fluxCap: {json.RawMessage(`{"role":"kid"}`)}},
}

// What the engine sets for aliceIdentity on a serve that accepts fluxCap.
var aliceEngineHeaders = http.Header{
	hdrUserLogin: {"alice@example.com"}, hdrUserName: {"Alice"}, hdrProfilePic: {"https://example.com/alice.png"},
	hdrNodeID: {"nALICE"}, hdrNodeName: {"alice-laptop.tail1234.ts.net"},
	hdrAppCapabilities: {`{"vibecook.dev/cap/flux":[{"role":"kid"}]}`}, "X-Forwarded-Proto": {"http"},
}

// Each engine header, sent by the caller with a forged value.
var forgedEngineHeaderLines = []string{
	"Tailscale-User-Login: mallory@example.com",
	"Tailscale-User-Name: Mallory",
	"Tailscale-User-Profile-Pic: https://example.com/mallory.png",
	"Tailscale-Node-Id: nMALLORY",
	"Tailscale-Node-Name: mallory.tail1234.ts.net",
	`Tailscale-App-Capabilities: {"vibecook.dev/cap/flux":[{"role":"admin"}]}`,
	"X-Forwarded-Proto: https",
}

// TestTailnetServeKeepsItsForwardingHeaders pins what a tailnet serve's
// backend receives beside the engine's own headers: the Host rewrite,
// stripPrefix, the query as the caller sent it, X-Forwarded-For with the peer
// appended to the caller's, the caller's Forwarded and X-Forwarded-Host, no
// X-Forwarded-Host of the engine's own, and the caller's Connection options
// applied to its own headers. It passed on the Director-mode proxy too.
func TestTailnetServeKeepsItsForwardingHeaders(t *testing.T) {
	backend := headerEchoBackend(t)
	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	tlsOff := false
	s, _, base := serveOnLoopback(t, proxyAddData{ID: "forwarding", Tls: &tlsOff, Routes: []proxyRouteData{
		{Prefix: "/api", TargetURL: backend.URL + "?pinned=1", StripPrefix: true},
		{Prefix: "/", TargetURL: backend.URL},
	}})
	identity := aliceIdentity
	identity.CapMap = nil
	want := func(extra http.Header) http.Header {
		h := aliceEngineHeaders.Clone()
		h.Del(hdrAppCapabilities)
		h.Set("Accept-Encoding", "gzip")
		for name, values := range extra {
			h[name] = values
		}
		return h
	}
	forwarding := []string{
		"X-Forwarded-For: 198.51.100.7", "X-Forwarded-For: 203.0.113.9, 192.0.2.1",
		"X-Forwarded-Host: caller.example", "Forwarded: for=198.51.100.7", "Forwarded: for=203.0.113.9",
	}
	for _, tc := range []struct {
		name, target   string
		lines          []string
		path, rawQuery string
		header         http.Header
	}{
		{"plain", "/api/items?q=1", nil, "/items", "pinned=1&q=1",
			want(http.Header{"X-Forwarded-For": {"127.0.0.1"}})},
		{"query as sent", "/api/items?a=1;b=2&c=%zz&a=3", nil, "/items", "pinned=1&a=1;b=2&c=%zz&a=3",
			want(http.Header{"X-Forwarded-For": {"127.0.0.1"}})},
		{"unstripped route", "/deep/path?x=1", nil, "/deep/path", "x=1",
			want(http.Header{"X-Forwarded-For": {"127.0.0.1"}})},
		{"caller's forwarding headers", "/", forwarding, "/", "", want(http.Header{
			"X-Forwarded-For":  {"198.51.100.7, 203.0.113.9, 192.0.2.1, 127.0.0.1"},
			"X-Forwarded-Host": {"caller.example"},
			"Forwarded":        {"for=198.51.100.7", "for=203.0.113.9"},
		})},
		{"caller names its X-Forwarded-For and Forwarded", "/", append([]string{"Connection: x-forwarded-for , Forwarded"}, forwarding...), "/", "", want(http.Header{
			"X-Forwarded-For":  {"127.0.0.1"},
			"X-Forwarded-Host": {"caller.example"},
		})},
		{"caller names its X-Forwarded-Host", "/", append([]string{"Connection: keep-alive", "Connection: X-Forwarded-Host"}, forwarding...), "/", "", want(http.Header{
			"X-Forwarded-For": {"198.51.100.7, 203.0.113.9, 192.0.2.1, 127.0.0.1"},
			"Forwarded":       {"for=198.51.100.7", "for=203.0.113.9"},
		})},
		{"caller's own hop-by-hop header", "/", []string{"Connection: X-Caller-Hop", "X-Caller-Hop: 1", "X-Caller-Kept: 1"}, "/", "", want(http.Header{
			"X-Forwarded-For": {"127.0.0.1"},
			"X-Caller-Kept":   {"1"},
		})},
		{"forged identity and proto", "/", forgedEngineHeaderLines, "/", "",
			want(http.Header{"X-Forwarded-For": {"127.0.0.1"}})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := exchangeEcho(t, dialAsTailnetPeer(t, s, base, identity), rawRequestHead(tc.target, tc.lines...))
			if v.Host != target.Host || v.Path != tc.path || v.RawQuery != tc.rawQuery {
				t.Errorf("host, path, query = %q, %q, %q; want %q, %q, %q", v.Host, v.Path, v.RawQuery, target.Host, tc.path, tc.rawQuery)
			}
			if !reflect.DeepEqual(v.Header, tc.header) {
				t.Errorf("backend headers\n got %q\nwant %q", v.Header, tc.header)
			}
		})
	}
}

// TestTailnetEngineHeadersSurviveConnectionOptions: whatever the caller's
// Connection header lists, the backend receives exactly the headers the
// engine set, including "{}" for a caller granted no accepted capability.
func TestTailnetEngineHeadersSurviveConnectionOptions(t *testing.T) {
	backend := headerEchoBackend(t)
	tlsOff := false
	s, _, base := serveOnLoopback(t, proxyAddData{
		ID: "connection-options", Tls: &tlsOff, AcceptAppCaps: []string{fluxCap, "example.com/cap/none"},
		Routes: []proxyRouteData{{Prefix: "/", TargetURL: backend.URL}},
	})
	bob := peerIdentityData{LoginName: "bob@example.com", NodeID: "nBOB"}
	bobHeaders := http.Header{hdrUserLogin: {"bob@example.com"}, hdrNodeID: {"nBOB"}, hdrAppCapabilities: {"{}"}, "X-Forwarded-Proto": {"http"}}
	every := "Tailscale-User-Login, Tailscale-User-Name, Tailscale-User-Profile-Pic, Tailscale-Node-Id, Tailscale-Node-Name, Tailscale-App-Capabilities, X-Forwarded-Proto"
	for _, tc := range []struct {
		name       string
		identity   peerIdentityData
		want       http.Header
		connection []string
	}{
		{"one name", aliceIdentity, aliceEngineHeaders, []string{"Tailscale-User-Login"}},
		{"every name", aliceIdentity, aliceEngineHeaders, []string{every}},
		{"several lines", aliceIdentity, aliceEngineHeaders, []string{"Tailscale-User-Login, Tailscale-User-Name", "Tailscale-Node-Id", "X-Forwarded-Proto, Tailscale-App-Capabilities"}},
		{"mixed case", aliceIdentity, aliceEngineHeaders, []string{"tailscale-user-login, TAILSCALE-NODE-NAME, x-Forwarded-PROTO, tailscale-App-capabilities"}},
		{"spaces around commas", aliceIdentity, aliceEngineHeaders, []string{"  Tailscale-User-Profile-Pic ,Tailscale-Node-Id ,\tTailscale-User-Name\t, ,X-Forwarded-Proto  "}},
		{"beside keep-alive", aliceIdentity, aliceEngineHeaders, []string{"keep-alive, Tailscale-User-Login", "Tailscale-Node-Name"}},
		{"no capability granted", bob, bobHeaders, []string{"Tailscale-App-Capabilities, Tailscale-User-Login"}},
		{"anonymous caller", peerIdentityData{}, http.Header{"X-Forwarded-Proto": {"http"}}, []string{every}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := slices.Clone(forgedEngineHeaderLines)
			for _, c := range tc.connection {
				lines = append(lines, "Connection: "+c)
			}
			v := exchangeEcho(t, dialAsTailnetPeer(t, s, base, tc.identity), rawRequestHead("/", lines...))
			compareHeaderValues(t, v.Header, tc.want, tailnetEngineHeaders)
			for name := range v.Header {
				if strings.HasPrefix(name, tailscaleHeaderPrefix) && !slices.Contains(tailnetEngineHeaders, name) {
					t.Errorf("backend received %s", name)
				}
			}
		})
	}
}

// TestPublicEngineHeadersSurviveConnectionOptions pins the same for a public
// serve over HTTP/1.1 (HTTP/2 refuses a Connection header outright).
func TestPublicEngineHeadersSurviveConnectionOptions(t *testing.T) {
	backend := headerEchoBackend(t)
	s := newTestShim()
	defer s.handleStop()
	s.setDNSName("test.example.ts.net")
	dialPublic := publicServeOnLoopback(t, s, "public-connection-options", backend.URL)
	want := http.Header{"Tailscale-Funnel-Request": {"?1"}, "X-Forwarded-For": {"192.0.2.45"}, "X-Forwarded-Proto": {"https"}}
	for _, connection := range [][]string{
		{"Tailscale-Funnel-Request, X-Forwarded-For, X-Forwarded-Proto"},
		{"tailscale-funnel-request", " x-forwarded-for ,\tX-FORWARDED-PROTO , "},
	} {
		lines := []string{
			"Tailscale-Funnel-Request: ?0", "X-Forwarded-For: 198.51.100.7", "X-Forwarded-Proto: http",
			"Tailscale-User-Login: mallory@example.com", "X-Forwarded-Host: forged.example", "Forwarded: for=198.51.100.7", "X-Real-IP: 198.51.100.7",
		}
		for _, c := range connection {
			lines = append(lines, "Connection: "+c)
		}
		v := exchangeEcho(t, dialPublic(t), rawRequestHead("/", lines...))
		compareHeaderValues(t, v.Header, want, []string{"Tailscale-Funnel-Request", "X-Forwarded-For", "X-Forwarded-Proto", hdrUserLogin, "X-Forwarded-Host", "Forwarded", "X-Real-Ip"})
	}
}

// TestWebSocketUpgradeForwardsOnlyTheUpgradeOption: the hijack path relays the
// upgrade request itself, with exactly "Connection: Upgrade" on a tailnet
// serve as on a public one. So the engine's headers reach the app behind a
// further proxy that honours Connection, as RFC 9110 §7.6.1 requires (here a
// ReverseProxy hop, as a dev server's proxy would be).
func TestWebSocketUpgradeForwardsOnlyTheUpgradeOption(t *testing.T) {
	appSaw := make(chan http.Header, 1)
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		appSaw <- r.Header.Clone()
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_ = rw.Flush()
	}))
	defer app.Close()
	appURL, err := url.Parse(app.URL)
	if err != nil {
		t.Fatal(err)
	}
	hopSaw := make(chan []string, 1)
	appProxy := httputil.NewSingleHostReverseProxy(appURL)
	hop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hopSaw <- r.Header.Values("Connection")
		appProxy.ServeHTTP(w, r)
	}))
	defer hop.Close()
	tlsOff := false
	s, _, base := serveOnLoopback(t, proxyAddData{
		ID: "ws-connection", Tls: &tlsOff, AcceptAppCaps: []string{fluxCap},
		Routes: []proxyRouteData{{Prefix: "/", TargetURL: hop.URL}},
	})
	dialPublic := publicServeOnLoopback(t, s, "ws-connection-public", hop.URL)
	kinds := []struct {
		name  string
		dial  func(*testing.T) net.Conn
		want  http.Header
		names []string
	}{
		{"tailnet", func(t *testing.T) net.Conn { return dialAsTailnetPeer(t, s, base, aliceIdentity) }, aliceEngineHeaders, tailnetEngineHeaders},
		{"public", dialPublic, http.Header{"Tailscale-Funnel-Request": {"?1"}, "X-Forwarded-Proto": {"https"}}, []string{"Tailscale-Funnel-Request", "X-Forwarded-Proto", hdrUserLogin}},
	}
	for _, kind := range kinds {
		for _, tc := range []struct {
			name       string
			connection []string
		}{
			{"one name", []string{"Upgrade, Tailscale-User-Login"}},
			{"several names", []string{"Upgrade, tailscale-node-id ,X-FORWARDED-PROTO , Tailscale-App-Capabilities, Tailscale-Funnel-Request"}},
			{"several lines", []string{"Upgrade", "Tailscale-User-Name, Tailscale-Node-Name", "tailscale-user-profile-pic"}},
		} {
			t.Run(kind.name+"/"+tc.name, func(t *testing.T) {
				lines := append(slices.Clone(forgedEngineHeaderLines), "Upgrade: websocket")
				for _, c := range tc.connection {
					lines = append(lines, "Connection: "+c)
				}
				conn := kind.dial(t)
				if _, err := io.WriteString(conn, rawRequestHead("/socket", lines...)); err != nil {
					t.Fatal(err)
				}
				res, err := http.ReadResponse(bufio.NewReader(conn), nil)
				if err != nil || res.StatusCode != http.StatusSwitchingProtocols {
					t.Fatalf("upgrade = %v, %v", res, err)
				}
				if forwarded := receiveWithin(t, hopSaw, "the hop's request"); !slices.Equal(forwarded, []string{"Upgrade"}) {
					t.Errorf("engine forwarded Connection %q, want exactly [\"Upgrade\"]", forwarded)
				}
				compareHeaderValues(t, receiveWithin(t, appSaw, "the app's request"), kind.want, kind.names)
			})
		}
	}
}

// TestReverseProxyUpgradeKeepsEngineHeaders: an upgrade the hijack path does
// not take (another protocol, or a WebSocket it does not recognise) goes
// through ReverseProxy, which joins the two connections only after a
// matching 101. Its backend receives the engine's headers as any proxied
// request does, and after a refusal the engine handles the caller's next
// request on that connection as it handles any other.
func TestReverseProxyUpgradeKeepsEngineHeaders(t *testing.T) {
	logins := make(chan string, 8)
	backend := rawLoopbackBackend(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		for {
			req, err := http.ReadRequest(br)
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, req.Body)
			logins <- req.Header.Get(hdrUserLogin)
			if _, err := io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nno"); err != nil {
				return
			}
		}
	})
	tlsOff := false
	s, _, base := serveOnLoopback(t, proxyAddData{ID: "proxied-upgrade", Tls: &tlsOff, Routes: []proxyRouteData{{Prefix: "/", TargetURL: backend}}})
	for _, tc := range []struct {
		name  string
		lines []string
	}{
		{"another protocol", []string{"Connection: Upgrade, Tailscale-User-Login", "Upgrade: h2c"}},
		{"websocket on a second Connection line", []string{"Connection: keep-alive", "Connection: Upgrade, Tailscale-User-Login", "Upgrade: websocket"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := dialAsTailnetPeer(t, s, base, peerIdentityData{LoginName: "alice@example.com"})
			answers := bufio.NewReader(conn)
			for _, head := range []string{
				rawRequestHead("/upgrade", append([]string{"Tailscale-User-Login: mallory@example.com"}, tc.lines...)...),
				rawRequestHead("/next", "Tailscale-User-Login: mallory@example.com"),
			} {
				if _, err := io.WriteString(conn, head); err != nil {
					t.Fatal(err)
				}
				res, err := http.ReadResponse(answers, nil)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, res.Body)
				res.Body.Close()
				if res.StatusCode != http.StatusOK {
					t.Fatalf("status = %d", res.StatusCode)
				}
				if login := receiveWithin(t, logins, "the backend's request"); login != "alice@example.com" {
					t.Errorf("backend login = %q, want the verified alice@example.com", login)
				}
			}
		})
	}
}
