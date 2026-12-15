package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A discount holds from its date until the next one; before the first there
// is none.
func TestTencentDiscountOn(t *testing.T) {
	history := []tencentDatedDiscount{{Date: "2026-10-05", Discount: 0.8}, {Date: "2026-10-20", Discount: 0.9}}
	for day, want := range map[string]float64{"2026-10-05": 0.8, "2026-10-19": 0.8, "2026-10-20": 0.9, "2026-12-01": 0.9} {
		got, ok := tencentDiscountOn(history, day)
		assert.True(t, ok, day)
		assert.Equal(t, want, got, day)
	}
	_, ok := tencentDiscountOn(history, "2026-10-04")
	assert.False(t, ok)
	_, ok = tencentDiscountOn(nil, "2026-10-04")
	assert.False(t, ok)
}

// Used USD is RMB at fx, cost USD = used × unit_price_cny ÷ fx, revenue USD =
// used × the discount in force that day; an account without a cost and the
// days of a channel without a discount count 0 and are listed. With a 0 loss
// rate revenue is the gross; with 10.5% it is gross less 10.5%, and profit
// and profit rate follow the actual revenue.
func TestTencentProfitBuild(t *testing.T) {
	rows := []tencentUsageRow{
		{Day: "2026-12-01", Platform: tencentPlatformThirdParty, Vendor: "zhipu", Model: "glm", Account: "11", AccountName: "z-1", Cost: 70},
		{Day: "2026-12-02", Platform: tencentPlatformThirdParty, Vendor: "zhipu", Model: "glm", Account: "11", AccountName: "z-1", Cost: 140},
		{Day: "2026-12-02", Platform: tencentPlatformSupplier2, Vendor: "zhipu", Model: "glm", Account: "21", AccountName: "z-2", Cost: 7},
		{Day: "2026-12-02", Platform: tencentPlatformCCMax, Vendor: tencentCCMaxVendor, Model: "opus", Account: "31", AccountName: "cc", Cost: 35},
		{Day: "2026-11-30", Platform: tencentPlatformCCMax, Vendor: tencentCCMaxVendor, Model: "opus", Account: "31", Cost: 999}, // out of range
	}
	costs := map[tencentAccountKey]tencentAccountCost{
		{tencentPlatformThirdParty, "11"}: {UnitPriceCNY: 3.5},
		{tencentPlatformCCMax, "31"}:      {UnitPriceCNY: 1.4},
	}
	discounts := map[string][]tencentDatedDiscount{"zhipu": {{Date: "2026-11-01", Discount: 0.8}, {Date: "2026-12-02", Discount: 0.9}}}
	labels := map[string]string{tencentPlatformThirdParty: "账号 1", tencentPlatformSupplier2: "账号 2", tencentPlatformCCMax: "CCMax"}
	days := []string{"2026-12-01", "2026-12-02"}
	r := buildTencentProfit(rows, days, costs, discounts, labels, 7, 0)
	assert.Zero(t, r.LossRate)

	amount := func(used, cost, revenue float64) tencentProfitAmount {
		a := tencentProfitAmount{}
		a.add(used, cost, revenue, 0)
		return a
	}
	// 11: 10 + 20 USD, cost ×3.5÷7, revenue 10×0.8 + 20×0.9; 21: 1 USD, no
	// cost, ×0.9; 31: 5 USD, cost ×1.4÷7, no discount.
	approx := func(want, got tencentProfitAmount, msg string) {
		assert.InDelta(t, want.UsedUSD, got.UsedUSD, 1e-9, msg)
		assert.InDelta(t, want.CostUSD, got.CostUSD, 1e-9, msg)
		assert.InDelta(t, want.RevenueUSD, got.RevenueUSD, 1e-9, msg)
		assert.InDelta(t, want.GrossRevenueUSD, got.GrossRevenueUSD, 1e-9, msg)
		assert.InDelta(t, want.LossUSD, got.LossUSD, 1e-9, msg)
		assert.InDelta(t, want.ProfitUSD, got.ProfitUSD, 1e-9, msg)
		assert.InDelta(t, want.ProfitRate, got.ProfitRate, 1e-9, msg)
	}
	approx(amount(36, 15+1, 26+0.9), r.Total, "total")
	require.Len(t, r.Daily, 2)
	approx(amount(10, 5, 8), r.Daily[0].tencentProfitAmount, "day 1")
	approx(amount(26, 11, 18.9), r.Daily[1].tencentProfitAmount, "day 2")

	require.Len(t, r.ByAccount, 3)
	keys := []string{}
	for _, l := range r.ByAccount {
		keys = append(keys, l.Key)
	}
	assert.Equal(t, []string{"ccmax|31", "third_party|11", "supplier2|21"}, keys)
	z1 := r.ByAccount[1]
	approx(amount(30, 15, 26), z1.tencentProfitAmount, "z-1")
	require.NotNil(t, z1.UnitPriceCNY)
	assert.Equal(t, []any{"z-1", "zhipu", 3.5, false, false}, []any{z1.Label, z1.Vendor, *z1.UnitPriceCNY, z1.MissingCost, z1.MissingDiscount})
	assert.True(t, r.ByAccount[2].MissingCost)
	assert.Nil(t, r.ByAccount[2].UnitPriceCNY)
	assert.True(t, r.ByAccount[0].MissingDiscount)

	require.Len(t, r.ByChannel, 2)
	assert.Equal(t, []string{tencentCCMaxVendor, "zhipu"}, []string{r.ByChannel[0].Vendor, r.ByChannel[1].Vendor})
	approx(amount(31, 15, 26.9), r.ByChannel[1].tencentProfitAmount, "zhipu")
	assert.True(t, r.ByChannel[1].MissingCost, "has 账号 2's uncosted usage")
	assert.False(t, r.ByChannel[1].MissingDiscount)
	assert.Equal(t, []string{tencentPlatformCCMax, tencentPlatformThirdParty, tencentPlatformSupplier2},
		[]string{r.ByPlatform[0].Platform, r.ByPlatform[1].Platform, r.ByPlatform[2].Platform})
	approx(amount(0, 0, 0), r.ByPlatform[2].Daily[0], "账号 2 day 1")
	approx(amount(1, 0, 0.9), r.ByPlatform[2].Daily[1], "账号 2 day 2")

	assert.Equal(t, []tencentMissingCost{{Platform: tencentPlatformSupplier2, PlatformLabel: "账号 2", Account: "21", AccountName: "z-2", UsedUSD: 1}}, r.MissingCost)
	require.Len(t, r.MissingDiscount, 1)
	assert.Equal(t, tencentCCMaxVendor, r.MissingDiscount[0].Vendor)
	assert.Equal(t, []string{"2026-12-02"}, r.MissingDiscount[0].Days)
	assert.InDelta(t, 5, r.MissingDiscount[0].UsedUSD, 1e-9)

	// 10.5%: total gross 26.9, loss 2.82450, revenue 24.07550, cost 16,
	// profit 8.07550, rate 8.0755 / 24.0755; day 1 gross 8, loss 0.84.
	r = buildTencentProfit(rows, days, costs, discounts, labels, 7, 0.105)
	assert.Equal(t, 0.105, r.LossRate)
	want := tencentProfitAmount{UsedUSD: 36, CostUSD: 16, GrossRevenueUSD: 26.9, LossUSD: 2.8245, RevenueUSD: 24.0755,
		ProfitUSD: 8.0755, ProfitRate: 8.0755 / 24.0755}
	approx(want, r.Total, "total at 10.5%")
	approx(tencentProfitAmount{UsedUSD: 10, CostUSD: 5, GrossRevenueUSD: 8, LossUSD: 0.84, RevenueUSD: 7.16,
		ProfitUSD: 2.16, ProfitRate: 2.16 / 7.16}, r.Daily[0].tencentProfitAmount, "day 1 at 10.5%")
	approx(tencentProfitAmount{UsedUSD: 30, CostUSD: 15, GrossRevenueUSD: 26, LossUSD: 2.73, RevenueUSD: 23.27,
		ProfitUSD: 8.27, ProfitRate: 8.27 / 23.27}, r.ByAccount[1].tencentProfitAmount, "z-1 at 10.5%")
	assert.InDelta(t, 0.9*0.105, r.ByPlatform[2].Daily[1].LossUSD, 1e-9)
}

// End to end on the October seed: the usage cache now holds each account's
// days, costs and discounts are set through the API (batch, by date), and
// the profit API (X-API-Key) prices them; the 成本与折扣 listing flags what
// is missing.
func TestTencentProfitAPI(t *testing.T) {
	tencentSeedOctober(t)
	require.NoError(t, supplierConfigSet(cfgSupplierFxRate, "7"))
	r := tencentAuthRouter(t)
	call := func(method, path, body string) (int, map[string]any) {
		code, resp := tencentAdminJSON(t, r, method, path, body)
		var out map[string]any
		_ = json.Unmarshal([]byte(resp), &out)
		return code, out
	}

	// A cache of the per-model shape reads as never computed.
	_, err := db.Exec(`INSERT INTO rs_tencent_usage_cache (month, rows, computed_at, version) VALUES ('2026-10', '[]', 1, 1)`)
	require.NoError(t, err)
	cache, err := tencentLoadUsageCache(time.Date(2026, 10, 1, 0, 0, 0, 0, billingExportZone))
	require.NoError(t, err)
	assert.Zero(t, cache.ComputedAt)
	ran, err := tencentRunUsageCompute(time.Date(2026, 10, 1, 0, 0, 0, 0, billingExportZone))
	require.NoError(t, err)
	require.True(t, ran)

	code, body := call(http.MethodPut, "/api/tencent/costs", `{"items":[
		{"platform":"third_party","account_id":"1001","account_name":"anthropic-A-1","unit_price_cny":3.5},
		{"platform":"third_party","account_id":"1002","unit_price_cny":7},
		{"platform":"ccmax","account_id":"2001","unit_price_cny":1.4},
		{"platform":"ccmax","account_id":"2002","unit_price_cny":2}]}`)
	require.Equal(t, http.StatusOK, code, body)
	code, body = call(http.MethodPut, "/api/tencent/costs", `{"items":[{"platform":"ccmax","account_id":"2002","unit_price_cny":null}]}`)
	require.Equal(t, http.StatusOK, code, body)
	code, body = call(http.MethodPut, "/api/tencent/discounts", `{"items":[
		{"vendor":"zhipu","effective_date":"2026-10-01","discount":0.8},
		{"vendor":"zhipu","effective_date":"2026-10-16","discount":0.9},
		{"vendor":"ConfluxCC","effective_date":"2026-10-05","discount":0.5},
		{"vendor":"ConfluxCC","effective_date":"2026-12-01","discount":0.6}]}`)
	require.Equal(t, http.StatusOK, code, body)
	code, _ = call(http.MethodDelete, "/api/tencent/discounts?vendor=ConfluxCC&effective_date=2026-12-01", "")
	require.Equal(t, http.StatusOK, code)
	for _, bad := range []string{
		`{"items":[{"platform":"proxy","account_id":"1","unit_price_cny":1}]}`,
		`{"items":[{"platform":"ccmax","account_id":" ","unit_price_cny":1}]}`,
		`{"items":[{"platform":"ccmax","account_id":"1","unit_price_cny":-1}]}`,
	} {
		code, _ := call(http.MethodPut, "/api/tencent/costs", bad)
		assert.Equal(t, http.StatusBadRequest, code, bad)
	}
	for _, bad := range []string{
		`{"items":[{"vendor":"zhipu","effective_date":"2026/10/01","discount":0.8}]}`,
		`{"items":[{"vendor":"zhipu","effective_date":"2026-10-01","discount":0}]}`,
		`{"items":[{"vendor":"","effective_date":"2026-10-01","discount":0.8}]}`,
	} {
		code, _ := call(http.MethodPut, "/api/tencent/discounts", bad)
		assert.Equal(t, http.StatusBadRequest, code, bad)
	}

	// The loss rate defaults to 10.5% and is set online.
	code, body = call(http.MethodGet, "/api/tencent/profit/settings", "")
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, 0.105, body["loss_rate"])
	for _, bad := range []string{`{}`, `{"loss_rate":-0.1}`, `{"loss_rate":1}`} {
		code, _ := call(http.MethodPut, "/api/tencent/profit/settings", bad)
		assert.Equal(t, http.StatusBadRequest, code, bad)
	}
	code, body = call(http.MethodPut, "/api/tencent/profit/settings", `{"loss_rate":0.2}`)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, 0.2, body["loss_rate"])

	code, body = call(http.MethodGet, "/api/tencent/profit?from=2026-10-01&to=2026-10-31", "")
	require.Equal(t, http.StatusOK, code, body)
	var resp struct {
		Report    tencentProfitReport `json:"report"`
		Computing bool                `json:"computing"`
	}
	raw, _ := json.Marshal(body)
	require.NoError(t, json.Unmarshal(raw, &resp))
	rep := resp.Report
	assert.False(t, resp.Computing)
	assert.Len(t, rep.Days, 31)
	// The month's original cost is the statement's G: 49 CC Max + 207 账号 1 +
	// 40 账号 2 RMB.
	assert.InDelta(t, 296.0/7, rep.Total.UsedUSD, 1e-9)
	// Cost: 1001 11 USD × 3.5 ÷ 7, 1002 130/7 USD × 7 ÷ 7, 2001 6 USD × 1.4 ÷ 7.
	assert.InDelta(t, 5.5+130.0/7+1.2, rep.Total.CostUSD, 1e-9)
	// Gross revenue: zhipu 100×0.8 (10-15) + 30×0.9 (10-16, 10-20) + 40×0.8
	// (账号 2, 10-10); ConfluxCC 7×0.5 (10-31) + 7×0.5 (10-12), not 10-01's
	// 35. Revenue is that less the 20% loss.
	gross := (80 + 27 + 32 + 3.5 + 3.5) / 7.0
	assert.Equal(t, 0.2, rep.LossRate)
	assert.InDelta(t, gross, rep.Total.GrossRevenueUSD, 1e-9)
	assert.InDelta(t, gross*0.2, rep.Total.LossUSD, 1e-9)
	assert.InDelta(t, gross*0.8, rep.Total.RevenueUSD, 1e-9)

	accounts := map[string]tencentProfitLine{}
	for _, l := range rep.ByAccount {
		accounts[l.Key] = l
	}
	assert.Len(t, accounts, 5)
	assert.Equal(t, "anthropic-A-1", accounts["third_party|1001"].AccountName)
	assert.Equal(t, "cc-alias", accounts["ccmax|2001"].AccountName)
	assert.InDelta(t, 40.0/7, accounts["supplier2|5001"].UsedUSD, 1e-9)
	missing := []string{}
	for _, m := range rep.MissingCost {
		missing = append(missing, m.Platform+"|"+m.Account)
	}
	assert.ElementsMatch(t, []string{"supplier2|5001", "ccmax|2002"}, missing)
	vendors := map[string][]string{}
	for _, m := range rep.MissingDiscount {
		vendors[m.Vendor] = m.Days
	}
	assert.Equal(t, map[string][]string{"anthropic": {"2026-10-01", "2026-10-31"}, "ConfluxCC": {"2026-10-01"}}, vendors)

	// The listing: accounts with usage and those configured, channels with
	// their discounts; what is missing is flagged.
	code, body = call(http.MethodGet, "/api/tencent/costs?month=2026-10", "")
	require.Equal(t, http.StatusOK, code, body)
	var list struct {
		Accounts []tencentCostAccount `json:"accounts"`
		Channels []tencentCostChannel `json:"channels"`
	}
	raw, _ = json.Marshal(body)
	require.NoError(t, json.Unmarshal(raw, &list))
	flags := map[string]bool{}
	for _, a := range list.Accounts {
		flags[a.Platform+"|"+a.AccountID] = a.Missing
	}
	assert.Equal(t, map[string]bool{"ccmax|2001": false, "ccmax|2002": true, "third_party|1001": false, "third_party|1002": false, "supplier2|5001": true}, flags)
	channels := map[string]tencentCostChannel{}
	for _, ch := range list.Channels {
		channels[ch.Vendor] = ch
	}
	require.NotNil(t, channels["zhipu"].CurrentDiscount)
	assert.Equal(t, 0.9, *channels["zhipu"].CurrentDiscount)
	assert.Len(t, channels["zhipu"].History, 2)
	assert.False(t, channels["zhipu"].Missing)
	assert.True(t, channels["anthropic"].Missing)
	assert.Nil(t, channels["anthropic"].CurrentDiscount)
	assert.Equal(t, []string{"2026-10-01"}, channels["ConfluxCC"].MissingDays)

	for _, bad := range []string{"from=2026-10-31&to=2026-10-01", "from=bad", "from=2026-01-01&to=2026-10-31", "from=2027-01-01"} {
		code, _ := call(http.MethodGet, "/api/tencent/profit?"+bad, "")
		assert.Equal(t, http.StatusBadRequest, code, bad)
	}
}
