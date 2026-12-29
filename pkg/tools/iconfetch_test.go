package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testIconPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: color.RGBA{R: 0x33, G: 0x66, B: 0x99, A: 0xff}}, image.Point{}, draw.Src)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode test png: %v", err)
	}
	return buf.Bytes()
}

func testICOFromPNG(pngData []byte, width, height int) []byte {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	w, h := byte(width), byte(height)
	if width >= 256 {
		w = 0
	}
	if height >= 256 {
		h = 0
	}
	buf.Write([]byte{w, h, 0, 0})
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(32))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(pngData)))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(22))
	buf.Write(pngData)
	return buf.Bytes()
}

func assertSiteIconFormat(t *testing.T, b64 string) {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("decode icon base64: %v", err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode icon config: %v", err)
	}
	if format != "png" || cfg.Width != iconOutputSize || cfg.Height != iconOutputSize {
		t.Fatalf("unexpected icon format=%s size=%dx%d", format, cfg.Width, cfg.Height)
	}
	if _, _, err := image.Decode(bytes.NewReader(data)); err != nil {
		t.Fatalf("decode icon image: %v", err)
	}
}

func newLocalTestFetcher(serverAddr string) *IconFetcher {
	return &IconFetcher{
		dialer: &safeDialer{
			resolver: func(ctx context.Context, host string) ([]net.IP, error) {
				return []net.IP{net.ParseIP("93.184.216.34")}, nil
			},
			dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", serverAddr)
			},
		},
	}
}

type pathRecorder struct {
	mu    sync.Mutex
	paths []string
}

func (r *pathRecorder) add(path string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.paths = append(r.paths, path)
}

func (r *pathRecorder) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.paths))
	copy(out, r.paths)
	return out
}

func TestIsPublicIP(t *testing.T) {
	public := []string{
		"1.1.1.1",
		"8.8.8.8",
		"93.184.216.34",
		"2606:4700:4700::1111",
		"2a00:1450:4001:824::200e",
	}
	for _, s := range public {
		if !isPublicIP(net.ParseIP(s)) {
			t.Errorf("expected public ip %s", s)
		}
	}

	blocked := []string{
		"0.0.0.0", "0.1.2.3", "10.0.0.1", "100.64.0.1", "100.127.255.254",
		"127.0.0.1", "169.254.169.254", "172.16.0.1", "172.31.255.255",
		"192.0.0.1", "192.0.2.1", "192.88.99.1", "192.168.1.1",
		"198.18.0.1", "198.51.100.1", "203.0.113.1", "224.0.0.1",
		"240.0.0.1", "255.255.255.255",
		"::", "::1", "::ffff:127.0.0.1", "::ffff:10.0.0.1",
		"fe80::1", "fc00::1", "fd12:3456::1", "ff02::1",
		"2001:db8::1", "64:ff9b::7f00:1", "100::1", "2002::1", "2001::1", "2001:2::1",
	}
	for _, s := range blocked {
		if isPublicIP(net.ParseIP(s)) {
			t.Errorf("expected blocked ip %s", s)
		}
	}
	if isPublicIP(nil) {
		t.Error("expected nil ip blocked")
	}
}

func TestFetchSiteIcon_Zzone403HomepageFallbackLogoPNG(t *testing.T) {
	var rec pathRecorder
	logo := testIconPNG(t, 48, 48)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.URL.Path)
		switch r.URL.Path {
		case "/":
			http.Error(w, "forbidden", http.StatusForbidden)
		case "/favicon.ico":
			http.NotFound(w, r)
		case "/logo.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(logo)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	f := newLocalTestFetcher(srv.Listener.Addr().String())
	icon, err := f.FetchSiteIcon(context.Background(), "http://zzone.cc.cd")
	if err != nil {
		t.Fatalf("fetch icon: %v", err)
	}
	assertSiteIconFormat(t, icon)

	got := rec.list()
	want := []string{"/", "/favicon.ico", "/logo.png"}
	if len(got) != len(want) {
		t.Fatalf("requested paths = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("requested paths = %v, want %v", got, want)
		}
	}
}

func TestFetchSiteIcon_DeclaredIconLinks(t *testing.T) {
	iconPNG := testIconPNG(t, 40, 40)

	t.Run("relative to page", func(t *testing.T) {
		var rec pathRecorder
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec.add(r.URL.Path)
			switch r.URL.Path {
			case "/app/start":
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte(`<html><head><link rel="shortcut icon" href="assets/icon.png"></head></html>`))
			case "/app/assets/icon.png":
				_, _ = w.Write(iconPNG)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		f := newLocalTestFetcher(srv.Listener.Addr().String())
		icon, err := f.FetchSiteIcon(context.Background(), "http://site.test/app/start")
		if err != nil {
			t.Fatalf("fetch icon: %v", err)
		}
		assertSiteIconFormat(t, icon)
		got := rec.list()
		want := []string{"/app/start", "/app/assets/icon.png"}
		if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
			t.Fatalf("requested paths = %v, want %v", got, want)
		}
	})

	t.Run("base href", func(t *testing.T) {
		var rec pathRecorder
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec.add(r.URL.Path)
			switch r.URL.Path {
			case "/page":
				_, _ = w.Write([]byte(`<html><head><base href="/static/"><link rel="icon" href="icons/brand.png"></head></html>`))
			case "/static/icons/brand.png":
				_, _ = w.Write(iconPNG)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		f := newLocalTestFetcher(srv.Listener.Addr().String())
		icon, err := f.FetchSiteIcon(context.Background(), "http://site.test/page")
		if err != nil {
			t.Fatalf("fetch icon: %v", err)
		}
		assertSiteIconFormat(t, icon)
		got := rec.list()
		if len(got) != 2 || got[0] != "/page" || got[1] != "/static/icons/brand.png" {
			t.Fatalf("requested paths = %v", got)
		}
	})
}

func TestFetchSiteIcon_FaviconICO(t *testing.T) {
	var rec pathRecorder
	icoData := testICOFromPNG(testIconPNG(t, 32, 32), 32, 32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.URL.Path)
		switch r.URL.Path {
		case "/":
			_, _ = w.Write([]byte(`<html><head></head><body>ok</body></html>`))
		case "/favicon.ico":
			_, _ = w.Write(icoData)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	f := newLocalTestFetcher(srv.Listener.Addr().String())
	icon, err := f.FetchSiteIcon(context.Background(), "http://site.test/")
	if err != nil {
		t.Fatalf("fetch icon: %v", err)
	}
	assertSiteIconFormat(t, icon)
	got := rec.list()
	if len(got) != 2 || got[1] != "/favicon.ico" {
		t.Fatalf("requested paths = %v", got)
	}
}

func TestFetchImageIcon(t *testing.T) {
	iconPNG := testIconPNG(t, 30, 30)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/brand.png":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write(iconPNG)
		case "/page":
			_, _ = w.Write([]byte(`<html>not an image</html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	f := newLocalTestFetcher(srv.Listener.Addr().String())
	icon, err := f.FetchImageIcon(context.Background(), "http://cdn.test/brand.png")
	if err != nil {
		t.Fatalf("fetch image: %v", err)
	}
	assertSiteIconFormat(t, icon)

	if _, err := f.FetchImageIcon(context.Background(), "http://cdn.test/page"); err == nil {
		t.Fatal("expected invalid image error")
	}
	if _, err := f.FetchImageIcon(context.Background(), "http://cdn.test/missing.png"); err == nil {
		t.Fatal("expected non-2xx error")
	}
	if _, err := f.FetchImageIcon(context.Background(), "ftp://cdn.test/brand.png"); err == nil {
		t.Fatal("expected invalid scheme error")
	}
	if _, err := f.FetchImageIcon(context.Background(), "cdn.test/brand.png"); err == nil {
		t.Fatal("expected missing scheme error")
	}
}

func TestFetchSiteIcon_BlocksNonPublicTargets(t *testing.T) {
	var dialed int32
	f := &IconFetcher{
		dialer: &safeDialer{
			resolver: func(ctx context.Context, host string) ([]net.IP, error) {
				switch host {
				case "private.test":
					return []net.IP{net.ParseIP("10.0.0.5")}, nil
				case "mixed.test":
					return []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("192.168.1.10")}, nil
				default:
					return []net.IP{net.ParseIP("127.0.0.1")}, nil
				}
			},
			dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				atomic.AddInt32(&dialed, 1)
				return nil, errors.New("dial must not be called")
			},
		},
	}

	targets := []string{
		"http://127.0.0.1/",
		"http://[::1]/",
		"http://[::ffff:127.0.0.1]/",
		"http://localhost/",
		"http://10.0.0.1/",
		"http://172.16.0.1/",
		"http://192.168.1.1/",
		"http://169.254.169.254/latest/meta-data/",
		"http://100.64.0.1/",
		"http://private.test/",
		"http://mixed.test/",
		"ftp://example.com/",
		"file:///etc/passwd",
	}
	for _, target := range targets {
		if _, err := f.FetchSiteIcon(context.Background(), target); err == nil {
			t.Errorf("FetchSiteIcon(%q) should fail", target)
		}
		if _, err := f.FetchImageIcon(context.Background(), target); err == nil {
			t.Errorf("FetchImageIcon(%q) should fail", target)
		}
	}
	if got := atomic.LoadInt32(&dialed); got != 0 {
		t.Fatalf("dial called %d times for blocked targets", got)
	}
}

func TestFetchSiteIcon_BlocksRedirectToPrivate(t *testing.T) {
	var mu sync.Mutex
	var dialAddrs []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "http://127.0.0.1:1/private", http.StatusFound)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	f := &IconFetcher{
		dialer: &safeDialer{
			resolver: func(ctx context.Context, host string) ([]net.IP, error) {
				return []net.IP{net.ParseIP("93.184.216.34")}, nil
			},
			dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				mu.Lock()
				dialAddrs = append(dialAddrs, addr)
				mu.Unlock()
				var d net.Dialer
				return d.DialContext(ctx, "tcp", srv.Listener.Addr().String())
			},
		},
	}

	if _, err := f.FetchSiteIcon(context.Background(), "http://site.test/"); err == nil {
		t.Fatal("expected redirect to private address to fail")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, addr := range dialAddrs {
		if strings.Contains(addr, "127.0.0.1") {
			t.Fatalf("redirected private address was dialed: %v", dialAddrs)
		}
	}
	if len(dialAddrs) == 0 {
		t.Fatal("expected initial request to be dialed")
	}
}

func TestFetchSiteIcon_EnforcesRequestAndRedirectLimits(t *testing.T) {
	t.Run("request budget and redirect limit", func(t *testing.T) {
		var hits int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&hits, 1)
			http.Redirect(w, r, "/loop", http.StatusFound)
		}))
		defer srv.Close()

		f := newLocalTestFetcher(srv.Listener.Addr().String())
		if _, err := f.FetchSiteIcon(context.Background(), "http://site.test/"); err == nil {
			t.Fatal("expected redirect loop to fail")
		}
		if got := atomic.LoadInt32(&hits); got == 0 || got > maxIconFetches {
			t.Fatalf("server hits = %d, want 1..%d", got, maxIconFetches)
		}
	})

	t.Run("declared icon candidates are capped", func(t *testing.T) {
		var hits int32
		logo := testIconPNG(t, 16, 16)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&hits, 1)
			switch r.URL.Path {
			case "/":
				var links strings.Builder
				for i := 0; i < 6; i++ {
					links.WriteString(`<link rel="icon" href="/missing.png">`)
				}
				_, _ = w.Write([]byte("<html><head>" + links.String() + "</head></html>"))
			case "/favicon.ico":
				http.NotFound(w, r)
			case "/logo.png":
				_, _ = w.Write(logo)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		f := newLocalTestFetcher(srv.Listener.Addr().String())
		icon, err := f.FetchSiteIcon(context.Background(), "http://site.test/")
		if err != nil {
			t.Fatalf("fetch icon: %v", err)
		}
		assertSiteIconFormat(t, icon)
		if got := atomic.LoadInt32(&hits); got > 1+maxDeclaredIconCandidates+2 {
			t.Fatalf("server hits = %d, want <= %d", got, 1+maxDeclaredIconCandidates+2)
		}
	})
}

func TestFetchImageIcon_LimitsBodyAndPixels(t *testing.T) {
	t.Run("body too large", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(bytes.Repeat([]byte{0}, maxIconImageBytes+128))
		}))
		defer srv.Close()

		f := newLocalTestFetcher(srv.Listener.Addr().String())
		if _, err := f.FetchImageIcon(context.Background(), "http://cdn.test/big.png"); !errors.Is(err, errIconImageTooLarge) {
			t.Fatalf("error = %v, want errIconImageTooLarge", err)
		}
	})

	t.Run("pixels too large", func(t *testing.T) {
		img := image.NewGray(image.Rect(0, 0, 2100, 2100))
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatalf("encode png: %v", err)
		}
		if buf.Len() > maxIconImageBytes {
			t.Fatalf("test png unexpectedly large: %d", buf.Len())
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(buf.Bytes())
		}))
		defer srv.Close()

		f := newLocalTestFetcher(srv.Listener.Addr().String())
		if _, err := f.FetchImageIcon(context.Background(), "http://cdn.test/huge.png"); !errors.Is(err, errIconImageTooLarge) {
			t.Fatalf("error = %v, want errIconImageTooLarge", err)
		}
	})
}

func TestFetchSiteIcon_TotalTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer srv.Close()

	f := newLocalTestFetcher(srv.Listener.Addr().String())
	f.timeout = 120 * time.Millisecond
	start := time.Now()
	if _, err := f.FetchSiteIcon(context.Background(), "http://slow.test/"); err == nil {
		t.Fatal("expected timeout error")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("fetch took %v, want bounded by timeout", elapsed)
	}
}

func TestFetchSiteIcon_VerifiesTLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(testIconPNG(t, 16, 16))
	}))
	defer srv.Close()

	f := newLocalTestFetcher(srv.Listener.Addr().String())
	if _, err := f.FetchSiteIcon(context.Background(), "https://tls.test/"); err == nil {
		t.Fatal("expected self-signed certificate to be rejected")
	}
}

func TestDecodeDataURIIcon(t *testing.T) {
	rawPNG := testIconPNG(t, 20, 20)
	dataURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(rawPNG)
	icon, err := DecodeDataURIIcon(dataURI)
	if err != nil {
		t.Fatalf("decode data uri: %v", err)
	}
	assertSiteIconFormat(t, icon)

	invalid := []string{
		"",
		"https://example.com/icon.png",
		"data:text/plain;base64,aGVsbG8=",
		"data:image/png,rawbytes",
		"data:image/png;base64,!!!!",
		"data:image/png;base64," + strings.Repeat("A", base64.StdEncoding.EncodedLen(maxIconImageBytes)+2048),
	}
	for _, raw := range invalid {
		if _, err := DecodeDataURIIcon(raw); err == nil {
			t.Errorf("DecodeDataURIIcon(%.40q) should fail", raw)
		}
	}
}
