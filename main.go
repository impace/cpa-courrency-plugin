package main

/*
#include <stdint.h>
#include <stdlib.h>
typedef struct { void* ptr; size_t len; } cliproxy_buffer;
typedef int (*cliproxy_host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_host_free_fn)(void*, size_t);
typedef struct { uint32_t abi_version; void* host_ctx; cliproxy_host_call_fn call; cliproxy_host_free_fn free_buffer; } cliproxy_host_api;
typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);
typedef struct { uint32_t abi_version; cliproxy_plugin_call_fn call; cliproxy_plugin_free_fn free_buffer; cliproxy_plugin_shutdown_fn shutdown; } cliproxy_plugin_api;
extern int cliproxyPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cliproxyPluginFree(void*, size_t);
extern void cliproxyPluginShutdown(void);

static const cliproxy_host_api* stored_host;
static void store_host_api(const cliproxy_host_api* host) { stored_host = host; }
static void clear_host_api(void) { stored_host = NULL; }
static int call_host_api(const char* method, const uint8_t* request, size_t request_len, cliproxy_buffer* response) {
	if (stored_host == NULL || stored_host->call == NULL) return 1;
	return stored_host->call(stored_host->host_ctx, method, request, request_len, response);
}
static void free_host_buffer(void* ptr, size_t len) {
	if (stored_host != NULL && stored_host->free_buffer != NULL && ptr != NULL) stored_host->free_buffer(ptr, len);
}
*/
import "C"

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const pluginID = "cpa-account-concurrency-impace"

// authorityCallTimeout bounds release/snapshot calls that are not
// already covered by the request admission wait timeout.  A lost authority
// must never leave a callback blocked forever.
const authorityCallTimeout = 2 * time.Second
const schedulerReservationTTL = 5 * time.Second
const requestStateTTL = 10 * time.Minute
const maintenanceInterval = 250 * time.Millisecond
const requestPruneBatch = 1024
const maxRequestStates = 65536
const reservationRequestHeader = "X-Cpa-Concurrency-Request-Id"

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}
type envelopeError struct {
	Code       string `json:"code"`
	Class      string `json:"class,omitempty"`
	Message    string `json:"message"`
	Retryable  bool   `json:"retryable,omitempty"`
	HTTPStatus int    `json:"http_status,omitempty"`
	RetryAfter int    `json:"retry_after,omitempty"`
}
type lifecycleRequest struct {
	ConfigYAML    []byte `json:"config_yaml"`
	SchemaVersion uint32 `json:"schema_version"`
}

type quiesceRequest struct {
	DeadlineUnixNano int64 `json:"deadline_unix_nano,omitempty"`
}
type registration struct {
	SchemaVersion uint32                   `json:"schema_version"`
	Metadata      pluginapi.Metadata       `json:"metadata"`
	Capabilities  registrationCapabilities `json:"capabilities"`
}
type registrationCapabilities struct {
	Scheduler                           bool `json:"scheduler"`
	SchedulerAcrossPriorities           bool `json:"scheduler_across_priorities"`
	RequestInterceptor                  bool `json:"request_interceptor"`
	RequestInterceptorEnforcesAdmission bool `json:"request_interceptor_enforces_admission"`
	RequestLifecyclePlugin              bool `json:"request_lifecycle_plugin"`
	ManagementAPI                       bool `json:"management_api"`
}

type managementRegistrationPayload struct {
	Routes    []pluginapi.ManagementRoute `json:"routes,omitempty"`
	Resources []pluginapi.ResourceRoute   `json:"resources,omitempty"`
}

type concurrencySnapshot struct {
	ConfiguredLimit   int                `json:"-"`
	WarmReserved      int                `json:"-"`
	InFlight          int                `json:"-"`
	WarmInFlight      int                `json:"-"`
	GeneralInFlight   int                `json:"-"`
	GeneralCapacity   int                `json:"-"`
	AvailableCapacity int                `json:"-"`
	Authority         string             `json:"authority"`
	AuthorityState    string             `json:"authority_state"`
	CapacityState     string             `json:"-"`
	AccountsInUse     int                `json:"-"`
	Empty             bool               `json:"-"`
	LastRefresh       time.Time          `json:"last_refresh"`
	Stale             bool               `json:"stale"`
	Error             string             `json:"error,omitempty"`
	MetadataWarning   string             `json:"metadata_warning,omitempty"`
	Accounts          []AccountUsage     `json:"accounts,omitempty"`
	Summary           concurrencySummary `json:"summary,omitempty"`
}

type concurrencySummary struct {
	Label        string           `json:"label"`
	Total        totalUsageMetric `json:"total"`
	WarmReserved warmUsageMetric  `json:"warm_reserved"`
}

type totalUsageMetric struct {
	InFlight int `json:"in_flight"`
	Limit    int `json:"limit"`
}

type warmUsageMetric struct {
	InFlight int `json:"in_flight"`
	Reserved int `json:"reserved"`
}

const (
	managementUsagePath = "/plugins/" + pluginID + "/usage"
	runtimeConfigPath   = "/plugins/" + pluginID + "/runtime-config"
	managementUIPath    = "/ui"
	accountLimitsUIPath = "/account-limits"
)

type managementHandler struct{}

type hostAuthListResponse struct {
	Files []pluginapi.HostAuthFileEntry `json:"files"`
}

type hostAuthListCallResult struct {
	raw  []byte
	code int
}

type hostAuthListCallState struct {
	mu            sync.Mutex
	inFlight      bool
	activeWorkers int
	done          chan struct{}
	retiring      bool
}

var (
	hostAuthCallState hostAuthListCallState
	hostAuthInvoker   = invokeHostAuthList
	hostAuthTimeout   = authorityCallTimeout
)

// invokeHostAuthList performs the stock callback and copies only its bounded
// response bytes before returning. The caller runs it in a worker so a host
// callback that never returns cannot hold a management request open forever.
func invokeHostAuthList() hostAuthListCallResult {
	return invokeHostAuthMetadata(pluginabi.MethodHostAuthList)
}

func invokeHostAuthMetadata(methodName string) hostAuthListCallResult {
	method := C.CString(methodName)
	defer C.free(unsafe.Pointer(method))
	payload := []byte(`{}`)
	payloadPtr := C.CBytes(payload)
	if payloadPtr == nil {
		return hostAuthListCallResult{code: -1}
	}
	defer C.free(payloadPtr)
	var response C.cliproxy_buffer
	callCode := C.call_host_api(method, (*C.uint8_t)(payloadPtr), C.size_t(len(payload)), &response)
	if response.ptr == nil || response.len == 0 {
		return hostAuthListCallResult{code: int(callCode)}
	}
	defer C.free_host_buffer(response.ptr, response.len)
	return hostAuthListCallResult{raw: C.GoBytes(response.ptr, C.int(response.len)), code: int(callCode)}
}

// callHostAuthMetadata shares the bounded worker and lifecycle fence between
// read-only metadata callbacks. Neither callback reads credential JSON.
func callHostAuthMetadata(invoker func() hostAuthListCallResult) (json.RawMessage, error) {
	hostAuthCallState.mu.Lock()
	if hostAuthCallState.inFlight || hostAuthCallState.retiring {
		hostAuthCallState.mu.Unlock()
		return nil, errors.New("host auth list callback still pending")
	}
	hostAuthCallState.inFlight = true
	hostAuthCallState.activeWorkers++
	workerDone := make(chan struct{})
	hostAuthCallState.done = workerDone
	hostAuthCallState.mu.Unlock()

	done := make(chan hostAuthListCallResult, 1)
	go func() {
		hostAuthCallState.mu.Lock()
		if hostAuthCallState.retiring {
			hostAuthCallState.inFlight = false
			hostAuthCallState.activeWorkers--
			if hostAuthCallState.done == workerDone {
				hostAuthCallState.done = nil
			}
			close(workerDone)
			hostAuthCallState.mu.Unlock()
			done <- hostAuthListCallResult{code: -1}
			return
		}
		hostAuthCallState.mu.Unlock()

		result := invoker()
		hostAuthCallState.mu.Lock()
		hostAuthCallState.inFlight = false
		hostAuthCallState.activeWorkers--
		if hostAuthCallState.done == workerDone {
			hostAuthCallState.done = nil
		}
		close(workerDone)
		hostAuthCallState.mu.Unlock()
		done <- result
	}()
	var result hostAuthListCallResult
	select {
	case result = <-done:
	case <-time.After(hostAuthTimeout):
		return nil, errors.New("host auth list callback timed out")
	}
	if result.code != 0 {
		return nil, fmt.Errorf("host auth list callback failed (code=%d)", result.code)
	}
	if len(result.raw) == 0 {
		return nil, errors.New("host auth list unavailable")
	}
	var env envelope
	if err := json.Unmarshal(result.raw, &env); err != nil {
		return nil, fmt.Errorf("decode host auth list response: %w", err)
	}
	if !env.OK {
		if env.Error != nil {
			return nil, fmt.Errorf("host auth list: %s", env.Error.Message)
		}
		return nil, errors.New("host auth list failed")
	}
	return env.Result, nil
}

// hostAuthMetadata uses CPA's redacted auth-file listing, retaining its existing
// availability checks. Configured API-key accounts use a separate runtime index.
func hostAuthMetadata() (map[string]pluginapi.HostAuthFileEntry, error) {
	entries, err := hostAuthFiles()
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, errors.New("host auth list returned no entries")
	}
	byKey := make(map[string]pluginapi.HostAuthFileEntry, len(entries))
	for _, entry := range entries {
		if authEntryUnavailable(entry) {
			continue
		}
		id := hostAuthEntryID(entry)
		if id == "" {
			return nil, errors.New("host auth list returned malformed entry")
		}
		byKey[accountKey("cpa", id)] = entry
	}
	return byKey, nil
}

// hostAuthFiles retains explicit unavailable statuses for the usage page. The
// runtime policy, rather than the host's file index, determines its row set.
func hostAuthFiles() ([]pluginapi.HostAuthFileEntry, error) {
	raw, err := callHostAuthMetadata(hostAuthInvoker)
	if err != nil {
		return nil, err
	}
	var listed hostAuthListResponse
	if err := json.Unmarshal(raw, &listed); err != nil {
		return nil, fmt.Errorf("decode host auth metadata: %w", err)
	}
	if listed.Files == nil {
		return nil, errors.New("host auth list unavailable")
	}
	return listed.Files, nil
}

func hostAuthEntryID(entry pluginapi.HostAuthFileEntry) string {
	if id := canonicalAuthID(entry.ID); id != "" {
		return id
	}
	// CPA's stock disk fallback has no runtime ID; Name is the auth filename.
	return canonicalAuthID(entry.Name)
}

// authEntryUnavailable is intentionally based only on explicit host status
// metadata. Names, IDs, labels, paths, and credential contents are never
// consulted when marking an account unavailable.
func authEntryUnavailable(entry pluginapi.HostAuthFileEntry) bool {
	if entry.Disabled || entry.Unavailable {
		return true
	}
	if !entry.NextRetryAfter.IsZero() && entry.NextRetryAfter.After(time.Now()) {
		return true
	}
	status := strings.ToLower(strings.TrimSpace(entry.Status))
	message := strings.ToLower(strings.TrimSpace(entry.StatusMessage))
	for _, value := range []string{status, message} {
		if explicitUnavailableStatus(value) {
			return true
		}
	}
	return false
}

func explicitUnavailableStatus(value string) bool {
	if value == "" {
		return false
	}
	// Status messages are structured metadata supplied by the host. Match
	// authentication failures and explicit unusable states, including HTTP 401,
	// without applying any heuristic to account names or filenames.
	for _, token := range []string{"disabled", "unavailable", "unauthorized", "unauthorised", "unauthenticated", "authentication failed", "authentication failure", "authentication_failure", "authentication_error", "authentication_required", "auth failed", "auth_failure", "auth_error", "auth_required", "invalid credential", "invalid_credentials", "login required", "login_required", "not ready", "not_ready", "unusable", "cannot use", "cannot_use", "no credentials", "missing credential", "reauth", "relogin", "re-login", "reauthorize", "re-authorize", "forbidden", "rate limited", "rate_limited", "quota exhausted", "quota_exhausted", "suspended", "revoked", "401", "403", "429"} {
		if strings.Contains(value, token) {
			return true
		}
	}
	for _, token := range []string{"error", "failed", "failure", "cooldown", "cooling", "blocked", "expired", "revoked", "degraded"} {
		if value == token || strings.HasPrefix(value, token+" ") || strings.HasPrefix(value, token+":") || strings.HasPrefix(value, token+"_") || strings.HasPrefix(value, token+"-") {
			return true
		}
	}
	return false
}

// retireHostAuthWorker fences new host callbacks and joins the sole callback
// worker. The management timeout remains bounded; lifecycle transitions wait
// for a timed-out callback before CPA can release the host API or unload us.
func retireHostAuthWorker() {
	hostAuthCallState.mu.Lock()
	hostAuthCallState.retiring = true
	workerDone := hostAuthCallState.done
	hostAuthCallState.mu.Unlock()
	if workerDone != nil {
		<-workerDone
	}
}

func resumeHostAuthWorker() {
	hostAuthCallState.mu.Lock()
	hostAuthCallState.retiring = false
	hostAuthCallState.mu.Unlock()
}

func accountLabel(key string, metadata map[string]pluginapi.HostAuthFileEntry) string {
	entry, ok := metadata[key]
	if ok {
		if email := strings.TrimSpace(entry.Email); email != "" {
			return email
		}
		if name := strings.TrimSpace(entry.Name); name != "" {
			return name
		}
	}
	return "Account"
}

func managementRegistrationResponse() managementRegistrationPayload {
	return managementRegistrationPayload{
		Routes: []pluginapi.ManagementRoute{{Method: http.MethodGet, Path: managementUsagePath}, {Method: http.MethodGet, Path: runtimeConfigPath}, {Method: http.MethodGet, Path: runtimeAccountsPath},
			{Method: http.MethodGet, Path: diagnosticsPath}, {Method: http.MethodPost, Path: diagnosticsPath}, {Method: http.MethodGet, Path: diagnosticsExportPath}},
		Resources: []pluginapi.ResourceRoute{
			{Path: managementUIPath, Menu: "账号并发控制", Description: "查看并发用量并管理账号上限"},
			{Path: accountLimitsUIPath, Description: "选择认证文件或 AI 提供商账号并设置独立并发上限"},
		},
	}
}

func (managementHandler) HandleManagement(ctx context.Context, req pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
	// CPA sends the full management path; direct callers may use the registered path.
	req.Path = strings.TrimPrefix(req.Path, "/v0/management")
	req.Path = strings.TrimPrefix(req.Path, "/v8/management")
	if req.Path == diagnosticsPath || req.Path == diagnosticsExportPath {
		return diagnosticsManagement(req)
	}
	if req.Method == http.MethodGet && (req.Path == accountLimitsUIPath || strings.HasSuffix(req.Path, accountLimitsUIPath)) {
		return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Headers: http.Header{"Content-Type": []string{"text/html; charset=utf-8"}, "Cache-Control": []string{"no-store"}}, Body: []byte(accountLimitsHTML)}, nil
	}
	if req.Path == managementUIPath || strings.HasSuffix(req.Path, managementUIPath) {
		return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Headers: http.Header{"Content-Type": []string{"text/html; charset=utf-8"}, "Cache-Control": []string{"no-store"}}, Body: []byte(managementHTMLAuthenticated)}, nil
	}
	if req.Method != http.MethodGet {
		return pluginapi.ManagementResponse{StatusCode: http.StatusMethodNotAllowed, Headers: http.Header{"Allow": []string{http.MethodGet}, "Content-Type": []string{"application/json"}}, Body: []byte(`{"error":"method_not_allowed"}`)}, nil
	}
	if req.Path == runtimeAccountsPath {
		return runtimeAccountsManagementResponse()
	}
	if req.Path == runtimeConfigPath {
		state.mu.Lock()
		cfg := state.cfg
		ready := !state.stopping && !state.uncertain && state.authority != nil
		state.mu.Unlock()
		body, err := json.Marshal(map[string]any{"plugin_id": pluginID, "ready": ready, "enabled": cfg.Enabled, "account_limits": cfg.AccountLimits, "warm_reserved_slots": cfg.WarmReservedSlots, "authority": cfg.Authority})
		return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Headers: http.Header{"Content-Type": []string{"application/json"}, "Cache-Control": []string{"no-store"}}, Body: body}, err
	}
	snapshot := readConcurrencySnapshot(ctx)
	body, err := json.Marshal(snapshot)
	if err != nil {
		return pluginapi.ManagementResponse{}, err
	}
	return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Headers: http.Header{"Content-Type": []string{"application/json"}, "Cache-Control": []string{"no-store"}}, Body: body}, nil
}

func readConcurrencySnapshot(ctx context.Context) concurrencySnapshot {
	state.gate.RLock()
	defer state.gate.RUnlock()
	state.mu.Lock()
	cfg, authority, uncertain, stopping := state.cfg, state.authority, state.uncertain, state.stopping
	state.mu.Unlock()
	s := concurrencySnapshot{ConfiguredLimit: cfg.MaxConcurrency, WarmReserved: cfg.WarmReservedSlots, GeneralCapacity: maxInt(0, cfg.MaxConcurrency-cfg.WarmReservedSlots), Authority: cfg.Authority, AuthorityState: "available", CapacityState: "available", LastRefresh: time.Now().UTC()}
	if stopping || uncertain || authority == nil {
		s.AuthorityState = "unavailable"
		s.CapacityState = "unavailable"
		s.Stale = true
		s.Error = "concurrency authority unavailable"
		return s
	}
	if local, ok := authority.(*localAuthority); ok {
		u, accounts, err := local.AggregateSnapshot(ctx, cfg.MaxConcurrency, cfg.WarmReservedSlots)
		if err != nil {
			s.AuthorityState, s.Stale, s.Error = "unavailable", true, "concurrency authority unavailable"
			return s
		}
		s.InFlight, s.WarmInFlight, s.AccountsInUse = u.InFlight, u.WarmFlight, accounts
	}
	accounts, usage, metadataWarning, usageErr := configuredAccountSnapshots(ctx, authority, cfg)
	if usageErr != nil {
		s.Stale = true
		s.Error = "concurrency authority unavailable"
		s.AuthorityState = "unavailable"
		s.CapacityState = "unavailable"
	} else {
		s.Accounts = accounts
		s.InFlight, s.WarmInFlight, s.AccountsInUse = usage.InFlight, usage.WarmFlight, countActiveAccounts(accounts)
		s.Summary = summaryFromAccounts(accounts)
		s.MetadataWarning = metadataWarning
	}
	if !s.Stale {
		s.GeneralInFlight = maxInt(0, s.InFlight-s.WarmInFlight)
		s.Empty = s.InFlight == 0
		if s.Empty {
			s.CapacityState = "empty"
		}
	}
	return s
}

func summaryFromAccounts(accounts []AccountUsage) concurrencySummary {
	summary := concurrencySummary{Label: "All configured accounts"}
	for _, account := range accounts {
		summary.Total.InFlight += account.InFlight
		summary.Total.Limit += account.Limit
		summary.WarmReserved.InFlight += account.WarmFlight
		summary.WarmReserved.Reserved += account.Reserved
	}
	return summary
}

func countActiveAccounts(accounts []AccountUsage) int {
	count := 0
	for _, account := range accounts {
		if account.InFlight > 0 {
			count++
		}
	}
	return count
}

type managementRPCRequest struct {
	pluginapi.ManagementRequest
}

func handleManagement(raw []byte) ([]byte, error) {
	var req managementRPCRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	resp, err := (managementHandler{}).HandleManagement(context.Background(), req.ManagementRequest)
	if err != nil {
		return nil, err
	}
	return okEnvelope(resp)
}

type pluginConfig struct {
	Enabled           bool          `yaml:"enabled"`
	MaxConcurrency    int           `yaml:"max_concurrency"` // 仅兼容读取旧配置，不再作为兜底上限。
	AccountLimits     accountLimits `yaml:"account_limits"`
	WarmReservedSlots int           `yaml:"warm_reserved_slots"`
	WaitTimeout       time.Duration `yaml:"wait_timeout"`
	Authority         string        `yaml:"authority"`
}

type pendingReservation struct {
	authID    string
	lease     Lease
	expiresAt time.Time
}

type pluginState struct {
	mu              sync.Mutex
	gate            sync.RWMutex // serializes shutdown/reconfigure against callbacks
	cfg             pluginConfig
	authority       Authority
	leases          map[string]Lease
	bound           map[string]string
	requests        map[string]*requestLifecycle
	idleRequests    list.List
	pending         map[string]pendingReservation // keyed by host execution RequestID
	maintenanceStop chan struct{}
	maintenanceDone chan struct{}
	admissions      int
	stopping        bool
	uncertain       bool
	reloadFence     bool
}

type requestLifecycle struct {
	mu        sync.Mutex
	users     int           // protected by state.mu; prevents pruning callbacks in progress
	idle      *list.Element // protected by state.mu
	started   bool          // before-auth supplied this host execution ID
	terminal  bool
	completed bool
	lease     Lease
	bound     string
	selected  string // 调度器本次尝试选中的账号，包含未配置限制的账号。
}

// postAuthInterceptRequest is the wire shape used by the post-auth
// interception callback.  The stock CPA host identifies the selected auth in
// Metadata["selected_auth_id"]; AuthID is retained here only as an optional
// compatibility field for host variants that added that convenience field.
// Keeping this shape local means the plugin also builds against the stock SDK,
// where RequestInterceptRequest has no AuthID member.
type postAuthInterceptRequest struct {
	RequestID string          `json:"RequestID"`
	AuthID    json.RawMessage `json:"AuthID"`
	Headers   http.Header     `json:"Headers"`
	Body      []byte          `json:"Body"`
	Metadata  map[string]any  `json:"Metadata"`
}

var localAuthorityShared = newLocalAuthority()
var state = pluginState{cfg: defaultConfig(), authority: localAuthorityShared, leases: make(map[string]Lease), bound: make(map[string]string), requests: make(map[string]*requestLifecycle), pending: make(map[string]pendingReservation)}

func defaultConfig() pluginConfig {
	return pluginConfig{Enabled: true, MaxConcurrency: defaultLimit, WarmReservedSlots: 0, WaitTimeout: defaultWait, Authority: "local"}
}

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if plugin == nil {
		return 1
	}
	state.gate.Lock()
	defer state.gate.Unlock()
	retireHostAuthWorker()
	C.store_host_api(host)
	resumeHostAuthWorker()
	plugin.abi_version = C.uint32_t(pluginabi.ABIVersion)
	plugin.call = C.cliproxy_plugin_call_fn(C.cliproxyPluginCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.cliproxyPluginFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.cliproxyPluginShutdown)
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, request *C.uint8_t, requestLen C.size_t, response *C.cliproxy_buffer) C.int {
	if response != nil {
		response.ptr = nil
		response.len = 0
	}
	if method == nil {
		writeResponse(response, errorEnvelope("invalid_method", "method is required"))
		return 1
	}
	var raw []byte
	if request != nil && requestLen > 0 {
		raw = C.GoBytes(unsafe.Pointer(request), C.int(requestLen))
	}
	out, err := handleMethod(C.GoString(method), raw)
	if err != nil {
		var admission *AdmissionError
		if errors.As(err, &admission) {
			writeResponse(response, typedErrorEnvelope(admission.Code, admission.Message, admission.Retryable(), admission.StatusCode(), admission.RetryAfter))
		} else {
			writeResponse(response, errorEnvelope("plugin_error", err.Error()))
		}
		return 1
	}
	writeResponse(response, out)
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, _ C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {
	state.gate.Lock()
	defer state.gate.Unlock()
	schedulerDiagnostics.clear()
	mixedRotation.clear()
	stopMaintenance()
	retireHostAuthWorker()
	defer C.clear_host_api()
	state.mu.Lock()
	leases := make([]Lease, 0, len(state.leases))
	for _, lease := range state.leases {
		leases = append(leases, lease)
	}
	pending := drainPendingLocked()
	authority := state.authority
	state.stopping = true
	if len(leases) > 0 {
		state.uncertain = true
		state.reloadFence = true
	}
	requests := make([]*requestLifecycle, 0, len(state.requests))
	for _, rs := range state.requests {
		requests = append(requests, rs)
	}
	state.mu.Unlock()
	for _, rs := range requests {
		rs.mu.Lock()
		rs.mu.Unlock()
	}
	for _, lease := range append(leases, pending...) {
		if authority != nil {
			ctx, cancel := boundedAuthorityContext()
			_ = authority.Release(ctx, lease)
			cancel()
		}
	}
	// Authority release above is the single ownership transition. Keep request
	// records so late completion callbacks can clear the reload fence, but do
	// not ask the authority to release the same token a second time.
	for _, rs := range requests {
		rs.mu.Lock()
		rs.lease = Lease{}
		rs.bound = ""
		rs.mu.Unlock()
	}
}

func handleMethod(method string, raw []byte) ([]byte, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		if err := configure(raw); err != nil {
			return nil, err
		}
		return okEnvelope(pluginRegistration())
	case pluginabi.MethodPluginQuiesce:
		if err := quiesce(raw); err != nil {
			return nil, err
		}
		return okEnvelope(struct{}{})
	case pluginabi.MethodSchedulerPick:
		return schedulerPick(raw)
	case pluginabi.MethodRequestInterceptBefore:
		return interceptBefore(raw)
	case pluginabi.MethodRequestInterceptAfter:
		return interceptAfter(raw)
	case pluginabi.MethodRequestComplete:
		return complete(raw)
	case pluginabi.MethodManagementRegister:
		return okEnvelope(managementRegistrationResponse())
	case pluginabi.MethodManagementHandle:
		return handleManagement(raw)
	default:
		return errorEnvelope("unknown_method", "unknown method: "+method), nil
	}
}

// quiesce fences new admission on this instance and waits for every lease it
// owns to complete. It intentionally does not take state.gate: completion
// callbacks must remain able to drain existing leases while new callbacks see
// state.stopping and fail closed. A timeout leaves the instance fenced and
// authoritative; the host must not replace it.
func quiesce(raw []byte) error {
	schedulerDiagnostics.stop("plugin_stopping")
	deadline := time.Now().Add(authorityCallTimeout)
	if len(raw) > 0 {
		var req quiesceRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return err
		}
		if req.DeadlineUnixNano > 0 {
			deadline = time.Unix(0, req.DeadlineUnixNano)
		}
	}
	state.mu.Lock()
	state.stopping = true
	if len(state.leases) > 0 || state.admissions > 0 || pendingReservationCountLocked() > 0 {
		state.reloadFence = true
	}
	state.mu.Unlock()
	for {
		state.mu.Lock()
		admissions := state.admissions
		state.mu.Unlock()
		if admissions == 0 {
			break
		}
		if time.Now().After(deadline) {
			state.mu.Lock()
			state.reloadFence = true
			state.mu.Unlock()
			return context.DeadlineExceeded
		}
		time.Sleep(defaultPollInterval)
	}
	state.mu.Lock()
	authority := state.authority
	state.mu.Unlock()
	if err := releasePendingReservations(authority); err != nil {
		state.mu.Lock()
		state.uncertain = true
		state.reloadFence = true
		state.mu.Unlock()
		return err
	}
	for {
		state.mu.Lock()
		remaining := len(state.leases)
		state.mu.Unlock()
		if remaining == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			state.mu.Lock()
			state.reloadFence = true
			state.mu.Unlock()
			return context.DeadlineExceeded
		}
		time.Sleep(defaultPollInterval)
	}
}

func beginAdmission() error {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.stopping || state.uncertain || state.authority == nil {
		return &AdmissionError{Code: "account_concurrency_authority_unavailable", HTTPStatus: http.StatusServiceUnavailable, RetryAfter: defaultRetryAfter, Message: "concurrency authority unavailable", Authority: true}
	}
	startMaintenanceLocked()
	state.admissions++
	return nil
}

func endAdmission() {
	state.mu.Lock()
	if state.admissions > 0 {
		state.admissions--
	}
	state.mu.Unlock()
}

func pendingReservationCountLocked() int {
	return len(state.pending)
}

func drainPendingLocked() []Lease {
	leases := make([]Lease, 0, pendingReservationCountLocked())
	for requestID, reservation := range state.pending {
		leases = append(leases, reservation.lease)
		delete(state.pending, requestID)
	}
	return leases
}

func reservePending(requestID, authID string, lease Lease) {
	state.mu.Lock()
	state.pending[requestID] = pendingReservation{authID: authID, lease: lease, expiresAt: time.Now().Add(schedulerReservationTTL)}
	state.mu.Unlock()
}

func popPending(requestID string) (pendingReservation, bool) {
	state.mu.Lock()
	defer state.mu.Unlock()
	reservation, ok := state.pending[requestID]
	delete(state.pending, requestID)
	return reservation, ok
}

func takePending(requestID, authID string) (pendingReservation, bool, error) {
	state.mu.Lock()
	defer state.mu.Unlock()
	reservation, ok := state.pending[requestID]
	if ok && reservation.authID != authID {
		// A stale callback for another account must not destroy the current
		// attempt's reservation. Only its actual post-auth callback may take it.
		return pendingReservation{}, false, requestIdentityError()
	}
	delete(state.pending, requestID)
	return reservation, ok, nil
}

func releaseRequestLease(authority Authority, requestID string, rs *requestLifecycle) error {
	if rs.lease.Token == "" {
		return nil
	}
	if err := releaseLeases(authority, []Lease{rs.lease}); err != nil {
		return err
	}
	state.mu.Lock()
	delete(state.leases, requestID)
	delete(state.bound, requestID)
	state.mu.Unlock()
	rs.lease, rs.bound = Lease{}, ""
	return nil
}

func releaseRequestPending(authority Authority, requestID string) error {
	if reservation, ok := popPending(requestID); ok {
		return releaseLeases(authority, []Lease{reservation.lease})
	}
	return nil
}

func releaseLeases(authority Authority, leases []Lease) error {
	for _, lease := range leases {
		if authority == nil {
			return ErrAuthorityUnavailable
		}
		ctx, cancel := boundedAuthorityContext()
		err := authority.Release(ctx, lease)
		cancel()
		if err != nil {
			markAuthorityUncertain()
			return err
		}
	}
	return nil
}

func expirePendingReservations(authority Authority, now time.Time) error {
	state.mu.Lock()
	var expired []Lease
	for requestID, reservation := range state.pending {
		if !now.Before(reservation.expiresAt) {
			expired = append(expired, reservation.lease)
			delete(state.pending, requestID)
		}
	}
	state.mu.Unlock()
	return releaseLeases(authority, expired)
}

func releasePendingReservations(authority Authority) error {
	state.mu.Lock()
	leases := drainPendingLocked()
	state.mu.Unlock()
	return releaseLeases(authority, leases)
}

func configure(raw []byte) error {
	state.gate.Lock()
	defer state.gate.Unlock()
	retireHostAuthWorker()
	defer resumeHostAuthWorker()
	var req lifecycleRequest
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			return err
		}
	}
	if req.SchemaVersion != 0 && req.SchemaVersion < 2 {
		return fmt.Errorf("CPA schema version 2 or newer is required")
	}
	cfg := defaultConfig()
	if len(req.ConfigYAML) > 0 {
		if err := yaml.Unmarshal(req.ConfigYAML, &cfg); err != nil {
			return err
		}
	}
	if cfg.WarmReservedSlots < 0 {
		return fmt.Errorf("warm_reserved_slots must not be negative")
	}
	if err := cfg.normalizeAccountLimits(); err != nil {
		return err
	}
	if cfg.WaitTimeout < 0 {
		return fmt.Errorf("wait_timeout must not be negative")
	}
	if cfg.WaitTimeout == 0 {
		cfg.WaitTimeout = defaultWait
	}
	cfg.Authority = strings.ToLower(strings.TrimSpace(cfg.Authority))
	if cfg.Authority == "" {
		cfg.Authority = "local"
	}
	if cfg.Authority != "local" {
		return fmt.Errorf("this fork supports only authority: local")
	}
	state.mu.Lock()
	state.stopping = false
	// A shutdown fence must survive reconfiguration until late completions drain.
	if len(state.leases) == 0 && len(state.pending) == 0 {
		state.uncertain = false
		state.reloadFence = false
	}
	schedulerDiagnostics.stop("configuration_changed")
	mixedRotation.clear()
	state.cfg = cfg
	state.authority = localAuthorityShared
	state.mu.Unlock()
	return nil
}

func pluginRegistration() registration {
	return registration{SchemaVersion: pluginabi.SchemaVersion, Metadata: pluginapi.Metadata{Name: pluginID, Version: "0.1.10", Author: "impace", GitHubRepository: "https://github.com/impace/cpa-courrency-plugin", ConfigFields: []pluginapi.ConfigField{
		// CPA's ConfigField has no read-only attribute. The account map is managed
		// by the dedicated editor instead of exposing a second generic input.
		{Name: "warm_reserved_slots", Type: pluginapi.ConfigFieldTypeInteger, Description: "为热请求预留的并发名额，默认 0，表示冷热请求共享全部名额；非零值必须小于每个账号的实际并发上限。账号名单请在“账号并发配置”页面管理。"},
		{Name: "wait_timeout", Type: pluginapi.ConfigFieldTypeString, Description: "各优先级均满额时的准入等待窗口，例如 50ms；默认 50ms，不能为负数。调度等待另受 2s 回调上限及 64 个等待者限制。"},
		{Name: "authority", Type: pluginapi.ConfigFieldTypeEnum, EnumValues: []string{"local"}, Description: "并发计数范围，仅支持 local（当前 CPA 进程内）；多个 CPA 进程之间不共享计数。"},
	}}, Capabilities: registrationCapabilities{Scheduler: true, SchedulerAcrossPriorities: true, RequestInterceptor: true, RequestInterceptorEnforcesAdmission: true, RequestLifecyclePlugin: true, ManagementAPI: true}}
}

func schedulerPick(raw []byte) (out []byte, resultErr error) {
	state.gate.RLock()
	defer state.gate.RUnlock()
	var req pluginapi.SchedulerPickRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	requestID := strings.TrimSpace(http.Header(req.Options.Headers).Get(reservationRequestHeader))
	state.mu.Lock()
	cfg, authority := state.cfg, state.authority
	tracked := state.requests[requestID] != nil
	state.mu.Unlock()
	trace := schedulerDiagnostics.begin("scheduler", requestID)
	defer func() { trace.finish(resultErr) }()
	if (!cfg.Enabled || len(cfg.AccountLimits) == 0) && !tracked {
		trace.decide("plugin_disabled_or_empty_policy", "", false)
		return okEnvelope(pluginapi.SchedulerPickResponse{Handled: false})
	}
	if err := beginAdmission(); err != nil {
		return nil, err
	}
	defer endAdmission()
	rs, err := retainRequest(requestID, false)
	if err != nil {
		return nil, err
	}
	defer releaseRequest(requestID, rs)
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if !rs.started || rs.terminal {
		return nil, requestIdentityError()
	}
	trace.previousAttempt(rs.bound, rs.lease.Token != "")
	// A new scheduler call starts a new attempt after the previous upstream
	// attempt ended. Release its slot before ranking, including same-account retry.
	if err := releaseRequestLease(authority, requestID, rs); err != nil {
		return nil, authorityError(err)
	}
	if err := releaseRequestPending(authority, requestID); err != nil {
		return nil, authorityError(err)
	}
	rs.selected = ""
	if !cfg.Enabled || len(cfg.AccountLimits) == 0 {
		trace.decide("plugin_disabled_or_empty_policy", "", false)
		return okEnvelope(pluginapi.SchedulerPickResponse{Handled: false})
	}
	ids := make([]string, 0, len(req.Candidates))
	priorities := make(map[string]int, len(req.Candidates))
	highestPriority, hasPriority := 0, false
	for _, c := range req.Candidates {
		if id := canonicalAuthID(c.ID); id != "" {
			if _, ok := priorities[id]; ok {
				continue
			}
			priorities[id] = c.Priority
			ids = append(ids, id)
			if !hasPriority || c.Priority > highestPriority {
				highestPriority, hasPriority = c.Priority, true
			}
		}
	}
	trace.candidatesWithPriorities(ids, cfg, priorities, highestPriority, hasPriority)
	allIDs := ids
	// Preserve lower tiers for capacity failover; every new attempt starts at the
	// highest tier. The host remains responsible for supplying eligible accounts.
	tiers := candidatePriorityTiers(ids, priorities)
	if len(tiers) > 0 {
		ids = tiers[0]
	}
	if len(ids) == 0 {
		return nil, &AdmissionError{Code: "account_concurrency_limit", HTTPStatus: http.StatusServiceUnavailable, RetryAfter: defaultRetryAfter, Message: "no protected account is available"}
	}
	protected, unlisted := false, false
	for _, id := range ids {
		if cfg.limitFor(id) > 0 {
			protected = true
		} else {
			unlisted = true
		}
	}
	if !protected {
		// 该候选池完全不受限，保留 CPA 原有选择策略。
		trace.decide("no_limited_candidate_host_selects", "", false)
		return okEnvelope(pluginapi.SchedulerPickResponse{Handled: false})
	}
	hint, strict, warm := affinityHint(req.Options.Metadata)
	trace.affinity(hint, strict, warm)
	if warm && hint != "" {
		matched := false
		for _, id := range allIDs {
			if id == hint {
				if cfg.limitFor(id) == 0 {
					rs.selected = id
					trace.decide("unlisted_warm_affinity", id, true)
					return okEnvelope(pluginapi.SchedulerPickResponse{Handled: true, AuthID: id})
				}
				matched = true
				break
			}
		}
		if !matched {
			warm = false
		}
	}
	class := classCold
	if warm {
		class = classWarm
	}
	trace.affinity(hint, strict, warm)
	ctx, cancel := boundedAuthorityContext()
	defer cancel()
	if strict && hint != "" {
		for _, id := range allIDs {
			if id == hint {
				trace.decide("strict_affinity", "", true)
				_, lease, err := waitForSchedulerCapacity(ctx, cfg.WaitTimeout, trace, func(attemptCtx context.Context) (string, Lease, error) {
					lease, err := authority.TryAcquire(attemptCtx, accountKey("cpa", id), cfg.limitFor(id), cfg.WarmReservedSlots, class)
					trace.reserve(id, err)
					return id, lease, err
				})
				if err != nil {
					var capacity *AdmissionError
					if errors.As(err, &capacity) && capacity.Code == "account_concurrency_limit" {
						return nil, err
					}
					return nil, authorityError(err)
				}
				reservePending(requestID, id, lease)
				rs.selected = id
				if trace != nil {
					level := priorities[id]
					trace.event.SelectedHostPriority = &level
				}
				trace.decide("strict_affinity", id, true)
				return okEnvelope(pluginapi.SchedulerPickResponse{Handled: true, AuthID: id})
			}
		}
	}
	if warm {
		ids = preferHint(ids, hint)
	}
	reason := "limited_round_robin"
	if unlisted {
		reason = "mixed_round_robin"
	}
	trace.decide(reason, "", true)
	selected, lease, err := waitForSchedulerCapacity(ctx, cfg.WaitTimeout, trace, func(attemptCtx context.Context) (string, Lease, error) {
		return choosePriorityAndReserve(attemptCtx, authority, tiers, priorities, cfg, class, trace)
	})
	if err != nil {
		return nil, authorityError(err)
	}
	if lease.Token != "" {
		reservePending(requestID, selected, lease)
	}
	rs.selected = selected
	if priorities[selected] < highestPriority {
		reason = "priority_capacity_fallback"
	}
	trace.decide(reason, selected, true)
	return okEnvelope(pluginapi.SchedulerPickResponse{Handled: true, AuthID: selected})
}

func authorityError(err error) error {
	if err == nil {
		return nil
	}
	var ae *AdmissionError
	if errors.As(err, &ae) {
		return err
	}
	markAuthorityUncertain()
	return &AdmissionError{Code: "account_concurrency_authority_unavailable", HTTPStatus: http.StatusServiceUnavailable, RetryAfter: defaultRetryAfter, Message: "concurrency authority unavailable", Authority: true}
}

func interceptBefore(raw []byte) ([]byte, error) {
	var req pluginapi.RequestInterceptRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	state.gate.RLock()
	defer state.gate.RUnlock()
	state.mu.Lock()
	enabled := state.cfg.Enabled && len(state.cfg.AccountLimits) > 0
	state.mu.Unlock()
	if !enabled {
		return okEnvelope(pluginapi.RequestInterceptResponse{Headers: req.Headers, Body: req.Body})
	}
	if err := beginAdmission(); err != nil {
		return admissionResponse(err.(*AdmissionError))
	}
	defer endAdmission()
	requestID := strings.TrimSpace(req.RequestID)
	rs, err := retainRequest(requestID, true)
	if err != nil {
		return admissionResponse(err.(*AdmissionError))
	}
	defer releaseRequest(requestID, rs)
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.terminal {
		return admissionResponse(requestIdentityError())
	}
	rs.started = true
	headers := req.Headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	// Always overwrite client input with the host-generated execution ID.
	for name := range headers {
		if strings.EqualFold(name, reservationRequestHeader) {
			delete(headers, name)
		}
	}
	headers.Set(reservationRequestHeader, requestID)
	return okEnvelope(pluginapi.RequestInterceptResponse{Headers: headers, Body: req.Body, ClearHeaders: []string{reservationRequestHeader}})
}

func interceptAfter(raw []byte) ([]byte, error) {
	var req postAuthInterceptRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	headers := req.Headers.Clone()
	for name := range headers {
		if strings.EqualFold(name, reservationRequestHeader) {
			delete(headers, name)
		}
	}
	response := pluginapi.RequestInterceptResponse{Headers: headers, Body: req.Body, ClearHeaders: []string{reservationRequestHeader}}
	req.RequestID = strings.TrimSpace(req.RequestID)
	state.gate.RLock()
	defer state.gate.RUnlock()
	state.mu.Lock()
	cfg, authority := state.cfg, state.authority
	tracked := state.requests[req.RequestID] != nil
	state.mu.Unlock()
	trace := schedulerDiagnostics.begin("post_auth", req.RequestID)
	defer trace.finish(nil)
	if (!cfg.Enabled || len(cfg.AccountLimits) == 0) && !tracked {
		trace.decide("plugin_disabled_or_empty_policy", "", false)
		return okEnvelope(response)
	}
	if req.RequestID == "" {
		return trace.admission(&AdmissionError{Code: "invalid_request_id", HTTPStatus: http.StatusBadRequest, Message: "request_id is required"})
	}
	if err := beginAdmission(); err != nil {
		var admission *AdmissionError
		if errors.As(err, &admission) {
			return trace.admission(admission)
		}
		return trace.admission(nil)
	}
	defer endAdmission()
	authID, identityErr := selectedAccountID(req.Metadata, req.AuthID)
	if identityErr != nil {
		return trace.admission(identityErr)
	}
	limit := 0
	if cfg.Enabled {
		limit = cfg.limitFor(authID)
	}
	trace.decide("admitted", authID, true)
	trace.admissionAccount(limit)

	rs, stateErr := retainRequest(req.RequestID, false)
	if stateErr != nil {
		if limit == 0 {
			return okEnvelope(response)
		}
		return trace.admission(stateErr.(*AdmissionError))
	}
	defer releaseRequest(req.RequestID, rs)
	class := classCold
	hint, _, warm := affinityHint(req.Metadata)
	// A verified binding reserves warm capacity only while executing on the
	// bound original auth. Retries/failovers selected onto another auth are
	// cold and must use general capacity.
	if warm && hint != "" && hint != authID {
		warm = false
	}
	if warm {
		class = classWarm
	}
	key := accountKey("cpa", authID)
	if authority == nil {
		return trace.admission(&AdmissionError{Code: "account_concurrency_authority_unavailable", HTTPStatus: http.StatusServiceUnavailable, RetryAfter: defaultRetryAfter, Message: "concurrency authority unavailable", Authority: true})
	}
	ctx := context.Background()
	if cfg.WaitTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.WaitTimeout)
		defer cancel()
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.terminal {
		return trace.admission(requestIdentityError())
	}
	if rs.selected != "" && rs.selected != authID {
		return trace.admission(requestIdentityError())
	}
	if rs.bound == authID && rs.lease.Token != "" {
		trace.admissionPath("already_bound")
		return okEnvelope(response)
	}
	if err := releaseRequestLease(authority, req.RequestID, rs); err != nil {
		return trace.admission(authorityError(err).(*AdmissionError))
	}
	reservation, reserved, reservationErr := takePending(req.RequestID, authID)
	if reservationErr != nil {
		return trace.admission(reservationErr.(*AdmissionError))
	}
	// Policy removal stops new acquisitions, not the handoff of a live slot.
	// Retain that slot (and its original class) until execution completes, even
	// if the plugin was disabled or the account was removed between callbacks.
	if reserved && ((limit > 0 && reservation.lease.Class != class) || !time.Now().Before(reservation.expiresAt)) {
		if err := releaseLeases(authority, []Lease{reservation.lease}); err != nil {
			return trace.admission(authorityError(err).(*AdmissionError))
		}
		reserved = false
	}
	if !reserved && limit == 0 {
		return okEnvelope(response)
	}
	lease := reservation.lease
	var err error
	if !reserved {
		trace.admissionPath("direct_acquire")
		lease, err = authority.Acquire(ctx, key, limit, cfg.WarmReservedSlots, class)
	} else {
		trace.admissionPath("reservation_handoff")
	}
	if err != nil {
		var capacity *AdmissionError
		isCapacity := errors.As(err, &capacity) && capacity.Code == "account_concurrency_limit"
		if !isCapacity && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			markAuthorityUncertain()
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			err = &AdmissionError{Code: "account_concurrency_limit", HTTPStatus: http.StatusServiceUnavailable, RetryAfter: defaultRetryAfter, Message: "account concurrency limit reached"}
		}
		var ae *AdmissionError
		if !errors.As(err, &ae) {
			ae = &AdmissionError{Code: "account_concurrency_authority_unavailable", HTTPStatus: http.StatusServiceUnavailable, RetryAfter: defaultRetryAfter, Message: "concurrency authority unavailable", Authority: true}
		}
		return trace.admission(ae)
	}
	state.mu.Lock()
	state.leases[req.RequestID] = lease
	state.bound[req.RequestID] = authID
	state.mu.Unlock()
	rs.lease, rs.bound = lease, authID
	return okEnvelope(response)
}

func complete(raw []byte) ([]byte, error) {
	var req pluginapi.RequestCompletion
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	req.RequestID = strings.TrimSpace(req.RequestID)
	if req.RequestID == "" {
		return okEnvelope(struct{}{})
	}
	state.gate.RLock()
	defer state.gate.RUnlock()
	rs, stateErr := retainRequest(req.RequestID, false)
	if stateErr != nil {
		// 未知或已回收的完成回调没有本地资源，不创建历史记录。
		return okEnvelope(struct{}{})
	}
	defer releaseRequest(req.RequestID, rs)
	rs.mu.Lock()
	if rs.completed {
		rs.mu.Unlock()
		return okEnvelope(struct{}{})
	}
	rs.terminal = true
	state.mu.Lock()
	authority := state.authority
	state.mu.Unlock()
	if err := releaseRequestPending(authority, req.RequestID); err != nil {
		rs.mu.Unlock()
		return okEnvelope(struct{}{})
	}
	lease := rs.lease
	ok := lease.Token != ""
	// Keep the lease visible to quiesce until its release succeeds.
	if ok && authority != nil {
		ctx, cancel := boundedAuthorityContext()
		err := authority.Release(ctx, lease)
		cancel()
		if err != nil {
			markAuthorityUncertain()
			rs.mu.Unlock()
			return okEnvelope(struct{}{})
		}
	}
	rs.lease = Lease{}
	rs.bound = ""
	rs.completed = true
	state.mu.Lock()
	delete(state.leases, req.RequestID)
	delete(state.bound, req.RequestID)
	if len(state.leases) == 0 && len(state.pending) == 0 && state.reloadFence {
		state.uncertain = false
		state.reloadFence = false
	}
	state.mu.Unlock()
	rs.mu.Unlock()
	return okEnvelope(struct{}{})
}

func markAuthorityUncertain() {
	state.mu.Lock()
	state.uncertain = true
	state.mu.Unlock()
}

func admissionResponse(err *AdmissionError) ([]byte, error) {
	if err == nil {
		err = &AdmissionError{Code: "account_concurrency_authority_unavailable", HTTPStatus: http.StatusServiceUnavailable, RetryAfter: defaultRetryAfter, Message: "concurrency authority unavailable", Authority: true}
	}
	body, _ := json.Marshal(map[string]any{"error": map[string]any{"type": err.Code, "code": err.Code, "message": err.Message, "retryable": err.Retryable()}})
	status := err.HTTPStatus
	if status == 0 {
		status = http.StatusServiceUnavailable
	}
	headers := http.Header{"Content-Type": []string{"application/json"}}
	if err.RetryAfter > 0 {
		headers.Set("Retry-After", strconv.Itoa(err.RetryAfter))
	}
	return okEnvelope(pluginapi.RequestInterceptResponse{Terminate: true, StatusCode: status, ResponseHeaders: headers, ResponseBody: body})
}

func boundedAuthorityContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), authorityCallTimeout)
}

func selectedAccountID(metadata map[string]any, explicitRaw json.RawMessage) (string, *AdmissionError) {
	explicit := ""
	if len(explicitRaw) > 0 {
		var value *string
		if err := json.Unmarshal(explicitRaw, &value); err != nil {
			return "", missingAccountIdentityError()
		}
		if value != nil {
			explicit = canonicalAuthID(*value)
		}
	}

	selectedValue, selectedPresent := metadata["selected_auth_id"]
	if selectedPresent {
		selected, ok := selectedValue.(string)
		if !ok {
			return "", missingAccountIdentityError()
		}
		selected = canonicalAuthID(selected)
		if selected == "" {
			return "", missingAccountIdentityError()
		}
		if explicit != "" && explicit != selected {
			return "", contradictoryAccountIdentityError()
		}
		return selected, nil
	}
	if explicit != "" {
		return explicit, nil
	}
	return "", missingAccountIdentityError()
}

func missingAccountIdentityError() *AdmissionError {
	return &AdmissionError{Code: "account_concurrency_identity_unavailable", HTTPStatus: http.StatusServiceUnavailable, RetryAfter: defaultRetryAfter, Message: "selected account identity unavailable", Authority: true}
}

func contradictoryAccountIdentityError() *AdmissionError {
	return &AdmissionError{Code: "account_concurrency_identity_conflict", HTTPStatus: http.StatusServiceUnavailable, RetryAfter: defaultRetryAfter, Message: "selected account identity is contradictory", Authority: true}
}

func affinityHint(metadata map[string]any) (hint string, strict, warm bool) {
	if metadata == nil {
		return
	}
	// Explicit pins/session bindings are warm/strict. selected_auth_id is only
	// scheduler selection state and is deliberately never sufficient for warm
	// classification (CPA publishes it on every retry).
	explicit := false
	for _, key := range []string{"pinned_auth_id", "session_auth_id", "affinity_auth_id"} {
		if v, ok := metadata[key].(string); ok && canonicalAuthID(v) != "" {
			hint = canonicalAuthID(v)
			strict, warm = true, true
			explicit = true
			break
		}
	}
	if hint == "" {
		if v, ok := metadata["selected_auth_id"].(string); ok {
			hint = canonicalAuthID(v)
		}
	}
	if !explicit {
		if v, ok := metadata["cache_auth_id"].(string); ok && canonicalAuthID(v) != "" {
			if verified, _ := metadata["cache_verified"].(bool); verified {
				hint = canonicalAuthID(v)
				warm, strict = true, true
			}
		}
	}
	return
}
func preferHint(ids []string, hint string) []string {
	if hint == "" {
		return ids
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == hint {
			out = append(out, id)
		}
	}
	for _, id := range ids {
		if id != hint {
			out = append(out, id)
		}
	}
	return out
}
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
func okEnvelope(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{OK: true, Result: raw})
}
func errorEnvelope(code, msg string) []byte {
	return typedErrorEnvelope(code, msg, true, http.StatusServiceUnavailable)
}

func typedErrorEnvelope(code, msg string, retryable bool, status int, retryAfter ...int) []byte {
	value := 0
	if len(retryAfter) > 0 {
		value = retryAfter[0]
	}
	raw, _ := json.Marshal(envelope{OK: false, Error: &envelopeError{Code: code, Class: code, Message: msg, Retryable: retryable, HTTPStatus: status, RetryAfter: value}})
	return raw
}
func writeResponse(response *C.cliproxy_buffer, raw []byte) {
	if response == nil || len(raw) == 0 {
		return
	}
	ptr := C.CBytes(raw)
	if ptr == nil {
		return
	}
	response.ptr = ptr
	response.len = C.size_t(len(raw))
}
