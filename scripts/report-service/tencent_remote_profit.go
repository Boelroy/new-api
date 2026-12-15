package main

// 利润报表 · 腾讯一站: prod's profit report (handleProfitDaily) reads the
// 腾讯一站 profit of the dev report-service that runs it, over HTTP:
// GET {base}/api/tencent/profit?from=&to= with X-API-Key (tencent_profit.go).
// The base URL and API key are set by a super admin (report_config; the key
// is stored encrypted and never sent back). dev prices cost at its own fx
// rate, so its USD figures are taken as they are. The section is folded into
// the report's daily rows and totals like Remote Channels; when it is not
// configured or dev fails, the rest of the report is unaffected and the
// section carries the error.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	cfgTencentRemoteBaseURL = "tencent_remote_base_url"
	// cfgTencentRemoteAPIKey holds the key encrypted (encryptRemoteToken).
	cfgTencentRemoteAPIKey = "tencent_remote_api_key_enc"

	// tencentRemoteChunkDays keeps each request within dev's per-query limit
	// (tencentProfitMaxDays).
	tencentRemoteChunkDays = 90
)

// tencentRemoteTimeout bounds the whole fetch; tests shorten it.
var tencentRemoteTimeout = 20 * time.Second

// ProfitTencentRow is one channel or account of the 腾讯一站 section.
// ProfitRate is profit ÷ used, as elsewhere in the report.
type ProfitTencentRow struct {
	Key             string   `json:"key"`
	Label           string   `json:"label"`
	Platform        string   `json:"platform,omitempty"`
	PlatformLabel   string   `json:"platform_label,omitempty"`
	Vendor          string   `json:"vendor,omitempty"`
	Account         string   `json:"account,omitempty"`
	AccountName     string   `json:"account_name,omitempty"`
	UnitPriceCNY    *float64 `json:"unit_price_cny,omitempty"`
	MissingCost     bool     `json:"missing_cost"`
	MissingDiscount bool     `json:"missing_discount"`
	UsedUSD         float64  `json:"used_usd"`
	CostUSD         float64  `json:"cost_usd"`
	GrossRevenueUSD float64  `json:"gross_revenue_usd"`
	LossUSD         float64  `json:"loss_usd"`
	RevenueUSD      float64  `json:"revenue_usd"` // actual: gross less loss
	ProfitUSD       float64  `json:"profit_usd"`
	ProfitRate      float64  `json:"profit_rate"`
}

// ProfitTencent is the profit report's 腾讯一站 section.
type ProfitTencent struct {
	Configured bool     `json:"configured"`
	Error      string   `json:"error,omitempty"`
	Computing  bool     `json:"computing"`
	Warnings   []string `json:"warnings"`
	// LossRate is dev's 磨损率; 0 when dev predates it (no loss taken).
	LossRate        float64                  `json:"loss_rate"`
	UsedUSD         float64                  `json:"used_usd"`
	CostUSD         float64                  `json:"cost_usd"`
	GrossRevenueUSD float64                  `json:"gross_revenue_usd"`
	LossUSD         float64                  `json:"loss_usd"`
	RevenueUSD      float64                  `json:"revenue_usd"` // actual: gross less loss
	ProfitUSD       float64                  `json:"profit_usd"`
	ProfitRate      float64                  `json:"profit_rate"`
	ByChannel       []ProfitTencentRow       `json:"by_channel"`
	ByAccount       []ProfitTencentRow       `json:"by_account"`
	MissingCost     []tencentMissingCost     `json:"missing_cost"`
	MissingDiscount []tencentMissingDiscount `json:"missing_discount"`
}

// tencentRemoteSettings reads the configured dev base URL and API key.
func tencentRemoteSettings() (baseURL, apiKey string, err error) {
	baseURL = strings.TrimRight(strings.TrimSpace(supplierConfigGet(cfgTencentRemoteBaseURL)), "/")
	apiKey, err = decryptRemoteToken(supplierConfigGet(cfgTencentRemoteAPIKey))
	return baseURL, apiKey, err
}

// fetchTencentRemoteProfit asks dev for the Beijing days [from, to]
// (YYYY-MM-DD), one request per tencentRemoteChunkDays.
func fetchTencentRemoteProfit(ctx context.Context, baseURL, apiKey string, from, to time.Time) ([]tencentProfitReport, bool, error) {
	reports := []tencentProfitReport{}
	computing := false
	for chunk := from; !chunk.After(to); chunk = chunk.AddDate(0, 0, tencentRemoteChunkDays) {
		last := chunk.AddDate(0, 0, tencentRemoteChunkDays-1)
		if last.After(to) {
			last = to
		}
		q := url.Values{"from": {chunk.Format("2006-01-02")}, "to": {last.Format("2006-01-02")}}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/tencent/profit?"+q.Encode(), nil)
		if err != nil {
			return nil, false, err
		}
		req.Header.Set("X-API-Key", apiKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, false, err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if err != nil {
			return nil, false, err
		}
		if resp.StatusCode != http.StatusOK {
			var e struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal(body, &e)
			msg := e.Error
			if msg == "" {
				msg = strings.TrimSpace(string(body[:min(len(body), 200)]))
			}
			return nil, false, fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
		}
		var parsed struct {
			Report    tencentProfitReport `json:"report"`
			Computing bool                `json:"computing"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, false, fmt.Errorf("unexpected response: %w", err)
		}
		reports = append(reports, parsed.Report)
		computing = computing || parsed.Computing
	}
	return reports, computing, nil
}

// loadTencentRemoteProfit builds the 腾讯一站 section of the report days
// [start, end] and its per-day totals to fold into the report. A section
// that is not configured or failed has no days.
func loadTencentRemoteProfit(start, end string) (ProfitTencent, map[string]tencentProfitAmount) {
	s := ProfitTencent{Warnings: []string{}, ByChannel: []ProfitTencentRow{}, ByAccount: []ProfitTencentRow{},
		MissingCost: []tencentMissingCost{}, MissingDiscount: []tencentMissingDiscount{}}
	baseURL, apiKey, err := tencentRemoteSettings()
	if err != nil {
		s.Configured, s.Error = true, "API key 解密失败，请重新填写"
		return s, nil
	}
	if baseURL == "" || apiKey == "" {
		return s, nil
	}
	s.Configured = true
	from, err1 := time.ParseInLocation("2006-01-02", start, billingExportZone)
	to, err2 := time.ParseInLocation("2006-01-02", end, billingExportZone)
	if err1 != nil || err2 != nil || to.Before(from) {
		s.Error = "日期区间无效"
		return s, nil
	}
	// dev answers up to its today; a range wholly after it has nothing.
	if today := time.Now().In(billingExportZone); from.After(today) {
		return s, map[string]tencentProfitAmount{}
	} else if to.After(today) {
		to = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, billingExportZone)
	}
	ctx, cancel := context.WithTimeout(context.Background(), tencentRemoteTimeout)
	defer cancel()
	reports, computing, err := fetchTencentRemoteProfit(ctx, baseURL, apiKey, from, to)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("请求超时（%s）", tencentRemoteTimeout)
		}
		s.Error = "腾讯一站数据获取失败：" + err.Error()
		return s, nil
	}
	s.Computing = computing
	return mergeTencentRemoteReports(s, reports)
}

// tencentGrossLoss is an amount's gross revenue and loss; a dev that predates
// the loss rate sends neither, and its revenue is the gross with no loss.
func tencentGrossLoss(a tencentProfitAmount) (gross, loss float64) {
	if a.GrossRevenueUSD == 0 && a.LossUSD == 0 {
		return a.RevenueUSD, 0
	}
	return a.GrossRevenueUSD, a.LossUSD
}

// mergeTencentRemoteReports adds up dev's reports (one per chunk) into the
// section and its per-day totals.
func mergeTencentRemoteReports(s ProfitTencent, reports []tencentProfitReport) (ProfitTencent, map[string]tencentProfitAmount) {
	perDay := map[string]tencentProfitAmount{}
	rowIndex := map[string]int{}
	addRow := func(rows *[]ProfitTencentRow, prefix string, l tencentProfitLine) {
		i, ok := rowIndex[prefix+l.Key]
		if !ok {
			i = len(*rows)
			rowIndex[prefix+l.Key] = i
			*rows = append(*rows, ProfitTencentRow{Key: l.Key, Label: l.Label, Platform: l.Platform, PlatformLabel: l.PlatformLabel,
				Vendor: l.Vendor, Account: l.Account, AccountName: l.AccountName})
		}
		r := &(*rows)[i]
		gross, loss := tencentGrossLoss(l.tencentProfitAmount)
		r.UsedUSD += l.UsedUSD
		r.CostUSD += l.CostUSD
		r.GrossRevenueUSD += gross
		r.LossUSD += loss
		r.RevenueUSD += gross - loss
		r.MissingCost = r.MissingCost || l.MissingCost
		r.MissingDiscount = r.MissingDiscount || l.MissingDiscount
		if l.UnitPriceCNY != nil {
			r.UnitPriceCNY = l.UnitPriceCNY
		}
	}
	missingCost := map[string]int{}
	missingDiscount := map[string]int{}
	for _, rep := range reports {
		s.Warnings = append(s.Warnings, rep.Warnings...)
		s.LossRate = rep.LossRate
		for _, d := range rep.Daily {
			gross, loss := tencentGrossLoss(d.tencentProfitAmount)
			a := perDay[d.Date]
			a.add(d.UsedUSD, d.CostUSD, gross, loss)
			perDay[d.Date] = a
			s.UsedUSD += d.UsedUSD
			s.CostUSD += d.CostUSD
			s.GrossRevenueUSD += gross
			s.LossUSD += loss
			s.RevenueUSD += gross - loss
		}
		for _, l := range rep.ByChannel {
			addRow(&s.ByChannel, "c|", l)
		}
		for _, l := range rep.ByAccount {
			addRow(&s.ByAccount, "a|", l)
		}
		for _, m := range rep.MissingCost {
			k := m.Platform + "|" + m.Account
			if i, ok := missingCost[k]; ok {
				s.MissingCost[i].UsedUSD += m.UsedUSD
				continue
			}
			missingCost[k] = len(s.MissingCost)
			s.MissingCost = append(s.MissingCost, m)
		}
		for _, m := range rep.MissingDiscount {
			if i, ok := missingDiscount[m.Vendor]; ok {
				s.MissingDiscount[i].UsedUSD += m.UsedUSD
				s.MissingDiscount[i].Days = append(s.MissingDiscount[i].Days, m.Days...)
				continue
			}
			missingDiscount[m.Vendor] = len(s.MissingDiscount)
			m.Days = slices.Clone(m.Days)
			s.MissingDiscount = append(s.MissingDiscount, m)
		}
	}
	finish := func(used, cost, revenue *float64, profit, rate *float64) {
		*used, *cost, *revenue = roundTo(*used, 4), roundTo(*cost, 4), roundTo(*revenue, 4)
		*profit = roundTo(*revenue-*cost, 4)
		*rate = 0
		if *used > 0 {
			*rate = roundTo((*revenue-*cost) / *used, 4)
		}
	}
	for _, rows := range [][]ProfitTencentRow{s.ByChannel, s.ByAccount} {
		for i := range rows {
			r := &rows[i]
			finish(&r.UsedUSD, &r.CostUSD, &r.RevenueUSD, &r.ProfitUSD, &r.ProfitRate)
			r.GrossRevenueUSD, r.LossUSD = roundTo(r.GrossRevenueUSD, 4), roundTo(r.LossUSD, 4)
		}
	}
	finish(&s.UsedUSD, &s.CostUSD, &s.RevenueUSD, &s.ProfitUSD, &s.ProfitRate)
	s.GrossRevenueUSD, s.LossUSD = roundTo(s.GrossRevenueUSD, 4), roundTo(s.LossUSD, 4)
	return s, perDay
}

// ---- Settings ----

// handleTencentRemoteSettingsGet shows the dev base URL and whether a key is
// set; the key itself is never returned.
func handleTencentRemoteSettingsGet(c *gin.Context) {
	baseURL, apiKey, err := tencentRemoteSettings()
	c.JSON(http.StatusOK, gin.H{
		"base_url":    baseURL,
		"api_key_set": supplierConfigGet(cfgTencentRemoteAPIKey) != "",
		"configured":  err == nil && baseURL != "" && apiKey != "",
	})
}

// handleTencentRemoteSettingsSet stores {base_url?, api_key?, clear_api_key?};
// a blank api_key keeps the stored one.
func handleTencentRemoteSettingsSet(c *gin.Context) {
	var body struct {
		BaseURL     *string `json:"base_url"`
		APIKey      *string `json:"api_key"`
		ClearAPIKey bool    `json:"clear_api_key"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	writes := map[string]string{}
	if body.BaseURL != nil {
		u := strings.TrimRight(strings.TrimSpace(*body.BaseURL), "/")
		if u != "" {
			parsed, err := url.Parse(u)
			if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "地址须为 http(s)://host[:port][/path]"})
				return
			}
		}
		writes[cfgTencentRemoteBaseURL] = u
	}
	if body.APIKey != nil && strings.TrimSpace(*body.APIKey) != "" {
		enc, err := encryptRemoteToken(strings.TrimSpace(*body.APIKey))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "encrypt failed"})
			return
		}
		writes[cfgTencentRemoteAPIKey] = enc
	}
	if body.ClearAPIKey {
		writes[cfgTencentRemoteAPIKey] = ""
	}
	for k, v := range writes {
		if err := supplierConfigSet(k, v); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save settings"})
			return
		}
	}
	handleTencentRemoteSettingsGet(c)
}
