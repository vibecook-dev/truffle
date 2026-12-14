package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
)

func indexedRequest(h http.Handler, method, name string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, name, nil)
	for i := 0; i < len(headers); i += 2 {
		r.Header.Add(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func writeIndexedFile(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(name, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func writeIndexedManifest(t *testing.T, dir string, files []staticEntry) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"version": 1, "files": files})
	if err != nil {
		t.Fatal(err)
	}
	writeIndexedFile(t, filepath.Join(dir, staticIndexName), b)
	return staticSHA256(b)
}

func indexedFixture(t *testing.T) (dir string, files []staticEntry, raw, stored []byte) {
	t.Helper()
	dir = t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, staticObjectDir), 0700); err != nil {
		t.Fatal(err)
	}
	raw = bytes.Repeat([]byte("<div>hello, world!</div>\n"), 1024)
	var compressed bytes.Buffer
	b := brotli.NewWriterLevel(&compressed, 5)
	if _, err := b.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	stored = compressed.Bytes()
	for _, input := range []struct {
		name, encoding    string
		original, payload []byte
	}{
		{"index.html", "br", raw, stored},
		{"nested/index.html", "identity", []byte("nested"), []byte("nested")},
		{"plain.unknown-file-type", "identity", raw, raw},
	} {
		f := staticEntry{Path: input.name, Encoding: input.encoding, RawSize: int64(len(input.original)), StoredSize: int64(len(input.payload)), RawSHA256: staticSHA256(input.original), StoredSHA256: staticSHA256(input.payload)}
		writeIndexedFile(t, filepath.Join(dir, staticObjectDir, f.StoredSHA256), input.payload)
		files = append(files, f)
	}
	return
}

func indexedHandler(t *testing.T, dir, pin string, public bool) http.Handler {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	handler, err := bindStaticIndex(root, pin, "/index.html", true, public, nil)
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

func TestStaticIndexNegotiation(t *testing.T) {
	dir, files, raw, stored := indexedFixture(t)
	h := indexedHandler(t, dir, writeIndexedManifest(t, dir, files), false)
	for _, tc := range []struct {
		accept string
		status int
		br     bool
	}{
		{"", 200, false}, {"gzip", 200, false}, {"br", 200, true}, {"BR;Q=1.000", 200, true},
		{"gzip, br;q=0.6", 200, true}, {"br;q=0.7,identity;q=0.8", 200, false},
		{"br;q=0.9,identity;q=0.9", 200, true}, {"*;q=0, br", 200, true},
		{"*", 200, false}, {"*;q=0,identity;q=0.7", 200, false}, {"br;q=0,*", 200, false},
		{"*;q=0", 406, false}, {"br;q=0,identity;q=0", 406, false},
		{"br;q=1.1", 200, false}, {"br;q=0.9999", 200, false}, {"br;q=xyz", 200, false},
	} {
		t.Run(tc.accept, func(t *testing.T) {
			w := indexedRequest(h, "GET", "/", "Accept-Encoding", tc.accept)
			if w.Code != tc.status {
				t.Fatalf("status = %d, body %.32q", w.Code, w.Body.String())
			}
			if tc.status != 200 {
				return
			}
			expected := raw
			if tc.br {
				expected = stored
			}
			if !bytes.Equal(w.Body.Bytes(), expected) || (w.Header().Get("Content-Encoding") == "br") != tc.br ||
				w.Header().Get("Content-Length") != strconv.Itoa(len(expected)) ||
				!strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") ||
				w.Header().Get("Cache-Control") != "private, no-cache" ||
				strings.Join(w.Header().Values("Vary"), ",") != "Accept-Encoding" {
				t.Errorf("headers %v", w.Header())
			}
		})
	}
	for _, name := range []string{"/missing", "/index.html", "/"} {
		if w := indexedRequest(h, "GET", name, "Accept-Encoding", "br"); !bytes.Equal(w.Body.Bytes(), stored) {
			t.Errorf("fallback %q", name)
		}
	}
	for _, name := range []string{"/nested", "/nested/", "/nested/index.html"} {
		if w := indexedRequest(h, "GET", name, "Accept-Encoding", "br"); w.Body.String() != "nested" {
			t.Errorf("index %q", name)
		}
	}
	if w := indexedRequest(h, "GET", "/plain.unknown-file-type", "Accept-Encoding", "br,identity;q=0"); w.Code != 406 {
		t.Errorf("identity forbidden: %d", w.Code)
	}
	if w := indexedRequest(h, "GET", "/plain.unknown-file-type"); w.Header().Get("Content-Type") != "application/octet-stream" {
		t.Errorf("type %v", w.Header())
	}
	if w := indexedRequest(h, "GET", "/", "Accept-Encoding", "BR", "Accept-Encoding", "br;q=0"); !bytes.Equal(w.Body.Bytes(), raw) {
		t.Error("lost exclusion on separate header line")
	}
}

func TestStaticIndexValidators(t *testing.T) {
	dir, files, raw, stored := indexedFixture(t)
	pin := writeIndexedManifest(t, dir, files)
	h := indexedHandler(t, dir, pin, false)
	get := func(extra ...string) *httptest.ResponseRecorder { return indexedRequest(h, "GET", "/", extra...) }
	etag := get().Header().Get("ETag")
	encoded := get("Accept-Encoding", "br").Header().Get("ETag")
	if etag == encoded || len(etag) != 66 || len(encoded) != 66 || etag[0] != '"' || encoded[0] != '"' {
		t.Fatal(etag, encoded)
	}
	if w := get("If-None-Match", etag, "Accept-Encoding", "br"); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), stored) {
		t.Error("cross-representation 304")
	}
	if w := get("If-None-Match", encoded, "Accept-Encoding", "br"); w.Code != 304 || w.Body.Len() != 0 || w.Header().Get("ETag") != encoded || !strings.Contains(strings.Join(w.Header().Values("Vary"), ","), "Accept-Encoding") {
		t.Errorf("304 %v", w)
	}
	if w := get("If-Match", etag, "Accept-Encoding", "br"); w.Code != 412 || w.Header().Get("Content-Encoding") != "" || w.Header().Get("Content-Length") != "" {
		t.Error("wrong encoded 412")
	}
	if w := get("If-Modified-Since", "Mon, 02 Jan 2090 15:04:05 GMT"); w.Code != 200 || w.Header().Get("Last-Modified") != "" {
		t.Error("unsafe date validation")
	}
	if w := get("Range", "bytes=2-6", "If-Range", etag); w.Code != 206 || !bytes.Equal(w.Body.Bytes(), raw[2:7]) {
		t.Error("identity partial")
	}
	if w := get("Range", "bytes=2-6", "If-Range", encoded); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), raw) {
		t.Error("stale If-Range")
	}
	if w := get("Range", "bytes=2-6", "Accept-Encoding", "br"); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), stored) || w.Header().Get("Accept-Ranges") != "" {
		t.Error("encoded range")
	}
	if w := get("Range", "bytes=999999-"); w.Code != 416 || w.Header().Get("Content-Range") != "bytes */"+strconv.Itoa(len(raw)) {
		t.Error("unsatisfiable range")
	}
	for _, accept := range []string{"identity", "br"} {
		w := indexedRequest(h, "HEAD", "/", "Accept-Encoding", accept, "Range", "bytes=2-6")
		expected := get("Accept-Encoding", accept)
		if w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("Content-Length") != expected.Header().Get("Content-Length") || w.Header().Get("ETag") != expected.Header().Get("ETag") {
			t.Errorf("HEAD %v", w.Header())
		}
	}
	public := indexedHandler(t, dir, pin, true)
	if w := indexedRequest(public, "GET", "/", "If-None-Match", encoded, "Accept-Encoding", "br"); w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || !bytes.Equal(w.Body.Bytes(), stored) {
		t.Error("public route reused private policy")
	}
}

func TestStaticIndexIsolation(t *testing.T) {
	dir, files, _, stored := indexedFixture(t)
	writeIndexedFile(t, filepath.Join(dir, "secret"), []byte("unlisted"))
	h := indexedHandler(t, dir, writeIndexedManifest(t, dir, files), false)
	if w := indexedRequest(h, "GET", "/secret", "Accept-Encoding", "br"); !bytes.Equal(w.Body.Bytes(), stored) {
		t.Error("served an unlisted file")
	}
	for _, name := range []string{"/.vf-index.json", "/.vf-objects/" + files[0].StoredSHA256, "/.vibefield/v1", "/../index.html", "/%2ehidden", "/a/%5cb", "/a//b"} {
		if w := indexedRequest(h, "GET", name); w.Code != 404 {
			t.Errorf("%q: %d", name, w.Code)
		}
	}
	if w := indexedRequest(h, "POST", "/"); w.Code != 405 {
		t.Errorf("POST %d", w.Code)
	}
	etag := indexedRequest(h, "GET", "/", "Accept-Encoding", "br").Header().Get("ETag")
	file := filepath.Join(dir, staticObjectDir, files[0].StoredSHA256)
	writeIndexedFile(t, file, make([]byte, len(stored)))
	if w := indexedRequest(h, "GET", "/", "Accept-Encoding", "br", "If-None-Match", etag); w.Code != 503 || w.Header().Get("ETag") != "" {
		t.Error("served corrupted content or stale 304")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if w := indexedRequest(h, "GET", "/missing"); w.Code != 503 {
		t.Error("missing indexed object fell through")
	}
	if err := os.Symlink(filepath.Join(dir, "secret"), file); err == nil {
		if w := indexedRequest(h, "GET", "/"); w.Code != 503 {
			t.Error("followed symlink")
		}
	}
}

func TestStaticIndexBoundedDecode(t *testing.T) {
	dir, files, _, _ := indexedFixture(t)
	for _, change := range []func(f *staticEntry){
		func(f *staticEntry) { f.RawSize-- },
		func(f *staticEntry) { f.RawSize++ },
		func(f *staticEntry) { f.RawSHA256 = strings.Repeat("0", 64) },
	} {
		f := files[0]
		change(&f)
		h := indexedHandler(t, dir, writeIndexedManifest(t, dir, []staticEntry{f}), false)
		for _, accept := range []string{"br", "identity"} {
			if w := indexedRequest(h, "GET", "/", "Accept-Encoding", accept); w.Code != 503 || w.Header().Get("ETag") != "" {
				t.Error("did not verify pinned raw metadata before serving")
			}
		}
	}
}

// The publishing worker can supply a real sealed directory. Read it without
// modifying any file and exercise both representations through a TLS server.
func TestStaticIndexPublisherFixture(t *testing.T) {
	dir := os.Getenv("VF_STATIC_FIXTURE")
	if dir == "" {
		var files []staticEntry
		dir, files, _, _ = indexedFixture(t)
		writeIndexedManifest(t, dir, files)
	}
	manifest, err := os.ReadFile(filepath.Join(dir, staticIndexName))
	if err != nil {
		t.Fatal(err)
	}
	var index struct {
		Files []staticEntry `json:"files"`
	}
	if err = json.Unmarshal(manifest, &index); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(indexedHandler(t, dir, staticSHA256(manifest), false))
	defer server.Close()
	var br, identity, root bool
	for _, f := range index.Files {
		endpoint := server.URL + (&url.URL{Path: "/" + f.Path}).EscapedPath()
		if f.Path == "index.html" {
			root = true
			endpoint = server.URL + "/"
		}
		if f.Encoding == "br" {
			br = true
		} else {
			identity = true
		}
		for _, accept := range []string{"br", "identity"} {
			req, err := http.NewRequest("GET", endpoint, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept-Encoding", accept)
			resp, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			wantHash, coding, size := f.RawSHA256, "", f.RawSize
			if accept == "br" && f.Encoding == "br" {
				wantHash, coding, size = f.StoredSHA256, "br", f.StoredSize
			}
			if resp.StatusCode != 200 || resp.ContentLength != size || resp.Header.Get("Content-Encoding") != coding || resp.Header.Get("ETag") == "" || staticSHA256(data) != wantHash {
				t.Fatalf("incorrect %s response for %s: %d %v", accept, f.Path, resp.StatusCode, resp.Header)
			}
		}
	}
	if !br || !identity || !root {
		t.Fatal("fixture needs index.html, at least one Brotli entry, and one identity entry")
	}
}

func TestStaticIndexWellKnown(t *testing.T) {
	dir, files, _, _ := indexedFixture(t)
	files[1].Path = ".well-known/assetlinks.json"
	h := indexedHandler(t, dir, writeIndexedManifest(t, dir, files), false)
	if w := indexedRequest(h, "GET", "/.well-known/assetlinks.json"); w.Code != 200 || w.Body.String() != "nested" {
		t.Errorf("lost explicitly listed .well-known file: status %d", w.Code)
	}
	// The exception is case sensitive, and it never applies to neighbors
	// or any subsequent hidden segment. Denials must bypass SPA fallback.
	for _, name := range []string{"/.WELL-KNOWN/id", "/.well-known-x/id", "/.well-known/.vf-index.json", "/.well-known/../index.html", "/.vf-objects/.well-known/id", "/.well-known/.secret", "/.vf-index.json"} {
		if w := indexedRequest(h, "GET", name); w.Code != 404 {
			t.Errorf("%q: %d", name, w.Code)
		}
	}
}

func TestStaticIndexUnsatisfiableSingleRanges(t *testing.T) {
	dir, files, raw, _ := indexedFixture(t)
	empty := staticEntry{Path: "empty.txt", Encoding: "identity", RawSHA256: staticSHA256(nil), StoredSHA256: staticSHA256(nil)}
	writeIndexedFile(t, filepath.Join(dir, staticObjectDir, empty.StoredSHA256), nil)
	h := indexedHandler(t, dir, writeIndexedManifest(t, dir, append(files, empty)), false)
	for _, tc := range []struct {
		path, spec string
		size       int
	}{
		{"/", "bytes=-0", len(raw)}, {"/nested/", "bytes=-000", 6},
		{"/empty.txt", "bytes=0-", 0}, {"/empty.txt", "bytes=3-5", 0}, {"/empty.txt", "bytes=-1", 0},
	} {
		t.Run(tc.path+tc.spec, func(t *testing.T) {
			tag := indexedRequest(h, "GET", tc.path).Header().Get("ETag")
			get := func(headers ...string) *httptest.ResponseRecorder {
				return indexedRequest(h, "GET", tc.path, append([]string{"Range", tc.spec}, headers...)...)
			}
			for _, w := range []*httptest.ResponseRecorder{get(), get("If-Range", tag)} {
				if w.Code != 416 || w.Header().Get("Content-Range") != "bytes */"+strconv.Itoa(tc.size) || w.Header().Get("ETag") != "" || w.Header().Get("Cache-Control") != "no-store" {
					t.Errorf("expected unsatisfiable range, got %d %v", w.Code, w.Header())
				}
			}
			for _, stale := range []string{"W/" + tag, "\"old\"", "Mon, 02 Jan 2090 15:04:05 GMT"} {
				if w := get("If-Range", stale); w.Code != 200 || w.Body.Len() != tc.size || w.Header().Get("Content-Range") != "" {
					t.Errorf("stale If-Range got %d %v", w.Code, w.Header())
				}
			}
			if w := get("If-None-Match", "W/"+tag); w.Code != 304 || w.Header().Get("ETag") != tag || w.Header().Get("Content-Range") != "" {
				t.Errorf("304 got %d %v", w.Code, w.Header())
			}
			if w := get("If-Match", "\"old\""); w.Code != 412 {
				t.Errorf("412 got %d", w.Code)
			}
			if w := indexedRequest(h, "HEAD", tc.path, "Range", tc.spec); w.Code != 200 || w.Header().Get("Content-Length") != strconv.Itoa(tc.size) || w.Body.Len() != 0 {
				t.Errorf("HEAD got %d %v", w.Code, w.Header())
			}
		})
	}
	if w := indexedRequest(h, "GET", "/", "Accept-Encoding", "br", "Range", "bytes=-0"); w.Code != 200 || w.Header().Get("Content-Encoding") != "br" {
		t.Errorf("Brotli range got %d %v", w.Code, w.Header())
	}
	if w := indexedRequest(h, "GET", "/", "Range", "bytes=-1"); w.Code != 206 || !bytes.Equal(w.Body.Bytes(), raw[len(raw)-1:]) {
		t.Errorf("valid suffix got %d %v", w.Code, w.Header())
	}
}
