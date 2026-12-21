package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

// Remote new-api inspector: fetch channels + used_quota from an external
// new-api deployment via its admin HTTP API. Credentials are stored as
// named profiles in remote_newapi_profile; the token is AES-256-GCM
// encrypted with a key derived from jwtSecret. Super admin only.

// ---- Encryption helpers ----

// remoteTokenKey returns the AES-256 key derived from jwtSecret.
// Falls back to a zero key when jwtSecret is unset (dev / first-run);
// callers should not treat encrypted-at-rest as an integrity guarantee.
func remoteTokenKey() []byte {
	h := sha256.Sum256(jwtSecret)
	return h[:]
}

func encryptRemoteToken(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	block, err := aes.NewCipher(remoteTokenKey())
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return base64.StdEncoding.EncodeToString(ct), nil
}

func decryptRemoteToken(enc string) (string, error) {
	if enc == "" {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(remoteTokenKey())
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("ciphertext too short")
	}
	nonce, ct := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	pt, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", err
	}
	return string(pt), nil
}

// ---- Data model ----

type remoteProfile struct {
	ID                  int64  `json:"id"`
	Name                string `json:"name"`
	Host                string `json:"host"`
	UserID              int64  `json:"user_id"`
	HasToken            bool   `json:"has_token"`       // token never returned; UI shows only whether set
	Proxy               string `json:"proxy,omitempty"` // outbound proxy for reaching this remote; super-admin only
	APIMode             string `json:"api_mode"`        // remoteAPIModeAdmin | remoteAPIModeSeller | remoteAPIModeVendor
	DefaultModels       string `json:"default_models"`
	DefaultGroup        string `json:"default_group"`
	DefaultGeminiGroup  string `json:"default_gemini_group"`
	DefaultGeminiModels string `json:"default_gemini_models"`
	DefaultVertexModels string `json:"default_vertex_models"`
	DefaultOpenAIGroup  string `json:"default_openai_group"`
	DefaultOpenAIModels string `json:"default_openai_models"`
	PoolIntervalSec     int    `json:"pool_interval_sec"`
	PoolBatchSize       int    `json:"pool_batch_size"`
	AutoMode            bool   `json:"auto_mode"`
	RPMBase             int    `json:"rpm_base"`
	RPMMin              int    `json:"rpm_min"`
	CreatedAt           int64  `json:"created_at"`
	UpdatedAt           int64  `json:"updated_at"`
}

// remoteProfilePublic is the non-super-admin view of a profile. Admin
// (supplier tier) sees every operational knob so the queue panel can
// render the pool throttle and the batch-upload modal can preload the
// defaults, but never the credential-adjacent fields (host, user_id,
// has_token). Studio operator, when reachable, additionally uses this
// shape — they only care about name + defaults on the batch modal.
type remoteProfilePublic struct {
	ID                  int64  `json:"id"`
	Name                string `json:"name"`
	DefaultModels       string `json:"default_models"`
	DefaultGroup        string `json:"default_group"`
	DefaultGeminiGroup  string `json:"default_gemini_group"`
	DefaultGeminiModels string `json:"default_gemini_models"`
	DefaultVertexModels string `json:"default_vertex_models"`
	DefaultOpenAIGroup  string `json:"default_openai_group"`
	DefaultOpenAIModels string `json:"default_openai_models"`
	PoolIntervalSec     int    `json:"pool_interval_sec"`
	PoolBatchSize       int    `json:"pool_batch_size"`
	AutoMode            bool   `json:"auto_mode"`
	RPMBase             int    `json:"rpm_base"`
	RPMMin              int    `json:"rpm_min"`
	CreatedAt           int64  `json:"created_at"`
	UpdatedAt           int64  `json:"updated_at"`
}

// Pool tuning safety bounds. Interval too small hammers the remote;
// batch too big undoes the "serial drip" invariant of the pool. Applied
// on create/update.
const (
	poolIntervalSecMin = 5
	poolIntervalSecMax = 3600
	poolBatchSizeMin   = 1
	poolBatchSizeMax   = 50
	poolIntervalSecDef = 60
	poolBatchSizeDef   = 2
	rpmBaseMin         = 1
	rpmBaseMax         = 100000
	rpmBaseDef         = 150
	rpmMinDef          = 50
	rpmMinMax          = 100000
)

func clampPoolInterval(v int) int {
	if v <= 0 {
		return poolIntervalSecDef
	}
	if v < poolIntervalSecMin {
		return poolIntervalSecMin
	}
	if v > poolIntervalSecMax {
		return poolIntervalSecMax
	}
	return v
}

func clampPoolBatchSize(v int) int {
	if v <= 0 {
		return poolBatchSizeDef
	}
	if v < poolBatchSizeMin {
		return poolBatchSizeMin
	}
	if v > poolBatchSizeMax {
		return poolBatchSizeMax
	}
	return v
}

func clampRPMBase(v int) int {
	if v <= 0 {
		return rpmBaseDef
	}
	if v < rpmBaseMin {
		return rpmBaseMin
	}
	if v > rpmBaseMax {
		return rpmBaseMax
	}
	return v
}

// rpm_min = 0 is legal (upload as soon as anything moves). Only clamp
// negatives and absurdly large values.
func clampRPMMin(v int) int {
	if v < 0 {
		return 0
	}
	if v > rpmMinMax {
		return rpmMinMax
	}
	return v
}

// callerIsStudioOperator reports whether the JWT claim role for the
// current request equals the studio-operator tier. Kept alongside route
// helpers in main.go (requireRoleOrStudioOperator) so both sides read the
// same claim shape.
func callerIsStudioOperator(c *gin.Context) bool {
	if v, ok := c.Get("role"); ok {
		if r, ok := v.(int); ok {
			return r == minStudioOperatorRole
		}
	}
	return false
}

// callerIsRemoteStudioOperator mirrors callerIsStudioOperator but for
// the role=3 slot that owns remote-channel batch upload only.
func callerIsRemoteStudioOperator(c *gin.Context) bool {
	if v, ok := c.Get("role"); ok {
		if r, ok := v.(int); ok {
			return r == minRemoteStudioOperatorRole
		}
	}
	return false
}

// callerNeedsRemoteStudioLock is the union we use inside remote-newapi
// handlers: any caller in {studio_operator, remote_studio_operator}
// gets the same studio-scope guarantees (tag forced to their studio,
// (profile, studio) accept policy enforced, priority overrides wiped).
// Split from the individual helpers so if we ever re-enable studio_operator
// on the remote surface, the guards already apply to both.
func callerNeedsRemoteStudioLock(c *gin.Context) bool {
	return callerIsStudioOperator(c) || callerIsRemoteStudioOperator(c)
}

// callerIsSuperAdmin reports whether the caller has the super_admin
// tier. Used by handlers that need to gate credential-adjacent output
// (profile.host, .user_id, .has_token) — admin sees the profile name
// but nothing that resembles a URL or upstream identifier.
func callerIsSuperAdmin(c *gin.Context) bool {
	if v, ok := c.Get("role"); ok {
		if r, ok := v.(int); ok {
			return r >= minSuperAdminRole
		}
	}
	return false
}

// callerStudio returns the studio JWT claim, trimmed. Empty means the
// account isn't bound to any studio yet.
func callerStudio(c *gin.Context) string {
	if v, ok := c.Get("studio"); ok {
		if s, ok := v.(string); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// callerUserID returns the JWT user_id claim, or 0 for SSO callers without an
// rs_auth_user row. Used by the profile-visibility filter so an operator only
// sees profiles they've been explicitly allowlisted on.
func callerUserID(c *gin.Context) int64 {
	if v, ok := c.Get("user_id"); ok {
		if id, ok := v.(int64); ok {
			return id
		}
	}
	return 0
}

// profileHasVisibilityAllowlist reports whether a profile has one or more
// rows in remote_profile_visibility. When true, only the listed rs_auth_user
// ids may see / target it via the operator surface. When false, the profile
// is visible to every remote_studio_operator (backward-compatible default).
func profileHasVisibilityAllowlist(profileID int64) (bool, error) {
	var n int
	if err := db.QueryRow(
		`SELECT COUNT(1) FROM remote_profile_visibility WHERE profile_id=$1`,
		profileID,
	).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// profileVisibleToUser is the enqueue/upload preflight check. Admins and
// super admins bypass the check. For remote_studio_operator callers, the
// profile is visible when either (a) it has no allowlist, or (b) the caller's
// user_id is on the allowlist. SSO callers (user_id=0) are treated as
// non-listed because no admin could have selected them explicitly.
func profileVisibleToUser(c *gin.Context, profileID int64) (bool, error) {
	if !callerIsRemoteStudioOperator(c) {
		// Admin+ / super admin bypass. Studio operator (role=2) also bypasses:
		// it isn't a remote-uploader tier by design; if we later wire it into
		// the remote surface, this branch is where we'd flip the check on.
		return true, nil
	}
	has, err := profileHasVisibilityAllowlist(profileID)
	if err != nil {
		return false, err
	}
	if !has {
		return true, nil
	}
	uid := callerUserID(c)
	if uid <= 0 {
		return false, nil
	}
	var n int
	if err := db.QueryRow(
		`SELECT 1 FROM remote_profile_visibility WHERE profile_id=$1 AND user_id=$2`,
		profileID, uid,
	).Scan(&n); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// visibleProfileIDsForOperator returns the set of profile ids a
// remote_studio_operator may see. Profiles with no allowlist row are always
// included; profiles with an allowlist are included only when the caller
// appears on it. Called from handleRemoteProfileList to keep the SELECT
// unchanged and filter in Go — the list is small (single-digit profiles in
// practice) so the extra query is cheap and the SQL stays legible.
func visibleProfileIDsForOperator(userID int64) (map[int64]bool, error) {
	// All profiles that have at least one visibility row.
	restricted := make(map[int64]bool)
	rows, err := db.Query(`SELECT DISTINCT profile_id FROM remote_profile_visibility`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			restricted[id] = true
		}
	}
	rows.Close()
	// Profiles this specific user is allowlisted on.
	allowed := make(map[int64]bool)
	if userID > 0 {
		rows2, err := db.Query(
			`SELECT profile_id FROM remote_profile_visibility WHERE user_id=$1`,
			userID,
		)
		if err != nil {
			return nil, err
		}
		for rows2.Next() {
			var id int64
			if err := rows2.Scan(&id); err == nil {
				allowed[id] = true
			}
		}
		rows2.Close()
	}
	// Result set: keep every profile id encountered. Membership rule
	// applied by the caller: include if !restricted[id] || allowed[id].
	// We return the composed decision map to keep the caller shallow.
	decision := make(map[int64]bool, len(restricted)+len(allowed))
	for id := range restricted {
		decision[id] = allowed[id]
	}
	return decision, nil
}

// normalizeHost trims trailing slash and rejects empty / non-http hosts.
// The remote may include a path prefix; we only trim the trailing slash.
func normalizeHost(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("host is required")
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("invalid host: %v", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("host must start with http:// or https://")
	}
	// Preserve any path prefix (e.g. reverse-proxied deployments), just drop
	// the trailing slash so we can concatenate /api/... cleanly.
	return strings.TrimRight(s, "/"), nil
}

// ---- Handlers: profile CRUD ----

func handleRemoteProfileList(c *gin.Context) {
	rows, err := db.Query(
		`SELECT id, name, host, user_id, access_token_enc,
		        default_models, default_group, default_gemini_group, default_gemini_models, default_vertex_models,
		        default_openai_group, default_openai_models,
		        pool_interval_sec, pool_batch_size,
		        auto_mode, rpm_base, rpm_min, proxy, api_mode,
		        created_at, updated_at
		 FROM remote_newapi_profile ORDER BY name ASC`,
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()
	// Only super admin sees host / user_id / has_token / pool tuning on
	// the profile — those fields are credential-adjacent. Admin (the
	// supplier tier) and studio operator alike get the stripped shape
	// so a URL never reaches the UI or a leaked screenshot. Studio
	// operator also loses the pool tuning knobs implicitly via the same
	// stripped shape (they only need name to pick in the batch modal).
	stripped := !callerIsSuperAdmin(c)
	// Remote studio operators additionally see only the profiles they've
	// been explicitly allowlisted on (or profiles with no allowlist —
	// backward-compatible default). Admin+ bypasses.
	var visibility map[int64]bool
	if callerIsRemoteStudioOperator(c) {
		if v, err := visibleProfileIDsForOperator(callerUserID(c)); err == nil {
			visibility = v
		} else {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	full := make([]remoteProfile, 0)
	slim := make([]remoteProfilePublic, 0)
	for rows.Next() {
		var p remoteProfile
		var enc string
		if err := rows.Scan(&p.ID, &p.Name, &p.Host, &p.UserID, &enc,
			&p.DefaultModels, &p.DefaultGroup, &p.DefaultGeminiGroup, &p.DefaultGeminiModels, &p.DefaultVertexModels,
			&p.DefaultOpenAIGroup, &p.DefaultOpenAIModels,
			&p.PoolIntervalSec, &p.PoolBatchSize,
			&p.AutoMode, &p.RPMBase, &p.RPMMin, &p.Proxy, &p.APIMode,
			&p.CreatedAt, &p.UpdatedAt); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if visibility != nil {
			// Row present in `visibility` = profile is on some allowlist. It
			// slips through only when this specific user is on that list
			// (value=true). Absent from the map = no allowlist at all →
			// always visible.
			if restricted, ok := visibility[p.ID]; ok && !restricted {
				continue
			}
		}
		p.HasToken = enc != ""
		if stripped {
			slim = append(slim, remoteProfilePublic{
				ID:                  p.ID,
				Name:                p.Name,
				DefaultModels:       p.DefaultModels,
				DefaultGroup:        p.DefaultGroup,
				DefaultGeminiGroup:  p.DefaultGeminiGroup,
				DefaultGeminiModels: p.DefaultGeminiModels,
				DefaultVertexModels: p.DefaultVertexModels,
				DefaultOpenAIGroup:  p.DefaultOpenAIGroup,
				DefaultOpenAIModels: p.DefaultOpenAIModels,
				PoolIntervalSec:     p.PoolIntervalSec,
				PoolBatchSize:       p.PoolBatchSize,
				AutoMode:            p.AutoMode,
				RPMBase:             p.RPMBase,
				RPMMin:              p.RPMMin,
				CreatedAt:           p.CreatedAt,
				UpdatedAt:           p.UpdatedAt,
			})
			continue
		}
		full = append(full, p)
	}
	if stripped {
		c.JSON(http.StatusOK, gin.H{"profiles": slim})
		return
	}
	c.JSON(http.StatusOK, gin.H{"profiles": full})
}

func handleRemoteProfileCreate(c *gin.Context) {
	var body struct {
		Name                string `json:"name"`
		Host                string `json:"host"`
		UserID              int64  `json:"user_id"`
		AccessToken         string `json:"access_token"`
		Proxy               string `json:"proxy"`
		APIMode             string `json:"api_mode"`
		DefaultModels       string `json:"default_models"`
		DefaultGroup        string `json:"default_group"`
		DefaultGeminiGroup  string `json:"default_gemini_group"`
		DefaultGeminiModels string `json:"default_gemini_models"`
		DefaultVertexModels string `json:"default_vertex_models"`
		DefaultOpenAIGroup  string `json:"default_openai_group"`
		DefaultOpenAIModels string `json:"default_openai_models"`
		PoolIntervalSec     int    `json:"pool_interval_sec"`
		PoolBatchSize       int    `json:"pool_batch_size"`
		AutoMode            *bool  `json:"auto_mode,omitempty"`
		RPMBase             int    `json:"rpm_base"`
		RPMMin              int    `json:"rpm_min"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	body.Name = strings.TrimSpace(body.Name)
	body.AccessToken = strings.TrimSpace(body.AccessToken)
	body.DefaultModels = strings.TrimSpace(body.DefaultModels)
	body.DefaultGroup = strings.TrimSpace(body.DefaultGroup)
	body.DefaultGeminiGroup = strings.TrimSpace(body.DefaultGeminiGroup)
	body.DefaultGeminiModels = strings.TrimSpace(body.DefaultGeminiModels)
	body.DefaultVertexModels = strings.TrimSpace(body.DefaultVertexModels)
	body.DefaultOpenAIGroup = strings.TrimSpace(body.DefaultOpenAIGroup)
	body.DefaultOpenAIModels = strings.TrimSpace(body.DefaultOpenAIModels)
	if body.Name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name is required"})
		return
	}
	if body.UserID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_id must be a positive integer"})
		return
	}
	if body.AccessToken == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "access_token is required"})
		return
	}
	host, err := normalizeHost(body.Host)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	proxy, err := normalizeProxy(body.Proxy)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	apiMode, err := normalizeAPIMode(body.APIMode)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// Missing pool tuning values fall back to the schema default via the
	// same clamp — keeps create + update paths converging on the same
	// safety bounds without duplicating the constants.
	poolInterval := clampPoolInterval(body.PoolIntervalSec)
	poolBatch := clampPoolBatchSize(body.PoolBatchSize)
	rpmBase := clampRPMBase(body.RPMBase)
	rpmMin := clampRPMMin(body.RPMMin)
	autoMode := false
	if body.AutoMode != nil {
		autoMode = *body.AutoMode
	}
	enc, err := encryptRemoteToken(body.AccessToken)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "encrypt: " + err.Error()})
		return
	}
	now := time.Now().Unix()
	var id int64
	err = db.QueryRow(
		`INSERT INTO remote_newapi_profile
		 (name, host, user_id, access_token_enc, default_models, default_group, default_gemini_group, default_gemini_models, default_vertex_models,
		  default_openai_group, default_openai_models,
		  pool_interval_sec, pool_batch_size,
		  auto_mode, rpm_base, rpm_min, proxy, api_mode,
		  created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $19) RETURNING id`,
		body.Name, host, body.UserID, enc, body.DefaultModels, body.DefaultGroup, body.DefaultGeminiGroup, body.DefaultGeminiModels, body.DefaultVertexModels,
		body.DefaultOpenAIGroup, body.DefaultOpenAIModels,
		poolInterval, poolBatch,
		autoMode, rpmBase, rpmMin, proxy, apiMode, now,
	).Scan(&id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, remoteProfile{
		ID: id, Name: body.Name, Host: host, UserID: body.UserID,
		HasToken: true, Proxy: proxy, APIMode: apiMode, DefaultModels: body.DefaultModels, DefaultGroup: body.DefaultGroup,
		DefaultGeminiGroup:  body.DefaultGeminiGroup,
		DefaultGeminiModels: body.DefaultGeminiModels,
		DefaultVertexModels: body.DefaultVertexModels,
		DefaultOpenAIGroup:  body.DefaultOpenAIGroup,
		DefaultOpenAIModels: body.DefaultOpenAIModels,
		PoolIntervalSec:     poolInterval, PoolBatchSize: poolBatch,
		AutoMode: autoMode, RPMBase: rpmBase, RPMMin: rpmMin,
		CreatedAt: now, UpdatedAt: now,
	})
}

func handleRemoteProfileUpdate(c *gin.Context) {
	idStr := c.Param("id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var body struct {
		Name                *string `json:"name,omitempty"`
		Host                *string `json:"host,omitempty"`
		UserID              *int64  `json:"user_id,omitempty"`
		AccessToken         *string `json:"access_token,omitempty"` // empty string = leave unchanged
		Proxy               *string `json:"proxy,omitempty"`        // empty string = clear proxy (direct)
		APIMode             *string `json:"api_mode,omitempty"`
		DefaultModels       *string `json:"default_models,omitempty"`
		DefaultGroup        *string `json:"default_group,omitempty"`
		DefaultGeminiGroup  *string `json:"default_gemini_group,omitempty"`
		DefaultGeminiModels *string `json:"default_gemini_models,omitempty"`
		DefaultVertexModels *string `json:"default_vertex_models,omitempty"`
		DefaultOpenAIGroup  *string `json:"default_openai_group,omitempty"`
		DefaultOpenAIModels *string `json:"default_openai_models,omitempty"`
		PoolIntervalSec     *int    `json:"pool_interval_sec,omitempty"`
		PoolBatchSize       *int    `json:"pool_batch_size,omitempty"`
		AutoMode            *bool   `json:"auto_mode,omitempty"`
		RPMBase             *int    `json:"rpm_base,omitempty"`
		RPMMin              *int    `json:"rpm_min,omitempty"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	now := time.Now().Unix()
	if body.DefaultModels != nil {
		if _, err := db.Exec(
			`UPDATE remote_newapi_profile SET default_models=$1, updated_at=$2 WHERE id=$3`,
			strings.TrimSpace(*body.DefaultModels), now, id,
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.DefaultGroup != nil {
		if _, err := db.Exec(
			`UPDATE remote_newapi_profile SET default_group=$1, updated_at=$2 WHERE id=$3`,
			strings.TrimSpace(*body.DefaultGroup), now, id,
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.DefaultGeminiGroup != nil {
		if _, err := db.Exec(
			`UPDATE remote_newapi_profile SET default_gemini_group=$1, updated_at=$2 WHERE id=$3`,
			strings.TrimSpace(*body.DefaultGeminiGroup), now, id,
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.DefaultGeminiModels != nil {
		if _, err := db.Exec(
			`UPDATE remote_newapi_profile SET default_gemini_models=$1, updated_at=$2 WHERE id=$3`,
			strings.TrimSpace(*body.DefaultGeminiModels), now, id,
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.DefaultVertexModels != nil {
		if _, err := db.Exec(
			`UPDATE remote_newapi_profile SET default_vertex_models=$1, updated_at=$2 WHERE id=$3`,
			strings.TrimSpace(*body.DefaultVertexModels), now, id,
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.DefaultOpenAIGroup != nil {
		if _, err := db.Exec(
			`UPDATE remote_newapi_profile SET default_openai_group=$1, updated_at=$2 WHERE id=$3`,
			strings.TrimSpace(*body.DefaultOpenAIGroup), now, id,
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.DefaultOpenAIModels != nil {
		if _, err := db.Exec(
			`UPDATE remote_newapi_profile SET default_openai_models=$1, updated_at=$2 WHERE id=$3`,
			strings.TrimSpace(*body.DefaultOpenAIModels), now, id,
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.Name != nil {
		n := strings.TrimSpace(*body.Name)
		if n == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "name cannot be empty"})
			return
		}
		if _, err := db.Exec(`UPDATE remote_newapi_profile SET name=$1, updated_at=$2 WHERE id=$3`, n, now, id); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.Host != nil {
		h, err := normalizeHost(*body.Host)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if _, err := db.Exec(`UPDATE remote_newapi_profile SET host=$1, updated_at=$2 WHERE id=$3`, h, now, id); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.UserID != nil {
		if *body.UserID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "user_id must be positive"})
			return
		}
		if _, err := db.Exec(`UPDATE remote_newapi_profile SET user_id=$1, updated_at=$2 WHERE id=$3`, *body.UserID, now, id); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.AccessToken != nil {
		t := strings.TrimSpace(*body.AccessToken)
		if t == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "access_token cannot be blanked; delete the profile to remove"})
			return
		}
		enc, err := encryptRemoteToken(t)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "encrypt: " + err.Error()})
			return
		}
		if _, err := db.Exec(`UPDATE remote_newapi_profile SET access_token_enc=$1, updated_at=$2 WHERE id=$3`, enc, now, id); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.Proxy != nil {
		// Unlike host/token, an empty proxy is meaningful: it clears any
		// configured proxy so the remote is reached directly.
		p, err := normalizeProxy(*body.Proxy)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if _, err := db.Exec(`UPDATE remote_newapi_profile SET proxy=$1, updated_at=$2 WHERE id=$3`, p, now, id); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.APIMode != nil {
		m, err := normalizeAPIMode(*body.APIMode)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if _, err := db.Exec(`UPDATE remote_newapi_profile SET api_mode=$1, updated_at=$2 WHERE id=$3`, m, now, id); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.PoolIntervalSec != nil {
		v := clampPoolInterval(*body.PoolIntervalSec)
		if _, err := db.Exec(`UPDATE remote_newapi_profile SET pool_interval_sec=$1, updated_at=$2 WHERE id=$3`, v, now, id); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.PoolBatchSize != nil {
		v := clampPoolBatchSize(*body.PoolBatchSize)
		if _, err := db.Exec(`UPDATE remote_newapi_profile SET pool_batch_size=$1, updated_at=$2 WHERE id=$3`, v, now, id); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.AutoMode != nil {
		if _, err := db.Exec(`UPDATE remote_newapi_profile SET auto_mode=$1, updated_at=$2 WHERE id=$3`, *body.AutoMode, now, id); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.RPMBase != nil {
		v := clampRPMBase(*body.RPMBase)
		if _, err := db.Exec(`UPDATE remote_newapi_profile SET rpm_base=$1, updated_at=$2 WHERE id=$3`, v, now, id); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.RPMMin != nil {
		v := clampRPMMin(*body.RPMMin)
		if _, err := db.Exec(`UPDATE remote_newapi_profile SET rpm_min=$1, updated_at=$2 WHERE id=$3`, v, now, id); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func handleRemoteProfileDelete(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if _, err := db.Exec(`DELETE FROM remote_newapi_profile WHERE id=$1`, id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// ---- Handler: fetch channels from a remote new-api ----

// remoteChannel is a lean projection of new-api's Channel struct. Fields
// that don't roundtrip well (nested json blobs) are omitted; used_quota
// is what we mostly care about here. QuotaUSD/Note come from the local
// remote_channel_meta table and are merged in on read.
type remoteChannel struct {
	ID                    int64    `json:"id"`
	Name                  string   `json:"name"`
	Type                  int      `json:"type"`
	Status                int      `json:"status"`
	Group                 string   `json:"group"`
	Tag                   string   `json:"tag"`
	Priority              int64    `json:"priority"`
	Weight                int64    `json:"weight"`
	Models                string   `json:"models"`
	UsedQuota             int64    `json:"used_quota"`
	CreatedTime           int64    `json:"created_time"`
	QuotaUSD              *float64 `json:"quota_usd,omitempty"`
	UnitPriceCNY          *float64 `json:"unit_price_cny,omitempty"`
	DownstreamCNY         *float64 `json:"downstream_cny,omitempty"`      // latest configured
	DownstreamCNYDate     string   `json:"downstream_cny_date,omitempty"` // date the latest was set for
	Note                  string   `json:"note,omitempty"`
	AutoDisable           bool     `json:"auto_disable,omitempty"`
	AutoDisableReserveUSD float64  `json:"auto_disable_reserve_usd,omitempty"`
}

// remoteChannelMeta is the local operator-only overlay for a remote channel.
type remoteChannelMeta struct {
	QuotaUSD              *float64
	UnitPriceCNY          *float64
	Note                  string
	AutoDisable           bool
	AutoDisableReserveUSD float64
	UpdatedAt             int64
}

// loadMetaMap fetches operator metadata for a set of channels of one profile.
func loadMetaMap(profileID int64, channelIDs []int64) (map[int64]remoteChannelMeta, error) {
	out := make(map[int64]remoteChannelMeta)
	if len(channelIDs) == 0 {
		return out, nil
	}
	// Build placeholders $2..$N+1 (profile_id occupies $1) — keeps the query
	// portable to any db/sql driver that expects numbered params.
	placeholders := make([]string, 0, len(channelIDs))
	args := make([]any, 0, len(channelIDs)+1)
	args = append(args, profileID)
	for i, id := range channelIDs {
		placeholders = append(placeholders, "$"+strconv.Itoa(i+2))
		args = append(args, id)
	}
	q := `SELECT remote_channel_id, quota_usd, unit_price_cny, note, auto_disable, auto_disable_reserve_usd, updated_at
	      FROM remote_channel_meta
	      WHERE profile_id=$1 AND remote_channel_id IN (` + strings.Join(placeholders, ",") + `)`
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var chID int64
		var quota, price sql.NullFloat64
		var note string
		var autoDisable bool
		var reserve float64
		var updatedAt int64
		if err := rows.Scan(&chID, &quota, &price, &note, &autoDisable, &reserve, &updatedAt); err != nil {
			return nil, err
		}
		m := remoteChannelMeta{
			Note:                  note,
			AutoDisable:           autoDisable,
			AutoDisableReserveUSD: reserve,
			UpdatedAt:             updatedAt,
		}
		if quota.Valid {
			v := quota.Float64
			m.QuotaUSD = &v
		}
		if price.Valid {
			v := price.Float64
			m.UnitPriceCNY = &v
		}
		out[chID] = m
	}
	return out, nil
}

// loadLatestDownstream picks the most recent downstream_cny row per
// (profile, channel) — i.e. yesterday's price still counts if today
// hasn't been set. Empty input → empty output.
func loadLatestDownstream(profileID int64, channelIDs []int64) (map[int64]struct {
	value float64
	date  string
}, error) {
	out := make(map[int64]struct {
		value float64
		date  string
	})
	if len(channelIDs) == 0 {
		return out, nil
	}
	placeholders := make([]string, 0, len(channelIDs))
	args := make([]any, 0, len(channelIDs)+1)
	args = append(args, profileID)
	for i, id := range channelIDs {
		placeholders = append(placeholders, "$"+strconv.Itoa(i+2))
		args = append(args, id)
	}
	// DISTINCT ON grabs the max date per channel in one pass; Postgres-only
	// but this service is Postgres-only anyway.
	q := `SELECT DISTINCT ON (remote_channel_id) remote_channel_id, downstream_cny, date
	        FROM remote_channel_downstream
	       WHERE profile_id = $1
	         AND remote_channel_id IN (` + strings.Join(placeholders, ",") + `)
	       ORDER BY remote_channel_id, date DESC`
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var chID int64
		var val float64
		var date string
		if err := rows.Scan(&chID, &val, &date); err != nil {
			return nil, err
		}
		out[chID] = struct {
			value float64
			date  string
		}{val, date}
	}
	return out, nil
}

// upsertMeta writes only the fields the caller cared about, leaving the
// others untouched. Pass nil for a pointer field to preserve the existing
// value; note is likewise only overwritten when non-empty.
func upsertMeta(profileID, channelID int64, quotaUSD, unitPriceCNY *float64, note string, autoDisable *bool, autoDisableReserveUSD *float64) error {
	now := time.Now().Unix()
	// Ensure the row exists first — subsequent updates are then column-scoped.
	if _, err := db.Exec(
		`INSERT INTO remote_channel_meta (profile_id, remote_channel_id, quota_usd, unit_price_cny, note, updated_at)
		 VALUES ($1, $2, NULL, NULL, '', $3)
		 ON CONFLICT (profile_id, remote_channel_id) DO NOTHING`,
		profileID, channelID, now,
	); err != nil {
		return err
	}
	if quotaUSD != nil {
		if _, err := db.Exec(
			`UPDATE remote_channel_meta SET quota_usd=$1, updated_at=$2
			  WHERE profile_id=$3 AND remote_channel_id=$4`,
			*quotaUSD, now, profileID, channelID,
		); err != nil {
			return err
		}
	}
	if unitPriceCNY != nil {
		if _, err := db.Exec(
			`UPDATE remote_channel_meta SET unit_price_cny=$1, updated_at=$2
			  WHERE profile_id=$3 AND remote_channel_id=$4`,
			*unitPriceCNY, now, profileID, channelID,
		); err != nil {
			return err
		}
	}
	if note != "" {
		if _, err := db.Exec(
			`UPDATE remote_channel_meta SET note=$1, updated_at=$2
			  WHERE profile_id=$3 AND remote_channel_id=$4`,
			note, now, profileID, channelID,
		); err != nil {
			return err
		}
	}
	if autoDisable != nil {
		if _, err := db.Exec(
			`UPDATE remote_channel_meta SET auto_disable=$1, updated_at=$2
			  WHERE profile_id=$3 AND remote_channel_id=$4`,
			*autoDisable, now, profileID, channelID,
		); err != nil {
			return err
		}
	}
	if autoDisableReserveUSD != nil {
		v := *autoDisableReserveUSD
		if v < 0 {
			v = 0
		}
		if _, err := db.Exec(
			`UPDATE remote_channel_meta SET auto_disable_reserve_usd=$1, updated_at=$2
			  WHERE profile_id=$3 AND remote_channel_id=$4`,
			v, now, profileID, channelID,
		); err != nil {
			return err
		}
	}
	return nil
}

func deleteMeta(profileID, channelID int64) error {
	_, err := db.Exec(
		`DELETE FROM remote_channel_meta WHERE profile_id=$1 AND remote_channel_id=$2`,
		profileID, channelID,
	)
	return err
}

// remoteChannelListResp mirrors the shape returned by new-api's
// GET /api/channel/. `success=true` + `data.items` on modern versions;
// older versions use a flat `data` array. We handle both.
type remoteChannelListResp struct {
	Success bool            `json:"success"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

// resolveProfile loads a saved profile (by id) or picks up ad-hoc creds
// from the request body. Returns host / user_id / plaintext token.
func resolveProfile(c *gin.Context, body struct {
	ProfileID   int64  `json:"profile_id,omitempty"`
	Host        string `json:"host,omitempty"`
	UserID      int64  `json:"user_id,omitempty"`
	AccessToken string `json:"access_token,omitempty"`
	// Filters passed straight through to new-api.
	PageSize int    `json:"page_size,omitempty"`
	Group    string `json:"group,omitempty"`
	Status   string `json:"status,omitempty"`
	Type     string `json:"type,omitempty"`
}) (host string, userID int64, token string, err error) {
	if body.ProfileID > 0 {
		var enc string
		row := db.QueryRow(
			`SELECT host, user_id, access_token_enc FROM remote_newapi_profile WHERE id=$1`,
			body.ProfileID,
		)
		if err = row.Scan(&host, &userID, &enc); err != nil {
			return "", 0, "", fmt.Errorf("profile not found: %v", err)
		}
		token, err = decryptRemoteToken(enc)
		if err != nil {
			return "", 0, "", fmt.Errorf("decrypt token: %v", err)
		}
		return host, userID, token, nil
	}
	host, err = normalizeHost(body.Host)
	if err != nil {
		return "", 0, "", err
	}
	if body.UserID <= 0 {
		return "", 0, "", errors.New("user_id must be a positive integer")
	}
	if strings.TrimSpace(body.AccessToken) == "" {
		return "", 0, "", errors.New("access_token is required")
	}
	return host, body.UserID, strings.TrimSpace(body.AccessToken), nil
}

// remoteEnvelope matches new-api's standard `{success, message, data}` shape.
type remoteEnvelope struct {
	Success bool            `json:"success"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

// normalizeProxy validates an outbound proxy URL for a remote profile.
// Empty is valid and means "connect directly" (clears any prior proxy).
// Otherwise the URL must parse and use a scheme we can actually route
// through: http/https (http.Transport native) or socks5/socks5h.
func normalizeProxy(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("invalid proxy: %v", err)
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return "", errors.New("proxy must start with http://, https://, socks5:// or socks5h://")
	}
	if u.Host == "" {
		return "", errors.New("proxy is missing host:port")
	}
	return s, nil
}

// Remote management API flavours. Admin is stock new-api; seller is a
// seller-scoped token on a forked remote that only exposes its own channels
// under /api/seller/channel/ — no search, no logs. Vendor is a vendor-scoped
// token on another fork (e.g. aasl-03): its channels live under
// /api/vendor/channel/, there is no channel search, and /api/log/* answers
// as usual.
const (
	remoteAPIModeAdmin  = "admin"
	remoteAPIModeSeller = "seller"
	remoteAPIModeVendor = "vendor"
)

// errRemoteSellerUnsupported is returned (without a network call) for remote
// endpoints a seller- or vendor-mode profile has no equivalent of.
var errRemoteSellerUnsupported = errors.New("not supported by a seller/vendor-mode profile")

var errRemoteLookupNoMatch = errors.New("reverse-lookup returned no match")

// uploadCreatedPrefix starts the error of an upload whose channel was created
// but whose id lookup failed.
const uploadCreatedPrefix = "created but "

// pendingUploadGap spaces the scheduler's uploads so a batch does not trip
// the remote's per-IP /api rate limit.
const pendingUploadGap = time.Second

func normalizeAPIMode(raw string) (string, error) {
	switch m := strings.TrimSpace(raw); m {
	case "", remoteAPIModeAdmin:
		return remoteAPIModeAdmin, nil
	case remoteAPIModeSeller, remoteAPIModeVendor:
		return m, nil
	default:
		return "", errors.New("api_mode must be admin, seller or vendor")
	}
}

// remoteTransportForHost resolves the outbound proxy ("" = direct) and the
// API mode configured for the remote deployment at `host`. Read fresh from
// the DB on every call: report-service runs multi-node, so an in-memory
// cache would go stale on the other node after an edit; the extra indexed
// SELECT is negligible against the 20–90s network calls it fronts. host
// isn't UNIQUE in the schema (name is), but one host == one remote
// deployment in practice, so any matching row is the right one.
func remoteTransportForHost(host string) (proxy, apiMode string) {
	if err := db.QueryRow(
		`SELECT proxy, api_mode FROM remote_newapi_profile WHERE host=$1 LIMIT 1`,
		host,
	).Scan(&proxy, &apiMode); err != nil {
		// No row (ad-hoc host typed in place) or read error ⇒ direct admin.
		return "", remoteAPIModeAdmin
	}
	return strings.TrimSpace(proxy), apiMode
}

// The scheduling lane is an optional second way into a remote: its own proxy
// (egress IP) and its own access token, so the schedulers (model cooldown,
// stream guard, the error-log sync feeding them) stop competing with uploads
// and operators for the remote's per-IP /api rate limit. A context marked with
// withRemoteSchedLane makes remoteDoRaw use the profile's sched_* columns;
// unmarked calls are unchanged. sched_proxy falls back to proxy on its own;
// sched_token and sched_user_id go together (a token only works for its own
// user), falling back to the main pair when no sched_token is set. A 429 on
// the lane is returned as is, never retried on the main lane.
type remoteSchedLaneKey struct{}

func withRemoteSchedLane(ctx context.Context) context.Context {
	return context.WithValue(ctx, remoteSchedLaneKey{}, true)
}

func isRemoteSchedLane(ctx context.Context) bool {
	v, _ := ctx.Value(remoteSchedLaneKey{}).(bool)
	return v
}

// remoteSchedLane is the decrypted scheduling lane of one profile; empty
// fields mean "use the main lane's".
type remoteSchedLane struct {
	proxy  string
	token  string
	userID int64
}

var errRemoteSchedLaneNoUser = errors.New("sched_token is set but sched_user_id is not")

// remoteSchedLaneForHost reads the scheduling lane of the profile at host,
// resolved the same way as remoteTransportForHost. No row = no lane.
func remoteSchedLaneForHost(host string) (remoteSchedLane, error) {
	var lane remoteSchedLane
	var enc string
	err := db.QueryRow(
		`SELECT sched_proxy, sched_token, sched_user_id FROM remote_newapi_profile WHERE host=$1 LIMIT 1`,
		host,
	).Scan(&lane.proxy, &enc, &lane.userID)
	if errors.Is(err, sql.ErrNoRows) {
		return remoteSchedLane{}, nil
	}
	if err != nil {
		return remoteSchedLane{}, err
	}
	lane.proxy = strings.TrimSpace(lane.proxy)
	if enc == "" {
		lane.userID = 0
		return lane, nil
	}
	if lane.userID <= 0 {
		return remoteSchedLane{}, errRemoteSchedLaneNoUser
	}
	if lane.token, err = decryptRemoteToken(enc); err != nil {
		return remoteSchedLane{}, fmt.Errorf("decrypt sched_token: %v", err)
	}
	return lane, nil
}

// remoteAPIPath maps a stock admin path onto the profile's API mode. Seller
// mode moves /api/channel/* under /api/seller/channel/ and rejects what the
// seller API lacks (channel search, every /api/log endpoint). Vendor mode
// moves /api/channel/* under /api/vendor/channel/, rejects channel search
// and passes every other path through.
func remoteAPIPath(apiMode, path string) (string, error) {
	if apiMode != remoteAPIModeSeller && apiMode != remoteAPIModeVendor {
		return path, nil
	}
	if path == "/api/channel/search" {
		return "", errRemoteSellerUnsupported
	}
	if rest, ok := strings.CutPrefix(path, "/api/channel/"); ok {
		return "/api/" + apiMode + "/channel/" + rest, nil
	}
	if apiMode == remoteAPIModeVendor {
		return path, nil
	}
	return "", errRemoteSellerUnsupported
}

// remoteHTTPClients caches one *http.Client per proxy URL ("" = direct) so
// keep-alive connection pools survive across calls and we don't rebuild a
// Transport per request.
var (
	remoteHTTPClientsMu sync.Mutex
	remoteHTTPClients   = map[string]*http.Client{}
)

// remoteHTTPClient returns the client that routes through proxyURL, building
// and caching it on first use. Empty proxyURL (or an unparseable one) yields
// a plain direct client with the standard 20s timeout.
func remoteHTTPClient(proxyURL string) *http.Client {
	remoteHTTPClientsMu.Lock()
	defer remoteHTTPClientsMu.Unlock()
	if cl, ok := remoteHTTPClients[proxyURL]; ok {
		return cl
	}
	cl := &http.Client{Timeout: 20 * time.Second}
	if proxyURL != "" {
		if u, err := url.Parse(proxyURL); err == nil {
			cl.Transport = &http.Transport{Proxy: http.ProxyURL(u)}
		} else {
			log.Printf("[remote-proxy] invalid proxy %q, using direct: %v", proxyURL, err)
		}
	}
	remoteHTTPClients[proxyURL] = cl
	return cl
}

// remoteDoJSON performs an authenticated HTTP call against a remote new-api.
// On 2xx + success=true it returns the raw `data` payload. On any other
// outcome it returns a wrapped error including a snippet of the body.
func remoteDoJSON(ctx context.Context, method, host, path, token string, userID int64, query url.Values, body any) (json.RawMessage, error) {
	raw, err := remoteDoRaw(ctx, method, host, path, token, userID, query, body)
	if err != nil {
		return nil, err
	}
	var env remoteEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("decode envelope: %v", err)
	}
	if !env.Success {
		return nil, fmt.Errorf("remote: %s", env.Message)
	}
	return env.Data, nil
}

// remoteDoRaw performs the request and returns the raw 2xx body WITHOUT
// unwrapping the standard {success,message,data} envelope. Use it for remote
// endpoints whose response isn't that shape — e.g. GET /api/channel/test/:id
// returns {success,message,time} at the top level (no data), which remoteDoJSON
// would wrongly treat as empty on success.
func remoteDoRaw(ctx context.Context, method, host, path, token string, userID int64, query url.Values, body any) ([]byte, error) {
	proxy, apiMode := remoteTransportForHost(host)
	if isRemoteSchedLane(ctx) {
		lane, err := remoteSchedLaneForHost(host)
		if err != nil {
			return nil, fmt.Errorf("%s %s: scheduling lane: %w", method, path, err)
		}
		if lane.proxy != "" {
			proxy = lane.proxy
		}
		if lane.token != "" {
			token, userID = lane.token, lane.userID
		}
	}
	modePath, err := remoteAPIPath(apiMode, path)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	endpoint := host + modePath
	if query != nil && len(query) > 0 {
		if strings.Contains(endpoint, "?") {
			endpoint += "&" + query.Encode()
		} else {
			endpoint += "?" + query.Encode()
		}
	}
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal body: %v", err)
		}
		reader = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", token)
	req.Header.Set("New-Api-User", strconv.FormatInt(userID, 10))
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := remoteHTTPClient(proxy)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("read body: %v", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &remoteStatusError{Status: resp.StatusCode, Snippet: snippet(raw)}
	}
	return raw, nil
}

// remoteStatusError is a non-2xx answer from a remote new-api, kept typed so
// handlers can tell its rate limit (429) apart from other failures.
type remoteStatusError struct {
	Status  int
	Snippet string
}

func (e *remoteStatusError) Error() string {
	return fmt.Sprintf("remote returned %d: %s", e.Status, e.Snippet)
}

func isRemoteRateLimited(err error) bool {
	var se *remoteStatusError
	return errors.As(err, &se) && se.Status == http.StatusTooManyRequests
}

// remotePutChannel writes back a channel previously fetched with
// GET /api/channel/:id. `status` is always dropped: newer new-api rejects a
// PUT body carrying it ("Invalid parameters") and moved status changes to
// POST /api/channel/:id/status, while older versions leave status untouched
// when the field is absent. Change status with remoteSetChannelStatus.
func remotePutChannel(ctx context.Context, host, token string, userID int64, current map[string]any) error {
	delete(current, "status")
	_, err := remoteDoJSON(ctx, http.MethodPut, host, "/api/channel/", token, userID, nil, current)
	return err
}

// remoteSetChannelStatus flips a channel's status through the dedicated
// endpoint newer new-api requires, falling back to the legacy full-channel
// PUT carrying `status` on remotes that predate the endpoint.
func remoteSetChannelStatus(ctx context.Context, host, token string, userID int64, channelID int64, status int) error {
	path := "/api/channel/" + strconv.FormatInt(channelID, 10)
	_, err := remoteDoJSON(ctx, http.MethodPost, host, path+"/status", token, userID, nil, map[string]any{"status": status})
	if err == nil {
		return nil
	}
	msg := err.Error()
	legacy := strings.HasPrefix(msg, "remote returned 404") || strings.HasPrefix(msg, "remote returned 405") ||
		strings.HasPrefix(msg, "decode envelope")
	if !legacy {
		return err
	}
	data, err := remoteDoJSON(ctx, http.MethodGet, host, path, token, userID, nil, nil)
	if err != nil {
		return fmt.Errorf("fetch current: %w", err)
	}
	var current map[string]any
	if err := json.Unmarshal(data, &current); err != nil {
		return fmt.Errorf("decode current: %w", err)
	}
	current["status"] = status
	_, err = remoteDoJSON(ctx, http.MethodPut, host, "/api/channel/", token, userID, nil, current)
	return err
}

// loadRemoteProfileByID hydrates saved credentials for a profile row. Never
// returns the ciphertext, only the plaintext token.
func loadRemoteProfileByID(profileID int64) (host string, userID int64, token string, err error) {
	var enc string
	row := db.QueryRow(
		`SELECT host, user_id, access_token_enc FROM remote_newapi_profile WHERE id=$1`,
		profileID,
	)
	if err = row.Scan(&host, &userID, &enc); err != nil {
		return "", 0, "", fmt.Errorf("profile not found: %v", err)
	}
	token, err = decryptRemoteToken(enc)
	if err != nil {
		return "", 0, "", fmt.Errorf("decrypt token: %v", err)
	}
	return host, userID, token, nil
}

// keySha8 returns the first 8 hex chars of SHA256(key). Used as a
// deterministic, low-entropy tag we can embed in the remote channel `name`
// so we can reverse-lookup the newly created channel_id via /channel/search
// without ever transmitting the raw key over the URL.
func keySha8(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:])[:8]
}

// channelKeyTail returns the last `n` alphanumeric chars of a key, meant to
// be embedded in the human-readable channel name. Non-alphanumeric chars
// (dashes, plus, equals from base64-ish encodings) are dropped so the tail
// stays safe to substring-search on. Returns the whole key when it has
// fewer than n alphanumeric chars.
func channelKeyTail(key string, n int) string {
	if n <= 0 {
		return ""
	}
	cleaned := make([]byte, 0, len(key))
	for i := 0; i < len(key); i++ {
		c := key[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			cleaned = append(cleaned, c)
		}
	}
	if len(cleaned) <= n {
		return string(cleaned)
	}
	return string(cleaned[len(cleaned)-n:])
}

// fetchRemoteChannelPage calls one page of GET /api/channel/ on the
// remote and returns the parsed items + reported total.
func fetchRemoteChannelPage(ctx context.Context, host, token string, userID int64, page, pageSize int, filters map[string]string) ([]remoteChannel, int64, error) {
	q := url.Values{}
	q.Set("p", strconv.Itoa(page))
	q.Set("page_size", strconv.Itoa(pageSize))
	q.Set("id_sort", "true")
	for k, v := range filters {
		if v != "" {
			q.Set(k, v)
		}
	}
	data, err := remoteDoJSON(ctx, http.MethodGet, host, "/api/channel/", token, userID, q, nil)
	if err != nil {
		return nil, 0, err
	}
	// Modern new-api returns { items: [...], total: N, page: p, page_size: n }.
	var paged struct {
		Items    []remoteChannel `json:"items"`
		Total    int64           `json:"total"`
		Page     int             `json:"page"`
		PageSize int             `json:"page_size"`
	}
	if err := json.Unmarshal(data, &paged); err == nil && paged.Items != nil {
		return paged.Items, paged.Total, nil
	}
	// Legacy fallback: bare array.
	var arr []remoteChannel
	if err := json.Unmarshal(data, &arr); err != nil {
		return nil, 0, fmt.Errorf("decode data: %v", err)
	}
	return arr, int64(len(arr)), nil
}

// remoteChannelMaxPages only guards against a remote that never stops
// paging. It sits far above any real channel count (500 pages ≈ 50k
// channels); a walk that hits it comes back short of total, which callers
// treat as incomplete.
const remoteChannelMaxPages = 500

// remoteChannelPageGap spaces consecutive list pages, and the backoff
// schedules are how long to wait before each retry of a call the remote
// answered with 429. Remotes such as aaaasl rate-limit per IP, and a full
// walk is hundreds of pages. remoteRateLimitBackoff is for calls someone is
// waiting on; remoteBackgroundRateLimitBackoff is for the background full
// sync, where outlasting the limit (~1 min per page at worst, well inside
// its 10-minute timeout) beats giving up at page 131 of 205. Variables so
// tests can shorten the waits.
var (
	remoteChannelPageGap             = 250 * time.Millisecond
	remoteRateLimitBackoff           = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
	remoteBackgroundRateLimitBackoff = []time.Duration{
		time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second,
	}
)

// errRemoteChannelListFiltered marks a channel list fetched with filters:
// it is not the remote's whole channel set, so it must never reconcile the
// mirror.
var errRemoteChannelListFiltered = errors.New("filtered channel list")

// remoteRetryRateLimited runs call, retrying after each backoff step while
// the remote answers 429. Other errors, and a 429 after the last step, are
// returned as is.
func remoteRetryRateLimited(ctx context.Context, backoff []time.Duration, call func() error) error {
	for _, wait := range backoff {
		err := call()
		if !isRemoteRateLimited(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
	return call()
}

// iterateRemoteChannels walks the remote's paginated /api/channel/ list
// until it has the reported total, the remote runs out of pages, or the
// remoteChannelMaxPages guard trips. Pages are spaced by
// remoteChannelPageGap and 429s are retried on the given backoff schedule
// (remoteRateLimitBackoff or remoteBackgroundRateLimitBackoff). Channel IDs are
// de-duplicated, since a channel created mid-walk shifts later pages by one.
// Returns whatever it managed to collect plus the reported total; on error
// it also returns the partial list so callers can decide what to do. When
// ctx expires mid-walk the error wraps ctx.Err(), so a caller running on a
// time budget keeps the newest pages it got. A result shorter than total
// without an error means the walk was cut short by the page guard.
func iterateRemoteChannels(ctx context.Context, host, token string, userID int64, pageSize int, filters map[string]string, backoff []time.Duration) ([]remoteChannel, int64, error) {
	if pageSize <= 0 || pageSize > 200 {
		pageSize = 100
	}
	all := make([]remoteChannel, 0)
	seen := make(map[int64]bool)
	var total int64
	for page := 1; page <= remoteChannelMaxPages; page++ {
		if page > 1 && remoteChannelPageGap > 0 {
			select {
			case <-ctx.Done():
				return all, total, ctx.Err()
			case <-time.After(remoteChannelPageGap):
			}
		}
		var items []remoteChannel
		var pageTotal int64
		err := remoteRetryRateLimited(ctx, backoff, func() error {
			var err error
			items, pageTotal, err = fetchRemoteChannelPage(ctx, host, token, userID, page, pageSize, filters)
			return err
		})
		if err != nil {
			// A page cut off by the caller's deadline reports the context
			// error itself, so a time-budgeted caller can tell "out of time,
			// here is what we have" from a remote failure.
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
			}
			return all, total, fmt.Errorf("page %d: %w", page, err)
		}
		total = pageTotal
		for _, ch := range items {
			if seen[ch.ID] {
				continue
			}
			seen[ch.ID] = true
			all = append(all, ch)
		}
		if len(items) == 0 {
			break
		}
		// The remote may serve fewer rows than page_size asks for (new-api
		// clamps it), so a short page only ends the walk when there is no
		// total to go by.
		if total > 0 {
			if int64(len(all)) >= total {
				break
			}
		} else if len(items) < pageSize {
			break
		}
	}
	return all, total, nil
}

// remoteChannelLastTotal is the channel total each profile's remote last
// reported (profileID → int64), for answers given without walking the list.
var remoteChannelLastTotal sync.Map

// mirrorRemoteChannels records one channel-list walk into both mirrors: a
// remote_channel_snapshot point for the sparkline and remote_channel_current.
// Channels missing from the list are deleted from current only when the walk
// is known to be the remote's whole set — no error, no filter, and at least
// the reported total collected. Anything less only upserts and logs why, so
// channels the walk never reached (pages past a failure or the page guard)
// stay visible to their studio instead of looking deleted upstream. An empty
// list is never trusted to wipe the profile's mirror: a remote answering
// "0 channels" is far more likely misbehaving than emptied.
func mirrorRemoteChannels(profileID int64, channels []remoteChannel, total int64, walkErr error) error {
	if profileID <= 0 {
		return nil
	}
	if total > 0 {
		remoteChannelLastTotal.Store(profileID, total)
	}
	if walkErr == nil && len(channels) == 0 {
		log.Printf("[remote-current] profile %d: remote returned no channels (total %d); mirror left unchanged", profileID, total)
		return nil
	}
	complete := walkErr == nil && int64(len(channels)) >= total
	if !complete {
		reason := "fewer channels than remote total"
		if walkErr != nil {
			reason = walkErr.Error()
		}
		log.Printf("[remote-current] profile %d: incomplete channel list (%d of %d): %s; upsert only, no reconcile delete",
			profileID, len(channels), total, reason)
		if len(channels) == 0 {
			return nil
		}
	}
	if err := writeRemoteSnapshot(profileID, channels); err != nil {
		log.Printf("[remote-snapshot] write profile %d: %v", profileID, err)
	}
	return upsertRemoteCurrent(profileID, channels, complete)
}

// handleRemoteFetchChannels iterates the remote's paginated channel list
// exhaustively and returns the flat list merged with local operator
// metadata (quota_usd/note).
func handleRemoteFetchChannels(c *gin.Context) {
	var body struct {
		ProfileID   int64  `json:"profile_id,omitempty"`
		Host        string `json:"host,omitempty"`
		UserID      int64  `json:"user_id,omitempty"`
		AccessToken string `json:"access_token,omitempty"`
		PageSize    int    `json:"page_size,omitempty"`
		Group       string `json:"group,omitempty"`
		Status      string `json:"status,omitempty"`
		Type        string `json:"type,omitempty"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	host, userID, token, err := resolveProfile(c, body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	filters := map[string]string{
		"group":  body.Group,
		"status": body.Status,
		"type":   body.Type,
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 90*time.Second)
	defer cancel()

	all, total, err := iterateRemoteChannels(ctx, host, token, userID, body.PageSize, filters, remoteRateLimitBackoff)
	// Interactive fetch also feeds both mirrors (sparkline snapshot + the
	// remote_channel_current list page reloads render from). Async so a slow
	// DB doesn't add HTTP latency; partial or filtered lists only upsert.
	if body.ProfileID > 0 && len(all) > 0 {
		walkErr := err
		if walkErr == nil && (body.Group != "" || body.Status != "" || body.Type != "") {
			walkErr = errRemoteChannelListFiltered
		}
		go func(pid int64, snapshot []remoteChannel) {
			if err := mirrorRemoteChannels(pid, snapshot, total, walkErr); err != nil {
				log.Printf("[remote-current] interactive mirror for profile %d failed: %v", pid, err)
			}
		}(body.ProfileID, slices.Clone(all))
	}
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{
			"error":        err.Error(),
			"partial_data": all,
		})
		return
	}

	// Merge operator meta (quota_usd/note) only for saved profiles — ad-hoc
	// requests (host+token typed in place) have no profile_id to key off.
	if body.ProfileID > 0 && len(all) > 0 {
		ids := make([]int64, len(all))
		for i, ch := range all {
			ids[i] = ch.ID
		}
		metaMap, err := loadMetaMap(body.ProfileID, ids)
		if err == nil {
			for i := range all {
				if m, ok := metaMap[all[i].ID]; ok {
					all[i].QuotaUSD = m.QuotaUSD
					all[i].UnitPriceCNY = m.UnitPriceCNY
					all[i].Note = m.Note
					all[i].AutoDisable = m.AutoDisable
					all[i].AutoDisableReserveUSD = m.AutoDisableReserveUSD
				}
			}
		}
		if dsMap, err := loadLatestDownstream(body.ProfileID, ids); err == nil {
			for i := range all {
				if d, ok := dsMap[all[i].ID]; ok {
					v := d.value
					all[i].DownstreamCNY = &v
					all[i].DownstreamCNYDate = d.date
				}
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"channels":  all,
		"total":     total,
		"host":      host,
		"user_id":   userID,
		"truncated": len(all) < int(total) && total > 0,
	})
}

// ---- Snapshot persistence ----

// writeRemoteSnapshot batch-inserts one row per channel into
// remote_channel_snapshot. All rows share the same captured_at so the
// series aligns cleanly across channels.
func writeRemoteSnapshot(profileID int64, channels []remoteChannel) error {
	if profileID <= 0 || len(channels) == 0 {
		return nil
	}
	ts := time.Now().Unix()
	// Build a single multi-row INSERT to keep the write cheap. Cap the
	// per-INSERT chunk at 500 rows so the parameter budget stays sane on
	// tiny Postgres instances.
	const chunk = 500
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for start := 0; start < len(channels); start += chunk {
		end := start + chunk
		if end > len(channels) {
			end = len(channels)
		}
		batch := channels[start:end]
		args := make([]any, 0, len(batch)*5)
		valuesFrag := make([]string, 0, len(batch))
		for i, ch := range batch {
			base := i * 5
			valuesFrag = append(valuesFrag, fmt.Sprintf("($%d,$%d,$%d,$%d,$%d)", base+1, base+2, base+3, base+4, base+5))
			args = append(args, profileID, ch.ID, ts, ch.UsedQuota, ch.Status)
		}
		q := `INSERT INTO remote_channel_snapshot
		      (profile_id, remote_channel_id, captured_at, used_quota, status)
		      VALUES ` + strings.Join(valuesFrag, ",") + `
		      ON CONFLICT (profile_id, remote_channel_id, captured_at) DO NOTHING`
		if _, err := tx.Exec(q, args...); err != nil {
			return fmt.Errorf("insert snapshot: %v", err)
		}
	}
	return tx.Commit()
}

// upsertRemoteCurrent writes channel state into remote_channel_current: one
// row per channel. With reconcile, channels present in the table but absent
// from `channels` are deleted, so the local mirror stays exactly in sync with
// what the remote returned.
//
// Only reconcile on a COMPLETE fetch (see mirrorRemoteChannels) — otherwise
// a truncated result would delete rows for channels that still exist but
// weren't in the partial response.
func upsertRemoteCurrent(profileID int64, channels []remoteChannel, reconcile bool) error {
	if profileID <= 0 {
		return nil
	}
	now := time.Now().Unix()

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// UPSERT in chunks. Each row uses 12 params.
	const chunk = 200
	for start := 0; start < len(channels); start += chunk {
		end := start + chunk
		if end > len(channels) {
			end = len(channels)
		}
		batch := channels[start:end]
		args := make([]any, 0, len(batch)*12)
		valuesFrag := make([]string, 0, len(batch))
		for i, ch := range batch {
			b := i * 12
			valuesFrag = append(valuesFrag, fmt.Sprintf(
				"($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
				b+1, b+2, b+3, b+4, b+5, b+6, b+7, b+8, b+9, b+10, b+11, b+12,
			))
			args = append(args,
				profileID, ch.ID, ch.Name, ch.Type, ch.Status,
				ch.Group, ch.Tag, ch.Priority, ch.Weight, ch.Models,
				ch.UsedQuota, ch.CreatedTime,
			)
		}
		q := `INSERT INTO remote_channel_current
		      (profile_id, remote_channel_id, name, type, status, "group", tag,
		       priority, weight, models, used_quota, created_time, updated_at)
		      VALUES ` + strings.Join(valuesFrag, ",")
		// Append updated_at as the last extra param and rewrite the trailing
		// close-paren — simpler: use a fixed updated_at column set to now via
		// COALESCE in ON CONFLICT below. To avoid two SQL variants, just
		// include updated_at in the row-level values.
		q = strings.Replace(q,
			") VALUES ",
			", updated_at) VALUES ",
			-1) // no-op — we already have updated_at in the column list
		// Instead: build columns without updated_at, then upsert with a
		// literal `updated_at=$N` where N is the last param. We tweak by
		// appending ",<now>" to each tuple. Rewrite:
		_ = q
		// Rebuild the query properly with updated_at baked into each row:
		args = args[:0]
		valuesFrag = valuesFrag[:0]
		for i, ch := range batch {
			b := i * 13
			valuesFrag = append(valuesFrag, fmt.Sprintf(
				"($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
				b+1, b+2, b+3, b+4, b+5, b+6, b+7, b+8, b+9, b+10, b+11, b+12, b+13,
			))
			args = append(args,
				profileID, ch.ID, ch.Name, ch.Type, ch.Status,
				ch.Group, ch.Tag, ch.Priority, ch.Weight, ch.Models,
				ch.UsedQuota, ch.CreatedTime, now,
			)
		}
		q = `INSERT INTO remote_channel_current
		     (profile_id, remote_channel_id, name, type, status, "group", tag,
		      priority, weight, models, used_quota, created_time, updated_at)
		     VALUES ` + strings.Join(valuesFrag, ",") + `
		     ON CONFLICT (profile_id, remote_channel_id) DO UPDATE SET
		       name         = EXCLUDED.name,
		       type         = EXCLUDED.type,
		       status       = EXCLUDED.status,
		       "group"      = EXCLUDED."group",
		       -- Seller/vendor tokens cannot set a remote tag, so an empty
		       -- remote tag keeps the studio tag assigned locally.
		       tag          = CASE WHEN COALESCE(EXCLUDED.tag, '') = '' AND (
		                         SELECT api_mode FROM remote_newapi_profile WHERE id = EXCLUDED.profile_id
		                       ) IN ('seller', 'vendor')
		                       THEN remote_channel_current.tag ELSE EXCLUDED.tag END,
		       priority     = EXCLUDED.priority,
		       weight       = EXCLUDED.weight,
		       models       = EXCLUDED.models,
		       used_quota   = EXCLUDED.used_quota,
		       created_time = EXCLUDED.created_time,
		       updated_at   = EXCLUDED.updated_at`
		if _, err := tx.Exec(q, args...); err != nil {
			return fmt.Errorf("upsert current: %v", err)
		}
	}

	// An empty list never reconciles: it would wipe the profile's mirror.
	if !reconcile || len(channels) == 0 {
		return tx.Commit()
	}
	// Reconcile: delete rows for channels that are no longer on the remote.
	// The id set is bound as one array parameter, so tens of thousands of
	// channels stay a single statement.
	ids := make([]int64, len(channels))
	for i, ch := range channels {
		ids[i] = ch.ID
	}
	if _, err := tx.Exec(
		`DELETE FROM remote_channel_current
		  WHERE profile_id=$1 AND NOT (remote_channel_id = ANY($2))`,
		profileID, pq.Array(ids),
	); err != nil {
		return fmt.Errorf("reconcile delete: %v", err)
	}

	return tx.Commit()
}

// remoteSnapshotIntervalDefault: 15-minute cadence gives ~96 samples/day per
// channel — enough for a smooth sparkline, cheap enough for both the DB and
// the remote (one paginated call per profile per interval).
const remoteSnapshotIntervalDefault = 15 * time.Minute
const remoteSnapshotRetentionDefault = 90 * 24 * time.Hour

// remoteSnapshotInflight guards against overlapping sync attempts for a
// given profile — if the previous fetch is still in flight (slow remote),
// don't start another. Interactive fetches from the browser bypass this
// guard entirely; only the background loop respects it.
var (
	remoteSnapshotInflightMu sync.Mutex
	remoteSnapshotInflight   = map[int64]bool{}
)

func remoteSnapshotIntervalFromEnv() time.Duration {
	if s := os.Getenv("REMOTE_SNAPSHOT_INTERVAL_SEC"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 60 {
			return time.Duration(n) * time.Second
		}
	}
	return remoteSnapshotIntervalDefault
}

func remoteSnapshotRetentionFromEnv() time.Duration {
	if s := os.Getenv("REMOTE_SNAPSHOT_RETENTION_DAYS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 1 {
			return time.Duration(n) * 24 * time.Hour
		}
	}
	return remoteSnapshotRetentionDefault
}

// startRemoteSnapshotSync spawns a background goroutine that periodically
// pulls channels from every saved profile and appends a snapshot row per
// channel. Set REMOTE_SNAPSHOT_INTERVAL_SEC=0 (or unset with a value <60)
// to disable via env; anything ≥60 sets a custom cadence.
func startRemoteSnapshotSync() {
	interval := remoteSnapshotIntervalFromEnv()
	log.Printf("[remote-snapshot] sync loop starting, interval=%s", interval)
	go func() {
		// Small stagger on startup so we don't slam every remote in the same
		// second the process comes up.
		time.Sleep(20 * time.Second)
		if IsLeader() {
			syncAllRemoteProfilesOnce()
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		for range t.C {
			if !IsLeader() {
				continue
			}
			syncAllRemoteProfilesOnce()
		}
	}()
}

// syncAllRemoteProfilesOnce iterates every profile and captures one snapshot.
// Failures on any single profile are logged and never abort the loop.
func syncAllRemoteProfilesOnce() {
	rows, err := db.Query(`SELECT id, host, user_id, access_token_enc FROM remote_newapi_profile`)
	if err != nil {
		log.Printf("[remote-snapshot] list profiles: %v", err)
		return
	}
	type prof struct {
		id     int64
		host   string
		userID int64
		enc    string
	}
	profiles := make([]prof, 0)
	for rows.Next() {
		var p prof
		if err := rows.Scan(&p.id, &p.host, &p.userID, &p.enc); err != nil {
			log.Printf("[remote-snapshot] scan profile: %v", err)
			continue
		}
		profiles = append(profiles, p)
	}
	rows.Close()

	for _, p := range profiles {
		token, err := decryptRemoteToken(p.enc)
		if err != nil {
			log.Printf("[remote-snapshot] decrypt token for profile %d: %v", p.id, err)
			continue
		}
		if !startRemoteProfileSync(p.id, p.host, p.userID, token) {
			log.Printf("[remote-snapshot] profile %d still in flight, skipping tick", p.id)
		}
	}
}

// startRemoteProfileSync runs one full channel walk + mirror write for a
// profile in the background, unless one is already in flight for it (the
// cron tick and a budget-limited refresh share remoteSnapshotInflight).
// Reports whether this call started it.
func startRemoteProfileSync(profileID int64, host string, userID int64, token string) bool {
	remoteSnapshotInflightMu.Lock()
	if remoteSnapshotInflight[profileID] {
		remoteSnapshotInflightMu.Unlock()
		return false
	}
	remoteSnapshotInflight[profileID] = true
	remoteSnapshotInflightMu.Unlock()

	go func() {
		defer func() {
			remoteSnapshotInflightMu.Lock()
			delete(remoteSnapshotInflight, profileID)
			remoteSnapshotInflightMu.Unlock()
		}()
		remoteProfileFullSync(profileID, host, userID, token)
	}()
	return true
}

// remoteProfileFullSync walks a profile's whole channel list and writes both
// mirrors. A variable so tests can observe startRemoteProfileSync without a
// real walk.
var remoteProfileFullSync = func(profileID int64, host string, userID int64, token string) {
	// A full walk of a large remote is hundreds of spaced pages plus
	// possible 429 backoff; the in-flight guard keeps a slow walk from
	// overlapping the next tick or refresh.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	channels, total, fetchErr := iterateRemoteChannels(ctx, host, token, userID, 100, nil, remoteBackgroundRateLimitBackoff)
	if fetchErr != nil {
		log.Printf("[remote-snapshot] fetch profile %d (%s): %v", profileID, host, fetchErr)
	}
	if err := mirrorRemoteChannels(profileID, channels, total, fetchErr); err != nil {
		log.Printf("[remote-current] upsert profile %d: %v", profileID, err)
	}
	log.Printf("[remote-snapshot] profile %d: wrote %d of %d rows (fetch error=%t)", profileID, len(channels), total, fetchErr != nil)
}

// startRemoteSnapshotPrune deletes snapshot rows older than the retention
// window. Runs once every 6 hours; the exact cadence isn't important as
// long as the window doesn't drift.
func startRemoteSnapshotPrune() {
	retention := remoteSnapshotRetentionFromEnv()
	log.Printf("[remote-snapshot] prune loop starting, retention=%s", retention)
	go func() {
		// Delay first prune so schema init has clearly finished.
		time.Sleep(2 * time.Minute)
		for {
			if IsLeader() {
				cutoff := time.Now().Add(-retention).Unix()
				res, err := db.Exec(`DELETE FROM remote_channel_snapshot WHERE captured_at < $1`, cutoff)
				if err != nil {
					log.Printf("[remote-snapshot] prune: %v", err)
				} else if n, _ := res.RowsAffected(); n > 0 {
					log.Printf("[remote-snapshot] pruned %d rows older than %s", n, time.Unix(cutoff, 0).UTC().Format(time.RFC3339))
				}
			}
			time.Sleep(6 * time.Hour)
		}
	}()
}

// ---- Scheduled uploads (queue + drip pool) ----

// pendingKeyRow mirrors one row of remote_pending_key. Kept private —
// the encrypted `key_encrypted` column never crosses the API boundary.
type pendingKeyRow struct {
	id           int64
	profileID    int64
	quotaUSD     float64
	note         string
	namePrefix   string
	group        string
	tag          string
	models       string
	priority     int64
	poolSize     int
	status       string
	remoteChID   int64
	attempts     int
	failedReason string
	createdAt    int64
	updatedAt    int64
}

// pendingKeyView is the JSON-safe projection returned to the frontend.
// key is masked to "…" + last 8 alphanumeric chars so a screenshot of the
// queue doesn't leak upstream credentials.
type pendingKeyView struct {
	ID           int64   `json:"id"`
	ProfileID    int64   `json:"profile_id"`
	KeyMasked    string  `json:"key_masked"`
	QuotaUSD     float64 `json:"quota_usd"`
	Note         string  `json:"note"`
	NamePrefix   string  `json:"name_prefix"`
	Group        string  `json:"group"`
	Tag          string  `json:"tag"`
	Models       string  `json:"models"`
	Priority     int64   `json:"priority"`
	PoolSize     int     `json:"pool_size"`
	Status       string  `json:"status"`
	RemoteChID   int64   `json:"remote_channel_id"`
	Attempts     int     `json:"attempts"`
	FailedReason string  `json:"failed_reason,omitempty"`
	// Cumulative usage for the linked remote channel. Populated only
	// for rows with a live remote_channel_current row (active/used
	// keys). UsedQuotaRaw is raw units (500000 = $1); UsedUSD is
	// pre-computed so the UI doesn't have to know the constant.
	UsedQuotaRaw int64   `json:"used_quota_raw"`
	UsedUSD      float64 `json:"used_usd"`
	UploadedBy   int64   `json:"uploaded_by"`
	CreatedAt    int64   `json:"created_at"`
	UpdatedAt    int64   `json:"updated_at"`
}

func pendingKeyHash(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:])
}

// handlePendingKeyEnqueue accepts a batch of keys and stages them into
// remote_pending_key. pool_size=0 uploads immediately on the next
// scheduler tick, >0 respects that many concurrently active. Dedupes by
// (profile_id, key_hash) — a resubmitted key is a no-op.
func handlePendingKeyEnqueue(c *gin.Context) {
	var body struct {
		ProfileID  int64  `json:"profile_id"`
		NamePrefix string `json:"name_prefix"`
		// Channel type integer (newapi constant/channel.go); default
		// 14 = Anthropic. 24 = Gemini is the other one Argus supports.
		Type     int    `json:"type"`
		Group    string `json:"group"`
		Tag      string `json:"tag"`
		Models   string `json:"models"`
		Priority int64  `json:"priority"`
		PoolSize int    `json:"pool_size"`
		// Studio operator switch: when true the row goes into the
		// pool_size=0 "immediate" lane instead of the FIFO pool. Only
		// meaningful for studio operator callers — super admin picks
		// pool_size directly.
		Immediate bool `json:"immediate"`
		Items     []struct {
			Key      string   `json:"key"`
			QuotaUSD *float64 `json:"quota_usd,omitempty"`
			Note     string   `json:"note,omitempty"`
			Priority *int64   `json:"priority,omitempty"`
		} `json:"items"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.ProfileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	// Studio operator scope: force tag = user.studio, wipe any priority the
	// client tried to hand-set (both batch-level and per-item), and pin
	// pool_size to a positive sentinel so the row goes into the new pool
	// FIFO instead of the "immediate upload" path — operators never bypass
	// the throttle. Super admin keeps free control over all these fields.
	if callerNeedsRemoteStudioLock(c) {
		studio := callerStudio(c)
		if studio == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "your account has no studio binding; ask an admin to bind one before uploading keys"})
			return
		}
		// Per-user visibility gate: if this profile is on any allowlist,
		// the caller must appear on it. Prevents an operator who knows a
		// profile_id from bypassing the picker by hand-crafting the payload.
		if visible, err := profileVisibleToUser(c, body.ProfileID); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "visibility check: " + err.Error()})
			return
		} else if !visible {
			c.JSON(http.StatusForbidden, gin.H{"error": "该 profile 未对你开放，请联系管理员"})
			return
		}
		// (profile, studio) rejection: admin has flipped this studio to
		// "not accepting" for the target profile. 403, not 400 — the
		// request is well-formed, it's an authorization decision.
		accepting, err := studioAccepting(body.ProfileID, studio)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "policy check: " + err.Error()})
			return
		}
		if !accepting {
			c.JSON(http.StatusForbidden, gin.H{"error": "该 profile 暂不接收本工作室 key，请联系管理员"})
			return
		}
		body.Tag = studio
		body.Priority = 0
		// immediate=true switches the row to pool_size=0 (the "上普通
		// Key" path — direct upload, no throttle). Otherwise pin to the
		// pool sentinel (1) so operators can't bypass the drip via a
		// large pool_size number. Priority stays 0 in both cases; the
		// scheduler will assign a real priority for pool rows.
		if body.Immediate {
			body.PoolSize = 0
		} else if body.PoolSize <= 0 {
			body.PoolSize = 1
		} else {
			body.PoolSize = 1
		}
		for i := range body.Items {
			body.Items[i].Priority = nil
		}
	}
	if strings.TrimSpace(body.NamePrefix) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name_prefix is required"})
		return
	}
	if strings.TrimSpace(body.Models) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "models is required"})
		return
	}
	if body.PoolSize < 0 || body.PoolSize > 100 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "pool_size must be 0..100"})
		return
	}
	if strings.TrimSpace(body.Group) == "" {
		body.Group = "default"
	}
	if len(body.Items) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no items provided"})
		return
	}
	// Sanity check that the profile exists so the scheduler doesn't have
	// to skip a whole batch later.
	if _, _, _, err := loadRemoteProfileByID(body.ProfileID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile not found or unreadable: " + err.Error()})
		return
	}

	// Default channel type = 14 (Anthropic), matches handleRemoteChannelCreate.
	channelType := body.Type
	if channelType == 0 {
		channelType = 14
	}

	// Uploader identity — set from the JWT user_id claim so studio
	// operators can later filter the queue view to just their own rows.
	// SSO-authenticated users have user_id = 0 (no rs_auth_user row); in
	// that case we still store 0 and the list handler treats it as
	// "unknown uploader, show to everyone in the studio".
	uploadedBy := int64(0)
	if v, ok := c.Get("user_id"); ok {
		if uid, ok := v.(int64); ok {
			uploadedBy = uid
		}
	}

	now := time.Now().Unix()
	inserted, skipped := 0, 0
	for _, it := range body.Items {
		key := strings.TrimSpace(it.Key)
		if key == "" {
			skipped++
			continue
		}
		enc, err := encryptRemoteToken(key)
		if err != nil {
			skipped++
			continue
		}
		hash := pendingKeyHash(key)
		quota := 0.0
		if it.QuotaUSD != nil {
			quota = *it.QuotaUSD
		}
		prio := body.Priority
		if it.Priority != nil && *it.Priority > 0 {
			prio = *it.Priority
		}
		res, err := db.Exec(
			`INSERT INTO remote_pending_key
			 (profile_id, key_hash, key_encrypted, quota_usd, note, name_prefix,
			  group_name, tag, models, priority, pool_size, status, channel_type, uploaded_by, created_at, updated_at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,'pending',$12,$13,$14,$14)
			 ON CONFLICT (profile_id, key_hash) DO NOTHING`,
			body.ProfileID, hash, enc, quota, strings.TrimSpace(it.Note), strings.TrimSpace(body.NamePrefix),
			body.Group, body.Tag, body.Models, prio, body.PoolSize, channelType, uploadedBy, now,
		)
		if err != nil {
			skipped++
			continue
		}
		if n, _ := res.RowsAffected(); n > 0 {
			inserted++
		} else {
			skipped++
		}
	}
	// Nudge the scheduler so pool_size=0 items start uploading now instead
	// of waiting up to 60s for the next tick.
	select {
	case pendingSchedulerNudge <- struct{}{}:
	default:
	}
	c.JSON(http.StatusOK, gin.H{"inserted": inserted, "skipped": skipped, "total": len(body.Items)})
}

func handlePendingKeyList(c *gin.Context) {
	profileID, err := strconv.ParseInt(c.Query("profile_id"), 10, 64)
	if err != nil || profileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	statusFilter := strings.TrimSpace(c.Query("status"))
	// LEFT JOIN into the mirror so active/used rows carry cumulative
	// used_quota. Pending/failed rows have no channel yet so the joined
	// value is NULL → COALESCE to 0.
	q := `SELECT p.id, p.profile_id, p.key_encrypted, p.quota_usd, p.note, p.name_prefix,
	             p.group_name, p.tag, p.models, p.priority, p.pool_size, p.status,
	             p.remote_channel_id, p.attempts, p.failed_reason,
	             COALESCE(p.uploaded_by, 0),
	             COALESCE(rc.used_quota, 0),
	             p.created_at, p.updated_at
	        FROM remote_pending_key p
	        LEFT JOIN remote_channel_current rc
	          ON rc.profile_id = p.profile_id
	         AND rc.remote_channel_id = p.remote_channel_id
	       WHERE p.profile_id = $1`
	args := []any{profileID}
	if statusFilter != "" {
		q += " AND p.status = $" + strconv.Itoa(len(args)+1)
		args = append(args, statusFilter)
	}
	// Studio operator only ever sees their own studio's rows. Empty studio
	// on their JWT is a config error — surface it instead of silently
	// returning an empty list, so admin can fix the binding.
	//
	// Additionally, when the caller has a local user_id (rs_auth_user
	// row), filter to rows they uploaded. Pre-migration rows have
	// uploaded_by = 0 and are shown to everyone in the studio as a
	// permissive fallback; new rows land with the enqueuer's user_id
	// and become invisible to other operators in the same studio.
	if callerNeedsRemoteStudioLock(c) {
		studio := callerStudio(c)
		if studio == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "your account has no studio binding; ask an admin to bind one before viewing the queue"})
			return
		}
		q += " AND p.tag = $" + strconv.Itoa(len(args)+1)
		args = append(args, studio)
		if v, ok := c.Get("user_id"); ok {
			if uid, ok := v.(int64); ok && uid > 0 {
				q += " AND (p.uploaded_by = 0 OR p.uploaded_by = $" + strconv.Itoa(len(args)+1) + ")"
				args = append(args, uid)
			}
		}
	}
	q += " ORDER BY p.id DESC LIMIT 2000"

	rows, err := db.Query(q, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()
	out := make([]pendingKeyView, 0)
	for rows.Next() {
		var (
			r          pendingKeyRow
			enc        string
			uploadedBy int64
			usedQuota  int64
		)
		if err := rows.Scan(&r.id, &r.profileID, &enc, &r.quotaUSD, &r.note, &r.namePrefix,
			&r.group, &r.tag, &r.models, &r.priority, &r.poolSize, &r.status,
			&r.remoteChID, &r.attempts, &r.failedReason,
			&uploadedBy, &usedQuota,
			&r.createdAt, &r.updatedAt); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		// Decrypt just so we can mask — never leaves the process.
		masked := "***"
		if k, err := decryptRemoteToken(enc); err == nil {
			masked = maskKey(k)
		}
		usedUSD := 0.0
		if usedQuota > 0 {
			usedUSD = roundTo(float64(usedQuota)/quotaPerUnit, 6)
		}
		out = append(out, pendingKeyView{
			ID: r.id, ProfileID: r.profileID, KeyMasked: masked,
			QuotaUSD: r.quotaUSD, Note: r.note, NamePrefix: r.namePrefix,
			Group: r.group, Tag: r.tag, Models: r.models, Priority: r.priority,
			PoolSize: r.poolSize, Status: r.status, RemoteChID: r.remoteChID,
			Attempts: r.attempts, FailedReason: r.failedReason,
			UsedQuotaRaw: usedQuota, UsedUSD: usedUSD,
			UploadedBy: uploadedBy,
			CreatedAt:  r.createdAt, UpdatedAt: r.updatedAt,
		})
	}
	c.JSON(http.StatusOK, gin.H{"items": out})
}

// ---- Handler: per-(profile, studio) accept/reject policy ----

// studioPolicyView is what the queue panel renders — one row per known
// studio + whether it may enqueue new keys. `has_row` distinguishes
// "explicitly configured" (there's a row in remote_studio_policy) from
// "implicit default" (accepting because no row exists yet). Frontend
// uses that to show "Accepting (default)" vs "Accepting" / "Rejected".
type studioPolicyView struct {
	Studio        string `json:"studio"`
	AcceptingKeys bool   `json:"accepting_keys"`
	HasRow        bool   `json:"has_row"`
	UpdatedAt     int64  `json:"updated_at"`
}

// handleStudioPolicyList unions the studios seen on this profile
// (distinct tag of remote_pending_key) with any explicit policy rows,
// so the admin can flip a studio that has never uploaded a key too. The
// missing-row shape maps to accepting=true so operators default to open.
func handleStudioPolicyList(c *gin.Context) {
	profileID, err := strconv.ParseInt(c.Query("profile_id"), 10, 64)
	if err != nil || profileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	// Collect all known studios: policy rows first (so admin can list a
	// studio they explicitly rejected before it ever tried to enqueue),
	// then any pending_key.tag we've seen. Empty tags are skipped.
	knownStudios := make(map[string]bool)
	policyMap := make(map[string]studioPolicyView)
	if rows, err := db.Query(
		`SELECT studio, accepting_keys, updated_at
		   FROM remote_studio_policy WHERE profile_id=$1`,
		profileID,
	); err == nil {
		for rows.Next() {
			var s string
			var acc bool
			var upd int64
			if err := rows.Scan(&s, &acc, &upd); err != nil {
				continue
			}
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			knownStudios[s] = true
			policyMap[s] = studioPolicyView{Studio: s, AcceptingKeys: acc, HasRow: true, UpdatedAt: upd}
		}
		rows.Close()
	}
	if rows, err := db.Query(
		`SELECT DISTINCT tag FROM remote_pending_key
		  WHERE profile_id=$1 AND tag<>''`,
		profileID,
	); err == nil {
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				continue
			}
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			knownStudios[s] = true
		}
		rows.Close()
	}
	out := make([]studioPolicyView, 0, len(knownStudios))
	for s := range knownStudios {
		if v, ok := policyMap[s]; ok {
			out = append(out, v)
			continue
		}
		out = append(out, studioPolicyView{Studio: s, AcceptingKeys: true, HasRow: false})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Studio < out[j].Studio })
	c.JSON(http.StatusOK, gin.H{"items": out})
}

// handleStudioPolicyUpsert flips the accepting flag. Passing accepting=true
// with an already-missing row is still an upsert (a no-op effectively —
// the row now exists but says "accepting"), which is fine and simpler
// than a special path.
func handleStudioPolicyUpsert(c *gin.Context) {
	var body struct {
		ProfileID     int64  `json:"profile_id"`
		Studio        string `json:"studio"`
		AcceptingKeys bool   `json:"accepting_keys"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	body.Studio = strings.TrimSpace(body.Studio)
	if body.ProfileID <= 0 || body.Studio == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id and studio are required"})
		return
	}
	now := time.Now().Unix()
	if _, err := db.Exec(
		`INSERT INTO remote_studio_policy (profile_id, studio, accepting_keys, updated_at)
		 VALUES ($1,$2,$3,$4)
		 ON CONFLICT (profile_id, studio) DO UPDATE
		   SET accepting_keys=EXCLUDED.accepting_keys, updated_at=EXCLUDED.updated_at`,
		body.ProfileID, body.Studio, body.AcceptingKeys, now,
	); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// ---- Handlers: per-profile visibility allowlist ----

// handleProfileVisibilityList returns the rs_auth_user ids currently
// allowlisted on the given profile plus a lookup of role=3 users the admin
// might add. Empty items → "visible to all remote_studio_operator users".
func handleProfileVisibilityList(c *gin.Context) {
	profileID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || profileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid profile id"})
		return
	}
	ids := make([]int64, 0)
	rows, err := db.Query(
		`SELECT user_id FROM remote_profile_visibility WHERE profile_id=$1 ORDER BY user_id ASC`,
		profileID,
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	// Also return the set of remote_studio_operator users so the admin UI
	// can render a picker without a second round-trip. Only id / username /
	// studio — status/dates aren't relevant for the allowlist picker.
	type opUser struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
		Studio   string `json:"studio"`
	}
	users := make([]opUser, 0)
	uRows, uErr := db.Query(
		`SELECT id, username, COALESCE(studio, '')
		   FROM rs_auth_user
		  WHERE role = $1 AND status = 1
		  ORDER BY username ASC`,
		minRemoteStudioOperatorRole,
	)
	if uErr == nil {
		for uRows.Next() {
			var u opUser
			if err := uRows.Scan(&u.ID, &u.Username, &u.Studio); err == nil {
				users = append(users, u)
			}
		}
		uRows.Close()
	}
	c.JSON(http.StatusOK, gin.H{"allowlist": ids, "operators": users})
}

// handleProfileVisibilitySet replaces the allowlist for a profile with the
// posted set of rs_auth_user ids. Empty array clears the allowlist and the
// profile falls back to "visible to all". Non-role=3 ids are silently
// dropped (the picker only ever surfaces role=3 users, but we guard here
// too in case an admin crafts the payload directly).
func handleProfileVisibilitySet(c *gin.Context) {
	profileID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || profileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid profile id"})
		return
	}
	var body struct {
		UserIDs []int64 `json:"user_ids"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// Filter out anything that isn't an active role=3 user so a stale UI
	// selection can't accidentally allowlist an admin (which would be a
	// no-op but wastes a row) or a disabled account.
	valid := make([]int64, 0, len(body.UserIDs))
	if len(body.UserIDs) > 0 {
		// Build the IN clause via placeholders to keep the query prepared.
		args := make([]any, 0, len(body.UserIDs)+2)
		args = append(args, minRemoteStudioOperatorRole, 1) // role, status
		placeholders := make([]string, len(body.UserIDs))
		for i, id := range body.UserIDs {
			placeholders[i] = "$" + strconv.Itoa(i+3)
			args = append(args, id)
		}
		q := "SELECT id FROM rs_auth_user WHERE role=$1 AND status=$2 AND id IN (" + strings.Join(placeholders, ",") + ")"
		rows, err := db.Query(q, args...)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err == nil {
				valid = append(valid, id)
			}
		}
		rows.Close()
	}
	// Replace-set semantics: wipe and reinsert in a transaction so an
	// operator can't see a torn state (empty allowlist → briefly visible to
	// all users) between the DELETE and INSERT.
	tx, err := db.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM remote_profile_visibility WHERE profile_id=$1`, profileID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	now := time.Now().Unix()
	for _, id := range valid {
		if _, err := tx.Exec(
			`INSERT INTO remote_profile_visibility (profile_id, user_id, created_at) VALUES ($1,$2,$3)
			 ON CONFLICT DO NOTHING`,
			profileID, id, now,
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "allowlist": valid})
}

// studioAccepting returns whether the (profile, studio) pair may
// enqueue new keys. Missing row = true (open by default).
func studioAccepting(profileID int64, studio string) (bool, error) {
	studio = strings.TrimSpace(studio)
	if studio == "" {
		return true, nil
	}
	var acc bool
	err := db.QueryRow(
		`SELECT accepting_keys FROM remote_studio_policy
		  WHERE profile_id=$1 AND studio=$2`,
		profileID, studio,
	).Scan(&acc)
	if err == sql.ErrNoRows {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return acc, nil
}

// studioExplicitlyAccepting is the strict variant used by V2 direct uploads
// from non-admin callers: only an existing (profile, studio) row with
// accepting_keys=true allows delivery. Missing row = false.
func studioExplicitlyAccepting(profileID int64, studio string) (bool, error) {
	studio = strings.TrimSpace(studio)
	if studio == "" {
		return false, nil
	}
	var acc bool
	err := db.QueryRow(
		`SELECT accepting_keys FROM remote_studio_policy
		  WHERE profile_id=$1 AND studio=$2`,
		profileID, studio,
	).Scan(&acc)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return acc, nil
}

func handlePendingKeyDelete(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	// Never let a caller cancel a key that's currently attached to a
	// live remote channel — that would leak the row without cleanup.
	// Studio operator additionally may only cancel rows tagged with their
	// own studio; a stray attempt at someone else's row yields deleted:0
	// (idempotent no-op, no info leak).
	if callerNeedsRemoteStudioLock(c) {
		studio := callerStudio(c)
		if studio == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "your account has no studio binding; ask an admin to bind one before canceling queue entries"})
			return
		}
		res, err := db.Exec(
			`DELETE FROM remote_pending_key
			  WHERE id=$1 AND tag=$2 AND status IN ('pending','failed')`,
			id, studio,
		)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		n, _ := res.RowsAffected()
		c.JSON(http.StatusOK, gin.H{"deleted": n})
		return
	}
	res, err := db.Exec(
		`DELETE FROM remote_pending_key WHERE id=$1 AND status IN ('pending','failed')`,
		id,
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	n, _ := res.RowsAffected()
	c.JSON(http.StatusOK, gin.H{"deleted": n})
}

// handleVertexChannelCreate uploads one or more Vertex AI service-account
// JSON files to the remote as newapi channels (channel_type = 41). Runs
// synchronously, one channel per JSON — Vertex batches are small (usually
// under 10 SAs) and serial makes each error attributable.
//
// Bypasses remote_pending_key deliberately. The pending pipeline only
// carries the (key_encrypted, group, models, channel_type) columns; adding
// `other` (deployment region) + `settings` (vertex_key_type) would
// require a schema+scheduler expansion that isn't worth it for a channel
// type that only ever needs immediate creation. Trade-off: uploaded
// Vertex channels don't show up in "上传队列" or the studio operator's
// "我的远程渠道" filter until the 15-min snapshot cron (or the "获取
// 用量" button) refreshes the mirror.
//
// Studio operator scope matches the pending path:
//   - tag is forced to the caller's studio (never trust body.Tag)
//   - (profile, studio) accept policy blocks 403 if disabled
//   - priority is always 0 for studio operators
func handleVertexChannelCreate(c *gin.Context) {
	var body struct {
		ProfileID  int64  `json:"profile_id"`
		NamePrefix string `json:"name_prefix"`
		Models     string `json:"models"`
		Group      string `json:"group"`
		Tag        string `json:"tag"`
		Region     string `json:"region"`
		// KeyType selects Vertex auth mode: "json" (default) uploads
		// Service Account JSONs, "api_key" uploads plain Vertex Express
		// API keys. Written into channel.settings as {"vertex_key_type": ...},
		// which the Vertex adaptor reads to pick between Bearer-token and
		// ?key= URL auth (relay/channel/vertex/adaptor.go).
		KeyType string `json:"key_type"`
		Items   []struct {
			// KeyJSON is used when KeyType == "json"; Key is used when
			// KeyType == "api_key". Exactly one is required per item.
			KeyJSON  json.RawMessage `json:"key_json,omitempty"`
			Key      string          `json:"key,omitempty"`
			QuotaUSD *float64        `json:"quota_usd,omitempty"`
			Note     string          `json:"note,omitempty"`
		} `json:"items"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	body.NamePrefix = strings.TrimSpace(body.NamePrefix)
	body.Models = strings.TrimSpace(body.Models)
	body.Group = strings.TrimSpace(body.Group)
	body.Region = strings.TrimSpace(body.Region)
	body.KeyType = strings.TrimSpace(body.KeyType)
	if body.KeyType == "" {
		body.KeyType = "json"
	}
	if body.KeyType != "json" && body.KeyType != "api_key" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "key_type must be 'json' or 'api_key'"})
		return
	}
	if body.ProfileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	if body.NamePrefix == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name_prefix is required"})
		return
	}
	if body.Models == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "models is required"})
		return
	}
	if body.Region == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "region is required"})
		return
	}
	if body.Group == "" {
		body.Group = "default"
	}
	if len(body.Items) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no items provided"})
		return
	}

	// Same studio-lock as handlePendingKeyEnqueue — tag is fixed to the
	// caller's studio, accept-policy blocks upload, priority forced to 0.
	if callerNeedsRemoteStudioLock(c) {
		studio := callerStudio(c)
		if studio == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "your account has no studio binding; ask an admin to bind one before uploading keys"})
			return
		}
		accepting, err := studioAccepting(body.ProfileID, studio)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "policy check: " + err.Error()})
			return
		}
		if !accepting {
			c.JSON(http.StatusForbidden, gin.H{"error": "该 profile 暂不接收本工作室 key，请联系管理员"})
			return
		}
		body.Tag = studio
	}

	host, userID, token, err := loadRemoteProfileByID(body.ProfileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Same uploader-identity capture as handlePendingKeyEnqueue — 0 for
	// SSO callers without an rs_auth_user row. Written into the
	// attribution row below so 我的远程渠道 can filter Vertex uploads
	// the same way it filters Anthropic/Gemini ones.
	uploadedBy := int64(0)
	if v, ok := c.Get("user_id"); ok {
		if uid, ok := v.(int64); ok {
			uploadedBy = uid
		}
	}

	// settingsJSON is written verbatim into channel.settings on the newapi
	// side. Vertex adaptor branches on vertex_key_type: "json" expects a
	// Service Account JSON in channel.key and does Bearer-token auth;
	// "api_key" expects a plain API key string in channel.key and
	// appends ?key=<...> to the Google endpoint.
	var settingsJSON string
	if body.KeyType == "api_key" {
		settingsJSON = `{"vertex_key_type":"api_key"}`
	} else {
		settingsJSON = `{"vertex_key_type":"json"}`
	}

	// Cap the whole batch at 90s so a partial success still returns
	// something useful. Per-upload timeout inside uploadOneKeyToRemote
	// is 45s; realistically a batch of ≤10 finishes well inside that.
	ctx, cancel := context.WithTimeout(c.Request.Context(), 90*time.Second)
	defer cancel()

	results := make([]gin.H, 0, len(body.Items))
	okCount := 0
	for idx, it := range body.Items {
		// Resolve the channel.key string. JSON mode ships the SA JSON
		// verbatim (byte-stable round-trip so downstream tooling can
		// parse it back); API-key mode ships the plain API key string.
		var keyStr string
		if body.KeyType == "api_key" {
			keyStr = strings.TrimSpace(it.Key)
			if keyStr == "" {
				results = append(results, gin.H{
					"index": idx,
					"ok":    false,
					"error": "api_key mode requires non-empty key",
				})
				continue
			}
		} else {
			if len(it.KeyJSON) == 0 {
				results = append(results, gin.H{
					"index": idx,
					"ok":    false,
					"error": "json mode requires key_json",
				})
				continue
			}
			// Validate the SA JSON parses. We don't require specific
			// fields (client_email, private_key, etc.) — that's newapi's
			// problem; we just guard against garbage that would fail
			// the upstream POST with a confusing error.
			var probe map[string]any
			if err := json.Unmarshal(it.KeyJSON, &probe); err != nil {
				results = append(results, gin.H{
					"index": idx,
					"ok":    false,
					"error": "invalid service account JSON: " + err.Error(),
				})
				continue
			}
			keyStr = strings.TrimSpace(string(it.KeyJSON))
		}
		chID, err := uploadOneKeyToRemote(ctx, uploadOneKeyParams{
			Host:       host,
			Token:      token,
			UserID:     userID,
			ProfileID:  body.ProfileID,
			Key:        keyStr,
			NamePrefix: body.NamePrefix,
			Type:       41, // constant/channel.go ChannelTypeVertexAi
			Models:     body.Models,
			Group:      body.Group,
			Tag:        body.Tag,
			Priority:   0,
			Other:      body.Region,
			Settings:   settingsJSON,
			QuotaUSD:   it.QuotaUSD,
			Note:       it.Note,
		})
		if err != nil {
			results = append(results, gin.H{
				"index": idx,
				"ok":    false,
				"error": err.Error(),
			})
			continue
		}

		// Attribution row into remote_pending_key so 我的远程渠道 and
		// 上传队列 pick up this Vertex upload the same way they pick up
		// Anthropic/Gemini ones. status='active' + activated_at=now
		// tells the scheduler it's already done (no re-upload attempt);
		// pool_size=0 keeps it out of the pool refill logic. The
		// (profile_id, key_hash) uniqueness prevents duplicate rows if
		// the same SA JSON is uploaded twice.
		noteStr := strings.TrimSpace(it.Note)
		quota := 0.0
		if it.QuotaUSD != nil {
			quota = *it.QuotaUSD
		}
		enc, encErr := encryptRemoteToken(keyStr)
		if encErr == nil {
			nowTS := time.Now().Unix()
			if _, err := db.Exec(
				`INSERT INTO remote_pending_key
				 (profile_id, key_hash, key_encrypted, quota_usd, note, name_prefix,
				  group_name, tag, models, priority, pool_size, status, channel_type, uploaded_by,
				  remote_channel_id, activated_at, created_at, updated_at)
				 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,0,0,'active',41,$10,$11,$12,$12,$12)
				 ON CONFLICT (profile_id, key_hash) DO UPDATE SET
				   remote_channel_id = EXCLUDED.remote_channel_id,
				   status            = 'active',
				   activated_at      = EXCLUDED.activated_at,
				   uploaded_by       = EXCLUDED.uploaded_by,
				   tag               = EXCLUDED.tag,
				   updated_at        = EXCLUDED.updated_at,
				   failed_reason     = ''`,
				body.ProfileID, pendingKeyHash(keyStr), enc, quota, noteStr, body.NamePrefix,
				body.Group, body.Tag, body.Models, uploadedBy,
				chID, nowTS,
			); err != nil {
				log.Printf("[vertex-create] attribution insert profile=%d channel=%d: %v", body.ProfileID, chID, err)
			}
			// Per-channel credential blob, keyed on (profile_id, remote_channel_id).
			// Lets an operator/admin trace a specific Vertex channel back to the
			// exact SA JSON or API key it was uploaded with, without hash-matching
			// through remote_pending_key. On conflict (same channel re-uploaded)
			// the newer credential wins — matches the attribution row behaviour.
			if _, err := db.Exec(
				`INSERT INTO remote_channel_credential
				 (profile_id, remote_channel_id, channel_type, key_type, key_encrypted,
				  region, settings_json, uploaded_by, created_at, updated_at)
				 VALUES ($1,$2,41,$3,$4,$5,$6,$7,$8,$8)
				 ON CONFLICT (profile_id, remote_channel_id) DO UPDATE SET
				   channel_type   = EXCLUDED.channel_type,
				   key_type       = EXCLUDED.key_type,
				   key_encrypted  = EXCLUDED.key_encrypted,
				   region         = EXCLUDED.region,
				   settings_json  = EXCLUDED.settings_json,
				   uploaded_by    = EXCLUDED.uploaded_by,
				   updated_at     = EXCLUDED.updated_at`,
				body.ProfileID, chID, body.KeyType, enc,
				body.Region, settingsJSON, uploadedBy, nowTS,
			); err != nil {
				log.Printf("[vertex-create] credential insert profile=%d channel=%d: %v", body.ProfileID, chID, err)
			}
		} else {
			log.Printf("[vertex-create] encrypt key for attribution profile=%d channel=%d: %v", body.ProfileID, chID, encErr)
		}

		results = append(results, gin.H{
			"index":      idx,
			"ok":         true,
			"channel_id": chID,
		})
		okCount++
	}
	c.JSON(http.StatusOK, gin.H{
		"results": results,
		"ok":      okCount,
		"total":   len(body.Items),
	})
}

// handleAzureChannelCreate uploads one or more Azure OpenAI API keys to the
// remote as newapi channels (channel_type = 3). Runs synchronously, one
// channel per key — Azure batches are small and serial makes each error
// attributable.
//
// Bypasses remote_pending_key for the same reason as Vertex: Azure needs a
// per-batch base_url (resource endpoint) plus `other` (api version) that the
// pending pipeline doesn't carry. Trade-off is identical: uploaded channels
// don't show up in "上传队列" until the mirror refreshes.
func handleAzureChannelCreate(c *gin.Context) {
	var body struct {
		ProfileID  int64  `json:"profile_id"`
		NamePrefix string `json:"name_prefix"`
		Models     string `json:"models"`
		Group      string `json:"group"`
		Tag        string `json:"tag"`
		BaseURL    string `json:"base_url"`
		APIVersion string `json:"api_version"`
		Items      []struct {
			Key      string   `json:"key"`
			QuotaUSD *float64 `json:"quota_usd,omitempty"`
			Note     string   `json:"note,omitempty"`
		} `json:"items"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	body.NamePrefix = strings.TrimSpace(body.NamePrefix)
	body.Models = strings.TrimSpace(body.Models)
	body.Group = strings.TrimSpace(body.Group)
	body.BaseURL = strings.TrimSpace(body.BaseURL)
	body.APIVersion = strings.TrimSpace(body.APIVersion)
	if body.ProfileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	if body.NamePrefix == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name_prefix is required"})
		return
	}
	if body.Models == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "models is required"})
		return
	}
	if body.BaseURL == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "base_url is required (e.g. https://<resource>.openai.azure.com)"})
		return
	}
	if body.APIVersion == "" {
		// Match new-api's AZURE_DEFAULT_API_VERSION so batch-created channels
		// behave identically to admin-UI-created ones.
		body.APIVersion = "2025-04-01-preview"
	}
	if body.Group == "" {
		body.Group = "openai"
	}
	if len(body.Items) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no items provided"})
		return
	}

	if callerNeedsRemoteStudioLock(c) {
		studio := callerStudio(c)
		if studio == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "your account has no studio binding; ask an admin to bind one before uploading keys"})
			return
		}
		accepting, err := studioAccepting(body.ProfileID, studio)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "policy check: " + err.Error()})
			return
		}
		if !accepting {
			c.JSON(http.StatusForbidden, gin.H{"error": "该 profile 暂不接收本工作室 key，请联系管理员"})
			return
		}
		body.Tag = studio
	}

	host, userID, token, err := loadRemoteProfileByID(body.ProfileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	uploadedBy := int64(0)
	if v, ok := c.Get("user_id"); ok {
		if uid, ok := v.(int64); ok {
			uploadedBy = uid
		}
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 90*time.Second)
	defer cancel()

	results := make([]gin.H, 0, len(body.Items))
	okCount := 0
	for idx, it := range body.Items {
		keyStr := strings.TrimSpace(it.Key)
		if keyStr == "" {
			results = append(results, gin.H{
				"index": idx,
				"ok":    false,
				"error": "empty key",
			})
			continue
		}
		chID, err := uploadOneKeyToRemote(ctx, uploadOneKeyParams{
			Host:       host,
			Token:      token,
			UserID:     userID,
			ProfileID:  body.ProfileID,
			Key:        keyStr,
			NamePrefix: body.NamePrefix,
			Type:       3, // constant/channel.go ChannelTypeAzure
			Models:     body.Models,
			Group:      body.Group,
			Tag:        body.Tag,
			Priority:   0,
			BaseURL:    body.BaseURL,
			Other:      body.APIVersion,
			QuotaUSD:   it.QuotaUSD,
			Note:       it.Note,
		})
		if err != nil {
			results = append(results, gin.H{
				"index": idx,
				"ok":    false,
				"error": err.Error(),
			})
			continue
		}

		// Attribution row mirrors handleVertexChannelCreate so 我的远程渠道
		// and 上传队列 render Azure uploads consistently.
		noteStr := strings.TrimSpace(it.Note)
		quota := 0.0
		if it.QuotaUSD != nil {
			quota = *it.QuotaUSD
		}
		enc, encErr := encryptRemoteToken(keyStr)
		if encErr == nil {
			nowTS := time.Now().Unix()
			if _, err := db.Exec(
				`INSERT INTO remote_pending_key
				 (profile_id, key_hash, key_encrypted, quota_usd, note, name_prefix,
				  group_name, tag, models, priority, pool_size, status, channel_type, uploaded_by,
				  remote_channel_id, activated_at, created_at, updated_at)
				 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,0,0,'active',3,$10,$11,$12,$12,$12)
				 ON CONFLICT (profile_id, key_hash) DO UPDATE SET
				   remote_channel_id = EXCLUDED.remote_channel_id,
				   status            = 'active',
				   activated_at      = EXCLUDED.activated_at,
				   uploaded_by       = EXCLUDED.uploaded_by,
				   tag               = EXCLUDED.tag,
				   updated_at        = EXCLUDED.updated_at,
				   failed_reason     = ''`,
				body.ProfileID, pendingKeyHash(keyStr), enc, quota, noteStr, body.NamePrefix,
				body.Group, body.Tag, body.Models, uploadedBy,
				chID, nowTS,
			); err != nil {
				log.Printf("[azure-create] attribution insert profile=%d channel=%d: %v", body.ProfileID, chID, err)
			}
		} else {
			log.Printf("[azure-create] encrypt key for attribution profile=%d channel=%d: %v", body.ProfileID, chID, encErr)
		}

		results = append(results, gin.H{
			"index":      idx,
			"ok":         true,
			"channel_id": chID,
		})
		okCount++
	}
	c.JSON(http.StatusOK, gin.H{
		"results": results,
		"ok":      okCount,
		"total":   len(body.Items),
	})
}

// awsBedrockClaudeModelBase maps the friendly model names advertised on the
// channel to their region-agnostic Bedrock model ids. buildAwsBedrockModelMapping
// prepends a cross-region inference prefix (global./us./eu./apac.) to each id.
// Kept as an ordered slice so the generated mapping is deterministic. The exact
// suffixes (-v1, -v1:0, none) are the real Bedrock model ids and intentionally
// inconsistent across models.
var awsBedrockClaudeModelBase = []struct{ Name, ID string }{
	{"claude-haiku-4-5-20251001", "anthropic.claude-haiku-4-5-20251001-v1:0"},
	{"claude-sonnet-4-5-20250929", "anthropic.claude-sonnet-4-5-20250929-v1:0"},
	{"claude-sonnet-4-6", "anthropic.claude-sonnet-4-6"},
	{"claude-opus-4-5-20251101", "anthropic.claude-opus-4-5-20251101-v1:0"},
	{"claude-opus-4-6", "anthropic.claude-opus-4-6-v1"},
	{"claude-opus-4-1-20250805", "anthropic.claude-opus-4-1-20250805-v1:0"},
	{"claude-opus-5", "anthropic.claude-opus-5"},
	{"claude-sonnet-5", "anthropic.claude-sonnet-5"},
	{"claude-opus-4-7", "anthropic.claude-opus-4-7"},
	{"claude-opus-4-8", "anthropic.claude-opus-4-8"},
	{"claude-fable-5", "anthropic.claude-fable-5"},
}

// awsBedrockDefaultModelPrefix is the cross-region inference prefix used when
// a caller doesn't specify one. "global" is the global inference profile,
// which routes to whichever region has capacity; the batch-create flow
// defaults to it and lets the operator override with us/eu/apac.
const awsBedrockDefaultModelPrefix = "global"

// awsBedrockRegionPrefix derives the Bedrock cross-region inference prefix from
// an AWS region id. Mirrors new-api's awsRegionCrossModelPrefixMap
// (relay/channel/aws/constants.go): us→us, eu→eu, ap→apac. Unknown leading
// segments pass through verbatim so uncommon regions still get a best-effort
// prefix rather than an empty one.
func awsBedrockRegionPrefix(region string) string {
	seg := region
	if i := strings.Index(region, "-"); i > 0 {
		seg = region[:i]
	}
	switch seg {
	case "us":
		return "us"
	case "eu":
		return "eu"
	case "ap":
		return "apac"
	default:
		return seg
	}
}

// buildAwsBedrockModelMapping returns the channel.model_mapping JSON string for
// the given cross-region inference prefix, e.g. prefix "global" →
// {"claude-opus-4-6":"global.anthropic.claude-opus-4-6-v1", ...}. Callers that
// derive the prefix from an AWS region pass awsBedrockRegionPrefix(region);
// the batch-create flow passes "global" (or an operator override) directly.
func buildAwsBedrockModelMapping(prefix string) (string, error) {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		prefix = awsBedrockDefaultModelPrefix
	}
	mapping := make(map[string]string, len(awsBedrockClaudeModelBase))
	for _, m := range awsBedrockClaudeModelBase {
		mapping[m.Name] = prefix + "." + m.ID
	}
	b, err := json.Marshal(mapping)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// openRouterClaudeModelBase maps the friendly Claude model names advertised on
// the channel to their OpenRouter slugs. OpenRouter addresses Anthropic models
// as "anthropic/<name>" and needs no cross-region prefix, so the mapping is a
// straight friendly→slug translation. Kept as an ordered slice so the generated
// mapping is deterministic.
var openRouterClaudeModelBase = []struct{ Name, ID string }{
	{"claude-opus-4-8", "anthropic/claude-opus-4-8"},
	{"claude-opus-4-7", "anthropic/claude-opus-4-7"},
	{"claude-sonnet-4-6", "anthropic/claude-sonnet-4-6"},
	{"claude-opus-4-6", "anthropic/claude-opus-4-6"},
	{"claude-haiku-4-5-20251001", "anthropic/claude-haiku-4-5-20251001"},
	{"claude-sonnet-4-5-20250929", "anthropic/claude-sonnet-4-5-20250929"},
	{"claude-opus-4-5-20251101", "anthropic/claude-opus-4-5-20251101"},
	{"claude-fable-5", "anthropic/claude-fable-5"},
	{"claude-sonnet-5", "anthropic/claude-sonnet-5"},
	{"claude-opus-5", "anthropic/claude-opus-5"},
}

// buildOpenRouterModelMapping returns the channel.model_mapping JSON string that
// maps the org's friendly Claude names onto OpenRouter's anthropic/* slugs, e.g.
// {"claude-opus-4-8":"anthropic/claude-opus-4-8", ...}. Unlike Bedrock there is
// no region / inference-profile prefix.
func buildOpenRouterModelMapping() (string, error) {
	mapping := make(map[string]string, len(openRouterClaudeModelBase))
	for _, m := range openRouterClaudeModelBase {
		mapping[m.Name] = m.ID
	}
	b, err := json.Marshal(mapping)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// openRouterParamOverride pins OpenRouter requests to Anthropic's own upstream
// (no reseller fallbacks) for anthropic/claude* models. Written to
// channel.param_override on batch create so every OpenRouter channel routes
// straight through to Anthropic instead of OpenRouter's cheapest reseller.
const openRouterParamOverride = `{"operations":[{"mode":"set","path":"provider","logic":"AND","value":{"only":["anthropic"],"allow_fallbacks":false},"conditions":[{"mode":"prefix","path":"upstream_model","value":"anthropic/claude"}]}]}`

// openRouterChannelType / openRouterAnthropicBaseURL define how an OpenRouter
// preset is persisted. The operator selects the OpenRouter preset (type 20) at
// request time, but the channel is stored as an Anthropic-type (14) channel
// pointed at OpenRouter's endpoint: new-api then speaks the native Anthropic
// /v1/messages wire format while the base URL redirects that traffic to
// OpenRouter, where openRouterParamOverride pins routing to Anthropic's own
// upstream. Mirrors the manual channel layout on newapi_zl.
const (
	openRouterChannelType      = 14
	openRouterAnthropicBaseURL = "https://openrouter.ai/api"
)

// openRouterOpenAIPresetType is the batch-create / local-pool preset code for
// "OpenRouter (OpenAI)". It is NOT a new-api channel type — the Claude preset
// already owns 20 — so it only keys preset resolution (default models, group,
// studio type limits). The channel itself is stored as a native OpenRouter
// channel (openRouterOpenAIChannelType = 20), which new-api relays with the
// OpenAI wire format against its default https://openrouter.ai/api base URL.
const (
	openRouterOpenAIPresetType  = 1020
	openRouterOpenAIChannelType = 20
)

// openRouterOpenAIParamOverride pins OpenRouter requests for openai/* models to
// OpenAI's own upstream (no reseller fallbacks), mirroring
// openRouterParamOverride for the Claude preset.
const openRouterOpenAIParamOverride = `{"operations":[{"mode":"set","path":"provider","logic":"AND","value":{"only":["openai"],"allow_fallbacks":false},"conditions":[{"mode":"prefix","path":"upstream_model","value":"openai/"}]}]}`

// buildOpenRouterOpenAIModelMapping maps each advertised OpenAI model name onto
// its OpenRouter slug ("gpt-5.5" → "openai/gpt-5.5"). Derived from the active
// model list rather than a fixed table so a model added to the runtime-editable
// default list is routable without a code change. Names that already carry a
// vendor prefix are left unmapped.
func buildOpenRouterOpenAIModelMapping(models []string) (string, error) {
	mapping := make(map[string]string, len(models))
	for _, m := range models {
		m = strings.TrimSpace(m)
		if m == "" || strings.Contains(m, "/") {
			continue
		}
		mapping[m] = "openai/" + m
	}
	b, err := json.Marshal(mapping)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// handleAwsChannelCreate uploads one or more AWS Bedrock credentials to the
// remote as newapi channels (channel_type = 33). Runs synchronously, one
// channel per credential — AWS batches are small and serial makes each error
// attributable.
//
// Bypasses remote_pending_key for the same reason as Vertex/Azure: AWS carries
// a per-batch region (baked into channel.key + channel.model_mapping) plus
// channel.settings (aws_key_type) that the pending schema doesn't carry.
//
// Two auth modes, selected by KeyType and mirrored into
// channel.settings.aws_key_type so new-api's AWS adaptor picks the right client
// (relay/channel/aws/relay-aws.go splits channel.key on "|"):
//   - "ak_sk"   (default): each item's Key is "<ak>|<sk>"; the region is
//     appended to form "<ak>|<sk>|<region>" (3 parts).
//   - "api_key":           each item's Key is "<apikey>"; the region is
//     appended to form "<apikey>|<region>" (2 parts).
func handleAwsChannelCreate(c *gin.Context) {
	var body struct {
		ProfileID  int64  `json:"profile_id"`
		NamePrefix string `json:"name_prefix"`
		Models     string `json:"models"`
		Group      string `json:"group"`
		Tag        string `json:"tag"`
		Region     string `json:"region"`
		// Regions: one key fans out to one channel per region (each with its own
		// region-appended key and per-region model_mapping). Region stays for
		// backward compat (single).
		Regions []string `json:"regions"`
		// KeyType selects AWS auth mode: "ak_sk" (default) or "api_key".
		KeyType string `json:"key_type"`
		// Proxy is an optional outbound proxy URL for every created channel
		// (persisted into channel.settings.proxy; new-api's AWS adaptor routes
		// SigV4 requests through it). Empty → no proxy key written.
		Proxy string `json:"proxy"`
		Items []struct {
			Key      string   `json:"key"`
			QuotaUSD *float64 `json:"quota_usd,omitempty"`
			Note     string   `json:"note,omitempty"`
		} `json:"items"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	body.NamePrefix = strings.TrimSpace(body.NamePrefix)
	body.Models = strings.TrimSpace(body.Models)
	body.Group = strings.TrimSpace(body.Group)
	body.Region = strings.TrimSpace(body.Region)
	body.KeyType = strings.TrimSpace(body.KeyType)
	body.Proxy = strings.TrimSpace(body.Proxy)
	if body.KeyType == "" {
		body.KeyType = "ak_sk"
	}
	if body.KeyType != "ak_sk" && body.KeyType != "api_key" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "key_type must be 'ak_sk' or 'api_key'"})
		return
	}
	if body.ProfileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	if body.NamePrefix == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name_prefix is required"})
		return
	}
	if body.Models == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "models is required"})
		return
	}
	// Resolve the region list: multi-region Regions, falling back to the legacy
	// single Region. De-dup + trim.
	regions := []string{}
	seenRegion := map[string]bool{}
	for _, r := range append(append([]string{}, body.Regions...), body.Region) {
		r = strings.TrimSpace(r)
		if r == "" || seenRegion[r] {
			continue
		}
		seenRegion[r] = true
		regions = append(regions, r)
	}
	if len(regions) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "at least one region is required (e.g. us-east-1)"})
		return
	}
	if body.Group == "" {
		body.Group = awsDefaultGroup()
	}
	if len(body.Items) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no items provided"})
		return
	}

	// Same studio-lock as handleVertexChannelCreate/handleAzureChannelCreate —
	// tag is fixed to the caller's studio, accept-policy blocks upload.
	if callerNeedsRemoteStudioLock(c) {
		studio := callerStudio(c)
		if studio == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "your account has no studio binding; ask an admin to bind one before uploading keys"})
			return
		}
		accepting, err := studioAccepting(body.ProfileID, studio)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "policy check: " + err.Error()})
			return
		}
		if !accepting {
			c.JSON(http.StatusForbidden, gin.H{"error": "该 profile 暂不接收本工作室 key，请联系管理员"})
			return
		}
		body.Tag = studio
	}

	host, userID, token, err := loadRemoteProfileByID(body.ProfileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	uploadedBy := int64(0)
	if v, ok := c.Get("user_id"); ok {
		if uid, ok := v.(int64); ok {
			uploadedBy = uid
		}
	}

	// settings.aws_key_type drives new-api's AWS adaptor client selection.
	// An optional proxy is folded into the same settings object so every
	// created channel routes its upstream SigV4 calls through it.
	awsSettings := map[string]string{"aws_key_type": body.KeyType}
	if body.Proxy != "" {
		awsSettings["proxy"] = body.Proxy
	}
	settingsBytes, err := json.Marshal(awsSettings)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "marshal settings: " + err.Error()})
		return
	}
	settingsJSON := string(settingsBytes)

	// model_mapping is built per region inside the loop below: friendly Claude
	// names → region-prefixed Bedrock model ids, prefix from awsRegionModelPrefix
	// (the admin-configured region→prefix map, falling back to us/eu/apac).

	// wantParts is the exact "|"-separated part count the final channel.key
	// must have for this mode, so a malformed credential fails loud instead of
	// producing a channel new-api can't authenticate with.
	wantParts := 3 // ak_sk → ak|sk|region
	if body.KeyType == "api_key" {
		wantParts = 2 // api_key → apikey|region
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 90*time.Second)
	defer cancel()

	results := make([]gin.H, 0, len(body.Items)*len(regions))
	okCount := 0
	total := 0
	// Each key fans out to one channel per region: region-appended key, per-
	// region model_mapping (prefix from the admin region→prefix map), and a
	// "-<region>" name suffix so the channels stay distinguishable.
	for _, it := range body.Items {
		cred := strings.TrimSpace(it.Key)
		for _, region := range regions {
			ridx := total
			total++
			if cred == "" {
				results = append(results, gin.H{"index": ridx, "ok": false, "error": "empty credential"})
				continue
			}
			fullKey := cred + "|" + region
			if len(strings.Split(fullKey, "|")) != wantParts {
				msg := "ak_sk mode expects '<ak>|<sk>' per line"
				if body.KeyType == "api_key" {
					msg = "api_key mode expects a single '<apikey>' per line"
				}
				results = append(results, gin.H{"index": ridx, "ok": false, "error": msg})
				continue
			}
			modelMapping, mmErr := buildAwsBedrockModelMapping(awsRegionModelPrefix(region))
			if mmErr != nil {
				results = append(results, gin.H{"index": ridx, "ok": false, "error": "build model mapping: " + mmErr.Error()})
				continue
			}
			namePrefixRegion := body.NamePrefix + "-" + region
			chID, err := uploadOneKeyToRemote(ctx, uploadOneKeyParams{
				Host:         host,
				Token:        token,
				UserID:       userID,
				ProfileID:    body.ProfileID,
				Key:          fullKey,
				NamePrefix:   namePrefixRegion,
				Type:         33, // constant/channel.go ChannelTypeAws
				Models:       body.Models,
				Group:        body.Group,
				Tag:          body.Tag,
				Priority:     0,
				Settings:     settingsJSON,
				ModelMapping: modelMapping,
				QuotaUSD:     it.QuotaUSD,
				Note:         it.Note,
			})
			if err != nil {
				results = append(results, gin.H{"index": ridx, "ok": false, "error": err.Error()})
				continue
			}

			// Attribution + credential rows mirror handleVertexChannelCreate so
			// 我的远程渠道 and 上传队列 render AWS uploads consistently.
			noteStr := strings.TrimSpace(it.Note)
			quota := 0.0
			if it.QuotaUSD != nil {
				quota = *it.QuotaUSD
			}
			enc, encErr := encryptRemoteToken(fullKey)
			if encErr == nil {
				nowTS := time.Now().Unix()
				if _, err := db.Exec(
					`INSERT INTO remote_pending_key
					 (profile_id, key_hash, key_encrypted, quota_usd, note, name_prefix,
					  group_name, tag, models, priority, pool_size, status, channel_type, uploaded_by,
					  remote_channel_id, activated_at, created_at, updated_at)
					 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,0,0,'active',33,$10,$11,$12,$12,$12)
					 ON CONFLICT (profile_id, key_hash) DO UPDATE SET
					   remote_channel_id = EXCLUDED.remote_channel_id,
					   status            = 'active',
					   activated_at      = EXCLUDED.activated_at,
					   uploaded_by       = EXCLUDED.uploaded_by,
					   tag               = EXCLUDED.tag,
					   updated_at        = EXCLUDED.updated_at,
					   failed_reason     = ''`,
					body.ProfileID, pendingKeyHash(fullKey), enc, quota, noteStr, namePrefixRegion,
					body.Group, body.Tag, body.Models, uploadedBy,
					chID, nowTS,
				); err != nil {
					log.Printf("[aws-create] attribution insert profile=%d channel=%d: %v", body.ProfileID, chID, err)
				}
				if _, err := db.Exec(
					`INSERT INTO remote_channel_credential
					 (profile_id, remote_channel_id, channel_type, key_type, key_encrypted,
					  region, settings_json, uploaded_by, created_at, updated_at)
					 VALUES ($1,$2,33,$3,$4,$5,$6,$7,$8,$8)
					 ON CONFLICT (profile_id, remote_channel_id) DO UPDATE SET
					   channel_type   = EXCLUDED.channel_type,
					   key_type       = EXCLUDED.key_type,
					   key_encrypted  = EXCLUDED.key_encrypted,
					   region         = EXCLUDED.region,
					   settings_json  = EXCLUDED.settings_json,
					   uploaded_by    = EXCLUDED.uploaded_by,
					   updated_at     = EXCLUDED.updated_at`,
					body.ProfileID, chID, body.KeyType, enc,
					region, settingsJSON, uploadedBy, nowTS,
				); err != nil {
					log.Printf("[aws-create] credential insert profile=%d channel=%d: %v", body.ProfileID, chID, err)
				}
			} else {
				log.Printf("[aws-create] encrypt key for attribution profile=%d channel=%d: %v", body.ProfileID, chID, encErr)
			}

			results = append(results, gin.H{"index": ridx, "ok": true, "channel_id": chID})
			okCount++
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"results": results,
		"ok":      okCount,
		"total":   total,
	})
}

// pendingSchedulerNudge lets the enqueue handler skip the tick wait for
// immediate (pool_size=0) uploads. Buffered=1 so overlapping enqueues
// coalesce into one wake-up.
var pendingSchedulerNudge = make(chan struct{}, 1)

// profilePoolNext tracks when each profile is next eligible to run its
// pool refill. The global ticker calls into each profile every 20s to
// reconcile active→used and drain pool_size=0 rows, but the pool refill
// itself honours the profile's own pool_interval_sec knob. In-memory
// only — a restart just runs the first refill immediately, which is the
// safe default.
var (
	profilePoolNextMu sync.Mutex
	profilePoolNext   = map[int64]time.Time{}
)

func poolTickDue(profileID int64, now time.Time) bool {
	profilePoolNextMu.Lock()
	defer profilePoolNextMu.Unlock()
	next, ok := profilePoolNext[profileID]
	return !ok || !now.Before(next)
}

func poolTickMark(profileID int64, next time.Time) {
	profilePoolNextMu.Lock()
	defer profilePoolNextMu.Unlock()
	profilePoolNext[profileID] = next
}

// startRemotePendingScheduler runs the drip logic. Every 20s (or on
// nudge) it, for each profile with any pending/active row:
//   - Marks active keys as `used` when their remote channel is disabled
//     (status ≠ 1) or missing from the local mirror.
//   - Uploads all pool_size=0 pending items (immediate lane, unchanged).
//   - Runs the pool refill (pool_size > 0) at most once per profile
//     pool_interval_sec, and only when zero active pool rows remain —
//     the "batch drip" invariant: no new keys go up until the last
//     batch has fully died on the remote.
//   - On upload failure attempts++; ≥ 3 → status='failed' (treated as
//     "done" for pool-refill purposes so a poisoned key can't lock the
//     queue forever).
func startRemotePendingScheduler() {
	log.Printf("[pending-scheduler] starting, tick=20s, retries=3, per-profile pool")
	go func() {
		// Modest stagger so the process doesn't hammer the remote in the
		// very second it boots.
		time.Sleep(15 * time.Second)
		if IsLeader() {
			runPendingTickAllProfiles()
		}
		t := time.NewTicker(20 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
			case <-pendingSchedulerNudge:
			}
			if !IsLeader() {
				continue
			}
			runPendingTickAllProfiles()
		}
	}()
}

// pendingMaxAttempts caps retries. Kept low so a genuinely bad key
// (revoked / rate-limited long-term) doesn't churn indefinitely; the
// operator sees `failed` and decides.
const pendingMaxAttempts = 3

func runPendingTickAllProfiles() {
	rows, err := db.Query(`SELECT DISTINCT profile_id FROM remote_pending_key WHERE status IN ('pending','active')`)
	if err != nil {
		log.Printf("[pending-scheduler] list profiles: %v", err)
		return
	}
	defer rows.Close()
	profiles := make([]int64, 0)
	for rows.Next() {
		var pid int64
		if err := rows.Scan(&pid); err == nil {
			profiles = append(profiles, pid)
		}
	}
	for _, pid := range profiles {
		runPendingTickForProfile(pid)
	}
}

func runPendingTickForProfile(profileID int64) {
	host, userID, token, err := loadRemoteProfileByID(profileID)
	if err != nil {
		log.Printf("[pending-scheduler] profile %d unreadable: %v", profileID, err)
		return
	}
	now := time.Now().Unix()

	// Step 1: reconcile currently-active rows against the local mirror
	// (kept fresh by startRemoteSnapshotSync). A remote channel gone or
	// disabled means the key has run out; mark it 'used' so the pool
	// can advance.
	activeRows, err := db.Query(
		`SELECT p.id, p.remote_channel_id, COALESCE(c.status, 0)
		   FROM remote_pending_key p
		   LEFT JOIN remote_channel_current c
		     ON c.profile_id = p.profile_id AND c.remote_channel_id = p.remote_channel_id
		  WHERE p.profile_id = $1 AND p.status = 'active'`,
		profileID,
	)
	if err != nil {
		log.Printf("[pending-scheduler] scan active for profile %d: %v", profileID, err)
	} else {
		for activeRows.Next() {
			var pID, chID int64
			var chStatus int
			if err := activeRows.Scan(&pID, &chID, &chStatus); err != nil {
				continue
			}
			// chStatus == 0 means either the row is genuinely disabled OR the
			// mirror hasn't captured it yet (snapshot sync runs every 15 min).
			// Only mark 'used' when the mirror knows the channel and reports
			// it non-enabled, to avoid false positives during warm-up.
			if chID > 0 && chStatus != 0 && chStatus != 1 {
				if _, err := db.Exec(
					`UPDATE remote_pending_key SET status='used', used_at=$1, updated_at=$1 WHERE id=$2`,
					now, pID,
				); err != nil {
					log.Printf("[pending-scheduler] mark used %d: %v", pID, err)
				}
			}
		}
		activeRows.Close()
	}

	// Step 2: upload all pool_size=0 pending items (immediate lane). A
	// remote 429 ends the tick; the next one retries.
	if uploadImmediatePending(host, token, userID, profileID) {
		return
	}

	// Step 3: pool refill. Runs at most once per profile.pool_interval_sec,
	// and only when the previous batch has fully drained. Fails soft on
	// missing profile / bad pool config — we already have the profile
	// creds from loadRemoteProfileByID.
	var (
		interval, batchSize, rpmBase, rpmMin int
		autoMode                             bool
	)
	if err := db.QueryRow(
		`SELECT pool_interval_sec, pool_batch_size, auto_mode, rpm_base, rpm_min
		   FROM remote_newapi_profile WHERE id=$1`,
		profileID,
	).Scan(&interval, &batchSize, &autoMode, &rpmBase, &rpmMin); err != nil {
		log.Printf("[pending-scheduler] profile config %d: %v", profileID, err)
		return
	}
	interval = clampPoolInterval(interval)
	batchSize = clampPoolBatchSize(batchSize)
	rpmBase = clampRPMBase(rpmBase)
	rpmMin = clampRPMMin(rpmMin)
	nowT := time.Now()
	if !poolTickDue(profileID, nowT) {
		return
	}
	// Mark the next tick before doing any work so an overrun doesn't cause
	// back-to-back refills. Uses the profile's configured interval every
	// time — cheap to look up again next tick if the admin changes it.
	poolTickMark(profileID, nowT.Add(time.Duration(interval)*time.Second))

	var activeCount int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM remote_pending_key
		  WHERE profile_id = $1 AND pool_size > 0 AND status = 'active'`,
		profileID,
	).Scan(&activeCount); err != nil {
		log.Printf("[pending-scheduler] count active pool for profile %d: %v", profileID, err)
		return
	}
	if activeCount > 0 {
		// Previous batch still alive. failed rows are excluded from this
		// count on purpose — a poisoned key must not lock the pool.
		return
	}
	effective := batchSize
	if autoMode {
		// Fresh RPM read — no cache. On failure we skip this tick rather
		// than fall back to the manual batch, since a wrong sizing under
		// unknown load is worse than waiting one interval.
		rpm, err := fetchRemoteRPM(host, token, userID)
		if err != nil {
			log.Printf("[pending-scheduler] auto profile %d rpm fetch: %v — skipping tick", profileID, err)
			return
		}
		effective = autoBatchSize(int(rpm), rpmBase, rpmMin, batchSize)
		log.Printf("[pending-scheduler] auto profile %d rpm=%d base=%d min=%d cap=%d → n=%d",
			profileID, rpm, rpmBase, rpmMin, batchSize, effective)
		if effective == 0 {
			return
		}
	}
	uploadPoolBatch(host, token, userID, profileID, effective)
}

// autoBatchSize maps live RPM to a tick batch. Rules:
//   - rpm < rpm_min → 0 (queue idles until traffic returns)
//   - else n = ceil(rpm / rpm_base), capped at cap (= pool_batch_size)
//
// Ceiling matches the operator model ("one key handles rpm_base RPM, so
// once we're past that base we already need a second key online"). cap
// is the admin's hard ceiling for how many keys they're willing to burn
// per tick regardless of load.
func autoBatchSize(rpm, base, min, cap int) int {
	if rpm < min {
		return 0
	}
	if base <= 0 {
		return cap
	}
	n := (rpm + base - 1) / base
	if n < 1 {
		n = 1
	}
	if n > cap {
		n = cap
	}
	return n
}

// fetchRemoteRPM does an uncached /api/log/stat call for the given
// profile creds and returns the last-hour rpm. Kept separate from
// handleRemoteStatSummary so the scheduler always sees fresh data.
func fetchRemoteRPM(host, token string, userID int64) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	now := time.Now()
	q := url.Values{}
	q.Set("type", "2")
	q.Set("start_timestamp", strconv.FormatInt(now.Add(-time.Hour).Unix(), 10))
	q.Set("end_timestamp", strconv.FormatInt(now.Unix(), 10))
	data, err := remoteDoJSON(ctx, http.MethodGet, host, "/api/log/stat", token, userID, q, nil)
	if err != nil {
		return 0, err
	}
	var stat struct {
		Rpm int64 `json:"rpm"`
	}
	if err := json.Unmarshal(data, &stat); err != nil {
		return 0, fmt.Errorf("decode: %v", err)
	}
	return stat.Rpm, nil
}

// uploadImmediatePending drains pool_size=0 rows (the "upload right away"
// lane). Priority is respected as stored — super admin explicitly picked
// it. Capped per-tick so a giant backlog can't monopolise the tick.
func uploadImmediatePending(host, token string, userID, profileID int64) (rateLimited bool) {
	const immediatePerTick = 20
	rows, err := db.Query(
		`SELECT id, key_encrypted, quota_usd, note, name_prefix, group_name,
		        tag, models, priority, channel_type, failed_reason
		   FROM remote_pending_key
		  WHERE profile_id = $1 AND pool_size = 0 AND status = 'pending'
		  ORDER BY id ASC LIMIT $2`,
		profileID, immediatePerTick,
	)
	if err != nil {
		log.Printf("[pending-scheduler] pick immediate: %v", err)
		return false
	}
	jobs := scanUploadJobs(rows)
	for i, j := range jobs {
		if i > 0 {
			time.Sleep(pendingUploadGap)
		}
		if runSingleUpload(host, token, userID, profileID, j, j.priority) {
			return true
		}
	}
	return false
}

// uploadPoolBatch picks up to `n` oldest pending pool rows (FIFO by
// created_at, id) and uploads each with a freshly-computed priority.
// P starts at the current max(priority) of live remote channels for the
// profile — this is what "累加" means: the newest uploaded key always
// beats every currently-alive key by one. Within a single tick the
// counter accumulates in-memory so we don't need remote_channel_current
// to be synced between uploads.
func uploadPoolBatch(host, token string, userID, profileID int64, n int) {
	if n <= 0 {
		return
	}
	rows, err := db.Query(
		`SELECT id, key_encrypted, quota_usd, note, name_prefix, group_name,
		        tag, models, priority, channel_type, failed_reason
		   FROM remote_pending_key
		  WHERE profile_id = $1 AND pool_size > 0 AND status = 'pending'
		  ORDER BY created_at ASC, id ASC
		  LIMIT $2`,
		profileID, n,
	)
	if err != nil {
		log.Printf("[pending-scheduler] pick pool batch: %v", err)
		return
	}
	jobs := scanUploadJobs(rows)
	if len(jobs) == 0 {
		return
	}
	// Compute starting P from the profile's remote_channel_current mirror.
	// status=1 = enabled. No enabled rows → start from 0, so the first
	// key ever uploaded gets priority 1.
	var pMax int64
	if err := db.QueryRow(
		`SELECT COALESCE(MAX(priority), 0) FROM remote_channel_current
		  WHERE profile_id = $1 AND status = 1`,
		profileID,
	).Scan(&pMax); err != nil {
		log.Printf("[pending-scheduler] scan pMax profile %d: %v", profileID, err)
		return
	}
	for i, j := range jobs {
		if i > 0 {
			time.Sleep(pendingUploadGap)
		}
		pMax++
		if runSingleUpload(host, token, userID, profileID, j, pMax) {
			return
		}
	}
}

// pendingUploadJob mirrors the columns needed to upload one pending row.
// Kept private to the scheduler.
type pendingUploadJob struct {
	id          int64
	enc         string
	quota       float64
	note        string
	prefix      string
	group       string
	tag         string
	models      string
	priority    int64
	channelType int
	lastFailure string
}

func scanUploadJobs(rows *sql.Rows) []pendingUploadJob {
	defer rows.Close()
	out := make([]pendingUploadJob, 0)
	for rows.Next() {
		var j pendingUploadJob
		// channel_type is scanned into a sql.NullInt64 so old rows
		// missing the column (pre-migration) still work — nil there
		// falls back to 14 (Anthropic).
		var ct sql.NullInt64
		if err := rows.Scan(&j.id, &j.enc, &j.quota, &j.note, &j.prefix,
			&j.group, &j.tag, &j.models, &j.priority, &ct, &j.lastFailure); err != nil {
			continue
		}
		if ct.Valid && ct.Int64 > 0 {
			j.channelType = int(ct.Int64)
		} else {
			j.channelType = 14
		}
		out = append(out, j)
	}
	return out
}

// runSingleUpload does the actual remote POST + status transition for one
// pending row. `priority` is the value to hand to the remote and to
// persist on the row — the caller decides whether it's the row's stored
// priority (immediate lane) or a freshly computed accumulator (pool lane).
//
// Returns true when the remote rate-limited us: the row stays pending without
// spending an attempt and the caller stops for this tick.
func runSingleUpload(host, token string, userID, profileID int64, j pendingUploadJob, priority int64) (rateLimited bool) {
	key, err := decryptRemoteToken(j.enc)
	if err != nil {
		pendingRecordFailure(j.id, "decrypt: "+err.Error())
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	// The last try created the channel but lost its id lookup; find it
	// instead of creating a duplicate.
	if strings.HasPrefix(j.lastFailure, uploadCreatedPrefix) {
		group := j.group
		if strings.TrimSpace(group) == "" {
			group = "default"
		}
		chID, err := lookupRemoteChannelBySha(ctx, host, token, userID, keySha8(strings.TrimSpace(key)), group)
		if err == nil {
			pendingMarkActive(j.id, chID, priority)
			return false
		}
		if isRemoteRateLimited(err) {
			pendingRecordRateLimited(j.id, j.lastFailure)
			return true
		}
		if !errors.Is(err, errRemoteLookupNoMatch) {
			pendingRecordFailure(j.id, uploadCreatedPrefix+err.Error())
			return false
		}
	}
	var quotaPtr *float64
	if j.quota > 0 {
		q := j.quota
		quotaPtr = &q
	}
	chID, err := uploadOneKeyToRemote(ctx, uploadOneKeyParams{
		Host:       host,
		Token:      token,
		UserID:     userID,
		ProfileID:  profileID,
		Key:        key,
		NamePrefix: j.prefix,
		Type:       j.channelType,
		Models:     j.models,
		Group:      j.group,
		Tag:        j.tag,
		Priority:   priority,
		QuotaUSD:   quotaPtr,
		Note:       j.note,
	})
	if err != nil {
		if isRemoteRateLimited(err) {
			pendingRecordRateLimited(j.id, err.Error())
			return true
		}
		pendingRecordFailure(j.id, err.Error())
		return false
	}
	pendingMarkActive(j.id, chID, priority)
	return false
}

func pendingMarkActive(id, chID, priority int64) {
	now := time.Now().Unix()
	if _, err := db.Exec(
		`UPDATE remote_pending_key
		    SET status='active', remote_channel_id=$1, activated_at=$2, updated_at=$2,
		        priority=$3, failed_reason=''
		  WHERE id=$4`,
		chID, now, priority, id,
	); err != nil {
		log.Printf("[pending-scheduler] mark active %d: %v", id, err)
	}
}

// pendingRecordRateLimited notes the reason but keeps the attempt count, so a
// remote 429 never fails a key.
func pendingRecordRateLimited(id int64, reason string) {
	if _, err := db.Exec(
		`UPDATE remote_pending_key SET failed_reason = $1, updated_at = $2 WHERE id = $3`,
		strings.ToValidUTF8(reason, ""), time.Now().Unix(), id,
	); err != nil {
		log.Printf("[pending-scheduler] record rate limit %d: %v", id, err)
	}
}

func pendingRecordFailure(id int64, reason string) {
	now := time.Now().Unix()
	// Remote error snippets are cut by bytes and can end mid-rune; Postgres
	// rejects that, which would leave the row retrying with attempts=0.
	reason = strings.ToValidUTF8(reason, "")
	// Bump attempts; flip to 'failed' once we've hit the retry cap.
	if _, err := db.Exec(
		`UPDATE remote_pending_key
		    SET attempts = attempts + 1,
		        status = CASE WHEN attempts + 1 >= $1 THEN 'failed' ELSE 'pending' END,
		        failed_reason = $2,
		        updated_at = $3
		  WHERE id = $4`,
		pendingMaxAttempts, reason, now, id,
	); err != nil {
		log.Printf("[pending-scheduler] record failure %d: %v", id, err)
	}
}

// ---- Handler: snapshot history query ----

// handleRemoteSnapshotHistory returns the time series for either one
// specific channel (profile_id + channel_id + since) or all channels of a
// profile at a coarser aggregation (used by the "total burn" chart). Keep
// the API narrow — sparkline / bulk shape only.
// handleRemoteCachedChannels reads the locally-mirrored channel list from
// remote_channel_current (kept fresh by the sync loop + interactive fetch).
// No remote call — this is what powers the "refresh brings you back to
// where you were" behaviour.
//
// Returns the same channel shape as handleRemoteFetchChannels, plus a
// `cached_at` epoch (the freshest updated_at across all rows for the
// profile) so the UI can label the view as "cached · N min ago".
func handleRemoteCachedChannels(c *gin.Context) {
	profileID, err := strconv.ParseInt(c.Query("profile_id"), 10, 64)
	if err != nil || profileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	// Studio operators see every channel currently tagged with their studio
	// in the mirror (the tag is set to the studio at upload). We match on the
	// mirror's own `tag` column rather than joining remote_pending_key by
	// remote_channel_id: the pending attribution id can drift from the live
	// channel id (the created id is reverse-looked-up by sha8 and may land on
	// a stale duplicate — see the 3664→41294 case), which silently hid
	// channels. Tag-based matching is immune to that drift.
	//
	// Some remotes drop the tag on channel create (profile "leo" keeps every
	// tag empty), so an untagged mirror row falls back to the pending
	// attribution. A tagged row is never claimed through that fallback, which
	// keeps a drifted pending id from exposing another studio's channel.
	q := `SELECT remote_channel_id, name, type, status, "group", tag,
	             priority, weight, models, used_quota, created_time, updated_at
	        FROM remote_channel_current
	       WHERE profile_id = $1`
	args := []any{profileID}
	if callerNeedsRemoteStudioLock(c) {
		studio := callerStudio(c)
		if studio == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "your account has no studio binding; ask an admin to bind one before viewing channels"})
			return
		}
		q += " AND " + studioOwnedChannelCond("$"+strconv.Itoa(len(args)+1))
		args = append(args, studio)
	}
	q += " ORDER BY remote_channel_id DESC"
	rows, err := db.Query(q, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()

	all := make([]remoteChannel, 0)
	var cachedAt int64
	for rows.Next() {
		var ch remoteChannel
		var updatedAt int64
		if err := rows.Scan(
			&ch.ID, &ch.Name, &ch.Type, &ch.Status, &ch.Group, &ch.Tag,
			&ch.Priority, &ch.Weight, &ch.Models, &ch.UsedQuota, &ch.CreatedTime, &updatedAt,
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if updatedAt > cachedAt {
			cachedAt = updatedAt
		}
		all = append(all, ch)
	}

	// Merge operator meta (quota_usd / note).
	if len(all) > 0 {
		ids := make([]int64, len(all))
		for i, ch := range all {
			ids[i] = ch.ID
		}
		metaMap, err := loadMetaMap(profileID, ids)
		if err == nil {
			for i := range all {
				if m, ok := metaMap[all[i].ID]; ok {
					all[i].QuotaUSD = m.QuotaUSD
					all[i].UnitPriceCNY = m.UnitPriceCNY
					all[i].Note = m.Note
					all[i].AutoDisable = m.AutoDisable
					all[i].AutoDisableReserveUSD = m.AutoDisableReserveUSD
				}
			}
		}
		if dsMap, err := loadLatestDownstream(profileID, ids); err == nil {
			for i := range all {
				if d, ok := dsMap[all[i].ID]; ok {
					v := d.value
					all[i].DownstreamCNY = &v
					all[i].DownstreamCNYDate = d.date
				}
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"channels":  all,
		"total":     int64(len(all)),
		"cached_at": cachedAt,
		"cached":    true,
	})
}

// handleRemoteChannelsRefresh does what the 15-min snapshot cron does, on
// demand: pull the paginated channel list from the remote for the given
// profile, write a snapshot row (for the sparkline), and UPSERT the mirror
// so subsequent /channels/cached reads reflect fresh used_quota. The walk is
// capped at remoteRefreshBudget; when it can't finish in time the newest
// pages are upserted and a background full sync takes over the rest.
// Studio operators call this from the "获取用量" button;
// they still only *see* their own channels via the caller filter in
// handleRemoteCachedChannels — this endpoint just refreshes the pool
// the filter reads from.
//
// A per-(profile) in-flight guard prevents two operators (or one
// impatient operator) from stacking fetches on top of each other. This
// mirrors the snapshot loop's `inFlight` behaviour without sharing
// state with it — the cron and the button intentionally don't block
// each other, we just don't want *this* endpoint fired concurrently.
var (
	remoteChannelsRefreshInFlight   = map[int64]bool{}
	remoteChannelsRefreshInFlightMu sync.Mutex
)

// remoteRefreshBudget bounds the synchronous part of a refresh so it answers
// well inside the ~22s the client and front proxy wait. A variable so tests
// can shorten it.
var remoteRefreshBudget = 15 * time.Second

func handleRemoteChannelsRefresh(c *gin.Context) {
	profileID, err := strconv.ParseInt(c.Query("profile_id"), 10, 64)
	if err != nil || profileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	if callerNeedsRemoteStudioLock(c) && callerStudio(c) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "your account has no studio binding; ask an admin to bind one before refreshing"})
		return
	}

	remoteChannelsRefreshInFlightMu.Lock()
	if remoteChannelsRefreshInFlight[profileID] {
		remoteChannelsRefreshInFlightMu.Unlock()
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "正在刷新中，请稍后再试"})
		return
	}
	remoteChannelsRefreshInFlight[profileID] = true
	remoteChannelsRefreshInFlightMu.Unlock()
	defer func() {
		remoteChannelsRefreshInFlightMu.Lock()
		delete(remoteChannelsRefreshInFlight, profileID)
		remoteChannelsRefreshInFlightMu.Unlock()
	}()

	// A background full sync for this profile is already walking the list
	// and filling the mirror. Paging the remote alongside it would only
	// split the per-IP rate limit between the two and get both 429ed, so
	// answer at once and let the caller re-read the mirror.
	remoteSnapshotInflightMu.Lock()
	syncing := remoteSnapshotInflight[profileID]
	remoteSnapshotInflightMu.Unlock()
	if syncing {
		var total int64
		if v, ok := remoteChannelLastTotal.Load(profileID); ok {
			total = v.(int64)
		}
		c.JSON(http.StatusOK, gin.H{
			"ok":         true,
			"complete":   false,
			"background": true,
			"fetched":    0,
			"total":      total,
			"refreshed":  time.Now().Unix(),
		})
		return
	}

	host, userID, token, err := loadRemoteProfileByID(profileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Walk from the newest page for at most remoteRefreshBudget, on a
	// context of our own: the client/front proxy drops the request around
	// 22s, and a large remote (aaaasl, ~200 pages) needs minutes. Whatever
	// arrived in time is upserted and the rest goes to a background sync.
	ctx, cancel := context.WithTimeout(context.Background(), remoteRefreshBudget)
	defer cancel()
	channels, total, err := iterateRemoteChannels(ctx, host, token, userID, 100, nil, remoteRateLimitBackoff)
	outOfTime := errors.Is(err, context.DeadlineExceeded)
	// Whatever was collected is upserted; the mirror only reconciles
	// (deletes channels missing from the list) on a complete walk.
	mirrorErr := mirrorRemoteChannels(profileID, channels, total, err)
	if err != nil && !outOfTime {
		if mirrorErr != nil {
			log.Printf("[remote-current] refresh partial upsert for profile %d: %v", profileID, mirrorErr)
		}
		// 429 instead of 502: Cloudflare in front of the report swaps a 502
		// body for its own HTML error page.
		if isRemoteRateLimited(err) {
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "远端限流，请稍后再试"})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	if mirrorErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": mirrorErr.Error()})
		return
	}
	complete := err == nil && int64(len(channels)) >= total
	// background: a full sync for this profile is running, whether this
	// refresh started it or a cron tick / earlier refresh already had.
	background := false
	if !complete {
		startRemoteProfileSync(profileID, host, userID, token)
		background = true
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":         true,
		"complete":   complete,
		"background": background,
		"fetched":    len(channels),
		"total":      total,
		"refreshed":  time.Now().Unix(),
	})
}

func handleRemoteSnapshotHistory(c *gin.Context) {
	profileID, err := strconv.ParseInt(c.Query("profile_id"), 10, 64)
	if err != nil || profileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	// since: epoch seconds. Default 24h back.
	since, _ := strconv.ParseInt(c.Query("since"), 10, 64)
	if since <= 0 {
		since = time.Now().Add(-24 * time.Hour).Unix()
	}

	channelIDStr := c.Query("channel_id")
	if channelIDStr != "" {
		channelID, err := strconv.ParseInt(channelIDStr, 10, 64)
		if err != nil || channelID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid channel_id"})
			return
		}
		rows, err := db.Query(
			`SELECT captured_at, used_quota, status
			   FROM remote_channel_snapshot
			  WHERE profile_id=$1 AND remote_channel_id=$2 AND captured_at>=$3
			  ORDER BY captured_at ASC`,
			profileID, channelID, since,
		)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		defer rows.Close()
		type point struct {
			CapturedAt int64 `json:"captured_at"`
			UsedQuota  int64 `json:"used_quota"`
			Status     int   `json:"status"`
		}
		out := make([]point, 0)
		for rows.Next() {
			var p point
			if err := rows.Scan(&p.CapturedAt, &p.UsedQuota, &p.Status); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			out = append(out, p)
		}
		c.JSON(http.StatusOK, gin.H{"channel_id": channelID, "points": out})
		return
	}

	// Bulk mode: latest snapshot per (profile, channel) since `since`, so the
	// UI can show a per-row Δ quickly. Uses DISTINCT ON — Postgres-specific
	// but this service is Postgres-only anyway.
	rows, err := db.Query(
		`SELECT DISTINCT ON (remote_channel_id)
		        remote_channel_id, captured_at, used_quota
		   FROM remote_channel_snapshot
		  WHERE profile_id=$1 AND captured_at>=$2
		  ORDER BY remote_channel_id, captured_at DESC`,
		profileID, since,
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()
	byID := make(map[int64]map[string]int64)
	for rows.Next() {
		var cid, ts, quota int64
		if err := rows.Scan(&cid, &ts, &quota); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		byID[cid] = map[string]int64{"captured_at": ts, "used_quota": quota}
	}
	c.JSON(http.StatusOK, gin.H{"latest": byID})
}

// ---- Handler: single-channel GET (fresh used_quota after edit) ----

// handleRemoteChannelGet returns one channel from the remote, plus its local
// operator meta. Handy for refreshing a single row after an edit without
// re-pulling the whole list.
func handleRemoteChannelGet(c *gin.Context) {
	profileID, err := strconv.ParseInt(c.Query("profile_id"), 10, 64)
	if err != nil || profileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	channelID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || channelID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid channel id"})
		return
	}
	host, userID, token, err := loadRemoteProfileByID(profileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()
	data, err := remoteDoJSON(ctx, http.MethodGet, host, "/api/channel/"+strconv.FormatInt(channelID, 10), token, userID, nil, nil)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	var ch remoteChannel
	if err := json.Unmarshal(data, &ch); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "decode: " + err.Error()})
		return
	}
	if metaMap, err := loadMetaMap(profileID, []int64{ch.ID}); err == nil {
		if m, ok := metaMap[ch.ID]; ok {
			ch.QuotaUSD = m.QuotaUSD
			ch.UnitPriceCNY = m.UnitPriceCNY
			ch.Note = m.Note
			ch.AutoDisable = m.AutoDisable
			ch.AutoDisableReserveUSD = m.AutoDisableReserveUSD
		}
	}
	if dsMap, err := loadLatestDownstream(profileID, []int64{ch.ID}); err == nil {
		if d, ok := dsMap[ch.ID]; ok {
			v := d.value
			ch.DownstreamCNY = &v
			ch.DownstreamCNYDate = d.date
		}
	}
	c.JSON(http.StatusOK, gin.H{"channel": ch})
}

// ---- Handler: batch-create channels on the remote ----

// remoteChannelCreateItem is one entry in the batch upload payload.
// Priority is optional — when set, overrides the batch-level priority
// so callers can implement per-key sequential priorities (each key one
// step below or above the previous).
type remoteChannelCreateItem struct {
	Key      string   `json:"key"`
	QuotaUSD *float64 `json:"quota_usd,omitempty"`
	Note     string   `json:"note,omitempty"`
	Priority *int64   `json:"priority,omitempty"`
}

// batchCreateResult mirrors what the frontend renders per key.
type batchCreateResult struct {
	Key       string `json:"key"` // last 8 chars only
	OK        bool   `json:"ok"`
	ChannelID int64  `json:"channel_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Error     string `json:"error,omitempty"`
}

// handleRemoteChannelCreate uploads a batch of keys to the remote new-api as
// individual channels (mode=single). Each channel gets a deterministic name
// suffix (sha8(key)) so we can reverse-lookup the newly assigned id via
// GET /api/channel/search?keyword=<sha8>. Any per-key operator meta
// (quota_usd, note) is stored locally against the returned channel id.
func handleRemoteChannelCreate(c *gin.Context) {
	var body struct {
		ProfileID  int64  `json:"profile_id"`
		NamePrefix string `json:"name_prefix"`
		Type       int    `json:"type"`
		Models     string `json:"models"`
		Group      string `json:"group"`
		Tag        string `json:"tag,omitempty"`
		Priority   int64  `json:"priority,omitempty"`
		BaseURL    string `json:"base_url,omitempty"`
		// Optional channel.other override — Azure uses it for api-version,
		// Vertex bypasses this handler entirely so no vertex region here.
		Other string                    `json:"other,omitempty"`
		Items []remoteChannelCreateItem `json:"items"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.ProfileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	if strings.TrimSpace(body.NamePrefix) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name_prefix is required"})
		return
	}
	if len(body.Items) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no items provided"})
		return
	}
	if body.Type == 0 {
		body.Type = 14 // Anthropic default in this project
	}
	if strings.TrimSpace(body.Models) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "models is required"})
		return
	}
	if strings.TrimSpace(body.Group) == "" {
		body.Group = "default"
	}
	// Enforce a per-request cap so a runaway UI can't submit thousands.
	const maxItems = 200
	if len(body.Items) > maxItems {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("too many items (max %d)", maxItems)})
		return
	}

	host, userID, token, err := loadRemoteProfileByID(body.ProfileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// Give the whole batch a generous window; each item has its own timeout
	// inside remoteDoJSON.
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Duration(60+len(body.Items)*10)*time.Second)
	defer cancel()

	results := make([]batchCreateResult, 0, len(body.Items))
	for _, it := range body.Items {
		key := strings.TrimSpace(it.Key)
		masked := maskKey(key)
		if key == "" {
			results = append(results, batchCreateResult{Key: masked, OK: false, Error: "empty key"})
			continue
		}
		// Per-item priority (from sequential-priority mode) overrides the
		// batch-level default. Same 1-minimum clamp as BatchCreatePanel.
		itemPriority := body.Priority
		if it.Priority != nil && *it.Priority > 0 {
			itemPriority = *it.Priority
		}
		matchedID, err := uploadOneKeyToRemote(ctx, uploadOneKeyParams{
			Host:       host,
			Token:      token,
			UserID:     userID,
			ProfileID:  body.ProfileID,
			Key:        key,
			NamePrefix: body.NamePrefix,
			Type:       body.Type,
			Models:     body.Models,
			Group:      body.Group,
			Tag:        body.Tag,
			Priority:   itemPriority,
			BaseURL:    body.BaseURL,
			Other:      body.Other,
			QuotaUSD:   it.QuotaUSD,
			Note:       it.Note,
		})
		if err != nil {
			results = append(results, batchCreateResult{Key: masked, OK: false, Error: err.Error()})
			continue
		}
		name := body.NamePrefix + "-" + channelKeyTail(key, 8) + "-" + keySha8(key)
		results = append(results, batchCreateResult{Key: masked, OK: true, ChannelID: matchedID, Name: name})
	}

	ok := 0
	for _, r := range results {
		if r.OK {
			ok++
		}
	}
	c.JSON(http.StatusOK, gin.H{"results": results, "ok": ok, "total": len(results)})
}

// uploadOneKeyParams captures everything one upload attempt needs. Shared
// between the interactive batch handler and the queue scheduler so a
// keyed retry from the queue behaves exactly like a manual create.
type uploadOneKeyParams struct {
	Host       string
	Token      string
	UserID     int64
	ProfileID  int64
	Key        string
	NamePrefix string
	Type       int // new-api channel type; 0 → default 14 (Anthropic)
	Models     string
	Group      string // upstream group; empty → "default"
	Tag        string
	Priority   int64
	BaseURL    string
	QuotaUSD   *float64 // local meta persisted with the returned channel id
	Note       string
	// Vertex-only fields. Left blank for every other channel type.
	// Other      = new-api channel.other (deployment region for Vertex,
	//              e.g. "us-central1", or a JSON string mapping model→region).
	// Settings   = pre-serialised channel.settings JSON string. For Vertex
	//              this is `{"vertex_key_type":"json"}`. new-api stores
	//              this column as TEXT, so we pass it through unchanged.
	Other    string
	Settings string
	// ModelMapping is a pre-serialised channel.model_mapping JSON string
	// (friendly model name → upstream model id). Left blank for channel
	// types that don't need a mapping; AWS Bedrock uses it to map the
	// advertised Claude names onto region-prefixed Bedrock model ids.
	ModelMapping string
}

// uploadOneKeyToRemote creates one channel on the remote and returns the
// remote channel id. Returns a descriptive error on any failure — the
// caller decides whether to retry or record as failed. Also upserts the
// operator meta (quota_usd / note) locally on success, best-effort.
func uploadOneKeyToRemote(ctx context.Context, p uploadOneKeyParams) (int64, error) {
	key := strings.TrimSpace(p.Key)
	if key == "" {
		return 0, errors.New("empty key")
	}
	if p.Type == 0 {
		p.Type = 14
	}
	if strings.TrimSpace(p.Group) == "" {
		p.Group = "default"
	}
	if strings.TrimSpace(p.Models) == "" {
		return 0, errors.New("models is required")
	}
	sha := keySha8(key)
	name := p.NamePrefix + "-" + channelKeyTail(key, 8) + "-" + sha

	channelBody := gin.H{
		"type":         p.Type,
		"key":          key,
		"name":         name,
		"status":       1,
		"models":       p.Models,
		"group":        p.Group,
		"priority":     p.Priority,
		"weight":       0,
		"created_time": time.Now().Unix(),
		"setting":      channelSettingFor(p.Type),
		"channel_info": gin.H{
			"is_multi_key":            false,
			"multi_key_size":          0,
			"multi_key_status_list":   nil,
			"multi_key_polling_index": 0,
			"multi_key_mode":          "",
		},
	}
	if p.Tag != "" {
		channelBody["tag"] = p.Tag
	}
	if p.BaseURL != "" {
		channelBody["base_url"] = p.BaseURL
	}
	if p.Other != "" {
		channelBody["other"] = p.Other
	}
	if p.Settings != "" {
		// new-api's channel POST expects settings as a serialised JSON
		// *string* (it lands in a TEXT column). Callers already prepared
		// the payload — do not re-marshal or wrap.
		channelBody["settings"] = p.Settings
	}
	if p.ModelMapping != "" {
		// model_mapping is likewise a serialised JSON *string* on a TEXT
		// column (model/channel.go: ModelMapping *string). Pass through.
		channelBody["model_mapping"] = p.ModelMapping
	}
	payload := gin.H{"mode": "single", "channel": channelBody}
	if _, err := remoteDoJSON(ctx, http.MethodPost, p.Host, "/api/channel/", p.Token, p.UserID, nil, payload); err != nil {
		return 0, err
	}

	// Reverse-lookup — see the inline comment in handleRemoteChannelCreate
	// for the two shape branches. Kept in sync via the same helper below.
	channelID, err := lookupRemoteChannelBySha(ctx, p.Host, p.Token, p.UserID, sha, p.Group)
	if err != nil {
		return 0, fmt.Errorf(uploadCreatedPrefix+"%w", err)
	}
	if p.QuotaUSD != nil || strings.TrimSpace(p.Note) != "" {
		_ = upsertMeta(p.ProfileID, channelID, p.QuotaUSD, nil, strings.TrimSpace(p.Note), nil, nil)
	}
	if p.Type == 1 {
		go pruneDeadOpenAIImageModels(p.Host, p.Token, p.UserID, channelID, key, p.BaseURL, p.Models)
	}
	return channelID, nil
}

// openAIImageProbeSlots caps concurrent image probes so a large batch upload
// doesn't fire dozens of image generations at the remote at once.
var openAIImageProbeSlots = make(chan struct{}, 2)

// pruneDeadOpenAIImageModels tests every image model on a freshly uploaded
// OpenAI channel with a real /v1/images/generations call made straight from
// here with the key (not through the remote, whose admin API may 429), and
// removes the models that fail from the remote channel. 400/401/403/404/503
// and a 429 insufficient_quota drop a model; transport errors, timeouts, other
// 5xx and a plain rate-limit 429 leave it in place. A channel left with no model is
// disabled. Runs in the background: image generation can take most of a
// minute per model.
func pruneDeadOpenAIImageModels(host, token string, userID, channelID int64, key, baseURL, models string) {
	var imageModels []string
	for m := range strings.SplitSeq(models, ",") {
		m = strings.TrimSpace(m)
		lower := strings.ToLower(m)
		if strings.Contains(lower, "image") || strings.HasPrefix(lower, "dall-e") {
			imageModels = append(imageModels, m)
		}
	}
	if len(imageModels) == 0 {
		return
	}
	openAIImageProbeSlots <- struct{}{}
	defer func() { <-openAIImageProbeSlots }()

	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = "https://api.openai.com"
	}
	// Shared direct transport; the per-call context bounds the wait instead of
	// the client's 20s timeout, which image generation routinely exceeds.
	client := *remoteHTTPClient("")
	client.Timeout = 0

	dead := map[string]string{}
	for _, m := range imageModels {
		reqBody := map[string]any{"model": m, "prompt": "a cute cat", "n": 1, "size": "1024x1024"}
		// Cheapest accepted shape per family: dall-e-2 goes down to 256x256,
		// gpt-image only to 1024x1024 but takes quality=low.
		switch lower := strings.ToLower(m); {
		case strings.HasPrefix(lower, "dall-e-2"):
			reqBody["size"] = "256x256"
		case !strings.HasPrefix(lower, "dall-e"):
			reqBody["quality"] = "low"
		}
		buf, _ := json.Marshal(reqBody)
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/images/generations", bytes.NewReader(buf))
		if err != nil {
			cancel()
			log.Printf("[openai-image-probe] channel %d model %s: build request: %v", channelID, m, err)
			continue
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			log.Printf("[openai-image-probe] channel %d model %s: request failed, keeping: %v", channelID, m, err)
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		resp.Body.Close()
		cancel()
		if resp.StatusCode < 300 {
			continue
		}
		var env struct {
			Error struct {
				Message string `json:"message"`
				Code    string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &env)
		reason := fmt.Sprintf("HTTP %d %s %s", resp.StatusCode, env.Error.Code, env.Error.Message)
		if len(reason) > 300 {
			reason = reason[:300]
		}
		transient := (resp.StatusCode >= 500 && resp.StatusCode != http.StatusServiceUnavailable) ||
			(resp.StatusCode == http.StatusTooManyRequests && env.Error.Code != "insufficient_quota")
		if transient {
			log.Printf("[openai-image-probe] channel %d model %s: transient, keeping: %s", channelID, m, reason)
			continue
		}
		dead[m] = reason
	}
	if len(dead) == 0 {
		log.Printf("[openai-image-probe] channel %d: image models ok %v", channelID, imageModels)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	data, err := remoteDoJSON(ctx, http.MethodGet, host, "/api/channel/"+strconv.FormatInt(channelID, 10), token, userID, nil, nil)
	if err != nil {
		log.Printf("[openai-image-probe] channel %d: fetch current: %v", channelID, err)
		return
	}
	var current map[string]any
	if err := json.Unmarshal(data, &current); err != nil {
		log.Printf("[openai-image-probe] channel %d: decode current: %v", channelID, err)
		return
	}
	currentModels, _ := current["models"].(string)
	kept := make([]string, 0)
	for m := range strings.SplitSeq(currentModels, ",") {
		m = strings.TrimSpace(m)
		if _, isDead := dead[m]; m != "" && !isDead {
			kept = append(kept, m)
		}
	}
	for m, reason := range dead {
		log.Printf("[openai-image-probe] channel %d: dropping %s: %s", channelID, m, reason)
	}
	if len(kept) == 0 {
		if err := remoteSetChannelStatus(ctx, host, token, userID, channelID, 2); err != nil {
			log.Printf("[openai-image-probe] channel %d: no model left, disable failed: %v", channelID, err)
		}
		return
	}
	current["models"] = strings.Join(kept, ",")
	if err := remotePutChannel(ctx, host, token, userID, current); err != nil {
		log.Printf("[openai-image-probe] channel %d: update models: %v", channelID, err)
	}
}

// lookupRemoteChannelBySha runs the sha8-keyword search and picks the
// newest matching row. Shared between the interactive create and the
// scheduler so both survive when new-api's response shape drifts.
func lookupRemoteChannelBySha(ctx context.Context, host, token string, userID int64, sha, group string) (int64, error) {
	q := url.Values{}
	q.Set("keyword", sha)
	if group != "" {
		q.Set("group", group)
	}
	data, err := remoteDoJSON(ctx, http.MethodGet, host, "/api/channel/search", token, userID, q, nil)
	if errors.Is(err, errRemoteSellerUnsupported) {
		// Seller/vendor APIs have no search; such a token only sees its own
		// channels, so walking the full list is cheap.
		channels, _, err := iterateRemoteChannels(ctx, host, token, userID, 100, nil, remoteRateLimitBackoff)
		if err != nil {
			return 0, fmt.Errorf("list failed: %w", err)
		}
		var matched int64
		for _, ch := range channels {
			if strings.Contains(ch.Name, sha) && ch.ID > matched {
				matched = ch.ID
			}
		}
		if matched == 0 {
			return 0, errRemoteLookupNoMatch
		}
		return matched, nil
	}
	if err != nil {
		return 0, fmt.Errorf("search failed: %w", err)
	}
	type hit struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	var hits []hit
	var paged struct {
		Items []hit `json:"items"`
	}
	if err := json.Unmarshal(data, &paged); err == nil && paged.Items != nil {
		hits = paged.Items
	} else if err := json.Unmarshal(data, &hits); err != nil {
		snippet := string(data)
		if len(snippet) > 160 {
			snippet = snippet[:160] + "…"
		}
		return 0, fmt.Errorf("decode search failed: %s", snippet)
	}
	var matched int64
	for _, h := range hits {
		if strings.Contains(h.Name, sha) && h.ID > matched {
			matched = h.ID
		}
	}
	if matched == 0 {
		return 0, errRemoteLookupNoMatch
	}
	return matched, nil
}

// maskKey returns "…" + last 8 chars, matching the report page convention.
func maskKey(k string) string {
	k = strings.TrimSpace(k)
	if len(k) <= 8 {
		return k
	}
	return "…" + k[len(k)-8:]
}

// ---- Handler: update one channel (name/tag/status/priority/group + meta) ----

func handleRemoteChannelUpdate(c *gin.Context) {
	var body struct {
		ProfileID             int64    `json:"profile_id"`
		ChannelID             int64    `json:"channel_id"`
		Name                  *string  `json:"name,omitempty"`
		Tag                   *string  `json:"tag,omitempty"`
		Status                *int     `json:"status,omitempty"`
		Priority              *int64   `json:"priority,omitempty"`
		Group                 *string  `json:"group,omitempty"`
		Models                *string  `json:"models,omitempty"`
		QuotaUSD              *float64 `json:"quota_usd,omitempty"`
		UnitPriceCNY          *float64 `json:"unit_price_cny,omitempty"`
		Note                  *string  `json:"note,omitempty"`
		AutoDisable           *bool    `json:"auto_disable,omitempty"`
		AutoDisableReserveUSD *float64 `json:"auto_disable_reserve_usd,omitempty"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.ProfileID <= 0 || body.ChannelID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id and channel_id are required"})
		return
	}
	host, userID, token, err := loadRemoteProfileByID(body.ProfileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Any remote-side change? Only call PUT if at least one channel-level
	// field was provided. Status goes through its own endpoint.
	remoteChanged := body.Name != nil || body.Tag != nil ||
		body.Priority != nil || body.Group != nil || body.Models != nil
	var prevPriority *float64

	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()
	if remoteChanged {
		// PUT /api/channel/ expects the full Channel struct. Fetch first so
		// we can preserve fields we're not editing (avoids blanking type/key/etc).
		data, err := remoteDoJSON(ctx, http.MethodGet, host, "/api/channel/"+strconv.FormatInt(body.ChannelID, 10), token, userID, nil, nil)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "fetch current: " + err.Error()})
			return
		}
		// Decode into a generic map so unknown/nested fields (channel_info,
		// settings, etc.) round-trip untouched.
		var current map[string]any
		if err := json.Unmarshal(data, &current); err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "decode current: " + err.Error()})
			return
		}
		if body.Name != nil {
			current["name"] = *body.Name
		}
		if body.Tag != nil {
			current["tag"] = *body.Tag
		}
		if body.Priority != nil {
			// new-api returns priority as a JSON number (decoded as float64).
			if old, ok := current["priority"].(float64); ok && int64(old) != *body.Priority {
				prevPriority = &old
			}
			current["priority"] = *body.Priority
		}
		if body.Group != nil {
			current["group"] = *body.Group
		}
		if body.Models != nil {
			current["models"] = *body.Models
		}
		if err := remotePutChannel(ctx, host, token, userID, current); err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "update: " + err.Error()})
			return
		}
		if prevPriority != nil {
			recordOpsEvent(c, opsEventPrioritySet, opsPrioritySet{ProfileID: body.ProfileID, To: *body.Priority, Count: 1,
				From: map[string]int64{strconv.FormatInt(int64(*prevPriority), 10): 1}})
		}
	}
	if body.Status != nil {
		if err := remoteSetChannelStatus(ctx, host, token, userID, body.ChannelID, *body.Status); err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "update status: " + err.Error()})
			return
		}
	}

	// Local meta. upsertMeta already writes only the fields we pass in, so
	// no merge is needed — nil pointers preserve existing values.
	if body.QuotaUSD != nil || body.UnitPriceCNY != nil || body.Note != nil ||
		body.AutoDisable != nil || body.AutoDisableReserveUSD != nil {
		note := ""
		if body.Note != nil {
			note = strings.TrimSpace(*body.Note)
		}
		if err := upsertMeta(body.ProfileID, body.ChannelID, body.QuotaUSD, body.UnitPriceCNY, note, body.AutoDisable, body.AutoDisableReserveUSD); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "save meta: " + err.Error()})
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// handleRemoteMetaBulkUpdate writes the same meta fields to a bunch of
// channels at once. Only fields the caller sends are touched. Purely
// local — never talks to the remote. Meant for the "select N rows +
// set their unit_price_cny" flow.
func handleRemoteMetaBulkUpdate(c *gin.Context) {
	var body struct {
		ProfileID             int64    `json:"profile_id"`
		ChannelIDs            []int64  `json:"channel_ids"`
		QuotaUSD              *float64 `json:"quota_usd,omitempty"`
		UnitPriceCNY          *float64 `json:"unit_price_cny,omitempty"`
		Note                  *string  `json:"note,omitempty"`
		AutoDisable           *bool    `json:"auto_disable,omitempty"`
		AutoDisableReserveUSD *float64 `json:"auto_disable_reserve_usd,omitempty"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.ProfileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	if len(body.ChannelIDs) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "channel_ids is required"})
		return
	}
	// Sanity cap so a runaway UI can't stall the process on a giant loop.
	const maxIDs = 5000
	if len(body.ChannelIDs) > maxIDs {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("too many channel_ids (max %d)", maxIDs)})
		return
	}
	if body.QuotaUSD == nil && body.UnitPriceCNY == nil && body.Note == nil &&
		body.AutoDisable == nil && body.AutoDisableReserveUSD == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no fields to update"})
		return
	}

	updated := 0
	failed := make([]int64, 0)
	for _, id := range body.ChannelIDs {
		note := ""
		if body.Note != nil {
			note = strings.TrimSpace(*body.Note)
		}
		if err := upsertMeta(body.ProfileID, id, body.QuotaUSD, body.UnitPriceCNY, note, body.AutoDisable, body.AutoDisableReserveUSD); err != nil {
			log.Printf("[meta-bulk] channel %d: %v", id, err)
			failed = append(failed, id)
			continue
		}
		updated++
	}
	c.JSON(http.StatusOK, gin.H{"updated": updated, "failed": failed})
}

// handleRemoteStatSummary returns aggregate rpm/tpm/last-hour-quota for
// a whole profile in a single upstream call. Avoids the O(N) per-channel
// fan-out the removed RPM/TPM columns needed. Cached briefly so the UI
// can poll comfortably.
type statSummaryEntry struct {
	rpm     int64
	tpm     int64
	quota   int64
	fetched time.Time
}

var (
	statSummaryCache   = make(map[int64]statSummaryEntry)
	statSummaryCacheMu sync.Mutex
)

const statSummaryTTL = 30 * time.Second

// handleRemoteDownstreamBulk sets the downstream (sell-side) price for a
// batch of channels on a specific date. The profit report looks up
// (channel, day) by picking the latest row where date ≤ day, so setting
// the price once at the start of a rate change is enough — subsequent
// days inherit the value until a new row overrides.
func handleRemoteDownstreamBulk(c *gin.Context) {
	var body struct {
		ProfileID     int64   `json:"profile_id"`
		ChannelIDs    []int64 `json:"channel_ids"`
		DownstreamCNY float64 `json:"downstream_cny"`
		Date          string  `json:"date"` // YYYY-MM-DD; empty = today UTC
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.ProfileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	if len(body.ChannelIDs) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "channel_ids is required"})
		return
	}
	if body.DownstreamCNY < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "downstream_cny must be ≥ 0"})
		return
	}
	date := strings.TrimSpace(body.Date)
	if date == "" {
		date = time.Now().UTC().Format("2006-01-02")
	}
	if _, err := time.Parse("2006-01-02", date); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "date must be YYYY-MM-DD"})
		return
	}
	const maxIDs = 5000
	if len(body.ChannelIDs) > maxIDs {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("too many channel_ids (max %d)", maxIDs)})
		return
	}

	now := time.Now().Unix()
	updated := 0
	for _, chID := range body.ChannelIDs {
		if _, err := db.Exec(
			`INSERT INTO remote_channel_downstream
			   (profile_id, remote_channel_id, date, downstream_cny, updated_at)
			 VALUES ($1, $2, $3, $4, $5)
			 ON CONFLICT (profile_id, remote_channel_id, date)
			 DO UPDATE SET downstream_cny = EXCLUDED.downstream_cny,
			               updated_at    = EXCLUDED.updated_at`,
			body.ProfileID, chID, date, body.DownstreamCNY, now,
		); err != nil {
			log.Printf("[downstream-bulk] channel %d: %v", chID, err)
			continue
		}
		updated++
	}
	c.JSON(http.StatusOK, gin.H{"updated": updated, "date": date})
}

// ---- Per-profile per-day downstream discount ----

// remoteDownstreamRow mirrors one row of remote_downstream_daily; used by
// both the list handler and internal callers (profit report loader).
type remoteDownstreamRow struct {
	ProfileID int64   `json:"profile_id"`
	Date      string  `json:"date"`
	Discount  float64 `json:"discount"`
	Note      string  `json:"note,omitempty"`
	UpdatedAt int64   `json:"updated_at"`
}

// handleRemoteDownstreamDailyList returns every configured (profile,date)
// discount row within an optional date range. Frontend uses it to render
// the editor grid on the Profit page.
func handleRemoteDownstreamDailyList(c *gin.Context) {
	profileIDStr := c.Query("profile_id")
	start := strings.TrimSpace(c.Query("start"))
	end := strings.TrimSpace(c.Query("end"))
	q := `SELECT profile_id, date, discount, note, updated_at
	        FROM remote_downstream_daily`
	args := []any{}
	conds := []string{}
	if profileIDStr != "" {
		pid, err := strconv.ParseInt(profileIDStr, 10, 64)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid profile_id"})
			return
		}
		args = append(args, pid)
		conds = append(conds, fmt.Sprintf("profile_id = $%d", len(args)))
	}
	if start != "" {
		args = append(args, start)
		conds = append(conds, fmt.Sprintf("date >= $%d", len(args)))
	}
	if end != "" {
		args = append(args, end)
		conds = append(conds, fmt.Sprintf("date <= $%d", len(args)))
	}
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY profile_id, date DESC"

	rows, err := db.Query(q, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()
	out := make([]remoteDownstreamRow, 0)
	for rows.Next() {
		var r remoteDownstreamRow
		if err := rows.Scan(&r.ProfileID, &r.Date, &r.Discount, &r.Note, &r.UpdatedAt); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		out = append(out, r)
	}
	c.JSON(http.StatusOK, gin.H{"items": out})
}

// handleRemoteDownstreamDailyUpsert upserts one (profile,date) row. Same
// endpoint handles create and update — PK conflict swaps the values in.
func handleRemoteDownstreamDailyUpsert(c *gin.Context) {
	var body struct {
		ProfileID int64   `json:"profile_id"`
		Date      string  `json:"date"`
		Discount  float64 `json:"discount"`
		Note      string  `json:"note"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.ProfileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	date := strings.TrimSpace(body.Date)
	if date == "" {
		date = time.Now().UTC().Format("2006-01-02")
	}
	if _, err := time.Parse("2006-01-02", date); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "date must be YYYY-MM-DD"})
		return
	}
	if body.Discount < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "discount must be ≥ 0"})
		return
	}
	now := time.Now().Unix()
	if _, err := db.Exec(
		`INSERT INTO remote_downstream_daily (profile_id, date, discount, note, updated_at)
		 VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (profile_id, date)
		 DO UPDATE SET discount   = EXCLUDED.discount,
		               note       = EXCLUDED.note,
		               updated_at = EXCLUDED.updated_at`,
		body.ProfileID, date, body.Discount, strings.TrimSpace(body.Note), now,
	); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func handleRemoteDownstreamDailyDelete(c *gin.Context) {
	profileID, err := strconv.ParseInt(c.Query("profile_id"), 10, 64)
	if err != nil || profileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	date := strings.TrimSpace(c.Query("date"))
	if date == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "date is required"})
		return
	}
	res, err := db.Exec(
		`DELETE FROM remote_downstream_daily WHERE profile_id=$1 AND date=$2`,
		profileID, date,
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	n, _ := res.RowsAffected()
	c.JSON(http.StatusOK, gin.H{"deleted": n})
}

func handleRemoteStatSummary(c *gin.Context) {
	profileID, err := strconv.ParseInt(c.Query("profile_id"), 10, 64)
	if err != nil || profileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	statSummaryCacheMu.Lock()
	entry, ok := statSummaryCache[profileID]
	statSummaryCacheMu.Unlock()
	if ok && time.Since(entry.fetched) < statSummaryTTL {
		c.JSON(http.StatusOK, gin.H{"rpm": entry.rpm, "tpm": entry.tpm, "quota_last_hour": entry.quota, "cached": true})
		return
	}
	host, userID, token, err := loadRemoteProfileByID(profileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	now := time.Now()
	q := url.Values{}
	q.Set("type", "2")
	q.Set("start_timestamp", strconv.FormatInt(now.Add(-time.Hour).Unix(), 10))
	q.Set("end_timestamp", strconv.FormatInt(now.Unix(), 10))
	data, err := remoteDoJSON(ctx, http.MethodGet, host, "/api/log/stat", token, userID, q, nil)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	var stat struct {
		Quota int64 `json:"quota"`
		Rpm   int64 `json:"rpm"`
		Tpm   int64 `json:"tpm"`
	}
	if err := json.Unmarshal(data, &stat); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "decode: " + err.Error()})
		return
	}
	statSummaryCacheMu.Lock()
	statSummaryCache[profileID] = statSummaryEntry{rpm: stat.Rpm, tpm: stat.Tpm, quota: stat.Quota, fetched: now}
	statSummaryCacheMu.Unlock()
	c.JSON(http.StatusOK, gin.H{"rpm": stat.Rpm, "tpm": stat.Tpm, "quota_last_hour": stat.Quota, "cached": false})
}

// ---- Handler: delete one channel on the remote + purge local meta ----

func handleRemoteChannelDelete(c *gin.Context) {
	profileID, err := strconv.ParseInt(c.Query("profile_id"), 10, 64)
	if err != nil || profileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	channelID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || channelID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid channel id"})
		return
	}
	host, userID, token, err := loadRemoteProfileByID(profileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()
	if _, err := remoteDoJSON(ctx, http.MethodDelete, host, "/api/channel/"+strconv.FormatInt(channelID, 10), token, userID, nil, nil); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	// Best-effort meta cleanup; a leftover row is harmless but noisy.
	_ = deleteMeta(profileID, channelID)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// ---- Handler: test one key against Anthropic directly ----

// handleRemoteTestKey reuses testSingleKey which hits Anthropic directly and
// does not touch the remote new-api at all. Kept under /remote-newapi/* so
// the Remote Channels page can wire it up naturally.
func handleRemoteTestKey(c *gin.Context) {
	var body struct {
		Key   string `json:"key"`
		Model string `json:"model"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	key := strings.TrimSpace(body.Key)
	model := strings.TrimSpace(body.Model)
	if key == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "key is required"})
		return
	}
	if !supportedTestModels[model] {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported model"})
		return
	}
	res := testSingleKey(key, "claude", model)
	// The mask matches other endpoints; never echo the raw key back.
	res.Key = maskKey(key)
	c.JSON(http.StatusOK, res)
}

// ---- Handler: server-side channel test (like new-api's 测试) ----

// handleRemoteChannelTest tests an existing remote channel the same way new-api
// does: it calls the remote's GET /api/channel/test/:id with the profile token,
// so the remote runs the test with its own stored key — the operator never has
// to paste a key. Studio operators are scoped to their own channels; admin+ can
// test any channel on the profile. The remote returns {success, message, time}.
func handleRemoteChannelTest(c *gin.Context) {
	var body struct {
		ProfileID int64  `json:"profile_id"`
		ChannelID int64  `json:"channel_id"`
		Model     string `json:"model,omitempty"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.ProfileID <= 0 || body.ChannelID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id and channel_id are required"})
		return
	}
	// Reuse the usage-range scope: studio operators can only test channels they
	// own; admin+ callers can test anything on the profile.
	scoped, err := resolveUsageRangeChannelIDs(c, body.ProfileID, []int64{body.ChannelID})
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	inScope := false
	for _, id := range scoped {
		if id == body.ChannelID {
			inScope = true
			break
		}
	}
	if !inScope {
		c.JSON(http.StatusForbidden, gin.H{"error": "channel not in your scope"})
		return
	}

	host, userID, token, err := loadRemoteProfileByID(body.ProfileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	q := url.Values{}
	if m := strings.TrimSpace(body.Model); m != "" {
		q.Set("model", m)
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
	defer cancel()
	// The test endpoint returns {success,message,time} at the top level (no
	// data envelope), so read the raw body — remoteDoJSON would drop it.
	data, err := remoteDoRaw(ctx, http.MethodGet, host, "/api/channel/test/"+strconv.FormatInt(body.ChannelID, 10), token, userID, q, nil)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"ok": false, "message": err.Error(), "latency_ms": 0})
		return
	}
	var res struct {
		Success bool    `json:"success"`
		Message string  `json:"message"`
		Time    float64 `json:"time"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		c.JSON(http.StatusOK, gin.H{"ok": false, "message": "bad response from remote: " + err.Error(), "latency_ms": 0})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":         res.Success,
		"message":    res.Message,
		"latency_ms": int64(res.Time*1000 + 0.5),
	})
}

// ---- Handler: Azure channel region detection ----

// azureRegionModelsPath is a cheap authenticated probe (list models) that only
// needs the api-key header — no deployment name required.
const azureRegionModelsPath = "/openai/models?api-version=2024-10-21"

// azureRegions is the set of Azure OpenAI regional endpoints we probe. Missing
// a region only yields a false "not found"; it never produces a wrong hit, so
// this list can be extended as Azure adds regions.
var azureRegions = []string{
	"eastus", "eastus2", "westus", "westus3", "southcentralus", "northcentralus", "centralus",
	"westeurope", "northeurope", "francecentral", "swedencentral", "switzerlandnorth",
	"germanywestcentral", "norwayeast", "polandcentral", "uksouth", "japaneast", "koreacentral",
	"australiaeast", "southindia", "canadaeast", "canadacentral", "brazilsouth", "southafricanorth",
	"uaenorth", "spaincentral", "italynorth",
}

// handleRemoteChannelDetectRegion figures out which Azure region an existing
// Azure channel's key belongs to. Azure keys carry no region metadata — the
// region is only discoverable by probing each regional endpoint and seeing
// which one does NOT return 401. The key is read from the LOCAL encrypted
// store: Azure create writes only to remote_pending_key (channel_type=3), never
// to remote_channel_credential, so channels created outside this service (no
// local key) can't be probed. Scope rules match handleRemoteChannelTest.
func handleRemoteChannelDetectRegion(c *gin.Context) {
	var body struct {
		ProfileID int64 `json:"profile_id"`
		ChannelID int64 `json:"channel_id"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.ProfileID <= 0 || body.ChannelID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id and channel_id are required"})
		return
	}
	// Studio operators can only probe their own channels; admin+ any channel on
	// the profile.
	scoped, err := resolveUsageRangeChannelIDs(c, body.ProfileID, []int64{body.ChannelID})
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	inScope := false
	for _, id := range scoped {
		if id == body.ChannelID {
			inScope = true
			break
		}
	}
	if !inScope {
		c.JSON(http.StatusForbidden, gin.H{"error": "channel not in your scope"})
		return
	}

	// remote_pending_key is keyed on (profile_id, key_hash), so pick the newest
	// row that carries this channel id.
	var enc string
	err = db.QueryRow(
		`SELECT key_encrypted FROM remote_pending_key
		 WHERE profile_id = $1 AND remote_channel_id = $2 AND channel_type = 3
		 ORDER BY id DESC LIMIT 1`,
		body.ProfileID, body.ChannelID,
	).Scan(&enc)
	if err == sql.ErrNoRows {
		c.JSON(http.StatusOK, gin.H{"ok": false, "message": "无本地密钥（仅支持通过本服务上传的 Azure 渠道）"})
		return
	}
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"ok": false, "message": "读取本地密钥失败: " + err.Error()})
		return
	}
	key, err := decryptRemoteToken(enc)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"ok": false, "message": "解密本地密钥失败: " + err.Error()})
		return
	}
	key = strings.TrimSpace(key)
	if key == "" {
		c.JSON(http.StatusOK, gin.H{"ok": false, "message": "无本地密钥（仅支持通过本服务上传的 Azure 渠道）"})
		return
	}

	region := detectAzureRegion(c.Request.Context(), key)
	if region == "" {
		c.JSON(http.StatusOK, gin.H{"ok": false, "message": "未命中任何区域（key 可能失效，或区域不在探测列表）"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "region": region})
}

// detectAzureRegion probes every azureRegions endpoint concurrently with the
// given key and returns the first region whose endpoint accepts it (HTTP 200).
// 401 means wrong region / invalid key. Returns "" if none match. The first
// hit cancels the remaining in-flight probes.
func detectAzureRegion(parent context.Context, key string) string {
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	client := detectHTTPClient()
	hits := make(chan string, len(azureRegions))
	var wg sync.WaitGroup
	for _, region := range azureRegions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			endpoint := "https://" + region + ".api.cognitive.microsoft.com" + azureRegionModelsPath
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			if err != nil {
				return
			}
			req.Header.Set("api-key", key)
			resp, err := client.Do(req)
			if err != nil {
				return
			}
			io.Copy(io.Discard, io.LimitReader(resp.Body, detectMaxBodyBytes))
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				select {
				case hits <- region:
				default:
				}
				cancel() // first hit wins; abort the rest
			}
		}()
	}
	wg.Wait()
	close(hits)
	return <-hits
}

// ---- Handler: studio-scoped channel delete ----

// handleRemoteChannelDeleteOperator lets a studio operator delete a channel
// they uploaded (deletes it on the remote new-api via the profile token). Same
// effect as the admin delete but scoped: operators can only delete their own
// channels (resolveUsageRangeChannelIDs enforces tag + uploaded_by); admin+ can
// delete anything on the profile.
func handleRemoteChannelDeleteOperator(c *gin.Context) {
	var body struct {
		ProfileID int64 `json:"profile_id"`
		ChannelID int64 `json:"channel_id"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.ProfileID <= 0 || body.ChannelID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id and channel_id are required"})
		return
	}
	scoped, err := resolveUsageRangeChannelIDs(c, body.ProfileID, []int64{body.ChannelID})
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	inScope := false
	for _, id := range scoped {
		if id == body.ChannelID {
			inScope = true
			break
		}
	}
	if !inScope {
		c.JSON(http.StatusForbidden, gin.H{"error": "channel not in your scope"})
		return
	}

	host, userID, token, err := loadRemoteProfileByID(body.ProfileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()
	if _, err := remoteDoJSON(ctx, http.MethodDelete, host, "/api/channel/"+strconv.FormatInt(body.ChannelID, 10), token, userID, nil, nil); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	// Best-effort local cleanup so the row disappears from the operator's
	// mirror on the next read; meta rows are harmless if left behind.
	_ = deleteMeta(body.ProfileID, body.ChannelID)
	_, _ = db.Exec(`DELETE FROM remote_channel_current WHERE profile_id=$1 AND remote_channel_id=$2`, body.ProfileID, body.ChannelID)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// ---- Handler: studio-scoped channel edit ----

// handleRemoteChannelUpdateOperator lets a studio operator edit a channel they
// own. Deliberately a safe subset: name / status / group on the remote, plus
// local quota_usd / note. tag, priority and pricing stay admin-only (changing
// tag would move the channel out of the studio). Scoped by tag like the other
// operator handlers.
func handleRemoteChannelUpdateOperator(c *gin.Context) {
	var body struct {
		ProfileID  int64    `json:"profile_id"`
		ChannelID  int64    `json:"channel_id"`
		Name       *string  `json:"name,omitempty"`
		Status     *int     `json:"status,omitempty"`
		Group      *string  `json:"group,omitempty"`
		Models     *string  `json:"models,omitempty"`
		BaseURL    *string  `json:"base_url,omitempty"`
		APIVersion *string  `json:"api_version,omitempty"`
		QuotaUSD   *float64 `json:"quota_usd,omitempty"`
		Note       *string  `json:"note,omitempty"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.ProfileID <= 0 || body.ChannelID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id and channel_id are required"})
		return
	}
	scoped, err := resolveUsageRangeChannelIDs(c, body.ProfileID, []int64{body.ChannelID})
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	inScope := false
	for _, id := range scoped {
		if id == body.ChannelID {
			inScope = true
			break
		}
	}
	if !inScope {
		c.JSON(http.StatusForbidden, gin.H{"error": "channel not in your scope"})
		return
	}

	host, userID, token, err := loadRemoteProfileByID(body.ProfileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()
	if body.Name != nil || body.Group != nil ||
		body.Models != nil || body.BaseURL != nil || body.APIVersion != nil {
		data, err := remoteDoJSON(ctx, http.MethodGet, host, "/api/channel/"+strconv.FormatInt(body.ChannelID, 10), token, userID, nil, nil)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "fetch current: " + err.Error()})
			return
		}
		var current map[string]any
		if err := json.Unmarshal(data, &current); err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "decode current: " + err.Error()})
			return
		}
		if body.Name != nil {
			current["name"] = *body.Name
		}
		if body.Group != nil {
			current["group"] = *body.Group
		}
		if body.Models != nil {
			current["models"] = *body.Models
		}
		if body.BaseURL != nil {
			current["base_url"] = *body.BaseURL
		}
		if body.APIVersion != nil {
			// Azure api-version lives in channel.other.
			current["other"] = *body.APIVersion
		}
		if err := remotePutChannel(ctx, host, token, userID, current); err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "update: " + err.Error()})
			return
		}
	}
	if body.Status != nil {
		if err := remoteSetChannelStatus(ctx, host, token, userID, body.ChannelID, *body.Status); err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "update status: " + err.Error()})
			return
		}
	}

	if body.QuotaUSD != nil || body.Note != nil {
		note := ""
		if body.Note != nil {
			note = strings.TrimSpace(*body.Note)
		}
		if err := upsertMeta(body.ProfileID, body.ChannelID, body.QuotaUSD, nil, note, nil, nil); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "save meta: " + err.Error()})
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// ---- Handler: last-hour cost per channel + realtime rpm/tpm ----

// lastHourEntry caches everything /api/log/stat returns in one shot: the
// requested-window quota AND the remote's hardcoded-60s rpm/tpm. TTL is
// short (30s) since rpm/tpm are the "realtime" bit and a 5-min stale
// value defeats the point.
//
// errRpm mirrors rpm but for LogTypeError (type=5) rows — used to
// surface an error-rate column on the /remote-channels page. Fetched
// with the same TTL as the success stats via a piggyback call to
// /api/log/stat?type=5 per channel.
type lastHourEntry struct {
	quota   int64
	rpm     int64
	tpm     int64
	errRpm  int64
	fetched time.Time
}

var (
	lastHourCache   = make(map[string]lastHourEntry)
	lastHourCacheMu sync.Mutex
)

// The RPM/TPM columns were removed, so the interactive last-hour lookup
// no longer needs a 30s TTL for freshness. A 5-minute cache means
// selecting "加载 last-hour" from the toolbar doesn't hammer the remote
// even on repeated refreshes.
const lastHourTTL = 5 * time.Minute

// handleRemoteChannelLastHour returns quota (raw units) per channel for the
// last hour, computed from the remote's GET /api/log/stat endpoint. Cached
// per (profile_id, channel_id) for 5 minutes so refreshing the list doesn't
// hammer the remote.
func handleRemoteChannelLastHour(c *gin.Context) {
	var body struct {
		ProfileID  int64   `json:"profile_id"`
		ChannelIDs []int64 `json:"channel_ids"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.ProfileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	if len(body.ChannelIDs) == 0 {
		c.JSON(http.StatusOK, gin.H{"data": map[string]int64{}})
		return
	}
	const maxIDs = 200
	if len(body.ChannelIDs) > maxIDs {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("too many channel_ids (max %d)", maxIDs)})
		return
	}
	host, userID, token, err := loadRemoteProfileByID(body.ProfileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
	defer cancel()

	now := time.Now()
	oneHourAgo := now.Add(-time.Hour)

	// Three parallel maps keyed by channel_id-as-string so JSON serialises
	// cleanly to {channel_id: value} on the frontend. `data` preserves the
	// existing key (last-hour quota, raw units) so old clients keep working;
	// new clients also read `rpm` and `tpm`.
	dataOut := make(map[string]int64, len(body.ChannelIDs))
	rpmOut := make(map[string]int64, len(body.ChannelIDs))
	tpmOut := make(map[string]int64, len(body.ChannelIDs))
	errRpmOut := make(map[string]int64, len(body.ChannelIDs))
	for _, chID := range body.ChannelIDs {
		cacheKey := strconv.FormatInt(body.ProfileID, 10) + ":" + strconv.FormatInt(chID, 10)
		lastHourCacheMu.Lock()
		entry, ok := lastHourCache[cacheKey]
		lastHourCacheMu.Unlock()
		idStr := strconv.FormatInt(chID, 10)
		if ok && now.Sub(entry.fetched) < lastHourTTL {
			dataOut[idStr] = entry.quota
			rpmOut[idStr] = entry.rpm
			tpmOut[idStr] = entry.tpm
			errRpmOut[idStr] = entry.errRpm
			continue
		}
		// Two piggyback calls: successful logs (type=2, quota/rpm/tpm) and
		// error logs (type=5, rpm only — errors have 0 quota so quota/tpm
		// aren't meaningful). Cached together so a refresh doesn't double-hit.
		q := url.Values{}
		q.Set("type", "2")
		q.Set("channel", idStr)
		q.Set("start_timestamp", strconv.FormatInt(oneHourAgo.Unix(), 10))
		q.Set("end_timestamp", strconv.FormatInt(now.Unix(), 10))
		data, err := remoteDoJSON(ctx, http.MethodGet, host, "/api/log/stat", token, userID, q, nil)
		if err != nil {
			// One channel failing shouldn't block the rest — record 0 and press on.
			dataOut[idStr] = 0
			rpmOut[idStr] = 0
			tpmOut[idStr] = 0
			errRpmOut[idStr] = 0
			continue
		}
		// Remote returns {quota, rpm, tpm}; rpm/tpm are always over the last 60s
		// regardless of start/end_timestamp (hardcoded upstream), so we can trust
		// them as a realtime snapshot.
		var stat struct {
			Quota int64 `json:"quota"`
			Rpm   int64 `json:"rpm"`
			Tpm   int64 `json:"tpm"`
		}
		if err := json.Unmarshal(data, &stat); err != nil {
			dataOut[idStr] = 0
			rpmOut[idStr] = 0
			tpmOut[idStr] = 0
			errRpmOut[idStr] = 0
			continue
		}
		// Error stats — best-effort. If this call fails we keep the success
		// numbers and record err_rpm=0; the UI shows "—" and moves on.
		var errRpm int64
		qErr := url.Values{}
		qErr.Set("type", "5")
		qErr.Set("channel", idStr)
		qErr.Set("start_timestamp", strconv.FormatInt(oneHourAgo.Unix(), 10))
		qErr.Set("end_timestamp", strconv.FormatInt(now.Unix(), 10))
		if errData, errErr := remoteDoJSON(ctx, http.MethodGet, host, "/api/log/stat", token, userID, qErr, nil); errErr == nil {
			var errStat struct {
				Rpm int64 `json:"rpm"`
			}
			if err := json.Unmarshal(errData, &errStat); err == nil {
				errRpm = errStat.Rpm
			}
		}

		dataOut[idStr] = stat.Quota
		rpmOut[idStr] = stat.Rpm
		tpmOut[idStr] = stat.Tpm
		errRpmOut[idStr] = errRpm
		lastHourCacheMu.Lock()
		lastHourCache[cacheKey] = lastHourEntry{
			quota:   stat.Quota,
			rpm:     stat.Rpm,
			tpm:     stat.Tpm,
			errRpm:  errRpm,
			fetched: now,
		}
		lastHourCacheMu.Unlock()
	}
	c.JSON(http.StatusOK, gin.H{
		"data":    dataOut,
		"rpm":     rpmOut,
		"tpm":     tpmOut,
		"err_rpm": errRpmOut,
	})
}

// ---- Handler: per-channel usage over an arbitrary time range ----
//
// Studio-operator-visible list: "what did I spend on each of my keys
// today?" (with today as the default window). The frontend passes a
// start_ts + end_ts and optionally an explicit channel_ids list — when
// omitted we resolve the caller's owned channels the same way
// handleRemoteCachedChannels does, so we never leak channels outside
// their studio + uploaded_by scope.
//
// Data source is the remote's /api/log/stat?type=2 (matches
// handleRemoteChannelLastHour), which returns cumulative quota for the
// requested window. Per-channel result is cached for 60s so back-to-back
// refreshes don't refire the fanout, and the fanout itself is capped at
// 8 concurrent /api/log/stat calls so a profile with hundreds of
// channels doesn't stampede the remote.

type usageRangeEntry struct {
	quota   int64
	fetched time.Time
}

var (
	usageRangeCache   = make(map[string]usageRangeEntry)
	usageRangeCacheMu sync.Mutex
)

const (
	usageRangeTTL           = 60 * time.Second
	usageRangeMaxConcurrent = 8
	usageRangeMaxChannels   = 500
	usageRangeMaxWindowSec  = 90 * 24 * 3600 // 90 days
)

func handleRemoteChannelUsageRange(c *gin.Context) {
	var body struct {
		ProfileID  int64   `json:"profile_id"`
		StartTS    int64   `json:"start_timestamp"`
		EndTS      int64   `json:"end_timestamp"`
		ChannelIDs []int64 `json:"channel_ids,omitempty"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.ProfileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	if body.EndTS <= 0 {
		body.EndTS = time.Now().Unix()
	}
	if body.StartTS <= 0 || body.StartTS >= body.EndTS {
		c.JSON(http.StatusBadRequest, gin.H{"error": "start_timestamp must be > 0 and < end_timestamp"})
		return
	}
	if body.EndTS-body.StartTS > usageRangeMaxWindowSec {
		c.JSON(http.StatusBadRequest, gin.H{"error": "window too large (max 90 days)"})
		return
	}

	// Resolve the caller's channel scope. Studio operators are locked to
	// their own uploads; admin callers see everything on the profile.
	scopedIDs, err := resolveUsageRangeChannelIDs(c, body.ProfileID, body.ChannelIDs)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if len(scopedIDs) == 0 {
		c.JSON(http.StatusOK, gin.H{
			"data":               map[string]int64{},
			"failed_channel_ids": []int64{},
			"total_used_usd":     0.0,
			"start_timestamp":    body.StartTS,
			"end_timestamp":      body.EndTS,
		})
		return
	}
	if len(scopedIDs) > usageRangeMaxChannels {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("too many channels (max %d)", usageRangeMaxChannels)})
		return
	}

	host, userID, token, err := loadRemoteProfileByID(body.ProfileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 90*time.Second)
	defer cancel()

	// Sort so the cache key + response ordering is stable across calls.
	sort.Slice(scopedIDs, func(i, j int) bool { return scopedIDs[i] < scopedIDs[j] })

	results := make(map[int64]int64, len(scopedIDs))
	failed := make([]int64, 0)
	var resultsMu sync.Mutex
	sem := make(chan struct{}, usageRangeMaxConcurrent)
	var wg sync.WaitGroup

	now := time.Now()
	for _, chID := range scopedIDs {
		cacheKey := fmt.Sprintf("%d:%d:%d:%d", body.ProfileID, chID, body.StartTS, body.EndTS)
		usageRangeCacheMu.Lock()
		entry, ok := usageRangeCache[cacheKey]
		usageRangeCacheMu.Unlock()
		if ok && now.Sub(entry.fetched) < usageRangeTTL {
			resultsMu.Lock()
			results[chID] = entry.quota
			resultsMu.Unlock()
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(chID int64, cacheKey string) {
			defer wg.Done()
			defer func() { <-sem }()
			idStr := strconv.FormatInt(chID, 10)
			q := url.Values{}
			q.Set("type", "2")
			q.Set("channel", idStr)
			q.Set("start_timestamp", strconv.FormatInt(body.StartTS, 10))
			q.Set("end_timestamp", strconv.FormatInt(body.EndTS, 10))
			var stat struct {
				Quota int64 `json:"quota"`
			}
			err := remoteRetryRateLimited(ctx, remoteRateLimitBackoff, func() error {
				data, err := remoteDoJSON(ctx, http.MethodGet, host, "/api/log/stat", token, userID, q, nil)
				if err != nil {
					return err
				}
				return json.Unmarshal(data, &stat)
			})
			if err != nil {
				// One failure shouldn't blank the whole table, but it must not
				// read as "no usage" either: report it and leave it uncached
				// so the next refresh asks the remote again.
				log.Printf("[usage-range] profile %d channel %d: %v", body.ProfileID, chID, err)
				resultsMu.Lock()
				failed = append(failed, chID)
				resultsMu.Unlock()
				return
			}
			resultsMu.Lock()
			results[chID] = stat.Quota
			resultsMu.Unlock()
			usageRangeCacheMu.Lock()
			usageRangeCache[cacheKey] = usageRangeEntry{quota: stat.Quota, fetched: now}
			usageRangeCacheMu.Unlock()
		}(chID, cacheKey)
	}
	wg.Wait()

	dataOut := make(map[string]int64, len(results))
	var totalRaw int64
	for id, q := range results {
		dataOut[strconv.FormatInt(id, 10)] = q
		totalRaw += q
	}
	slices.Sort(failed)
	c.JSON(http.StatusOK, gin.H{
		"data": dataOut,
		// Channels whose remote stat call failed are absent from data and
		// from total_used_usd; the total only covers channels in data.
		"failed_channel_ids": failed,
		"total_used_usd":     float64(totalRaw) / usedQuotaPerUSD,
		"start_timestamp":    body.StartTS,
		"end_timestamp":      body.EndTS,
	})
}

// studioOwnedChannelCond is the remote_channel_current filter for the channels
// a studio owns on the profile bound as $1: rows tagged with the studio, plus
// untagged rows its pending queue created. studioParam is the placeholder
// bound to the studio.
func studioOwnedChannelCond(studioParam string) string {
	return `(tag = ` + studioParam + ` OR (COALESCE(tag, '') = '' AND remote_channel_id IN (
		SELECT remote_channel_id FROM remote_pending_key
		 WHERE profile_id = $1 AND tag = ` + studioParam + ` AND remote_channel_id > 0)))`
}

// resolveUsageRangeChannelIDs enforces studio-operator scoping. If the
// caller supplied channel_ids we intersect them with the operator's
// owned set (same filter as handleRemoteCachedChannels); admin callers
// get whatever they asked for, or all channels on the profile if they
// asked for none.
func resolveUsageRangeChannelIDs(c *gin.Context, profileID int64, requested []int64) ([]int64, error) {
	if !callerNeedsRemoteStudioLock(c) {
		if len(requested) > 0 {
			return requested, nil
		}
		rows, err := db.Query(
			`SELECT remote_channel_id FROM remote_channel_current WHERE profile_id=$1`,
			profileID,
		)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := make([]int64, 0)
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			out = append(out, id)
		}
		return out, nil
	}
	studio := callerStudio(c)
	if studio == "" {
		return nil, errors.New("your account has no studio binding; ask an admin to bind one before viewing usage")
	}
	// Match by the mirror's own tag (set to the studio at upload) instead of
	// joining remote_pending_key by remote_channel_id — the pending attribution
	// id can drift from the live channel id (see handleRemoteCachedChannels),
	// which silently dropped channels from usage/test/delete scope. Untagged
	// rows fall back to the pending attribution (see handleRemoteCachedChannels).
	rows, err := db.Query(
		`SELECT remote_channel_id FROM remote_channel_current WHERE profile_id=$1 AND `+studioOwnedChannelCond("$2"),
		profileID, studio,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	owned := make(map[int64]struct{})
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		owned[id] = struct{}{}
	}
	if len(requested) == 0 {
		out := make([]int64, 0, len(owned))
		for id := range owned {
			out = append(out, id)
		}
		return out, nil
	}
	out := make([]int64, 0, len(requested))
	for _, id := range requested {
		if _, ok := owned[id]; ok {
			out = append(out, id)
		}
	}
	return out, nil
}

// ---- Handler: per-channel error breakdown ----

// errorBreakdownTTL — cache the categorised counts a little longer than
// the last-hour stats. Errors don't shift by the second, and a paginated
// log fetch is heavier than /api/log/stat.
const errorBreakdownTTL = 5 * time.Minute

// errorBreakdownEntry caches one breakdown per (profile_id, channel_id, window).
type errorBreakdownEntry struct {
	total   int64
	buckets []errorBucket
	fetched time.Time
}

type errorBucket struct {
	ErrorType  string `json:"error_type"`
	StatusCode int    `json:"status_code"`
	Count      int    `json:"count"`
}

var (
	errorBreakdownCache   = make(map[string]errorBreakdownEntry)
	errorBreakdownCacheMu sync.Mutex
)

// handleRemoteChannelErrors returns the categorised breakdown of error
// logs (LogTypeError=5) for a single channel over `window_sec` seconds
// (default 3600). Groups by (error_type, status_code) from log.other
// JSON. Cached for 5 minutes per (profile_id, channel_id, window) so
// repeated inspection doesn't hammer the remote.
//
// Response:
//
//	{
//	  "total":   425,
//	  "buckets": [{"error_type":"openai_error","status_code":429,"count":300}, ...]
//	}
func handleRemoteChannelErrors(c *gin.Context) {
	var body struct {
		ProfileID int64 `json:"profile_id"`
		ChannelID int64 `json:"channel_id"`
		WindowSec int64 `json:"window_sec"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.ProfileID <= 0 || body.ChannelID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id and channel_id are required"})
		return
	}
	if body.WindowSec <= 0 || body.WindowSec > 24*3600 {
		body.WindowSec = 3600
	}

	cacheKey := fmt.Sprintf("%d:%d:%d", body.ProfileID, body.ChannelID, body.WindowSec)
	now := time.Now()
	errorBreakdownCacheMu.Lock()
	entry, ok := errorBreakdownCache[cacheKey]
	errorBreakdownCacheMu.Unlock()
	if ok && now.Sub(entry.fetched) < errorBreakdownTTL {
		c.JSON(http.StatusOK, gin.H{"total": entry.total, "buckets": entry.buckets, "cached": true})
		return
	}

	host, userID, token, err := loadRemoteProfileByID(body.ProfileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()

	windowStart := now.Add(-time.Duration(body.WindowSec) * time.Second)
	// One page of up to 200 rows. If the channel has > 200 errors in the
	// window we truncate — but the pageInfo.total from the remote gives
	// the real total, so the top-level count stays honest even when the
	// bucket breakdown is a sample. Sufficient for a UI hover.
	q := url.Values{}
	q.Set("type", "5")
	q.Set("channel", strconv.FormatInt(body.ChannelID, 10))
	q.Set("start_timestamp", strconv.FormatInt(windowStart.Unix(), 10))
	q.Set("end_timestamp", strconv.FormatInt(now.Unix(), 10))
	q.Set("p", "1")
	q.Set("page_size", "200")

	data, err := remoteDoJSON(ctx, http.MethodGet, host, "/api/log/", token, userID, q, nil)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}

	// Remote paginated response wraps items + total.
	var resp struct {
		Items []struct {
			Content string `json:"content"`
			Other   string `json:"other"`
		} `json:"items"`
		Total int64 `json:"total"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "decode: " + err.Error()})
		return
	}

	// Aggregate by (error_type, status_code). Missing / unparseable values
	// fall into ("unknown", 0) so nothing is silently dropped.
	type key struct {
		Type   string
		Status int
	}
	counts := make(map[key]int)
	for _, it := range resp.Items {
		var oj map[string]interface{}
		_ = json.Unmarshal([]byte(it.Other), &oj)
		var k key
		if s, ok := oj["error_type"].(string); ok {
			k.Type = s
		} else {
			k.Type = "unknown"
		}
		if v, ok := oj["status_code"].(float64); ok {
			k.Status = int(v)
		}
		counts[k]++
	}
	buckets := make([]errorBucket, 0, len(counts))
	for k, n := range counts {
		buckets = append(buckets, errorBucket{ErrorType: k.Type, StatusCode: k.Status, Count: n})
	}
	// Sort descending by count for stable UI order.
	sort.Slice(buckets, func(i, j int) bool {
		if buckets[i].Count != buckets[j].Count {
			return buckets[i].Count > buckets[j].Count
		}
		if buckets[i].ErrorType != buckets[j].ErrorType {
			return buckets[i].ErrorType < buckets[j].ErrorType
		}
		return buckets[i].StatusCode < buckets[j].StatusCode
	})

	errorBreakdownCacheMu.Lock()
	errorBreakdownCache[cacheKey] = errorBreakdownEntry{total: resp.Total, buckets: buckets, fetched: now}
	errorBreakdownCacheMu.Unlock()

	c.JSON(http.StatusOK, gin.H{
		"total":       resp.Total,
		"buckets":     buckets,
		"sample_size": len(resp.Items),
		"window_sec":  body.WindowSec,
	})
}

// ---- Handler: per-channel success / error counts over a window ----

// channelCountsTTL — 5min cache lines up with the error-breakdown cache
// and prevents refresh spam. Counts don't shift by the second and users
// typically eyeball one profile at a time.
const channelCountsTTL = 5 * time.Minute

type channelCountsEntry struct {
	success int64
	errors  int64
	fetched time.Time
}

var (
	channelCountsCache   = make(map[string]channelCountsEntry)
	channelCountsCacheMu sync.Mutex
)

// handleRemoteChannelCounts returns exact success + error counts for
// each channel over the last `window_sec` seconds. Uses the remote's
// paginated /api/log/ endpoint with page_size=1 to grab `total` from
// pageInfo — cheap regardless of the actual count. Two calls per
// channel (type=2 success, type=5 error).
//
// Response:
//
//	{"data": {"123": {"success": 8123, "errors": 425}, ...}, "window_sec": 3600}
func handleRemoteChannelCounts(c *gin.Context) {
	var body struct {
		ProfileID  int64   `json:"profile_id"`
		ChannelIDs []int64 `json:"channel_ids"`
		WindowSec  int64   `json:"window_sec"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.ProfileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	if len(body.ChannelIDs) == 0 {
		c.JSON(http.StatusOK, gin.H{"data": map[string]any{}})
		return
	}
	const maxIDs = 200
	if len(body.ChannelIDs) > maxIDs {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("too many channel_ids (max %d)", maxIDs)})
		return
	}
	if body.WindowSec <= 0 || body.WindowSec > 7*24*3600 {
		body.WindowSec = 3600
	}

	host, userID, token, err := loadRemoteProfileByID(body.ProfileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 120*time.Second)
	defer cancel()

	now := time.Now()
	windowStart := now.Add(-time.Duration(body.WindowSec) * time.Second)

	type row struct {
		Success int64 `json:"success"`
		Errors  int64 `json:"errors"`
	}
	out := make(map[string]row, len(body.ChannelIDs))

	// One-page probe of the paginated log endpoint. We only need `total`;
	// pull the smallest page possible to stay fast.
	probe := func(logType int, chID int64) int64 {
		q := url.Values{}
		q.Set("type", strconv.Itoa(logType))
		q.Set("channel", strconv.FormatInt(chID, 10))
		q.Set("start_timestamp", strconv.FormatInt(windowStart.Unix(), 10))
		q.Set("end_timestamp", strconv.FormatInt(now.Unix(), 10))
		q.Set("p", "1")
		q.Set("page_size", "1")
		data, err := remoteDoJSON(ctx, http.MethodGet, host, "/api/log/", token, userID, q, nil)
		if err != nil {
			return 0
		}
		var resp struct {
			Total int64 `json:"total"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return 0
		}
		return resp.Total
	}

	// Partition into cache hits (served instantly) and misses (probed
	// concurrently below). Cache hits fill `out` directly; misses go
	// through a bounded worker pool so a 200-channel refresh doesn't
	// serialise into a minute-long request.
	type miss struct {
		chID  int64
		idStr string
	}
	misses := make([]miss, 0, len(body.ChannelIDs))
	var outMu sync.Mutex
	for _, chID := range body.ChannelIDs {
		cacheKey := fmt.Sprintf("%d:%d:%d", body.ProfileID, chID, body.WindowSec)
		channelCountsCacheMu.Lock()
		entry, ok := channelCountsCache[cacheKey]
		channelCountsCacheMu.Unlock()
		idStr := strconv.FormatInt(chID, 10)
		if ok && now.Sub(entry.fetched) < channelCountsTTL {
			out[idStr] = row{Success: entry.success, Errors: entry.errors}
			continue
		}
		misses = append(misses, miss{chID: chID, idStr: idStr})
	}
	if len(misses) > 0 {
		// 8 workers ≈ 25 request-pairs per worker at 200 misses. Enough
		// concurrency to matter without hammering the remote — its
		// /api/log/ query is DB-bound and can pile up under contention.
		const workers = 8
		var wg sync.WaitGroup
		sem := make(chan struct{}, workers)
		for _, m := range misses {
			m := m
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				successCount := probe(2, m.chID)
				errorCount := probe(5, m.chID)
				outMu.Lock()
				out[m.idStr] = row{Success: successCount, Errors: errorCount}
				outMu.Unlock()
				cacheKey := fmt.Sprintf("%d:%d:%d", body.ProfileID, m.chID, body.WindowSec)
				channelCountsCacheMu.Lock()
				channelCountsCache[cacheKey] = channelCountsEntry{
					success: successCount,
					errors:  errorCount,
					fetched: now,
				}
				channelCountsCacheMu.Unlock()
			}()
		}
		wg.Wait()
	}

	c.JSON(http.StatusOK, gin.H{
		"data":       out,
		"window_sec": body.WindowSec,
	})
}

// ---- Handler: profile-wide error summary + bucket breakdown ----

// Now that errors come from the local mirror (kept fresh by the 60s
// sync loop), the summary itself only needs a short cache to
// deduplicate concurrent UI refreshes.
const profileErrorSummaryTTL = 30 * time.Second

type profileErrorSummaryEntry struct {
	totalSuccess int64
	totalErrors  int64
	buckets      []errorBucket
	sampleSize   int
	fetched      time.Time
}

var (
	profileErrorSummaryCache   = make(map[string]profileErrorSummaryEntry)
	profileErrorSummaryCacheMu sync.Mutex
)

// handleRemoteProfileErrorSummary returns profile-wide error stats over
// `window_sec` seconds (default 3600, max 7d).
//   - true totals via /api/log/?page_size=1&type=X reading pageInfo.total
//   - bucket distribution via one page of up to 500 recent error rows;
//     each row's `other` JSON contributes an (error_type, status_code)
//     tuple. When the bucket sample is smaller than total_errors the
//     bucket counts are scaled proportionally so the numbers reconcile.
//
// Response:
//
//	{
//	  "total_success": 12345,
//	  "total_errors":  678,
//	  "error_rate":    0.0521,
//	  "buckets": [
//	    {"error_type":"openai_error","status_code":429,"count":300,"share":0.442},
//	    ...
//	  ],
//	  "sample_size":  500,
//	  "truncated":    true,
//	  "window_sec":   3600
//	}
func handleRemoteProfileErrorSummary(c *gin.Context) {
	profileID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || profileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid profile id"})
		return
	}
	windowSec, _ := strconv.ParseInt(c.DefaultQuery("window_sec", "3600"), 10, 64)
	if windowSec <= 0 || windowSec > 7*24*3600 {
		windowSec = 3600
	}

	cacheKey := fmt.Sprintf("%d:%d", profileID, windowSec)
	now := time.Now()
	profileErrorSummaryCacheMu.Lock()
	entry, ok := profileErrorSummaryCache[cacheKey]
	profileErrorSummaryCacheMu.Unlock()
	if ok && now.Sub(entry.fetched) < profileErrorSummaryTTL {
		writeProfileErrorSummary(c, entry, windowSec, true, profileID)
		return
	}

	windowStart := now.Add(-time.Duration(windowSec) * time.Second)

	// Error side is entirely local now — startRemoteErrorLogSync keeps
	// remote_error_log fresh on a 60s tick, and the query is a couple
	// of indexed range scans. Precise for any window we have coverage
	// for; the response's `sync_lag_sec` tells the UI when we last
	// caught up so it can flag stale windows.
	var totalErrors int64
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM remote_error_log
		  WHERE profile_id = $1 AND created_at >= $2 AND created_at <= $3`,
		profileID, windowStart.Unix(), now.Unix(),
	).Scan(&totalErrors); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "local errors: " + err.Error()})
		return
	}

	// Bucket breakdown — pure local aggregation, exact counts.
	bucketRows, err := db.Query(
		`SELECT COALESCE(NULLIF(error_type,''),'unknown') AS et,
		        status_code,
		        COUNT(*)
		   FROM remote_error_log
		  WHERE profile_id = $1 AND created_at >= $2 AND created_at <= $3
		  GROUP BY et, status_code
		  ORDER BY COUNT(*) DESC, status_code ASC, et ASC
		  LIMIT 200`,
		profileID, windowStart.Unix(), now.Unix(),
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "local buckets: " + err.Error()})
		return
	}
	buckets := make([]errorBucket, 0)
	for bucketRows.Next() {
		var b errorBucket
		if err := bucketRows.Scan(&b.ErrorType, &b.StatusCode, &b.Count); err != nil {
			bucketRows.Close()
			c.JSON(http.StatusInternalServerError, gin.H{"error": "scan bucket: " + err.Error()})
			return
		}
		buckets = append(buckets, b)
	}
	bucketRows.Close()

	// Success side still needs remote — one page_size=1 call gets the
	// exact total via pageInfo. Wrapped in a short timeout so a flaky
	// remote can't stall the local-only path.
	host, userID, token, err := loadRemoteProfileByID(profileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	var totalSuccess int64
	q := url.Values{}
	q.Set("type", "2")
	q.Set("start_timestamp", strconv.FormatInt(windowStart.Unix(), 10))
	q.Set("end_timestamp", strconv.FormatInt(now.Unix(), 10))
	q.Set("p", "1")
	q.Set("page_size", "1")
	if data, err := remoteDoJSON(ctx, http.MethodGet, host, "/api/log/", token, userID, q, nil); err == nil {
		var resp struct {
			Total int64 `json:"total"`
		}
		if err := json.Unmarshal(data, &resp); err == nil {
			totalSuccess = resp.Total
		}
	}

	entry = profileErrorSummaryEntry{
		totalSuccess: totalSuccess,
		totalErrors:  totalErrors,
		buckets:      buckets,
		sampleSize:   int(totalErrors), // exact — buckets aren't sampled
		fetched:      now,
	}
	profileErrorSummaryCacheMu.Lock()
	profileErrorSummaryCache[cacheKey] = entry
	profileErrorSummaryCacheMu.Unlock()

	writeProfileErrorSummary(c, entry, windowSec, false, profileID)
}

func writeProfileErrorSummary(c *gin.Context, e profileErrorSummaryEntry, windowSec int64, cached bool, profileID int64) {
	total := e.totalSuccess + e.totalErrors
	rate := 0.0
	if total > 0 {
		rate = float64(e.totalErrors) / float64(total)
	}
	type wireBucket struct {
		ErrorType  string  `json:"error_type"`
		StatusCode int     `json:"status_code"`
		Count      int     `json:"count"`
		Share      float64 `json:"share"`
	}
	buckets := make([]wireBucket, 0, len(e.buckets))
	for _, b := range e.buckets {
		share := 0.0
		if e.totalErrors > 0 {
			share = float64(b.Count) / float64(e.totalErrors)
		}
		buckets = append(buckets, wireBucket{
			ErrorType:  b.ErrorType,
			StatusCode: b.StatusCode,
			Count:      b.Count,
			Share:      share,
		})
	}
	// Sync lag lets the UI flag "just deployed / still catching up".
	var lastSynced int64
	_ = db.QueryRow(
		`SELECT last_synced_at FROM remote_error_sync_state WHERE profile_id=$1`,
		profileID,
	).Scan(&lastSynced)
	var lag int64
	if lastSynced > 0 {
		lag = time.Now().Unix() - lastSynced
		if lag < 0 {
			lag = 0
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"total_success":  e.totalSuccess,
		"total_errors":   e.totalErrors,
		"error_rate":     rate,
		"buckets":        buckets,
		"sample_size":    e.sampleSize,
		"truncated":      false,
		"window_sec":     windowSec,
		"cached":         cached,
		"last_synced_at": lastSynced,
		"sync_lag_sec":   lag,
	})
}

// ---- Error-log sync: pull remote error logs to local table ----

const (
	// errorLogSyncInterval is how often we run one sync tick per profile.
	errorLogSyncInterval = 60 * time.Second
	// errorLogPageSize matches the remote's hard cap. newapi
	// (common/page_info.go GetPageQuery) silently caps page_size at 100
	// — asking for more just means our short-page break condition
	// trips on page 1 and we sync ~100 rows/tick instead of the
	// intended throughput. Keep this at 100 so the short-page check
	// stays honest.
	errorLogPageSize = 100
	// errorLogPagesPerTick bounds the pagination depth per tick so a
	// backlog doesn't monopolise the sync loop. With page_size=100 the
	// per-tick cap is 100 × pagesPerTick rows. 2000 rows/min is plenty
	// for realistic error volumes; a genuine flood catches up over
	// subsequent ticks.
	errorLogPagesPerTick = 20
	// errorLogInitialBackfill is how far back we go on first sync per
	// profile (last_synced_at = 0). Trades startup time for immediate
	// usefulness on the "过去 24 小时" window.
	errorLogInitialBackfill = 24 * time.Hour
	// errorLogOverlap is how far we rewind from the high-water mark on
	// each incremental sync to catch any late-arriving remote rows.
	errorLogOverlap = 60 * time.Second
	// errorLogContentTrim caps the persisted content_snippet size so a
	// verbose upstream error doesn't blow up the table.
	errorLogContentTrim = 512
	// errorLogRetention drops rows older than this age. Kept aligned
	// with remote_channel_snapshot's default retention semantics.
	errorLogRetention         = 14 * 24 * time.Hour
	errorLogRetentionInterval = time.Hour
)

// startRemoteErrorLogSync launches the per-profile sync loop. Each tick
// finds every configured remote profile and, one at a time, pulls new
// error log rows since the last high-water mark (or 24h back on first
// run). Serial across profiles to bound remote load — a deployment
// with dozens of profiles still uses at most 1 remote in flight.
func startRemoteErrorLogSync() {
	go func() {
		time.Sleep(3 * time.Second) // let the schema settle
		tick := time.NewTicker(errorLogSyncInterval)
		defer tick.Stop()
		if IsLeader() {
			syncAllProfilesErrorLogs()
		}
		for range tick.C {
			if !IsLeader() {
				continue
			}
			syncAllProfilesErrorLogs()
		}
	}()
	go func() {
		tick := time.NewTicker(errorLogRetentionInterval)
		defer tick.Stop()
		if IsLeader() {
			pruneRemoteErrorLogs()
		}
		for range tick.C {
			if !IsLeader() {
				continue
			}
			pruneRemoteErrorLogs()
		}
	}()
}

func syncAllProfilesErrorLogs() {
	// Seller-mode profiles have no /api/log access.
	rows, err := db.Query(`SELECT id FROM remote_newapi_profile WHERE api_mode <> 'seller' ORDER BY id`)
	if err != nil {
		log.Printf("[error-sync] list profiles: %v", err)
		return
	}
	ids := make([]int64, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			log.Printf("[error-sync] scan profile id: %v", err)
			return
		}
		ids = append(ids, id)
	}
	rows.Close()
	for _, pid := range ids {
		syncOneProfileErrorLogs(pid)
	}
	// Fresh 429s just landed; let the model cooldown loop act on them now
	// instead of waiting for its own tick.
	nudgeRemoteModelCooldown()
}

func syncOneProfileErrorLogs(profileID int64) {
	host, userID, token, err := loadRemoteProfileByID(profileID)
	if err != nil {
		recordErrorSyncFailure(profileID, "load profile: "+err.Error())
		return
	}

	// Read HWM. Missing row = first ever sync for this profile; fall
	// back to (now - initial backfill).
	var lastSynced int64
	if err := db.QueryRow(
		`SELECT last_synced_at FROM remote_error_sync_state WHERE profile_id=$1`,
		profileID,
	).Scan(&lastSynced); err != nil && err != sql.ErrNoRows {
		recordErrorSyncFailure(profileID, "read state: "+err.Error())
		return
	}
	now := time.Now()
	var startAt int64
	if lastSynced == 0 {
		startAt = now.Add(-errorLogInitialBackfill).Unix()
	} else {
		startAt = lastSynced - int64(errorLogOverlap.Seconds())
	}
	endAt := now.Unix()

	// Feeds the model cooldown, so it rides the scheduling lane.
	ctx, cancel := context.WithTimeout(withRemoteSchedLane(context.Background()), 90*time.Second)
	defer cancel()

	ingested := 0
	maxCreated := lastSynced
	remoteTotal := int64(-1)
	pagesRead := 0
	drained := false
	for page := 1; page <= errorLogPagesPerTick; page++ {
		pagesRead = page
		q := url.Values{}
		q.Set("type", "5")
		q.Set("start_timestamp", strconv.FormatInt(startAt, 10))
		q.Set("end_timestamp", strconv.FormatInt(endAt, 10))
		q.Set("p", strconv.Itoa(page))
		q.Set("page_size", strconv.Itoa(errorLogPageSize))
		data, err := remoteDoJSON(ctx, http.MethodGet, host, "/api/log/", token, userID, q, nil)
		if err != nil {
			recordErrorSyncFailure(profileID, fmt.Sprintf("page %d: %v", page, err))
			return
		}
		var resp struct {
			Items []struct {
				ID        int64  `json:"id"`
				ChannelId int64  `json:"channel_id"`
				Channel   int64  `json:"channel"` // newer new-api names it `channel`
				CreatedAt int64  `json:"created_at"`
				ModelName string `json:"model_name"`
				TokenName string `json:"token_name"`
				Group     string `json:"group"`
				Content   string `json:"content"`
				Other     string `json:"other"`
			} `json:"items"`
			Total int64 `json:"total"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			recordErrorSyncFailure(profileID, fmt.Sprintf("page %d decode: %v", page, err))
			return
		}
		if remoteTotal < 0 {
			remoteTotal = resp.Total
		}
		if len(resp.Items) == 0 {
			drained = true
			break
		}
		for _, it := range resp.Items {
			if it.CreatedAt > maxCreated {
				maxCreated = it.CreatedAt
			}
			if it.ChannelId == 0 {
				it.ChannelId = it.Channel
			}
			et, sc, ec, rp := parseErrorLogOther(it.Other)
			snippet := it.Content
			if len(snippet) > errorLogContentTrim {
				snippet = snippet[:errorLogContentTrim]
			}
			// Sanitize any accidental key material or bearer token.
			snippet = sanitizeUpstreamErrorSnippet(snippet)
			res, err := db.Exec(
				`INSERT INTO remote_error_log
				  (profile_id, remote_log_id, channel_id, model_name, token_name, group_name,
				   created_at, ingested_at, error_type, status_code, error_code, request_path, content_snippet)
				 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
				 ON CONFLICT (profile_id, remote_log_id) DO NOTHING`,
				profileID, it.ID, it.ChannelId, it.ModelName, it.TokenName, it.Group,
				it.CreatedAt, now.Unix(), et, sc, ec, rp, snippet,
			)
			if err != nil {
				recordErrorSyncFailure(profileID, "insert: "+err.Error())
				return
			}
			if n, _ := res.RowsAffected(); n > 0 {
				ingested++
			}
		}
		// If this page came back short of the requested size, we've
		// caught up — no need to fetch page+1.
		if len(resp.Items) < errorLogPageSize {
			drained = true
			break
		}
	}
	// Log backlog when we hit the tick cap without draining: remote
	// clearly has more rows in the window than we managed to ingest.
	// The gap fills over subsequent ticks unless the error rate is
	// higher than pageSize × pagesPerTick per minute (2000 by default).
	if !drained && pagesRead >= errorLogPagesPerTick && remoteTotal > int64(ingested) {
		log.Printf("[error-sync] profile=%d BACKLOG: ingested=%d/tick, remote_total=%d (window %ds, next tick will resume)",
			profileID, ingested, remoteTotal, endAt-startAt)
	}

	// Update state row. UPSERT so first-ever run creates it.
	_, err = db.Exec(
		`INSERT INTO remote_error_sync_state (profile_id, last_synced_at, last_run_at, last_error, total_ingested)
		 VALUES ($1, $2, $3, '', $4)
		 ON CONFLICT (profile_id) DO UPDATE
		   SET last_synced_at = GREATEST(remote_error_sync_state.last_synced_at, EXCLUDED.last_synced_at),
		       last_run_at    = EXCLUDED.last_run_at,
		       last_error     = '',
		       total_ingested = remote_error_sync_state.total_ingested + EXCLUDED.total_ingested`,
		profileID, maxCreated, now.Unix(), int64(ingested),
	)
	if err != nil {
		log.Printf("[error-sync] update state for profile=%d: %v", profileID, err)
		return
	}
	if ingested > 0 {
		log.Printf("[error-sync] profile=%d ingested=%d hwm=%d", profileID, ingested, maxCreated)
	}
}

func recordErrorSyncFailure(profileID int64, reason string) {
	log.Printf("[error-sync] profile=%d FAILED: %s", profileID, reason)
	now := time.Now().Unix()
	// Cap the failure message length to avoid pathological content.
	if len(reason) > 500 {
		reason = reason[:500]
	}
	reason = strings.ToValidUTF8(reason, "")
	_, err := db.Exec(
		`INSERT INTO remote_error_sync_state (profile_id, last_synced_at, last_run_at, last_error, total_ingested)
		 VALUES ($1, 0, $2, $3, 0)
		 ON CONFLICT (profile_id) DO UPDATE
		   SET last_run_at = EXCLUDED.last_run_at,
		       last_error  = EXCLUDED.last_error`,
		profileID, now, reason,
	)
	if err != nil {
		log.Printf("[error-sync] record failure for profile=%d: %v", profileID, err)
	}
}

// parseErrorLogOther extracts the fields we care about from the
// json-encoded `other` blob newapi attaches to error logs
// (see controller/relay.go RecordErrorLog callsite).
func parseErrorLogOther(otherJSON string) (errorType string, statusCode int, errorCode, requestPath string) {
	if otherJSON == "" {
		return "unknown", 0, "", ""
	}
	var oj map[string]interface{}
	if err := json.Unmarshal([]byte(otherJSON), &oj); err != nil {
		return "unknown", 0, "", ""
	}
	if s, ok := oj["error_type"].(string); ok {
		errorType = s
	}
	if errorType == "" {
		errorType = "unknown"
	}
	if v, ok := oj["status_code"].(float64); ok {
		statusCode = int(v)
	}
	if s, ok := oj["error_code"].(string); ok {
		errorCode = s
	} else if v, ok := oj["error_code"].(float64); ok {
		errorCode = strconv.FormatFloat(v, 'f', -1, 64)
	}
	if s, ok := oj["request_path"].(string); ok {
		requestPath = s
	}
	return
}

// sanitizeUpstreamErrorSnippet strips a couple of well-known key-shaped
// substrings out of an upstream error message before persisting it, so
// we don't accidentally hold onto anything that resembles a token in
// content_snippet. Cheap, best-effort — the primary guard is that
// error logs don't usually echo full tokens back in the first place.
var (
	keyLikePattern1 = regexp.MustCompile(`sk-[A-Za-z0-9\-_]{16,}`)
	keyLikePattern2 = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9\-_.]{16,}`)
	keyLikePattern3 = regexp.MustCompile(`(?i)api[_-]?key["'\s:=]+[A-Za-z0-9\-_]{16,}`)
)

func sanitizeUpstreamErrorSnippet(s string) string {
	s = keyLikePattern1.ReplaceAllString(s, "sk-****")
	s = keyLikePattern2.ReplaceAllString(s, "Bearer ****")
	s = keyLikePattern3.ReplaceAllString(s, "api_key=****")
	return s
}

func pruneRemoteErrorLogs() {
	cutoff := time.Now().Add(-errorLogRetention).Unix()
	res, err := db.Exec(`DELETE FROM remote_error_log WHERE created_at < $1`, cutoff)
	if err != nil {
		log.Printf("[error-sync] prune: %v", err)
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("[error-sync] pruned %d rows older than %s", n, errorLogRetention)
	}
}

// ---- Auto-disable-on-quota loop ----
//
// For each channel where remote_channel_meta.auto_disable=TRUE and
// meta.quota_usd is set, and the mirrored used_usd (used_quota / 500000)
// has climbed to at least quota_usd - auto_disable_reserve_usd, this loop
// PUTs the remote channel with status=2 (manually disabled). Runs on an
// independent cadence from the 15-min snapshot loop so operators can turn
// it off / speed it up without disturbing snapshotting. Once a channel is
// flipped to status=2 the SQL predicate drops it, so the loop is
// idempotent even before the next mirror sync catches up.

const (
	cfgRemoteAutoDisableEnabled     = "remote_auto_disable_enabled"
	cfgRemoteAutoDisableIntervalSec = "remote_auto_disable_interval_sec"

	remoteAutoDisableIntervalDef = 30
	remoteAutoDisableIntervalMin = 5
	remoteAutoDisableIntervalMax = 3600
)

type remoteAutoDisableConfig struct {
	Enabled     bool `json:"enabled"`
	IntervalSec int  `json:"interval_sec"`
}

func loadRemoteAutoDisableConfig() remoteAutoDisableConfig {
	out := remoteAutoDisableConfig{
		Enabled:     false,
		IntervalSec: remoteAutoDisableIntervalDef,
	}
	var v string
	if err := db.QueryRow(`SELECT value FROM report_config WHERE key=$1`, cfgRemoteAutoDisableEnabled).Scan(&v); err == nil {
		s := strings.TrimSpace(v)
		out.Enabled = s == "true" || s == "1"
	}
	if err := db.QueryRow(`SELECT value FROM report_config WHERE key=$1`, cfgRemoteAutoDisableIntervalSec).Scan(&v); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			out.IntervalSec = n
		}
	}
	if out.IntervalSec < remoteAutoDisableIntervalMin {
		out.IntervalSec = remoteAutoDisableIntervalMin
	}
	if out.IntervalSec > remoteAutoDisableIntervalMax {
		out.IntervalSec = remoteAutoDisableIntervalMax
	}
	return out
}

func writeRemoteAutoDisableConfig(key, value string) error {
	now := time.Now().Unix()
	_, err := db.Exec(
		`INSERT INTO report_config (key, value, updated_at)
		 VALUES ($1, $2, $3)
		 ON CONFLICT (key) DO UPDATE SET value=$2, updated_at=$3`,
		key, value, now,
	)
	return err
}

func handleRemoteAutoDisableConfigGet(c *gin.Context) {
	c.JSON(http.StatusOK, loadRemoteAutoDisableConfig())
}

func handleRemoteAutoDisableConfigSet(c *gin.Context) {
	var body struct {
		Enabled     *bool `json:"enabled,omitempty"`
		IntervalSec *int  `json:"interval_sec,omitempty"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.Enabled != nil {
		v := "false"
		if *body.Enabled {
			v = "true"
		}
		if err := writeRemoteAutoDisableConfig(cfgRemoteAutoDisableEnabled, v); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if body.IntervalSec != nil {
		n := *body.IntervalSec
		if n < remoteAutoDisableIntervalMin {
			n = remoteAutoDisableIntervalMin
		}
		if n > remoteAutoDisableIntervalMax {
			n = remoteAutoDisableIntervalMax
		}
		if err := writeRemoteAutoDisableConfig(cfgRemoteAutoDisableIntervalSec, strconv.Itoa(n)); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	c.JSON(http.StatusOK, loadRemoteAutoDisableConfig())
}

// autoDisableCandidate is one (profile, channel) row that crossed the
// quota - reserve threshold since the last sync. Kept private to this
// file — the loop assembles it from the join and never returns it.
type autoDisableCandidate struct {
	ProfileID  int64
	ChannelID  int64
	Name       string
	QuotaUSD   float64
	ReserveUSD float64
	UsedUSD    float64
}

// usedQuotaPerUSD mirrors new-api's Channel.UsedQuota unit: 500000 raw
// units = $1. Matches the ch.used_quota / 500000 conversion the studio
// UI already uses. Kept as a float64 constant so the SQL predicate below
// stays type-clean.
const usedQuotaPerUSD = 500000.0

func startRemoteAutoDisableLoop() {
	log.Printf("[remote-auto-disable] loop starting")
	go func() {
		// Stagger startup so we don't collide with the snapshot loop's
		// first tick.
		time.Sleep(45 * time.Second)
		for {
			cfg := loadRemoteAutoDisableConfig()
			if cfg.Enabled && IsLeader() {
				runRemoteAutoDisableOnce()
			}
			time.Sleep(time.Duration(cfg.IntervalSec) * time.Second)
		}
	}()
}

// runRemoteAutoDisableOnce reads qualifying rows out of the local mirror
// and flips each remote channel to status=2 via remoteSetChannelStatus.
func runRemoteAutoDisableOnce() {
	// The `used_quota` on remote_channel_current is raw units. Compare
	// against (quota_usd - reserve_usd) * 500000 so the math stays in
	// integer space server-side.
	rows, err := db.Query(`
		SELECT m.profile_id, m.remote_channel_id, c.name,
		       m.quota_usd, m.auto_disable_reserve_usd, c.used_quota
		  FROM remote_channel_meta m
		  JOIN remote_channel_current c
		    ON c.profile_id = m.profile_id
		   AND c.remote_channel_id = m.remote_channel_id
		 WHERE m.auto_disable = TRUE
		   AND m.quota_usd IS NOT NULL
		   AND m.quota_usd > 0
		   AND c.status = 1
		   AND c.used_quota::float8 >= (m.quota_usd - m.auto_disable_reserve_usd) * $1
	`, usedQuotaPerUSD)
	if err != nil {
		log.Printf("[remote-auto-disable] query candidates: %v", err)
		return
	}
	defer rows.Close()

	byProfile := make(map[int64][]autoDisableCandidate)
	for rows.Next() {
		var cand autoDisableCandidate
		var usedRaw int64
		if err := rows.Scan(&cand.ProfileID, &cand.ChannelID, &cand.Name,
			&cand.QuotaUSD, &cand.ReserveUSD, &usedRaw); err != nil {
			log.Printf("[remote-auto-disable] scan: %v", err)
			continue
		}
		cand.UsedUSD = float64(usedRaw) / usedQuotaPerUSD
		byProfile[cand.ProfileID] = append(byProfile[cand.ProfileID], cand)
	}
	if len(byProfile) == 0 {
		return
	}

	for profileID, cands := range byProfile {
		host, userID, token, err := loadRemoteProfileByID(profileID)
		if err != nil {
			log.Printf("[remote-auto-disable] load profile %d: %v", profileID, err)
			continue
		}
		for _, cand := range cands {
			if err := autoDisableRemoteChannel(host, userID, token, cand); err != nil {
				log.Printf("[remote-auto-disable] profile=%d channel=%d (%s): %v",
					cand.ProfileID, cand.ChannelID, cand.Name, err)
				continue
			}
			log.Printf("[remote-auto-disable] disabled profile=%d channel=%d (%s) used=$%.4f quota=$%.4f reserve=$%.4f",
				cand.ProfileID, cand.ChannelID, cand.Name,
				cand.UsedUSD, cand.QuotaUSD, cand.ReserveUSD)
			// Reflect the flip in the local mirror immediately so a
			// second tick before the next snapshot doesn't re-target
			// the same row.
			if _, err := db.Exec(
				`UPDATE remote_channel_current SET status=2, updated_at=$1
				  WHERE profile_id=$2 AND remote_channel_id=$3`,
				time.Now().Unix(), cand.ProfileID, cand.ChannelID,
			); err != nil {
				log.Printf("[remote-auto-disable] mirror update: %v", err)
			}
		}
	}
}

func autoDisableRemoteChannel(host string, userID int64, token string, cand autoDisableCandidate) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return remoteSetChannelStatus(ctx, host, token, userID, cand.ChannelID, 2)
}

// ---- Scheduling lanes (调度页 远程调度通道, super-admin) ----

// listRemoteLanes describes each profile's scheduling lane (all profiles when
// profileID is 0). The sched_token never leaves the server: only whether it
// is set and its last 4 characters.
func listRemoteLanes(profileID int64) ([]gin.H, error) {
	rows, err := db.Query(`
		SELECT id, name, host, api_mode, proxy, sched_proxy, sched_token, sched_user_id
		FROM remote_newapi_profile WHERE $1 = 0 OR id = $1 ORDER BY id`, profileID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	lanes := make([]gin.H, 0)
	for rows.Next() {
		var id, schedUserID int64
		var name, host, apiMode, proxy, schedProxy, schedTokenEnc string
		if err := rows.Scan(&id, &name, &host, &apiMode, &proxy, &schedProxy, &schedTokenEnc, &schedUserID); err != nil {
			return nil, err
		}
		last4 := ""
		if tok, err := decryptRemoteToken(schedTokenEnc); err == nil && len(tok) >= 4 {
			last4 = tok[len(tok)-4:]
		}
		lane := "main"
		if schedProxy != "" || schedTokenEnc != "" {
			lane = "sched"
		}
		lanes = append(lanes, gin.H{
			"profile_id": id, "name": name, "host": host, "api_mode": apiMode,
			"main_proxy_configured": proxy != "", "sched_proxy": schedProxy,
			"sched_token_set": schedTokenEnc != "", "sched_token_last4": last4,
			"sched_user_id": schedUserID, "lane": lane,
		})
	}
	return lanes, rows.Err()
}

func handleRemoteLanesList(c *gin.Context) {
	lanes, err := listRemoteLanes(0)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"lanes": lanes})
}

// handleRemoteLaneUpdate sets one profile's lane. An absent field is left
// as is; sched_proxy "" and sched_token "" clear them. A sched_token without
// a sched_user_id is refused, since it would be sent for the wrong user.
// With test set, the saved lane is tried right away.
func handleRemoteLaneUpdate(c *gin.Context) {
	var body struct {
		ProfileID   int64   `json:"profile_id"`
		SchedProxy  *string `json:"sched_proxy"`
		SchedToken  *string `json:"sched_token"`
		SchedUserID *int64  `json:"sched_user_id"`
		Test        bool    `json:"test"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.ProfileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id required"})
		return
	}
	var schedProxy, schedTokenEnc string
	var schedUserID int64
	err := db.QueryRow(`SELECT sched_proxy, sched_token, sched_user_id FROM remote_newapi_profile WHERE id=$1`,
		body.ProfileID).Scan(&schedProxy, &schedTokenEnc, &schedUserID)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "profile not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if body.SchedProxy != nil {
		if schedProxy, err = normalizeProxy(*body.SchedProxy); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	if body.SchedToken != nil {
		if schedTokenEnc, err = encryptRemoteToken(strings.TrimSpace(*body.SchedToken)); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "encrypt token: " + err.Error()})
			return
		}
	}
	if body.SchedUserID != nil {
		if *body.SchedUserID < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "sched_user_id must not be negative"})
			return
		}
		schedUserID = *body.SchedUserID
	}
	if schedTokenEnc != "" && schedUserID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "sched_user_id is required with sched_token"})
		return
	}
	if _, err := db.Exec(`UPDATE remote_newapi_profile SET sched_proxy=$1, sched_token=$2, sched_user_id=$3 WHERE id=$4`,
		schedProxy, schedTokenEnc, schedUserID, body.ProfileID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	lanes, err := listRemoteLanes(body.ProfileID)
	if err != nil || len(lanes) == 0 {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("reload lane: %v", err)})
		return
	}
	resp := gin.H{"lane": lanes[0]}
	if body.Test {
		resp["test"] = testRemoteSchedLane(c.Request.Context(), body.ProfileID)
	}
	c.JSON(http.StatusOK, resp)
}

func handleRemoteLaneTest(c *gin.Context) {
	var body struct {
		ProfileID int64 `json:"profile_id"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.ProfileID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id required"})
		return
	}
	c.JSON(http.StatusOK, testRemoteSchedLane(c.Request.Context(), body.ProfileID))
}

// testRemoteSchedLane makes one light read-only call (the first channel) on
// the profile's scheduling lane, so an operator can see the proxy and token
// work before a scheduler depends on them.
func testRemoteSchedLane(ctx context.Context, profileID int64) gin.H {
	host, userID, token, err := loadRemoteProfileByID(profileID)
	if err != nil {
		return gin.H{"ok": false, "error": err.Error()}
	}
	cctx, cancel := context.WithTimeout(withRemoteSchedLane(ctx), 20*time.Second)
	defer cancel()
	q := url.Values{}
	q.Set("p", "1")
	q.Set("page_size", "1")
	if _, err := remoteDoJSON(cctx, http.MethodGet, host, "/api/channel/", token, userID, q, nil); err != nil {
		return gin.H{"ok": false, "error": err.Error()}
	}
	return gin.H{"ok": true}
}
