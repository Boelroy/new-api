package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
	"golang.org/x/crypto/bcrypt"
)

// tencentOctoberSources are the October 2026 statement's CC Max and zhipu
// source amounts (the 长河理想公司10月对账单 attachment): CC Max RMB per
// model, zhipu RMB per 账号 1 account × model.
func tencentOctoberSources() []tencentSourceRow {
	rows := []tencentSourceRow{}
	for model, rmb := range map[string]float64{"claude-fable-5": 6964.29, "claude-fable-5-1": 15406.62, "claude-haiku-5-5": 0.38,
		"claude-opus-4-8": 2216.95, "claude-opus-5": 964998.37, "claude-opus-5-5": 742015.34} {
		rows = append(rows, tencentSourceRow{Platform: tencentPlatformCCMax, Vendor: tencentCCMaxVendor, Model: model, Cost: rmb})
	}
	for _, z := range []struct {
		account, key, model string
		rmb                 float64
	}{
		{"250546", "sk-nu****00002", "glm-5.3", 91409.57}, {"250546", "sk-nu****00002", "glm-5.3-flash", 19434.25},
		{"254537", "sk-nu****00001", "glm-5.2", 238.42}, {"254537", "sk-nu****00001", "glm-5.3", 83581.91},
		{"254537", "sk-nu****00001", "glm-5.3-flash", 17669.78},
	} {
		rows = append(rows, tencentSourceRow{Platform: tencentPlatformThirdParty, Vendor: "zhipu", Model: z.model, Account: z.account, Key: z.key, Cost: z.rmb})
	}
	return rows
}

// Golden: the October 2026 CC Max and zhipu amounts with October's
// parameters give the invoice amounts of the statement settled with Tencent;
// CC Max is one row; lines keep full precision; 账号 2 rows stay apart from
// 账号 1's but share the vendor's pricing and summary row.
func TestTencentStatementGolden(t *testing.T) {
	month := time.Date(2026, 10, 1, 0, 0, 0, 0, billingExportZone)
	lines, summary, warnings := buildTencentStatement(tencentOctoberSources(), tencentDefaultMonthConfig(), month)
	assert.Empty(t, warnings)
	got := map[string]float64{}
	for _, s := range summary {
		got[s.Vendor] = s.InvoiceRMB
	}
	assert.Equal(t, map[string]float64{"ConfluxCC": 802405.10, "zhipu": 159250.45}, got)
	assert.Equal(t, 961655.55, tencentInvoiceTotal(summary))
	assert.Equal(t, []string{"ConfluxCC", "zhipu"}, []string{summary[0].Vendor, summary[1].Vendor})

	require.Len(t, lines, 6)
	cc := lines[0]
	assert.Equal(t, tencentLine{
		LineKey:  "2026-10|ccmax|ConfluxCC||claude-fable-5, claude-fable-5-1, claude-haiku-5-5, claude-opus-4-8, claude-opus-5, claude-opus-5-5",
		Platform: tencentPlatformCCMax, Pricing: tencentPricingCCMax, Supplier: "长河理想", BillMonth: 10, Vendor: "ConfluxCC",
		Model:     "claude-fable-5, claude-fable-5-1, claude-haiku-5-5, claude-opus-4-8, claude-opus-5, claude-opus-5-5",
		AccountID: "全部CCMax账户", Official: cc.Official, TaxRate: "含税", Discount: 0.5, Tencent: cc.Official / 7.2 * 0.5,
		RefFxRate: 6.6728, InvoiceRMB: cc.Official / 7.2 * 0.5 * 6.6728, BillName: "长河理想公司10月对账单_CCMax官方日明细.csv", Source: "ccmax",
	}, cc)
	assert.InDelta(t, 1731601.95, cc.Official, 1e-6)
	zhipu := lines[1]
	assert.Equal(t, []any{"zhipu", "glm-5.3", "250546", "sk-nu****00002", "不另加税费", 0.75, 1.0, 91409.57 * 0.75, "长河理想公司10月对账单_zhipu原始账单.xlsx", "账号 1"},
		[]any{zhipu.Vendor, zhipu.Model, zhipu.AccountID, zhipu.Key, zhipu.TaxRate, zhipu.Discount, zhipu.RefFxRate, zhipu.InvoiceRMB, zhipu.BillName, zhipu.Source})

	// 账号 2's rows follow 账号 1's, even for the same account id and model.
	rows := append(tencentOctoberSources(), tencentSourceRow{Platform: tencentPlatformSupplier2, Vendor: "zhipu", Model: "glm-5.3", Account: "250546", Key: "sk-xx****99999", Cost: 100})
	lines, summary, _ = buildTencentStatement(rows, tencentDefaultMonthConfig(), month)
	require.Len(t, lines, 7)
	last := lines[6]
	assert.Equal(t, []any{tencentPlatformSupplier2, "账号 2", "250546", "sk-xx****99999", tencentPricingRMB, 75.0},
		[]any{last.Platform, last.Source, last.AccountID, last.Key, last.Pricing, last.InvoiceRMB})
	assert.Equal(t, 159325.45, summary[1].InvoiceRMB)

	// A vendor without an agreed discount is priced at 100% with a warning.
	cfg := tencentDefaultMonthConfig()
	cfg.Vendors[3].Discount = nil // zhipu
	rows = append(tencentOctoberSources(), tencentSourceRow{Platform: tencentPlatformSupplier2, Vendor: "minimax", Model: "abab", Account: "9", Cost: 10})
	lines, summary, warnings = buildTencentStatement(rows, cfg, month)
	assert.Equal(t, []string{"厂商 minimax 未配置折扣，暂按 100% 计算，请在账单参数里补上", "厂商 zhipu 未配置折扣，暂按 100% 计算，请在账单参数里补上"}, warnings)
	i := slices.IndexFunc(summary, func(s tencentSummaryRow) bool { return s.Vendor == "minimax" })
	require.GreaterOrEqual(t, i, 0)
	assert.Equal(t, []any{tencentPricingRMB, 10.0, "不另加税费"}, []any{summary[i].Pricing, summary[i].InvoiceRMB,
		lines[slices.IndexFunc(lines, func(l tencentLine) bool { return l.Vendor == "minimax" })].TaxRate})
}

func TestTencentRound(t *testing.T) {
	cases := []struct {
		in   float64
		want float64
	}{
		{1.005, 1.01},
		{2.675, 2.68},
		{-1.005, -1.01},
		{0.9 * 7.25, 6.53},
		{1.004, 1},
		{0, 0},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, tencentRound(tc.in, 2), "round(%v)", tc.in)
	}
}

// Column F shows a portal key's first and last five characters.
func TestTencentMaskKey(t *testing.T) {
	assert.Equal(t, "sk-nu****00002", tencentMaskKey("sk-nuXXXXXXXXXXXXXX00002"))
	assert.Equal(t, "ab****gh", tencentMaskKey(" abcdefgh "))
	assert.Equal(t, "", tencentMaskKey(""))
}

// Months are Beijing calendar months whatever the server's zone.
func TestTencentMonthRange(t *testing.T) {
	start, end, err := tencentMonthRange("2026-10")
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 9, 30, 16, 0, 0, 0, time.UTC).Unix(), start.Unix())
	assert.Equal(t, time.Date(2026, 10, 31, 16, 0, 0, 0, time.UTC).Unix(), end.Unix())
	start, end, err = tencentMonthRange("2026-12")
	require.NoError(t, err)
	assert.Equal(t, "2027-01-01", end.Format("2006-01-02"))
	assert.Equal(t, 12, int(start.Month()))
	for _, bad := range []string{"", "2026-13", "2026/10", "202610"} {
		_, _, err := tencentMonthRange(bad)
		assert.Error(t, err, bad)
	}
}

// /api/tencent/* answers super admins only; a bad month proves the request
// reached the handler without touching the database.
func TestTencentRoutesSuperAdminOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	api := r.Group("/api", func(c *gin.Context) {
		role, _ := strconv.Atoi(c.GetHeader("X-Test-Role"))
		c.Set("role", role)
	})
	registerTencentRoutes(api)
	cases := []struct {
		role int
		want int
	}{
		{minSupplierRole, http.StatusForbidden},
		{minSupplierCCMaxRole, http.StatusForbidden},
		{minCCMaxManagerRole, http.StatusForbidden},
		{minAdminRole, http.StatusForbidden},
		{minSuperAdminRole, http.StatusBadRequest},
	}
	for _, tc := range cases {
		for _, path := range []string{"/api/tencent/statement?month=bad", "/api/tencent/statements/bad", "/api/tencent/config?month=bad"} {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("X-Test-Role", strconv.Itoa(tc.role))
			r.ServeHTTP(w, req)
			assert.Equal(t, tc.want, w.Code, "role %d %s", tc.role, path)
		}
	}
}

// tencentTestDB creates a throwaway database next to the one named by
// REPORT_SERVICE_TEST_DATABASE_URL, points the package db at it with the
// report-service tables the statement reads, and drops it afterwards.
func tencentTestDB(t *testing.T) {
	dsn := os.Getenv("REPORT_SERVICE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("REPORT_SERVICE_TEST_DATABASE_URL not set")
	}
	admin, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	name := fmt.Sprintf("rs_tencent_test_%d", time.Now().UnixNano())
	_, err = admin.Exec(`CREATE DATABASE ` + name)
	require.NoError(t, err)
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	u.Path = "/" + name
	test, err := sql.Open("postgres", u.String())
	require.NoError(t, err)
	prev := db
	db = test
	t.Cleanup(func() {
		db = prev
		test.Close()
		_, _ = admin.Exec(`DROP DATABASE IF EXISTS ` + name)
		admin.Close()
	})
	// V1 tables live inline in main(); these copies carry the columns read.
	for _, ddl := range []string{
		`CREATE TABLE rs_auth_user (id BIGSERIAL PRIMARY KEY, username TEXT NOT NULL UNIQUE, password_hash TEXT NOT NULL DEFAULT '',
		   role INT NOT NULL DEFAULT 1, studio TEXT NOT NULL DEFAULT '', created_at BIGINT NOT NULL DEFAULT 0, updated_at BIGINT NOT NULL DEFAULT 0,
		   status INT NOT NULL DEFAULT 1, disabled_at BIGINT NOT NULL DEFAULT 0)`,
		`CREATE TABLE rs_login_attempt (id BIGSERIAL PRIMARY KEY, username TEXT NOT NULL, ip TEXT NOT NULL, succeeded BOOLEAN NOT NULL, attempted_at BIGINT NOT NULL)`,
		`CREATE TABLE report_config (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at BIGINT NOT NULL)`,
		`CREATE TABLE remote_newapi_profile (id BIGSERIAL PRIMARY KEY, name TEXT NOT NULL DEFAULT '', host TEXT NOT NULL DEFAULT '',
		   user_id BIGINT NOT NULL DEFAULT 0, access_token_enc TEXT NOT NULL DEFAULT '', proxy TEXT NOT NULL DEFAULT '',
		   api_mode TEXT NOT NULL DEFAULT 'admin', sched_proxy TEXT NOT NULL DEFAULT '', sched_token TEXT NOT NULL DEFAULT '',
		   sched_user_id BIGINT NOT NULL DEFAULT 0)`,
		`CREATE TABLE remote_channel_snapshot (profile_id BIGINT NOT NULL, remote_channel_id BIGINT NOT NULL, captured_at BIGINT NOT NULL,
		   used_quota BIGINT NOT NULL, status INT NOT NULL, PRIMARY KEY (profile_id, remote_channel_id, captured_at))`,
		`CREATE TABLE remote_channel_current (profile_id BIGINT NOT NULL, remote_channel_id BIGINT NOT NULL, name TEXT NOT NULL DEFAULT '',
		   type INT NOT NULL DEFAULT 0, models TEXT NOT NULL DEFAULT '', updated_at BIGINT NOT NULL DEFAULT 0, PRIMARY KEY (profile_id, remote_channel_id))`,
	} {
		_, err := db.Exec(ddl)
		require.NoError(t, err)
	}
}

// Startup applies the schema on every boot; a second run must be a no-op.
func TestTencentSchemaIdempotent(t *testing.T) {
	tencentTestDB(t)
	for range 2 {
		for _, ddl := range append(append([]string{}, v2SchemaStatements...), tencentSchemaStatements...) {
			_, err := db.Exec(ddl)
			require.NoError(t, err, "%.80s", ddl)
		}
	}
}

// tencentPortal stubs the portal's WEB roster and bill/query for both logins:
// the 账号 1 session's token sees roster / bill, the 账号 2 session's sees
// roster2 / bill2. Bill rows are filtered by the requested ids and days like
// the portal does, and every bill query is recorded per login.
type tencentPortal struct {
	roster, roster2   []map[string]any
	bill, bill2       []map[string]any
	queries, queries2 []url.Values
}

const tencentPortalToken2 = "stub-token-2"

func newTencentPortal(t *testing.T, roster, bill []map[string]any) *tencentPortal {
	p := &tencentPortal{roster: roster, bill: bill}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		second := r.Header.Get("Authorization") == "Bearer "+tencentPortalToken2
		roster, bill, queries := p.roster, p.bill, &p.queries
		if second {
			roster, bill, queries = p.roster2, p.bill2, &p.queries2
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/supplier-account/api/supplier/accounts":
			_ = json.NewEncoder(w).Encode(map[string]any{"list": roster})
		case "/supplier-account/api/bill/query":
			q := r.URL.Query()
			*queries = append(*queries, q)
			ids := strings.Split(q.Get("account_ids"), ",")
			from, to := q.Get("start_ds"), q.Get("end_ds")
			list := []map[string]any{}
			for _, b := range bill {
				ds := strings.ReplaceAll(b["ds_text"].(string), "-", "")
				if slices.Contains(ids, fmt.Sprint(b["account_id"])) && ds >= from && ds <= to {
					list = append(list, b)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"list": list})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	prevURL, prevUser, prevPass, prevNow := supplierAccountBaseURL, supplierAccountUsername, supplierAccountPassword, tencentNow
	supplierAccountBaseURL, supplierAccountUsername, supplierAccountPassword = srv.URL, "portal-user", "portal-pass"
	tencentNow = func() time.Time { return time.Date(2026, 11, 19, 12, 0, 0, 0, billingExportZone) }
	for s, token := range map[*portalWebSession]string{supplierWeb: "stub-token", supplier2Web: tencentPortalToken2} {
		s.mu.Lock()
		s.token, s.expiry = token, time.Now().Add(time.Hour)
		s.mu.Unlock()
	}
	t.Cleanup(func() {
		supplierAccountBaseURL, supplierAccountUsername, supplierAccountPassword, tencentNow = prevURL, prevUser, prevPass, prevNow
		supplierWeb.invalidate()
		supplier2Web.invalidate()
	})
	return p
}

// tencentSeedOctober loads the schema, a stub portal with both logins
// configured, and synthetic October 2026 cost of every platform, with cost a
// day before and after the Beijing month.
func tencentSeedOctober(t *testing.T) *tencentPortal {
	tencentTestDB(t)
	for _, ddl := range append(append([]string{}, v2SchemaStatements...), tencentSchemaStatements...) {
		_, err := db.Exec(ddl)
		require.NoError(t, err)
	}
	portal := newTencentPortal(t, []map[string]any{
		{"id": 1001, "provider": "anthropic", "account_alias": "anthropic-A-1", "api_key": "sk-ant-api03-xxxxtegAA", "model": "claude-opus-4-1"},
		{"id": 1002, "provider": "zhipu", "account_alias": "zhipu-1", "api_key": "sk-nuXXXXXXXXXXXX00002", "model": "glm-5.3-flash,glm-5.3"},
		{"id": 1003, "provider": "claude", "account_alias": "cc", "api_key": "x"},
		{"id": 1004, "provider": "zhipu", "account_alias": "zhipu-idle", "api_key": "zzzzzzzzz"},
	}, []map[string]any{
		{"account_id": 1001, "ds_text": "2026-09-30", "model": "claude-opus-4-1", "cost": 1000.0},
		{"account_id": 1001, "ds_text": "2026-10-01", "model": "claude-sonnet-4-5", "cost": 50.0},
		{"account_id": 1001, "ds_text": "2026-10-31", "model": "claude-opus-4-1", "cost": 27.0},
		{"account_id": 1001, "ds_text": "2026-11-01", "model": "claude-opus-4-1", "cost": 500.0},
		{"account_id": 1002, "ds_text": "2026-10-15", "model": "glm-5.3", "cost": 100.0},
		{"account_id": 1002, "ds_text": "2026-10-16", "model_name": "glm-5.3", "cost": 20.0},
		{"account_id": 1002, "ds_text": "2026-10-20", "cost": 10.0}, // no model: the account's first
		{"account_id": 1003, "ds_text": "2026-10-15", "model": "claude-opus-4-1", "cost": 999.0},
	})
	portal.roster2 = []map[string]any{
		{"id": 5001, "provider": "zhipu", "account_alias": "zhipu-2", "api_key": "sk-z2XXXXXXXXXXXX55555", "model": "glm-5.3"},
		{"id": 5002, "provider": "claude", "account_alias": "cc-2", "api_key": "y"},
	}
	portal.bill2 = []map[string]any{
		{"account_id": 5001, "ds_text": "2026-10-10", "model": "glm-5.3", "cost": 40.0},
		{"account_id": 5001, "ds_text": "2026-11-01", "model": "glm-5.3", "cost": 400.0},
		{"account_id": 5002, "ds_text": "2026-10-10", "model": "claude-opus-4-1", "cost": 888.0},
	}
	require.NoError(t, supplierConfigSet(cfgSupplier2Username, "portal-user-2"))
	require.NoError(t, supplierConfigSet(cfgSupplier2Password, "portal-pass-2"))
	bj := func(y int, m time.Month, d, h int) int64 {
		return time.Date(y, m, d, h, 0, 0, 0, billingExportZone).Unix()
	}
	for _, s := range []string{
		// The record log is not a statement source.
		fmt.Sprintf(`INSERT INTO rs_supplier_record_log_hourly (platform, account_id, model, hour, cost) VALUES ('2.0', 501, 'gpt-5', %d, 9999e6)`, bj(2026, 10, 15, 12)),
		// Two CC Max accounts of different suppliers: one ConfluxCC row.
		fmt.Sprintf(`INSERT INTO rs_ccmax_account (uploaded_by, remote_account_id, alias, account, created_at) VALUES
		   (2, 2001, 'cc-alias', 'cc@example.com', %d), (5, 2002, 'cc-2', 'cc2@example.com', %d)`, bj(2026, 10, 23, 9), bj(2026, 10, 25, 9)),
		`INSERT INTO rs_ccmax_daily_bill (remote_account_id, ds, cost_micro, updated_at) VALUES
		   (2001, '2026-09-30', 100000000, 0), (2001, '2026-10-01', 35000000, 0), (2001, '2026-10-31', 7000000, 0), (2001, '2026-11-01', 9000000, 0),
		   (2002, '2026-10-12', 7000000, 0)`,
		// 2001's 10-31 bill has no models: it counts as the fallback model.
		`INSERT INTO rs_ccmax_daily_bill_model (remote_account_id, ds, model, cost_micro, updated_at) VALUES
		   (2001, '2026-10-01', 'claude-opus-4-1', 20000000, 0), (2001, '2026-10-01', 'claude-sonnet-4-5', 15000000, 0),
		   (2002, '2026-10-12', 'claude-haiku-4-5', 7000000, 0), (2002, '2026-10-12', 'claude-opus-4-1', 0, 0)`,
		// New API Proxy is retired: its channels are not billed any more.
		`CREATE TABLE proxy_channel_ownership (remote_channel_id BIGINT PRIMARY KEY, user_id BIGINT NOT NULL, created_at BIGINT NOT NULL)`,
		`INSERT INTO proxy_channel_ownership VALUES (3001, 3, 0)`,
	} {
		_, err := db.Exec(s)
		require.NoError(t, err, "%.80s", s)
	}
	return portal
}

// The sources for exactly the Beijing month: one ConfluxCC row for every CC
// Max account, then 账号 1 and 账号 2 per account × model from each login's
// portal bill of its non-claude roster; nothing from New API Proxy.
func TestTencentLoadSources(t *testing.T) {
	portal := tencentSeedOctober(t)
	start, end, err := tencentMonthRange("2026-10")
	require.NoError(t, err)
	meta, lines, summary, warnings, err := tencentLiveStatement(start, end)
	require.NoError(t, err)
	assert.Equal(t, []string{"厂商 anthropic 未配置折扣，暂按 100% 计算，请在账单参数里补上"}, warnings)
	assert.Equal(t, tencentDefaultMonthConfig(), meta.Config)
	assert.Equal(t, time.Date(2026, 10, 23, 9, 0, 0, 0, billingExportZone).Unix(), meta.CCMaxFirstAccount)
	require.Len(t, portal.queries, 1)
	assert.Equal(t, "1001,1002,1004", portal.queries[0].Get("account_ids"), "claude accounts are CC Max's")
	require.Len(t, portal.queries2, 1)
	assert.Equal(t, "5001", portal.queries2[0].Get("account_ids"))

	type row struct {
		Source, C, D, E, F, H string
		G, L                  float64
	}
	got := []row{}
	for _, l := range lines {
		assert.Equal(t, "长河理想", l.Supplier)
		assert.Equal(t, 10, l.BillMonth)
		got = append(got, row{l.Source, l.Vendor, l.Model, l.AccountID, l.Key, l.TaxRate, tencentRound(l.Official, 6), tencentRound(l.InvoiceRMB, 6)})
	}
	assert.Equal(t, []row{
		{"ccmax", "ConfluxCC", "Claude（CC Max 订阅）, claude-haiku-4-5, claude-opus-4-1, claude-sonnet-4-5", "全部CCMax账户", "", "含税",
			49, tencentRound(49/7.2*0.5*6.6728, 6)},
		{"账号 1", "anthropic", "claude-opus-4-1", "1001", "sk-an****tegAA", "不另加税费", 27, 27},
		{"账号 1", "anthropic", "claude-sonnet-4-5", "1001", "sk-an****tegAA", "不另加税费", 50, 50},
		{"账号 1", "zhipu", "glm-5.3", "1002", "sk-nu****00002", "不另加税费", 120, 90},
		{"账号 1", "zhipu", "glm-5.3-flash", "1002", "sk-nu****00002", "不另加税费", 10, 7.5},
		{"账号 2", "zhipu", "glm-5.3", "5001", "sk-z2****55555", "不另加税费", 40, 30},
	}, got)
	invoice := map[string]float64{}
	for _, s := range summary {
		invoice[s.Vendor] = s.InvoiceRMB
	}
	assert.Equal(t, map[string]float64{"ConfluxCC": 22.71, "anthropic": 77, "zhipu": 127.5}, invoice)
	assert.Equal(t, 227.21, tencentInvoiceTotal(summary))

	// The current month's bill runs to today; months beyond the portal's
	// retention say so.
	portal.queries = nil
	start, end, err = tencentMonthRange("2026-11")
	require.NoError(t, err)
	_, _, err = loadTencentPortalRows(tencentPlatformThirdParty, supplierWeb, start, end, tencentNow())
	require.NoError(t, err)
	assert.Equal(t, "20261119", portal.queries[0].Get("end_ds"))
	start, end, err = tencentMonthRange("2026-08")
	require.NoError(t, err)
	_, warnings, err = loadTencentPortalRows(tencentPlatformSupplier2, supplier2Web, start, end, tencentNow())
	require.NoError(t, err)
	assert.Equal(t, []string{"账号 2：门户只保留近 90 天账单，2026-08-21 之前的日期没有数据"}, warnings)

	// Without the 账号 2 login the statement still answers, with 账号 1 and
	// CC Max, and says 账号 2 is not billed.
	require.NoError(t, supplierConfigSet(cfgSupplier2Password, ""))
	code, body := tencentDo(t, tencentTestRouter(), http.MethodGet, "/api/tencent/statement?month=2026-10&live=1")
	require.Equal(t, http.StatusOK, code, body)
	assert.Contains(t, body["warnings"], "账号 2：门户 WEB 登录未配置（账号上号 → 账号 2 设置用户名和密码），账号 2 未出账")
	sources := map[string]int{}
	for _, l := range body["lines"].([]any) {
		sources[l.(map[string]any)["source"].(string)]++
	}
	assert.Equal(t, map[string]int{"ccmax": 1, "账号 1": 4}, sources)
	assert.Equal(t, 197.21, body["total_invoice_rmb"])
}

// A month uses its own config, else the latest earlier month's, else the
// built-in October one; the API validates a config before storing it and
// the statement warns when the BOC rate is not from the next month's 1st.
func TestTencentMonthConfig(t *testing.T) {
	tencentTestDB(t)
	for _, ddl := range append(append([]string{}, v2SchemaStatements...), tencentSchemaStatements...) {
		_, err := db.Exec(ddl)
		require.NoError(t, err)
	}
	r := tencentTestRouter()
	put := func(body string) (int, string) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/api/tencent/config", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	_, got := tencentDo(t, r, http.MethodGet, "/api/tencent/config?month=2026-10")
	assert.Equal(t, "default", got["from"])
	assert.Equal(t, "2026-11-01", got["default_rate_date"])

	nov := tencentDefaultMonthConfig()
	nov.BOCRate, nov.BOCRateDate = 7.1, "2026-12-01"
	nov.Vendors = append(nov.Vendors, tencentVendorConfig{Vendor: "minimax", Pricing: tencentPricingRMB, TaxText: "不另加税费"})
	raw, _ := json.Marshal(map[string]any{"month": "2026-11", "config": nov})
	code, body := put(string(raw))
	require.Equal(t, http.StatusOK, code, body)
	_, got = tencentDo(t, r, http.MethodGet, "/api/tencent/config?month=2027-01")
	assert.Equal(t, "inherit", got["from"])
	assert.Equal(t, "2026-11", got["inherited"])
	assert.Equal(t, 7.1, got["config"].(map[string]any)["boc_rate"])
	cfg, from, _, err := loadTencentMonthConfig(time.Date(2026, 11, 1, 0, 0, 0, 0, billingExportZone))
	require.NoError(t, err)
	assert.Equal(t, "month", from)
	assert.Equal(t, nov, cfg)

	for _, bad := range []string{
		`{"month":"2026-11","config":{"company":"","boc_rate":7,"boc_rate_date":"2026-12-01","ccmax_divisor":7.2}}`,
		`{"month":"2026-11","config":{"company":"X","boc_rate":0,"boc_rate_date":"2026-12-01","ccmax_divisor":7.2}}`,
		`{"month":"2026-11","config":{"company":"X","boc_rate":7,"boc_rate_date":"12/01","ccmax_divisor":7.2}}`,
		`{"month":"2026-11","config":{"company":"X","boc_rate":7,"boc_rate_date":"2026-12-01","ccmax_divisor":7.2,"vendors":[{"vendor":"a","pricing":"eur"}]}}`,
		`{"month":"2026-11","config":{"company":"X","boc_rate":7,"boc_rate_date":"2026-12-01","ccmax_divisor":7.2,"vendors":[{"vendor":"a","pricing":"rmb","discount":1.5}]}}`,
		`{"month":"2026-11","config":{"company":"X","boc_rate":7,"boc_rate_date":"2026-12-01","ccmax_divisor":7.2,"vendors":[{"vendor":"a","pricing":"rmb"},{"vendor":"a","pricing":"rmb"}]}}`,
	} {
		code, _ := put(bad)
		assert.Equal(t, http.StatusBadRequest, code, bad)
	}

	// January inherits November's rate date: the preview says so.
	start, end, err := tencentMonthRange("2027-01")
	require.NoError(t, err)
	_, _, _, warnings, err := tencentLiveStatement(start, end)
	require.NoError(t, err)
	assert.Contains(t, warnings, "中行汇率取价日期为 2026-12-01（沿用 2026-11 的配置），结算月次月 1 日为 2027-02-01，请核对汇率")
}

func tencentTestRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerTencentRoutes(r.Group("/api", func(c *gin.Context) { c.Set("role", minSuperAdminRole) }))
	return r
}

func tencentDo(t *testing.T, r *gin.Engine, method, path string) (int, map[string]any) {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	var body map[string]any
	if strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	}
	return w.Code, body
}

func tencentSnapshotTotal(t *testing.T, r *gin.Engine) (string, float64) {
	code, body := tencentDo(t, r, http.MethodGet, "/api/tencent/statements/2026-10")
	require.Equal(t, http.StatusOK, code, body)
	return body["statement"].(map[string]any)["status"].(string), body["total_invoice_rmb"].(float64)
}

// 生成 → draft follows the source data on 重新生成 → 确认 freezes it: later
// source and config changes do not reach it and regenerating is refused.
func TestTencentSnapshotLifecycle(t *testing.T) {
	portal := tencentSeedOctober(t)
	r := tencentTestRouter()

	code, _ := tencentDo(t, r, http.MethodPost, "/api/tencent/statements/2026-10/regenerate")
	assert.Equal(t, http.StatusNotFound, code, "regenerate before generate")
	code, _ = tencentDo(t, r, http.MethodPost, "/api/tencent/statements/2026-10/generate")
	require.Equal(t, http.StatusOK, code)
	status, total := tencentSnapshotTotal(t, r)
	assert.Equal(t, tencentStatementDraft, status)
	assert.Equal(t, 227.21, total)
	code, _ = tencentDo(t, r, http.MethodPost, "/api/tencent/statements/2026-10/generate")
	assert.Equal(t, http.StatusConflict, code, "generate twice")

	portal.bill = append(portal.bill, map[string]any{"account_id": 1002, "ds_text": "2026-10-20", "model": "glm-5.3", "cost": 100.0}) // +75 at 0.75
	_, total = tencentSnapshotTotal(t, r)
	assert.Equal(t, 227.21, total, "a draft only changes when regenerated")
	code, _ = tencentDo(t, r, http.MethodPost, "/api/tencent/statements/2026-10/regenerate")
	require.Equal(t, http.StatusOK, code)
	_, total = tencentSnapshotTotal(t, r)
	assert.Equal(t, 302.21, total)

	code, _ = tencentDo(t, r, http.MethodPost, "/api/tencent/statements/2026-10/confirm")
	require.Equal(t, http.StatusOK, code)
	code, _ = tencentDo(t, r, http.MethodPost, "/api/tencent/statements/2026-10/confirm")
	assert.Equal(t, http.StatusConflict, code, "confirm twice")

	portal.bill = append(portal.bill, map[string]any{"account_id": 1002, "ds_text": "2026-10-21", "cost": 700.0})
	cfg := tencentDefaultMonthConfig()
	cfg.BOCRate = 7.5
	raw, _ := json.Marshal(cfg)
	_, err := db.Exec(`INSERT INTO rs_tencent_month_config (month, config, updated_at) VALUES ('2026-10', $1, 0)`, string(raw))
	require.NoError(t, err)
	code, body := tencentDo(t, r, http.MethodPost, "/api/tencent/statements/2026-10/regenerate")
	assert.Equal(t, http.StatusConflict, code, body)
	status, total = tencentSnapshotTotal(t, r)
	assert.Equal(t, tencentStatementConfirmed, status)
	assert.Equal(t, 302.21, total, "a confirmed month ignores later source and config changes")

	// Exports read the snapshot and its config: the whole statement or one
	// vendor.
	for path, rows := range map[string]int{
		"/api/tencent/statements/2026-10/export":              7,
		"/api/tencent/statements/2026-10/export?vendor=zhipu": 4,
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, w.Code, path)
		f, err := excelize.OpenReader(bytes.NewReader(w.Body.Bytes()))
		require.NoError(t, err)
		got, err := f.GetRows(tencentLinesSheet)
		require.NoError(t, err)
		assert.Len(t, got, rows, path) // header + lines
		f.Close()
	}
	code, _ = tencentDo(t, r, http.MethodGet, "/api/tencent/statements/2026-10/export?vendor=nobody")
	assert.Equal(t, http.StatusNotFound, code)

	// A month confirmed while New API Proxy was billed keeps its proxy line,
	// priced and noted as it was.
	cfgJSON, _ := json.Marshal(tencentStatementMeta{Month: "2026-09", Config: tencentDefaultMonthConfig()})
	_, err = db.Exec(`INSERT INTO rs_tencent_statement (month, status, fx_rate, ref_fx_rate, params, generated_at, confirmed_at)
		VALUES ('2026-09', 'confirmed', 7.2, 6.6728, $1, 1, 2)`, string(cfgJSON))
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO rs_tencent_statement_line (month, seq, line_key, platform, pricing, user_id, supplier, bill_month, vendor, model,
		  account_id, official_usd, tax_rate, discount, tencent_usd, ref_fx_rate, invoice_rmb, source)
		VALUES ('2026-09', 0, 'k', 'proxy', 'usd', 0, '长河理想', 9, 'azure-openai', 'gpt-5', '渠道 1', 10, '含票', 0.73, 7.3, 6.6728, 48.71144, 'newapi proxy')`)
	require.NoError(t, err)
	code, body = tencentDo(t, r, http.MethodGet, "/api/tencent/statements/2026-09")
	require.Equal(t, http.StatusOK, code, body)
	line := body["lines"].([]any)[0].(map[string]any)
	assert.Equal(t, []any{"proxy", "newapi proxy", 48.71144}, []any{line["platform"], line["source"], line["invoice_rmb"]})
	assert.Equal(t, "newapi proxy；原金额USD，已应用约定折扣", body["summary"].([]any)[0].(map[string]any)["note"])
	assert.Equal(t, 48.71, body["total_invoice_rmb"])
}

// The October export is laid out like the statement settled with Tencent:
// sheet order, headers word for word, the parameter block (the discounts of
// the vendors on the statement), number formats, and formulas (I/K referring
// to the parameters, J/L, SUMIFS and the total) that evaluate to the golden
// amounts.
func TestTencentStatementWorkbook(t *testing.T) {
	month := time.Date(2026, 10, 1, 0, 0, 0, 0, billingExportZone)
	lines, _, _ := buildTencentStatement(tencentOctoberSources(), tencentDefaultMonthConfig(), month)
	meta := tencentStatementMeta{Month: "2026-10", Config: tencentDefaultMonthConfig(),
		CCMaxFirstAccount: time.Date(2026, 10, 23, 15, 0, 0, 0, billingExportZone).Unix()}
	f, err := tencentStatementWorkbook(lines, meta)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, f.Write(&buf))
	f, err = excelize.OpenReader(&buf)
	require.NoError(t, err)
	defer f.Close()

	assert.Equal(t, []string{"汇总表", "API账单"}, f.GetSheetList())
	rows, err := f.GetRows("API账单")
	require.NoError(t, err)
	assert.Equal(t, []string{"供应商名称", "账单月份", "模型厂商名称", "模型名称", "账号ID", "key", "付给官方的费用（不区分币种）", "税率",
		"对应折扣", "腾讯支付金额（不区分币种）", "参考汇率\nhttps://www.kylc.com/huilv/d-boc-usd.html", "开票金额（RMB/元）", "官方导出的账单名称"}, rows[0])
	assert.Len(t, rows, 7)
	rows, err = f.GetRows("汇总表")
	require.NoError(t, err)
	assert.Equal(t, []string{"供应商名称", "账单月份", "模型厂商名称", "付给官方的费用（不区分币种）", "开票金额（RMB/元）", "备注"}, rows[0])

	value := func(sheet, cell string) string {
		v, err := f.GetCellValue(sheet, cell)
		require.NoError(t, err)
		return v
	}
	formula := func(sheet, cell string) string {
		v, err := f.GetCellFormula(sheet, cell)
		require.NoError(t, err)
		return v
	}
	calc := func(sheet, cell string) float64 {
		v, err := f.CalcCellValue(sheet, cell, excelize.Options{RawCellValue: true})
		require.NoError(t, err, cell)
		n, err := strconv.ParseFloat(v, 64)
		require.NoError(t, err, cell)
		return n
	}
	numFmt := func(sheet, cell string) string {
		id, err := f.GetCellStyle(sheet, cell)
		require.NoError(t, err)
		st, err := f.GetStyle(id)
		require.NoError(t, err)
		if st.CustomNumFmt != nil {
			return *st.CustomNumFmt
		}
		return strconv.Itoa(st.NumFmt)
	}

	// 汇总表: vendors, total, parameters and notes where the template has them.
	for cell, want := range map[string]string{
		"A2": "长河理想", "B2": "10", "C2": "ConfluxCC", "C3": "zhipu",
		"F2": "CCMax；原RMB÷7.2×折扣×汇率，含税", "F3": "zhipu；人民币原价×折扣，不另加税费、不换汇",
		"A4": "开票金额合计", "A6": "2026-11-01 现汇卖出价", "D6": "中国银行美元现汇卖出价，人民币/1美元",
		"A7": "CCMax RMB/USD 除数", "D7": "CCMax原RMB金额 ÷ 7.2 × 折扣 × 本期汇率（含税）",
		"A8": "CCMax折扣（含税）", "D8": "计费期间：2026-10-01 00:00至2026-11-01 00:00（北京时间，结束不含）",
		"A9": "zhipu 折扣", "D9": "计算保留原精度，金额显示2位；按来源及模型厂商汇总后四舍五入到分",
		"A10": "汇率来源：https://www.kylc.com/huilv/d-boc-usd.html（2026-11-01）",
		"A11": "账单期：2026年10月1日—10月31日（北京时间）。后台原始账单单独附送。",
		"A12": "CCMax：官方账户日账单，首次账户创建于10月23日；10月1日至22日无账户",
		"A13": "原始账单作为独立附件，本工作簿包含对账汇总与API账单明细",
	} {
		assert.Equal(t, want, value("汇总表", cell), cell)
	}
	assert.Empty(t, value("汇总表", "A14"))
	summaryRows, err := f.GetRows("汇总表")
	require.NoError(t, err)
	assert.NotContains(t, fmt.Sprint(summaryRows), "Azure", "no discount of a vendor off the statement")
	for cell, want := range map[string]float64{"B6": 6.6728, "B7": 7.2, "B8": 0.5, "B9": 0.75} {
		assert.Equal(t, want, calc("汇总表", cell), cell)
	}
	assert.Equal(t, `SUMIFS('API账单'!$G$2:$G$7,'API账单'!$C$2:$C$7,C2)`, formula("汇总表", "D2"))
	assert.Equal(t, `ROUND(SUMIFS('API账单'!$L$2:$L$7,'API账单'!$C$2:$C$7,C2),2)`, formula("汇总表", "E2"))
	assert.Equal(t, `ROUND(SUM(E2:E3),2)`, formula("汇总表", "E4"))
	for cell, want := range map[string]float64{"E2": 802405.10, "E3": 159250.45, "E4": 961655.55} {
		assert.InDelta(t, want, calc("汇总表", cell), 1e-6, cell)
	}
	assert.Equal(t, tencentFmtRMB, numFmt("汇总表", "D2"))
	assert.Equal(t, tencentFmtRMB, numFmt("汇总表", "E4"))
	assert.Equal(t, "0.0000", numFmt("汇总表", "B6"))

	// API账单: the template's formula per pricing method.
	for cell, want := range map[string]string{
		"I2": `'汇总表'!$B$8`, "J2": `G2/'汇总表'!$B$7*I2`, "K2": `'汇总表'!$B$6`, "L2": "J2*K2",
		"I3": `'汇总表'!$B$9`, "J3": "G3*I3", "L3": "J3*K3",
	} {
		assert.Equal(t, want, formula("API账单", cell), cell)
	}
	assert.Equal(t, 1.0, calc("API账单", "K3"))
	assert.Equal(t, []string{"ConfluxCC", "全部CCMax账户", "含税", "长河理想公司10月对账单_CCMax官方日明细.csv"},
		[]string{value("API账单", "C2"), value("API账单", "E2"), value("API账单", "H2"), value("API账单", "M2")})
	assert.Equal(t, "sk-nu****00002", value("API账单", "F3"))
	for cell, want := range map[string]string{
		"G2": tencentFmtRMB, "J2": tencentFmtUSD, "L2": tencentFmtRMB, "I2": "0%", "K2": "0.0000", "C2": "0_ ",
		"G3": tencentFmtRMB, "J3": tencentFmtRMB,
	} {
		assert.Equal(t, want, numFmt("API账单", cell), cell)
	}
	for i, l := range lines {
		assert.InDelta(t, l.InvoiceRMB, calc("API账单", fmt.Sprintf("L%d", i+2)), 1e-6, l.LineKey)
	}
}

// V2 supplier and CC Max roles are horizontal: their V1 gates match the exact
// tier, so the V1 role must be that tier, not the nearest lower one.
func TestLegacyV1RoleForLevel(t *testing.T) {
	cases := map[int]int{
		LevelSupplier01:           minSupplierRole,
		LevelSupplier02:           minSupplierRole02,
		LevelSupplierCCMax:        minSupplierCCMaxRole,
		LevelCCMaxManager:         minCCMaxManagerRole,
		LevelSupplierGynh:         minSupplierGynhRole,
		LevelTencentViewer:        minTencentViewerRole,
		LevelSupplierMmasl:        minSupplierMmaslRole,
		LevelStudioOperator:       minStudioOperatorRole,
		LevelRemoteStudioOperator: minRemoteStudioOperatorRole,
		LevelProjectAdmin:         minProjectAdminRole,
		LevelAdmin:                minAdminRole,
		LevelSuperadmin:           minSuperAdminRole,
		LevelTester:               minTesterRole,
		LevelUser:                 minUserRole,
	}
	for level, want := range cases {
		assert.Equal(t, want, legacyV1RoleForLevel(level), "level %d", level)
	}
}

// tencentAuthRouter mounts the real login, the tencent + V2 routes and the
// platform gates exactly as main() guards /api/supplier-account, /api/keyhub
// and /api/ccmax.
func tencentAuthRouter(t *testing.T) *gin.Engine {
	gin.SetMode(gin.TestMode)
	prevSecret, prevKey := jwtSecret, reportAPIKey
	jwtSecret, reportAPIKey = []byte("tencent-test-secret"), "tencent-test-key"
	t.Cleanup(func() { jwtSecret, reportAPIKey = prevSecret, prevKey })
	r := gin.New()
	r.POST("/api/login", handleLogin)
	api := r.Group("/api", authMiddleware)
	registerTencentRoutes(api)
	ok := func(c *gin.Context) { c.Status(http.StatusOK) }
	api.GET("/supplier-account/ping", requireRoleOrSupplier(minAdminRole), ok)
	api.GET("/keyhub/ping", requireRoleOrSupplier02(minAdminRole), ok)
	api.GET("/ccmax/ping", requireRoleOrCCMaxRoles(minSuperAdminRole), ok)
	registerV2Routes(r)
	return r
}

func tencentAdminJSON(t *testing.T, r *gin.Engine, method, path, body string) (int, string) {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", "tencent-test-key")
	r.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// tencentLoginGates logs in with report-service's own /api/login and returns
// which platform gates the session passes.
func tencentLoginGates(t *testing.T, r *gin.Engine, username, password string) map[string]int {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(fmt.Sprintf(`{"username":%q,"password":%q}`, username, password)))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	cookies := w.Result().Cookies()
	require.NotEmpty(t, cookies)
	out := map[string]int{}
	for _, gate := range []string{"supplier-account", "keyhub", "ccmax"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/"+gate+"/ping", nil)
		req.AddCookie(cookies[0])
		r.ServeHTTP(w, req)
		out[gate] = w.Code
	}
	return out
}

// 统一新建用户: each platform role logs in and passes its platform's gate,
// the manager link is written, the generated password is returned once and
// never logged or listed; the retired proxy role is refused. The list counts
// each user's 账号 1, 账号 2 and CC Max accounts.
func TestTencentUserCreate(t *testing.T) {
	tencentTestDB(t)
	for _, ddl := range append(append([]string{}, v2SchemaStatements...), tencentSchemaStatements...) {
		_, err := db.Exec(ddl)
		require.NoError(t, err)
	}
	seedV2RBAC()
	r := tencentAuthRouter(t)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	type created struct {
		ID       int64  `json:"id"`
		Password string `json:"password"`
	}
	create := func(body string) (int, created) {
		code, resp := tencentAdminJSON(t, r, http.MethodPost, "/api/tencent/users", body)
		var c created
		if code == http.StatusOK {
			require.NoError(t, json.Unmarshal([]byte(resp), &c))
		}
		return code, c
	}
	code, manager := create(`{"username":"mgr1","studio":"Mgr Co","role":"ccmax_manager"}`)
	require.Equal(t, http.StatusOK, code)

	users := map[string]created{}
	for _, tc := range []struct{ username, body string }{
		{"sup1", `{"username":"sup1","studio":"Studio A","role":"supplier_01"}`},
		{"cc1", fmt.Sprintf(`{"username":"cc1","studio":"CC Co","role":"supplier_ccmax","manager_id":%d}`, manager.ID)},
	} {
		code, u := create(tc.body)
		require.Equal(t, http.StatusOK, code, tc.username)
		require.Len(t, u.Password, 20)
		users[tc.username] = u
	}
	users["mgr1"] = manager

	for name, body := range map[string]string{
		"duplicate username":        `{"username":"sup1","studio":"X","role":"supplier_01"}`,
		"studio required":           `{"username":"nostudio","studio":"  ","role":"supplier_01"}`,
		"unknown role":              `{"username":"bad1","studio":"X","role":"admin"}`,
		"KHub is not Tencent":       `{"username":"sup2","studio":"Studio B","role":"supplier_02"}`,
		"New API Proxy is retired":  `{"username":"px1","studio":"Proxy Co","role":"proxy"}`,
		"manager on non-CC Max":     fmt.Sprintf(`{"username":"bad2","studio":"X","role":"supplier_01","manager_id":%d}`, manager.ID),
		"manager must be a manager": fmt.Sprintf(`{"username":"bad3","studio":"X","role":"supplier_ccmax","manager_id":%d}`, users["sup1"].ID),
		"username charset / length": `{"username":"a b","studio":"X","role":"supplier_01"}`,
	} {
		code, _ := create(body)
		want := http.StatusBadRequest
		if name == "duplicate username" {
			want = http.StatusConflict
		}
		assert.Equal(t, want, code, name)
	}

	var memberOf int64
	require.NoError(t, db.QueryRow(`SELECT manager_id FROM rs_ccmax_manager_member WHERE member_id = $1`, users["cc1"].ID).Scan(&memberOf))
	assert.Equal(t, manager.ID, memberOf)

	forbidden, allowed := http.StatusForbidden, http.StatusOK
	for name, want := range map[string]map[string]int{
		"sup1": {"supplier-account": allowed, "keyhub": forbidden, "ccmax": forbidden},
		"cc1":  {"supplier-account": forbidden, "keyhub": forbidden, "ccmax": allowed},
		"mgr1": {"supplier-account": forbidden, "keyhub": forbidden, "ccmax": allowed},
	} {
		assert.Equal(t, want, tencentLoginGates(t, r, name, users[name].Password), name)
	}
	var hash string
	require.NoError(t, db.QueryRow(`SELECT password_hash FROM rs_auth_user WHERE username = 'sup1'`).Scan(&hash))
	assert.NoError(t, bcrypt.CompareHashAndPassword([]byte(hash), []byte(users["sup1"].Password)))

	// The V2 role is bound with the user.
	var v2Role string
	require.NoError(t, db.QueryRow(`SELECT r.name FROM rs_user_role ur JOIN rs_role r ON r.id = ur.role_id WHERE ur.user_id = $1`, users["sup1"].ID).Scan(&v2Role))
	assert.Equal(t, RoleSupplier01, v2Role)

	// The list carries per-platform counts and never a password or hash.
	_, err := db.Exec(`INSERT INTO rs_supplier_account (uploaded_by, provider, remote_account_id, created_at, updated_at) VALUES ($1, 'openai', 9001, 0, 0)`, users["sup1"].ID)
	require.NoError(t, err)
	// 账号 2 accounts are assigned on the 账号 2 page; a CC Max user may own
	// some too.
	_, err = db.Exec(`INSERT INTO rs_supplier2_owner (remote_account_id, user_id, updated_at) VALUES (51, $1, 0), (52, $1, 0), (53, $2, 0)`,
		users["sup1"].ID, users["cc1"].ID)
	require.NoError(t, err)
	// A KHub (supplier_02) user made on KHub's own pages belongs to no
	// Tencent platform.
	_, err = db.Exec(`INSERT INTO rs_auth_user (username, role, studio) VALUES ('khub1', $1, 'KHub Co')`, minSupplierRole02)
	require.NoError(t, err)
	code, resp := tencentAdminJSON(t, r, http.MethodGet, "/api/tencent/users", "")
	require.Equal(t, http.StatusOK, code)
	var list struct {
		List []tencentUserItem `json:"list"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp), &list))
	byName := map[string]tencentUserItem{}
	for _, u := range list.List {
		byName[u.Username] = u
	}
	assert.Equal(t, int64(1), byName["sup1"].SupplierAccounts)
	assert.Equal(t, int64(2), byName["sup1"].Supplier2Accounts)
	assert.Equal(t, "mgr1", byName["cc1"].ManagerUsername)
	assert.Equal(t, int64(1), byName["mgr1"].Members)
	assert.Equal(t, []string{tencentPlatformThirdParty, tencentPlatformSupplier2}, byName["sup1"].Platforms)
	assert.Equal(t, []string{tencentPlatformCCMax, tencentPlatformSupplier2}, byName["cc1"].Platforms)
	assert.Empty(t, byName["khub1"].Platforms)
	assert.Empty(t, byName["khub1"].RoleName)
	for _, name := range []string{"sup2", "px1"} {
		_, created := byName[name]
		assert.False(t, created, name)
	}
	assert.NotContains(t, resp, "password")
	for _, u := range users {
		assert.NotContains(t, resp, u.Password)
		assert.NotContains(t, logs.String(), u.Password)
	}
	assert.Contains(t, logs.String(), "created supplier_01 user")

	code, resp = tencentAdminJSON(t, r, http.MethodGet, "/api/tencent/users?platform=supplier2", "")
	require.Equal(t, http.StatusOK, code)
	require.NoError(t, json.Unmarshal([]byte(resp), &list))
	names := []string{}
	for _, u := range list.List {
		names = append(names, u.Username)
	}
	assert.Equal(t, []string{"sup1", "cc1"}, names)
	code, _ = tencentAdminJSON(t, r, http.MethodGet, "/api/tencent/users?platform=proxy", "")
	assert.Equal(t, http.StatusBadRequest, code)

	// V2 user creation: supplier_01 / supplier_02 now land on their own V1
	// tier and reach their platform.
	for roleName, gate := range map[string]string{RoleSupplier01: "supplier-account", RoleSupplier02: "keyhub"} {
		var roleID int64
		require.NoError(t, db.QueryRow(`SELECT id FROM rs_role WHERE name = $1`, roleName).Scan(&roleID))
		username := "v2-" + strings.ReplaceAll(roleName, "_", "-")
		code, resp := tencentAdminJSON(t, r, http.MethodPost, "/api/v2/users",
			fmt.Sprintf(`{"username":%q,"password":"Secret-123456","studio":"V2 Co","roles":[%d]}`, username, roleID))
		require.Equal(t, http.StatusOK, code, resp)
		assert.Equal(t, http.StatusOK, tencentLoginGates(t, r, username, "Secret-123456")[gate], roleName)
	}
}

// tencentLarkStub records card pushes and answers like Lark, or with an
// HTTP error while fail is set.
type tencentLarkStub struct {
	srv   *httptest.Server
	cards []map[string]any
	fail  bool
}

func newTencentLarkStub(t *testing.T) *tencentLarkStub {
	s := &tencentLarkStub{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var card map[string]any
		_ = json.NewDecoder(r.Body).Decode(&card)
		s.cards = append(s.cards, card)
		if s.fail {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// The card carries the snapshot's per supplier × platform totals and the
// export link; a failed send is recorded; the schedule pushes last month once
// (the claim survives restarts) and not at all when switched off.
func TestTencentStatementPush(t *testing.T) {
	tencentSeedOctober(t)
	r := tencentTestRouter()
	lark := newTencentLarkStub(t)
	require.NoError(t, supplierConfigSet(cfgTencentPushWebhook, lark.srv.URL))
	require.NoError(t, supplierConfigSet(cfgTencentPublicURL, "https://rs.example"))

	// No snapshot yet: the push generates the draft it links to.
	code, body := tencentPushJSON(t, r, `{"month":"2026-10"}`)
	require.Equal(t, http.StatusOK, code, body)
	require.Len(t, lark.cards, 1)
	card := lark.cards[0]["card"].(map[string]any)
	assert.Equal(t, "📑 腾讯对账单 · 2026-10", card["header"].(map[string]any)["title"].(map[string]any)["content"])

	_, snap := tencentDo(t, r, http.MethodGet, "/api/tencent/statements/2026-10")
	assert.Equal(t, tencentStatementDraft, snap["statement"].(map[string]any)["status"])
	type total struct {
		Lines    int
		Official string
		RMB      float64
	}
	got := map[string]total{}
	var button, headline string
	for _, raw := range card["elements"].([]any) {
		el := raw.(map[string]any)
		switch el["tag"] {
		case "markdown":
			headline = el["content"].(string)
		case "table":
			for _, rr := range el["rows"].([]any) {
				row := rr.(map[string]any)
				got[row["vendor"].(string)] = total{int(row["lines"].(float64)), row["official"].(string), row["rmb"].(float64)}
			}
		case "action":
			button = el["actions"].([]any)[0].(map[string]any)["url"].(string)
		}
	}
	// The card's per-vendor totals are the snapshot's 汇总表.
	want := map[string]total{}
	for _, raw := range snap["summary"].([]any) {
		s := raw.(map[string]any)
		cur := "RMB"
		if s["pricing"] == tencentPricingUSD {
			cur = "USD"
		}
		want[s["vendor"].(string)] = total{int(s["lines"].(float64)), fmt.Sprintf("%.2f %s", s["official"].(float64), cur), s["invoice_rmb"].(float64)}
	}
	assert.Equal(t, want, got)
	assert.Equal(t, map[string]total{
		"ConfluxCC": {1, "49.00 RMB", 22.71},
		"anthropic": {2, "77.00 RMB", 77},
		"zhipu":     {3, "170.00 RMB", 127.5},
	}, got)
	assert.Contains(t, headline, "开票金额合计 **¥227.21**")
	assert.Contains(t, headline, "CCMax 除数 7.2")
	cardJSON, _ := json.Marshal(card)
	assert.NotContains(t, strings.ToLower(string(cardJSON)), "proxy")
	assert.Equal(t, "https://rs.example/api/tencent/statements/2026-10/export", button)

	lark.fail = true
	code, body = tencentPushJSON(t, r, `{"month":"2026-10"}`)
	assert.Equal(t, http.StatusFailedDependency, code, body)
	_, logs := tencentDo(t, r, http.MethodGet, "/api/tencent/push-logs?kind=statement")
	latest := logs["list"].([]any)[0].(map[string]any)
	assert.Equal(t, false, latest["ok"])
	assert.Equal(t, "manual", latest["trigger"])
	assert.Equal(t, "2026-10", latest["month"])
	assert.Contains(t, latest["error"], "lark HTTP 500")
	assert.Len(t, logs["list"], 2)
	lark.fail = false

	// Schedule: day 2 at 10:00 Beijing time by default.
	bj := func(m time.Month, d, h, min int) time.Time {
		return time.Date(2026, m, d, h, min, 0, 0, billingExportZone)
	}
	sent := len(lark.cards)
	claimed, err := tencentStatementScheduleTick(bj(11, 2, 9, 59))
	require.NoError(t, err)
	assert.False(t, claimed, "before the hour")
	for _, at := range []time.Time{bj(11, 2, 10, 0), bj(11, 2, 11, 0), bj(11, 20, 3, 0)} {
		claimed, err = tencentStatementScheduleTick(at)
		require.NoError(t, err)
		assert.Equal(t, at.Equal(bj(11, 2, 10, 0)), claimed, at.String())
	}
	assert.Len(t, lark.cards, sent+1, "October goes out once")
	assert.Equal(t, "2026-10", supplierConfigGet(cfgTencentPushMonth))

	require.NoError(t, supplierConfigSet(cfgTencentPushEnabled, "0"))
	claimed, err = tencentStatementScheduleTick(bj(12, 2, 10, 0))
	require.NoError(t, err)
	assert.False(t, claimed, "switched off")
	assert.Len(t, lark.cards, sent+1)
	assert.Equal(t, "2026-10", supplierConfigGet(cfgTencentPushMonth))
	require.NoError(t, supplierConfigSet(cfgTencentPushEnabled, "1"))
	claimed, err = tencentStatementScheduleTick(bj(12, 3, 8, 0))
	require.NoError(t, err)
	assert.True(t, claimed, "a late check still sends the month")
	assert.Equal(t, "2026-11", supplierConfigGet(cfgTencentPushMonth))
	_, logs = tencentDo(t, r, http.MethodGet, "/api/tencent/push-logs")
	assert.Equal(t, "schedule", logs["list"].([]any)[0].(map[string]any)["trigger"])
}

func tencentPushJSON(t *testing.T, r *gin.Engine, body string) (int, string) {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/tencent/statement-push", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// /push-settings writes the keys the owning pages read and shows what they
// write.
func TestTencentPushSettingsInterop(t *testing.T) {
	tencentTestDB(t)
	for _, ddl := range append(append([]string{}, v2SchemaStatements...), tencentSchemaStatements...) {
		_, err := db.Exec(ddl)
		require.NoError(t, err)
	}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	api := r.Group("/api", func(c *gin.Context) { c.Set("role", minSuperAdminRole) })
	registerTencentRoutes(api)
	api.GET("/ccmax/report/settings", handleCCMaxReportSettingsGet)
	api.PUT("/ccmax/report/settings", handleCCMaxReportSettingsSet)
	api.GET("/ops-notify/config", handleOpsNotifyConfigGet)
	api.POST("/ops-notify/config", handleOpsNotifyConfigSet)
	api.GET("/supplier-account/settings", handleSupplierSettingsGet)
	call := func(method, path, body string) (int, map[string]any) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	code, got := call(http.MethodPut, "/api/tencent/push-settings", `{
		"statement": {"webhook": "https://lark.example/stmt", "enabled": false, "day": 5, "hour": 9, "base_url": "https://rs.example/"},
		"supplier_quota_webhook": "https://lark.example/quota",
		"ccmax_report": {"webhook": "https://lark.example/ccmax", "hours": "9, 21"},
		"proxy_report": {"webhook": "https://lark.example/proxy", "hours": "8"},
		"ops_daily_spend": {"enabled": true, "webhook": "https://lark.example/ops", "daily_spend": true, "daily_spend_hour": 7}}`)
	require.Equal(t, http.StatusOK, code, got)
	assert.Equal(t, map[string]any{"webhook": "https://lark.example/stmt", "enabled": false, "day": 5.0, "hour": 9.0, "base_url": "https://rs.example"}, got["statement"])
	assert.Equal(t, map[string]any{"webhook_set": true, "webhook_last4": "uota"}, got["supplier_quota"])
	assert.NotContains(t, got, "proxy_report", "New API Proxy is retired from 腾讯一站")
	assert.Empty(t, supplierConfigGet(cfgProxyReportWebhook), "the proxy report is not written from here")

	_, ccmax := call(http.MethodGet, "/api/ccmax/report/settings", "")
	assert.Equal(t, "https://lark.example/ccmax", ccmax["webhook"])
	assert.Equal(t, "9,21", ccmax["hours"])
	_, ops := call(http.MethodGet, "/api/ops-notify/config", "")
	assert.Equal(t, true, ops["daily_spend"])
	assert.Equal(t, 7.0, ops["daily_spend_hour"])
	assert.Equal(t, "https://lark.example/ops", ops["webhook"])
	assert.Equal(t, true, ops["uploads"], "other ops fields keep their values")
	_, supplier := call(http.MethodGet, "/api/supplier-account/settings", "")
	assert.Equal(t, "uota", supplier["quota_webhook_last4"])

	// Changes made on the owning pages show up here.
	code, _ = call(http.MethodPut, "/api/ccmax/report/settings", `{"hours":"10"}`)
	require.Equal(t, http.StatusOK, code)
	code, _ = call(http.MethodPost, "/api/ops-notify/config", `{"daily_spend_hour":11}`)
	require.Equal(t, http.StatusOK, code)
	_, got = call(http.MethodGet, "/api/tencent/push-settings", "")
	assert.Equal(t, map[string]any{"webhook": "https://lark.example/ccmax", "hours": "10"}, got["ccmax_report"])
	assert.Equal(t, 11.0, got["ops_daily_spend"].(map[string]any)["daily_spend_hour"])

	// One invalid field rejects the request before anything is written.
	for _, bad := range []string{
		`{"statement": {"webhook": "https://lark.example/new", "day": 29}}`,
		`{"statement": {"webhook": "https://lark.example/new"}, "ccmax_report": {"webhook": "http://insecure.example"}}`,
		`{"statement": {"webhook": "https://lark.example/new"}, "ccmax_report": {"hours": "25"}}`,
	} {
		code, _ := call(http.MethodPut, "/api/tencent/push-settings", bad)
		assert.Equal(t, http.StatusBadRequest, code, bad)
	}
	assert.Equal(t, "https://lark.example/stmt", loadTencentPushSchedule().Webhook)
}

// tencentFakeSources replaces the live source read for a test with one that
// counts its calls and returns rows (blocking until release, when given).
func tencentFakeSources(t *testing.T, rows []tencentSourceRow, release chan struct{}) *atomic.Int32 {
	calls := &atomic.Int32{}
	prev := tencentLoadSourcesFn
	tencentLoadSourcesFn = func(start, end time.Time) ([]tencentSourceRow, int64, []string, error) {
		calls.Add(1)
		if release != nil {
			<-release
		}
		return rows, 0, []string{"fake source"}, nil
	}
	t.Cleanup(func() { tencentLoadSourcesFn = prev })
	return calls
}

// The preview prices the cached sources with the current config without
// reading the sources live, and matches the live statement after a config
// change.
func TestTencentSourceCachePreview(t *testing.T) {
	tencentSeedOctober(t)
	r := tencentTestRouter()
	month := time.Date(2026, 10, 1, 0, 0, 0, 0, billingExportZone)
	ran, err := tencentRunSourceCompute(month)
	require.NoError(t, err)
	require.True(t, ran)

	cfg := tencentDefaultMonthConfig()
	cfg.BOCRate = 7.1
	cfg.Vendors[3].Discount = tencentFloatPtr(0.5) // zhipu
	raw, _ := json.Marshal(map[string]any{"month": "2026-10", "config": cfg})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/tencent/config", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	real := tencentLoadSourcesFn
	calls := tencentFakeSources(t, nil, nil)
	code, cached := tencentDo(t, r, http.MethodGet, "/api/tencent/statement?month=2026-10")
	require.Equal(t, http.StatusOK, code, cached)
	assert.Equal(t, int32(0), calls.Load(), "a cached month does not read the sources")
	assert.Equal(t, "cache", cached["source"])
	assert.Equal(t, false, cached["computing"])
	assert.Positive(t, cached["computed_at"].(float64))

	tencentLoadSourcesFn = real
	code, live := tencentDo(t, r, http.MethodGet, "/api/tencent/statement?month=2026-10&live=1")
	require.Equal(t, http.StatusOK, code, live)
	assert.Equal(t, "live", live["source"])
	require.NotEmpty(t, live["lines"])
	for _, k := range []string{"lines", "summary", "total_invoice_rmb", "config"} {
		assert.Equal(t, live[k], cached[k], k)
	}
	zhipu := cached["summary"].([]any)[2].(map[string]any)
	assert.Equal(t, []any{"zhipu", 85.0}, []any{zhipu["vendor"], zhipu["invoice_rmb"]}, "zhipu at the new discount")
}

// A month without a cache starts one background computation, however often
// it is asked for, and answers computing until it is stored; a recompute is
// refused while one runs.
func TestTencentSourceCacheBackground(t *testing.T) {
	tencentSeedOctober(t)
	r := tencentTestRouter()
	release := make(chan struct{})
	calls := tencentFakeSources(t, []tencentSourceRow{
		{Platform: tencentPlatformThirdParty, Vendor: "zhipu", Model: "glm-5.3", Account: "1", Cost: 100},
	}, release)

	for range 3 {
		code, body := tencentDo(t, r, http.MethodGet, "/api/tencent/statement?month=2026-10")
		require.Equal(t, http.StatusOK, code, body)
		assert.Equal(t, true, body["computing"])
		assert.Equal(t, float64(0), body["computed_at"])
		assert.Empty(t, body["lines"])
	}
	code, body := tencentDo(t, r, http.MethodPost, "/api/tencent/statement/recompute?month=2026-10")
	assert.Equal(t, http.StatusAccepted, code)
	assert.Equal(t, false, body["started"], "already computing")
	require.Eventually(t, func() bool { return calls.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	close(release)

	require.Eventually(t, func() bool {
		_, body := tencentDo(t, r, http.MethodGet, "/api/tencent/statement?month=2026-10")
		return body["computing"] == false && len(body["lines"].([]any)) == 1
	}, 5*time.Second, 20*time.Millisecond)
	assert.Equal(t, int32(1), calls.Load(), "computed once")
	_, body = tencentDo(t, r, http.MethodGet, "/api/tencent/statement?month=2026-10")
	assert.Equal(t, 75.0, body["total_invoice_rmb"])
	assert.Contains(t, body["warnings"], "fake source")

	code, body = tencentDo(t, r, http.MethodPost, "/api/tencent/statement/recompute?month=2026-10")
	assert.Equal(t, http.StatusAccepted, code)
	assert.Equal(t, true, body["started"])
	require.Eventually(t, func() bool {
		cache, err := tencentLoadSourceCache(time.Date(2026, 10, 1, 0, 0, 0, 0, billingExportZone))
		return err == nil && calls.Load() == 2 && !cache.computing(time.Now())
	}, 5*time.Second, 10*time.Millisecond)
}

// A cache computed with the earlier source set (with New API Proxy) reads as
// never computed: the preview shows none of its rows and recomputes it.
func TestTencentSourceCacheOldVersion(t *testing.T) {
	tencentSeedOctober(t)
	_, err := db.Exec(`INSERT INTO rs_tencent_source_cache (month, rows, computed_at, version) VALUES ('2026-10', $1, 1700000000, 1)`,
		`[{"Platform":"proxy","Vendor":"azure-openai","Model":"gpt-5","Channel":3001,"Cost":10}]`)
	require.NoError(t, err)
	calls := tencentFakeSources(t, []tencentSourceRow{
		{Platform: tencentPlatformSupplier2, Vendor: "zhipu", Model: "glm-5.3", Account: "5001", Cost: 100},
	}, nil)
	r := tencentTestRouter()
	code, body := tencentDo(t, r, http.MethodGet, "/api/tencent/statement?month=2026-10")
	require.Equal(t, http.StatusOK, code, body)
	assert.Empty(t, body["lines"])
	require.Eventually(t, func() bool {
		_, body := tencentDo(t, r, http.MethodGet, "/api/tencent/statement?month=2026-10")
		return body["computing"] == false && len(body["lines"].([]any)) == 1
	}, 5*time.Second, 20*time.Millisecond)
	assert.Equal(t, int32(1), calls.Load())
	_, body = tencentDo(t, r, http.MethodGet, "/api/tencent/statement?month=2026-10")
	assert.Equal(t, "账号 2", body["lines"].([]any)[0].(map[string]any)["source"])
}

// The daily refresh runs once a day from its time on: last month and this
// month while last month's bills settle, then this month only.
func TestTencentSourceCacheDaily(t *testing.T) {
	tencentSeedOctober(t)
	var months []string
	prev := tencentLoadSourcesFn
	tencentLoadSourcesFn = func(start, end time.Time) ([]tencentSourceRow, int64, []string, error) {
		months = append(months, start.Format("2006-01"))
		return nil, 0, nil, nil
	}
	t.Cleanup(func() { tencentLoadSourcesFn = prev })
	at := func(m time.Month, d, h, min int) time.Time {
		return time.Date(2026, m, d, h, min, 0, 0, billingExportZone)
	}

	ran, err := tencentSourceCacheTick(at(11, 3, 3, 59))
	require.NoError(t, err)
	assert.False(t, ran, "before 04:00")
	ran, err = tencentSourceCacheTick(at(11, 3, 4, 0))
	require.NoError(t, err)
	assert.True(t, ran)
	assert.Equal(t, []string{"2026-10", "2026-11"}, months)
	ran, err = tencentSourceCacheTick(at(11, 3, 23, 0))
	require.NoError(t, err)
	assert.False(t, ran, "once a day")

	// After the settling days last month is computed once more (its cache is
	// older than the 6th), then left alone.
	months = nil
	_, err = db.Exec(`UPDATE rs_tencent_source_cache SET computed_at = $1 WHERE month = '2026-10'`, at(11, 3, 4, 0).Unix())
	require.NoError(t, err)
	due, err := tencentSourceCacheMonthsDue(at(11, 20, 4, 0))
	require.NoError(t, err)
	assert.Len(t, due, 2)
	_, err = db.Exec(`UPDATE rs_tencent_source_cache SET computed_at = $1 WHERE month = '2026-10'`, at(11, 6, 4, 0).Unix())
	require.NoError(t, err)
	due, err = tencentSourceCacheMonthsDue(at(11, 20, 4, 0))
	require.NoError(t, err)
	require.Len(t, due, 1)
	assert.Equal(t, "2026-11", due[0].Format("2006-01"))

	require.NoError(t, supplierConfigSet(cfgTencentSourceCacheTime, "off"))
	ran, err = tencentSourceCacheTick(at(11, 21, 12, 0))
	require.NoError(t, err)
	assert.False(t, ran, "switched off")
}
