// Package model holds the domain types shared by every orchestrator service.
package model

import (
	"encoding/json"

	"errors"
	"fmt"
	"github.com/synmon-aas/orchestrator/internal/version"
	"regexp"
	"strings"
	"time"
)

// Job types.
const (
	JobTypeAPI = "api"
	JobTypeUI  = "ui"
)

// Run statuses. A run is one execution of a job at one monitoring center.
// "pending" runs are the scheduler -> liaison hand-off queue.
const (
	RunPending   = "pending"   // handed over by the scheduler, not yet given to a worker
	RunAssigned  = "assigned"  // delivered to a worker, waiting for the scheduled time
	RunRunning   = "running"   // worker reported start
	RunSucceeded = "succeeded" // all assertions passed
	RunFailed    = "failed"    // check failed (assertion, HTTP error, timeout in target)
	RunError     = "error"     // worker-side error (bad config, crash)
	RunAbandoned = "abandoned" // gave up after max attempts or too late to run
)

// Report statuses for the reporting outbox.
const (
	ReportPending = "pending"
	ReportDone    = "done"
	ReportFailed  = "failed"
	ReportSkipped = "skipped"
)

// Schedule says when a job runs. Exactly one of IntervalSeconds or Cron is set.
type Schedule struct {
	IntervalSeconds int    `json:"intervalSeconds,omitempty"`
	Cron            string `json:"cron,omitempty"` // 5-field, UTC
}

// SinkAuth holds credentials for a metrics endpoint as secret references.
type SinkAuth struct {
	Type           string `json:"type"` // none | basic | bearer | header
	UsernameSecret string `json:"usernameSecret,omitempty"`
	PasswordSecret string `json:"passwordSecret,omitempty"`
	TokenSecret    string `json:"tokenSecret,omitempty"`
	HeaderName     string `json:"headerName,omitempty"`
}

// Sink is a destination for job metrics.
type Sink struct {
	Type    string            `json:"type"` // prometheus_remote_write | otlp | file
	URL     string            `json:"url,omitempty"`
	Path    string            `json:"path,omitempty"` // file sink
	Headers map[string]string `json:"headers,omitempty"`
	Auth    *SinkAuth         `json:"auth,omitempty"`
	TLSSkip bool              `json:"tlsInsecureSkipVerify,omitempty"`
}

// Job is a monitoring job definition. The orchestrator interprets the
// scheduling, routing and reporting fields; API/UI/Assertions are passed to the
// monitoring-center worker as-is (see docs/JOB_CONFIG.md).
type Job struct {
	// ConfigVersion is the job document format (see internal/version).
	// Release n accepts n and n-1; stored jobs are normalised to n.
	ConfigVersion int    `json:"configVersion,omitempty"`
	ID            string `json:"id"`
	Name          string `json:"name"`
	// Org is the tenant that owns the job, BU its business unit inside the
	// ORG. Job names are unique within an ORG; secrets are resolved within
	// the job's ORG and BU only.
	Org string `json:"org,omitempty"`
	BU  string `json:"bu,omitempty"`
	// Public makes the job's report readable by anyone holding the link
	// /public/v1/reports/<PublicID> (status and timings only).
	Public      bool              `json:"public,omitempty"`
	PublicID    string            `json:"publicId,omitempty"`
	Description string            `json:"description,omitempty"`
	Type        string            `json:"type"`
	Enabled     bool              `json:"enabled"`
	Schedule    Schedule          `json:"schedule"`
	Centers     []string          `json:"centers"`
	TimeoutMs   int               `json:"timeoutMs,omitempty"`
	MaxAttempts int               `json:"maxAttempts,omitempty"`
	API         json.RawMessage   `json:"api,omitempty"`
	UI          json.RawMessage   `json:"ui,omitempty"`
	Assertions  json.RawMessage   `json:"assertions,omitempty"`
	Metrics     []string          `json:"metrics,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Sinks       []Sink            `json:"sinks,omitempty"`
	Secrets     []string          `json:"secrets,omitempty"` // secret names the job may use (derived)
	Version     int               `json:"version"`
	CreatedAt   time.Time         `json:"createdAt"`
	UpdatedAt   time.Time         `json:"updatedAt"`
}

var (
	nameRe        = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,99}$`)
	labelRe       = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	secretRe      = regexp.MustCompile(`\$\{secret:([a-zA-Z0-9_.\-/:#]+)\}`)
	secretFieldRe = regexp.MustCompile(`"[A-Za-z]+Secret"\s*:\s*"([^"]+)"`)
	centerRefRe   = regexp.MustCompile(`\$\{((?:local|env):[a-zA-Z0-9_.\-/:#]+)\}`)
)

// ValidName reports whether s is usable as a job, center or secret name.
func ValidName(s string) bool { return nameRe.MatchString(s) }

// DefaultOrg and DefaultBU hold everything created before tenancy existed
// (release 0.2 and older) and anything the App owner creates without naming
// an ORG.
const (
	DefaultOrg = "default"
	DefaultBU  = "default"
)

var scopeRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// ValidScopeName reports whether s is usable as an ORG or BU name: lower case
// letters, digits and dashes, so group names such as
// synthetic_monitoring_<bu>_edit stay unambiguous.
func ValidScopeName(s string) bool { return scopeRe.MatchString(s) }

// ScopedName is the job's name made unique across ORGs: "name" in the
// default ORG (unchanged from 0.2), "org/name" elsewhere.
func (j *Job) ScopedName() string {
	if j.Org == "" || j.Org == DefaultOrg {
		return j.Name
	}
	return j.Org + "/" + j.Name
}

// NormaliseScope fills the default ORG and BU.
func (j *Job) NormaliseScope() {
	if j.Org == "" {
		j.Org = DefaultOrg
	}
	if j.BU == "" {
		j.BU = DefaultBU
	}
}

// Validate checks a job and fills defaults. It also derives Secrets from
// every ${secret:NAME} reference found in the job.
func (j *Job) Validate() error {
	var errs []string
	cv, err := version.CheckConfig("job", j.ConfigVersion)
	if err != nil {
		return err
	}
	upgradeJob(j, cv)
	j.NormaliseScope()
	if !ValidScopeName(j.Org) || !ValidScopeName(j.BU) {
		errs = append(errs, "org and bu must match "+scopeRe.String())
	}
	if !ValidName(j.Name) {
		errs = append(errs, "name must match "+nameRe.String())
	}
	switch j.Type {
	case JobTypeAPI:
		if len(j.API) == 0 || string(j.API) == "null" {
			errs = append(errs, "api section is required for type api")
		} else {
			var a struct {
				URL string `json:"url"`
			}
			if err := json.Unmarshal(j.API, &a); err != nil || a.URL == "" {
				errs = append(errs, "api.url is required")
			}
		}
	case JobTypeUI:
		if len(j.UI) == 0 || string(j.UI) == "null" {
			errs = append(errs, "ui section is required for type ui")
		} else {
			var u struct {
				Steps []json.RawMessage `json:"steps"`
			}
			if err := json.Unmarshal(j.UI, &u); err != nil || len(u.Steps) == 0 {
				errs = append(errs, "ui.steps must have at least one step")
			}
		}
	default:
		errs = append(errs, "type must be api or ui")
	}
	if (j.Schedule.IntervalSeconds > 0) == (j.Schedule.Cron != "") {
		errs = append(errs, "set exactly one of schedule.intervalSeconds or schedule.cron")
	}
	if j.Schedule.IntervalSeconds != 0 && j.Schedule.IntervalSeconds < 10 {
		errs = append(errs, "schedule.intervalSeconds must be >= 10")
	}
	if len(j.Centers) == 0 {
		errs = append(errs, "at least one monitoring center is required")
	}
	for _, c := range j.Centers {
		if !ValidName(c) {
			errs = append(errs, fmt.Sprintf("invalid center name %q", c))
		}
	}
	for k := range j.Labels {
		if !labelRe.MatchString(k) {
			errs = append(errs, fmt.Sprintf("invalid label name %q", k))
		}
	}
	for i, s := range j.Sinks {
		switch s.Type {
		case "prometheus_remote_write", "otlp":
			if s.URL == "" {
				errs = append(errs, fmt.Sprintf("sinks[%d].url is required", i))
			}
		case "file":
		default:
			errs = append(errs, fmt.Sprintf("sinks[%d].type must be prometheus_remote_write, otlp or file", i))
		}
	}
	if j.TimeoutMs == 0 {
		j.TimeoutMs = 30000
	}
	if j.TimeoutMs < 100 || j.TimeoutMs > 600000 {
		errs = append(errs, "timeoutMs must be between 100 and 600000")
	}
	if j.MaxAttempts == 0 {
		j.MaxAttempts = 2
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	j.Secrets = j.referencedSecrets()
	return nil
}

// upgradeJob converts a job document from configVersion n-1 to n in place.
// 1 -> 2 (release 0.2): no field changed meaning; only the version is set.
// Add real conversions here when a release changes the job format, and keep
// the n-1 reader working until the release after.
func upgradeJob(j *Job, from int) {
	_ = from
	j.ConfigVersion = version.Config
}

func (j *Job) referencedSecrets() []string {
	seen := map[string]bool{}
	var out []string
	add := func(n string) {
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, raw := range []json.RawMessage{j.API, j.UI, j.Assertions} {
		for _, m := range secretRe.FindAllStringSubmatch(string(raw), -1) {
			add(m[1])
		}
		// Any "...Secret": "name" field (valueSecret, passwordSecret, caSecret...)
		// references a secret by name. local:/env: refs stay inside the center.
		for _, m := range secretFieldRe.FindAllStringSubmatch(string(raw), -1) {
			ref := m[1]
			if strings.HasPrefix(ref, "local:") || strings.HasPrefix(ref, "env:") {
				continue
			}
			add(strings.TrimPrefix(ref, "secret:"))
		}
	}
	return out
}

// CenterRefs returns the references a monitoring center resolves itself:
// "local:NAME" (the center's local secrets file) and "env:NAME" (the worker's
// environment). Centers are shared by every ORG, so tenant jobs may use them
// only where the App owner allows (tenancy.Org.SecretRefPrefixes).
func (j *Job) CenterRefs() []string {
	seen := map[string]bool{}
	var out []string
	for _, raw := range []json.RawMessage{j.API, j.UI, j.Assertions} {
		for _, m := range centerRefRe.FindAllStringSubmatch(string(raw), -1) {
			if !seen[m[1]] {
				seen[m[1]] = true
				out = append(out, m[1])
			}
		}
		for _, m := range secretFieldRe.FindAllStringSubmatch(string(raw), -1) {
			if (strings.HasPrefix(m[1], "local:") || strings.HasPrefix(m[1], "env:")) && !seen[m[1]] {
				seen[m[1]] = true
				out = append(out, m[1])
			}
		}
	}
	return out
}

// Center is a monitoring center (a data center / region running workers).
type Center struct {
	Name        string    `json:"name"`
	Region      string    `json:"region,omitempty"`
	Platform    string    `json:"platform,omitempty"` // ose | k8s | podman | eks | gke | aks
	Description string    `json:"description,omitempty"`
	KeyHash     string    `json:"-"` // sha256 fingerprint of the shared key, for display
	SharedKey   []byte    `json:"-"` // encrypted at rest by the store's caller
	CreatedAt   time.Time `json:"createdAt"`
}

// Worker is a worker process inside a monitoring center.
type Worker struct {
	ID        string    `json:"id"`
	Center    string    `json:"center"`
	Host      string    `json:"host,omitempty"`
	Version   string    `json:"version,omitempty"`
	Capacity  int       `json:"capacity"`
	Running   int       `json:"running"`
	Kinds     []string  `json:"kinds,omitempty"` // api, ui
	LastSeen  time.Time `json:"lastSeen"`
	FirstSeen time.Time `json:"firstSeen"`
}

// Load returns running/capacity in [0,1+].
func (w Worker) Load() float64 {
	if w.Capacity <= 0 {
		return 1
	}
	return float64(w.Running) / float64(w.Capacity)
}

// Supports reports whether the worker can run jobs of the given type.
func (w Worker) Supports(kind string) bool {
	if len(w.Kinds) == 0 {
		return true
	}
	for _, k := range w.Kinds {
		if k == kind {
			return true
		}
	}
	return false
}

// Run is one execution of a job at a center.
type Run struct {
	ID              string          `json:"id"`
	JobID           string          `json:"jobId"`
	JobName         string          `json:"jobName"`
	JobType         string          `json:"jobType"`
	MaxAttempts     int             `json:"maxAttempts"`
	JobVersion      int             `json:"jobVersion"`
	Center          string          `json:"center"`
	ScheduledAt     time.Time       `json:"scheduledAt"`
	Status          string          `json:"status"`
	Attempt         int             `json:"attempt"`
	Worker          string          `json:"worker,omitempty"`
	PreferredWorker string          `json:"preferredWorker,omitempty"`
	LeaseToken      string          `json:"-"`
	LeaseExpiresAt  *time.Time      `json:"leaseExpiresAt,omitempty"`
	HandedAt        time.Time       `json:"handedAt"`
	StartedAt       *time.Time      `json:"startedAt,omitempty"`
	FinishedAt      *time.Time      `json:"finishedAt,omitempty"`
	Result          json.RawMessage `json:"result,omitempty"`
	Error           string          `json:"error,omitempty"`
	ReportStatus    string          `json:"reportStatus,omitempty"`
	ReportAttempts  int             `json:"reportAttempts,omitempty"`
	ReportError     string          `json:"reportError,omitempty"`
}

// Metric is one sample produced by a worker.
type Metric struct {
	Name   string            `json:"name"`
	Value  float64           `json:"value"`
	Labels map[string]string `json:"labels,omitempty"`
	TsMs   int64             `json:"ts,omitempty"`
	Help   string            `json:"help,omitempty"`
}

// RunResult is what a worker posts when a run finishes.
type RunResult struct {
	Status     string          `json:"status"` // succeeded | failed | error
	DurationMs float64         `json:"durationMs"`
	Metrics    []Metric        `json:"metrics"`
	Assertions json.RawMessage `json:"assertions,omitempty"`
	Output     json.RawMessage `json:"output,omitempty"` // e.g. extracted JSON values
	Error      string          `json:"error,omitempty"`
	StartedAt  time.Time       `json:"startedAt"`
	FinishedAt time.Time       `json:"finishedAt"`
}

// Lease is a leadership lease for one role (scheduler, liaison, reporter).
type Lease struct {
	Role      string    `json:"role"`
	Holder    string    `json:"holder"`
	Site      string    `json:"site"`
	Epoch     int64     `json:"epoch"`
	ExpiresAt time.Time `json:"expiresAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// ScheduleState is the scheduler's persisted cursor for one job/center pair.
type ScheduleState struct {
	JobID     string    `json:"jobId"`
	Center    string    `json:"center"`
	NextRunAt time.Time `json:"nextRunAt"`
}

// Secret is an internally maintained secret (value encrypted at rest).
// Tenant secrets are stored under SecretKey(org, bu, name); Org and BU are
// filled for display. Secrets without an ORG predate tenancy (release 0.2)
// and belong to the default ORG.
type Secret struct {
	Name        string    `json:"name"`
	Org         string    `json:"org,omitempty"`
	BU          string    `json:"bu,omitempty"`
	Description string    `json:"description,omitempty"`
	Ciphertext  []byte    `json:"-"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// Resource is a billable infrastructure component tracked by the cost service.
type Resource struct {
	ID        string          `json:"id"`
	Component string          `json:"component"` // e.g. orchestrator-liaison, center-mumbai-worker
	Kind      string          `json:"kind"`      // vm | ose | eks | gke | aks | k8s
	Site      string          `json:"site"`      // primary | dr | center name
	Spec      ResourceSpec    `json:"spec"`
	Meta      json.RawMessage `json:"meta,omitempty"`
	StartedAt time.Time       `json:"startedAt"`
	StoppedAt *time.Time      `json:"stoppedAt,omitempty"`
	LastSeen  time.Time       `json:"lastSeen"`
}

// ResourceSpec describes what was requested. VM: InstanceType + Disks.
// OSE: CPU cores, MemoryGiB, Replicas + PVCs.
type ResourceSpec struct {
	InstanceType string    `json:"instanceType,omitempty"`
	Disks        []Storage `json:"disks,omitempty"`
	CPU          float64   `json:"cpu,omitempty"`
	MemoryGiB    float64   `json:"memoryGiB,omitempty"`
	Replicas     int       `json:"replicas,omitempty"`
	PVCs         []Storage `json:"pvcs,omitempty"`
}

// Storage is a disk (VM) or persistent volume claim (OSE).
type Storage struct {
	Class  string  `json:"class"` // disk type or storage class
	SizeGB float64 `json:"sizeGB"`
}

// SecretKey is the store key of a tenant secret.
func SecretKey(org, bu, name string) string { return "t/" + org + "/" + bu + "/" + name }

// SplitSecretKey reverses SecretKey; ok is false for a pre-tenancy name.
func SplitSecretKey(key string) (org, bu, name string, ok bool) {
	rest, found := strings.CutPrefix(key, "t/")
	if !found {
		return "", "", key, false
	}
	parts := strings.SplitN(rest, "/", 3)
	if len(parts) != 3 {
		return "", "", key, false
	}
	return parts[0], parts[1], parts[2], true
}
