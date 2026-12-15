// Protocol 16. An explicitly pinned index is a complete, immutable namespace.
// A regular directory mount never discovers indexes from the files it serves.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/andybalholm/brotli"
	"golang.org/x/sync/semaphore"
)

const (
	staticIndexName      = ".vf-index.json"
	staticObjectDir      = ".vf-objects"
	maxStaticIndexBytes  = 16 << 20
	maxStaticObjectBytes = 64 << 20
	maxStaticTotalBytes  = 256 << 20
	maxStaticFiles       = 5000
)

// Keep request-owned buffers through the last write, including a slow visitor.
// Each request reserves at least 64 KiB to also bound empty-file traffic.
// A decoder needs its own reservation for the standard Brotli history window.
var staticReadBudget = semaphore.NewWeighted(192 << 20)

type staticEntry struct {
	Path       string `json:"path"`
	MediaType  string `json:"mediaType,omitempty"`
	Encoding   string `json:"encoding"`
	RawSize    int64  `json:"rawSize"`
	StoredSize int64  `json:"storedSize"`
	// Optional placement hints for the publisher. Never used as filenames.
	RawBlake3    string `json:"rawBlake3,omitempty"`
	StoredBlake3 string `json:"storedBlake3,omitempty"`
	RawSHA256    string `json:"rawSha256"`
	StoredSHA256 string `json:"storedSha256"`
}

type indexedFile struct {
	staticEntry
	// After one complete round trip the pinned pair of hashes proves this
	// object decodes correctly. Always re-verify the actual bytes from disk.
	checked atomic.Bool
}

type indexedSite struct {
	root             *os.Root
	files            map[string]*indexedFile
	fallback, policy string
	tls, public      bool
}

func staticSHA256(p []byte) string {
	sum := sha256.Sum256(p)
	return hex.EncodeToString(sum[:])
}

func validDigestHex(v string) bool {
	if len(v) != 64 || strings.ToLower(v) != v {
		return false
	}
	_, err := hex.DecodeString(v)
	return err == nil
}

// Only addresses derived from validated fixed-length digests ever reach
// os.Root. Logical names (including the SPA fallback) are map lookups only.
func validStaticName(name string) bool {
	if len(name) > 1024 || !fs.ValidPath(name) || strings.ContainsAny(name, "\\:") ||
		strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return false
	}
	for segment := range strings.SplitSeq(name, "/") {
		if strings.HasPrefix(segment, ".") && segment != ".well-known" {
			return false
		}
	}
	return true
}

func (f *staticEntry) validate() bool {
	if !validStaticName(f.Path) || !validDigestHex(f.RawSHA256) || !validDigestHex(f.StoredSHA256) ||
		f.RawSize < 0 || f.RawSize > maxStaticObjectBytes || f.StoredSize < 0 || f.StoredSize > maxStaticObjectBytes {
		return false
	}
	if (f.RawBlake3 != "" && !validDigestHex(f.RawBlake3)) ||
		(f.StoredBlake3 != "" && !validDigestHex(f.StoredBlake3)) {
		return false
	}
	switch f.Encoding {
	case "br":
		if f.StoredSize == 0 {
			return false
		}
	case "identity":
		if f.StoredSize != f.RawSize || f.StoredSHA256 != f.RawSHA256 {
			return false
		}
	default:
		return false
	}
	if f.MediaType == "" {
		f.MediaType = mime.TypeByExtension(path.Ext(f.Path))
		if f.MediaType == "" {
			f.MediaType = "application/octet-stream"
		}
	}
	if len(f.MediaType) > 512 || strings.IndexFunc(f.MediaType, unicode.IsControl) >= 0 {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(f.MediaType)
	return err == nil && strings.Contains(mediaType, "/")
}

func readStaticFile(root *os.Root, name string, limit int64, expectedHash string) ([]byte, error) {
	st, err := root.Lstat(name)
	if err != nil || !st.Mode().IsRegular() || st.Size() < 0 || st.Size() > limit {
		return nil, errors.New("invalid indexed file")
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, errors.New("cannot open indexed file")
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(st, opened) || opened.Size() != st.Size() {
		return nil, errors.New("indexed file changed during open")
	}
	data := make([]byte, opened.Size())
	if _, err = io.ReadFull(file, data); err != nil {
		return nil, errors.New("short indexed file")
	}
	if n, err := file.Read(make([]byte, 1)); n != 0 || err != io.EOF || staticSHA256(data) != expectedHash {
		return nil, errors.New("indexed file failed verification")
	}
	return data, nil
}

func bindStaticIndex(dir *os.Root, digest, fallback string, tls, public bool, headers http.Header) (http.Handler, error) {
	if dir == nil || !validDigestHex(digest) {
		return nil, errors.New("invalid static index pin")
	}
	raw, err := readStaticFile(dir, staticIndexName, maxStaticIndexBytes, digest)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(raw) {
		return nil, errors.New("invalid static index text")
	}
	site := &indexedSite{root: dir, files: make(map[string]*indexedFile), tls: tls, public: public}
	if err = site.parse(raw); err != nil {
		return nil, err
	}
	if fallback != "" {
		site.fallback = strings.TrimPrefix(fallback, "/")
		if site.files[site.fallback] == nil {
			return nil, errors.New("unlisted static fallback")
		}
	}
	// Policy changes invalidate validators. Moving an unrelated file in the
	// same release must not invalidate cached bytes of the selected file.
	policy, err := json.Marshal(headers)
	if err != nil {
		return nil, err
	}
	site.policy = fmt.Sprintf("%t/%s", public, staticSHA256(policy))
	return site, nil
}

// Bound the number of decoded entries before allocating them. A small JSON
// array of millions of empty objects can otherwise dwarf the byte limit.
func (s *indexedSite) parse(raw []byte) error {
	bad := errors.New("invalid static index")
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	next := func(want json.Delim) bool { tok, err := d.Token(); return err == nil && tok == want }
	if !next('{') {
		return bad
	}
	var version int
	var totalRaw, totalStored int64
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return bad
		}
		switch key {
		case "version":
			if version != 0 || d.Decode(&version) != nil || version != 1 {
				return bad
			}
		case "files":
			if len(s.files) > 0 || !next('[') {
				return bad
			}
			for d.More() {
				f := &indexedFile{staticEntry: staticEntry{StoredSize: -1, RawSize: -1}}
				if len(s.files) >= maxStaticFiles || d.Decode(&f.staticEntry) != nil ||
					!f.validate() || s.files[f.Path] != nil {
					return bad
				}
				totalRaw += f.RawSize
				totalStored += f.StoredSize
				if totalRaw > maxStaticTotalBytes || totalStored > maxStaticTotalBytes {
					return bad
				}
				s.files[f.Path] = f
			}
			if !next(']') || len(s.files) == 0 {
				return bad
			}
		default:
			return bad
		}
	}
	if !next('}') || version != 1 || len(s.files) == 0 || d.Decode(new(any)) != io.EOF {
		return bad
	}
	for name := range s.files {
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if s.files[dir] != nil {
				return bad
			}
		}
	}
	return nil
}

func (s *indexedSite) lookup(requestPath string) *indexedFile {
	name := strings.TrimPrefix(requestPath, "/")
	if name == "" {
		name = "index.html"
	}
	if strings.HasSuffix(name, "/") {
		name += "index.html"
	}
	if !validStaticName(name) {
		return nil
	}
	if file := s.files[name]; file != nil {
		return file
	}
	if file := s.files[name+"/index.html"]; file != nil {
		return file
	}
	return s.files[s.fallback]
}

// Check exact output length, EOF and digest. Limit even a validly indexed
// stream to its declared raw size before sending any response headers.
func (f *indexedFile) read(dir *os.Root, br, decode bool) ([]byte, error) {
	st, err := dir.Lstat(staticObjectDir)
	if err != nil || !st.IsDir() {
		return nil, errors.New("invalid object directory")
	}
	data, err := readStaticFile(dir, staticObjectDir+"/"+f.StoredSHA256, f.StoredSize, f.StoredSHA256)
	if err != nil || int64(len(data)) != f.StoredSize {
		return nil, errors.New("object unavailable")
	}
	if decode {
		reader := brotli.NewReader(bytes.NewReader(data))
		var raw bytes.Buffer
		raw.Grow(int(f.RawSize) + 1024)
		n, err := io.Copy(&raw, io.LimitReader(reader, f.RawSize+1))
		if err != nil || n != f.RawSize || staticSHA256(raw.Bytes()) != f.RawSHA256 {
			return nil, errors.New("invalid Brotli payload")
		}
		f.checked.Store(true)
		if !br {
			return raw.Bytes(), nil
		}
	}
	return data, nil
}
