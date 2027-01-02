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
	lastErr error
	retryAt time.Time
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

	joinedProfile    *dto.JoinedResponse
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

	// Request counter for retry mechanism
	requestCounter int64
	counterMu      sync.Mutex
}

// NewUpstreamService creates a new upstream service instance
func NewUpstreamService(config *util.UpstreamConfig, upstreamConfigs []*util.UpstreamServiceConfig) (IUpstreamService, error) {
	if config == nil {
		return nil, errors.New("upstream config cannot be nil")
	}

	// Normalize non-positive numeric fields to safe defaults. An INI override like
	// `retry_interval = 0` otherwise crashes shouldRetryUnavailableUpstream with an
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

		client, err := util.BuildUpstreamHTTPClient(cfg.Proxy, 30*time.Second)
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

func (u *upstreamService) markUpstreamAvailable(state *UpstreamServiceState, operation string) {
	state.mu.Lock()
	defer state.mu.Unlock()

	circuit := state.circuit(operation)
	if circuit.lastErr != nil {
		log.Printf("Upstream %s recovered for %s", state.ID, operation)
		*circuit = upstreamCircuit{}
	}
}

// canQueryUpstream includes available upstreams and upstreams due for a retry.
func (u *upstreamService) canQueryUpstream(state *UpstreamServiceState, operation string) bool {
	state.mu.RLock()
	retryAt := state.circuit(operation).retryAt
	state.mu.RUnlock()

	if retryAt.IsZero() || time.Now().After(retryAt) {
		return true
	}

	// Check if retry interval (number of requests) has passed
	u.counterMu.Lock()
	shouldRetry := u.requestCounter%int64(u.config.RetryInterval) == 0
	u.counterMu.Unlock()

	return shouldRetry
}

// incrementRequestCounter increments the global request counter
func (u *upstreamService) incrementRequestCounter() {
	u.counterMu.Lock()
	u.requestCounter++
	u.counterMu.Unlock()
}

// getAvailableUpstreams returns a list of available upstream services
func (u *upstreamService) getAvailableUpstreams(operation string) []*UpstreamServiceState {
	var available []*UpstreamServiceState

	for _, state := range u.upstreams {
		if u.canQueryUpstream(state, operation) {
			available = append(available, state)
		}
	}

	return available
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

// requestAllUpstreams sends concurrent requests to all available upstreams
func (u *upstreamService) requestAllUpstreams(ctx context.Context, req *UpstreamRequest,
	reqFunc func(*UpstreamServiceState) (*UpstreamResponse, error)) *AggregatedResult {

	availableUpstreams := u.getAvailableUpstreams(req.Operation)
	if len(availableUpstreams) == 0 {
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
	responsesChan := make(chan *UpstreamResponse, len(availableUpstreams))
	ctx, cancel := context.WithDeadline(ctx, req.Deadline)
	defer cancel()

	// Launch goroutines for each upstream
	var wg sync.WaitGroup
	for _, upstream := range availableUpstreams {
		wg.Add(1)
		go func(state *UpstreamServiceState) {
			defer wg.Done()

			start := time.Now()
			resp, err := reqFunc(state)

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
				upstreamResp.joinedProfile = resp.joinedProfile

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

					// Limit transport-error tripping to hasJoined so operations
					// like public key collection can still retry partial results.
					if isUpstreamHealthError(resp.StatusCode) ||
						(req.Operation == OpHasJoined && resp.transportFailure) {
						failErr := resp.Error
						if failErr == nil {
							failErr = fmt.Errorf("upstream HTTP %d", resp.StatusCode)
						}
						u.markUpstreamUnavailable(state, req.Operation, failErr)
					} else if req.Operation == OpHasJoined && resp.StatusCode == http.StatusNoContent && resp.Error == nil {
						// A session miss is still evidence that the endpoint recovered.
						u.markUpstreamAvailable(state, req.Operation)
					}
				}
			}

			select {
			case responsesChan <- upstreamResp:
			case <-ctx.Done():
				// Context cancelled, don't send response
			}
		}(upstream)
	}

	// Close channel after all goroutines complete
	go func() {
		wg.Wait()
		close(responsesChan)
	}()

	// Collect responses based on strategy
	return u.aggregateResponses(req, responsesChan, len(availableUpstreams))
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

// LookupProfile queries a single player profile
func (u *upstreamService) LookupProfile(ctx context.Context, profileID string, unsigned bool) (*dto.UpstreamProfileResponse, error) {
	// Degraded mode check
	if u.degradedMode {
		log.Printf("Degraded mode: skipping upstream profile lookup for %s", profileID)
		return nil, nil
	}

	u.incrementRequestCounter()

	req := &UpstreamRequest{
		ID:          generateRequestID(),
		Timestamp:   time.Now(),
		Operation:   OpLookupProfile,
		AggStrategy: RaceToSuccess,
		Deadline:    time.Now().Add(30 * time.Second),
	}

	// Acquire pool permit
	if err := u.pool.Acquire(ctx); err != nil {
		return nil, fmt.Errorf("failed to acquire pool permit: %w", err)
	}
	defer u.pool.Release()

	// Send concurrent requests
	result := u.requestAllUpstreams(ctx, req, func(upstream *UpstreamServiceState) (*UpstreamResponse, error) {
		// Use configured ProfileURL with placeholder replacement
		actualURL := util.ReplaceURLPlaceholders(upstream.ProfileURL, map[string]string{
			"uuid": profileID,
		})
		// Add unsigned query parameter
		if unsigned {
			actualURL = fmt.Sprintf("%s?unsigned=true", actualURL)
		} else {
			actualURL = fmt.Sprintf("%s?unsigned=false", actualURL)
		}
		return u.doHTTPRequestWithFullURL(ctx, upstream, "GET", actualURL, nil)
	})

	// Log the request
	u.logRequest(req, result)

	if !result.IsSuccess {
		// Check if all upstreams returned 204 (not found)
		// In this case, it's not an error, just means the profile doesn't exist
		all204 := true
		for _, resp := range result.AllResults {
			if resp.StatusCode != http.StatusNoContent {
				all204 = false
				break
			}
		}
		if all204 && len(result.AllResults) > 0 {
			return nil, nil
		}
		return nil, result.Error
	}

	// Parse response
	var profile dto.UpstreamProfileResponse
	if err := json.Unmarshal(result.PrimaryResult.Body, &profile); err != nil {
		return nil, fmt.Errorf("failed to parse profile response: %w", err)
	}

	return &profile, nil
}

// LookupBulkProfiles queries multiple player profiles by username
func (u *upstreamService) LookupBulkProfiles(ctx context.Context, usernames []string) ([]*dto.ProfileResponse, error) {
	// Degraded mode check
	if u.degradedMode {
		log.Printf("Degraded mode: skipping upstream bulk profile lookup")
		return nil, nil
	}

	u.incrementRequestCounter()

	req := &UpstreamRequest{
		ID:          generateRequestID(),
		Timestamp:   time.Now(),
		Operation:   OpLookupBulk,
		AggStrategy: WaitAll, // Wait for all upstreams to ensure we get all possible results
		Deadline:    time.Now().Add(30 * time.Second),
	}

	// Acquire pool permit
	if err := u.pool.Acquire(ctx); err != nil {
		return nil, fmt.Errorf("failed to acquire pool permit: %w", err)
	}
	defer u.pool.Release()

	// Prepare request body
	bodyBytes, err := json.Marshal(usernames)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal usernames: %w", err)
	}

	// Send concurrent requests
	result := u.requestAllUpstreams(ctx, req, func(upstream *UpstreamServiceState) (*UpstreamResponse, error) {
		// Use configured BulkLookupURL (no placeholders needed for bulk lookup)
		return u.doHTTPRequestWithFullURL(ctx, upstream, "POST", upstream.BulkLookupURL, bodyBytes)
	})

	// Log the request
	u.logRequest(req, result)

	if !result.IsSuccess {
		return nil, result.Error
	}

	// Parse and merge results from all upstreams
	profileMap := make(map[string]*dto.ProfileResponse)
	for _, resp := range result.AllResults {
		if !resp.IsSuccess {
			continue
		}

		var profiles []*dto.ProfileResponse
		if err := json.Unmarshal(resp.Body, &profiles); err != nil {
			log.Printf("Warning: failed to parse bulk profiles from %s: %v", resp.UpstreamID, err)
			continue
		}

		// Merge profiles (prefer first occurrence)
		for _, profile := range profiles {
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

	u.incrementRequestCounter()

	req := &UpstreamRequest{
		ID:          generateRequestID(),
		Timestamp:   time.Now(),
		Operation:   OpHasJoined,
		AggStrategy: RaceToSuccess,
		Deadline:    time.Now().Add(30 * time.Second),
	}

	// Acquire pool permit
	if err := u.pool.Acquire(ctx); err != nil {
		return nil, fmt.Errorf("failed to acquire pool permit: %w", err)
	}
	defer u.pool.Release()

	// Send concurrent requests
	result := u.requestAllUpstreams(ctx, req, func(upstream *UpstreamServiceState) (*UpstreamResponse, error) {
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
		resp, err := u.doHTTPRequestWithFullURL(ctx, upstream, "GET", parsedURL.String(), nil)
		if err != nil || !resp.IsSuccess {
			return resp, err
		}

		// A hasJoined response can win the race only if it contains a usable profile.
		var profile dto.JoinedResponse
		if err := json.Unmarshal(resp.Body, &profile); err != nil {
			resp.Error = fmt.Errorf("failed to parse joined response: %w", err)
		} else if profile.ID == "" || profile.Name == "" {
			resp.Error = fmt.Errorf("%w: joined profile is missing its ID or name", ErrInvalidResponse)
		} else {
			resp.joinedProfile = &profile
		}
		resp.IsSuccess = resp.joinedProfile != nil
		return resp, nil
	})

	// Log the request
	u.logRequest(req, result)

	if !result.IsSuccess {
		// Check if all upstreams returned 204 (verification failed / not found)
		// In this case, it's not an error, just means the session wasn't found
		all204 := true
		for _, resp := range result.AllResults {
			if resp.StatusCode != http.StatusNoContent {
				all204 = false
				break
			}
		}
		if all204 && len(result.AllResults) > 0 {
			return nil, nil
		}
		return nil, result.Error
	}

	return result.PrimaryResult.joinedProfile, nil
}

// GetPublicKeys retrieves the public keys from upstream
// Strategy: WaitAll to collect and merge public keys from all upstreams (supports multiple different auth services)
func (u *upstreamService) GetPublicKeys(ctx context.Context) (*dto.PublicKeysResponse, bool, error) {
	// Partial degraded mode: public keys MUST come from upstream
	if u.degradedMode {
		return nil, false, errors.New("public keys service unavailable: no upstream services configured")
	}

	u.incrementRequestCounter()

	req := &UpstreamRequest{
		ID:          generateRequestID(),
		Timestamp:   time.Now(),
		Operation:   OpGetPublicKeys,
		AggStrategy: WaitAll, // Wait for all upstreams to collect all public keys
		Deadline:    time.Now().Add(30 * time.Second),
	}

	// The operation deadline also bounds waiting for a pool permit.
	ctx, cancel := context.WithDeadline(ctx, req.Deadline)
	defer cancel()
	if err := u.pool.Acquire(ctx); err != nil {
		return nil, false, fmt.Errorf("failed to acquire pool permit: %w", err)
	}
	defer u.pool.Release()

	// Send concurrent requests
	result := u.requestAllUpstreams(ctx, req, func(upstream *UpstreamServiceState) (*UpstreamResponse, error) {
		// Use configured PublicKeysURL (no placeholders needed)
		return u.doHTTPRequestWithFullURL(ctx, upstream, "GET", upstream.PublicKeysURL, nil)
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
	upstreamsWithKeys := 0

	for _, resp := range result.AllResults {
		if !resp.IsSuccess {
			continue
		}

		var keysResp dto.PublicKeysResponse
		if err := json.Unmarshal(resp.Body, &keysResp); err != nil {
			log.Printf("Warning: failed to parse public keys from %s: %v", resp.UpstreamID, err)
			continue
		}
		hasKeys := false
		// Merge profile property keys (deduplicate by public key value)
		for _, key := range keysResp.ProfilePropertyKeys {
			if strings.TrimSpace(key.PublicKey) != "" {
				hasKeys = true
				profileKeyMap[key.PublicKey] = key
			}
		}

		// Merge player certificate keys (deduplicate by public key value)
		for _, key := range keysResp.PlayerCertificateKeys {
			if strings.TrimSpace(key.PublicKey) != "" {
				hasKeys = true
				playerKeyMap[key.PublicKey] = key
			}
		}
		if hasKeys {
			upstreamsWithKeys++
		}
	}

	// Convert maps to slices
	for _, key := range profileKeyMap {
		mergedKeys.ProfilePropertyKeys = append(mergedKeys.ProfilePropertyKeys, key)
	}
	for _, key := range playerKeyMap {
		mergedKeys.PlayerCertificateKeys = append(mergedKeys.PlayerCertificateKeys, key)
	}

	if len(mergedKeys.ProfilePropertyKeys) == 0 && len(mergedKeys.PlayerCertificateKeys) == 0 {
		return nil, false, errors.New("no public keys retrieved from any upstream")
	}

	return mergedKeys, upstreamsWithKeys == len(u.upstreams), nil
}

// LookupByName queries a single player profile by username
func (u *upstreamService) LookupByName(ctx context.Context, username string) (*dto.UpstreamProfileResponse, error) {
	// Degraded mode check
	if u.degradedMode {
		log.Printf("Degraded mode: skipping upstream profile lookup by name for %s", username)
		return nil, nil
	}

	u.incrementRequestCounter()

	req := &UpstreamRequest{
		ID:          generateRequestID(),
		Timestamp:   time.Now(),
		Operation:   OpLookupByName,
		AggStrategy: RaceToSuccess,
		Deadline:    time.Now().Add(30 * time.Second),
	}

	// Acquire pool permit
	if err := u.pool.Acquire(ctx); err != nil {
		return nil, fmt.Errorf("failed to acquire pool permit: %w", err)
	}
	defer u.pool.Release()

	// Send concurrent requests
	result := u.requestAllUpstreams(ctx, req, func(upstream *UpstreamServiceState) (*UpstreamResponse, error) {
		// Use configured LookupByNameURL with placeholder replacement
		actualURL := util.ReplaceURLPlaceholders(upstream.LookupByNameURL, map[string]string{
			"username": username,
		})
		return u.doHTTPRequestWithFullURL(ctx, upstream, "GET", actualURL, nil)
	})

	// Log the request
	u.logRequest(req, result)

	if !result.IsSuccess {
		// Check if all upstreams returned 204 (not found)
		// In this case, it's not an error, just means the profile doesn't exist
		all204 := true
		for _, resp := range result.AllResults {
			if resp.StatusCode != http.StatusNoContent {
				all204 = false
				break
			}
		}
		if all204 && len(result.AllResults) > 0 {
			return nil, nil
		}
		return nil, result.Error
	}

	// Parse response
	var profile dto.UpstreamProfileResponse
	if err := json.Unmarshal(result.PrimaryResult.Body, &profile); err != nil {
		return nil, fmt.Errorf("failed to parse profile response: %w", err)
	}

	return &profile, nil
}

// LookupByUUID queries a single player profile by UUID
func (u *upstreamService) LookupByUUID(ctx context.Context, uuid string) (*dto.UpstreamProfileResponse, error) {
	// Degraded mode check
	if u.degradedMode {
		log.Printf("Degraded mode: skipping upstream profile lookup by UUID for %s", uuid)
		return nil, nil
	}

	u.incrementRequestCounter()

	req := &UpstreamRequest{
		ID:          generateRequestID(),
		Timestamp:   time.Now(),
		Operation:   OpLookupByUUID,
		AggStrategy: RaceToSuccess,
		Deadline:    time.Now().Add(30 * time.Second),
	}

	// Acquire pool permit
	if err := u.pool.Acquire(ctx); err != nil {
		return nil, fmt.Errorf("failed to acquire pool permit: %w", err)
	}
	defer u.pool.Release()

	// Send concurrent requests
	result := u.requestAllUpstreams(ctx, req, func(upstream *UpstreamServiceState) (*UpstreamResponse, error) {
		// Use configured LookupByUUIDURL with placeholder replacement
		actualURL := util.ReplaceURLPlaceholders(upstream.LookupByUUIDURL, map[string]string{
			"uuid": uuid,
		})
		return u.doHTTPRequestWithFullURL(ctx, upstream, "GET", actualURL, nil)
	})

	// Log the request
	u.logRequest(req, result)

	if !result.IsSuccess {
		// Check if all upstreams returned 204 (not found)
		// In this case, it's not an error, just means the profile doesn't exist
		all204 := true
		for _, resp := range result.AllResults {
			if resp.StatusCode != http.StatusNoContent {
				all204 = false
				break
			}
		}
		if all204 && len(result.AllResults) > 0 {
			return nil, nil
		}
		return nil, result.Error
	}

	// Parse response
	var profile dto.UpstreamProfileResponse
	if err := json.Unmarshal(result.PrimaryResult.Body, &profile); err != nil {
		return nil, fmt.Errorf("failed to parse profile response: %w", err)
	}

	return &profile, nil
}

// redactProxyForLog returns a proxy URL with userinfo stripped, suitable for logs.
// Returns "direct" for the empty input.
func redactProxyForLog(proxyURL string) string {
	return util.RedactProxyForLog(proxyURL)
}
