package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Only pairs with enough streams and a failure rate at or above the threshold
// are acted on, and a model failing on most of its channels is left alone
// because stripping it would take the model offline.
func TestStreamGuardVerdict(t *testing.T) {
	cases := []struct {
		name  string
		pairs []streamGuardPair
		want  []int64
	}{
		{"healthy", []streamGuardPair{{1, "m", 100, 1}}, nil},
		{"too few streams", []streamGuardPair{{1, "m", 9, 9}}, nil},
		{"too few failures", []streamGuardPair{{1, "m", 10, 2}}, nil},
		{"dying key", []streamGuardPair{{1, "m", 40, 10}, {2, "m", 40, 0}, {3, "m", 40, 0}}, []int64{1}},
		{"exactly at threshold", []streamGuardPair{{1, "m", 30, 3}}, []int64{1}},
		{"small dying key", []streamGuardPair{{1, "m", 10, 4}}, []int64{1}},
		{"two of many channels", []streamGuardPair{{1, "m", 40, 10}, {2, "m", 40, 10}, {3, "m", 40, 0}, {4, "m", 40, 0}, {5, "m", 40, 0}, {6, "m", 40, 0}}, []int64{1, 2}},
		{"upstream-wide", []streamGuardPair{{1, "m", 40, 10}, {2, "m", 40, 10}, {3, "m", 40, 10}, {4, "m", 40, 0}}, nil},
	}
	for _, tc := range cases {
		var got []int64
		for _, p := range streamGuardVerdict(streamGuardDefaults, tc.pairs) {
			got = append(got, p.channelID)
		}
		assert.ElementsMatch(t, tc.want, got, tc.name)
	}
}

// The cooldown doubles per repeat up to the cap, and is never shorter than the
// window (else the failures that caused it would re-strip the model at once).
func TestStreamGuardCooldown(t *testing.T) {
	cfg := streamGuardDefaults.clamp()
	for repeats, want := range []int64{1800, 3600, 7200, 14400, 14400} {
		assert.Equal(t, want, streamGuardCooldown(cfg, repeats), "repeats=%d", repeats)
	}

	short := streamGuardConfig{WindowSec: 900, CooldownSec: 60, CooldownMaxSec: 30}.clamp()
	assert.Equal(t, 900, short.CooldownSec)
	assert.Equal(t, 900, short.CooldownMaxSec)
}

// Remote /api/log/ rows are counted per (channel, model): only streams, the
// channel id from either field name, and a failure only when
// other.stream_status.response_status is "failed".
func TestRemoteStreamGuardAggregate(t *testing.T) {
	failed := `{"stream_status":{"status":"error","response_status":"failed"}}`
	completed := `{"stream_status":{"status":"ok","response_status":"completed"}}`
	items := []remoteStreamLogItem{
		{Channel: 7, ModelName: "gpt-6", IsStream: true, Other: failed},
		{Channel: 7, ModelName: "gpt-6", IsStream: true, Other: completed},
		{ChannelID: 7, ModelName: "gpt-6", IsStream: true, Other: failed},
		// Errored stream without a response.failed ending: a stream, not a failure.
		{Channel: 7, ModelName: "gpt-6", IsStream: true, Other: `{"stream_status":{"status":"error","end_reason":"timeout"}}`},
		{Channel: 7, ModelName: "gpt-6", IsStream: false, Other: failed},
		{Channel: 7, ModelName: "gpt-6-mini", IsStream: true, Other: `not json`},
		{Channel: 3, ModelName: "gpt-6", IsStream: true, Other: failed},
		{Channel: 0, ModelName: "gpt-6", IsStream: true, Other: failed},
		{Channel: 3, ModelName: "", IsStream: true, Other: failed},
	}
	assert.Equal(t, []streamGuardPair{
		{3, "gpt-6", 1, 1},
		{7, "gpt-6", 4, 2},
		{7, "gpt-6-mini", 1, 0},
	}, aggregateRemoteStreamLogs(items))
}

// A model never comes off a channel's last slot, nor below min_keep other
// serving channels.
func TestRemoteStreamGuardStrip(t *testing.T) {
	cases := []struct {
		name          string
		models        string
		others        int
		minKeep       int
		wantRemaining string
		wantSkip      bool
	}{
		{"strips", "gpt-6, gpt-6-mini", 1, 1, "gpt-6-mini", false},
		{"only model", "gpt-6", 5, 1, "", true},
		{"below min_keep", "gpt-6,gpt-6-mini", 1, 2, "", true},
		{"min_keep 0 allows a lone server", "gpt-6,gpt-6-mini", 0, 0, "gpt-6-mini", false},
		{"no substring match", "gpt-6,gpt-6-mini", 1, 1, "gpt-6-mini", false},
	}
	for _, tc := range cases {
		remaining, skip := remoteStreamGuardStrip(tc.models, "gpt-6", tc.others, tc.minKeep)
		assert.Equal(t, tc.wantRemaining, remaining, tc.name)
		assert.Equal(t, tc.wantSkip, skip != "", tc.name)
	}
}

// The remote guard shares the local cooldown math: doubling per repeat in
// 24h, capped at cooldown_max_sec, never shorter than the window. Profile ids
// are deduplicated and non-positive ones dropped.
func TestRemoteStreamGuardCooldown(t *testing.T) {
	cfg := remoteStreamGuardConfig{WindowSec: 600, CooldownSec: 600, CooldownMaxSec: 2000,
		ProfileIDs: []int64{6, 0, 6, -1, 1}}.clamp()
	assert.Equal(t, []int64{6, 1}, cfg.ProfileIDs)
	for repeats, want := range []int64{600, 1200, 2000, 2000} {
		assert.Equal(t, want, streamGuardCooldown(cfg.verdictConfig(), repeats), "repeats=%d", repeats)
	}

	short := remoteStreamGuardConfig{WindowSec: 900, CooldownSec: 60, CooldownMaxSec: 30}.clamp()
	assert.Equal(t, 900, short.CooldownSec)
	assert.Equal(t, 900, short.CooldownMaxSec)

	defaults := remoteStreamGuardDefaults.clamp()
	assert.Empty(t, defaults.ProfileIDs)
	assert.True(t, defaults.DryRun)
}

// One remote tick against a stub new-api: the failing (channel, model) comes
// off the channel through GET + PUT (priority untouched), the seller profile is
// skipped, a second tick does not strip again, and once the cooldown is due
// the model goes back on.
func TestRemoteStreamGuardTick(t *testing.T) {
	tencentTestDB(t)
	isLeaderFlag.Store(true)
	t.Cleanup(func() { isLeaderFlag.Store(false) })
	for _, ddl := range []string{
		`ALTER TABLE remote_channel_current ADD COLUMN status INT NOT NULL DEFAULT 1`,
		`ALTER TABLE remote_channel_current ADD COLUMN "group" TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE rs_remote_model_cooldown (profile_id BIGINT, channel_id BIGINT, model TEXT, state TEXT)`,
		// Same as main.go, run twice: startup applies it on every boot.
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
		`CREATE TABLE IF NOT EXISTS rs_remote_stream_guard_event (id BIGSERIAL PRIMARY KEY)`,
		`CREATE INDEX IF NOT EXISTS idx_remote_stream_guard_open ON rs_remote_stream_guard_event(profile_id, channel_id, model, restored_at)`,
		`CREATE INDEX IF NOT EXISTS idx_remote_stream_guard_open ON rs_remote_stream_guard_event(profile_id, channel_id, model, restored_at)`,
	} {
		_, err := db.Exec(ddl)
		require.NoError(t, err)
	}

	var mu sync.Mutex
	models := "gpt-6,gpt-6-mini"
	var puts []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		reply := func(data any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
		}
		switch {
		case r.URL.Path == "/api/log/":
			assert.Equal(t, "2", r.URL.Query().Get("type"))
			var items []map[string]any
			for ch, failed := range map[int]int{10: 6, 11: 0, 12: 0} {
				for i := range 12 {
					status := "completed"
					if i < failed {
						status = "failed"
					}
					items = append(items, map[string]any{"channel": ch, "model_name": "gpt-6", "is_stream": true,
						"other": fmt.Sprintf(`{"stream_status":{"response_status":%q}}`, status)})
				}
			}
			reply(map[string]any{"items": items, "total": len(items)})
		case r.Method == http.MethodGet && r.URL.Path == "/api/channel/10":
			reply(map[string]any{"id": 10, "name": "c10", "models": models, "group": "default", "status": 1, "priority": 5})
		case r.Method == http.MethodPut && r.URL.Path == "/api/channel/":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			puts = append(puts, body)
			models = body["models"].(string)
			reply(nil)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	enc, err := encryptRemoteToken("tok")
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO remote_newapi_profile (id, name, host, user_id, access_token_enc, proxy, api_mode)
		VALUES (1, 'admin', $1, 1, $2, '', 'admin'), (2, 'seller', 'http://127.0.0.1:1', 1, $2, 'http://127.0.0.1:2', 'seller')`,
		srv.URL, enc)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO remote_channel_current (profile_id, remote_channel_id, name, models, status, "group")
		VALUES (1, 10, 'c10', 'gpt-6,gpt-6-mini', 1, 'default'), (1, 11, 'c11', 'gpt-6', 1, 'default'), (1, 12, 'c12', 'gpt-6', 1, 'default')`)
	require.NoError(t, err)

	cfg := remoteStreamGuardConfig{Enabled: true, ProfileIDs: []int64{1, 2}, MinKeep: 2, MinStreams: 10, MinFailed: 3,
		MinFailRatePct: 10, WideSharePct: 50, WideMinChans: 3, CooldownSec: 1800, CooldownMaxSec: 7200}.clamp()
	statuses := runRemoteStreamGuardTick(context.Background(), cfg, true)
	require.Len(t, statuses, 2)
	assert.Equal(t, 1, statuses[0].Stripped, "%+v", statuses[0])
	assert.Equal(t, 36, statuses[0].Streams)
	assert.Equal(t, 6, statuses[0].Failed)
	assert.Contains(t, statuses[1].Skipped, "seller")
	require.Len(t, puts, 1)
	assert.Equal(t, "gpt-6-mini", puts[0]["models"])
	assert.NotContains(t, puts[0], "status")
	assert.EqualValues(t, 5, puts[0]["priority"], "priority is never changed")
	var mirror string
	require.NoError(t, db.QueryRow(`SELECT models FROM remote_channel_current WHERE profile_id = 1 AND remote_channel_id = 10`).Scan(&mirror))
	assert.Equal(t, "gpt-6-mini", mirror)
	var cooldown int64
	require.NoError(t, db.QueryRow(`SELECT cooldown_until - created_at FROM rs_remote_stream_guard_event WHERE channel_id = 10`).Scan(&cooldown))
	assert.EqualValues(t, 1800, cooldown)

	// Still cooling: the same failures do not strip again.
	runRemoteStreamGuardTick(context.Background(), cfg, true)
	assert.Len(t, puts, 1)

	// Due: restored even with the guard switched off.
	_, err = db.Exec(`UPDATE rs_remote_stream_guard_event SET cooldown_until = 0`)
	require.NoError(t, err)
	runRemoteStreamGuardTick(context.Background(), cfg, false)
	require.Len(t, puts, 2)
	assert.Equal(t, "gpt-6-mini,gpt-6", puts[1]["models"])
	var restoredAt int64
	require.NoError(t, db.QueryRow(`SELECT restored_at FROM rs_remote_stream_guard_event WHERE channel_id = 10`).Scan(&restoredAt))
	assert.Positive(t, restoredAt)

	// With min_keep above the other serving channels nothing is stripped.
	_, err = db.Exec(`UPDATE rs_remote_stream_guard_event SET created_at = 0`)
	require.NoError(t, err)
	cfg.MinKeep = 3
	statuses = runRemoteStreamGuardTick(context.Background(), cfg, true)
	assert.Zero(t, statuses[0].Stripped)
	assert.Len(t, puts, 2)
	assert.True(t, strings.Contains(strings.Join(statuses[0].Notes, ";"), "min_keep 3"), "%v", statuses[0].Notes)

	// Status: proxy configured per profile, seller marked skipped.
	_, err = db.Exec(`INSERT INTO report_config (key, value, updated_at) VALUES ($1, $2, 0)`, cfgRemoteStreamGuard, `{"profile_ids":[1,2]}`)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	handleRemoteStreamGuardStatus(c)
	require.Equal(t, http.StatusOK, w.Code)
	var got struct {
		Profiles []struct {
			ProfileID       int64                           `json:"profile_id"`
			ProxyConfigured bool                            `json:"proxy_configured"`
			SellerSkipped   bool                            `json:"seller_skipped"`
			Lane            string                          `json:"lane"`
			Guarded         bool                            `json:"guarded"`
			LastRun         *remoteStreamGuardProfileStatus `json:"last_run"`
		} `json:"profiles"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Len(t, got.Profiles, 2)
	assert.False(t, got.Profiles[0].ProxyConfigured)
	assert.False(t, got.Profiles[0].SellerSkipped)
	assert.True(t, got.Profiles[1].ProxyConfigured)
	assert.True(t, got.Profiles[1].SellerSkipped)
	assert.Equal(t, "main", got.Profiles[1].Lane)
	assert.True(t, got.Profiles[1].Guarded)
	require.NotNil(t, got.Profiles[1].LastRun)
	assert.Contains(t, got.Profiles[1].LastRun.Skipped, "seller")
}
