package main

// Stream-failure guard for remote new-api profiles.
//
// The remote twin of stream_guard.go: a leader-only loop pulls each guarded
// profile's recent consume logs (GET /api/log/?type=2, paged and capped),
// keeps the streams, and counts those whose other.stream_status.
// response_status is "failed" per (channel, model). streamGuardVerdict picks
// the pairs to act on with the same thresholds and upstream-wide exemption as
// the local guard.
//
// The only action is a timed strip: the model is removed from the remote
// channel (GET + remotePutChannel, the local mirror patched to match) and put
// back once cooldown_until passes. The remote's priorities are never touched.
// A model is not stripped when it is the channel's only model, nor when fewer
// than min_keep other enabled channels in its groups still serve it. Repeat
// hits on the same (profile, channel, model) within 24h double the cooldown
// up to cooldown_max_sec.
//
// Every remote call goes through remoteDoJSON on the profile's scheduling
// lane (its sched_proxy / sched_token when set, else the main ones). An empty profile list acts on nothing, so the guard
// does no harm right after a deploy. Seller-mode profiles have no /api/log and
// are skipped. Each strip is recorded in rs_remote_stream_guard_event, and due
// cooldowns are restored even while the guard is switched off.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

type remoteStreamGuardConfig struct {
	Enabled        bool    `json:"enabled"`
	DryRun         bool    `json:"dry_run"`
	ProfileIDs     []int64 `json:"profile_ids"`
	TickSec        int     `json:"tick_sec"`
	WindowSec      int     `json:"window_sec"`
	MinStreams     int     `json:"min_streams"`
	MinFailed      int     `json:"min_failed"`
	MinFailRatePct int     `json:"min_fail_rate_pct"`
	WideSharePct   int     `json:"wide_share_pct"`
	WideMinChans   int     `json:"wide_min_chans"`
	CooldownSec    int     `json:"cooldown_sec"`
	CooldownMaxSec int     `json:"cooldown_max_sec"`
	// MinKeep is how many other enabled channels in the channel's groups must
	// still serve the model for it to be stripped.
	MinKeep    int `json:"min_keep"`
	MaxActions int `json:"max_actions"`
	// MaxPages caps the /api/log/ pages read per profile per tick
	// (remoteStreamGuardPageSize rows each) so a busy remote is not hammered.
	MaxPages int `json:"max_pages"`
}

const (
	cfgRemoteStreamGuard       = "stream_guard_remote_config"
	cfgRemoteStreamGuardStatus = "stream_guard_remote_status"
	remoteStreamGuardPageSize  = 100
)

var remoteStreamGuardDefaults = remoteStreamGuardConfig{
	Enabled: true, DryRun: true, ProfileIDs: []int64{},
	TickSec: 120, WindowSec: 600,
	MinStreams: 10, MinFailed: 3, MinFailRatePct: 10,
	WideSharePct: 50, WideMinChans: 3,
	CooldownSec: 1800, CooldownMaxSec: 4 * 3600,
	MinKeep: 1, MaxActions: 20, MaxPages: 20,
}

func (c remoteStreamGuardConfig) clamp() remoteStreamGuardConfig {
	c.TickSec = clampInt(c.TickSec, 30, 3600)
	c.WindowSec = clampInt(c.WindowSec, 60, 6*3600)
	c.MinStreams = clampInt(c.MinStreams, 1, 100000)
	c.MinFailed = clampInt(c.MinFailed, 1, 100000)
	c.MinFailRatePct = clampInt(c.MinFailRatePct, 1, 100)
	c.WideSharePct = clampInt(c.WideSharePct, 1, 100)
	c.WideMinChans = clampInt(c.WideMinChans, 1, 1000)
	c.CooldownSec = clampInt(c.CooldownSec, max(60, c.WindowSec), 7*86400)
	c.CooldownMaxSec = clampInt(c.CooldownMaxSec, c.CooldownSec, 7*86400)
	c.MinKeep = clampInt(c.MinKeep, 0, 100)
	c.MaxActions = clampInt(c.MaxActions, 1, 500)
	c.MaxPages = clampInt(c.MaxPages, 1, 100)
	ids := make([]int64, 0, len(c.ProfileIDs))
	for _, id := range c.ProfileIDs {
		if id > 0 && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	c.ProfileIDs = ids
	return c
}

// verdictConfig maps the shared thresholds onto the local config type so
// streamGuardVerdict and streamGuardCooldown are reused as they are.
func (c remoteStreamGuardConfig) verdictConfig() streamGuardConfig {
	return streamGuardConfig{
		WindowSec: c.WindowSec, MinStreams: c.MinStreams, MinFailed: c.MinFailed,
		MinFailRatePct: c.MinFailRatePct, WideSharePct: c.WideSharePct, WideMinChans: c.WideMinChans,
		CooldownSec: c.CooldownSec, CooldownMaxSec: c.CooldownMaxSec,
	}
}

func loadRemoteStreamGuardConfig() remoteStreamGuardConfig {
	cfg := remoteStreamGuardDefaults
	var raw string
	if err := db.QueryRow(`SELECT value FROM report_config WHERE key = $1`, cfgRemoteStreamGuard).Scan(&raw); err == nil {
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			log.Printf("[remote-stream-guard] bad %s, using defaults: %v", cfgRemoteStreamGuard, err)
			cfg = remoteStreamGuardDefaults
		}
	}
	return cfg.clamp()
}

// remoteStreamLogItem is one row of a remote GET /api/log/ page.
type remoteStreamLogItem struct {
	ChannelID int64  `json:"channel_id"`
	Channel   int64  `json:"channel"` // newer new-api names it `channel`
	ModelName string `json:"model_name"`
	IsStream  bool   `json:"is_stream"`
	Other     string `json:"other"`
}

// aggregateRemoteStreamLogs counts streams and response.failed endings per
// (channel, model). new-api records the ending under
// other.stream_status.response_status; rows without it count as streams that
// did not fail.
func aggregateRemoteStreamLogs(items []remoteStreamLogItem) []streamGuardPair {
	type key struct {
		channelID int64
		model     string
	}
	counts := map[key]*streamGuardPair{}
	for _, it := range items {
		channelID := it.ChannelID
		if channelID == 0 {
			channelID = it.Channel
		}
		if !it.IsStream || channelID <= 0 || it.ModelName == "" {
			continue
		}
		k := key{channelID, it.ModelName}
		p := counts[k]
		if p == nil {
			p = &streamGuardPair{channelID: channelID, model: it.ModelName}
			counts[k] = p
		}
		p.total++
		var other struct {
			StreamStatus struct {
				ResponseStatus string `json:"response_status"`
			} `json:"stream_status"`
		}
		if json.Unmarshal([]byte(it.Other), &other) == nil && other.StreamStatus.ResponseStatus == "failed" {
			p.failed++
		}
	}
	out := make([]streamGuardPair, 0, len(counts))
	for _, p := range counts {
		out = append(out, *p)
	}
	slices.SortFunc(out, func(a, b streamGuardPair) int {
		if a.channelID != b.channelID {
			return int(a.channelID - b.channelID)
		}
		return strings.Compare(a.model, b.model)
	})
	return out
}

// remoteStreamGuardStrip decides whether model can come off a channel whose
// models are models while otherServing other enabled channels still serve
// it. It returns the remaining model list, or why the strip is skipped.
func remoteStreamGuardStrip(models, model string, otherServing, minKeep int) (remaining, skip string) {
	remaining = removeModelFromCSV(models, model)
	if remaining == "" {
		return "", "it is the channel's only model"
	}
	if otherServing < minKeep {
		return "", fmt.Sprintf("only %d other enabled channel(s) serve it (min_keep %d)", otherServing, minKeep)
	}
	return remaining, ""
}

// remoteStreamGuardProfileStatus is the last tick's outcome for one profile,
// kept in report_config so every node's status endpoint sees the leader's run.
type remoteStreamGuardProfileStatus struct {
	ProfileID int64    `json:"profile_id"`
	RunAt     int64    `json:"run_at"`
	Skipped   string   `json:"skipped,omitempty"`
	Error     string   `json:"error,omitempty"`
	Logs      int      `json:"logs"`
	Pages     int      `json:"pages"`
	Truncated bool     `json:"truncated"`
	Streams   int      `json:"streams"`
	Failed    int      `json:"failed"`
	Hits      int      `json:"hits"`
	Stripped  int      `json:"stripped"`
	Notes     []string `json:"notes,omitempty"`
}

var remoteStreamGuardMu sync.Mutex

func startRemoteStreamGuardLoop() {
	log.Printf("[remote-stream-guard] loop starting")
	go func() {
		time.Sleep(4 * time.Minute) // stagger past the local guard and the other schedulers
		for {
			cfg := loadRemoteStreamGuardConfig()
			if IsLeader() {
				runRemoteStreamGuardTick(context.Background(), cfg, cfg.Enabled)
			}
			time.Sleep(time.Duration(cfg.TickSec) * time.Second)
		}
	}()
}

// runRemoteStreamGuardTick restores due cooldowns, then, when strip is set,
// checks every guarded profile. A failing profile is recorded and the next
// one is still checked.
func runRemoteStreamGuardTick(ctx context.Context, cfg remoteStreamGuardConfig, strip bool) []remoteStreamGuardProfileStatus {
	remoteStreamGuardMu.Lock()
	defer remoteStreamGuardMu.Unlock()
	ctx = withRemoteSchedLane(ctx)
	restoreDueRemoteStreamGuard(ctx)
	if !strip {
		return nil
	}
	actionsLeft := cfg.MaxActions
	statuses := make([]remoteStreamGuardProfileStatus, 0, len(cfg.ProfileIDs))
	for _, pid := range cfg.ProfileIDs {
		if !IsLeader() {
			break
		}
		st := remoteStreamGuardProfile(ctx, cfg, pid, &actionsLeft)
		if st.Error != "" {
			log.Printf("[remote-stream-guard] profile=%d: %s", pid, st.Error)
		}
		statuses = append(statuses, st)
	}
	raw, _ := json.Marshal(gin.H{"tick_at": time.Now().Unix(), "dry_run": cfg.DryRun, "profiles": statuses})
	if _, err := db.ExecContext(ctx, `
		INSERT INTO report_config (key, value, updated_at) VALUES ($1, $2, $3)
		ON CONFLICT (key) DO UPDATE SET value = $2, updated_at = $3`,
		cfgRemoteStreamGuardStatus, string(raw), time.Now().Unix()); err != nil {
		log.Printf("[remote-stream-guard] save status: %v", err)
	}
	return statuses
}

func remoteStreamGuardProfile(ctx context.Context, cfg remoteStreamGuardConfig, profileID int64, actionsLeft *int) remoteStreamGuardProfileStatus {
	now := time.Now()
	st := remoteStreamGuardProfileStatus{ProfileID: profileID, RunAt: now.Unix()}
	var apiMode string
	if err := db.QueryRowContext(ctx, `SELECT api_mode FROM remote_newapi_profile WHERE id = $1`, profileID).Scan(&apiMode); err != nil {
		st.Error = "load profile: " + err.Error()
		return st
	}
	if apiMode == remoteAPIModeSeller {
		st.Skipped = "seller-mode profile has no /api/log access"
		return st
	}
	host, userID, token, err := loadRemoteProfileByID(profileID)
	if err != nil {
		st.Error = "load profile: " + err.Error()
		return st
	}

	var items []remoteStreamLogItem
	for page := 1; page <= cfg.MaxPages; page++ {
		q := url.Values{}
		q.Set("type", "2")
		q.Set("start_timestamp", strconv.FormatInt(now.Unix()-int64(cfg.WindowSec), 10))
		q.Set("end_timestamp", strconv.FormatInt(now.Unix(), 10))
		q.Set("p", strconv.Itoa(page))
		q.Set("page_size", strconv.Itoa(remoteStreamGuardPageSize))
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		data, err := remoteDoJSON(cctx, http.MethodGet, host, "/api/log/", token, userID, q, nil)
		cancel()
		if isRemoteRateLimited(err) {
			st.Skipped = fmt.Sprintf("rate limited on log page %d; skipped this tick", page)
			return st
		}
		if err != nil {
			st.Error = fmt.Sprintf("log page %d: %v", page, err)
			return st
		}
		var resp struct {
			Items []remoteStreamLogItem `json:"items"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			st.Error = fmt.Sprintf("log page %d decode: %v", page, err)
			return st
		}
		st.Pages = page
		items = append(items, resp.Items...)
		if len(resp.Items) < remoteStreamGuardPageSize {
			break
		}
		st.Truncated = page == cfg.MaxPages
	}
	st.Logs = len(items)
	pairs := aggregateRemoteStreamLogs(items)
	for _, p := range pairs {
		st.Streams += p.total
		st.Failed += p.failed
	}
	hits := streamGuardVerdict(cfg.verdictConfig(), pairs)
	st.Hits = len(hits)
	for _, p := range hits {
		if *actionsLeft <= 0 || !IsLeader() {
			st.Notes = append(st.Notes, "max_actions reached")
			break
		}
		note, stripped, err := applyRemoteStreamGuard(ctx, cfg, profileID, host, userID, token, p)
		if err != nil {
			note = fmt.Sprintf("channel %d %s: %v", p.channelID, p.model, err)
			log.Printf("[remote-stream-guard] profile=%d %s", profileID, note)
		}
		if note != "" {
			st.Notes = append(st.Notes, note)
		}
		if stripped {
			*actionsLeft--
			st.Stripped++
		}
	}
	return st
}

// applyRemoteStreamGuard strips p.model from the remote channel for a
// cooldown. note says why nothing was done when the strip is skipped.
func applyRemoteStreamGuard(ctx context.Context, cfg remoteStreamGuardConfig, profileID int64, host string, userID int64, token string, p streamGuardPair) (note string, stripped bool, err error) {
	var open int
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM rs_remote_stream_guard_event
		WHERE profile_id = $1 AND channel_id = $2 AND model = $3 AND restored_at = 0`,
		profileID, p.channelID, p.model).Scan(&open); err != nil {
		return "", false, err
	}
	if open > 0 {
		// Still cooling from an earlier tick; its failures are inside the window.
		return "", false, nil
	}

	// Current channel: the mirror in dry-run, the live remote otherwise.
	var status int
	var models, group, name string
	var current map[string]any
	if cfg.DryRun {
		err := db.QueryRowContext(ctx, `
			SELECT COALESCE(status,0), COALESCE(models,''), COALESCE("group",''), COALESCE(name,'')
			FROM remote_channel_current WHERE profile_id = $1 AND remote_channel_id = $2`,
			profileID, p.channelID).Scan(&status, &models, &group, &name)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Sprintf("channel %d not in the mirror", p.channelID), false, nil
		}
		if err != nil {
			return "", false, err
		}
	} else {
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		data, err := remoteDoJSON(cctx, http.MethodGet, host, "/api/channel/"+strconv.FormatInt(p.channelID, 10), token, userID, nil, nil)
		if err != nil {
			return "", false, fmt.Errorf("fetch channel: %w", err)
		}
		if err := json.Unmarshal(data, &current); err != nil {
			return "", false, fmt.Errorf("decode channel: %w", err)
		}
		if v, ok := current["status"].(float64); ok {
			status = int(v)
		}
		models, _ = current["models"].(string)
		group, _ = current["group"].(string)
		name, _ = current["name"].(string)
	}
	if status != 1 || !csvHas(models, p.model) {
		return "", false, nil
	}

	var others int
	if err := db.QueryRowContext(ctx, `
		SELECT count(*) FROM remote_channel_current c
		 WHERE c.profile_id = $1 AND c.remote_channel_id <> $2 AND c.status = 1
		   AND $3 = ANY(regexp_split_to_array(c.models, '\s*,\s*'))
		   AND regexp_split_to_array(c."group", '\s*,\s*') && $4::text[]
		   AND NOT EXISTS (
		       SELECT 1 FROM rs_remote_stream_guard_event e
		        WHERE e.profile_id = c.profile_id AND e.channel_id = c.remote_channel_id
		          AND e.model = $3 AND e.restored_at = 0 AND NOT e.dry_run)
		   AND NOT EXISTS (
		       SELECT 1 FROM rs_remote_model_cooldown l
		        WHERE l.profile_id = c.profile_id AND l.channel_id = c.remote_channel_id
		          AND l.model = $3 AND l.state = 'cooling')`,
		profileID, p.channelID, p.model, pq.Array(splitCSV(group))).Scan(&others); err != nil {
		return "", false, fmt.Errorf("count serving channels: %w", err)
	}
	remaining, skip := remoteStreamGuardStrip(models, p.model, others, cfg.MinKeep)
	if skip != "" {
		return fmt.Sprintf("channel %d %s not stripped: %s", p.channelID, p.model, skip), false, nil
	}

	now := time.Now().Unix()
	var repeats int
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM rs_remote_stream_guard_event
		WHERE profile_id = $1 AND channel_id = $2 AND model = $3 AND dry_run = $4 AND created_at >= $5`,
		profileID, p.channelID, p.model, cfg.DryRun, now-24*3600).Scan(&repeats); err != nil {
		return "", false, err
	}
	cooldown := streamGuardCooldown(cfg.verdictConfig(), repeats)

	if !cfg.DryRun {
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		current["models"] = remaining
		if err := remotePutChannel(cctx, host, token, userID, current); err != nil {
			return "", false, fmt.Errorf("put channel: %w", err)
		}
		rmcPatchMirrorModels(profileID, p.channelID, remaining)
	}
	detail := fmt.Sprintf("%d/%d streams failed in %ds; cooldown %ds (repeat %d in 24h)",
		p.failed, p.total, cfg.WindowSec, cooldown, repeats)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO rs_remote_stream_guard_event
		  (profile_id, channel_id, channel_name, model, streams, failed, created_at, cooldown_until, dry_run, detail)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		profileID, p.channelID, name, p.model, p.total, p.failed, now, now+cooldown, cfg.DryRun, detail); err != nil {
		// The remote already lost the model; without an event nothing would
		// restore it, so put it straight back.
		if !cfg.DryRun {
			if rerr := remoteStreamGuardAddModel(ctx, host, userID, token, p.channelID, p.model, profileID); rerr != nil {
				log.Printf("[remote-stream-guard] put back profile=%d channel=%d model=%s: %v", profileID, p.channelID, p.model, rerr)
			}
		}
		return "", false, fmt.Errorf("write event: %w", err)
	}
	log.Printf("[remote-stream-guard] strip profile=%d channel=%d (%s) model=%s: %s dry_run=%v",
		profileID, p.channelID, name, p.model, detail, cfg.DryRun)
	return "", true, nil
}

var errRemoteStreamGuardChannelGone = errors.New("channel no longer exists on the remote")

// remoteStreamGuardAddModel puts model back on a remote channel, a no-op when
// it is already there.
func remoteStreamGuardAddModel(ctx context.Context, host string, userID int64, token string, channelID int64, model string, profileID int64) error {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	data, err := remoteDoJSON(cctx, http.MethodGet, host, "/api/channel/"+strconv.FormatInt(channelID, 10), token, userID, nil, nil)
	if err != nil {
		var se *remoteStatusError
		if (errors.As(err, &se) && se.Status == http.StatusNotFound) || strings.Contains(strings.ToLower(err.Error()), "not found") {
			return errRemoteStreamGuardChannelGone
		}
		return fmt.Errorf("fetch channel: %w", err)
	}
	var current map[string]any
	if err := json.Unmarshal(data, &current); err != nil {
		return fmt.Errorf("decode channel: %w", err)
	}
	models, _ := current["models"].(string)
	if csvHas(models, model) {
		return nil
	}
	models = csvJoinModels(append(csvSplitModels(models), model))
	current["models"] = models
	if err := remotePutChannel(cctx, host, token, userID, current); err != nil {
		return fmt.Errorf("put channel: %w", err)
	}
	rmcPatchMirrorModels(profileID, channelID, models)
	return nil
}

// restoreDueRemoteStreamGuard restores every event whose cooldown is up.
// Rate-limited or unreachable profiles are retried next tick.
func restoreDueRemoteStreamGuard(ctx context.Context) {
	rows, err := db.QueryContext(ctx, `
		SELECT id FROM rs_remote_stream_guard_event
		WHERE restored_at = 0 AND cooldown_until <= $1
		ORDER BY id LIMIT 200`, time.Now().Unix())
	if err != nil {
		log.Printf("[remote-stream-guard] due cooldowns: %v", err)
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if !IsLeader() {
			return
		}
		if err := restoreRemoteStreamGuardEvent(ctx, id, "cooldown over"); err != nil && !errors.Is(err, errStreamGuardRestored) {
			log.Printf("[remote-stream-guard] restore event %d: %v", id, err)
		}
	}
}

// restoreRemoteStreamGuardEvent puts the event's model back on its remote
// channel and closes the event. A deleted channel closes it too, so it is not
// retried forever.
func restoreRemoteStreamGuardEvent(ctx context.Context, id int64, why string) error {
	var profileID, channelID, restoredAt int64
	var model string
	var dryRun bool
	if err := db.QueryRowContext(ctx, `
		SELECT profile_id, channel_id, model, restored_at, dry_run FROM rs_remote_stream_guard_event WHERE id = $1`,
		id).Scan(&profileID, &channelID, &model, &restoredAt, &dryRun); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errStreamGuardNoEvent
		}
		return err
	}
	if restoredAt > 0 {
		return errStreamGuardRestored
	}
	closeEvent := func(note string) error {
		_, err := db.ExecContext(ctx, `
			UPDATE rs_remote_stream_guard_event SET restored_at = $1, detail = detail || $2 WHERE id = $3 AND restored_at = 0`,
			time.Now().Unix(), "; restored: "+note, id)
		return err
	}
	if dryRun {
		return closeEvent(why + " (dry-run, nothing was stripped)")
	}
	host, userID, token, err := loadRemoteProfileByID(profileID)
	if err != nil {
		return fmt.Errorf("load profile: %w", err)
	}
	err = remoteStreamGuardAddModel(ctx, host, userID, token, channelID, model, profileID)
	if errors.Is(err, errRemoteStreamGuardChannelGone) {
		return closeEvent(err.Error())
	}
	if err != nil {
		return err
	}
	log.Printf("[remote-stream-guard] restored event %d: profile=%d channel=%d model=%s (%s)", id, profileID, channelID, model, why)
	return closeEvent(why)
}

// ---- HTTP handlers (admin) ----

func handleRemoteStreamGuardConfigGet(c *gin.Context) {
	c.JSON(http.StatusOK, loadRemoteStreamGuardConfig())
}

// handleRemoteStreamGuardConfigSet merges the posted fields over the stored config.
func handleRemoteStreamGuardConfigSet(c *gin.Context) {
	cfg := loadRemoteStreamGuardConfig()
	if err := c.ShouldBindJSON(&cfg); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	cfg = cfg.clamp()
	raw, _ := json.Marshal(cfg)
	if _, err := db.Exec(`
		INSERT INTO report_config (key, value, updated_at) VALUES ($1, $2, $3)
		ON CONFLICT (key) DO UPDATE SET value = $2, updated_at = $3`,
		cfgRemoteStreamGuard, string(raw), time.Now().Unix()); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, cfg)
}

// handleRemoteStreamGuardEvents lists strips newest first, optionally for one profile.
func handleRemoteStreamGuardEvents(c *gin.Context) {
	args := []any{}
	where := ""
	if raw := strings.TrimSpace(c.Query("profile_id")); raw != "" {
		if id, err := strconv.ParseInt(raw, 10, 64); err == nil {
			args = append(args, id)
			where = " WHERE e.profile_id = $1"
		}
	}
	rows, err := db.Query(`
		SELECT e.id, e.profile_id, COALESCE(p.name,''), e.channel_id, e.channel_name, e.model,
		       e.streams, e.failed, e.created_at, e.cooldown_until, e.restored_at, e.dry_run, e.detail
		FROM rs_remote_stream_guard_event e
		LEFT JOIN remote_newapi_profile p ON p.id = e.profile_id`+where+`
		ORDER BY e.id DESC LIMIT 500`, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()
	events := make([]gin.H, 0)
	for rows.Next() {
		var (
			id, profileID, channelID, createdAt, cooldownUntil, restoredAt int64
			streams, failed                                                int
			profileName, channelName, model, detail                        string
			dryRun                                                         bool
		)
		if err := rows.Scan(&id, &profileID, &profileName, &channelID, &channelName, &model,
			&streams, &failed, &createdAt, &cooldownUntil, &restoredAt, &dryRun, &detail); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		events = append(events, gin.H{
			"id": id, "profile_id": profileID, "profile_name": profileName, "channel_id": channelID,
			"channel_name": channelName, "model": model, "streams": streams, "failed": failed,
			"created_at": createdAt, "cooldown_until": cooldownUntil, "restored_at": restoredAt,
			"dry_run": dryRun, "detail": detail,
		})
	}
	c.JSON(http.StatusOK, gin.H{"events": events, "now": time.Now().Unix()})
}

func handleRemoteStreamGuardRestore(c *gin.Context) {
	var payload struct {
		ID int64 `json:"id"`
	}
	if err := c.ShouldBindJSON(&payload); err != nil || payload.ID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "id required"})
		return
	}
	remoteStreamGuardMu.Lock()
	defer remoteStreamGuardMu.Unlock()
	err := restoreRemoteStreamGuardEvent(withRemoteSchedLane(c.Request.Context()), payload.ID, "manual")
	switch {
	case errors.Is(err, errStreamGuardNoEvent):
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	case errors.Is(err, errStreamGuardRestored):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	case err != nil:
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
	default:
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

// handleRemoteStreamGuardRunNow runs one tick synchronously, checking the
// guarded profiles even while the loop is disabled (dry_run still applies).
func handleRemoteStreamGuardRunNow(c *gin.Context) {
	if !IsLeader() {
		c.JSON(http.StatusConflict, gin.H{"error": "this node is not the scheduler leader; try again"})
		return
	}
	cfg := loadRemoteStreamGuardConfig()
	statuses := runRemoteStreamGuardTick(c.Request.Context(), cfg, true)
	c.JSON(http.StatusOK, gin.H{"profiles": statuses, "dry_run": cfg.DryRun})
}

// handleRemoteStreamGuardStatus lists every remote profile with whether it is
// guarded, the lane its calls take (sched when a sched_proxy or sched_token
// is set, else main) and whether that lane goes through a proxy, whether it
// is skipped as seller-mode, and the last tick's outcome for it.
func handleRemoteStreamGuardStatus(c *gin.Context) {
	cfg := loadRemoteStreamGuardConfig()
	var last struct {
		TickAt   int64                            `json:"tick_at"`
		DryRun   bool                             `json:"dry_run"`
		Profiles []remoteStreamGuardProfileStatus `json:"profiles"`
	}
	var raw string
	if err := db.QueryRow(`SELECT value FROM report_config WHERE key = $1`, cfgRemoteStreamGuardStatus).Scan(&raw); err == nil {
		_ = json.Unmarshal([]byte(raw), &last)
	}
	rows, err := db.Query(`
		SELECT id, name, host, api_mode, proxy <> '', sched_proxy <> '', sched_token <> ''
		FROM remote_newapi_profile ORDER BY id`)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()
	profiles := make([]gin.H, 0)
	for rows.Next() {
		var id int64
		var name, host, apiMode string
		var mainProxy, schedProxy, schedToken bool
		if err := rows.Scan(&id, &name, &host, &apiMode, &mainProxy, &schedProxy, &schedToken); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		lane := "main"
		if schedProxy || schedToken {
			lane = "sched"
		}
		item := gin.H{
			"profile_id": id, "name": name, "host": host, "api_mode": apiMode,
			"lane": lane, "proxy_configured": schedProxy || mainProxy,
			"sched_proxy_configured": schedProxy, "sched_token_configured": schedToken,
			"guarded": slices.Contains(cfg.ProfileIDs, id), "seller_skipped": apiMode == remoteAPIModeSeller,
		}
		for _, st := range last.Profiles {
			if st.ProfileID == id {
				item["last_run"] = st
			}
		}
		profiles = append(profiles, item)
	}
	c.JSON(http.StatusOK, gin.H{
		"enabled": cfg.Enabled, "dry_run": cfg.DryRun, "last_tick_at": last.TickAt,
		"profiles": profiles, "now": time.Now().Unix(),
	})
}
