package supervisor

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func writeCfg(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "niclane.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const cfgA = `
admin: 127.0.0.1:18090
lanes:
  - name: a
    listen: 127.0.0.1:18091
    bind_ip: 127.0.0.1
`

// Identical to cfgA modulo whitespace: reloading must not churn lanes.
const cfgASame = `
admin: 127.0.0.1:18090

lanes:
  - name: a
    listen: 127.0.0.1:18091
    bind_ip: 127.0.0.1
`

const cfgRenamed = `
admin: 127.0.0.1:18090
lanes:
  - name: b
    listen: 127.0.0.1:18092
    bind_ip: 127.0.0.1
`

const cfgInvalid = `
lanes:
  - name: x
`

func TestHotReload(t *testing.T) {
	path := writeCfg(t, cfgA)
	sup, err := New(path, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sup.Start(ctx); err != nil {
		t.Fatal(err)
	}

	st := sup.Status()
	if len(st.Lanes) != 1 || st.Lanes[0].Name != "a" || !st.Lanes[0].Healthy {
		t.Fatalf("initial status wrong: %+v", st)
	}
	if st.Lanes[0].BindMode != "source-ip" {
		t.Fatalf("bind mode = %q, want source-ip", st.Lanes[0].BindMode)
	}

	// Same config (modulo whitespace): the lane instance must be kept (no churn).
	if err := os.WriteFile(path, []byte(cfgASame), 0o600); err != nil {
		t.Fatal(err)
	}
	before := sup.lanes["a"]
	if err := sup.Reload(); err != nil {
		t.Fatalf("reload same config: %v", err)
	}
	if sup.lanes["a"] != before {
		t.Fatal("unchanged lane was recreated")
	}

	// Renamed lane on another port: old stops, new starts.
	if err := os.WriteFile(path, []byte(cfgRenamed), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sup.Reload(); err != nil {
		t.Fatalf("reload renamed: %v", err)
	}
	st = sup.Status()
	if len(st.Lanes) != 1 || st.Lanes[0].Name != "b" || !st.Lanes[0].Healthy {
		t.Fatalf("status after rename wrong: %+v", st)
	}
	if _, ok := sup.lanes["a"]; ok {
		t.Fatal("old lane still running")
	}

	// Invalid config: reload must fail and keep the previous state running.
	if err := os.WriteFile(path, []byte(cfgInvalid), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sup.Reload(); err == nil {
		t.Fatal("reload of invalid config must fail")
	}
	st = sup.Status()
	if len(st.Lanes) != 1 || st.Lanes[0].Name != "b" {
		t.Fatalf("state corrupted after failed reload: %+v", st)
	}

	// A reload whose new admin address cannot bind must be rejected wholesale:
	// the old admin endpoint keeps serving and the lanes stay untouched.
	holdLn, err := net.Listen("tcp", "127.0.0.1:18099") // occupies the target port
	if err != nil {
		t.Fatal(err)
	}
	defer holdLn.Close()
	broken := `
admin: 127.0.0.1:18099
lanes:
  - name: c
    listen: 127.0.0.1:18093
    bind_ip: 127.0.0.1
`
	if err := os.WriteFile(path, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sup.Reload(); err == nil {
		t.Fatal("reload with unbindable admin must fail")
	}
	if got := len(sup.Status().Lanes); got != 1 || sup.Status().Lanes[0].Name != "b" {
		t.Fatalf("lanes changed despite failed admin reload: %+v", sup.Status().Lanes)
	}
	resp, err := http.Get("http://127.0.0.1:18090/status")
	if err != nil {
		t.Fatalf("old admin endpoint lost after failed reload: %v", err)
	}
	resp.Body.Close()

	sup.Stop()
	if len(sup.lanes) != 0 {
		t.Fatal("lanes still running after Stop")
	}
	if sup.adminAddr != "" {
		t.Fatal("adminAddr not reset by Stop")
	}
}

const cfgCandidates = `
lanes:
  - name: c
    listen: 127.0.0.1:18093
    candidates:
      - upstream: http://127.0.0.1:1
    discover:
      interval: 2s
      interfaces: ["niclane-test-none*"]
`

func TestStatusIncludesCandidates(t *testing.T) {
	path := writeCfg(t, cfgCandidates)
	sup, err := New(path, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sup.Start(ctx); err != nil {
		t.Fatal(err)
	}
	st := sup.Status()
	if len(st.Lanes) != 1 {
		t.Fatalf("lanes = %d", len(st.Lanes))
	}
	ls := st.Lanes[0]
	if ls.Egress != "candidates:1" {
		t.Fatalf("egress = %q", ls.Egress)
	}
	if len(ls.Candidates) != 1 || ls.Candidates[0].Source != "static" || ls.Candidates[0].Priority != 1000 {
		t.Fatalf("candidates = %+v", ls.Candidates)
	}
}

const cfgDiscoverPorts = `
admin: 127.0.0.1:18095
discovery:
  ports: [10808]
lanes:
  - name: d
    listen: 127.0.0.1:18096
    discover:
      interfaces: ["niclane-test-none*"]
  - name: plain
    listen: 127.0.0.1:18097
    bind_ip: 127.0.0.1
`

func TestReloadAppliesGlobalDiscoveryToDiscoverLanes(t *testing.T) {
	path := writeCfg(t, cfgDiscoverPorts)
	sup, err := New(path, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sup.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer sup.Stop()

	dBefore, pBefore := sup.lanes["d"], sup.lanes["plain"]
	if dBefore == nil || pBefore == nil {
		t.Fatalf("lanes missing: %+v", sup.lanes)
	}

	if err := sup.Reload(); err != nil {
		t.Fatal(err)
	}
	if sup.lanes["d"] != dBefore || sup.lanes["plain"] != pBefore {
		t.Fatal("identical reload churned lanes")
	}

	updated := strings.Replace(cfgDiscoverPorts, "ports: [10808]", "ports: [10808, 10809]", 1)
	if err := os.WriteFile(path, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sup.Reload(); err != nil {
		t.Fatal(err)
	}
	if sup.lanes["d"] == dBefore {
		t.Fatal("discover lane must restart when global discovery settings change")
	}
	if sup.lanes["plain"] != pBefore {
		t.Fatal("lane without discover must not restart on a global discovery change")
	}
	got := sup.lanes["d"].disc
	if got == nil || len(got.Ports) != 2 || got.Ports[1] != 10809 {
		t.Fatalf("restarted lane has discovery = %+v, want ports [10808 10809]", got)
	}
}

// TestFailurePathChurnBounded drives the full serve path the way a failing
// phone uplink does: the upstream accepts TCP and immediately closes (the
// "candidate unhealthy EOF" shape), and clients retry in a loop. Every
// finished connection must release its goroutines; before the fix each one
// left a shutdown watcher parked for the process lifetime, so goroutines and
// retained connections grew linearly with churn until the host OOMed.
func TestFailurePathChurnBounded(t *testing.T) {
	upLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upLn.Close()
	go func() {
		for {
			c, err := upLn.Accept()
			if err != nil {
				return
			}
			c.Close() // EOF during the upstream handshake
		}
	}()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	lp := probe.Addr().(*net.TCPAddr).Port
	probe.Close()

	cfg := writeCfg(t, fmt.Sprintf(`log_level: error
lanes:
  - name: phone
    listen: 127.0.0.1:%d
    type: socks5
    strict: true
    candidates:
      - upstream: http://%s
    discover:
      interfaces: ["niclane-missing0"]
      interval: 2s
      probe_url: http://probe.example/
`, lp, upLn.Addr().String()))
	sup, err := New(cfg, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sup.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer sup.Stop()
	time.Sleep(300 * time.Millisecond)
	base := runtime.NumGoroutine()

	addr := fmt.Sprintf("127.0.0.1:%d", lp)
	for i := 0; i < 150; i++ {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := c.Write([]byte{5, 1, 0}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(c, make([]byte, 2)); err != nil {
			t.Fatal(err)
		}
		req := []byte{5, 1, 0, 3, byte(len("example.com"))}
		req = append(req, "example.com"...)
		req = append(req, 0x01, 0xbb)
		if _, err := c.Write(req); err != nil {
			t.Fatal(err)
		}
		io.ReadFull(c, make([]byte, 10)) // reply (failure code) or close
		c.Close()
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		n := runtime.NumGoroutine()
		if n <= base+4 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutines grew from %d to %d after 150 failed connections; the failure path retains goroutines per connection", base, n)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
