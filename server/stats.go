package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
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

// The counters the site sends (js/app.js). Others are dropped, so made-up names never reach
// the public totals. Each kind has two caps: how much one report may add (a report can carry
// several days a device spent offline) and how much one client (an IPv4 address or an IPv6 /64)
// may add per UTC day. A family or a school behind one address shares the second cap, so it is
// generous; it is there so one script cannot turn the public page into any number it likes.
type statKind struct{ perReport, perIPDay int }

var (
	kindDaily  = statKind{perReport: 7, perIPDay: 20}     // once per device per day
	kindView   = statKind{perReport: 500, perIPDay: 2000} // a section opened
	kindAnswer = statKind{perReport: 500, perIPDay: 5000} // an answer in an exercise
)

var statSections = []string{"home", "cards", "verbs", "spelling", "gender", "morph", "grammar", "stats", "site"}

// statUse is what one client has added today, by counter index.
type statUse [64]int16

var statIndex, statKinds = func() (map[string]int, []statKind) {
	idx := map[string]int{}
	var kinds []statKind
	add := func(k string, kind statKind) { idx[k] = len(kinds); kinds = append(kinds, kind) }
	for _, k := range []string{"visit", "visit:new", "sync:on", "level:a2", "level:b1", "device:mobile", "device:desktop"} {
		add(k, kindDaily)
	}
	for _, s := range statSections {
		add("view:"+s, kindView)
		add("ans:"+s, kindAnswer)
		add("ok:"+s, kindAnswer)
	}
	if len(kinds) > len(statUse{}) {
		panic("statUse is too small for the known counters")
	}
	return idx, kinds
}()

const statsTrackedIPs = 50000 // clients tracked per day for the per-client caps (~6 MB)

func newStatsBudget() *perDay[statUse] { return newPerDay[statUse](statsTrackedIPs) }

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
	st     *store
	allow  func(origin string) bool
	lim    *limiter
	budget *perDay[statUse] // per-client daily caps; nil means none (tests)
	now    func() time.Time
}

// accept keeps the known counters of a report, cut to the per-report and per-client caps.
// "ok:x" (correct answers) is never more than "ans:x" in the same report.
func (a *statsAPI) accept(ip string, c map[string]int) map[string]int {
	out := make(map[string]int, len(c))
	take := func(u *statUse) {
		for k, v := range c {
			i, known := statIndex[k]
			if !known {
				continue
			}
			kind := statKinds[i]
			v = min(v, kind.perReport)
			if rest, isOK := strings.CutPrefix(k, "ok:"); isOK {
				v = min(v, c["ans:"+rest])
			}
			if u != nil {
				v = min(v, kind.perIPDay-int(u[i]))
				if v > 0 {
					u[i] += int16(v)
				}
			}
			if v > 0 {
				out[k] = v
			}
		}
	}
	if a.budget == nil {
		take(nil)
	} else if !a.budget.do(ip, take) {
		return nil // too many clients today: drop the report rather than grow the table
	}
	return out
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
	ip := clientIP(r)
	if !a.lim.allow(ip) {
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
		if add := a.accept(ip, rep.C); len(add) > 0 {
			if err := a.st.statsAdd(ctx, today.Format(time.DateOnly), add); err != nil {
				(&blobAPI{}).fail(w, err)
				return
			}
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
