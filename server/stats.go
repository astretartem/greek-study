package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

// Anonymous usage statistics: only daily totals per counter name ("visit", "view:cards",
// "ans:verbs" ...). The server keeps no ids, IPs, cookies or per-device rows, so a
// counter cannot be traced back to a person or a device. The totals are public.
//
//	POST /v1/stats  {"c":{"visit":1,"view:cards":3}}  -> 204   (sent with navigator.sendBeacon)
//	GET  /v1/stats?days=30                            -> 200 {"days":{"2026-12-09":{"visit":12,...}}}

const (
	statsMaxBody    = 4 << 10 // one report is a few hundred bytes
	statsMaxKeys    = 40      // counters in one report
	statsMaxValue   = 500     // one counter in one report
	statsKeysPerDay = 300     // distinct counters per day, so junk names cannot grow the table
	statsMaxDays    = 366
	statsKeepDays   = 2 * 365
)

var statKey = regexp.MustCompile(`^[a-z0-9_]{1,24}(:[a-z0-9_]{1,24})?$`)

const statsSchema = `CREATE TABLE IF NOT EXISTS stats (
	day TEXT    NOT NULL,
	key TEXT    NOT NULL,
	n   INTEGER NOT NULL,
	PRIMARY KEY (day, key)
)`

func (s *store) statsAdd(ctx context.Context, day string, c map[string]int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var keys int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM stats WHERE day = ?`, day).Scan(&keys); err != nil {
		return err
	}
	for k, v := range c {
		res, err := tx.ExecContext(ctx, `UPDATE stats SET n = n + ? WHERE day = ? AND key = ?`, v, day, k)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 || keys >= statsKeysPerDay {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO stats (day, key, n) VALUES (?, ?, ?)`, day, k, v); err != nil {
			return err
		}
		keys++
	}
	return tx.Commit()
}

func (s *store) statsGet(ctx context.Context, from string) (map[string]map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT day, key, n FROM stats WHERE day >= ? ORDER BY day`, from)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]map[string]int64)
	for rows.Next() {
		var day, key string
		var n int64
		if err := rows.Scan(&day, &key, &n); err != nil {
			return nil, err
		}
		if out[day] == nil {
			out[day] = make(map[string]int64)
		}
		out[day][key] = n
	}
	return out, rows.Err()
}

func (s *store) statsPrune(ctx context.Context, before string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM stats WHERE day < ?`, before)
	return err
}

type statsAPI struct {
	st    *store
	allow func(origin string) bool
	lim   *limiter
	now   func() time.Time
}

func (a *statsAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if origin != "" {
		if !a.allow(origin) {
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}
		hd := w.Header()
		hd.Set("Access-Control-Allow-Origin", origin)
		hd.Add("Vary", "Origin")
		hd.Set("Access-Control-Allow-Methods", "GET, POST")
		hd.Set("Access-Control-Max-Age", "600")
	}
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !a.lim.allow(clientIP(r)) {
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	ctx := r.Context()
	today := a.now().UTC()

	switch r.Method {
	case http.MethodPost:
		if origin == "" { // browsers always send Origin with a beacon; this keeps out plain scripts
			http.Error(w, "origin required", http.StatusForbidden)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, statsMaxBody))
		if err != nil {
			http.Error(w, "too large", http.StatusRequestEntityTooLarge)
			return
		}
		var rep struct {
			C map[string]int `json:"c"`
		}
		if json.Unmarshal(body, &rep) != nil || len(rep.C) == 0 || len(rep.C) > statsMaxKeys {
			http.Error(w, "bad report", http.StatusBadRequest)
			return
		}
		for k, v := range rep.C {
			if !statKey.MatchString(k) || v < 1 || v > statsMaxValue {
				http.Error(w, "bad counter", http.StatusBadRequest)
				return
			}
		}
		if err := a.st.statsAdd(ctx, today.Format(time.DateOnly), rep.C); err != nil {
			(&blobAPI{}).fail(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	case http.MethodGet:
		days := 30
		if v := r.URL.Query().Get("days"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= statsMaxDays {
				days = n
			}
		}
		from := today.AddDate(0, 0, -(days - 1)).Format(time.DateOnly)
		data, err := a.st.statsGet(ctx, from)
		if err != nil {
			(&blobAPI{}).fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=60")
		_ = json.NewEncoder(w).Encode(map[string]any{"from": from, "to": today.Format(time.DateOnly), "days": data})

	default:
		w.Header().Set("Allow", "GET, POST, OPTIONS")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// statsCutoff is the first day kept by the daily cleanup.
func statsCutoff(now time.Time) string {
	return now.UTC().AddDate(0, 0, -statsKeepDays).Format(time.DateOnly)
}
