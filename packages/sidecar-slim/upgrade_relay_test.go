package main

import (
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

const acceptedUpgradeHead = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"

// TestUpgradeAnswerBounds: the backend has upgradeAnswerTimeout and
// upgradeAnswerLimit bytes for its answer. Past either, the caller gets
// nothing and the engine bridges nothing; after an accepted upgrade neither
// connection keeps a deadline.
func TestUpgradeAnswerBounds(t *testing.T) {
	if upgradeAnswerTimeout != 10*time.Second || upgradeAnswerLimit != 1<<20 {
		t.Fatalf("bounds = %v, %d", upgradeAnswerTimeout, upgradeAnswerLimit)
	}
	upgrade, err := http.NewRequest(http.MethodGet, "http://backend/socket", nil)
	if err != nil {
		t.Fatal(err)
	}
	// nothingArrives reports what the caller's end received within a moment.
	nothingArrives := func(t *testing.T, caller net.Conn) {
		t.Helper()
		_ = caller.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		if n, err := caller.Read(make([]byte, 1)); n > 0 || !isTimeout(err) {
			t.Errorf("caller received %d bytes, %v", n, err)
		}
	}

	t.Run("silent backend", func(t *testing.T) {
		client, caller := tcpPair(t)
		backend, _ := tcpPair(t)
		start := time.Now()
		if relayUpgradeAnswer(client, backend, upgrade, 200*time.Millisecond) {
			t.Fatal("bridged a backend that never answered")
		}
		if waited := time.Since(start); waited < 200*time.Millisecond || waited > 2*time.Second {
			t.Errorf("waited %v for a 200ms deadline", waited)
		}
		nothingArrives(t, caller)
	})

	t.Run("head over the limit", func(t *testing.T) {
		client, caller := tcpPair(t)
		backend, server := tcpPair(t)
		go func() {
			_, _ = io.WriteString(server, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nX-Big: "+strings.Repeat("a", upgradeAnswerLimit)+"\r\n\r\n")
		}()
		if relayUpgradeAnswer(client, backend, upgrade, 5*time.Second) {
			t.Fatal("bridged an oversized head")
		}
		nothingArrives(t, caller)
	})

	t.Run("refusal over the limit", func(t *testing.T) {
		client, caller := tcpPair(t)
		backend, server := tcpPair(t)
		go func() {
			body := strings.Repeat("a", upgradeAnswerLimit)
			_, _ = io.WriteString(server, "HTTP/1.1 400 Bad Request\r\nContent-Length: "+strconv.Itoa(len(body))+"\r\n\r\n"+body)
		}()
		if relayUpgradeAnswer(client, backend, upgrade, 5*time.Second) {
			t.Fatal("bridged a refusal")
		}
		nothingArrives(t, caller)
	})

	t.Run("deadlines cleared after a 101", func(t *testing.T) {
		client, caller := tcpPair(t)
		backend, server := tcpPair(t)
		if _, err := io.WriteString(server, acceptedUpgradeHead); err != nil {
			t.Fatal(err)
		}
		if !relayUpgradeAnswer(client, backend, upgrade, 200*time.Millisecond) {
			t.Fatal("refused an accepted upgrade")
		}
		got := make([]byte, len(acceptedUpgradeHead))
		if _, err := io.ReadFull(caller, got); err != nil || string(got) != acceptedUpgradeHead {
			t.Fatalf("relayed %q, %v", got, err)
		}
		time.Sleep(400 * time.Millisecond)
		if _, err := io.WriteString(server, "late"); err != nil {
			t.Fatal(err)
		}
		late := make([]byte, 4)
		if _, err := io.ReadFull(backend, late); err != nil {
			t.Errorf("backend read after the deadline would have passed: %v", err)
		}
		if _, err := io.WriteString(client, "late"); err != nil {
			t.Errorf("client write after the deadline would have passed: %v", err)
		}
	})
}

// withUpgradeAnswerTimeout shortens the engine's wait for an upgrade answer
// for one test. Call it before the serve starts.
func withUpgradeAnswerTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	previous := upgradeAnswerTimeout
	upgradeAnswerTimeout = d
	t.Cleanup(func() { upgradeAnswerTimeout = previous })
}
