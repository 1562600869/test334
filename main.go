package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	adminKey         = "admin-secret-key-2024"
	defaultQuota     = 10 * 1024 * 1024
	defaultRateLimit = 100
	rateLimitWindow  = time.Minute
	tenantsFile      = "./data/tenants.json"
	logsDir          = "./logs"
	dataDir          = "./data"
	stateDir         = "./state"
)

var (
	tenantIDRegex = regexp.MustCompile(`^[a-zA-Z0-9-]{1,64}$`)
)

type Tenant struct {
	ID         string    `json:"id"`
	APIKey     string    `json:"apiKey"`
	Name       string    `json:"name"`
	CreatedAt  time.Time `json:"createdAt"`
	Disabled   bool      `json:"disabled"`
	Deleted    bool      `json:"deleted"`
	Quota      int64     `json:"quota"`
	RateLimit  int       `json:"rateLimit"`
	UsedBytes  int64     `json:"usedBytes"`
	quotaMu    sync.Mutex
}

type TenantStats struct {
	TenantID       string    `json:"tenantId"`
	TenantName     string    `json:"tenantName"`
	StorageUsed    int64     `json:"storageUsed"`
	StorageQuota   int64     `json:"storageQuota"`
	RequestCount   int64     `json:"requestCount"`
	LastActiveTime time.Time `json:"lastActiveTime"`
	Disabled       bool      `json:"disabled"`
}

type TokenBucket struct {
	capacity     int
	tokens       int
	lastRefill   time.Time
	refillRate   time.Duration
	mu           sync.Mutex
	tenantID     string
}

type RateLimitState struct {
	LastRefill time.Time `json:"lastRefill"`
}

type RateLimiter struct {
	buckets map[string]*TokenBucket
	mu      sync.RWMutex
}

type AuditLog struct {
	Timestamp time.Time `json:"timestamp"`
	TenantID  string    `json:"tenantId"`
	Action    string    `json:"action"`
	Path      string    `json:"path"`
	Method    string    `json:"method"`
	IP        string    `json:"ip"`
	Success   bool      `json:"success"`
}

type contextKey struct{}

type QuotaReservation struct {
	tenantID string
	size     int64
	applied  bool
}

var (
	tenantContextKey = contextKey{}
	tenants          = make(map[string]*Tenant)
	tenantsByKey     = make(map[string]*Tenant)
	tenantsMu        sync.RWMutex
	rateLimiter      = NewRateLimiter()
	requestStats     = make(map[string]*requestStat)
	statsMu          sync.RWMutex
)

type requestStat struct {
	count      int64
	lastActive time.Time
	mu         sync.Mutex
}

func main() {
	if err := initDirectories(); err != nil {
		log.Fatalf("Failed to initialize directories: %v", err)
	}

	if err := loadTenants(); err != nil {
		log.Printf("Warning: Failed to load tenants: %v", err)
	}

	if err := restoreRateLimitStates(); err != nil {
		log.Printf("Warning: Failed to restore rate limit states: %v", err)
	}

	mux := http.NewServeMux()

	mux.HandleFunc("/tenants", handleTenants)
	mux.HandleFunc("/tenants/", handleTenantByID)
	mux.HandleFunc("/admin/tenants/stats", handleAdminStats)

	mux.HandleFunc("/api/", withAuth(withRateLimit(withAudit(handleAPI))))

	log.Println("Multi-tenant SaaS framework starting on :8080...")
	log.Println("Admin Key:", adminKey)
	log.Fatal(http.ListenAndServe(":8080", mux))
}

func initDirectories() error {
	dirs := []string{dataDir, logsDir, stateDir}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	return nil
}

func isValidTenantID(id string) bool {
	return tenantIDRegex.MatchString(id)
}

func generateID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return "t" + hex.EncodeToString(b)[:8]
}

func generateAPIKey() string {
	b := make([]byte, 32)
	rand.Read(b)
	return "sk_" + hex.EncodeToString(b)
}

func loadTenants() error {
	tenantsMu.Lock()
	defer tenantsMu.Unlock()

	file, err := os.ReadFile(tenantsFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	var tenantList []*Tenant
	if err := json.Unmarshal(file, &tenantList); err != nil {
		return err
	}

	tenants = make(map[string]*Tenant)
	tenantsByKey = make(map[string]*Tenant)
	for _, t := range tenantList {
		tenants[t.ID] = t
		tenantsByKey[t.APIKey] = t
	}

	return nil
}

func saveTenants() error {
	tenantsMu.RLock()
	defer tenantsMu.RUnlock()

	tenantList := make([]*Tenant, 0, len(tenants))
	for _, t := range tenants {
		tenantList = append(tenantList, t)
	}

	data, err := json.MarshalIndent(tenantList, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(tenantsFile, data, 0644)
}

func handleTenants(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if req.Name == "" {
		http.Error(w, "Name is required", http.StatusBadRequest)
		return
	}

	tenant := &Tenant{
		ID:        generateID(),
		APIKey:    generateAPIKey(),
		Name:      req.Name,
		CreatedAt: time.Now(),
		Disabled:  false,
		Deleted:   false,
		Quota:     defaultQuota,
		RateLimit: defaultRateLimit,
		UsedBytes: 0,
	}

	if !isValidTenantID(tenant.ID) {
		http.Error(w, "Generated invalid tenant ID", http.StatusInternalServerError)
		return
	}

	tenantsMu.Lock()
	tenants[tenant.ID] = tenant
	tenantsByKey[tenant.APIKey] = tenant
	tenantsMu.Unlock()

	tenantDir := filepath.Join(dataDir, tenant.ID)
	if err := os.MkdirAll(tenantDir, 0755); err != nil {
		http.Error(w, "Failed to create tenant directory", http.StatusInternalServerError)
		return
	}

	if err := saveTenants(); err != nil {
		http.Error(w, "Failed to save tenant", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(tenant)
}

func handleTenantByID(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/tenants/")
	id := strings.Split(path, "/")[0]
	if id == "" {
		http.Error(w, "Tenant ID is required", http.StatusBadRequest)
		return
	}

	if !isValidTenantID(id) {
		http.Error(w, "Invalid tenant ID format", http.StatusBadRequest)
		return
	}

	tenantsMu.RLock()
	tenant, exists := tenants[id]
	tenantsMu.RUnlock()

	if !exists || tenant.Deleted {
		http.Error(w, "Tenant not found", http.StatusNotFound)
		return
	}

	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(tenant)

	case http.MethodDelete:
		tenantsMu.Lock()
		tenant.Deleted = true
		tenantsMu.Unlock()
		saveTenants()
		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func getTenantFromRequest(r *http.Request) *Tenant {
	apiKey := r.Header.Get("X-Tenant-Key")
	if apiKey == "" {
		return nil
	}

	tenantsMu.RLock()
	defer tenantsMu.RUnlock()

	tenant, exists := tenantsByKey[apiKey]
	if !exists || tenant.Deleted || tenant.Disabled {
		return nil
	}

	if !isValidTenantID(tenant.ID) {
		return nil
	}

	return tenant
}

func withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tenant := getTenantFromRequest(r)
		if tenant == nil {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		ctx := context.WithValue(r.Context(), tenantContextKey, tenant)
		next(w, r.WithContext(ctx))
	}
}

func NewTokenBucket(capacity int, refillRate time.Duration, tenantID string) *TokenBucket {
	return &TokenBucket{
		capacity:   capacity,
		tokens:     capacity,
		lastRefill: time.Now(),
		refillRate: refillRate,
		tenantID:   tenantID,
	}
}

func (tb *TokenBucket) Allow() bool {
	tb.mu.Lock()
	defer tb.mu.Unlock()

	now := time.Now()
	elapsed := now.Sub(tb.lastRefill)
	refillTokens := int(elapsed / tb.refillRate)

	if refillTokens > 0 {
		tb.tokens = min(tb.capacity, tb.tokens+refillTokens)
		tb.lastRefill = now
		tb.saveState()
	}

	if tb.tokens > 0 {
		tb.tokens--
		return true
	}
	return false
}

func (tb *TokenBucket) saveState() {
	state := RateLimitState{LastRefill: tb.lastRefill}
	stateFile := filepath.Join(stateDir, tb.tenantID+"_ratelimit.json")
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return
	}
	os.WriteFile(stateFile, data, 0644)
}

func (tb *TokenBucket) restoreState() {
	stateFile := filepath.Join(stateDir, tb.tenantID+"_ratelimit.json")
	data, err := os.ReadFile(stateFile)
	if err != nil {
		return
	}

	var state RateLimitState
	if err := json.Unmarshal(data, &state); err != nil {
		return
	}

	if !state.LastRefill.IsZero() {
		tb.lastRefill = state.LastRefill
		now := time.Now()
		elapsed := now.Sub(tb.lastRefill)
		refillTokens := int(elapsed / tb.refillRate)
		tb.tokens = min(tb.capacity, refillTokens)
		log.Printf("Restored rate limit for tenant %s: last_refill=%v, tokens=%d",
			tb.tenantID, tb.lastRefill, tb.tokens)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func NewRateLimiter() *RateLimiter {
	return &RateLimiter{
		buckets: make(map[string]*TokenBucket),
	}
}

func (rl *RateLimiter) Allow(tenantID string, limit int) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	bucket, exists := rl.buckets[tenantID]
	if !exists {
		bucket = NewTokenBucket(limit, rateLimitWindow/time.Duration(limit), tenantID)
		rl.buckets[tenantID] = bucket
	}
	return bucket.Allow()
}

func restoreRateLimitStates() error {
	tenantsMu.RLock()
	defer tenantsMu.RUnlock()

	for tenantID, tenant := range tenants {
		if tenant.Deleted {
			continue
		}
		bucket := NewTokenBucket(tenant.RateLimit, rateLimitWindow/time.Duration(tenant.RateLimit), tenantID)
		bucket.restoreState()
		rateLimiter.buckets[tenantID] = bucket
	}
	return nil
}

func withRateLimit(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tenant := getTenantFromRequest(r)
		if tenant == nil {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		if !rateLimiter.Allow(tenant.ID, tenant.RateLimit) {
			http.Error(w, "Rate limit exceeded", http.StatusTooManyRequests)
			return
		}

		updateRequestStats(tenant.ID)
		next(w, r)
	}
}

func updateRequestStats(tenantID string) {
	statsMu.Lock()
	defer statsMu.Unlock()

	if _, exists := requestStats[tenantID]; !exists {
		requestStats[tenantID] = &requestStat{}
	}
	requestStats[tenantID].mu.Lock()
	requestStats[tenantID].count++
	requestStats[tenantID].lastActive = time.Now()
	requestStats[tenantID].mu.Unlock()
}

func reserveQuota(tenantID string, size int64) (*QuotaReservation, bool) {
	tenantsMu.RLock()
	tenant := tenants[tenantID]
	tenantsMu.RUnlock()

	if tenant == nil {
		return nil, false
	}

	tenant.quotaMu.Lock()
	defer tenant.quotaMu.Unlock()

	if tenant.UsedBytes+size > tenant.Quota {
		return nil, false
	}

	tenant.UsedBytes += size
	saveTenants()
	return &QuotaReservation{tenantID: tenantID, size: size, applied: false}, true
}

func (qr *QuotaReservation) Commit(actualSize int64) {
	tenantsMu.RLock()
	tenant := tenants[qr.tenantID]
	tenantsMu.RUnlock()

	if tenant == nil {
		return
	}

	tenant.quotaMu.Lock()
	defer tenant.quotaMu.Unlock()

	if actualSize <= qr.size {
		diff := qr.size - actualSize
		tenant.UsedBytes -= diff
		qr.applied = true
		saveTenants()
	}
}

func (qr *QuotaReservation) Rollback() {
	if qr.applied {
		return
	}

	tenantsMu.RLock()
	tenant := tenants[qr.tenantID]
	tenantsMu.RUnlock()

	if tenant == nil {
		return
	}

	tenant.quotaMu.Lock()
	defer tenant.quotaMu.Unlock()

	tenant.UsedBytes -= qr.size
	saveTenants()
}

func getTenantStorageUsed(tenantID string) int64 {
	tenantDir := filepath.Join(dataDir, tenantID)
	var total int64

	filepath.Walk(tenantDir, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})

	return total
}

func withAudit(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tenant := getTenantFromRequest(r)
		tenantID := ""
		if tenant != nil {
			tenantID = tenant.ID
		}

		ip := r.RemoteAddr
		if colon := strings.LastIndex(ip, ":"); colon != -1 {
			ip = ip[:colon]
		}

		recorder := &responseRecorder{ResponseWriter: w, status: http.StatusOK}
		next(recorder, r)

		success := recorder.status >= 200 && recorder.status < 300
		logAudit(tenantID, r.Method, r.URL.Path, ip, success)
	}
}

type responseRecorder struct {
	http.ResponseWriter
	status int
}

func (r *responseRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func logAudit(tenantID, method, path, ip string, success bool) {
	if tenantID == "" {
		return
	}

	entry := AuditLog{
		Timestamp: time.Now(),
		TenantID:  tenantID,
		Action:    method + " " + path,
		Path:      path,
		Method:    method,
		IP:        ip,
		Success:   success,
	}

	logFile := filepath.Join(logsDir, tenantID+".log")
	f, err := os.OpenFile(logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()

	line, _ := json.Marshal(entry)
	f.Write(line)
	f.Write([]byte("\n"))
}

func handleAdminStats(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Admin-Key") != adminKey {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	tenantsMu.RLock()
	defer tenantsMu.RUnlock()

	statsList := make([]TenantStats, 0, len(tenants))
	for _, t := range tenants {
		if t.Deleted {
			continue
		}

		stats := TenantStats{
			TenantID:     t.ID,
			TenantName:   t.Name,
			StorageUsed:  t.UsedBytes,
			StorageQuota: t.Quota,
			Disabled:     t.Disabled,
		}

		statsMu.RLock()
		if s, exists := requestStats[t.ID]; exists {
			stats.RequestCount = s.count
			stats.LastActiveTime = s.lastActive
		}
		statsMu.RUnlock()

		statsList = append(statsList, stats)
	}

	sort.Slice(statsList, func(i, j int) bool {
		return statsList[i].TenantID < statsList[j].TenantID
	})

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(statsList)
}

func handleAPI(w http.ResponseWriter, r *http.Request) {
	tenant := getTenantFromRequest(r)
	if tenant == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	path := strings.TrimPrefix(r.URL.Path, "/api/")
	tenantDir := filepath.Join(dataDir, tenant.ID)
	fullPath := filepath.Join(tenantDir, path)

	cleanTenantDir := filepath.Clean(tenantDir)
	cleanFullPath := filepath.Clean(fullPath)

	if !strings.HasPrefix(cleanFullPath, cleanTenantDir+string(os.PathSeparator)) &&
		cleanFullPath != cleanTenantDir {
		http.Error(w, "Invalid path", http.StatusBadRequest)
		return
	}

	switch r.Method {
	case http.MethodGet:
		handleFileRead(w, r, fullPath)
	case http.MethodPut, http.MethodPost:
		handleFileWrite(w, r, fullPath, tenant.ID)
	case http.MethodDelete:
		handleFileDelete(w, r, fullPath, tenant.ID)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleFileRead(w http.ResponseWriter, r *http.Request, fullPath string) {
	info, err := os.Stat(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if info.IsDir() {
		files, err := os.ReadDir(fullPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		fileList := make([]map[string]interface{}, 0)
		for _, f := range files {
			finfo, _ := f.Info()
			fileList = append(fileList, map[string]interface{}{
				"name":  f.Name(),
				"isDir": f.IsDir(),
				"size":  finfo.Size(),
			})
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(fileList)
		return
	}

	file, err := os.ReadFile(fullPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write(file)
}

func handleFileWrite(w http.ResponseWriter, r *http.Request, fullPath string, tenantID string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	contentSize := int64(len(body))

	var existingSize int64
	if info, err := os.Stat(fullPath); err == nil && !info.IsDir() {
		existingSize = info.Size()
	}

	additionalSize := contentSize - existingSize
	if additionalSize > 0 {
		reservation, ok := reserveQuota(tenantID, additionalSize)
		if !ok {
			http.Error(w, "Storage quota exceeded", http.StatusTooManyRequests)
			return
		}
		defer reservation.Rollback()

		os.MkdirAll(filepath.Dir(fullPath), 0755)

		if err := os.WriteFile(fullPath, body, 0644); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		reservation.Commit(additionalSize)
	} else {
		os.MkdirAll(filepath.Dir(fullPath), 0755)

		if err := os.WriteFile(fullPath, body, 0644); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		if additionalSize < 0 {
			tenantsMu.RLock()
			tenant := tenants[tenantID]
			tenantsMu.RUnlock()

			if tenant != nil {
				tenant.quotaMu.Lock()
				tenant.UsedBytes += additionalSize
				saveTenants()
				tenant.quotaMu.Unlock()
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"path":    strings.TrimPrefix(fullPath, filepath.Join(dataDir, tenantID)+string(os.PathSeparator)),
		"size":    len(body),
	})
}

func handleFileDelete(w http.ResponseWriter, r *http.Request, fullPath string, tenantID string) {
	info, err := os.Stat(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	fileSize := info.Size()

	if err := os.Remove(fullPath); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	tenantsMu.RLock()
	tenant := tenants[tenantID]
	tenantsMu.RUnlock()

	if tenant != nil {
		tenant.quotaMu.Lock()
		tenant.UsedBytes -= fileSize
		saveTenants()
		tenant.quotaMu.Unlock()
	}

	w.WriteHeader(http.StatusNoContent)
}

func init() {
	runtime.GOMAXPROCS(runtime.NumCPU())
}