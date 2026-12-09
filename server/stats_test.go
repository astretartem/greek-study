package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newStatsAPI(t *testing.T, now time.Time) (*store, *httptest.Server) {
	t.Helper()
	st, err := openStore(filepath.Join(t.TempDir(), "data.db"), 10)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	srv := httptest.NewServer(&statsAPI{st: st, allow: originChecker("https://astretartem.github.io"),
		lim: newLimiter(6000, 1000), now: func() time.Time { return now }})
	t.Cleanup(srv.Close)
	return st, srv
}

func postStats(t *testing.T, url, origin, body string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url+"/v1/stats", strings.NewReader(body))
	req.Header.Set("Content-Type", "text/plain;charset=UTF-8") // as sendBeacon sends it
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func getStats(t *testing.T, url string) map[string]map[string]int64 {
	t.Helper()
	res, err := http.Get(url + "/v1/stats?days=7")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out struct{ Days map[string]map[string]int64 }
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Days
}

const site = "https://astretartem.github.io"

func TestStatsAddAndRead(t *testing.T) {
	_, srv := newStatsAPI(t, time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))
	for i := 0; i < 2; i++ {
		if c := postStats(t, srv.URL, site, `{"c":{"visit":1,"view:cards":3,"ans:verbs":10}}`); c != 204 {
			t.Fatalf("post: %d", c)
		}
	}
	d := getStats(t, srv.URL)["2026-12-09"]
	if d["visit"] != 2 || d["view:cards"] != 6 || d["ans:verbs"] != 20 {
		t.Fatalf("got %v", d)
	}
}

func TestStatsRejects(t *testing.T) {
	_, srv := newStatsAPI(t, time.Now())
	cases := []struct {
		origin, body string
		want         int
	}{
		{"", `{"c":{"visit":1}}`, 403},
		{"https://evil.example", `{"c":{"visit":1}}`, 403},
		{site, `{"c":{"Name Surname":1}}`, 400},
		{site, `{"c":{"visit":0}}`, 400},
		{site, `{"c":{"visit":100000}}`, 400},
		{site, `{"c":{}}`, 400},
		{site, `not json`, 400},
		{site, `{"c":{"view:a:b":1}}`, 400},
	}
	for _, c := range cases {
		if got := postStats(t, srv.URL, c.origin, c.body); got != c.want {
			t.Errorf("%q %s: got %d, want %d", c.origin, c.body, got, c.want)
		}
	}
	if len(getStats(t, srv.URL)) != 0 {
		t.Fatal("rejected reports were stored")
	}
}

func TestStatsKeyLimitPerDay(t *testing.T) {
	st, _ := newStatsAPI(t, time.Now())
	ctx := t.Context()
	day := "2026-12-09"
	for i := 0; i < statsKeysPerDay+50; i++ {
		st.statsAdd(ctx, day, map[string]int{fmt.Sprintf("k%d", i): 1})
	}
	var n int
	st.db.QueryRow(`SELECT COUNT(*) FROM stats`).Scan(&n)
	if n != statsKeysPerDay {
		t.Fatalf("keys: %d, want %d", n, statsKeysPerDay)
	}
}

func TestStatsUnknownCountersIgnored(t *testing.T) {
	_, srv := newStatsAPI(t, time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))
	if c := postStats(t, srv.URL, site, `{"c":{"visit":1,"spam:x":5,"view:nosuch":3}}`); c != 204 {
		t.Fatalf("post: %d", c)
	}
	d := getStats(t, srv.URL)["2026-12-09"]
	if len(d) != 1 || d["visit"] != 1 {
		t.Fatalf("got %v", d)
	}
	if c := postStats(t, srv.URL, site, `{"c":{"spam":5}}`); c != 204 {
		t.Fatalf("a report of unknown counters only: %d", c)
	}
}

func TestStatsPerReportCaps(t *testing.T) {
	_, srv := newStatsAPI(t, time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))
	postStats(t, srv.URL, site, `{"c":{"visit":500,"ans:verbs":10,"ok:verbs":30,"ok:cards":4}}`)
	d := getStats(t, srv.URL)["2026-12-09"]
	if d["visit"] != int64(kindDaily.perReport) || d["ans:verbs"] != 10 || d["ok:verbs"] != 10 || d["ok:cards"] != 0 {
		t.Fatalf("got %v", d)
	}
}

func TestStatsPerClientDailyCap(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	st, err := openStore(filepath.Join(t.TempDir(), "data.db"), 10)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	budget := newStatsBudget()
	budget.now = func() time.Time { return now }
	srv := httptest.NewServer(&statsAPI{st: st, allow: originChecker(site), lim: newLimiter(6000, 1000),
		budget: budget, now: func() time.Time { return now }})
	t.Cleanup(srv.Close)
	for i := 0; i < 50; i++ {
		postStats(t, srv.URL, site, `{"c":{"visit":1,"view:cards":500}}`)
	}
	d := getStats(t, srv.URL)["2026-12-09"]
	if d["visit"] != int64(kindDaily.perIPDay) || d["view:cards"] != int64(kindView.perIPDay) {
		t.Fatalf("one client went over its daily caps: %v", d)
	}
	now = now.Add(24 * time.Hour) // a new day resets the caps
	postStats(t, srv.URL, site, `{"c":{"visit":1}}`)
	if d := getStats(t, srv.URL)["2026-12-10"]; d["visit"] != 1 {
		t.Fatalf("next day: %v", d)
	}
}

func TestStatsPrune(t *testing.T) {
	st, _ := newStatsAPI(t, time.Now())
	ctx := t.Context()
	st.statsAdd(ctx, "2020-01-01", map[string]int{"visit": 1})
	st.statsAdd(ctx, time.Now().UTC().Format(time.DateOnly), map[string]int{"visit": 1})
	if err := st.statsPrune(ctx, statsCutoff(time.Now())); err != nil {
		t.Fatal(err)
	}
	var n int
	st.db.QueryRow(`SELECT COUNT(*) FROM stats`).Scan(&n)
	if n != 1 {
		t.Fatalf("rows after prune: %d", n)
	}
}
