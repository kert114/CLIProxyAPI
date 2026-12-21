package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const ciRoute = "/v8/management/observability/ci"
const ciFixture = `{"generated_at":"2026-12-15T00:00:00Z","errors":[],"windows":[{"runners":[{"name":"vm2"}]}],"runs":[{"id":42}],"local":[],"notes":["ok"]}`

func ciServer(t *testing.T) (*Server, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MANAGEMENT_PASSWORD", "test-password")
	cfg := &config.Config{RemoteManagement: config.RemoteManagement{AllowRemote: true}}
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: management.NewHandler(cfg, "", nil)}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()
	dir := filepath.Join(home, "60x", "gt", ".ciwatch", "board")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return s, filepath.Join(dir, "data.json")
}

func ciRequest(s *Server, path, addr, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = addr
	req.Header.Set("X-Management-Key", key)
	req.Header.Set("X-Forwarded-For", "127.0.0.1")
	w := httptest.NewRecorder()
	s.engine.ServeHTTP(w, req)
	return w
}

func TestCISnapshotCollector(t *testing.T) {
	s, path := ciServer(t)
	for name, extra := range map[string]string{
		"original":               "",
		"updated without review": `,"locations":[],"review":null`,
		"updated with review":    `,"locations":[],"review":{"generated_at":"2026-12-15T01:00:00Z","summary":"fine","findings":["one"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			data := strings.TrimSuffix(ciFixture, "}") + extra + "}"
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			w := ciRequest(s, ciRoute, "127.0.0.1:1234", "test-password")
			got := ojson.Parse(w.Body.String())
			if w.Code != 200 || got.Get("windows.0.runners.0.name").String() != "vm2" || got.Get("runners").Exists() {
				t.Fatalf("status=%d body=%s", w.Code, w.Body)
			}
			if got.Get("locations").Exists() != (extra != "") || got.Get("review").Exists() != ojson.Parse(data).Get("review").IsObject() {
				t.Fatal(w.Body)
			}
		})
	}
}

func TestCISnapshot(t *testing.T) {
	s, path := ciServer(t)
	data := strings.TrimSuffix(ciFixture, "}") + `,"private":"omit","runners":[],"locations":[{"name":"vm2","where":"local","when":"today"}],"review":{"generated_at":"2026-12-15T01:00:00+00:00","summary":"fine","findings":["one"]}}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	w := ciRequest(s, ciRoute+"?path=missing", "[::1]:1234", "test-password")
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") || !ojson.ValidBytes(w.Body.Bytes()) {
		t.Fatalf("status=%d headers=%v body=%s", w.Code, w.Header(), w.Body)
	}
	got := ojson.Parse(w.Body.String())
	if got.Get("private").Exists() || got.Get("runners").Exists() || got.Get("locations.0.name").String() != "vm2" || got.Get("review.findings.0").String() != "one" {
		t.Fatal(w.Body)
	}
	ojson.Parse(ciFixture).ForEach(func(k, v ojson.Result) bool {
		if got.Get(k.String()).Raw != v.Raw {
			t.Errorf("unexpected %s in %s", k, w.Body)
		}
		return true
	})
}

func TestCISnapshotAccess(t *testing.T) {
	s, path := ciServer(t)
	if err := os.WriteFile(path, []byte(ciFixture), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path, addr, key string
		want                  int
	}{
		{"local", ciRoute, "127.0.0.1:1234", "test-password", 200},
		{"unauthorized", ciRoute, "127.0.0.1:1234", "", 401},
		{"remote with forwarded loopback", ciRoute, "192.0.2.1:1234", "test-password", 403},
		{"legacy", "/v0/management/observability/ci", "127.0.0.1:1234", "test-password", 404},
	} {
		w := ciRequest(s, tc.path, tc.addr, tc.key)
		if w.Code != tc.want || (tc.path == ciRoute && w.Header().Get("Cache-Control") != "no-store") {
			t.Errorf("%s: status=%d body=%s", tc.name, w.Code, w.Body)
		}
	}
	s.managementRoutesEnabled.Store(false)
	if w := ciRequest(s, ciRoute, "127.0.0.1:1234", "test-password"); w.Code != 404 || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("disabled: status=%d", w.Code)
	}
}

func requireCIUnavailable(t *testing.T, s *Server) {
	t.Helper()
	w := ciRequest(s, ciRoute, "127.0.0.1:1234", "test-password")
	if w.Code != 503 || w.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") || w.Body.String() != `{"error":"CI snapshot unavailable"}` {
		t.Fatalf("status=%d body=%.120s", w.Code, w.Body.String())
	}
}

func TestCISnapshotFiles(t *testing.T) {
	s, path := ciServer(t)
	requireCIUnavailable(t, s)
	if err := os.WriteFile(path, []byte(ciFixture+strings.Repeat(" ", 8<<20)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Run("oversize", func(t *testing.T) { requireCIUnavailable(t, s) })
	target := filepath.Join(t.TempDir(), "data.json")
	if err := os.WriteFile(target, []byte(ciFixture), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skip(err)
	}
	t.Run("file symlink", func(t *testing.T) { requireCIUnavailable(t, s) })
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(target), dir); err != nil {
		t.Fatal(err)
	}
	t.Run("directory symlink", func(t *testing.T) { requireCIUnavailable(t, s) })
}

func TestCISnapshotInvalid(t *testing.T) {
	s, path := ciServer(t)
	for name, data := range map[string]string{
		"empty":              "",
		"malformed":          `{"secret":"canary"`,
		"trailing":           ciFixture + "{}",
		"missing":            strings.Replace(ciFixture, `,"local":[]`, "", 1),
		"timestamp":          strings.Replace(ciFixture, "2026-12-15T00:00:00Z", "yesterday", 1),
		"null":               strings.Replace(ciFixture, `"local":[]`, `"local":null`, 1),
		"wrong item":         strings.Replace(ciFixture, `[{"runners":[{"name":"vm2"}]}]`, "[false]", 1),
		"wrong note":         strings.Replace(ciFixture, `["ok"]`, `[null]`, 1),
		"bad locations":      strings.TrimSuffix(ciFixture, "}") + `,"locations":[false]}`,
		"bad location field": strings.TrimSuffix(ciFixture, "}") + `,"locations":[{"name":"vm2","where":"local","when":false}]}`,
		"bad review type":    strings.TrimSuffix(ciFixture, "}") + `,"review":[]}`,
		"review":             strings.TrimSuffix(ciFixture, "}") + `,"review":{"summary":"fine","findings":[]}}`,
		"invalid utf8":       strings.Replace(ciFixture, "ok", "\xff", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			requireCIUnavailable(t, s)
		})
	}
}

func TestCISnapshotSpendTrend(t *testing.T) {
	s, path := ciServer(t)
	const day = `{"date":"2026-12-20","total":4.53,"blacksmith":3.90,"github_hosted":0.63,"product_branch":1.10,"product_prs":3,"maintenance_prs":12}`
	const unknown = `{"date":"2026-12-21","total":null,"blacksmith":null,"github_hosted":null,"product_branch":null,"product_prs":null,"maintenance_prs":null}`
	const days = `[` + day + "," + unknown + `]`
	const platform = `{"name":"ai-brain-platform","days":` + days + `}`
	const pipelines = `{"name":"ai-brain-pipelines","days":` + days + `}`
	const trend = `{"generated_at":"2026-12-21T11:30:00Z","price_basis":"list","start":"2026-12-20","end":"2026-12-21","partial_date":"2026-12-21","repos":[` + platform + "," + pipelines + `]}`
	check := func(t *testing.T, input, want string) {
		t.Helper()
		data := strings.TrimSuffix(ciFixture, "}") + `,"spend_trend":` + input + "}"
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		w := ciRequest(s, ciRoute, "127.0.0.1:1234", "test-password")
		got := ojson.Parse(w.Body.String())
		if w.Code != 200 || got.Get("runs.0.id").Int() != 42 || got.Get("spend_trend").Raw != want {
			t.Fatalf("status=%d body=%.800s", w.Code, w.Body)
		}
	}
	check(t, trend, trend)
	t.Run("no partial period", func(t *testing.T) {
		input := strings.Replace(trend, `"partial_date":"2026-12-21"`, `"partial_date":null`, 1)
		check(t, input, input)
	})
	withOffset := strings.Replace(trend, "00Z", "00.123+23:59", 1)
	check(t, withOffset, withOffset)
	check(t, "null", "null")
	end := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	for _, count := range []int{400, 401} {
		start := end.AddDate(0, 0, 1-count)
		rows := make([]string, count)
		for i := range rows {
			rows[i] = strings.Replace(unknown, "2026-12-21", start.AddDate(0, 0, i).Format(time.DateOnly), 1)
		}
		input := strings.Replace(trend, "2026-12-20", start.Format(time.DateOnly), 1)
		input = strings.ReplaceAll(input, days, "["+strings.Join(rows, ",")+"]")
		want := input
		if count > 400 {
			want = "null"
		}
		check(t, input, want)
	}
	for name, tc := range map[string][2]string{
		"missing repo":         {"," + pipelines, ""},
		"non-array days":       {days, "{}"},
		"non-array repos":      {"[" + platform + "," + pipelines + "]", "{}"},
		"quoted count":         {`"product_prs":3`, `"product_prs":"3"`},
		"negative underflow":   {"4.53", "-1e-999"},
		"duplicate trend":      {trend, trend + `,"spend_trend":null`},
		"wrong type":           {trend, "[]"},
		"extra trend key":      {`"start":`, `"private":1,"start":`},
		"extra repo key":       {`"days":`, `"private":1,"days":`},
		"extra day key":        {`"total":`, `"private":1,"total":`},
		"duplicate key":        {`"total":`, `"total":1,"total":`},
		"missing key":          {`,"maintenance_prs":null`, ""},
		"timestamp":            {"11:30:00Z", "invalid"},
		"invalid offset":       {"00Z", "00+24:60"},
		"offset hour":          {"00Z", "00-24:00"},
		"offset minute":        {"00Z", "00+00:60"},
		"long timestamp":       {"00Z", "00." + strings.Repeat("1", 20) + "Z"},
		"comma fraction":       {"00Z", "00,5Z"},
		"short hour":           {"T11:", "T1:"},
		"before start":         {`"partial_date":"2026-12-21"`, `"partial_date":"2026-12-19"`},
		"after end":            {`"partial_date":"2026-12-21"`, `"partial_date":"2026-12-22"`},
		"price basis":          {"list", "discount"},
		"invalid start":        {"2026-12-20", "2026-02-30"},
		"invalid end":          {"2026-12-21", "2026-12-1"},
		"invalid partial date": {`"partial_date":"2026-12-21"`, `"partial_date":"today"`},
		"reversed range":       {"2026-12-20", "2026-12-22"},
		"unknown repo":         {"ai-brain-pipelines", "other"},
		"duplicate repo":       {pipelines, platform},
		"repo order":           {platform + "," + pipelines, pipelines + "," + platform},
		"too many repos":       {pipelines, strings.Repeat(pipelines+",", 3) + pipelines},
		"missing day":          {days, "[" + day + "]"},
		"extra day":            {days, "[" + day + "," + unknown + "," + unknown + "]"},
		"day order":            {days, "[" + unknown + "," + day + "]"},
		"wrong date":           {days, strings.Replace(days, "2026-12-20", "2026-12-19", 1)},
		"negative money":       {"4.53", "-1"},
		"overflow":             {"3.90", "1e999"},
		"quoted money":         {"0.63", `"0.63"`},
		"boolean money":        {"1.10", "false"},
		"fractional count":     {`"product_prs":3`, `"product_prs":3.1`},
		"negative count":       {`"maintenance_prs":12`, `"maintenance_prs":-1`},
	} {
		t.Run(name, func(t *testing.T) {
			check(t, strings.Replace(trend, tc[0], tc[1], 1), "null")
		})
	}
}
