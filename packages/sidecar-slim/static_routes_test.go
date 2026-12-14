package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func indexedRouteHandler(t *testing.T, dir, pin string, public bool) http.Handler {
	t.Helper()
	data := proxyAddData{
		ListenPort: 443, Funnel: public,
		Headers: []proxyHeaderData{{Name: "Vary", Value: "Origin"}, {Name: "X-Frame-Options", Value: "DENY"}},
		Routes:  []proxyRouteData{{Prefix: "/", Dir: dir, StaticIndexSHA256: &pin, Fallback: "/index.html"}},
	}
	table, fail := new(shim).bindProxyRoutes(data, nil, false)
	if fail != nil {
		t.Fatal(fail)
	}
	t.Cleanup(func() { table.retireExcept(nil) })
	return table.routes[0].handler
}

func TestStaticIndexRejectsInvalidMount(t *testing.T) {
	dir, files, _, _ := indexedFixture(t)
	reject := func(route proxyRouteData) {
		t.Helper()
		table, fail := new(shim).bindProxyRoutes(proxyAddData{Routes: []proxyRouteData{route}}, nil, false)
		if fail == nil {
			table.retireExcept(nil)
			t.Fatalf("accepted %+v", route)
		}
	}
	pin := writeIndexedManifest(t, dir, files)
	reject(proxyRouteData{Prefix: "/", TargetURL: "http://127.0.0.1", StaticIndexSHA256: &pin})
	route := proxyRouteData{Prefix: "/", Dir: dir, StaticIndexSHA256: &pin, Fallback: "/unlisted"}
	reject(route)
	route.Fallback = ""
	for _, bad := range []string{"", strings.ToUpper(pin), strings.Repeat("0", 64)} {
		pin = bad
		reject(route)
	}
	for _, name := range []string{"", ".secret", "/absolute", "nested/../escape", "../escape", "a\\b", "a//b", "x\u0000", "bad:stream"} {
		f := files[0]
		f.Path = name
		pin = writeIndexedManifest(t, dir, []staticEntry{f})
		reject(route)
	}
	pin = writeIndexedManifest(t, dir, append(files, files[0]))
	reject(route)
	files[0].MediaType = "text/html\r\nX-Spoof: true"
	pin = writeIndexedManifest(t, dir, files)
	reject(route)
	files[0].MediaType = ""
	files[0].RawSize = maxStaticObjectBytes + 1
	pin = writeIndexedManifest(t, dir, files)
	reject(route)
}

func TestStaticIndexRoutePolicy(t *testing.T) {
	dir, files, _, _ := indexedFixture(t)
	pin := writeIndexedManifest(t, dir, files)
	h := indexedRouteHandler(t, dir, pin, false)
	w := indexedRequest(h, "GET", "/", "Accept-Encoding", "br")
	if w.Code != 200 || w.Header().Get("Content-Encoding") != "br" || w.Header().Get("X-Frame-Options") != "DENY" || strings.Join(w.Header().Values("Vary"), ",") != "Origin,Accept-Encoding" {
		t.Errorf("lost route policy %v", w.Header())
	}
	plain := false
	route := proxyRouteData{Prefix: "/", Dir: dir, StaticIndexSHA256: &pin}
	table, fail := new(shim).bindProxyRoutes(proxyAddData{Routes: []proxyRouteData{route}, Tls: &plain}, nil, false)
	if fail != nil {
		t.Fatal(fail)
	}
	defer table.retireExcept(nil)
	if w := indexedRequest(table.routes[0].handler, "GET", "/", "Accept-Encoding", "br, identity;q=0"); w.Code != 406 {
		t.Error("Brotli on plain HTTP")
	}
	route.StaticIndexSHA256 = nil
	legacy, fail := new(shim).bindProxyRoutes(proxyAddData{Routes: []proxyRouteData{route}}, table, false)
	if fail != nil {
		t.Fatal(fail)
	}
	defer legacy.retireExcept(nil)
	if w := indexedRequest(legacy.routes[0].handler, "GET", "/", "Accept-Encoding", "br"); w.Code != 404 {
		t.Error("legacy route discovered private index")
	}
}

func TestStaticIndexLiveUpdate(t *testing.T) {
	dir, files, _, _ := indexedFixture(t)
	pin := writeIndexedManifest(t, dir, files)
	route := proxyRouteData{Prefix: "/app", Dir: dir, StaticIndexSHA256: &pin}
	s, entry, base := serveOnLoopback(t, proxyAddData{ID: "static-index", Routes: []proxyRouteData{route}})
	fetch := func(tag string, want int) string {
		t.Helper()
		req, err := http.NewRequest("GET", base+"/app/", nil)
		if err != nil {
			t.Fatal(err)
		}
		if tag != "" {
			req.Header.Set("If-None-Match", tag)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if _, err := io.Copy(io.Discard, res.Body); err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != want {
			t.Fatalf("expected status %d, got %d", want, res.StatusCode)
		}
		return res.Header.Get("ETag")
	}
	tag := fetch("", 200)
	first := entry.table.Load()
	bad := strings.Repeat("0", 64)
	invalid := route
	invalid.StaticIndexSHA256 = &bad
	updateTestRoutes(t, s, "static-index", []proxyRouteData{invalid})
	if entry.table.Load() != first {
		t.Fatal("invalid digest replaced the active index")
	}
	fetch(tag, 304)

	// Rebind the same directory to a new pin. An unrelated path change
	// keeps the validator. Replacing the selected file must invalidate it.
	files[2].Path = "another.txt"
	next := writeIndexedManifest(t, dir, files)
	route.StaticIndexSHA256 = &next
	updateTestRoutes(t, s, "static-index", []proxyRouteData{route})
	if entry.table.Load().routes[0] == first.routes[0] {
		t.Fatal("new pin reused old index")
	}
	fetch(tag, 304)
	files[0] = files[1]
	files[0].Path = "index.html"
	last := writeIndexedManifest(t, dir, files)
	route.StaticIndexSHA256 = &last
	updateTestRoutes(t, s, "static-index", []proxyRouteData{route})
	current := fetch(tag, 200)
	if current == tag {
		t.Fatal("changed representation kept old validator")
	}
	route.Allow = []string{"allowed@example.org"}
	updateTestRoutes(t, s, "static-index", []proxyRouteData{route})
	fetch(current, 403)
	updateTestRoutes(t, s, "static-index", []proxyRouteData{})
	fetch(current, 404)
}
