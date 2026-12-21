package accounts

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gravitybox-mygo/internal/config"
)

const (
	backupSchemaVersion        = "gravitybox.accounts.backup"
	maxExternalImportFileBytes = 2 * 1024 * 1024
	maxGravityBoxBackupBytes   = 16 * 1024 * 1024
)

// LocalScanResult summarizes local third-party account auto-discovery and JSON import outcomes.
type LocalScanResult struct {
	Found         bool
	SearchedPaths []string
	ResolvedPaths []string
	DisplayPaths  []string
	Imported      int
	Updated       int
	Skipped       int
	Accounts      []string
}

type backupTokenPayload struct {
	AccessToken     string `json:"access_token"`
	RefreshToken    string `json:"refresh_token"`
	TokenType       string `json:"token_type"`
	ExpiresIn       int64  `json:"expires_in"`
	ExpiryTimestamp int64  `json:"expiry_timestamp"`
	Email           string `json:"email"`
	ProjectID       string `json:"project_id,omitempty"`
	IDToken         string `json:"id_token,omitempty"`
	Unified         bool   `json:"unified,omitempty"`
}

type backupAccountPayload struct {
	Email           string             `json:"email"`
	Name            string             `json:"name,omitempty"`
	ProtectedModels []string           `json:"protected_models,omitempty"`
	CreatedAt       int64              `json:"created_at,omitempty"`
	LastUsed        int64              `json:"last_used,omitempty"`
	Token           backupTokenPayload `json:"token"`
}

type gravityBoxBackupFile struct {
	Schema     string                 `json:"schema"`
	Version    string                 `json:"version"`
	ExportedAt string                 `json:"exportedAt"`
	Accounts   []backupAccountPayload `json:"accounts"`
}

// ResolveKnownLocalAccountPaths probes known local tool paths (Antigravity Cockpit, OpenCode) without following symlinks.
func ResolveKnownLocalAccountPaths(customPaths ...string) (resolvedPaths, displayPaths, searchedPaths []string) {
	var candidates []string
	for _, p := range customPaths {
		p = strings.TrimSpace(p)
		if p != "" {
			if abs, err := filepath.Abs(p); err == nil {
				candidates = append(candidates, abs)
			}
		}
	}
	if len(candidates) == 0 {
		home, _ := os.UserHomeDir()
		if home != "" {
			candidates = append(candidates, filepath.Join(home, ".antigravity_cockpit", "accounts"))
		}
		if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
			candidates = append(candidates, filepath.Join(appData, "opencode", "antigravity-accounts.json"))
		}
		if home != "" {
			candidates = append(candidates, filepath.Join(home, ".config", "opencode", "antigravity-accounts.json"))
		}
	}

	seenSearch := make(map[string]bool)
	seenResolved := make(map[string]bool)
	for _, cand := range candidates {
		if seenSearch[cand] {
			continue
		}
		seenSearch[cand] = true
		searchedPaths = append(searchedPaths, cand)

		st, err := os.Lstat(cand)
		if err != nil || st.Mode()&os.ModeSymlink != 0 {
			continue
		}
		target := cand
		if st.IsDir() {
			nested := filepath.Join(cand, "accounts")
			if nst, err := os.Lstat(nested); err == nil && nst.Mode()&os.ModeSymlink == 0 && nst.IsDir() {
				target = nested
			}
		} else if st.Mode().IsRegular() && strings.EqualFold(filepath.Base(cand), "accounts.json") {
			sibling := filepath.Join(filepath.Dir(cand), "accounts")
			if sst, err := os.Lstat(sibling); err == nil && sst.Mode()&os.ModeSymlink == 0 && sst.IsDir() && isIndexOnlyFile(cand) {
				target = sibling
			}
		} else if !st.Mode().IsRegular() {
			continue
		}

		if !seenResolved[target] {
			seenResolved[target] = true
			resolvedPaths = append(resolvedPaths, target)
			displayPaths = append(displayPaths, formatDisplayLocalPath(target))
		}
	}
	return resolvedPaths, displayPaths, searchedPaths
}

// ScanAndImportLocalThirdPartyAccounts scans local Cockpit/OpenCode JSON paths (or explicit customPaths) and imports credentials.
func ScanAndImportLocalThirdPartyAccounts(dryRun bool, customPaths ...string) (LocalScanResult, error) {
	resolved, display, searched := ResolveKnownLocalAccountPaths(customPaths...)
	res := LocalScanResult{
		SearchedPaths: searched,
		ResolvedPaths: resolved,
		DisplayPaths:  display,
	}
	files := collectScanCandidateFiles(resolved)
	res.Found = len(files) > 0
	if dryRun || len(files) == 0 {
		return res, nil
	}
	imported, updated, skipped, emails, err := ImportAccountsFromJSONPaths(files)
	res.Imported = imported
	res.Updated = updated
	res.Skipped = skipped
	res.Accounts = emails
	return res, err
}

// ImportAccountsFromJSONPaths imports account records from one or more JSON files or directories safely by email deduplication.
func ImportAccountsFromJSONPaths(paths []string) (imported, updated, skipped int, touchedEmails []string, err error) {
	files := collectScanCandidateFiles(paths)
	if len(files) == 0 {
		return 0, 0, 0, nil, errors.New("未找到可导入的账号 JSON 文件")
	}

	var rawItems []map[string]any
	for _, fpath := range files {
		st, lErr := os.Lstat(fpath)
		if lErr != nil || !st.Mode().IsRegular() || st.Mode()&os.ModeSymlink != 0 {
			skipped++
			continue
		}
		if st.Size() > maxGravityBoxBackupBytes {
			skipped++
			continue
		}
		raw, rErr := os.ReadFile(fpath)
		if rErr != nil {
			skipped++
			continue
		}
		var parsed any
		if json.Unmarshal(stripUTF8BOM(raw), &parsed) != nil {
			skipped++
			continue
		}
		isBackup := isGravityBoxBackup(parsed)
		if !isBackup && st.Size() > maxExternalImportFileBytes {
			skipped++
			continue
		}
		items, indexOnly := extractImportCandidates(parsed)
		if indexOnly || len(items) == 0 {
			skipped++
			continue
		}
		rawItems = append(rawItems, items...)
	}

	curID, list, err := ListSaved()
	if err != nil {
		return 0, 0, skipped, nil, err
	}
	byEmail := make(map[string]int, len(list))
	for i, acc := range list {
		byEmail[strings.ToLower(strings.TrimSpace(acc.Email))] = i
	}

	now := time.Now().Unix()
	touchedSet := make(map[string]bool)
	for _, item := range rawItems {
		rec, ok := parseImportCandidate(item)
		if !ok {
			skipped++
			continue
		}
		emailLow := strings.ToLower(rec.email)
		idx, exists := byEmail[emailLow]
		var accID string
		var accName string
		if exists {
			accID = list[idx].ID
			accName = list[idx].Name
			if accName == "" && rec.name != "" {
				accName = rec.name
				list[idx].Name = accName
			}
			if rec.unified {
				list[idx].Unified = true
			}
			updated++
		} else {
			accID = newAccountUUID()
			accName = rec.name
			if accName == "" {
				accName = rec.email
			}
			list = append(list, SavedAccount{
				ID:        accID,
				Email:     rec.email,
				Name:      accName,
				UpdatedAt: now,
				Unified:   rec.unified,
			})
			byEmail[emailLow] = len(list) - 1
			imported++
		}
		if err := persistImportedCredentials(accID, accName, rec, now); err != nil {
			skipped++
			continue
		}
		if !touchedSet[rec.email] {
			touchedSet[rec.email] = true
			touchedEmails = append(touchedEmails, rec.email)
		}
	}

	if len(touchedEmails) > 0 {
		if err := saveIndex(curID, list); err != nil {
			return imported, updated, skipped, touchedEmails, err
		}
	}
	return imported, updated, skipped, touchedEmails, nil
}

// ExportAccountsBackup writes selected (or all if selectedKeys empty) saved accounts with refresh tokens to a backup JSON file.
func ExportAccountsBackup(targetPath string, selectedKeys []string) (string, int, error) {
	curID, list, err := ListSaved()
	_ = curID
	if err != nil {
		return "", 0, err
	}

	var wanted map[string]bool
	if len(selectedKeys) > 0 {
		wanted = make(map[string]bool, len(selectedKeys))
		for _, k := range selectedKeys {
			k = strings.ToLower(strings.TrimSpace(k))
			if k != "" {
				wanted[k] = true
			}
		}
	}

	var exported []backupAccountPayload
	foundKeys := make(map[string]bool)
	for _, acc := range list {
		idLow := strings.ToLower(strings.TrimSpace(acc.ID))
		emLow := strings.ToLower(strings.TrimSpace(acc.Email))
		if wanted != nil && !wanted[idLow] && !wanted[emLow] {
			continue
		}
		tok, ok := readExportableToken(acc.ID, acc.Email)
		if !ok || strings.TrimSpace(tok.RefreshToken) == "" {
			continue
		}
		if acc.Unified {
			tok.Unified = true
		}
		if wanted != nil {
			if wanted[idLow] {
				foundKeys[idLow] = true
			}
			if wanted[emLow] {
				foundKeys[emLow] = true
			}
		}
		exported = append(exported, backupAccountPayload{
			Email:     acc.Email,
			Name:      acc.Name,
			CreatedAt: acc.UpdatedAt,
			LastUsed:  acc.LastUsed,
			Token:     tok,
		})
	}

	if wanted != nil {
		for k := range wanted {
			if !foundKeys[k] {
				return "", 0, fmt.Errorf("所选账号缺少可导出的刷新凭据或不存在: %s", k)
			}
		}
	}
	if len(exported) == 0 {
		return "", 0, errors.New("没有包含刷新凭据的可导出账号，请先在目标账号登录时点击「保存当前登录账号」")
	}

	outPath := strings.TrimSpace(targetPath)
	if outPath == "" {
		backupDir := filepath.Join(config.StateDir(), "backups")
		if err := os.MkdirAll(backupDir, 0o700); err != nil {
			return "", 0, err
		}
		outPath = filepath.Join(backupDir, fmt.Sprintf("gravitybox-accounts-%s.json", time.Now().Format("20060102-150405")))
	} else {
		if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
			return "", 0, err
		}
	}

	payload := gravityBoxBackupFile{
		Schema:     backupSchemaVersion,
		Version:    "1.0",
		ExportedAt: time.Now().UTC().Format(time.RFC3339),
		Accounts:   exported,
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", 0, err
	}
	tmp := outPath + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return "", 0, err
	}
	if err := os.Rename(tmp, outPath); err != nil {
		return "", 0, err
	}
	return outPath, len(exported), nil
}

type parsedImportRecord struct {
	email        string
	name         string
	accessToken  string
	refreshToken string
	tokenType    string
	expiresIn    int64
	expiryTS     int64
	projectID    string
	idToken      string
	unified      bool
}

func collectScanCandidateFiles(inputPaths []string) []string {
	seen := make(map[string]bool)
	var files []string
	for _, raw := range inputPaths {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		st, err := os.Lstat(raw)
		if err != nil || st.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if st.IsDir() {
			entries, err := os.ReadDir(raw)
			if err != nil {
				continue
			}
			var names []string
			for _, ent := range entries {
				name := ent.Name()
				low := strings.ToLower(name)
				if ent.IsDir() || !strings.HasSuffix(low, ".json") ||
					low == "accounts.json" || low == "accounts-deleted.json" || low == "auto_switch.json" {
					continue
				}
				names = append(names, name)
			}
			sort.Strings(names)
			for _, n := range names {
				child := filepath.Join(raw, n)
				if !seen[child] {
					seen[child] = true
					files = append(files, child)
				}
			}
		} else if st.Mode().IsRegular() && !seen[raw] {
			seen[raw] = true
			files = append(files, raw)
		}
	}
	return files
}

func extractImportCandidates(parsed any) (items []map[string]any, isIndexOnly bool) {
	switch v := parsed.(type) {
	case []any:
		for _, el := range v {
			if m, ok := el.(map[string]any); ok {
				items = append(items, m)
			}
		}
		return items, false
	case map[string]any:
		if arr, ok := v["accounts"].([]any); ok {
			hasCred := false
			for _, el := range arr {
				m, ok := el.(map[string]any)
				if !ok {
					continue
				}
				if hasRefreshTokenInMap(m) {
					hasCred = true
				}
				items = append(items, m)
			}
			if len(items) > 0 && !hasCred {
				if _, hasCur := v["current_account_id"]; hasCur || fmt.Sprint(v["version"]) == "2.0" {
					return nil, true
				}
			}
			return items, false
		}
		return []map[string]any{v}, false
	}
	return nil, false
}

func hasRefreshTokenInMap(m map[string]any) bool {
	if strField(m, "refresh_token", "refreshToken") != "" {
		return true
	}
	if tok, ok := m["token"].(map[string]any); ok {
		return strField(tok, "refresh_token", "refreshToken") != ""
	}
	return false
}

func isIndexOnlyFile(path string) bool {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var parsed any
	if json.Unmarshal(stripUTF8BOM(raw), &parsed) != nil {
		return false
	}
	_, idxOnly := extractImportCandidates(parsed)
	return idxOnly
}

func isGravityBoxBackup(parsed any) bool {
	m, ok := parsed.(map[string]any)
	if !ok {
		return false
	}
	if s, _ := m["schema"].(string); s != backupSchemaVersion {
		return false
	}
	_, hasArr := m["accounts"].([]any)
	return hasArr
}

func parseImportCandidate(m map[string]any) (parsedImportRecord, bool) {
	tokMap, _ := m["token"].(map[string]any)
	email := strField(m, "email", "id_token_email")
	if email == "" && tokMap != nil {
		email = strField(tokMap, "email")
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" || !strings.Contains(email, "@") || strings.ContainsAny(email, " \t\r\n") || strings.HasSuffix(email, "@antigravity.user") {
		return parsedImportRecord{}, false
	}

	refresh := strField(m, "refresh_token", "refreshToken")
	if refresh == "" && tokMap != nil {
		refresh = strField(tokMap, "refresh_token", "refreshToken")
	}
	refresh = strings.TrimSpace(refresh)
	if refresh == "" || strings.ContainsAny(refresh, "\r\n\x00") {
		return parsedImportRecord{}, false
	}

	access := strField(m, "access_token", "accessToken")
	if access == "" && tokMap != nil {
		access = strField(tokMap, "access_token", "accessToken")
	}
	if access == "" {
		access = "pending_refresh"
	}

	tokenType := strField(m, "token_type", "tokenType")
	if tokenType == "" && tokMap != nil {
		tokenType = strField(tokMap, "token_type", "tokenType")
	}
	if tokenType == "" {
		tokenType = "Bearer"
	}

	expiresIn := intField(m, "expires_in", "expiresIn")
	if expiresIn == 0 && tokMap != nil {
		expiresIn = intField(tokMap, "expires_in", "expiresIn")
	}
	expiryTS := intField(m, "expiry_timestamp", "expiryTimestamp")
	if expiryTS == 0 && tokMap != nil {
		expiryTS = intField(tokMap, "expiry_timestamp", "expiryTimestamp")
	}
	if expiryTS == 0 {
		expStr := strField(m, "expiry")
		if expStr == "" && tokMap != nil {
			expStr = strField(tokMap, "expiry")
		}
		if t, err := time.Parse(time.RFC3339, expStr); err == nil {
			expiryTS = t.Unix()
		}
	}

	name := strField(m, "name", "custom_label", "customLabel")
	projectID := strField(m, "project_id", "projectId")
	if projectID == "" && tokMap != nil {
		projectID = strField(tokMap, "project_id", "projectId")
	}
	idToken := strField(m, "id_token", "idToken")
	if idToken == "" && tokMap != nil {
		idToken = strField(tokMap, "id_token", "idToken")
	}

	unified, _ := m["unified"].(bool)
	if !unified && tokMap != nil {
		unified, _ = tokMap["unified"].(bool)
	}

	return parsedImportRecord{
		email:        email,
		name:         name,
		accessToken:  access,
		refreshToken: refresh,
		tokenType:    tokenType,
		expiresIn:    expiresIn,
		expiryTS:     expiryTS,
		projectID:    projectID,
		idToken:      idToken,
		unified:      unified,
	}, true
}

func persistImportedCredentials(id, name string, rec parsedImportRecord, now int64) error {
	expiryTS := rec.expiryTS
	if expiryTS == 0 {
		if rec.expiresIn > 0 {
			expiryTS = now + rec.expiresIn
		} else if rec.accessToken != "pending_refresh" {
			expiryTS = now + 3600
		}
	}
	expiryISO := ""
	if expiryTS > 0 {
		expiryISO = time.Unix(expiryTS, 0).UTC().Format(time.RFC3339)
	}
	stored := storedTokenRecord{
		Token: &storedOAuthToken{
			AccessToken:  rec.accessToken,
			TokenType:    rec.tokenType,
			RefreshToken: rec.refreshToken,
			Expiry:       expiryISO,
			ExpiresIn:    rec.expiresIn,
		},
		AuthMethod:   "consumer",
		IDTokenEmail: rec.email,
	}
	if b, err := json.Marshal(stored); err == nil {
		if err := credWriteFn(credServiceAuth2, rec.email, string(b)); err != nil {
			return err
		}
	}

	dir := filepath.Join(config.StateDir(), "accounts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	detailPath := filepath.Join(dir, id+".json")
	existing := make(map[string]any)
	if oldRaw, err := os.ReadFile(detailPath); err == nil {
		_ = json.Unmarshal(oldRaw, &existing)
	}
	existing["id"] = id
	existing["email"] = rec.email
	existing["name"] = name
	existing["unified"] = rec.unified
	existing["token"] = backupTokenPayload{
		AccessToken:     rec.accessToken,
		RefreshToken:    rec.refreshToken,
		TokenType:       rec.tokenType,
		ExpiresIn:       rec.expiresIn,
		ExpiryTimestamp: expiryTS,
		Email:           rec.email,
		ProjectID:       rec.projectID,
		IDToken:         rec.idToken,
		Unified:         rec.unified,
	}
	raw, err := json.MarshalIndent(existing, "", "  ")
	if err != nil {
		return err
	}
	tmp := detailPath + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, detailPath)
}

func readExportableToken(id, email string) (backupTokenPayload, bool) {
	if raw, ok, err := credReadFn(credServiceAuth2, email); err == nil && ok && strings.TrimSpace(raw) != "" {
		var st storedTokenRecord
		if json.Unmarshal([]byte(raw), &st) == nil && st.Token != nil && st.Token.RefreshToken != "" {
			var expTS int64
			if t, err := time.Parse(time.RFC3339, strings.TrimSpace(st.Token.Expiry)); err == nil {
				expTS = t.Unix()
			}
			tt := st.Token.TokenType
			if tt == "" {
				tt = "Bearer"
			}
			em := st.IDTokenEmail
			if em == "" {
				em = email
			}
			return backupTokenPayload{
				AccessToken:     st.Token.AccessToken,
				RefreshToken:    st.Token.RefreshToken,
				TokenType:       tt,
				ExpiresIn:       st.Token.ExpiresIn,
				ExpiryTimestamp: expTS,
				Email:           em,
			}, true
		}
	}

	for _, key := range []string{id, email} {
		if key == "" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(config.StateDir(), "accounts", key+".json"))
		if err != nil {
			continue
		}
		var detail struct {
			Token *backupTokenPayload `json:"token"`
		}
		if json.Unmarshal(raw, &detail) == nil && detail.Token != nil && detail.Token.RefreshToken != "" {
			if detail.Token.TokenType == "" {
				detail.Token.TokenType = "Bearer"
			}
			if detail.Token.Email == "" {
				detail.Token.Email = email
			}
			return *detail.Token, true
		}
	}
	return backupTokenPayload{}, false
}

func formatDisplayLocalPath(fullPath string) string {
	norm := strings.ReplaceAll(fullPath, "\\", "/")
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		normHome := strings.TrimRight(strings.ReplaceAll(home, "\\", "/"), "/")
		if strings.HasPrefix(strings.ToLower(norm), strings.ToLower(normHome)+"/") {
			return "~" + norm[len(normHome):]
		}
	}
	return norm
}

func strField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok {
			s = strings.TrimSpace(s)
			if s != "" {
				return s
			}
		}
	}
	return ""
}

func intField(m map[string]any, keys ...string) int64 {
	for _, k := range keys {
		if v, ok := m[k].(float64); ok && v > 0 {
			return int64(v)
		}
	}
	return 0
}

func stripUTF8BOM(b []byte) []byte {
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		return b[3:]
	}
	return b
}

func newAccountUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		b[6] = (b[6] & 0x0f) | 0x40
		b[8] = (b[8] & 0x3f) | 0x80
		return fmt.Sprintf("%s-%s-%s-%s-%s",
			hex.EncodeToString(b[0:4]),
			hex.EncodeToString(b[4:6]),
			hex.EncodeToString(b[6:8]),
			hex.EncodeToString(b[8:10]),
			hex.EncodeToString(b[10:16]),
		)
	}
	return fmt.Sprintf("acct-%d", time.Now().UnixNano())
}
