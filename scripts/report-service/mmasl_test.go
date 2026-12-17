package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// supplier_mmasl (13) is a horizontal role: it passes the mmasl gate only,
// admins pass both, every other role is refused; authMiddleware also keeps
// tier 13 off every API outside /api/mmasl/* and who-am-I.
func TestMmaslGates(t *testing.T) {
	gin.SetMode(gin.TestMode)
	status := func(gate gin.HandlerFunc, role int) int {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		c.Set("role", role)
		gate(c)
		if !c.IsAborted() {
			return http.StatusOK
		}
		return w.Code
	}
	cases := []struct {
		name      string
		role      int
		adminGate int
		mmaslGate int
	}{
		{"supplier_mmasl", normalizeRole(minSupplierMmaslRole), http.StatusForbidden, http.StatusOK},
		{"main-service admin", normalizeRole(10), http.StatusOK, http.StatusOK},
		{"admin", minAdminRole, http.StatusOK, http.StatusOK},
		{"super admin", minSuperAdminRole, http.StatusOK, http.StatusOK},
		{"supplier_gynh", minSupplierGynhRole, http.StatusForbidden, http.StatusForbidden},
		{"tencent_viewer", minTencentViewerRole, http.StatusForbidden, http.StatusForbidden},
		{"supplier_02", minSupplierRole02, http.StatusForbidden, http.StatusForbidden},
		{"user", minUserRole, http.StatusForbidden, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.adminGate, status(requireRole(minAdminRole), tc.role))
			assert.Equal(t, tc.mmaslGate, status(requireRoleOrSupplierMmasl(minAdminRole), tc.role))
		})
	}

	assert.True(t, isValidRoleTier(minSupplierMmaslRole))
	assert.Equal(t, RoleSupplierMmasl, builtinRoleNameForLegacy(minSupplierMmaslRole))
	assert.Equal(t, LevelSupplierMmasl, legacyLevelForRole(minSupplierMmaslRole))
	assert.Equal(t, minSupplierMmaslRole, legacyV1RoleForLevel(LevelSupplierMmasl))
	assert.True(t, IsAllowedActionScope(ActionMmaslManage, ScopeOwnStudio))

	for path, allowed := range map[string]bool{
		"/api/mmasl/submissions":  true,
		"/api/mmasl/usage/bills":  true,
		"/api/auth/me":            true,
		"/api/v2/me":              true,
		"/api/mmasl":              false,
		"/api/mmaslx/submissions": false,
		"/api/gynh/accounts":      false,
		"/api/allkeys/data":       false,
	} {
		assert.Equal(t, allowed, mmaslSupplierAllowed(path), path)
	}
}

// A definite portal rejection reaches the page as 422 with the portal's code
// and daily quota (the page needs both to pick a new id); an unknown result
// (5xx, or 401 after the re-login) is a 502.
func TestMmaslPortalErrorRelay(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name     string
		status   int
		body     string
		want     int
		wantBody map[string]any
	}{
		{"daily limit", 429, `{"error":"今日额度已用完","code":"daily_limit_exceeded","daily_quota":{"limit":5,"used":5,"remaining":0}}`,
			http.StatusUnprocessableEntity, map[string]any{"error": "今日额度已用完", "code": "daily_limit_exceeded", "portal_status": float64(429),
				"daily_quota": map[string]any{"limit": float64(5), "used": float64(5), "remaining": float64(0)}}},
		{"conflict", 409, `{"error":"提交单冲突","code":"submission_conflict"}`,
			http.StatusUnprocessableEntity, map[string]any{"error": "提交单冲突", "code": "submission_conflict", "portal_status": float64(409)}},
		{"portal down", 502, `<html>bad gateway</html>`,
			http.StatusBadGateway, map[string]any{"error": "<html>bad gateway</html>", "portal_status": float64(502)}},
		{"session lost", 401, `{"error":"请重新登录"}`,
			http.StatusBadGateway, map[string]any{"error": "请重新登录", "portal_status": float64(401)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			writeMmaslPortalError(c, tc.status, []byte(tc.body))
			assert.Equal(t, tc.want, w.Code)
			var got map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
			assert.Equal(t, tc.wantBody, got)
		})
	}
}

// Usage rows are kept only for the receipt accounts of the caller's own
// submissions; admins keep every row, tagged with its uploader.
func TestMmaslOwnershipFilter(t *testing.T) {
	list := []map[string]any{
		{"id": "a1", "resources": []any{map[string]any{"id": "101"}, map[string]any{"id": "102"}}},
		{"id": "b1", "resources": []any{map[string]any{"id": "201"}}},
		{"id": "x1", "resources": []any{map[string]any{"id": "301"}}},
	}
	rows := func() []map[string]any {
		return []map[string]any{
			{"internal_account_id": "101", "cost": 1.5},
			{"internal_account_id": float64(102), "cost": "2.25"},
			{"internal_account_id": "201", "cost": 10.0},
			{"internal_account_id": "301", "cost": 100.0},
		}
	}

	alice := mmaslOwnership{submissions: map[string]string{"a1": "alice"}, accounts: map[string]string{}}
	alice.addAccounts(list)
	assert.Equal(t, map[string]string{"101": "alice", "102": "alice"}, alice.accounts)
	kept, total := filterMmaslAccountRows(alice, rows(), "cost")
	require.Len(t, kept, 2)
	assert.InDelta(t, 3.75, total, 1e-9)
	assert.NotContains(t, kept[0], "uploader")
	_, visible := alice.visibleSubmission("b1")
	assert.False(t, visible)
	_, visible = alice.visibleAccount("")
	assert.False(t, visible)

	admin := mmaslOwnership{isAdmin: true, submissions: map[string]string{"a1": "alice", "b1": "bob"}, accounts: map[string]string{}}
	admin.addAccounts(list)
	kept, total = filterMmaslAccountRows(admin, rows(), "cost")
	require.Len(t, kept, 4)
	assert.InDelta(t, 113.75, total, 1e-9)
	assert.Equal(t, []any{"alice", "alice", "bob", ""}, []any{kept[0]["uploader"], kept[1]["uploader"], kept[2]["uploader"], kept[3]["uploader"]})
}

// End to end against a fake portal and a real database: the shared login is
// reused and renewed on 401, submissions are claimed per uploader, and lists
// and usage are scoped to the caller.
func TestMmaslProxyScoping(t *testing.T) {
	tencentTestDB(t)
	for range 2 { // the DDL must be re-runnable at every start
		for _, ddl := range v2SchemaStatements {
			if strings.Contains(ddl, "rs_mmasl_submission") {
				_, err := db.Exec(ddl)
				require.NoError(t, err)
			}
		}
	}
	_, err := db.Exec(`INSERT INTO rs_auth_user (id, username, role) VALUES (1, 'alice', 13), (2, 'bob', 13), (3, 'root', 50)`)
	require.NoError(t, err)

	const (
		aliceID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		bobID   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	var logins atomic.Int32
	var session atomic.Value
	session.Store("s1")
	var lastBillsQuery atomic.Value
	portal := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/login" {
			var lg map[string]string
			_ = json.NewDecoder(r.Body).Decode(&lg)
			if lg["username"] != "mm-asl" || lg["password"] != "test-pass" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":"账号或密码错误"}`)
				return
			}
			logins.Add(1)
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: session.Load().(string)})
			_, _ = io.WriteString(w, `{"username":"mm-asl"}`)
			return
		}
		if ck, err := r.Cookie("sid"); err != nil || ck.Value != session.Load().(string) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"请重新登录"}`)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /api/submissions":
			var sub map[string]any
			_ = json.NewDecoder(r.Body).Decode(&sub)
			if sub["models"] == "quota-full" {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":"今日额度已用完","code":"daily_limit_exceeded","daily_quota":{"limit":1,"used":1,"remaining":0}}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": sub["id"], "status": "pending", "api_key_preview": "sk-a...wxyz", "provider": sub["provider"]})
		case "GET /api/submissions":
			_, _ = io.WriteString(w, `{"mode":"review","daily_quota":{"limit":10,"used":2,"remaining":8},"list":[
				{"id":"`+aliceID+`","status":"sent","platform_id":"9001","resources":[{"id":"101"}],"message":"ok"},
				{"id":"`+bobID+`","status":"sent","platform_id":"9002","resources":[{"id":"201"}]},
				{"id":"cccccccccccccccccccccccccccccccc","status":"sent","resources":[{"id":"301"}]}]}`)
		case "GET /api/resources":
			_, _ = io.WriteString(w, `[{"id":"101","alias":"a"},{"id":"201","alias":"b"},{"id":"301","alias":"c"}]`)
		case "GET /api/bills":
			lastBillsQuery.Store(r.URL.RawQuery)
			_, _ = io.WriteString(w, `{"by_account":[{"internal_account_id":"101","cost":1.25},{"internal_account_id":"201","cost":7}],
				"list":[{"internal_account_id":"101","ds_text":"2026-12-16","model_name":"gpt","cost":1.25},{"internal_account_id":"201","cost":7}],"total":8.25}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"not found"}`)
		}
	}))
	defer portal.Close()

	for key, value := range map[string]string{cfgMmaslBaseURL: portal.URL, cfgMmaslUsername: "mm-asl", cfgMmaslPassword: "test-pass"} {
		require.NoError(t, supplierConfigSet(key, value))
	}
	forceMmaslRelogin()
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM report_config WHERE key IN ($1, $2, $3)`, cfgMmaslBaseURL, cfgMmaslUsername, cfgMmaslPassword)
		forceMmaslRelogin()
	})

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		uid := map[string]int64{"alice": 1, "bob": 2, "root": 3}[c.GetHeader("X-Test-User")]
		c.Set("user_id", uid)
		c.Set("role", map[int64]int{1: minSupplierMmaslRole, 2: minSupplierMmaslRole, 3: minAdminRole}[uid])
	})
	g := r.Group("/api/mmasl", requireRoleOrSupplierMmasl(minAdminRole))
	g.GET("/submissions", handleMmaslSubmissionList)
	g.POST("/submissions", handleMmaslSubmissionCreate)
	g.POST("/submissions/:id/sync", handleMmaslSubmissionAction("sync"))
	g.GET("/resources", handleMmaslResources)
	g.GET("/usage/bills", handleMmaslBills)
	g.GET("/settings", requireRole(minAdminRole), handleMmaslSettingsGet)
	call := func(user, method, path, body string) (int, map[string]any) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Test-User", user)
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	submit := func(id, models string) string {
		return `{"id":"` + id + `","provider":"openrouter","models":["` + models + `"],"api_key":"sk-abcdefghijwxyz","tpm":10000000,"rpm":"5000","discount":59}`
	}

	st, out := call("alice", http.MethodPost, "/api/mmasl/submissions", submit(aliceID, "gpt"))
	require.Equal(t, http.StatusOK, st, out)
	assert.Equal(t, "pending", out["status"])
	st, _ = call("bob", http.MethodPost, "/api/mmasl/submissions", submit(bobID, "gpt"))
	require.Equal(t, http.StatusOK, st)
	// Another user cannot take over alice's id; alice may retry it.
	st, out = call("bob", http.MethodPost, "/api/mmasl/submissions", submit(aliceID, "gpt"))
	assert.Equal(t, http.StatusConflict, st)
	assert.Equal(t, "submission_conflict", out["code"])
	st, _ = call("alice", http.MethodPost, "/api/mmasl/submissions", submit(aliceID, "gpt"))
	assert.Equal(t, http.StatusOK, st)
	// A definite rejection releases the claim and relays code + quota.
	st, out = call("alice", http.MethodPost, "/api/mmasl/submissions", submit(strings.Repeat("d", 32), "quota-full"))
	assert.Equal(t, http.StatusUnprocessableEntity, st)
	assert.Equal(t, "daily_limit_exceeded", out["code"])
	assert.NotNil(t, out["daily_quota"])
	var n int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM rs_mmasl_submission`).Scan(&n))
	assert.Equal(t, 2, n)
	var hint string
	require.NoError(t, db.QueryRow(`SELECT key_hint FROM rs_mmasl_submission WHERE portal_submission_id=$1`, aliceID).Scan(&hint))
	assert.Equal(t, "sk-a...wxyz", hint)
	assert.Equal(t, int32(1), logins.Load())

	// The portal drops the session: one re-login, the call still succeeds.
	session.Store("s2")
	st, out = call("alice", http.MethodGet, "/api/mmasl/submissions", "")
	require.Equal(t, http.StatusOK, st, out)
	assert.Equal(t, int32(2), logins.Load())
	list := out["list"].([]any)
	require.Len(t, list, 1)
	assert.Equal(t, aliceID, list[0].(map[string]any)["id"])
	assert.NotContains(t, list[0], "uploader")
	var status, platformID string
	require.NoError(t, db.QueryRow(`SELECT status, platform_id FROM rs_mmasl_submission WHERE portal_submission_id=$1`, aliceID).Scan(&status, &platformID))
	assert.Equal(t, []string{"sent", "9001"}, []string{status, platformID})

	st, out = call("root", http.MethodGet, "/api/mmasl/submissions", "")
	require.Equal(t, http.StatusOK, st)
	uploaders := map[string]any{}
	for _, e := range out["list"].([]any) {
		uploaders[e.(map[string]any)["id"].(string)] = e.(map[string]any)["uploader"]
	}
	assert.Equal(t, map[string]any{aliceID: "alice", bobID: "bob", "cccccccccccccccccccccccccccccccc": ""}, uploaders)

	st, out = call("alice", http.MethodGet, "/api/mmasl/resources", "")
	require.Equal(t, http.StatusOK, st)
	assert.Equal(t, []any{map[string]any{"id": "101", "alias": "a"}}, out["resources"])

	st, out = call("alice", http.MethodGet, "/api/mmasl/usage/bills?start=2026-12-01&end=2026-12-16", "")
	require.Equal(t, http.StatusOK, st)
	assert.Len(t, out["by_account"], 1)
	assert.Len(t, out["list"], 1)
	assert.InDelta(t, 1.25, out["total"], 1e-9)
	st, _ = call("alice", http.MethodGet, "/api/mmasl/usage/bills?start=2026-12-01&end=2026-12-16&account_id=201", "")
	assert.Equal(t, http.StatusForbidden, st)
	st, _ = call("alice", http.MethodGet, "/api/mmasl/usage/bills?start=2026-12-01&end=2026-12-16&account_id=101", "")
	assert.Equal(t, http.StatusOK, st)
	assert.Equal(t, "account_id=101&end=2026-12-16&id_type=internal&start=2026-12-01", lastBillsQuery.Load())
	st, out = call("root", http.MethodGet, "/api/mmasl/usage/bills?start=2026-12-01&end=2026-12-16", "")
	require.Equal(t, http.StatusOK, st)
	assert.InDelta(t, 8.25, out["total"], 1e-9)

	st, _ = call("alice", http.MethodPost, "/api/mmasl/submissions/"+bobID+"/sync", "")
	assert.Equal(t, http.StatusNotFound, st)
	st, _ = call("alice", http.MethodGet, "/api/mmasl/settings", "")
	assert.Equal(t, http.StatusForbidden, st)
	st, out = call("root", http.MethodGet, "/api/mmasl/settings", "")
	require.Equal(t, http.StatusOK, st)
	assert.Equal(t, map[string]any{"base_url": portal.URL, "username": "mm-asl", "password_set": true, "configured": true}, out)
}
