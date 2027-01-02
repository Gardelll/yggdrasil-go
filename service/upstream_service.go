/*
 * Copyright (C) 2022-2025. Gardel <gardel741@outlook.com> and contributors
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 */

package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
	"yggdrasil-go/dto"
	"yggdrasil-go/util"
)

// UpstreamStatus represents the status of an upstream service
type UpstreamStatus string

const (
	StatusAvailable   UpstreamStatus = "available"
	StatusUnavailable UpstreamStatus = "unavailable"
)

// AggregationStrategy defines the response aggregation strategy
type AggregationStrategy string

const (
	RaceToSuccess AggregationStrategy = "race_to_success" // Return first success
	WaitAll       AggregationStrategy = "wait_all"        // Wait for all responses
)

const (
	OpLookupProfile = "LookupProfile"
	OpLookupByName  = "LookupByName"
	OpLookupByUUID  = "LookupByUUID"
	OpLookupBulk    = "LookupBulkProfiles"
	OpHasJoined     = "HasJoined"
	OpGetPublicKeys = "GetPublicKeys"
)

type upstreamCircuit struct {
	lastErr       error
	retryAt       time.Time
	queryCount    uint64
	probeInFlight bool
}

type upstreamQuery struct {
	state *UpstreamServiceState
	probe bool
}

// UpstreamServiceState represents the runtime state of an upstream service
type UpstreamServiceState struct {
	ID              string        // Unique identifier
	ProfileURL      string        // Session profile query endpoint (supports {uuid} placeholder)
	LookupByNameURL string        // Lookup by username endpoint (supports {username} placeholder)
	LookupByUUIDURL string        // Lookup by UUID endpoint (supports {uuid} placeholder)
	BulkLookupURL   string        // Bulk lookup endpoint (POST)
	HasJoinedURL    string        // Verify has joined endpoint (supports query parameters)
	PublicKeysURL   string        // Public keys endpoint
	Timeout         time.Duration // Request timeout
	Proxy           string        // Effective proxy URL ("" means direct); informational only
	client          *http.Client  // Per-upstream HTTP client (with proxy transport if configured)

	sharedCircuit    upstreamCircuit
	hasJoinedCircuit upstreamCircuit
	LastFail         time.Time
	FailCnt          int

	// Statistics
	TotalRequests int64
	SuccessCount  int64
	TotalDuration time.Duration

	mu sync.RWMutex // Protects the state fields
}

// circuit returns the circuit for an operation. The caller holds the state lock.
func (s *UpstreamServiceState) circuit(operation string) *upstreamCircuit {
	if operation == OpHasJoined {
		return &s.hasJoinedCircuit
	}
	return &s.sharedCircuit
}

// UpstreamRequest represents a request to upstream services
type UpstreamRequest struct {
	ID          string
	Timestamp   time.Time
	Operation   string
	AggStrategy AggregationStrategy
	Deadline    time.Time
}

// UpstreamResponse represents a response from an upstream service
type UpstreamResponse struct {
	RequestID  string
	UpstreamID string
	Timestamp  time.Time
	StatusCode int
	Body       json.RawMessage
	Duration   time.Duration
	IsSuccess  bool
	Error      error
	ErrorMsg   string

	profile          *dto.CompleteProfileResponse
	bulkProfiles     []*dto.ProfileResponse
	publicKeys       *dto.PublicKeysResponse
	transportFailure bool
}

// AggregatedResult represents the aggregated result from multiple upstreams
type AggregatedResult struct {
	RequestID      string
	Strategy       AggregationStrategy
	Timestamp      time.Time
	TotalUpstreams int
	SuccessCount   int
	FailureCount   int
	PrimaryResult  *UpstreamResponse
	AllResults     []*UpstreamResponse
	Consistency    bool
	IsSuccess      bool
	Error          error
	ErrorDetails   map[string]error
}

// UpstreamServicePool manages the goroutine pool for concurrent requests
type UpstreamServicePool struct {
	MaxSize   int
	semaphore *semaphore.Weighted

	// Statistics
	ActiveCount   int
	TotalRequests int64
	TotalDuration time.Duration

	mu sync.Mutex
}

// NewUpstreamServicePool creates a new pool with the given size
func NewUpstreamServicePool(size int) *UpstreamServicePool {
	return &UpstreamServicePool{
		MaxSize:   size,
		semaphore: semaphore.NewWeighted(int64(size)),
	}
}

// Acquire acquires a permit from the pool
func (p *UpstreamServicePool) Acquire(ctx context.Context) error {
	err := p.semaphore.Acquire(ctx, 1)
	if err != nil {
		return err
	}

	p.mu.Lock()
	p.ActiveCount++
	p.TotalRequests++
	p.mu.Unlock()

	return nil
}

// Release releases a permit back to the pool
func (p *UpstreamServicePool) Release() {
	p.mu.Lock()
	p.ActiveCount--
	p.mu.Unlock()

	p.semaphore.Release(1)
}

// IUpstreamService defines the upstream authentication service interface
type IUpstreamService interface {
	// LookupProfile queries a single player profile by UUID
	LookupProfile(ctx context.Context, profileID string, unsigned bool) (*dto.UpstreamProfileResponse, error)

	// LookupByName queries a single player profile by username (tasks.md T017)
	LookupByName(ctx context.Context, username string) (*dto.UpstreamProfileResponse, error)

	// LookupByUUID queries a single player profile by UUID (tasks.md T017)
	LookupByUUID(ctx context.Context, uuid string) (*dto.UpstreamProfileResponse, error)

	// LookupBulkProfiles queries multiple player profiles by username
	LookupBulkProfiles(ctx context.Context, usernames []string) ([]*dto.ProfileResponse, error)

	// HasJoined checks if a player has joined a server
	HasJoined(ctx context.Context, username, serverId string, ipAddress *string) (*dto.JoinedResponse, error)

	// GetPublicKeys retrieves the available keys and reports whether every configured upstream supplied keys.
	GetPublicKeys(ctx context.Context) (keys *dto.PublicKeysResponse, complete bool, err error)

	// GetUpstreamStatus returns the status of all upstream services (for monitoring)
	GetUpstreamStatus() map[string]*UpstreamStatusInfo
}

// Response data structures moved to dto package

type UpstreamStatusInfo struct {
	ID                string
	URL               string
	Status            string
	LastFailure       *time.Time
	LastFailureReason string
	FailureCount      int
	TotalRequests     int64
	SuccessCount      int64
	AverageLatency    time.Duration
}

// Error types

var (
	ErrAllUpstreamsFailed = errors.New("all upstream services failed")
	ErrUpstreamTimeout    = errors.New("upstream request timeout")
	ErrInvalidResponse    = errors.New("invalid upstream response")
)

// upstreamService is the implementation of IUpstreamService
type upstreamService struct {
	config       *util.UpstreamConfig
	pool         *UpstreamServicePool
	upstreams    map[string]*UpstreamServiceState
	degradedMode bool // Degraded mode flag (no upstream services configured)
}

// NewUpstreamService creates a new upstream service instance
func NewUpstreamService(config *util.UpstreamConfig, upstreamConfigs []*util.UpstreamServiceConfig) (IUpstreamService, error) {
	if config == nil {
		return nil, errors.New("upstream config cannot be nil")
	}

	// Normalize non-positive numeric fields to safe defaults. An INI override like
	// `retry_interval = 0` otherwise crashes request admission with an
	// integer divide-by-zero, and `pool_size = 0` makes semaphore.NewWeighted(0)
	// block every Acquire forever (hanging all lookups).
	if config.RetryInterval <= 0 {
		log.Printf("警告，upstream.retry_interval 非正数 (%d)，回退默认值 100", config.RetryInterval)
		config.RetryInterval = 100
	}
	if config.PoolSize <= 0 {
		log.Printf("警告，upstream.pool_size 非正数 (%d)，回退默认值 100", config.PoolSize)
		config.PoolSize = 100
	}
	if config.RecoveryTimeout <= 0 {
		log.Printf("警告，upstream.recovery_timeout 非正数 (%d)，回退默认值 600000", config.RecoveryTimeout)
		config.RecoveryTimeout = 600000
	}

	// Initialize the goroutine pool
	pool := NewUpstreamServicePool(config.PoolSize)

	// Detect degraded mode
	degradedMode := len(upstreamConfigs) == 0

	if degradedMode {
		log.Println("警告，未配置上游认证服务，将使用降级模式运行（纯本地认证）")
	}

	// Initialize upstream states
	upstreams := make(map[string]*UpstreamServiceState)

	for _, cfg := range upstreamConfigs {
		if cfg == nil {
			continue
		}

		// Leave client.Timeout at 0 because DoHTTPRequestWithContext already
		// bounds each attempt using upstream.Timeout via context.WithTimeout.
		// A hardcoded 30s client.Timeout would otherwise truncate timeouts > 30s
		// and race with the batch deadline at exactly 30s.
		client, err := util.BuildUpstreamHTTPClient(cfg.Proxy, 0)
		if err != nil {
			return nil, fmt.Errorf("upstream %s: build http client: %w", cfg.Id, err)
		}

		state := &UpstreamServiceState{
			ID:              cfg.Id,
			ProfileURL:      cfg.ProfileURL,
			LookupByNameURL: cfg.LookupByNameURL,
			LookupByUUIDURL: cfg.LookupByUUIDURL,
			BulkLookupURL:   cfg.BulkLookupURL,
			HasJoinedURL:    cfg.HasJoinedURL,
			PublicKeysURL:   cfg.PublicKeysURL,
			Timeout:         time.Duration(cfg.Timeout) * time.Millisecond,
			Proxy:           cfg.Proxy,
			client:          client,
		}

		upstreams[cfg.Id] = state
	}

	if !degradedMode {
		log.Printf("已初始化 %d 个上游验证服务: %v", len(upstreams), config.Services)
		for id, state := range upstreams {
			log.Printf("  - %s: profile=%s, byname=%s, byuuid=%s, bulk=%s, hasJoined=%s, publicKeys=%s, proxy=%s",
				id, state.ProfileURL, state.LookupByNameURL, state.LookupByUUIDURL, state.BulkLookupURL, state.HasJoinedURL, state.PublicKeysURL, redactProxyForLog(state.Proxy))
		}
	}

	svc := &upstreamService{
		config:       config,
		pool:         pool,
		upstreams:    upstreams,
		degradedMode: degradedMode,
	}

	return svc, nil
}

// GetUpstreamStatus returns the current status of all upstream services
func (u *upstreamService) GetUpstreamStatus() map[string]*UpstreamStatusInfo {
	result := make(map[string]*UpstreamStatusInfo)

	for id, state := range u.upstreams {
		state.mu.RLock()
		info := &UpstreamStatusInfo{
			ID:            state.ID,
			URL:           state.ProfileURL, // Use ProfileURL as representative
			Status:        string(StatusAvailable),
			FailureCount:  state.FailCnt,
			TotalRequests: state.TotalRequests,
			SuccessCount:  state.SuccessCount,
		}

		if !state.LastFail.IsZero() {
			lastFail := state.LastFail
			info.LastFailure = &lastFail
		}

		circuit := state.sharedCircuit
		if state.hasJoinedCircuit.retryAt.After(circuit.retryAt) {
			circuit = state.hasJoinedCircuit
		}
		if circuit.lastErr != nil {
			info.Status = string(StatusUnavailable)
			info.LastFailureReason = circuit.lastErr.Error()
		}

		if state.SuccessCount > 0 {
			info.AverageLatency = time.Duration(state.TotalDuration.Nanoseconds() / state.SuccessCount)
		}

		state.mu.RUnlock()
		result[id] = info
	}

	return result
}

func (u *upstreamService) markUpstreamUnavailable(state *UpstreamServiceState, operation string, err error) {
	state.mu.Lock()
	defer state.mu.Unlock()

	state.LastFail = time.Now()
	state.FailCnt++

	circuit := state.circuit(operation)
	circuit.lastErr = err
	circuit.retryAt = state.LastFail.Add(time.Duration(u.config.RecoveryTimeout) * time.Millisecond)

	log.Printf("Upstream %s marked as unavailable for %s: %v (failure count: %d)", state.ID, operation, err, state.FailCnt)
}

// isUpstreamHealthError reports whether an HTTP status code signals a problem
// with the upstream itself (and should trip the circuit breaker), as opposed
// to a legitimate per-request answer like 404 "not found" or 401 "bad token".
// Only 5xx and 429 (rate-limited) count as health signals.
func isUpstreamHealthError(statusCode int) bool {
	return statusCode >= 500 || statusCode == http.StatusTooManyRequests
}

// isLookupMissStatus reports whether statusCode is a legitimate "not found"
// lookup miss for the given operation (and thus evidence that the endpoint is
// healthy without counting as a profile match). Mojang's sessionserver returns
// 204 while api.minecraftservices.com returns 404.
func isLookupMissStatus(operation string, statusCode int) bool {
	if operation == OpGetPublicKeys {
		return false
	}
	if statusCode == http.StatusNoContent {
		return true
	}
	if statusCode == http.StatusNotFound &&
		(operation == OpLookupProfile || operation == OpLookupByName || operation == OpLookupByUUID) {
		return true
	}
	return false
}

// requestDeadline returns a batch deadline that gives every configured upstream
// room to hit its own per-upstream timeout before the batch context expires.
func (u *upstreamService) requestDeadline() time.Time {
	budget := 30 * time.Second
	for _, state := range u.upstreams {
		if needed := state.Timeout + 5*time.Second; needed > budget {
			budget = needed
		}
	}
	return time.Now().Add(budget)
}

func (u *upstreamService) markUpstreamAvailable(state *UpstreamServiceState, operation string) {
	state.mu.Lock()
	defer state.mu.Unlock()

	circuit := state.circuit(operation)
	if circuit.lastErr != nil {
		log.Printf("Upstream %s recovered for %s", state.ID, operation)
		circuit.lastErr = nil
		circuit.retryAt = time.Time{}
	}
}

// reserveUpstream admits normal queries and reserves a single probe for an open circuit.
func (u *upstreamService) reserveUpstream(state *UpstreamServiceState, operation string) (upstreamQuery, bool) {
	state.mu.Lock()
	defer state.mu.Unlock()

	circuit := state.circuit(operation)
	circuit.queryCount++
	if circuit.probeInFlight {
		return upstreamQuery{}, false
	}
	if circuit.retryAt.IsZero() {
		return upstreamQuery{state: state}, true
	}
	if time.Now().Before(circuit.retryAt) && circuit.queryCount%uint64(u.config.RetryInterval) != 0 {
		return upstreamQuery{}, false
	}
	circuit.probeInFlight = true
	return upstreamQuery{state: state, probe: true}, true
}

func (u *upstreamService) reserveUpstreamQueries(operation string) []upstreamQuery {
	var queries []upstreamQuery

	for _, state := range u.upstreams {
		if query, ok := u.reserveUpstream(state, operation); ok {
			queries = append(queries, query)
		}
	}

	return queries
}

// generateRequestID generates a unique request ID for tracking
func generateRequestID() string {
	var buf [12]byte
	_, _ = rand.Read(buf[:])
	return fmt.Sprintf("req-%s", hex.EncodeToString(buf[:]))
}

// logRequest logs the request details
func (u *upstreamService) logRequest(req *UpstreamRequest, result *AggregatedResult) {
	if result.IsSuccess {
		log.Printf("[Request %s] %s completed successfully in %v from %s (attempted: %d, success: %d)",
			req.ID, req.Operation, time.Since(req.Timestamp),
			result.PrimaryResult.UpstreamID, result.TotalUpstreams, result.SuccessCount)
	} else {
		log.Printf("[Request %s] %s FAILED after %v (attempted: %d, all failed)",
			req.ID, req.Operation, time.Since(req.Timestamp), result.TotalUpstreams)
		for upstreamID, err := range result.ErrorDetails {
			log.Printf("  - %s: %v", upstreamID, err)
		}
	}
}

// requestAllUpstreams uses one deadline for acquiring a permit and querying upstreams.
func (u *upstreamService) requestAllUpstreams(ctx context.Context, req *UpstreamRequest,
	reqFunc func(context.Context, *UpstreamServiceState) (*UpstreamResponse, error)) *AggregatedResult {

	ctx, cancel := context.WithDeadline(ctx, req.Deadline)
	if err := u.pool.Acquire(ctx); err != nil {
		cancel()
		return &AggregatedResult{RequestID: req.ID, Strategy: req.AggStrategy, Error: fmt.Errorf("failed to acquire pool permit: %w", err)}
	}
	defer u.pool.Release()
	defer cancel()
	if err := ctx.Err(); err != nil {
		return &AggregatedResult{RequestID: req.ID, Strategy: req.AggStrategy, Error: err}
	}

	queries := u.reserveUpstreamQueries(req.Operation)
	if len(queries) == 0 {
		return &AggregatedResult{
			RequestID:    req.ID,
			Strategy:     req.AggStrategy,
			Timestamp:    time.Now(),
			IsSuccess:    false,
			Error:        ErrAllUpstreamsFailed,
			ErrorDetails: map[string]error{"all": errors.New("no upstream services available")},
		}
	}

	// Channel to collect responses
	responsesChan := make(chan *UpstreamResponse, len(queries))

	// Launch goroutines for each upstream
	var wg sync.WaitGroup
	for _, query := range queries {
		wg.Add(1)
		go func(query upstreamQuery) {
			defer wg.Done()

			state := query.state
			start := time.Now()
			resp, err := reqFunc(ctx, state)

			duration := time.Since(start)

			// Build response
			upstreamResp := &UpstreamResponse{
				RequestID:  req.ID,
				UpstreamID: state.ID,
				Timestamp:  time.Now(),
				Duration:   duration,
			}

			if err != nil {
				upstreamResp.IsSuccess = false
				upstreamResp.Error = err
				upstreamResp.ErrorMsg = err.Error()

				// Count the attempt even on transport error so circuit-breaker
				// statistics (TotalRequests) stay meaningful.
				state.mu.Lock()
				state.TotalRequests++
				state.TotalDuration += duration
				state.mu.Unlock()

				// Mark upstream as unavailable
				u.markUpstreamUnavailable(state, req.Operation, err)
			} else if resp != nil {
				upstreamResp.IsSuccess = resp.IsSuccess
				upstreamResp.StatusCode = resp.StatusCode
				upstreamResp.Body = resp.Body
				upstreamResp.Error = resp.Error
				upstreamResp.profile = resp.profile
				upstreamResp.bulkProfiles = resp.bulkProfiles
				upstreamResp.publicKeys = resp.publicKeys
				upstreamResp.transportFailure = resp.transportFailure

				if resp.IsSuccess {
					// 成功路径不带 ErrorMsg：即便底层在 trailer / 部分响应里
					// 留下了一个 resp.Error，对调用方而言这次请求是成功的，
					// 把 Error 字符串透传出去会让 LookupProfile/HasJoined 等
					// 把成功响应当失败处理。
					upstreamResp.Error = nil

					// Update statistics on the success path
					state.mu.Lock()
					state.SuccessCount++
					state.TotalRequests++
					state.TotalDuration += duration
					state.mu.Unlock()

					// Mark as available (in case it was recovered)
					u.markUpstreamAvailable(state, req.Operation)
				} else {
					if resp.Error != nil {
						upstreamResp.ErrorMsg = resp.Error.Error()
					}
					state.mu.Lock()
					state.TotalRequests++
					state.TotalDuration += duration
					state.mu.Unlock()

					// Transport errors trip the circuit breaker for all lookup
					// operations except GetPublicKeys, which retries partial
					// key collection on subsequent requests.
					if isUpstreamHealthError(resp.StatusCode) ||
						(req.Operation != OpGetPublicKeys && resp.transportFailure) {
						failErr := resp.Error
						if failErr == nil {
							failErr = fmt.Errorf("upstream HTTP %d", resp.StatusCode)
						}
						u.markUpstreamUnavailable(state, req.Operation, failErr)
					} else if !resp.transportFailure && isLookupMissStatus(req.Operation, resp.StatusCode) &&
						(resp.StatusCode != http.StatusNoContent || resp.Error == nil) {
						// A lookup miss is still evidence that the endpoint recovered.
						u.markUpstreamAvailable(state, req.Operation)
					}
				}
			}

			if query.probe {
				state.mu.Lock()
				circuit := state.circuit(req.Operation)
				circuit.probeInFlight = false
				// If a post-cooldown probe finished without recovering and was
				// not canceled by the caller, push retryAt forward so we don't
				// probe on every subsequent request without backoff.
				if !circuit.retryAt.IsZero() && ctx.Err() == nil && !time.Now().Before(circuit.retryAt) {
					circuit.retryAt = time.Now().Add(time.Duration(u.config.RecoveryTimeout) * time.Millisecond)
				}
				state.mu.Unlock()
			}

			responsesChan <- upstreamResp
		}(query)
	}

	// Close channel after all goroutines complete
	go func() {
		wg.Wait()
		close(responsesChan)
	}()

	// Collect responses based on strategy
	result := u.aggregateResponses(req, responsesChan, len(queries))
	if err := ctx.Err(); !result.IsSuccess && err != nil {
		result.Error = err
	}
	return result
}

// aggregateResponses aggregates responses based on the strategy
func (u *upstreamService) aggregateResponses(req *UpstreamRequest, responsesChan <-chan *UpstreamResponse, totalUpstreams int) *AggregatedResult {

	result := &AggregatedResult{
		RequestID:      req.ID,
		Strategy:       req.AggStrategy,
		Timestamp:      time.Now(),
		TotalUpstreams: totalUpstreams,
		AllResults:     make([]*UpstreamResponse, 0, totalUpstreams),
		ErrorDetails:   make(map[string]error),
	}

	if req.AggStrategy == RaceToSuccess {
		// Return first successful response
		for resp := range responsesChan {
			result.AllResults = append(result.AllResults, resp)

			if resp.IsSuccess {
				result.PrimaryResult = resp
				result.SuccessCount++
				result.IsSuccess = true
				// We have a success, we're done
				return result
			} else {
				result.FailureCount++
				if resp.Error != nil {
					result.ErrorDetails[resp.UpstreamID] = resp.Error
				}
			}
		}

		// No successful response
		result.IsSuccess = false
		result.Error = ErrAllUpstreamsFailed
		return result

	} else if req.AggStrategy == WaitAll {
		// Wait for all responses
		for resp := range responsesChan {
			result.AllResults = append(result.AllResults, resp)

			if resp.IsSuccess {
				result.SuccessCount++
				if result.PrimaryResult == nil {
					result.PrimaryResult = resp
				}
			} else {
				result.FailureCount++
				if resp.Error != nil {
					result.ErrorDetails[resp.UpstreamID] = resp.Error
				}
			}
		}

		result.IsSuccess = result.SuccessCount > 0
		if !result.IsSuccess {
			result.Error = ErrAllUpstreamsFailed
		}

		return result
	}

	// Unknown strategy
	result.IsSuccess = false
	result.Error = errors.New("unknown aggregation strategy")
	return result
}

// doHTTPRequestWithFullURL queries a specific upstream. A 204 response indicates a miss.
func (u *upstreamService) doHTTPRequestWithFullURL(ctx context.Context, upstream *UpstreamServiceState,
	method, fullURL string, body []byte) (*UpstreamResponse, error) {

	// Use the generalized HTTP utility function
	httpResp, err := util.DoHTTPRequestWithContext(ctx, upstream.client, method, fullURL, body, upstream.Timeout)

	if err != nil && httpResp == nil {
		return nil, err
	}

	// The upstream's own timeout counts as a failure. A canceled caller does not.
	transportFailure := err != nil && !errors.Is(err, ctx.Err())
	// Convert util.HTTPResponse to UpstreamResponse
	upstreamResp := &UpstreamResponse{
		UpstreamID:       upstream.ID,
		Timestamp:        time.Now(),
		StatusCode:       httpResp.StatusCode,
		Body:             httpResp.Body,
		Duration:         httpResp.Duration,
		IsSuccess:        httpResp.IsSuccess && httpResp.StatusCode != http.StatusNoContent,
		Error:            httpResp.Error,
		transportFailure: transportFailure,
	}

	if httpResp.Error != nil {
		upstreamResp.ErrorMsg = httpResp.Error.Error()
	}

	return upstreamResp, nil
}

func (u *upstreamService) querySingleProfile(ctx context.Context, upstream *UpstreamServiceState, fullURL string) (*UpstreamResponse, error) {
	resp, err := u.doHTTPRequestWithFullURL(ctx, upstream, http.MethodGet, fullURL, nil)
	if err != nil || !resp.IsSuccess {
		return resp, err
	}

	// Only a usable profile can win a race between upstreams.
	var profile dto.CompleteProfileResponse
	if err := json.Unmarshal(resp.Body, &profile); err != nil {
		resp.Error = fmt.Errorf("failed to parse profile response: %w", err)
	} else if profile.ID == "" || profile.Name == "" {
		resp.Error = fmt.Errorf("%w: profile is missing its ID or name", ErrInvalidResponse)
	} else {
		resp.profile = &profile
	}
	resp.IsSuccess = resp.profile != nil
	return resp, nil
}

func singleProfileResult(result *AggregatedResult, operation string) (*dto.CompleteProfileResponse, error) {
	if result.IsSuccess {
		return result.PrimaryResult.profile, nil
	}
	if len(result.AllResults) == 0 {
		return nil, result.Error
	}
	for _, resp := range result.AllResults {
		if resp.transportFailure || !isLookupMissStatus(operation, resp.StatusCode) {
			return nil, result.Error
		}
	}
	return nil, nil
}

// LookupProfile queries a single player profile
func (u *upstreamService) LookupProfile(ctx context.Context, profileID string, unsigned bool) (*dto.UpstreamProfileResponse, error) {
	// Degraded mode check
	if u.degradedMode {
		log.Printf("Degraded mode: skipping upstream profile lookup for %s", profileID)
		return nil, nil
	}

	req := &UpstreamRequest{
		ID:          generateRequestID(),
		Timestamp:   time.Now(),
		Operation:   OpLookupProfile,
		AggStrategy: RaceToSuccess,
		Deadline:    u.requestDeadline(),
	}

	// Send concurrent requests
	result := u.requestAllUpstreams(ctx, req, func(ctx context.Context, upstream *UpstreamServiceState) (*UpstreamResponse, error) {
		// Use configured ProfileURL with placeholder replacement
		actualURL := util.ReplaceURLPlaceholders(upstream.ProfileURL, map[string]string{
			"uuid": profileID,
		})
		parsedURL, err := url.Parse(actualURL)
		if err != nil {
			return nil, fmt.Errorf("failed to parse ProfileURL: %w", err)
		}
		query, err := url.ParseQuery(parsedURL.RawQuery)
		if err != nil {
			return nil, fmt.Errorf("failed to parse ProfileURL query: %w", err)
		}
		query.Set("unsigned", strconv.FormatBool(unsigned))
		parsedURL.RawQuery = query.Encode()
		return u.querySingleProfile(ctx, upstream, parsedURL.String())
	})

	// Log the request
	u.logRequest(req, result)

	return singleProfileResult(result, req.Operation)
}

// LookupBulkProfiles queries multiple player profiles by username
func (u *upstreamService) LookupBulkProfiles(ctx context.Context, usernames []string) ([]*dto.ProfileResponse, error) {
	// Degraded mode check
	if u.degradedMode {
		log.Printf("Degraded mode: skipping upstream bulk profile lookup")
		return nil, nil
	}

	req := &UpstreamRequest{
		ID:          generateRequestID(),
		Timestamp:   time.Now(),
		Operation:   OpLookupBulk,
		AggStrategy: WaitAll, // Wait for all upstreams to ensure we get all possible results
		Deadline:    u.requestDeadline(),
	}

	// Prepare request body
	bodyBytes, err := json.Marshal(usernames)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal usernames: %w", err)
	}

	// Send concurrent requests
	result := u.requestAllUpstreams(ctx, req, func(ctx context.Context, upstream *UpstreamServiceState) (*UpstreamResponse, error) {
		resp, err := u.doHTTPRequestWithFullURL(ctx, upstream, http.MethodPost, upstream.BulkLookupURL, bodyBytes)
		if err != nil || !resp.IsSuccess {
			return resp, err
		}

		var profiles []*dto.ProfileResponse
		if err := json.Unmarshal(resp.Body, &profiles); err != nil {
			resp.Error = fmt.Errorf("failed to parse bulk profiles: %w", err)
		} else if profiles == nil {
			resp.Error = fmt.Errorf("%w: expected an array of profiles", ErrInvalidResponse)
		} else {
			resp.bulkProfiles = profiles
		}
		resp.IsSuccess = resp.bulkProfiles != nil
		return resp, nil
	})

	// Log the request
	u.logRequest(req, result)

	if !result.IsSuccess {
		return nil, result.Error
	}

	// Merge profiles from successful upstreams, preferring the first occurrence.
	profileMap := make(map[string]*dto.ProfileResponse)
	for _, resp := range result.AllResults {
		if !resp.IsSuccess {
			continue
		}

		for _, profile := range resp.bulkProfiles {
			if profile == nil || profile.Id == "" || profile.Name == "" {
				continue
			}
			if _, exists := profileMap[profile.Id]; !exists {
				profileMap[profile.Id] = profile
			}
		}
	}

	// Convert map to slice
	profiles := make([]*dto.ProfileResponse, 0, len(profileMap))
	for _, profile := range profileMap {
		profiles = append(profiles, profile)
	}

	return profiles, nil
}

// HasJoined checks if a player has joined a server
func (u *upstreamService) HasJoined(ctx context.Context, username, serverId string, ipAddress *string) (*dto.JoinedResponse, error) {
	// Degraded mode check
	if u.degradedMode {
		log.Printf("Degraded mode: skipping upstream hasJoined verification for %s", username)
		return nil, nil
	}

	req := &UpstreamRequest{
		ID:          generateRequestID(),
		Timestamp:   time.Now(),
		Operation:   OpHasJoined,
		AggStrategy: RaceToSuccess,
		Deadline:    u.requestDeadline(),
	}

	// Send concurrent requests
	result := u.requestAllUpstreams(ctx, req, func(ctx context.Context, upstream *UpstreamServiceState) (*UpstreamResponse, error) {
		// Build full URL with query parameters, properly escaping each value
		// to prevent parameter injection via crafted username/serverId/ip.
		parsedURL, parseErr := url.Parse(upstream.HasJoinedURL)
		if parseErr != nil {
			return nil, fmt.Errorf("failed to parse HasJoinedURL: %w", parseErr)
		}
		q := parsedURL.Query()
		q.Set("username", username)
		q.Set("serverId", serverId)
		if ipAddress != nil && *ipAddress != "" {
			q.Set("ip", *ipAddress)
		}
		parsedURL.RawQuery = q.Encode()
		return u.querySingleProfile(ctx, upstream, parsedURL.String())
	})

	// Log the request
	u.logRequest(req, result)

	return singleProfileResult(result, req.Operation)
}

// GetPublicKeys retrieves the public keys from upstream
// Strategy: WaitAll to collect and merge public keys from all upstreams (supports multiple different auth services)
func (u *upstreamService) GetPublicKeys(ctx context.Context) (*dto.PublicKeysResponse, bool, error) {
	// Partial degraded mode: public keys MUST come from upstream
	if u.degradedMode {
		return nil, false, errors.New("public keys service unavailable: no upstream services configured")
	}

	req := &UpstreamRequest{
		ID:          generateRequestID(),
		Timestamp:   time.Now(),
		Operation:   OpGetPublicKeys,
		AggStrategy: WaitAll, // Wait for all upstreams to collect all public keys
		Deadline:    u.requestDeadline(),
	}

	// Send concurrent requests
	result := u.requestAllUpstreams(ctx, req, func(ctx context.Context, upstream *UpstreamServiceState) (*UpstreamResponse, error) {
		resp, err := u.doHTTPRequestWithFullURL(ctx, upstream, http.MethodGet, upstream.PublicKeysURL, nil)
		if err != nil || !resp.IsSuccess {
			return resp, err
		}

		var keys dto.PublicKeysResponse
		if err := json.Unmarshal(resp.Body, &keys); err != nil {
			resp.IsSuccess = false
			resp.Error = fmt.Errorf("failed to parse public keys: %w", err)
			return resp, nil
		}
		emptyKey := func(key dto.PublicKeyItem) bool { return strings.TrimSpace(key.PublicKey) == "" }
		keys.ProfilePropertyKeys = slices.DeleteFunc(keys.ProfilePropertyKeys, emptyKey)
		keys.PlayerCertificateKeys = slices.DeleteFunc(keys.PlayerCertificateKeys, emptyKey)
		if len(keys.ProfilePropertyKeys) == 0 && len(keys.PlayerCertificateKeys) == 0 {
			resp.IsSuccess = false
			resp.Error = fmt.Errorf("%w: no public keys in response", ErrInvalidResponse)
			return resp, nil
		}
		resp.publicKeys = &keys
		return resp, nil
	})

	// Log the request
	u.logRequest(req, result)

	if !result.IsSuccess {
		return nil, false, result.Error
	}

	// Merge public keys from all successful upstreams
	mergedKeys := &dto.PublicKeysResponse{
		ProfilePropertyKeys:   make([]dto.PublicKeyItem, 0),
		PlayerCertificateKeys: make([]dto.PublicKeyItem, 0),
	}

	profileKeyMap := make(map[string]dto.PublicKeyItem) // Deduplicate by public key string
	playerKeyMap := make(map[string]dto.PublicKeyItem)

	for _, resp := range result.AllResults {
		if !resp.IsSuccess {
			continue
		}

		for _, key := range resp.publicKeys.ProfilePropertyKeys {
			profileKeyMap[key.PublicKey] = key
		}
		for _, key := range resp.publicKeys.PlayerCertificateKeys {
			playerKeyMap[key.PublicKey] = key
		}
	}

	// Convert maps to slices
	for _, key := range profileKeyMap {
		mergedKeys.ProfilePropertyKeys = append(mergedKeys.ProfilePropertyKeys, key)
	}
	for _, key := range playerKeyMap {
		mergedKeys.PlayerCertificateKeys = append(mergedKeys.PlayerCertificateKeys, key)
	}

	return mergedKeys, result.SuccessCount == len(u.upstreams), nil
}

// LookupByName queries a single player profile by username
func (u *upstreamService) LookupByName(ctx context.Context, username string) (*dto.UpstreamProfileResponse, error) {
	// Degraded mode check
	if u.degradedMode {
		log.Printf("Degraded mode: skipping upstream profile lookup by name for %s", username)
		return nil, nil
	}

	req := &UpstreamRequest{
		ID:          generateRequestID(),
		Timestamp:   time.Now(),
		Operation:   OpLookupByName,
		AggStrategy: RaceToSuccess,
		Deadline:    u.requestDeadline(),
	}

	// Send concurrent requests
	result := u.requestAllUpstreams(ctx, req, func(ctx context.Context, upstream *UpstreamServiceState) (*UpstreamResponse, error) {
		// Use configured LookupByNameURL with placeholder replacement
		actualURL := util.ReplaceURLPlaceholders(upstream.LookupByNameURL, map[string]string{
			"username": username,
		})
		return u.querySingleProfile(ctx, upstream, actualURL)
	})

	// Log the request
	u.logRequest(req, result)

	return singleProfileResult(result, req.Operation)
}

// LookupByUUID queries a single player profile by UUID
func (u *upstreamService) LookupByUUID(ctx context.Context, uuid string) (*dto.UpstreamProfileResponse, error) {
	// Degraded mode check
	if u.degradedMode {
		log.Printf("Degraded mode: skipping upstream profile lookup by UUID for %s", uuid)
		return nil, nil
	}

	req := &UpstreamRequest{
		ID:          generateRequestID(),
		Timestamp:   time.Now(),
		Operation:   OpLookupByUUID,
		AggStrategy: RaceToSuccess,
		Deadline:    u.requestDeadline(),
	}

	// Send concurrent requests
	result := u.requestAllUpstreams(ctx, req, func(ctx context.Context, upstream *UpstreamServiceState) (*UpstreamResponse, error) {
		// Use configured LookupByUUIDURL with placeholder replacement
		actualURL := util.ReplaceURLPlaceholders(upstream.LookupByUUIDURL, map[string]string{
			"uuid": uuid,
		})
		return u.querySingleProfile(ctx, upstream, actualURL)
	})

	// Log the request
	u.logRequest(req, result)

	return singleProfileResult(result, req.Operation)
}

// redactProxyForLog returns a proxy URL with userinfo stripped, suitable for logs.
// Returns "direct" for the empty input.
func redactProxyForLog(proxyURL string) string {
	return util.RedactProxyForLog(proxyURL)
}
