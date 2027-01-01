package leaderboard

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

const (
	apiPrefix          = "/chidiya-ud/api"
	maxNameRunes       = 24
	maxScore           = 250
	sessionLifetime    = 15 * time.Minute
	minimumPointMillis = 75
	gameRequestLimit   = 120
	gameRequestPeriod  = 10 * time.Minute
	adminLoginFailures = 5
	adminLoginPeriod   = 15 * time.Minute
	jsonBodyLimit      = 8 << 10
)

type score struct {
	Player    string `json:"player"`
	Score     int    `json:"score"`
	CreatedAt string `json:"createdAt"`
}

type sessionRequest struct {
	Mode     string `json:"mode"`
	Player   string `json:"player"`
	Password string `json:"password"`
}

type nameProtectionRequest struct {
	Player string `json:"player"`
}

type scoreRequest struct {
	SessionID  string `json:"sessionId"`
	Score      int    `json:"score"`
	DurationMS int64  `json:"durationMs"`
}

type scoreSubmission struct {
	Accepted       bool         `json:"accepted"`
	Rank           int          `json:"rank"`
	IsUniqueLeader bool         `json:"isUniqueLeader"`
	Above          *rankedScore `json:"above,omitempty"`
	AboveNext      *rankedScore `json:"aboveNext,omitempty"`
	Below          *rankedScore `json:"below,omitempty"`
	BelowNext      *rankedScore `json:"belowNext,omitempty"`
}

type rankedScore struct {
	Player string `json:"player"`
	Score  int    `json:"score"`
	Rank   int    `json:"rank"`
}

type rateLimiter struct {
	mu      sync.Mutex
	entries map[string][]time.Time
}

func (r *rateLimiter) allow(key string, limit int, period time.Duration) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-period)
	recent := r.entries[key][:0]
	for _, requestTime := range r.entries[key] {
		if requestTime.After(cutoff) {
			recent = append(recent, requestTime)
		}
	}
	if len(recent) >= limit {
		r.entries[key] = recent
		return false
	}
	r.entries[key] = append(recent, now)
	return true
}

func (r *rateLimiter) blocked(key string, limit int, period time.Duration) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	cutoff := time.Now().Add(-period)
	recent := r.entries[key][:0]
	for _, requestTime := range r.entries[key] {
		if requestTime.After(cutoff) {
			recent = append(recent, requestTime)
		}
	}
	r.entries[key] = recent
	return len(recent) >= limit
}

type server struct {
	db                *sql.DB
	limiter           rateLimiter
	adminName         string
	adminPasswordHash []byte
}

// NewHandler provides the same-origin leaderboard routes and health check.
func NewHandler(db *sql.DB) http.Handler {
	s := &server{
		db:                db,
		limiter:           rateLimiter{entries: make(map[string][]time.Time)},
		adminName:         strings.TrimSpace(os.Getenv("SUPER_ADMIN_USERNAME")),
		adminPasswordHash: []byte(os.Getenv("SUPER_ADMIN_PASSWORD_HASH")),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+apiPrefix+"/scores", s.listScores)
	mux.HandleFunc("POST "+apiPrefix+"/name-protection", s.nameProtection)
	mux.HandleFunc("GET "+apiPrefix+"/scores/all", s.listAllScores)
	mux.HandleFunc("POST "+apiPrefix+"/sessions", s.createSession)
	mux.HandleFunc("POST "+apiPrefix+"/scores", s.createScore)
	s.registerSiteRoutes(mux)
	mux.HandleFunc("GET /healthz", s.health)
	return securityHeaders(mux)
}

// Migrate initializes the SQLite schema used by the leaderboard.
func Migrate(db *sql.DB) error {
	_, err := db.Exec(`
		PRAGMA journal_mode = WAL;
		PRAGMA busy_timeout = 5000;
		CREATE TABLE IF NOT EXISTS sessions (
			id TEXT PRIMARY KEY,
			player TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			expires_at INTEGER NOT NULL,
			consumed_at INTEGER
		);
		CREATE TABLE IF NOT EXISTS scores (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			player TEXT NOT NULL,
			score INTEGER NOT NULL,
			created_at INTEGER NOT NULL
		);
		CREATE INDEX IF NOT EXISTS scores_ranking ON scores(score DESC, created_at ASC);
	`)
	if err != nil {
		return err
	}
	return migrateSite(db)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func (s *server) health(w http.ResponseWriter, _ *http.Request) {
	if err := s.db.Ping(); err != nil {
		writeError(w, http.StatusServiceUnavailable, "Leaderboard is unavailable.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// Empty mode is Classic for clients and scores from before Kid Mode.
func gameMode(value string) string {
	switch value {
	case "", "classic":
		return "classic"
	case "kid":
		return "kid"
	default:
		return ""
	}
}

func (s *server) listScores(w http.ResponseWriter, r *http.Request) {
	mode := gameMode(r.URL.Query().Get("mode"))
	if mode == "" {
		writeError(w, http.StatusBadRequest, "Choose a valid game mode.")
		return
	}
	rows, err := s.db.Query(`
		SELECT player, score, created_at FROM scores
		WHERE mode = ? AND LOWER(TRIM(player)) <> LOWER(?)
		ORDER BY score DESC, created_at ASC, id ASC LIMIT 10
	`, mode, s.adminName)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not load scores.")
		return
	}
	defer rows.Close()

	scores := make([]score, 0)
	for rows.Next() {
		var item score
		var createdAt int64
		if err := rows.Scan(&item.Player, &item.Score, &createdAt); err != nil {
			writeError(w, http.StatusInternalServerError, "Could not load scores.")
			return
		}
		item.CreatedAt = time.UnixMilli(createdAt).UTC().Format(time.RFC3339)
		scores = append(scores, item)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not load scores.")
		return
	}
	writeJSON(w, http.StatusOK, map[string][]score{"scores": scores})
}

func (s *server) nameProtection(w http.ResponseWriter, r *http.Request) {
	if !s.limiter.allow("name-protection:"+clientIP(r), gameRequestLimit, gameRequestPeriod) {
		writeError(w, http.StatusTooManyRequests, "Please wait before checking another name.")
		return
	}
	var request nameProtectionRequest
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "Enter a valid player name.")
		return
	}
	player, err := validPlayerName(request.Player)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := s.currentPrincipal(r)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not check this name.")
		return
	}
	required := s.isAdmin(player)
	if !required {
		var count int
		if err := s.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM accounts WHERE username_key = ?`, usernameKey(player)).Scan(&count); err != nil {
			writeError(w, http.StatusInternalServerError, "Could not check this name.")
			return
		}
		required = count != 0
	}
	if p != nil && usernameKey(p.Username) == usernameKey(player) {
		required = false
	}
	writeJSON(w, http.StatusOK, map[string]bool{"requiresPassword": required})
}

func (s *server) createSession(w http.ResponseWriter, r *http.Request) {
	if !s.limiter.allow("session:"+clientIP(r), gameRequestLimit, gameRequestPeriod) {
		writeError(w, http.StatusTooManyRequests, "Please wait before starting another game.")
		return
	}
	var request sessionRequest
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "Enter a valid player name.")
		return
	}
	player, err := validPlayerName(request.Player)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mode := gameMode(request.Mode)
	if mode == "" {
		writeError(w, http.StatusBadRequest, "Choose a valid game mode.")
		return
	}
	principal, err := s.currentPrincipal(r)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not start the game.")
		return
	}
	var accountID any
	var guestHash any
	if s.isAdmin(player) && (principal == nil || !principal.SuperAdmin) {
		if len(s.adminPasswordHash) == 0 {
			writeError(w, http.StatusServiceUnavailable, "Protected login is unavailable.")
			return
		}
		key := "admin-login:" + clientIP(r)
		if s.limiter.blocked(key, adminLoginFailures, adminLoginPeriod) {
			writeError(w, http.StatusTooManyRequests, "Too many login attempts. Try again later.")
			return
		}
		if len(request.Password) == 0 || len(request.Password) > 72 || bcrypt.CompareHashAndPassword(s.adminPasswordHash, []byte(request.Password)) != nil {
			s.limiter.allow(key, adminLoginFailures, adminLoginPeriod)
			writeError(w, http.StatusForbidden, "Incorrect password.")
			return
		}
	}
	if !s.isAdmin(player) {
		var claimedID int64
		err := s.db.QueryRowContext(r.Context(), `SELECT id FROM accounts WHERE username_key = ?`, usernameKey(player)).Scan(&claimedID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, "Could not start the game.")
			return
		}
		if err == nil {
			if principal == nil || principal.ID != claimedID {
				writeError(w, http.StatusForbidden, "This name is claimed. Sign in to play.")
				return
			}
			accountID = claimedID
		} else {
			guestHash, err = s.ensureGuest(w, r, player)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "Could not start the game.")
				return
			}
		}
	}
	sessionID, err := newSessionID()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not start the game.")
		return
	}
	now := time.Now()
	_, err = s.db.ExecContext(r.Context(), `INSERT INTO sessions (id, player, created_at, expires_at, account_id, guest_session_hash, mode) VALUES (?, ?, ?, ?, ?, ?, ?)`, sessionID, player, now.UnixMilli(), now.Add(sessionLifetime).UnixMilli(), accountID, guestHash, mode)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not start the game.")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"sessionId": sessionID})
}

func (s *server) createScore(w http.ResponseWriter, r *http.Request) {
	if !s.limiter.allow("score:"+clientIP(r), gameRequestLimit, gameRequestPeriod) {
		writeError(w, http.StatusTooManyRequests, "Please wait before submitting another score.")
		return
	}
	var request scoreRequest
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "Could not submit that score.")
		return
	}
	if len(request.SessionID) < 32 || request.Score < 1 || request.Score > maxScore || request.DurationMS < int64(request.Score*minimumPointMillis) {
		writeError(w, http.StatusBadRequest, "That score could not be verified.")
		return
	}

	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not submit that score.")
		return
	}
	defer tx.Rollback()
	var player string
	var expiresAt int64
	var consumedAt sql.NullInt64
	var accountID sql.NullInt64
	var guestHash sql.NullString
	var mode string
	err = tx.QueryRowContext(r.Context(), `SELECT player, expires_at, consumed_at, account_id, guest_session_hash, mode FROM sessions WHERE id = ?`, request.SessionID).Scan(&player, &expiresAt, &consumedAt, &accountID, &guestHash, &mode)
	if errors.Is(err, sql.ErrNoRows) || consumedAt.Valid || expiresAt < time.Now().UnixMilli() {
		writeError(w, http.StatusBadRequest, "That game session has expired.")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not submit that score.")
		return
	}
	now := time.Now().UnixMilli()
	result, err := tx.ExecContext(r.Context(), `INSERT INTO scores (player, score, created_at, account_id, guest_session_hash, mode) VALUES (?, ?, ?, ?, ?, ?)`, player, request.Score, now, accountID, guestHash, mode)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not submit that score.")
		return
	}
	if _, err := tx.ExecContext(r.Context(), `UPDATE sessions SET consumed_at = ? WHERE id = ?`, now, request.SessionID); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not submit that score.")
		return
	}
	scoreID, err := result.LastInsertId()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not submit that score.")
		return
	}
	var higherScores int
	includeAdmin := s.isAdmin(player)
	if err := tx.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM scores WHERE mode = ? AND (? OR LOWER(TRIM(player)) <> LOWER(?)) AND score > ?`, mode, includeAdmin, s.adminName, request.Score).Scan(&higherScores); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not calculate that rank.")
		return
	}
	rank := higherScores + 1
	var matchingScores int
	if err := tx.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM scores WHERE mode = ? AND (? OR LOWER(TRIM(player)) <> LOWER(?)) AND score = ?`, mode, includeAdmin, s.adminName, request.Score).Scan(&matchingScores); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not calculate that rank.")
		return
	}

	var position int
	if err := tx.QueryRowContext(r.Context(), `
		SELECT COUNT(*) FROM scores
		WHERE mode = ? AND (? OR LOWER(TRIM(player)) <> LOWER(?)) AND (score > ?
			OR (score = ? AND created_at < ?)
			OR (score = ? AND created_at = ? AND id < ?))
	`, mode, includeAdmin, s.adminName, request.Score, request.Score, now, request.Score, now, scoreID).Scan(&position); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not calculate that rank.")
		return
	}
	above, err := scoreAtPosition(r.Context(), tx, position-1, mode, includeAdmin, s.adminName)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not calculate that rank.")
		return
	}
	aboveNext, err := scoreAtPosition(r.Context(), tx, position-2, mode, includeAdmin, s.adminName)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not calculate that rank.")
		return
	}
	below, err := scoreAtPosition(r.Context(), tx, position+1, mode, includeAdmin, s.adminName)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not calculate that rank.")
		return
	}
	belowNext, err := scoreAtPosition(r.Context(), tx, position+2, mode, includeAdmin, s.adminName)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not calculate that rank.")
		return
	}

	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not submit that score.")
		return
	}
	writeJSON(w, http.StatusCreated, scoreSubmission{
		Accepted:       true,
		Rank:           rank,
		IsUniqueLeader: rank == 1 && matchingScores == 1,
		Above:          above,
		AboveNext:      aboveNext,
		Below:          below,
		BelowNext:      belowNext,
	})
}

func scoreAtPosition(ctx context.Context, tx *sql.Tx, position int, mode string, includeAdmin bool, adminName string) (*rankedScore, error) {
	if position < 0 {
		return nil, nil
	}
	var item rankedScore
	err := tx.QueryRowContext(ctx, `
		SELECT player, score FROM scores
		WHERE mode = ? AND (? OR LOWER(TRIM(player)) <> LOWER(?))
		ORDER BY score DESC, created_at ASC, id ASC
		LIMIT 1 OFFSET ?
	`, mode, includeAdmin, adminName, position).Scan(&item.Player, &item.Score)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM scores WHERE mode = ? AND (? OR LOWER(TRIM(player)) <> LOWER(?)) AND score > ?`, mode, includeAdmin, adminName, item.Score).Scan(&item.Rank); err != nil {
		return nil, err
	}
	item.Rank += 1
	return &item, nil
}

func decodeJSON(r *http.Request, destination any) error {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		return errors.New("expected JSON")
	}
	decoder := json.NewDecoder(io.LimitReader(r.Body, jsonBodyLimit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("unexpected data")
	}
	return nil
}

func validPlayerName(value string) (string, error) {
	name := strings.TrimSpace(value)
	if name == "" || utf8.RuneCountInString(name) > maxNameRunes {
		return "", fmt.Errorf("Enter a name of up to %d characters.", maxNameRunes)
	}
	return name, nil
}

func (s *server) isAdmin(player string) bool {
	return s.adminName != "" && strings.EqualFold(strings.TrimSpace(player), s.adminName)
}

func newSessionID() (string, error) {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(bytes), nil
}

func clientIP(r *http.Request) string {
	if ip := r.Header.Get("X-Real-IP"); ip != "" {
		return ip
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
