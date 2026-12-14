// Negotiated static responses on an already authorized directory route.
package main

import (
	"bytes"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// RFC 9110 qvalue, in thousandths. Malformed weights never grant a coding.
func staticWeight(param string) int {
	k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
	if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
		return 0
	}
	whole, frac, _ := strings.Cut(strings.TrimSpace(v), ".")
	if (whole != "0" && whole != "1") || len(frac) > 3 {
		return 0
	}
	weight := 0
	for _, c := range frac + "000"[:3-len(frac)] {
		if c < '0' || c > '9' {
			return 0
		}
		weight = weight*10 + int(c-'0')
	}
	if whole == "1" {
		if weight != 0 {
			return 0
		}
		return 1000
	}
	return weight
}

// A wildcard alone never opts a client into Brotli. Identity is implicitly
// acceptable unless explicitly excluded, or excluded by an unmatched *;q=0.
func selectStaticEncoding(header http.Header, canBrotli bool) (br, ok bool) {
	weights := map[string]int{}
	for _, line := range header.Values("Accept-Encoding") {
		for item := range strings.SplitSeq(line, ",") {
			name, param, weighted := strings.Cut(item, ";")
			name = strings.ToLower(strings.TrimSpace(name))
			if name != "br" && name != "identity" && name != "*" {
				continue
			}
			q := 1000
			if weighted {
				q = staticWeight(param)
			}
			// Contradictory duplicate requests cannot override an exclusion.
			if old, set := weights[name]; !set || q < old {
				weights[name] = q
			}
		}
	}
	identity, explicit := weights["identity"]
	if canBrotli && weights["br"] > 0 && weights["br"] >= identity {
		return true, true
	}
	if explicit {
		return false, identity > 0
	}
	wildcard, set := weights["*"]
	return false, !set || wildcard > 0
}

// ServeContent owns conditional requests and identity ranges. Do not
// advertise a range over a full Brotli response, nor send body framing for
// the requested representation if a precondition failed.
type staticResponse struct {
	http.ResponseWriter
	br          bool
	singleRange bool
	size        int
}

func (w staticResponse) WriteHeader(status int) {
	h := w.Header()
	// ServeContent can produce an empty 206 for bytes=-0, or an empty
	// 200 when it ignores a range on a zero-length object. Correct only
	// those zero-byte successes after it has evaluated all preconditions.
	if w.singleRange && h.Get("Content-Length") == "0" &&
		(status == http.StatusPartialContent || (status == http.StatusOK && w.size == 0)) {
		status = http.StatusRequestedRangeNotSatisfiable
		h.Set("Content-Range", "bytes */"+strconv.Itoa(w.size))
		h.Del("Accept-Ranges")
	}
	if w.br {
		h.Del("Accept-Ranges")
	}
	if status >= 400 {
		h.Set("Cache-Control", "no-store")
		h.Del("Content-Encoding")
		h.Del("Content-Length")
		h.Del("ETag")
	}
	w.ResponseWriter.WriteHeader(status)
}

func (s *indexedSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	keepPrivate := !s.public && !strings.Contains(strings.ToLower(h.Get("Cache-Control")), "no-store")
	h.Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	file := s.lookup(r.URL.Path)
	if file == nil {
		http.NotFound(w, r)
		return
	}
	h.Add("Vary", "Accept-Encoding")
	br, ok := selectStaticEncoding(r.Header, s.tls && file.Encoding == "br")
	if !ok {
		http.Error(w, "Not Acceptable", http.StatusNotAcceptable)
		return
	}

	decode := file.Encoding == "br" && (!br || !file.checked.Load())
	need := max(file.StoredSize, int64(64<<10))
	if decode {
		need += file.RawSize + (20 << 20)
	}
	if err := staticReadBudget.Acquire(r.Context(), need); err != nil {
		return
	}
	defer staticReadBudget.Release(need)
	data, err := file.read(s.root, br, decode)
	if err != nil {
		// A missing listed object is a damaged release, never an SPA miss.
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		return
	}
	if keepPrivate {
		h.Set("Cache-Control", "private, no-cache")
	}
	h.Set("Content-Type", file.MediaType)
	digest, coding := file.RawSHA256, "identity"
	if br {
		h.Set("Content-Encoding", "br")
		h.Set("Content-Length", strconv.Itoa(len(data)))
		digest, coding = file.StoredSHA256, "br"
	}
	validator := fmt.Sprintf("truffle-static-v1\x00%s\x00%s\x00%s\x00%s", coding, digest, file.MediaType, s.policy)
	h.Set("ETag", strconv.Quote(staticSHA256([]byte(validator))))
	// Ignore Range on HEAD and on negotiated Brotli. Never reuse decoded
	// byte offsets in an encoded stream. A zero modtime avoids stale 304s
	// when a mutable mount rolls back to bytes from an older file.
	if (br || r.Method == http.MethodHead) && r.Header.Get("Range") != "" {
		r = r.Clone(r.Context())
		r.Header.Del("Range")
	}
	response := staticResponse{ResponseWriter: w, br: br, size: len(data)}
	if spec, ok := strings.CutPrefix(r.Header.Get("Range"), "bytes="); ok && strings.Contains(spec, "-") && !strings.Contains(spec, ",") {
		// With no modtime, only a matching strong tag permits If-Range.
		// A stale validator still gets the complete 200, even if empty.
		limit := r.Header.Get("If-Range")
		response.singleRange = limit == "" || strings.TrimSpace(limit) == h.Get("ETag")
	}
	http.ServeContent(response, r, file.Path, time.Time{}, bytes.NewReader(data))
}
