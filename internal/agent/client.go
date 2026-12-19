package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	defaultControlPlaneTimeout      = 30 * time.Second
	maxAPIResponseBytes             = 1 << 20   // 1 MiB
	defaultMaxVerificationBundleLen = 256 << 20 // 256 MiB
)

// MetricsPayload matches Railyard's POST /nodes/api/v1/heartbeats metrics object.
type MetricsPayload struct {
	CPUCores   int     `json:"cpu_cores"`
	Load1m     float64 `json:"load_1m"`
	MemTotalMB int64   `json:"mem_total_mb"`
	MemAvailMB int64   `json:"mem_avail_mb"`
	DiskFreeMB int64   `json:"disk_free_mb"`
	GUISession bool    `json:"gui_session"`
}

// HeartbeatRequest is sent to POST /nodes/api/v1/heartbeats.
type HeartbeatRequest struct {
	OS            string         `json:"os"`
	Arch          string         `json:"arch"`
	Labels        []string       `json:"labels"`
	MaxSlots      int            `json:"max_slots"`
	ActiveSlots   int            `json:"active_slots"`
	AgentVersion  string         `json:"agent_version"`
	RunnerVersion string         `json:"runner_version"`
	Metrics       MetricsPayload `json:"metrics"`
}

// HeartbeatResponse is returned by POST /nodes/api/v1/heartbeats (200 OK).
type HeartbeatResponse struct {
	NodeID              int64  `json:"node_id"`
	Status              string `json:"status"` // "online" | "draining"
	PollIntervalSeconds int    `json:"poll_interval_seconds"`
	TargetRunnerVersion string `json:"target_runner_version"`
}

// LeaseRequest is sent to POST /nodes/api/v1/leases.
type LeaseRequest struct {
	AvailableSlots int `json:"available_slots"`
}

// Lease is returned by POST /nodes/api/v1/leases (200 OK).
type Lease struct {
	LeaseID          int64             `json:"lease_id"`
	GitHubJobID      int64             `json:"github_job_id"`
	RepoKey          string            `json:"repo_key"`
	WorkflowName     string            `json:"workflow_name"`
	JobName          string            `json:"job_name"`
	RunnerName       string            `json:"runner_name"`
	EncodedJITConfig string            `json:"encoded_jit_config"`
	Labels           []string          `json:"labels"`
	SlotIndex        int               `json:"slot_index"`
	Env              map[string]string `json:"env"`
}

// LeaseUpdateRequest is sent to PATCH /nodes/api/v1/leases/:id.
type LeaseUpdateRequest struct {
	Status   string  `json:"status"` // "running" | "completed" | "failed" | "cancelled"
	ExitCode *int    `json:"exit_code,omitempty"`
	Error    *string `json:"error"`
}

// LeaseUpdateResponse is returned by PATCH /nodes/api/v1/leases/:id (200 OK).
type LeaseUpdateResponse struct {
	LeaseID int64  `json:"lease_id"`
	Status  string `json:"status"`
}

// VerificationLeaseRequest is sent to POST /nodes/api/v1/verifications/lease.
type VerificationLeaseRequest struct {
	AvailableSlots   int      `json:"available_slots"`
	SupportedPresets []string `json:"supported_presets"`
}

// VerificationLease is returned by POST /nodes/api/v1/verifications/lease (200 OK).
type VerificationLease struct {
	VerificationID int64  `json:"verification_id"`
	RepoKey        string `json:"repo_key"`
	RepoName       string `json:"repo_name"`
	Preset         string `json:"preset"`
	BaseRef        string `json:"base_ref"`
	BundleURL      string `json:"bundle_url"`
	DiffPatch      string `json:"diff_patch"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

// VerificationUpdateRequest is sent to PATCH /nodes/api/v1/verifications/:id.
type VerificationUpdateRequest struct {
	Status          string  `json:"status"` // "running" | "completed" | "failed" | "timed_out" | "cancelled"
	ExitCode        *int    `json:"exit_code,omitempty"`
	DurationSeconds *int    `json:"duration_seconds,omitempty"`
	OutputTail      *string `json:"output_tail,omitempty"`
	Error           *string `json:"error"`
}

// VerificationUpdateResponse is returned by PATCH /nodes/api/v1/verifications/:id (200 OK).
type VerificationUpdateResponse struct {
	VerificationID int64  `json:"verification_id"`
	Status         string `json:"status"`
}

// HTTPError represents a non-2xx response from the Railyard control plane.
type HTTPError struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
}

func (e *HTTPError) Error() string {
	body := strings.TrimSpace(e.Body)
	if len(body) > 256 {
		body = body[:256] + "..."
	}
	if body == "" {
		return fmt.Sprintf("%s %s: HTTP %d", e.Method, e.Path, e.StatusCode)
	}
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.StatusCode, body)
}

// IsAuthError reports whether the error was a 401 or 403 authentication failure.
func IsAuthError(err error) bool {
	var he *HTTPError
	if errors.As(err, &he) {
		return he.StatusCode == http.StatusUnauthorized || he.StatusCode == http.StatusForbidden
	}
	return false
}

// ControlPlane defines the Railyard `/nodes/api/v1/*` client operations.
type ControlPlane interface {
	Heartbeat(ctx context.Context, req HeartbeatRequest) (*HeartbeatResponse, error)
	AcquireLease(ctx context.Context, availableSlots int) (*Lease, error)
	UpdateLease(ctx context.Context, leaseID int64, req LeaseUpdateRequest) (*LeaseUpdateResponse, error)
	RequestVerificationLease(ctx context.Context, availableSlots int, supportedPresets []string) (*VerificationLease, error)
	DownloadVerificationBundle(ctx context.Context, bundleURL, destDir string) (string, error)
	UpdateVerificationStatus(ctx context.Context, verificationID int64, req VerificationUpdateRequest) (*VerificationUpdateResponse, error)
}

// Client is the HTTP client for Railyard's `/nodes/api/v1/*` API.
type Client struct {
	baseURL        string
	token          string
	agentVersion   string
	httpClient     *http.Client
	MaxBundleBytes int64 // optional cap override for verification bundle downloads (defaults to 256 MiB)
}

// NewClient constructs a Railyard Node API client.
func NewClient(baseURL, token, agentVersion string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultControlPlaneTimeout}
	}
	if agentVersion == "" {
		agentVersion = "dev"
	}
	return &Client{
		baseURL:      strings.TrimRight(baseURL, "/"),
		token:        token,
		agentVersion: agentVersion,
		httpClient:   httpClient,
	}
}

// Heartbeat reports node status and metrics to POST /nodes/api/v1/heartbeats.
func (c *Client) Heartbeat(ctx context.Context, req HeartbeatRequest) (*HeartbeatResponse, error) {
	var out HeartbeatResponse
	status, err := c.doJSON(ctx, http.MethodPost, "/nodes/api/v1/heartbeats", req, &out)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, &HTTPError{Method: http.MethodPost, Path: "/nodes/api/v1/heartbeats", StatusCode: status}
	}
	return &out, nil
}

// AcquireLease polls POST /nodes/api/v1/leases for a JIT runner lease.
// Returns (nil, nil) when the control plane responds 204 No Content (idle).
func (c *Client) AcquireLease(ctx context.Context, availableSlots int) (*Lease, error) {
	var out Lease
	status, err := c.doJSON(ctx, http.MethodPost, "/nodes/api/v1/leases", LeaseRequest{
		AvailableSlots: availableSlots,
	}, &out)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNoContent {
		return nil, nil
	}
	if status != http.StatusOK {
		return nil, &HTTPError{Method: http.MethodPost, Path: "/nodes/api/v1/leases", StatusCode: status}
	}
	return &out, nil
}

// UpdateLease reports lease lifecycle state to PATCH /nodes/api/v1/leases/:id.
func (c *Client) UpdateLease(ctx context.Context, leaseID int64, req LeaseUpdateRequest) (*LeaseUpdateResponse, error) {
	path := fmt.Sprintf("/nodes/api/v1/leases/%d", leaseID)
	var out LeaseUpdateResponse
	status, err := c.doJSON(ctx, http.MethodPatch, path, req, &out)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, &HTTPError{Method: http.MethodPatch, Path: path, StatusCode: status}
	}
	return &out, nil
}

// RequestVerificationLease polls POST /nodes/api/v1/verifications/lease for a
// remote verification task. Returns (nil, nil) on 204 No Content.
func (c *Client) RequestVerificationLease(ctx context.Context, availableSlots int, supportedPresets []string) (*VerificationLease, error) {
	if supportedPresets == nil {
		supportedPresets = []string{}
	}
	var out VerificationLease
	status, err := c.doJSON(ctx, http.MethodPost, "/nodes/api/v1/verifications/lease", VerificationLeaseRequest{
		AvailableSlots:   availableSlots,
		SupportedPresets: supportedPresets,
	}, &out)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNoContent {
		return nil, nil
	}
	if status != http.StatusOK {
		return nil, &HTTPError{Method: http.MethodPost, Path: "/nodes/api/v1/verifications/lease", StatusCode: status}
	}
	return &out, nil
}

// DownloadVerificationBundle streams a git bundle from bundleURL (resolved
// relative to control_plane_url and restricted to the same origin) to a new
// temporary file in destDir, enforcing a maximum download size cap.
func (c *Client) DownloadVerificationBundle(ctx context.Context, bundleURL, destDir string) (string, error) {
	rawRef := strings.TrimSpace(bundleURL)
	if rawRef == "" {
		return "", fmt.Errorf("verification bundle_url is empty")
	}
	baseParsed, err := url.Parse(c.baseURL)
	if err != nil || baseParsed.Scheme == "" || baseParsed.Host == "" {
		return "", fmt.Errorf("invalid control_plane_url %q", c.baseURL)
	}
	refParsed, err := url.Parse(rawRef)
	if err != nil {
		return "", fmt.Errorf("parsing verification bundle_url %q: %w", rawRef, err)
	}
	resolved := baseParsed.ResolveReference(refParsed)
	if !strings.EqualFold(resolved.Scheme, baseParsed.Scheme) || !strings.EqualFold(resolved.Host, baseParsed.Host) {
		return "", fmt.Errorf("verification bundle_url %q resolves outside control_plane_url origin", rawRef)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, resolved.String(), nil)
	if err != nil {
		return "", fmt.Errorf("building bundle download request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("User-Agent", "gh-sr-agent/"+c.agentVersion)

	// Shallow-copy client without the short 30s API timeout so large bundles
	// rely on ctx's deadline while preserving custom TLS/Transport settings.
	dlClient := *c.httpClient
	dlClient.Timeout = 0
	// Prevent redirects from leaking the Bearer token to another origin.
	dlClient.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("stopped after 5 redirects")
		}
		if !strings.EqualFold(r.URL.Scheme, baseParsed.Scheme) || !strings.EqualFold(r.URL.Host, baseParsed.Host) {
			return fmt.Errorf("refusing cross-origin redirect to %s", r.URL.Host)
		}
		return nil
	}

	resp, err := dlClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("GET %s: %w", resolved.Path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
		return "", &HTTPError{
			Method:     http.MethodGet,
			Path:       resolved.Path,
			StatusCode: resp.StatusCode,
			Body:       string(raw),
		}
	}

	maxBytes := c.MaxBundleBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxVerificationBundleLen
	}
	if resp.ContentLength > maxBytes {
		return "", fmt.Errorf("verification bundle size %d exceeds maximum allowed %d bytes", resp.ContentLength, maxBytes)
	}

	if destDir != "" {
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			return "", fmt.Errorf("creating bundle temp dir %s: %w", destDir, err)
		}
	}
	tmpFile, err := os.CreateTemp(destDir, "verify-bundle-*.bundle")
	if err != nil {
		return "", fmt.Errorf("creating temp bundle file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	written, copyErr := io.Copy(tmpFile, io.LimitReader(resp.Body, maxBytes+1))
	closeErr := tmpFile.Close()
	if copyErr != nil {
		return "", fmt.Errorf("downloading verification bundle: %w", copyErr)
	}
	if closeErr != nil {
		return "", fmt.Errorf("closing temp bundle file: %w", closeErr)
	}
	if written > maxBytes {
		return "", fmt.Errorf("verification bundle exceeds maximum allowed %d bytes", maxBytes)
	}
	if written == 0 {
		return "", fmt.Errorf("verification bundle download was empty")
	}

	cleanup = false
	return tmpPath, nil
}

// UpdateVerificationStatus reports verification lifecycle transitions and final
// output to PATCH /nodes/api/v1/verifications/:id.
func (c *Client) UpdateVerificationStatus(ctx context.Context, verificationID int64, req VerificationUpdateRequest) (*VerificationUpdateResponse, error) {
	path := fmt.Sprintf("/nodes/api/v1/verifications/%d", verificationID)
	var out VerificationUpdateResponse
	status, err := c.doJSON(ctx, http.MethodPatch, path, req, &out)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, &HTTPError{Method: http.MethodPatch, Path: path, StatusCode: status}
	}
	return &out, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, payload any, out any) (int, error) {
	var bodyReader io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return 0, fmt.Errorf("marshaling %s %s request: %w", method, path, err)
		}
		bodyReader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return 0, fmt.Errorf("building %s %s request: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "gh-sr-agent/"+c.agentVersion)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("reading %s %s response: %w", method, path, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, &HTTPError{
			Method:     method,
			Path:       path,
			StatusCode: resp.StatusCode,
			Body:       string(raw),
		}
	}
	if resp.StatusCode == http.StatusNoContent || len(bytes.TrimSpace(raw)) == 0 || out == nil {
		return resp.StatusCode, nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return resp.StatusCode, fmt.Errorf("decoding %s %s response: %w", method, path, err)
	}
	return resp.StatusCode, nil
}
