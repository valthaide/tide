package metrics

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/valthaide/tide/internal/giterr"
	"github.com/valthaide/tide/internal/gitrev"
	"github.com/valthaide/tide/internal/syncerr"
)

const namespace = "tide"

// AppSnapshot is the app state exposed to Prometheus gauges.
type AppSnapshot struct {
	ID                 string
	Name               string
	Tenant             string
	Status             string
	Suspended          bool
	LastSyncAt         time.Time
	LastSyncError      string
	LastSyncErrorCode  string
	LastSyncErrorStage string
	LastSeenCommit     string
	LastSyncedCommit   string
	LastHealthyCommit  string
	RejectedCommit     string
	RejectedVarsDiffer bool
	Branch             string
	Revision           string
}

// AppLister provides app snapshots for gauge metrics on each scrape.
type AppLister interface {
	ListAppSnapshots() []AppSnapshot
}

var (
	ReconcileLoopsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "reconcile_loops_total",
		Help:      "Number of reconciler loop iterations.",
	})

	SyncTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "app_sync_total",
		Help:      "Number of app sync attempts by result.",
	}, []string{"app_id", "app_name", "result"})

	SyncDurationSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: namespace,
		Name:      "app_sync_duration_seconds",
		Help:      "Duration of app sync apply operations.",
		Buckets:   []float64{1, 5, 15, 30, 60, 120, 300, 600},
	}, []string{"app_id", "app_name"})

	RequeueTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "app_requeue_total",
		Help:      "Number of times an app was requeued for reconciliation, by reason.",
	}, []string{"app_id", "app_name", "reason"})

	SyncErrorsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "app_sync_errors_total",
		Help:      "Number of sync failures by structured code and stage.",
	}, []string{"app_id", "app_name", "code", "stage"})

	GitAuthFailuresTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "git_auth_failures_total",
		Help:      "Number of git authentication failures (app or fleet).",
	}, []string{"scope", "name"})

	FleetLastSuccessTimestamp = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "fleet_last_success_timestamp_seconds",
		Help:      "Unix timestamp of the last successful fleet reconcile.",
	})

	FleetErrorsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "fleet_errors_total",
		Help:      "Number of fleet reconcile failures by code.",
	}, []string{"code"})

	ReconcileLastSuccessTimestamp = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "reconcile_last_success_timestamp",
		Help:      "Unix timestamp of the last successful app reconcile/apply.",
	})

	DeployBlockedTotal = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "deploy_blocked",
		Help:      "1 while a deploy is blocked for this app and reason (ci_pending, ci_failed, ci_error); 0 after the block clears. pipeline_source is the GitLab pipeline that decided the outcome.",
	}, []string{"app", "reason", "pipeline_source"})

	TemplateRolloutHeld = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "template_rollout_held",
		Help:      "1 while a fleet template change waits on the rollout policy (manual approval, canary apply, or canary soak).",
	}, []string{"app", "template"})

	CICheckLastTimestamp = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "ci_check_last_timestamp_seconds",
		Help:      "Unix timestamp of the last CI pipeline gate check per app.",
	}, []string{"app"})

	WatchActionsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "watch_file_actions_total",
		Help:      "Number of watch_files restart/reload actions applied.",
	}, []string{"app"})

	WatchHashErrors = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "watch_files_hash_error",
		Help:      "1 when the last watch_files hash for an app failed.",
	}, []string{"app"})

	DirtyWorktreeTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "dirty_worktree_total",
		Help:      "Number of sync attempts that found a dirty git worktree.",
	}, []string{"app", "action"})

	BuildInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "build_info",
		Help:      "Build version information (value always 1).",
	}, []string{"version"})

	FleetHostFileMissing = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "fleet_host_file_missing",
		Help:      "1 while hosts/<TIDE_FLEET_HOST>.yaml is absent from the fleet git checkout.",
	})

	AppReloadsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "app_reloads_total",
		Help:      "watch_files reload or restart attempts by result (success or error).",
	}, []string{"app", "result"})

	GitFetchErrorsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "git_fetch_errors_total",
		Help:      "Git fetch or ls-remote failures by repository and reason (auth, network, not_found, other).",
	}, []string{"repo", "reason"})

	GitLastSuccessTimestamp = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "git_last_success_timestamp_seconds",
		Help:      "Unix timestamp of the last successful git ls-remote or fetch for a repository.",
	}, []string{"repo"})

	LastSyncTimestamp = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "last_sync_timestamp_seconds",
		Help:      "Unix timestamp of the last successful git check or apply for an app.",
	}, []string{"app"})

	TenantHeld = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "tenant_held",
		Help:      "1 while a tenant is frozen by hold policy or manual tidectl hold.",
	}, []string{"tenant", "reason"})

	HostAppStatus = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "host_apps",
		Help:      "Number of apps on this host by status (host-level rollup).",
	}, []string{"status"})

	TenantAppStatus = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "tenant_apps",
		Help:      "Number of apps in a tenant by status (tenant-level rollup).",
	}, []string{"tenant", "status"})
)

var (
	envDrift = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "env_drift",
		Help:      "Whether external compose env_file content differs from last applied hash (1=yes).",
	}, []string{"app"})

	envHashApplied = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "app_env_hash_applied_timestamp_seconds",
		Help:      "Unix timestamp when the current external env_file hash was last applied.",
	}, []string{"app_id", "app_name"})

	envHashAdopted = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "env_hash_adopted_total",
		Help:      "Times an env hash was adopted without redeploy (first observation or path-only addition).",
	}, []string{"app"})

	envKeyMissing = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "env_key_missing",
		Help:      "Whether a required env key is missing from env files (1=missing).",
	}, []string{"app", "key"})

	envFileInsecure = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "env_file_insecure",
		Help:      "Whether an env file has permissions wider than 0600 (1=insecure).",
	}, []string{"app", "path"})

	envDebouncePending = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "env_debounce_pending",
		Help:      "Whether an app is waiting for env hash debounce before redeploy (1=pending).",
	}, []string{"app"})

	syncErrorInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "app_sync_error_info",
		Help:      "Last sync error code/stage as a gauge (1=active for that code/stage).",
	}, []string{"app", "code", "stage"})

	appImageInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "app_image_info",
		Help:      "Running compose image and digest (value always 1).",
	}, []string{"app", "service", "image", "digest"})

	policyViolation = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "app_policy_violation",
		Help:      "Compose policy violation (1=present).",
	}, []string{"app", "rule"})

	imageDrift = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "app_image_drift",
		Help:      "Running digest differs from the pinned digest (1=drift).",
	}, []string{"app", "service"})

	serviceRestarting = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "app_service_restarting",
		Help:      "Restart count of a service container that keeps restarting.",
	}, []string{"app", "service"})

	fleetRevisionInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "fleet_revision_info",
		Help:      "Fleet checkout revision observed by this host (value always 1).",
	}, []string{"host", "sha"})

	appVarsInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "app_vars_info",
		Help:      "Public fleet variables (value always 1). Secrets are never exported.",
	}, []string{"app", "name", "value"})

	SyncQueueLength = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "sync_queue_length",
		Help:      "Rows in the apply queue, including apps not yet pending.",
	})

	SyncRunning = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "sync_running",
		Help:      "Apps currently syncing.",
	})

	PullRunning = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "pull_running",
		Help:      "Image pulls currently running.",
	})

	DeploysTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "deploys_total",
		Help:      "Deploy results recorded for an app.",
	}, []string{"app", "result"})

	RepoMigrationsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "repo_migrations_total",
		Help:      "Application source migrations by mode (no_restart, restarted, failed) and reason.",
	}, []string{"app", "mode", "reason"})

	ImageGCRemoved = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "image_gc_removed_total",
		Help:      "Images removed by Tide image GC.",
	})

	VolumesCreated = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "volumes_created_total",
		Help:      "External volumes created by Tide.",
	}, []string{"volume"})

	ReconcileTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "reconcile_total",
		Help:      "Reconcile results. noop is a cheap pass with nothing to apply.",
	}, []string{"app", "result", "trigger"})

	QueueWait = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: namespace,
		Name:      "sync_queue_wait_seconds",
		Help:      "Seconds an app waited in the apply queue.",
		Buckets:   []float64{1, 5, 15, 30, 60, 120, 300, 600, 900},
	}, []string{"trigger"})

	QueueOldest = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "sync_queue_oldest_wait_seconds",
		Help:      "Age of the oldest apply-queue row.",
	})

	// QueueAppWait is the current wait of each app still sitting in the apply queue.
	// The name is distinct from the sync_queue_wait_seconds histogram, which records
	// completed waits by trigger and cannot take an app label.
	QueueAppWait = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "sync_queue_app_wait_seconds",
		Help:      "Seconds an app has been waiting in the apply queue.",
	}, []string{"app"})

	Verifying = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "verifying",
		Help:      "Apps whose health check continues after the sync slot was released.",
	})

	appLastReconcile = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "app_last_reconcile_timestamp",
		Help:      "Unix time of the last reconcile for an app.",
	}, []string{"app"})

	appNextReconcile = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "app_next_reconcile_timestamp",
		Help:      "Unix time of the next periodic reconcile for an app.",
	}, []string{"app"})

	appReconcileOverdue = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "app_reconcile_overdue",
		Help:      "1 when the last reconcile is older than twice the interval.",
	}, []string{"app"})

	appReconcileAttempt = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "app_reconcile_attempt",
		Help:      "Current retry attempt for an app.",
	}, []string{"app"})

	syncBackoff = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "sync_backoff_seconds",
		Help:      "Current pause between sync retries for an app repeating the same error.",
	}, []string{"app"})

	serviceRestartsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "service_restarts_total",
		Help:      "Operator-triggered single service restarts via the API by result.",
	}, []string{"app", "service", "result"})

	secretsProviderUp = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "secrets_provider_up",
		Help:      "1 when the secrets provider is authenticated and reachable.",
	}, []string{"provider"})

	secretsLoginTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "secrets_login_total",
		Help:      "Secrets provider login attempts by result.",
	}, []string{"result"})

	secretsTokenTTL = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "secrets_token_ttl_seconds",
		Help:      "Lease duration of the current secrets provider token.",
	})

	secretsFetchTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "secrets_fetch_total",
		Help:      "Secrets fetches by app and result (ok, stale, error, path_missing).",
	}, []string{"app", "result"})

	secretsLastSuccess = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "secrets_last_success_timestamp_seconds",
		Help:      "Unix time of the last successful secrets render for an app.",
	}, []string{"app"})

	secretsStale = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "secrets_stale",
		Help:      "1 while an app deploys from the cached secrets set.",
	}, []string{"app"})

	secretsVersion = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "secrets_version",
		Help:      "Current KV v2 version number of a secrets path (no values).",
	}, []string{"app", "path"})
)

// ImageSample is one running service image reported by the reconciler.
type ImageSample struct {
	App     string
	Service string
	Image   string
	Digest  string
}

var imageMu sync.Mutex

// SetAppImages replaces tide_app_image_info with the images that are running now.
func SetAppImages(samples []ImageSample) {
	imageMu.Lock()
	defer imageMu.Unlock()
	appImageInfo.Reset()
	for _, sample := range samples {
		app := strings.TrimSpace(sample.App)
		service := strings.TrimSpace(sample.Service)
		image := strings.TrimSpace(sample.Image)
		digest := strings.TrimSpace(sample.Digest)
		if app == "" || service == "" || image == "" {
			continue
		}
		if digest == "" {
			digest = "unknown"
		}
		appImageInfo.WithLabelValues(app, service, image, digest).Set(1)
	}
}

func SetPolicyViolation(app, rule string, value float64) {
	app = strings.TrimSpace(app)
	rule = strings.TrimSpace(rule)
	if app == "" || rule == "" {
		return
	}
	policyViolation.WithLabelValues(app, rule).Set(value)
}

type RestartSample struct {
	App      string
	Service  string
	Restarts int
}

func SetServiceRestarts(samples []RestartSample) {
	imageMu.Lock()
	defer imageMu.Unlock()
	serviceRestarting.Reset()
	for _, sample := range samples {
		app := strings.TrimSpace(sample.App)
		service := strings.TrimSpace(sample.Service)
		if app == "" || service == "" {
			continue
		}
		serviceRestarting.WithLabelValues(app, service).Set(float64(sample.Restarts))
	}
}

func SetImageDrift(samples []ImageSample) {
	imageMu.Lock()
	defer imageMu.Unlock()
	imageDrift.Reset()
	for _, sample := range samples {
		if sample.App == "" || sample.Service == "" {
			continue
		}
		imageDrift.WithLabelValues(sample.App, sample.Service).Set(1)
	}
}

var fleetMu sync.Mutex
var fleetSHA string

func SetFleetRevision(sha string) {
	sha = strings.TrimSpace(sha)
	fleetMu.Lock()
	prev := fleetSHA
	fleetSHA = sha
	fleetMu.Unlock()
	host := Host()
	if prev != "" && prev != sha {
		fleetRevisionInfo.DeleteLabelValues(host, shortFleetSHA(prev))
	}
	if sha == "" {
		return
	}
	fleetRevisionInfo.WithLabelValues(host, shortFleetSHA(sha)).Set(1)
}

func shortFleetSHA(sha string) string {
	sha = strings.TrimSpace(sha)
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func FleetSHA() string {
	fleetMu.Lock()
	defer fleetMu.Unlock()
	return fleetSHA
}

func SetPublicVars(samples []VarSample) {
	imageMu.Lock()
	defer imageMu.Unlock()
	appVarsInfo.Reset()
	for _, sample := range samples {
		if sample.App == "" || sample.Name == "" {
			continue
		}
		appVarsInfo.WithLabelValues(sample.App, sample.Name, sample.Value).Set(1)
	}
}

func SetSyncActivity(queue, running int) {
	SyncQueueLength.Set(float64(queue))
	SyncRunning.Set(float64(running))
}

// ObserveReconcile counts one reconcile result.
func ObserveReconcile(app, result, trigger string) {
	if app == "" {
		app = "unknown"
	}
	if result == "" {
		result = "failed"
	}
	if trigger == "" {
		trigger = "commit"
	}
	ReconcileTotal.WithLabelValues(app, result, trigger).Inc()
}

// ObserveQueueWait records how long an app sat in the queue.
func ObserveQueueWait(trigger string, wait time.Duration) {
	if trigger == "" {
		trigger = "commit"
	}
	if wait < 0 {
		wait = 0
	}
	QueueWait.WithLabelValues(trigger).Observe(wait.Seconds())
}

// SetQueueOldest sets the age of the oldest queued app.
func SetQueueOldest(wait time.Duration) {
	if wait < 0 {
		wait = 0
	}
	QueueOldest.Set(wait.Seconds())
}

// SetQueueAppWaits replaces per-app queue waits. When allApps is provided, idle apps emit 0.
func SetQueueAppWaits(waits map[string]time.Duration, allApps ...string) {
	QueueAppWait.Reset()
	for _, name := range allApps {
		name = strings.TrimSpace(name)
		if name != "" {
			QueueAppWait.WithLabelValues(name).Set(0)
		}
	}
	for app, wait := range waits {
		app = strings.TrimSpace(app)
		if app == "" {
			continue
		}
		if wait < 0 {
			wait = 0
		}
		QueueAppWait.WithLabelValues(app).Set(wait.Seconds())
	}
}

func snapshotImageNotFound(app AppSnapshot) float64 {
	// Pending without containers is not an error alert surface.
	if strings.TrimSpace(app.Status) == "pending" {
		return 0
	}
	if strings.TrimSpace(app.Status) == "image_not_found" || strings.TrimSpace(app.LastSyncErrorCode) == syncerr.CodeImageNotFound {
		return 1
	}
	msg := strings.ToLower(app.LastSyncError)
	if strings.Contains(msg, "image_not_found") || (strings.Contains(msg, "pull_failed") && strings.Contains(msg, "not_found")) {
		return 1
	}
	return 0
}

// SetVerifying sets how many apps are in background health checks.
func SetVerifying(n int) {
	Verifying.Set(float64(n))
}

// SetReconcileSchedule publishes the last and next reconcile times.
func SetReconcileSchedule(app string, last, next time.Time, overdue bool, attempt int) {
	if app == "" {
		return
	}
	if !last.IsZero() {
		appLastReconcile.WithLabelValues(app).Set(float64(last.Unix()))
	}
	if !next.IsZero() {
		appNextReconcile.WithLabelValues(app).Set(float64(next.Unix()))
	}
	if overdue {
		appReconcileOverdue.WithLabelValues(app).Set(1)
	} else {
		appReconcileOverdue.WithLabelValues(app).Set(0)
	}
	appReconcileAttempt.WithLabelValues(app).Set(float64(attempt))
}

// VarSample is one public variable exported to metrics.
type VarSample struct {
	App   string
	Name  string
	Value string
}

// Register registers process counters/histograms and an apps collector.
func Register(registry prometheus.Registerer, lister AppLister) error {
	// Runtime introspection for leak and capacity dashboards:
	// go_goroutines, process_open_fds, process_resident_memory_bytes, ...
	runtimeCollectors := []prometheus.Collector{
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	}
	collectors := []prometheus.Collector{
		ReconcileLoopsTotal,
		SyncTotal,
		SyncDurationSeconds,
		RequeueTotal,
		SyncErrorsTotal,
		GitAuthFailuresTotal,
		FleetLastSuccessTimestamp,
		FleetErrorsTotal,
		ReconcileLastSuccessTimestamp,
		DeployBlockedTotal,
		TemplateRolloutHeld,
		CICheckLastTimestamp,
		WatchActionsTotal,
		WatchHashErrors,
		DirtyWorktreeTotal,
		BuildInfo,
		FleetHostFileMissing,
		TenantHeld,
		HostAppStatus,
		TenantAppStatus,
		AppReloadsTotal,
		GitFetchErrorsTotal,
		GitLastSuccessTimestamp,
		LastSyncTimestamp,
		envDrift,
		envHashApplied,
		envHashAdopted,
		envKeyMissing,
		envFileInsecure,
		envDebouncePending,
		syncErrorInfo,
		appImageInfo,
		policyViolation,
		imageDrift,
		serviceRestarting,
		fleetRevisionInfo,
		appVarsInfo,
		SyncQueueLength,
		SyncRunning,
		PullRunning,
		DeploysTotal,
		RepoMigrationsTotal,
		ImageGCRemoved,
		VolumesCreated,
		ReconcileTotal,
		QueueWait,
		QueueOldest,
		QueueAppWait,
		Verifying,
		appLastReconcile,
		appNextReconcile,
		appReconcileOverdue,
		appReconcileAttempt,
		syncBackoff,
		serviceRestartsTotal,
		secretsProviderUp,
		secretsLoginTotal,
		secretsTokenTTL,
		secretsFetchTotal,
		secretsLastSuccess,
		secretsStale,
		secretsVersion,
		newAppsCollector(lister),
		newContainersCollector(),
	}
	for _, c := range append(collectors, runtimeCollectors...) {
		if err := registry.Register(c); err != nil {
			return err
		}
	}
	return nil
}

// Handler returns an HTTP handler for GET /metrics. Every series carries the
// uniform host label so dashboards can join Tide metrics with node exporter.
func Handler(registry prometheus.Gatherer) http.Handler {
	return promhttp.HandlerFor(hostLabelGatherer{gatherer: registry}, promhttp.HandlerOpts{})
}

type appsCollector struct {
	lister AppLister

	appsDesc                        *prometheus.Desc
	syncStatusDesc                  *prometheus.Desc
	lastSyncTimestampDesc           *prometheus.Desc
	lastSyncErrorDesc               *prometheus.Desc
	commitDriftDesc                 *prometheus.Desc
	syncInProgressDesc              *prometheus.Desc
	lastSuccessfulSyncTimestampDesc *prometheus.Desc
	syncSuccessAgeSecondsDesc       *prometheus.Desc
	suspendedDesc                   *prometheus.Desc
	rolledBackDesc                  *prometheus.Desc
	currentUnhealthyDesc            *prometheus.Desc
	revisionDesc                    *prometheus.Desc
	imageNotFoundDesc               *prometheus.Desc
}

func newAppsCollector(lister AppLister) *appsCollector {
	return &appsCollector{
		lister: lister,
		appsDesc: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "apps"),
			"Number of registered apps by status.",
			[]string{"status"},
			nil,
		),
		syncStatusDesc: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "app_sync_status"),
			"Current sync status of an app (1 for the active status).",
			[]string{"app_id", "app_name", "tenant", "status"},
			nil,
		),
		lastSyncTimestampDesc: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "app_last_sync_timestamp_seconds"),
			"Unix timestamp of the last sync attempt for an app.",
			[]string{"app_id", "app_name"},
			nil,
		),
		lastSyncErrorDesc: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "app_last_sync_error"),
			"Whether the app currently has a last sync error (1=yes, 0=no).",
			[]string{"app_id", "app_name", "tenant", "code", "stage", "error"},
			nil,
		),
		commitDriftDesc: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "app_commit_drift"),
			"Whether last_seen_commit differs from last_synced_commit (1=yes, 0=no).",
			[]string{"app_id", "app_name"},
			nil,
		),
		syncInProgressDesc: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "app_sync_in_progress"),
			"Whether an app sync is currently in progress (1=yes, 0=no).",
			[]string{"app_id", "app_name"},
			nil,
		),
		lastSuccessfulSyncTimestampDesc: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "app_last_successful_sync_timestamp_seconds"),
			"Unix timestamp of the last successful sync (status=synced); 0 if never synced successfully.",
			[]string{"app_id", "app_name"},
			nil,
		),
		syncSuccessAgeSecondsDesc: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "app_sync_success_age_seconds"),
			"Seconds since the last successful sync; -1 if never synced successfully.",
			[]string{"app_id", "app_name"},
			nil,
		),
		suspendedDesc: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "app_suspended"),
			"Whether automatic reconciliation is paused for the app (1=yes, 0=no).",
			[]string{"app"},
			nil,
		),
		rolledBackDesc: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "app_rolled_back"),
			"1 while a failed revision was rolled back and the last healthy revision is running.",
			[]string{"app", "reason", "failed_revision", "running_revision"},
			nil,
		),
		currentUnhealthyDesc: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "app_current_unhealthy"),
			"1 while the running revision itself fails health and there is no other healthy revision to roll back to.",
			[]string{"app", "revision"},
			nil,
		),
		revisionDesc: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "app_revision"),
			"Requested revision ref for the app (value always 1; commit SHAs are never placed in labels).",
			[]string{"app", "ref"},
			nil,
		),
		imageNotFoundDesc: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "app_image_not_found"),
			"1 when the image manifest is missing and the app waits until desired state changes.",
			[]string{"app"},
			nil,
		),
	}
}

func (c *appsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.appsDesc
	ch <- c.syncStatusDesc
	ch <- c.lastSyncTimestampDesc
	ch <- c.lastSyncErrorDesc
	ch <- c.commitDriftDesc
	ch <- c.syncInProgressDesc
	ch <- c.lastSuccessfulSyncTimestampDesc
	ch <- c.syncSuccessAgeSecondsDesc
	ch <- c.suspendedDesc
	ch <- c.rolledBackDesc
	ch <- c.currentUnhealthyDesc
	ch <- c.revisionDesc
	ch <- c.imageNotFoundDesc
}

func (c *appsCollector) Collect(ch chan<- prometheus.Metric) {
	if c.lister == nil {
		return
	}

	now := time.Now()
	apps := c.lister.ListAppSnapshots()
	statusCounts := map[string]float64{}
	tenantStatus := map[string]map[string]float64{}

	for _, app := range apps {
		id := strings.TrimSpace(app.ID)
		name := strings.TrimSpace(app.Name)
		ten := strings.TrimSpace(app.Tenant)
		if ten == "" {
			ten = "_"
		}
		status := strings.TrimSpace(app.Status)
		if status == "" {
			status = "unknown"
		}
		statusCounts[status]++
		if tenantStatus[ten] == nil {
			tenantStatus[ten] = map[string]float64{}
		}
		tenantStatus[ten][status]++

		ch <- prometheus.MustNewConstMetric(c.syncStatusDesc, prometheus.GaugeValue, 1, id, name, ten, status)

		var lastSync float64
		if !app.LastSyncAt.IsZero() {
			lastSync = float64(app.LastSyncAt.Unix())
		}
		ch <- prometheus.MustNewConstMetric(c.lastSyncTimestampDesc, prometheus.GaugeValue, lastSync, id, name)

		var hasError float64
		code := strings.TrimSpace(app.LastSyncErrorCode)
		stage := strings.TrimSpace(app.LastSyncErrorStage)
		if code == "" {
			code = "none"
		}
		if stage == "" {
			stage = "none"
		}
		errText := ""
		// image_not_found with status pending (no containers) is not an error.
		pendingImageMiss := strings.TrimSpace(app.Status) == "pending" &&
			(code == syncerr.CodeImageNotFound || strings.Contains(strings.ToLower(app.LastSyncError), "image_not_found"))
		if strings.TrimSpace(app.LastSyncError) != "" && !pendingImageMiss {
			hasError = 1
			errText = metricErrorText(app.LastSyncError)
		}
		ch <- prometheus.MustNewConstMetric(c.lastSyncErrorDesc, prometheus.GaugeValue, hasError, id, name, ten, code, stage, errText)

		var suspended float64
		if app.Suspended {
			suspended = 1
		}
		appLabel := name
		if appLabel == "" {
			appLabel = id
		}
		ch <- prometheus.MustNewConstMetric(c.suspendedDesc, prometheus.GaugeValue, suspended, appLabel)
		ch <- prometheus.MustNewConstMetric(c.imageNotFoundDesc, prometheus.GaugeValue, snapshotImageNotFound(app), appLabel)

		ref := strings.TrimSpace(app.Revision)
		if gitrev.IsFullSHA(ref) || looksLikeHexSHA(ref) {
			ref = "pinned"
		}
		if ref == "" {
			ref = strings.TrimSpace(app.Branch)
		}
		if ref == "" {
			ref = "main"
		}
		ch <- prometheus.MustNewConstMetric(c.revisionDesc, prometheus.GaugeValue, 1, appLabel, ref)

		rejected := strings.TrimSpace(app.RejectedCommit)
		healthy := strings.TrimSpace(app.LastHealthyCommit)
		seen := strings.TrimSpace(app.LastSeenCommit)
		if rejected != "" && healthy != "" && seen == rejected && strings.TrimSpace(app.LastSyncedCommit) == healthy {
			if rejected != healthy || app.RejectedVarsDiffer {
				ch <- prometheus.MustNewConstMetric(c.rolledBackDesc, prometheus.GaugeValue, 1, appLabel, rollbackReasonLabel(app.LastSyncError), shortRevision(rejected), shortRevision(healthy))
			} else {
				ch <- prometheus.MustNewConstMetric(c.currentUnhealthyDesc, prometheus.GaugeValue, 1, appLabel, shortRevision(healthy))
			}
		} else if healthy != "" && code == syncerr.CodeRollbackFailed {
			ch <- prometheus.MustNewConstMetric(c.currentUnhealthyDesc, prometheus.GaugeValue, 1, appLabel, shortRevision(healthy))
		}

		var drift float64
		synced := strings.TrimSpace(app.LastSyncedCommit)
		if seen != "" && seen != synced {
			drift = 1
		}
		ch <- prometheus.MustNewConstMetric(c.commitDriftDesc, prometheus.GaugeValue, drift, id, name)

		var inProgress float64
		if status == "syncing" {
			inProgress = 1
		}
		ch <- prometheus.MustNewConstMetric(c.syncInProgressDesc, prometheus.GaugeValue, inProgress, id, name)

		var lastSuccess float64
		age := float64(-1)
		if status == "synced" && !app.LastSyncAt.IsZero() && strings.TrimSpace(app.LastSyncError) == "" {
			lastSuccess = float64(app.LastSyncAt.Unix())
			age = now.Sub(app.LastSyncAt).Seconds()
			if age < 0 {
				age = 0
			}
		}
		ch <- prometheus.MustNewConstMetric(c.lastSuccessfulSyncTimestampDesc, prometheus.GaugeValue, lastSuccess, id, name)
		ch <- prometheus.MustNewConstMetric(c.syncSuccessAgeSecondsDesc, prometheus.GaugeValue, age, id, name)
	}

	HostAppStatus.Reset()
	for status, count := range statusCounts {
		ch <- prometheus.MustNewConstMetric(c.appsDesc, prometheus.GaugeValue, count, status)
		HostAppStatus.WithLabelValues(status).Set(count)
	}
	TenantAppStatus.Reset()
	for ten, byStatus := range tenantStatus {
		for status, count := range byStatus {
			TenantAppStatus.WithLabelValues(ten, status).Set(count)
		}
	}
}

// ObserveSync records sync attempt metrics.
func ObserveSync(appID, appName string, duration time.Duration, err error) {
	ObserveSyncResult(appID, appName, duration, err, "")
}

// ObserveSyncResult is ObserveSync with an optional resulting status.
// Pending image_not_found is recorded as a sync attempt but not as TideAppSyncErrors.
func ObserveSyncResult(appID, appName string, duration time.Duration, err error, status string) {
	result := "success"
	if err != nil {
		result = "error"
		code, stage := "unknown", "unknown"
		type coded interface {
			GetCode() string
			GetStage() string
		}
		if c, ok := err.(coded); ok {
			code, stage = c.GetCode(), c.GetStage()
		}
		pendingImageMiss := strings.TrimSpace(status) == "pending" &&
			(code == syncerr.CodeImageNotFound || strings.Contains(strings.ToLower(fmt.Sprint(err)), "image_not_found"))
		if !pendingImageMiss {
			SyncErrorsTotal.WithLabelValues(appID, appName, code, stage).Inc()
			SetSyncErrorInfo(appName, code, stage)
		} else {
			ClearSyncErrorInfo(appName)
			result = "pending"
		}
		if code == "git_auth" {
			GitAuthFailuresTotal.WithLabelValues("app", appName).Inc()
		}
	} else {
		ClearSyncErrorInfo(appName)
	}
	SyncTotal.WithLabelValues(appID, appName, result).Inc()
	SyncDurationSeconds.WithLabelValues(appID, appName).Observe(duration.Seconds())
}

// ObserveRequeue records a reconciliation requeue with a reason label.
func ObserveRequeue(appID, appName, reason string) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "unknown"
	}
	RequeueTotal.WithLabelValues(appID, appName, reason).Inc()
}

// SetEnvDrift sets whether an app's external env_file hash differs from applied.
func SetEnvDrift(app string, drifted bool) {
	app = strings.TrimSpace(app)
	if app == "" {
		app = "unknown"
	}
	v := 0.0
	if drifted {
		v = 1
	}
	envDrift.WithLabelValues(app).Set(v)
}

// ObserveVolumeCreated counts one external volume Tide created.
func ObserveVolumeCreated(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	VolumesCreated.WithLabelValues(name).Inc()
}

// ObserveReconcileSuccess records last successful reconcile timestamp.
func ObserveReconcileSuccess() {
	ReconcileLastSuccessTimestamp.Set(float64(time.Now().Unix()))
}

var deployBlockReasons = []string{"ci_pending", "ci_failed", "ci_error"}

// ObserveDeployBlocked marks deploy_blocked{app,reason,pipeline_source}=1 and clears other series for the app.
func ObserveDeployBlocked(app, reason, source string) {
	app = strings.TrimSpace(app)
	reason = strings.TrimSpace(reason)
	source = strings.TrimSpace(source)
	if app == "" {
		app = "unknown"
	}
	if reason == "" {
		reason = "unknown"
	}
	DeployBlockedTotal.DeletePartialMatch(prometheus.Labels{"app": app})
	known := false
	for _, item := range deployBlockReasons {
		v := 0.0
		if item == reason {
			v = 1
			known = true
		}
		DeployBlockedTotal.WithLabelValues(app, item, source).Set(v)
	}
	if !known {
		DeployBlockedTotal.WithLabelValues(app, reason, source).Set(1)
	}
	CICheckLastTimestamp.WithLabelValues(app).Set(float64(time.Now().Unix()))
}

// ClearDeployBlocked removes deploy_blocked series for the app.
func ClearDeployBlocked(app string) {
	app = strings.TrimSpace(app)
	if app == "" {
		app = "unknown"
	}
	DeployBlockedTotal.DeletePartialMatch(prometheus.Labels{"app": app})
}

func SetTemplateRolloutHeld(app, template string) {
	app = strings.TrimSpace(app)
	if app == "" {
		app = "unknown"
	}
	TemplateRolloutHeld.WithLabelValues(app, strings.TrimSpace(template)).Set(1)
}

func ClearTemplateRolloutHeld(app string) {
	app = strings.TrimSpace(app)
	if app == "" {
		app = "unknown"
	}
	TemplateRolloutHeld.DeletePartialMatch(prometheus.Labels{"app": app})
}

// SetWatchHashError sets whether the last watch_files hash failed.
func SetWatchHashError(app string, failed bool) {
	app = strings.TrimSpace(app)
	if app == "" {
		app = "unknown"
	}
	v := 0.0
	if failed {
		v = 1
	}
	WatchHashErrors.WithLabelValues(app).Set(v)
}

// ObserveDirtyWorktree increments dirty worktree counter.
func ObserveDirtyWorktree(app, action string) {
	app = strings.TrimSpace(app)
	action = strings.TrimSpace(action)
	if app == "" {
		app = "unknown"
	}
	if action == "" {
		action = "refuse"
	}
	DirtyWorktreeTotal.WithLabelValues(app, action).Inc()
}

// ObserveWatchAction increments watch_file action counter.
func ObserveWatchAction(app string) {
	app = strings.TrimSpace(app)
	if app == "" {
		app = "unknown"
	}
	WatchActionsTotal.WithLabelValues(app).Inc()
}

func shortRevision(rev string) string {
	rev = strings.TrimSpace(rev)
	if len(rev) > 12 {
		return rev[:12]
	}
	return rev
}

func rollbackReasonLabel(msg string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(msg)), "unhealthy") {
		return "unhealthy"
	}
	return "health_timeout"
}

var (
	metricPipelineIDRe = regexp.MustCompile(`(?i)\b(pipeline[\s_]*id|job[\s_]*id)\s*[=:]\s*\d+`)
	metricUserRe       = regexp.MustCompile(`(?i)\b(user|user_id|actor|triggered_by)\s*[=:]\s*[^\s,;)]+`)
	metricHexSHARe     = regexp.MustCompile(`\b[0-9a-fA-F]{7,64}\b`)
)

func looksLikeHexSHA(token string) bool {
	if len(token) == 40 || len(token) == 64 {
		return metricHexSHARe.MatchString(token)
	}
	if len(token) < 7 || len(token) > 64 || !metricHexSHARe.MatchString(token) {
		return false
	}
	hasDigit := false
	for _, r := range token {
		if r >= '0' && r <= '9' {
			hasDigit = true
			break
		}
	}
	return hasDigit
}

func metricErrorText(msg string) string {
	msg = strings.Join(strings.Fields(msg), " ")
	msg = metricPipelineIDRe.ReplaceAllString(msg, "$1=redacted")
	msg = metricUserRe.ReplaceAllString(msg, "$1=redacted")
	msg = metricHexSHARe.ReplaceAllStringFunc(msg, func(tok string) string {
		if looksLikeHexSHA(tok) {
			return "<sha>"
		}
		return tok
	})
	if len(msg) > 180 {
		msg = msg[:180]
	}
	return msg
}

// EnsureGitFetchErrors creates a 0 series for every reason so alerts can use
// increase() before the first real failure.
func EnsureGitFetchErrors(repos ...string) {
	reasons := []string{giterr.ReasonAuth, giterr.ReasonNetwork, giterr.ReasonNotFound, giterr.ReasonOther}
	for _, repo := range repos {
		repo = repoLabel(repo)
		if repo == "unknown" {
			continue
		}
		for _, reason := range reasons {
			GitFetchErrorsTotal.WithLabelValues(repo, reason).Add(0)
		}
	}
}

// EnsureAppReloads creates zero series for success and error before the first reload.
func EnsureAppReloads(apps ...string) {
	for _, app := range apps {
		app = strings.TrimSpace(app)
		if app == "" {
			continue
		}
		AppReloadsTotal.WithLabelValues(app, "success").Add(0)
		AppReloadsTotal.WithLabelValues(app, "error").Add(0)
	}
}

// ForgetApp drops metric series for an app removed from fleet.
// repoStillUsed keeps git series when another app still uses the same repository.
func ForgetApp(name, id, repo string, repoStillUsed bool) {
	name = strings.TrimSpace(name)
	id = strings.TrimSpace(id)
	if name != "" {
		for _, labels := range []prometheus.Labels{
			{"app": name},
			{"app_name": name},
		} {
			envDrift.DeletePartialMatch(labels)
			WatchHashErrors.DeletePartialMatch(labels)
			LastSyncTimestamp.DeletePartialMatch(labels)
			AppReloadsTotal.DeletePartialMatch(labels)
			DeployBlockedTotal.DeletePartialMatch(labels)
			TemplateRolloutHeld.DeletePartialMatch(labels)
			CICheckLastTimestamp.DeletePartialMatch(labels)
			WatchActionsTotal.DeletePartialMatch(labels)
			syncErrorInfo.DeletePartialMatch(labels)
			DirtyWorktreeTotal.DeletePartialMatch(labels)
			SyncTotal.DeletePartialMatch(labels)
			SyncDurationSeconds.DeletePartialMatch(labels)
			RequeueTotal.DeletePartialMatch(labels)
			SyncErrorsTotal.DeletePartialMatch(labels)
			envHashApplied.DeletePartialMatch(labels)
			RepoMigrationsTotal.DeletePartialMatch(labels)
			syncBackoff.DeletePartialMatch(labels)
			serviceRestartsTotal.DeletePartialMatch(labels)
			secretsFetchTotal.DeletePartialMatch(labels)
			secretsLastSuccess.DeletePartialMatch(labels)
			secretsStale.DeletePartialMatch(labels)
			secretsVersion.DeletePartialMatch(labels)
			GitAuthFailuresTotal.DeletePartialMatch(prometheus.Labels{"name": name})
		}
	}
	if id != "" {
		for _, labels := range []prometheus.Labels{
			{"app_id": id},
		} {
			SyncTotal.DeletePartialMatch(labels)
			SyncDurationSeconds.DeletePartialMatch(labels)
			RequeueTotal.DeletePartialMatch(labels)
			SyncErrorsTotal.DeletePartialMatch(labels)
			envHashApplied.DeletePartialMatch(labels)
		}
	}
	if repoStillUsed {
		return
	}
	repo = repoLabel(repo)
	if repo == "unknown" {
		return
	}
	GitFetchErrorsTotal.DeletePartialMatch(prometheus.Labels{"repo": repo})
	GitLastSuccessTimestamp.DeletePartialMatch(prometheus.Labels{"repo": repo})
}

// ObserveAppReload counts a watch_files reload or restart.
func ObserveAppReload(app, result string) {
	app = strings.TrimSpace(app)
	if app == "" {
		app = "unknown"
	}
	if result != "success" {
		result = "error"
	}
	AppReloadsTotal.WithLabelValues(app, result).Inc()
}

// ObserveGitFetch records a git ls-remote or fetch. A nil error is a success.
// On failure the caller keeps the last deployed revision; this only counts the error.
func ObserveGitFetch(repo string, err error) {
	repo = repoLabel(repo)
	EnsureGitFetchErrors(repo)
	if err == nil {
		GitLastSuccessTimestamp.WithLabelValues(repo).Set(float64(time.Now().Unix()))
		return
	}
	reason := giterr.Reason(err)
	if reason == "" {
		reason = giterr.ReasonOther
	}
	GitFetchErrorsTotal.WithLabelValues(repo, reason).Inc()
	if reason == giterr.ReasonAuth {
		GitAuthFailuresTotal.WithLabelValues("repo", repo).Inc()
	}
}

// SetLastSyncTimestamp sets tide_last_sync_timestamp_seconds{app}.
func SetLastSyncTimestamp(app string) {
	app = strings.TrimSpace(app)
	if app == "" {
		app = "unknown"
	}
	LastSyncTimestamp.WithLabelValues(app).Set(float64(time.Now().Unix()))
}

// SetSyncBackoff sets tide_sync_backoff_seconds{app}; 0 means no pause.
func SetSyncBackoff(app string, seconds float64) {
	app = strings.TrimSpace(app)
	if app == "" {
		app = "unknown"
	}
	if seconds < 0 {
		seconds = 0
	}
	syncBackoff.WithLabelValues(app).Set(seconds)
}

// ObserveServiceRestart counts one operator-triggered service restart via the API.
func ObserveServiceRestart(app, service, result string) {
	app = strings.TrimSpace(app)
	service = strings.TrimSpace(service)
	if app == "" || service == "" {
		return
	}
	if result != "ok" {
		result = "error"
	}
	serviceRestartsTotal.WithLabelValues(app, service, result).Inc()
}

// SetSecretsProviderUp sets tide_secrets_provider_up{provider}.
func SetSecretsProviderUp(provider string, up bool) {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		provider = "openbao"
	}
	v := 0.0
	if up {
		v = 1
	}
	secretsProviderUp.WithLabelValues(provider).Set(v)
}

// ObserveSecretsLogin counts one provider login attempt.
func ObserveSecretsLogin(result string) {
	if result != "success" {
		result = "error"
	}
	secretsLoginTotal.WithLabelValues(result).Inc()
}

// SetSecretsTokenTTL sets tide_secrets_token_ttl_seconds.
func SetSecretsTokenTTL(seconds float64) {
	if seconds < 0 {
		seconds = 0
	}
	secretsTokenTTL.Set(seconds)
}

// ObserveSecretsFetch counts one secrets fetch/render for an app.
func ObserveSecretsFetch(app, result string) {
	app = strings.TrimSpace(app)
	if app == "" {
		app = "unknown"
	}
	switch result {
	case "ok", "stale", "path_missing":
	default:
		result = "error"
	}
	secretsFetchTotal.WithLabelValues(app, result).Inc()
}

// SetSecretsLastSuccess sets tide_secrets_last_success_timestamp_seconds{app}.
func SetSecretsLastSuccess(app string, at time.Time) {
	app = strings.TrimSpace(app)
	if app == "" || at.IsZero() {
		return
	}
	secretsLastSuccess.WithLabelValues(app).Set(float64(at.Unix()))
}

// SetSecretsStale sets tide_secrets_stale{app}.
func SetSecretsStale(app string, stale bool) {
	app = strings.TrimSpace(app)
	if app == "" {
		return
	}
	v := 0.0
	if stale {
		v = 1
	}
	secretsStale.WithLabelValues(app).Set(v)
}

// SetSecretsVersion sets tide_secrets_version{app,path}.
func SetSecretsVersion(app, path string, version int) {
	app = strings.TrimSpace(app)
	path = strings.TrimSpace(path)
	if app == "" || path == "" || version < 1 {
		return
	}
	secretsVersion.WithLabelValues(app, path).Set(float64(version))
}

func repoLabel(raw string) string {
	raw = strings.TrimSpace(raw)
	if i := strings.Index(raw, "://"); i >= 0 {
		rest := raw[i+3:]
		if at := strings.LastIndex(rest, "@"); at >= 0 {
			raw = raw[:i+3] + rest[at+1:]
		}
	}
	if raw == "" {
		return "unknown"
	}
	return raw
}

// SetFleetHostFileMissing sets tide_fleet_host_file_missing.
func SetFleetHostFileMissing(missing bool) {
	if missing {
		FleetHostFileMissing.Set(1)
		return
	}
	FleetHostFileMissing.Set(0)
}

// SetBuildInfo sets tide_build_info{version=...} 1.
func SetBuildInfo(version string) {
	version = strings.TrimSpace(version)
	if version == "" {
		version = "dev"
	}
	BuildInfo.Reset()
	BuildInfo.WithLabelValues(version).Set(1)
}

// SetEnvHashApplied records when an env hash was applied.
func SetEnvHashApplied(appID, appName string, at time.Time) {
	if at.IsZero() {
		return
	}
	envHashApplied.WithLabelValues(appID, appName).Set(float64(at.Unix()))
}

// IncEnvHashAdopted increments the adopt-without-redeploy counter.
func IncEnvHashAdopted(app string) {
	app = strings.TrimSpace(app)
	if app == "" {
		app = "unknown"
	}
	envHashAdopted.WithLabelValues(app).Inc()
}

// SetEnvKeyMissing marks required keys that are absent/empty in env files.
func SetEnvKeyMissing(app string, required []string, present map[string]string) {
	app = strings.TrimSpace(app)
	if app == "" {
		app = "unknown"
	}
	envKeyMissing.DeletePartialMatch(prometheus.Labels{"app": app})
	for _, key := range required {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		v := 0.0
		val, ok := present[key]
		if !ok || strings.TrimSpace(val) == "" || strings.TrimSpace(val) == "__INVALID__" {
			v = 1
		}
		envKeyMissing.WithLabelValues(app, key).Set(v)
	}
}

// ClearEnvKeyMissing clears env_key_missing series for an app.
func ClearEnvKeyMissing(app string) {
	app = strings.TrimSpace(app)
	if app == "" {
		return
	}
	envKeyMissing.DeletePartialMatch(prometheus.Labels{"app": app})
}

// SetEnvFileInsecure sets whether an env file has insecure permissions.
func SetEnvFileInsecure(app, path string, insecure bool) {
	app = strings.TrimSpace(app)
	path = strings.TrimSpace(path)
	if app == "" {
		app = "unknown"
	}
	if path == "" {
		return
	}
	v := 0.0
	if insecure {
		v = 1
	}
	envFileInsecure.WithLabelValues(app, path).Set(v)
}

// SetEnvDebouncePending sets whether an app is waiting for env debounce.
func SetEnvDebouncePending(app string, pending bool) {
	app = strings.TrimSpace(app)
	if app == "" {
		app = "unknown"
	}
	v := 0.0
	if pending {
		v = 1
	}
	envDebouncePending.WithLabelValues(app).Set(v)
}

// SetSyncErrorInfo exposes the latest sync error code/stage for alerts.
func SetSyncErrorInfo(app, code, stage string) {
	app = strings.TrimSpace(app)
	if app == "" {
		return
	}
	syncErrorInfo.DeletePartialMatch(prometheus.Labels{"app": app})
	if code == "" {
		code = "unknown"
	}
	if stage == "" {
		stage = "unknown"
	}
	syncErrorInfo.WithLabelValues(app, code, stage).Set(1)
}

// ClearSyncErrorInfo clears the last sync error info gauge for an app.
func ClearSyncErrorInfo(app string) {
	app = strings.TrimSpace(app)
	if app == "" {
		return
	}
	syncErrorInfo.DeletePartialMatch(prometheus.Labels{"app": app})
}

// TenantHoldSample is one held tenant for metrics export.
type TenantHoldSample struct {
	Tenant string
	Reason string
}

// SetTenantHolds replaces tide_tenant_held series from the current hold list.
func SetTenantHolds(holds []TenantHoldSample) {
	TenantHeld.Reset()
	for _, h := range holds {
		ten := strings.TrimSpace(h.Tenant)
		reason := strings.TrimSpace(h.Reason)
		if ten == "" {
			continue
		}
		if reason == "" {
			reason = "unknown"
		}
		TenantHeld.WithLabelValues(ten, reason).Set(1)
	}
}

// ObserveFleetSuccess records a successful fleet reconcile.
func ObserveFleetSuccess() {
	FleetLastSuccessTimestamp.Set(float64(time.Now().Unix()))
}

// ObserveFleetError increments fleet error counter.
func ObserveFleetError(code string) {
	code = strings.TrimSpace(code)
	if code == "" {
		code = "unknown"
	}
	FleetErrorsTotal.WithLabelValues(code).Inc()
	if code == "git_auth" {
		GitAuthFailuresTotal.WithLabelValues("fleet", "fleet").Inc()
	}
}

// ObserveRepoMigration counts a source migration outcome by mode (no_restart, restarted, failed) and bounded reason.
func ObserveRepoMigration(app, mode, reason string) {
	app = strings.TrimSpace(app)
	if app == "" {
		app = "unknown"
	}
	mode = strings.TrimSpace(mode)
	if mode == "" {
		mode = "unknown"
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "unknown"
	}
	RepoMigrationsTotal.WithLabelValues(app, mode, reason).Inc()
}
