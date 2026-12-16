package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseAllow(t *testing.T) {
	networks := parseAllow(" 10.0.0.5 , fd00::/8,bad, ,192.168.1.0/24 ")
	if len(networks) != 3 {
		t.Fatalf("got %d networks: %v", len(networks), networks)
	}
	for _, c := range []struct {
		ip   string
		want bool
	}{
		{"10.0.0.5", true},
		{"10.0.0.6", false},
		{"fd00::1", true},
		{"192.168.1.7", true},
		{"192.168.2.7", false},
		{"::1", false},
	} {
		if got := allowed(net.ParseIP(c.ip), networks); got != c.want {
			t.Errorf("%s: got %v, want %v", c.ip, got, c.want)
		}
	}
	if allowed(net.ParseIP("10.0.0.5"), parseAllow("")) {
		t.Error("an empty allowlist must refuse everything")
	}
}

// privateTest starts a backend on loopback and a private listener in front of it, like serve does.
func privateTest(t *testing.T, allow string) (front, backend string) {
	t.Helper()
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(w, r.Body)
	}))
	t.Cleanup(echo.Close)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(echo.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go servePrivate(listener, port, parseAllow(allow))
	return listener.Addr().String(), echo.URL
}

func TestPrivateForwardsAllowed(t *testing.T) {
	front, _ := privateTest(t, "127.0.0.1")
	connection, err := net.Dial("tcp", front)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	_ = connection.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := connection.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\nhi")); err != nil {
		t.Fatal(err)
	}
	answer, _ := io.ReadAll(connection)
	if !strings.Contains(string(answer), "200") || !strings.HasSuffix(string(answer), "hi") {
		t.Errorf("got %q", answer)
	}
}

func TestPrivateRefusesOthers(t *testing.T) {
	front, _ := privateTest(t, "10.0.0.0/8")
	connection, err := net.Dial("tcp", front)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	_ = connection.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = connection.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))
	// Closing with the request unread resets the connection, so the read may fail: what matters
	// is that nothing came back.
	answer, _ := io.ReadAll(connection)
	if len(answer) != 0 {
		t.Errorf("got %q, want nothing", answer)
	}
}

func TestRemoteIP(t *testing.T) {
	if got := remoteIP(&net.TCPAddr{IP: net.ParseIP("fd00::1"), Port: 1}); !got.Equal(net.ParseIP("fd00::1")) {
		t.Errorf("got %v", got)
	}
	if got := remoteIP(&net.TCPAddr{IP: net.ParseIP("10.1.2.3"), Port: 1}); !got.Equal(net.ParseIP("10.1.2.3")) {
		t.Errorf("got %v", got)
	}
}
