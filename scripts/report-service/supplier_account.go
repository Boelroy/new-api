package main

// Supplier Account portal integration.
//
// A third-party "账号资源录入系统" (API Account Portal) exposes two auth lanes:
//
//   - WEB token: authenticates the portal UI endpoints (providers / models).
//     Obtained via a login flow — fetch a per-user RSA public key, encrypt the
//     password with hybrid AES-GCM + RSA-OAEP, then POST /supplier/login. The
//     token expires after `expires_in` seconds, so we cache + auto-refresh it.
//   - OpenAPI token: authenticates the /openapi/* endpoints (account upload +
//     metrics query). Issued separately by the portal admin and supplied via
//     SUPPLIER_ACCOUNT_TOKEN.
//
// report-service acts as a scoped proxy:
//   - supplier_01 studios upload keys and see ONLY their own accounts + usage.
//   - admin / super_admin see every account and its usage, and can upload too.
//
// Ownership is tracked locally in rs_supplier_account (uploaded_by). Upstream
// calls use a single server-side WEB login + OpenAPI token, so the scoping is
// enforced here, not by the upstream credentials.

import (
	"bytes"
	"cmp"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
)

var (
	// supplierAccountBaseURL is the portal origin, e.g.
	// "https://120.233.254.152:8000". Empty disables the feature.
	supplierAccountBaseURL string
	// supplierAccountUsername / supplierAccountPassword drive the WEB login
	// flow (providers / models). Required for the page to render.
	supplierAccountUsername string
	supplierAccountPassword string
	// supplierAccountToken is the OpenAPI token for /openapi/* (upload +
	// metrics). Filled later by the portal admin.
	supplierAccountToken string
	// supplierQuotaWebhook is the bootstrap fallback (env SUPPLIER_QUOTA_WEBHOOK)
	// for the per-account quota alert channel. Independent of LARK_WEBHOOK
	// (group-balance alerts). The report_config override takes precedence.
	supplierQuotaWebhook string
)

// report_config keys for admin-editable supplier settings. The OpenAPI token
// and the supplier-visible provider allowlist are configured through the web
// UI and stored in report_config (env stays a bootstrap fallback for token).
const (
	cfgSupplierOpenAPIToken     = "supplier_openapi_token"
	cfgSupplierVisibleProvers   = "supplier_visible_providers"
	cfgSupplierProviderDefaults = "supplier_provider_defaults"
	cfgSupplierQuotaWebhook     = "supplier_quota_webhook"
	cfgSupplierFxRate           = "supplier_fx_rate"
	cfgSupplierQuotaTickSec     = "supplier_quota_tick_sec"
	cfgSupplierDefaultDiscount  = "supplier_default_discount"
	cfgSupplierDefaultTPM       = "supplier_default_tpm"
	cfgSupplierDefaultRPM       = "supplier_default_rpm"
	cfgSupplierAnnouncePushed   = "supplier_announce_pushed_max"
	// Outbound proxy for every 号池 portal request (账号 1, 账号 2 and CC Max
	// share the portal). Empty ⇒ connect directly.
	cfgSupplierPortalProxy = "supplier_portal_proxy"
	cfgDefaultFxRate       = "default_fx_rate"
)

// supplierDefaultFxRate is the RMB->USD divisor used when no rate is
// configured. The portal reports cost in RMB; the UI and quotas are in USD.
const supplierDefaultFxRate = 7.2

// supplierDefaultDiscount is the settlement discount (percentage, % stripped)
// applied to 普通号 uploads when the admin has not configured one. Not exposed
// in the upload form — filled server-side from the admin config.
const supplierDefaultDiscount = "88"

// supplierAccountDiscount returns the admin-configured default settlement
// discount for 普通号 uploads, falling back to supplierDefaultDiscount. Always
// a valid non-negative number string.
func supplierAccountDiscount() string {
	if raw := strings.TrimSpace(supplierConfigGet(cfgSupplierDefaultDiscount)); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v >= 0 {
			return raw
		}
	}
	return supplierDefaultDiscount
}

// supplierDefaultTPM / supplierDefaultRPM are the built-in fallbacks used to
// prefill the 账号上号 form's TPM/RPM when the admin has not configured one.
const (
	supplierDefaultTPM = "4000000000"
	supplierDefaultRPM = "10000"
)

// supplierAccountDefaultTPM / supplierAccountDefaultRPM return the admin-
// configured TPM/RPM prefill for the upload form, falling back to the built-in
// defaults. Always a valid non-negative integer string.
func supplierAccountDefaultTPM() string {
	return supplierConfigNonNegIntOr(cfgSupplierDefaultTPM, supplierDefaultTPM)
}

func supplierAccountDefaultRPM() string {
	return supplierConfigNonNegIntOr(cfgSupplierDefaultRPM, supplierDefaultRPM)
}

// supplierConfigNonNegIntOr reads a report_config value that must be a
// non-negative integer, returning def when unset or invalid.
func supplierConfigNonNegIntOr(key, def string) string {
	if raw := strings.TrimSpace(supplierConfigGet(key)); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v >= 0 {
			return raw
		}
	}
	return def
}

// supplierQuotaTickSec bounds for the alert loop interval (seconds).
const (
	supplierQuotaTickDef = 3600
	supplierQuotaTickMin = 300
	supplierQuotaTickMax = 86400
)

// supplierFxRate returns the RMB->USD divisor: the supplier-specific rate if
// set, else the service-wide default_fx_rate, else supplierDefaultFxRate.
// Always > 0.
func supplierFxRate() float64 {
	for _, key := range []string{cfgSupplierFxRate, cfgDefaultFxRate} {
		if raw := strings.TrimSpace(supplierConfigGet(key)); raw != "" {
			if f, err := strconv.ParseFloat(raw, 64); err == nil && f > 0 {
				return f
			}
		}
	}
	return supplierDefaultFxRate
}

// effectiveQuotaWebhook prefers the web-configured quota webhook, falling back
// to the SUPPLIER_QUOTA_WEBHOOK env for bootstrap.
func effectiveQuotaWebhook() string {
	if w := strings.TrimSpace(supplierConfigGet(cfgSupplierQuotaWebhook)); w != "" {
		return w
	}
	return supplierQuotaWebhook
}

// supplierProviderDefault is the admin-configured prefill for one provider:
// which models to pre-select and the default account type when a studio picks
// that provider in the upload form.
type supplierProviderDefault struct {
	Models      []string `json:"models"`
	AccountType int      `json:"account_type"`
}

// supplierProviderDefaults returns the per-provider prefill map, empty when
// unset or unparseable.
func supplierProviderDefaults() map[string]supplierProviderDefault {
	out := map[string]supplierProviderDefault{}
	raw := strings.TrimSpace(supplierConfigGet(cfgSupplierProviderDefaults))
	if raw == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

// supplierConfigGet reads a report_config value, empty string when unset.
func supplierConfigGet(key string) string {
	var v string
	if err := db.QueryRow(`SELECT value FROM report_config WHERE key=$1`, key).Scan(&v); err != nil {
		return ""
	}
	return v
}

// supplierConfigSet upserts a report_config value.
func supplierConfigSet(key, value string) error {
	_, err := db.Exec(
		`INSERT INTO report_config (key, value, updated_at) VALUES ($1, $2, $3)
		 ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value, updated_at=EXCLUDED.updated_at`,
		key, value, time.Now().Unix(),
	)
	return err
}

// effectiveOpenAPIToken prefers the web-configured token, falling back to the
// SUPPLIER_ACCOUNT_TOKEN env for bootstrap.
func effectiveOpenAPIToken() string {
	if t := strings.TrimSpace(supplierConfigGet(cfgSupplierOpenAPIToken)); t != "" {
		return t
	}
	return supplierAccountToken
}

// supplierVisibleProviders returns the admin-configured allowlist of provider
// names visible to supplier_01 users. Empty slice = all providers visible.
func supplierVisibleProviders() []string {
	raw := strings.TrimSpace(supplierConfigGet(cfgSupplierVisibleProvers))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// supplierProviderAllowed reports whether a provider is visible to a supplier
// given the allowlist. An empty allowlist permits everything.
func supplierProviderAllowed(allow []string, name string) bool {
	if len(allow) == 0 {
		return true
	}
	for _, a := range allow {
		if a == name {
			return true
		}
	}
	return false
}

// supplierOpenAPIConfigured reports whether upload + metrics can run.
func supplierOpenAPIConfigured() bool {
	return supplierAccountBaseURL != "" && effectiveOpenAPIToken() != ""
}

// supplierAccountEnabled gates the page/nav. The upload + metrics paths
// additionally require supplierOpenAPIConfigured().
func supplierAccountEnabled() bool {
	return supplierWeb.configured()
}

// supplierHTTPClient talks to a portal that serves a self-signed cert (every
// sample curl uses --insecure), so TLS verification is intentionally skipped.
var supplierHTTPClient = &http.Client{
	Timeout: 20 * time.Second,
	Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	},
}

// supplierPortalProxyClients caches one client per configured portal proxy
// so keep-alive pools survive across calls.
var (
	supplierPortalProxyMu      sync.Mutex
	supplierPortalProxyClients = map[string]*http.Client{}
)

// supplierPortalClient returns the client for the 号池 portal: the direct
// supplierHTTPClient, or one routed through supplier_portal_proxy when set.
// The proxy is read on every call so an edit reaches every node at once.
func supplierPortalClient() *http.Client {
	proxyURL := strings.TrimSpace(supplierConfigGet(cfgSupplierPortalProxy))
	if proxyURL == "" {
		return supplierHTTPClient
	}
	u, err := url.Parse(proxyURL)
	if err != nil {
		log.Printf("[supplier] invalid portal proxy, using direct: %v", err)
		return supplierHTTPClient
	}
	supplierPortalProxyMu.Lock()
	defer supplierPortalProxyMu.Unlock()
	if cl, ok := supplierPortalProxyClients[proxyURL]; ok {
		return cl
	}
	cl := &http.Client{
		Timeout: supplierHTTPClient.Timeout,
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(u),
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
	supplierPortalProxyClients[proxyURL] = cl
	return cl
}

// supplierProxy issues a request to the portal, optionally with a Bearer
// token, and returns the raw status code + body. jsonBody may be nil for GETs.
func supplierProxy(method, path, token string, jsonBody []byte) (int, []byte, error) {
	var reader io.Reader
	if jsonBody != nil {
		reader = bytes.NewReader(jsonBody)
	}
	req, err := http.NewRequest(method, supplierAccountBaseURL+path, reader)
	if err != nil {
		return 0, nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/json")
	if jsonBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := supplierPortalClient().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}

// supplierErr extracts the portal's {"detail": "..."} error, falling back to
// the raw body.
func supplierErr(body []byte) string {
	var e struct {
		Detail string `json:"detail"`
	}
	if json.Unmarshal(body, &e) == nil && e.Detail != "" {
		return e.Detail
	}
	s := strings.TrimSpace(string(body))
	if s == "" {
		return "upstream error"
	}
	return s
}

// supplierEncryptPassword mirrors the portal's front-end hybrid scheme:
// AES-256-GCM encrypt the UTF-8 password, RSA-OAEP(SHA-256) encrypt the AES
// key, then base64 a {__enc__,k,iv,ct} JSON envelope. Returns the value the
// login endpoint expects in enc_password.
func supplierEncryptPassword(pubPEM, password string) (string, error) {
	block, _ := pem.Decode([]byte(pubPEM))
	if block == nil {
		return "", errors.New("invalid public key PEM")
	}
	pubAny, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return "", fmt.Errorf("parse public key: %w", err)
	}
	pub, ok := pubAny.(*rsa.PublicKey)
	if !ok {
		return "", errors.New("public key is not RSA")
	}

	aesKey := make([]byte, 32)
	if _, err := rand.Read(aesKey); err != nil {
		return "", err
	}
	iv := make([]byte, 12)
	if _, err := rand.Read(iv); err != nil {
		return "", err
	}
	blockC, err := aes.NewCipher(aesKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(blockC)
	if err != nil {
		return "", err
	}
	// Seal appends the 16-byte tag after the ciphertext — matches forge's
	// `output.getBytes() + tag.getBytes()`.
	ctTag := gcm.Seal(nil, iv, []byte(password), nil)

	encKey, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, pub, aesKey, nil)
	if err != nil {
		return "", err
	}

	envelope := struct {
		Enc string `json:"__enc__"`
		K   string `json:"k"`
		IV  string `json:"iv"`
		CT  string `json:"ct"`
	}{
		Enc: "hybrid-aesgcm",
		K:   base64.StdEncoding.EncodeToString(encKey),
		IV:  base64.StdEncoding.EncodeToString(iv),
		CT:  base64.StdEncoding.EncodeToString(ctTag),
	}
	jsonBytes, err := json.Marshal(envelope)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(jsonBytes), nil
}

// portalWebSession is one WEB login against the portal. The 账号上号 lane
// (supplierWeb) and the CC Max lane (ccmaxWeb) log in as different portal
// users, so each keeps its own cached token.
type portalWebSession struct {
	name  string
	creds func() (username, password string)

	mu     sync.Mutex
	token  string
	expiry time.Time
	// pubKey is the login's RSA public key; the portal's WEB account-edit
	// endpoint expects secrets encrypted with it (see encrypt).
	pubKey string
}

// supplierWeb is the 账号上号 WEB login (SUPPLIER_ACCOUNT_USERNAME/PASSWORD).
var supplierWeb = &portalWebSession{
	name:  "supplier",
	creds: func() (string, string) { return supplierAccountUsername, supplierAccountPassword },
}

func (s *portalWebSession) configured() bool {
	user, pass := s.creds()
	return supplierAccountBaseURL != "" && user != "" && pass != ""
}

// login runs the full WEB login flow and returns (token, expiresIn, pubKey).
func (s *portalWebSession) login() (string, int, string, error) {
	if !s.configured() {
		return "", 0, "", fmt.Errorf("%s portal username/password not configured", s.name)
	}
	username, password := s.creds()
	// 1. Fetch the per-user RSA public key.
	pkReq, _ := json.Marshal(map[string]string{"username": username})
	st, resp, err := supplierProxy(http.MethodPost, "/supplier-account/api/supplier/pubkey", "", pkReq)
	if err != nil {
		return "", 0, "", err
	}
	if st < 200 || st >= 300 {
		return "", 0, "", fmt.Errorf("pubkey: %s", supplierErr(resp))
	}
	var pk struct {
		PublicKey string `json:"public_key"`
	}
	if err := json.Unmarshal(resp, &pk); err != nil || pk.PublicKey == "" {
		return "", 0, "", errors.New("pubkey: unexpected response")
	}

	// 2. Encrypt the password with the fetched key.
	enc, err := supplierEncryptPassword(pk.PublicKey, password)
	if err != nil {
		return "", 0, "", err
	}

	// 3. Log in.
	loginReq, _ := json.Marshal(map[string]string{"username": username, "enc_password": enc})
	st2, resp2, err := supplierProxy(http.MethodPost, "/supplier-account/api/supplier/login", "", loginReq)
	if err != nil {
		return "", 0, "", err
	}
	if st2 < 200 || st2 >= 300 {
		return "", 0, "", fmt.Errorf("login: %s", supplierErr(resp2))
	}
	var lg struct {
		Token     string `json:"token"`
		ExpiresIn int    `json:"expires_in"`
		PublicKey string `json:"public_key"`
	}
	if err := json.Unmarshal(resp2, &lg); err != nil || lg.Token == "" {
		return "", 0, "", errors.New("login: unexpected response")
	}
	if lg.ExpiresIn <= 0 {
		lg.ExpiresIn = 3600
	}
	// Same fallback as the portal UI: login's key, else the pre-login one.
	return lg.Token, lg.ExpiresIn, cmp.Or(lg.PublicKey, pk.PublicKey), nil
}

// getToken returns a valid WEB token, refreshing via login when the cached one
// is missing or within a minute of expiry.
func (s *portalWebSession) getToken() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" && time.Now().Before(s.expiry) {
		return s.token, nil
	}
	tok, expiresIn, pubKey, err := s.login()
	if err != nil {
		return "", err
	}
	s.token, s.pubKey = tok, pubKey
	// Refresh a minute early; for very short TTLs fall back to half the TTL.
	lead := 60
	if expiresIn <= 120 {
		lead = expiresIn / 2
	}
	s.expiry = time.Now().Add(time.Duration(expiresIn-lead) * time.Second)
	return tok, nil
}

// invalidate drops the cached WEB token so the next getToken performs a fresh
// login. Called when the portal rejects a cached token (the portal enforces a
// single active session per user, so any external login for the same account
// silently invalidates ours) and when the login credentials are edited.
func (s *portalWebSession) invalidate() {
	s.mu.Lock()
	s.token = ""
	s.expiry = time.Time{}
	s.mu.Unlock()
}

// encrypt seals a secret with the login's public key, as the portal UI does
// for enc_* fields on account edits. Logs in first if needed.
func (s *portalWebSession) encrypt(plain string) (string, error) {
	if _, err := s.getToken(); err != nil {
		return "", err
	}
	s.mu.Lock()
	pub := s.pubKey
	s.mu.Unlock()
	if pub == "" {
		return "", errors.New("portal login returned no public key")
	}
	return supplierEncryptPassword(pub, plain)
}

// proxy issues a WEB-token portal request and, if the portal rejects the
// cached token with 401, re-logs in once and retries. Without this a token
// invalidated out-of-band stays broken until the next scheduled refresh (up to
// the full TTL), surfacing as persistent 502s.
func (s *portalWebSession) proxy(method, path string, jsonBody []byte) (int, []byte, error) {
	tok, err := s.getToken()
	if err != nil {
		return 0, nil, err
	}
	status, body, err := supplierProxy(method, path, tok, jsonBody)
	if err != nil || status != http.StatusUnauthorized {
		return status, body, err
	}
	s.invalidate()
	tok, err = s.getToken()
	if err != nil {
		return 0, nil, err
	}
	return supplierProxy(method, path, tok, jsonBody)
}

// startRefresher logs in at startup and keeps the WEB token fresh, re-logging
// in shortly before each expiry. Idles while not configured (the CC Max login
// can be configured later from the settings page).
func (s *portalWebSession) startRefresher() {
	go func() {
		for {
			if !s.configured() {
				time.Sleep(60 * time.Second)
				continue
			}
			if _, err := s.getToken(); err != nil {
				log.Printf("[%s] web token login failed: %v", s.name, err)
				time.Sleep(60 * time.Second)
				continue
			}
			s.mu.Lock()
			sleep := time.Until(s.expiry)
			s.mu.Unlock()
			if sleep < 30*time.Second {
				sleep = 30 * time.Second
			}
			time.Sleep(sleep)
		}
	}()
}

// ---- Proxy passthrough (providers / models) — WEB token ----

func handleSupplierProviders(c *gin.Context) {
	if !supplierAccountEnabled() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "supplier account portal not configured"})
		return
	}
	status, body, err := supplierWeb.proxy(http.MethodGet, "/supplier-account/api/providers", nil)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	if status != http.StatusOK {
		c.JSON(http.StatusBadGateway, gin.H{"error": supplierErr(body)})
		return
	}
	var parsed map[string]json.RawMessage
	var list []json.RawMessage
	if json.Unmarshal(body, &parsed) != nil || json.Unmarshal(parsed["list"], &list) != nil {
		c.Data(http.StatusOK, "application/json", body)
		return
	}
	// CF OpenRouter is a local choice on top of the 号池's openrouter provider:
	// offered when the 号池 has openrouter, models taken from it (model_provider),
	// ready once the OpenRouter management key is configured.
	hasOpenRouter := false
	for _, raw := range list {
		var p struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(raw, &p) == nil && p.Name == supplierOpenRouterPortalProvider {
			hasOpenRouter = true
		}
	}
	if hasOpenRouter {
		entry, _ := json.Marshal(gin.H{
			"name": supplierCFOpenRouterProvider, "label": "CF OpenRouter", "shape": "keyonly",
			"need_region": false, "exclusive_model": false, "auto_select_all": false, "key_min_len": 20,
			"model_provider": supplierOpenRouterPortalProvider, "ready": openRouterMgmtKey() != "",
		})
		list = append(list, entry)
	}
	// Admins see every provider (needed to configure the allowlist); suppliers
	// see only the admin-permitted ones.
	if !callerIsSupplierAdmin(c) {
		if allow := supplierVisibleProviders(); len(allow) > 0 {
			list = slices.DeleteFunc(list, func(raw json.RawMessage) bool {
				var p struct {
					Name string `json:"name"`
				}
				return json.Unmarshal(raw, &p) != nil || !supplierProviderAllowed(allow, p.Name)
			})
		}
	}
	parsed["list"], _ = json.Marshal(list)
	out, err := json.Marshal(parsed)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.Data(http.StatusOK, "application/json", out)
}

func handleSupplierModels(c *gin.Context) {
	if !supplierAccountEnabled() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "supplier account portal not configured"})
		return
	}
	status, body, err := supplierWeb.proxy(http.MethodGet, "/supplier-account/api/models", nil)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	if status != http.StatusOK {
		c.JSON(http.StatusBadGateway, gin.H{"error": supplierErr(body)})
		return
	}
	c.Data(http.StatusOK, "application/json", body)
}

// ---- Upload (create account) — OpenAPI token ----

// The portal receives the original URL, including any percent-encoded userinfo.
// Keep parser errors local since they can include the entire URL.
func validSupplierAccountProxyURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || !slices.Contains([]string{"http", "https", "socks5", "socks5h"}, u.Scheme) {
		return false
	}
	if strings.ContainsAny(raw, "?#") || strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
		return false
	}
	if path := u.EscapedPath(); path != "" && path != "/" {
		return false
	}
	host := u.Hostname()
	if strings.HasPrefix(u.Host, "[") {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() {
			return false
		}
	} else if strings.ContainsAny(host, "[]:") {
		return false
	}
	if u.Port() == "" {
		return !strings.HasSuffix(u.Host, ":") && (u.Scheme == "http" || u.Scheme == "https")
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	return err == nil && port > 0
}

func handleSupplierAccountCreate(c *gin.Context) {
	if supplierAccountBaseURL == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "supplier account portal not configured"})
		return
	}
	if !supplierOpenAPIConfigured() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "supplier OpenAPI token not configured (set SUPPLIER_ACCOUNT_TOKEN)"})
		return
	}
	var body struct {
		Provider    string `json:"provider"`
		Model       string `json:"model"`
		APIKey      string `json:"api_key"`
		AccountID   string `json:"account_id"`
		AccountType int    `json:"account_type"`
		Tpm         string `json:"tpm"`
		Rpm         string `json:"rpm"`
		Remark      string `json:"remark"`
		ProxyType   string `json:"proxy_type"`
		ProxyRegion string `json:"proxy_region"`
		ProxyURL    string `json:"proxy_url"`
		// URL is the Azure model endpoint (e.g.
		// https://<res>.cognitiveservices.azure.com/openai/...). Shared by every
		// selected model; the portal extracts resource_name from its first
		// hostname label. Forwarded upstream as adc_config={"url":...}.
		URL string `json:"url"`
		// AWS (aws_third) ARN mode: Region is the account register region
		// (US/SG/TW/JP/MY/ID); AWSRegion/AWSProjectID are the Bedrock region and
		// account id; Arns is the per-model ARN map forwarded upstream as
		// adc_config={"arns":{...}}.
		Region       string            `json:"region"`
		AWSRegion    string            `json:"aws_region"`
		AWSProjectID string            `json:"aws_project_id"`
		Arns         map[string]string `json:"arns"`
		// CFAccountID is the Cloudflare Account ID of a CF OpenRouter upload,
		// registered with the token as the BYOK credential (never sent to the 号池).
		CFAccountID string `json:"cf_account_id"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	body.Provider = strings.TrimSpace(body.Provider)
	body.Model = strings.TrimSpace(body.Model)
	body.APIKey = strings.TrimSpace(body.APIKey)
	body.Tpm = strings.TrimSpace(body.Tpm)
	body.Rpm = strings.TrimSpace(body.Rpm)
	body.URL = strings.TrimSpace(body.URL)
	body.Region = strings.TrimSpace(body.Region)
	body.AWSRegion = strings.TrimSpace(body.AWSRegion)
	body.AWSProjectID = strings.TrimSpace(body.AWSProjectID)
	body.ProxyType = strings.TrimSpace(body.ProxyType)
	body.ProxyRegion = strings.TrimSpace(body.ProxyRegion)
	body.ProxyURL = strings.TrimSpace(body.ProxyURL)
	if body.Provider == "" || body.Model == "" || body.APIKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "provider, model and api_key are required"})
		return
	}
	if body.AccountType != 0 && body.AccountType != 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "account_type must be 0 or 1"})
		return
	}
	// tpm / rpm are mandatory for 普通号 (account_type=0); 速刷号
	// (account_type=1) may omit them. When present they must be non-negative
	// integers. discount is NOT user-facing — it is filled server-side from the
	// admin-configured default (see supplierAccountDiscount).
	if body.AccountType == 0 && (body.Tpm == "" || body.Rpm == "") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "普通号必须填写 tpm 和 rpm"})
		return
	}
	if body.Tpm != "" {
		if n, err := strconv.Atoi(body.Tpm); err != nil || n < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "tpm 必须为非负整数"})
			return
		}
	}
	if body.Rpm != "" {
		if n, err := strconv.Atoi(body.Rpm); err != nil || n < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "rpm 必须为非负整数"})
			return
		}
	}
	// Suppliers may only upload for providers the admin has made visible.
	if !callerIsSupplierAdmin(c) {
		if allow := supplierVisibleProviders(); !supplierProviderAllowed(allow, body.Provider) {
			c.JSON(http.StatusForbidden, gin.H{"error": "该厂商未开放上号，请联系管理员"})
			return
		}
	}
	customProxy := body.ProxyType != "" || body.ProxyRegion != "" || body.ProxyURL != ""
	if customProxy && (body.ProxyType != "bind_custom" || body.ProxyRegion == "" || !validSupplierAccountProxyURL(body.ProxyURL)) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "自定义代理需要填写有效的代理地址和出口地区"})
		return
	}

	uidAny, _ := c.Get("user_id")
	uid, _ := uidAny.(int64)
	studioAny, _ := c.Get("studio")
	studio, _ := studioAny.(string)
	usernameAny, _ := c.Get("username")
	username, _ := usernameAny.(string)

	// CF OpenRouter: swap the CF token for a fresh OR key bound to it through
	// BYOK, and upload that under the 号池's openrouter provider. Until the 号池
	// accepts the account, any failure deletes what was created.
	portalProvider := body.Provider
	var byok *supplierOpenRouterBYOK
	uploaded := false
	secrets := []string{}
	if body.Provider == supplierCFOpenRouterProvider {
		cfAccountID := strings.TrimSpace(body.CFAccountID)
		if !validCloudflareAccountID(cfAccountID) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "请填写正确的 Cloudflare Account ID（32 位十六进制）"})
			return
		}
		mgmtKey := openRouterMgmtKey()
		if mgmtKey == "" {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "未配置 OpenRouter 管理 Key，暂不能上号 CF OpenRouter，请联系管理员"})
			return
		}
		uploader := cmp.Or(username, studio, "uid "+strconv.FormatInt(uid, 10))
		var err error
		if byok, err = provisionOpenRouterBYOK(mgmtKey, cfAccountID, body.APIKey, openRouterKeyName(uploader, "")); err != nil {
			log.Printf("[supplier-account] create cf_openrouter/%s: %v", body.Model, err)
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
			return
		}
		defer func() {
			if !uploaded {
				byok.rollback()
			}
		}()
		secrets = append(secrets, body.APIKey, byok.ORKey)
		body.APIKey = byok.ORKey
		portalProvider = supplierOpenRouterPortalProvider
	}
	// scrub blanks the CF token / OR key out of portal messages, which may echo
	// the submitted api_key.
	scrub := func(s string) string {
		for _, secret := range secrets {
			s = strings.ReplaceAll(s, secret, "***")
		}
		return s
	}

	upstreamReq := map[string]any{
		"provider":     portalProvider,
		"model":        body.Model,
		"api_key":      body.APIKey,
		"account_type": body.AccountType,
	}
	if customProxy {
		upstreamReq["proxy_type"] = body.ProxyType
		upstreamReq["proxy_region"] = body.ProxyRegion
		upstreamReq["proxy_url"] = body.ProxyURL
	}
	if body.AccountID != "" {
		upstreamReq["account_id"] = body.AccountID
	}
	if body.Tpm != "" {
		upstreamReq["tpm"] = body.Tpm
	}
	if body.Rpm != "" {
		upstreamReq["rpm"] = body.Rpm
	}
	// discount is server-side policy: 普通号 always settles at the admin default.
	// 速刷号 leaves it unset (portal allows omitting it).
	if body.AccountType == 0 {
		upstreamReq["discount"] = supplierAccountDiscount()
	}
	if body.Remark != "" {
		upstreamReq["remark"] = body.Remark
	}
	// Provider-specific extras go into adc_config, a JSON *string* on the portal's
	// OpenAPI lane. Azure carries the model endpoint URL (resource_name extracted
	// upstream); aws_third (ARN mode) carries the per-model ARN map plus register
	// region / AWS region / account id as top-level fields.
	switch {
	case body.URL != "":
		adc, _ := json.Marshal(map[string]string{"url": body.URL})
		upstreamReq["adc_config"] = string(adc)
	case len(body.Arns) > 0:
		adc, _ := json.Marshal(map[string]any{"arns": body.Arns})
		upstreamReq["adc_config"] = string(adc)
		if body.Region != "" {
			upstreamReq["region"] = body.Region
		}
		if body.AWSRegion != "" {
			upstreamReq["aws_region"] = body.AWSRegion
		}
		if body.AWSProjectID != "" {
			upstreamReq["aws_project_id"] = body.AWSProjectID
		}
	}
	reqBytes, _ := json.Marshal(upstreamReq)

	// Failures answer 422, not 502: Cloudflare in front of the report swaps a
	// 502 body for its own HTML page and the portal's reason would be lost.
	status, respBody, err := supplierProxy(http.MethodPost, "/supplier-account/api/openapi/accounts", effectiveOpenAPIToken(), reqBytes)
	if err != nil {
		message := "号池接口不可达"
		if !customProxy {
			message += ": " + scrub(err.Error())
		}
		log.Printf("[supplier-account] create %s/%s: %s", body.Provider, body.Model, message)
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": message})
		return
	}
	if status < 200 || status >= 300 {
		// Portal error bodies can echo the submitted proxy credentials.
		var message string
		if customProxy {
			message = fmt.Sprintf("号池拒绝上号请求（HTTP %d）", status)
		} else {
			message = scrub(supplierErr(respBody))
		}
		log.Printf("[supplier-account] create %s/%s: portal %d: %s", body.Provider, body.Model, status, message)
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": message})
		return
	}
	var upstream struct {
		ID    int64  `json:"id"`
		Alias string `json:"alias"`
		Msg   string `json:"msg"`
	}
	if err := json.Unmarshal(respBody, &upstream); err != nil || upstream.ID == 0 {
		message := "unexpected upstream response"
		if !customProxy {
			message += ": " + scrub(strings.TrimSpace(string(respBody)))
		}
		log.Printf("[supplier-account] create %s/%s: %s", body.Provider, body.Model, message)
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": message})
		return
	}
	// The 号池 now uses the OR key: keep it and the BYOK credential from here on.
	uploaded = true
	orKeyHash, orBYOKID := "", ""
	if byok != nil {
		orKeyHash, orBYOKID = byok.KeyHash, byok.BYOKID
		byok.rename(openRouterKeyName(cmp.Or(username, studio, "uid "+strconv.FormatInt(uid, 10)), upstream.Alias))
	}

	now := time.Now().Unix()
	sum := sha256.Sum256([]byte(body.APIKey))
	keyHash := hex.EncodeToString(sum[:])
	last8 := body.APIKey
	if len(last8) > 8 {
		last8 = last8[len(last8)-8:]
	}

	// Upsert on remote_account_id so re-submitting the same account (portal
	// dedupes by key) refreshes metadata instead of erroring. uploaded_by is
	// preserved on conflict so a later admin re-sync / re-submit never steals
	// the account away from the studio that originally owns it.
	if _, err := db.Exec(
		`INSERT INTO rs_supplier_account
		   (uploaded_by, studio, provider, models, remote_account_id, alias,
		    account_type, remark, key_last8, key_hash, created_at, updated_at,
		    or_key_hash, or_byok_id)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$11,$12,$13)
		 ON CONFLICT (remote_account_id) DO UPDATE SET
		    studio=EXCLUDED.studio,
		    provider=EXCLUDED.provider, models=EXCLUDED.models,
		    alias=EXCLUDED.alias, account_type=EXCLUDED.account_type,
		    remark=EXCLUDED.remark, key_last8=EXCLUDED.key_last8,
		    key_hash=EXCLUDED.key_hash, updated_at=EXCLUDED.updated_at,
		    or_key_hash=EXCLUDED.or_key_hash, or_byok_id=EXCLUDED.or_byok_id`,
		uid, studio, body.Provider, body.Model, upstream.ID, upstream.Alias,
		body.AccountType, body.Remark, last8, keyHash, now,
		orKeyHash, orBYOKID,
	); err != nil {
		message := "failed to record account"
		if !customProxy {
			message += ": " + scrub(err.Error())
		}
		if byok != nil {
			// The 号池 account is live on the OR key, so nothing is rolled back;
			// log the OpenRouter ids for the missing local row.
			log.Printf("[supplier-account] cf_openrouter account %d not recorded locally (OR key %s, BYOK %s)", upstream.ID, orKeyHash, orBYOKID)
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": message})
		return
	}

	msg := upstream.Msg
	if customProxy || msg == "" {
		msg = "提交成功"
	}
	c.JSON(http.StatusOK, gin.H{"id": upstream.ID, "alias": upstream.Alias, "msg": msg})
}

// ---- Sync portal roster into local table (admin) — WEB token ----

// portalAccount is one entry of the WEB `/supplier/accounts` list. The portal
// returns the full api_key here (unlike our masked local view). `ID` is the
// account id used as `account_ids` in metrics queries; CreatedAt is
// "2006-01-02 15:04" in the portal's local time.
type portalAccount struct {
	ID           int64  `json:"id"`
	A1ID         int64  `json:"a1_id"`
	A2ID         int64  `json:"a2_id"`
	AccountAlias string `json:"account_alias"`
	AccountType  int    `json:"account_type"`
	APIKey       string `json:"api_key"`
	Model        string `json:"model"`
	Provider     string `json:"provider"`
	Remark       string `json:"remark"`
	SupplierName string `json:"supplier_name"`
	CreatedAt    string `json:"created_at"`
}

// fetchSupplierPortalAccounts returns the full 账号上号 roster the logged-in
// supplier can see.
func fetchSupplierPortalAccounts() ([]portalAccount, error) {
	return fetchPortalAccounts(supplierWeb)
}

// fetchPortalAccounts returns the full roster a portal login can see, keys
// included (账号 1: supplierWeb, 账号 2: supplier2Web).
func fetchPortalAccounts(s *portalWebSession) ([]portalAccount, error) {
	raws, err := fetchPortalAccountsRaw(s, "")
	if err != nil {
		return nil, err
	}
	out := make([]portalAccount, 0, len(raws))
	for _, raw := range raws {
		var a portalAccount
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, fmt.Errorf("unexpected accounts response: %w", err)
		}
		out = append(out, a)
	}
	return out, nil
}

// fetchPortalAccountsRaw pages through the WEB `/supplier/accounts` endpoint
// for a login session (optionally filtered by provider) and returns the raw
// rows. Raw because claude rows carry extra cpa_* fields the 账号上号 shape
// does not model.
func fetchPortalAccountsRaw(s *portalWebSession, provider string) ([]json.RawMessage, error) {
	const pageSize = 100
	out := make([]json.RawMessage, 0, pageSize)
	// Cap pages as a runaway guard (100 pages = 10k accounts).
	for page := 1; page <= 100; page++ {
		path := fmt.Sprintf(
			"/supplier-account/api/supplier/accounts?status=all&keyword=&page=%d&page_size=%d&provider=%s&model=&account_type=",
			page, pageSize, url.QueryEscape(provider),
		)
		status, body, err := s.proxy(http.MethodGet, path, nil)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, errors.New(supplierErr(body))
		}
		var parsed struct {
			List []json.RawMessage `json:"list"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("unexpected accounts response: %w", err)
		}
		out = append(out, parsed.List...)
		if len(parsed.List) < pageSize {
			break
		}
	}
	return out, nil
}

// supplierPortalLoc is the portal's clock (UTC+8). The metrics endpoint checks
// end_time against "current time" and rejects >7-day spans in this timezone,
// and created_at strings are in it, so we format/parse all portal times here
// rather than relying on the container's TZ / tzdata availability.
var supplierPortalLoc = time.FixedZone("CST", 8*3600)

// parsePortalCreatedAt converts the portal's "2006-01-02 15:04" local-time
// string to a unix timestamp, falling back to fallback on any parse error.
func parsePortalCreatedAt(s string, fallback int64) int64 {
	s = strings.TrimSpace(s)
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, s, supplierPortalLoc); err == nil {
			return t.Unix()
		}
	}
	return fallback
}

func handleSupplierAccountSync(c *gin.Context) {
	if !supplierWeb.configured() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "supplier account portal not configured"})
		return
	}
	accounts, err := fetchSupplierPortalAccounts()
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}

	uidAny, _ := c.Get("user_id")
	uid, _ := uidAny.(int64)

	now := time.Now().Unix()
	synced := 0
	for _, a := range accounts {
		if a.ID == 0 || strings.TrimSpace(a.Provider) == "" {
			continue
		}
		sum := sha256.Sum256([]byte(a.APIKey))
		keyHash := hex.EncodeToString(sum[:])
		last8 := a.APIKey
		if len(last8) > 8 {
			last8 = last8[len(last8)-8:]
		}
		created := parsePortalCreatedAt(a.CreatedAt, now)

		// Upsert on remote_account_id. quota_usd / quota_alerted_at are omitted
		// from the column list so a re-sync preserves any configured quota.
		// A CF OpenRouter account keeps its local provider (the 号池 lists it as
		// openrouter).
		// created_at is preserved on conflict (only updated_at bumps). uploaded_by
		// is preserved too so a sync never reassigns an account away from the
		// studio that owns it (a fresh account is still owned by the syncer).
		if _, err := db.Exec(
			`INSERT INTO rs_supplier_account
			   (uploaded_by, studio, provider, models, remote_account_id, alias,
			    account_type, remark, key_last8, key_hash, created_at, updated_at,
			    a1_id, a2_id)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
			 ON CONFLICT (remote_account_id) DO UPDATE SET
			    studio=EXCLUDED.studio,
			    provider=CASE WHEN rs_supplier_account.or_key_hash <> ''
			                  THEN rs_supplier_account.provider ELSE EXCLUDED.provider END,
			    models=EXCLUDED.models,
			    alias=EXCLUDED.alias, account_type=EXCLUDED.account_type,
			    remark=EXCLUDED.remark, key_last8=EXCLUDED.key_last8,
			    key_hash=EXCLUDED.key_hash, updated_at=EXCLUDED.updated_at,
			    a1_id=EXCLUDED.a1_id, a2_id=EXCLUDED.a2_id`,
			uid, a.SupplierName, a.Provider, a.Model, a.ID, a.AccountAlias,
			a.AccountType, a.Remark, last8, keyHash, created, now,
			a.A1ID, a.A2ID,
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to record account: " + err.Error()})
			return
		}
		synced++
	}

	c.JSON(http.StatusOK, gin.H{"synced": synced, "total": len(accounts)})
}

// handleSupplierAccountSetQuota sets a per-account USD cost cap (0 clears it).
// Resets the alert cooldown so a lowered/raised quota re-evaluates cleanly.
// portalCheckFailReason reads the portal's 「查看失败原因」 text for one account
// through a WEB login session: {found, content}. A portal error comes back as
// err with the portal's message.
func portalCheckFailReason(s *portalWebSession, accountID int64) (bool, string, error) {
	status, body, err := s.proxy(http.MethodGet, fmt.Sprintf("/supplier-account/api/supplier/accounts/%d/check-fail-reason", accountID), nil)
	if err != nil {
		return false, "", err
	}
	if status != http.StatusOK {
		return false, "", errors.New(supplierErr(body))
	}
	var r struct {
		Found   bool   `json:"found"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return false, "", errors.New("unexpected upstream response")
	}
	if !r.Found || strings.TrimSpace(r.Content) == "" {
		return false, "", nil
	}
	return true, r.Content, nil
}

// handleSupplierAccountFailReason returns why portal account :id (our
// remote_account_id) failed verification, read live from the portal. Admins
// may read any account; others only accounts they uploaded.
func handleSupplierAccountFailReason(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid account id"})
		return
	}
	if !callerIsSupplierAdmin(c) {
		uidAny, _ := c.Get("user_id")
		uid, _ := uidAny.(int64)
		var owner int64
		err := db.QueryRow(`SELECT uploaded_by FROM rs_supplier_account WHERE remote_account_id=$1`, id).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (uid == 0 || owner != uid)) {
			c.JSON(http.StatusNotFound, gin.H{"error": "account not found"})
			return
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if !supplierWeb.configured() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "supplier account portal not configured"})
		return
	}
	found, content, err := portalCheckFailReason(supplierWeb, id)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"found": found, "content": content})
}

func handleSupplierAccountSetQuota(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid account id"})
		return
	}
	var body struct {
		QuotaUSD float64 `json:"quota_usd"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	if body.QuotaUSD < 0 || body.QuotaUSD > 1e7 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "quota_usd must be between 0 and 10000000"})
		return
	}
	res, err := db.Exec(
		`UPDATE rs_supplier_account SET quota_usd=$1, quota_alerted_at=0, updated_at=$2 WHERE id=$3`,
		body.QuotaUSD, time.Now().Unix(), id,
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "account not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": id, "quota_usd": body.QuotaUSD})
}

// ---- List local accounts (scoped by role) ----

type supplierAccountRow struct {
	ID              int64   `json:"id"`
	RemoteAccountID int64   `json:"remote_account_id"`
	Provider        string  `json:"provider"`
	Models          string  `json:"models"`
	Alias           string  `json:"alias"`
	AccountType     int     `json:"account_type"`
	Remark          string  `json:"remark"`
	KeyLast8        string  `json:"key_last8"`
	Studio          string  `json:"studio"`
	UploadedBy      int64   `json:"uploaded_by"`
	Username        string  `json:"username,omitempty"`
	CreatedAt       int64   `json:"created_at"`
	QuotaUSD        float64 `json:"quota_usd"`
}

// maskSupplierAlias hides the supplier/company name embedded in a portal alias
// of the form "<provider>-<supplier name>-<datetime seq>", returning
// "<provider>-***-<seq>". Aliases with fewer than three "-" segments have
// nothing unambiguous to mask and are returned unchanged.
func maskSupplierAlias(alias string) string {
	parts := strings.Split(alias, "-")
	if len(parts) < 3 {
		return alias
	}
	return parts[0] + "-***-" + parts[len(parts)-1]
}

func handleSupplierAccountList(c *gin.Context) {
	isAdmin := callerIsSupplierAdmin(c)

	query := `SELECT a.id, a.remote_account_id, a.provider, a.models, a.alias,
	                 a.account_type, a.remark, a.key_last8, a.studio,
	                 a.uploaded_by, COALESCE(u.username, ''), a.created_at, a.quota_usd
	            FROM rs_supplier_account a
	            LEFT JOIN rs_auth_user u ON u.id = a.uploaded_by`
	var (
		rows interface {
			Next() bool
			Scan(...any) error
			Close() error
		}
		err error
	)
	if isAdmin {
		r, e := db.Query(query + ` ORDER BY a.id DESC`)
		rows, err = r, e
	} else {
		uidAny, _ := c.Get("user_id")
		uid, _ := uidAny.(int64)
		r, e := db.Query(query+` WHERE a.uploaded_by=$1 ORDER BY a.id DESC`, uid)
		rows, err = r, e
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()

	out := make([]supplierAccountRow, 0)
	for rows.Next() {
		var row supplierAccountRow
		if err := rows.Scan(
			&row.ID, &row.RemoteAccountID, &row.Provider, &row.Models, &row.Alias,
			&row.AccountType, &row.Remark, &row.KeyLast8, &row.Studio,
			&row.UploadedBy, &row.Username, &row.CreatedAt, &row.QuotaUSD,
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		// Non-admins never learn who else uploaded — strip owner identity.
		if !isAdmin {
			row.Username = ""
		}
		// Hide the supplier/company name embedded in the portal alias.
		row.Alias = maskSupplierAlias(row.Alias)
		out = append(out, row)
	}
	// fx_rate lets both admins and suppliers convert the portal's RMB cost to
	// USD client-side, consistent with the USD quota.
	c.JSON(http.StatusOK, gin.H{"accounts": out, "fx_rate": supplierFxRate()})
}

// callerIsSupplierAdmin returns true when the caller may see every studio's
// accounts (admin and above). Suppliers see only their own uploads.
func callerIsSupplierAdmin(c *gin.Context) bool {
	roleAny, _ := c.Get("role")
	role, _ := roleAny.(int)
	return role >= minAdminRole
}

// ---- Realtime metrics (scoped by role) — OpenAPI token ----

// supplierMetric mirrors one entry of the portal metrics response. Cost is a
// pointer so a missing upstream value serializes as null rather than 0.
type supplierMetric struct {
	AID              int64    `json:"aid"`
	AccountAlias     string   `json:"account_alias"`
	Status           string   `json:"status"`
	Requests         *int64   `json:"requests"`
	Cost             *float64 `json:"cost,omitempty"`
	SuccessRate      *float64 `json:"success_rate"`
	PromptTokens     *int64   `json:"prompt_tokens"`
	CompletionTokens *int64   `json:"completion_tokens"`
}

// ---- Offline bill (cost source) — OpenAPI token ----
//
// The realtime metrics endpoint's `cost` is no longer reliable, so cost is
// sourced from the offline bill endpoint (/openapi/bill/query, ~2h delayed).
// Bill rows are keyed by the portal account id (== our remote_account_id), so
// no alias re-keying is needed. The realtime endpoint still supplies
// requests / tokens / status / success_rate.

// supplierBillMaxLookbackDays bounds a bill/query start date; the portal rejects
// start dates earlier than this many days back.
const supplierBillMaxLookbackDays = 90

// supplierBillItem is one entry of the /openapi/bill/query response.
type supplierBillItem struct {
	ID   int64   `json:"id"`
	Cost float64 `json:"cost"`
}

// supplierBillDate formats a unix time as the portal-TZ date (YYYY-MM-DD).
func supplierBillDate(unix int64) string {
	return time.Unix(unix, 0).In(supplierPortalLoc).Format("2006-01-02")
}

// supplierBillStartDate returns the bill/query start date (YYYY-MM-DD, portal
// TZ) for a requested start, clamped to the portal's 90-day lower bound.
func supplierBillStartDate(startUnix int64) string {
	earliest := time.Now().In(supplierPortalLoc).AddDate(0, 0, -supplierBillMaxLookbackDays)
	start := time.Unix(startUnix, 0).In(supplierPortalLoc)
	if start.Before(earliest) {
		start = earliest
	}
	return start.Format("2006-01-02")
}

// supplierBillCostRMB sums each account's offline-billed cost (RMB) over
// [startDs, endDs] (YYYY-MM-DD), batching the 100-id-per-query cap. Cost is
// keyed by the portal account id (== remote_account_id).
func supplierBillCostRMB(token string, ids []int64, startDs, endDs string) (map[int64]float64, error) {
	out := make(map[int64]float64, len(ids))
	for start := 0; start < len(ids); start += 100 {
		end := start + 100
		if end > len(ids) {
			end = len(ids)
		}
		reqBytes, _ := json.Marshal(map[string]any{
			"account_ids": ids[start:end],
			"start_ds":    startDs,
			"end_ds":      endDs,
		})
		status, body, err := supplierProxy(http.MethodPost, "/supplier-account/api/openapi/bill/query", token, reqBytes)
		if err != nil {
			return nil, err
		}
		if status < 200 || status >= 300 {
			return nil, errors.New(supplierErr(body))
		}
		var parsed struct {
			List []supplierBillItem `json:"list"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, err
		}
		for _, it := range parsed.List {
			out[it.ID] += it.Cost
		}
	}
	return out, nil
}

func handleSupplierMetrics(c *gin.Context) {
	if supplierAccountBaseURL == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "supplier account portal not configured"})
		return
	}
	if !supplierOpenAPIConfigured() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "supplier OpenAPI token not configured (set SUPPLIER_ACCOUNT_TOKEN)"})
		return
	}
	var body struct {
		BeginTime string `json:"begin_time"`
		EndTime   string `json:"end_time"`
		// Optional filters. uploaded_by is honored for admins only; a supplier
		// is always scoped to their own uploads. Empty providers = all.
		UploadedBy *int64   `json:"uploaded_by"`
		Providers  []string `json:"providers"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	body.BeginTime = strings.TrimSpace(body.BeginTime)
	body.EndTime = strings.TrimSpace(body.EndTime)
	if body.BeginTime == "" || body.EndTime == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "begin_time and end_time are required"})
		return
	}

	isAdmin := callerIsSupplierAdmin(c)

	// Resolve the account set this caller is allowed to query. A supplier's
	// uploaded_by filter is ignored: they are pinned to their own user id.
	query := `SELECT a.remote_account_id, a.alias, a.provider, a.uploaded_by,
	                 COALESCE(u.username, ''), a.studio
	            FROM rs_supplier_account a
	            LEFT JOIN rs_auth_user u ON u.id = a.uploaded_by`
	var args []any
	switch {
	case !isAdmin:
		uidAny, _ := c.Get("user_id")
		uid, _ := uidAny.(int64)
		query += ` WHERE a.uploaded_by=$1`
		args = append(args, uid)
	case body.UploadedBy != nil:
		query += ` WHERE a.uploaded_by=$1`
		args = append(args, *body.UploadedBy)
	}
	idRows, err := db.Query(query+` ORDER BY a.id DESC`, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	providers := normalizeSupplierProviders(body.Providers)
	accounts := make([]supplierMetricAccount, 0)
	ids := make([]int64, 0)
	// The portal returns metrics keyed by its own internal aid, which is NOT the
	// account_id we query with (our remote_account_id). alias is the only field
	// shared by both sides, so keep an alias -> remote_account_id map to re-key.
	aliasToRemoteID := make(map[string]int64)
	for idRows.Next() {
		var (
			acc   supplierMetricAccount
			alias string
		)
		if err := idRows.Scan(&acc.RemoteAccountID, &alias, &acc.Provider, &acc.UploadedBy, &acc.Username, &acc.Studio); err != nil {
			idRows.Close()
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if !supplierProviderMatches(providers, acc.Provider) {
			continue
		}
		accounts = append(accounts, acc)
		ids = append(ids, acc.RemoteAccountID)
		if alias != "" {
			aliasToRemoteID[alias] = acc.RemoteAccountID
		}
	}
	idRows.Close()

	if len(ids) == 0 {
		c.JSON(http.StatusOK, gin.H{
			"accounts": []supplierMetric{},
			"summary":  summarizeSupplierMetrics(accounts, nil, isAdmin),
			"fx_rate":  supplierFxRate(),
		})
		return
	}

	merged, err := supplierQueryMetrics(effectiveOpenAPIToken(), ids, aliasToRemoteID, body.BeginTime, body.EndTime)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"accounts": merged,
		"summary":  summarizeSupplierMetrics(accounts, merged, isAdmin),
		"fx_rate":  supplierFxRate(),
	})
}

// normalizeSupplierProviders turns a provider-type filter into match keys:
// trimmed, lower-cased, blanks dropped. Empty result = every provider.
func normalizeSupplierProviders(in []string) []string {
	out := make([]string, 0, len(in))
	for _, p := range in {
		if p = strings.ToLower(strings.TrimSpace(p)); p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// supplierProviderMatches reports whether an account's provider passes a
// filter from normalizeSupplierProviders (case and outer spaces ignored).
func supplierProviderMatches(filter []string, provider string) bool {
	return len(filter) == 0 || slices.Contains(filter, strings.ToLower(strings.TrimSpace(provider)))
}

// supplierMetricAccount is the local ownership/provider record of one account
// in a metrics query, used to group the portal metrics.
type supplierMetricAccount struct {
	RemoteAccountID int64
	Provider        string
	UploadedBy      int64
	Username        string
	Studio          string
}

// supplierMetricTotals is the usage roll-up of a set of accounts. Cost is the
// bill cost in RMB like each row's cost (null when no account had one);
// SuccessRate is weighted by requests (null when there were none).
type supplierMetricTotals struct {
	Accounts         int      `json:"accounts"`
	Requests         int64    `json:"requests"`
	PromptTokens     int64    `json:"prompt_tokens"`
	CompletionTokens int64    `json:"completion_tokens"`
	Cost             *float64 `json:"cost"`
	SuccessRate      *float64 `json:"success_rate"`

	rateWeight  float64
	rateWeights int64
}

func (t *supplierMetricTotals) add(m *supplierMetric) {
	if m == nil {
		return
	}
	if m.Requests != nil {
		t.Requests += *m.Requests
	}
	if m.PromptTokens != nil {
		t.PromptTokens += *m.PromptTokens
	}
	if m.CompletionTokens != nil {
		t.CompletionTokens += *m.CompletionTokens
	}
	if m.Cost != nil {
		cost := *m.Cost
		if t.Cost != nil {
			cost += *t.Cost
		}
		t.Cost = &cost
	}
	if m.SuccessRate != nil && m.Requests != nil && *m.Requests > 0 {
		t.rateWeight += *m.SuccessRate * float64(*m.Requests)
		t.rateWeights += *m.Requests
		rate := t.rateWeight / float64(t.rateWeights)
		t.SuccessRate = &rate
	}
}

type supplierMetricSupplierTotals struct {
	UploadedBy int64  `json:"uploaded_by"`
	Username   string `json:"username"`
	Studio     string `json:"studio"`
	supplierMetricTotals
}

type supplierMetricProviderTotals struct {
	Provider string `json:"provider"`
	supplierMetricTotals
}

type supplierMetricSummary struct {
	Total      supplierMetricTotals            `json:"total"`
	BySupplier []*supplierMetricSupplierTotals `json:"by_supplier"`
	ByProvider []*supplierMetricProviderTotals `json:"by_provider"`
}

// summarizeSupplierMetrics rolls the metrics of the queried accounts up into a
// total plus per-supplier and per-provider subtotals; every account counts,
// with or without a metrics row. The per-supplier table is admin-only, so a
// supplier never sees owner identities. Groups keep the accounts' order.
func summarizeSupplierMetrics(accounts []supplierMetricAccount, metrics []supplierMetric, withSuppliers bool) supplierMetricSummary {
	byAID := make(map[int64]*supplierMetric, len(metrics))
	for i := range metrics {
		byAID[metrics[i].AID] = &metrics[i]
	}
	summary := supplierMetricSummary{
		BySupplier: []*supplierMetricSupplierTotals{},
		ByProvider: []*supplierMetricProviderTotals{},
	}
	suppliers := map[int64]*supplierMetricSupplierTotals{}
	providers := map[string]*supplierMetricProviderTotals{}
	for _, acc := range accounts {
		m := byAID[acc.RemoteAccountID]
		summary.Total.Accounts++
		summary.Total.add(m)

		p, ok := providers[acc.Provider]
		if !ok {
			p = &supplierMetricProviderTotals{Provider: acc.Provider}
			providers[acc.Provider] = p
			summary.ByProvider = append(summary.ByProvider, p)
		}
		p.Accounts++
		p.add(m)

		if !withSuppliers {
			continue
		}
		s, ok := suppliers[acc.UploadedBy]
		if !ok {
			s = &supplierMetricSupplierTotals{UploadedBy: acc.UploadedBy, Username: acc.Username, Studio: acc.Studio}
			suppliers[acc.UploadedBy] = s
			summary.BySupplier = append(summary.BySupplier, s)
		}
		s.Accounts++
		s.add(m)
	}
	return summary
}

// supplierQueryMetrics fetches realtime metrics for the given portal account
// ids with an OpenAPI token, re-keys rows onto the queried ids (via alias) and
// fills cost from the offline bill. Shared by 账号上号 and CC Max.
func supplierQueryMetrics(token string, ids []int64, aliasToRemoteID map[string]int64, beginTime, endTime string) ([]supplierMetric, error) {
	merged, err := supplierFetchRealtimeMetrics(token, ids, beginTime, endTime)
	if err != nil {
		return nil, err
	}

	// Re-key each row onto the queried remote_account_id (via the shared alias)
	// so the client can join metrics to accounts, then mask the supplier name
	// embedded in the alias.
	for i := range merged {
		if rid, ok := aliasToRemoteID[merged[i].AccountAlias]; ok {
			merged[i].AID = rid
		}
		merged[i].AccountAlias = maskSupplierAlias(merged[i].AccountAlias)
	}

	supplierFillBillCost(token, ids, merged,
		parsePortalCreatedAt(beginTime, time.Now().Unix()), parsePortalCreatedAt(endTime, time.Now().Unix()))
	return merged, nil
}

// supplierFetchRealtimeMetrics runs /openapi/metrics/query for one time window,
// batching the portal's 100-account-id cap. Rows come back keyed by the
// portal's internal aid with the account alias; callers re-key them.
func supplierFetchRealtimeMetrics(token string, ids []int64, beginTime, endTime string) ([]supplierMetric, error) {
	merged := make([]supplierMetric, 0, len(ids))
	for start := 0; start < len(ids); start += 100 {
		end := min(start+100, len(ids))
		reqBytes, _ := json.Marshal(map[string]any{
			"account_ids": ids[start:end],
			"begin_time":  beginTime,
			"end_time":    endTime,
			"aggregate":   false,
		})
		status, respBody, err := supplierProxy(http.MethodPost, "/supplier-account/api/openapi/metrics/query", token, reqBytes)
		if err != nil {
			return nil, err
		}
		if status < 200 || status >= 300 {
			return nil, errors.New(supplierErr(respBody))
		}
		var parsed struct {
			Accounts []supplierMetric `json:"accounts"`
		}
		if err := json.Unmarshal(respBody, &parsed); err != nil {
			return nil, errors.New("unexpected upstream response")
		}
		merged = append(merged, parsed.Accounts...)
	}
	return merged, nil
}

// supplierFillBillCost sets each row's cost (RMB) from the offline bill over
// the portal-TZ dates spanning [beginUnix, endUnix]. Rows must already be keyed
// by portal account id.
//
// Cost comes from the offline bill endpoint (the realtime `cost` is no longer
// reliable). Bill is date-granular in portal TZ and ~2h delayed, so it won't
// line up exactly with the realtime request window — this is the intended
// tradeoff. A bill failure only drops cost (nil), leaving the realtime stats
// intact.
func supplierFillBillCost(token string, ids []int64, rows []supplierMetric, beginUnix, endUnix int64) {
	billCost, err := supplierBillCostRMB(token, ids, supplierBillStartDate(beginUnix), supplierBillDate(endUnix))
	if err != nil {
		log.Printf("[supplier] bill cost query failed, cost omitted: %v", err)
	}
	for i := range rows {
		rows[i].Cost = nil
		if v, ok := billCost[rows[i].AID]; ok && err == nil {
			cost := v
			rows[i].Cost = &cost
		}
	}
}

// ---- Admin settings: OpenAPI token + provider visibility ----

func handleSupplierSettingsGet(c *gin.Context) {
	token := effectiveOpenAPIToken()
	last4 := ""
	if len(token) > 4 {
		last4 = token[len(token)-4:]
	}
	vp := supplierVisibleProviders()
	if vp == nil {
		vp = []string{}
	}
	webhook := effectiveQuotaWebhook()
	whLast4 := ""
	if len(webhook) > 4 {
		whLast4 = webhook[len(webhook)-4:]
	}
	mgmtKey := openRouterMgmtKey()
	mgmtLast4 := ""
	if len(mgmtKey) > 8 {
		mgmtLast4 = mgmtKey[len(mgmtKey)-4:]
	}
	// Credentials in the proxy URL are never returned.
	portalProxy := strings.TrimSpace(supplierConfigGet(cfgSupplierPortalProxy))
	if u, err := url.Parse(portalProxy); err == nil && portalProxy != "" {
		portalProxy = u.Redacted()
	}
	c.JSON(http.StatusOK, gin.H{
		"portal_proxy":              portalProxy,
		"openrouter_mgmt_key_set":   mgmtKey != "",
		"openrouter_mgmt_key_last4": mgmtLast4,
		"openrouter_key_limit":      strings.TrimSpace(supplierConfigGet(cfgOpenRouterKeyLimit)),
		"openapi_token_set":         token != "",
		"openapi_token_last4":       last4,
		"visible_providers":         vp,
		"provider_defaults":         supplierProviderDefaults(),
		"quota_webhook_set":         webhook != "",
		"quota_webhook_last4":       whLast4,
		"fx_rate":                   supplierFxRate(),
		"quota_tick_sec":            supplierQuotaTickSeconds(),
		"default_discount":          supplierAccountDiscount(),
		"default_tpm":               supplierAccountDefaultTPM(),
		"default_rpm":               supplierAccountDefaultRPM(),
	})
}

// handleSupplierProviderDefaults exposes the prefill map to the upload form.
// Available to suppliers too (admin+supplier group) — the defaults are not
// sensitive and drive the studio's form pre-selection.
func handleSupplierProviderDefaults(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"defaults":    supplierProviderDefaults(),
		"default_tpm": supplierAccountDefaultTPM(),
		"default_rpm": supplierAccountDefaultRPM(),
		// Whether CF OpenRouter uploads can run (management key configured).
		"cf_openrouter_ready": openRouterMgmtKey() != "",
	})
}

func handleSupplierSettingsSet(c *gin.Context) {
	var body struct {
		// Pointers so "omitted" (leave unchanged) is distinct from "" (clear)
		// and [] (allow all).
		OpenAPIToken     *string                             `json:"openapi_token"`
		VisibleProviders *[]string                           `json:"visible_providers"`
		ProviderDefaults *map[string]supplierProviderDefault `json:"provider_defaults"`
		QuotaWebhook     *string                             `json:"quota_webhook"`
		FxRate           *float64                            `json:"fx_rate"`
		QuotaTickSec     *int                                `json:"quota_tick_sec"`
		DefaultDiscount  *string                             `json:"default_discount"`
		DefaultTPM       *string                             `json:"default_tpm"`
		DefaultRPM       *string                             `json:"default_rpm"`
		// OpenRouter management key for CF OpenRouter uploads ("" clears) and
		// the optional USD limit put on each new OR key ("" = no limit).
		OpenRouterMgmtKey  *string `json:"openrouter_mgmt_key"`
		OpenRouterKeyLimit *string `json:"openrouter_key_limit"`
		// Outbound proxy for the 号池 portal ("" clears = direct).
		PortalProxy *string `json:"portal_proxy"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	if body.PortalProxy != nil {
		proxy, err := normalizeProxy(*body.PortalProxy)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if err := supplierConfigSet(cfgSupplierPortalProxy, proxy); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save portal proxy"})
			return
		}
	}
	if body.OpenAPIToken != nil {
		if err := supplierConfigSet(cfgSupplierOpenAPIToken, strings.TrimSpace(*body.OpenAPIToken)); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.OpenRouterKeyLimit != nil {
		limit := strings.TrimSpace(*body.OpenRouterKeyLimit)
		if limit != "" {
			if v, err := strconv.ParseFloat(limit, 64); err != nil || v <= 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "openrouter_key_limit must be a positive number or empty"})
				return
			}
		}
		if err := supplierConfigSet(cfgOpenRouterKeyLimit, limit); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.OpenRouterMgmtKey != nil {
		if err := supplierConfigSet(cfgOpenRouterMgmtKey, strings.TrimSpace(*body.OpenRouterMgmtKey)); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save OpenRouter management key"})
			return
		}
	}
	if body.QuotaWebhook != nil {
		if err := supplierConfigSet(cfgSupplierQuotaWebhook, strings.TrimSpace(*body.QuotaWebhook)); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.FxRate != nil {
		if *body.FxRate <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "fx_rate must be > 0"})
			return
		}
		if err := supplierConfigSet(cfgSupplierFxRate, strconv.FormatFloat(*body.FxRate, 'f', -1, 64)); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.DefaultDiscount != nil {
		d := strings.TrimSpace(*body.DefaultDiscount)
		if d != "" {
			if v, err := strconv.ParseFloat(d, 64); err != nil || v < 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "default_discount must be a non-negative number"})
				return
			}
		}
		if err := supplierConfigSet(cfgSupplierDefaultDiscount, d); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	for _, f := range []struct {
		val *string
		key string
	}{
		{body.DefaultTPM, cfgSupplierDefaultTPM},
		{body.DefaultRPM, cfgSupplierDefaultRPM},
	} {
		if f.val == nil {
			continue
		}
		n := strings.TrimSpace(*f.val)
		if n != "" {
			if v, err := strconv.ParseInt(n, 10, 64); err != nil || v < 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "default_tpm/default_rpm must be a non-negative integer"})
				return
			}
		}
		if err := supplierConfigSet(f.key, n); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.QuotaTickSec != nil {
		// Clamp to the loop's accepted range before persisting.
		n := *body.QuotaTickSec
		if n < supplierQuotaTickMin {
			n = supplierQuotaTickMin
		}
		if n > supplierQuotaTickMax {
			n = supplierQuotaTickMax
		}
		if err := supplierConfigSet(cfgSupplierQuotaTickSec, strconv.Itoa(n)); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.VisibleProviders != nil {
		seen := map[string]bool{}
		cleaned := make([]string, 0, len(*body.VisibleProviders))
		for _, p := range *body.VisibleProviders {
			if p = strings.TrimSpace(p); p != "" && !seen[p] {
				seen[p] = true
				cleaned = append(cleaned, p)
			}
		}
		if err := supplierConfigSet(cfgSupplierVisibleProvers, strings.Join(cleaned, ",")); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.ProviderDefaults != nil {
		cleaned := map[string]supplierProviderDefault{}
		for prov, d := range *body.ProviderDefaults {
			prov = strings.TrimSpace(prov)
			if prov == "" {
				continue
			}
			at := d.AccountType
			if at != 0 && at != 1 {
				at = 0
			}
			seen := map[string]bool{}
			models := make([]string, 0, len(d.Models))
			for _, m := range d.Models {
				if m = strings.TrimSpace(m); m != "" && !seen[m] {
					seen[m] = true
					models = append(models, m)
				}
			}
			// Drop no-op entries (no default models and the default account
			// type) so the stored map stays tidy.
			if len(models) == 0 && at == 0 {
				continue
			}
			cleaned[prov] = supplierProviderDefault{Models: models, AccountType: at}
		}
		blob, _ := json.Marshal(cleaned)
		if err := supplierConfigSet(cfgSupplierProviderDefaults, string(blob)); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	handleSupplierSettingsGet(c)
}

// ---- Per-account quota alert loop (leader-gated) — OpenAPI token ----

// supplierQuotaTickSeconds reads the alert-loop interval from report_config,
// clamped, defaulting when unset/invalid. Re-read each tick so the interval is
// tunable without a restart.
func supplierQuotaTickSeconds() int {
	n := supplierQuotaTickDef
	if raw := strings.TrimSpace(supplierConfigGet(cfgSupplierQuotaTickSec)); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil {
			n = v
		}
	}
	if n < supplierQuotaTickMin {
		n = supplierQuotaTickMin
	}
	if n > supplierQuotaTickMax {
		n = supplierQuotaTickMax
	}
	return n
}

// startSupplierQuotaAlertLoop periodically compares each account's cumulative
// USD spend to its configured quota and fires a Lark alert to the dedicated
// quota webhook. Leader-gated so only one node alerts across the deployment.
// No-op when the portal isn't configured at all; webhook/token/quota are
// re-checked each tick so live config changes take effect without a restart.
func startSupplierQuotaAlertLoop() {
	if supplierAccountBaseURL == "" {
		return
	}
	go func() {
		// Stagger past the other schedulers' first ticks on a cold start.
		time.Sleep(90 * time.Second)
		for {
			if IsLeader() {
				runSupplierQuotaCheck()
			}
			time.Sleep(time.Duration(supplierQuotaTickSeconds()) * time.Second)
		}
	}()
}

// supplierAnnouncement is one entry of the WEB /supplier/announcements list.
// The portal returns {"list": [...]}; each notice carries an incrementing id
// and its rendered content.
type supplierAnnouncement struct {
	ID        int64  `json:"id"`
	Content   string `json:"content"`
	CreatedAt string `json:"created_at"`
}

// startSupplierAnnouncementLoop pushes newly published supplier announcements to
// the supplier group chat twice a day (10:00 / 22:00 portal time). It reuses the
// account portal's configured Lark webhook (the "额度报警 Webhook" on the 账号上号
// page — supplier_quota_webhook / SUPPLIER_QUOTA_WEBHOOK), so no separate config
// is needed. Only notices newer than the last-pushed id are sent, so the group
// never sees the same announcement twice. Leader-gated; no-op when the portal WEB
// credentials aren't configured.
func startSupplierAnnouncementLoop() {
	if supplierAccountBaseURL == "" || !supplierWeb.configured() {
		return
	}
	go func() {
		for {
			now := time.Now().In(supplierPortalLoc)
			var next time.Time
			for _, h := range []int{10, 22} {
				t := time.Date(now.Year(), now.Month(), now.Day(), h, 0, 0, 0, supplierPortalLoc)
				if t.After(now) {
					next = t
					break
				}
			}
			if next.IsZero() {
				next = time.Date(now.Year(), now.Month(), now.Day(), 10, 0, 0, 0, supplierPortalLoc).AddDate(0, 0, 1)
			}
			time.Sleep(time.Until(next))
			if IsLeader() {
				runSupplierAnnouncementPush()
			}
		}
	}()
}

// runSupplierAnnouncementPush fetches the supplier announcement list and sends
// any not-yet-pushed notices (id above the stored high-water mark) to the
// supplier portal's Lark webhook, oldest first. On the very first run it adopts
// the current max id silently so the group isn't flooded with the historical
// backlog.
func runSupplierAnnouncementPush() {
	webhook := effectiveQuotaWebhook()
	if webhook == "" {
		return
	}
	status, body, err := supplierWeb.proxy(http.MethodGet, "/supplier-account/api/supplier/announcements", nil)
	if err != nil {
		log.Printf("[supplier-announce] fetch: %v", err)
		return
	}
	if status < 200 || status >= 300 {
		log.Printf("[supplier-announce] fetch status %d: %s", status, supplierErr(body))
		return
	}
	var payload struct {
		List []supplierAnnouncement `json:"list"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		log.Printf("[supplier-announce] decode: %v", err)
		return
	}
	if len(payload.List) == 0 {
		return
	}
	// Push oldest-first so the group reads them in order and the high-water mark
	// advances monotonically.
	sort.Slice(payload.List, func(i, j int) bool { return payload.List[i].ID < payload.List[j].ID })
	maxID := payload.List[len(payload.List)-1].ID

	stored := strings.TrimSpace(supplierConfigGet(cfgSupplierAnnouncePushed))
	if stored == "" {
		// First run: adopt the current max without replaying history.
		if err := supplierConfigSet(cfgSupplierAnnouncePushed, strconv.FormatInt(maxID, 10)); err != nil {
			log.Printf("[supplier-announce] init mark: %v", err)
		}
		return
	}
	lastMax, _ := strconv.ParseInt(stored, 10, 64)

	pushed := lastMax
	for _, a := range payload.List {
		if a.ID <= lastMax {
			continue
		}
		content := strings.TrimSpace(a.Content)
		if content != "" {
			msg := "📢 供应商公告\n" + content
			if a.CreatedAt != "" {
				msg += "\n\n发布时间：" + a.CreatedAt
			}
			sendLarkTo(webhook, msg)
		}
		pushed = a.ID
	}
	if pushed > lastMax {
		if err := supplierConfigSet(cfgSupplierAnnouncePushed, strconv.FormatInt(pushed, 10)); err != nil {
			log.Printf("[supplier-announce] save mark: %v", err)
		}
	}
}

// quotaAccount is one account under quota evaluation.
type quotaAccount struct {
	id, remoteID, alertedAt, createdAt int64
	alias                              string
	quotaUSD                           float64
}

func runSupplierQuotaCheck() {
	webhook := effectiveQuotaWebhook()
	if webhook == "" || !supplierOpenAPIConfigured() {
		return
	}
	rows, err := db.Query(`SELECT id, remote_account_id, alias, quota_usd, quota_alerted_at, created_at
	                        FROM rs_supplier_account WHERE quota_usd > 0`)
	if err != nil {
		log.Printf("[supplier-quota] load accounts: %v", err)
		return
	}
	var (
		accts      []quotaAccount
		ids        = make([]int64, 0)
		minCreated = time.Now().Unix()
	)
	for rows.Next() {
		var a quotaAccount
		if err := rows.Scan(&a.id, &a.remoteID, &a.alias, &a.quotaUSD, &a.alertedAt, &a.createdAt); err != nil {
			rows.Close()
			log.Printf("[supplier-quota] scan: %v", err)
			return
		}
		accts = append(accts, a)
		ids = append(ids, a.remoteID)
		if a.createdAt > 0 && a.createdAt < minCreated {
			minCreated = a.createdAt
		}
	}
	rows.Close()
	if len(accts) == 0 {
		return
	}

	costRMB, err := supplierLifetimeCostRMB(ids, minCreated)
	if err != nil {
		log.Printf("[supplier-quota] usage query: %v", err)
		return
	}

	fx := supplierFxRate()
	now := time.Now().Unix()
	for _, a := range accts {
		usd := costRMB[a.remoteID] / fx
		if usd < a.quotaUSD {
			continue
		}
		// Re-alert at most once per 24h while still over quota.
		if now-a.alertedAt < 24*3600 {
			continue
		}
		msg := fmt.Sprintf(
			"🚨 账号额度预警\n账号：%s (id=%d)\n累计消耗：$%.2f / 额度 $%.2f\n汇率：%.2f（口径：单账号累计）",
			maskSupplierAlias(a.alias), a.remoteID, usd, a.quotaUSD, fx,
		)
		sendLarkTo(webhook, msg)
		if _, err := db.Exec(`UPDATE rs_supplier_account SET quota_alerted_at=$1 WHERE id=$2`, now, a.id); err != nil {
			log.Printf("[supplier-quota] mark alerted id=%d: %v", a.id, err)
		}
	}
}

// supplierLifetimeCostRMB sums each account's offline-billed cost (RMB) from its
// creation to now, via /openapi/bill/query. The bill endpoint accepts a 90-day
// date range in one call (keyed by account id), so no time-chunking is needed;
// the start is clamped to the portal's 90-day lower bound. Cost is bounded to a
// 90-day lookback rather than the prior 180 because that is the bill window cap.
func supplierLifetimeCostRMB(ids []int64, minCreated int64) (map[int64]float64, error) {
	startDs := supplierBillStartDate(minCreated)
	endDs := supplierBillDate(time.Now().Unix())
	return supplierBillCostRMB(effectiveOpenAPIToken(), ids, startDs, endDs)
}
