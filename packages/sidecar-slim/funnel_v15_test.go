package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/tailcfg/nodecap"
	"tailscale.com/tsnet"
)

func TestFunnelSharedVectors(t *testing.T) {
	b, err := os.ReadFile("../../crates/truffle-core/src/proxy/funnel_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		proxyAddData
		Valid bool
	}
	if err = json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			failure := validatePublicServe(c.proxyAddData)
			if (failure == nil) != c.Valid {
				t.Fatalf("valid=%v failure=%v", c.Valid, failure)
			}
		})
	}
}

func TestFunnelStatusAndRefusals(t *testing.T) {
	const ports = nodecap.Cap("https://tailscale.com/cap/funnel-ports?ports=443,8443")
	feature := &tailcfg.QueryFeatureResponse{URL: "https://example.test/enable", Text: "Approve sharing", ShouldWait: true}
	for _, tc := range []struct {
		name        string
		domains     []string
		caps        []nodecap.Cap
		control     *tailcfg.QueryFeatureResponse
		err         error
		state, code string
	}{
		{"HTTPS off", nil, []nodecap.Cap{nodecap.Funnel, ports}, feature, nil, "needsHttps", "FUNNEL_HTTPS_OFF"},
		{"no grant", []string{"node.ts.net"}, []nodecap.Cap{nodecap.HTTPS, ports}, feature, nil, "needsGrant", "FUNNEL_NOT_GRANTED"},
		{"ready", []string{"node.ts.net"}, []nodecap.Cap{nodecap.HTTPS, nodecap.Funnel, ports}, nil, nil, "ready", ""},
		{"no port", []string{"node.ts.net"}, []nodecap.Cap{nodecap.HTTPS, nodecap.Funnel}, nil, nil, "unavailable", "FUNNEL_PORT_NOT_ALLOWED"},
		// A failed question to control keeps what the node's own status says
		// it lacks; only the enable link is missing.
		{"unsupported control", nil, nil, nil, errors.New("no feature endpoint"), "needsHttps", "FUNNEL_HTTPS_OFF"},
		{"HTTPS off, control unreachable", nil, []nodecap.Cap{nodecap.Funnel, ports}, nil, errors.New("control unreachable"), "needsHttps", "FUNNEL_HTTPS_OFF"},
		{"no grant, control unreachable", []string{"node.ts.net"}, []nodecap.Cap{nodecap.HTTPS, ports}, nil, errors.New("control unreachable"), "needsGrant", "FUNNEL_NOT_GRANTED"},
		{"control declines", []string{"node.ts.net"}, []nodecap.Cap{nodecap.HTTPS, ports}, &tailcfg.QueryFeatureResponse{Text: "Funnel is not offered on this tailnet"}, nil, "unavailable", "FUNNEL_UNAVAILABLE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps := tailcfg.NodeCapMap{}
			for _, cap := range tc.caps {
				caps[cap] = nil
			}
			st := classifyFunnel(&ipnstate.Status{CertDomains: tc.domains, Self: &ipnstate.PeerStatus{CapMap: caps}}, tc.control, tc.err)
			if st.State != tc.state {
				t.Fatalf("status = %+v", st)
			}
			if tc.control != nil && (st.EnableURL != tc.control.URL || st.Text != tc.control.Text) {
				t.Fatal("lost control instructions")
			}
			if tc.err != nil && (st.EnableURL != "" || st.Text != "") {
				t.Fatalf("a failed query invented instructions: %+v", st)
			}
			// The core reads a reason only on "unavailable" (RFC 033).
			if st.State != "unavailable" && st.Reason != "" {
				t.Fatalf("reason on %s: %+v", st.State, st)
			}
			if fail := st.allowPort(443); fail == nil && tc.code != "" || fail != nil && fail.code != tc.code {
				t.Fatalf("port 443: %v", fail)
			}
			if st.State == "ready" {
				if !slices.Equal(st.Ports, []uint16{443, 8443}) || st.allowPort(10000).code != "FUNNEL_PORT_NOT_ALLOWED" {
					t.Fatalf("unexpected grant: %+v", st)
				}
			}
		})
	}
	if st := classifyFunnel(nil, nil, errors.New("control unreachable")); st.State != "unavailable" || st.allowPort(443).code != "FUNNEL_UNAVAILABLE" {
		t.Fatalf("without a node status: %+v", st)
	}
}

// funnelTestCaps is a node with HTTPS and port 443 granted, and the Funnel
// grant itself when granted.
func funnelTestCaps(granted bool) tailcfg.NodeCapMap {
	caps := tailcfg.NodeCapMap{nodecap.HTTPS: nil, nodecap.Cap("https://tailscale.com/cap/funnel-ports?ports=443"): nil}
	if granted {
		caps[nodecap.Funnel] = nil
	}
	return caps
}

// fakeRunningShim is a shim whose node is "running" against lc: a server the
// handlers can see (never started) and lc as its cached LocalAPI client.
func fakeRunningShim(lc *local.Client, events peerWatchEvents) *shim {
	s := newTestShim()
	s.writer = json.NewEncoder(events)
	srv := &tsnet.Server{}
	s.setServer(srv)
	s.localAPIMu.Lock()
	s.localAPIServer, s.localAPI = srv, lc
	s.localAPIMu.Unlock()
	return s
}

// A node nobody asks about Funnel never reads its Funnel status, never asks
// control and reports no change, however often the bus says its self node
// changed. The first funnel:status starts the watch: the answer, the
// watch's baseline, and then a grant made after the answer reach the core.
func TestFunnelIsQuietUntilAsked(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var asked atomic.Bool
	var s *shim
	// Every Funnel read follows the arm, the command's own read included.
	armed := func() bool {
		select {
		case <-s.funnelArmed():
			return true
		default:
			return false
		}
	}
	var mu sync.Mutex
	granted := false
	notify := make(chan ipn.Notify)
	watching := make(chan struct{}, 1)
	mux := http.NewServeMux()
	serveStatus(t, mux, func() ipnstate.Status {
		if !asked.Load() || !armed() {
			t.Error("Funnel status read before anyone asked")
		}
		mu.Lock()
		defer mu.Unlock()
		return ipnstate.Status{BackendState: "Running", CertDomains: []string{"node.ts.net"}, Self: &ipnstate.PeerStatus{CapMap: funnelTestCaps(granted)}}
	})
	mux.HandleFunc("/localapi/v0/query-feature", func(w http.ResponseWriter, r *http.Request) {
		if !asked.Load() || !armed() {
			t.Error("asked control about Funnel before anyone asked")
		}
		json.NewEncoder(w).Encode(tailcfg.QueryFeatureResponse{URL: "https://example.test/enable", ShouldWait: true})
	})
	mux.HandleFunc("/localapi/v0/watch-ipn-bus", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		watching <- struct{}{}
		for {
			select {
			case <-r.Context().Done():
				return
			case n := <-notify:
				if err := json.NewEncoder(w).Encode(n); err != nil {
					return
				}
				w.(http.Flusher).Flush()
			}
		}
	})
	lc := fakeLocalAPIMux(t, mux)
	events := make(peerWatchEvents, 32)
	s = fakeRunningShim(lc, events)
	defer s.cancel()
	go s.monitorStateEvery(ctx, lc, "myhost", "", nil, time.Hour)

	select {
	case <-watching:
	case <-time.After(5 * time.Second):
		t.Fatal("the monitor never watched the bus")
	}
	for range 3 {
		notify <- ipn.Notify{SelfChange: &tailcfg.Node{}}
	}
	// The monitor ticks hourly and these notifications carry no state, so
	// nothing at all may be written.
	select {
	case raw := <-events:
		t.Fatalf("reported before anyone asked: %s", raw)
	case <-time.After(300 * time.Millisecond):
	}

	asked.Store(true)
	s.handleFunnelStatus(json.RawMessage(`{"requestId":"st-1"}`))
	var answer, baseline funnelStatus
	for answer.State == "" || baseline.State == "" {
		ev := nextEvent(t, events, 5*time.Second)
		switch ev.Event {
		case "funnel:statusResult":
			json.Unmarshal(ev.Data, &answer)
		case "funnel:changed":
			json.Unmarshal(ev.Data, &baseline)
		default:
			t.Fatalf("unexpected %s %s", ev.Event, ev.Data)
		}
	}
	if answer.RequestID != "st-1" || answer.State != "needsGrant" || answer.EnableURL == "" || baseline.State != "needsGrant" {
		t.Fatalf("answer %+v, baseline %+v", answer, baseline)
	}

	mu.Lock()
	granted = true
	mu.Unlock()
	notify <- ipn.Notify{SelfChange: &tailcfg.Node{}}
	ev := awaitEvent(t, events, "funnel:changed", 5*time.Second)
	var changed funnelStatus
	if err := json.Unmarshal(ev.Data, &changed); err != nil || changed.State != "ready" {
		t.Fatalf("change after the answer: %s", ev.Data)
	}
	cancel() // before the server closes with the stream open
}

// A public serve on a node without a grant is refused as not granted even
// when the question to control fails on the way.
func TestPublicServeRefusalSurvivesAFailedControlQuery(t *testing.T) {
	mux := http.NewServeMux()
	serveStatus(t, mux, func() ipnstate.Status {
		return ipnstate.Status{BackendState: "Running", CertDomains: []string{"node.ts.net"}, Self: &ipnstate.PeerStatus{CapMap: funnelTestCaps(false)}}
	})
	mux.HandleFunc("/localapi/v0/query-feature", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "control unreachable", http.StatusBadGateway)
	})
	events := make(peerWatchEvents, 8)
	s := fakeRunningShim(fakeLocalAPIMux(t, mux), events)
	defer s.cancel()
	s.handleProxyAdd(json.RawMessage(`{"id":"public","name":"public","listenPort":443,"funnel":true,"targetHost":"localhost","targetPort":8080,"targetScheme":"http","requestId":"add-1"}`))
	ev := awaitEvent(t, events, "proxy:error", 5*time.Second)
	var refusal proxyErrorEventData
	if err := json.Unmarshal(ev.Data, &refusal); err != nil || refusal.Code != "FUNNEL_NOT_GRANTED" || refusal.RequestID != "add-1" {
		t.Fatalf("refusal: %s", ev.Data)
	}
	// The public add asked about Funnel: the app hears when the grant comes.
	select {
	case <-s.funnelArmed():
	default:
		t.Fatal("a public proxy:add left the Funnel watch unarmed")
	}
}

// The watch touches LocalAPI only once armed. A kick that arrived before is
// kept, not spent, and once armed becomes the baseline read and report. A
// restarted lifecycle starts unarmed again.
func TestFunnelWatchTouchesNothingUntilArmed(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	events := make(peerWatchEvents, 8)
	s := newTestShim()
	defer s.cancel()
	s.writer = json.NewEncoder(events)
	var armed atomic.Bool
	lc := &local.Client{OmitAuth: true, Transport: testLocalTransport(func(r *http.Request) (*http.Response, error) {
		if !armed.Load() {
			t.Errorf("LocalAPI %s touched before arming", r.URL.Path)
			return nil, errors.New("not armed")
		}
		b, _ := json.Marshal(ipnstate.Status{CertDomains: []string{"node.ts.net"}, Self: &ipnstate.PeerStatus{CapMap: funnelTestCaps(true)}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b)), Header: make(http.Header), Request: r}, nil
	})}
	kicks := make(chan struct{}, 1) // as monitorStateEvery makes it
	done := make(chan struct{})
	go func() { defer close(done); s.watchFunnelChanges(ctx, lc, s.funnelArmed(), kicks) }()
	for range 3 {
		select {
		case kicks <- struct{}{}:
		default:
		}
	}
	select {
	case raw := <-events:
		t.Fatalf("reported before arming: %s", raw)
	case <-time.After(100 * time.Millisecond):
	}
	if len(kicks) != 1 {
		t.Fatal("the waiting kick was spent before arming")
	}
	armed.Store(true)
	s.armFunnel()
	s.armFunnel() // a second ask changes nothing
	if ev := awaitEvent(t, events, "funnel:changed", 5*time.Second); !strings.Contains(string(ev.Data), `"state":"ready"`) {
		t.Fatalf("baseline %s", ev.Data)
	}
	stop()
	<-done

	s.handleStop()
	s.armLifecycle(testToken(), 9000)
	select {
	case <-s.funnelArmed():
		t.Fatal("a restarted node starts armed")
	default:
	}
}

type testFunnelTLS struct {
	net.Listener
	cfg *tls.Config
}

func (l testFunnelTLS) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return tls.Server(&ipn.FunnelConn{Conn: c, Src: netip.MustParseAddrPort("192.0.2.45:1234")}, l.cfg), nil
}

func TestPublicListenerIdentityAndLimits(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { json.NewEncoder(w).Encode(r.Header) }))
	defer backend.Close()
	certs := httptest.NewTLSServer(http.NotFoundHandler())
	defer certs.Close()
	cfg := &tls.Config{Certificates: certs.TLS.Certificates, NextProtos: []string{"h2", "http/1.1"}}
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	l := &funnelListener{Listener: testFunnelTLS{raw, cfg}, cfg: cfg, slots: make(chan struct{}, funnelConnLimit), done: make(chan struct{}), configMu: &mu}
	s := newTestShim()
	defer s.handleStop()
	s.setDNSName("test.example.ts.net")
	// Nil LocalAPI makes any accidental WhoIs call fail immediately.
	d := proxyAddData{ID: "public", ListenPort: 443, Funnel: true, Routes: []proxyRouteData{{Prefix: "/", TargetURL: backend.URL}}}
	s.startProxyAdd(nil, nil, d, func(bool, string) (net.Listener, error) { return l, nil })
	entry := waitForProxyEntry(t, s, d.ID)
	if entry.server.MaxHeaderBytes != 64<<10 || cap(l.slots) != 256 {
		t.Fatal("unexpected public limits")
	}
	transport := certs.Client().Transport.(*http.Transport).Clone()
	transport.ForceAttemptHTTP2 = true
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	req, _ := http.NewRequest("GET", "https://"+raw.Addr().String()+"/", nil)
	for _, k := range []string{"Tailscale-User-Login", "Tailscale-Node-Id", "Tailscale-Funnel-Request", "X-Forwarded-For", "Forwarded", "X-Real-IP"} {
		req.Header.Set(k, "forged")
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var h http.Header
	if err = json.NewDecoder(res.Body).Decode(&h); err != nil {
		t.Fatal(err)
	}
	if res.ProtoMajor != 2 || h.Get("Tailscale-Funnel-Request") != "?1" || h.Get("X-Forwarded-For") != "192.0.2.45" || h.Get("X-Forwarded-Proto") != "https" {
		t.Fatalf("%s headers: %v", res.Proto, h)
	}
	for _, k := range []string{"Tailscale-User-Login", "Tailscale-Node-Id", "Forwarded", "X-Real-IP"} {
		if h.Get(k) != "" {
			t.Fatalf("forwarded %s", k)
		}
	}
	if len(s.identityCache) != 0 {
		t.Fatal("public request populated WhoIs cache")
	}
	old := entry.table.Load()
	updateTestRoutes(t, s, d.ID, []proxyRouteData{{Prefix: "/", TargetURL: backend.URL, Allow: []string{"*"}}})
	if entry.table.Load() != old {
		t.Fatal("public update accepted a tailnet login gate")
	}
	// The same port remains available on the private plane.
	privateLn := newTrackingListener()
	s.startProxyAdd(nil, nil, proxyAddData{ID: "private", ListenPort: 443, Routes: []proxyRouteData{}}, func(bool, string) (net.Listener, error) { return privateLn, nil })
	waitForProxyEntry(t, s, "private")
}

func TestFunnelConnectionCapAndClose(t *testing.T) {
	base, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	l := &funnelListener{Listener: testFunnelTLS{base, &tls.Config{}}, cfg: &tls.Config{}, slots: make(chan struct{}, 1), done: make(chan struct{}), configMu: &mu}
	defer l.Close()
	c1, err := net.Dial("tcp", base.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	a1, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	c2, err := net.Dial("tcp", base.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	ch := make(chan net.Conn, 1)
	go func() { c, _ := l.Accept(); ch <- c }()
	select {
	case <-ch:
		t.Fatal("cap allowed a second open socket")
	case <-time.After(30 * time.Millisecond):
	}
	a1.Close()
	select {
	case a2 := <-ch:
		a2.Close()
	case <-time.After(time.Second):
		t.Fatal("slot was not returned")
	}
	logger := &funnelErrorLog{}
	logger.Write([]byte("http: TLS handshake error from test"))
	if logger.handshakes.Load() != 1 {
		t.Fatal("handshake was not counted")
	}
}

func TestFunnelChangesDeduplicated(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var writes bytes.Buffer
	s := newTestShim()
	defer s.cancel()
	s.writer = json.NewEncoder(&writes)
	kicks := make(chan struct{})
	polled := make(chan struct{}, 4)
	var mu sync.Mutex
	var allow bool
	lc := &local.Client{OmitAuth: true, Transport: testLocalTransport(func(r *http.Request) (*http.Response, error) {
		var data any
		if strings.Contains(r.URL.Path, "query-feature") {
			data = tailcfg.QueryFeatureResponse{URL: "https://example.test"}
		} else {
			caps := tailcfg.NodeCapMap{nodecap.HTTPS: nil, nodecap.Cap("https://tailscale.com/cap/funnel-ports?ports=443"): nil}
			mu.Lock()
			if allow {
				caps[nodecap.Funnel] = nil
			}
			mu.Unlock()
			data = ipnstate.Status{CertDomains: []string{"node.ts.net"}, Self: &ipnstate.PeerStatus{CapMap: caps}}
			polled <- struct{}{}
		}
		b, _ := json.Marshal(data)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b)), Header: make(http.Header), Request: r}, nil
	})}
	done := make(chan struct{})
	s.armFunnel()
	go func() { defer close(done); s.watchFunnelChanges(ctx, lc, s.funnelArmed(), kicks) }()
	kicks <- struct{}{}
	<-polled
	kicks <- struct{}{}
	<-polled
	mu.Lock()
	allow = true
	mu.Unlock()
	kicks <- struct{}{}
	<-polled
	// Handshake with the next receive so the preceding event is fully written.
	kicks <- struct{}{}
	stop()
	<-done
	if got := strings.Count(writes.String(), "funnel:changed"); got != 2 {
		t.Fatalf("got %d changes: %s", got, writes.String())
	}
}
