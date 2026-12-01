package tunnel

import (
	"bufio"
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// DefaultCloudflaredPath is the Homebrew (Apple Silicon) install location, used
// as the default setting and the settings placeholder.
const DefaultCloudflaredPath = "/opt/homebrew/bin/cloudflared"

// ResolveCloudflared finds the cloudflared binary, trying the configured path
// first, then $PATH, then common install locations. A GUI .app launched from
// Finder/Dock does not inherit the shell's $PATH (no Homebrew dirs), so the
// configured absolute path (or these fallbacks) is what makes it work there.
func ResolveCloudflared(configured string) (string, error) {
	var candidates []string
	if configured = strings.TrimSpace(configured); configured != "" {
		candidates = append(candidates, configured)
	}
	if p, err := exec.LookPath("cloudflared"); err == nil {
		candidates = append(candidates, p)
	}
	candidates = append(candidates,
		DefaultCloudflaredPath,       // Homebrew on Apple Silicon
		"/usr/local/bin/cloudflared", // Homebrew on Intel
		"/opt/local/bin/cloudflared", // MacPorts
	)
	for _, p := range candidates {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("找不到 cloudflared，请在设置里填写正确路径或安装（brew install cloudflared）")
}

// NewUUID returns an RFC4122 v4 UUID, used for request ids and server tokens.
func NewUUID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	id[6] = (id[6] & 0x0f) | 0x40
	id[8] = (id[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", id[0:4], id[4:6], id[6:8], id[8:10], id[10:16]), nil
}

// PickFreePort asks the kernel for a free local port.
func PickFreePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// StartFileServer serves exactly one file over 127.0.0.1 at a random-token
// path, returning the port, the route and a shutdown func. The token keeps the
// public tunnel URL unguessable.
func StartFileServer(filePath string) (int, string, func(context.Context) error, error) {
	return StartWatchedFileServer(filePath, nil)
}

// ProbeHeader marks the reachability probes' requests, so the file server
// can tell them from the service fetching the audio.
const ProbeHeader = "X-Voxi-Probe"

// StartWatchedFileServer is StartFileServer reporting, through onSent, the
// bytes sent to whoever fetches the file — the probes (ProbeHeader) left
// out — as they go. onSent may be nil, and runs on the server's goroutines.
func StartWatchedFileServer(filePath string, onSent func(n int64)) (int, string, func(context.Context) error, error) {
	token, err := NewUUID()
	if err != nil {
		return 0, "", nil, err
	}
	// The route names the file "audio" plus its extension instead of using
	// the file's own name. Go 1.22's ServeMux reads a space in a pattern as
	// the separator before the method, and panics on the rest of it: a file
	// called "2026-10-12 16_03_03.mp3" brought the whole app down, since
	// transcription runs in a goroutine. The extension is kept, filtered, as
	// the service reads the format from the URL as well as from the request.
	route := "/" + token + "/audio" + safeExt(filePath)
	mux := http.NewServeMux()
	mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
		if onSent != nil && r.Header.Get(ProbeHeader) == "" {
			w = countingWriter{w, onSent}
		}
		http.ServeFile(w, r, filePath)
	})
	// Listen before returning: the caller fetches the file at once, and a
	// server still starting in its goroutine refused that first request.
	// Port 0 lets the kernel pick, with no gap for another process to take
	// a port chosen beforehand.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, "", nil, err
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	return ln.Addr().(*net.TCPAddr).Port, route, srv.Shutdown, nil
}

// countingWriter reports each write's size to sent.
type countingWriter struct {
	http.ResponseWriter
	sent func(int64)
}

func (w countingWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	if n > 0 {
		w.sent(int64(n))
	}
	return n, err
}

// safeExt returns path's extension lowercased when it is short and holds only
// letters and digits, and "" otherwise, so the route is a valid ServeMux
// pattern whatever the file is called.
func safeExt(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	if len(ext) < 2 || len(ext) > 10 {
		return ""
	}
	for _, r := range ext[1:] {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return ""
		}
	}
	return ext
}

var (
	tunnelURLRe   = regexp.MustCompile(`https://[-a-z0-9]+\.trycloudflare\.com`)
	tunnelReadyRe = regexp.MustCompile(`Registered tunnel connection`)
	// cloudflared stamps every line with a UTC time, which the tail does not
	// need to carry into an error message.
	logStampRe = regexp.MustCompile(`^\d{4}-\d\d-\d\dT[\d:.]+Z\s+`)
)

// tunnelReadyGrace bounds the wait for cloudflared's "registered" log before
// handing off to reachability probing.
const tunnelReadyGrace = 8 * time.Second

// tunnelStartTimeout bounds the wait for cloudflared's quick-tunnel URL. A
// var, so tests can shorten it.
var tunnelStartTimeout = 30 * time.Second

// stderrTailLines is how many of cloudflared's last lines an error carries.
const stderrTailLines = 4

// stderrTail keeps cloudflared's last lines. When it fails before giving us a
// URL, the reason is only in that output — the quick-tunnel service answers
// 429 when the public IP (shared at an office) has asked too often, and the
// log used to say nothing but "timeout".
type stderrTail struct {
	mu    sync.Mutex
	lines []string
}

func (t *stderrTail) add(line string) {
	line = strings.TrimSpace(logStampRe.ReplaceAllString(line, ""))
	if line == "" {
		return
	}
	if len(line) > 300 {
		line = line[:300] + "…"
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lines = append(t.lines, line)
	if len(t.lines) > stderrTailLines {
		t.lines = t.lines[len(t.lines)-stderrTailLines:]
	}
}

func (t *stderrTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(t.lines, " | ")
}

// cloudflaredFailure turns cloudflared's last words into the reason to show.
// The 429 is called out because waiting a minute or two is the whole fix,
// and nothing else in the flow says so.
func cloudflaredFailure(tail string) error {
	switch {
	case strings.Contains(tail, "429"):
		return fmt.Errorf("Cloudflare 临时隧道被限流（429）：同一出口 IP 请求太频繁，等一两分钟再重试。cloudflared：%s", tail)
	case tail == "":
		return fmt.Errorf("cloudflared 在给出隧道地址前退出，没有输出")
	default:
		return fmt.Errorf("cloudflared 在给出隧道地址前退出：%s", tail)
	}
}

// StartTunnel runs a cloudflared quick tunnel mapping localPort to a public
// URL and returns that base URL. The process dies when ctx is cancelled.
func StartTunnel(ctx context.Context, localPort int, cloudflared string) (string, error) {
	bin, err := ResolveCloudflared(cloudflared)
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, bin, "tunnel", "--url",
		fmt.Sprintf("http://localhost:%d", localPort))
	pr, pw, err := os.Pipe()
	if err != nil {
		return "", err
	}
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		return "", fmt.Errorf("启动 cloudflared 失败：%w", err)
	}
	pw.Close() // the child holds its own copy; ours would keep the reader open

	urlCh := make(chan string, 1)
	readyCh := make(chan struct{})
	var tail stderrTail
	scanned := make(chan struct{})
	go func() {
		defer close(scanned)
		defer pr.Close()
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		var registered bool
		for sc.Scan() {
			line := sc.Text()
			tail.add(line)
			if m := tunnelURLRe.FindString(line); m != "" {
				select {
				case urlCh <- m:
				default:
				}
			}
			if !registered && tunnelReadyRe.MatchString(line) {
				registered = true
				close(readyCh)
			}
		}
	}()
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()

	var base string
	select {
	case base = <-urlCh:
	case <-exited:
		<-scanned // every last line of cloudflared's is in tail
		return "", cloudflaredFailure(tail.String())
	case <-time.After(tunnelStartTimeout):
		return "", fmt.Errorf("等待 cloudflared 隧道地址超时（最后输出：%s）", tail.String())
	case <-ctx.Done():
		return "", ctx.Err()
	}
	select {
	case <-readyCh:
	case <-time.After(tunnelReadyGrace):
	case <-exited:
		<-scanned
		return "", cloudflaredFailure(tail.String())
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return base, nil
}
