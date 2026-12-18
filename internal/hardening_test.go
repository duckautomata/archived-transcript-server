package internal

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"gopkg.in/yaml.v3"
)

// newTestServer serves the app's full handler chain (metrics, CORS, routes).
func newTestServer(t *testing.T, app *App) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(app.Routes())
	t.Cleanup(ts.Close)
	return ts
}

func counterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatalf("failed to read counter: %v", err)
	}
	return m.GetCounter().GetValue()
}

func TestInitDB_PragmasApplyToEveryConnection(t *testing.T) {
	db, err := InitDB(filepath.Join(t.TempDir(), "pragmas.db"), DatabaseConfig{CacheSizeKB: 12345, MmapSizeBytes: new(int64(1 << 24))})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()
	// Hold several connections at once so the pool has to open new ones.
	for i := 0; i < 4; i++ {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		var fk, cache, mmap int64
		var journal string
		conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk)
		conn.QueryRowContext(ctx, "PRAGMA cache_size").Scan(&cache)
		conn.QueryRowContext(ctx, "PRAGMA mmap_size").Scan(&mmap)
		conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal)
		if fk != 1 || cache != -12345 || mmap != 1<<24 || journal != "wal" {
			t.Errorf("connection %d: foreign_keys=%d cache_size=%d mmap_size=%d journal_mode=%s", i, fk, cache, mmap, journal)
		}

		var ok bool
		if err := conn.QueryRowContext(ctx, "SELECT regexp('b', 'abc')").Scan(&ok); err != nil || !ok {
			t.Errorf("connection %d: regexp() unavailable: %v", i, err)
		}
	}
}

func TestConfig_Validate(t *testing.T) {
	valid := Config{APIKey: "secret", Membership: []string{"A"}, KeyTTLDays: 30}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"empty api key", func(c *Config) { c.APIKey = "" }, "api_key"},
		{"blank api key", func(c *Config) { c.APIKey = "   " }, "api_key"},
		{"zero ttl with membership", func(c *Config) { c.KeyTTLDays = 0 }, "key_ttl_days"},
		{"bad journal mode", func(c *Config) { c.Database.JournalMode = "WALL" }, "journal_mode"},
		{"bad synchronous", func(c *Config) { c.Database.Synchronous = "fast" }, "synchronous"},
		{"negative pool size", func(c *Config) { c.Database.MaxOpenConns = -1 }, "max_open_conns"},
		{"cache size past SQLite's int", func(c *Config) { c.Database.CacheSizeKB = 1<<31 + 1 }, "cache_size_kb"},
		{"negative mmap size", func(c *Config) { c.Database.MmapSizeBytes = new(int64(-1)) }, "mmap_size_bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := valid
			tt.mutate(&c)
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Validate() = %v, want an error mentioning %q", err, tt.want)
			}
		})
	}

	t.Run("zero ttl without membership is fine", func(t *testing.T) {
		c := Config{APIKey: "secret"}
		if err := c.Validate(); err != nil {
			t.Errorf("Validate() = %v", err)
		}
	})
}

func TestLoadConfig_RefusesEmptyAPIKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("api_key: \"\"\nkey_ttl_days: 30\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "api_key") {
		t.Fatalf("LoadConfig() error = %v, want api_key error", err)
	}
}

func TestAPIKeyMiddleware_EmptyConfiguredKeyRejectsEverything(t *testing.T) {
	app := setupTestApp(t)
	app.config.APIKey = ""
	ts := newTestServer(t, app)

	for _, key := range []string{"", "anything"} {
		req, _ := http.NewRequest("GET", ts.URL+"/membership", nil)
		req.Header.Set("X-API-Key", key)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("key %q: got %d, want 401", key, resp.StatusCode)
		}
	}
}

func TestMembershipKeysAreNeverLogged(t *testing.T) {
	app := setupTestApp(t)
	key, _, err := app.CreateMembershipKey(context.Background(), "TestStreamer")
	if err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	ts := newTestServer(t, app)
	// Closing the database makes verification fail, which takes the error-logging path.
	app.db.Close()
	req, _ := http.NewRequest("GET", ts.URL+"/membership/verify", nil)
	req.Header.Set("X-Membership-Key", key)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if !strings.Contains(logs.String(), "failed to verify membership key") {
		t.Fatalf("expected the verification error to be logged, got:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), key) {
		t.Errorf("membership key appeared in the logs:\n%s", logs.String())
	}
}

func TestWholeWordSearchMatchesGraph(t *testing.T) {
	app := setupTestApp(t)
	ctx := context.Background()
	in := &TranscriptInput{ID: "w", Streamer: "s", Date: "2024-01-01", StreamType: "Video",
		SrtTranscript: "1\n00:00:01,000 --> 00:00:02,000\nHello, world! How are you\n\n2\n00:00:03,000 --> 00:00:04,000\nhelloworld"}
	if err := app.insertTranscript(ctx, in); err != nil {
		t.Fatal(err)
	}

	for _, q := range []string{"hello world", "hello, world", "HELLO WORLD!"} {
		qd := QueryData{SearchText: q, MatchWholeWord: true}
		search, err := app.queryTranscripts(ctx, qd)
		if err != nil {
			t.Fatal(err)
		}
		graph, err := app.queryAllGraphs(ctx, qd)
		if err != nil {
			t.Fatal(err)
		}
		if len(search.Result) != 1 || len(search.Result[0].Contexts) != 1 {
			t.Errorf("%q: search found %+v, want one transcript with one line", q, search.Result)
		}
		if len(graph.Result) != 1 || graph.Result[0].Y != 1 {
			t.Errorf("%q: graph = %+v, want one point with one match", q, graph.Result)
		}
	}
}

func TestSearch_LimitsContextsAndOrdersThem(t *testing.T) {
	app := setupTestApp(t)
	var srt strings.Builder
	for i := 0; i < maxContextsPerTranscript+5; i++ {
		fmt.Fprintf(&srt, "%d\n00:%02d:00,000 --> 00:%02d:01,000\nmatch number %d\n\n", i+1, i, i, i)
	}
	in := &TranscriptInput{ID: "many", Streamer: "s", Date: "2024-01-01", StreamType: "Stream", SrtTranscript: srt.String()}
	if err := app.insertTranscript(context.Background(), in); err != nil {
		t.Fatal(err)
	}

	res, err := app.queryTranscripts(context.Background(), QueryData{SearchText: "match"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Result) != 1 {
		t.Fatalf("got %d results, want 1", len(res.Result))
	}
	contexts := res.Result[0].Contexts
	if len(contexts) != maxContextsPerTranscript {
		t.Fatalf("got %d contexts, want %d", len(contexts), maxContextsPerTranscript)
	}
	for i, c := range contexts {
		if want := fmt.Sprintf("match number %d", i); c.Line != want {
			t.Errorf("context %d = %q, want %q", i, c.Line, want)
		}
	}
}

func TestSearch_PunctuationOnly(t *testing.T) {
	app := setupTestApp(t)
	seedDBForQueryTests(t, app)
	ts := newTestServer(t, app)

	resp, err := ts.Client().Get(ts.URL + "/transcripts?searchText=" + "%21%3F%21")
	if err != nil {
		t.Fatal(err)
	}
	var out TranscriptSearchOutput
	json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(out.Result) != 0 {
		t.Errorf("search: status %d, %d results; want 200 and none", resp.StatusCode, len(out.Result))
	}

	// The client only blocks empty text, so punctuation must give an empty graph, not an error.
	for _, path := range []string{"/graph?searchText=%21%21", "/graph/v1?searchText=%21%21"} {
		resp, err := ts.Client().Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		var graph GraphOutput
		json.NewDecoder(resp.Body).Decode(&graph)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || graph.Result == nil || len(graph.Result) != 0 {
			t.Errorf("%s: status %d, result %v; want 200 and an empty list", path, resp.StatusCode, graph.Result)
		}
	}
}

func TestSearch_TextTooLong(t *testing.T) {
	app := setupTestApp(t)
	ts := newTestServer(t, app)
	long := strings.Repeat("a", maxSearchTextLength+1)
	for _, path := range []string{"/transcripts", "/graph", "/graph/v1"} {
		resp, err := ts.Client().Get(ts.URL + path + "?searchText=" + long)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", path, resp.StatusCode)
		}
	}
}

func TestQueryTimeout_InterruptsRunningQuery(t *testing.T) {
	app := setupTestApp(t)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	var n int64
	// Counts forever unless SQLite is interrupted.
	err := app.db.QueryRowContext(ctx, "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c) SELECT count(*) FROM c").Scan(&n)
	if err == nil {
		t.Fatal("runaway query finished without error")
	}
	if ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("query failed for another reason: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("query took %v to stop after a 100ms timeout", elapsed)
	}
}

func TestQueryTimeout_Returns503(t *testing.T) {
	app := setupTestApp(t)
	seedDBForQueryTests(t, app)
	// A deadline already in the past, so the query is cut off deterministically.
	app.queryTimeout = -time.Second
	ts := newTestServer(t, app)

	before := counterValue(t, queryTimeouts.WithLabelValues("GET /transcripts"))
	resp, err := ts.Client().Get(ts.URL + "/transcripts?searchText=hello")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d (%s), want 503", resp.StatusCode, body)
	}
	if after := counterValue(t, queryTimeouts.WithLabelValues("GET /transcripts")); after != before+1 {
		t.Errorf("at_query_timeouts_total went from %v to %v, want +1", before, after)
	}
}

func TestEnsureMembershipKeys_ReplacesExpiredKeys(t *testing.T) {
	app := setupTestApp(t)
	ctx := context.Background()
	old := time.Now().Add(-60 * 24 * time.Hour).Format(time.RFC3339)
	if _, err := app.db.Exec("INSERT INTO membership_keys (key, channel, created_at) VALUES ('expired', 'TestStreamer', ?)", old); err != nil {
		t.Fatal(err)
	}

	if keys, _ := app.GetMembershipKeys(ctx, "TestStreamer"); len(keys) != 0 {
		t.Errorf("GetMembershipKeys returned expired keys: %v", keys)
	}

	if err := app.EnsureMembershipKeys(ctx); err != nil {
		t.Fatal(err)
	}
	keys, err := app.GetMembershipKeys(ctx, "TestStreamer")
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 {
		t.Fatalf("got %d active keys after EnsureMembershipKeys, want 1", len(keys))
	}
	if _, ok := keys["expired"]; ok {
		t.Error("the expired key is still listed")
	}
	var stored int
	app.db.QueryRow("SELECT COUNT(*) FROM membership_keys WHERE key = 'expired'").Scan(&stored)
	if stored != 0 {
		t.Error("the expired key was not deleted")
	}
}

func TestCreateMembershipKey_KeepsTwoNewest(t *testing.T) {
	app := setupTestApp(t)
	ctx := context.Background()
	var created []string
	for i := 0; i < 4; i++ {
		k, _, err := app.CreateMembershipKey(ctx, "TestStreamer")
		if err != nil {
			t.Fatal(err)
		}
		created = append(created, k)
	}
	keys, err := app.GetMembershipKeys(ctx, "TestStreamer")
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 {
		t.Fatalf("got %d keys, want 2", len(keys))
	}
	for _, k := range created[2:] {
		if _, ok := keys[k]; !ok {
			t.Errorf("newest key %q is missing", k)
		}
	}
}

func postTranscript(t *testing.T, ts *httptest.Server, body io.Reader, encoding string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("POST", ts.URL+"/transcript", body)
	req.Header.Set("X-API-Key", "456")
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// oversizedUpload is a JSON body whose srt field pushes it just past limit.
func oversizedUpload(limit int64) []byte {
	prefix := `{"id":"big","streamer":"s","date":"2024-01-01","streamType":"Stream","srt":"`
	return []byte(prefix + strings.Repeat("a", int(limit)) + `"}`)
}

func TestUpload_SizeLimits(t *testing.T) {
	if MaxUploadBytes != 100<<20 {
		t.Errorf("MaxUploadBytes = %d, want 100 MiB", MaxUploadBytes)
	}
	app := setupTestApp(t)
	// The real 100 MiB limit takes over a minute under -race; the mechanism is the same.
	app.maxUploadBytes = 1 << 20
	ts := newTestServer(t, app)
	big := oversizedUpload(app.maxUploadBytes)

	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	gw.Write(big)
	gw.Close()

	var zs bytes.Buffer
	zw, _ := zstd.NewWriter(&zs)
	zw.Write(big)
	zw.Close()

	tests := []struct {
		name     string
		body     []byte
		encoding string
	}{
		{"plain", big, ""},
		{"gzip bomb", gz.Bytes(), "gzip"},
		{"zstd bomb", zs.Bytes(), "zstd"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := postTranscript(t, ts, bytes.NewReader(tt.body), tt.encoding)
			resp.Body.Close()
			if resp.StatusCode != http.StatusRequestEntityTooLarge {
				t.Errorf("status %d, want 413 (compressed size %d bytes)", resp.StatusCode, len(tt.body))
			}
		})
	}

	t.Run("unsupported encoding", func(t *testing.T) {
		resp := postTranscript(t, ts, strings.NewReader("{}"), "br")
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnsupportedMediaType {
			t.Errorf("status %d, want 415", resp.StatusCode)
		}
	})
}

func TestUpload_NormalizesStreamType(t *testing.T) {
	app := setupTestApp(t)
	ts := newTestServer(t, app)
	resp := postTranscript(t, ts, strings.NewReader(`{"id":"m","streamer":"s","date":"2024-01-01","streamType":"members","srt":""}`), "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status %d, want 201", resp.StatusCode)
	}
	var stored string
	app.db.QueryRow("SELECT stream_type FROM transcripts WHERE id = 'm'").Scan(&stored)
	if stored != MembersStreamType {
		t.Errorf("stored stream_type %q, want %q", stored, MembersStreamType)
	}
	// And it is treated as a members stream.
	resp, _ = ts.Client().Get(ts.URL + "/transcript/m")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("anonymous GET of a members transcript: status %d, want 404", resp.StatusCode)
	}
}

func TestResponses_AreJSON(t *testing.T) {
	app := setupTestApp(t)
	ts := newTestServer(t, app)

	check := func(name string, resp *http.Response, wantStatus int, wantError string) {
		t.Helper()
		defer resp.Body.Close()
		if resp.StatusCode != wantStatus {
			t.Errorf("%s: status %d, want %d", name, resp.StatusCode, wantStatus)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s: Content-Type %q, want application/json", name, ct)
		}
		if wantError != "" {
			var body map[string]string
			json.NewDecoder(resp.Body).Decode(&body)
			if body["error"] != wantError {
				t.Errorf("%s: error %q, want %q", name, body["error"], wantError)
			}
		}
	}

	check("create", postTranscript(t, ts, strings.NewReader(`{"id":"a","streamer":"s","date":"2024-01-01","streamType":"Video"}`), ""), http.StatusCreated, "")
	check("bad date", postTranscript(t, ts, strings.NewReader(`{"id":"a","streamer":"s","date":"2024/01/01","streamType":"Video"}`), ""), http.StatusBadRequest, "Invalid date format. Expected YYYY-MM-DD")

	resp, _ := ts.Client().Get(ts.URL + "/membership")
	check("no api key", resp, http.StatusUnauthorized, "Unauthorized")

	resp, _ = ts.Client().Get(ts.URL + "/membership/verify")
	check("verify without key", resp, http.StatusUnauthorized, "Missing X-Membership-Key header")

	req, _ := http.NewRequest("GET", ts.URL+"/membership/verify", nil)
	req.Header.Set("X-Membership-Key", "not-a-key")
	resp, _ = ts.Client().Do(req)
	check("verify bad key", resp, http.StatusUnauthorized, "Invalid or expired key")

	resp, _ = ts.Client().Get(ts.URL + "/healthcheck")
	check("healthy", resp, http.StatusOK, "")
}

func TestHealthCheck_HidesDatabaseErrors(t *testing.T) {
	app := setupTestApp(t)
	ts := newTestServer(t, app)
	app.db.Close()

	resp, err := ts.Client().Get(ts.URL + "/healthcheck")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503", resp.StatusCode)
	}
	if strings.Contains(string(body), "database is closed") || !strings.Contains(string(body), "unhealthy") {
		t.Errorf("body %q should be a generic error", body)
	}
}

func TestCors_PreflightIsCacheable(t *testing.T) {
	app := setupTestApp(t)
	ts := newTestServer(t, app)
	req, _ := http.NewRequest("OPTIONS", ts.URL+"/transcripts", nil)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("status %d, want 204", resp.StatusCode)
	}
	if resp.Header.Get("Access-Control-Max-Age") == "" {
		t.Error("missing Access-Control-Max-Age")
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Error("missing Access-Control-Allow-Origin")
	}
}

func TestMetricsMiddleware_LabelsRouteAndCode(t *testing.T) {
	app := setupTestApp(t)
	ts := newTestServer(t, app)

	cases := []struct {
		method, path, route, code string
	}{
		{"GET", "/info", "GET /info", "200"},
		{"GET", "/transcript/missing", "GET /transcript/{id}", "404"},
		{"GET", "/no-such-route", "unmatched", "404"},
		{"OPTIONS", "/info", "OPTIONS (preflight)", "204"},
	}
	for _, c := range cases {
		counter := httpRequests.WithLabelValues(c.route, c.code)
		before := counterValue(t, counter)
		req, _ := http.NewRequest(c.method, ts.URL+c.path, nil)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if after := counterValue(t, counter); after != before+1 {
			t.Errorf("%s %s: at_http_requests_total{route=%q,code=%q} went %v -> %v", c.method, c.path, c.route, c.code, before, after)
		}
	}
}

// Leaving mmap_size_bytes out uses the default, while an explicit 0 turns mmap
// off, as it did before defaults existed.
func TestDatabaseConfig_MmapZeroDisables(t *testing.T) {
	for _, tt := range []struct {
		name string
		mmap *int64
		want int64
	}{
		{"omitted", nil, defaultMmapSizeBytes},
		{"explicit zero", new(int64(0)), 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db, err := InitDB(filepath.Join(t.TempDir(), "mmap.db"), DatabaseConfig{MmapSizeBytes: tt.mmap})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var got int64
			if err := db.QueryRow("PRAGMA mmap_size").Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("mmap_size = %d, want %d", got, tt.want)
			}
		})
	}

	var c Config
	if err := yaml.Unmarshal([]byte("database:\n  mmap_size_bytes: 0\n"), &c); err != nil {
		t.Fatal(err)
	}
	if c.Database.MmapSizeBytes == nil || *c.Database.MmapSizeBytes != 0 {
		t.Errorf("explicit 0 in YAML was not kept: %v", c.Database.MmapSizeBytes)
	}
}
