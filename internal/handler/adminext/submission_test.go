package adminext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	glogger "gorm.io/gorm/logger"

	"github.com/ch3nnn/webstack-go/internal/dal/model"
)

type fakeSiteIconFetcher struct {
	mu         sync.Mutex
	siteIcon   string
	siteErr    error
	imageIcon  string
	imageErr   error
	siteCalls  []string
	imageCalls []string
	siteHook   func(ctx context.Context, rawSiteURL string)
}

func (f *fakeSiteIconFetcher) FetchSiteIcon(ctx context.Context, rawSiteURL string) (string, error) {
	f.mu.Lock()
	f.siteCalls = append(f.siteCalls, rawSiteURL)
	hook, icon, err := f.siteHook, f.siteIcon, f.siteErr
	f.mu.Unlock()
	if hook != nil {
		hook(ctx, rawSiteURL)
	}
	return icon, err
}

func (f *fakeSiteIconFetcher) FetchImageIcon(ctx context.Context, rawImageURL string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.imageCalls = append(f.imageCalls, rawImageURL)
	return f.imageIcon, f.imageErr
}

func (f *fakeSiteIconFetcher) getSiteCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.siteCalls...)
}

func (f *fakeSiteIconFetcher) getImageCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.imageCalls...)
}

func newAdminSubmissionTestDB(t *testing.T) *gorm.DB {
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

	if err := db.AutoMigrate(
		&model.SysConfig{},
		&model.StSubmission{},
		&model.StSubmissionTag{},
		&model.StSubmissionPayment{},
		&model.StSite{},
		&model.StSiteTag{},
		&model.StSitePayment{},
		&model.StCategory{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func createPendingSubmission(t *testing.T, db *gorm.DB, url, title, icon string) *model.StSubmission {
	t.Helper()
	sub := &model.StSubmission{
		URL:    url,
		Title:  title,
		Icon:   icon,
		Status: "pending",
	}
	if err := db.Create(sub).Error; err != nil {
		t.Fatalf("create submission: %v", err)
	}
	return sub
}

func newSubmissionUpdateRouter(h *Handler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/admin/submissions/:id", h.SubmissionUpdate)
	return r
}

func postSubmissionUpdate(r http.Handler, id int, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/admin/submissions/%d", id), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

func doSubmissionUpdate(t *testing.T, h *Handler, id int, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := postSubmissionUpdate(newSubmissionUpdateRouter(h), id, body)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	return w
}

func loadSite(t *testing.T, db *gorm.DB) model.StSite {
	t.Helper()
	var sites []model.StSite
	if err := db.Find(&sites).Error; err != nil {
		t.Fatalf("load sites: %v", err)
	}
	if len(sites) != 1 {
		t.Fatalf("sites count = %d, want 1", len(sites))
	}
	return sites[0]
}

func TestSubmissionUpdate_ApproveKeepsExistingIcon(t *testing.T) {
	db := newAdminSubmissionTestDB(t)
	sub := createPendingSubmission(t, db, "https://example.com", "Example", "existing-icon")
	fetcher := &fakeSiteIconFetcher{siteIcon: "auto-icon"}
	h := &Handler{db: db, iconFetcher: fetcher}

	doSubmissionUpdate(t, h, sub.ID, `{"status":"approved"}`)

	var updated model.StSubmission
	if err := db.First(&updated, sub.ID).Error; err != nil {
		t.Fatalf("load submission: %v", err)
	}
	if updated.Status != "approved" || updated.Icon != "existing-icon" {
		t.Fatalf("submission status=%q icon=%q", updated.Status, updated.Icon)
	}
	site := loadSite(t, db)
	if site.Icon != "existing-icon" {
		t.Fatalf("site icon = %q, want existing-icon", site.Icon)
	}
	if !site.IsUsed || site.URL != "https://example.com" || site.Title != "Example" {
		t.Fatalf("unexpected site: %+v", site)
	}
	if len(fetcher.getSiteCalls()) != 0 || len(fetcher.getImageCalls()) != 0 {
		t.Fatalf("fetcher should not be called: site=%v image=%v", fetcher.getSiteCalls(), fetcher.getImageCalls())
	}
}

func TestSubmissionUpdate_ApproveBackfillsMissingIcon(t *testing.T) {
	db := newAdminSubmissionTestDB(t)
	sub := createPendingSubmission(t, db, "https://zzone.cc.cd", "Zzone", "")
	fetcher := &fakeSiteIconFetcher{siteIcon: "backfilled-icon"}
	h := &Handler{db: db, iconFetcher: fetcher}

	doSubmissionUpdate(t, h, sub.ID, `{"status":"approved"}`)

	var updated model.StSubmission
	if err := db.First(&updated, sub.ID).Error; err != nil {
		t.Fatalf("load submission: %v", err)
	}
	if updated.Status != "approved" || updated.Icon != "backfilled-icon" {
		t.Fatalf("submission status=%q icon=%q", updated.Status, updated.Icon)
	}
	site := loadSite(t, db)
	if site.Icon != "backfilled-icon" {
		t.Fatalf("site icon = %q, want backfilled-icon", site.Icon)
	}
	calls := fetcher.getSiteCalls()
	if len(calls) != 1 || calls[0] != "https://zzone.cc.cd" {
		t.Fatalf("FetchSiteIcon calls = %v", calls)
	}
}

func TestSubmissionUpdate_ApproveBackfillFailureStillApproves(t *testing.T) {
	db := newAdminSubmissionTestDB(t)
	sub := createPendingSubmission(t, db, "https://example.com", "Example", "")
	fetcher := &fakeSiteIconFetcher{siteErr: errors.New("fetch failed")}
	h := &Handler{db: db, iconFetcher: fetcher}

	doSubmissionUpdate(t, h, sub.ID, `{"status":"approved"}`)

	var updated model.StSubmission
	if err := db.First(&updated, sub.ID).Error; err != nil {
		t.Fatalf("load submission: %v", err)
	}
	if updated.Status != "approved" || updated.Icon != "" {
		t.Fatalf("submission status=%q icon=%q", updated.Status, updated.Icon)
	}
	site := loadSite(t, db)
	if site.Icon != "" {
		t.Fatalf("site icon = %q, want empty", site.Icon)
	}
	if len(fetcher.getSiteCalls()) != 1 {
		t.Fatalf("FetchSiteIcon calls = %v", fetcher.getSiteCalls())
	}
}

func TestSubmissionUpdate_AdminProvidedBase64KeptVerbatim(t *testing.T) {
	db := newAdminSubmissionTestDB(t)
	sub := createPendingSubmission(t, db, "https://example.com", "Example", "")
	fetcher := &fakeSiteIconFetcher{siteIcon: "auto-icon", imageIcon: "normalized-url-icon"}
	h := &Handler{db: db, iconFetcher: fetcher}

	rawBase64 := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="
	body, _ := json.Marshal(map[string]interface{}{
		"status": "approved",
		"icon":   rawBase64,
	})
	doSubmissionUpdate(t, h, sub.ID, string(body))

	var updated model.StSubmission
	if err := db.First(&updated, sub.ID).Error; err != nil {
		t.Fatalf("load submission: %v", err)
	}
	if updated.Status != "approved" || updated.Icon != rawBase64 {
		t.Fatalf("submission status=%q icon=%q", updated.Status, updated.Icon)
	}
	site := loadSite(t, db)
	if site.Icon != rawBase64 {
		t.Fatalf("site icon = %q, want original base64", site.Icon)
	}
	if len(fetcher.getSiteCalls()) != 0 || len(fetcher.getImageCalls()) != 0 {
		t.Fatalf("fetcher should not be called: site=%v image=%v", fetcher.getSiteCalls(), fetcher.getImageCalls())
	}
}

func TestSubmissionUpdate_AdminURLIconNormalized(t *testing.T) {
	db := newAdminSubmissionTestDB(t)
	sub := createPendingSubmission(t, db, "https://example.com", "Example", "")
	fetcher := &fakeSiteIconFetcher{siteIcon: "auto-icon", imageIcon: "url-icon-base64"}
	h := &Handler{db: db, iconFetcher: fetcher}

	body, _ := json.Marshal(map[string]interface{}{
		"status": "approved",
		"icon":   "https://cdn.example.com/logo.png",
	})
	doSubmissionUpdate(t, h, sub.ID, string(body))

	var updated model.StSubmission
	if err := db.First(&updated, sub.ID).Error; err != nil {
		t.Fatalf("load submission: %v", err)
	}
	if updated.Status != "approved" || updated.Icon != "url-icon-base64" {
		t.Fatalf("submission status=%q icon=%q", updated.Status, updated.Icon)
	}
	site := loadSite(t, db)
	if site.Icon != "url-icon-base64" {
		t.Fatalf("site icon = %q, want url-icon-base64", site.Icon)
	}
	imageCalls := fetcher.getImageCalls()
	if len(imageCalls) != 1 || imageCalls[0] != "https://cdn.example.com/logo.png" {
		t.Fatalf("FetchImageIcon calls = %v", imageCalls)
	}
	if len(fetcher.getSiteCalls()) != 0 {
		t.Fatalf("FetchSiteIcon calls = %v, want none", fetcher.getSiteCalls())
	}
}

func TestSubmissionUpdate_AdminURLIconFailurePreservesExisting(t *testing.T) {
	db := newAdminSubmissionTestDB(t)
	sub := createPendingSubmission(t, db, "https://example.com", "Example", "existing-icon")
	fetcher := &fakeSiteIconFetcher{imageErr: errors.New("invalid image")}
	h := &Handler{db: db, iconFetcher: fetcher}

	body, _ := json.Marshal(map[string]interface{}{
		"status": "approved",
		"icon":   "https://cdn.example.com/broken.png",
	})
	doSubmissionUpdate(t, h, sub.ID, string(body))

	var updated model.StSubmission
	if err := db.First(&updated, sub.ID).Error; err != nil {
		t.Fatalf("load submission: %v", err)
	}
	if updated.Status != "approved" || updated.Icon != "existing-icon" {
		t.Fatalf("submission status=%q icon=%q", updated.Status, updated.Icon)
	}
	site := loadSite(t, db)
	if site.Icon != "existing-icon" {
		t.Fatalf("site icon = %q, want existing-icon", site.Icon)
	}
	if len(fetcher.getImageCalls()) != 1 {
		t.Fatalf("FetchImageIcon calls = %v", fetcher.getImageCalls())
	}
}

func TestSubmissionUpdate_EditDoesNotFetchIcon(t *testing.T) {
	db := newAdminSubmissionTestDB(t)
	sub := createPendingSubmission(t, db, "https://example.com", "Example", "")
	fetcher := &fakeSiteIconFetcher{siteIcon: "auto-icon"}
	h := &Handler{db: db, iconFetcher: fetcher}

	doSubmissionUpdate(t, h, sub.ID, `{"status":"pending","title":"Updated"}`)

	var updated model.StSubmission
	if err := db.First(&updated, sub.ID).Error; err != nil {
		t.Fatalf("load submission: %v", err)
	}
	if updated.Status != "pending" || updated.Title != "Updated" || updated.Icon != "" {
		t.Fatalf("submission status=%q title=%q icon=%q", updated.Status, updated.Title, updated.Icon)
	}
	var count int64
	db.Model(&model.StSite{}).Count(&count)
	if count != 0 {
		t.Fatalf("site count = %d, want 0", count)
	}
	if len(fetcher.getSiteCalls()) != 0 {
		t.Fatalf("FetchSiteIcon called %v, want none", fetcher.getSiteCalls())
	}
}

func TestSubmissionUpdate_SlowBackfillDoesNotOverwriteAdminIcon(t *testing.T) {
	db := newAdminSubmissionTestDB(t)
	sub := createPendingSubmission(t, db, "https://example.com", "Example", "")
	entered := make(chan struct{})
	release := make(chan struct{})
	var firstCall atomic.Bool
	fetcher := &fakeSiteIconFetcher{
		siteIcon: "stale-auto-icon",
		siteHook: func(ctx context.Context, raw string) {
			if firstCall.CompareAndSwap(false, true) {
				close(entered)
				<-release
			}
		},
	}
	h := &Handler{db: db, iconFetcher: fetcher}
	router := newSubmissionUpdateRouter(h)

	var wg sync.WaitGroup
	var approveResp *httptest.ResponseRecorder
	wg.Add(1)
	go func() {
		defer wg.Done()
		approveResp = postSubmissionUpdate(router, sub.ID, `{"status":"approved"}`)
	}()

	<-entered
	editResp := postSubmissionUpdate(router, sub.ID, `{"status":"pending","icon":"admin-new-icon"}`)
	if editResp.Code != http.StatusOK {
		t.Fatalf("edit status = %d, body = %s", editResp.Code, editResp.Body.String())
	}
	close(release)
	wg.Wait()

	if approveResp.Code != http.StatusOK {
		t.Fatalf("approve status = %d, body = %s", approveResp.Code, approveResp.Body.String())
	}
	var updated model.StSubmission
	if err := db.First(&updated, sub.ID).Error; err != nil {
		t.Fatalf("load submission: %v", err)
	}
	if updated.Status != "approved" || updated.Icon != "admin-new-icon" {
		t.Fatalf("submission status=%q icon=%q", updated.Status, updated.Icon)
	}
	site := loadSite(t, db)
	if site.Icon != "admin-new-icon" {
		t.Fatalf("site icon = %q, want admin-new-icon", site.Icon)
	}
}

func TestSubmissionUpdate_DuplicateApproveCreatesSingleSite(t *testing.T) {
	db := newAdminSubmissionTestDB(t)
	sub := createPendingSubmission(t, db, "https://example.com", "Example", "")
	entered := make(chan struct{})
	release := make(chan struct{})
	var firstCall atomic.Bool
	fetcher := &fakeSiteIconFetcher{
		siteIcon: "auto-icon",
		siteHook: func(ctx context.Context, raw string) {
			if firstCall.CompareAndSwap(false, true) {
				close(entered)
				<-release
			}
		},
	}
	h := &Handler{db: db, iconFetcher: fetcher}
	router := newSubmissionUpdateRouter(h)

	var wg sync.WaitGroup
	var firstResp *httptest.ResponseRecorder
	wg.Add(1)
	go func() {
		defer wg.Done()
		firstResp = postSubmissionUpdate(router, sub.ID, `{"status":"approved"}`)
	}()

	<-entered
	secondResp := postSubmissionUpdate(router, sub.ID, `{"status":"approved"}`)
	if secondResp.Code != http.StatusOK {
		t.Fatalf("second approve status = %d, body = %s", secondResp.Code, secondResp.Body.String())
	}
	close(release)
	wg.Wait()

	if firstResp.Code != http.StatusOK {
		t.Fatalf("first approve status = %d, body = %s", firstResp.Code, firstResp.Body.String())
	}
	site := loadSite(t, db)
	if site.Icon != "auto-icon" {
		t.Fatalf("site icon = %q, want auto-icon", site.Icon)
	}
}
