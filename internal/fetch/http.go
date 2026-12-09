package fetch

import (
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
)

// Version is set by the main package (User-Agent).
var Version = "dev"

// HTTPConfig configures one remote source (spec §5).
type HTTPConfig struct {
	Name        string
	Base        string // URL with scheme+host[:port]+path, ending in '/'; or "host[:port]/path/" when ProbeScheme
	ProbeScheme bool   // scheme-less location: try https, then http
	TLSMode     string // auto|verify|insecure
	CACert      string // PEM file
	User, Pass  string
	Bearer      string
	Headers     map[string]string
	Proxy       string // "", "none" or URL
	Concurrency int
	RatePerSec  float64
	Transport   http.RoundTripper // tests: wrap/replace the transport
}

// HTTP is a remote documentation source.
type HTTP struct {
	cfg      HTTPConfig
	base     *url.URL
	host     string // host:port credentials are scoped to
	mu       sync.RWMutex
	client   *http.Client
	insecure bool
	reason   string
	sem      chan struct{}
	rateMu   sync.Mutex
	nextAt   time.Time
	warnOnce sync.Once
	rootCAs  *x509.CertPool
}

func NewHTTP(cfg HTTPConfig) (*HTTP, error) {
	h := &HTTP{cfg: cfg}
	raw := cfg.Base
	if cfg.ProbeScheme {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("bad source URL %q", cfg.Base)
	}
	if u.User != nil { // userinfo → basic auth, never kept in the URL
		if h.cfg.User == "" {
			h.cfg.User = u.User.Username()
			h.cfg.Pass, _ = u.User.Password()
		}
		u.User = nil
	}
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	h.base, h.host = u, u.Host
	conc := cfg.Concurrency
	if conc <= 0 {
		conc = 8
		if strings.EqualFold(u.Hostname(), "docs.nvidia.com") {
			conc = 4
		}
	}
	if h.cfg.RatePerSec == 0 && strings.EqualFold(u.Hostname(), "docs.nvidia.com") {
		h.cfg.RatePerSec = 8
	}
	h.sem = make(chan struct{}, conc)
	mode := cfg.TLSMode
	if mode == "" {
		switch {
		case strings.EqualFold(u.Hostname(), "docs.nvidia.com"):
			mode = "verify"
		case cfg.CACert != "":
			mode = "verify"
		default:
			mode = "auto"
		}
	}
	h.cfg.TLSMode = mode
	if cfg.CACert != "" {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		pem, err := os.ReadFile(cfg.CACert)
		if err != nil {
			return nil, fmt.Errorf("ca_cert: %w", err)
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("ca_cert %s: no PEM certificates found", cfg.CACert)
		}
		h.rootCAs = pool
	}
	if mode == "insecure" {
		h.insecure = true
		h.reason = "configured"
	}
	h.client = h.newClient(h.insecure)
	return h, nil
}

func (h *HTTP) Name() string { return h.cfg.Name }
func (h *HTTP) Base() string { return h.base.String() }

// Scheme returns the scheme currently in use.
func (h *HTTP) Scheme() string { h.mu.RLock(); defer h.mu.RUnlock(); return h.base.Scheme }

// TLSStatus describes the TLS state for list_sources.
func (h *HTTP) TLSStatus() string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	switch {
	case h.base.Scheme == "http":
		return "none (plain http)"
	case h.insecure && h.reason == "configured":
		return "insecure"
	case h.insecure:
		return "insecure (auto-fallback: " + h.reason + ")"
	}
	return "verify"
}

func (h *HTTP) newClient(insecure bool) *http.Client {
	var tr http.RoundTripper
	if h.cfg.Transport != nil {
		tr = h.cfg.Transport
	} else {
		t := &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			MaxIdleConnsPerHost:   16,
			ForceAttemptHTTP2:     true,
			DisableCompression:    true, // we decode gzip/deflate/br ourselves
		}
		switch p := h.cfg.Proxy; {
		case p == "none":
			t.Proxy = nil
		case p != "":
			if pu, err := url.Parse(p); err == nil {
				t.Proxy = http.ProxyURL(pu)
			}
		default:
			t.Proxy = http.ProxyFromEnvironment
		}
		if insecure {
			var suites []uint16
			for _, s := range tls.CipherSuites() {
				suites = append(suites, s.ID)
			}
			for _, s := range tls.InsecureCipherSuites() {
				suites = append(suites, s.ID)
			}
			t.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS10, CipherSuites: suites}
		} else {
			t.TLSClientConfig = &tls.Config{RootCAs: h.rootCAs}
		}
		tr = t
	}
	return &http.Client{Transport: tr, Timeout: 120 * time.Second, CheckRedirect: h.checkRedirect}
}

func (h *HTTP) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if req.URL.Host != h.host { // never leak credentials or custom headers off-host
		for k := range req.Header {
			if strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "Cookie") {
				req.Header.Del(k)
			}
		}
		for k := range h.cfg.Headers {
			req.Header.Del(k)
		}
	}
	return nil
}

func (h *HTTP) swapInsecure(reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.insecure {
		return
	}
	h.insecure, h.reason = true, reason
	h.client = h.newClient(true)
	slog.Warn("TLS verification failed; using insecure TLS for this source from now on", "source", h.cfg.Name, "host", h.host, "reason", reason)
}

// isCertErr reports certificate verification errors and version/cipher handshake mismatches.
func isCertErr(err error) (string, bool) {
	var ua x509.UnknownAuthorityError
	var he x509.HostnameError
	var ci x509.CertificateInvalidError
	var cv *tls.CertificateVerificationError
	switch {
	case errors.As(err, &cv), errors.As(err, &ua), errors.As(err, &he), errors.As(err, &ci):
		return rootMsg(err), true
	}
	s := err.Error()
	for _, m := range []string{"protocol version", "no cipher suite", "handshake failure", "unsupported versions", "insufficient security", "server selected unsupported"} {
		if strings.Contains(s, m) {
			return rootMsg(err), true
		}
	}
	return "", false
}

func rootMsg(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return err.Error()
}

func (h *HTTP) pace(ctx context.Context) error {
	if h.cfg.RatePerSec <= 0 {
		return nil
	}
	h.rateMu.Lock()
	now := time.Now()
	if h.nextAt.Before(now) {
		h.nextAt = now
	}
	at := h.nextAt
	h.nextAt = at.Add(time.Duration(float64(time.Second) / h.cfg.RatePerSec))
	h.rateMu.Unlock()
	select {
	case <-time.After(time.Until(at)):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *HTTP) urlFor(rel string) string {
	h.mu.RLock()
	u := *h.base
	h.mu.RUnlock()
	u.Path = u.Path + strings.TrimPrefix(rel, "/")
	u.RawPath = ""
	return u.String()
}

func (h *HTTP) Get(ctx context.Context, rel string) (Page, error) { return h.get(ctx, rel, "", "", 3) }

// GetIf performs a (possibly conditional) GET with retries, TLS auto-fallback and decoding.
func (h *HTTP) GetIf(ctx context.Context, rel, etag, lastMod string) (Page, error) {
	return h.get(ctx, rel, etag, lastMod, 3)
}

func (h *HTTP) get(ctx context.Context, rel, etag, lastMod string, attempts int) (Page, error) {
	rel, err := CleanRel(rel)
	if err != nil {
		return Page{}, err
	}
	select {
	case h.sem <- struct{}{}:
		defer func() { <-h.sem }()
	case <-ctx.Done():
		return Page{}, ctx.Err()
	}
	var lastErr error
	backoff := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}
	for attempt := 0; attempt < attempts; attempt++ {
		if err := h.pace(ctx); err != nil {
			return Page{}, err
		}
		pg, retryAfter, err := h.once(ctx, rel, etag, lastMod)
		if err == nil {
			return pg, nil
		}
		if errors.Is(err, ErrNotFound) || errors.Is(err, ctx.Err()) && ctx.Err() != nil {
			return Page{}, err
		}
		var perm *permanentError
		if errors.As(err, &perm) {
			return Page{}, perm.err
		}
		lastErr = err
		if attempt == attempts-1 {
			break
		}
		wait := backoff[attempt]
		wait += time.Duration(rand.Int63n(int64(wait) / 2))
		if retryAfter > wait {
			wait = retryAfter
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return Page{}, ctx.Err()
		}
	}
	return Page{}, lastErr
}

type permanentError struct{ err error }

func (p *permanentError) Error() string { return p.err.Error() }

func (h *HTTP) once(ctx context.Context, rel, etag, lastMod string) (Page, time.Duration, error) {
	target := h.urlFor(rel)
	for tries := 0; ; tries++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return Page{}, 0, &permanentError{err}
		}
		req.Header.Set("User-Agent", "cuda-docs-mcp/"+Version+" (+stdio MCP server)")
		req.Header.Set("Accept-Encoding", "gzip, deflate, br")
		req.Header.Set("Accept", "text/html,application/xhtml+xml,*/*;q=0.8")
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		if lastMod != "" {
			req.Header.Set("If-Modified-Since", lastMod)
		}
		for k, v := range h.cfg.Headers { // credentials only travel to the source's own host
			req.Header.Set(k, v)
		}
		if h.cfg.Bearer != "" {
			req.Header.Set("Authorization", "Bearer "+h.cfg.Bearer)
		} else if h.cfg.User != "" {
			req.SetBasicAuth(h.cfg.User, h.cfg.Pass)
		}
		if (h.cfg.User != "" || h.cfg.Bearer != "" || len(h.cfg.Headers) > 0) && (req.URL.Scheme == "http" || h.insecureNow()) {
			h.warnOnce.Do(func() {
				slog.Warn("sending credentials/headers over an unprotected connection (plain HTTP or insecure TLS)", "source", h.cfg.Name, "host", h.host)
			})
		}
		h.mu.RLock()
		cl := h.client
		h.mu.RUnlock()
		resp, err := cl.Do(req)
		if err != nil {
			if reason, ok := isCertErr(err); ok && h.cfg.TLSMode == "auto" && !h.insecureNow() && tries == 0 {
				h.swapInsecure(reason)
				continue
			}
			return Page{}, 0, err
		}
		pg, ra, err := h.finish(resp, rel)
		return pg, ra, err
	}
}

func (h *HTTP) insecureNow() bool { h.mu.RLock(); defer h.mu.RUnlock(); return h.insecure }

func (h *HTTP) finish(resp *http.Response, rel string) (Page, time.Duration, error) {
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotModified:
		return Page{NotModified: true, FinalPath: rel, ETag: resp.Header.Get("ETag"), LastModified: resp.Header.Get("Last-Modified")}, 0, nil
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return Page{}, 0, ErrNotFound
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return Page{}, 0, &permanentError{fmt.Errorf("%s: HTTP %d (authentication required or denied; configure basic_auth, bearer_token or headers)", h.urlFor(rel), resp.StatusCode)}
	case resp.StatusCode == 429 || resp.StatusCode >= 500:
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return Page{}, parseRetryAfter(resp.Header.Get("Retry-After")), fmt.Errorf("%s: HTTP %d", h.urlFor(rel), resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return Page{}, 0, &permanentError{fmt.Errorf("%s: HTTP %d", h.urlFor(rel), resp.StatusCode)}
	}
	var rd io.Reader = resp.Body
	switch strings.ToLower(resp.Header.Get("Content-Encoding")) {
	case "gzip", "x-gzip":
		gr, err := gzip.NewReader(resp.Body)
		if err != nil {
			return Page{}, 0, err
		}
		defer gr.Close()
		rd = gr
	case "deflate":
		// HTTP "deflate" is zlib-wrapped, but some servers send raw deflate
		br := newPeek(resp.Body)
		if b, _ := br.Peek(2); len(b) == 2 && b[0]&0x0f == 8 && (int(b[0])<<8|int(b[1]))%31 == 0 {
			zr, err := zlib.NewReader(br)
			if err != nil {
				return Page{}, 0, err
			}
			defer zr.Close()
			rd = zr
		} else {
			rd = flate.NewReader(br)
		}
	case "br":
		rd = brotli.NewReader(resp.Body)
	}
	body, err := io.ReadAll(io.LimitReader(rd, MaxBody+1))
	if err != nil {
		return Page{}, 0, err
	}
	if len(body) > MaxBody {
		return Page{}, 0, &permanentError{fmt.Errorf("%s: larger than %d MiB, skipped", h.urlFor(rel), MaxBody>>20)}
	}
	final := rel
	if fu := resp.Request.URL; fu != nil {
		h.mu.RLock()
		b := h.base
		h.mu.RUnlock()
		if fu.Host == b.Host && strings.HasPrefix(fu.Path, b.Path) {
			final = strings.TrimPrefix(fu.Path, b.Path)
		}
	}
	return Page{Body: body, ContentType: resp.Header.Get("Content-Type"), ETag: resp.Header.Get("ETag"), LastModified: resp.Header.Get("Last-Modified"), FinalPath: final}, 0, nil
}

func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
		return min(time.Duration(n)*time.Second, 60*time.Second)
	}
	if t, err := http.ParseTime(v); err == nil {
		return min(max(time.Until(t), 0), 60*time.Second)
	}
	return 0
}

type peek struct {
	r   io.Reader
	buf []byte
}

func newPeek(r io.Reader) *peek { return &peek{r: r} }
func (p *peek) Peek(n int) ([]byte, error) {
	for len(p.buf) < n {
		b := make([]byte, n-len(p.buf))
		m, err := p.r.Read(b)
		p.buf = append(p.buf, b[:m]...)
		if err != nil {
			return p.buf, err
		}
	}
	return p.buf[:n], nil
}
func (p *peek) Read(b []byte) (int, error) {
	if len(p.buf) > 0 {
		n := copy(b, p.buf)
		p.buf = p.buf[n:]
		return n, nil
	}
	return p.r.Read(b)
}

func (h *HTTP) List(ctx context.Context) ([]string, error) { return nil, nil }

// ProbeScheme resolves a scheme-less location: https first, then http (§4.1). It returns the scheme in use.
func (h *HTTP) Probe(ctx context.Context) (string, error) {
	if !h.cfg.ProbeScheme {
		return h.Scheme(), nil
	}
	_, err := h.get(ctx, "index.html", "", "", 1)
	if err == nil || errors.Is(err, ErrNotFound) {
		return "https", nil
	}
	if _, cert := isCertErr(err); cert && h.cfg.TLSMode != "auto" {
		return "", err // verify mode: certificate problems are the user's to fix
	}
	httpsErr := err
	h.mu.Lock()
	u := *h.base
	u.Scheme = "http"
	h.base = &u
	h.client = h.newClient(false)
	h.mu.Unlock()
	if _, err2 := h.get(ctx, "index.html", "", "", 2); err2 == nil || errors.Is(err2, ErrNotFound) {
		slog.Info("source answers on plain http", "source", h.cfg.Name)
		return "http", nil
	} else {
		h.mu.Lock()
		u := *h.base
		u.Scheme = "https"
		h.base = &u
		h.mu.Unlock()
		return "", fmt.Errorf("%s: https failed (%v); http failed (%v)", h.cfg.Name, httpsErr, err2)
	}
}
