package publicapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	glogger "gorm.io/gorm/logger"

	"github.com/ch3nnn/webstack-go/internal/dal/model"
)

type fakeIconFetcher struct {
	siteIcon   string
	siteErr    error
	imageIcon  string
	imageErr   error
	siteCalls  []string
	imageCalls []string
}

func (f *fakeIconFetcher) FetchSiteIcon(ctx context.Context, rawSiteURL string) (string, error) {
	f.siteCalls = append(f.siteCalls, rawSiteURL)
	return f.siteIcon, f.siteErr
}

func (f *fakeIconFetcher) FetchImageIcon(ctx context.Context, rawImageURL string) (string, error) {
	f.imageCalls = append(f.imageCalls, rawImageURL)
	return f.imageIcon, f.imageErr
}

func newSubmissionTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: glogger.Default.LogMode(glogger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql db: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })

	if err := db.AutoMigrate(&model.SysConfig{}, &model.StSubmission{}, &model.StSite{}, &model.StSubmissionTag{}, &model.StSubmissionPayment{}, &model.StCategory{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := db.Create(&model.SysConfig{ID: 1, AllowSubmission: true}).Error; err != nil {
		t.Fatalf("create config: %v", err)
	}
	return db
}

func doSubmitSite(t *testing.T, h *Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/submissions", h.SubmitSite)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/submissions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

func decodeSubmitResponse(t *testing.T, w *httptest.ResponseRecorder) (int, string) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var resp struct {
		ID     int    `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v (%s)", err, w.Body.String())
	}
	if resp.ID <= 0 || resp.Status != "pending" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	return resp.ID, resp.Status
}

func testPNGBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: color.RGBA{R: 0x11, G: 0x22, B: 0x33, A: 0xff}}, image.Point{}, draw.Src)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestSubmitSite_ManualIconTakesPriority(t *testing.T) {
	db := newSubmissionTestDB(t)
	fetcher := &fakeIconFetcher{imageIcon: "manual-base64", siteIcon: "auto-base64"}
	h := &Handler{db: db, iconFetcher: fetcher}

	w := doSubmitSite(t, h, `{"url":"https://example.com","title":"Example","icon":"https://user.test/logo.png"}`)
	id, _ := decodeSubmitResponse(t, w)

	var sub model.StSubmission
	if err := db.First(&sub, id).Error; err != nil {
		t.Fatalf("load submission: %v", err)
	}
	if sub.Icon != "manual-base64" {
		t.Fatalf("icon = %q, want manual-base64", sub.Icon)
	}
	if len(fetcher.siteCalls) != 0 {
		t.Fatalf("FetchSiteIcon called %v, want none", fetcher.siteCalls)
	}
	if len(fetcher.imageCalls) != 1 || fetcher.imageCalls[0] != "https://user.test/logo.png" {
		t.Fatalf("FetchImageIcon calls = %v", fetcher.imageCalls)
	}
}

func TestSubmitSite_DataURIIconNormalized(t *testing.T) {
	db := newSubmissionTestDB(t)
	fetcher := &fakeIconFetcher{siteIcon: "auto-base64"}
	h := &Handler{db: db, iconFetcher: fetcher}

	dataURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(testPNGBytes(t, 12, 12))
	body, _ := json.Marshal(map[string]interface{}{
		"url":   "https://example.com",
		"title": "Example",
		"icon":  dataURI,
	})
	w := doSubmitSite(t, h, string(body))
	id, _ := decodeSubmitResponse(t, w)

	var sub model.StSubmission
	if err := db.First(&sub, id).Error; err != nil {
		t.Fatalf("load submission: %v", err)
	}
	if sub.Icon == "" {
		t.Fatal("expected normalized icon")
	}
	raw, err := base64.StdEncoding.DecodeString(sub.Icon)
	if err != nil {
		t.Fatalf("decode stored icon: %v", err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || format != "png" || cfg.Width != 64 || cfg.Height != 64 {
		t.Fatalf("stored icon format=%s size=%dx%d err=%v", format, cfg.Width, cfg.Height, err)
	}
	if len(fetcher.siteCalls) != 0 || len(fetcher.imageCalls) != 0 {
		t.Fatalf("fetcher should not be called: site=%v image=%v", fetcher.siteCalls, fetcher.imageCalls)
	}
}

func TestSubmitSite_AutoFetchSuccess(t *testing.T) {
	db := newSubmissionTestDB(t)
	fetcher := &fakeIconFetcher{siteIcon: "auto-base64"}
	h := &Handler{db: db, iconFetcher: fetcher}

	w := doSubmitSite(t, h, `{"url":"https://example.com","title":"Example"}`)
	id, _ := decodeSubmitResponse(t, w)

	var sub model.StSubmission
	if err := db.First(&sub, id).Error; err != nil {
		t.Fatalf("load submission: %v", err)
	}
	if sub.Icon != "auto-base64" {
		t.Fatalf("icon = %q, want auto-base64", sub.Icon)
	}
	if len(fetcher.siteCalls) != 1 || fetcher.siteCalls[0] != "https://example.com" {
		t.Fatalf("FetchSiteIcon calls = %v", fetcher.siteCalls)
	}
	if len(fetcher.imageCalls) != 0 {
		t.Fatalf("FetchImageIcon calls = %v, want none", fetcher.imageCalls)
	}
}

func TestSubmitSite_AutoFetchFailureStillSubmits(t *testing.T) {
	db := newSubmissionTestDB(t)
	fetcher := &fakeIconFetcher{siteErr: errors.New("fetch failed")}
	h := &Handler{db: db, iconFetcher: fetcher}

	w := doSubmitSite(t, h, `{"url":"https://example.com","title":"Example"}`)
	id, _ := decodeSubmitResponse(t, w)

	var sub model.StSubmission
	if err := db.First(&sub, id).Error; err != nil {
		t.Fatalf("load submission: %v", err)
	}
	if sub.Icon != "" {
		t.Fatalf("icon = %q, want empty", sub.Icon)
	}
	if sub.Status != "pending" {
		t.Fatalf("status = %q, want pending", sub.Status)
	}
	if len(fetcher.siteCalls) != 1 {
		t.Fatalf("FetchSiteIcon calls = %v", fetcher.siteCalls)
	}
}

func TestSubmitSite_ManualIconFetchFailureStillSubmits(t *testing.T) {
	db := newSubmissionTestDB(t)
	fetcher := &fakeIconFetcher{imageErr: errors.New("blocked target"), siteIcon: "auto-base64"}
	h := &Handler{db: db, iconFetcher: fetcher}

	w := doSubmitSite(t, h, `{"url":"https://example.com","title":"Example","icon":"http://127.0.0.1/logo.png"}`)
	id, _ := decodeSubmitResponse(t, w)

	var sub model.StSubmission
	if err := db.First(&sub, id).Error; err != nil {
		t.Fatalf("load submission: %v", err)
	}
	if sub.Icon != "" {
		t.Fatalf("icon = %q, want empty", sub.Icon)
	}
	if len(fetcher.siteCalls) != 0 {
		t.Fatalf("FetchSiteIcon should not fall back when icon was provided: %v", fetcher.siteCalls)
	}
	if len(fetcher.imageCalls) != 1 {
		t.Fatalf("FetchImageIcon calls = %v", fetcher.imageCalls)
	}
}
