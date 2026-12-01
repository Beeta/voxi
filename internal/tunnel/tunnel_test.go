package tunnel

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestStartTunnelReportsRateLimit: cloudflared gives up at once when the
// quick-tunnel service answers 429, and the 429 only exists in its stderr.
// The error must carry it instead of the old "timeout" after 30 seconds.
func TestStartTunnelReportsRateLimit(t *testing.T) {
	bin := writeScript(t, `
echo "2026-12-01T11:41:51Z INF Requesting new quick Tunnel on trycloudflare.com..." 1>&2
echo "quick tunnel provisioning failed with status 429" 1>&2
exit 1
`)
	start := time.Now()
	_, err := StartTunnel(context.Background(), 1234, bin)
	if err == nil {
		t.Fatal("StartTunnel succeeded on a rate-limited cloudflared")
	}
	if !strings.Contains(err.Error(), "429") || !strings.Contains(err.Error(), "限流") {
		t.Errorf("error %q does not say it was rate-limited", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v to report an immediate exit", d)
	}
}

// TestStartTunnelReadsURLAndRegistration: the URL comes from cloudflared's
// output, and the caller gets it before the process is cancelled.
func TestStartTunnelReadsURLAndRegistration(t *testing.T) {
	bin := writeScript(t, `
echo "2026-12-01T11:42:08Z INF | https://challenged-restructuring-brother-popular.trycloudflare.com |" 1>&2
echo "2026-12-01T11:42:08Z INF Registered tunnel connection connIndex=0" 1>&2
exec sleep 30
`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	base, err := StartTunnel(ctx, 1234, bin)
	if err != nil {
		t.Fatalf("StartTunnel: %v", err)
	}
	want := "https://challenged-restructuring-brother-popular.trycloudflare.com"
	if base != want {
		t.Errorf("base = %q, want %q", base, want)
	}
}

// TestStartTunnelTimeoutCarriesTail: a cloudflared that stays quiet must not
// leave an error with no clue in it.
func TestStartTunnelTimeoutCarriesTail(t *testing.T) {
	old := tunnelStartTimeout
	tunnelStartTimeout = 200 * time.Millisecond
	defer func() { tunnelStartTimeout = old }()

	bin := writeScript(t, `
echo "2026-12-01T11:42:08Z INF Requesting new quick Tunnel on trycloudflare.com..." 1>&2
exec sleep 30
`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := StartTunnel(ctx, 1234, bin)
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("error = %v, want a timeout", err)
	}
	if !strings.Contains(err.Error(), "Requesting new quick Tunnel") {
		t.Errorf("error %q drops cloudflared's last output", err)
	}
}

// TestDoHProberResolvesThroughTheEndpoint: the probe must reach the tunnel
// hostname through the DoH endpoint, not the system resolver — that one is
// what answered NXDOMAIN for a fresh trycloudflare name on an office LAN.
func TestDoHProberResolvesThroughTheEndpoint(t *testing.T) {
	file := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "audio")
	}))
	defer file.Close()
	_, port, err := net.SplitHostPort(strings.TrimPrefix(file.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	doh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if name := r.URL.Query().Get("name"); name != "fresh.trycloudflare.test" {
			fmt.Fprint(w, `{"Status":3}`)
			return
		}
		fmt.Fprint(w, `{"Status":0,"Answer":[{"type":1,"data":"127.0.0.1"}]}`)
	}))
	defer doh.Close()

	// Nothing could resolve this name through the system resolver.
	probeURL := "http://fresh.trycloudflare.test:" + port + "/audio"
	if err := probeOnce(context.Background(), dohProber(doh.URL), probeURL); err != nil {
		t.Fatalf("probe through DoH: %v", err)
	}
}

// writeScript writes an executable shell script and returns its path.
func writeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cloudflared")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestStartFileServerServesAwkwardNames covers files whose names would not
// survive being pasted into a route. The route used to carry the file's own
// name, and Go 1.22's ServeMux reads a space in a pattern as the method
// separator: "2026-10-12 16_03_03.mp3" made HandleFunc panic, which took the
// whole app down, since transcription runs in a goroutine.
func TestStartFileServerServesAwkwardNames(t *testing.T) {
	names := []string{
		"2026-10-12 16_03_03.mp3", // spaces
		"会议 记录.m4a",               // spaces and non-ASCII
		"a{b}c.wav",               // ServeMux wildcard syntax
		"weird.",                  // empty extension
		"noext",                   // no extension
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), name)
			if err := os.WriteFile(path, []byte("audio"), 0o644); err != nil {
				t.Fatal(err)
			}
			port, route, shutdown, err := StartFileServer(path)
			if err != nil {
				t.Fatalf("StartFileServer: %v", err)
			}
			defer shutdown(context.Background())
			if port == 0 || route == "" {
				t.Fatalf("StartFileServer returned port %d, route %q", port, route)
			}

			client := &http.Client{Timeout: 5 * time.Second}
			resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, route))
			if err != nil {
				t.Fatalf("GET %s: %v", route, err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200", route, resp.StatusCode)
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(body) != "audio" {
				t.Errorf("the served file holds %q, want the file's contents", body)
			}
		})
	}
}

// TestWatchedFileServerCountsFetchesNotProbes: the bytes the service fetches
// are reported, the reachability probes' are not.
func TestWatchedFileServerCountsFetchesNotProbes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.m4a")
	os.WriteFile(path, []byte("0123456789"), 0o644)
	var sent int64
	port, route, shutdown, err := StartWatchedFileServer(path, func(n int64) { sent += n })
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(context.Background())
	url := fmt.Sprintf("http://127.0.0.1:%d%s", port, route)

	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set(ProbeHeader, "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if sent != 0 {
		t.Fatalf("a probe counted %d bytes", sent)
	}
	resp, err = http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if sent != 10 {
		t.Errorf("the fetch counted %d bytes, want 10", sent)
	}
}
