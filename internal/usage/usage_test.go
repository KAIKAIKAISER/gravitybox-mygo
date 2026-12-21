package usage

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/plugins/sqlite"

	"gravitybox-mygo/internal/config"
)

func resetUsageCachesForTest() {
	cacheMu.Lock()
	activeEmail = ""
	ledgerSig = ""
	ledgerEvents = nil
	ledgerDBKeys = nil
	ledgerEventKeys = nil
	convCache = make(map[string]convFileCacheEntry)
	convCacheLedgerSig = ""
	acctEmailByID = make(map[string]string)
	acctIDByEmail = make(map[string]string)
	acctMapSig = ""
	obsTimeline = nil
	obsSig = ""
	sessionObs = nil
	internTable = make(map[string]string)
	summaryCacheWorldSig = ""
	summaryCache = make(map[summaryCacheKey]Summary)
	cacheMu.Unlock()
}

func pbVarint(v uint64) []byte {
	var out []byte
	for v >= 0x80 {
		out = append(out, byte(v)|0x80)
		v >>= 7
	}
	return append(out, byte(v))
}

func pbVarintField(fn int, v uint64) []byte {
	out := pbVarint(uint64(fn<<3 | 0))
	return append(out, pbVarint(v)...)
}

func pbBytesField(fn int, data []byte) []byte {
	out := pbVarint(uint64(fn<<3 | 2))
	out = append(out, pbVarint(uint64(len(data)))...)
	return append(out, data...)
}

func TestAggregateSummaryCacheWriteAndHitRate(t *testing.T) {
	now := time.Now().Unix()
	events := []cachedUsageEvent{
		{
			Timestamp:        now,
			AccountEmail:     "a@example.com",
			Model:            "claude-sonnet-4-6",
			InputTokens:      100,
			CacheWriteTokens: 300,
			CachedTokens:     600,
			OutputTokens:     50,
			TotalTokens:      1050,
			EstimatedUSD:     0.25,
		},
	}

	s := aggregateSummary(events, 0, "all")
	if s.PeriodInput != 100 || s.PeriodCacheWrite != 300 || s.PeriodCached != 600 || s.PeriodOutput != 50 {
		t.Fatalf("unexpected period token breakdown: %+v", s)
	}
	if s.PeriodTokens != 1050 {
		t.Fatalf("expected PeriodTokens=1050, got %d", s.PeriodTokens)
	}
	// CacheHitRate = 600 / (100 + 300 + 600) * 100 = 60.0%
	if math.Abs(s.CacheHitRate-60.0) > 1e-6 {
		t.Fatalf("expected CacheHitRate=60.0, got %v", s.CacheHitRate)
	}
}

func TestLedgerDeduplicatesAndResolvesStepFallbackAndObservations(t *testing.T) {
	resetUsageCachesForTest()
	t.Cleanup(resetUsageCachesForTest)

	tmp := t.TempDir()
	appData := filepath.Join(tmp, "roaming")
	t.Setenv("APPDATA", appData)
	t.Setenv("XDG_CONFIG_HOME", appData)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("HOME", tmp)

	stateDir := config.StateDir()
	convDir := filepath.Join(config.GeminiDir(), "antigravity", "conversations")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Stale observation from 2 days ago (like legacy Electron ledger stopping writes)
	nowTime := time.Now()
	now := nowTime.Unix()
	dayStart := time.Date(nowTime.Year(), nowTime.Month(), nowTime.Day(), 0, 0, 0, 0, nowTime.Location()).Unix()
	todayTs1 := max(dayStart+30, now-3600)
	todayTs2 := max(dayStart+60, now-1800)
	obsJSON := `{"version":1,"entries":[{"at":` +
		pbNumStr(now-172800) + `,"id":"acct-old","email":"old@example.com"}]}`
	if err := os.WriteFile(filepath.Join(stateDir, "usage-account-observations.json"), []byte(obsJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build usage-ledger-v2.sqlite with two duplicate rows for conv1.db:0 (Windows backslash + bare filename)
	ledgerPath := filepath.Join(stateDir, "usage-ledger-v2.sqlite")
	ldb, err := sqlite.Open(ctx, ledgerPath, sqlite.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE events(event_key TEXT PRIMARY KEY, timestamp INTEGER NOT NULL, account_id TEXT, model TEXT NOT NULL, payload TEXT NOT NULL, observed_at REAL NOT NULL DEFAULT 0)`,
		`CREATE TABLE rate_locks(event_key TEXT PRIMARY KEY, usd REAL NOT NULL)`,
		`CREATE TABLE event_aliases(legacy_key TEXT PRIMARY KEY, event_key TEXT NOT NULL)`,
		`INSERT INTO events(event_key, timestamp, account_id, model, payload) VALUES ('old-rev', ` + pbNumStr(todayTs1) + `, 'acct-old', 'gemini-4-hydrogen', '{"db_file":"C:\\\\path\\\\conv1.db","generation_index":0,"input_tokens":100,"output_tokens":50,"cached_tokens":200,"total_tokens":350,"account_email":"old@example.com"}')`,
		`INSERT INTO events(event_key, timestamp, account_id, model, payload) VALUES ('new-rev', ` + pbNumStr(todayTs2) + `, 'acct-old', 'gemini-4-hydrogen', '{"db_file":"conv1.db","generation_index":0,"input_tokens":120,"output_tokens":60,"cached_tokens":220,"total_tokens":400,"account_email":"old@example.com"}')`,
	} {
		if _, err = ldb.Query(ctx, stmt); err != nil {
			_ = ldb.Close()
			t.Fatal(err)
		}
	}
	_ = ldb.Close()

	// Live conversation DB: idx 0 mirrors ledger (should be skipped via cleanDBBase),
	// idx 1 is a new generation referencing a non-step-15 step (step_type = 23) with yesterday's timestamp
	// while file ModTime is today -> must use step timestamp (yesterday), NOT today's ModTime!
	yesterday := now - 86400
	dbPath := filepath.Join(convDir, "conv1.db")
	cdb, err := sqlite.Open(ctx, dbPath, sqlite.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE steps(idx INTEGER PRIMARY KEY, step_type INTEGER, status INTEGER, metadata BLOB)`,
		`CREATE TABLE gen_metadata(idx INTEGER PRIMARY KEY, data BLOB)`,
	} {
		if _, err = cdb.Query(ctx, stmt); err != nil {
			_ = cdb.Close()
			t.Fatal(err)
		}
	}

	tsBlob := append(pbVarintField(1, uint64(yesterday)), pbVarintField(2, 0)...)
	stepMeta := pbBytesField(1, tsBlob)
	if _, err := cdb.Query(ctx, "INSERT INTO steps(idx, step_type, status, metadata) VALUES (5, 23, 3, ?)", stepMeta); err != nil {
		_ = cdb.Close()
		t.Fatal(err)
	}

	makeGen := func(stepIdx int, inTok, outTok, cacheWrite, cacheRead uint64) []byte {
		u := append(pbVarintField(2, inTok), pbVarintField(3, outTok)...)
		if cacheWrite > 0 {
			u = append(u, pbVarintField(4, cacheWrite)...)
		}
		u = append(u, pbVarintField(5, cacheRead)...)
		chatMeta := pbBytesField(4, u)
		chatMeta = append(chatMeta, pbBytesField(19, []byte("gemini-4-hydrogen"))...)
		outer := pbBytesField(1, chatMeta)
		outer = append(outer, pbBytesField(2, pbVarint(uint64(stepIdx)))...)
		return outer
	}
	if _, err := cdb.Query(ctx, "INSERT INTO gen_metadata(idx, data) VALUES (0, ?), (1, ?)",
		makeGen(5, 120, 60, 0, 220),
		makeGen(5, 500, 100, 50, 400),
	); err != nil {
		_ = cdb.Close()
		t.Fatal(err)
	}
	_ = cdb.Close()

	// Set live session account switched to new@example.com
	SetActiveAccountEmail("new@example.com")

	sumAll := LoadSummary(ctx, 3, "all")
	// Expected unique events: 1 deduplicated ledger row (400) + 1 new DB row (1050) = 1450 tokens, 2 requests
	if sumAll.TotalRequests != 2 {
		t.Fatalf("expected 2 deduplicated requests, got %d", sumAll.TotalRequests)
	}
	if sumAll.TotalTokens != 1450 {
		t.Fatalf("expected TotalTokens=1450 (400 + 1050), got %d", sumAll.TotalTokens)
	}
	if sumAll.PeriodCacheWrite != 50 {
		t.Fatalf("expected PeriodCacheWrite=50, got %d", sumAll.PeriodCacheWrite)
	}

	// Non-step-15 timestamp was yesterday, so Today should have 1 request (the ledger row from now-1800), NOT 2!
	if sumAll.TodayRequests != 1 {
		t.Fatalf("expected TodayRequests=1 (non-step-15 DB row must stay yesterday, not file mtime), got %d", sumAll.TodayRequests)
	}

	// Filtering by new@example.com should find the new DB row even though stale disk observation was old@example.com!
	sumNewAcct := LoadSummary(ctx, 3, "new@example.com")
	if sumNewAcct.PeriodRequests != 1 || sumNewAcct.PeriodTokens != 1050 {
		t.Fatalf("expected new@example.com to match 1 req / 1050 tok, got reqs=%d tok=%d", sumNewAcct.PeriodRequests, sumNewAcct.PeriodTokens)
	}
}

func pbNumStr(v int64) string {
	return string(pbDec(v))
}

func pbDec(v int64) []byte {
	if v == 0 {
		return []byte{'0'}
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return buf[i:]
}

func TestLoadPricingTableHasRealPrices(t *testing.T) {
	entries := LoadPricingTable()
	if len(entries) < 5 {
		t.Fatalf("expected >= 5 pricing entries, got %d", len(entries))
	}
	foundNonZero := false
	for _, e := range entries {
		if e.InputPerM > 0 && e.OutputPerM > 0 {
			foundNonZero = true
			break
		}
	}
	if !foundNonZero {
		t.Fatal("expected non-zero input/output pricing entries in LoadPricingTable")
	}
}

func TestLiveUsageSummaryIfPresent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	t0 := time.Now()
	s0 := LoadSummary(ctx, 0, "all")
	t.Logf("Today: cold=%s tokens=%d reqs=%d usd=%.2f", time.Since(t0), s0.TodayTokens, s0.TodayRequests, s0.TodayUSD)

	t1 := time.Now()
	sAll := LoadSummary(ctx, 3, "all")
	t.Logf("All(warm): elapsed=%s totalTokens=%d totalReqs=%d totalUSD=%.2f models=%d",
		time.Since(t1), sAll.TotalTokens, sAll.TotalRequests, sAll.TotalUSD, len(sAll.Models))
}

func TestSummaryCacheInvalidatesOnSessionAccountSwitch(t *testing.T) {
	resetUsageCachesForTest()
	t.Cleanup(resetUsageCachesForTest)

	tmp := t.TempDir()
	appData := filepath.Join(tmp, "roaming")
	t.Setenv("APPDATA", appData)
	t.Setenv("XDG_CONFIG_HOME", appData)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("HOME", tmp)

	stateDir := config.StateDir()
	convDir := filepath.Join(config.GeminiDir(), "antigravity", "conversations")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dbPath := filepath.Join(convDir, "cache-test.db")
	cdb, err := sqlite.Open(ctx, dbPath, sqlite.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE steps(idx INTEGER PRIMARY KEY, step_type INTEGER, status INTEGER, metadata BLOB)`,
		`CREATE TABLE gen_metadata(idx INTEGER PRIMARY KEY, data BLOB)`,
	} {
		if _, err = cdb.Query(ctx, stmt); err != nil {
			_ = cdb.Close()
			t.Fatal(err)
		}
	}
	now := time.Now().Unix()
	eventTs := now - 5
	tsBlob := append(pbVarintField(1, uint64(eventTs)), pbVarintField(2, 0)...)
	stepMeta := pbBytesField(1, tsBlob)
	if _, err := cdb.Query(ctx, "INSERT INTO steps(idx, step_type, status, metadata) VALUES (1, 15, 3, ?)", stepMeta); err != nil {
		_ = cdb.Close()
		t.Fatal(err)
	}
	u := append(pbVarintField(2, 200), pbVarintField(3, 50)...)
	chatMeta := pbBytesField(4, u)
	chatMeta = append(chatMeta, pbBytesField(19, []byte("gemini-4-hydrogen"))...)
	outer := pbBytesField(1, chatMeta)
	outer = append(outer, pbBytesField(2, pbVarint(1))...)
	if _, err := cdb.Query(ctx, "INSERT INTO gen_metadata(idx, data) VALUES (0, ?)", outer); err != nil {
		_ = cdb.Close()
		t.Fatal(err)
	}
	_ = cdb.Close()

	SetActiveAccountEmail("first@example.com")
	sBefore := LoadSummary(ctx, 0, "second@example.com")
	if sBefore.PeriodRequests != 0 {
		t.Fatalf("expected second@example.com=0 reqs before switch, got %d", sBefore.PeriodRequests)
	}

	// Switching session account must invalidate summary cache even with zero disk changes.
	SetActiveAccountEmail("second@example.com")
	sAfter := LoadSummary(ctx, 0, "second@example.com")
	if sAfter.PeriodRequests != 1 || sAfter.PeriodTokens != 250 {
		t.Fatalf("expected second@example.com=1 req/250 tok after switch, got reqs=%d tok=%d", sAfter.PeriodRequests, sAfter.PeriodTokens)
	}
}

func TestMultiDirSpeedEffortCSVAndInsights(t *testing.T) {
	resetUsageCachesForTest()
	t.Cleanup(resetUsageCachesForTest)

	tmp := t.TempDir()
	appData := filepath.Join(tmp, "roaming")
	t.Setenv("APPDATA", appData)
	t.Setenv("XDG_CONFIG_HOME", appData)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("HOME", tmp)

	cliConvDir := filepath.Join(config.GeminiDir(), "antigravity-cli", "conversations")
	agDir := filepath.Join(config.GeminiDir(), "antigravity")
	if err := os.MkdirAll(cliConvDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(agDir, 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	now := time.Now().Unix()

	seedDB := func(dbPath string, modelLabel string, inTok, outTok, cacheRead uint64, streamSec uint64) {
		db, err := sqlite.Open(ctx, dbPath, sqlite.OpenOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			`CREATE TABLE steps(idx INTEGER PRIMARY KEY, step_type INTEGER, status INTEGER, metadata BLOB)`,
			`CREATE TABLE gen_metadata(idx INTEGER PRIMARY KEY, data BLOB)`,
		} {
			if _, err = db.Query(ctx, stmt); err != nil {
				_ = db.Close()
				t.Fatal(err)
			}
		}
		tsBlob := append(pbVarintField(1, uint64(now-60)), pbVarintField(2, 0)...)
		if _, err := db.Query(ctx, "INSERT INTO steps(idx, step_type, status, metadata) VALUES (1, 15, 3, ?)", pbBytesField(1, tsBlob)); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		u := append(pbVarintField(2, inTok), pbVarintField(3, outTok)...)
		u = append(u, pbVarintField(5, cacheRead)...)
		streamBlob := append(pbVarintField(1, streamSec), pbVarintField(2, 0)...)
		ttftBlob := append(pbVarintField(1, 1), pbVarintField(2, 0)...)
		chatMeta := pbBytesField(4, u)
		chatMeta = append(chatMeta, pbBytesField(11, ttftBlob)...)
		chatMeta = append(chatMeta, pbBytesField(12, streamBlob)...)
		chatMeta = append(chatMeta, pbBytesField(21, []byte(modelLabel))...)
		outer := append(pbBytesField(1, chatMeta), pbBytesField(2, pbVarint(1))...)
		if _, err := db.Query(ctx, "INSERT INTO gen_metadata(idx, data) VALUES (0, ?)", outer); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		_ = db.Close()
	}

	// 1. CLI conversation DB: 200 out / 2s = 100 tok/s, High effort
	seedDB(filepath.Join(cliConvDir, "cli-1.db"), "Gemini 4 Neon (High)", 100, 200, 900, 2)
	// 2. Archive DB: 100 out / 2s = 50 tok/s, Low effort -> combined weighted TPS = 300 / 4 = 75.0
	seedDB(filepath.Join(agDir, "token_usage_archive.db"), "Gemini 4 Neon (Low)", 100, 100, 400, 2)

	s := LoadSummary(ctx, 1, "all")
	if s.PeriodRequests != 2 || s.PeriodTokens != 1800 {
		t.Fatalf("expected 2 requests / 1800 tokens across cli+archive, got reqs=%d tok=%d", s.PeriodRequests, s.PeriodTokens)
	}
	if s.SpeedSampleCount != 2 || math.Abs(s.AvgOutputTPS-75.0) > 1e-6 {
		t.Fatalf("expected weighted AvgOutputTPS=75.0 (n=2), got %.2f (n=%d)", s.AvgOutputTPS, s.SpeedSampleCount)
	}
	if len(s.EffortModels) != 2 {
		t.Fatalf("expected 2 EffortModels rows (High + Low), got %d: %+v", len(s.EffortModels), s.EffortModels)
	}

	csvPath, rows, err := ExportCSV(ctx, 1, "all")
	if err != nil || rows != 2 {
		t.Fatalf("ExportCSV failed: path=%q rows=%d err=%v", csvPath, rows, err)
	}
	csvBytes, err := os.ReadFile(csvPath)
	if err != nil || len(csvBytes) < 10 || csvBytes[0] != 0xEF {
		t.Fatalf("expected UTF-8 BOM CSV at %s, err=%v", csvPath, err)
	}

	rep := LoadInsights(ctx, "7d", "all")
	if !rep.HasData || rep.TotalRequests != 2 || len(rep.Dimensions) != 5 {
		t.Fatalf("unexpected InsightsReport: %+v", rep)
	}
	if rep.AvgOutputTPS != 75.0 || rep.MedianTTFT <= 0 {
		t.Fatalf("unexpected Insights speed/ttft: tps=%.1f ttft=%.2f", rep.AvgOutputTPS, rep.MedianTTFT)
	}
}

func TestSQLiteV3LedgerZeroWalAndCSVFormulaHardening(t *testing.T) {
	resetUsageCachesForTest()
	t.Cleanup(resetUsageCachesForTest)

	tmp := t.TempDir()
	appData := filepath.Join(tmp, "roaming")
	t.Setenv("APPDATA", appData)
	t.Setenv("XDG_CONFIG_HOME", appData)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("HOME", tmp)

	stateDir := config.StateDir()
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. 0-byte WAL placeholder must yield identical fileStatSig to absent WAL
	dummyDB := filepath.Join(stateDir, "dummy.db")
	if err := os.WriteFile(dummyDB, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	sigNoWal := fileStatSig(dummyDB)
	if err := os.WriteFile(dummyDB+"-wal", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sigEmptyWal := fileStatSig(dummyDB)
	if sigNoWal == "" || sigNoWal != sigEmptyWal {
		t.Fatalf("expected 0-byte WAL to preserve sig %q, got %q", sigNoWal, sigEmptyWal)
	}

	// 2. Columnar SQLite v3 ledger without events.payload column
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	now := time.Now().Unix()
	ledgerPath := filepath.Join(stateDir, "usage-ledger-v2.sqlite")
	ldb, err := sqlite.Open(ctx, ledgerPath, sqlite.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`PRAGMA user_version = 3;`,
		`CREATE TABLE events(
			event_key TEXT PRIMARY KEY,
			timestamp INTEGER NOT NULL,
			account_id TEXT NOT NULL DEFAULT '',
			account_email TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL,
			thinking_effort TEXT NOT NULL DEFAULT '',
			input_tokens INTEGER NOT NULL DEFAULT 0,
			output_tokens INTEGER NOT NULL DEFAULT 0,
			cached_tokens INTEGER NOT NULL DEFAULT 0,
			cache_write_tokens INTEGER NOT NULL DEFAULT 0,
			total_tokens INTEGER NOT NULL DEFAULT 0,
			streaming_duration_seconds REAL,
			ttft_seconds REAL,
			db_file TEXT NOT NULL DEFAULT '',
			generation_index INTEGER,
			is_superseded INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE rate_locks(event_key TEXT PRIMARY KEY, unit_price TEXT NOT NULL, usd REAL NOT NULL)`,
		`CREATE TABLE event_aliases(legacy_key TEXT PRIMARY KEY, event_key TEXT NOT NULL)`,
	} {
		if _, err = ldb.Query(ctx, stmt); err != nil {
			_ = ldb.Close()
			t.Fatal(err)
		}
	}
	_, err = ldb.Query(ctx, `INSERT INTO events(event_key, timestamp, account_id, account_email, model, thinking_effort, input_tokens, cached_tokens, cache_write_tokens, output_tokens, total_tokens, streaming_duration_seconds, ttft_seconds, db_file, generation_index, is_superseded) VALUES
		('k1', ?, 'aid-1', '=CMD|calc', 'gemini-helium', 'High', 100, 400, 50, 250, 800, 2.5, 0.4, 'sess-123.db', 0, 0),
		('k-superseded', ?, 'aid-1', 'v3@example.com', 'gemini-helium', 'Low', 999, 0, 0, 999, 1998, 1.0, 0.2, 'sess-123.db', 1, 1)`,
		now-60, now-30)
	if err != nil {
		_ = ldb.Close()
		t.Fatal(err)
	}
	if _, err := ldb.Query(ctx, `INSERT INTO rate_locks(event_key, unit_price, usd) VALUES ('k1', 'locked', 0.42)`); err != nil {
		_ = ldb.Close()
		t.Fatal(err)
	}
	_ = ldb.Close()

	s := LoadSummary(ctx, 0, "all")
	if s.PeriodRequests != 1 || s.PeriodTokens != 800 || math.Abs(s.PeriodUSD-0.42) > 1e-6 {
		t.Fatalf("unexpected v3 ledger summary (expected 1 req/800 tok/$0.42): %+v", s)
	}
	if s.SpeedSampleCount != 1 || math.Abs(s.AvgOutputTPS-100.0) > 1e-6 {
		t.Fatalf("expected v3 speed 100.0 tok/s, got %.2f", s.AvgOutputTPS)
	}
	if len(s.RecentEvents) != 1 || s.RecentEvents[0].SessionKey != "sess-123.db" {
		t.Fatalf("expected SessionKey=sess-123.db, got %+v", s.RecentEvents)
	}

	// 3. CSV formula injection sanitization + email redaction without double redacting
	csvPath, rows, err := ExportCSVWithOptions(ctx, 0, "all", false)
	if err != nil || rows != 1 {
		t.Fatalf("ExportCSVWithOptions(redact=false) failed: %v rows=%d", err, rows)
	}
	rawCSV, err := os.ReadFile(csvPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawCSV), "'=CMD|calc") {
		t.Fatalf("expected CSV formula cell prefixed with single quote, got:\n%s", string(rawCSV))
	}
	if sanitizeCSVCell("  +SUM(A1)") != "'  +SUM(A1)" || sanitizeCSVCell("alice@example.com") != "alice@example.com" {
		t.Fatalf("unexpected sanitizeCSVCell behavior")
	}
}
