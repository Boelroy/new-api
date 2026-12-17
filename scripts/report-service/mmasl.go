package main

// mm-asl「供应商工作台」portal integration.
//
// The portal is a self-built JSON app (index.html + app.js) behind a
// self-signed HTTPS cert on a bare IP. POST /api/login {username,password}
// sets a session cookie; every later call carries it, there is no CSRF
// header, and an expired session answers 401. Errors come back as
// {error, code, daily_quota}.
//
// report-service acts as a scoped proxy for supplier_mmasl users (and
// admins): it holds ONE shared portal supplier login server-side and exposes
// /api/mmasl/*. The portal sees every submission as that one supplier, so
// per-user ownership is tracked locally in rs_mmasl_submission (keyed by the
// portal submission id) and enforced here. Usage access follows the receipt
// accounts (resources) of the caller's own submissions.
//
// Mirrors gynh.go (config in report_config, mutex-guarded session cache,
// re-login once on 401). The login lives only in report_config, written by
// the admin settings endpoint (no env); it never reaches the browser or the
// logs.

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// report_config keys for the admin-editable mm-asl login.
const (
	cfgMmaslBaseURL  = "mmasl_base_url"
	cfgMmaslUsername = "mmasl_username"
	cfgMmaslPassword = "mmasl_password"
)

// Built-in portal address and supplier account, used until an admin saves
// others. The password has no default: it is only ever set through settings.
const (
	mmaslDefaultBaseURL  = "https://8.217.231.37:23201"
	mmaslDefaultUsername = "mm-asl"
)

func mmaslSetting(key, fallback string) string {
	if v := supplierConfigGet(key); strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func effectiveMmaslBaseURL() string {
	return strings.TrimRight(strings.TrimSpace(mmaslSetting(cfgMmaslBaseURL, mmaslDefaultBaseURL)), "/")
}

func effectiveMmaslUsername() string {
	return strings.TrimSpace(mmaslSetting(cfgMmaslUsername, mmaslDefaultUsername))
}

func effectiveMmaslPassword() string {
	return supplierConfigGet(cfgMmaslPassword)
}

func mmaslConfigured() bool {
	return effectiveMmaslBaseURL() != "" && effectiveMmaslUsername() != "" && strings.TrimSpace(effectiveMmaslPassword()) != ""
}

// mmaslHTTPClient talks to a portal on a bare IP with a self-signed cert, so
// TLS verification is intentionally skipped (as for supplierHTTPClient).
var mmaslHTTPClient = &http.Client{
	Timeout: 60 * time.Second,
	Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	},
}

// ---- session cache ----

var (
	mmaslMu      sync.Mutex
	mmaslCookies []*http.Cookie
	mmaslExpiry  time.Time
)

// mmaslLogin runs the shared login and returns the session cookies.
func mmaslLogin() ([]*http.Cookie, time.Time, error) {
	if !mmaslConfigured() {
		return nil, time.Time{}, errors.New("mmasl base url / username / password not configured")
	}
	body, _ := json.Marshal(map[string]string{
		"username": effectiveMmaslUsername(),
		"password": effectiveMmaslPassword(),
	})
	req, err := http.NewRequest(http.MethodPost, effectiveMmaslBaseURL()+"/api/login", bytes.NewReader(body))
	if err != nil {
		return nil, time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := mmaslHTTPClient.Do(req)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, time.Time{}, fmt.Errorf("login: %s", mmaslPortalError(respBody).Error)
	}
	var cookies []*http.Cookie
	// Without a cookie lifetime the session is refreshed on the first 401.
	exp := time.Now().Add(12 * time.Hour)
	for _, ck := range resp.Cookies() {
		if ck.Value == "" {
			continue
		}
		cookies = append(cookies, &http.Cookie{Name: ck.Name, Value: ck.Value})
		if ck.MaxAge > 0 {
			exp = time.Now().Add(time.Duration(ck.MaxAge) * time.Second)
		} else if !ck.Expires.IsZero() {
			exp = ck.Expires
		}
	}
	if len(cookies) == 0 {
		return nil, time.Time{}, errors.New("login: no session cookie")
	}
	return cookies, exp.Add(-5 * time.Minute), nil
}

func getMmaslSession() ([]*http.Cookie, error) {
	mmaslMu.Lock()
	defer mmaslMu.Unlock()
	if len(mmaslCookies) > 0 && time.Now().Before(mmaslExpiry) {
		return mmaslCookies, nil
	}
	cookies, exp, err := mmaslLogin()
	if err != nil {
		return nil, err
	}
	mmaslCookies, mmaslExpiry = cookies, exp
	return cookies, nil
}

func forceMmaslRelogin() {
	mmaslMu.Lock()
	mmaslCookies, mmaslExpiry = nil, time.Time{}
	mmaslMu.Unlock()
}

func mmaslRawRequest(method, path string, cookies []*http.Cookie, jsonBody []byte) (int, []byte, error) {
	var reader io.Reader
	if jsonBody != nil {
		reader = bytes.NewReader(jsonBody)
	}
	req, err := http.NewRequest(method, effectiveMmaslBaseURL()+"/api"+path, reader)
	if err != nil {
		return 0, nil, err
	}
	for _, ck := range cookies {
		req.AddCookie(ck)
	}
	req.Header.Set("Accept", "application/json")
	if jsonBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := mmaslHTTPClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}

// mmaslProxy issues an authenticated portal call, re-logging in once on a 401
// (expired session, or the portal revoked it).
func mmaslProxy(method, path string, jsonBody []byte) (int, []byte, error) {
	cookies, err := getMmaslSession()
	if err != nil {
		return 0, nil, err
	}
	st, body, err := mmaslRawRequest(method, path, cookies, jsonBody)
	if err != nil || st != http.StatusUnauthorized {
		return st, body, err
	}
	forceMmaslRelogin()
	if cookies, err = getMmaslSession(); err != nil {
		return 0, nil, err
	}
	return mmaslRawRequest(method, path, cookies, jsonBody)
}

// mmaslPortalErr is the portal's error body. Code is daily_limit_exceeded,
// submission_conflict or forward_result_pending on a submit.
type mmaslPortalErr struct {
	Error      string          `json:"error"`
	Code       string          `json:"code,omitempty"`
	DailyQuota json.RawMessage `json:"daily_quota,omitempty"`
}

func mmaslPortalError(body []byte) mmaslPortalErr {
	var e mmaslPortalErr
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		return e
	}
	e.Error = strings.TrimSpace(string(body))
	if e.Error == "" {
		e.Error = "upstream error"
	}
	return e
}

// writeMmaslPortalError relays a non-2xx portal answer. A portal 4xx is a
// definite answer and goes out as 422 with its code and daily_quota; a 5xx
// (or 401 after the re-login) means the result is unknown and goes out as
// 502. Never a raw 5xx relay, which Cloudflare would swap for its own page.
func writeMmaslPortalError(c *gin.Context, st int, body []byte) {
	e := mmaslPortalError(body)
	out := gin.H{"error": e.Error, "portal_status": st}
	if e.Code != "" {
		out["code"] = e.Code
	}
	if len(e.DailyQuota) > 0 && string(e.DailyQuota) != "null" {
		out["daily_quota"] = e.DailyQuota
	}
	status := http.StatusBadGateway
	if st >= 400 && st < 500 && st != http.StatusUnauthorized {
		status = http.StatusUnprocessableEntity
	}
	c.JSON(status, out)
}

// mmaslGetJSON GETs a portal endpoint and decodes it, writing the error
// response on failure.
func mmaslGetJSON(c *gin.Context, path string, out any) bool {
	st, body, err := mmaslProxy(http.MethodGet, path, nil)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return false
	}
	if st < 200 || st >= 300 {
		writeMmaslPortalError(c, st, body)
		return false
	}
	if err := json.Unmarshal(body, out); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "unexpected portal response"})
		return false
	}
	return true
}

func requireMmaslConfigured(c *gin.Context) bool {
	if mmaslConfigured() {
		return true
	}
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": "mmasl not configured"})
	return false
}

// mmaslIDString renders a portal id (string or JSON number) as text.
func mmaslIDString(v any) string {
	switch n := v.(type) {
	case string:
		return strings.TrimSpace(n)
	case float64:
		return strconv.FormatFloat(n, 'f', -1, 64)
	case json.Number:
		return n.String()
	}
	return ""
}

// ---- providers (from the portal's submit form) ----

type mmaslProvider struct {
	Value string `json:"value"`
	Label string `json:"label"`
	// KeyMode is single (api_key), adc (Google ADC JSON) or batch (智谱,
	// 1-20 api_keys per submit).
	KeyMode       string   `json:"key_mode"`
	NeedsEndpoint bool     `json:"needs_endpoint"`
	Regions       []string `json:"regions,omitempty"`
	// ProxyOptions: the proxy region comes from /proxy-options instead of
	// free text.
	ProxyOptions bool     `json:"proxy_options"`
	ProxyTypes   []string `json:"proxy_types"`
	DefaultRPM   int      `json:"default_rpm"`
}

var mmaslProviders = []mmaslProvider{
	{Value: "azure_openai", Label: "Azure OpenAI", KeyMode: "single", NeedsEndpoint: true, ProxyTypes: []string{"bind_multi", "bind_single"}, DefaultRPM: 5000},
	{Value: "aws_third", Label: "AWS Bedrock（ARN）", KeyMode: "single", NeedsEndpoint: true, Regions: []string{"SG", "US", "JP", "TW"}, ProxyTypes: []string{"bind_multi", "bind_single"}, DefaultRPM: 5000},
	{Value: "google", Label: "Google", KeyMode: "adc", Regions: []string{"US", "SG", "TW", "JP", "MY", "ID", "UK"}, ProxyOptions: true, ProxyTypes: []string{"bind_single", "bind_multi", "bind_custom"}, DefaultRPM: 1000},
	{Value: "openrouter", Label: "OpenRouter", KeyMode: "single", ProxyTypes: []string{"bind_multi", "bind_single"}, DefaultRPM: 5000},
	{Value: "zhipu", Label: "智谱（Zhipu）", KeyMode: "batch", ProxyOptions: true, ProxyTypes: []string{"bind_single", "bind_multi"}, DefaultRPM: 5000},
}

func findMmaslProvider(value string) (mmaslProvider, bool) {
	for _, p := range mmaslProviders {
		if p.Value == value {
			return p, true
		}
	}
	return mmaslProvider{}, false
}

// ---- ownership ----

// mmaslOwnership maps portal submissions and receipt accounts to the
// report-service user who submitted them. The portal only knows the shared
// login, so rs_mmasl_submission is the only source of per-user ownership.
type mmaslOwnership struct {
	isAdmin bool
	uid     int64
	// submissions: portal submission id -> uploader username, for the
	// caller's rows (every row for admins).
	submissions map[string]string
	// accounts: receipt (internal) account id -> uploader username, built
	// from the resources of the submissions above.
	accounts map[string]string
}

// visibleSubmission reports whether the caller may see a portal submission
// and who submitted it (blank for rows created on the portal directly).
func (o mmaslOwnership) visibleSubmission(id string) (string, bool) {
	if owner, ok := o.submissions[id]; ok {
		return owner, true
	}
	return "", o.isAdmin
}

// visibleAccount reports whether the caller may see a receipt account's
// usage and who owns it.
func (o mmaslOwnership) visibleAccount(id string) (string, bool) {
	if owner, ok := o.accounts[id]; ok && id != "" {
		return owner, true
	}
	return "", o.isAdmin
}

// addAccounts records the receipt accounts of the caller's portal
// submissions.
func (o mmaslOwnership) addAccounts(list []map[string]any) {
	for _, entry := range list {
		owner, ok := o.submissions[mmaslIDString(entry["id"])]
		if !ok {
			continue
		}
		resources, _ := entry["resources"].([]any)
		for _, r := range resources {
			res, _ := r.(map[string]any)
			if id := mmaslIDString(res["id"]); id != "" {
				o.accounts[id] = owner
			}
		}
	}
}

type mmaslLocalRow struct {
	PortalID   string
	Owner      string
	Provider   string
	Models     string
	KeyHint    string
	Status     string
	PlatformID string
	Message    string
	CreatedAt  int64
}

// loadMmaslLocal loads the caller's local submission rows: every row for
// admins, only their own for a supplier_mmasl user. ok=false means the
// response was already written.
func loadMmaslLocal(c *gin.Context) (mmaslOwnership, []mmaslLocalRow, bool) {
	roleAny, _ := c.Get("role")
	role, _ := roleAny.(int)
	o := mmaslOwnership{
		isAdmin:     role >= minAdminRole,
		uid:         callerUserID(c),
		submissions: map[string]string{},
		accounts:    map[string]string{},
	}
	if !o.isAdmin && o.uid <= 0 {
		c.JSON(http.StatusForbidden, gin.H{"error": "mmasl: cannot resolve uploader identity"})
		return o, nil, false
	}
	query := `SELECT s.portal_submission_id, COALESCE(u.username, ''), s.provider, s.models, s.key_hint,
	                 s.status, s.platform_id, s.message, s.created_at
	            FROM rs_mmasl_submission s LEFT JOIN rs_auth_user u ON u.id = s.uploaded_by`
	var args []any
	if !o.isAdmin {
		query += ` WHERE s.uploaded_by = $1`
		args = append(args, o.uid)
	}
	query += ` ORDER BY s.id DESC`
	rows, err := db.Query(query, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return o, nil, false
	}
	defer rows.Close()
	var local []mmaslLocalRow
	for rows.Next() {
		var r mmaslLocalRow
		if err := rows.Scan(&r.PortalID, &r.Owner, &r.Provider, &r.Models, &r.KeyHint, &r.Status, &r.PlatformID, &r.Message, &r.CreatedAt); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return o, nil, false
		}
		o.submissions[r.PortalID] = r.Owner
		local = append(local, r)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return o, nil, false
	}
	return o, local, true
}

type mmaslSubmissionsPage struct {
	Mode       string           `json:"mode"`
	DailyQuota json.RawMessage  `json:"daily_quota"`
	List       []map[string]any `json:"list"`
}

// loadMmaslOwnership loads the caller's rows and the portal's submission
// list, refreshes the local status of the caller's rows, and fills the
// owned receipt accounts.
func loadMmaslOwnership(c *gin.Context) (mmaslOwnership, []mmaslLocalRow, mmaslSubmissionsPage, bool) {
	var page mmaslSubmissionsPage
	o, local, ok := loadMmaslLocal(c)
	if !ok {
		return o, nil, page, false
	}
	if !mmaslGetJSON(c, "/submissions", &page) {
		return o, nil, page, false
	}
	o.addAccounts(page.List)
	refreshMmaslLocal(local, page.List)
	return o, local, page, true
}

// refreshMmaslLocal copies the portal's current status / platform id /
// message onto the local rows that changed.
func refreshMmaslLocal(local []mmaslLocalRow, list []map[string]any) {
	byID := make(map[string]map[string]any, len(list))
	for _, entry := range list {
		byID[mmaslIDString(entry["id"])] = entry
	}
	for _, r := range local {
		entry, ok := byID[r.PortalID]
		if !ok {
			continue
		}
		status, _ := entry["status"].(string)
		message, _ := entry["message"].(string)
		platformID := mmaslIDString(entry["platform_id"])
		if status == r.Status && message == r.Message && platformID == r.PlatformID {
			continue
		}
		if _, err := db.Exec(
			`UPDATE rs_mmasl_submission SET status=$1, platform_id=$2, message=$3 WHERE portal_submission_id=$4`,
			status, platformID, message, r.PortalID,
		); err != nil {
			log.Printf("[mmasl] refresh submission %s: %v", r.PortalID, err)
		}
	}
}

// ---- handlers ----

// handleMmaslOptions returns the provider catalog, the submit mode and
// today's quota; ?provider= also returns that provider's model list.
func handleMmaslOptions(c *gin.Context) {
	if !requireMmaslConfigured(c) {
		return
	}
	var page mmaslSubmissionsPage
	if !mmaslGetJSON(c, "/submissions", &page) {
		return
	}
	out := gin.H{
		"providers":            mmaslProviders,
		"mode":                 page.Mode,
		"daily_quota":          page.DailyQuota,
		"default_tpm_w":        "1000",
		"default_discount":     "59",
		"default_proxy_region": "美国",
	}
	if provider := strings.TrimSpace(c.Query("provider")); provider != "" {
		if _, ok := findMmaslProvider(provider); !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "unknown provider"})
			return
		}
		var models struct {
			Models    []string `json:"models"`
			Source    string   `json:"source"`
			UpdatedAt any      `json:"updated_at"`
		}
		if !mmaslGetJSON(c, "/models?"+url.Values{"provider": {provider}}.Encode(), &models) {
			return
		}
		out["models"] = models.Models
		out["models_source"] = models.Source
		out["models_updated_at"] = models.UpdatedAt
	}
	c.JSON(http.StatusOK, out)
}

// handleMmaslProxyOptions lists the proxy regions (and whether each has
// capacity) for providers whose proxy region is picked from the portal.
func handleMmaslProxyOptions(c *gin.Context) {
	if !requireMmaslConfigured(c) {
		return
	}
	p, ok := findMmaslProvider(c.Query("provider"))
	if !ok || !p.ProxyOptions {
		c.JSON(http.StatusBadRequest, gin.H{"error": "provider has no proxy options"})
		return
	}
	proxyType := c.Query("proxy_type")
	if !slices.Contains(p.ProxyTypes, proxyType) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid proxy_type"})
		return
	}
	var out struct {
		List []any `json:"list"`
	}
	if !mmaslGetJSON(c, "/"+p.Value+"/proxy-options?"+url.Values{"proxy_type": {proxyType}}.Encode(), &out) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"list": out.List})
}

// mmaslSubmissionIDPattern is the portal's client-generated submission id
// (16 random bytes, hex).
var mmaslSubmissionIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func newMmaslSubmissionID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// mmaslKeyHint masks a key the way the portal's own preview does.
func mmaslKeyHint(key string) string {
	r := []rune(strings.TrimSpace(key))
	if len(r) <= 8 {
		return "***"
	}
	return string(r[:4]) + "..." + string(r[len(r)-4:])
}

// mmaslSubmitFields are the submission fields relayed to the page.
var mmaslSubmitFields = []string{
	"id", "created_at", "provider", "model", "models", "api_key_preview", "status", "platform_id",
	"resources", "message", "receipt_pending", "can_retry", "upstream_error", "details",
	"discount_decision", "remark", "edit_revision",
}

func mmaslPickFields(entry map[string]any) map[string]any {
	row := make(map[string]any, len(mmaslSubmitFields)+1)
	for _, k := range mmaslSubmitFields {
		if v, ok := entry[k]; ok {
			row[k] = v
		}
	}
	return row
}

// handleMmaslSubmissionCreate submits one key (or one 智谱 batch). The page
// owns the submission id: it keeps the same id when retrying a submit whose
// result is unknown, and takes a new one after submission_conflict or
// daily_limit_exceeded, as the portal page does.
func handleMmaslSubmissionCreate(c *gin.Context) {
	if !requireMmaslConfigured(c) {
		return
	}
	uid := callerUserID(c)
	if uid <= 0 {
		c.JSON(http.StatusForbidden, gin.H{"error": "mmasl: cannot resolve uploader identity"})
		return
	}
	var body struct {
		ID          string      `json:"id"`
		Provider    string      `json:"provider"`
		Models      []string    `json:"models"`
		APIKey      string      `json:"api_key"`
		APIKeys     []string    `json:"api_keys"`
		ADCConfig   string      `json:"adc_config"`
		Endpoint    string      `json:"endpoint"`
		Region      string      `json:"region"`
		ProxyType   string      `json:"proxy_type"`
		ProxyRegion string      `json:"proxy_region"`
		ProxyURL    string      `json:"proxy_url"`
		TPM         json.Number `json:"tpm"`
		RPM         json.Number `json:"rpm"`
		Discount    json.Number `json:"discount"`
		Remark      string      `json:"remark"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	provider, ok := findMmaslProvider(strings.TrimSpace(body.Provider))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unknown provider"})
		return
	}
	var models []string
	for _, m := range body.Models {
		if m = strings.TrimSpace(m); m != "" {
			models = append(models, m)
		}
	}
	if len(models) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "models are required"})
		return
	}
	id := strings.TrimSpace(body.ID)
	if id == "" {
		id = newMmaslSubmissionID()
	}
	if !mmaslSubmissionIDPattern.MatchString(id) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "id must be 32 lowercase hex characters"})
		return
	}
	payload := map[string]any{
		"id":       id,
		"provider": provider.Value,
		"models":   strings.Join(models, ","),
		"tpm":      body.TPM.String(),
		"rpm":      body.RPM.String(),
		"discount": body.Discount.String(),
		"remark":   strings.TrimSpace(body.Remark),
	}
	if provider.NeedsEndpoint {
		payload["endpoint"] = strings.TrimSpace(body.Endpoint)
	}
	if len(provider.Regions) > 0 {
		payload["region"] = strings.TrimSpace(body.Region)
	}
	for k, v := range map[string]string{"proxy_type": body.ProxyType, "proxy_region": body.ProxyRegion, "proxy_url": body.ProxyURL} {
		if v = strings.TrimSpace(v); v != "" {
			payload[k] = v
		}
	}
	var keyHint string
	switch provider.KeyMode {
	case "adc":
		if strings.TrimSpace(body.ADCConfig) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "adc_config is required"})
			return
		}
		payload["adc_config"] = body.ADCConfig
		keyHint = "ADC"
	case "batch":
		var keys []string
		for _, k := range body.APIKeys {
			if k = strings.TrimSpace(k); k != "" {
				keys = append(keys, k)
			}
		}
		if len(keys) == 0 || len(keys) > 20 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "api_keys must hold 1 to 20 keys"})
			return
		}
		payload["api_keys"] = keys
	default:
		key := strings.TrimSpace(body.APIKey)
		if key == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "api_key is required"})
			return
		}
		payload["api_key"] = key
		keyHint = mmaslKeyHint(key)
	}
	reqBytes, _ := json.Marshal(payload)
	modelsText := strings.Join(models, ",")

	if provider.KeyMode == "batch" {
		submitMmaslBatch(c, uid, provider.Value, modelsText, reqBytes)
		return
	}

	// Claim the id before submitting: a retry whose earlier result is
	// unknown stays with its uploader, and nobody can take over an id another
	// user already holds.
	claimed, err := claimMmaslSubmission(uid, id, provider.Value, modelsText, keyHint)
	if err != nil {
		if errors.Is(err, errMmaslIDTaken) {
			c.JSON(http.StatusConflict, gin.H{"error": "submission id already used, retry with a new id", "code": "submission_conflict"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	st, respBody, err := mmaslProxy(http.MethodPost, "/submissions", reqBytes)
	if err != nil {
		log.Printf("[mmasl] submit %s (%s) by user %d: %v", id, provider.Value, uid, err)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	if st < 200 || st >= 300 {
		e := mmaslPortalError(respBody)
		log.Printf("[mmasl] submit %s (%s) by user %d: portal %d %s: %s", id, provider.Value, uid, st, e.Code, e.Error)
		// A definite rejection leaves no portal record of ours; a pending
		// forward or a 5xx might have, so the claim stays for the list.
		if claimed && st >= 400 && st < 500 && e.Code != "forward_result_pending" {
			if _, err := db.Exec(`DELETE FROM rs_mmasl_submission WHERE portal_submission_id=$1 AND uploaded_by=$2`, id, uid); err != nil {
				log.Printf("[mmasl] release submission %s: %v", id, err)
			}
		}
		writeMmaslPortalError(c, st, respBody)
		return
	}
	var entry map[string]any
	if err := json.Unmarshal(respBody, &entry); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "unexpected portal response"})
		return
	}
	recordMmaslEntry(uid, provider.Value, modelsText, entry)
	c.JSON(http.StatusOK, mmaslPickFields(entry))
}

var errMmaslIDTaken = errors.New("mmasl submission id held by another user")

// claimMmaslSubmission records a pending submission for uid. claimed=false
// means uid already held the id (a retry).
func claimMmaslSubmission(uid int64, id, provider, models, keyHint string) (bool, error) {
	res, err := db.Exec(
		`INSERT INTO rs_mmasl_submission (uploaded_by, portal_submission_id, provider, models, key_hint, status, created_at)
		 VALUES ($1, $2, $3, $4, $5, 'submitting', $6)
		 ON CONFLICT (portal_submission_id) DO NOTHING`,
		uid, id, provider, models, keyHint, time.Now().Unix(),
	)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return true, nil
	}
	var owner int64
	if err := db.QueryRow(`SELECT uploaded_by FROM rs_mmasl_submission WHERE portal_submission_id=$1`, id).Scan(&owner); err != nil {
		return false, err
	}
	if owner != uid {
		return false, errMmaslIDTaken
	}
	return false, nil
}

// recordMmaslEntry stores a portal submission returned to uid: it updates
// uid's own claim, or adds the row when nobody holds the id yet.
func recordMmaslEntry(uid int64, provider, models string, entry map[string]any) {
	id := mmaslIDString(entry["id"])
	if id == "" {
		return
	}
	status, _ := entry["status"].(string)
	message, _ := entry["message"].(string)
	hint, _ := entry["api_key_preview"].(string)
	if _, err := db.Exec(
		`INSERT INTO rs_mmasl_submission (uploaded_by, portal_submission_id, provider, models, key_hint, status, platform_id, message, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		 ON CONFLICT (portal_submission_id) DO UPDATE
		   SET status=EXCLUDED.status, platform_id=EXCLUDED.platform_id, message=EXCLUDED.message,
		       key_hint=CASE WHEN EXCLUDED.key_hint <> '' THEN EXCLUDED.key_hint ELSE rs_mmasl_submission.key_hint END
		 WHERE rs_mmasl_submission.uploaded_by = EXCLUDED.uploaded_by`,
		uid, id, provider, models, hint, status, mmaslIDString(entry["platform_id"]), message, time.Now().Unix(),
	); err != nil {
		log.Printf("[mmasl] record submission %s by user %d: %v", id, uid, err)
	}
}

// submitMmaslBatch submits one 智谱 batch; the portal answers with one
// submission per key, each recorded for the uploader.
func submitMmaslBatch(c *gin.Context, uid int64, provider, models string, reqBytes []byte) {
	st, respBody, err := mmaslProxy(http.MethodPost, "/submissions/batch", reqBytes)
	if err != nil {
		log.Printf("[mmasl] batch submit by user %d: %v", uid, err)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	if st < 200 || st >= 300 {
		e := mmaslPortalError(respBody)
		log.Printf("[mmasl] batch submit by user %d: portal %d %s: %s", uid, st, e.Code, e.Error)
		writeMmaslPortalError(c, st, respBody)
		return
	}
	var res struct {
		List []map[string]any `json:"list"`
	}
	if err := json.Unmarshal(respBody, &res); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "unexpected portal response"})
		return
	}
	out := make([]map[string]any, 0, len(res.List))
	for _, entry := range res.List {
		recordMmaslEntry(uid, provider, models, entry)
		out = append(out, mmaslPickFields(entry))
	}
	c.JSON(http.StatusOK, gin.H{"list": out})
}

// handleMmaslSubmissionList returns the portal's submissions scoped to the
// caller (admins see every row with its uploader), plus the caller's
// submissions the portal does not list (result unknown).
func handleMmaslSubmissionList(c *gin.Context) {
	if !requireMmaslConfigured(c) {
		return
	}
	owners, local, page, ok := loadMmaslOwnership(c)
	if !ok {
		return
	}
	out := make([]map[string]any, 0, len(page.List))
	listed := make(map[string]bool, len(page.List))
	for _, entry := range page.List {
		id := mmaslIDString(entry["id"])
		listed[id] = true
		owner, visible := owners.visibleSubmission(id)
		if !visible {
			continue
		}
		row := mmaslPickFields(entry)
		if owners.isAdmin {
			row["uploader"] = owner
		}
		out = append(out, row)
	}
	for _, r := range local {
		if listed[r.PortalID] {
			continue
		}
		row := map[string]any{
			"id":              r.PortalID,
			"created_at":      r.CreatedAt,
			"provider":        r.Provider,
			"models":          r.Models,
			"api_key_preview": r.KeyHint,
			"status":          r.Status,
			"platform_id":     r.PlatformID,
			"message":         r.Message,
			"local_only":      true,
		}
		if owners.isAdmin {
			row["uploader"] = r.Owner
		}
		out = append(out, row)
	}
	c.JSON(http.StatusOK, gin.H{"mode": page.Mode, "daily_quota": page.DailyQuota, "list": out})
}

// handleMmaslSubmissionAction relays 同步账号 ID (sync) or 继续提交 (send) for
// one submission the caller owns (admins: any).
func handleMmaslSubmissionAction(action string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !requireMmaslConfigured(c) {
			return
		}
		id := c.Param("id")
		if !mmaslSubmissionIDPattern.MatchString(id) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid submission id"})
			return
		}
		roleAny, _ := c.Get("role")
		role, _ := roleAny.(int)
		uid := callerUserID(c)
		var owner int64
		err := db.QueryRow(`SELECT uploaded_by FROM rs_mmasl_submission WHERE portal_submission_id=$1`, id).Scan(&owner)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if role < minAdminRole && (err != nil || owner != uid) {
			c.JSON(http.StatusNotFound, gin.H{"error": "submission not found"})
			return
		}
		st, body, err := mmaslProxy(http.MethodPost, "/submissions/"+url.PathEscape(id)+"/"+action, []byte("{}"))
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		if st < 200 || st >= 300 {
			writeMmaslPortalError(c, st, body)
			return
		}
		var entry map[string]any
		if len(bytes.TrimSpace(body)) == 0 || json.Unmarshal(body, &entry) != nil || entry == nil {
			c.JSON(http.StatusOK, gin.H{"ok": true})
			return
		}
		if mmaslIDString(entry["id"]) == id && owner > 0 {
			status, _ := entry["status"].(string)
			message, _ := entry["message"].(string)
			if _, err := db.Exec(
				`UPDATE rs_mmasl_submission SET status=$1, platform_id=$2, message=$3 WHERE portal_submission_id=$4`,
				status, mmaslIDString(entry["platform_id"]), message, id,
			); err != nil {
				log.Printf("[mmasl] %s submission %s: %v", action, id, err)
			}
		}
		c.JSON(http.StatusOK, mmaslPickFields(entry))
	}
}

// handleMmaslResources returns the receipt accounts of the caller's
// submissions (admins: every account, with its uploader).
func handleMmaslResources(c *gin.Context) {
	if !requireMmaslConfigured(c) {
		return
	}
	owners, _, _, ok := loadMmaslOwnership(c)
	if !ok {
		return
	}
	var resources []map[string]any
	if !mmaslGetJSON(c, "/resources", &resources) {
		return
	}
	out := make([]map[string]any, 0, len(resources))
	for _, r := range resources {
		id := mmaslIDString(r["id"])
		owner, visible := owners.visibleAccount(id)
		if !visible {
			continue
		}
		row := map[string]any{"id": id, "alias": r["alias"]}
		if owners.isAdmin {
			row["uploader"] = owner
		}
		out = append(out, row)
	}
	c.JSON(http.StatusOK, gin.H{"resources": out})
}

// mmaslAccountRow reads a usage row's receipt (internal) account id.
func mmaslAccountRow(row map[string]any) string {
	for _, k := range []string{"internal_account_id", "key", "label"} {
		if id := mmaslIDString(row[k]); id != "" {
			return id
		}
	}
	return ""
}

// filterMmaslAccountRows keeps the usage rows of accounts the caller may
// see, tagging each with its uploader for admins, and sums `costField` over
// the kept rows.
func filterMmaslAccountRows(o mmaslOwnership, rows []map[string]any, costField string) ([]map[string]any, float64) {
	out := make([]map[string]any, 0, len(rows))
	var total float64
	for _, row := range rows {
		owner, visible := o.visibleAccount(mmaslAccountRow(row))
		if !visible {
			continue
		}
		if o.isAdmin {
			row["uploader"] = owner
		}
		if v, err := strconv.ParseFloat(fmt.Sprint(row[costField]), 64); err == nil {
			total += v
		}
		out = append(out, row)
	}
	return out, total
}

// mmaslUsageAccount checks ?account_id for a supplier: it must be one of
// their receipt accounts. ok=false means the response was already written.
func mmaslUsageAccount(c *gin.Context, o mmaslOwnership) (string, bool) {
	id := strings.TrimSpace(c.Query("account_id"))
	if id == "" || o.isAdmin {
		return id, true
	}
	if _, owned := o.accounts[id]; !owned {
		c.JSON(http.StatusForbidden, gin.H{"error": "account not in your submissions"})
		return "", false
	}
	return id, true
}

// mmaslQuery copies the listed query params that are set.
func mmaslQuery(c *gin.Context, keys ...string) url.Values {
	q := url.Values{}
	for _, k := range keys {
		if v := strings.TrimSpace(c.Query(k)); v != "" {
			q.Set(k, v)
		}
	}
	return q
}

// roundYuan keeps summed costs free of float noise.
func roundYuan(v float64) float64 {
	return math.Round(v*1e6) / 1e6
}

// handleMmaslBills relays the portal bills (元). A supplier gets only their
// own receipt accounts: one account (id_type=internal) or, without
// account_id, the rows of all of them; admins pass every filter through.
func handleMmaslBills(c *gin.Context) {
	if !requireMmaslConfigured(c) {
		return
	}
	owners, _, _, ok := loadMmaslOwnership(c)
	if !ok {
		return
	}
	accountID, ok := mmaslUsageAccount(c, owners)
	if !ok {
		return
	}
	if owners.isAdmin {
		var data map[string]any
		if mmaslGetJSON(c, "/bills?"+mmaslQuery(c, "start", "end", "account_id", "id_type", "supplier", "project_id").Encode(), &data) {
			c.JSON(http.StatusOK, data)
		}
		return
	}
	q := mmaslQuery(c, "start", "end")
	if accountID != "" {
		q.Set("account_id", accountID)
		q.Set("id_type", "internal")
	}
	if len(owners.accounts) == 0 {
		c.JSON(http.StatusOK, gin.H{"by_account": []any{}, "list": []any{}, "total": 0})
		return
	}
	var data struct {
		ByAccount []map[string]any `json:"by_account"`
		List      []map[string]any `json:"list"`
	}
	if !mmaslGetJSON(c, "/bills?"+q.Encode(), &data) {
		return
	}
	byAccount, total := filterMmaslAccountRows(owners, data.ByAccount, "cost")
	list, _ := filterMmaslAccountRows(owners, data.List, "cost")
	c.JSON(http.StatusOK, gin.H{"by_account": byAccount, "list": list, "total": roundYuan(total)})
}

// handleMmaslRealtime relays the portal's realtime usage. A supplier gets
// only the per-account rows of their receipt accounts with totals summed
// over those rows; the portal's own totals cover the whole shared login.
func handleMmaslRealtime(c *gin.Context) {
	if !requireMmaslConfigured(c) {
		return
	}
	owners, _, _, ok := loadMmaslOwnership(c)
	if !ok {
		return
	}
	if owners.isAdmin {
		var data map[string]any
		if mmaslGetJSON(c, "/usage-realtime?"+mmaslQuery(c, "start", "end", "account_id", "id_type", "supplier", "project_id").Encode(), &data) {
			c.JSON(http.StatusOK, data)
		}
		return
	}
	var data struct {
		RealtimeSupported any              `json:"realtime_supported"`
		ByAccount         []map[string]any `json:"by_account"`
	}
	if !mmaslGetJSON(c, "/usage-realtime?"+mmaslQuery(c, "start", "end").Encode(), &data) {
		return
	}
	rows, rangeCost := filterMmaslAccountRows(owners, data.ByAccount, "cost_yuan")
	var today, rpm, tpm, requests, tokens float64
	for _, row := range rows {
		for field, sum := range map[string]*float64{"today_cost_yuan": &today, "rpm": &rpm, "tpm": &tpm, "requests": &requests, "tokens": &tokens} {
			if v, err := strconv.ParseFloat(fmt.Sprint(row[field]), 64); err == nil {
				*sum += v
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"realtime_supported": data.RealtimeSupported,
		"by_account":         rows,
		"totals": gin.H{
			"range_cost_yuan": roundYuan(rangeCost),
			"today_cost_yuan": roundYuan(today),
			"rpm":             rpm,
			"tpm":             tpm,
			"requests":        requests,
			"tokens":          tokens,
		},
	})
}

// handleMmaslRequests relays the portal's request log (cost in 微元). The
// log is paged by the portal, so a supplier queries one receipt account at
// a time (auto-picked when they have exactly one).
func handleMmaslRequests(c *gin.Context) {
	if !requireMmaslConfigured(c) {
		return
	}
	owners, _, _, ok := loadMmaslOwnership(c)
	if !ok {
		return
	}
	accountID, ok := mmaslUsageAccount(c, owners)
	if !ok {
		return
	}
	q := mmaslQuery(c, "start", "end", "page", "cursor", "provider")
	if owners.isAdmin {
		maps.Copy(q, mmaslQuery(c, "account_id", "id_type", "supplier", "project_id"))
	} else {
		if accountID == "" && len(owners.accounts) == 1 {
			for id := range owners.accounts {
				accountID = id
			}
		}
		if accountID == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "account_id is required"})
			return
		}
		q.Set("account_id", accountID)
		q.Set("id_type", "internal")
	}
	var data map[string]any
	if mmaslGetJSON(c, "/requests?"+q.Encode(), &data) {
		c.JSON(http.StatusOK, data)
	}
}

// ---- admin settings ----

func handleMmaslSettingsGet(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"base_url":     effectiveMmaslBaseURL(),
		"username":     effectiveMmaslUsername(),
		"password_set": strings.TrimSpace(effectiveMmaslPassword()) != "",
		"configured":   mmaslConfigured(),
	})
}

func handleMmaslSettingsSet(c *gin.Context) {
	var body struct {
		// Pointers so an omitted field is left unchanged; an empty password
		// keeps the current one.
		BaseURL  *string `json:"base_url"`
		Username *string `json:"username"`
		Password *string `json:"password"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	if body.BaseURL != nil {
		if v := strings.TrimSpace(*body.BaseURL); v != "" {
			if u, err := url.Parse(v); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "base_url must be an http(s) URL"})
				return
			}
		}
	}
	updates := map[string]*string{cfgMmaslBaseURL: body.BaseURL, cfgMmaslUsername: body.Username}
	if body.Password != nil && *body.Password != "" {
		updates[cfgMmaslPassword] = body.Password
	}
	for key, val := range updates {
		if val == nil {
			continue
		}
		v := *val
		if key != cfgMmaslPassword {
			v = strings.TrimSpace(v)
		}
		if err := supplierConfigSet(key, v); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	forceMmaslRelogin()
	handleMmaslSettingsGet(c)
}

// mmaslSupplierAllowed reports whether a supplier_mmasl caller may make the
// request; authMiddleware answers 403 otherwise, whatever the route's own
// gate says, so routes open to "any signed-in user" stay closed to it.
func mmaslSupplierAllowed(path string) bool {
	path = strings.TrimRight(path, "/")
	return path == "/api/auth/me" || path == "/api/v2/me" || strings.HasPrefix(path, "/api/mmasl/")
}
