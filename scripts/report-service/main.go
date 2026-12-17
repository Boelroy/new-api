package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/lib/pq"
	"golang.org/x/crypto/bcrypt"
)

//go:embed frontend/dist
var frontendDist embed.FS

const quotaPerUnit = 500000.0

var db *sql.DB

// reportBasePath is the URL prefix this service is mounted under (e.g.
// "/dashboard" on a shared domain). Empty = mounted at root. Set from
// REPORT_BASE_PATH in main(); trailing slash trimmed. Drives both the
// prefix-strip middleware and the <base href> injected into the SPA shell.
var reportBasePath string

// ---- Auth ----

var (
	adminUser      string
	adminPass      string
	jwtSecret      []byte
	mainServiceURL string
	mainServiceUID string
	ssoSecret      []byte
	reportAPIKey   string
	// profitEnabled controls whether the profit page and its API routes
	// are wired up at all. Off by default — set PROFIT_ENABLED=true to opt in.
	profitEnabled = false
)

// Supplier Account portal config lives in supplier_account.go
// (supplierAccountBaseURL / supplierAccountToken).

// Role tiers mirror common.RoleCommonUser / RoleRootUser in the main service.
// Routes are gated against these via requireRole. Admin is 50 here rather
// than the main service's 10, so 11-49 are free for horizontal roles; main
// service roles and pre-change tokens are mapped by normalizeRole.
//
// minTesterRole, minStudioOperatorRole and minProjectAdminRole are
// horizontal specializations, not tiers: they grant access to a narrow set
// of endpoints (Key Tester + Provider Testing for tester; batch channel
// creation scoped to their bound studio for studio operator; Key Capacity
// + Key Tester for project admin) without inheriting admin permissions by
// virtue of being numerically above minUserRole.
const (
	minUserRole                 = 1   // any authenticated main-service user
	minStudioOperatorRole       = 2   // batch-create LOCAL channels, scoped to bound studio
	minRemoteStudioOperatorRole = 3   // batch-upload REMOTE channels, scoped to bound studio
	minSupplierRole             = 4   // supplier_01: upload keys to the account portal, own usage only
	minTesterRole               = 5   // Key Tester + Provider Testing only
	minSupplierRole02           = 6   // supplier_02: KHub (pd-maas) key upload + usage, own scope only
	minProjectAdminRole         = 7   // Key Capacity + Key Tester only
	minSupplierCCMaxRole        = 8   // supplier_ccmax: CC Max (Claude OAuth) 上号 + own usage only
	minCCMaxManagerRole         = 9   // ccmax_manager: views the CC Max accounts of assigned supplier_ccmax users
	minSupplierGynhRole         = 11  // supplier_gynh: 供给台 (GYNH) key upload + own accounts only
	minTencentViewerRole        = 12  // tencent_viewer: GET /api/tencent/usage only (tencent_usage.go); every other API is 403
	minSupplierMmaslRole        = 13  // supplier_mmasl: mm-asl 供应商工作台 key upload + own usage only (mmasl.go); every other API is 403
	minAdminRole                = 50  // admin; the main service's common.RoleAdminUser is 10
	minSuperAdminRole           = 100 // common.RoleRootUser
)

// legacyAdminRole is the admin tier before it moved to minAdminRole. It is
// still what the main service sends for admins, and what report-service
// tokens issued before the move carry.
const (
	legacyAdminRole    = 10
	legacyAdminRoleKey = "10"
)

// normalizeRole maps a role from the main service or an older token onto the
// current tiers.
func normalizeRole(role int) int {
	if role == legacyAdminRole {
		return minAdminRole
	}
	return role
}

// SSO session cache: maps session cookie value → (role, expiry).
type ssoCacheEntry struct {
	role int
	exp  time.Time
}

var (
	ssoCache   = map[string]ssoCacheEntry{}
	ssoCacheMu sync.Mutex
)

// checkMainServiceSession returns the user's role (>=1) and true when the
// supplied main-service session cookie is still valid; (0, false) otherwise.
func checkMainServiceSession(rawCookieHeader string) (int, bool) {
	if mainServiceURL == "" || rawCookieHeader == "" {
		return 0, false
	}

	ssoCacheMu.Lock()
	if entry, ok := ssoCache[rawCookieHeader]; ok && time.Now().Before(entry.exp) {
		ssoCacheMu.Unlock()
		return entry.role, true
	}
	ssoCacheMu.Unlock()

	req, err := http.NewRequest("GET", mainServiceURL+"/api/user/self", nil)
	if err != nil {
		log.Printf("[sso] build request error: %v", err)
		return 0, false
	}
	req.Header.Set("Cookie", rawCookieHeader)
	req.Header.Set("New-Api-User", mainServiceUID)
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("[sso] request error: %v", err)
		return 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		bodyBytes := make([]byte, 200)
		n, _ := resp.Body.Read(bodyBytes)
		log.Printf("[sso] %d: %s", resp.StatusCode, bodyBytes[:n])
		return 0, false
	}

	var body struct {
		Data struct {
			Role int `json:"role"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		log.Printf("[sso] decode error: %v", err)
		return 0, false
	}
	log.Printf("[sso] user role=%d", body.Data.Role)
	if body.Data.Role < minUserRole {
		return 0, false
	}
	role := normalizeRole(body.Data.Role)

	ssoCacheMu.Lock()
	ssoCache[rawCookieHeader] = ssoCacheEntry{role: role, exp: time.Now().Add(5 * time.Minute)}
	ssoCacheMu.Unlock()
	return role, true
}

// newJWT mints a local session token. user_id=0 marks SSO-issued tokens that
// have no rs_auth_user row; >0 corresponds to the DB-backed user. studio
// scopes a role=1 user's All Keys view (empty = unrestricted).
func newJWT(userID int64, username string, role int, studio string) (string, error) {
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub":      username,
		"user_id":  userID,
		"username": username,
		"role":     role,
		"studio":   studio,
		"exp":      time.Now().Add(24 * time.Hour).Unix(),
		"iat":      time.Now().Unix(),
	})
	return token.SignedString(jwtSecret)
}

func authMiddleware(c *gin.Context) {
	// User sessions (SSO cookie or local JWT) take strict priority over the
	// service-to-service X-API-Key. Reversing the order let a logged-in user
	// — whose browser auto-injects the api key for the /profit gate — be
	// silently promoted to super_admin and bypass the role gates.
	if rawCookie := c.GetHeader("Cookie"); rawCookie != "" && strings.Contains(rawCookie, "session=") {
		if role, ok := checkMainServiceSession(rawCookie); ok {
			c.Set("role", role)
			c.Next()
			return
		}
	}
	if tokenStr, err := c.Cookie("token"); err == nil {
		parsed, err := jwt.Parse(tokenStr, func(t *jwt.Token) (any, error) {
			if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, fmt.Errorf("unexpected signing method")
			}
			return jwtSecret, nil
		})
		if err == nil {
			// Older tokens predate the role claim: treat them as the embedded
			// admin (super admin) so existing sessions stay functional.
			role := minSuperAdminRole
			var userID int64
			var iat int64
			var username, studio string
			if claims, ok := parsed.Claims.(jwt.MapClaims); ok {
				if r, ok := claims["role"].(float64); ok {
					role = normalizeRole(int(r))
				}
				if u, ok := claims["user_id"].(float64); ok {
					userID = int64(u)
				}
				if v, ok := claims["iat"].(float64); ok {
					iat = int64(v)
				}
				if u, ok := claims["username"].(string); ok {
					username = u
				}
				if s, ok := claims["studio"].(string); ok {
					studio = s
				}
			}
			// Local accounts (user_id > 0) get an additional live DB check:
			// status=0 or iat < disabled_at means the token is revoked, even
			// though it's still cryptographically valid. Tokens issued before
			// the process learned about disable stop working immediately.
			if userID > 0 {
				var status int
				var disabledAt int64
				dbErr := db.QueryRow(
					`SELECT status, disabled_at FROM rs_auth_user WHERE id=$1`,
					userID,
				).Scan(&status, &disabledAt)
				if dbErr == sql.ErrNoRows {
					c.JSON(http.StatusUnauthorized, gin.H{"error": "account no longer exists"})
					c.Abort()
					return
				}
				if dbErr != nil {
					log.Printf("[auth] status lookup for user %d failed: %v", userID, dbErr)
					c.JSON(http.StatusInternalServerError, gin.H{"error": "auth lookup failed"})
					c.Abort()
					return
				}
				if status == 0 {
					c.JSON(http.StatusUnauthorized, gin.H{"error": "account disabled"})
					c.Abort()
					return
				}
				if disabledAt > 0 && iat > 0 && iat < disabledAt {
					c.JSON(http.StatusUnauthorized, gin.H{"error": "token revoked (issued before account was disabled)"})
					c.Abort()
					return
				}
			}
			// tencent_viewer is confined to its read-only report here, so a
			// route gated only on "any signed-in user" never lets it in.
			if role == minTencentViewerRole && !tencentViewerAllowed(c.Request.Method, c.Request.URL.Path) {
				c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
				c.Abort()
				return
			}
			// supplier_mmasl likewise reaches only /api/mmasl/* and who-am-I.
			if role == minSupplierMmaslRole && !mmaslSupplierAllowed(c.Request.URL.Path) {
				c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
				c.Abort()
				return
			}
			c.Set("role", role)
			if userID > 0 {
				c.Set("user_id", userID)
			}
			if username != "" {
				c.Set("username", username)
			}
			if studio != "" {
				c.Set("studio", studio)
			}
			c.Next()
			return
		}
	}
	// Service-to-service: X-API-Key fallback for cookie-less callers (cross
	// system sync). Granted super_admin since callers are trusted services.
	if reportAPIKey != "" {
		if k := c.GetHeader("X-API-Key"); k != "" && k == reportAPIKey {
			c.Set("role", minSuperAdminRole)
			c.Next()
			return
		}
	}
	log.Printf("[auth] unauthorized on %s %s", c.Request.Method, c.Request.URL.Path)
	c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
	c.Abort()
}

func requireRole(min int) gin.HandlerFunc {
	return func(c *gin.Context) {
		roleAny, _ := c.Get("role")
		role, _ := roleAny.(int)
		if role < min {
			c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
			c.Abort()
			return
		}
		c.Next()
	}
}

// requireRoleOrTester grants access to callers at min tier OR the tester
// role. Tester (role=5) is a horizontal specialization and does not inherit
// admin permissions via tier compare, so we special-case it for the two
// testing-related surface areas (Key Tester + Provider Testing).
func requireRoleOrTester(min int) gin.HandlerFunc {
	return func(c *gin.Context) {
		roleAny, _ := c.Get("role")
		role, _ := roleAny.(int)
		if role >= min || role == minTesterRole {
			c.Next()
			return
		}
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		c.Abort()
	}
}

// requireRoleOrRemoteStudioOperator grants access to callers at min tier
// OR the remote-studio-operator role. Symmetric with
// requireRoleOrStudioOperator but keyed to the different role slot so
// local batch and remote batch access are separately grantable.
func requireRoleOrRemoteStudioOperator(min int) gin.HandlerFunc {
	return func(c *gin.Context) {
		roleAny, _ := c.Get("role")
		role, _ := roleAny.(int)
		if role >= min || role == minRemoteStudioOperatorRole {
			c.Next()
			return
		}
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		c.Abort()
	}
}

// requireRoleOrStudioOperator grants access to callers at min tier OR the
// studio-operator role. Studio operator (role=2) is a horizontal
// specialization: they can batch-create channels but only into the studio
// bound to their account. handleBatchCreateChannels enforces the studio
// lock; this middleware just opens the endpoint to them.
func requireRoleOrStudioOperator(min int) gin.HandlerFunc {
	return func(c *gin.Context) {
		roleAny, _ := c.Get("role")
		role, _ := roleAny.(int)
		if role >= min || role == minStudioOperatorRole {
			c.Next()
			return
		}
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		c.Abort()
	}
}

// requireRoleOrSupplier grants access to callers at min tier OR the
// supplier role. Supplier (role=4) is a horizontal specialization: they can
// upload keys to the account portal and see only their own accounts/usage.
// The supplier-account handlers enforce the ownership scoping internally.
func requireRoleOrSupplier(min int) gin.HandlerFunc {
	return func(c *gin.Context) {
		roleAny, _ := c.Get("role")
		role, _ := roleAny.(int)
		if role >= min || role == minSupplierRole {
			c.Next()
			return
		}
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		c.Abort()
	}
}

// requireRoleOrSupplier02 grants access to callers at min tier OR the
// supplier_02 role. Supplier_02 (role=6) is a horizontal specialization:
// they can upload keys to KHub (pd-maas) and see only KHub key/usage
// surfaces. The keyhub handlers proxy a single shared provider account.
func requireRoleOrSupplier02(min int) gin.HandlerFunc {
	return func(c *gin.Context) {
		roleAny, _ := c.Get("role")
		role, _ := roleAny.(int)
		if role >= min || role == minSupplierRole02 {
			c.Next()
			return
		}
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		c.Abort()
	}
}

// requireRoleOrSupplierGynh grants access to callers at min tier OR the
// supplier_gynh role. The gynh handlers scope rows to the uploader.
func requireRoleOrSupplierGynh(min int) gin.HandlerFunc {
	return func(c *gin.Context) {
		roleAny, _ := c.Get("role")
		role, _ := roleAny.(int)
		if role >= min || role == minSupplierGynhRole {
			c.Next()
			return
		}
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		c.Abort()
	}
}

// requireRoleOrSupplierMmasl grants access to callers at min tier OR the
// supplier_mmasl role. The mmasl handlers scope rows to the uploader.
func requireRoleOrSupplierMmasl(min int) gin.HandlerFunc {
	return func(c *gin.Context) {
		roleAny, _ := c.Get("role")
		role, _ := roleAny.(int)
		if role >= min || role == minSupplierMmaslRole {
			c.Next()
			return
		}
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		c.Abort()
	}
}

// requireRoleOrProjectAdmin grants access to callers at min tier OR the
// project-admin role. Project admin (role=7) is a horizontal
// specialization: they can view Key Capacity and use Key Tester, but do
// not inherit any other admin surface.
func requireRoleOrProjectAdmin(min int) gin.HandlerFunc {
	return func(c *gin.Context) {
		roleAny, _ := c.Get("role")
		role, _ := roleAny.(int)
		if role >= min || role == minProjectAdminRole {
			c.Next()
			return
		}
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		c.Abort()
	}
}

func handleAuthMe(c *gin.Context) {
	role, _ := c.Get("role")
	resp := gin.H{"role": role}
	if uid, ok := c.Get("user_id"); ok {
		resp["user_id"] = uid
	}
	if uname, ok := c.Get("username"); ok {
		resp["username"] = uname
	}
	if studio, ok := c.Get("studio"); ok {
		resp["studio"] = studio
	} else {
		resp["studio"] = ""
	}
	c.JSON(http.StatusOK, resp)
}

// ---- Local user store (rs_auth_user) ----

type authUser struct {
	ID         int64  `json:"id"`
	Username   string `json:"username"`
	Role       int    `json:"role"`
	Studio     string `json:"studio"`
	Status     int    `json:"status"`
	DisabledAt int64  `json:"disabled_at"`
	CreatedAt  int64  `json:"created_at"`
	UpdatedAt  int64  `json:"updated_at"`
}

// authUserFromRow scans the user-facing columns (no password hash). Used by
// list/get endpoints that must never echo the hash back to clients.
func authUserFromRow(row interface{ Scan(...any) error }) (authUser, error) {
	var u authUser
	err := row.Scan(&u.ID, &u.Username, &u.Role, &u.Studio, &u.Status, &u.DisabledAt, &u.CreatedAt, &u.UpdatedAt)
	return u, err
}

func authUserByUsername(username string) (id int64, hash string, role int, studio string, status int, err error) {
	err = db.QueryRow(
		`SELECT id, password_hash, role, studio, status FROM rs_auth_user WHERE username=$1`,
		username,
	).Scan(&id, &hash, &role, &studio, &status)
	return
}

func authUserByID(id int64) (authUser, error) {
	row := db.QueryRow(
		`SELECT id, username, role, studio, status, disabled_at, created_at, updated_at FROM rs_auth_user WHERE id=$1`,
		id,
	)
	return authUserFromRow(row)
}

func countAuthUsers() (int, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM rs_auth_user`).Scan(&n)
	return n, err
}

// seedAdminUser is invoked once after table creation. It promotes the
// compose-supplied ADMIN_USERNAME/ADMIN_PASSWORD into a real DB row so the
// first deploy has a working super-admin login. Subsequent deploys leave the
// table untouched — admins manage users from the UI.
func seedAdminUser() {
	if adminUser == "" || adminPass == "" {
		return
	}
	n, err := countAuthUsers()
	if err != nil {
		log.Printf("[auth-seed] count error: %v", err)
		return
	}
	if n > 0 {
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(adminPass), bcrypt.DefaultCost)
	if err != nil {
		log.Printf("[auth-seed] hash error: %v", err)
		return
	}
	now := time.Now().Unix()
	if _, err := db.Exec(
		`INSERT INTO rs_auth_user (username, password_hash, role, studio, created_at, updated_at)
		 VALUES ($1, $2, $3, '', $4, $4)`,
		adminUser, string(hash), minSuperAdminRole, now,
	); err != nil {
		log.Printf("[auth-seed] insert error: %v", err)
		return
	}
	log.Printf("[auth-seed] seeded super-admin user %q from ADMIN_USERNAME env", adminUser)
}

// ---- Lark Notification ----

var (
	larkWebhook          string
	notifyHoursThreshold float64
	notifyUSDThreshold   float64
	notifyMu             sync.Mutex
	lastNotified         = map[string]time.Time{}

	// Single-flight guard for the manual aggregate-today refresh so a
	// double click (or multiple operators) can't race aggregateDay against
	// itself.
	refreshMu      sync.Mutex
	refreshRunning bool
)

func canNotify(key string) bool {
	notifyMu.Lock()
	defer notifyMu.Unlock()
	if t, ok := lastNotified[key]; ok && time.Since(t) < time.Hour {
		return false
	}
	lastNotified[key] = time.Now()
	return true
}

func sendLark(msg string) {
	sendLarkTo(larkWebhook, msg)
}

// sendLarkTo posts a Lark text message to an explicit webhook URL. Used by the
// group-balance alerts (larkWebhook) and the supplier quota alerts, which point
// at independently-configured webhooks.
func sendLarkTo(webhook, msg string) {
	if webhook == "" {
		return
	}
	if err := postLark(webhook, msg); err != nil {
		log.Printf("lark notify error: %v", err)
	}
}

// postLark posts a Lark text message and reports transport errors, non-2xx
// statuses and Lark's own non-zero error codes, for callers that surface the
// result (e.g. a "push now" button).
func postLark(webhook, msg string) error {
	return postLarkPayload(webhook, map[string]any{
		"msg_type": "text",
		"content":  map[string]string{"text": msg},
	})
}

// postLarkPayload posts any Lark bot message body (text, interactive card)
// with the same error reporting as postLark.
func postLarkPayload(webhook string, payload any) error {
	body, _ := json.Marshal(payload)
	resp, err := http.Post(webhook, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("lark HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var r struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if json.Unmarshal(raw, &r) == nil && r.Code != 0 {
		return fmt.Errorf("lark error %d: %s", r.Code, r.Msg)
	}
	return nil
}

func fmtHours(h float64) string {
	if h >= 24*30 {
		return ">30天"
	}
	if h >= 24 {
		return fmt.Sprintf("%d天%d小时", int(h/24), int(h)%24)
	}
	return fmt.Sprintf("%.1f小时", h)
}

// groupThreshold is the per-group alert configuration stored in
// report_notify_group_threshold. A nil USD/Hours value means "inherit the
// global NOTIFY_*_THRESHOLD env default".
type groupThreshold struct {
	Group     string   `json:"group"`
	USD       *float64 `json:"usd_threshold"`
	Hours     *float64 `json:"hours_threshold"`
	Enabled   bool     `json:"enabled"`
	Note      string   `json:"note"`
	UpdatedAt int64    `json:"updated_at"`
}

// resolve returns the effective thresholds after applying the env fallbacks.
func (t groupThreshold) resolve() (usd, hours float64) {
	usd, hours = notifyUSDThreshold, notifyHoursThreshold
	if t.USD != nil {
		usd = *t.USD
	}
	if t.Hours != nil {
		hours = *t.Hours
	}
	return
}

func loadGroupThresholds() (map[string]groupThreshold, error) {
	rows, err := db.Query(`SELECT "group", usd_threshold, hours_threshold, enabled, COALESCE(note,''), updated_at
	                         FROM report_notify_group_threshold`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]groupThreshold{}
	for rows.Next() {
		var t groupThreshold
		var usd, hours sql.NullFloat64
		if err := rows.Scan(&t.Group, &usd, &hours, &t.Enabled, &t.Note, &t.UpdatedAt); err != nil {
			return nil, err
		}
		if usd.Valid {
			v := usd.Float64
			t.USD = &v
		}
		if hours.Valid {
			v := hours.Float64
			t.Hours = &v
		}
		out[t.Group] = t
	}
	return out, rows.Err()
}

type groupBalance struct {
	Group             string   `json:"group"`
	Channels          int      `json:"channels"`
	ChannelsWithQuota int      `json:"channels_with_quota"`
	TotalQuotaUSD     float64  `json:"total_quota_usd"`
	TotalUsedUSD      float64  `json:"total_used_usd"`
	TotalRemainingUSD float64  `json:"total_remaining_usd"`
	LastHourUSD       float64  `json:"last_hour_usd"`
	ETAHours          *float64 `json:"eta_hours"`
}

// aggregateGroupBalances buckets enabled channels by channels."group". A
// channel that serves several comma-separated groups is counted in each one,
// so the group totals deliberately overlap — a shared key running dry must
// alert every group that depends on it.
//
// Quota/used only count channels with a configured quota row (mixing in
// unmetered keys produced nonsensical negative remainders), while the burn
// rate counts every enabled channel in the group so the eta stays pessimistic.
//
// Remaining is summed per channel and clamped at 0, because an exhausted key
// contributes no spendable balance — subtracting group totals instead let an
// over-used key silently cancel out a healthy key's remaining balance and
// suppress the alert.
func aggregateGroupBalances(channels []ChannelRow) []groupBalance {
	byGroup := map[string]*groupBalance{}
	for _, ch := range channels {
		for _, g := range strings.Split(ch.Group, ",") {
			g = strings.TrimSpace(g)
			if g == "" {
				g = "default"
			}
			b := byGroup[g]
			if b == nil {
				b = &groupBalance{Group: g}
				byGroup[g] = b
			}
			b.Channels++
			b.LastHourUSD += ch.LastHourUSD
			if ch.QuotaUSD != nil {
				b.ChannelsWithQuota++
				b.TotalQuotaUSD += *ch.QuotaUSD
				b.TotalUsedUSD += ch.UsedUSD
				b.TotalRemainingUSD += math.Max(0, *ch.QuotaUSD-ch.UsedUSD)
			}
		}
	}
	out := make([]groupBalance, 0, len(byGroup))
	for _, b := range byGroup {
		if b.LastHourUSD > 0 {
			eta := b.TotalRemainingUSD / b.LastHourUSD
			b.ETAHours = &eta
		}
		out = append(out, *b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Group < out[j].Group })
	return out
}

func checkAndNotify() {
	if larkWebhook == "" {
		return
	}
	channels, err := queryKeyData()
	if err != nil {
		log.Printf("checkAndNotify query error: %v", err)
		return
	}
	thresholds, err := loadGroupThresholds()
	if err != nil {
		log.Printf("checkAndNotify threshold error: %v", err)
		return
	}

	for _, b := range aggregateGroupBalances(channels) {
		if b.ChannelsWithQuota == 0 {
			continue
		}
		th, configured := thresholds[b.Group]
		if configured && !th.Enabled {
			continue
		}
		usdThreshold, hoursThreshold := th.resolve()

		if hoursThreshold > 0 && b.ETAHours != nil && *b.ETAHours < hoursThreshold && canNotify("hours:"+b.Group) {
			sendLark(fmt.Sprintf(
				"⚠️ 分组 %s Key 余量预警\n剩余额度：$%.2f / $%.2f\n最近1小时消耗：$%.4f\n预计剩余时长：%s（低于阈值 %.0f 小时）",
				b.Group, b.TotalRemainingUSD, b.TotalQuotaUSD, b.LastHourUSD, fmtHours(*b.ETAHours), hoursThreshold,
			))
		}

		if usdThreshold > 0 && b.TotalRemainingUSD < usdThreshold && canNotify("usd:"+b.Group) {
			eta := "未知"
			if b.ETAHours != nil {
				eta = fmtHours(*b.ETAHours)
			}
			sendLark(fmt.Sprintf(
				"🚨 分组 %s Key 余额不足\n剩余额度：$%.2f（低于阈值 $%.2f）\n最近1小时消耗：$%.4f\n预计剩余时长：%s",
				b.Group, b.TotalRemainingUSD, usdThreshold, b.LastHourUSD, eta,
			))
		}
	}
}

func startNotifyLoop() {
	if larkWebhook == "" {
		return
	}
	ticker := time.NewTicker(10 * time.Minute)
	go func() {
		for range ticker.C {
			if !IsLeader() {
				continue
			}
			checkAndNotify()
		}
	}()
}

// notifyGroupState mirrors the per-group calculation in checkAndNotify but
// reports the outcome without sending. Used by /api/notify/status.
type notifyGroupState struct {
	groupBalance
	Configured     bool            `json:"configured"`
	Muted          bool            `json:"muted"`
	USDThreshold   float64         `json:"usd_threshold"`
	HoursThreshold float64         `json:"hours_threshold"`
	WouldAlert     map[string]bool `json:"would_alert"`
}

type notifyState struct {
	LarkConfigured    bool                 `json:"lark_configured"`
	DefaultThresholds map[string]float64   `json:"default_thresholds"`
	Groups            []notifyGroupState   `json:"groups"`
	LastNotified      map[string]time.Time `json:"last_notified"`
}

func snapshotNotify() notifyState {
	st := notifyState{
		LarkConfigured: larkWebhook != "",
		DefaultThresholds: map[string]float64{
			"hours": notifyHoursThreshold,
			"usd":   notifyUSDThreshold,
		},
		Groups:       []notifyGroupState{},
		LastNotified: map[string]time.Time{},
	}
	notifyMu.Lock()
	for k, v := range lastNotified {
		st.LastNotified[k] = v
	}
	notifyMu.Unlock()

	channels, err := queryKeyData()
	if err != nil {
		return st
	}
	thresholds, err := loadGroupThresholds()
	if err != nil {
		return st
	}
	for _, b := range aggregateGroupBalances(channels) {
		th, configured := thresholds[b.Group]
		usdThreshold, hoursThreshold := th.resolve()
		g := notifyGroupState{
			groupBalance:   b,
			Configured:     configured,
			Muted:          configured && !th.Enabled,
			USDThreshold:   usdThreshold,
			HoursThreshold: hoursThreshold,
			WouldAlert:     map[string]bool{},
		}
		if !g.Muted && b.ChannelsWithQuota > 0 {
			g.WouldAlert["hours"] = hoursThreshold > 0 && b.ETAHours != nil && *b.ETAHours < hoursThreshold
			g.WouldAlert["usd"] = usdThreshold > 0 && b.TotalRemainingUSD < usdThreshold
		}
		st.Groups = append(st.Groups, g)
	}
	return st
}

func handleNotifyStatus(c *gin.Context) {
	c.JSON(http.StatusOK, snapshotNotify())
}

func handleNotifyThresholdsList(c *gin.Context) {
	thresholds, err := loadGroupThresholds()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	out := make([]groupThreshold, 0, len(thresholds))
	for _, t := range thresholds {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Group < out[j].Group })
	c.JSON(http.StatusOK, gin.H{
		"thresholds": out,
		"defaults":   map[string]float64{"hours": notifyHoursThreshold, "usd": notifyUSDThreshold},
	})
}

func handleNotifyThresholdsSave(c *gin.Context) {
	var payload []struct {
		Group   string   `json:"group"`
		USD     *float64 `json:"usd_threshold"`
		Hours   *float64 `json:"hours_threshold"`
		Enabled *bool    `json:"enabled"`
		Note    string   `json:"note"`
	}
	if err := c.ShouldBindJSON(&payload); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if len(payload) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "empty payload"})
		return
	}
	now := time.Now().Unix()
	saved := 0
	for _, p := range payload {
		g := strings.TrimSpace(p.Group)
		if g == "" {
			continue
		}
		if (p.USD != nil && *p.USD < 0) || (p.Hours != nil && *p.Hours < 0) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "thresholds must be >= 0 (omit to inherit the default)"})
			return
		}
		enabled := true
		if p.Enabled != nil {
			enabled = *p.Enabled
		}
		if _, err := db.Exec(`
			INSERT INTO report_notify_group_threshold ("group", usd_threshold, hours_threshold, enabled, note, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6)
			ON CONFLICT ("group") DO UPDATE
			   SET usd_threshold=$2, hours_threshold=$3, enabled=$4, note=$5, updated_at=$6`,
			g, p.USD, p.Hours, enabled, p.Note, now); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		saved++
	}
	c.JSON(http.StatusOK, gin.H{"saved": saved})
}

// handleNotifyThresholdsDelete drops a group override so it falls back to the
// env defaults. Group comes from the query string because group names may
// contain slashes.
func handleNotifyThresholdsDelete(c *gin.Context) {
	group := strings.TrimSpace(c.Query("group"))
	if group == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "group required"})
		return
	}
	if _, err := db.Exec(`DELETE FROM report_notify_group_threshold WHERE "group"=$1`, group); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// handleNotifyCheck runs the standard alert check (still respects canNotify).
func handleNotifyCheck(c *gin.Context) {
	go checkAndNotify()
	c.JSON(http.StatusOK, gin.H{"ok": true, "triggered": true})
}

// handleNotifyTest fires a synthetic test alert to Lark, bypassing thresholds
// and suppression so operators can verify wiring end-to-end.
func handleNotifyTest(c *gin.Context) {
	if larkWebhook == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "LARK_WEBHOOK not configured"})
		return
	}
	sendLark("🔧 Lark 通道测试 from report-service @ " + time.Now().Format("2006-01-02 15:04:05"))
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// handleNotifyDigest pushes every group's current balance to Lark on demand.
// Unlike checkAndNotify it ignores thresholds, mute flags and the suppression
// window — an operator asking for the digest wants the full picture now.
func handleNotifyDigest(c *gin.Context) {
	if larkWebhook == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "LARK_WEBHOOK not configured"})
		return
	}
	channels, err := queryKeyData()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	balances := aggregateGroupBalances(channels)
	if len(balances) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no enabled channels to report"})
		return
	}

	var msg strings.Builder
	fmt.Fprintf(&msg, "📊 分组余额播报 @ %s", time.Now().Format("2006-01-02 15:04:05"))
	for _, g := range balances {
		if g.ChannelsWithQuota == 0 {
			fmt.Fprintf(&msg, "\n\n【%s】%d 个 Key，未配置额度\n最近1小时消耗：$%.4f",
				g.Group, g.Channels, g.LastHourUSD)
			continue
		}
		pct := 0.0
		if g.TotalQuotaUSD > 0 {
			pct = g.TotalRemainingUSD / g.TotalQuotaUSD * 100
		}
		eta := "未知"
		if g.ETAHours != nil {
			eta = fmtHours(*g.ETAHours)
		}
		fmt.Fprintf(&msg, "\n\n【%s】%d 个 Key（%d 个已配额度）\n剩余额度：$%.2f / $%.2f（%.1f%%）\n最近1小时消耗：$%.4f\n预计剩余时长：%s",
			g.Group, g.Channels, g.ChannelsWithQuota,
			g.TotalRemainingUSD, g.TotalQuotaUSD, pct, g.LastHourUSD, eta)
	}
	sendLark(msg.String())
	c.JSON(http.StatusOK, gin.H{"ok": true, "groups": len(balances)})
}

// ---- Daily Cache ----

type DailyRow struct {
	Hour        string `json:"hour"`
	UserID      int    `json:"user_id"`
	Username    string `json:"username"`
	TokenID     int    `json:"token_id"`
	TokenName   string `json:"token_name"`
	ChannelID   int    `json:"channel_id"`
	ChannelName string `json:"channel_name"`
	Group       string `json:"group"`
	Model       string `json:"model"`
	// Studio is the supplier identity the 供应商账单 tab groups by: the channel
	// tag, else the MMDD-<studio>- channel-name segment. Only /api/report
	// fills it; aggregation never stores it.
	Studio           string  `json:"studio"`
	RequestCount     int     `json:"request_count"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	TotalTokens      int64   `json:"total_tokens"`
	InputCost        float64 `json:"input_cost"`
	OutputCost       float64 `json:"output_cost"`
	CacheReadCost    float64 `json:"cache_read_cost"`
	CacheWriteCost   float64 `json:"cache_write_cost"`
	TotalCost        float64 `json:"total_cost"`
}

// aggKey matches the DB PRIMARY KEY exactly to avoid ON CONFLICT drops
type aggKey struct {
	hour                       string
	userID, tokenID, channelID int
	model                      string
}

// aggregateHour processes a single UTC hour and merges into aggMap.
// Splitting by hour avoids loading 100k+ rows in a single query
// which caused silent iteration failures with large daily volumes.
func aggregateHour(startTS, endTS int64, aggMap map[aggKey]*DailyRow) error {
	query := `
SELECT
  l.created_at, l.user_id, COALESCE(l.username,''), l.token_id, COALESCE(l.token_name,''),
  l.channel_id, COALESCE(c.name,'') as channel_name, COALESCE(l."group",''), l.model_name,
  l.prompt_tokens, l.completion_tokens, l.quota, COALESCE(l.other, '{}') as other_json
FROM logs l
LEFT JOIN channels c ON l.channel_id = c.id
WHERE l.type = 2 AND l.created_at >= $1 AND l.created_at < $2` + excludeChannelTestLogsQualified

	rows, err := db.Query(query, startTS, endTS)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var createdAt int64
		var userID, tokenID, channelID int
		var username, tokenName, channelName, groupName, modelName, otherJSON string
		var promptTokens, completionTokens, quota int64

		if err := rows.Scan(&createdAt, &userID, &username, &tokenID, &tokenName,
			&channelID, &channelName, &groupName, &modelName, &promptTokens, &completionTokens, &quota, &otherJSON); err != nil {
			return err
		}

		t := time.Unix(createdAt, 0).UTC()
		hour := t.Format("2006-01-02 15:00")

		var other map[string]interface{}
		json.Unmarshal([]byte(otherJSON), &other)

		cacheRead := getIntFromOther(other, "cache_tokens")
		cacheWrite := getIntFromOther(other, "cache_creation_tokens")
		modelRatio := getFloatFromOther(other, "model_ratio")
		completionRatio := getFloatFromOther(other, "completion_ratio")
		cacheRatio := getFloatFromOther(other, "cache_ratio")
		cacheCreationRatio := getFloatFromOther(other, "cache_creation_ratio")
		groupRatio := getFloatFromOther(other, "group_ratio")
		if groupRatio == 0 {
			groupRatio = 1
		}

		totalCost := float64(quota) / quotaPerUnit
		var inputCost, outputCost, cacheReadCost, cacheWriteCost float64
		if modelRatio > 0 {
			pricePerInputToken := modelRatio * groupRatio * 2 / 1000000
			inputCost = float64(promptTokens) * pricePerInputToken
			outputCost = float64(completionTokens) * pricePerInputToken * completionRatio
			cacheReadCost = float64(cacheRead) * pricePerInputToken * cacheRatio
			cacheWriteCost = float64(cacheWrite) * pricePerInputToken * cacheCreationRatio
		} else {
			inputCost = totalCost
		}

		k := aggKey{hour, userID, tokenID, channelID, modelName}
		row, ok := aggMap[k]
		if !ok {
			row = &DailyRow{
				Hour: hour, UserID: userID, Username: username,
				TokenID: tokenID, TokenName: tokenName,
				ChannelID: channelID, ChannelName: channelName,
				Group: groupName, Model: modelName,
			}
			aggMap[k] = row
		} else if row.Group == "" && groupName != "" {
			row.Group = groupName
		}
		row.RequestCount++
		row.InputTokens += promptTokens
		row.OutputTokens += completionTokens
		row.CacheReadTokens += cacheRead
		row.CacheWriteTokens += cacheWrite
		row.TotalTokens += promptTokens + completionTokens + cacheRead + cacheWrite
		row.InputCost += inputCost
		row.OutputCost += outputCost
		row.CacheReadCost += cacheReadCost
		row.CacheWriteCost += cacheWriteCost
		row.TotalCost += totalCost
	}
	// MUST check rows.Err() — silent iteration failures otherwise drop data
	return rows.Err()
}

func aggregateDay(dateStr string) error {
	loc := time.UTC
	day, err := time.ParseInLocation("2006-01-02", dateStr, loc)
	if err != nil {
		return err
	}

	aggMap := make(map[aggKey]*DailyRow)

	// Process each UTC hour separately to keep per-query row counts bounded
	for h := 0; h < 24; h++ {
		hourStart := day.Add(time.Duration(h) * time.Hour).Unix()
		hourEnd := hourStart + 3600
		if err := aggregateHour(hourStart, hourEnd, aggMap); err != nil {
			return fmt.Errorf("hour %d: %w", h, err)
		}
	}

	// Replace existing rows for this date atomically
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err = tx.Exec(`DELETE FROM report_daily_agg WHERE date = $1`, dateStr); err != nil {
		return err
	}

	stmt, err := tx.Prepare(`
		INSERT INTO report_daily_agg
		(date, hour, user_id, username, token_id, token_name, channel_id, channel_name, "group", model,
		 request_count, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
		 total_tokens, input_cost, output_cost, cache_read_cost, cache_write_cost, total_cost)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, row := range aggMap {
		if _, err = stmt.Exec(
			dateStr, row.Hour, row.UserID, row.Username, row.TokenID, row.TokenName,
			row.ChannelID, row.ChannelName, row.Group, row.Model,
			row.RequestCount, row.InputTokens, row.OutputTokens,
			row.CacheReadTokens, row.CacheWriteTokens, row.TotalTokens,
			roundTo(row.InputCost, 6), roundTo(row.OutputCost, 6),
			roundTo(row.CacheReadCost, 6), roundTo(row.CacheWriteCost, 6),
			roundTo(row.TotalCost, 6),
		); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	log.Printf("aggregated %s: %d rows", dateStr, len(aggMap))
	return nil
}

func backfillMissingDays() {
	// Aggregate any of the past 90 UTC days that has logs but no report_daily_agg
	// rows. Walk the days instead of SELECT DISTINCT over 90 days of logs: that
	// scan reads the whole table (token_name is outside every index) and on a
	// ~190GB logs table ran for 20+ minutes per restart, saturating disk IO.
	// Each probe below stops at the first matching row via the created_at index.
	todayStart := time.Now().UTC().Truncate(24 * time.Hour)
	today := todayStart.Format("2006-01-02")
	for i := 90; i >= 1; i-- {
		day := todayStart.AddDate(0, 0, -i)
		d := day.Format("2006-01-02")
		var aggregated bool
		if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM report_daily_agg WHERE date = $1)`, d).Scan(&aggregated); err != nil {
			log.Printf("backfill check %s error: %v", d, err)
			return
		}
		if aggregated {
			continue
		}
		var hasLogs bool
		if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM logs WHERE type=2 AND created_at >= $1 AND created_at < $2`+excludeChannelTestLogs+`)`,
			day.Unix(), day.AddDate(0, 0, 1).Unix()).Scan(&hasLogs); err != nil {
			log.Printf("backfill check %s error: %v", d, err)
			return
		}
		if !hasLogs {
			continue
		}
		log.Printf("backfilling %s...", d)
		if err := aggregateDay(d); err != nil {
			log.Printf("backfill %s error: %v", d, err)
		}
	}

	// one-time retrofill: re-aggregate recent days that have no group column populated
	// (covers data written before the `group` column existed)
	retroCutoff := time.Now().UTC().AddDate(0, 0, -30).Format("2006-01-02")
	retroRows, err := db.Query(`
		SELECT date FROM report_daily_agg
		WHERE date >= $1
		GROUP BY date
		HAVING MAX("group") = ''
		ORDER BY date`, retroCutoff)
	if err == nil {
		var retroDates []string
		for retroRows.Next() {
			var d string
			if err := retroRows.Scan(&d); err == nil {
				retroDates = append(retroDates, d)
			}
		}
		retroRows.Close()
		for _, d := range retroDates {
			if d == today {
				continue
			}
			log.Printf("retrofilling group for %s...", d)
			if err := aggregateDay(d); err != nil {
				log.Printf("retrofill %s error: %v", d, err)
			}
		}
	}

	// Always refresh today
	log.Printf("refreshing today (%s)...", today)
	if err := aggregateDay(today); err != nil {
		log.Printf("refresh today error: %v", err)
	}
}

// reportRefreshDays is how many trailing UTC days the one-time boot heal
// re-aggregates in full. On deploy/restart this repairs days that froze a few
// percent short under the old today-only logic. Steady-state freshness is
// handled by the cheaper hourly-window refresh below. Tunable via
// REPORT_REFRESH_DAYS.
func reportRefreshDays() int {
	if v := strings.TrimSpace(os.Getenv("REPORT_REFRESH_DAYS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 30 {
			return n
		}
	}
	return 2
}

// reportRefreshHours is the trailing window of UTC hour-buckets the periodic
// refresh recomputes each tick. A few hours keeps the current day fresh AND
// folds in late / post-midnight-boundary logs: the window slides across UTC
// midnight, so a day's final hours keep updating for this many hours after
// they end (which is what the old today-only refresh failed to do, leaving
// completed days frozen short of the raw logs). Far cheaper than rescanning
// whole days. Tunable via REPORT_REFRESH_HOURS.
func reportRefreshHours() int {
	if v := strings.TrimSpace(os.Getenv("REPORT_REFRESH_HOURS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 168 {
			return n
		}
	}
	return 3
}

func refreshIntervalMinutes() int {
	if v := strings.TrimSpace(os.Getenv("REPORT_REFRESH_INTERVAL_MIN")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 240 {
			return n
		}
	}
	return 5
}

// refreshRecentDays re-aggregates the trailing window of full UTC days (atomic
// per-date DELETE+re-INSERT). Used only for the one-time boot heal.
func refreshRecentDays() {
	now := time.Now().UTC()
	for i := reportRefreshDays() - 1; i >= 0; i-- {
		d := now.AddDate(0, 0, -i).Format("2006-01-02")
		if err := aggregateDay(d); err != nil {
			log.Printf("boot heal %s error: %v", d, err)
		}
	}
}

// refreshRecentHours recomputes just the last reportRefreshHours() UTC
// hour-buckets and replaces exactly those rows. The `hour` column is a
// zero-padded "YYYY-MM-DD HH:00" string, so a lexicographic BETWEEN range is a
// chronological range and naturally spans two UTC dates around midnight.
func refreshRecentHours() {
	n := reportRefreshHours()
	cur := time.Now().UTC().Truncate(time.Hour)
	start := cur.Add(-time.Duration(n-1) * time.Hour)

	aggMap := make(map[aggKey]*DailyRow)
	for h := start; !h.After(cur); h = h.Add(time.Hour) {
		if err := aggregateHour(h.Unix(), h.Add(time.Hour).Unix(), aggMap); err != nil {
			log.Printf("recent-hours agg %s error: %v", h.Format("2006-01-02 15:00"), err)
			return
		}
	}

	tx, err := db.Begin()
	if err != nil {
		log.Printf("recent-hours begin error: %v", err)
		return
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM report_daily_agg WHERE hour >= $1 AND hour <= $2`,
		start.Format("2006-01-02 15:00"), cur.Format("2006-01-02 15:00")); err != nil {
		log.Printf("recent-hours delete error: %v", err)
		return
	}
	stmt, err := tx.Prepare(`
		INSERT INTO report_daily_agg
		(date, hour, user_id, username, token_id, token_name, channel_id, channel_name, "group", model,
		 request_count, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
		 total_tokens, input_cost, output_cost, cache_read_cost, cache_write_cost, total_cost)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)`)
	if err != nil {
		log.Printf("recent-hours prepare error: %v", err)
		return
	}
	defer stmt.Close()
	for _, row := range aggMap {
		date := row.Hour
		if len(date) >= 10 {
			date = date[:10]
		}
		if _, err := stmt.Exec(
			date, row.Hour, row.UserID, row.Username, row.TokenID, row.TokenName,
			row.ChannelID, row.ChannelName, row.Group, row.Model,
			row.RequestCount, row.InputTokens, row.OutputTokens,
			row.CacheReadTokens, row.CacheWriteTokens, row.TotalTokens,
			roundTo(row.InputCost, 6), roundTo(row.OutputCost, 6),
			roundTo(row.CacheReadCost, 6), roundTo(row.CacheWriteCost, 6),
			roundTo(row.TotalCost, 6),
		); err != nil {
			log.Printf("recent-hours insert error: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		log.Printf("recent-hours commit error: %v", err)
	}
}

func startDailyRefresh() {
	// Boot heal: wait until we actually hold leadership (election takes a few
	// seconds after start — checking IsLeader() at t=0 would race and skip),
	// then fill historical gaps and repair the last few days in full once.
	go func() {
		for !IsLeader() {
			time.Sleep(10 * time.Second)
		}
		backfillMissingDays()
		refreshRecentDays()
	}()
	// Steady-state: cheap rolling re-aggregation of the last few UTC hours.
	ticker := time.NewTicker(time.Duration(refreshIntervalMinutes()) * time.Minute)
	go func() {
		for range ticker.C {
			if !IsLeader() {
				continue
			}
			refreshRecentHours()
		}
	}()
}

// ---- Key data ----

type ChannelRow struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Key  string `json:"key"`
	// FullKey is the un-masked key. Populated ONLY when Status == 3
	// (auto-disabled), so the AllKeys export can surface dead keys for
	// rotation/inspection. Enabled (status=1) and manually-disabled
	// (status=2) keys must stay masked — never populate FullKey for them.
	FullKey string `json:"full_key,omitempty"`
	Status  int    `json:"status"`
	Type    int    `json:"type"`
	Tag     string `json:"tag"`
	// Group is the raw channels."group" value — a comma-separated list when
	// the channel serves several groups.
	Group       string  `json:"group"`
	Priority    int     `json:"priority"`
	UsedUSD     float64 `json:"used_usd"`
	LastHourUSD float64 `json:"last_hour_usd"`
	// Rpm mirrors newapi's usage-log RPM (count of type=2 rows in the last
	// 60s). Populated per-channel by queryAllKeys so the client can sum
	// them into a system-wide real-time total. queryKeyData leaves it 0.
	Rpm          int      `json:"rpm"`
	QuotaUSD     *float64 `json:"quota_usd"`
	UnitPriceCNY *float64 `json:"unit_price_cny"`
	Note         string   `json:"note"`
	// Estimated OpenAI usage tier from rs_key_tier (Key Capacity only). Nil
	// when the channel was never probed or the probe could not read limits.
	Tier         *int   `json:"tier,omitempty"`
	TierLimitRPM int64  `json:"tier_limit_rpm,omitempty"`
	TierLimitTPM int64  `json:"tier_limit_tpm,omitempty"`
	TierProbedAt int64  `json:"tier_probed_at,omitempty"`
	TierError    string `json:"tier_error,omitempty"`
	// TPM usage on the key's main model: tokens logged in the last 60s against
	// that model's per-minute limit (from the tier probe). Key Capacity only.
	MainModel    string `json:"main_model,omitempty"`
	MainLimitTPM int64  `json:"main_limit_tpm,omitempty"`
	MainUsedTPM  int64  `json:"main_used_tpm,omitempty"`
	// Alerts explains why a key is currently throttled or routed around
	// (Key Capacity only); empty when healthy.
	Alerts []string `json:"alerts,omitempty"`
}

type KeySummary struct {
	Channels      []ChannelRow `json:"channels"`
	TotalLastHour float64      `json:"total_last_hour"`
}

func queryKeyData() ([]ChannelRow, error) {
	rows, err := db.Query(`
		SELECT c.id, COALESCE(c.name,''), c.key, COALESCE(c.status,1), COALESCE(c.type,0), COALESCE(c.tag,''),
		       COALESCE(c."group",''), COALESCE(c.priority,0),
		       COALESCE(c.used_quota,0), q.quota_usd, q.unit_price_cny, COALESCE(q.note,''),
		       t.tier, COALESCE(t.limit_requests,0), COALESCE(t.limit_tokens,0),
		       COALESCE(t.probed_at,0), COALESCE(t.error,''),
		       COALESCE(t.main_model,''), COALESCE(t.main_limit_tpm,0)
		FROM channels c
		LEFT JOIN report_key_quotas q ON q.channel_id = c.id
		LEFT JOIN rs_key_tier t ON t.channel_id = c.id
		WHERE c.status = 1
		ORDER BY c.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	channels := make([]ChannelRow, 0)
	idxMap := make(map[int]int)
	for rows.Next() {
		var r ChannelRow
		var usedQuota int64
		var quotaUSD, unitPrice sql.NullFloat64
		var tier sql.NullInt64
		if err := rows.Scan(&r.ID, &r.Name, &r.Key, &r.Status, &r.Type, &r.Tag, &r.Group, &r.Priority, &usedQuota, &quotaUSD, &unitPrice, &r.Note,
			&tier, &r.TierLimitRPM, &r.TierLimitTPM, &r.TierProbedAt, &r.TierError, &r.MainModel, &r.MainLimitTPM); err != nil {
			return nil, err
		}
		if tier.Valid {
			v := int(tier.Int64)
			r.Tier = &v
		}
		r.UsedUSD = roundTo(float64(usedQuota)/quotaPerUnit, 4)
		if quotaUSD.Valid {
			v := roundTo(quotaUSD.Float64, 4)
			r.QuotaUSD = &v
		}
		if unitPrice.Valid {
			v := roundTo(unitPrice.Float64, 4)
			r.UnitPriceCNY = &v
		}
		if len(r.Key) > 8 {
			r.Key = "…" + r.Key[len(r.Key)-8:]
		}
		idxMap[r.ID] = len(channels)
		channels = append(channels, r)
	}

	now := time.Now().Unix()
	oneHourAgo := now - 3600
	lhRows, err := db.Query(`SELECT channel_id, COALESCE(SUM(quota),0) FROM logs WHERE type=2 AND created_at>=$1 AND created_at<$2`+excludeChannelTestLogs+` GROUP BY channel_id`, oneHourAgo, now)
	if err != nil {
		return nil, err
	}
	defer lhRows.Close()
	for lhRows.Next() {
		var chID int
		var q int64
		if err := lhRows.Scan(&chID, &q); err != nil {
			return nil, err
		}
		if idx, ok := idxMap[chID]; ok {
			channels[idx].LastHourUSD = roundTo(float64(q)/quotaPerUnit, 6)
		}
	}
	tpmRows, err := db.Query(`
		SELECT channel_id, model_name, COALESCE(SUM(prompt_tokens + completion_tokens), 0)
		FROM logs WHERE type = 2 AND created_at >= $1 GROUP BY 1, 2`, now-60)
	if err != nil {
		return nil, err
	}
	for tpmRows.Next() {
		var chID int
		var model string
		var used int64
		if err := tpmRows.Scan(&chID, &model, &used); err != nil {
			tpmRows.Close()
			return nil, err
		}
		if idx, ok := idxMap[chID]; ok && channels[idx].MainModel == model {
			channels[idx].MainUsedTPM = used
		}
	}
	tpmRows.Close()
	if err := attachKeyAlerts(channels, idxMap, now); err != nil {
		log.Printf("[keys] alerts: %v", err)
	}
	return channels, nil
}

// attachKeyAlerts marks keys that the schedulers are currently routing around
// (or that are throttled right now) with human-readable reasons for Key
// Capacity: a model in 429 cooldown, a priority demoted by 429 tuning, an
// unrestored stream-guard action, or a burst of 429s in the last 10 minutes.
func attachKeyAlerts(channels []ChannelRow, idxMap map[int]int, now int64) error {
	add := func(id int, reason string) {
		if idx, ok := idxMap[id]; ok {
			channels[idx].Alerts = append(channels[idx].Alerts, reason)
		}
	}
	rows, err := db.Query(`
		SELECT channel_id, model, restore_at FROM rs_remote_model_cooldown
		WHERE profile_id = 0 AND state = 'cooling' AND NOT dry_run`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int
		var model string
		var restoreAt int64
		if err := rows.Scan(&id, &model, &restoreAt); err != nil {
			rows.Close()
			return err
		}
		add(id, fmt.Sprintf("限流冷却：%s 已下线，约 %d 分钟后恢复", model, max(0, (restoreAt-now+59)/60)))
	}
	rows.Close()

	rows, err = db.Query(`
		SELECT s.channel_id, s.base_priority, COALESCE(c.priority, 0)
		FROM rs_channel_priority_state s JOIN channels c ON c.id = s.channel_id
		WHERE COALESCE(c.priority, 0) < s.base_priority`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, base, cur int
		if err := rows.Scan(&id, &base, &cur); err != nil {
			rows.Close()
			return err
		}
		add(id, fmt.Sprintf("429 限流降权：优先级 %d（基线 %d）", cur, base))
	}
	rows.Close()

	rows, err = db.Query(`
		SELECT channel_id, model, action, failed, streams FROM rs_stream_guard_event
		WHERE restored_at = 0 AND created_at >= $1 ORDER BY id`, now-24*3600)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, failed, streams int
		var model, action string
		if err := rows.Scan(&id, &model, &action, &failed, &streams); err != nil {
			rows.Close()
			return err
		}
		what := "已降优先级"
		if strings.Contains(action, "strip_model") {
			what = model + " 已下线并降优先级"
			if !strings.Contains(action, "demote") {
				what = model + " 已下线"
			}
		}
		add(id, fmt.Sprintf("断流：%s 流失败 %d/%d，%s（可能快没额度）", model, failed, streams, what))
	}
	rows.Close()

	rows, err = db.Query(`
		SELECT channel_id, COUNT(*) FROM logs
		WHERE type = 5 AND created_at >= $1 AND content LIKE '%status_code=429%'
		GROUP BY channel_id HAVING COUNT(*) >= 5`, now-600)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, n int
		if err := rows.Scan(&id, &n); err != nil {
			rows.Close()
			return err
		}
		add(id, fmt.Sprintf("近 10 分钟 429 限流 %d 次", n))
	}
	rows.Close()
	return nil
}

func queryTotalLastHour() (float64, error) {
	now := time.Now().Unix()
	oneHourAgo := now - 3600
	var total int64
	err := db.QueryRow(`SELECT COALESCE(SUM(quota),0) FROM logs WHERE type=2 AND created_at>=$1 AND created_at<$2`+excludeChannelTestLogs, oneHourAgo, now).Scan(&total)
	if err != nil {
		return 0, err
	}
	return roundTo(float64(total)/quotaPerUnit, 6), nil
}

func queryAllKeys(startTS, endTS int64, studio string) ([]ChannelRow, error) {
	query := `
		SELECT c.id, COALESCE(c.name,''), c.key, COALESCE(c.status,1), COALESCE(c.type,0), COALESCE(c.tag,''),
		       COALESCE(c."group",''), COALESCE(c.priority,0),
		       COALESCE(c.used_quota,0), q.quota_usd, q.unit_price_cny, COALESCE(q.note,'')
		FROM channels c
		LEFT JOIN report_key_quotas q ON q.channel_id = c.id`
	args := []any{}
	conds := []string{}
	if startTS > 0 {
		args = append(args, startTS)
		conds = append(conds, fmt.Sprintf("c.created_time >= $%d", len(args)))
	}
	if endTS > 0 {
		args = append(args, endTS)
		conds = append(conds, fmt.Sprintf("c.created_time < $%d", len(args)))
	}
	if studio != "" {
		args = append(args, studio)
		conds = append(conds, fmt.Sprintf("c.tag = $%d", len(args)))
	}
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += ` ORDER BY c.id`
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	channels := make([]ChannelRow, 0)
	idxMap := make(map[int]int)
	for rows.Next() {
		var r ChannelRow
		var usedQuota int64
		var quotaUSD, unitPrice sql.NullFloat64
		if err := rows.Scan(&r.ID, &r.Name, &r.Key, &r.Status, &r.Type, &r.Tag, &r.Group, &r.Priority, &usedQuota, &quotaUSD, &unitPrice, &r.Note); err != nil {
			return nil, err
		}
		r.UsedUSD = roundTo(float64(usedQuota)/quotaPerUnit, 4)
		if quotaUSD.Valid {
			v := roundTo(quotaUSD.Float64, 4)
			r.QuotaUSD = &v
		}
		if unitPrice.Valid {
			v := roundTo(unitPrice.Float64, 4)
			r.UnitPriceCNY = &v
		}
		// Only auto-disabled channels expose the full key — they're the
		// rotation target for the export flow. Enabled and manually-disabled
		// channels must never leak the raw key here.
		if r.Status == 3 {
			r.FullKey = r.Key
		}
		if len(r.Key) > 8 {
			r.Key = "…" + r.Key[len(r.Key)-8:]
		}
		idxMap[r.ID] = len(channels)
		channels = append(channels, r)
	}

	// Real-time RPM: count of type=2 rows in the last 60s, grouped by
	// channel_id. Frontend sums these into a system-wide RPM. Same window
	// newapi's usage-log page uses.
	rpmSince := time.Now().Add(-60 * time.Second).Unix()
	rpmRows, err := db.Query(`SELECT channel_id, COUNT(*) FROM logs WHERE type=2 AND created_at >= $1`+excludeChannelTestLogs+` GROUP BY channel_id`, rpmSince)
	if err != nil {
		return nil, err
	}
	defer rpmRows.Close()
	for rpmRows.Next() {
		var chID, cnt int
		if err := rpmRows.Scan(&chID, &cnt); err != nil {
			return nil, err
		}
		if idx, ok := idxMap[chID]; ok {
			channels[idx].Rpm = cnt
		}
	}
	return channels, nil
}

// ---- Helpers ----

func getIntFromOther(m map[string]interface{}, key string) int64 {
	if m == nil {
		return 0
	}
	v, ok := m[key]
	if !ok {
		return 0
	}
	switch val := v.(type) {
	case float64:
		return int64(val)
	case json.Number:
		n, _ := val.Int64()
		return n
	}
	return 0
}

func getFloatFromOther(m map[string]interface{}, key string) float64 {
	if m == nil {
		return 0
	}
	v, ok := m[key]
	if !ok {
		return 0
	}
	switch val := v.(type) {
	case float64:
		return val
	case json.Number:
		f, _ := val.Float64()
		return f
	}
	return 0
}

func roundTo(f float64, places int) float64 {
	pow := math.Pow(10, float64(places))
	return math.Round(f*pow) / pow
}

// ---- Handlers ----

func handleSSOCallback(c *gin.Context) {
	tokenStr := c.Query("sso_token")
	if tokenStr == "" || len(ssoSecret) == 0 {
		log.Printf("[sso-callback] rejected: token=%v secret_set=%v", tokenStr != "", len(ssoSecret) > 0)
		c.Redirect(http.StatusFound, "/login?error=sso_failed")
		return
	}
	parsed, err := jwt.Parse(tokenStr, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method")
		}
		return ssoSecret, nil
	})
	if err != nil || !parsed.Valid {
		log.Printf("[sso-callback] token validation failed: %v", err)
		c.Redirect(http.StatusFound, "/login?error=sso_failed")
		return
	}
	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		c.Redirect(http.StatusFound, "/login?error=sso_failed")
		return
	}
	if iss, _ := claims["iss"].(string); iss != "new-api" {
		log.Printf("[sso-callback] unexpected issuer")
		c.Redirect(http.StatusFound, "/login?error=sso_failed")
		return
	}
	roleRaw, ok := claims["role"].(float64)
	if !ok {
		log.Printf("[sso-callback] missing or invalid role claim")
		c.Redirect(http.StatusFound, "/login?error=sso_failed")
		return
	}
	if int(roleRaw) < minUserRole {
		c.Redirect(http.StatusFound, "/login?error=sso_failed")
		return
	}
	ssoUsername, _ := claims["sub"].(string)
	localToken, err := newJWT(0, ssoUsername, normalizeRole(int(roleRaw)), "")
	if err != nil {
		c.Redirect(http.StatusFound, "/login?error=sso_failed")
		return
	}
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie("token", localToken, 86400, "/", "", false, true)
	c.Redirect(http.StatusFound, "/")
}

func handleAuthConfig(c *gin.Context) {
	resp := gin.H{
		"profit_enabled":                 profitEnabled,
		"grader_configured":              graderConfigured(),
		"r2_configured":                  r2Configured(),
		"supplier_account_enabled":       supplierAccountEnabled(),
		"supplier_account_openapi_ready": supplierOpenAPIConfigured(),
		// Per-role sidebar visibility overrides for THIS deployment. Map of
		// role value (as string) -> list of hidden nav item keys (route
		// paths). Empty/absent ⇒ default sidebar. The frontend Sidebar reads
		// this to hide items a super admin has switched off per role.
		"sidebar_overrides": sidebarOverridesMap(),
		// Deployment-wide statistics timezone for the Usage Report (IANA
		// name). Everyone reads this; only a super admin can change it.
		"report_timezone": reportTimezone(),
		// AWS Bedrock batch-create config: the default region list pre-selected
		// in the picker, and the region->prefix override map that drives each
		// channel's model_mapping. Read here; set via PUT /api/aws-config.
		"aws_default_regions":   awsDefaultRegions(),
		"aws_region_prefix_map": loadAwsRegionPrefixMap(),
		"aws_default_group":     awsDefaultGroup(),
		"aws_default_models":    getBatchCreateModels(33),
	}
	if mainServiceURL != "" {
		resp["sso_url"] = mainServiceURL + "/sign-in"
	} else {
		resp["sso_url"] = nil
	}
	c.JSON(http.StatusOK, resp)
}

// cfgSidebarOverrides is the report_config key holding the per-role sidebar
// visibility overrides for this deployment (JSON: role -> hidden item keys).
const cfgSidebarOverrides = "sidebar_overrides"

// sidebarOverridesMap reads the per-role hidden-item map from report_config.
// Returns an empty (non-nil) map when unset or malformed so callers and JSON
// consumers always see an object, never null.
func sidebarOverridesMap() map[string][]string {
	out := map[string][]string{}
	raw := supplierConfigGet(cfgSidebarOverrides)
	if raw == "" {
		return out
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return map[string][]string{}
	}
	return out
}

// cfgReportTimezone is the report_config key for the deployment-wide Usage
// Report statistics timezone (IANA name, e.g. "Asia/Tokyo").
const cfgReportTimezone = "report_timezone"

// reportTimezone returns the configured statistics timezone, defaulting to
// Asia/Tokyo (this fleet's operating zone) when unset.
func reportTimezone() string {
	v := strings.TrimSpace(supplierConfigGet(cfgReportTimezone))
	if v == "" {
		return "Asia/Tokyo"
	}
	return v
}

// AWS Bedrock deployment config (report_config keys). Both are per-deployment
// and super-admin managed via the Settings page:
//   - cfgAwsDefaultRegions: comma-separated region list pre-selected in the
//     batch-create AWS picker (e.g. "us-east-1,us-west-2,ap-southeast-1").
//   - cfgAwsRegionPrefixMap: JSON map of AWS region -> cross-region inference
//     prefix override (e.g. {"us-west-1":"us","ap-west-1":"global"}). Used to
//     build each channel's Claude model_mapping; unmapped regions fall back to
//     awsBedrockRegionPrefix() derivation.
const (
	cfgAwsDefaultRegions  = "aws_default_regions"
	cfgAwsRegionPrefixMap = "aws_region_prefix_map"
	// cfgAwsDefaultGroup is the report_config key for the default channel group
	// AWS batch-create seeds into new channels. Empty → "claude-aws".
	cfgAwsDefaultGroup = "aws_default_group"
)

// awsDefaultGroup returns the configured default AWS channel group, defaulting
// to "claude-aws" when unset.
func awsDefaultGroup() string {
	v := strings.TrimSpace(supplierConfigGet(cfgAwsDefaultGroup))
	if v == "" {
		return "claude-aws"
	}
	return v
}

// awsDefaultRegions returns the configured default region list (trimmed, empties
// dropped). Empty slice when unset — the frontend then starts with no chips.
func awsDefaultRegions() []string {
	raw := strings.TrimSpace(supplierConfigGet(cfgAwsDefaultRegions))
	if raw == "" {
		return []string{}
	}
	out := []string{}
	seen := map[string]bool{}
	for _, r := range strings.Split(raw, ",") {
		r = strings.TrimSpace(r)
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		out = append(out, r)
	}
	return out
}

// loadAwsRegionPrefixMap reads the region->prefix override map. Always returns a
// non-nil map so JSON consumers see an object, never null.
func loadAwsRegionPrefixMap() map[string]string {
	out := map[string]string{}
	raw := strings.TrimSpace(supplierConfigGet(cfgAwsRegionPrefixMap))
	if raw == "" {
		return out
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return map[string]string{}
	}
	return out
}

// awsRegionModelPrefix returns the cross-region inference prefix for a region:
// the admin-configured override wins, otherwise the built-in derivation
// (awsBedrockRegionPrefix). e.g. region "ap-west-1" mapped to "global" yields
// "global.anthropic.…"; an unmapped "us-east-1" derives "us".
func awsRegionModelPrefix(region string) string {
	region = strings.TrimSpace(region)
	if p, ok := loadAwsRegionPrefixMap()[region]; ok && strings.TrimSpace(p) != "" {
		return strings.TrimSpace(p)
	}
	return awsBedrockRegionPrefix(region)
}

// handleAwsConfigSet lets a super admin set the AWS default region list and the
// region->prefix override map. Both fields are optional; only provided fields
// are updated.
func handleAwsConfigSet(c *gin.Context) {
	var body struct {
		DefaultRegions  *[]string          `json:"default_regions"`
		RegionPrefixMap *map[string]string `json:"region_prefix_map"`
		DefaultGroup    *string            `json:"default_group"`
		DefaultModels   *string            `json:"default_models"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	if body.DefaultGroup != nil {
		if err := supplierConfigSet(cfgAwsDefaultGroup, strings.TrimSpace(*body.DefaultGroup)); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.DefaultModels != nil {
		// AWS default models reuse the per-type batch-models config (type 33),
		// so the Settings tab and the batch-create model editor stay in sync.
		models := strings.TrimSpace(*body.DefaultModels)
		now := time.Now().Unix()
		if _, err := db.Exec(
			`INSERT INTO report_config (key, value, updated_at)
			 VALUES ($1, $2, $3)
			 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = EXCLUDED.updated_at`,
			batchModelsConfigKey(33), models, now,
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.DefaultRegions != nil {
		seen := map[string]bool{}
		var clean []string
		for _, r := range *body.DefaultRegions {
			r = strings.TrimSpace(r)
			if r == "" || seen[r] {
				continue
			}
			seen[r] = true
			clean = append(clean, r)
		}
		if err := supplierConfigSet(cfgAwsDefaultRegions, strings.Join(clean, ",")); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.RegionPrefixMap != nil {
		clean := map[string]string{}
		for region, prefix := range *body.RegionPrefixMap {
			region = strings.TrimSpace(region)
			prefix = strings.TrimSpace(prefix)
			if region == "" || prefix == "" {
				continue
			}
			clean[region] = prefix
		}
		blob, err := json.Marshal(clean)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if err := supplierConfigSet(cfgAwsRegionPrefixMap, string(blob)); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":                true,
		"default_regions":   awsDefaultRegions(),
		"region_prefix_map": loadAwsRegionPrefixMap(),
		"default_group":     awsDefaultGroup(),
		"default_models":    getBatchCreateModels(33),
	})
}

// handleReportSettingsSet lets a super admin set the deployment statistics
// timezone. The value is validated as a real IANA zone before persisting.
func handleReportSettingsSet(c *gin.Context) {
	var body struct {
		Timezone *string `json:"timezone"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	if body.Timezone != nil {
		tz := strings.TrimSpace(*body.Timezone)
		if tz == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "timezone required"})
			return
		}
		if _, err := time.LoadLocation(tz); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "unknown timezone: " + tz})
			return
		}
		if err := supplierConfigSet(cfgReportTimezone, tz); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "timezone": reportTimezone()})
}

func handleSidebarConfigGet(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"overrides": sidebarOverridesMap()})
}

func handleSidebarConfigSet(c *gin.Context) {
	var body struct {
		Overrides map[string][]string `json:"overrides"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	// Normalise: drop empty lists so the stored blob stays minimal, and
	// de-dup keys within each role.
	clean := map[string][]string{}
	for role, keys := range body.Overrides {
		seen := map[string]bool{}
		var out []string
		for _, k := range keys {
			k = strings.TrimSpace(k)
			if k == "" || seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, k)
		}
		if len(out) > 0 {
			clean[role] = out
		}
	}
	blob, err := json.Marshal(clean)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := supplierConfigSet(cfgSidebarOverrides, string(blob)); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "overrides": clean})
}

// Brute-force defenses on /api/login. Tunable in one place: 5 wrong passwords
// against a username in 15 minutes locks the account, and 10 wrong attempts
// from the same IP in 5 minutes throttle further tries regardless of which
// username was targeted. Both windows are computed against rs_login_attempt
// which startPruneLoginAttempts trims down to ~24h.
const (
	loginLockoutWindowSec    = 15 * 60
	loginLockoutMaxFails     = 5
	loginIPRateWindowSec     = 5 * 60
	loginIPRateMaxFails      = 10
	loginAttemptRetentionSec = 24 * 60 * 60
)

// clientIPForLogin prefers Cloudflare's Cf-Connecting-Ip (always set when
// requests come through the tunnel) and falls back to Gin's RemoteIP. We
// avoid trusting X-Forwarded-For directly because it's spoofable on the
// hop between the cloudflared sidecar and us.
func clientIPForLogin(c *gin.Context) string {
	if ip := c.GetHeader("Cf-Connecting-Ip"); ip != "" {
		return ip
	}
	return c.ClientIP()
}

func recordLoginAttempt(username, ip string, ok bool) {
	if _, err := db.Exec(
		`INSERT INTO rs_login_attempt (username, ip, succeeded, attempted_at)
		 VALUES ($1, $2, $3, $4)`,
		username, ip, ok, time.Now().Unix(),
	); err != nil {
		log.Printf("[login] record attempt error: %v", err)
	}
}

func countRecentFailures(column, value string, sinceSec int64) (int, error) {
	var n int
	err := db.QueryRow(
		fmt.Sprintf(`SELECT COUNT(*) FROM rs_login_attempt
		             WHERE %s=$1 AND succeeded=false AND attempted_at >= $2`, column),
		value, sinceSec,
	).Scan(&n)
	return n, err
}

func startPruneLoginAttempts() {
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			if IsLeader() {
				cutoff := time.Now().Unix() - loginAttemptRetentionSec
				if _, err := db.Exec(
					`DELETE FROM rs_login_attempt WHERE attempted_at < $1`, cutoff,
				); err != nil {
					log.Printf("[login] prune error: %v", err)
				}
			}
			<-t.C
		}
	}()
}

func handleLogin(c *gin.Context) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}

	ip := clientIPForLogin(c)
	now := time.Now().Unix()

	// IP rate limit first — protects against credential stuffing across many
	// usernames from a single attacker.
	if n, err := countRecentFailures("ip", ip, now-loginIPRateWindowSec); err == nil && n >= loginIPRateMaxFails {
		log.Printf("[login] ip throttled ip=%s recent_fails=%d", ip, n)
		c.JSON(http.StatusTooManyRequests, gin.H{
			"error": "too many failed attempts from this address, try again later",
		})
		return
	}
	// Per-username lockout — protects a single high-value account from a
	// targeted dictionary attack even when the attacker rotates IPs.
	if n, err := countRecentFailures("username", body.Username, now-loginLockoutWindowSec); err == nil && n >= loginLockoutMaxFails {
		log.Printf("[login] account locked user=%s recent_fails=%d ip=%s", body.Username, n, ip)
		c.JSON(http.StatusTooManyRequests, gin.H{
			"error": "account temporarily locked, try again later",
		})
		return
	}

	id, hash, role, studio, status, err := authUserByUsername(body.Username)
	if err != nil || bcrypt.CompareHashAndPassword([]byte(hash), []byte(body.Password)) != nil {
		recordLoginAttempt(body.Username, ip, false)
		log.Printf("[login] failed user=%s ip=%s", body.Username, ip)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid credentials"})
		return
	}
	if status == 0 {
		recordLoginAttempt(body.Username, ip, false)
		log.Printf("[login] disabled account user=%s id=%d ip=%s", body.Username, id, ip)
		c.JSON(http.StatusForbidden, gin.H{"error": "account disabled"})
		return
	}
	tokenStr, err := newJWT(id, body.Username, role, studio)
	if err != nil {
		recordLoginAttempt(body.Username, ip, false)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "token generation failed"})
		return
	}
	recordLoginAttempt(body.Username, ip, true)
	c.SetCookie("token", tokenStr, 86400, "/", "", false, true)
	c.JSON(http.StatusOK, gin.H{"ok": true, "username": body.Username, "role": role, "studio": studio})
}

func handleLogout(c *gin.Context) {
	c.SetCookie("token", "", -1, "/", "", false, true)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// ---- User management (super_admin only; mounted under superAPI) ----

func isValidRoleTier(role int) bool {
	switch role {
	case minUserRole, minStudioOperatorRole, minRemoteStudioOperatorRole,
		minSupplierRole, minSupplierRole02, minSupplierCCMaxRole, minCCMaxManagerRole, minSupplierGynhRole, minTencentViewerRole, minSupplierMmaslRole, minTesterRole, minProjectAdminRole, minAdminRole, minSuperAdminRole:
		return true
	}
	return false
}

func handleUsersList(c *gin.Context) {
	rows, err := db.Query(
		`SELECT id, username, role, studio, status, disabled_at, created_at, updated_at
		   FROM rs_auth_user ORDER BY id ASC`,
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()
	out := make([]authUser, 0)
	for rows.Next() {
		u, err := authUserFromRow(rows)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		out = append(out, u)
	}
	c.JSON(http.StatusOK, gin.H{"users": out})
}

func handleUserCreate(c *gin.Context) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Role     int    `json:"role"`
		Studio   string `json:"studio"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	body.Username = strings.TrimSpace(body.Username)
	body.Studio = strings.TrimSpace(body.Studio)
	if body.Username == "" || body.Password == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "username and password are required"})
		return
	}
	if !isValidRoleTier(body.Role) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "role must be 1, 2, 3, 4, 5, 6, 7, 8, 9, 11, 50, or 100"})
		return
	}
	// A non-admin account created without a studio gets its own username as
	// the studio, so it is scoped to itself instead of seeing nothing.
	if body.Studio == "" && body.Role < minAdminRole {
		body.Studio = body.Username
	}
	// Anti-escalation on create: an admin (non-super) can only mint accounts
	// at a strictly lower tier. Super admin can create any tier.
	callerRoleAny, _ := c.Get("role")
	callerRole, _ := callerRoleAny.(int)
	if callerRole < minSuperAdminRole && body.Role >= callerRole {
		c.JSON(http.StatusForbidden, gin.H{"error": "cannot create a user at your own tier or higher"})
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(body.Password), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "hash error"})
		return
	}
	now := time.Now().Unix()
	var id int64
	err = db.QueryRow(
		`INSERT INTO rs_auth_user (username, password_hash, role, studio, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $5) RETURNING id`,
		body.Username, string(hash), body.Role, body.Studio, now,
	).Scan(&id)
	if err != nil {
		// Unique violation surfaces as a 409 with the bare DB string so the
		// frontend can show "username taken" without needing extra plumbing.
		if strings.Contains(err.Error(), "duplicate") || strings.Contains(err.Error(), "unique") {
			c.JSON(http.StatusConflict, gin.H{"error": "username already exists"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	u, err := authUserByID(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, u)
}

func handleUserUpdate(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	target, err := authUserByID(id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "user not found"})
		return
	}
	var body struct {
		Password *string `json:"password,omitempty"`
		Role     *int    `json:"role,omitempty"`
		Studio   *string `json:"studio,omitempty"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	// Guard rails: a super admin cannot demote themselves and lock everyone
	// out, and cannot demote the last remaining super admin via this handler.
	if body.Role != nil {
		if !isValidRoleTier(*body.Role) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "role must be 1, 2, 3, 4, 5, 6, 7, 8, 9, 11, 50, or 100"})
			return
		}
		if target.Role >= minSuperAdminRole && *body.Role < minSuperAdminRole {
			var others int
			if err := db.QueryRow(
				`SELECT COUNT(*) FROM rs_auth_user WHERE role >= $1 AND id <> $2`,
				minSuperAdminRole, id,
			).Scan(&others); err == nil && others == 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "cannot demote the last super admin"})
				return
			}
		}
		if _, err := db.Exec(
			`UPDATE rs_auth_user SET role=$1, updated_at=$2 WHERE id=$3`,
			*body.Role, time.Now().Unix(), id,
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.Password != nil && *body.Password != "" {
		hash, err := bcrypt.GenerateFromPassword([]byte(*body.Password), bcrypt.DefaultCost)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "hash error"})
			return
		}
		if _, err := db.Exec(
			`UPDATE rs_auth_user SET password_hash=$1, updated_at=$2 WHERE id=$3`,
			string(hash), time.Now().Unix(), id,
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.Studio != nil {
		if _, err := db.Exec(
			`UPDATE rs_auth_user SET studio=$1, updated_at=$2 WHERE id=$3`,
			strings.TrimSpace(*body.Studio), time.Now().Unix(), id,
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	u, err := authUserByID(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, u)
}

// handleStudiosList returns distinct studio names known to the system —
// the union of channels.tag (where the studio is "in use") and
// rs_auth_user.studio (where a user is bound but no channel exists yet).
// Pre-binding users before keys arrive is a common flow, so this prevents
// the operator-set studio from disappearing from the dropdown.
func handleStudiosList(c *gin.Context) {
	rows, err := db.Query(`
		SELECT DISTINCT s FROM (
		  SELECT TRIM(tag)    AS s FROM channels
		  UNION
		  SELECT TRIM(studio) AS s FROM rs_auth_user
		) t
		WHERE s IS NOT NULL AND s <> ''
		ORDER BY s ASC`,
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var tag string
		if err := rows.Scan(&tag); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		out = append(out, tag)
	}
	c.JSON(http.StatusOK, gin.H{"studios": out})
}

// handleUserResetPassword lets admin+ callers reset any user's password
// without granting them the full user-management surface. Anti-escalation
// guard: caller cannot reset the password of a user at equal-or-higher
// tier (super admin bypasses the check and can reset anyone including
// themselves).
func handleUserResetPassword(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	callerRoleAny, _ := c.Get("role")
	callerRole, _ := callerRoleAny.(int)

	var targetRole int
	if err := db.QueryRow(`SELECT role FROM rs_auth_user WHERE id=$1`, id).Scan(&targetRole); err != nil {
		if err == sql.ErrNoRows {
			c.JSON(http.StatusNotFound, gin.H{"error": "user not found"})
		} else {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		}
		return
	}
	if callerRole < minSuperAdminRole && callerRole <= targetRole {
		c.JSON(http.StatusForbidden, gin.H{"error": "cannot reset password of a peer or higher-privileged user"})
		return
	}

	var body struct {
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	if len(body.Password) < 6 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "password must be at least 6 characters"})
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(body.Password), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "hash error"})
		return
	}
	now := time.Now().Unix()
	if _, err := db.Exec(
		`UPDATE rs_auth_user SET password_hash=$1, updated_at=$2 WHERE id=$3`,
		string(hash), now, id,
	); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// callerCanManage returns whether the calling admin+ is authorised to
// mutate `target`. Super admin can mutate anyone (including themselves,
// with the exception of "last-of-tier" guards elsewhere). Non-super
// callers must be strictly higher tier than the target, so admin cannot
// touch peer admins or super admins.
func callerCanManage(c *gin.Context, target authUser) (int, bool) {
	roleAny, _ := c.Get("role")
	callerRole, _ := roleAny.(int)
	if callerRole >= minSuperAdminRole {
		return callerRole, true
	}
	if callerRole > target.Role {
		return callerRole, true
	}
	return callerRole, false
}

// handleUserSetStatus toggles rs_auth_user.status. status=0 also stamps
// disabled_at=now so any JWT issued before this moment is rejected on
// the next request (see authMiddleware). Re-enabling flips status back
// to 1 but leaves disabled_at as-is — the user must log in again to get
// a fresh token whose iat >= disabled_at.
func handleUserSetStatus(c *gin.Context, disable bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	target, err := authUserByID(id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "user not found"})
		return
	}
	if _, ok := callerCanManage(c, target); !ok {
		c.JSON(http.StatusForbidden, gin.H{"error": "cannot disable a peer or higher-privileged user"})
		return
	}
	// Never let anyone disable the only remaining active super admin — that
	// would lock everyone out of user management + Remote Channels.
	if disable && target.Role >= minSuperAdminRole {
		var others int
		if err := db.QueryRow(
			`SELECT COUNT(*) FROM rs_auth_user WHERE role >= $1 AND status = 1 AND id <> $2`,
			minSuperAdminRole, id,
		).Scan(&others); err == nil && others == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cannot disable the last active super admin"})
			return
		}
	}
	now := time.Now().Unix()
	if disable {
		if _, err := db.Exec(
			`UPDATE rs_auth_user SET status=0, disabled_at=$1, updated_at=$1 WHERE id=$2`,
			now, id,
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	} else {
		if _, err := db.Exec(
			`UPDATE rs_auth_user SET status=1, updated_at=$1 WHERE id=$2`,
			now, id,
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "status": map[bool]int{true: 0, false: 1}[disable]})
}

func handleUserDisable(c *gin.Context) { handleUserSetStatus(c, true) }
func handleUserEnable(c *gin.Context)  { handleUserSetStatus(c, false) }

func handleUserDelete(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	// Forbid deleting self — too easy to footgun yourself out of the only
	// active super-admin slot.
	if uidAny, ok := c.Get("user_id"); ok {
		if uid, ok := uidAny.(int64); ok && uid == id {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cannot delete the currently logged-in user"})
			return
		}
	}
	target, err := authUserByID(id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "user not found"})
		return
	}
	// Anti-escalation: admin (role < super) can only delete strict-lower
	// tier users. Super admin can delete anyone (subject to the last-super
	// guard below).
	if _, ok := callerCanManage(c, target); !ok {
		c.JSON(http.StatusForbidden, gin.H{"error": "cannot delete a peer or higher-privileged user"})
		return
	}
	if target.Role >= minSuperAdminRole {
		var others int
		if err := db.QueryRow(
			`SELECT COUNT(*) FROM rs_auth_user WHERE role >= $1 AND id <> $2`,
			minSuperAdminRole, id,
		).Scan(&others); err == nil && others == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cannot delete the last super admin"})
			return
		}
	}
	if _, err := db.Exec(`DELETE FROM rs_auth_user WHERE id=$1`, id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// handleRefresh re-aggregates today's logs on demand and returns when done.
// When pipi is configured (System 1), it ALSO fires System 2's /api/refresh
// in parallel and then pulls today's pipi rollup so /profit sees fresh
// numbers end-to-end. Concurrent calls return 409 immediately.
func handleRefresh(c *gin.Context) {
	refreshMu.Lock()
	if refreshRunning {
		refreshMu.Unlock()
		c.JSON(http.StatusConflict, gin.H{"error": "refresh already running", "running": true})
		return
	}
	refreshRunning = true
	refreshMu.Unlock()

	defer func() {
		refreshMu.Lock()
		refreshRunning = false
		refreshMu.Unlock()
	}()

	today := time.Now().UTC().Format("2006-01-02")
	start := time.Now()

	pipiConfigured := pipiReportURL != "" && pipiReportAPIKey != ""

	var wg sync.WaitGroup
	var localErr, remoteErr error
	var localElapsed, remoteElapsed int64

	wg.Add(1)
	go func() {
		defer wg.Done()
		s := time.Now()
		localErr = aggregateDay(today)
		localElapsed = time.Since(s).Milliseconds()
	}()
	if pipiConfigured {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := time.Now()
			remoteErr = pipiRefreshRemote()
			remoteElapsed = time.Since(s).Milliseconds()
		}()
	}
	wg.Wait()

	if localErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "local: " + localErr.Error()})
		return
	}

	// Pipi sync after remote refresh so we pull the freshly aggregated rows.
	var syncErr error
	var syncElapsed int64
	if pipiConfigured {
		s := time.Now()
		syncErr = syncPipiOnce(today, today)
		syncElapsed = time.Since(s).Milliseconds()
	}

	resp := gin.H{
		"ok":               true,
		"date":             today,
		"elapsed_ms":       time.Since(start).Milliseconds(),
		"local_elapsed_ms": localElapsed,
	}
	if pipiConfigured {
		resp["pipi_refresh_elapsed_ms"] = remoteElapsed
		if remoteErr != nil {
			resp["pipi_refresh_error"] = remoteErr.Error()
		}
		resp["pipi_sync_elapsed_ms"] = syncElapsed
		if syncErr != nil {
			resp["pipi_sync_error"] = syncErr.Error()
		}
	}
	c.JSON(http.StatusOK, resp)
}

func handleRefreshStatus(c *gin.Context) {
	refreshMu.Lock()
	running := refreshRunning
	refreshMu.Unlock()
	c.JSON(http.StatusOK, gin.H{"running": running})
}

func handleReport(c *gin.Context) {
	startDate := c.DefaultQuery("start", time.Now().UTC().AddDate(0, 0, -6).Format("2006-01-02"))
	endDate := c.DefaultQuery("end", time.Now().UTC().Format("2006-01-02"))

	rows, err := db.Query(`
		SELECT a.hour, a.user_id, a.username, a.token_id, a.token_name, a.channel_id, a.channel_name, COALESCE(a."group",''), a.model,
		       COALESCE(NULLIF(TRIM(c.tag),''), split_part(a.channel_name,'-',2)),
		       a.request_count, a.input_tokens, a.output_tokens, a.cache_read_tokens, a.cache_write_tokens,
		       a.total_tokens, a.input_cost, a.output_cost, a.cache_read_cost, a.cache_write_cost, a.total_cost
		FROM report_daily_agg a
		LEFT JOIN channels c ON c.id = a.channel_id
		WHERE a.date >= $1 AND a.date <= $2
		ORDER BY a.hour, a.model`, startDate, endDate)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()

	result := make([]DailyRow, 0)
	for rows.Next() {
		var r DailyRow
		if err := rows.Scan(&r.Hour, &r.UserID, &r.Username, &r.TokenID, &r.TokenName,
			&r.ChannelID, &r.ChannelName, &r.Group, &r.Model, &r.Studio, &r.RequestCount,
			&r.InputTokens, &r.OutputTokens, &r.CacheReadTokens, &r.CacheWriteTokens,
			&r.TotalTokens, &r.InputCost, &r.OutputCost, &r.CacheReadCost, &r.CacheWriteCost, &r.TotalCost); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		result = append(result, r)
	}
	c.JSON(http.StatusOK, result)
}

// SupplierBillRow is one (studio, hour) aggregate for the 供应商账单 tab.
// Studio identity is the channel tag (the same identity /api/studios exposes),
// falling back to the channel-name MMDD-<studio>- prefix for legacy/untagged
// or deleted channels. Returned per-hour so the frontend can re-bucket to a
// local day under the selected timezone, exactly like 用户账单.
type SupplierBillRow struct {
	Studio       string  `json:"studio"`
	Hour         string  `json:"hour"`
	RequestCount int     `json:"request_count"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	TotalTokens  int64   `json:"total_tokens"`
	TotalCost    float64 `json:"total_cost"`
}

func handleSupplierBill(c *gin.Context) {
	startDate := c.DefaultQuery("start", time.Now().UTC().AddDate(0, 0, -6).Format("2006-01-02"))
	endDate := c.DefaultQuery("end", time.Now().UTC().Format("2006-01-02"))

	rows, err := db.Query(`
		SELECT COALESCE(NULLIF(TRIM(c.tag),''), split_part(a.channel_name,'-',2)) AS studio,
		       a.hour,
		       SUM(a.request_count), SUM(a.input_tokens), SUM(a.output_tokens),
		       SUM(a.total_tokens), SUM(a.total_cost)
		FROM report_daily_agg a
		LEFT JOIN channels c ON c.id = a.channel_id
		WHERE a.date >= $1 AND a.date <= $2
		GROUP BY 1, a.hour
		ORDER BY a.hour, studio`, startDate, endDate)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()

	result := make([]SupplierBillRow, 0)
	for rows.Next() {
		var r SupplierBillRow
		if err := rows.Scan(&r.Studio, &r.Hour, &r.RequestCount,
			&r.InputTokens, &r.OutputTokens, &r.TotalTokens, &r.TotalCost); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		result = append(result, r)
	}
	c.JSON(http.StatusOK, result)
}

// cfgSupplierBillGroups is the report_config key holding the 供应商账单 group
// definitions — a JSON array of {name, studios[]} shared across all admins.
const cfgSupplierBillGroups = "supplier_bill_groups"

type supplierBillGroup struct {
	Name    string   `json:"name"`
	Studios []string `json:"studios"`
}

func handleSupplierBillGroupsGet(c *gin.Context) {
	groups := []supplierBillGroup{}
	if raw := supplierConfigGet(cfgSupplierBillGroups); raw != "" {
		if err := json.Unmarshal([]byte(raw), &groups); err != nil {
			groups = []supplierBillGroup{}
		}
	}
	c.JSON(http.StatusOK, gin.H{"groups": groups})
}

func handleSupplierBillGroupsSet(c *gin.Context) {
	var body struct {
		Groups []supplierBillGroup `json:"groups"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	// Normalise: trim names/studios, drop empties, de-dup studios within a
	// group, and skip groups that end up nameless or memberless.
	clean := make([]supplierBillGroup, 0, len(body.Groups))
	for _, g := range body.Groups {
		name := strings.TrimSpace(g.Name)
		if name == "" {
			continue
		}
		seen := map[string]bool{}
		studios := make([]string, 0, len(g.Studios))
		for _, s := range g.Studios {
			s = strings.TrimSpace(s)
			if s == "" || seen[s] {
				continue
			}
			seen[s] = true
			studios = append(studios, s)
		}
		if len(studios) == 0 {
			continue
		}
		clean = append(clean, supplierBillGroup{Name: name, Studios: studios})
	}
	blob, err := json.Marshal(clean)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := supplierConfigSet(cfgSupplierBillGroups, string(blob)); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "groups": clean})
}

func handleExportCSV(c *gin.Context) {
	startDate := c.DefaultQuery("start", time.Now().UTC().AddDate(0, 0, -6).Format("2006-01-02"))
	endDate := c.DefaultQuery("end", time.Now().UTC().Format("2006-01-02"))

	rows, err := db.Query(`
		SELECT hour, user_id, username, token_id, token_name, channel_id, channel_name, COALESCE("group",''), model,
		       request_count, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
		       total_tokens, input_cost, output_cost, cache_read_cost, cache_write_cost, total_cost
		FROM report_daily_agg WHERE date >= $1 AND date <= $2 ORDER BY hour, model`, startDate, endDate)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()

	filename := fmt.Sprintf("report_%s_to_%s.csv", startDate, endDate)
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%s", filename))
	c.Writer.Write([]byte("\xEF\xBB\xBF"))

	w := csv.NewWriter(c.Writer)
	w.Write([]string{"Hour", "User ID", "Username", "Token ID", "Token Name",
		"Channel ID", "Channel Name", "Group", "Model",
		"Requests", "Input Tokens", "Output Tokens",
		"Cache Read Tokens", "Cache Write Tokens", "Total Tokens",
		"Input Cost", "Output Cost", "Cache Read Cost", "Cache Write Cost", "Total Cost"})
	for rows.Next() {
		var r DailyRow
		rows.Scan(&r.Hour, &r.UserID, &r.Username, &r.TokenID, &r.TokenName,
			&r.ChannelID, &r.ChannelName, &r.Group, &r.Model, &r.RequestCount,
			&r.InputTokens, &r.OutputTokens, &r.CacheReadTokens, &r.CacheWriteTokens,
			&r.TotalTokens, &r.InputCost, &r.OutputCost, &r.CacheReadCost, &r.CacheWriteCost, &r.TotalCost)
		w.Write([]string{
			r.Hour, strconv.Itoa(r.UserID), r.Username,
			strconv.Itoa(r.TokenID), r.TokenName,
			strconv.Itoa(r.ChannelID), r.ChannelName, r.Group, r.Model,
			strconv.Itoa(r.RequestCount),
			strconv.FormatInt(r.InputTokens, 10), strconv.FormatInt(r.OutputTokens, 10),
			strconv.FormatInt(r.CacheReadTokens, 10), strconv.FormatInt(r.CacheWriteTokens, 10),
			strconv.FormatInt(r.TotalTokens, 10),
			fmt.Sprintf("%.6f", r.InputCost), fmt.Sprintf("%.6f", r.OutputCost),
			fmt.Sprintf("%.6f", r.CacheReadCost), fmt.Sprintf("%.6f", r.CacheWriteCost),
			fmt.Sprintf("%.6f", r.TotalCost),
		})
	}
	w.Flush()
}

func handleKeysData(c *gin.Context) {
	channels, err := queryKeyData()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	totalLastHour, err := queryTotalLastHour()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, KeySummary{Channels: channels, TotalLastHour: totalLastHour})
}

func handleSaveQuotas(c *gin.Context) {
	var payload []struct {
		Key      string  `json:"key"`
		QuotaUSD float64 `json:"quota_usd"`
	}
	if err := c.ShouldBindJSON(&payload); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	now := time.Now().Unix()
	saved := 0
	for _, p := range payload {
		var channelID int
		err := db.QueryRow(`SELECT id FROM channels WHERE key = $1 LIMIT 1`, p.Key).Scan(&channelID)
		if err != nil {
			continue
		}
		_, err = db.Exec(`
			INSERT INTO report_key_quotas (channel_id, quota_usd, updated_at)
			VALUES ($1, $2, $3)
			ON CONFLICT (channel_id) DO UPDATE SET quota_usd=$2, updated_at=$3`,
			channelID, p.QuotaUSD, now)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		saved++
	}
	c.JSON(http.StatusOK, gin.H{"saved": saved})
}

// Default model lists per channel type. Used as the fallback when the admin
// hasn't overridden the type-specific list via
// report_config('batch_create_default_models_<type>'). Keep these lists in
// sync with the set of models the org currently sells so a fresh deployment
// gets sensible defaults on batch create for each preset.
var defaultAnthropicModels = strings.Join([]string{
	"claude-opus-4-8",
	"claude-opus-4-7",
	"claude-sonnet-4-6",
	"claude-opus-4-6",
	"claude-haiku-4-5-20251001",
	"claude-sonnet-4-5-20250929",
	"claude-opus-4-5-20251101",
	"claude-fable-5",
	"claude-sonnet-5",
	"claude-opus-5",
}, ",")

// defaultOpenRouterModels is the batch-create fallback for OpenRouter channels
// (type 20). The active model names stay friendly; buildOpenRouterModelMapping
// translates them to anthropic/* slugs in channel.model_mapping.
var defaultOpenRouterModels = strings.Join([]string{
	"claude-opus-4-8",
	"claude-opus-4-7",
	"claude-sonnet-4-6",
	"claude-opus-4-6",
	"claude-haiku-4-5-20251001",
	"claude-sonnet-4-5-20250929",
	"claude-opus-4-5-20251101",
	"claude-fable-5",
	"claude-sonnet-5",
	"claude-opus-5",
}, ",")

// defaultOpenRouterOpenAIModels is the batch-create fallback for the
// OpenRouter (OpenAI) preset (openRouterOpenAIPresetType). Every name is
// mapped onto its openai/* slug by buildOpenRouterOpenAIModelMapping.
var defaultOpenRouterOpenAIModels = strings.Join([]string{
	"gpt-6-sol",
	"gpt-6-luna",
	"gpt-6-astra",
	"gpt-5.6-sol",
	"gpt-5.6-terra",
	"gpt-5.6-luna",
	"gpt-5.5",
	"gpt-5.4",
	"gpt-5.4-mini",
}, ",")

var defaultOpenAIModels = strings.Join([]string{
	"gpt-5",
	"gpt-5-mini",
	"gpt-5-nano",
	"gpt-4.1",
	"gpt-4o",
	"gpt-4o-mini",
	"o4-mini",
	"o3",
}, ",")

var defaultGeminiModels = strings.Join([]string{
	"gemini-2.5-flash",
	"gemini-2.5-pro",
	"gemini-3-flash-preview",
	"gemini-3-pro-image",
	"gemini-3.1-flash-lite",
	"gemini-3.5-flash",
}, ",")

// Vertex hosts Google's Gemini family (Claude-on-Vertex is a separate flow),
// so the default deployment list mirrors Gemini.
var defaultVertexModels = defaultGeminiModels

// Azure hosts the OpenAI model family, so the default list mirrors OpenAI.
// Users can still override per-deployment via model_mapping if their Azure
// deployment names don't match the canonical OpenAI model IDs.
var defaultAzureModels = defaultOpenAIModels

// batchModelsConfigKey normalises the storage key for a given channel type.
// Type 14 keeps the legacy key so pre-rc.154 saved lists remain effective
// after upgrade without a migration; the other types use the new
// _<type> suffix.
func batchModelsConfigKey(channelType int) string {
	if channelType <= 0 || channelType == 14 {
		return "batch_create_default_models"
	}
	return fmt.Sprintf("batch_create_default_models_%d", channelType)
}

func batchModelsFallback(channelType int) string {
	switch channelType {
	case 1:
		return defaultOpenAIModels
	case 3:
		return defaultAzureModels
	case 24:
		return defaultGeminiModels
	case 41:
		return defaultVertexModels
	case 20:
		return defaultOpenRouterModels
	case openRouterOpenAIPresetType:
		return defaultOpenRouterOpenAIModels
	}
	return defaultAnthropicModels
}

// getBatchCreateModels reads the runtime-configurable model list for a given
// channel type. Admins can edit it from the Key Capacity page to add / remove
// models without a redeploy. Empty / missing rows fall back to the
// per-type default. Type 14 (Anthropic) reads the legacy un-suffixed key so
// existing saved lists remain effective post-upgrade.
func getBatchCreateModels(channelType int) string {
	if channelType <= 0 {
		channelType = 14
	}
	var v string
	err := db.QueryRow(`SELECT value FROM report_config WHERE key=$1`, batchModelsConfigKey(channelType)).Scan(&v)
	if err != nil || strings.TrimSpace(v) == "" {
		return batchModelsFallback(channelType)
	}
	// Preserve original ordering but strip any stray whitespace between commas.
	parts := strings.Split(v, ",")
	cleaned := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			cleaned = append(cleaned, p)
		}
	}
	if len(cleaned) == 0 {
		return batchModelsFallback(channelType)
	}
	return strings.Join(cleaned, ",")
}

// parseBatchModelsType picks the channel type out of a query string. Missing
// or invalid ⇒ 14 (Anthropic), matching handleBatchCreateChannels' default.
func parseBatchModelsType(raw string) int {
	if raw == "" {
		return 14
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 14
	}
	return n
}

func handleGetBatchModels(c *gin.Context) {
	t := parseBatchModelsType(c.Query("type"))
	c.JSON(http.StatusOK, gin.H{"models": getBatchCreateModels(t), "type": t})
}

func handleSetBatchModels(c *gin.Context) {
	var body struct {
		Models string `json:"models"`
		Type   int    `json:"type"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	channelType := body.Type
	if channelType <= 0 {
		channelType = 14
	}
	// Allowlist matches handleBatchCreateChannels — refuse anything we can't
	// batch-create anyway so we don't silently accumulate stale config rows.
	switch channelType {
	case 1, 3, 14, 20, 24, 41:
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("unsupported channel type %d", channelType)})
		return
	}
	// Normalize: collapse whitespace/comma/newline separators, drop empties.
	fields := strings.FieldsFunc(body.Models, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t'
	})
	if len(fields) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "at least one model is required"})
		return
	}
	joined := strings.Join(fields, ",")
	now := time.Now().Unix()
	if _, err := db.Exec(
		`INSERT INTO report_config (key, value, updated_at)
		 VALUES ($1, $2, $3)
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = EXCLUDED.updated_at`,
		batchModelsConfigKey(channelType), joined, now,
	); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"models": joined, "type": channelType})
}

const channelInfoDefault = `{"is_multi_key":false,"multi_key_size":0,"multi_key_status_list":null,"multi_key_polling_index":0,"multi_key_mode":""}`

// channelSettingFor returns the channels.setting written for every key we
// onboard. new-api otherwise funnels all channels of one upstream host into a
// single HTTP/2 connection pool, so one upstream GOAWAY kills every in-flight
// request across all keys at once. OpenAI (type 1) goes HTTP/1.1 — one request
// per connection, so a dropped connection fails only that request; every other
// type keeps HTTP/2 with 8 shards (the maximum), cutting the blast radius to ~1/8.
func channelSettingFor(channelType int) string {
	if channelType == 1 {
		return `{"http_protocol":"http1"}`
	}
	return `{"http2_connection_shards":8}`
}

func handleBatchCreateChannels(c *gin.Context) {
	var payload struct {
		Studio string `json:"studio"`
		Suffix string `json:"suffix"`
		// Channel-shape fields. Type + Group are per-preset (Anthropic
		// stays the compat default; OpenAI/Gemini/Vertex land in the
		// same panel but with different provider integers + upstream
		// groups). Models is optional — empty falls back to the server-
		// side default list (getBatchCreateModels) so old clients still
		// work. Other + Settings are Vertex-only: `other` carries the
		// deployment region string that newapi's Vertex adaptor reads
		// as the target region, and `settings` is a serialised JSON
		// string like `{"vertex_key_type":"json"}` that newapi's
		// channel model persists as-is.
		Type     int    `json:"type"`
		Group    string `json:"group"`
		Models   string `json:"models"`
		Other    string `json:"other"`
		Settings string `json:"settings"`
		// Azure-only (channel type 3). Each Azure resource has its own endpoint
		// (e.g. https://<res>.openai.azure.com) that has to land in
		// channels.base_url; other presets leave this empty and rely on the
		// default from newapi's ChannelBaseURLs table.
		BaseUrl string `json:"base_url"`
		// AWS Bedrock-only (channel type 33). Region is baked into channel.key
		// (ak|sk|region or apikey|region) and drives a region-prefixed Claude
		// model_mapping; KeyType selects the auth flavour (ak_sk default /
		// api_key) written to channel.settings.aws_key_type. Other presets
		// leave these empty.
		Region  string `json:"region"`
		KeyType string `json:"key_type"`
		// AWS Bedrock: optional outbound proxy URL folded into
		// channel.settings.proxy so new-api routes the channel's SigV4 calls
		// through it. Empty → no proxy key written.
		Proxy string `json:"proxy"`
		// AWS Bedrock: one key can be deployed to several regions at once. Each
		// (key, region) pair becomes its own channel. `Regions` is the new
		// multi-region field; `Region` stays for backward compat (single).
		Regions []string `json:"regions"`
		// AWS Bedrock cross-region inference prefix for the model_mapping
		// (global./us./eu./apac.). Legacy single-region override; the multi-
		// region path derives the prefix per region from awsRegionModelPrefix
		// (the admin-configured region->prefix map) instead.
		ModelPrefix string `json:"model_prefix"`
		// Default priority + unit price applied to every channel that does not
		// override them in the per-row entry. Lets the form set a single value
		// up top instead of repeating it on every key.
		Priority     int     `json:"priority"`
		UnitPriceCNY float64 `json:"unit_price_cny"`
		Channels     []struct {
			Key          string   `json:"key"`
			QuotaUSD     float64  `json:"quota_usd"`
			Priority     *int     `json:"priority,omitempty"`
			UnitPriceCNY *float64 `json:"unit_price_cny,omitempty"`
		} `json:"channels"`
	}
	if err := c.ShouldBindJSON(&payload); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	studio := strings.TrimSpace(payload.Studio)
	suffix := strings.TrimSpace(payload.Suffix)
	// Studio Operator (role=2) is locked to their bound studio: ignore the
	// payload and use the JWT claim. Admin+ retain the ability to pick any
	// studio (including creating a new one) via the payload.
	roleAny, _ := c.Get("role")
	if role, _ := roleAny.(int); role == minStudioOperatorRole {
		userStudioAny, _ := c.Get("studio")
		userStudio, _ := userStudioAny.(string)
		userStudio = strings.TrimSpace(userStudio)
		if userStudio == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "your account has no studio binding; ask an admin to bind one before uploading keys"})
			return
		}
		studio = userStudio
		// Priority is an admin-only scheduling lever — an operator must not be
		// able to push their own studio's keys ahead of everyone else's. Drop
		// the batch-level value and every per-key override so the batch falls
		// back to defaultChannelPriority below. Mirrors the remote keypool
		// enqueue path, which zeroes priority for studio operators too.
		payload.Priority = 0
		for i := range payload.Channels {
			payload.Channels[i].Priority = nil
		}
	}
	// Backward compat: older admin clients only sent `suffix`. Keep the
	// legacy `pipi` literal so previously-named batches stay consistent.
	if studio == "" {
		studio = "pipi"
	}
	if suffix == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "suffix is required"})
		return
	}
	if len(payload.Channels) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no channels provided"})
		return
	}
	// Legacy default for channels.priority. Mirrors the value used in upstream
	// new-api so failover behavior stays consistent for batches that don't
	// override it.
	const defaultChannelPriority = 1001
	defaultPriority := payload.Priority
	if defaultPriority <= 0 {
		defaultPriority = defaultChannelPriority
	}

	// Provider preset resolution. Type maps to newapi's constant/channel.go
	// integers; unknown values are rejected up front so we don't accidentally
	// create a channel newapi can't route.
	channelType := payload.Type
	if channelType == 0 {
		channelType = 14 // Anthropic — legacy default for backward compat.
	}
	switch channelType {
	case 1, 3, 14, 20, 24, 33, 41: // OpenAI, Azure, Anthropic, OpenRouter, Gemini (AI Studio), AWS Bedrock, Vertex AI
	case openRouterOpenAIPresetType: // OpenRouter (OpenAI) preset, stored as type 20
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("unsupported channel type %d", channelType)})
		return
	}
	// Per-studio channel-type limit (shared with the local pool config). A
	// studio with a non-empty configured list may only create those types;
	// unset = unrestricted. Enforced for admins creating on a studio's behalf
	// too, so the limit can't be bypassed via the synchronous batch path.
	if lim := loadLocalPoolConfig().StudioTypeLimits[studio]; len(lim) > 0 {
		ok := false
		for _, t := range lim {
			if t == channelType {
				ok = true
				break
			}
		}
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("channel type %d is not allowed for studio %q", channelType, studio)})
			return
		}
	}
	groupName := strings.TrimSpace(payload.Group)
	// Per-type / per-studio group allowlist (batch_create_group_limits). Like
	// the type limit above it binds admins acting on a studio's behalf too.
	allowedGroups := allowedBatchGroups(loadBatchGroupLimits(), channelType, studio)
	if groupName == "" && len(allowedGroups) > 0 {
		groupName = strings.Join(allowedGroups, ",")
	}
	if allowedGroups != nil {
		picked := normalizeGroupList([]string{groupName})
		for _, g := range picked {
			if !slices.Contains(allowedGroups, g) {
				c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("group %q is not allowed for studio %q (allowed: %s)", g, studio, strings.Join(allowedGroups, ","))})
				return
			}
		}
		groupName = strings.Join(picked, ",")
	}
	if groupName == "" {
		switch channelType {
		case 1, 3, openRouterOpenAIPresetType:
			groupName = "openai"
		case 24, 41:
			groupName = "gemini"
		case 33:
			groupName = awsDefaultGroup()
		default:
			groupName = "default"
		}
	}
	settings := strings.TrimSpace(payload.Settings)
	other := strings.TrimSpace(payload.Other)
	baseUrl := strings.TrimSpace(payload.BaseUrl)
	// modelMapping is bound into the INSERT below. Empty for every preset
	// except AWS Bedrock, which maps its advertised Claude names onto
	// region-prefixed Bedrock model ids.
	modelMapping := ""
	// paramOverride is bound into the INSERT below; empty for every preset
	// except OpenRouter, which pins routing to the anthropic provider.
	paramOverride := ""
	// storedType is the channel type actually written to the DB. It equals the
	// requested channelType for every preset except OpenRouter, which is stored
	// as an Anthropic-type channel pointed at OpenRouter's endpoint (see the
	// channelType == 20 block below). channelType keeps the requested value so
	// model-list / group / studio-limit resolution stays keyed to the preset.
	storedType := channelType
	// awsRegions / awsKeyType are only meaningful for channel type 33; used
	// in the channel loop to bake each region into a per-region channel.
	awsRegions := []string{}
	awsKeyType := ""
	if channelType == 41 {
		// Vertex accepts either a bare region string or a JSON model→region
		// map in channel.other. Empty falls back to "global" (matches
		// Gemini's multi-region deployment default). Settings gets defaulted
		// so old clients that don't send it still work.
		if other == "" {
			other = "global"
		}
		if settings == "" {
			settings = `{"vertex_key_type":"json"}`
		}
	}
	if channelType == 3 {
		// Azure needs the resource endpoint per-batch (each Azure resource has
		// its own URL) and an API version in `other`. Deployment names default
		// to the OpenAI model IDs — override via model_mapping if the operator
		// named them differently.
		if baseUrl == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "base_url is required for Azure channels (e.g. https://<resource>.openai.azure.com)"})
			return
		}
		if other == "" {
			// Match newapi's default so batch-created channels behave the same
			// as anything created through the admin UI.
			other = "2025-04-01-preview"
		}
	}
	if channelType == 33 {
		// AWS Bedrock: one key can be deployed to several regions at once. Each
		// region is baked into its own channel.key (SigV4 signing) and drives a
		// per-region Claude model_mapping (prefix from awsRegionModelPrefix).
		// Accept the multi-region `Regions` field, falling back to the legacy
		// single `Region`. De-dup and trim.
		seen := map[string]bool{}
		for _, r := range append(append([]string{}, payload.Regions...), payload.Region) {
			r = strings.TrimSpace(r)
			if r == "" || seen[r] {
				continue
			}
			seen[r] = true
			awsRegions = append(awsRegions, r)
		}
		if len(awsRegions) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "at least one region is required for AWS channels (e.g. us-east-1)"})
			return
		}
		awsKeyType = strings.TrimSpace(payload.KeyType)
		if awsKeyType == "" {
			awsKeyType = "ak_sk"
		}
		if awsKeyType != "ak_sk" && awsKeyType != "api_key" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "key_type must be 'ak_sk' or 'api_key'"})
			return
		}
		if settings == "" {
			awsSettings := map[string]string{"aws_key_type": awsKeyType}
			if proxy := strings.TrimSpace(payload.Proxy); proxy != "" {
				awsSettings["proxy"] = proxy
			}
			b, err := json.Marshal(awsSettings)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "marshal settings: " + err.Error()})
				return
			}
			settings = string(b)
		}
		// model_mapping is per-region (built in the expansion below), so nothing
		// is precomputed here.
	}
	if channelType == 20 {
		// OpenRouter: models are addressed by anthropic/* slug, so map the
		// friendly Claude names onto their OpenRouter slugs. No region prefix.
		mm, err := buildOpenRouterModelMapping()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "build model mapping: " + err.Error()})
			return
		}
		modelMapping = mm
		// Pin OpenRouter routing to the anthropic provider (no reseller
		// fallbacks) for anthropic/claude* upstream models.
		paramOverride = openRouterParamOverride
		// Persist as an Anthropic-type channel pointed at OpenRouter's endpoint
		// so new-api uses the native Anthropic wire format; the base URL
		// redirects to OpenRouter. An explicit base_url from the operator wins.
		storedType = openRouterChannelType
		if baseUrl == "" {
			baseUrl = openRouterAnthropicBaseURL
		}
	}

	dateStr := time.Now().UTC().Format("0102")
	activeModels := strings.TrimSpace(payload.Models)
	if activeModels == "" {
		activeModels = getBatchCreateModels(channelType)
	}
	models := strings.Split(activeModels, ",")
	if channelType == openRouterOpenAIPresetType {
		// OpenRouter (OpenAI): stored as a native OpenRouter channel so new-api
		// uses the OpenAI wire format. Each advertised model maps onto its
		// openai/* slug and routing is pinned to OpenAI's own upstream. An
		// empty base_url falls back to new-api's OpenRouter default.
		mm, err := buildOpenRouterOpenAIModelMapping(models)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "build model mapping: " + err.Error()})
			return
		}
		modelMapping = mm
		paramOverride = openRouterOpenAIParamOverride
		storedType = openRouterOpenAIChannelType
	}
	now := time.Now().Unix()

	tx, err := db.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer tx.Rollback()

	type created struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	}
	results := make([]created, 0, len(payload.Channels))

	// Expand the submitted rows into concrete channels. Every preset yields one
	// channel per key, EXCEPT AWS Bedrock, where each key fans out to one
	// channel per selected region (own key-with-region, own per-region
	// model_mapping, and a "-<region>" name suffix so the channels stay
	// distinguishable in the list).
	type batchEntry struct {
		key          string
		quotaUSD     float64
		priorityPtr  *int
		unitPricePtr *float64
		modelMapping string
		nameSuffix   string
	}
	entries := make([]batchEntry, 0, len(payload.Channels))
	for _, ch := range payload.Channels {
		key := strings.TrimSpace(ch.Key)
		if key == "" || ch.QuotaUSD <= 0 {
			continue
		}
		if channelType == 33 {
			// AWS Bedrock: append each region so channel.key matches the format
			// new-api's AWS adaptor splits on "|" (ak|sk|region → 3 parts;
			// apikey|region → 2 parts). Each region gets its own model_mapping
			// prefix from the admin-configured region->prefix map. Malformed
			// rows are skipped.
			wantParts := 3
			if awsKeyType == "api_key" {
				wantParts = 2
			}
			for _, region := range awsRegions {
				keyWithRegion := key + "|" + region
				if len(strings.Split(keyWithRegion, "|")) != wantParts {
					continue
				}
				mm, err := buildAwsBedrockModelMapping(awsRegionModelPrefix(region))
				if err != nil {
					c.JSON(http.StatusInternalServerError, gin.H{"error": "build model mapping: " + err.Error()})
					return
				}
				entries = append(entries, batchEntry{
					key: keyWithRegion, quotaUSD: ch.QuotaUSD, priorityPtr: ch.Priority,
					unitPricePtr: ch.UnitPriceCNY, modelMapping: mm, nameSuffix: "-" + region,
				})
			}
			continue
		}
		entries = append(entries, batchEntry{
			key: key, quotaUSD: ch.QuotaUSD, priorityPtr: ch.Priority,
			unitPricePtr: ch.UnitPriceCNY, modelMapping: modelMapping,
		})
	}
	if len(entries) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no valid channels to create"})
		return
	}

	for _, e := range entries {
		key := e.key
		quotaInt := int(e.quotaUSD)
		name := fmt.Sprintf("%s-%s-%s-%d%s", dateStr, studio, suffix, quotaInt, e.nameSuffix)
		priority := defaultPriority
		if e.priorityPtr != nil && *e.priorityPtr > 0 {
			priority = *e.priorityPtr
		}

		var channelID int
		// channels.tag = studio so rs_auth_user.studio bindings can filter
		// All Keys by the same identifier the operator picked here. The
		// two Vertex-specific columns (`other`, `settings`) are always
		// bound — for non-Vertex presets `other` is '' and `settings` is
		// '' which matches what the legacy hard-coded INSERT emitted.
		err := tx.QueryRow(`
			INSERT INTO channels
			(type, key, status, name, weight, created_time, base_url, "group", models,
			 model_mapping, status_code_mapping, priority, auto_ban, used_quota,
			 channel_info, tag, other, settings, param_override, setting)
			VALUES ($1, $2, 1, $3, 0, $4, $5, $6, $7,
			        $13, '', $8, 1, 0, $9::json, $10, $11, $12, $14, $15)
			RETURNING id`,
			storedType, key, name, now, baseUrl, groupName, activeModels,
			priority, channelInfoDefault, studio, other, settings, e.modelMapping, paramOverride,
			channelSettingFor(storedType),
		).Scan(&channelID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("insert channel: %v", err)})
			return
		}

		for _, m := range models {
			_, err = tx.Exec(`
				INSERT INTO abilities ("group", model, channel_id, enabled, priority, weight)
				VALUES ($1, $2, $3, true, $4, 0)
				ON CONFLICT DO NOTHING`,
				groupName, strings.TrimSpace(m), channelID, priority)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("insert ability: %v", err)})
				return
			}
		}

		// Persist quota + optional unit_price_cny in a single upsert so the
		// All Keys page picks them up without a second round trip.
		unitPrice := payload.UnitPriceCNY
		if e.unitPricePtr != nil {
			unitPrice = *e.unitPricePtr
		}
		if unitPrice > 0 {
			_, err = tx.Exec(`
				INSERT INTO report_key_quotas (channel_id, quota_usd, unit_price_cny, updated_at)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (channel_id)
				DO UPDATE SET quota_usd=$2, unit_price_cny=$3, updated_at=$4`,
				channelID, e.quotaUSD, unitPrice, now)
		} else {
			_, err = tx.Exec(`
				INSERT INTO report_key_quotas (channel_id, quota_usd, updated_at)
				VALUES ($1, $2, $3)
				ON CONFLICT (channel_id) DO UPDATE SET quota_usd=$2, updated_at=$3`,
				channelID, e.quotaUSD, now)
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("insert quota: %v", err)})
			return
		}

		results = append(results, created{ID: channelID, Name: name})
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	createdIDs := make([]int64, len(results))
	for i, r := range results {
		createdIDs[i] = int64(r.ID)
	}
	recordOpsEvent(c, opsEventChannelCreate, opsChannelCreate{Studio: studio, Type: storedType, IDs: createdIDs})
	// Probe OpenAI tiers now rather than on the next key-tier tick, so the
	// 运维通知 digest can already say which tier the new keys are.
	if storedType == 1 {
		go func() {
			if _, err := probeKeyTiers(context.Background(), `AND c.id = ANY($1)`, pq.Array(createdIDs)); err != nil {
				log.Printf("[key-tier] probe new channels: %v", err)
			}
		}()
	}
	c.JSON(http.StatusOK, gin.H{"created": results, "count": len(results)})
}

// ---- Cache stats report ----

type cacheStatsBucket struct {
	Bucket           string  `json:"bucket"`
	Requests         int64   `json:"requests"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	HitPct           float64 `json:"hit_pct"`
	ReuseX           float64 `json:"reuse_x"`
}

// handleCacheStats returns time-bucketed Anthropic cache metrics for the
// admin dashboard. Reads from report_daily_agg (hourly pre-aggregate produced
// by startDailyRefresh + manual /api/refresh) — logs directly would be
// ~450× slower and JSON-parse `other` on every row.
//
// bucket=hour | day; start/end are inclusive UTC dates. model filter is a
// prefix; default "claude" matches claude-* rows. Pass "all" to disable.
// Latency to fresh data: up to 1 hour (aggregation runs on the hour). Users
// can trigger /api/refresh to catch up today immediately.
func handleCacheStats(c *gin.Context) {
	bucketMode := strings.ToLower(strings.TrimSpace(c.DefaultQuery("bucket", "hour")))
	if bucketMode != "hour" && bucketMode != "day" {
		bucketMode = "hour"
	}
	// Default: last 24h (hour bucket) or last 14d (day bucket).
	nowUTC := time.Now().UTC()
	defaultStart := nowUTC.AddDate(0, 0, -1)
	if bucketMode == "day" {
		defaultStart = nowUTC.AddDate(0, 0, -13)
	}
	startDate := defaultStart.Format("2006-01-02")
	endDate := nowUTC.Format("2006-01-02")
	if s := c.Query("start"); s != "" {
		if _, err := time.ParseInLocation("2006-01-02", s, time.UTC); err == nil {
			startDate = s
		}
	}
	if e := c.Query("end"); e != "" {
		if _, err := time.ParseInLocation("2006-01-02", e, time.UTC); err == nil {
			endDate = e
		}
	}
	if endDate < startDate {
		c.JSON(http.StatusBadRequest, gin.H{"error": "end must be >= start"})
		return
	}

	modelFilter := strings.TrimSpace(c.DefaultQuery("model", "claude"))

	// bucket column shape:
	//   hour → "2026-07-01 14:00" (matches report_daily_agg.hour verbatim)
	//   day  → "2026-07-01"
	var bucketExpr string
	if bucketMode == "day" {
		bucketExpr = `date`
	} else {
		// hour column already looks like "YYYY-MM-DD HH:mm"; fall back to
		// date-only when hour was empty (legacy pre-migration rows).
		bucketExpr = `CASE WHEN hour <> '' THEN hour ELSE date END`
	}

	query := fmt.Sprintf(`
		SELECT %s AS bucket,
		       COALESCE(SUM(request_count),0)::bigint      AS requests,
		       COALESCE(SUM(input_tokens),0)::bigint       AS prompt_tokens,
		       COALESCE(SUM(output_tokens),0)::bigint      AS completion_tokens,
		       COALESCE(SUM(cache_read_tokens),0)::bigint  AS cache_read_tokens,
		       COALESCE(SUM(cache_write_tokens),0)::bigint AS cache_write_tokens
		  FROM report_daily_agg
		 WHERE date >= $1 AND date <= $2
		   AND ($3 = 'all' OR model LIKE $3 || '-%%')
		 GROUP BY 1 ORDER BY 1`, bucketExpr)

	rows, err := db.Query(query, startDate, endDate, modelFilter)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()
	buckets := make([]cacheStatsBucket, 0)
	var totRequests, totInput, totCacheRead, totCacheWrite, totCompletion int64
	for rows.Next() {
		var b cacheStatsBucket
		if err := rows.Scan(&b.Bucket, &b.Requests, &b.PromptTokens, &b.CompletionTokens, &b.CacheReadTokens, &b.CacheWriteTokens); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if b.PromptTokens+b.CacheReadTokens > 0 {
			b.HitPct = roundTo(100.0*float64(b.CacheReadTokens)/float64(b.PromptTokens+b.CacheReadTokens), 2)
		}
		if b.CacheWriteTokens > 0 {
			b.ReuseX = roundTo(float64(b.CacheReadTokens)/float64(b.CacheWriteTokens), 2)
		}
		buckets = append(buckets, b)
		totRequests += b.Requests
		totInput += b.PromptTokens
		totCacheRead += b.CacheReadTokens
		totCacheWrite += b.CacheWriteTokens
		totCompletion += b.CompletionTokens
	}
	summary := gin.H{
		"requests":           totRequests,
		"prompt_tokens":      totInput,
		"completion_tokens":  totCompletion,
		"cache_read_tokens":  totCacheRead,
		"cache_write_tokens": totCacheWrite,
		"hit_pct":            0.0,
		"reuse_x":            0.0,
	}
	if totInput+totCacheRead > 0 {
		summary["hit_pct"] = roundTo(100.0*float64(totCacheRead)/float64(totInput+totCacheRead), 2)
	}
	if totCacheWrite > 0 {
		summary["reuse_x"] = roundTo(float64(totCacheRead)/float64(totCacheWrite), 2)
	}
	c.JSON(http.StatusOK, gin.H{
		"buckets": buckets,
		"summary": summary,
		"range":   gin.H{"start": startDate, "end": endDate, "bucket": bucketMode, "model": modelFilter},
	})
}

// handleBatchUpdateChannelPriority sets channels.priority and the matching
// abilities.priority for a list of channel ids in a single transaction. The
// pair must stay in sync — abilities.priority controls per-model selection
// weight on relay dispatch — so updating one without the other reintroduces
// the failover bug we saw when ability rows kept the legacy 1001 default.
func handleBatchUpdateChannelPriority(c *gin.Context) {
	var payload struct {
		ChannelIDs []int `json:"channel_ids"`
		Priority   int   `json:"priority"`
	}
	if err := c.ShouldBindJSON(&payload); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if len(payload.ChannelIDs) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "channel_ids is required"})
		return
	}
	if payload.Priority <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "priority must be > 0"})
		return
	}
	tx, err := db.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer tx.Rollback()
	// lib/pq needs pq.Array to marshal a Go slice into a Postgres int[] for the
	// ANY($n) operator; passing a bare []int surfaces as
	// "unsupported type []int, a slice of int".
	ids := pq.Array(payload.ChannelIDs)
	// Previous priorities, for the 运维通知 digest ("1001×28 → 5").
	from := map[string]int64{}
	prev, err := tx.Query(`SELECT priority, COUNT(*) FROM channels WHERE id = ANY($1) GROUP BY 1`, ids)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	for prev.Next() {
		var prio sql.NullInt64
		var n int64
		if err := prev.Scan(&prio, &n); err != nil {
			prev.Close()
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		from[strconv.FormatInt(prio.Int64, 10)] = n
	}
	prev.Close()
	res, err := tx.Exec(`UPDATE channels SET priority=$1 WHERE id = ANY($2)`, payload.Priority, ids)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("update channels: %v", err)})
		return
	}
	updated, _ := res.RowsAffected()
	if _, err := tx.Exec(`UPDATE abilities SET priority=$1 WHERE channel_id = ANY($2)`, payload.Priority, ids); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("update abilities: %v", err)})
		return
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	recordOpsEvent(c, opsEventPrioritySet, opsPrioritySet{To: int64(payload.Priority), Count: int(updated), From: from})
	c.JSON(http.StatusOK, gin.H{"updated": updated, "priority": payload.Priority})
}

// ---- Key tester ----

var supportedTestModels = map[string]bool{
	"claude-sonnet-5":            true,
	"claude-opus-4-8":            true,
	"claude-opus-4-7":            true,
	"claude-sonnet-4-6":          true,
	"claude-opus-4-6":            true,
	"claude-haiku-4-5-20251001":  true,
	"claude-sonnet-4-5-20250929": true,
	"claude-opus-4-5-20251101":   true,
	"claude-fable-5":             true,
}

const anthropicTestEndpoint = "https://api.anthropic.com/v1/messages"
const openaiTestEndpoint = "https://api.openai.com/v1/chat/completions"

type keyTestResult struct {
	Key       string `json:"key"`
	OK        bool   `json:"ok"`
	Status    int    `json:"status"`
	LatencyMS int64  `json:"latency_ms"`
	Error     string `json:"error,omitempty"`
	Message   string `json:"message,omitempty"`
}

func testSingleKey(key, provider, model string) keyTestResult {
	res := keyTestResult{Key: key}

	var (
		endpoint string
		headers  map[string]string
		body     map[string]any
	)
	switch provider {
	case "openai":
		endpoint = openaiTestEndpoint
		headers = map[string]string{
			"Content-Type":  "application/json",
			"Authorization": "Bearer " + key,
		}
		// Newer OpenAI models (o-series, gpt-5) reject max_tokens in favor of
		// max_completion_tokens; the latter is accepted by every current chat
		// model, so use it uniformly. Reasoning models spend this budget on
		// hidden reasoning tokens before emitting any content, so a tiny value
		// (e.g. 1) gets exhausted mid-reasoning and returns an output-limit
		// error instead of a clean 2xx — give a minimal reasoning pass enough
		// headroom to finish.
		body = map[string]any{
			"model":                 model,
			"max_completion_tokens": 2048,
			"messages": []map[string]any{
				{"role": "user", "content": "hi"},
			},
		}
	default: // claude
		endpoint = anthropicTestEndpoint
		headers = map[string]string{
			"Content-Type":      "application/json",
			"x-api-key":         key,
			"anthropic-version": "2023-06-01",
		}
		body = map[string]any{
			"model":      model,
			"max_tokens": 1,
			"messages": []map[string]any{
				{"role": "user", "content": "hi"},
			},
		}
	}
	buf, _ := json.Marshal(body)

	start := time.Now()
	req, err := http.NewRequest("POST", endpoint, bytes.NewReader(buf))
	if err != nil {
		res.Error = err.Error()
		return res
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	client := &http.Client{Timeout: 25 * time.Second}
	resp, err := client.Do(req)
	res.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		res.Error = err.Error()
		return res
	}
	defer resp.Body.Close()
	res.Status = resp.StatusCode

	buf2 := make([]byte, 2048)
	n, _ := resp.Body.Read(buf2)
	payload := string(buf2[:n])

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		res.OK = true
		res.Message = "OK"
		return res
	}

	// Extract a friendlier message from the common error shape shared by
	// Anthropic and OpenAI: {"error":{"type":...,"message":...}}.
	var errEnv struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(payload), &errEnv); err == nil && errEnv.Error.Message != "" {
		res.Error = errEnv.Error.Message
		if errEnv.Error.Type != "" {
			res.Message = errEnv.Error.Type
		}
	} else {
		// Truncate raw body for readability.
		if len(payload) > 200 {
			payload = payload[:200] + "…"
		}
		res.Error = payload
	}
	return res
}

func handleTestKeys(c *gin.Context) {
	var payload struct {
		Keys     []string `json:"keys"`
		Model    string   `json:"model"`
		Provider string   `json:"provider"`
	}
	if err := c.ShouldBindJSON(&payload); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	provider := strings.TrimSpace(payload.Provider)
	if provider == "" {
		provider = "claude"
	}
	model := strings.TrimSpace(payload.Model)
	switch provider {
	case "claude":
		if !supportedTestModels[model] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported model"})
			return
		}
	case "openai":
		// OpenAI's catalog churns frequently, so accept any non-empty model
		// and let upstream report an unknown-model error inline.
		if model == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "model required"})
			return
		}
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported provider"})
		return
	}

	// Dedup + cleanup
	seen := map[string]bool{}
	keys := make([]string, 0, len(payload.Keys))
	for _, k := range payload.Keys {
		k = strings.TrimSpace(k)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no keys provided"})
		return
	}
	const maxKeys = 200
	if len(keys) > maxKeys {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("too many keys (max %d)", maxKeys)})
		return
	}

	results := make([]keyTestResult, len(keys))
	for i, k := range keys {
		results[i] = testSingleKey(k, provider, model)
	}

	c.JSON(http.StatusOK, gin.H{"results": results})
}

func handleAllKeysData(c *gin.Context) {
	var startTS, endTS int64
	if s := c.Query("start"); s != "" {
		if t, err := time.ParseInLocation("2006-01-02", s, time.UTC); err == nil {
			startTS = t.Unix()
		}
	}
	if e := c.Query("end"); e != "" {
		if t, err := time.ParseInLocation("2006-01-02", e, time.UTC); err == nil {
			endTS = t.AddDate(0, 0, 1).Unix()
		}
	}
	// role=1 (regular user) is scoped to their studio. An unbound user-tier
	// account sees nothing — operators have to explicitly bind a studio in
	// the Users page before any channel becomes visible. Admin+ ignore the
	// studio entirely.
	studioFilter := ""
	roleAny, _ := c.Get("role")
	if role, _ := roleAny.(int); role > 0 && role < minAdminRole {
		studioAny, _ := c.Get("studio")
		studio, _ := studioAny.(string)
		if studio == "" {
			c.JSON(http.StatusOK, []ChannelRow{})
			return
		}
		studioFilter = studio
	}
	channels, err := queryAllKeys(startTS, endTS, studioFilter)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, channels)
}

// handleAllKeysRPM returns the system-wide realtime RPM as a single number:
// count of type=2 log rows in the last 60s across every channel, ignoring
// the caller's studio scope. AllKeys.tsx's 实时 RPM summary card uses this
// so studio_operator sees the global load instead of a studio-scoped sum
// derived from per-row rpm on /api/allkeys/data.
func handleAllKeysRPM(c *gin.Context) {
	since := time.Now().Add(-60 * time.Second).Unix()
	var rpm int64
	if err := db.QueryRow(`SELECT COUNT(*) FROM logs WHERE type=2 AND created_at >= $1`+excludeChannelTestLogs, since).Scan(&rpm); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"rpm": rpm})
}

// ---- Error Center: list + filter local error logs (type=5) ----
//
// Errors live in the local `logs` table with type=5. `group` is a top-level
// column; status_code / error_code / error_type / request_path live inside the
// `other` JSON text. The table is huge (tens of millions of rows), so every
// query is bounded by created_at (idx_created_at_type) and the code fields are
// pulled with regex substring() rather than a JSON cast — robust against any
// malformed `other` and index-friendly on the top-level columns.

const (
	errorListDefaultWindow = int64(3600)
	errorListMaxWindow     = int64(7 * 24 * 3600)
	errorListMaxPageSize   = 200
	errorContentMaxLen     = 600
)

type errorRow struct {
	ID          int64  `json:"id"`
	CreatedAt   int64  `json:"created_at"`
	ChannelID   int64  `json:"channel_id"`
	ChannelName string `json:"channel_name"`
	Group       string `json:"group"`
	ModelName   string `json:"model_name"`
	TokenName   string `json:"token_name"`
	StatusCode  string `json:"status_code"`
	ErrorCode   string `json:"error_code"`
	ErrorType   string `json:"error_type"`
	RequestPath string `json:"request_path"`
	Content     string `json:"content"`
}

type errorFacet struct {
	Value string `json:"value"`
	Count int64  `json:"count"`
}

// errorLogFilters is the parsed, validated query surface shared by the list
// and facet handlers.
type errorLogFilters struct {
	start, end int64
	group      string
	model      string
	channelID  int64
	statusCode string
	errorCode  string
	search     string
}

func parseErrorLogFilters(c *gin.Context) errorLogFilters {
	now := time.Now().Unix()
	f := errorLogFilters{start: now - errorListDefaultWindow, end: now}
	if w, err := strconv.ParseInt(c.Query("window_sec"), 10, 64); err == nil && w > 0 {
		if w > errorListMaxWindow {
			w = errorListMaxWindow
		}
		f.start, f.end = now-w, now
	} else {
		if v, err := strconv.ParseInt(c.Query("start"), 10, 64); err == nil && v > 0 {
			f.start = v
		}
		if v, err := strconv.ParseInt(c.Query("end"), 10, 64); err == nil && v > 0 {
			f.end = v
		}
	}
	f.group = strings.TrimSpace(c.Query("group"))
	f.model = strings.TrimSpace(c.Query("model"))
	if id, err := strconv.ParseInt(c.Query("channel_id"), 10, 64); err == nil && id > 0 {
		f.channelID = id
	}
	f.statusCode = strings.TrimSpace(c.Query("status_code"))
	f.errorCode = strings.TrimSpace(c.Query("error_code"))
	f.search = strings.TrimSpace(c.Query("q"))
	return f
}

// whereClause builds the shared WHERE fragment + args (starting at $1). LIKE
// patterns are passed as args, so no user text is interpolated into SQL.
func (f errorLogFilters) whereClause() (string, []any) {
	conds := []string{"type = 5", "created_at >= $1", "created_at <= $2"}
	args := []any{f.start, f.end}
	add := func(condFmt string, val any) {
		args = append(args, val)
		conds = append(conds, fmt.Sprintf(condFmt, len(args)))
	}
	if f.group != "" {
		add(`"group" = $%d`, f.group)
	}
	if f.model != "" {
		add(`model_name = $%d`, f.model)
	}
	if f.channelID > 0 {
		add(`channel_id = $%d`, f.channelID)
	}
	if f.statusCode != "" {
		// Error content is emitted as "status_code=NNN, <message>".
		add(`content LIKE $%d`, "status_code="+f.statusCode+",%")
	}
	if f.errorCode != "" {
		add(`other LIKE $%d`, `%"error_code":"`+f.errorCode+`"%`)
	}
	if f.search != "" {
		add(`content ILIKE $%d`, "%"+f.search+"%")
	}
	return strings.Join(conds, " AND "), args
}

func handleErrorList(c *gin.Context) {
	f := parseErrorLogFilters(c)
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	if page < 1 {
		page = 1
	}
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "50"))
	if pageSize < 1 {
		pageSize = 50
	}
	if pageSize > errorListMaxPageSize {
		pageSize = errorListMaxPageSize
	}

	where, args := f.whereClause()

	var total int64
	if err := db.QueryRow(`SELECT COUNT(*) FROM logs WHERE `+where, args...).Scan(&total); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	q := `SELECT id, created_at, channel_id,
	         COALESCE(NULLIF(channel_name,''), substring(other from '"channel_name":"([^"]*)"'), '') AS channel_name,
	         COALESCE("group",''), COALESCE(model_name,''), COALESCE(token_name,''),
	         COALESCE(substring(content from 'status_code=([0-9]+)'), substring(other from '"status_code":([0-9]+)'), '') AS status_code,
	         COALESCE(substring(other from '"error_code":"([^"]*)"'), '') AS error_code,
	         COALESCE(substring(other from '"error_type":"([^"]*)"'), '') AS error_type,
	         COALESCE(substring(other from '"request_path":"([^"]*)"'), '') AS request_path,
	         COALESCE(content,'') AS content
	      FROM logs WHERE ` + where + `
	      ORDER BY created_at DESC
	      LIMIT $` + strconv.Itoa(len(args)+1) + ` OFFSET $` + strconv.Itoa(len(args)+2)
	listArgs := append(append([]any{}, args...), pageSize, (page-1)*pageSize)
	rows, err := db.Query(q, listArgs...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()
	out := make([]errorRow, 0, pageSize)
	for rows.Next() {
		var r errorRow
		if err := rows.Scan(&r.ID, &r.CreatedAt, &r.ChannelID, &r.ChannelName, &r.Group,
			&r.ModelName, &r.TokenName, &r.StatusCode, &r.ErrorCode, &r.ErrorType,
			&r.RequestPath, &r.Content); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if len(r.Content) > errorContentMaxLen {
			r.Content = r.Content[:errorContentMaxLen] + "…"
		}
		out = append(out, r)
	}
	c.JSON(http.StatusOK, gin.H{"rows": out, "total": total, "page": page, "page_size": pageSize})
}

type errorFacetsResult struct {
	Total       int64        `json:"total"`
	Groups      []errorFacet `json:"groups"`
	StatusCodes []errorFacet `json:"status_codes"`
	ErrorCodes  []errorFacet `json:"error_codes"`
	WindowSec   int64        `json:"window_sec"`
}

const errorFacetsTTL = 30 * time.Second

var (
	errorFacetsCache = map[string]struct {
		res     errorFacetsResult
		fetched time.Time
	}{}
	errorFacetsCacheMu sync.Mutex
)

// handleErrorFacets returns the filter option lists (groups, status codes,
// error codes) + total over the window. Groups are scoped to the window only
// so the operator can switch between them; the code lists are scoped to the
// current group/model/channel so they narrow with the structural filters.
// status_code/error_code/search are intentionally ignored here.
func handleErrorFacets(c *gin.Context) {
	f := parseErrorLogFilters(c)
	f.statusCode, f.errorCode, f.search = "", "", ""

	windowSec := f.end - f.start
	cacheKey := fmt.Sprintf("%d|%d|%s|%s|%d", f.start/30, f.end/30, f.group, f.model, f.channelID)
	now := time.Now()
	errorFacetsCacheMu.Lock()
	entry, ok := errorFacetsCache[cacheKey]
	errorFacetsCacheMu.Unlock()
	if ok && now.Sub(entry.fetched) < errorFacetsTTL {
		c.JSON(http.StatusOK, entry.res)
		return
	}

	// aggregate groups the window by an expression, returning the top buckets.
	aggregate := func(expr, where string, args []any) ([]errorFacet, error) {
		rows, err := db.Query(`SELECT COALESCE(`+expr+`,'') AS v, COUNT(*) FROM logs WHERE `+where+
			` GROUP BY v ORDER BY COUNT(*) DESC, v ASC LIMIT 50`, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		facets := make([]errorFacet, 0)
		for rows.Next() {
			var fc errorFacet
			if err := rows.Scan(&fc.Value, &fc.Count); err != nil {
				return nil, err
			}
			if fc.Value == "" {
				continue
			}
			facets = append(facets, fc)
		}
		return facets, rows.Err()
	}

	scopeWhere, scopeArgs := f.whereClause()
	var total int64
	if err := db.QueryRow(`SELECT COUNT(*) FROM logs WHERE `+scopeWhere, scopeArgs...).Scan(&total); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	statusCodes, err := aggregate(`substring(content from 'status_code=([0-9]+)')`, scopeWhere, scopeArgs)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	errorCodes, err := aggregate(`substring(other from '"error_code":"([^"]*)"')`, scopeWhere, scopeArgs)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	// Groups list is window-only so it stays a stable switcher.
	groupWhere, groupArgs := errorLogFilters{start: f.start, end: f.end}.whereClause()
	groups, err := aggregate(`"group"`, groupWhere, groupArgs)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	res := errorFacetsResult{
		Total:       total,
		Groups:      groups,
		StatusCodes: statusCodes,
		ErrorCodes:  errorCodes,
		WindowSec:   windowSec,
	}
	errorFacetsCacheMu.Lock()
	errorFacetsCache[cacheKey] = struct {
		res     errorFacetsResult
		fetched time.Time
	}{res: res, fetched: now}
	errorFacetsCacheMu.Unlock()

	c.JSON(http.StatusOK, res)
}

// ---- SPA static file serving ----

func spaHandler() gin.HandlerFunc {
	distFS, err := fs.Sub(frontendDist, "frontend/dist")
	if err != nil {
		log.Fatalf("failed to sub frontend/dist: %v", err)
	}
	fileServer := http.FileServer(http.FS(distFS))

	// Read index.html once and bake in the base path. The template ships
	// with `__BASE_PATH__` placeholders (in <base href> and window.__BASE_PATH__);
	// replace them with reportBasePath so the SPA resolves assets and
	// client-side routes under the mount prefix. Empty prefix → `<base href="/">`.
	rawIndex, err := fs.ReadFile(distFS, "index.html")
	if err != nil {
		log.Fatalf("failed to read frontend/dist/index.html: %v (did the frontend build run?)", err)
	}
	indexBytes := bytes.ReplaceAll(rawIndex, []byte("__BASE_PATH__"), []byte(reportBasePath))
	indexModTime := time.Now()
	serveIndex := func(c *gin.Context) {
		c.Header("Cache-Control", "no-cache")
		http.ServeContent(c.Writer, c.Request, "index.html", indexModTime, bytes.NewReader(indexBytes))
	}

	return func(c *gin.Context) {
		path := c.Request.URL.Path
		// Unknown /api/* routes (e.g. disabled features) must surface as 404,
		// not the SPA shell — otherwise gated endpoints return 200 with HTML.
		if strings.HasPrefix(path, "/api/") {
			c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
			return
		}
		// Host-based split: on hosts listed in V3_ROOT_HOSTS (e.g. gw.nexroute.cc)
		// the new v3 "AI Gateway" SPA IS the whole site — serve its shell at root
		// for every non-/api, non-asset path. Its hashed assets live under /v3/*
		// (served by registerV3Frontend, host-agnostic), so only the shell needs
		// host routing here. Every other host still gets the legacy v1 UI below.
		if isV3RootHost(c.Request.Host) {
			serveV3Shell(c)
			return
		}
		// The SPA shell is served from the rewritten in-memory copy (with the
		// base path injected), never from FileServer — that also avoids
		// FileServer's /index.html → ./ canonicalization redirect.
		if path == "/" || path == "/index.html" {
			serveIndex(c)
			return
		}
		// Try to serve an exact static file (hashed JS/CSS/favicon).
		if f, err := distFS.Open(strings.TrimPrefix(path, "/")); err == nil {
			f.Close()
			fileServer.ServeHTTP(c.Writer, c.Request)
			return
		}
		// Unknown path → client-side route → serve the SPA shell.
		serveIndex(c)
	}
}

// ---- Report export as HTML (standalone) ----

func handleExportHTML(c *gin.Context) {
	startDate := c.DefaultQuery("start", time.Now().UTC().AddDate(0, 0, -6).Format("2006-01-02"))
	endDate := c.DefaultQuery("end", time.Now().UTC().Format("2006-01-02"))

	rows, err := db.Query(`
		SELECT hour, user_id, username, token_id, token_name, channel_id, channel_name, COALESCE("group",''), model,
		       request_count, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
		       total_tokens, input_cost, output_cost, cache_read_cost, cache_write_cost, total_cost
		FROM report_daily_agg WHERE date >= $1 AND date <= $2 ORDER BY hour, model`, startDate, endDate)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()

	result := make([]DailyRow, 0)
	for rows.Next() {
		var r DailyRow
		rows.Scan(&r.Hour, &r.UserID, &r.Username, &r.TokenID, &r.TokenName,
			&r.ChannelID, &r.ChannelName, &r.Group, &r.Model, &r.RequestCount,
			&r.InputTokens, &r.OutputTokens, &r.CacheReadTokens, &r.CacheWriteTokens,
			&r.TotalTokens, &r.InputCost, &r.OutputCost, &r.CacheReadCost, &r.CacheWriteCost, &r.TotalCost)
		result = append(result, r)
	}

	// Sort result
	sort.Slice(result, func(i, j int) bool {
		if result[i].Hour != result[j].Hour {
			return result[i].Hour < result[j].Hour
		}
		return result[i].Model < result[j].Model
	})

	dataJSON, _ := json.Marshal(result)
	filename := fmt.Sprintf("report_%s_to_%s.html", startDate, endDate)
	c.Header("Content-Type", "text/html; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%s", filename))
	// Minimal standalone HTML with embedded data
	c.Writer.WriteString(fmt.Sprintf(`<!DOCTYPE html><html><head><meta charset="UTF-8"><title>Report %s ~ %s</title>
<script>var DATA=%s;</script>
<script>
window.onload=function(){
  var total=0,tokens=0,reqs=0;
  DATA.forEach(function(r){total+=r.total_cost;tokens+=r.total_tokens;reqs+=r.request_count;});
  document.getElementById('summary').textContent='Total Cost: $'+total.toFixed(2)+' | Tokens: '+tokens.toLocaleString()+' | Requests: '+reqs.toLocaleString();
  var tb=document.getElementById('tb');
  DATA.forEach(function(r){
    tb.innerHTML+='<tr><td>'+r.hour+'</td><td>'+r.token_name+'</td><td>'+r.model+'</td><td>'+r.request_count+'</td><td>'+r.total_tokens.toLocaleString()+'</td><td>$'+r.total_cost.toFixed(4)+'</td></tr>';
  });
};
</script>
<style>body{font-family:system-ui;padding:24px;max-width:1200px}table{width:100%%;border-collapse:collapse;font-size:12px}th,td{padding:6px 10px;text-align:left;border-bottom:1px solid #eee}th{background:#f5f5f5}</style>
</head><body>
<h2>Report %s ~ %s (UTC)</h2>
<p id="summary"></p>
<table><thead><tr><th>Hour</th><th>Token</th><th>Model</th><th>Requests</th><th>Tokens</th><th>Cost</th></tr></thead>
<tbody id="tb"></tbody></table>
</body></html>`, startDate, endDate, string(dataJSON), startDate, endDate))
}

// ---- Main ----

func main() {
	dsn := os.Getenv("SQL_DSN")
	if dsn == "" {
		log.Fatal("SQL_DSN environment variable is required")
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8090"
	}

	adminUser = os.Getenv("ADMIN_USERNAME")
	if adminUser == "" {
		adminUser = "admin"
	}
	adminPass = os.Getenv("ADMIN_PASSWORD")
	if adminPass == "" {
		log.Fatal("ADMIN_PASSWORD environment variable is required")
	}

	if secret := os.Getenv("JWT_SECRET"); secret != "" {
		jwtSecret = []byte(secret)
	} else {
		jwtSecret = make([]byte, 32)
		rand.Read(jwtSecret)
		log.Println("JWT_SECRET not set, using random secret (sessions reset on restart)")
	}

	mainServiceURL = strings.TrimRight(os.Getenv("MAIN_SERVICE_URL"), "/")
	mainServiceUID = os.Getenv("MAIN_SERVICE_USER_ID")
	if mainServiceUID == "" {
		mainServiceUID = "1"
	}
	// Admin access token on the local new-api, used by the model health
	// scheduler to probe channels and edit their models/status. Optional:
	// without it the scheduler stays off and says so on its status endpoint.
	mainServiceToken = strings.TrimSpace(os.Getenv("MAIN_SERVICE_TOKEN"))
	if s := os.Getenv("SSO_SECRET"); s != "" {
		ssoSecret = []byte(s)
	}
	reportAPIKey = os.Getenv("REPORT_API_KEY")
	if v := os.Getenv("PROFIT_ENABLED"); v != "" {
		switch strings.ToLower(v) {
		case "true", "1", "yes", "on":
			profitEnabled = true
		}
	}
	supplierAccountBaseURL = strings.TrimRight(os.Getenv("SUPPLIER_ACCOUNT_BASE_URL"), "/")
	supplierAccountUsername = strings.TrimSpace(os.Getenv("SUPPLIER_ACCOUNT_USERNAME"))
	supplierAccountPassword = os.Getenv("SUPPLIER_ACCOUNT_PASSWORD")
	supplierAccountToken = strings.TrimSpace(os.Getenv("SUPPLIER_ACCOUNT_TOKEN"))
	if v := strings.TrimRight(strings.TrimSpace(os.Getenv("OPENROUTER_BASE_URL")), "/"); v != "" {
		openRouterBaseURL = v
	}
	ccmaxPortalUsername = strings.TrimSpace(os.Getenv("SUPPLIER_CCMAX_USERNAME"))
	ccmaxPortalPassword = os.Getenv("SUPPLIER_CCMAX_PASSWORD")
	ccmaxPortalToken = strings.TrimSpace(os.Getenv("SUPPLIER_CCMAX_TOKEN"))
	supplierQuotaWebhook = strings.TrimSpace(os.Getenv("SUPPLIER_QUOTA_WEBHOOK"))
	keyhubBaseURL = strings.TrimRight(os.Getenv("KEYHUB_BASE_URL"), "/")
	keyhubUsername = strings.TrimSpace(os.Getenv("KEYHUB_USERNAME"))
	keyhubPassword = os.Getenv("KEYHUB_PASSWORD")
	mmaslEnvBaseURL = strings.TrimRight(strings.TrimSpace(os.Getenv("MMASL_BASE_URL")), "/")
	mmaslEnvUsername = strings.TrimSpace(os.Getenv("MMASL_USERNAME"))
	mmaslEnvPassword = os.Getenv("MMASL_PASSWORD")
	pipiReportURL = os.Getenv("PIPI_REPORT_URL")
	pipiReportAPIKey = os.Getenv("PIPI_REPORT_API_KEY")
	larkWebhook = os.Getenv("LARK_WEBHOOK")
	if v := os.Getenv("NOTIFY_HOURS_THRESHOLD"); v != "" {
		notifyHoursThreshold, _ = strconv.ParseFloat(v, 64)
	}
	if notifyHoursThreshold == 0 {
		notifyHoursThreshold = 24
	}
	if v := os.Getenv("NOTIFY_USD_THRESHOLD"); v != "" {
		notifyUSDThreshold, _ = strconv.ParseFloat(v, 64)
	}

	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}
	defer db.Close()

	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)

	if err = db.Ping(); err != nil {
		log.Fatalf("Failed to ping database: %v", err)
	}
	log.Println("Connected to database")

	// Create tables
	for _, ddl := range []string{
		`CREATE TABLE IF NOT EXISTS report_key_quotas (
			channel_id BIGINT PRIMARY KEY,
			quota_usd  NUMERIC(12,4) NOT NULL,
			updated_at BIGINT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS report_daily_agg (
			date              TEXT NOT NULL,
			hour              TEXT NOT NULL DEFAULT '',
			user_id           BIGINT NOT NULL,
			username          TEXT NOT NULL DEFAULT '',
			token_id          BIGINT NOT NULL,
			token_name        TEXT NOT NULL DEFAULT '',
			channel_id        BIGINT NOT NULL,
			channel_name      TEXT NOT NULL DEFAULT '',
			"group"           TEXT NOT NULL DEFAULT '',
			model             TEXT NOT NULL,
			request_count     INT NOT NULL DEFAULT 0,
			input_tokens      BIGINT NOT NULL DEFAULT 0,
			output_tokens     BIGINT NOT NULL DEFAULT 0,
			cache_read_tokens BIGINT NOT NULL DEFAULT 0,
			cache_write_tokens BIGINT NOT NULL DEFAULT 0,
			total_tokens      BIGINT NOT NULL DEFAULT 0,
			input_cost        NUMERIC(14,6) NOT NULL DEFAULT 0,
			output_cost       NUMERIC(14,6) NOT NULL DEFAULT 0,
			cache_read_cost   NUMERIC(14,6) NOT NULL DEFAULT 0,
			cache_write_cost  NUMERIC(14,6) NOT NULL DEFAULT 0,
			total_cost        NUMERIC(14,6) NOT NULL DEFAULT 0,
			PRIMARY KEY (date, hour, user_id, token_id, channel_id, model)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_report_daily_date ON report_daily_agg(date)`,
		// migration: add hour column if missing (table existed before this fix)
		`ALTER TABLE report_daily_agg ADD COLUMN IF NOT EXISTS hour TEXT NOT NULL DEFAULT ''`,
		// migration: add group column (filter dimension)
		`ALTER TABLE report_daily_agg ADD COLUMN IF NOT EXISTS "group" TEXT NOT NULL DEFAULT ''`,
		// migration: rebuild PK to include hour (old PK was missing hour)
		`DO $$ BEGIN
			IF NOT EXISTS (
				SELECT 1 FROM pg_index i
				JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
				WHERE i.indrelid = 'report_daily_agg'::regclass
				  AND i.indisprimary AND a.attname = 'hour'
			) THEN
				ALTER TABLE report_daily_agg DROP CONSTRAINT IF EXISTS report_daily_agg_pkey;
				ALTER TABLE report_daily_agg ADD PRIMARY KEY (date, hour, user_id, token_id, channel_id, model);
			END IF;
		END $$`,
		// profit reporting: per-key upstream unit price (CNY per USD of usage)
		`ALTER TABLE report_key_quotas ADD COLUMN IF NOT EXISTS unit_price_cny NUMERIC(8,4)`,
		`ALTER TABLE report_key_quotas ADD COLUMN IF NOT EXISTS note TEXT NOT NULL DEFAULT ''`,
		// downstream pricing (USD multiplier / discount, e.g. 0.85), keyed by token group
		`CREATE TABLE IF NOT EXISTS report_downstream_pricing (
			"group"         TEXT PRIMARY KEY,
			discount        NUMERIC(8,4) NOT NULL,
			note            TEXT NOT NULL DEFAULT '',
			updated_at      BIGINT NOT NULL
		)`,
		// migration: rename unit_price_cny -> discount, converting prior CNY/USD values
		// using the legacy default FX rate (6.77) so existing rows remain meaningful.
		`DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM information_schema.columns
			           WHERE table_name='report_downstream_pricing' AND column_name='unit_price_cny')
			   AND NOT EXISTS (SELECT 1 FROM information_schema.columns
			           WHERE table_name='report_downstream_pricing' AND column_name='discount') THEN
				ALTER TABLE report_downstream_pricing RENAME COLUMN unit_price_cny TO discount;
				UPDATE report_downstream_pricing SET discount = ROUND(discount / 6.77, 4);
			END IF;
		END $$`,
		// per-day downstream pricing (USD multiplier), keyed by (group, date).
		// Profit computation looks up the effective discount for each report day
		// using "latest configured date ≤ day" semantics — mirrors the pattern
		// already used by remote_downstream_daily for remote profiles. The old
		// single-value report_downstream_pricing row remains as the last-known
		// value for the group and continues to power legacy CRUD endpoints;
		// upserting through the legacy path also writes today's daily row so
		// the effective price stays coherent.
		`CREATE TABLE IF NOT EXISTS report_downstream_daily (
			"group"     TEXT   NOT NULL,
			date        TEXT   NOT NULL,
			discount    NUMERIC(8,4) NOT NULL,
			note        TEXT   NOT NULL DEFAULT '',
			updated_at  BIGINT NOT NULL,
			PRIMARY KEY ("group", date)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_report_downstream_daily_group_date
		    ON report_downstream_daily("group", date DESC)`,
		// Bootstrap: seed daily table with a very early row per existing group
		// so historical profit reports find a baseline discount. Only inserts
		// rows for groups that have no daily entry at all — safe to re-run.
		`INSERT INTO report_downstream_daily ("group", date, discount, note, updated_at)
		 SELECT p."group", '1970-01-01', p.discount, 'bootstrap', EXTRACT(EPOCH FROM NOW())::BIGINT
		   FROM report_downstream_pricing p
		  WHERE NOT EXISTS (
		        SELECT 1 FROM report_downstream_daily d WHERE d."group" = p."group"
		  )
		 ON CONFLICT ("group", date) DO NOTHING`,
		// MaaS-Anthropic-D historical bootstrap: 7/1 baseline 0.70, 7/9 (UTC) → 0.73.
		// Idempotent — DO NOTHING on conflict so operators can override later.
		`INSERT INTO report_downstream_daily ("group", date, discount, note, updated_at)
		 VALUES ('MaaS-Anthropic-D', '2026-07-01', 0.7000, 'bootstrap', EXTRACT(EPOCH FROM NOW())::BIGINT)
		 ON CONFLICT ("group", date) DO NOTHING`,
		`INSERT INTO report_downstream_daily ("group", date, discount, note, updated_at)
		 VALUES ('MaaS-Anthropic-D', '2026-07-09', 0.7300, 'bootstrap', EXTRACT(EPOCH FROM NOW())::BIGINT)
		 ON CONFLICT ("group", date) DO NOTHING`,
		// per-day FX rate (CNY per USD). Falls back to default when a date has no row.
		`CREATE TABLE IF NOT EXISTS report_fx_rate (
			date        TEXT PRIMARY KEY,
			rate        NUMERIC(8,4) NOT NULL,
			updated_at  BIGINT NOT NULL
		)`,
		// per-group Lark balance alert thresholds, keyed by channels."group".
		// NULL usd/hours means "inherit NOTIFY_USD_THRESHOLD /
		// NOTIFY_HOURS_THRESHOLD"; enabled=false mutes the group entirely.
		// Groups with no row here are alerted on with the env defaults.
		`CREATE TABLE IF NOT EXISTS report_notify_group_threshold (
			"group"         TEXT PRIMARY KEY,
			usd_threshold   NUMERIC(12,4),
			hours_threshold NUMERIC(10,2),
			enabled         BOOLEAN NOT NULL DEFAULT TRUE,
			note            TEXT NOT NULL DEFAULT '',
			updated_at      BIGINT NOT NULL
		)`,
		// generic key-value config (currently: default_fx_rate)
		`CREATE TABLE IF NOT EXISTS report_config (
			key         TEXT PRIMARY KEY,
			value       TEXT NOT NULL,
			updated_at  BIGINT NOT NULL
		)`,
		// pipi daily sync: cost snapshot pulled from System 2
		`CREATE TABLE IF NOT EXISTS report_pipi_daily (
			date              TEXT NOT NULL,
			channel_id        BIGINT NOT NULL,
			channel_name      TEXT NOT NULL DEFAULT '',
			channel_tag       TEXT NOT NULL DEFAULT '',
			request_count     INT NOT NULL DEFAULT 0,
			total_cost_usd    NUMERIC(14,6) NOT NULL DEFAULT 0,
			unit_price_cny    NUMERIC(8,4),
			updated_at        BIGINT NOT NULL,
			PRIMARY KEY (date, channel_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_report_pipi_date ON report_pipi_daily(date)`,
		// Provider testing — projects + per-project run history. Artifacts
		// (trace.md / report.md / stderr.log / result.json) live in R2;
		// these tables hold only metadata.
		`CREATE TABLE IF NOT EXISTS rs_test_project (
			id          TEXT PRIMARY KEY,
			name        TEXT NOT NULL,
			url         TEXT NOT NULL,
			api_key     TEXT NOT NULL,
			created_at  BIGINT NOT NULL,
			updated_at  BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_rs_test_project_created ON rs_test_project(created_at DESC)`,
		// migration: per-project Claude grader endpoint (URL + api key + model).
		// Empty grader_url or grader_api_key disables grading for the project.
		`ALTER TABLE rs_test_project ADD COLUMN IF NOT EXISTS grader_url     TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE rs_test_project ADD COLUMN IF NOT EXISTS grader_api_key TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE rs_test_project ADD COLUMN IF NOT EXISTS grader_model   TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE IF NOT EXISTS rs_test_run (
			id           TEXT PRIMARY KEY,
			project_id   TEXT NOT NULL REFERENCES rs_test_project(id) ON DELETE CASCADE,
			model        TEXT NOT NULL,
			kind         TEXT NOT NULL,
			status       TEXT NOT NULL,
			pass_at      INT  NOT NULL DEFAULT 1,
			run_grader   BOOLEAN NOT NULL DEFAULT TRUE,
			trace_bytes  BIGINT NOT NULL DEFAULT 0,
			report_bytes BIGINT NOT NULL DEFAULT 0,
			stderr_bytes BIGINT NOT NULL DEFAULT 0,
			result_bytes BIGINT NOT NULL DEFAULT 0,
			error_msg    TEXT NOT NULL DEFAULT '',
			llm_error    TEXT NOT NULL DEFAULT '',
			grader_ms    BIGINT NOT NULL DEFAULT 0,
			started_at   BIGINT NOT NULL,
			ended_at     BIGINT,
			elapsed_ms   BIGINT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_rs_test_run_project_started ON rs_test_run(project_id, started_at DESC)`,
		// migration: combined runs (detect + eval together)
		`ALTER TABLE rs_test_run ADD COLUMN IF NOT EXISTS detect_trace_bytes  BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE rs_test_run ADD COLUMN IF NOT EXISTS detect_report_bytes BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE rs_test_run ADD COLUMN IF NOT EXISTS detect_result_bytes BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE rs_test_run ADD COLUMN IF NOT EXISTS eval_trace_bytes    BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE rs_test_run ADD COLUMN IF NOT EXISTS eval_report_bytes   BIGINT NOT NULL DEFAULT 0`,
		// status rename: legacy 'ok' → 'done' (consistent terminal label)
		`UPDATE rs_test_run SET status='done' WHERE status='ok'`,
		// Local report-service users — independent from the main service's
		// user table. role mirrors common.RoleCommonUser/Admin/Root.
		// studio scopes a role=1 user's All Keys view to channels with the
		// same channels.tag value; '' means "no studio binding" (super_admin
		// + unbound users see everything).
		`CREATE TABLE IF NOT EXISTS rs_auth_user (
			id            BIGSERIAL PRIMARY KEY,
			username      TEXT NOT NULL UNIQUE,
			password_hash TEXT NOT NULL,
			role          INT  NOT NULL DEFAULT 1,
			studio        TEXT NOT NULL DEFAULT '',
			created_at    BIGINT NOT NULL,
			updated_at    BIGINT NOT NULL
		)`,
		`ALTER TABLE rs_auth_user ADD COLUMN IF NOT EXISTS studio TEXT NOT NULL DEFAULT ''`,
		// User disable state. status=1 enabled, status=0 disabled. When a
		// user is disabled we also set disabled_at=now so authMiddleware can
		// reject any JWT whose iat < disabled_at, effectively cutting off
		// tokens issued before the disable moment. Re-enabling flips status
		// back to 1 but leaves disabled_at as-is; the user must log in again
		// to get a fresh token whose iat >= disabled_at.
		`ALTER TABLE rs_auth_user ADD COLUMN IF NOT EXISTS status INT NOT NULL DEFAULT 1`,
		`ALTER TABLE rs_auth_user ADD COLUMN IF NOT EXISTS disabled_at BIGINT NOT NULL DEFAULT 0`,
		// Admin tier moved 10 → 50 to free 11-49 for horizontal roles. Old
		// nodes still treat 50 as admin (>= 10), so a rolling deploy is safe.
		`UPDATE rs_auth_user SET role = 50 WHERE role = 10`,
		// Login attempts log — used for per-username lockout and per-IP rate
		// limiting on /api/login. Pruned to ~24h by startPruneLoginAttempts.
		`CREATE TABLE IF NOT EXISTS rs_login_attempt (
			id           BIGSERIAL PRIMARY KEY,
			username     TEXT NOT NULL,
			ip           TEXT NOT NULL,
			succeeded    BOOLEAN NOT NULL,
			attempted_at BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_rs_login_attempt_user ON rs_login_attempt(username, attempted_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_rs_login_attempt_ip   ON rs_login_attempt(ip,       attempted_at DESC)`,
		// Saved remote new-api credentials. access_token is stored as
		// AES-256-GCM(nonce || ciphertext) base64-encoded, keyed by
		// SHA-256(jwtSecret). Super admin only.
		`CREATE TABLE IF NOT EXISTS remote_newapi_profile (
			id              BIGSERIAL PRIMARY KEY,
			name            TEXT NOT NULL UNIQUE,
			host            TEXT NOT NULL,
			user_id         BIGINT NOT NULL,
			access_token_enc TEXT NOT NULL,
			created_at      BIGINT NOT NULL,
			updated_at      BIGINT NOT NULL
		)`,
		// Batch-upload defaults per profile. Preloaded into the create modal
		// so the operator only has to type the "middle" segment of the name
		// (YYYYMMDD-<mid>-<key-tail>-<hash>). Empty string = no default.
		`ALTER TABLE remote_newapi_profile ADD COLUMN IF NOT EXISTS default_models TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE remote_newapi_profile ADD COLUMN IF NOT EXISTS default_group  TEXT NOT NULL DEFAULT ''`,
		// Per-channel-type group override for Gemini uploads. Added
		// alongside the batch-upload preset picker so operators can send
		// Gemini keys to a distinct newapi token group without touching
		// the Anthropic default_group. Empty string ⇒ frontend falls
		// back to the built-in 'gemini' default.
		`ALTER TABLE remote_newapi_profile ADD COLUMN IF NOT EXISTS default_gemini_group TEXT NOT NULL DEFAULT ''`,
		// Same, for the Gemini default models list. Empty string ⇒
		// frontend falls back to DEFAULT_GEMINI_MODELS baked into the
		// batch upload page.
		`ALTER TABLE remote_newapi_profile ADD COLUMN IF NOT EXISTS default_gemini_models TEXT NOT NULL DEFAULT ''`,
		// Default models list for Vertex AI (channel_type=41) uploads.
		// Vertex model names differ from AI Studio (they include the
		// publisher-prefix or the @publisher-version suffix), so a
		// separate list is cleaner than reusing default_gemini_models.
		// Empty string ⇒ frontend falls back to DEFAULT_VERTEX_MODELS.
		`ALTER TABLE remote_newapi_profile ADD COLUMN IF NOT EXISTS default_vertex_models TEXT NOT NULL DEFAULT ''`,
		// Per-channel-type group + models overrides for OpenAI (channel_type=1)
		// uploads. Empty ⇒ frontend falls back to 'openai' group /
		// DEFAULT_OPENAI_MODELS baked into the batch upload page.
		`ALTER TABLE remote_newapi_profile ADD COLUMN IF NOT EXISTS default_openai_group  TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE remote_newapi_profile ADD COLUMN IF NOT EXISTS default_openai_models TEXT NOT NULL DEFAULT ''`,
		// Global-FIFO pool throttle knobs. `pool_interval_sec` is the tick
		// interval for uploading queued pending_key rows; `pool_batch_size`
		// is how many keys the tick uploads at once. The tick skips if any
		// active pool row still exists (the previous batch hasn't died
		// yet). Applies only to pool-mode rows (pool_size > 0). Old defaults
		// (60s / 2) mirror the pre-refactor "every 20s, 2 at a time" pace
		// but per-profile-configurable now.
		`ALTER TABLE remote_newapi_profile ADD COLUMN IF NOT EXISTS pool_interval_sec INT NOT NULL DEFAULT 60`,
		`ALTER TABLE remote_newapi_profile ADD COLUMN IF NOT EXISTS pool_batch_size   INT NOT NULL DEFAULT 2`,
		// Auto mode: when enabled the scheduler sizes each tick's batch
		// against current remote RPM. n = min(pool_batch_size,
		// ceil(rpm / rpm_base)); if rpm < rpm_min the tick uploads 0.
		// pool_batch_size becomes the ceiling rather than the fixed count.
		`ALTER TABLE remote_newapi_profile ADD COLUMN IF NOT EXISTS auto_mode BOOL NOT NULL DEFAULT false`,
		`ALTER TABLE remote_newapi_profile ADD COLUMN IF NOT EXISTS rpm_base  INT  NOT NULL DEFAULT 150`,
		`ALTER TABLE remote_newapi_profile ADD COLUMN IF NOT EXISTS rpm_min   INT  NOT NULL DEFAULT 50`,
		// Optional outbound proxy for reaching this remote new-api. Every
		// admin-API call report-service makes to the remote (channel fetch,
		// key upload, log/stat, auto-disable) is routed through it when set.
		// Empty ⇒ connect directly. Resolved by host inside remoteDoJSON.
		`ALTER TABLE remote_newapi_profile ADD COLUMN IF NOT EXISTS proxy TEXT NOT NULL DEFAULT ''`,
		// Which management API the profile's token speaks: 'admin' (the
		// stock /api/channel/* + /api/log/*) or 'seller' (a seller-scoped
		// token on a forked remote, /api/seller/channel/* only). Resolved
		// by host inside remoteDoRaw, same as proxy.
		`ALTER TABLE remote_newapi_profile ADD COLUMN IF NOT EXISTS api_mode TEXT NOT NULL DEFAULT 'admin'`,
		// Scheduling lane (remoteSchedLaneForHost): a separate proxy and
		// access token for the scheduler calls, so they do not share the
		// remote's per-IP rate limit with uploads. sched_token is encrypted
		// like access_token_enc. Empty / 0 ⇒ the main lane's value.
		`ALTER TABLE remote_newapi_profile ADD COLUMN IF NOT EXISTS sched_proxy   TEXT   NOT NULL DEFAULT ''`,
		`ALTER TABLE remote_newapi_profile ADD COLUMN IF NOT EXISTS sched_token   TEXT   NOT NULL DEFAULT ''`,
		`ALTER TABLE remote_newapi_profile ADD COLUMN IF NOT EXISTS sched_user_id BIGINT NOT NULL DEFAULT 0`,
		// Per-(profile, studio) accept/reject flag for studio operator key
		// uploads. Missing row = accepting; accepting=false rejects the
		// enqueue with 403. Super admin toggles this from the queue panel.
		`CREATE TABLE IF NOT EXISTS remote_studio_policy (
			profile_id       BIGINT NOT NULL,
			studio           TEXT   NOT NULL,
			accepting_keys   BOOL   NOT NULL DEFAULT true,
			updated_at       BIGINT NOT NULL,
			PRIMARY KEY (profile_id, studio)
		)`,
		// Per-profile visibility allowlist for remote_studio_operator users
		// (rs_auth_user.id, role=3). Missing rows → visible to all such users
		// (backward-compatible default). One or more rows → ONLY the listed
		// users can see / target the profile through the operator surface.
		// Enforcement lives in handleRemoteProfileList (filters what an
		// operator sees) and in each enqueue/upload preflight
		// (profileVisibleToUser blocks non-listed callers even if they guess
		// the profile_id).
		`CREATE TABLE IF NOT EXISTS remote_profile_visibility (
			profile_id BIGINT NOT NULL,
			user_id    BIGINT NOT NULL,
			created_at BIGINT NOT NULL,
			PRIMARY KEY (profile_id, user_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_remote_profile_visibility_user
		   ON remote_profile_visibility(user_id)`,
		// Per-channel operator metadata that does not live on the remote new-api
		// (额度上限 / 备注). Keyed by (profile_id, remote_channel_id). We keep it
		// local so remote `tag` retains its original grouping semantics.
		`CREATE TABLE IF NOT EXISTS remote_channel_meta (
			profile_id         BIGINT NOT NULL,
			remote_channel_id  BIGINT NOT NULL,
			quota_usd          DOUBLE PRECISION,
			note               TEXT NOT NULL DEFAULT '',
			updated_at         BIGINT NOT NULL,
			PRIMARY KEY (profile_id, remote_channel_id)
		)`,
		// Local-only per-channel cost tracking (CNY per USD of upstream
		// credit). NULL means "unset" so the UI can distinguish "no cost
		// recorded" from "known to be free". Set in bulk via the
		// PATCH .../channels/meta/bulk endpoint.
		`ALTER TABLE remote_channel_meta ADD COLUMN IF NOT EXISTS unit_price_cny DOUBLE PRECISION`,
		// Per-channel opt-in for the auto-disable-on-quota loop. When TRUE
		// and quota_usd is set, the loop flips the remote channel to
		// status=2 once used_usd >= quota_usd - auto_disable_reserve_usd.
		// FALSE by default so upgrades don't silently start disabling
		// existing channels.
		`ALTER TABLE remote_channel_meta ADD COLUMN IF NOT EXISTS auto_disable BOOLEAN NOT NULL DEFAULT FALSE`,
		`ALTER TABLE remote_channel_meta ADD COLUMN IF NOT EXISTS auto_disable_reserve_usd DOUBLE PRECISION NOT NULL DEFAULT 0`,
		// Per-day per-channel downstream sell price. Look up rule for the
		// profit report: for a given (channel, day) take the row with the
		// max date ≤ that day — i.e. yesterday's rate carries over until
		// explicitly overridden. Purely local — never leaves the server.
		`CREATE TABLE IF NOT EXISTS remote_channel_downstream (
			profile_id         BIGINT NOT NULL,
			remote_channel_id  BIGINT NOT NULL,
			date               TEXT   NOT NULL,
			downstream_cny     DOUBLE PRECISION NOT NULL,
			updated_at         BIGINT NOT NULL,
			PRIMARY KEY (profile_id, remote_channel_id, date)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_remote_downstream_lookup
		   ON remote_channel_downstream(profile_id, remote_channel_id, date DESC)`,
		// Per-profile per-day downstream discount (multiplier applied to
		// daily used_usd to compute revenue). Simpler than the per-channel
		// remote_channel_downstream above — one number for a whole profile
		// on a given day. Missing days fall back to the latest date ≤ day.
		`CREATE TABLE IF NOT EXISTS remote_downstream_daily (
			profile_id  BIGINT NOT NULL,
			date        TEXT   NOT NULL,
			discount    DOUBLE PRECISION NOT NULL,
			note        TEXT   NOT NULL DEFAULT '',
			updated_at  BIGINT NOT NULL,
			PRIMARY KEY (profile_id, date)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_remote_daily_lookup
		   ON remote_downstream_daily(profile_id, date DESC)`,
		// Time series of channel state pulled from the remote. Written by
		// the interactive Fetch button AND by startRemoteSnapshotSync. Old
		// rows are pruned by pruneRemoteSnapshotsLoop after
		// REMOTE_SNAPSHOT_RETENTION_DAYS days (default 90).
		`CREATE TABLE IF NOT EXISTS remote_channel_snapshot (
			profile_id         BIGINT NOT NULL,
			remote_channel_id  BIGINT NOT NULL,
			captured_at        BIGINT NOT NULL,
			used_quota         BIGINT NOT NULL,
			status             INT    NOT NULL,
			PRIMARY KEY (profile_id, remote_channel_id, captured_at)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_remote_snapshot_by_time
		   ON remote_channel_snapshot(profile_id, captured_at DESC)`,
		// Local mirror of remote error logs. Populated by
		// startRemoteErrorLogSync on a 60s tick per profile. Backs the
		// error summary / breakdown queries so we don't hit /api/log/
		// on every UI refresh. Primary key (profile_id, remote_log_id)
		// deduplicates across sync ticks (which overlap by 60s).
		`CREATE TABLE IF NOT EXISTS remote_error_log (
			profile_id      BIGINT NOT NULL,
			remote_log_id   BIGINT NOT NULL,
			channel_id      BIGINT NOT NULL DEFAULT 0,
			model_name      TEXT   NOT NULL DEFAULT '',
			token_name      TEXT   NOT NULL DEFAULT '',
			group_name      TEXT   NOT NULL DEFAULT '',
			created_at      BIGINT NOT NULL,
			ingested_at     BIGINT NOT NULL,
			error_type      TEXT   NOT NULL DEFAULT '',
			status_code     INT    NOT NULL DEFAULT 0,
			error_code      TEXT   NOT NULL DEFAULT '',
			request_path    TEXT   NOT NULL DEFAULT '',
			content_snippet TEXT   NOT NULL DEFAULT '',
			PRIMARY KEY (profile_id, remote_log_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_remote_error_log_time
		   ON remote_error_log(profile_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_remote_error_log_channel
		   ON remote_error_log(profile_id, channel_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_remote_error_log_status
		   ON remote_error_log(profile_id, status_code, created_at DESC)`,
		// Per-profile high-water mark + last-run state so incremental
		// sync knows where to resume. Rows created lazily on first sync
		// tick for a profile.
		`CREATE TABLE IF NOT EXISTS remote_error_sync_state (
			profile_id     BIGINT PRIMARY KEY,
			last_synced_at BIGINT NOT NULL DEFAULT 0,
			last_run_at    BIGINT NOT NULL DEFAULT 0,
			last_error     TEXT   NOT NULL DEFAULT '',
			total_ingested BIGINT NOT NULL DEFAULT 0
		)`,
		// Scheduled upload queue: keys are staged here and either uploaded
		// immediately (pool_size=0) or throttled (pool_size>0, at most that
		// many active at a time — the "5-dollar drip" pattern). Keys are
		// AES-GCM encrypted at rest; key_hash lets us dedup without ever
		// hitting the DB with plaintext.
		`CREATE TABLE IF NOT EXISTS remote_pending_key (
			id                  BIGSERIAL PRIMARY KEY,
			profile_id          BIGINT NOT NULL,
			key_hash            TEXT   NOT NULL,
			key_encrypted       TEXT   NOT NULL,
			quota_usd           DOUBLE PRECISION NOT NULL DEFAULT 0,
			note                TEXT   NOT NULL DEFAULT '',
			name_prefix         TEXT   NOT NULL DEFAULT '',
			group_name          TEXT   NOT NULL DEFAULT 'default',
			tag                 TEXT   NOT NULL DEFAULT '',
			models              TEXT   NOT NULL DEFAULT '',
			priority            BIGINT NOT NULL DEFAULT 0,
			pool_size           INT    NOT NULL DEFAULT 0,
			status              TEXT   NOT NULL DEFAULT 'pending',
			remote_channel_id   BIGINT NOT NULL DEFAULT 0,
			attempts            INT    NOT NULL DEFAULT 0,
			activated_at        BIGINT NOT NULL DEFAULT 0,
			used_at             BIGINT NOT NULL DEFAULT 0,
			failed_reason       TEXT   NOT NULL DEFAULT '',
			created_at          BIGINT NOT NULL,
			updated_at          BIGINT NOT NULL,
			UNIQUE (profile_id, key_hash)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_pending_scheduler
		   ON remote_pending_key(profile_id, status, pool_size, id)`,
		// Channel type stored per queued row — 14=Anthropic default, 24=Gemini.
		// Added in rc.133 so pool uploads can target Gemini without
		// hardcoding the type in the scheduler.
		`ALTER TABLE remote_pending_key ADD COLUMN IF NOT EXISTS channel_type INT NOT NULL DEFAULT 14`,
		// rs_auth_user.id of the operator who enqueued this row. 0 for
		// pre-migration rows so the studio-operator "just my uploads"
		// filter can fall back to a permissive default. Set on every
		// new enqueue from the JWT user_id claim.
		`ALTER TABLE remote_pending_key ADD COLUMN IF NOT EXISTS uploaded_by BIGINT NOT NULL DEFAULT 0`,
		`CREATE INDEX IF NOT EXISTS idx_remote_pending_uploaded_by
		   ON remote_pending_key(profile_id, uploaded_by)`,
		// Current mirror of the remote's channel list — one row per channel,
		// UPSERTed on every sync (both cron and interactive). Lets the page
		// render immediately on refresh without hitting the remote, and
		// survives full report-service restarts.
		`CREATE TABLE IF NOT EXISTS remote_channel_current (
			profile_id         BIGINT NOT NULL,
			remote_channel_id  BIGINT NOT NULL,
			name               TEXT   NOT NULL DEFAULT '',
			type               INT    NOT NULL DEFAULT 0,
			status             INT    NOT NULL DEFAULT 0,
			"group"            TEXT   NOT NULL DEFAULT '',
			tag                TEXT   NOT NULL DEFAULT '',
			priority           BIGINT NOT NULL DEFAULT 0,
			weight             BIGINT NOT NULL DEFAULT 0,
			models             TEXT   NOT NULL DEFAULT '',
			used_quota         BIGINT NOT NULL DEFAULT 0,
			created_time       BIGINT NOT NULL DEFAULT 0,
			updated_at         BIGINT NOT NULL,
			PRIMARY KEY (profile_id, remote_channel_id)
		)`,
		// Local pool pending queue. Same shape as remote_pending_key but
		// the "upload target" is the local channels table (via the same
		// insert path as handleBatchCreateChannels). channel_id points to
		// the local channels.id once activated, so the scheduler can
		// watch channels.status to promote 'active' → 'used'. tag column
		// carries the studio identifier — mirrors channels.tag semantics
		// so operator scoping is symmetric with the remote pool.
		`CREATE TABLE IF NOT EXISTS local_pending_key (
			id             BIGSERIAL PRIMARY KEY,
			studio         TEXT   NOT NULL DEFAULT '',
			suffix         TEXT   NOT NULL DEFAULT '',
			key_hash       TEXT   NOT NULL,
			key_encrypted  TEXT   NOT NULL,
			quota_usd      DOUBLE PRECISION NOT NULL DEFAULT 0,
			unit_price_cny DOUBLE PRECISION,
			status         TEXT   NOT NULL DEFAULT 'pending',
			priority       BIGINT NOT NULL DEFAULT 0,
			channel_id     BIGINT NOT NULL DEFAULT 0,
			attempts       INT    NOT NULL DEFAULT 0,
			failed_reason  TEXT   NOT NULL DEFAULT '',
			activated_at   BIGINT NOT NULL DEFAULT 0,
			used_at        BIGINT NOT NULL DEFAULT 0,
			created_at     BIGINT NOT NULL,
			updated_at     BIGINT NOT NULL,
			UNIQUE (studio, key_hash)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_local_pending_scheduler
		   ON local_pending_key(status, created_at, id)`,
		// Per-batch models list, populated at enqueue time from the local
		// pool default_models (or the operator's explicit override). Empty
		// string falls back to the batch-create default at upload time —
		// kept nullable-string rather than TEXT NOT NULL DEFAULT '' so
		// existing rows migrate cleanly on rolling deploys.
		`ALTER TABLE local_pending_key ADD COLUMN IF NOT EXISTS models TEXT NOT NULL DEFAULT ''`,
		// Per-row snapshot of the channels."group" that this key will
		// upload into. Enqueue-time snapshot from local_pool_default_group
		// (report_config), same pattern as models above so a mid-flight
		// config change doesn't retroactively re-target pending rows.
		// Empty string → scheduler falls back to 'default' at insert time.
		`ALTER TABLE local_pending_key ADD COLUMN IF NOT EXISTS group_name TEXT NOT NULL DEFAULT ''`,
		// Per-row channel type (14=Anthropic default, 20=OpenRouter). The
		// scheduler derives model_mapping / param_override from it at insert
		// time, mirroring handleBatchCreateChannels. Legacy rows default to 14.
		`ALTER TABLE local_pending_key ADD COLUMN IF NOT EXISTS channel_type INT NOT NULL DEFAULT 14`,
		// Per-channel credential blob for batch-created remote channels
		// (Vertex SA JSON / Vertex API key / Azure key). remote_pending_key
		// already carries an encrypted copy inside the shared queue row, but
		// that table is keyed on (profile_id, key_hash) and mixes attribution
		// with quota/priority/pool_size/status. This table is keyed on
		// (profile_id, remote_channel_id) so an operator or admin can trace
		// a specific remote channel back to its original auth blob without
		// hash-matching. Encrypted with the same encryptRemoteToken helper
		// used elsewhere in this file.
		`CREATE TABLE IF NOT EXISTS remote_channel_credential (
			profile_id         BIGINT NOT NULL,
			remote_channel_id  BIGINT NOT NULL,
			channel_type       INT    NOT NULL DEFAULT 0,
			key_type           TEXT   NOT NULL DEFAULT '',
			key_encrypted      TEXT   NOT NULL,
			region             TEXT   NOT NULL DEFAULT '',
			settings_json      TEXT   NOT NULL DEFAULT '',
			uploaded_by        BIGINT NOT NULL DEFAULT 0,
			created_at         BIGINT NOT NULL,
			updated_at         BIGINT NOT NULL,
			PRIMARY KEY (profile_id, remote_channel_id)
		)`,
		// Maps a stored credential (profile_id, remote_channel_id) to the
		// LOCAL new-api channel a "sync to local" created from it. Lets the
		// syncable list show synced state and makes re-syncing idempotent.
		// channel_id points into the shared new-api channels table.
		`CREATE TABLE IF NOT EXISTS remote_local_sync (
			profile_id         BIGINT NOT NULL,
			remote_channel_id  BIGINT NOT NULL,
			channel_id         BIGINT NOT NULL,
			key_hash           TEXT   NOT NULL DEFAULT '',
			created_by         BIGINT NOT NULL DEFAULT 0,
			created_at         BIGINT NOT NULL,
			PRIMARY KEY (profile_id, remote_channel_id)
		)`,
		// Single-row leader-election lease. Whoever holds a non-expired
		// lease is the leader and runs the singleton background schedulers
		// (see leader.go). Heartbeat renews expires_at; on leader death the
		// lease expires and a follower takes over. Postgres server clock
		// (now()) is the single source of truth for both nodes.
		`CREATE TABLE IF NOT EXISTS report_leader (
			id          INT PRIMARY KEY DEFAULT 1,
			leader_id   TEXT NOT NULL,
			expires_at  TIMESTAMPTZ NOT NULL,
			updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
			CONSTRAINT report_leader_singleton CHECK (id = 1)
		)`,
		// ---- Local model health (local_health*.go) ----
		// Which local channels the scheduler manages, and how aggressively.
		// Rules union: a channel matched by several rules gets the union of
		// their candidate models and the strictest thresholds. No priority
		// ordering — first-match rules are a support burden for no gain.
		`CREATE TABLE IF NOT EXISTS local_model_health_rule (
			id                 BIGSERIAL PRIMARY KEY,
			name               TEXT   NOT NULL DEFAULT '',
			match_tag          TEXT   NOT NULL DEFAULT '',
			match_type         INT    NOT NULL DEFAULT -1,
			match_group        TEXT   NOT NULL DEFAULT '',
			match_channel_ids  TEXT   NOT NULL DEFAULT '',
			candidate_models   TEXT   NOT NULL DEFAULT '',
			enabled            BOOLEAN NOT NULL DEFAULT FALSE,
			enforce            BOOLEAN NOT NULL DEFAULT FALSE,
			probe_interval_sec INT    NOT NULL DEFAULT 3600,
			down_window_sec    INT    NOT NULL DEFAULT 1800,
			down_fail_min      INT    NOT NULL DEFAULT 3,
			recover_ok_min     INT    NOT NULL DEFAULT 2,
			created_at         BIGINT NOT NULL,
			updated_at         BIGINT NOT NULL
		)`,
		// Per (channel, model) health. last_ok_at is the only demotion clock;
		// see applyProbe. Rows are seeded with last_ok_at = now so a freshly
		// covered pair can't satisfy the down window on its first failure.
		`CREATE TABLE IF NOT EXISTS local_model_health (
			channel_id       BIGINT NOT NULL,
			model            TEXT   NOT NULL,
			rule_id          BIGINT NOT NULL DEFAULT 0,
			state            TEXT   NOT NULL DEFAULT 'unknown',
			consecutive_ok   INT    NOT NULL DEFAULT 0,
			consecutive_fail INT    NOT NULL DEFAULT 0,
			last_ok_at       BIGINT NOT NULL DEFAULT 0,
			last_checked_at  BIGINT NOT NULL DEFAULT 0,
			next_check_at    BIGINT NOT NULL DEFAULT 0,
			last_class       TEXT   NOT NULL DEFAULT '',
			last_error       TEXT   NOT NULL DEFAULT '',
			last_latency_ms  BIGINT NOT NULL DEFAULT 0,
			updated_at       BIGINT NOT NULL,
			PRIMARY KEY (channel_id, model)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_local_model_health_due
		   ON local_model_health(next_check_at)`,
		`CREATE INDEX IF NOT EXISTS idx_local_model_health_state
		   ON local_model_health(state)`,
		// Channel-level ledger. Because disables are written as status=2
		// (status=3 has no HTTP path and new-api auto-re-enables it), this is
		// the only way to tell our disables apart from an operator's.
		`CREATE TABLE IF NOT EXISTS local_model_health_channel (
			channel_id      BIGINT PRIMARY KEY,
			probe_supported BOOLEAN NOT NULL DEFAULT TRUE,
			disabled_by_us  BOOLEAN NOT NULL DEFAULT FALSE,
			disabled_at     BIGINT NOT NULL DEFAULT 0,
			removed_models  TEXT   NOT NULL DEFAULT '',
			last_action_at  BIGINT NOT NULL DEFAULT 0,
			last_error      TEXT   NOT NULL DEFAULT '',
			updated_at      BIGINT NOT NULL
		)`,
		// Append-only audit of transitions and actions only — never one row
		// per probe. When the scheduler strips a model from a production
		// channel at 3am this is the record that survives log rotation.
		`CREATE TABLE IF NOT EXISTS local_model_health_event (
			id         BIGSERIAL PRIMARY KEY,
			channel_id BIGINT NOT NULL DEFAULT 0,
			model      TEXT   NOT NULL DEFAULT '',
			rule_id    BIGINT NOT NULL DEFAULT 0,
			kind       TEXT   NOT NULL,
			detail     TEXT   NOT NULL DEFAULT '',
			dry_run    BOOLEAN NOT NULL DEFAULT FALSE,
			created_at BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_local_model_health_event_time
		   ON local_model_health_event(created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_local_model_health_event_channel
		   ON local_model_health_event(channel_id, id DESC)`,
		// Estimated OpenAI usage tier per channel (key_tier.go), shown on Key Capacity.
		`CREATE TABLE IF NOT EXISTS rs_key_tier (
			channel_id     BIGINT PRIMARY KEY,
			tier           INT,
			limit_requests BIGINT NOT NULL DEFAULT 0,
			limit_tokens   BIGINT NOT NULL DEFAULT 0,
			probe_model    TEXT NOT NULL DEFAULT '',
			http_status    INT NOT NULL DEFAULT 0,
			error          TEXT NOT NULL DEFAULT '',
			probed_at      BIGINT NOT NULL DEFAULT 0
		)`,
		// Models stripped / channels demoted by the stream-failure guard (stream_guard.go).
		`CREATE TABLE IF NOT EXISTS rs_stream_guard_event (
			id           BIGSERIAL PRIMARY KEY,
			channel_id   BIGINT NOT NULL,
			model        TEXT NOT NULL,
			action       TEXT NOT NULL,
			streams      INT NOT NULL,
			failed       INT NOT NULL,
			old_priority BIGINT NOT NULL,
			new_priority BIGINT NOT NULL,
			created_at   BIGINT NOT NULL
		)`,
		`ALTER TABLE rs_stream_guard_event ADD COLUMN IF NOT EXISTS restored_at BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE rs_stream_guard_event ADD COLUMN IF NOT EXISTS cooldown_until BIGINT NOT NULL DEFAULT 0`,
		// Models stripped from remote channels by the remote stream-failure
		// guard (remote_stream_guard.go); restored_at = 0 while cooling.
		`CREATE TABLE IF NOT EXISTS rs_remote_stream_guard_event (
			id             BIGSERIAL PRIMARY KEY,
			profile_id     BIGINT  NOT NULL,
			channel_id     BIGINT  NOT NULL,
			channel_name   TEXT    NOT NULL DEFAULT '',
			model          TEXT    NOT NULL,
			streams        INT     NOT NULL,
			failed         INT     NOT NULL,
			created_at     BIGINT  NOT NULL,
			cooldown_until BIGINT  NOT NULL,
			restored_at    BIGINT  NOT NULL DEFAULT 0,
			dry_run        BOOLEAN NOT NULL DEFAULT FALSE,
			detail         TEXT    NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_remote_stream_guard_open ON rs_remote_stream_guard_event(profile_id, channel_id, model, restored_at)`,
		`ALTER TABLE rs_key_tier ADD COLUMN IF NOT EXISTS disabled_at BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE rs_key_tier ADD COLUMN IF NOT EXISTS main_model TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE rs_key_tier ADD COLUMN IF NOT EXISTS main_limit_tpm BIGINT NOT NULL DEFAULT 0`,
		// 运维通知 (ops_notify.go): operator actions waiting for the next
		// digest, and every message sent (the 通知 page).
		`CREATE TABLE IF NOT EXISTS rs_notify_event (
			id         BIGSERIAL PRIMARY KEY,
			kind       TEXT   NOT NULL,
			actor_id   BIGINT NOT NULL DEFAULT 0,
			actor      TEXT   NOT NULL DEFAULT '',
			detail     TEXT   NOT NULL DEFAULT '',
			created_at BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_notify_event_kind_time ON rs_notify_event(kind, created_at)`,
		`CREATE TABLE IF NOT EXISTS rs_notify_message (
			id         BIGSERIAL PRIMARY KEY,
			category   TEXT    NOT NULL,
			title      TEXT    NOT NULL,
			body       TEXT    NOT NULL,
			pushed     BOOLEAN NOT NULL DEFAULT FALSE,
			push_error TEXT    NOT NULL DEFAULT '',
			created_at BIGINT  NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_notify_message_time ON rs_notify_message(created_at)`,
	} {
		if _, err = db.Exec(ddl); err != nil {
			log.Fatalf("Failed to create table: %v", err)
		}
	}
	// Sidebar overrides are keyed by role value; carry the admin entry over to
	// the new tier.
	if overrides := sidebarOverridesMap(); overrides[legacyAdminRoleKey] != nil {
		if _, ok := overrides[strconv.Itoa(minAdminRole)]; !ok {
			overrides[strconv.Itoa(minAdminRole)] = overrides[legacyAdminRoleKey]
		}
		delete(overrides, legacyAdminRoleKey)
		blob, _ := json.Marshal(overrides)
		if err := supplierConfigSet(cfgSidebarOverrides, string(blob)); err != nil {
			log.Printf("[migrate] sidebar overrides admin key: %v", err)
		}
	}
	seedAdminUser()

	// V2 schema + RBAC seed. Idempotent; safe to run on every startup.
	initV2Schema()
	seedV2RBAC()
	initTencentSchema()

	// Leader election must settle before the singleton schedulers start so a
	// follower never fires an initial run. Synchronous first tick inside.
	startLeaderElection()

	startAwaitingAssignmentTTL()

	// Boot-time reset of stuck 'running' test runs is a shared-DB write —
	// only the leader should do it, or a booting follower would clobber the
	// leader's in-flight tests.
	if IsLeader() {
		resetRunningTestRuns()
	}
	startDailyRefresh()
	startNotifyLoop()
	startTestJobReaper()
	startPruneLoginAttempts()
	startRemoteSnapshotSync()
	startRemoteSnapshotPrune()
	startRemotePendingScheduler()
	startLocalPendingScheduler()
	loadMainServiceTokenOverride()
	startLocalHealthLoop()
	startModelCleanupLoop()
	startChannelPriorityLoop()
	startKeyTierLoop()
	startStreamGuardLoop()
	startRemoteStreamGuardLoop()
	startOpsNotifyLoop()
	startRemoteModelCooldownLoop()
	startRemoteErrorLogSync()
	startRemoteAutoDisableLoop()
	startSupplierQuotaAlertLoop()
	startSupplierAnnouncementLoop()
	startSupplierRecordLogSync()
	if profitEnabled {
		startPipiSync()
		startDownstreamDailyCarryForward()
	}

	reportBasePath = strings.TrimRight(os.Getenv("REPORT_BASE_PATH"), "/")
	if reportBasePath != "" {
		log.Printf("[base-path] serving under prefix %q", reportBasePath)
	}

	// Hosts that serve the v3 SPA at root (no /v3 prefix). Defaults to
	// gw.nexroute.cc; override/extend with V3_ROOT_HOSTS (comma-separated).
	initV3RootHosts(os.Getenv("V3_ROOT_HOSTS"))
	if len(v3RootHosts) > 0 {
		log.Printf("[v3-root] serving v3 at / for hosts: %v", v3RootHosts)
	}

	gin.SetMode(gin.ReleaseMode)
	r := gin.Default()

	// Leader/liveness (no auth) — reports which node currently owns the
	// singleton-scheduler lease. Useful for verifying multi-node deploys.
	r.GET("/api/leader", func(c *gin.Context) {
		leaderID, expired := currentLeaderID()
		c.JSON(http.StatusOK, gin.H{
			"node_id":     NodeID(),
			"is_leader":   IsLeader(),
			"leader_id":   leaderID,
			"lease_stale": expired,
		})
	})

	// Auth (no middleware)
	r.POST("/api/login", handleLogin)
	r.POST("/api/logout", handleLogout)
	r.GET("/api/auth/config", handleAuthConfig)
	r.GET("/api/auth/callback", handleSSOCallback)

	// Protected API. Any authenticated caller (incl. role=1 regular users)
	// can hit the routes mounted directly on `api`. Admin-only and super
	// admin-only routes live under the requireRole subgroups below.
	api := r.Group("/api", authMiddleware)
	api.GET("/auth/me", handleAuthMe)
	api.GET("/allkeys/data", handleAllKeysData)
	api.GET("/allkeys/rpm", handleAllKeysRPM)
	// Studio-facing remote usage of pushed-up keys. Server-side studio-scoped
	// inside the handler (same gate as /allkeys/data), so studio operators see
	// only their own; admin+ see all.
	api.GET("/local-remote-sync/usage", handleLocalToRemoteUsage)
	// Studio Operator (role=2) can batch-create channels scoped to their
	// bound studio. The handler enforces the studio lock; admin+ retain
	// full freedom. Project admin (role=7) is also allowed because they
	// own the Key Capacity page (which hosts BatchCreatePanel).
	// GET /config/batch-models is opened at the same tier so the operator
	// can see which models will be assigned; POST stays admin-only so they
	// can't change the default list.
	api.POST("/channels/batch-create", func(c *gin.Context) {
		roleAny, _ := c.Get("role")
		role, _ := roleAny.(int)
		if role >= minAdminRole || role == minStudioOperatorRole || role == minProjectAdminRole {
			c.Next()
			return
		}
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		c.Abort()
	}, handleBatchCreateChannels)
	api.GET("/config/batch-allowed-groups", func(c *gin.Context) {
		roleAny, _ := c.Get("role")
		role, _ := roleAny.(int)
		if role >= minAdminRole || role == minStudioOperatorRole || role == minProjectAdminRole {
			c.Next()
			return
		}
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		c.Abort()
	}, handleBatchAllowedGroups)
	api.GET("/config/batch-models", func(c *gin.Context) {
		roleAny, _ := c.Get("role")
		role, _ := roleAny.(int)
		if role >= minAdminRole || role == minStudioOperatorRole || role == minProjectAdminRole {
			c.Next()
			return
		}
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		c.Abort()
	}, handleGetBatchModels)

	// Key Capacity page endpoints. Shared by admin+ and project_admin
	// (role=7). Project admin is a horizontal role scoped to the Key
	// Capacity + Key Tester surfaces; it does not inherit any other admin
	// route.
	api.GET("/keys/data", requireRoleOrProjectAdmin(minAdminRole), handleKeysData)
	api.POST("/keys/quota", requireRoleOrProjectAdmin(minAdminRole), handleSaveQuotas)
	// Tier probing sends a live request with each key, so it stays admin-only.
	api.POST("/keys/tier-probe", requireRole(minAdminRole), handleKeyTierProbe)
	api.POST("/channels/batch-priority", requireRoleOrProjectAdmin(minAdminRole), handleBatchUpdateChannelPriority)
	// Studios list is needed by BatchCreatePanel (Key Capacity) so project
	// admin can populate the studio dropdown. Also used by admin+ Users
	// page and by studio_operator's locked-studio UI — safe to open
	// broadly.
	api.GET("/studios", requireRoleOrProjectAdmin(minAdminRole), handleStudiosList)

	// 供应商账单 (Supplier Bill) tab — per-studio daily usage plus shared,
	// admin-managed studio groups (e.g. group "alice" = {alice, alice3}).
	api.GET("/supplier-bill", requireRole(minAdminRole), handleSupplierBill)
	api.GET("/supplier-bill/groups", requireRole(minAdminRole), handleSupplierBillGroupsGet)
	api.PUT("/supplier-bill/groups", requireRole(minAdminRole), handleSupplierBillGroupsSet)

	// Supplier Account portal. Admin+ see and manage every studio's
	// accounts; supplier_01 (role=4) sees and uploads only its own. The
	// handlers enforce the ownership scoping (uploaded_by) and strip cost
	// from metrics for non-admin callers.
	supplierAPI := api.Group("/supplier-account", requireRoleOrSupplier(minAdminRole))
	supplierAPI.GET("/providers", handleSupplierProviders)
	supplierAPI.GET("/models", handleSupplierModels)
	supplierAPI.GET("/accounts", handleSupplierAccountList)
	// Portal 「查看失败原因」 for a 验证失败 account; non-admins only their own.
	supplierAPI.GET("/accounts/:id/fail-reason", handleSupplierAccountFailReason)
	supplierAPI.POST("/accounts", handleSupplierAccountCreate)
	supplierAPI.POST("/metrics", handleSupplierMetrics)
	// Portal usage log (使用日志查询); suppliers are limited to their own accounts.
	supplierAPI.GET("/record-log/accounts", handleSupplierRecordLogAccounts)
	supplierAPI.POST("/record-log/list", handleSupplierRecordLogList)
	supplierAPI.POST("/record-log/aggregate", handleSupplierRecordLogAggregate)
	// Sync the portal's account roster into the local table, and per-account
	// USD quota config — admin-only (further restricts the group's gate).
	supplierAPI.POST("/sync", requireRole(minAdminRole), handleSupplierAccountSync)
	supplierAPI.PUT("/accounts/:id/quota", requireRole(minAdminRole), handleSupplierAccountSetQuota)
	// Per-provider default models + account type, read by the upload form
	// (available to suppliers too — not sensitive).
	supplierAPI.GET("/provider-defaults", handleSupplierProviderDefaults)
	// OpenAPI token + provider visibility are admin-only (further restricts
	// the group's admin-or-supplier gate to admin+).
	supplierAPI.GET("/settings", requireRole(minAdminRole), handleSupplierSettingsGet)
	supplierAPI.PUT("/settings", requireRole(minAdminRole), handleSupplierSettingsSet)
	// Lark usage report of the 账号上号 accounts — admin-only
	// (supplier_usage_report.go).
	supplierAPI.GET("/report", requireRole(minAdminRole), supplierReportLaneMain.handleSettingsGet)
	supplierAPI.PUT("/report", requireRole(minAdminRole), supplierReportLaneMain.handleSettingsSet)
	supplierAPI.POST("/report/push", requireRole(minAdminRole), supplierReportLaneMain.handlePush)
	// 账号 2: a second portal login, read-only and admin-only (see
	// supplier_account_secondary.go).
	supplier2API := supplierAPI.Group("/secondary", requireRole(minAdminRole))
	supplier2API.GET("/settings", handleSupplier2SettingsGet)
	supplier2API.PUT("/settings", handleSupplier2SettingsSet)
	supplier2API.GET("/accounts", handleSupplier2Accounts)
	supplier2API.POST("/metrics", handleSupplier2Metrics)
	supplier2API.PUT("/accounts/:id/owner", handleSupplier2OwnerSet)
	supplier2API.GET("/accounts/:id/fail-reason", handleSupplier2FailReason)
	supplier2API.GET("/report", supplier2ReportLane.handleSettingsGet)
	supplier2API.PUT("/report", supplier2ReportLane.handleSettingsSet)
	supplier2API.POST("/report/push", supplier2ReportLane.handlePush)
	// Any signed-in user reads the 账号 2 accounts assigned to them (outside
	// the admin-or-supplier group; the handlers scope by owner and hide cost
	// from non-admins).
	api.GET("/supplier-account/secondary/mine", handleSupplier2MyAccounts)
	api.POST("/supplier-account/secondary/mine/metrics", handleSupplier2MyMetrics)

	// KHub (pd-maas) proxy — key upload + provider-scoped usage. Gated to
	// supplier_02 (role=6) and admins; report-service holds ONE shared KHub
	// provider account server-side (see keyhub.go).
	keyhubAPI := api.Group("/keyhub", requireRoleOrSupplier02(minAdminRole))
	keyhubAPI.GET("/categories", handleKeyhubCategories)
	keyhubAPI.POST("/keys/import", handleKeyhubImport)
	keyhubAPI.GET("/keys", handleKeyhubKeysList)
	keyhubAPI.GET("/usage/overview", handleKeyhubUsageOverview)
	keyhubAPI.GET("/usage/logs/filter-options", handleKeyhubUsageFilterOptions)
	keyhubAPI.GET("/usage/logs", handleKeyhubUsageLogs)
	keyhubAPI.GET("/usage/logs/stat", handleKeyhubUsageLogStat)
	keyhubAPI.GET("/default-models", handleKeyhubDefaultModels)
	// KHub connection settings (base_url/username/password) are admin-only.
	keyhubAPI.GET("/settings", requireRole(minAdminRole), handleKeyhubSettingsGet)
	keyhubAPI.PUT("/settings", requireRole(minAdminRole), handleKeyhubSettingsSet)

	// 供给台 (GYNH) proxy — key upload + own account list. Gated to
	// supplier_gynh and admins; report-service holds ONE shared portal login
	// server-side (see gynh.go) and scopes rows to the uploader.
	gynhAPI := api.Group("/gynh", requireRoleOrSupplierGynh(minAdminRole))
	gynhAPI.GET("/options", handleGynhOptions)
	gynhAPI.GET("/accounts", handleGynhAccountList)
	gynhAPI.POST("/accounts", handleGynhAccountCreate)
	gynhAPI.GET("/usage", handleGynhUsage)
	gynhAPI.POST("/tier-probe", handleGynhTierProbe)
	gynhAPI.GET("/settings", requireRole(minAdminRole), handleGynhSettingsGet)
	gynhAPI.PUT("/settings", requireRole(minAdminRole), handleGynhSettingsSet)

	// mm-asl 供应商工作台 proxy — key submit, own submissions and usage. Gated
	// to supplier_mmasl and admins; report-service holds ONE shared portal
	// login server-side (see mmasl.go) and scopes rows to the uploader.
	mmaslAPI := api.Group("/mmasl", requireRoleOrSupplierMmasl(minAdminRole))
	mmaslAPI.GET("/options", handleMmaslOptions)
	mmaslAPI.GET("/proxy-options", handleMmaslProxyOptions)
	mmaslAPI.GET("/submissions", handleMmaslSubmissionList)
	mmaslAPI.POST("/submissions", handleMmaslSubmissionCreate)
	mmaslAPI.POST("/submissions/:id/sync", handleMmaslSubmissionAction("sync"))
	mmaslAPI.POST("/submissions/:id/send", handleMmaslSubmissionAction("send"))
	mmaslAPI.GET("/resources", handleMmaslResources)
	mmaslAPI.GET("/usage/bills", handleMmaslBills)
	mmaslAPI.GET("/usage/realtime", handleMmaslRealtime)
	mmaslAPI.GET("/usage/requests", handleMmaslRequests)
	mmaslAPI.GET("/settings", requireRole(minAdminRole), handleMmaslSettingsGet)
	mmaslAPI.PUT("/settings", requireRole(minAdminRole), handleMmaslSettingsSet)

	// CC Max (Claude subscription) onboarding — suppliers authorize their own
	// Claude accounts through their own socks5 and upload them to the portal's
	// claude lane (see ccmax.go). Handlers scope rows to the uploader; a
	// ccmax_manager also sees their assigned members' rows (read-only); only
	// super admins see all — plain admins have no CC Max access.
	ccmaxAPI := api.Group("/ccmax", requireRoleOrCCMaxRoles(minSuperAdminRole))
	ccmaxAPI.POST("/oauth/start", requireRoleOrSupplierCCMax(minSuperAdminRole), handleCCMaxOAuthStart)
	ccmaxAPI.POST("/oauth/submit", requireRoleOrSupplierCCMax(minSuperAdminRole), handleCCMaxSubmit)
	ccmaxAPI.GET("/options", handleCCMaxOptions)
	ccmaxAPI.GET("/accounts", handleCCMaxAccountList)
	ccmaxAPI.GET("/accounts/:id/reason", handleCCMaxAccountReason)
	ccmaxAPI.PUT("/accounts/:id/remark", handleCCMaxAccountRemark)
	// CC Max portal login + OpenAPI token are super-admin-only.
	ccmaxAPI.GET("/settings", requireRole(minSuperAdminRole), handleCCMaxSettingsGet)
	ccmaxAPI.PUT("/settings", requireRole(minSuperAdminRole), handleCCMaxSettingsSet)
	// Which supplier_ccmax users each ccmax_manager may see — super-admin-only.
	ccmaxAPI.GET("/managers", requireRole(minSuperAdminRole), handleCCMaxManagersList)
	ccmaxAPI.PUT("/managers/:id/members", requireRole(minSuperAdminRole), handleCCMaxManagerMembersSet)
	// A ccmax_manager lists / creates their own supplier_ccmax users; super
	// admins may create too, optionally assigning a manager.
	ccmaxAPI.GET("/members", handleCCMaxMembersList)
	ccmaxAPI.POST("/members", requireRoleOrCCMaxManager(minSuperAdminRole), handleCCMaxMemberCreate)
	ccmaxAPI.PUT("/members/:id/upload", requireRoleOrCCMaxManager(minSuperAdminRole), handleCCMaxMemberUploadSet)
	// Every supplier_ccmax user with their accounts' usage — super admin only.
	ccmaxAPI.GET("/users", requireRole(minSuperAdminRole), handleCCMaxUsersStats)
	// 结算: stored daily bills per settlement party, scoped like /accounts;
	// super admins mark days settled and re-pull bills.
	ccmaxAPI.GET("/settlement", handleCCMaxSettlement)
	ccmaxAPI.POST("/settlement/mark", requireRole(minSuperAdminRole), handleCCMaxSettlementMark)
	ccmaxAPI.POST("/daily/sync", requireRole(minSuperAdminRole), handleCCMaxDailySync)
	// Lark push of CC Max totals (webhook + push hours) — super-admin-only.
	ccmaxAPI.GET("/report/settings", requireRole(minSuperAdminRole), handleCCMaxReportSettingsGet)
	ccmaxAPI.PUT("/report/settings", requireRole(minSuperAdminRole), handleCCMaxReportSettingsSet)
	ccmaxAPI.POST("/report/push", requireRole(minSuperAdminRole), handleCCMaxReportPush)

	// Per-role sidebar visibility config — super admin only. GET is also
	// used by the settings page to prefill; the live Sidebar reads the same
	// data from /api/auth/config.
	api.GET("/sidebar-config", requireRole(minSuperAdminRole), handleSidebarConfigGet)
	api.PUT("/sidebar-config", requireRole(minSuperAdminRole), handleSidebarConfigSet)

	// Deployment statistics timezone — read via /api/auth/config, set here
	// by super admin only.
	api.PUT("/report-settings", requireRole(minSuperAdminRole), handleReportSettingsSet)
	// Local new-api admin token (MAIN_SERVICE_TOKEN) editable from Settings.
	api.GET("/main-service-token", requireRole(minSuperAdminRole), handleMainServiceTokenGet)
	api.PUT("/main-service-token", requireRole(minSuperAdminRole), handleMainServiceTokenSet)
	// newapi-proxy usage report (pushed by the proxy itself, see proxy_report.go).
	api.GET("/proxy-report/settings", requireRole(minSuperAdminRole), handleProxyReportSettingsGet)
	api.PUT("/proxy-report/settings", requireRole(minSuperAdminRole), handleProxyReportSettingsSet)
	api.POST("/proxy-report/push", requireRole(minSuperAdminRole), handleProxyReportPush)

	// AWS Bedrock default regions + region->prefix map — read via
	// /api/auth/config, set here by super admin only.
	api.PUT("/aws-config", requireRole(minSuperAdminRole), handleAwsConfigSet)

	adminAPI := api.Group("", requireRole(minAdminRole))
	adminAPI.GET("/report", handleReport)
	adminAPI.GET("/export/csv", handleExportCSV)
	adminAPI.GET("/export/html", handleExportHTML)
	adminAPI.POST("/config/batch-models", handleSetBatchModels)
	adminAPI.GET("/config/batch-group-limits", handleGetBatchGroupLimits)
	adminAPI.PUT("/config/batch-group-limits", handleSetBatchGroupLimits)
	adminAPI.GET("/cache-stats", handleCacheStats)
	adminAPI.GET("/errors", handleErrorList)
	adminAPI.GET("/errors/facets", handleErrorFacets)
	adminAPI.POST("/refresh", handleRefresh)
	adminAPI.GET("/refresh/status", handleRefreshStatus)
	adminAPI.GET("/notify/status", handleNotifyStatus)
	adminAPI.POST("/notify/check", handleNotifyCheck)
	adminAPI.POST("/notify/test", handleNotifyTest)
	adminAPI.POST("/notify/digest", handleNotifyDigest)
	adminAPI.GET("/notify/thresholds", handleNotifyThresholdsList)
	adminAPI.POST("/notify/thresholds", handleNotifyThresholdsSave)
	adminAPI.DELETE("/notify/thresholds", handleNotifyThresholdsDelete)
	// Per-key upstream pricing edit. Lives outside /profit/* so the All Keys
	// page can manage it even on deployments where the profit report is off.
	adminAPI.POST("/keys/pricing", handleSaveKeyPricing)
	adminAPI.POST("/keys/pricing/bulk", handleBulkSaveKeyPricing)
	adminAPI.GET("/detect/models", handleDetectModels)
	// Local model health scheduler. Admin-only: it edits the models list and
	// status of local channels, so it sits at the same tier as the other
	// channel-mutating surfaces. Rules ship disabled and in dry-run, and the
	// preview endpoint reports probe cost before an operator enables one.
	adminAPI.GET("/local-health/config", handleLocalHealthConfigGet)
	adminAPI.POST("/local-health/config", handleLocalHealthConfigSet)
	adminAPI.GET("/local-health/rules", handleLocalHealthRuleList)
	adminAPI.POST("/local-health/rules", handleLocalHealthRuleCreate)
	adminAPI.PATCH("/local-health/rules/:id", handleLocalHealthRuleUpdate)
	adminAPI.DELETE("/local-health/rules/:id", handleLocalHealthRuleDelete)
	adminAPI.GET("/local-health/rules/:id/preview", handleLocalHealthRulePreview)
	adminAPI.GET("/local-health/status", handleLocalHealthStatus)
	adminAPI.GET("/local-health/events", handleLocalHealthEvents)
	adminAPI.POST("/local-health/probe", handleLocalHealthProbeNow)
	// Log-driven model auto-cleanup (model_cleanup.go). Admin-only for the
	// same reason as local-health: it edits channels' models lists. Ships
	// disabled; the run-now endpoint executes one pass on demand.
	adminAPI.GET("/model-cleanup/config", handleModelCleanupConfigGet)
	adminAPI.POST("/model-cleanup/config", handleModelCleanupConfigSet)
	adminAPI.GET("/model-cleanup/events", handleModelCleanupEvents)
	adminAPI.GET("/model-cleanup/stats", handleModelCleanupStats)
	adminAPI.POST("/model-cleanup/run", handleModelCleanupRunNow)
	adminAPI.GET("/remote-model-cooldown/config", handleRMCConfigGet)
	adminAPI.POST("/remote-model-cooldown/config", handleRMCConfigSet)
	adminAPI.GET("/remote-model-cooldown/active", handleRMCActive)
	adminAPI.GET("/remote-model-cooldown/events", handleRMCEvents)
	adminAPI.POST("/remote-model-cooldown/run", handleRMCRunNow)
	adminAPI.POST("/remote-model-cooldown/restore", handleRMCRestore)
	// Channel priority auto-tuning (channel_priority.go). Demotes throttled
	// channels out of rotation and restores them once 429s stop. Admin-only:
	// it edits channel + ability priority.
	adminAPI.GET("/channel-priority/config", handleChanPrioConfigGet)
	adminAPI.POST("/channel-priority/config", handleChanPrioConfigSet)
	adminAPI.GET("/channel-priority/events", handleChanPrioEvents)
	adminAPI.GET("/channel-priority/status", handleChanPrioStatus)
	adminAPI.POST("/channel-priority/run", handleChanPrioRunNow)
	// Stream-failure guard (stream_guard.go): action log + manual restore.
	// Tier patrol (key_tier.go): disables OpenAI keys at or below a tier.
	adminAPI.GET("/key-tier-guard/config", handleKeyTierGuardConfigGet)
	adminAPI.POST("/key-tier-guard/config", handleKeyTierGuardConfigSet)
	adminAPI.GET("/key-tier-guard/disabled", handleKeyTierGuardDisabled)
	adminAPI.GET("/stream-guard/config", handleStreamGuardConfigGet)
	adminAPI.POST("/stream-guard/config", handleStreamGuardConfigSet)
	adminAPI.GET("/stream-guard/events", handleStreamGuardEvents)
	adminAPI.POST("/stream-guard/restore", handleStreamGuardRestore)
	adminAPI.GET("/stream-guard/remote/config", handleRemoteStreamGuardConfigGet)
	adminAPI.POST("/stream-guard/remote/config", handleRemoteStreamGuardConfigSet)
	adminAPI.GET("/stream-guard/remote/events", handleRemoteStreamGuardEvents)
	adminAPI.POST("/stream-guard/remote/restore", handleRemoteStreamGuardRestore)
	adminAPI.POST("/stream-guard/remote/run-now", handleRemoteStreamGuardRunNow)
	adminAPI.GET("/stream-guard/remote/status", handleRemoteStreamGuardStatus)
	adminAPI.GET("/ops-notify/config", handleOpsNotifyConfigGet)
	adminAPI.POST("/ops-notify/config", handleOpsNotifyConfigSet)
	adminAPI.GET("/ops-notify/messages", handleOpsNotifyMessages)
	adminAPI.POST("/ops-notify/run", handleOpsNotifyRun)
	adminAPI.POST("/ops-notify/test", handleOpsNotifyTest)
	adminAPI.POST("/ops-notify/daily-spend", handleOpsDailySpendPush)
	// Key Tester: admin+, tester (role=5), studio_operator (role=2),
	// remote_studio_operator (role=3), and project_admin (role=7). Tester
	// is scoped to Key Tester + Provider Testing (see the testingAPI group
	// below); both studio-operator flavors get Key Tester as a horizontal
	// utility for the batch-upload flow they own; project_admin owns the
	// Key Capacity + Key Tester surfaces.
	api.POST("/keys/test", func(c *gin.Context) {
		roleAny, _ := c.Get("role")
		role, _ := roleAny.(int)
		if role >= minAdminRole || role == minTesterRole || role == minStudioOperatorRole || role == minRemoteStudioOperatorRole || role == minProjectAdminRole {
			c.Next()
			return
		}
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		c.Abort()
	}, handleTestKeys)
	// Admin (role >= 50) gets the full user-list + create + delete +
	// disable/enable + password-reset surface. Each handler enforces the
	// anti-escalation guard (callerCanManage / callerRole > body.Role) so
	// admin can only touch users strictly below their own tier.
	// Editing role and studio still requires super admin — a tier change
	// is the one operation admin can't do without letting them promote a
	// puppet account to their own level.
	adminAPI.GET("/users", handleUsersList)
	adminAPI.POST("/users", handleUserCreate)
	adminAPI.POST("/users/:id/reset-password", handleUserResetPassword)
	adminAPI.POST("/users/:id/disable", handleUserDisable)
	adminAPI.POST("/users/:id/enable", handleUserEnable)
	adminAPI.DELETE("/users/:id", handleUserDelete)

	// PATCH (role/studio changes) + Profit stay super-admin-only.
	superAPI := api.Group("", requireRole(minSuperAdminRole))
	// Supplier-billing connectors (service-to-service via X-API-Key).
	superAPI.GET("/billing/remote-tag-usage", handleBillingRemoteTagUsage)
	superAPI.GET("/billing/ccmax-usage", handleBillingCCMaxUsage)
	superAPI.PATCH("/users/:id", handleUserUpdate)
	// 腾讯一站 · 月对账 (tencent_statement.go), super admin only.
	registerTencentRoutes(api)

	// Remote New-API inspector. Admin (supplier tier) can view profiles
	// and drive every channel-level operation (fetch, edit, pool upload,
	// bulk pricing, snapshots, etc.); only super admin creates / edits /
	// deletes profile rows since those carry credentials.
	// The profile list handler strips host / user_id / has_token when the
	// caller isn't super_admin so URL and remote user_id never reach the
	// admin UI.
	// Remote studio operator (role=3) shares these paths with admin+ but
	// through a shared middleware — the handlers themselves force
	// tag=user.studio and honour the (profile, studio) accept policy so
	// operators can only touch their own studio's queue rows.
	remoteOperatorAPI := api.Group("", requireRoleOrRemoteStudioOperator(minAdminRole))
	remoteOperatorAPI.GET("/remote-newapi/profiles", handleRemoteProfileList)
	remoteOperatorAPI.POST("/remote-newapi/pending", handlePendingKeyEnqueue)
	remoteOperatorAPI.GET("/remote-newapi/pending", handlePendingKeyList)
	remoteOperatorAPI.DELETE("/remote-newapi/pending/:id", handlePendingKeyDelete)
	// Vertex AI channel creation. Bypasses the pending queue — Vertex
	// carries region + settings which the pending schema doesn't have,
	// and Vertex batches are small enough that one synchronous POST per
	// SA JSON is fine. Studio operators land here through the same
	// role gate as the pending endpoints; handleVertexChannelCreate
	// re-enforces the studio-lock invariants internally.
	remoteOperatorAPI.POST("/remote-newapi/vertex/create", handleVertexChannelCreate)
	// Azure OpenAI channel creation. Bypasses the pending queue for the
	// same reason as Vertex: Azure carries base_url (resource endpoint)
	// and api version (channels.other) which the pending schema doesn't
	// have. Same role gate + studio-lock invariants as Vertex.
	remoteOperatorAPI.POST("/remote-newapi/azure/create", handleAzureChannelCreate)
	// AWS Bedrock channel creation. Bypasses the pending queue for the same
	// reason as Vertex/Azure: AWS carries a per-batch region (baked into
	// channel.key + model_mapping) plus settings (aws_key_type) which the
	// pending schema doesn't have. Same role gate + studio-lock invariants.
	remoteOperatorAPI.POST("/remote-newapi/aws/create", handleAwsChannelCreate)

	// Local pool: KeyCapacity 'Pool 上 Key' tab + studio operator's
	// /pool-upload slim page. Admin+ (Key Capacity) and studio_operator
	// (Pool Upload) both hit these; require admin or the horizontal
	// operator role. Previous wiring was accidentally at
	// minSuperAdminRole which 403'd role=50 admins.
	localPoolAPI := api.Group("", requireRoleOrStudioOperator(minAdminRole))
	localPoolAPI.POST("/local-pool/enqueue", handleLocalPoolEnqueue)
	localPoolAPI.GET("/local-pool/queue", handleLocalPoolList)
	localPoolAPI.GET("/local-pool/allowed-types", handleLocalPoolAllowedTypes)
	localPoolAPI.DELETE("/local-pool/pending/:id", handleLocalPoolDelete)
	// Pool config is read by any admin (they need to see the current
	// throttle so the queue view + RPM readout make sense) but only
	// super admin can change it — this is a system-wide setting and the
	// admin tier (role=50) shouldn't be able to widen the drip.
	adminAPI.GET("/local-pool/config", handleLocalPoolConfigGet)
	superAPI.POST("/local-pool/config", handleLocalPoolConfigSet)
	adminAPI.GET("/local-pool/rpm", handleLocalRPM)

	// Profile mutations remain super_admin only — the write path touches
	// credentials (host + access_token) that admin must never see or
	// change. Everything else on the Remote Channels surface is admin+.
	superAPI.POST("/remote-newapi/profiles", handleRemoteProfileCreate)
	superAPI.PATCH("/remote-newapi/profiles/:id", handleRemoteProfileUpdate)
	superAPI.DELETE("/remote-newapi/profiles/:id", handleRemoteProfileDelete)
	// Scheduling lanes carry a proxy + access token, so they sit at the
	// same level as editing a profile's proxy.
	superAPI.GET("/scheduling/remote-lanes", handleRemoteLanesList)
	superAPI.POST("/scheduling/remote-lanes", handleRemoteLaneUpdate)
	superAPI.POST("/scheduling/remote-lanes/test", handleRemoteLaneTest)
	// Per-profile visibility allowlist. GET lists current allowlist +
	// available role=3 users; PUT replaces the allowlist. Empty list =
	// visible to all remote_studio_operator users (default). Admin+ is
	// enough here — allowlist edits don't leak credentials, and the
	// same tier already owns the profile list surface.
	adminAPI.GET("/remote-newapi/profiles/:id/visibility", handleProfileVisibilityList)
	adminAPI.PUT("/remote-newapi/profiles/:id/visibility", handleProfileVisibilitySet)
	// Sync stored credentials into LOCAL channels. Admin+ only (this group).
	// syncable lists every remote_channel_credential with its resolved target
	// and synced state; local-sync creates the local channel(s).
	adminAPI.GET("/remote-newapi/local-sync/syncable", handleLocalSyncList)
	adminAPI.POST("/remote-newapi/local-sync", handleLocalSyncCreate)
	// Local → remote sync: push a local (studio-uploaded) channel up to a
	// remote profile. Admin+ drives the sync; the usage view is mounted on the
	// base api group below so studio operators can read their own remote burn.
	adminAPI.GET("/local-remote-sync/syncable", handleLocalToRemoteSyncable)
	adminAPI.POST("/local-remote-sync", handleLocalToRemoteSyncCreate)
	adminAPI.POST("/remote-newapi/channels", handleRemoteFetchChannels)
	adminAPI.GET("/remote-newapi/channels/:id", handleRemoteChannelGet)
	adminAPI.POST("/remote-newapi/channels/create", handleRemoteChannelCreate)
	adminAPI.PATCH("/remote-newapi/channels", handleRemoteChannelUpdate)
	adminAPI.PATCH("/remote-newapi/channels/meta/bulk", handleRemoteMetaBulkUpdate)
	adminAPI.POST("/remote-newapi/channels/downstream/bulk", handleRemoteDownstreamBulk)
	adminAPI.GET("/remote-newapi/downstream-daily", handleRemoteDownstreamDailyList)
	adminAPI.POST("/remote-newapi/downstream-daily", handleRemoteDownstreamDailyUpsert)
	adminAPI.DELETE("/remote-newapi/downstream-daily", handleRemoteDownstreamDailyDelete)
	adminAPI.GET("/remote-newapi/stat/summary", handleRemoteStatSummary)
	adminAPI.DELETE("/remote-newapi/channels/:id", handleRemoteChannelDelete)
	adminAPI.POST("/remote-newapi/channels/test", handleRemoteTestKey)
	adminAPI.POST("/remote-newapi/channels/last-hour", handleRemoteChannelLastHour)
	adminAPI.POST("/remote-newapi/channels/errors", handleRemoteChannelErrors)
	adminAPI.POST("/remote-newapi/channels/counts", handleRemoteChannelCounts)
	adminAPI.GET("/remote-newapi/profiles/:id/error-summary", handleRemoteProfileErrorSummary)
	adminAPI.GET("/remote-newapi/snapshots", handleRemoteSnapshotHistory)
	// Cached channel list: also readable by remote_studio_operator so the
	// slim page can render the existing channels list. Backend doesn't
	// need scope filtering here because the mirror table already reflects
	// what's live on the profile — no key material.
	remoteOperatorAPI.GET("/remote-newapi/channels/cached", handleRemoteCachedChannels)
	// Manual "pull now" — same fetch+upsert the 15-min snapshot cron does,
	// on demand. Studio operators still only see their own channels via
	// the caller filter in handleRemoteCachedChannels; this endpoint just
	// refreshes what the filter reads from.
	remoteOperatorAPI.POST("/remote-newapi/channels/refresh", handleRemoteChannelsRefresh)
	// Per-channel usage over an arbitrary time range. Studio operators
	// are server-side scoped to their own channels (tag + uploaded_by),
	// so a caller can't peek into other studios by passing arbitrary
	// channel_ids. Admin+ callers see the full profile.
	remoteOperatorAPI.POST("/remote-newapi/channels/usage-range", handleRemoteChannelUsageRange)
	// Server-side channel test (like new-api's 测试): proxies the remote's
	// GET /api/channel/test/:id via the profile token. Studio operators are
	// scoped to their own channels inside the handler.
	remoteOperatorAPI.POST("/remote-newapi/channels/test-remote", handleRemoteChannelTest)
	// Studio-scoped channel delete: operators can delete channels they
	// uploaded (scoped inside the handler); admin+ can delete any on the profile.
	remoteOperatorAPI.POST("/remote-newapi/channels/delete", handleRemoteChannelDeleteOperator)
	// Studio-scoped channel edit: operators edit a safe subset (name/status/
	// group + quota_usd/note) of channels they own.
	remoteOperatorAPI.POST("/remote-newapi/channels/update", handleRemoteChannelUpdateOperator)
	// Azure region detection: decrypts the channel's locally-stored key and
	// probes Azure regional endpoints to find which region it belongs to.
	// Scoped to the caller's channels inside the handler (Azure only).
	remoteOperatorAPI.POST("/remote-newapi/channels/detect-region", handleRemoteChannelDetectRegion)
	// Auto-disable-on-quota: global on/off + tick interval. Admin+ can
	// toggle because this only takes down channels operators have
	// explicitly opted in (per-channel auto_disable=TRUE flag on
	// remote_channel_meta); credentials aren't touched.
	adminAPI.GET("/remote-newapi/auto-disable/config", handleRemoteAutoDisableConfigGet)
	adminAPI.POST("/remote-newapi/auto-disable/config", handleRemoteAutoDisableConfigSet)
	// Per-(profile, studio) accept/reject flag for studio-operator key
	// uploads. Admin can flip these because they're operational (which
	// studios upload to which pool) rather than credential-adjacent.
	adminAPI.GET("/remote-newapi/studio-policy", handleStudioPolicyList)
	adminAPI.POST("/remote-newapi/studio-policy", handleStudioPolicyUpsert)

	// Provider Testing: super_admin or tester role.
	testingAPI := api.Group("", requireRoleOrTester(minSuperAdminRole))
	testingAPI.GET("/testing/projects", handleTestingProjectsList)
	testingAPI.POST("/testing/projects", handleTestingProjectCreate)
	testingAPI.GET("/testing/projects/:id", handleTestingProjectGet)
	testingAPI.PATCH("/testing/projects/:id", handleTestingProjectUpdate)
	testingAPI.DELETE("/testing/projects/:id", handleTestingProjectDelete)
	testingAPI.GET("/testing/projects/:id/runs", handleTestingRunList)
	testingAPI.POST("/testing/projects/:id/runs", handleTestingRunStart)
	testingAPI.GET("/testing/runs/:id", handleTestingRunDetail)
	testingAPI.GET("/testing/runs/:id/status", handleTestingRunStatus)
	testingAPI.GET("/testing/runs/:id/file", handleTestingRunFile)
	testingAPI.POST("/testing/runs/:id/regrade", handleTestingRunRegrade)
	testingAPI.POST("/testing/runs/:id/cancel", handleTestingRunCancel)
	testingAPI.DELETE("/testing/runs/:id", handleTestingRunDelete)

	// Profit reporting — only mount when the feature is enabled.
	if profitEnabled {
		superAPI.GET("/profit/downstream/pricing", handleListDownstreamPricing)
		superAPI.POST("/profit/downstream/pricing", handleSaveDownstreamPricing)
		superAPI.DELETE("/profit/downstream/pricing/:group", handleDeleteDownstreamPricing)
		superAPI.GET("/profit/downstream/daily", handleListDownstreamDaily)
		superAPI.POST("/profit/downstream/daily", handleSaveDownstreamDaily)
		superAPI.DELETE("/profit/downstream/daily", handleDeleteDownstreamDaily)
		superAPI.GET("/profit/fx", handleListFXRate)
		superAPI.POST("/profit/fx", handleSaveFXRate)
		superAPI.POST("/profit/fx/default", handleSaveDefaultFXRate)
		superAPI.DELETE("/profit/fx/:date", handleDeleteFXRate)
		superAPI.GET("/profit/daily", handleProfitDaily)
		superAPI.GET("/profit/tencent-remote", handleTencentRemoteSettingsGet)
		superAPI.PUT("/profit/tencent-remote", handleTencentRemoteSettingsSet)
		superAPI.POST("/profit/pipi/sync", handleSyncPipi)
		superAPI.GET("/profit/pipi/status", handlePipiStatus)
	}

	// V2: /api/v2/* and /v2/* live alongside V1. V1 routes and pages
	// remain untouched — V2 is opt-in per client.
	registerV2Routes(r)
	registerV2Frontend(r)

	// V3 ("NewApi Dash"): a new front-end skin served at /v3/*. Reuses the
	// existing V1 /api/* endpoints, so no new routes — only the static SPA.
	registerV3Frontend(r)

	// Keep the supplier-portal WEB tokens warm (账号上号 + CC Max logins). Each
	// idles until its username / password are configured.
	supplierWeb.startRefresher()
	ccmaxWeb.startRefresher()
	startCCMaxReportLoop()
	startSupplierReportLoops()
	startTencentStatementPushLoop()
	startTencentSourceCacheLoop()

	// SPA — serve for all non-API routes
	r.NoRoute(spaHandler())

	log.Printf("Report service listening on :%s", port)
	// Strip REPORT_BASE_PATH at the HTTP layer, BEFORE Gin's router runs, so
	// the router matches the un-prefixed path (a gin middleware would run
	// after route matching — too late to reroute /dashboard/api/* to the
	// /api/* handler). Empty prefix → serve the engine directly.
	handler := basePathStripper(r)
	if err := http.ListenAndServe(":"+port, handler); err != nil {
		log.Fatalf("Failed to start server: %v", err)
	}
}

// basePathStripper wraps the Gin engine so requests under reportBasePath
// (e.g. "/dashboard/api/x", "/dashboard/assets/y") are rewritten to root
// ("/api/x", "/assets/y") before routing. No-op when reportBasePath is empty.
func basePathStripper(next http.Handler) http.Handler {
	if reportBasePath == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		p := req.URL.Path
		if p == reportBasePath {
			req.URL.Path = "/"
		} else if strings.HasPrefix(p, reportBasePath+"/") {
			req.URL.Path = strings.TrimPrefix(p, reportBasePath)
		}
		next.ServeHTTP(w, req)
	})
}
