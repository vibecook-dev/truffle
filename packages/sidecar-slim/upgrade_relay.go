// The answer to a WebSocket upgrade on the hijack path. The two connections
// are bridged only once the backend accepts the upgrade.
package main

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// upgradeAnswerLimit bounds the bytes of the backend's answer to an upgrade
// that the engine reads before it bridges: the heads up to an accepted 101,
// or a refusal in full. It is the standard library's own limit on a request
// head.
const upgradeAnswerLimit = http.DefaultMaxHeaderBytes

// upgradeAnswerTimeout bounds the wait for that answer, as the dial's own
// 10 s bounds the connect. It is a variable only so a test can shorten it.
var upgradeAnswerTimeout = 10 * time.Second

// relayUpgradeAnswer reads the backend's answer to the upgrade request req
// and relays it to client exactly as the backend sent it. Interim 1xx
// answers are relayed and read past. It reports true once the answer is a
// 101 with Upgrade: websocket: the head goes out with every byte already
// read behind it, and the deadlines it set are cleared. Any other answer is
// relayed as one complete response, and reported false; so is an answer
// that takes longer than timeout, is larger than upgradeAnswerLimit or does
// not parse, of which the client gets nothing more. Nothing is read from
// client here.
func relayUpgradeAnswer(client, backend net.Conn, req *http.Request, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	_ = backend.SetReadDeadline(deadline)
	_ = client.SetWriteDeadline(deadline)
	limited := &io.LimitedReader{R: backend, N: upgradeAnswerLimit}
	read := &recordingReader{r: limited}
	answer := bufio.NewReader(read)
	// relayParsed sends the bytes the parser has consumed and not yet sent.
	relayParsed := func() error {
		_, err := client.Write(read.buf.Next(read.buf.Len() - answer.Buffered()))
		return err
	}
	for {
		res, err := http.ReadResponse(answer, req)
		if err != nil {
			return false
		}
		switch {
		case res.StatusCode == http.StatusSwitchingProtocols && strings.EqualFold(res.Header.Get("Upgrade"), "websocket"):
			if _, err := client.Write(read.buf.Bytes()); err != nil {
				return false
			}
			_ = backend.SetReadDeadline(time.Time{})
			_ = client.SetWriteDeadline(time.Time{})
			return true
		case res.StatusCode/100 == 1 && res.StatusCode != http.StatusSwitchingProtocols:
			if relayParsed() != nil {
				return false
			}
		default:
			// Relay the answer only once it is whole: its framed end read
			// within the limit.
			if _, err := io.Copy(io.Discard, res.Body); err == nil && limited.N > 0 {
				_ = relayParsed()
			}
			return false
		}
	}
}

// recordingReader keeps every byte it reads, so an answer the engine parsed
// can be relayed byte for byte.
type recordingReader struct {
	r   io.Reader
	buf bytes.Buffer
}

func (rr *recordingReader) Read(p []byte) (int, error) {
	n, err := rr.r.Read(p)
	rr.buf.Write(p[:n])
	return n, err
}
