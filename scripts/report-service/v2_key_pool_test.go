package main

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKeyPoolUploadFieldValidation(t *testing.T) {
	quota := func(v float64) *float64 { return &v }
	cases := []struct {
		name    string
		body    uploadKeysBody
		wantErr string
	}{
		{name: "all fields valid", body: uploadKeysBody{NamePrefix: "promi10-a_1.x", Group: "default,vip", Models: " claude-sonnet-5-5 , anthropic/claude-opus-5-5@v1:latest+x ", Keys: []uploadKeyItem{{QuotaUSD: quota(10000)}}}},
		{name: "empty optional fields", body: uploadKeysBody{Keys: []uploadKeyItem{{}}}},
		{name: "quota negative", body: uploadKeysBody{Keys: []uploadKeyItem{{QuotaUSD: quota(-5)}}}, wantErr: "quota_usd"},
		{name: "quota zero", body: uploadKeysBody{Keys: []uploadKeyItem{{QuotaUSD: quota(0)}}}, wantErr: "quota_usd"},
		{name: "quota above max", body: uploadKeysBody{Keys: []uploadKeyItem{{QuotaUSD: quota(99999999)}}}, wantErr: "quota_usd"},
		{name: "quota NaN", body: uploadKeysBody{Keys: []uploadKeyItem{{QuotaUSD: quota(math.NaN())}}}, wantErr: "quota_usd"},
		{name: "quota Inf", body: uploadKeysBody{Keys: []uploadKeyItem{{QuotaUSD: quota(math.Inf(1))}}}, wantErr: "quota_usd"},
		{name: "name_prefix sql injection", body: uploadKeysBody{NamePrefix: "x'; DROP TABLE rs_key_pool;--"}, wantErr: "name_prefix"},
		{name: "name_prefix path traversal", body: uploadKeysBody{NamePrefix: "../../../admin-api"}, wantErr: "name_prefix"},
		{name: "name_prefix query string", body: uploadKeysBody{NamePrefix: "x?y=1"}, wantErr: "name_prefix"},
		{name: "name_prefix too long", body: uploadKeysBody{NamePrefix: strings.Repeat("a", 300)}, wantErr: "name_prefix"},
		{name: "group sql injection", body: uploadKeysBody{Group: "default' OR '1'='1"}, wantErr: "group"},
		{name: "group empty segment", body: uploadKeysBody{Group: "default,,vip"}, wantErr: "group"},
		{name: "group segment too long", body: uploadKeysBody{Group: strings.Repeat("g", 65)}, wantErr: "group"},
		{name: "group too long", body: uploadKeysBody{Group: strings.Repeat("g,", 64) + "g"}, wantErr: "group"},
		{name: "models url", body: uploadKeysBody{Models: "https://evil.example/x"}, wantErr: "models"},
		{name: "models path traversal", body: uploadKeysBody{Models: "../../etc/passwd"}, wantErr: "models"},
		{name: "models format verbs", body: uploadKeysBody{Models: "%s%n%d"}, wantErr: "models"},
		{name: "models newline", body: uploadKeysBody{Models: "a\nb"}, wantErr: "models"},
		{name: "models emoji", body: uploadKeysBody{Models: "claude-🙂"}, wantErr: "models"},
		{name: "models empty segment", body: uploadKeysBody{Models: "a, ,b"}, wantErr: "models"},
		{name: "models too long", body: uploadKeysBody{Models: strings.Repeat("a", 16889)}, wantErr: "models"},
		{name: "models too many", body: uploadKeysBody{Models: strings.Repeat("m,", 200) + "m"}, wantErr: "models"},
		{name: "model name too long", body: uploadKeysBody{Models: strings.Repeat("m", 129)}, wantErr: "models"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			err := normalizeKeyPoolUpload(&body)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid "+tc.wantErr)
		})
	}

	body := uploadKeysBody{NamePrefix: " p ", Group: " vip ", Models: " a , b "}
	require.NoError(t, normalizeKeyPoolUpload(&body))
	assert.Equal(t, uploadKeysBody{NamePrefix: "p", Group: "vip", Models: "a,b"}, body)
}

func TestKeyPoolKeyProblem(t *testing.T) {
	cases := map[string]string{
		"sk-ant-valid-key":        "",
		"":                        "empty key",
		"short":                   "key length must be 8-4096",
		strings.Repeat("k", 4097): "key length must be 8-4096",
		"sk-ant key":              "key contains whitespace or control characters",
		"sk-ant\x00key":           "key contains whitespace or control characters",
	}
	for raw, want := range cases {
		assert.Equal(t, want, keyPoolKeyProblem(raw), "%q", raw)
	}
}

// keyPoolTestCaller is the identity the stub auth middleware installs.
type keyPoolTestCaller struct {
	uid    int64
	role   int
	studio string
	admin  bool
}

func keyPoolTestRouter(caller *keyPoolTestCaller) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		perms := []Permission{
			{Action: ActionKeysPoolUpload, Scope: ScopeOwnStudio},
			{Action: ActionKeysNewapiUploadDir, Scope: ScopeOwnStudio},
		}
		if caller.admin {
			perms = append(perms, Permission{Action: ActionKeysPoolUpload, Scope: ScopeAnyStudio})
		}
		ctx := &v2Context{UserID: caller.uid, Studio: caller.studio, Permissions: perms, permSet: map[string]bool{}}
		for _, p := range perms {
			ctx.permSet[p.String()] = true
		}
		c.Set("user_id", caller.uid)
		c.Set("role", caller.role)
		c.Set("studio", caller.studio)
		c.Set("v2", ctx)
	})
	r.POST("/api/v2/keys/pool", v2HandleKeyPoolUpload)
	return r
}

func TestV2KeyPoolUploadDirectNewapi(t *testing.T) {
	tencentTestDB(t)
	for _, ddl := range v2SchemaStatements {
		_, err := db.Exec(ddl)
		require.NoError(t, err, "%.80s", ddl)
	}
	for _, ddl := range []string{
		`CREATE TABLE remote_studio_policy (profile_id BIGINT NOT NULL, studio TEXT NOT NULL, accepting_keys BOOL NOT NULL DEFAULT true,
		   updated_at BIGINT NOT NULL, PRIMARY KEY (profile_id, studio))`,
		`CREATE TABLE remote_profile_visibility (profile_id BIGINT NOT NULL, user_id BIGINT NOT NULL, created_at BIGINT NOT NULL,
		   PRIMARY KEY (profile_id, user_id))`,
		`CREATE TABLE remote_pending_key (id BIGSERIAL PRIMARY KEY, profile_id BIGINT NOT NULL, key_hash TEXT NOT NULL, key_encrypted TEXT NOT NULL,
		   quota_usd DOUBLE PRECISION NOT NULL DEFAULT 0, note TEXT NOT NULL DEFAULT '', name_prefix TEXT NOT NULL DEFAULT '',
		   group_name TEXT NOT NULL DEFAULT 'default', tag TEXT NOT NULL DEFAULT '', models TEXT NOT NULL DEFAULT '',
		   priority BIGINT NOT NULL DEFAULT 0, pool_size INT NOT NULL DEFAULT 0, status TEXT NOT NULL DEFAULT 'pending',
		   attempts INT NOT NULL DEFAULT 0, created_at BIGINT NOT NULL, updated_at BIGINT NOT NULL,
		   uploaded_by BIGINT NOT NULL DEFAULT 0, UNIQUE (profile_id, key_hash))`,
		// 1: no policy row; 2: accepting=false; 3: accepting=true; 4: accepting=true but allowlisted to user 1 only.
		`INSERT INTO remote_newapi_profile (id, name) VALUES (1, 'no-policy'), (2, 'closed'), (3, 'open'), (4, 'allowlisted')`,
		`INSERT INTO remote_studio_policy (profile_id, studio, accepting_keys, updated_at) VALUES
		   (2, 'Promi10', false, 0), (3, 'Promi10', true, 0), (4, 'Promi10', true, 0)`,
		`INSERT INTO remote_profile_visibility (profile_id, user_id, created_at) VALUES (4, 1, 0)`,
	} {
		_, err := db.Exec(ddl)
		require.NoError(t, err)
	}

	studioOp := &keyPoolTestCaller{uid: 229, role: minStudioOperatorRole, studio: "Promi10"}
	remoteOp := &keyPoolTestCaller{uid: 230, role: minRemoteStudioOperatorRole, studio: "Promi10"}
	admin := &keyPoolTestCaller{uid: 7, role: minSuperAdminRole - 1, studio: "Promi10", admin: true}

	cases := []struct {
		name      string
		caller    *keyPoolTestCaller
		profileID int64
		override  map[string]any
		wantCode  int
		wantErr   string
	}{
		{name: "missing profile", caller: studioOp, profileID: 999, wantCode: http.StatusBadRequest, wantErr: "target profile not found"},
		{name: "admin missing profile", caller: admin, profileID: 999, wantCode: http.StatusBadRequest, wantErr: "target profile not found"},
		{name: "no policy row", caller: studioOp, profileID: 1, wantCode: http.StatusForbidden, wantErr: "not accepting"},
		{name: "accepting false", caller: studioOp, profileID: 2, wantCode: http.StatusForbidden, wantErr: "not accepting"},
		{name: "not on visibility allowlist", caller: remoteOp, profileID: 4, wantCode: http.StatusForbidden, wantErr: "not visible"},
		{name: "invalid name_prefix", caller: studioOp, profileID: 3, override: map[string]any{"name_prefix": "../../../admin-api"}, wantCode: http.StatusBadRequest, wantErr: "invalid name_prefix"},
		{name: "invalid group", caller: studioOp, profileID: 3, override: map[string]any{"group": "a' OR 1=1--"}, wantCode: http.StatusBadRequest, wantErr: "invalid group"},
		{name: "invalid models", caller: studioOp, profileID: 3, override: map[string]any{"models": "http://x/y"}, wantCode: http.StatusBadRequest, wantErr: "invalid models"},
		{name: "invalid quota", caller: studioOp, profileID: 3, override: map[string]any{"quota_usd": -5}, wantCode: http.StatusBadRequest, wantErr: "invalid quota_usd"},
		{name: "accepting true", caller: studioOp, profileID: 3, wantCode: http.StatusOK},
		{name: "admin without policy row", caller: admin, profileID: 1, wantCode: http.StatusOK},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := "sk-ant-test-key-" + strings.Repeat("x", i+1)
			item := map[string]any{"key": key, "quota_usd": 10}
			body := map[string]any{
				"key_type": KeyTypeRegular, "target_mode": TargetModeDirectNewapi, "target_profile_id": tc.profileID,
				"models": "claude-sonnet-5-5", "group": "default", "name_prefix": "promi10",
			}
			for k, v := range tc.override {
				if k == "quota_usd" {
					item[k] = v
					continue
				}
				body[k] = v
			}
			body["keys"] = []any{item, map[string]any{"key": "bad key"}}
			raw, err := json.Marshal(body)
			require.NoError(t, err)

			w := httptest.NewRecorder()
			keyPoolTestRouter(tc.caller).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v2/keys/pool", bytes.NewReader(raw)))
			require.Equal(t, tc.wantCode, w.Code, w.Body.String())

			var pending int
			require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM remote_pending_key WHERE key_hash=$1`, hashKey(key)).Scan(&pending))
			if tc.wantCode != http.StatusOK {
				assert.Contains(t, w.Body.String(), tc.wantErr)
				assert.Zero(t, pending)
				return
			}

			var resp struct {
				Results []uploadResult `json:"results"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Len(t, resp.Results, 2)
			assert.Equal(t, PoolStatusPending, resp.Results[0].Status)
			assert.Equal(t, "error", resp.Results[1].Status, "invalid key fails only its own row")

			var uploadedBy, profileID int64
			require.NoError(t, db.QueryRow(
				`SELECT uploaded_by, profile_id FROM remote_pending_key WHERE key_hash=$1`, hashKey(key),
			).Scan(&uploadedBy, &profileID))
			assert.Equal(t, tc.caller.uid, uploadedBy)
			assert.Equal(t, tc.profileID, profileID)
		})
	}
}

// V1 paths keep the open-by-default policy; only the V2 strict check denies
// a missing row.
func TestV2KeyPoolStudioPolicyDefaults(t *testing.T) {
	tencentTestDB(t)
	_, err := db.Exec(`CREATE TABLE remote_studio_policy (profile_id BIGINT NOT NULL, studio TEXT NOT NULL, accepting_keys BOOL NOT NULL DEFAULT true,
	   updated_at BIGINT NOT NULL, PRIMARY KEY (profile_id, studio))`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO remote_studio_policy VALUES (2, 's', false, 0), (3, 's', true, 0)`)
	require.NoError(t, err)

	for _, tc := range []struct {
		profileID      int64
		v1, v2Explicit bool
	}{
		{profileID: 1, v1: true, v2Explicit: false},
		{profileID: 2, v1: false, v2Explicit: false},
		{profileID: 3, v1: true, v2Explicit: true},
	} {
		v1, err := studioAccepting(tc.profileID, "s")
		require.NoError(t, err)
		v2, err := studioExplicitlyAccepting(tc.profileID, "s")
		require.NoError(t, err)
		assert.Equal(t, tc.v1, v1, "studioAccepting profile %d", tc.profileID)
		assert.Equal(t, tc.v2Explicit, v2, "studioExplicitlyAccepting profile %d", tc.profileID)
	}
}
