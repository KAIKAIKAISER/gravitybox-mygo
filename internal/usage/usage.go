package usage

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/plugins/sqlite"

	"gravitybox-mygo/internal/config"
	"gravitybox-mygo/internal/hud"
	"gravitybox-mygo/resources"
)

// ModelSummary summarizes token, cost, and request stats for one model (and optional thinking effort).
type ModelSummary struct {
	Model            string
	Effort           string
	TotalTokens      int64
	RequestCount     int64
	EstimatedUSD     float64
	AvgOutputTPS     float64
	SpeedSampleCount int64
	speedOutTok      int64
	speedDurSec      float64
}

// ChartBucket represents one bar in the usage distribution chart.
type ChartBucket struct {
	Label  string
	Tokens int64
}

// EventRecord represents a single recent API usage event for the request details dialog and CSV export.
type EventRecord struct {
	Timestamp        int64
	Model            string
	Effort           string
	SessionKey       string
	InputTokens      int64
	CachedTokens     int64
	CacheWriteTokens int64
	OutputTokens     int64
	TotalTokens      int64
	EstimatedUSD     float64
	StreamDur        float32
	TTFT             float32
}

// PriceEntry describes one model's token pricing per 1M tokens.
type PriceEntry struct {
	Model      string  `json:"model"`
	InputPerM  float64 `json:"input"`
	OutputPerM float64 `json:"output"`
	CacheReadM float64 `json:"cache_read"`
}

// Summary holds aggregated usage metrics for both Overview and Usage pages.
type Summary struct {
	// Overview quick stats (all accounts, today vs total)
	TodayTokens   int64
	TotalTokens   int64
	TodayUSD      float64
	TotalUSD      float64
	TodayRequests int64
	TotalRequests int64
	TodayHourly   [24]int64
	TodayModels   []ModelSummary

	// Filtered Usage page stats (by period + accountFilter)
	PeriodTokens     int64
	PeriodInput      int64
	PeriodCached     int64
	PeriodCacheWrite int64
	PeriodOutput     int64
	PeriodUSD        float64
	PeriodRequests   int64
	AvgTokensPerReq  int64
	CacheHitRate     float64
	AvgOutputTPS     float64
	SpeedSampleCount int64
	Buckets          []ChartBucket
	Models           []ModelSummary
	EffortModels     []ModelSummary
	RecentEvents     []EventRecord
}

type cachedUsageEvent struct {
	Timestamp        int64
	AccountID        string
	AccountEmail     string
	Model            string
	ThinkingEffort   string
	InputTokens      int64
	CachedTokens     int64
	CacheWriteTokens int64
	OutputTokens     int64
	TotalTokens      int64
	EstimatedUSD     float64
	StreamDur        float32
	TTFT             float32
	DBFile           string
	GenIdx           int
	HasGenIdx        bool
}

type convFileCacheEntry struct {
	sig    string
	events []cachedUsageEvent
}

type observationEntry struct {
	At    int64  `json:"at"`
	ID    string `json:"id"`
	Email string `json:"email"`
}

type summaryCacheKey struct {
	worldSig      string
	activeEmail   string
	sessObsCount  int
	sessLastAt    int64
	period        int
	accountFilter string
}

var (
	cacheMu              sync.Mutex
	activeEmail          string
	ledgerSig            string
	ledgerEvents         []cachedUsageEvent
	ledgerDBKeys         map[string]bool
	ledgerEventKeys      map[string]bool
	convCache            = make(map[string]convFileCacheEntry)
	convCacheLedgerSig   string
	acctEmailByID        = make(map[string]string)
	acctIDByEmail        = make(map[string]string)
	acctMapSig           string
	obsTimeline          []observationEntry
	obsSig               string
	sessionObs           []observationEntry
	internTable          = make(map[string]string)
	summaryCacheWorldSig string
	summaryCache         = make(map[summaryCacheKey]Summary)
)

func internLocked(s string) string {
	if s == "" {
		return ""
	}
	if v, ok := internTable[s]; ok {
		return v
	}
	if len(internTable) > 4096 {
		clear(internTable)
	}
	cloned := strings.Clone(s)
	internTable[cloned] = cloned
	return cloned
}

// SetActiveAccountEmail updates the fallback active email attributed to newly scanned conversation events
// and records in-session account switches so multi-account attribution stays accurate after switching.
func SetActiveAccountEmail(email string) {
	email = strings.TrimSpace(email)
	nowUnix := time.Now().Unix()
	cacheMu.Lock()
	activeEmail = email
	if email != "" {
		if n := len(sessionObs); n == 0 || !strings.EqualFold(sessionObs[n-1].Email, email) {
			id := acctIDByEmail[strings.ToLower(email)]
			sessionObs = append(sessionObs, observationEntry{At: nowUnix, ID: id, Email: email})
		}
	}
	cacheMu.Unlock()
}

// LoadSummary reads both %APPDATA%\GravityBox\usage-ledger-v2.sqlite (cached by mtime)
// and recent ~/.gemini/antigravity/conversations/*.db generations incrementally.
// period: 0=Today, 1=Last 7 Days, 2=Last 30 Days, 3=All Time.
func LoadSummary(ctx context.Context, period int, accountFilter string) Summary {
	hud.LoadPricingOverrides(config.StateDir())
	refreshAccountLookup()
	refreshObservations()

	lSig := fileStatSig(filepath.Join(config.StateDir(), "usage-ledger-v2.sqlite"))
	convHash, convCount := scanConversationDirSig()
	pricingSig := fileStatSig(filepath.Join(config.StateDir(), "remote_pricing.json"))
	now := time.Now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()

	cacheMu.Lock()
	curActive := activeEmail
	sessCount := len(sessionObs)
	var sessLast int64
	if sessCount > 0 {
		sessLast = sessionObs[sessCount-1].At
	}
	curObsSig := obsSig
	curAcctSig := acctMapSig
	worldSig := lSig + "|" + strconv.FormatUint(convHash, 16) + ":" + strconv.Itoa(convCount) + "|" + curObsSig + "|" + curAcctSig + "|" + pricingSig + "|" + strconv.FormatInt(dayStart, 10)
	key := summaryCacheKey{
		worldSig:      worldSig,
		activeEmail:   curActive,
		sessObsCount:  sessCount,
		sessLastAt:    sessLast,
		period:        period,
		accountFilter: strings.ToLower(strings.TrimSpace(accountFilter)),
	}
	if summaryCacheWorldSig == worldSig {
		if cached, ok := summaryCache[key]; ok {
			cacheMu.Unlock()
			return cached
		}
	}
	cacheMu.Unlock()

	allEvents := loadMergedEvents(ctx)
	out := aggregateSummary(allEvents, period, accountFilter)

	cacheMu.Lock()
	if summaryCacheWorldSig != worldSig || len(summaryCache) >= 8 {
		clear(summaryCache)
		summaryCacheWorldSig = worldSig
	}
	summaryCache[key] = out
	cacheMu.Unlock()

	return out
}

var usageDataDirNames = []string{"antigravity", "antigravity-cli"}

func discoverUsageDBFiles() ([]string, []string) {
	geminiDir := config.GeminiDir()
	var paths []string
	var bases []string
	for _, dirName := range usageDataDirNames {
		convDir := filepath.Join(geminiDir, dirName, "conversations")
		if entries, err := os.ReadDir(convDir); err == nil {
			for _, ent := range entries {
				name := ent.Name()
				if ent.IsDir() || !strings.HasSuffix(name, ".db") {
					continue
				}
				paths = append(paths, filepath.Join(convDir, name))
				bases = append(bases, name)
			}
		}
		archivePath := filepath.Join(geminiDir, dirName, "token_usage_archive.db")
		if st, err := os.Stat(archivePath); err == nil && st.Mode().IsRegular() {
			paths = append(paths, archivePath)
			bases = append(bases, "token_usage_archive.db")
		}
	}
	return paths, bases
}

func scanConversationDirSig() (uint64, int) {
	paths, _ := discoverUsageDBFiles()
	if len(paths) == 0 {
		return 0, 0
	}
	h := fnv.New64a()
	count := 0
	for _, fullPath := range paths {
		sig := fileStatSig(fullPath)
		if sig == "" {
			continue
		}
		count++
		_, _ = h.Write([]byte(fullPath))
		_, _ = h.Write([]byte{'|'})
		_, _ = h.Write([]byte(sig))
		_, _ = h.Write([]byte{'\n'})
	}
	return h.Sum64(), count
}

func loadMergedEvents(ctx context.Context) []cachedUsageEvent {
	refreshAccountLookup()
	refreshObservations()

	lSig := fileStatSig(filepath.Join(config.StateDir(), "usage-ledger-v2.sqlite"))
	lEvents, lDBKeys, lTriplets := loadLedgerCached(ctx)
	cEvents := scanConversationDBsCached(ctx, lSig, lDBKeys, lTriplets)

	cacheMu.Lock()
	fallbackEmail := activeEmail
	obs := obsTimeline
	sessObs := append([]observationEntry(nil), sessionObs...)
	idByEmail := acctIDByEmail
	cacheMu.Unlock()

	obsLastAt := int64(0)
	if len(obs) > 0 {
		obsLastAt = obs[len(obs)-1].At
	}

	resolveAccount := func(ts int64, allowFallback bool) (string, string) {
		if em, aid := lookupObservation(sessObs, ts); em != "" {
			if aid == "" {
				aid = idByEmail[strings.ToLower(em)]
			}
			return em, aid
		}
		if len(obs) > 0 && ts > obsLastAt && len(sessObs) > 0 && sessObs[0].Email != "" {
			aid := sessObs[0].ID
			if aid == "" {
				aid = idByEmail[strings.ToLower(sessObs[0].Email)]
			}
			return sessObs[0].Email, aid
		}
		if em, aid := lookupObservation(obs, ts); em != "" {
			if aid == "" {
				aid = idByEmail[strings.ToLower(em)]
			}
			return em, aid
		}
		if allowFallback && fallbackEmail != "" {
			return fallbackEmail, idByEmail[strings.ToLower(fallbackEmail)]
		}
		return "", ""
	}

	merged := make([]cachedUsageEvent, 0, len(lEvents)+len(cEvents))
	for _, ev := range lEvents {
		if ev.AccountEmail == "" {
			if em, aid := resolveAccount(ev.Timestamp, false); em != "" {
				ev.AccountEmail = em
				if ev.AccountID == "" {
					ev.AccountID = aid
				}
			}
		}
		merged = append(merged, ev)
	}

	for _, ev := range cEvents {
		dbBase := cleanDBBase(ev.DBFile)
		if ev.HasGenIdx && dbBase != "" {
			if lDBKeys[dbBase+":"+strconv.Itoa(ev.GenIdx)] {
				continue
			}
		}
		if lTriplets[tripletKey(ev.Timestamp, ev.Model, ev.TotalTokens)] {
			continue
		}
		if ev.AccountEmail == "" {
			ev.AccountEmail, ev.AccountID = resolveAccount(ev.Timestamp, true)
		}
		if ev.EstimatedUSD <= 0 {
			ev.EstimatedUSD = estimateEventCost(ev.Model, float64(ev.Timestamp), ev.InputTokens, ev.CachedTokens, ev.CacheWriteTokens, ev.OutputTokens)
		}
		merged = append(merged, ev)
	}

	sort.Slice(merged, func(i, j int) bool {
		return merged[i].Timestamp > merged[j].Timestamp
	})
	return merged
}

func cleanDBBase(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\\", "/"))
	if s == "" {
		return ""
	}
	if idx := strings.LastIndexByte(s, '/'); idx >= 0 {
		s = s[idx+1:]
	}
	if s == "." || s == ".." {
		return ""
	}
	return s
}

func tripletKey(ts int64, model string, total int64) string {
	return strconv.FormatInt(ts, 10) + "|" + model + "|" + strconv.FormatInt(total, 10)
}

func loadLedgerCached(ctx context.Context) ([]cachedUsageEvent, map[string]bool, map[string]bool) {
	dbPath := filepath.Join(config.StateDir(), "usage-ledger-v2.sqlite")
	sig := fileStatSig(dbPath)
	if sig == "" {
		return nil, map[string]bool{}, map[string]bool{}
	}

	cacheMu.Lock()
	if ledgerSig == sig && ledgerEvents != nil {
		evs := ledgerEvents
		dbKeys := ledgerDBKeys
		triplets := ledgerEventKeys
		cacheMu.Unlock()
		return evs, dbKeys, triplets
	}
	cacheMu.Unlock()

	db, err := sqlite.Open(ctx, dbPath, sqlite.OpenOptions{ReadOnly: true})
	if err != nil {
		return nil, map[string]bool{}, map[string]bool{}
	}
	defer db.Close()

	hasPayloadCol := true
	if cols, cErr := db.Query(ctx, `PRAGMA table_info(events)`); cErr == nil && len(cols.Values) > 0 {
		hasPayloadCol = false
		for _, c := range cols.Values {
			if len(c) >= 2 {
				if colName, ok := c[1].(string); ok && strings.EqualFold(colName, "payload") {
					hasPayloadCol = true
					break
				}
			}
		}
	}

	var evs []cachedUsageEvent
	var dbKeys map[string]bool
	var triplets map[string]bool

	if !hasPayloadCol {
		evs, dbKeys, triplets = loadLedgerV3Rows(ctx, db)
	} else {
		rows, err := db.Query(ctx, `
			SELECT e.timestamp, e.account_id, e.model, e.payload, COALESCE(l.usd, -1)
			FROM events e
			LEFT JOIN rate_locks l ON l.event_key = e.event_key
			LEFT JOIN event_aliases a ON a.legacy_key = e.event_key
			WHERE a.legacy_key IS NULL
			ORDER BY e.timestamp DESC, e.rowid DESC`)
		if err != nil {
			rows, err = db.Query(ctx, `SELECT timestamp, account_id, model, payload, -1 FROM events ORDER BY timestamp DESC, rowid DESC`)
			if err != nil {
				return nil, map[string]bool{}, map[string]bool{}
			}
		}

		evs = make([]cachedUsageEvent, 0, len(rows.Values))
		dbKeys = make(map[string]bool, len(rows.Values))
		triplets = make(map[string]bool)

		cacheMu.Lock()
		for _, r := range rows.Values {
			if len(r) < 4 {
				continue
			}
			ts := toInt64(r[0])
			acctID, _ := r[1].(string)
			model, _ := r[2].(string)
			payloadStr, _ := r[3].(string)
			if payloadStr == "" {
				continue
			}
			var ev struct {
				Model            string   `json:"model"`
				ThinkingEffort   string   `json:"thinking_effort"`
				AccountID        string   `json:"account_id"`
				AccountEmail     string   `json:"account_email"`
				InputTokens      int64    `json:"input_tokens"`
				CachedTokens     int64    `json:"cached_tokens"`
				CacheWriteTokens int64    `json:"cache_write_tokens"`
				OutputTokens     int64    `json:"output_tokens"`
				TotalTokens      int64    `json:"total_tokens"`
				EstimatedUSD     float64  `json:"estimated_usd"`
				StreamDur        *float64 `json:"streaming_duration_seconds"`
				TTFT             *float64 `json:"ttft_seconds"`
				DBFile           string   `json:"db_file"`
				GenerationIndex  *int     `json:"generation_index"`
			}
			if json.Unmarshal([]byte(payloadStr), &ev) != nil {
				continue
			}
			rawModelForEffort := ev.Model
			if rawModelForEffort == "" {
				rawModelForEffort = model
			}
			if model == "" {
				model = ev.Model
			}
			if slug := hud.NormalizeModelSlug(model); slug != "" {
				model = slug
			} else if model == "" {
				model = "unknown"
			}
			effort := normalizeThinkingEffortLabel(ev.ThinkingEffort)
			if effort == "" {
				effort = extractThinkingEffortFromRaw(rawModelForEffort)
			}
			if acctID == "" {
				acctID = ev.AccountID
			}
			email := ev.AccountEmail
			if email == "" && acctID != "" {
				email = acctEmailByID[acctID]
			}
			evUSD := ev.EstimatedUSD
			if len(r) >= 5 {
				if locked := toFloat64(r[4]); locked >= 0 {
					evUSD = locked
				}
			}
			if evUSD <= 0 {
				evUSD = estimateEventCost(model, float64(ts), ev.InputTokens, ev.CachedTokens, ev.CacheWriteTokens, ev.OutputTokens)
			}

			dbBase := cleanDBBase(ev.DBFile)
			var dbGenKey string
			if ev.GenerationIndex != nil && dbBase != "" {
				dbGenKey = dbBase + ":" + strconv.Itoa(*ev.GenerationIndex)
				if dbKeys[dbGenKey] {
					continue
				}
			}

			var streamDur, ttft float32
			if ev.StreamDur != nil && *ev.StreamDur > 0 && *ev.StreamDur < 36000 {
				streamDur = float32(*ev.StreamDur)
			}
			if ev.TTFT != nil && *ev.TTFT >= 0 && *ev.TTFT < 36000 {
				ttft = float32(*ev.TTFT)
			}

			item := cachedUsageEvent{
				Timestamp:        ts,
				AccountID:        internLocked(acctID),
				AccountEmail:     internLocked(email),
				Model:            internLocked(model),
				ThinkingEffort:   internLocked(effort),
				InputTokens:      ev.InputTokens,
				CachedTokens:     ev.CachedTokens,
				CacheWriteTokens: ev.CacheWriteTokens,
				OutputTokens:     ev.OutputTokens,
				TotalTokens:      ev.TotalTokens,
				EstimatedUSD:     evUSD,
				StreamDur:        streamDur,
				TTFT:             ttft,
				DBFile:           internLocked(dbBase),
			}
			if ev.GenerationIndex != nil {
				item.GenIdx = *ev.GenerationIndex
				item.HasGenIdx = true
				if dbGenKey != "" {
					dbKeys[dbGenKey] = true
				}
			}
			if dbGenKey == "" {
				triplets[tripletKey(ts, item.Model, ev.TotalTokens)] = true
			}
			evs = append(evs, item)
		}
		cacheMu.Unlock()
	}

	cacheMu.Lock()
	ledgerSig = sig
	ledgerEvents = evs
	ledgerDBKeys = dbKeys
	ledgerEventKeys = triplets
	cacheMu.Unlock()

	return evs, dbKeys, triplets
}

func loadLedgerV3Rows(ctx context.Context, db *sqlite.DB) ([]cachedUsageEvent, map[string]bool, map[string]bool) {
	rows, err := db.Query(ctx, `
		SELECT e.timestamp, e.account_id, e.account_email, e.model, e.thinking_effort,
		       e.input_tokens, e.cached_tokens, e.cache_write_tokens, e.output_tokens, e.total_tokens,
		       e.streaming_duration_seconds, e.ttft_seconds, e.db_file, e.generation_index,
		       COALESCE(l.usd, -1)
		FROM events e
		LEFT JOIN rate_locks l ON l.event_key = e.event_key
		LEFT JOIN event_aliases a ON a.legacy_key = e.event_key
		WHERE a.legacy_key IS NULL AND COALESCE(e.is_superseded, 0) = 0
		ORDER BY e.timestamp DESC, e.rowid DESC`)
	if err != nil {
		rows, err = db.Query(ctx, `
			SELECT timestamp, account_id, account_email, model, thinking_effort,
			       input_tokens, cached_tokens, cache_write_tokens, output_tokens, total_tokens,
			       streaming_duration_seconds, ttft_seconds, db_file, generation_index, -1
			FROM events
			WHERE COALESCE(is_superseded, 0) = 0
			ORDER BY timestamp DESC, rowid DESC`)
		if err != nil {
			return nil, map[string]bool{}, map[string]bool{}
		}
	}

	evs := make([]cachedUsageEvent, 0, len(rows.Values))
	dbKeys := make(map[string]bool, len(rows.Values))
	triplets := make(map[string]bool)

	cacheMu.Lock()
	defer cacheMu.Unlock()
	for _, r := range rows.Values {
		if len(r) < 15 {
			continue
		}
		ts := toInt64(r[0])
		acctID, _ := r[1].(string)
		email, _ := r[2].(string)
		rawModel, _ := r[3].(string)
		rawEffort, _ := r[4].(string)
		inTok := toInt64(r[5])
		cachedTok := toInt64(r[6])
		cacheWriteTok := toInt64(r[7])
		outTok := toInt64(r[8])
		totalTok := toInt64(r[9])
		if totalTok <= 0 {
			totalTok = inTok + cachedTok + cacheWriteTok + outTok
		}
		if totalTok <= 0 {
			continue
		}

		model := hud.NormalizeModelSlug(rawModel)
		if model == "" {
			model = "unknown"
		}
		effort := normalizeThinkingEffortLabel(rawEffort)
		if effort == "" {
			effort = extractThinkingEffortFromRaw(rawModel)
		}
		if email == "" && acctID != "" {
			email = acctEmailByID[acctID]
		}
		evUSD := toFloat64(r[14])
		if evUSD < 0 {
			evUSD = estimateEventCost(model, float64(ts), inTok, cachedTok, cacheWriteTok, outTok)
		}

		dbFileStr, _ := r[12].(string)
		dbBase := cleanDBBase(dbFileStr)
		genIdx, hasGenIdx := toNullableInt(r[13])
		var dbGenKey string
		if hasGenIdx && dbBase != "" {
			dbGenKey = dbBase + ":" + strconv.Itoa(genIdx)
			if dbKeys[dbGenKey] {
				continue
			}
		}

		var streamDur, ttft float32
		if sd, ok := toNullableFloat64(r[10]); ok && sd > 0 && sd < 36000 {
			streamDur = float32(sd)
		}
		if tVal, ok := toNullableFloat64(r[11]); ok && tVal >= 0 && tVal < 36000 {
			ttft = float32(tVal)
		}

		item := cachedUsageEvent{
			Timestamp:        ts,
			AccountID:        internLocked(acctID),
			AccountEmail:     internLocked(email),
			Model:            internLocked(model),
			ThinkingEffort:   internLocked(effort),
			InputTokens:      inTok,
			CachedTokens:     cachedTok,
			CacheWriteTokens: cacheWriteTok,
			OutputTokens:     outTok,
			TotalTokens:      totalTok,
			EstimatedUSD:     evUSD,
			StreamDur:        streamDur,
			TTFT:             ttft,
			DBFile:           internLocked(dbBase),
			GenIdx:           genIdx,
			HasGenIdx:        hasGenIdx,
		}
		if dbGenKey != "" {
			dbKeys[dbGenKey] = true
		} else {
			triplets[tripletKey(ts, item.Model, totalTok)] = true
		}
		evs = append(evs, item)
	}
	return evs, dbKeys, triplets
}

func scanConversationDBsCached(ctx context.Context, curLedgerSig string, lDBKeys, lTriplets map[string]bool) []cachedUsageEvent {
	paths, bases := discoverUsageDBFiles()
	if len(paths) == 0 {
		return nil
	}

	cacheMu.Lock()
	if convCacheLedgerSig != curLedgerSig {
		clear(convCache)
		convCacheLedgerSig = curLedgerSig
	}
	cacheMu.Unlock()

	seen := make(map[string]struct{}, len(paths))
	var out []cachedUsageEvent
	for i, fullPath := range paths {
		if ctx.Err() != nil {
			break
		}
		name := bases[i]
		sig := fileStatSig(fullPath)
		if sig == "" {
			continue
		}
		seen[fullPath] = struct{}{}

		cacheMu.Lock()
		cached, ok := convCache[fullPath]
		cacheMu.Unlock()
		if ok && cached.sig == sig {
			out = append(out, cached.events...)
			continue
		}

		scanned := scanSingleConversationDB(ctx, fullPath, name)
		var unmerged []cachedUsageEvent
		if len(scanned) > 0 {
			cacheMu.Lock()
			for _, ev := range scanned {
				dbBase := cleanDBBase(ev.DBFile)
				if ev.HasGenIdx && dbBase != "" && lDBKeys[dbBase+":"+strconv.Itoa(ev.GenIdx)] {
					continue
				}
				if lTriplets[tripletKey(ev.Timestamp, ev.Model, ev.TotalTokens)] {
					continue
				}
				ev.Model = internLocked(ev.Model)
				ev.ThinkingEffort = internLocked(ev.ThinkingEffort)
				ev.DBFile = internLocked(ev.DBFile)
				unmerged = append(unmerged, ev)
			}
			cacheMu.Unlock()
		}
		cacheMu.Lock()
		convCache[fullPath] = convFileCacheEntry{sig: sig, events: unmerged}
		cacheMu.Unlock()
		out = append(out, unmerged...)
	}

	cacheMu.Lock()
	for k := range convCache {
		if _, ok := seen[k]; !ok {
			delete(convCache, k)
		}
	}
	cacheMu.Unlock()
	return out
}

func scanSingleConversationDB(ctx context.Context, dbPath, dbFile string) []cachedUsageEvent {
	qctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()

	db, err := sqlite.Open(qctx, dbPath, sqlite.OpenOptions{ReadOnly: true})
	if err != nil {
		return nil
	}
	defer db.Close()

	_, _ = db.Query(qctx, "PRAGMA query_only = ON; PRAGMA busy_timeout = 300")

	grows, err := db.Query(qctx, "SELECT idx, data FROM gen_metadata WHERE data IS NOT NULL ORDER BY idx ASC")
	if err != nil {
		return nil
	}

	var stepTimes map[int]int64
	allStepsLoaded := false
	loadStepTimes := func(includeAllSteps bool) map[int]int64 {
		if stepTimes != nil && (!includeAllSteps || allStepsLoaded) {
			return stepTimes
		}
		if stepTimes == nil {
			stepTimes = make(map[int]int64)
		}
		query := "SELECT idx, step_type, status, metadata FROM steps WHERE step_type = 15 AND metadata IS NOT NULL ORDER BY idx ASC"
		if includeAllSteps {
			query = "SELECT idx, step_type, status, metadata FROM steps WHERE metadata IS NOT NULL ORDER BY idx ASC"
			allStepsLoaded = true
		}
		if srows, err := db.Query(qctx, query); err == nil {
			for _, sr := range srows.Values {
				if len(sr) < 4 {
					continue
				}
				idxVal := toInt(sr[0])
				if _, exists := stepTimes[idxVal]; exists {
					continue
				}
				ps := hud.ParseStepMetadataBlob(idxVal, toInt(sr[1]), toInt(sr[2]), toBytesVal(sr[3]), nil, nil, nil)
				if ps.CreatedAtSeconds != nil && *ps.CreatedAtSeconds >= 946684800 {
					stepTimes[ps.Idx] = int64(*ps.CreatedAtSeconds)
				} else if ps.StartTimeSeconds != nil && *ps.StartTimeSeconds >= 946684800 {
					stepTimes[ps.Idx] = int64(*ps.StartTimeSeconds)
				}
			}
		}
		return stepTimes
	}

	fallbackTs := int64(0)
	if info, err := os.Stat(dbPath); err == nil {
		fallbackTs = info.ModTime().Unix()
	}

	var events []cachedUsageEvent
	for _, r := range grows.Values {
		if len(r) < 2 {
			continue
		}
		genIdx := toInt(r[0])
		blob := toBytesVal(r[1])
		if len(blob) == 0 {
			continue
		}
		g := hud.ParseGenMetadataBlob(blob)
		if !g.HasUsage {
			continue
		}
		totalTok := g.RawInputTokens + g.CachedReadTokens + g.CacheWriteTokens + g.OutputTokens
		if totalTok <= 0 {
			continue
		}

		ts := int64(g.StartedAtSeconds)
		if ts < 946684800 && len(g.StepIndices) > 0 {
			stMap := loadStepTimes(false)
			for _, sIdx := range g.StepIndices {
				if v, ok := stMap[sIdx]; ok && v >= 946684800 {
					ts = v
					break
				}
			}
			if ts < 946684800 {
				stMap = loadStepTimes(true)
				for _, sIdx := range g.StepIndices {
					if v, ok := stMap[sIdx]; ok && v >= 946684800 {
						ts = v
						break
					}
				}
			}
		}
		if ts < 946684800 {
			ts = fallbackTs
		}

		rawModel := g.ResponseModel
		if rawModel == "" {
			rawModel = g.ModelDisplayName
		}
		if rawModel == "" {
			rawModel = g.PlannerModelName
		}
		if rawModel == "" {
			switch g.ModelEnum {
			case 1667:
				rawModel = "gemini-4-carbon"
			case 1668:
				rawModel = "gemini-4-argon"
			case 1669:
				rawModel = "gemini-4-hydrogen"
			}
		}
		effort := extractThinkingEffortFromRaw(g.ModelDisplayName, g.ResponseModel, g.PlannerModelName)
		model := hud.NormalizeModelSlug(rawModel)
		if model == "" {
			model = "unknown"
		}

		var streamDur, ttft float32
		if g.StreamingDurationSeconds != nil && *g.StreamingDurationSeconds > 0 && *g.StreamingDurationSeconds < 36000 {
			streamDur = float32(*g.StreamingDurationSeconds)
		}
		if g.TimeToFirstTokenSeconds != nil && *g.TimeToFirstTokenSeconds >= 0 && *g.TimeToFirstTokenSeconds < 36000 {
			ttft = float32(*g.TimeToFirstTokenSeconds)
		}

		events = append(events, cachedUsageEvent{
			Timestamp:        ts,
			Model:            model,
			ThinkingEffort:   effort,
			InputTokens:      g.RawInputTokens,
			CachedTokens:     g.CachedReadTokens,
			CacheWriteTokens: g.CacheWriteTokens,
			OutputTokens:     g.OutputTokens,
			TotalTokens:      totalTok,
			StreamDur:        streamDur,
			TTFT:             ttft,
			DBFile:           dbFile,
			GenIdx:           genIdx,
			HasGenIdx:        true,
		})
	}
	return events
}

func aggregateSummary(events []cachedUsageEvent, period int, accountFilter string) Summary {
	var out Summary
	now := time.Now()
	loc := now.Location()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).Unix()
	var periodStart int64
	switch period {
	case 0:
		periodStart = dayStart
	case 1:
		periodStart = time.Date(now.Year(), now.Month(), now.Day()-6, 0, 0, 0, 0, loc).Unix()
	case 2:
		periodStart = time.Date(now.Year(), now.Month(), now.Day()-29, 0, 0, 0, 0, loc).Unix()
	default:
		periodStart = 0
	}

	filterLow := strings.ToLower(strings.TrimSpace(accountFilter))
	filterID := ""
	if filterLow != "" && filterLow != "all" {
		cacheMu.Lock()
		filterID = acctIDByEmail[filterLow]
		cacheMu.Unlock()
	}

	todayByModel := map[string]*ModelSummary{}
	periodByModel := map[string]*ModelSummary{}
	periodByEffort := map[string]*ModelSummary{}
	dailyBuckets := map[string]int64{}
	var todayFilteredHourly [24]int64
	var speedOutTok, speedSampleCount int64
	var speedDurSec float64

	for _, ev := range events {
		out.TotalTokens += ev.TotalTokens
		out.TotalUSD += ev.EstimatedUSD
		out.TotalRequests++
		if ev.Timestamp >= dayStart {
			out.TodayTokens += ev.TotalTokens
			out.TodayUSD += ev.EstimatedUSD
			out.TodayRequests++
			hr := time.Unix(ev.Timestamp, 0).In(loc).Hour()
			if hr >= 0 && hr < 24 {
				out.TodayHourly[hr] += ev.TotalTokens
			}
			tm := todayByModel[ev.Model]
			if tm == nil {
				tm = &ModelSummary{Model: ev.Model}
				todayByModel[ev.Model] = tm
			}
			tm.TotalTokens += ev.TotalTokens
			tm.EstimatedUSD += ev.EstimatedUSD
			tm.RequestCount++
		}

		if filterLow != "" && filterLow != "all" {
			matched := strings.EqualFold(ev.AccountEmail, accountFilter) ||
				strings.EqualFold(ev.AccountID, accountFilter) ||
				(filterID != "" && strings.EqualFold(ev.AccountID, filterID))
			if !matched {
				continue
			}
		}

		if ev.Timestamp >= dayStart {
			hr := time.Unix(ev.Timestamp, 0).In(loc).Hour()
			if hr >= 0 && hr < 24 {
				todayFilteredHourly[hr] += ev.TotalTokens
			}
		}

		if ev.Timestamp < periodStart {
			continue
		}

		out.PeriodTokens += ev.TotalTokens
		out.PeriodInput += ev.InputTokens
		out.PeriodCached += ev.CachedTokens
		out.PeriodCacheWrite += ev.CacheWriteTokens
		out.PeriodOutput += ev.OutputTokens
		out.PeriodUSD += ev.EstimatedUSD
		out.PeriodRequests++

		pm := periodByModel[ev.Model]
		if pm == nil {
			pm = &ModelSummary{Model: ev.Model}
			periodByModel[ev.Model] = pm
		}
		pm.TotalTokens += ev.TotalTokens
		pm.EstimatedUSD += ev.EstimatedUSD
		pm.RequestCount++

		eff := ev.ThinkingEffort
		effKey := ev.Model + "|" + eff
		em := periodByEffort[effKey]
		if em == nil {
			em = &ModelSummary{Model: ev.Model, Effort: eff}
			periodByEffort[effKey] = em
		}
		em.TotalTokens += ev.TotalTokens
		em.EstimatedUSD += ev.EstimatedUSD
		em.RequestCount++

		if ev.OutputTokens >= 10 && ev.StreamDur >= 0.1 {
			dur := float64(ev.StreamDur)
			speedOutTok += ev.OutputTokens
			speedDurSec += dur
			speedSampleCount++

			pm.speedOutTok += ev.OutputTokens
			pm.speedDurSec += dur
			pm.SpeedSampleCount++

			em.speedOutTok += ev.OutputTokens
			em.speedDurSec += dur
			em.SpeedSampleCount++
		}

		if period != 0 {
			dayKey := time.Unix(ev.Timestamp, 0).In(loc).Format("01-02")
			dailyBuckets[dayKey] += ev.TotalTokens
		}
		if len(out.RecentEvents) < 80 {
			out.RecentEvents = append(out.RecentEvents, EventRecord{
				Timestamp:        ev.Timestamp,
				Model:            ev.Model,
				Effort:           eff,
				SessionKey:       cleanDBBase(ev.DBFile),
				InputTokens:      ev.InputTokens,
				CachedTokens:     ev.CachedTokens,
				CacheWriteTokens: ev.CacheWriteTokens,
				OutputTokens:     ev.OutputTokens,
				TotalTokens:      ev.TotalTokens,
				EstimatedUSD:     ev.EstimatedUSD,
				StreamDur:        ev.StreamDur,
				TTFT:             ev.TTFT,
			})
		}
	}

	out.TodayModels = sortModels(todayByModel)
	out.Models = sortModels(periodByModel)
	out.EffortModels = sortModels(periodByEffort)
	if out.PeriodRequests > 0 {
		out.AvgTokensPerReq = out.PeriodTokens / out.PeriodRequests
	}
	denom := out.PeriodInput + out.PeriodCacheWrite + out.PeriodCached
	if denom > 0 {
		out.CacheHitRate = float64(out.PeriodCached) * 100 / float64(denom)
	}
	if speedSampleCount > 0 && speedDurSec > 0 {
		out.SpeedSampleCount = speedSampleCount
		out.AvgOutputTPS = float64(int64((float64(speedOutTok)/speedDurSec)*10+0.5)) / 10
	}

	if period == 0 {
		out.Buckets = make([]ChartBucket, 24)
		for h := 0; h < 24; h++ {
			out.Buckets[h] = ChartBucket{Label: fmt.Sprintf("%02d时", h), Tokens: todayFilteredHourly[h]}
		}
	} else {
		days := 7
		if period == 2 {
			days = 30
		} else if period == 3 {
			days = min(30, max(7, len(dailyBuckets)))
		}
		out.Buckets = make([]ChartBucket, 0, days)
		for i := days - 1; i >= 0; i-- {
			d := now.AddDate(0, 0, -i).Format("01-02")
			out.Buckets = append(out.Buckets, ChartBucket{Label: d, Tokens: dailyBuckets[d]})
		}
	}
	return out
}

func refreshAccountLookup() {
	path := filepath.Join(config.StateDir(), "accounts.json")
	st, err := os.Stat(path)
	if err != nil {
		return
	}
	sig := fmt.Sprintf("%d:%d", st.Size(), st.ModTime().UnixNano())
	cacheMu.Lock()
	if acctMapSig == sig {
		cacheMu.Unlock()
		return
	}
	cacheMu.Unlock()

	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var idx struct {
		Accounts []struct {
			ID    string `json:"id"`
			Email string `json:"email"`
		} `json:"accounts"`
	}
	if json.Unmarshal(raw, &idx) != nil {
		return
	}
	byID := make(map[string]string, len(idx.Accounts))
	byEmail := make(map[string]string, len(idx.Accounts))
	for _, a := range idx.Accounts {
		if a.ID != "" && a.Email != "" {
			byID[a.ID] = a.Email
			byEmail[strings.ToLower(a.Email)] = a.ID
		}
	}
	cacheMu.Lock()
	acctMapSig = sig
	acctEmailByID = byID
	acctIDByEmail = byEmail
	cacheMu.Unlock()
}

func refreshObservations() {
	path := filepath.Join(config.StateDir(), "usage-account-observations.json")
	st, err := os.Stat(path)
	if err != nil {
		return
	}
	sig := fmt.Sprintf("%d:%d", st.Size(), st.ModTime().UnixNano())
	cacheMu.Lock()
	if obsSig == sig {
		cacheMu.Unlock()
		return
	}
	cacheMu.Unlock()

	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var f struct {
		Entries []observationEntry `json:"entries"`
	}
	if json.Unmarshal(raw, &f) != nil {
		return
	}
	sort.Slice(f.Entries, func(i, j int) bool {
		return f.Entries[i].At < f.Entries[j].At
	})
	cacheMu.Lock()
	obsSig = sig
	obsTimeline = f.Entries
	cacheMu.Unlock()
}

func lookupObservation(obs []observationEntry, ts int64) (email, id string) {
	for i := len(obs) - 1; i >= 0; i-- {
		if obs[i].At <= ts && obs[i].Email != "" {
			return obs[i].Email, obs[i].ID
		}
	}
	return "", ""
}

func fileStatSig(path string) string {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return ""
	}
	walSize := int64(0)
	walMt := int64(0)
	if ws, err := os.Stat(path + "-wal"); err == nil && ws.Size() > 0 {
		walSize = ws.Size()
		walMt = ws.ModTime().UnixNano()
	}
	return fmt.Sprintf("%d:%d:%d:%d", st.Size(), st.ModTime().UnixNano(), walSize, walMt)
}

func estimateEventCost(model string, tsSec float64, rawInput, cachedRead, cacheWrite, output int64) float64 {
	inR, outR, crR, cwR, ok := hud.LookupPrice(model, tsSec)
	if !ok {
		return 0
	}
	return (float64(rawInput)*inR + float64(cachedRead)*crR + float64(cacheWrite)*cwR + float64(output)*outR) / 1_000_000.0
}

// LoadPricingTable reads embedded and remote-synced model pricing entries from catalog + pricing-feed formats.
func LoadPricingTable() []PriceEntry {
	hud.LoadPricingOverrides(config.StateDir())
	byModel := make(map[string]PriceEntry)

	mergeRaw := func(raw []byte) {
		var cat struct {
			Names  map[string]string `json:"names"`
			Prices map[string]json.RawMessage `json:"prices"`
		}
		if json.Unmarshal(raw, &cat) != nil {
			return
		}
		for name := range cat.Names {
			if inR, outR, crR, _, ok := hud.LookupPrice(name, float64(time.Now().Unix())); ok {
				byModel[name] = PriceEntry{Model: name, InputPerM: inR, OutputPerM: outR, CacheReadM: crR}
			}
		}
		for modelName := range cat.Prices {
			if inR, outR, crR, _, ok := hud.LookupPrice(modelName, float64(time.Now().Unix())); ok {
				byModel[modelName] = PriceEntry{Model: modelName, InputPerM: inR, OutputPerM: outR, CacheReadM: crR}
			}
		}
	}

	if b, err := resources.ReadFile("assets/model-catalog.json"); err == nil {
		mergeRaw(b)
	}
	if b, err := resources.ReadFile("assets/pricing-feed.json"); err == nil {
		mergeRaw(b)
	}
	if b, err := os.ReadFile(filepath.Join(config.StateDir(), "remote_pricing.json")); err == nil {
		mergeRaw(b)
	}

	out := make([]PriceEntry, 0, len(byModel))
	for _, entry := range byModel {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out
}

// CheckRemotePricing fetches the latest public pricing feed from upstream GitHub.
func CheckRemotePricing(ctx context.Context) (string, error) {
	urls := []string{
		"https://raw.githubusercontent.com/KAIKAIKAISER/gravitybox/main/assets/pricing-feed.json",
		"https://raw.githubusercontent.com/Enzoo404/gravitybox/main/assets/pricing-feed.json",
	}
	var lastErr error
	for _, u := range urls {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, u, nil)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		raw, rErr := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
		_ = resp.Body.Close()
		cancel()
		if resp.StatusCode != http.StatusOK || rErr != nil {
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			continue
		}
		var check map[string]any
		if json.Unmarshal(raw, &check) != nil {
			lastErr = fmt.Errorf("定价文件格式无效")
			continue
		}
		if err := os.MkdirAll(config.StateDir(), 0o700); err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(config.StateDir(), "remote_pricing.json"), raw, 0o600); err != nil {
			return "", err
		}
		hud.LoadPricingOverrides(config.StateDir())
		return "已同步最新模型价格基准", nil
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", fmt.Errorf("同步价格失败")
}

// ExportJSON writes the filtered usage summary to %APPDATA%\GravityBox\reports\ and returns the file path.
func ExportJSON(s Summary) (string, error) {
	dir := filepath.Join(config.StateDir(), "reports")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, fmt.Sprintf("usage-export-%s.json", time.Now().Format("20060102-150405")))
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return "", err
	}
	return path, os.WriteFile(path, data, 0o600)
}

func sortModels(m map[string]*ModelSummary) []ModelSummary {
	res := make([]ModelSummary, 0, len(m))
	for _, v := range m {
		item := *v
		if item.SpeedSampleCount > 0 && item.speedDurSec > 0 {
			item.AvgOutputTPS = float64(int64((float64(item.speedOutTok)/item.speedDurSec)*10+0.5)) / 10
		}
		res = append(res, item)
	}
	sort.Slice(res, func(i, j int) bool {
		return res[i].TotalTokens > res[j].TotalTokens
	})
	return res
}

var effortRe = regexp.MustCompile(`(?i)(?:^|[\s(\-_/])(extra[\s_-]*high|xhigh|high|medium|low)(?:$|[\s)\-_])`)

func normalizeThinkingEffortLabel(raw string) string {
	low := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case low == "":
		return ""
	case strings.Contains(low, "extra") || strings.Contains(low, "xhigh"):
		return "Extra High"
	case low == "high" || strings.HasSuffix(low, "-high"):
		return "High"
	case low == "medium" || strings.HasSuffix(low, "-medium"):
		return "Medium"
	case low == "low" || strings.HasSuffix(low, "-low"):
		return "Low"
	}
	return ""
}

func extractThinkingEffortFromRaw(candidates ...string) string {
	for _, c := range candidates {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if norm := normalizeThinkingEffortLabel(c); norm != "" {
			return norm
		}
		if m := effortRe.FindStringSubmatch(c); len(m) >= 2 {
			if norm := normalizeThinkingEffortLabel(m[1]); norm != "" {
				return norm
			}
		}
	}
	return ""
}

// ExportCSV writes all filtered usage events for the selected period/account to %APPDATA%\GravityBox\reports\ as UTF-8 BOM CSV.
func ExportCSV(ctx context.Context, period int, accountFilter string) (string, int, error) {
	return ExportCSVWithOptions(ctx, period, accountFilter, false)
}

// ExportCSVWithOptions writes filtered usage events to CSV with formula-injection neutralization and optional email redaction.
func ExportCSVWithOptions(ctx context.Context, period int, accountFilter string, redactEmails bool) (string, int, error) {
	hud.LoadPricingOverrides(config.StateDir())
	refreshAccountLookup()
	refreshObservations()

	allEvents := loadMergedEvents(ctx)
	filtered := filterEventsByPeriodAndAccount(allEvents, period, accountFilter)
	dir := filepath.Join(config.StateDir(), "reports")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, err
	}
	path := filepath.Join(dir, fmt.Sprintf("usage-events-%s.csv", time.Now().Format("20060102-150405")))

	var buf bytes.Buffer
	buf.Write([]byte{0xEF, 0xBB, 0xBF}) // UTF-8 BOM for Excel compatibility
	w := csv.NewWriter(&buf)
	_ = w.Write([]string{
		"时间戳", "时间", "账号", "模型", "思考档位",
		"输入Tokens", "缓存读取Tokens", "缓存写入Tokens", "输出Tokens", "总Tokens",
		"估算花费(USD)", "输出速度(tok/s)", "TTFT(s)", "会话来源",
	})
	for _, ev := range filtered {
		tsStr := ""
		if ev.Timestamp > 0 {
			tsStr = time.Unix(ev.Timestamp, 0).Local().Format("2006-01-02 15:04:05")
		}
		tpsStr := ""
		if ev.OutputTokens >= 10 && ev.StreamDur >= 0.1 {
			tpsStr = fmt.Sprintf("%.1f", float64(ev.OutputTokens)/float64(ev.StreamDur))
		}
		ttftStr := ""
		if ev.TTFT > 0 {
			ttftStr = fmt.Sprintf("%.2f", ev.TTFT)
		}
		acctCell := ev.AccountEmail
		if redactEmails && acctCell != "" {
			acctCell = redactEmailForCSV(acctCell)
		}
		_ = w.Write([]string{
			strconv.FormatInt(ev.Timestamp, 10),
			sanitizeCSVCell(tsStr),
			sanitizeCSVCell(acctCell),
			sanitizeCSVCell(ev.Model),
			sanitizeCSVCell(ev.ThinkingEffort),
			strconv.FormatInt(ev.InputTokens, 10),
			strconv.FormatInt(ev.CachedTokens, 10),
			strconv.FormatInt(ev.CacheWriteTokens, 10),
			strconv.FormatInt(ev.OutputTokens, 10),
			strconv.FormatInt(ev.TotalTokens, 10),
			fmt.Sprintf("%.6f", ev.EstimatedUSD),
			tpsStr,
			ttftStr,
			sanitizeCSVCell(ev.DBFile),
		})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return "", 0, err
	}
	return path, len(filtered), os.WriteFile(path, buf.Bytes(), 0o600)
}

func sanitizeCSVCell(s string) string {
	if s == "" {
		return ""
	}
	trimmed := strings.TrimLeft(s, " ")
	if strings.ContainsRune("=+-@\t\r", rune(s[0])) || (trimmed != "" && strings.ContainsRune("=+-@", rune(trimmed[0]))) {
		return "'" + s
	}
	return s
}

func redactEmailForCSV(email string) string {
	email = strings.TrimSpace(email)
	if email == "" {
		return ""
	}
	parts := strings.SplitN(email, "@", 2)
	r := []rune(parts[0])
	maskedLocal := "***"
	if len(r) > 0 {
		maskedLocal = string(r[:1]) + "***"
	}
	if len(parts) < 2 || parts[1] == "" {
		return maskedLocal
	}
	dom := []rune(parts[1])
	if len(dom) <= 2 {
		return maskedLocal + "@***"
	}
	return maskedLocal + "@" + string(dom[:1]) + "***"
}

func toNullableInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	default:
		return 0, false
	}
}

func toNullableFloat64(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	default:
		return 0, false
	}
}

func filterEventsByPeriodAndAccount(events []cachedUsageEvent, period int, accountFilter string) []cachedUsageEvent {
	now := time.Now()
	loc := now.Location()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).Unix()
	var periodStart int64
	switch period {
	case 0:
		periodStart = dayStart
	case 1:
		periodStart = time.Date(now.Year(), now.Month(), now.Day()-6, 0, 0, 0, 0, loc).Unix()
	case 2:
		periodStart = time.Date(now.Year(), now.Month(), now.Day()-29, 0, 0, 0, 0, loc).Unix()
	default:
		periodStart = 0
	}
	filterLow := strings.ToLower(strings.TrimSpace(accountFilter))
	filterID := ""
	if filterLow != "" && filterLow != "all" {
		cacheMu.Lock()
		filterID = acctIDByEmail[filterLow]
		cacheMu.Unlock()
	}

	out := make([]cachedUsageEvent, 0, len(events))
	for _, ev := range events {
		if ev.Timestamp < periodStart {
			continue
		}
		if filterLow != "" && filterLow != "all" {
			matched := strings.EqualFold(ev.AccountEmail, accountFilter) ||
				strings.EqualFold(ev.AccountID, accountFilter) ||
				(filterID != "" && strings.EqualFold(ev.AccountID, filterID))
			if !matched {
				continue
			}
		}
		out = append(out, ev)
	}
	return out
}

func toInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	default:
		return 0
	}
}

func toInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	default:
		return 0
	}
}

func toFloat64(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	default:
		return -1
	}
}

func toBytesVal(v any) []byte {
	switch b := v.(type) {
	case []byte:
		return b
	case string:
		return []byte(b)
	default:
		return nil
	}
}

// FormatTokens formats token counts into K/M/B strings matching upstream.
func FormatTokens(v int64) string {
	switch {
	case v >= 1_000_000_000:
		return fmt.Sprintf("%.1fB", float64(v)/1e9)
	case v >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(v)/1e6)
	case v >= 1_000:
		return fmt.Sprintf("%.1fK", float64(v)/1e3)
	default:
		return fmt.Sprintf("%d", v)
	}
}

// FormatUSD formats USD estimate cleanly.
func FormatUSD(v float64) string {
	if v <= 0 {
		return "$0.00"
	}
	if v < 0.01 {
		return fmt.Sprintf("$%.4f", v)
	}
	return fmt.Sprintf("$%.2f", v)
}
