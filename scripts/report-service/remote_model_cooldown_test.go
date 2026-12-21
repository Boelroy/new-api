package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRateLimit(t *testing.T) {
	cases := []struct {
		name string
		msg  string
		ok   bool
		want rateLimitInfo
	}{
		{
			name: "TPM with seconds retry",
			msg:  "status_code=429, Rate limit reached for gpt-6-astra in organization org-ed0Lf9qBb7pMj3bZu1Wd14wI on tokens per min (TPM): Limit 1000000, Used 992591, Requested 33004. Please try again in 1.535s. Visit https://platform.openai.com/account/rate-limits to learn more.",
			ok:   true,
			want: rateLimitInfo{Model: "gpt-6-astra", Unit: "TPM", Window: time.Minute, Limit: 1000000, Used: 992591, Requested: 33004, RetryAfter: 1535 * time.Millisecond},
		},
		{
			name: "TPM with millisecond retry",
			msg:  "Rate limit reached for gpt-6-astra in organization org-X on tokens per min (TPM): Limit 1000000, Used 1000000, Requested 748. Please try again in 44ms. Visit https://platform.openai.com/account/rate-limits to learn more.",
			ok:   true,
			want: rateLimitInfo{Model: "gpt-6-astra", Unit: "TPM", Window: time.Minute, Limit: 1000000, Used: 1000000, Requested: 748, RetryAfter: 44 * time.Millisecond},
		},
		{
			name: "RPM without retry hint",
			msg:  "Rate limit reached for gpt-6.1-sol in organization org-X on requests per min (RPM): Limit 500, Used 500, Requested 1.",
			ok:   true,
			want: rateLimitInfo{Model: "gpt-6.1-sol", Unit: "RPM", Window: time.Minute, Limit: 500, Used: 500, Requested: 1},
		},
		{
			name: "per-day limit with compound retry",
			msg:  "Rate limit reached for gpt-image-2 in organization org-X on tokens per day (TPD): Limit 90000, Used 89000, Requested 2000. Please try again in 1h6m40s.",
			ok:   true,
			want: rateLimitInfo{Model: "gpt-image-2", Unit: "TPD", Window: 24 * time.Hour, Limit: 90000, Used: 89000, Requested: 2000, RetryAfter: time.Hour + 6*time.Minute + 40*time.Second},
		},
		{
			name: "unit derived when parenthesis missing",
			msg:  "Rate limit reached for gpt-6-astra in organization org-X on tokens per min: Limit 10, Used 10, Requested 5.",
			ok:   true,
			want: rateLimitInfo{Model: "gpt-6-astra", Unit: "TPM", Window: time.Minute, Limit: 10, Used: 10, Requested: 5},
		},
		{
			name: "bedrock throttling has no limit details",
			msg:  "status_code=429, InvokeModelWithResponseStream: operation error Bedrock Runtime: InvokeModelWithResponseStream, exceeded maximum number of attempts, 1, https response error StatusCode: 429, RequestID: 32b3b7b6-51eb-4996-a3c3-f5e5db502c91, ThrottlingException: Too many requests, please wait before trying again.",
			ok:   true,
			want: rateLimitInfo{Unit: "Bedrock throttling", Window: time.Minute},
		},
		{name: "request too large is not a rate limit", msg: "status_code=429, Request too large for gpt-6-astra in organization org-X on tokens per min (TPM): Limit 1000000, Requested 1200000."},
		{name: "no credits", msg: "status_code=429, You have no credits remaining. Add credits to continue using the API."},
		{name: "terminated", msg: "status_code=429, Your access was terminated due to violation of our policies."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseRateLimit(tc.msg)
			require.Equal(t, tc.ok, ok)
			if tc.ok {
				assert.Equal(t, tc.want, got)
			}
		})
	}
}

func TestRateLimitCooldown(t *testing.T) {
	minCD, maxCD := time.Minute, 15*time.Minute
	tpm := rateLimitInfo{Unit: "TPM", Window: time.Minute, Limit: 1000000, Used: 1000000, Requested: 30000, RetryAfter: 1800 * time.Millisecond}
	cases := []struct {
		name  string
		info  rateLimitInfo
		trips int
		minCD time.Duration
		want  time.Duration
	}{
		// 30k over a 1M/min limit drains in 1.8s on top of the 60s window.
		{name: "first trip is window plus overflow drain", info: tpm, trips: 1, minCD: minCD, want: 61800 * time.Millisecond},
		{name: "second trip doubles", info: tpm, trips: 2, minCD: minCD, want: 123600 * time.Millisecond},
		{name: "escalation is capped", info: tpm, trips: 10, minCD: minCD, want: maxCD},
		{name: "min cooldown floor wins", info: tpm, trips: 1, minCD: 5 * time.Minute, want: 5 * time.Minute},
		{name: "unparsed message falls back to one window", info: rateLimitInfo{}, trips: 1, minCD: 30 * time.Second, want: time.Minute},
		{
			name:  "long retry-after beats the window",
			info:  rateLimitInfo{Window: time.Minute, Limit: 100, Used: 100, Requested: 1, RetryAfter: 3 * time.Minute},
			trips: 1, minCD: minCD, want: 3 * time.Minute,
		},
		{
			name:  "per-day limit waits at least an hour and may exceed max cooldown",
			info:  rateLimitInfo{Window: 24 * time.Hour, Limit: 90000, Used: 90000, Requested: 10, RetryAfter: 20 * time.Minute},
			trips: 1, minCD: minCD, want: time.Hour,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, rateLimitCooldown(tc.info, tc.trips, tc.minCD, maxCD))
		})
	}
}

func TestNextTrips(t *testing.T) {
	const now, escalate = int64(10_000), 1800
	assert.Equal(t, 1, nextTrips(0, 0, now, escalate), "first trip ever")
	assert.Equal(t, 3, nextTrips(2, now-600, now, escalate), "re-trip inside the escalate window")
	assert.Equal(t, 1, nextTrips(4, now-3600, now, escalate), "streak resets after the window")
	assert.Equal(t, 1, nextTrips(4, now-10, now, 0), "escalation disabled")
}

func TestRemoteAPIPath(t *testing.T) {
	cases := []struct {
		mode, path, want string
		unsupported      bool
	}{
		{mode: remoteAPIModeAdmin, path: "/api/channel/search", want: "/api/channel/search"},
		{mode: remoteAPIModeAdmin, path: "/api/log/stat", want: "/api/log/stat"},
		{mode: remoteAPIModeSeller, path: "/api/channel/", want: "/api/seller/channel/"},
		{mode: remoteAPIModeSeller, path: "/api/channel/42", want: "/api/seller/channel/42"},
		{mode: remoteAPIModeSeller, path: "/api/channel/test/42", want: "/api/seller/channel/test/42"},
		{mode: remoteAPIModeSeller, path: "/api/channel/42/status", want: "/api/seller/channel/42/status"},
		{mode: remoteAPIModeSeller, path: "/api/channel/search", unsupported: true},
		{mode: remoteAPIModeSeller, path: "/api/log/", unsupported: true},
		{mode: remoteAPIModeSeller, path: "/api/log/stat", unsupported: true},
		{mode: remoteAPIModeVendor, path: "/api/channel/", want: "/api/vendor/channel/"},
		{mode: remoteAPIModeVendor, path: "/api/channel/42", want: "/api/vendor/channel/42"},
		{mode: remoteAPIModeVendor, path: "/api/channel/test/42", want: "/api/vendor/channel/test/42"},
		{mode: remoteAPIModeVendor, path: "/api/channel/search", unsupported: true},
		{mode: remoteAPIModeVendor, path: "/api/log/stat", want: "/api/log/stat"},
	}
	for _, tc := range cases {
		got, err := remoteAPIPath(tc.mode, tc.path)
		if tc.unsupported {
			require.ErrorIs(t, err, errRemoteSellerUnsupported, tc.path)
			continue
		}
		require.NoError(t, err, tc.path)
		assert.Equal(t, tc.want, got)
	}
}

// The scheduling lane: a marked context takes the profile's sched_proxy and
// sched_token / sched_user_id, each falling back to the main lane on its own;
// an unmarked call keeps the main lane; a sched_token without a user id fails
// before any request. The lanes API never returns the token in clear.
func TestRemoteSchedLane(t *testing.T) {
	tencentTestDB(t)
	gin.SetMode(gin.TestMode)

	var mu sync.Mutex
	var gotAuth, gotUser string
	var remoteHits atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remoteHits.Add(1)
		mu.Lock()
		gotAuth, gotUser = r.Header.Get("Authorization"), r.Header.Get("New-Api-User")
		mu.Unlock()
		_, _ = w.Write([]byte(`{"success":true,"data":{"items":[]}}`))
	}))
	t.Cleanup(remote.Close)
	// Plain forward proxy that counts what it carries.
	countingProxy := func(hits *atomic.Int32) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			out, err := http.NewRequest(r.Method, r.URL.String(), r.Body)
			require.NoError(t, err)
			out.Header = r.Header.Clone()
			resp, err := http.DefaultTransport.RoundTrip(out)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	var mainHits, schedHits atomic.Int32
	mainProxy, schedProxy := countingProxy(&mainHits), countingProxy(&schedHits)

	mainEnc, err := encryptRemoteToken("main-token")
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO remote_newapi_profile (id, name, host, user_id, access_token_enc, proxy, api_mode)
		VALUES (1, 'aaaasl', $1, 1, $2, $3, 'admin')`, remote.URL, mainEnc, mainProxy.URL)
	require.NoError(t, err)

	post := func(handler gin.HandlerFunc, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
		c.Request.Header.Set("Content-Type", "application/json")
		handler(c)
		return w
	}
	assert.Equal(t, http.StatusBadRequest, post(handleRemoteLaneUpdate, `{"profile_id":1,"sched_token":"sched-secret-9876"}`).Code,
		"a token without its user id is refused")
	assert.Equal(t, http.StatusBadRequest, post(handleRemoteLaneUpdate, `{"profile_id":1,"sched_proxy":"ftp://x:1"}`).Code)

	w := post(handleRemoteLaneUpdate, `{"profile_id":1,"sched_token":"sched-secret-9876","sched_user_id":7,"sched_proxy":"`+schedProxy.URL+`","test":true}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.NotContains(t, w.Body.String(), "sched-secret")
	var saved struct {
		Lane map[string]any `json:"lane"`
		Test map[string]any `json:"test"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &saved))
	assert.Equal(t, true, saved.Test["ok"], saved.Test)
	assert.Equal(t, "sched", saved.Lane["lane"])
	assert.Equal(t, "9876", saved.Lane["sched_token_last4"])
	assert.Equal(t, "sched-secret-9876", gotAuth)
	assert.Equal(t, "7", gotUser)

	lw := httptest.NewRecorder()
	lc, _ := gin.CreateTestContext(lw)
	lc.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	handleRemoteLanesList(lc)
	require.Equal(t, http.StatusOK, lw.Code)
	assert.NotContains(t, lw.Body.String(), "sched-secret")
	assert.Contains(t, lw.Body.String(), `"sched_token_last4":"9876"`)

	cases := []struct {
		name             string
		marked           bool
		proxy, token     string
		userID           int64
		wantErr          bool
		wantProxy        string // "main" | "sched" | "" (no request)
		wantAuth, wantID string
	}{
		{"unmarked ignores the lane", false, schedProxy.URL, "sched-secret-9876", 7, false, "main", "main-token", "1"},
		{"full lane", true, schedProxy.URL, "sched-secret-9876", 7, false, "sched", "sched-secret-9876", "7"},
		{"proxy only", true, schedProxy.URL, "", 0, false, "sched", "main-token", "1"},
		{"token only", true, "", "sched-secret-9876", 7, false, "main", "sched-secret-9876", "7"},
		{"empty lane", true, "", "", 7, false, "main", "main-token", "1"},
		{"token without user id", true, schedProxy.URL, "sched-secret-9876", 0, true, "", "", ""},
	}
	for _, tc := range cases {
		enc, err := encryptRemoteToken(tc.token)
		require.NoError(t, err)
		_, err = db.Exec(`UPDATE remote_newapi_profile SET sched_proxy=$1, sched_token=$2, sched_user_id=$3 WHERE id=1`,
			tc.proxy, enc, tc.userID)
		require.NoError(t, err)
		mainHits.Store(0)
		schedHits.Store(0)
		remoteHits.Store(0)
		gotAuth, gotUser = "", ""
		ctx := context.Background()
		if tc.marked {
			ctx = withRemoteSchedLane(ctx)
		}
		_, err = remoteDoJSON(ctx, http.MethodGet, remote.URL, "/api/channel/", "main-token", 1, nil, nil)
		if tc.wantErr {
			assert.ErrorIs(t, err, errRemoteSchedLaneNoUser, tc.name)
			assert.Zero(t, remoteHits.Load()+mainHits.Load()+schedHits.Load(), tc.name)
			continue
		}
		require.NoError(t, err, tc.name)
		assert.Equal(t, int32(1), remoteHits.Load(), tc.name)
		assert.Equal(t, tc.wantProxy == "main", mainHits.Load() == 1, tc.name)
		assert.Equal(t, tc.wantProxy == "sched", schedHits.Load() == 1, tc.name)
		assert.Equal(t, tc.wantAuth, gotAuth, tc.name)
		assert.Equal(t, tc.wantID, gotUser, tc.name)
	}
}
