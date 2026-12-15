package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dev's reports of consecutive chunks add up: days, channel and account
// rows (by key), the missing lists; profit rate is profit ÷ used, as the
// rest of the profit report. Gross revenue and loss add up too; a dev that
// predates the loss rate sends neither, and its revenue counts as gross.
func TestTencentRemoteProfitMerge(t *testing.T) {
	line := func(key string, used, cost, revenue float64, missingCost bool) tencentProfitLine {
		l := tencentProfitLine{Key: key, Label: key, MissingCost: missingCost}
		l.add(used, cost, revenue, 0)
		return l
	}
	day := func(date string, used, cost, revenue float64) tencentProfitDay {
		d := tencentProfitDay{Date: date}
		d.add(used, cost, revenue, 0)
		return d
	}
	price := 3.5
	a := tencentProfitReport{
		Daily:           []tencentProfitDay{day("2026-09-30", 10, 4, 8)},
		ByChannel:       []tencentProfitLine{line("zhipu", 10, 4, 8, false)},
		ByAccount:       []tencentProfitLine{line("third_party|11", 10, 4, 8, false)},
		MissingDiscount: []tencentMissingDiscount{{Vendor: "anthropic", Days: []string{"2026-09-30"}, UsedUSD: 1}},
		Warnings:        []string{"2026-09：w"},
	}
	a.ByAccount[0].UnitPriceCNY = &price
	b := tencentProfitReport{
		Daily:           []tencentProfitDay{day("2026-10-01", 20, 0, 10)},
		ByChannel:       []tencentProfitLine{line("zhipu", 20, 0, 10, true)},
		ByAccount:       []tencentProfitLine{line("supplier2|21", 20, 0, 10, true)},
		MissingCost:     []tencentMissingCost{{Platform: "supplier2", Account: "21", UsedUSD: 20}},
		MissingDiscount: []tencentMissingDiscount{{Vendor: "anthropic", Days: []string{"2026-10-01"}, UsedUSD: 2}},
	}
	s, perDay := mergeTencentRemoteReports(ProfitTencent{Configured: true, Warnings: []string{}, ByChannel: []ProfitTencentRow{},
		ByAccount: []ProfitTencentRow{}, MissingCost: []tencentMissingCost{}, MissingDiscount: []tencentMissingDiscount{}}, []tencentProfitReport{a, b})

	assert.Equal(t, []any{30.0, 4.0, 18.0, 14.0, roundTo(14.0/30, 4)}, []any{s.UsedUSD, s.CostUSD, s.RevenueUSD, s.ProfitUSD, s.ProfitRate})
	assert.Equal(t, 10.0, perDay["2026-09-30"].UsedUSD)
	assert.Equal(t, 10.0, perDay["2026-10-01"].RevenueUSD)
	require.Len(t, s.ByChannel, 1)
	assert.Equal(t, []any{30.0, 14.0, true}, []any{s.ByChannel[0].UsedUSD, s.ByChannel[0].ProfitUSD, s.ByChannel[0].MissingCost})
	require.Len(t, s.ByAccount, 2)
	require.NotNil(t, s.ByAccount[0].UnitPriceCNY)
	assert.Equal(t, 0.4, s.ByAccount[0].ProfitRate)
	assert.Equal(t, []tencentMissingDiscount{{Vendor: "anthropic", Days: []string{"2026-09-30", "2026-10-01"}, UsedUSD: 3}}, s.MissingDiscount)
	assert.Len(t, s.MissingCost, 1)
	assert.Equal(t, []string{"2026-09：w"}, s.Warnings)

	// A chunk with 10.5% loss next to one from an old dev without the fields.
	var old tencentProfitReport
	require.NoError(t, json.Unmarshal([]byte(`{"daily":[{"date":"2026-10-01","used_usd":20,"cost_usd":0,"revenue_usd":10,"profit_usd":10}],
		"by_channel":[{"key":"zhipu","label":"zhipu","used_usd":20,"revenue_usd":10,"daily":[]}],"by_account":[],"missing_cost":[],"missing_discount":[]}`), &old))
	withLoss := tencentProfitReport{LossRate: 0.105,
		Daily:     []tencentProfitDay{{Date: "2026-09-30"}},
		ByChannel: []tencentProfitLine{{Key: "zhipu", Label: "zhipu"}}}
	withLoss.Daily[0].add(10, 4, 8, 0.84)
	withLoss.ByChannel[0].add(10, 4, 8, 0.84)
	s, perDay = mergeTencentRemoteReports(ProfitTencent{Warnings: []string{}, ByChannel: []ProfitTencentRow{}, ByAccount: []ProfitTencentRow{},
		MissingCost: []tencentMissingCost{}, MissingDiscount: []tencentMissingDiscount{}}, []tencentProfitReport{withLoss, old})
	assert.Equal(t, []any{30.0, 4.0, 18.0, 0.84, 17.16, 13.16, roundTo(13.16/30, 4)},
		[]any{s.UsedUSD, s.CostUSD, s.GrossRevenueUSD, s.LossUSD, s.RevenueUSD, s.ProfitUSD, s.ProfitRate})
	assert.Equal(t, []any{18.0, 0.84, 17.16}, []any{s.ByChannel[0].GrossRevenueUSD, s.ByChannel[0].LossUSD, s.ByChannel[0].RevenueUSD})
	assert.Equal(t, 10.0, perDay["2026-10-01"].GrossRevenueUSD)
	assert.InDelta(t, 7.16, perDay["2026-09-30"].RevenueUSD, 1e-9)
}

// Long ranges go to dev in chunks within its per-query limit.
func TestTencentRemoteProfitChunks(t *testing.T) {
	var mu sync.Mutex
	var queries []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.Query())
		mu.Unlock()
		assert.Equal(t, "k", r.Header.Get("X-API-Key"))
		_ = json.NewEncoder(w).Encode(map[string]any{"report": map[string]any{}, "computing": r.URL.Query().Get("from") == "2026-09-29"})
	}))
	defer srv.Close()
	from := time.Date(2026, 7, 1, 0, 0, 0, 0, billingExportZone)
	to := time.Date(2026, 10, 31, 0, 0, 0, 0, billingExportZone)
	reports, computing, err := fetchTencentRemoteProfit(t.Context(), srv.URL, "k", from, to)
	require.NoError(t, err)
	assert.Len(t, reports, 2)
	assert.True(t, computing)
	got := [][2]string{}
	for _, q := range queries {
		got = append(got, [2]string{q.Get("from"), q.Get("to")})
	}
	assert.Equal(t, [][2]string{{"2026-07-01", "2026-09-28"}, {"2026-09-29", "2026-10-31"}}, got)
}

// profitTestTables creates the (empty) tables the rest of the profit report
// reads, so only 腾讯一站 contributes.
func profitTestTables(t *testing.T) {
	for _, ddl := range []string{
		`CREATE TABLE report_downstream_daily ("group" TEXT, date TEXT, discount DOUBLE PRECISION)`,
		`CREATE TABLE report_downstream_pricing ("group" TEXT, discount DOUBLE PRECISION)`,
		`CREATE TABLE report_fx_rate (date TEXT, rate DOUBLE PRECISION)`,
		`CREATE TABLE report_daily_agg (hour TEXT, channel_id BIGINT, channel_name TEXT, "group" TEXT, total_cost DOUBLE PRECISION)`,
		`CREATE TABLE channels (id BIGINT, tag TEXT)`,
		`CREATE TABLE report_key_quotas (channel_id BIGINT, unit_price_cny DOUBLE PRECISION)`,
		`CREATE TABLE report_pipi_daily (date TEXT, channel_id BIGINT, channel_name TEXT, channel_tag TEXT, total_cost_usd DOUBLE PRECISION, unit_price_cny DOUBLE PRECISION)`,
		`CREATE TABLE remote_channel_meta (profile_id BIGINT, remote_channel_id BIGINT, unit_price_cny DOUBLE PRECISION)`,
		`CREATE TABLE remote_downstream_daily (profile_id BIGINT, date TEXT, discount DOUBLE PRECISION)`,
	} {
		_, err := db.Exec(ddl)
		require.NoError(t, err, ddl)
	}
}

// prod's profit report with dev's 腾讯一站 (here the same process serving
// /api/tencent/profit with its own API key): configured, the section's
// channels and accounts show and its days add to the daily rows, the totals
// and by_tag; the key never comes back. When dev fails, is slow or is not
// configured, the report still answers and the section says why.
func TestProfitDailyTencent(t *testing.T) {
	tencentSeedOctober(t)
	profitTestTables(t)
	require.NoError(t, supplierConfigSet(cfgSupplierFxRate, "7"))
	month := time.Date(2026, 10, 1, 0, 0, 0, 0, billingExportZone)
	ran, err := tencentRunUsageCompute(month)
	require.NoError(t, err)
	require.True(t, ran)
	_, err = db.Exec(`INSERT INTO rs_tencent_account_cost (platform, account_id, unit_price_cny, updated_at) VALUES ('third_party', '1002', 7, 0)`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO rs_tencent_channel_discount (vendor, effective_date, discount, updated_at) VALUES ('zhipu', '2026-10-01', 0.8, 0)`)
	require.NoError(t, err)

	// dev: the tencent routes behind the real auth, X-API-Key = tencent-test-key.
	dev := httptest.NewServer(tencentAuthRouter(t))
	defer dev.Close()

	gin.SetMode(gin.TestMode)
	prod := gin.New()
	api := prod.Group("/api", func(c *gin.Context) { c.Set("role", minSuperAdminRole) })
	api.GET("/profit/daily", handleProfitDaily)
	api.GET("/profit/tencent-remote", handleTencentRemoteSettingsGet)
	api.PUT("/profit/tencent-remote", handleTencentRemoteSettingsSet)
	call := func(method, path, body string) (int, string) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		prod.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	report := func() ProfitSummary {
		code, body := call(http.MethodGet, "/api/profit/daily?start=2026-10-01&end=2026-10-31", "")
		require.Equal(t, http.StatusOK, code, body)
		var s ProfitSummary
		require.NoError(t, json.Unmarshal([]byte(body), &s))
		return s
	}

	s := report()
	assert.False(t, s.Tencent.Configured, "not configured")
	assert.Empty(t, s.Tencent.Error)
	assert.Zero(t, s.UsedUSD)

	code, body := call(http.MethodPut, "/api/profit/tencent-remote", `{"base_url":"ftp://x"}`)
	assert.Equal(t, http.StatusBadRequest, code, body)
	code, body = call(http.MethodPut, "/api/profit/tencent-remote", `{"base_url":"`+dev.URL+`/","api_key":"tencent-test-key"}`)
	require.Equal(t, http.StatusOK, code, body)
	assert.NotContains(t, body, "tencent-test-key")
	assert.JSONEq(t, `{"base_url":"`+dev.URL+`","api_key_set":true,"configured":true}`, body)
	assert.NotContains(t, supplierConfigGet(cfgTencentRemoteAPIKey), "tencent-test-key", "stored encrypted")

	s = report()
	tc := s.Tencent
	require.True(t, tc.Configured)
	require.Empty(t, tc.Error)
	// 296 RMB at 7; cost: 1002's 130 RMB at 7 ÷ 7; gross revenue: zhipu 170
	// RMB × 0.8, less dev's default 10.5% loss.
	assert.InDelta(t, 296.0/7, tc.UsedUSD, 1e-3)
	assert.InDelta(t, 130.0/7, tc.CostUSD, 1e-3)
	assert.Equal(t, 0.105, tc.LossRate)
	assert.InDelta(t, 170.0*0.8/7, tc.GrossRevenueUSD, 1e-3)
	assert.InDelta(t, 170.0*0.8/7*0.105, tc.LossUSD, 1e-3)
	assert.InDelta(t, 170.0*0.8/7*0.895, tc.RevenueUSD, 1e-3)
	assert.Len(t, tc.ByChannel, 3)
	assert.Len(t, tc.ByAccount, 5)
	assert.Len(t, tc.MissingCost, 4)
	// The rest of the report is empty, so the totals are 腾讯一站's.
	assert.InDelta(t, tc.UsedUSD, s.UsedUSD, 1e-3)
	assert.InDelta(t, tc.CostUSD, s.CostUSD, 1e-3)
	assert.InDelta(t, tc.RevenueUSD, s.RevenueUSD, 1e-3)
	days := map[string]ProfitDaily{}
	for _, d := range s.Daily {
		days[d.Date] = d
	}
	assert.InDelta(t, 100.0/7, days["2026-10-15"].UsedUSD, 1e-3)
	assert.InDelta(t, 80.0/7*0.895, days["2026-10-15"].RevenueUSD, 1e-3)
	require.Len(t, s.ByTag, 1)
	assert.Equal(t, []any{"腾讯一站", "tencent", 5}, []any{s.ByTag[0].Tag, s.ByTag[0].Source, s.ByTag[0].KeyCount})
	code, body = call(http.MethodGet, "/api/profit/tencent-remote", "")
	require.Equal(t, http.StatusOK, code)
	assert.NotContains(t, body, "tencent-test-key")

	// A wrong key: dev refuses, the report answers with the error.
	code, _ = call(http.MethodPut, "/api/profit/tencent-remote", `{"api_key":"wrong"}`)
	require.Equal(t, http.StatusOK, code)
	s = report()
	assert.Contains(t, s.Tencent.Error, "HTTP 401")
	assert.Zero(t, s.UsedUSD)
	assert.Empty(t, s.ByTag)

	// A slow dev times out.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer slow.Close()
	prevTimeout := tencentRemoteTimeout
	tencentRemoteTimeout = 100 * time.Millisecond
	t.Cleanup(func() { tencentRemoteTimeout = prevTimeout })
	code, _ = call(http.MethodPut, "/api/profit/tencent-remote", `{"base_url":"`+slow.URL+`"}`)
	require.Equal(t, http.StatusOK, code)
	s = report()
	assert.Contains(t, s.Tencent.Error, "超时")
	assert.Zero(t, s.UsedUSD)

	// Clearing the key turns the section off.
	code, body = call(http.MethodPut, "/api/profit/tencent-remote", `{"clear_api_key":true}`)
	require.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, `"api_key_set":false`)
	assert.False(t, report().Tencent.Configured)
}
