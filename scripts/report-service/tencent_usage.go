package main

// 腾讯一站 · 腾讯用量: each Beijing day's original cost (before any discount)
// of the month, per source platform (账号 1 / 账号 2 / CCMax), vendor (the
// statement's column C) and model. The sources and their scope are the
// statement's (tencent_statement.go), so a month's days add up to the
// statement's G column: the portal bill per day for 账号 1 / 账号 2, the
// stored CC Max daily bills for CCMax. Neither source carries request or
// token counts, so only cost is reported, in RMB and in USD at the system
// fx rate.
//
// Reading the portals is slow, so the page reads rs_tencent_usage_cache: the
// leader refreshes this month hourly and last month until its bills settle
// (tencentSourceSettleDay), a month never computed is computed when first
// asked for, and super admins can refresh a month by hand. The read-only
// tencent_viewer role (minTencentViewerRole) sees this and nothing else.

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// tencentUsageStale is how old this month's cached usage may get before the
// leader refreshes it.
const tencentUsageStale = time.Hour

// tencentUsageCacheVersion is the shape of the cached rows: 1 = per day ×
// platform × vendor × model, 2 = also per account (the profit report prices
// each account, tencent_profit.go). A cache of another version reads as
// never computed, so it is recomputed.
const tencentUsageCacheVersion = 2

// tencentUsageRow is one Beijing day's original cost (RMB) of a platform's
// vendor and model, on one account (the portal account id, or the CC Max
// account's remote id). The usage page drops the account.
type tencentUsageRow struct {
	Day         string  `json:"day"` // YYYY-MM-DD, Beijing
	Platform    string  `json:"platform"`
	Vendor      string  `json:"vendor"`
	Model       string  `json:"model"`
	Account     string  `json:"account,omitempty"`
	AccountName string  `json:"account_name,omitempty"`
	Cost        float64 `json:"cost"`
}

// tencentPortalDay normalizes a portal bill day (ds_text, 2026-10-15 or
// 20261015) to YYYY-MM-DD.
func tencentPortalDay(ds string) string {
	ds = strings.TrimSpace(ds)
	if t, err := time.Parse("20060102", ds); err == nil {
		return t.Format("2006-01-02")
	}
	return ds
}

// loadTencentCCMaxDaily reads every CC Max account's stored bills of the
// Beijing month per day, account and model, as loadTencentCCMaxRows bills
// the month: an account's day cost not stored per model counts under
// tencentCCMaxFallbackModel.
func loadTencentCCMaxDaily(start, end time.Time) ([]tencentUsageRow, error) {
	from, to := start.Format("2006-01-02"), end.Format("2006-01-02")
	type dayAccount struct {
		day     string
		account int64
	}
	totals := map[dayAccount]int64{}
	names := map[int64]string{}
	rows, err := db.Query(`
		SELECT to_char(b.ds, 'YYYY-MM-DD'), b.remote_account_id, COALESCE(NULLIF(MAX(a.alias), ''), MAX(a.account)), SUM(b.cost_micro)::bigint
		  FROM rs_ccmax_daily_bill b
		  JOIN rs_ccmax_account a ON a.remote_account_id = b.remote_account_id
		 WHERE b.ds >= $1::date AND b.ds < $2::date
		 GROUP BY 1, 2`, from, to)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var k dayAccount
		var name string
		var micro int64
		if err := rows.Scan(&k.day, &k.account, &name, &micro); err != nil {
			rows.Close()
			return nil, err
		}
		totals[k] = micro
		names[k.account] = name
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = db.Query(`
		SELECT to_char(m.ds, 'YYYY-MM-DD'), m.remote_account_id, COALESCE(NULLIF(MAX(a.alias), ''), MAX(a.account)), m.model, SUM(m.cost_micro)::bigint
		  FROM rs_ccmax_daily_bill_model m
		  JOIN rs_ccmax_account a ON a.remote_account_id = m.remote_account_id
		 WHERE m.ds >= $1::date AND m.ds < $2::date AND m.model <> ''
		 GROUP BY 1, 2, 4 HAVING SUM(m.cost_micro) > 0 ORDER BY 1, 2, 4`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []tencentUsageRow{}
	modelMicro := map[dayAccount]int64{}
	for rows.Next() {
		var k dayAccount
		var name, model string
		var micro int64
		if err := rows.Scan(&k.day, &k.account, &name, &model, &micro); err != nil {
			return nil, err
		}
		modelMicro[k] += micro
		out = append(out, tencentUsageRow{Day: k.day, Platform: tencentPlatformCCMax, Vendor: tencentCCMaxVendor, Model: model,
			Account: strconv.FormatInt(k.account, 10), AccountName: name, Cost: float64(micro) / 1e6})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for k, total := range totals {
		if rest := total - modelMicro[k]; rest > 0 {
			out = append(out, tencentUsageRow{Day: k.day, Platform: tencentPlatformCCMax, Vendor: tencentCCMaxVendor, Model: tencentCCMaxFallbackModel,
				Account: strconv.FormatInt(k.account, 10), AccountName: names[k.account], Cost: float64(rest) / 1e6})
		}
	}
	return out, nil
}

// loadTencentUsage reads the Beijing month [start, end) per day, platform,
// vendor and model from the statement's sources. Warnings are the sources'.
func loadTencentUsage(start, end time.Time) ([]tencentUsageRow, []string, error) {
	now := tencentNow()
	var rows []tencentUsageRow
	var warnings []string
	for _, p := range []struct {
		platform string
		session  *portalWebSession
	}{{tencentPlatformThirdParty, supplierWeb}, {tencentPlatformSupplier2, supplier2Web}} {
		_, daily, w, err := loadTencentPortalBill(p.platform, p.session, start, end, now)
		if err != nil {
			return nil, nil, fmt.Errorf("%s bill: %w", tencentSourcePrefix[p.platform], err)
		}
		rows = append(rows, daily...)
		warnings = append(warnings, w...)
	}
	ccmax, err := loadTencentCCMaxDaily(start, end)
	if err != nil {
		return nil, nil, fmt.Errorf("ccmax bill: %w", err)
	}
	rows = append(rows, ccmax...)

	out := mergeTencentUsageRows(rows, true)
	if warnings == nil {
		warnings = []string{}
	}
	return out, warnings, nil
}

// mergeTencentUsageRows sums rows to one per day × platform × vendor × model,
// and per account when byAccount is set, in day, platform, vendor, model and
// account order.
func mergeTencentUsageRows(rows []tencentUsageRow, byAccount bool) []tencentUsageRow {
	type key struct{ day, platform, vendor, model, account string }
	index := map[key]int{}
	out := []tencentUsageRow{}
	for _, r := range rows {
		if !byAccount {
			r.Account, r.AccountName = "", ""
		}
		k := key{r.Day, r.Platform, r.Vendor, r.Model, r.Account}
		if i, ok := index[k]; ok {
			out[i].Cost += r.Cost
			continue
		}
		index[k] = len(out)
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b tencentUsageRow) int {
		return cmp.Or(cmp.Compare(a.Day, b.Day),
			cmp.Compare(slices.Index(tencentPlatforms, a.Platform), slices.Index(tencentPlatforms, b.Platform)),
			cmp.Compare(a.Vendor, b.Vendor), cmp.Compare(a.Model, b.Model),
			cmp.Compare(len(a.Account), len(b.Account)), cmp.Compare(a.Account, b.Account))
	})
	return out
}

// tencentLoadUsageFn reads a month's usage live; tests replace it.
var tencentLoadUsageFn = loadTencentUsage

// ---- Report ----

// tencentUsageAmount is a cost in RMB and in USD at the report's fx rate.
type tencentUsageAmount struct {
	RMB float64 `json:"rmb"`
	USD float64 `json:"usd"`
}

func (a *tencentUsageAmount) add(rmb, fx float64) {
	a.RMB += rmb
	if fx > 0 {
		a.USD += rmb / fx
	}
}

// tencentUsageGroup is one platform's or vendor's month total and its daily
// costs, aligned with tencentUsageReport.Days.
type tencentUsageGroup struct {
	Key   string               `json:"key"`
	Label string               `json:"label"`
	Total tencentUsageAmount   `json:"total"`
	Daily []tencentUsageAmount `json:"daily"`
}

// tencentUsageReport is GET /api/tencent/usage's data.
type tencentUsageReport struct {
	Month       string               `json:"month"`
	Days        []string             `json:"days"`
	Rows        []tencentUsageRow    `json:"rows"`
	ByPlatform  []tencentUsageGroup  `json:"by_platform"`
	ByVendor    []tencentUsageGroup  `json:"by_vendor"`
	DailyTotals []tencentUsageAmount `json:"daily_totals"`
	Total       tencentUsageAmount   `json:"total"`
	Today       *tencentUsageAmount  `json:"today"` // null when the month is not the current one
	FxRate      float64              `json:"fx_rate"`
}

// buildTencentUsageReport lays a month's rows out as days (the 1st to today,
// or the whole month when it is over), the per-platform and per-vendor groups
// with their daily costs, and the daily and month totals. Group order is the
// statement's platform order, then vendors by name.
func buildTencentUsageReport(month time.Time, rows []tencentUsageRow, labels map[string]string, fx float64, now time.Time) tencentUsageReport {
	now = now.In(billingExportZone)
	// The page shows models, not accounts.
	r := tencentUsageReport{Month: month.Format("2006-01"), Days: []string{}, Rows: mergeTencentUsageRows(rows, false), FxRate: fx,
		ByPlatform: []tencentUsageGroup{}, ByVendor: []tencentUsageGroup{}}
	end := month.AddDate(0, 1, 0)
	for d := month; d.Before(end) && !d.After(now); d = d.AddDate(0, 0, 1) {
		r.Days = append(r.Days, d.Format("2006-01-02"))
	}
	r.DailyTotals = make([]tencentUsageAmount, len(r.Days))
	group := func(groups *[]tencentUsageGroup, key, label string) *tencentUsageGroup {
		for i := range *groups {
			if (*groups)[i].Key == key {
				return &(*groups)[i]
			}
		}
		*groups = append(*groups, tencentUsageGroup{Key: key, Label: label, Daily: make([]tencentUsageAmount, len(r.Days))})
		return &(*groups)[len(*groups)-1]
	}
	for _, p := range tencentPlatforms {
		group(&r.ByPlatform, p, labels[p])
	}
	for _, row := range rows {
		i := slices.Index(r.Days, row.Day)
		r.Total.add(row.Cost, fx)
		for _, g := range []*tencentUsageGroup{group(&r.ByPlatform, row.Platform, cmp.Or(labels[row.Platform], row.Platform)), group(&r.ByVendor, row.Vendor, row.Vendor)} {
			g.Total.add(row.Cost, fx)
			if i >= 0 {
				g.Daily[i].add(row.Cost, fx)
			}
		}
		if i >= 0 {
			r.DailyTotals[i].add(row.Cost, fx)
		}
	}
	slices.SortFunc(r.ByVendor, func(a, b tencentUsageGroup) int { return cmp.Compare(a.Key, b.Key) })
	if i := slices.Index(r.Days, now.Format("2006-01-02")); i >= 0 {
		today := r.DailyTotals[i]
		r.Today = &today
	}
	return r
}

// tencentPlatformLabels names the platforms on the page; 账号 2 by its label.
func tencentPlatformLabels() map[string]string {
	return map[string]string{
		tencentPlatformThirdParty: "账号 1",
		tencentPlatformSupplier2:  cmp.Or(strings.TrimSpace(supplierConfigGet(cfgSupplier2Label)), supplier2DefaultLabel),
		tencentPlatformCCMax:      "CCMax",
	}
}

// ---- Cache ----

// tencentUsageCache is a month's cached usage.
type tencentUsageCache struct {
	Rows           []tencentUsageRow
	Warnings       []string
	ComputedAt     int64
	DurationMS     int64
	ComputingSince int64
	Error          string
}

func (c tencentUsageCache) computing(now time.Time) bool {
	return c.ComputingSince > 0 && now.Sub(time.Unix(c.ComputingSince, 0)) < tencentSourceCacheStale
}

// tencentLoadUsageCache reads a month's cache; a month never computed reads
// as the zero value.
func tencentLoadUsageCache(month time.Time) (tencentUsageCache, error) {
	var c tencentUsageCache
	var rows, warnings string
	var version int
	err := db.QueryRow(`
		SELECT rows, warnings, computed_at, duration_ms, computing_since, error, version
		  FROM rs_tencent_usage_cache WHERE month = $1`, month.Format("2006-01")).
		Scan(&rows, &warnings, &c.ComputedAt, &c.DurationMS, &c.ComputingSince, &c.Error, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if version != tencentUsageCacheVersion {
		return tencentUsageCache{ComputingSince: c.ComputingSince, Error: c.Error}, nil
	}
	if err := json.Unmarshal([]byte(rows), &c.Rows); err != nil {
		return c, fmt.Errorf("usage cache %s: %w", month.Format("2006-01"), err)
	}
	_ = json.Unmarshal([]byte(warnings), &c.Warnings)
	return c, nil
}

// tencentRunUsageCompute claims a month (unless another computation of it is
// running) and computes it in this goroutine; on failure the previous rows
// stay and the error is kept. Returns false, nil when it was not claimed.
func tencentRunUsageCompute(month time.Time) (bool, error) {
	key := month.Format("2006-01")
	began := time.Now()
	res, err := db.Exec(`
		INSERT INTO rs_tencent_usage_cache (month, computing_since, updated_at) VALUES ($1, $2, $2)
		ON CONFLICT (month) DO UPDATE SET computing_since = $2, updated_at = $2
		 WHERE rs_tencent_usage_cache.computing_since = 0 OR rs_tencent_usage_cache.computing_since < $3`,
		key, began.Unix(), began.Add(-tencentSourceCacheStale).Unix())
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil
	}
	rows, warnings, err := tencentLoadUsageFn(month, month.AddDate(0, 1, 0))
	now := time.Now()
	if err != nil {
		if _, dbErr := db.Exec(`UPDATE rs_tencent_usage_cache SET computing_since = 0, error = $2, updated_at = $3 WHERE month = $1`,
			key, err.Error(), now.Unix()); dbErr != nil {
			log.Printf("[tencent-usage] record failure of %s: %v", key, dbErr)
		}
		return true, err
	}
	rowsJSON, _ := json.Marshal(rows)
	if warnings == nil {
		warnings = []string{}
	}
	warningsJSON, _ := json.Marshal(warnings)
	_, err = db.Exec(`
		UPDATE rs_tencent_usage_cache SET rows = $2, warnings = $3, computed_at = $4, duration_ms = $5,
		       computing_since = 0, error = '', updated_at = $4, version = $6
		 WHERE month = $1`,
		key, string(rowsJSON), string(warningsJSON), now.Unix(), now.Sub(began).Milliseconds(), tencentUsageCacheVersion)
	return true, err
}

// tencentStartUsageCompute runs tencentRunUsageCompute in the background.
func tencentStartUsageCompute(month time.Time) {
	go func() {
		if _, err := tencentRunUsageCompute(month); err != nil {
			log.Printf("[tencent-usage] compute %s: %v", month.Format("2006-01"), err)
		}
	}()
}

// tencentUsageMonthsDue returns the months the leader refreshes at now: this
// month when its cache is older than tencentUsageStale, and last month until
// it has been computed after its bills settle (tencentSourceSettleDay).
func tencentUsageMonthsDue(now time.Time) ([]time.Time, error) {
	now = now.In(billingExportZone)
	this := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, billingExportZone)
	due := []time.Time{}
	for _, m := range []time.Time{this.AddDate(0, -1, 0), this} {
		cache, err := tencentLoadUsageCache(m)
		if err != nil {
			return nil, err
		}
		settled := m.AddDate(0, 1, tencentSourceSettleDay-1)
		fresh := now.Sub(time.Unix(cache.ComputedAt, 0)) < tencentUsageStale
		if cache.computing(now) || fresh || (cache.ComputedAt > 0 && cache.ComputedAt >= settled.Unix()) {
			continue
		}
		due = append(due, m)
	}
	return due, nil
}

// tencentUsageTick refreshes the months due, one after another; called every
// minute on the leader.
func tencentUsageTick(now time.Time) error {
	months, err := tencentUsageMonthsDue(now)
	if err != nil {
		return err
	}
	var errs []error
	for _, m := range months {
		if _, err := tencentRunUsageCompute(m); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", m.Format("2006-01"), err))
		}
	}
	return errors.Join(errs...)
}

// ---- Access ----

// tencentViewerPaths are the only API routes the tencent_viewer role may
// call: who am I (both API versions) and the usage report.
var tencentViewerPaths = []string{"GET /api/auth/me", "GET /api/v2/me", "GET /api/tencent/usage"}

// tencentViewerAllowed reports whether a tencent_viewer may make the
// request; authMiddleware answers 403 otherwise, whatever the route's own
// gate says.
func tencentViewerAllowed(method, path string) bool {
	return slices.Contains(tencentViewerPaths, method+" "+strings.TrimRight(path, "/"))
}

// requireRoleOrTencentViewer grants access to callers at min tier or the
// tencent_viewer role.
func requireRoleOrTencentViewer(min int) gin.HandlerFunc {
	return func(c *gin.Context) {
		roleAny, _ := c.Get("role")
		role, _ := roleAny.(int)
		if role < min && role != minTencentViewerRole {
			c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
			c.Abort()
			return
		}
		c.Next()
	}
}

// ---- Handlers ----

// tencentUsageMonth reads ?month (default this Beijing month).
func tencentUsageMonth(c *gin.Context) (time.Time, bool) {
	month := c.Query("month")
	if month == "" {
		month = tencentNow().In(billingExportZone).Format("2006-01")
	}
	start, _, err := tencentMonthRange(month)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return time.Time{}, false
	}
	return start, true
}

// handleTencentUsage answers a month's usage from the cache; a month never
// computed starts a background computation and answers computing with no
// rows.
func handleTencentUsage(c *gin.Context) {
	month, ok := tencentUsageMonth(c)
	if !ok {
		return
	}
	cache, err := tencentLoadUsageCache(month)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	computing := cache.computing(time.Now())
	if cache.ComputedAt == 0 && !computing && !month.After(tencentNow()) {
		tencentStartUsageCompute(month)
		computing = true
	}
	report := buildTencentUsageReport(month, cache.Rows, tencentPlatformLabels(), supplierFxRate(), tencentNow())
	if cache.Warnings == nil {
		cache.Warnings = []string{}
	}
	c.JSON(http.StatusOK, gin.H{
		"report":      report,
		"warnings":    cache.Warnings,
		"computed_at": cache.ComputedAt,
		"computing":   computing,
		"cache_error": cache.Error,
	})
}

// handleTencentUsageRefresh recomputes a month's usage in the background
// (super admin); a month already being computed is left to finish.
func handleTencentUsageRefresh(c *gin.Context) {
	month, ok := tencentUsageMonth(c)
	if !ok {
		return
	}
	cache, err := tencentLoadUsageCache(month)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	started := !cache.computing(time.Now())
	if started {
		tencentStartUsageCompute(month)
	}
	c.JSON(http.StatusAccepted, gin.H{"month": month.Format("2006-01"), "computing": true, "started": started, "computed_at": cache.ComputedAt})
}
