package tools

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"image"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/PuerkitoBio/goquery"
	_ "github.com/mat/besticon/ico"
	_ "golang.org/x/image/webp"
)

const (
	iconOutputSize            = 64
	maxIconHTMLBytes          = 512 << 10
	maxIconImageBytes         = 2 << 20
	maxIconImagePixels        = 4_000_000
	maxIconImageSide          = 4096
	maxIconFetches            = 8
	maxIconRedirects          = 3
	maxDeclaredIconCandidates = 2
	iconFetchTimeout          = 8 * time.Second
	iconUserAgent             = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"
)

var (
	errIconInvalidURL       = errors.New("icon: invalid url")
	errIconBlockedTarget    = errors.New("icon: target address is not allowed")
	errIconFetchFailed      = errors.New("icon: fetch failed")
	errIconTooManyRequests  = errors.New("icon: request limit exceeded")
	errIconTooManyRedirects = errors.New("icon: too many redirects")
	errIconInvalidImage     = errors.New("icon: invalid image")
	errIconImageTooLarge    = errors.New("icon: image too large")
)

var blockedIPNets = func() []*net.IPNet {
	cidrs := []string{
		"0.0.0.0/8",
		"10.0.0.0/8",
		"100.64.0.0/10",
		"127.0.0.0/8",
		"169.254.0.0/16",
		"172.16.0.0/12",
		"192.0.0.0/24",
		"192.0.2.0/24",
		"192.88.99.0/24",
		"192.168.0.0/16",
		"198.18.0.0/15",
		"198.51.100.0/24",
		"203.0.113.0/24",
		"224.0.0.0/4",
		"240.0.0.0/4",
		"::/96",
		"64:ff9b::/96",
		"100::/64",
		"2001::/32",
		"2001:2::/48",
		"2001:10::/28",
		"2001:db8::/32",
		"2002::/16",
		"fc00::/7",
		"fe80::/10",
		"ff00::/8",
	}
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		_, n, err := net.ParseCIDR(cidr)
		if err == nil {
			nets = append(nets, n)
		}
	}
	return nets
}()

// IconFetcher 以受限的 HTTP 客户端抓取站点或图片 URL，并输出本站使用的 64x64 PNG Base64 图标。
type IconFetcher struct {
	dialer      *safeDialer
	timeout     time.Duration
	maxRequests int
}

func NewIconFetcher() *IconFetcher {
	return &IconFetcher{}
}

// FetchSiteIcon 抓取站点图标：先读取页面声明的图标链接，再依次回退到 /favicon.ico 与 /logo.png。
func (f *IconFetcher) FetchSiteIcon(ctx context.Context, rawSiteURL string) (string, error) {
	pageURL, err := parseHTTPURL(rawSiteURL, true)
	if err != nil {
		return "", err
	}
	s := f.newSession(ctx)
	defer s.close()
	return s.fetchSiteIcon(pageURL)
}

// FetchImageIcon 抓取用户指定的图片链接并转换为本站图标格式。
func (f *IconFetcher) FetchImageIcon(ctx context.Context, rawImageURL string) (string, error) {
	imageURL, err := parseHTTPURL(rawImageURL, false)
	if err != nil {
		return "", err
	}
	s := f.newSession(ctx)
	defer s.close()
	return s.fetchImage(imageURL.String())
}

// DecodeDataURIIcon 校验并转换 data:image/...;base64 图标。
func DecodeDataURIIcon(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	comma := strings.IndexByte(raw, ',')
	if comma < 0 {
		return "", errIconInvalidImage
	}
	header := strings.ToLower(raw[:comma])
	if !strings.HasPrefix(header, "data:image/") || !strings.HasSuffix(header, ";base64") {
		return "", errIconInvalidImage
	}
	payload := raw[comma+1:]
	if len(payload) > base64.StdEncoding.EncodedLen(maxIconImageBytes)+1024 {
		return "", errIconImageTooLarge
	}
	payload = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, payload)
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		data, err = base64.RawStdEncoding.DecodeString(payload)
	}
	if err != nil {
		return "", errIconInvalidImage
	}
	if len(data) > maxIconImageBytes {
		return "", errIconImageTooLarge
	}
	return encodeIcon(data)
}

type iconFetchSession struct {
	ctx       context.Context
	cancel    context.CancelFunc
	client    *http.Client
	transport *http.Transport
}

func (f *IconFetcher) newSession(parent context.Context) *iconFetchSession {
	if parent == nil {
		parent = context.Background()
	}
	timeout := iconFetchTimeout
	var dialer *safeDialer
	limit := maxIconFetches
	if f != nil {
		if f.timeout > 0 {
			timeout = f.timeout
		}
		if f.maxRequests > 0 {
			limit = f.maxRequests
		}
		dialer = f.dialer
	}
	if dialer == nil {
		dialer = newSafeDialer()
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          4,
		IdleConnTimeout:       5 * time.Second,
		TLSHandshakeTimeout:   4 * time.Second,
		ResponseHeaderTimeout: 4 * time.Second,
		ExpectContinueTimeout: time.Second,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
	}
	client := &http.Client{
		Transport: &budgetRoundTripper{
			base:   transport,
			budget: &requestBudget{left: limit},
		},
		CheckRedirect: checkSafeRedirect,
	}
	return &iconFetchSession{ctx: ctx, cancel: cancel, client: client, transport: transport}
}

func (s *iconFetchSession) close() {
	s.transport.CloseIdleConnections()
	s.cancel()
}

func (s *iconFetchSession) fetchSiteIcon(pageURL *url.URL) (string, error) {
	baseURL := pageURL
	var declared []string

	resp, err := s.get(pageURL.String(), "text/html,application/xhtml+xml,*/*;q=0.8")
	if err == nil {
		if resp.Request != nil && resp.Request.URL != nil {
			if final := resp.Request.URL; final.Scheme == "http" || final.Scheme == "https" {
				baseURL = final
			}
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxIconHTMLBytes))
			if readErr == nil {
				declared = parseDeclaredIconLinks(body, baseURL)
			}
		}
		resp.Body.Close()
	}

	tried := make(map[string]bool)
	for _, candidate := range declared {
		if s.ctx.Err() != nil {
			return "", errIconFetchFailed
		}
		if strings.HasPrefix(strings.ToLower(candidate), "data:") {
			if icon, err := DecodeDataURIIcon(candidate); err == nil {
				return icon, nil
			}
			continue
		}
		if tried[candidate] {
			continue
		}
		tried[candidate] = true
		if icon, err := s.fetchImage(candidate); err == nil {
			return icon, nil
		}
	}

	for _, path := range []string{"/favicon.ico", "/logo.png"} {
		if s.ctx.Err() != nil {
			return "", errIconFetchFailed
		}
		fallback := baseURL.ResolveReference(&url.URL{Path: path})
		if fallback.Scheme != "http" && fallback.Scheme != "https" {
			continue
		}
		key := fallback.String()
		if tried[key] {
			continue
		}
		tried[key] = true
		if icon, err := s.fetchImage(key); err == nil {
			return icon, nil
		}
	}

	return "", errIconFetchFailed
}

func (s *iconFetchSession) fetchImage(rawURL string) (string, error) {
	imageURL, err := parseHTTPURL(rawURL, false)
	if err != nil {
		return "", err
	}
	resp, err := s.get(imageURL.String(), "image/avif,image/webp,image/png,image/*,*/*;q=0.8")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", errIconFetchFailed
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxIconImageBytes+1))
	if err != nil {
		return "", errIconFetchFailed
	}
	if len(data) > maxIconImageBytes {
		return "", errIconImageTooLarge
	}
	return encodeIcon(data)
}

func (s *iconFetchSession) get(rawURL, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(s.ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, errIconInvalidURL
	}
	req.Header.Set("User-Agent", iconUserAgent)
	req.Header.Set("Accept", accept)

	resp, err := s.client.Do(req)
	if err != nil {
		for _, sentinel := range []error{errIconBlockedTarget, errIconTooManyRequests, errIconTooManyRedirects} {
			if errors.Is(err, sentinel) {
				return nil, sentinel
			}
		}
		return nil, errIconFetchFailed
	}
	return resp, nil
}

type requestBudget struct {
	mu   sync.Mutex
	left int
}

func (b *requestBudget) take() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.left <= 0 {
		return false
	}
	b.left--
	return true
}

type budgetRoundTripper struct {
	base   http.RoundTripper
	budget *requestBudget
}

func (t *budgetRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil {
		return nil, errIconBlockedTarget
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if (scheme != "http" && scheme != "https") || req.URL.Host == "" {
		return nil, errIconBlockedTarget
	}
	if !t.budget.take() {
		return nil, errIconTooManyRequests
	}
	return t.base.RoundTrip(req)
}

func checkSafeRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > maxIconRedirects {
		return errIconTooManyRedirects
	}
	if req.URL == nil || req.URL.User != nil {
		return errIconBlockedTarget
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if (scheme != "http" && scheme != "https") || req.URL.Hostname() == "" {
		return errIconBlockedTarget
	}
	return nil
}

func parseHTTPURL(raw string, allowMissingScheme bool) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errIconInvalidURL
	}
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	} else if allowMissingScheme && !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return nil, errIconInvalidURL
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, errIconInvalidURL
	}
	u.Scheme = scheme
	u.User = nil
	u.Fragment = ""
	return u, nil
}

func parseDeclaredIconLinks(body []byte, pageURL *url.URL) []string {
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	base := pageURL
	if href, ok := doc.Find("base[href]").First().Attr("href"); ok {
		if ref, err := url.Parse(strings.TrimSpace(href)); err == nil {
			resolved := pageURL.ResolveReference(ref)
			if (resolved.Scheme == "http" || resolved.Scheme == "https") && resolved.Host != "" {
				base = resolved
			}
		}
	}

	var primary, secondary []string
	seen := make(map[string]bool)
	doc.Find("link[rel][href]").Each(func(_ int, sel *goquery.Selection) {
		rel, _ := sel.Attr("rel")
		href, _ := sel.Attr("href")
		href = strings.TrimSpace(href)
		if href == "" || strings.HasPrefix(href, "#") {
			return
		}
		isIcon, isAppleIcon := false, false
		for _, token := range strings.Fields(strings.ToLower(rel)) {
			switch token {
			case "icon":
				isIcon = true
			case "apple-touch-icon", "apple-touch-icon-precomposed":
				isAppleIcon = true
			}
		}
		if !isIcon && !isAppleIcon {
			return
		}
		if typ, ok := sel.Attr("type"); ok && strings.Contains(strings.ToLower(typ), "svg") {
			return
		}

		var resolved string
		if strings.HasPrefix(strings.ToLower(href), "data:") {
			resolved = href
		} else {
			ref, err := url.Parse(href)
			if err != nil {
				return
			}
			u := base.ResolveReference(ref)
			if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return
			}
			if strings.HasSuffix(strings.ToLower(u.Path), ".svg") {
				return
			}
			u.Fragment = ""
			u.User = nil
			resolved = u.String()
		}
		if seen[resolved] {
			return
		}
		seen[resolved] = true
		if isIcon {
			primary = append(primary, resolved)
		} else {
			secondary = append(secondary, resolved)
		}
	})

	candidates := append(primary, secondary...)
	if len(candidates) > maxDeclaredIconCandidates {
		candidates = candidates[:maxDeclaredIconCandidates]
	}
	return candidates
}

func encodeIcon(data []byte) (string, error) {
	if len(data) == 0 || len(data) > maxIconImageBytes {
		return "", errIconInvalidImage
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return "", errIconInvalidImage
	}
	if cfg.Width > maxIconImageSide || cfg.Height > maxIconImageSide ||
		int64(cfg.Width)*int64(cfg.Height) > maxIconImagePixels {
		return "", errIconImageTooLarge
	}
	b64, err := resizeImg2Base64(bytes.NewReader(data), iconOutputSize, iconOutputSize)
	if err != nil || b64 == "" {
		return "", errIconInvalidImage
	}
	return b64, nil
}

type safeDialer struct {
	resolver func(ctx context.Context, host string) ([]net.IP, error)
	dial     func(ctx context.Context, network, addr string) (net.Conn, error)
}

func newSafeDialer() *safeDialer {
	return &safeDialer{}
}

func (d *safeDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || port == "" || strings.Contains(host, "%") {
		return nil, errIconBlockedTarget
	}

	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		ips, err = d.lookupIP(ctx, host)
		if err != nil || len(ips) == 0 {
			return nil, errIconFetchFailed
		}
	}
	if len(ips) == 0 {
		return nil, errIconBlockedTarget
	}
	for _, ip := range ips {
		if !isPublicIP(ip) {
			return nil, errIconBlockedTarget
		}
	}

	for _, ip := range ips {
		if network == "tcp4" && ip.To4() == nil {
			continue
		}
		if network == "tcp6" && ip.To4() != nil {
			continue
		}
		conn, dialErr := d.dialTCP(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, errIconFetchFailed
}

func (d *safeDialer) lookupIP(ctx context.Context, host string) ([]net.IP, error) {
	if d != nil && d.resolver != nil {
		return d.resolver(ctx, host)
	}
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, addr := range addrs {
		ips = append(ips, addr.IP)
	}
	return ips, nil
}

func (d *safeDialer) dialTCP(ctx context.Context, network, addr string) (net.Conn, error) {
	if d != nil && d.dial != nil {
		return d.dial(ctx, network, addr)
	}
	dialer := &net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}
	return dialer.DialContext(ctx, network, addr)
}

func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	} else if len(ip) != net.IPv6len {
		return false
	}
	if !ip.IsGlobalUnicast() ||
		ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() {
		return false
	}
	for _, blocked := range blockedIPNets {
		if blocked.Contains(ip) {
			return false
		}
	}
	return true
}
