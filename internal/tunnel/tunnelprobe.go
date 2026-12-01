package tunnel

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// tunnelProbeWindow bounds the wait for the tunnel edge to serve the file. A
// brand-new quick-tunnel hostname spends up to 60s in resolvers' negative
// cache (trycloudflare's NXDOMAIN TTL) before it can be looked up again, so a
// 60s window ended right as the cache expired and the name became usable.
const tunnelProbeWindow = 3 * time.Minute

// dohEndpoints resolve the tunnel hostname over HTTPS. The LAN resolver
// answered NXDOMAIN for fresh trycloudflare names (and is trusted over its
// secondaries), while public DNS had the record; UDP 53 to public resolvers is
// also often captured on office networks, so HTTPS is the safer path. The
// second endpoint is the one to survive a blocked 1.1.1.1.
var dohEndpoints = []string{
	"https://1.1.1.1/dns-query", // Cloudflare
	"https://223.5.5.5/resolve", // AliDNS
}

// dohClient asks the DoH endpoints; its own dials are to IP literals, so it
// never consults the resolver it is there to replace.
var dohClient = &http.Client{Timeout: 5 * time.Second}

// dohLookup resolves host's IPv4 addresses through endpoint.
func dohLookup(ctx context.Context, endpoint, host string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		endpoint+"?name="+url.QueryEscape(host)+"&type=A", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/dns-json")
	resp, err := dohClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("DoH HTTP %d", resp.StatusCode)
	}
	var r struct {
		Status int `json:"Status"`
		Answer []struct {
			Type int    `json:"type"`
			Data string `json:"data"`
		} `json:"Answer"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, err
	}
	switch r.Status {
	case 0: // NOERROR
	case 3: // NXDOMAIN
		return nil, fmt.Errorf("no such host")
	default:
		return nil, fmt.Errorf("DoH status %d", r.Status)
	}
	var ips []string
	for _, a := range r.Answer {
		if a.Type == 1 {
			ips = append(ips, a.Data)
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("no such host")
	}
	return ips, nil
}

// dohProber returns a probe client whose dials resolve the tunnel hostname
// through endpoint instead of the system resolver.
func dohProber(endpoint string) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := dohLookup(ctx, endpoint, host)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ip := range ips {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip, port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}}
}

// tunnelProbers returns probe clients: public DoH first (dodges the LAN
// resolver's negative cache), system DNS as fallback (DoH is blocked on some
// networks).
func tunnelProbers() []*http.Client {
	clients := make([]*http.Client, 0, len(dohEndpoints)+1)
	for _, endpoint := range dohEndpoints {
		clients = append(clients, dohProber(endpoint))
	}
	return append(clients, &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{
		DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
	}})
}

// probeOnce fetches the first bytes to confirm the file is reachable.
func probeOnce(ctx context.Context, client *http.Client, fileURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Range", "bytes=0-1")
	req.Header.Set(ProbeHeader, "1")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
		return nil
	}
	return fmt.Errorf("HTTP %d", resp.StatusCode)
}

// WaitTunnelReady polls the public URL until the tunnel edge serves the file.
func WaitTunnelReady(ctx context.Context, fileURL string) error {
	return WaitTunnelReadyWatched(ctx, fileURL, nil)
}

// WaitTunnelReadyWatched is WaitTunnelReady calling onAttempt before each
// round of probes with its number, from 1, and how the last round failed
// ("" before the first). onAttempt may be nil.
func WaitTunnelReadyWatched(ctx context.Context, fileURL string, onAttempt func(n int, last string)) error {
	deadline := time.Now().Add(tunnelProbeWindow)
	clients := tunnelProbers()
	var last string
	for n := 1; time.Now().Before(deadline); n++ {
		if onAttempt != nil {
			onAttempt(n, last)
		}
		// Every resolver's take on the failure: one blocked path says little,
		// and the differences (NXDOMAIN vs timeout) are what make the log
		// useful.
		var errs []string
		for _, client := range clients {
			err := probeOnce(ctx, client, fileURL)
			if err == nil {
				return nil
			}
			if msg := err.Error(); !contains(errs, msg) {
				errs = append(errs, msg)
			}
		}
		last = truncate(strings.Join(errs, "；"), 400)
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if last == "" {
		last = "没有收到任何响应"
	}
	return fmt.Errorf("隧道地址在限定时间内不可达（最后状态：%s）", last)
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
