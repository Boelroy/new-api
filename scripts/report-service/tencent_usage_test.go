package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The report lists the 1st to today, groups the rows per platform (every
// platform, in the statement's order, even without cost) and per vendor, and
// adds them up per day and over the month; USD is RMB at the fx rate.
func TestTencentUsageReport(t *testing.T) {
	month := time.Date(2026, 12, 1, 0, 0, 0, 0, billingExportZone)
	now := time.Date(2026, 12, 3, 15, 0, 0, 0, billingExportZone)
	rows := []tencentUsageRow{
		{Day: "2026-12-01", Platform: tencentPlatformThirdParty, Vendor: "zhipu", Model: "glm-5.3", Cost: 70},
		{Day: "2026-12-01", Platform: tencentPlatformCCMax, Vendor: tencentCCMaxVendor, Model: "claude-opus-5", Cost: 14},
		{Day: "2026-12-03", Platform: tencentPlatformSupplier2, Vendor: "zhipu", Model: "glm-5.3", Cost: 7},
		{Day: "2026-12-03", Platform: tencentPlatformThirdParty, Vendor: "anthropic", Model: "claude-x", Cost: 21},
	}
	labels := map[string]string{tencentPlatformThirdParty: "账号 1", tencentPlatformSupplier2: "皮皮号池", tencentPlatformCCMax: "CCMax"}
	r := buildTencentUsageReport(month, rows, labels, 7, now)

	assert.Equal(t, "2026-12", r.Month)
	assert.Equal(t, []string{"2026-12-01", "2026-12-02", "2026-12-03"}, r.Days)
	amt := func(rmb float64) tencentUsageAmount { return tencentUsageAmount{RMB: rmb, USD: rmb / 7} }
	assert.Equal(t, []tencentUsageAmount{amt(84), amt(0), amt(28)}, r.DailyTotals)
	assert.Equal(t, amt(112), r.Total)
	require.NotNil(t, r.Today)
	assert.Equal(t, amt(28), *r.Today)

	type group struct {
		Key, Label string
		Total      float64
		Daily      []float64
	}
	flat := func(gs []tencentUsageGroup) []group {
		out := []group{}
		for _, g := range gs {
			daily := []float64{}
			for _, d := range g.Daily {
				daily = append(daily, d.RMB)
			}
			out = append(out, group{g.Key, g.Label, g.Total.RMB, daily})
		}
		return out
	}
	assert.Equal(t, []group{
		{tencentPlatformCCMax, "CCMax", 14, []float64{14, 0, 0}},
		{tencentPlatformThirdParty, "账号 1", 91, []float64{70, 0, 21}},
		{tencentPlatformSupplier2, "皮皮号池", 7, []float64{0, 0, 7}},
	}, flat(r.ByPlatform))
	assert.Equal(t, []group{
		{tencentCCMaxVendor, tencentCCMaxVendor, 14, []float64{14, 0, 0}},
		{"anthropic", "anthropic", 21, []float64{0, 0, 21}},
		{"zhipu", "zhipu", 77, []float64{70, 0, 7}},
	}, flat(r.ByVendor))

	// A past month lists every day and has no today; an empty one is zeros.
	r = buildTencentUsageReport(time.Date(2026, 11, 1, 0, 0, 0, 0, billingExportZone), nil, labels, 7, now)
	assert.Len(t, r.Days, 30)
	assert.Nil(t, r.Today)
	assert.Empty(t, r.Rows)
	assert.Len(t, r.ByPlatform, 3)
	assert.Equal(t, tencentUsageAmount{}, r.Total)
}

// The daily usage comes from the statement's sources: each Beijing day of
// the month on its own, the portals' rows per day and model (a day without a
// model under the account's first, as the statement bills it), CC Max's per
// day with the fallback model for cost stored without models; the month adds
// up to the statement's original cost (G), per platform and vendor too.
func TestTencentUsageMatchesStatement(t *testing.T) {
	tencentSeedOctober(t)
	start, end, err := tencentMonthRange("2026-10")
	require.NoError(t, err)
	rows, warnings, err := loadTencentUsage(start, end)
	require.NoError(t, err)
	assert.Empty(t, warnings)

	type row struct {
		Day, Platform, Vendor, Model string
		Cost                         float64
	}
	got := []row{}
	for _, r := range rows {
		got = append(got, row{r.Day, r.Platform, r.Vendor, r.Model, tencentRound(r.Cost, 6)})
	}
	assert.Equal(t, []row{
		{"2026-10-01", tencentPlatformCCMax, "ConfluxCC", "claude-opus-4-1", 20},
		{"2026-10-01", tencentPlatformCCMax, "ConfluxCC", "claude-sonnet-4-5", 15},
		{"2026-10-01", tencentPlatformThirdParty, "anthropic", "claude-sonnet-4-5", 50},
		{"2026-10-10", tencentPlatformSupplier2, "zhipu", "glm-5.3", 40},
		{"2026-10-12", tencentPlatformCCMax, "ConfluxCC", "claude-haiku-4-5", 7},
		{"2026-10-15", tencentPlatformThirdParty, "zhipu", "glm-5.3", 100},
		{"2026-10-16", tencentPlatformThirdParty, "zhipu", "glm-5.3", 20},
		{"2026-10-20", tencentPlatformThirdParty, "zhipu", "glm-5.3-flash", 10},
		{"2026-10-31", tencentPlatformCCMax, "ConfluxCC", tencentCCMaxFallbackModel, 7},
		{"2026-10-31", tencentPlatformThirdParty, "anthropic", "claude-opus-4-1", 27},
	}, got)

	_, lines, _, _, err := tencentLiveStatement(start, end)
	require.NoError(t, err)
	official := map[string]float64{}
	for _, l := range lines {
		official[l.Platform+"|"+l.Vendor] += l.Official
	}
	usage := map[string]float64{}
	for _, r := range rows {
		usage[r.Platform+"|"+r.Vendor] += r.Cost
	}
	assert.Equal(t, len(official), len(usage))
	for k, want := range official {
		assert.InDelta(t, want, usage[k], 1e-9, k)
	}
	report := buildTencentUsageReport(start, rows, tencentPlatformLabels(), 7, tencentNow())
	assert.Len(t, report.Days, 31)
	assert.InDelta(t, 49+207+40, report.Total.RMB, 1e-9) // CC Max + 账号 1 + 账号 2
}

// tencentFakeUsage replaces the live usage read for a test and counts calls.
func tencentFakeUsage(t *testing.T, rows []tencentUsageRow) *atomic.Int32 {
	calls := &atomic.Int32{}
	prev := tencentLoadUsageFn
	tencentLoadUsageFn = func(start, end time.Time) ([]tencentUsageRow, []string, error) {
		calls.Add(1)
		return rows, []string{"fake usage"}, nil
	}
	t.Cleanup(func() { tencentLoadUsageFn = prev })
	return calls
}

// The leader refreshes this month hourly and last month until it has been
// computed after its bills settle; a month being computed is left alone.
func TestTencentUsageCacheRefresh(t *testing.T) {
	tencentSeedOctober(t)
	calls := tencentFakeUsage(t, []tencentUsageRow{{Day: "2026-11-02", Platform: tencentPlatformThirdParty, Vendor: "zhipu", Model: "glm", Cost: 3}})
	at := func(m time.Month, d, h int) time.Time { return time.Date(2026, m, d, h, 0, 0, 0, billingExportZone) }
	months := func(ms []time.Time) []string {
		out := []string{}
		for _, m := range ms {
			out = append(out, m.Format("2006-01"))
		}
		return out
	}

	due, err := tencentUsageMonthsDue(at(11, 3, 9))
	require.NoError(t, err)
	assert.Equal(t, []string{"2026-10", "2026-11"}, months(due), "never computed")
	require.NoError(t, tencentUsageTick(at(11, 3, 9)))
	assert.Equal(t, int32(2), calls.Load())
	cache, err := tencentLoadUsageCache(time.Date(2026, 11, 1, 0, 0, 0, 0, billingExportZone))
	require.NoError(t, err)
	assert.Equal(t, []string{"fake usage"}, cache.Warnings)
	require.Len(t, cache.Rows, 1)

	set := func(month string, computedAt time.Time) {
		_, err := db.Exec(`UPDATE rs_tencent_usage_cache SET computed_at = $2 WHERE month = $1`, month, computedAt.Unix())
		require.NoError(t, err)
	}
	set("2026-10", at(11, 3, 9))
	set("2026-11", at(11, 3, 9))
	due, err = tencentUsageMonthsDue(at(11, 3, 9).Add(30 * time.Minute))
	require.NoError(t, err)
	assert.Empty(t, due, "fresh within the hour")
	due, err = tencentUsageMonthsDue(at(11, 3, 11))
	require.NoError(t, err)
	assert.Equal(t, []string{"2026-10", "2026-11"}, months(due), "last month still settling")
	set("2026-10", at(11, 6, 1))
	due, err = tencentUsageMonthsDue(at(11, 20, 11))
	require.NoError(t, err)
	assert.Equal(t, []string{"2026-11"}, months(due), "last month settled")

	_, err = db.Exec(`UPDATE rs_tencent_usage_cache SET computing_since = $1 WHERE month = '2026-11'`, time.Now().Unix())
	require.NoError(t, err)
	due, err = tencentUsageMonthsDue(at(11, 20, 11))
	require.NoError(t, err)
	assert.Empty(t, due, "being computed")
}

// tencent_viewer reads the usage report and nothing else: every other API
// (the statement, user management, any-user routes) answers 403. Super
// admins read and refresh it; signed-out callers get 401. The role is made
// through user management.
func TestTencentUsageAccess(t *testing.T) {
	tencentSeedOctober(t)
	seedV2RBAC()
	calls := tencentFakeUsage(t, []tencentUsageRow{{Day: "2026-10-05", Platform: tencentPlatformCCMax, Vendor: tencentCCMaxVendor, Model: "m", Cost: 14}})
	r := tencentAuthRouter(t)
	r.GET("/api/v2/ping-any", authMiddleware, func(c *gin.Context) { c.Status(http.StatusOK) })
	r.GET("/api/auth/me", authMiddleware, handleAuthMe)

	var roleID int64
	require.NoError(t, db.QueryRow(`SELECT id FROM rs_role WHERE name = $1`, RoleTencentViewer).Scan(&roleID))
	code, body := tencentAdminJSON(t, r, http.MethodPost, "/api/v2/users",
		fmt.Sprintf(`{"username":"viewer1","password":"Secret-123456","studio":"","roles":[%d]}`, roleID))
	require.Equal(t, http.StatusOK, code, body)
	var role int
	require.NoError(t, db.QueryRow(`SELECT role FROM rs_auth_user WHERE username = 'viewer1'`).Scan(&role))
	assert.Equal(t, minTencentViewerRole, role)
	assert.True(t, isValidRoleTier(minTencentViewerRole))

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"username":"viewer1","password":"Secret-123456"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	cookie := w.Result().Cookies()[0]
	as := func(method, path string) (int, map[string]any) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, nil)
		req.AddCookie(cookie)
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	code, resp := as(http.MethodGet, "/api/tencent/usage?month=2026-10")
	require.Equal(t, http.StatusOK, code, resp)
	assert.Equal(t, true, resp["computing"], "first read computes the month")
	require.Eventually(t, func() bool {
		_, resp := as(http.MethodGet, "/api/tencent/usage?month=2026-10")
		return resp["computing"] == false
	}, 5*time.Second, 20*time.Millisecond)
	_, resp = as(http.MethodGet, "/api/tencent/usage?month=2026-10")
	assert.Equal(t, 14.0, resp["report"].(map[string]any)["total"].(map[string]any)["rmb"])
	code, _ = as(http.MethodGet, "/api/auth/me")
	assert.Equal(t, http.StatusOK, code)
	for _, path := range []string{
		"GET /api/tencent/statement?month=2026-10", "GET /api/tencent/users", "GET /api/tencent/config", "GET /api/tencent/profit", "GET /api/tencent/costs",
		"POST /api/tencent/usage/refresh", "GET /api/v2/users", "GET /api/v2/roles", "GET /api/supplier-account/ping",
		"GET /api/v2/ping-any",
	} {
		method, p, _ := strings.Cut(path, " ")
		code, _ := as(method, p)
		assert.Equal(t, http.StatusForbidden, code, path)
	}

	// Signed out: 401. Super admin: reads and refreshes.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/tencent/usage", nil))
	assert.Equal(t, http.StatusUnauthorized, w.Code)
	code, body = tencentAdminJSON(t, r, http.MethodGet, "/api/tencent/usage?month=2026-10", "")
	assert.Equal(t, http.StatusOK, code, body)
	before := calls.Load()
	code, body = tencentAdminJSON(t, r, http.MethodPost, "/api/tencent/usage/refresh?month=2026-10", "")
	assert.Equal(t, http.StatusAccepted, code, body)
	require.Eventually(t, func() bool {
		cache, err := tencentLoadUsageCache(time.Date(2026, 10, 1, 0, 0, 0, 0, billingExportZone))
		return err == nil && calls.Load() == before+1 && !cache.computing(time.Now())
	}, 5*time.Second, 20*time.Millisecond)
	code, _ = tencentAdminJSON(t, r, http.MethodGet, "/api/tencent/usage?month=bad", "")
	assert.Equal(t, http.StatusBadRequest, code)
}
