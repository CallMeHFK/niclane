package httpproxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/CallMeHFK/niclane/internal/config"
	"github.com/CallMeHFK/niclane/internal/lane"
	"github.com/CallMeHFK/niclane/internal/metrics"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newLane(t *testing.T, lc *config.LaneConfig) *lane.Lane {
	t.Helper()
	l, err := lane.New(lc, discardLogger(), metrics.NewRegistry().Register(lc.Name))
	if err != nil {
		t.Fatal(err)
	}
	l.Refresh()
	return l
}

// startProxy launches an HTTP proxy handler on 127.0.0.1 and returns its URL.
func startProxy(t *testing.T, egress lane.Provider) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(NewHandler(egress, discardLogger(), 0, context.Background()))
	t.Cleanup(srv.Close)
	return srv
}

// TestHTTPConnectPipelinedBytes: bytes the client sends in the same segment
// as the CONNECT header (after it) must reach the backend, not be dropped.
func TestHTTPConnectPipelinedBytes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	payload := make(chan []byte, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			payload <- nil
			return
		}
		defer conn.Close()
		buf := make([]byte, 1024)
		n, _ := conn.Read(buf)
		payload <- buf[:n]
	}()

	l := newLane(t, &config.LaneConfig{Name: "lo", Listen: "127.0.0.1:0", BindIP: "127.0.0.1"})
	proxy := startProxy(t, l)

	conn, err := net.Dial("tcp", proxy.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	target := ln.Addr().String()
	// CONNECT header and tunnel data in ONE write, like pipelining clients do.
	req := "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n\r\n"
	if _, err := conn.Write([]byte(req + "pipelined-payload")); err != nil {
		t.Fatal(err)
	}
	// Consume the 200 response head.
	buf := make([]byte, 1024)
	var head []byte
	for len(head) < 4 || string(head[len(head)-4:]) != "\r\n\r\n" {
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		head = append(head, buf[:n]...)
	}

	got := <-payload
	if string(got) != "pipelined-payload" {
		t.Fatalf("backend got %q, want %q", string(got), "pipelined-payload")
	}
}

func TestHTTPForwardAbsoluteURI(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Backend", "yes")
		_, _ = io.WriteString(w, "from-backend")
	}))
	defer backend.Close()

	l := newLane(t, &config.LaneConfig{Name: "lo", Listen: "127.0.0.1:0", BindIP: "127.0.0.1"})
	proxy := startProxy(t, l)

	req, err := http.NewRequest(http.MethodGet, backend.URL+"/hello", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Send the request through the proxy with the standard proxy transport.
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(mustURL(t, proxy.URL))},
		Timeout:   5 * time.Second,
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "from-backend" {
		t.Fatalf("body = %q", string(body))
	}
	if resp.Header.Get("X-Backend") != "yes" {
		t.Fatal("backend header lost")
	}
}

func TestHTTPConnectTunnel(t *testing.T) {
	// A raw TCP echo backend behind CONNECT.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 4096)
				for {
					n, err := c.Read(buf)
					if n > 0 {
						c.Write(buf[:n])
					}
					if err != nil {
						return
					}
				}
			}(conn)
		}
	}()

	l := newLane(t, &config.LaneConfig{Name: "lo", Listen: "127.0.0.1:0", BindIP: "127.0.0.1"})
	proxy := startProxy(t, l)

	conn, err := net.Dial("tcp", proxy.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	connect := "CONNECT " + ln.Addr().String() + " HTTP/1.1\r\nHost: " + ln.Addr().String() + "\r\n\r\n"
	if _, err := conn.Write([]byte(connect)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1024)
	n, _ := conn.Read(buf)
	if string(buf[:min(n, 4)]) != "HTTP" {
		t.Fatalf("unexpected CONNECT response: %q", buf[:n])
	}
	// Scan past the header terminator.
	head := string(buf[:n])
	idx := -1
	for i := 0; i+3 < n; i++ {
		if buf[i] == '\r' && buf[i+1] == '\n' && buf[i+2] == '\r' && buf[i+3] == '\n' {
			idx = i + 4
			break
		}
	}
	if idx == -1 {
		// Read more until terminator.
		extra := make([]byte, 1024)
		m, _ := conn.Read(extra)
		head += string(extra[:m])
		n += m
		for i := 0; i+3 < n; i++ {
			if buf[i] == '\r' && buf[i+1] == '\n' && buf[i+2] == '\r' && buf[i+3] == '\n' {
				idx = n // whole reply consumed; payload comes next
				break
			}
		}
		if idx == -1 {
			t.Fatalf("no CONNECT header terminator: %q", head)
		}
	}
	if _, err := conn.Write([]byte("tunnel-ping")); err != nil {
		t.Fatal(err)
	}
	m, err := conn.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf[:m]) != "tunnel-ping" {
		t.Fatalf("echo mismatch: %q", string(buf[:m]))
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// startFinWaitBackend accepts connections, drains until the peer's FIN, then
// answers "goodbye" — a backend that waits for the client to half-close.
func startFinWaitBackend(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				one := make([]byte, 1)
				for {
					if _, err := c.Read(one); err != nil {
						break // FIN: the relay half-closed this side
					}
				}
				c.Write([]byte("goodbye"))
			}(c)
		}
	}()
	return ln.Addr().String()
}

// startEchoBackend is a raw TCP echo server used as a CONNECT target.
func startEchoBackend(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 4096)
				for {
					n, err := c.Read(buf)
					if n > 0 {
						if _, werr := c.Write(buf[:n]); werr != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()
	return ln.Addr().String()
}

// readConnectHead reads the CONNECT response head byte-by-byte (no
// over-read into the tunnel payload) and returns it.
func readConnectHead(t *testing.T, conn net.Conn) string {
	t.Helper()
	var head []byte
	one := make([]byte, 1)
	for {
		n, err := conn.Read(one)
		if n > 0 {
			head = append(head, one[0])
			if len(head) >= 4 && string(head[len(head)-4:]) == "\r\n\r\n" {
				return string(head)
			}
		}
		if err != nil {
			t.Fatalf("read CONNECT head: %v", err)
		}
	}
}

// TestConnectTunnelHalfCloseReachesBackend: the hijacked-connection wrapper
// must forward CloseWrite, or the relay's half-close is a no-op and a backend
// waiting for the client's FIN never replies (the tunnel then wedges for the
// process lifetime when no idle timeout is configured).
func TestConnectTunnelHalfCloseReachesBackend(t *testing.T) {
	backend := startFinWaitBackend(t)
	l := newLane(t, &config.LaneConfig{Name: "lo", Listen: "127.0.0.1:0", BindIP: "127.0.0.1"})
	proxy := startProxy(t, l)

	conn, err := net.Dial("tcp", proxy.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", backend, backend)
	if head := readConnectHead(t, conn); !strings.Contains(head, "200") {
		t.Fatalf("CONNECT failed: %q", head)
	}
	if _, err := conn.Write([]byte("hi")); err != nil {
		t.Fatal(err)
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 7)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("no response after client half-close: %v (egress FIN never reached the backend)", err)
	}
	if string(buf) != "goodbye" {
		t.Fatalf("got %q, want %q", string(buf), "goodbye")
	}
}

// TestConnectWatchersExitWithTunnels: the per-tunnel shutdown watcher must
// exit when the tunnel finishes. Parked on the lane context for the process
// lifetime, it leaked one goroutine per CONNECT — and with the half-close
// defect the relay goroutines wedged too, accumulating buffers without bound
// under failure-path churn.
func TestConnectWatchersExitWithTunnels(t *testing.T) {
	echo := startEchoBackend(t)
	l := newLane(t, &config.LaneConfig{Name: "lo", Listen: "127.0.0.1:0", BindIP: "127.0.0.1"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(NewHandler(l, discardLogger(), 0, ctx))
	defer srv.Close()
	time.Sleep(100 * time.Millisecond)
	base := runtime.NumGoroutine()
	for i := 0; i < 20; i++ {
		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", echo, echo)
		if head := readConnectHead(t, conn); !strings.Contains(head, "200") {
			t.Fatalf("CONNECT failed: %q", head)
		}
		if _, err := conn.Write([]byte("ping")); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(conn, make([]byte, 4)); err != nil {
			t.Fatal(err)
		}
		conn.Close()
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		n := runtime.NumGoroutine()
		if n <= base+2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutines grew from %d to %d after 20 finished tunnels; shutdown watchers or relay goroutines outlive their tunnels", base, n)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
