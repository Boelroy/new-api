package main

// 腾讯一站 · 利润: what each account costs us and what each channel brings
// in, over the daily original-price usage (tencent_usage.go, per account).
//
//   - 号成本: every account (账号 1 / 账号 2 portal account, CC Max account)
//     has a unit_price_cny, the RMB we pay per 1 USD of original-price usage,
//     as remote_channel_meta.unit_price_cny: cost USD = used USD ×
//     unit_price_cny ÷ fx.
//   - 渠道折扣: every channel (the vendor, the statement's column C) has a
//     downstream discount, USD → USD: gross revenue USD = used USD ×
//     discount. A discount holds from its effective date until the next one,
//     as remote_downstream_daily.
//   - 磨损: what payment terms, currency exchange and invoicing take off the
//     gross revenue, a rate set online (cfgTencentProfitLossRate, default
//     10.5%): loss = gross × rate, revenue = gross − loss. Profit and profit
//     rate are on that actual revenue. The statement to Tencent is not
//     affected.
//
// Used USD is the original RMB at the system fx rate (supplierFxRate), and
// cost is converted at the same rate, so a caller (prod's profit report,
// through X-API-Key) takes the USD figures as they are. Accounts without a
// cost and days of channels without a discount are counted at 0 and listed,
// so a margin is never shown without its cost.

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// tencentProfitMaxDays bounds one profit query.
const tencentProfitMaxDays = 93

const (
	// cfgTencentProfitLossRate is the 磨损率 (a fraction) taken off the gross
	// downstream revenue.
	cfgTencentProfitLossRate = "tencent_profit_loss_rate"
	// tencentDefaultLossRate applies until a rate is set.
	tencentDefaultLossRate = 0.105
)

// tencentProfitLossRate is the 磨损率 in force, read on every report so a
// change applies at once.
func tencentProfitLossRate() float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(supplierConfigGet(cfgTencentProfitLossRate)), 64)
	if err != nil || v < 0 || v >= 1 {
		return tencentDefaultLossRate
	}
	return v
}

// tencentAccountKey names an account on a platform.
type tencentAccountKey struct {
	Platform string
	Account  string
}

// tencentAccountCost is an account's stored cost.
type tencentAccountCost struct {
	UnitPriceCNY float64
	AccountName  string
	UpdatedAt    int64
}

// tencentDatedDiscount is a channel's discount from Date on.
type tencentDatedDiscount struct {
	Date      string  `json:"effective_date"` // YYYY-MM-DD
	Discount  float64 `json:"discount"`
	UpdatedAt int64   `json:"updated_at"`
}

// tencentDiscountOn is the discount in force on day: the latest one dated on
// or before it. history is in date order.
func tencentDiscountOn(history []tencentDatedDiscount, day string) (float64, bool) {
	i, found := slices.BinarySearchFunc(history, day, func(d tencentDatedDiscount, day string) int { return cmp.Compare(d.Date, day) })
	if found {
		return history[i].Discount, true
	}
	if i == 0 {
		return 0, false
	}
	return history[i-1].Discount, true
}

// tencentProfitAmount is used, cost, revenue and profit in USD. RevenueUSD
// is the actual revenue, GrossRevenueUSD less LossUSD.
type tencentProfitAmount struct {
	UsedUSD         float64 `json:"used_usd"`
	CostUSD         float64 `json:"cost_usd"`
	GrossRevenueUSD float64 `json:"gross_revenue_usd"`
	LossUSD         float64 `json:"loss_usd"`
	RevenueUSD      float64 `json:"revenue_usd"`
	ProfitUSD       float64 `json:"profit_usd"`
	ProfitRate      float64 `json:"profit_rate"` // (revenue - cost) / revenue
}

func (a *tencentProfitAmount) add(used, cost, gross, loss float64) {
	a.UsedUSD += used
	a.CostUSD += cost
	a.GrossRevenueUSD += gross
	a.LossUSD += loss
	a.RevenueUSD += gross - loss
	a.ProfitUSD = a.RevenueUSD - a.CostUSD
	a.ProfitRate = 0
	if a.RevenueUSD != 0 {
		a.ProfitRate = a.ProfitUSD / a.RevenueUSD
	}
}

// tencentProfitLine is one platform's, channel's or account's total and its
// daily figures, aligned with tencentProfitReport.Days.
type tencentProfitLine struct {
	Key           string   `json:"key"`
	Label         string   `json:"label"`
	Platform      string   `json:"platform,omitempty"`
	PlatformLabel string   `json:"platform_label,omitempty"`
	Vendor        string   `json:"vendor,omitempty"` // accounts: their vendors, comma separated
	Account       string   `json:"account,omitempty"`
	AccountName   string   `json:"account_name,omitempty"`
	UnitPriceCNY  *float64 `json:"unit_price_cny,omitempty"`
	// MissingCost: an account without a cost (or a platform / channel with
	// such an account's usage); MissingDiscount: a channel with days without a
	// discount (or a platform / account with such usage).
	MissingCost     bool `json:"missing_cost"`
	MissingDiscount bool `json:"missing_discount"`
	tencentProfitAmount
	Daily []tencentProfitAmount `json:"daily"`
}

// tencentProfitDay is one day's totals.
type tencentProfitDay struct {
	Date string `json:"date"`
	tencentProfitAmount
}

// tencentMissingCost is an account with usage but no cost.
type tencentMissingCost struct {
	Platform      string  `json:"platform"`
	PlatformLabel string  `json:"platform_label"`
	Account       string  `json:"account"`
	AccountName   string  `json:"account_name"`
	UsedUSD       float64 `json:"used_usd"`
}

// tencentMissingDiscount is a channel with usage on days no discount covers.
type tencentMissingDiscount struct {
	Vendor  string   `json:"vendor"`
	Days    []string `json:"days"`
	UsedUSD float64  `json:"used_usd"` // on those days
}

// tencentProfitReport is GET /api/tencent/profit's data.
type tencentProfitReport struct {
	From            string                   `json:"from"`
	To              string                   `json:"to"`
	FxRate          float64                  `json:"fx_rate"`
	LossRate        float64                  `json:"loss_rate"` // 磨损率 taken off the gross revenue
	Days            []string                 `json:"days"`
	Daily           []tencentProfitDay       `json:"daily"`
	Total           tencentProfitAmount      `json:"total"`
	ByPlatform      []tencentProfitLine      `json:"by_platform"`
	ByChannel       []tencentProfitLine      `json:"by_channel"`
	ByAccount       []tencentProfitLine      `json:"by_account"`
	MissingCost     []tencentMissingCost     `json:"missing_cost"`
	MissingDiscount []tencentMissingDiscount `json:"missing_discount"`
	Warnings        []string                 `json:"warnings"`
}

// buildTencentProfit prices the usage rows of days (others are skipped) with
// the account costs, channel discounts and the loss rate. Lines are in
// platform order, then by vendor / account.
func buildTencentProfit(rows []tencentUsageRow, days []string, costs map[tencentAccountKey]tencentAccountCost,
	discounts map[string][]tencentDatedDiscount, labels map[string]string, fx, lossRate float64) tencentProfitReport {
	r := tencentProfitReport{Days: days, FxRate: fx, LossRate: lossRate, Daily: make([]tencentProfitDay, len(days)),
		ByPlatform: []tencentProfitLine{}, ByChannel: []tencentProfitLine{}, ByAccount: []tencentProfitLine{},
		MissingCost: []tencentMissingCost{}, MissingDiscount: []tencentMissingDiscount{}, Warnings: []string{}}
	if len(days) > 0 {
		r.From, r.To = days[0], days[len(days)-1]
	}
	for i, d := range days {
		r.Daily[i].Date = d
	}
	index := map[string]int{}
	line := func(lines *[]tencentProfitLine, key string, fill func(*tencentProfitLine)) *tencentProfitLine {
		if i, ok := index[key]; ok {
			return &(*lines)[i]
		}
		l := tencentProfitLine{Daily: make([]tencentProfitAmount, len(days))}
		fill(&l)
		index[key] = len(*lines)
		*lines = append(*lines, l)
		return &(*lines)[len(*lines)-1]
	}
	missingCost := map[tencentAccountKey]int{}
	missingDiscount := map[string]int{}

	for _, row := range rows {
		di := slices.Index(days, row.Day)
		if di < 0 {
			continue
		}
		used := 0.0
		if fx > 0 {
			used = row.Cost / fx
		}
		ak := tencentAccountKey{row.Platform, row.Account}
		c, hasCost := costs[ak]
		cost := 0.0
		if hasCost && fx > 0 {
			cost = used * c.UnitPriceCNY / fx
		}
		discount, hasDiscount := tencentDiscountOn(discounts[row.Vendor], row.Day)
		gross := used * discount
		loss := gross * lossRate

		platformLabel := cmp.Or(labels[row.Platform], row.Platform)
		p := line(&r.ByPlatform, "p|"+row.Platform, func(l *tencentProfitLine) {
			l.Key, l.Label, l.Platform, l.PlatformLabel = row.Platform, platformLabel, row.Platform, platformLabel
		})
		ch := line(&r.ByChannel, "c|"+row.Vendor, func(l *tencentProfitLine) {
			l.Key, l.Label, l.Vendor = row.Vendor, row.Vendor, row.Vendor
		})
		acct := line(&r.ByAccount, "a|"+row.Platform+"|"+row.Account, func(l *tencentProfitLine) {
			l.Key, l.Platform, l.PlatformLabel, l.Account = row.Platform+"|"+row.Account, row.Platform, platformLabel, row.Account
			l.AccountName = cmp.Or(row.AccountName, c.AccountName)
			l.Label = cmp.Or(l.AccountName, row.Account)
			if hasCost {
				price := c.UnitPriceCNY
				l.UnitPriceCNY = &price
			}
		})
		if acct.Vendor == "" {
			acct.Vendor = row.Vendor
		} else if !slices.Contains(strings.Split(acct.Vendor, ", "), row.Vendor) {
			acct.Vendor += ", " + row.Vendor
		}
		for _, l := range []*tencentProfitLine{p, ch, acct} {
			l.add(used, cost, gross, loss)
			l.Daily[di].add(used, cost, gross, loss)
			l.MissingCost = l.MissingCost || !hasCost
			l.MissingDiscount = l.MissingDiscount || !hasDiscount
		}
		r.Daily[di].add(used, cost, gross, loss)
		r.Total.add(used, cost, gross, loss)

		if !hasCost {
			i, ok := missingCost[ak]
			if !ok {
				i = len(r.MissingCost)
				missingCost[ak] = i
				r.MissingCost = append(r.MissingCost, tencentMissingCost{Platform: row.Platform, PlatformLabel: platformLabel,
					Account: row.Account, AccountName: acct.AccountName})
			}
			r.MissingCost[i].UsedUSD += used
		}
		if !hasDiscount {
			i, ok := missingDiscount[row.Vendor]
			if !ok {
				i = len(r.MissingDiscount)
				missingDiscount[row.Vendor] = i
				r.MissingDiscount = append(r.MissingDiscount, tencentMissingDiscount{Vendor: row.Vendor, Days: []string{}})
			}
			m := &r.MissingDiscount[i]
			m.UsedUSD += used
			if !slices.Contains(m.Days, row.Day) {
				m.Days = append(m.Days, row.Day)
			}
		}
	}

	platformOrder := func(p string) int { return slices.Index(tencentPlatforms, p) }
	slices.SortFunc(r.ByPlatform, func(a, b tencentProfitLine) int {
		return cmp.Compare(platformOrder(a.Platform), platformOrder(b.Platform))
	})
	slices.SortFunc(r.ByChannel, func(a, b tencentProfitLine) int { return cmp.Compare(a.Vendor, b.Vendor) })
	slices.SortFunc(r.ByAccount, func(a, b tencentProfitLine) int {
		return cmp.Or(cmp.Compare(platformOrder(a.Platform), platformOrder(b.Platform)),
			cmp.Compare(len(a.Account), len(b.Account)), cmp.Compare(a.Account, b.Account))
	})
	slices.SortFunc(r.MissingCost, func(a, b tencentMissingCost) int { return cmp.Compare(b.UsedUSD, a.UsedUSD) })
	slices.SortFunc(r.MissingDiscount, func(a, b tencentMissingDiscount) int { return cmp.Compare(a.Vendor, b.Vendor) })
	for i := range r.MissingDiscount {
		slices.Sort(r.MissingDiscount[i].Days)
	}
	return r
}

// ---- Storage ----

func loadTencentAccountCosts() (map[tencentAccountKey]tencentAccountCost, error) {
	rows, err := db.Query(`SELECT platform, account_id, unit_price_cny, account_name, updated_at FROM rs_tencent_account_cost`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[tencentAccountKey]tencentAccountCost{}
	for rows.Next() {
		var k tencentAccountKey
		var c tencentAccountCost
		if err := rows.Scan(&k.Platform, &k.Account, &c.UnitPriceCNY, &c.AccountName, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out[k] = c
	}
	return out, rows.Err()
}

// loadTencentChannelDiscounts returns every channel's discounts in date order.
func loadTencentChannelDiscounts() (map[string][]tencentDatedDiscount, error) {
	rows, err := db.Query(`SELECT vendor, to_char(effective_date, 'YYYY-MM-DD'), discount, updated_at
	                         FROM rs_tencent_channel_discount ORDER BY vendor, effective_date`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]tencentDatedDiscount{}
	for rows.Next() {
		var vendor string
		var d tencentDatedDiscount
		if err := rows.Scan(&vendor, &d.Date, &d.Discount, &d.UpdatedAt); err != nil {
			return nil, err
		}
		out[vendor] = append(out[vendor], d)
	}
	return out, rows.Err()
}

// tencentCachedUsage reads the cached usage of the Beijing days [from, to]
// month by month. A month never computed starts computing and is reported as
// computing; cache warnings and errors come back prefixed with their month.
func tencentCachedUsage(from, to time.Time) (rows []tencentUsageRow, warnings []string, computing bool, err error) {
	warnings = []string{}
	first, last := from.Format("2006-01-02"), to.Format("2006-01-02")
	now := time.Now()
	for m := time.Date(from.Year(), from.Month(), 1, 0, 0, 0, 0, billingExportZone); !m.After(to); m = m.AddDate(0, 1, 0) {
		key := m.Format("2006-01")
		cache, err := tencentLoadUsageCache(m)
		if err != nil {
			return nil, nil, false, err
		}
		monthComputing := cache.computing(now)
		if cache.ComputedAt == 0 && !monthComputing {
			tencentStartUsageCompute(m)
			monthComputing = true
		}
		if cache.ComputedAt == 0 {
			warnings = append(warnings, fmt.Sprintf("%s：用量正在计算，稍后重试", key))
		}
		computing = computing || monthComputing
		if cache.Error != "" {
			warnings = append(warnings, fmt.Sprintf("%s：用量最近一次计算失败（%s）", key, cache.Error))
		}
		for _, w := range cache.Warnings {
			warnings = append(warnings, key+"："+w)
		}
		for _, r := range cache.Rows {
			if r.Day >= first && r.Day <= last {
				rows = append(rows, r)
			}
		}
	}
	return rows, warnings, computing, nil
}

// tencentProfitBetween prices the cached usage of the Beijing days [from, to]
// (to capped at today).
func tencentProfitBetween(from, to time.Time) (tencentProfitReport, bool, error) {
	if today := tencentNow().In(billingExportZone); to.After(today) {
		to = today
	}
	days := []string{}
	for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
		days = append(days, d.Format("2006-01-02"))
	}
	rows, warnings, computing, err := tencentCachedUsage(from, to)
	if err != nil {
		return tencentProfitReport{}, false, err
	}
	costs, err := loadTencentAccountCosts()
	if err != nil {
		return tencentProfitReport{}, false, err
	}
	discounts, err := loadTencentChannelDiscounts()
	if err != nil {
		return tencentProfitReport{}, false, err
	}
	r := buildTencentProfit(rows, days, costs, discounts, tencentPlatformLabels(), supplierFxRate(), tencentProfitLossRate())
	r.From, r.To = from.Format("2006-01-02"), to.Format("2006-01-02")
	r.Warnings = warnings
	return r, computing, nil
}

// ---- Handlers ----

// handleTencentProfit answers ?from=&to= (Beijing YYYY-MM-DD, inclusive;
// default this month to today): per day, platform, channel and account, the
// used, cost and revenue USD, with what is missing a cost or discount. For
// prod's profit report (X-API-Key) and the 成本与折扣 page.
func handleTencentProfit(c *gin.Context) {
	today := tencentNow().In(billingExportZone)
	parse := func(name string, fallback time.Time) (time.Time, bool) {
		raw := strings.TrimSpace(c.Query(name))
		if raw == "" {
			return fallback, true
		}
		t, err := time.ParseInLocation("2006-01-02", raw, billingExportZone)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": name + " 须为 YYYY-MM-DD"})
			return time.Time{}, false
		}
		return t, true
	}
	day := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, billingExportZone)
	from, ok := parse("from", time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, billingExportZone))
	if !ok {
		return
	}
	to, ok := parse("to", day)
	if !ok {
		return
	}
	switch {
	case to.Before(from):
		c.JSON(http.StatusBadRequest, gin.H{"error": "to 不能早于 from"})
		return
	case from.After(day):
		c.JSON(http.StatusBadRequest, gin.H{"error": "from 不能晚于今天"})
		return
	case to.Sub(from) >= tencentProfitMaxDays*24*time.Hour:
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("一次最多查询 %d 天", tencentProfitMaxDays)})
		return
	}
	r, computing, err := tencentProfitBetween(from, to)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"report": r, "computing": computing})
}

// tencentCostAccount is one account on the 成本与折扣 page.
type tencentCostAccount struct {
	Platform      string   `json:"platform"`
	PlatformLabel string   `json:"platform_label"`
	AccountID     string   `json:"account_id"`
	AccountName   string   `json:"account_name"`
	Vendors       string   `json:"vendors"`
	UsedUSD       float64  `json:"used_usd"`
	UnitPriceCNY  *float64 `json:"unit_price_cny"`
	UpdatedAt     int64    `json:"updated_at"`
	Missing       bool     `json:"missing"` // used this month without a cost
}

// tencentCostChannel is one channel on the 成本与折扣 page.
type tencentCostChannel struct {
	Vendor          string                 `json:"vendor"`
	UsedUSD         float64                `json:"used_usd"`
	CurrentDiscount *float64               `json:"current_discount"` // in force on the month's last day shown
	History         []tencentDatedDiscount `json:"history"`
	Missing         bool                   `json:"missing"` // used on days no discount covers
	MissingDays     []string               `json:"missing_days"`
}

// handleTencentCostsGet lists the month's accounts and channels (?month,
// default this month): those with usage and those already configured, with
// their cost or discount and what is missing, plus the month's profit.
func handleTencentCostsGet(c *gin.Context) {
	month, ok := tencentUsageMonth(c)
	if !ok {
		return
	}
	end := month.AddDate(0, 1, -1)
	if today := tencentNow().In(billingExportZone); end.After(today) {
		end = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, billingExportZone)
	}
	if end.Before(month) {
		end = month
	}
	r, computing, err := tencentProfitBetween(month, end)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	costs, err := loadTencentAccountCosts()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	discounts, err := loadTencentChannelDiscounts()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	labels := tencentPlatformLabels()

	accounts := []tencentCostAccount{}
	seen := map[tencentAccountKey]bool{}
	for _, l := range r.ByAccount {
		k := tencentAccountKey{l.Platform, l.Account}
		seen[k] = true
		accounts = append(accounts, tencentCostAccount{Platform: l.Platform, PlatformLabel: l.PlatformLabel, AccountID: l.Account,
			AccountName: l.AccountName, Vendors: l.Vendor, UsedUSD: l.UsedUSD, UnitPriceCNY: l.UnitPriceCNY,
			UpdatedAt: costs[k].UpdatedAt, Missing: l.MissingCost})
	}
	for k, cost := range costs {
		if seen[k] {
			continue
		}
		price := cost.UnitPriceCNY
		accounts = append(accounts, tencentCostAccount{Platform: k.Platform, PlatformLabel: cmp.Or(labels[k.Platform], k.Platform),
			AccountID: k.Account, AccountName: cost.AccountName, UnitPriceCNY: &price, UpdatedAt: cost.UpdatedAt})
	}
	platformOrder := func(p string) int { return slices.Index(tencentPlatforms, p) }
	slices.SortFunc(accounts, func(a, b tencentCostAccount) int {
		return cmp.Or(cmp.Compare(platformOrder(a.Platform), platformOrder(b.Platform)),
			cmp.Compare(len(a.AccountID), len(b.AccountID)), cmp.Compare(a.AccountID, b.AccountID))
	})

	channels := []tencentCostChannel{}
	vendors := map[string]bool{}
	missingDays := map[string][]string{}
	for _, m := range r.MissingDiscount {
		missingDays[m.Vendor] = m.Days
	}
	add := func(vendor string, used float64, missing bool) {
		vendors[vendor] = true
		ch := tencentCostChannel{Vendor: vendor, UsedUSD: used, History: discounts[vendor], Missing: missing, MissingDays: missingDays[vendor]}
		if ch.History == nil {
			ch.History = []tencentDatedDiscount{}
		}
		if ch.MissingDays == nil {
			ch.MissingDays = []string{}
		}
		if d, ok := tencentDiscountOn(discounts[vendor], end.Format("2006-01-02")); ok {
			ch.CurrentDiscount = &d
		}
		channels = append(channels, ch)
	}
	for _, l := range r.ByChannel {
		add(l.Vendor, l.UsedUSD, l.MissingDiscount)
	}
	for vendor := range discounts {
		if !vendors[vendor] {
			add(vendor, 0, false)
		}
	}
	slices.SortFunc(channels, func(a, b tencentCostChannel) int { return cmp.Compare(a.Vendor, b.Vendor) })

	c.JSON(http.StatusOK, gin.H{
		"month":     month.Format("2006-01"),
		"fx_rate":   r.FxRate,
		"computing": computing,
		"accounts":  accounts,
		"channels":  channels,
		"profit":    r,
		"platforms": labels,
	})
}

// handleTencentCostsSet stores account costs in one go: items of {platform,
// account_id, account_name, unit_price_cny}; a null unit_price_cny removes
// the account's cost.
func handleTencentCostsSet(c *gin.Context) {
	var body struct {
		Items []struct {
			Platform     string   `json:"platform"`
			AccountID    string   `json:"account_id"`
			AccountName  string   `json:"account_name"`
			UnitPriceCNY *float64 `json:"unit_price_cny"`
		} `json:"items"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || len(body.Items) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	for _, it := range body.Items {
		switch {
		case !slices.Contains(tencentPlatforms, it.Platform):
			c.JSON(http.StatusBadRequest, gin.H{"error": "unknown platform " + it.Platform})
			return
		case strings.TrimSpace(it.AccountID) == "":
			c.JSON(http.StatusBadRequest, gin.H{"error": "account_id 不能为空"})
			return
		case it.UnitPriceCNY != nil && (*it.UnitPriceCNY < 0 || *it.UnitPriceCNY > 100):
			c.JSON(http.StatusBadRequest, gin.H{"error": "成本单价须在 0–100 元/美元之间"})
			return
		}
	}
	tx, err := db.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer tx.Rollback()
	now, by := time.Now().Unix(), tencentCallerID(c)
	for _, it := range body.Items {
		account := strings.TrimSpace(it.AccountID)
		if it.UnitPriceCNY == nil {
			_, err = tx.Exec(`DELETE FROM rs_tencent_account_cost WHERE platform = $1 AND account_id = $2`, it.Platform, account)
		} else {
			_, err = tx.Exec(`
				INSERT INTO rs_tencent_account_cost (platform, account_id, unit_price_cny, account_name, updated_at, updated_by)
				VALUES ($1, $2, $3, $4, $5, $6)
				ON CONFLICT (platform, account_id) DO UPDATE SET unit_price_cny = EXCLUDED.unit_price_cny,
				  account_name = CASE WHEN EXCLUDED.account_name = '' THEN rs_tencent_account_cost.account_name ELSE EXCLUDED.account_name END,
				  updated_at = EXCLUDED.updated_at, updated_by = EXCLUDED.updated_by`,
				it.Platform, account, *it.UnitPriceCNY, strings.TrimSpace(it.AccountName), now, by)
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "updated": len(body.Items)})
}

// handleTencentDiscountsSet stores channel discounts: items of {vendor,
// effective_date, discount}, each replacing that vendor's discount of that
// date.
func handleTencentDiscountsSet(c *gin.Context) {
	var body struct {
		Items []struct {
			Vendor        string  `json:"vendor"`
			EffectiveDate string  `json:"effective_date"`
			Discount      float64 `json:"discount"`
		} `json:"items"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || len(body.Items) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	for _, it := range body.Items {
		switch {
		case strings.TrimSpace(it.Vendor) == "":
			c.JSON(http.StatusBadRequest, gin.H{"error": "渠道不能为空"})
			return
		case !tencentDateRe.MatchString(it.EffectiveDate):
			c.JSON(http.StatusBadRequest, gin.H{"error": "生效日期须为 YYYY-MM-DD"})
			return
		case it.Discount <= 0 || it.Discount > 5:
			c.JSON(http.StatusBadRequest, gin.H{"error": "折扣须大于 0、不超过 5（如 0.85）"})
			return
		}
		if _, err := time.Parse("2006-01-02", it.EffectiveDate); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "生效日期须为 YYYY-MM-DD"})
			return
		}
	}
	tx, err := db.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer tx.Rollback()
	now, by := time.Now().Unix(), tencentCallerID(c)
	for _, it := range body.Items {
		if _, err := tx.Exec(`
			INSERT INTO rs_tencent_channel_discount (vendor, effective_date, discount, updated_at, updated_by)
			VALUES ($1, $2::date, $3, $4, $5)
			ON CONFLICT (vendor, effective_date) DO UPDATE SET discount = EXCLUDED.discount,
			  updated_at = EXCLUDED.updated_at, updated_by = EXCLUDED.updated_by`,
			strings.TrimSpace(it.Vendor), it.EffectiveDate, it.Discount, now, by); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "updated": len(body.Items)})
}

// handleTencentDiscountDelete removes a vendor's discount of one date
// (?vendor=&effective_date=); the previous one then holds from that date.
func handleTencentDiscountDelete(c *gin.Context) {
	vendor, date := strings.TrimSpace(c.Query("vendor")), c.Query("effective_date")
	if vendor == "" || !tencentDateRe.MatchString(date) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "vendor 与 effective_date（YYYY-MM-DD）必填"})
		return
	}
	res, err := db.Exec(`DELETE FROM rs_tencent_channel_discount WHERE vendor = $1 AND effective_date = $2::date`, vendor, date)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "没有该日期的折扣"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// handleTencentProfitSettingsGet shows the 磨损率 in force.
func handleTencentProfitSettingsGet(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"loss_rate": tencentProfitLossRate(), "default_loss_rate": tencentDefaultLossRate})
}

// handleTencentProfitSettingsSet stores {loss_rate} (a fraction in [0, 1));
// the next report uses it.
func handleTencentProfitSettingsSet(c *gin.Context) {
	var body struct {
		LossRate *float64 `json:"loss_rate"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.LossRate == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	if *body.LossRate < 0 || *body.LossRate >= 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "磨损率须在 0–1 之间（如 0.105 表示 10.5%）"})
		return
	}
	if err := supplierConfigSet(cfgTencentProfitLossRate, strconv.FormatFloat(*body.LossRate, 'f', -1, 64)); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	handleTencentProfitSettingsGet(c)
}
