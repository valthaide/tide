package compose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/valthaide/tide/internal/envcompat"
	"github.com/valthaide/tide/internal/fleetcheck"
	"github.com/valthaide/tide/internal/fsperm"
	"github.com/valthaide/tide/internal/metrics"
	"github.com/valthaide/tide/internal/redact"
	"github.com/valthaide/tide/internal/repoauth"
	"github.com/valthaide/tide/internal/syncerr"
)

// ComposeExecutor handles Docker Compose operations.
type ComposeExecutor struct {
	WorkDir string
	Logger  *slog.Logger
	// FleetCheckoutDir is the fleet checkout root holding templates/<name>/.
	// It is wired from the fleet reconciler; TIDE_FLEET_CHECKOUT_DIR is a fallback.
	FleetCheckoutDir string

	sourcesMu sync.Mutex
	sources   map[string]Invocation

	toolchainMu      sync.Mutex
	dockerResolution dockerCommandResolution
	resolutionAt     time.Time

	projectsMu sync.Mutex
	projects   map[string]string
	portsMu    sync.Mutex
	portOwner  map[int]string
	digestMu   sync.Mutex
	expected   map[string]map[string]string
	refs       map[string]map[string]string
	imageMu    sync.Mutex
	imageCache map[string]cachedImage
	PullGate   SlotGate

	obsMu        sync.Mutex
	obsByProject map[string][]containerObs
}

// ProjectRuntimeState summarizes runtime state for one compose project.
type ProjectRuntimeState struct {
	ContainerCount int
	RunningCount   int
	ExitedCount    int
	UnhealthyCount int
	StartingCount  int
	// FlappingCount is containers that stay up only by restarting.
	FlappingCount int
	// NotReady lists container names that are not ready (unhealthy, starting, exited, or flapping).
	NotReady []string
	// Failure is a specific reason, such as "oneshot_failed: init exit 1" or "restarting: php 4 restarts".
	Failure string
	// Oneshot is a short status such as "migrate completed exit 0".
	Oneshot  string
	Restarts map[string]int
}

// Ready reports whether every service container is running and past healthcheck start.
// Containers without a healthcheck are ready once they are up.
func (s ProjectRuntimeState) Ready() bool {
	if s.ContainerCount == 0 {
		return false
	}
	return s.RunningCount == s.ContainerCount && s.ExitedCount == 0 && s.UnhealthyCount == 0 && s.StartingCount == 0 && s.FlappingCount == 0
}

// IsHealthy reports whether all tracked service containers are running and healthy.
func (s ProjectRuntimeState) IsHealthy() bool {
	if s.ContainerCount == 0 {
		return false
	}
	return s.RunningCount == s.ContainerCount && s.ExitedCount == 0 && s.UnhealthyCount == 0 && s.FlappingCount == 0
}

// NewComposeExecutor creates a new executor.
func NewComposeExecutor(logger *slog.Logger) *ComposeExecutor {
	return &ComposeExecutor{
		WorkDir: envcompat.ResolveRuntimeDir(),
		Logger:  logger,
	}
}

// Apply executes the compose file.
func (e *ComposeExecutor) Apply(
	ctx context.Context,
	appID, content string,
	envVars map[string]string,
	repoURL, branch, composePath, commitHash string,
	repoAuthMethod string,
	repoSecret []byte,
	onProgress func(string),
) (string, error) {
	return e.ApplyImages(ctx, appID, content, envVars, repoURL, branch, composePath, commitHash, repoAuthMethod, repoSecret, ApplyOptions{}, onProgress)
}

// ApplyImages executes the compose file with fleet vars and the build policy.
func (e *ComposeExecutor) ApplyImages(
	ctx context.Context,
	appID, content string,
	envVars map[string]string,
	repoURL, branch, composePath, commitHash string,
	repoAuthMethod string,
	repoSecret []byte,
	opts ApplyOptions,
	onProgress func(string),
) (string, error) {
	// Git, compose config, registry login and image inspect stay on the sync
	// deadline. Pull and one-shot waits have their own clocks, started later.
	callerCtx := ctx
	if opts.SyncTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(callerCtx, opts.SyncTimeout)
		defer cancel()
	}
	var syncLog strings.Builder
	emitProgress := func() {
		if onProgress != nil {
			onProgress(strings.TrimSpace(syncLog.String()))
		}
	}

	appDir := filepath.Join(e.WorkDir, appID)
	appDirAbs, err := filepath.Abs(appDir)
	if err != nil {
		appendLogSection(&syncLog, "Sync setup")
		appendLogLine(&syncLog, "failed to resolve runtime directory")
		appendLogLine(&syncLog, err.Error())
		emitProgress()
		return redact.String(strings.TrimSpace(syncLog.String())), fmt.Errorf("resolve app dir failed: %w", err)
	}
	if err := fsperm.EnsureSharedDir(appDirAbs); err != nil {
		appendLogSection(&syncLog, "Sync setup")
		appendLogLine(&syncLog, "failed to create runtime directory")
		appendLogLine(&syncLog, err.Error())
		emitProgress()
		return redact.String(strings.TrimSpace(syncLog.String())), fmt.Errorf("failed to create app dir: %w", err)
	}

	if strings.TrimSpace(repoURL) == "" {
		appendLogSection(&syncLog, "Validation")
		appendLogLine(&syncLog, "repo url is empty")
		emitProgress()
		return redact.String(strings.TrimSpace(syncLog.String())), fmt.Errorf("repo url is empty")
	}
	if strings.TrimSpace(composePath) == "" && strings.TrimSpace(opts.Template) == "" {
		appendLogSection(&syncLog, "Validation")
		appendLogLine(&syncLog, "compose path is empty")
		emitProgress()
		return redact.String(strings.TrimSpace(syncLog.String())), fmt.Errorf("compose path is empty")
	}
	if strings.TrimSpace(opts.Template) != "" && strings.TrimSpace(composePath) != "" {
		appendLogSection(&syncLog, "Validation")
		appendLogLine(&syncLog, "template and compose_path are both set; set only one compose source")
		emitProgress()
		return redact.String(strings.TrimSpace(syncLog.String())), syncerr.New(syncerr.CodeValidation, syncerr.StageValidate, "template_compose_path_conflict: set template or compose_path, not both")
	}
	if strings.TrimSpace(branch) == "" {
		branch = "main"
	}

	appendLogSection(&syncLog, "Sync started")
	appendLogLine(&syncLog, fmt.Sprintf("app_id: %s", appID))
	appendLogLine(&syncLog, fmt.Sprintf("repository: %s", redact.StripUserinfoFromURL(repoURL)))
	appendLogLine(&syncLog, fmt.Sprintf("branch: %s", branch))
	if strings.TrimSpace(commitHash) != "" {
		appendLogLine(&syncLog, fmt.Sprintf("target_commit: %s", commitHash))
	} else {
		appendLogLine(&syncLog, "target_commit: latest on branch")
	}
	emitProgress()

	appendLogSection(&syncLog, "Docker preflight")
	preflight, err := e.ensureDockerPreflight(ctx)
	if err != nil {
		appendLogLine(&syncLog, "failed")
		appendLogLine(&syncLog, err.Error())
		emitProgress()
		return redact.String(strings.TrimSpace(syncLog.String())), fmt.Errorf("docker preflight failed: %w", err)
	}
	for _, line := range preflight.LogLines() {
		appendLogLine(&syncLog, line)
	}
	emitProgress()

	repoDir := filepath.Join(appDirAbs, "repo")
	if e.Logger != nil {
		e.Logger.Info("Preparing repo", "app_id", appID, "repo", repoURL, "branch", branch, "commit", commitHash, "dir", repoDir)
	}
	repoLog, err := e.prepareRepo(ctx, appDirAbs, repoDir, repoURL, branch, commitHash, repoAuthMethod, repoSecret)
	appendLogBlock(&syncLog, repoLog)
	emitProgress()
	if err != nil {
		return redact.String(strings.TrimSpace(syncLog.String())), syncerr.Wrap(syncerr.CodeGitFetch, syncerr.StageFetch, fmt.Errorf("prepare repo failed: %w", err))
	}
	if permErr := fsperm.RelaxCheckoutTree(repoDir); permErr != nil && e.Logger != nil {
		e.Logger.Warn("Failed to relax checkout permissions", "app_id", appID, "error", permErr)
	}
	for _, private := range []string{filepath.Join(appDirAbs, ".ssh"), filepath.Join(appDirAbs, ".envs")} {
		_ = fsperm.HardenPrivateSubtree(private)
	}

	// Resolve the compose source. Template mode reads the base file from the
	// fleet checkout and the optional override from the app folder; the app
	// folder (checkout root) becomes --project-directory so relative paths,
	// `.env` and `env_file` resolve from the app, exactly as for compose_path.
	inv, invErr := e.ResolveInvocation(repoDir, composePath, opts)
	if invErr != nil {
		appendLogSection(&syncLog, "Compose source")
		appendLogLine(&syncLog, invErr.Error())
		emitProgress()
		return redact.String(strings.TrimSpace(syncLog.String())), invErr
	}
	composeDir := inv.ProjectDir
	composeFullPath := inv.Primary
	e.rememberSource(appID, inv)

	// Prepare env var override files if needed (must happen after the project
	// directory is determined). Tide's own files always merge last.
	var envFilesCleanup func()
	var overrideArgs []string

	wroteCompose := false
	if strings.TrimSpace(content) != "" {
		if inv.Template != "" {
			appendLogSection(&syncLog, "Compose source")
			appendLogLine(&syncLog, "compose content from the request cannot replace a fleet template")
			emitProgress()
			return redact.String(strings.TrimSpace(syncLog.String())), syncerr.New(syncerr.CodeValidation, syncerr.StageValidate, "template_compose_content: request compose content is not allowed with template")
		}
		if err := os.WriteFile(composeFullPath, []byte(content), 0644); err != nil {
			appendLogSection(&syncLog, "Compose file")
			appendLogLine(&syncLog, fmt.Sprintf("failed to write compose file: %s", composeFullPath))
			appendLogLine(&syncLog, err.Error())
			emitProgress()
			return redact.String(strings.TrimSpace(syncLog.String())), fmt.Errorf("failed to write compose file: %w", err)
		}
		wroteCompose = true
	}
	projectName := strings.TrimSpace(opts.Project)
	if projectName == "" {
		projectName = e.projectFor(appID)
	}
	e.RememberProject(appID, projectName)

	// Prepare env var override files if needed (must use the project directory as base)
	if len(envVars) > 0 {
		var envErr error
		overrideArgs, envFilesCleanup, envErr = e.prepareEnvOverrides(composeDir, envVars)
		if envErr != nil {
			appendLogSection(&syncLog, "Environment preparation")
			appendLogLine(&syncLog, "failed to prepare environment variables")
			appendLogLine(&syncLog, envErr.Error())
			emitProgress()
			return redact.String(strings.TrimSpace(syncLog.String())), fmt.Errorf("env prepare failed: %w", envErr)
		}
		defer envFilesCleanup()
	}

	appendLogSection(&syncLog, "Compose source")
	appendLogLine(&syncLog, inv.Describe())
	appendLogLine(&syncLog, fmt.Sprintf("written_from_request: %t", wroteCompose))
	emitProgress()

	if e.Logger != nil {
		e.Logger.Info(
			"Compose source ready",
			"app_id", appID,
			"source", inv.Describe(),
			"bytes", len(content),
			"written", wroteCompose,
		)
	}

	// Preflight: `docker compose config` over template + override + Tide files
	// runs inside prepareImageSync, before any pull or `up`. A failure here
	// aborts the deploy with the app left in an error state; nothing starts.
	prep, prepErr := e.prepareImageSync(ctx, &syncLog, projectName, inv, overrideArgs, opts, func(string) {})
	emitProgress()
	if prepErr != nil {
		prep.clean()
		return redact.String(strings.TrimSpace(syncLog.String())), prepErr
	}
	defer prep.clean()

	// Pull images. Login, when configured, lives only in prep.env for this pull.
	appendLogSection(&syncLog, "Docker image pull")
	if e.pinnedDigestsLocal(ctx, prep.images) {
		appendLogLine(&syncLog, "pinned digests already local; pull skipped")
		if e.Logger != nil {
			e.Logger.Info("Pull skipped; pinned digests are local", "app_id", appID)
		}
	} else {
		if e.Logger != nil {
			e.Logger.Info("Pulling images", "app_id", appID)
		}
		pullArgs := inv.Args(projectName, overrideArgs, "pull")

		// The idle clock starts after a pull slot is acquired. Time spent
		// waiting for TIDE_PULL_PARALLEL is not pull silence.
		pullCtx, pullRelease, bumpPull, waitErr := e.beginPull(callerCtx, opts.PullIdle)
		if waitErr != nil {
			return redact.String(strings.TrimSpace(syncLog.String())), fmt.Errorf("waiting for pull slot: %w", waitErr)
		}
		pullOut, err := e.runCommandWithTranscript(
			pullCtx,
			&syncLog,
			"docker",
			pullArgs,
			composeDir,
			prep.env,
			func(chunk string) {
				bumpPull()
				if onProgress != nil {
					onProgress(chunk)
				}
			},
		)
		idleFired := pullCtx.Err() != nil
		pullRelease()
		if err != nil {
			prep.clean()
			return redact.String(strings.TrimSpace(syncLog.String())), classifyPullError(err, pullOut, idleFired, opts.PullIdle, prep.images)
		}
	}
	// Drop the docker config before up. Images are already local.
	prep.clean()
	prep.cleanup = func() {}
	if prep.env != nil {
		delete(prep.env, "DOCKER_CONFIG")
	}

	shotTimeout := opts.OneshotTimeout
	if shotTimeout <= 0 {
		shotTimeout = 10 * time.Minute
	}
	if len(prep.oneshots) > 0 {
		shotCtx, shotCancel := context.WithTimeout(context.Background(), shotTimeout)
		oneArgs := inv.Args(projectName, overrideArgs, "up", "-d")
		if !prep.noBuild {
			oneArgs = append(oneArgs, "--build")
		}
		oneArgs = append(oneArgs, prep.oneshots...)
		appendLogSection(&syncLog, "One-shot")
		appendLogLine(&syncLog, "starting one-shot services before the rest of the stack")
		_, oneErr := e.runCommandWithTranscript(shotCtx, &syncLog, "docker", oneArgs, composeDir, prep.env, onProgress)
		if oneErr != nil {
			shotCancel()
			if reason := e.oneshotFailure(context.Background(), projectName); reason != "" {
				return redact.String(strings.TrimSpace(syncLog.String())), syncerr.New(syncerr.CodeOneshotFailed, syncerr.StageCompose, reason)
			}
			return redact.String(strings.TrimSpace(syncLog.String())), fmt.Errorf("up failed: %w", oneErr)
		}
		if len(prep.rerun) > 0 {
			reArgs := inv.Args(projectName, overrideArgs, "up", "-d", "--no-deps", "--force-recreate")
			reArgs = append(reArgs, prep.rerun...)
			_, _ = e.runCommandWithTranscript(shotCtx, &syncLog, "docker", reArgs, composeDir, prep.env, onProgress)
		}
		waitErr := e.waitOneshots(shotCtx, projectName, shotTimeout, prep.oneshots)
		shotCancel()
		if waitErr != nil {
			return redact.String(strings.TrimSpace(syncLog.String())), waitErr
		}
	}

	upCtx := ctx
	if opts.SyncTimeout > 0 {
		var upCancel context.CancelFunc
		upCtx, upCancel = context.WithTimeout(context.Background(), opts.SyncTimeout)
		defer upCancel()
	}

	// Up detached. Dependents are started only after one-shot services exit 0.
	appendLogSection(&syncLog, "Compose apply")
	if prep.noBuild {
		appendLogLine(&syncLog, "starting pulled images without build")
	} else {
		appendLogLine(&syncLog, "build output appears below when services require a build")
	}
	if e.Logger != nil {
		e.Logger.Info("Applying configuration", "app_id", appID)
	}

	if opts.ForceRecreate && len(opts.ForceRecreateServices) == 0 && len(opts.EnvChangedPaths) > 0 {
		// The resolved config drops the env_file key (its content is merged
		// into environment), so the mapping needs the --no-interpolate render
		// where the key survives (paths already expanded and normalized).
		mapJSON := prep.configJSON
		if len(prep.envMapJSON) > 0 {
			mapJSON = prep.envMapJSON
		}
		matched, unmapped := ServicesForEnvPaths(mapJSON, opts.EnvChangedPaths)
		if len(unmapped) == 0 && len(matched) > 0 {
			opts.ForceRecreateServices = matched
			appendLogLine(&syncLog, "env_file changed ("+strings.Join(opts.EnvChangedPaths, ", ")+"); recreating only services: "+strings.Join(matched, ", "))
		} else if len(unmapped) > 0 {
			appendLogLine(&syncLog, "env_file changed outside service env_file mounts ("+strings.Join(unmapped, ", ")+"); recreating the whole project")
		}
	}

	upArgs := inv.Args(projectName, overrideArgs, "up", "-d", "--remove-orphans")
	if !prep.noBuild {
		upArgs = append(upArgs, "--build")
	}
	if opts.ForceRecreate {
		upArgs = append(upArgs, "--force-recreate")
		for _, svc := range opts.ForceRecreateServices {
			svc = strings.TrimSpace(svc)
			if svc != "" {
				upArgs = append(upArgs, svc)
			}
		}
	}

	_, err = e.runCommandWithTranscript(
		upCtx,
		&syncLog,
		"docker",
		upArgs,
		composeDir,
		prep.env,
		onProgress,
	)
	if err != nil {
		if reason := e.oneshotFailure(upCtx, projectName); reason != "" {
			return redact.String(strings.TrimSpace(syncLog.String())), syncerr.New(syncerr.CodeOneshotFailed, syncerr.StageCompose, reason)
		}
		upErr := fmt.Errorf("up failed: %w", err)
		var alreadyClassified *syncerr.Error
		if errors.As(err, &alreadyClassified) || upCtx.Err() != nil {
			return redact.String(strings.TrimSpace(syncLog.String())), upErr
		}
		return redact.String(strings.TrimSpace(syncLog.String())), syncerr.Wrap(syncerr.CodeComposeUp, syncerr.StageCompose, upErr)
	}

	appendLogSection(&syncLog, "Sync completed")
	appendLogLine(&syncLog, "application reconciled successfully")
	emitProgress()
	return redact.String(strings.TrimSpace(syncLog.String())), nil
}

// RestartService restarts one compose service for an app (config bind-mount refresh).
func (e *ComposeExecutor) RestartService(ctx context.Context, appID, composePath, service string) (string, error) {
	return e.RestartServiceWith(ctx, appID, composePath, service, ApplyOptions{})
}

func (e *ComposeExecutor) RestartServiceWith(ctx context.Context, appID, composePath, service string, opts ApplyOptions) (string, error) {
	service = strings.TrimSpace(service)
	if service == "" {
		return "", fmt.Errorf("service name is required for restart")
	}
	return e.ComposeAction(ctx, appID, composePath, "restart", opts, service)
}

func (e *ComposeExecutor) ComposeAction(ctx context.Context, appID, composePath, action string, opts ApplyOptions, services ...string) (string, error) {
	switch action {
	case "restart", "stop", "start":
	default:
		return "", fmt.Errorf("unsupported compose action %q", action)
	}
	inv, projectName, err := e.runtimeSource(appID, composePath, opts)
	if err != nil {
		return "", err
	}
	if len(services) == 0 {
		obs, obsErr := e.observeContainers(ctx)
		if obsErr != nil {
			return "", obsErr
		}
		services = longRunningServices(obs, projectName)
		if len(services) == 0 {
			return "", fmt.Errorf("app has no services to %s", action)
		}
	}
	out, err := e.runCommand(
		ctx,
		"docker",
		inv.Args(projectName, nil, append([]string{action}, services...)...),
		inv.ProjectDir,
		copyVars(opts.Vars),
		nil,
	)
	return redact.String(out), err
}

func longRunningServices(obs []containerObs, project string) []string {
	obs = filterProject(obs, project)
	oneshot := oneshotServices(obs)
	seen := map[string]struct{}{}
	var out []string
	for _, c := range obs {
		if c.OneOff || strings.TrimSpace(c.Service) == "" {
			continue
		}
		if _, ok := oneshot[c.Service]; ok {
			continue
		}
		if _, ok := seen[c.Service]; ok {
			continue
		}
		seen[c.Service] = struct{}{}
		out = append(out, c.Service)
	}
	sortStrings(out)
	return out
}

// ExecService runs a command in one service container (for example kill -HUP 1).
func (e *ComposeExecutor) ExecService(ctx context.Context, appID, composePath, service, command string) error {
	return e.ExecServiceWith(ctx, appID, composePath, service, command, ApplyOptions{})
}

func (e *ComposeExecutor) ExecServiceWith(ctx context.Context, appID, composePath, service, command string, opts ApplyOptions) error {
	service = strings.TrimSpace(service)
	command = strings.TrimSpace(command)
	if service == "" || command == "" {
		return fmt.Errorf("reload command requires service and command")
	}
	inv, projectName, err := e.runtimeSource(appID, composePath, opts)
	if err != nil {
		return err
	}
	args := inv.Args(projectName, nil, "exec", "-T", service, "sh", "-c", command)
	_, err = e.runCommand(ctx, "docker", args, inv.ProjectDir, copyVars(opts.Vars), nil)
	return err
}

// HTTPReload POSTs to a reload endpoint (e.g. Prometheus /-/reload).
func (e *ComposeExecutor) HTTPReload(ctx context.Context, reloadURL string) error {
	reloadURL = strings.TrimSpace(reloadURL)
	if reloadURL == "" {
		return fmt.Errorf("reload_url is empty")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reloadURL, nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("reload %s returned %s", reloadURL, resp.Status)
	}
	return nil
}

// Destroy tears down app containers and networks.
// Images that no remaining container references are removed.
// Named volumes are removed only when pruneVolumes is true.
func (e *ComposeExecutor) Destroy(ctx context.Context, appID, composePath string, envVars map[string]string, pruneVolumes bool) (string, error) {
	projectName := e.projectFor(appID)
	defer e.ReleasePorts(projectName)
	appDirAbs, err := filepath.Abs(filepath.Join(e.WorkDir, appID))
	if err != nil {
		return "", fmt.Errorf("resolve app dir failed: %w", err)
	}

	inv, invErr := e.invocationForRuntime(appID, composePath)
	if invErr != nil {
		return "", invErr
	}
	composeFullPath := inv.Primary
	composeDir := inv.ProjectDir

	var outputs []string
	downAttempted := false
	imageRefs := e.projectImageRefs(ctx, projectName)
	var keptVolumes []string
	if !pruneVolumes {
		keptVolumes = e.projectVolumeNames(ctx, projectName)
	}

	composeFilesExist := len(inv.Files) > 0
	for _, f := range inv.Files {
		if info, statErr := os.Stat(f); statErr != nil || info.IsDir() {
			composeFilesExist = false
			break
		}
	}
	if composeFilesExist {
		downAttempted = true
		if e.Logger != nil {
			e.Logger.Info("Stopping app stack", "app_id", appID, "project", projectName, "compose_file", composeFullPath, "prune_volumes", pruneVolumes)
		}
		// Volume pruning stays with pruneProjectVolumes below, as before.
		downArgs := inv.Args(projectName, nil, "down", "--remove-orphans")
		downOut, downErr := e.runCommand(
			ctx,
			"docker",
			downArgs,
			composeDir,
			envVars,
			nil,
		)
		if strings.TrimSpace(downOut) != "" {
			outputs = append(outputs, downOut)
		}
		if downErr != nil && e.Logger != nil {
			e.Logger.Warn("Compose down failed; proceeding to force cleanup", "app_id", appID, "error", downErr)
		}
	}
	if !pruneVolumes && len(keptVolumes) > 0 && e.Logger != nil {
		e.Logger.Info("Named volumes kept", "app_id", appID, "volumes", strings.Join(keptVolumes, ","))
	}

	// Fallback cleanup for any lingering containers (including legacy runs before project naming).
	legacyWorkingDir := composeDir
	containerIDs, listErr := e.listContainerIDsForCleanup(ctx, projectName, legacyWorkingDir)
	if listErr != nil {
		return strings.Join(outputs, "\n"), listErr
	}
	if len(containerIDs) > 0 {
		e.Logger.Info("Removing lingering containers", "app_id", appID, "containers", len(containerIDs))
		args := append([]string{"rm", "-f"}, containerIDs...)
		rmOut, rmErr := e.runCommand(ctx, "docker", args, appDirAbs, nil, nil)
		if strings.TrimSpace(rmOut) != "" {
			outputs = append(outputs, rmOut)
		}
		if rmErr != nil {
			return strings.Join(outputs, "\n"), fmt.Errorf("docker rm failed: %w", rmErr)
		}
	}

	if rmOut := e.removeUnusedImages(ctx, appID, imageRefs); strings.TrimSpace(rmOut) != "" {
		outputs = append(outputs, rmOut)
	}
	if pruneVolumes {
		removed, kept := e.pruneProjectVolumes(ctx, projectName)
		if len(kept) > 0 && e.Logger != nil {
			e.Logger.Info("Named volumes kept", "app_id", appID, "volumes", strings.Join(kept, ","))
		}
		if len(removed) > 0 && e.Logger != nil {
			e.Logger.Info("Named volumes removed", "app_id", appID, "volumes", strings.Join(removed, ","))
		}
	}

	if !downAttempted && len(containerIDs) == 0 && e.Logger != nil {
		e.Logger.Info("No running resources found for app", "app_id", appID, "project", projectName)
	}
	if removeErr := os.RemoveAll(appDirAbs); removeErr != nil {
		e.Logger.Warn("Failed to remove app runtime directory", "app_id", appID, "dir", appDirAbs, "error", removeErr)
	}

	return strings.Join(outputs, "\n"), nil
}

func (e *ComposeExecutor) projectVolumeNames(ctx context.Context, projectName string) []string {
	out, err := e.runCommand(
		ctx,
		"docker",
		[]string{"volume", "ls", "-q", "--filter", "label=com.docker.compose.project=" + projectName},
		e.runtimeWorkDir(),
		nil,
		nil,
	)
	if err != nil {
		return nil
	}
	return uniqueImageRefs(out)
}

func (e *ComposeExecutor) pruneProjectVolumes(ctx context.Context, projectName string) (removed, kept []string) {
	for _, name := range e.projectVolumeNames(ctx, projectName) {
		if e.volumeKept(ctx, name) {
			kept = append(kept, name)
			continue
		}
		if _, err := e.runCommand(ctx, "docker", []string{"volume", "rm", name}, e.runtimeWorkDir(), nil, nil); err != nil {
			kept = append(kept, name)
			continue
		}
		removed = append(removed, name)
	}
	return removed, kept
}

func (e *ComposeExecutor) volumeKept(ctx context.Context, name string) bool {
	raw, err := e.runCommand(ctx, "docker", []string{"volume", "inspect", name}, e.runtimeWorkDir(), nil, nil)
	if err != nil {
		return true
	}
	return volumeInspectKept(raw)
}

func (e *ComposeExecutor) RemoveImage(ctx context.Context, id string) error {
	_, err := e.runCommand(ctx, "docker", []string{"rmi", id}, e.runtimeWorkDir(), nil, nil)
	return err
}

func volumeInspectKept(raw string) bool {
	var docs []struct {
		Labels map[string]string `json:"Labels"`
	}
	if err := json.Unmarshal([]byte(extractJSON(raw)), &docs); err != nil || len(docs) == 0 {
		return true
	}
	labels := docs[0].Labels
	if envcompat.HasKeepLabel(labels) {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(labels["com.docker.compose.volume.external"]), "true") {
		return true
	}
	return false
}

func (e *ComposeExecutor) projectImageRefs(ctx context.Context, projectName string) []string {
	out, err := e.runCommand(
		ctx,
		"docker",
		[]string{
			"ps", "-a",
			"--filter", "label=com.docker.compose.project=" + projectName,
			"--format", "{{.Image}}",
		},
		e.runtimeWorkDir(),
		nil,
		nil,
	)
	if err != nil {
		if e.Logger != nil {
			e.Logger.Warn("Failed to list project images before cleanup", "project", projectName, "error", err)
		}
		return nil
	}
	return uniqueImageRefs(out)
}

// removeUnusedImages deletes refs that no remaining container uses.
// A docker error while checking a ref keeps that image.
func (e *ComposeExecutor) removeUnusedImages(ctx context.Context, appID string, refs []string) string {
	if len(refs) == 0 {
		return ""
	}
	var still []string
	for _, ref := range refs {
		out, err := e.runCommand(
			ctx,
			"docker",
			[]string{"ps", "-a", "--filter", "ancestor=" + ref, "-q"},
			e.runtimeWorkDir(),
			nil,
			nil,
		)
		if err != nil || strings.TrimSpace(out) != "" {
			still = append(still, ref)
			if err != nil && e.Logger != nil {
				e.Logger.Warn("Skipping image remove; could not check other containers", "app_id", appID, "image", ref, "error", err)
			}
		}
	}
	var outputs []string
	for _, ref := range imagesSafeToRemove(refs, still) {
		if e.Logger != nil {
			e.Logger.Info("Removing image used only by deleted app", "app_id", appID, "image", ref)
		}
		out, err := e.runCommand(ctx, "docker", []string{"rmi", ref}, e.runtimeWorkDir(), nil, nil)
		if strings.TrimSpace(out) != "" {
			outputs = append(outputs, out)
		}
		if err != nil && e.Logger != nil {
			e.Logger.Warn("Failed to remove image", "app_id", appID, "image", ref, "error", err)
		}
	}
	return strings.Join(outputs, "\n")
}

// RememberProject records the compose project name for an app id.
func (e *ComposeExecutor) RememberProject(appID, project string) {
	appID = strings.TrimSpace(appID)
	project = strings.TrimSpace(project)
	if e == nil || appID == "" || project == "" {
		return
	}
	e.projectsMu.Lock()
	if e.projects == nil {
		e.projects = map[string]string{}
	}
	previous := e.projects[appID]
	e.projects[appID] = project
	e.projectsMu.Unlock()
	if previous != "" && previous != project {
		e.ReleasePorts(previous)
	}
}

func (e *ComposeExecutor) projectFor(appID string) string {
	if e != nil {
		e.projectsMu.Lock()
		project := ""
		if e.projects != nil {
			project = e.projects[appID]
		}
		e.projectsMu.Unlock()
		if project != "" {
			return project
		}
	}
	return composeProjectName(appID)
}

// ProjectHealth returns runtime health for one compose project.
// project is the compose project name, not the app id.
func (e *ComposeExecutor) ProjectHealth(ctx context.Context, project string) (ProjectRuntimeState, error) {
	snap, err := e.SnapshotProjects(ctx)
	if err != nil {
		return ProjectRuntimeState{}, err
	}
	return snap[strings.TrimSpace(project)], nil
}

func (e *ComposeExecutor) RuntimeView(ctx context.Context, project string) ([]RunningImage, map[string]ProjectRuntimeState, error) {
	obs, err := e.observeProject(ctx, project)
	if err != nil {
		return nil, nil, err
	}
	return runningImages(obs), foldObservations(obs, time.Now()), nil
}

// SnapshotProjects captures compose runtime status from Docker for all projects.
func (e *ComposeExecutor) SnapshotProjects(ctx context.Context) (map[string]ProjectRuntimeState, error) {
	obs, err := e.observeContainers(ctx)
	if err != nil {
		return nil, err
	}
	return foldObservations(obs, time.Now()), nil
}

func (e *ComposeExecutor) prepareRepo(ctx context.Context, appDir, repoDir, repoURL, branch, commitHash, repoAuthMethod string, repoSecret []byte) (string, error) {
	var repoLog strings.Builder
	appendLogSection(&repoLog, "Repository sync")

	cloneURL, gitEnv, cleanup, err := e.buildGitAuth(appDir, repoURL, repoAuthMethod, repoSecret)
	if err != nil {
		appendLogLine(&repoLog, "failed to configure git auth environment")
		appendLogLine(&repoLog, redact.String(err.Error()))
		noteGitFetch(repoURL, err)
		return redact.String(strings.TrimSpace(repoLog.String())), err
	}
	defer cleanup()

	gitDir := filepath.Join(repoDir, ".git")
	if _, err := os.Stat(gitDir); os.IsNotExist(err) {
		appendLogLine(&repoLog, "repository cache missing; cloning fresh copy")
		err := e.cloneRepo(ctx, &repoLog, appDir, repoDir, cloneURL, branch, commitHash, gitEnv)
		noteGitFetch(repoURL, err)
		return redact.String(strings.TrimSpace(repoLog.String())), err
	}

	if cleanErr := e.ensureCleanOriginURL(ctx, repoDir, cloneURL, gitEnv); cleanErr != nil {
		appendLogLine(&repoLog, "failed to sanitize remote.origin.url")
		appendLogLine(&repoLog, redact.String(cleanErr.Error()))
		return redact.String(strings.TrimSpace(repoLog.String())), cleanErr
	}

	appendLogLine(&repoLog, "repository cache found; fetching latest refs")
	if err := e.updateRepo(ctx, &repoLog, repoDir, branch, commitHash, gitEnv); err != nil {
		if isDirtyWorktreeErr(err) {
			appendLogLine(&repoLog, redact.String(err.Error()))
			return redact.String(strings.TrimSpace(repoLog.String())), err
		}
		// The cache exists but is unusable: a partially deleted checkout, an
		// interrupted clone from a previous timeout, or a corrupt object store.
		// Discarding and re-cloning recovers from all of them, where returning
		// here leaves the app stuck in error until someone syncs it by hand.
		appendLogLine(&repoLog, "repository cache unusable; discarding and re-cloning")
		appendLogLine(&repoLog, err.Error())
		if rmErr := os.RemoveAll(repoDir); rmErr != nil {
			appendLogLine(&repoLog, "failed to discard repository cache")
			noteGitFetch(repoURL, err)
			return redact.String(strings.TrimSpace(repoLog.String())), fmt.Errorf("discard repo cache %s: %w", repoDir, rmErr)
		}
		cloneErr := e.cloneRepo(ctx, &repoLog, appDir, repoDir, cloneURL, branch, commitHash, gitEnv)
		noteGitFetch(repoURL, cloneErr)
		return redact.String(strings.TrimSpace(repoLog.String())), cloneErr
	}

	noteGitFetch(repoURL, nil)
	return redact.String(strings.TrimSpace(repoLog.String())), nil
}

func noteGitFetch(repoURL string, err error) {
	if isDirtyWorktreeErr(err) {
		return
	}
	metrics.ObserveGitFetch(repoURL, err)
}

// ensureCleanOriginURL rewrites remote.origin.url if a previous clone embedded userinfo.
func (e *ComposeExecutor) ensureCleanOriginURL(ctx context.Context, repoDir, cleanURL string, gitEnv map[string]string) error {
	cleanURL = repoauth.CleanHTTPSURL(cleanURL)
	if cleanURL == "" {
		return nil
	}
	out, err := e.runCommand(ctx, "git", []string{"config", "--get", "remote.origin.url"}, repoDir, gitEnv, nil)
	if err != nil {
		// Missing origin is fine; clone/fetch paths set it.
		return nil
	}
	current := strings.TrimSpace(out)
	if current == "" || current == cleanURL {
		return nil
	}
	if !strings.Contains(current, "@") {
		return nil
	}
	_, setErr := e.runCommand(ctx, "git", []string{"remote", "set-url", "origin", cleanURL}, repoDir, gitEnv, nil)
	return setErr
}

// cloneRepo clones into repoDir, which must not already exist.
func (e *ComposeExecutor) cloneRepo(ctx context.Context, repoLog *strings.Builder, appDir, repoDir, repoURL, branch, commitHash string, gitEnv map[string]string) error {
	cloneArgs := []string{"clone", "--branch", branch}
	if commitHash == "" {
		cloneArgs = append(cloneArgs, "--depth", "1")
	}
	cloneArgs = append(cloneArgs, repoURL, repoDir)
	if _, err := e.runCommandWithTranscript(ctx, repoLog, "git", cloneArgs, appDir, gitEnv, nil); err != nil {
		return err
	}
	if commitHash != "" {
		if _, err := e.runCommandWithTranscript(ctx, repoLog, "git", []string{"checkout", commitHash}, repoDir, gitEnv, nil); err != nil {
			return err
		}
	}
	return nil
}

// updateRepo brings an existing checkout up to date. Any error here is treated
// by the caller as "this cache is not salvageable" rather than a hard failure,
// except dirty_worktree (refuse mode) which must not trigger re-clone.
func (e *ComposeExecutor) updateRepo(ctx context.Context, repoLog *strings.Builder, repoDir, branch, commitHash string, gitEnv map[string]string) error {
	if err := e.handleDirtyWorktree(ctx, repoLog, repoDir, gitEnv); err != nil {
		return err
	}
	if _, err := e.runCommandWithTranscript(ctx, repoLog, "git", []string{"fetch", "origin"}, repoDir, gitEnv, nil); err != nil {
		return err
	}

	rev := "origin/" + branch
	if commitHash != "" {
		if _, err := e.runCommandWithTranscript(ctx, repoLog, "git", []string{"fetch", "origin", commitHash}, repoDir, gitEnv, nil); err != nil {
			return err
		}
		rev = commitHash
	}
	// Update tracked files in place so a single-file bind mount keeps its inode.
	if err := e.materializeInPlace(ctx, repoLog, repoDir, rev, gitEnv); err != nil {
		return err
	}
	if _, err := e.runCommandWithTranscript(ctx, repoLog, "git", []string{"reset", "--mixed", rev}, repoDir, gitEnv, nil); err != nil {
		return err
	}

	if _, err := e.runCommandWithTranscript(ctx, repoLog, "git", []string{"clean", "-fd"}, repoDir, gitEnv, nil); err != nil {
		return err
	}

	return nil
}

func isDirtyWorktreeErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "dirty worktree")
}

func (e *ComposeExecutor) handleDirtyWorktree(ctx context.Context, repoLog *strings.Builder, repoDir string, gitEnv map[string]string) error {
	out, err := e.runCommand(ctx, "git", []string{"status", "--porcelain"}, repoDir, gitEnv, nil)
	if err != nil {
		return nil // if status fails, let fetch/reset surface the real problem
	}
	if strings.TrimSpace(out) == "" {
		return nil
	}
	appHint := filepath.Base(filepath.Dir(repoDir))
	appendLogLine(repoLog, "dirty worktree; resetting checkout to the requested revision")
	metrics.ObserveDirtyWorktree(appHint, "reset")
	if e.Logger != nil {
		e.Logger.Info("Dirty worktree; resetting checkout to the requested revision", "app", appHint)
	}
	return nil
}

// prepareEnvOverrides creates a compose override file with environment variables.
// It parses the raw env content and injects it into the "environment" section of the override file.
// This ensures that Tide values take precedence over default values defined in the base compose file's "environment" section.
func (e *ComposeExecutor) prepareEnvOverrides(appDir string, serviceEnvs map[string]string) ([]string, func(), error) {
	if len(serviceEnvs) == 0 {
		return nil, func() {}, nil
	}

	envDir := filepath.Join(appDir, ".envs")
	if err := os.MkdirAll(envDir, 0700); err != nil {
		return nil, nil, fmt.Errorf("failed to create env dir: %w", err)
	}

	var filesToRemove []string
	cleanup := func() {
		for _, f := range filesToRemove {
			_ = os.Remove(f)
		}
		_ = os.Remove(envDir) // remove dir if empty
	}

	// Create the docker-compose.override.yml
	// We construct it manually to avoid external yaml dependencies.
	// We use the "environment" list syntax to ensure precedence over base config.

	var override strings.Builder
	override.WriteString("services:\n")

	for serviceName, rawEnv := range serviceEnvs {
		if strings.TrimSpace(rawEnv) == "" {
			continue
		}

		override.WriteString(fmt.Sprintf("  %s:\n", serviceName))
		override.WriteString("    environment:\n")

		// Parse lines from the env content
		lines := strings.Split(rawEnv, "\n")
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}

			// Simple key=value validation
			// We quote the whole string to be safe in YAML list
			// But we need to escape double quotes inside the string if we use double quotes
			// Using single quotes is safer for shell-like vars unless they contain single quotes

			// Actually, raw list item in YAML:
			// - KEY=VALUE
			// If VALUE contains special chars, we might need quoting.
			// Let's rely on the fact that these are env vars.

			// We'll use double quotes and escape internal double quotes.
			escaped := strings.ReplaceAll(line, "\"", "\\\"")
			override.WriteString(fmt.Sprintf("      - \"%s\"\n", escaped))
		}
	}

	overridePath := filepath.Join(envDir, "docker-compose.override.yml")
	if err := os.WriteFile(overridePath, []byte(override.String()), 0600); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("failed to write override file: %w", err)
	}
	filesToRemove = append(filesToRemove, overridePath)

	overrideAbs, err := filepath.Abs(overridePath)
	if err != nil {
		cleanup()
		return nil, nil, err
	}

	return []string{"-f", overrideAbs}, cleanup, nil
}

// buildGitAuth returns a clean clone URL (never embeds credentials), git env, and cleanup.
func (e *ComposeExecutor) buildGitAuth(appDir, repoURL, method string, secret []byte) (cloneURL string, env map[string]string, cleanup func(), err error) {
	cloneURL = repoauth.CleanHTTPSURL(repoURL)
	method = repoauth.NormalizeMethod(method)
	noop := func() {}

	switch method {
	case repoauth.MethodToken:
		token := repoauth.ResolveGitToken(string(secret))
		if token == "" {
			return "", nil, noop, fmt.Errorf("git token is empty")
		}
		redact.Default.AddSecret(token)
		clean, authEnv, authErr := repoauth.HTTPSAuthEnv(repoURL, token)
		if authErr != nil {
			return "", nil, noop, authErr
		}
		return clean, authEnv, noop, nil
	case repoauth.MethodDeployKey:
		if len(secret) == 0 {
			return "", nil, noop, fmt.Errorf("deploy key is empty")
		}
		knownHostsPath, khErr := repoauth.ResolveKnownHostsForRepo(repoURL)
		if khErr != nil {
			return "", nil, noop, khErr
		}
		sshDir := filepath.Join(appDir, ".ssh")
		if err := os.MkdirAll(sshDir, 0700); err != nil {
			return "", nil, noop, fmt.Errorf("failed to create ssh dir: %w", err)
		}
		keyPath := filepath.Join(sshDir, "deploy_key")
		if err := os.WriteFile(keyPath, secret, 0600); err != nil {
			return "", nil, noop, fmt.Errorf("failed to write deploy key file: %w", err)
		}
		cleanup = func() { _ = os.Remove(keyPath) }
		env = map[string]string{
			"GIT_TERMINAL_PROMPT": "0",
			"GIT_SSH_COMMAND":     repoauth.BuildSSHCommand(keyPath, knownHostsPath),
		}
		return cloneURL, env, cleanup, nil
	default:
		return cloneURL, map[string]string{"GIT_TERMINAL_PROMPT": "0"}, noop, nil
	}
}

func appendLogSection(builder *strings.Builder, title string) {
	if builder.Len() > 0 {
		builder.WriteString("\n\n")
	}
	builder.WriteString("=== ")
	builder.WriteString(strings.TrimSpace(title))
	builder.WriteString(" ===\n")
}

func appendLogLine(builder *strings.Builder, line string) {
	builder.WriteString(strings.TrimSpace(line))
	builder.WriteString("\n")
}

func appendLogBlock(builder *strings.Builder, block string) {
	block = strings.TrimSpace(block)
	if block == "" {
		return
	}
	if builder.Len() > 0 {
		builder.WriteString("\n\n")
	}
	builder.WriteString(block)
}

func appendCommandOutput(builder *strings.Builder, output string) {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		builder.WriteString("(no output)\n")
		return
	}
	builder.WriteString(trimmed)
	builder.WriteString("\n")
}

func formatCommand(cmd string, args []string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, cmd)
	for _, arg := range args {
		if strings.ContainsAny(arg, " \t") {
			parts = append(parts, fmt.Sprintf("%q", arg))
			continue
		}
		parts = append(parts, arg)
	}
	return strings.Join(parts, " ")
}

func (e *ComposeExecutor) runCommandWithTranscript(
	ctx context.Context,
	transcript *strings.Builder,
	cmd string,
	args []string,
	workDir string,
	env map[string]string,
	onProgress func(string),
) (string, error) {
	var mu sync.Mutex
	appendToTranscript := func(value string) {
		mu.Lock()
		transcript.WriteString(value)
		mu.Unlock()
	}
	snapshot := func() string {
		mu.Lock()
		value := strings.TrimSpace(transcript.String())
		mu.Unlock()
		return value
	}

	command := redact.String(formatCommand(cmd, args))
	appendToTranscript("$ " + command + "\n")
	if onProgress != nil {
		onProgress(redact.String(snapshot()))
	}

	sawOutput := false
	output, err := e.runCommand(ctx, cmd, args, workDir, env, func(chunk string) {
		if chunk == "" {
			return
		}
		appendToTranscript(redact.String(chunk))
		mu.Lock()
		sawOutput = true
		mu.Unlock()
		if onProgress != nil {
			onProgress(redact.String(snapshot()))
		}
	})
	mu.Lock()
	noOutput := !sawOutput
	mu.Unlock()
	if noOutput {
		appendToTranscript("(no output)\n")
		if onProgress != nil {
			onProgress(redact.String(snapshot()))
		}
	}
	if err != nil {
		appendToTranscript("ERROR: " + redact.String(err.Error()) + "\n")
		if onProgress != nil {
			onProgress(redact.String(snapshot()))
		}
	}
	return redact.String(output), err
}

func (e *ComposeExecutor) runCommand(
	ctx context.Context,
	cmd string,
	args []string,
	workDir string,
	env map[string]string,
	onOutput func(string),
) (string, error) {
	isDocker := cmd == "docker"
	callerEnv := env

	if isDocker {
		resolution, err := e.resolveDockerCommand(ctx)
		if err != nil {
			return "", err
		}
		cmd = resolution.Path
		env = mergeCommandEnv(callerEnv, resolution.Env)
	}

	output, err := e.execProcess(ctx, cmd, args, workDir, env, onOutput)

	if err != nil && isDocker && outputLooksLikeDockerAPIMismatch(output) {
		return output, dockerAPIIncompatibleError("", "")
	}

	return output, err
}

// execProcess runs a single process, streams output through the callback,
// and returns the combined output.
func (e *ComposeExecutor) execProcess(
	ctx context.Context,
	cmd string,
	args []string,
	workDir string,
	env map[string]string,
	onOutput func(string),
) (string, error) {
	start := time.Now()
	command := exec.CommandContext(ctx, cmd, args...)
	command.Dir = workDir

	if len(env) > 0 {
		mergedEnv := append([]string{}, os.Environ()...)
		for key, value := range env {
			mergedEnv = append(mergedEnv, fmt.Sprintf("%s=%s", key, value))
		}
		command.Env = mergedEnv
	}

	e.logCommand(cmd, args, "Executing command",
		"cmd", redact.String(formatCommand(cmd, args)),
		"dir", workDir,
		"env_keys", sortedKeys(env),
	)

	pipeReader, pipeWriter := io.Pipe()
	command.Stdout = pipeWriter
	command.Stderr = pipeWriter

	var outputMu sync.Mutex
	var outputBuilder strings.Builder
	readDone := make(chan error, 1)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, readErr := pipeReader.Read(buf)
			if n > 0 {
				chunk := string(buf[:n])
				outputMu.Lock()
				outputBuilder.WriteString(chunk)
				outputMu.Unlock()
				if onOutput != nil {
					onOutput(chunk)
				}
			}

			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					readDone <- nil
				} else {
					readDone <- readErr
				}
				return
			}
		}
	}()

	if err := command.Start(); err != nil {
		_ = pipeWriter.Close()
		_ = <-readDone
		_ = pipeReader.Close()
		return "", fmt.Errorf("command start failed: %w", err)
	}

	waitErr := command.Wait()
	_ = pipeWriter.Close()
	streamErr := <-readDone
	_ = pipeReader.Close()

	cmdDisplay := redact.String(formatCommand(cmd, args))
	// Health checks cancel docker ps on their own deadline. That is not a docker failure;
	// the rollback WARN already states the reason.
	stoppedByCaller := quietCommandOutput(cmd, args) && contextStopped(ctx)
	if streamErr != nil && e.Logger != nil && !stoppedByCaller {
		e.Logger.Warn("Command output stream failed", "cmd", cmdDisplay, "error", streamErr)
	}

	outputMu.Lock()
	output := outputBuilder.String()
	outputMu.Unlock()
	trimmed := strings.TrimSpace(output)
	if trimmed != "" && e.Logger != nil && !composeConfigCommand(cmd, args) {
		msg := redact.String(truncateOutput(trimmed))
		if quietCommandOutput(cmd, args) {
			e.Logger.Debug("Command output", "cmd", cmdDisplay, "output", msg)
		} else {
			e.Logger.Info("Command output", "cmd", cmdDisplay, "output", msg)
		}
	}

	if waitErr != nil {
		if !stoppedByCaller && e.Logger != nil {
			exitCode := -1
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) {
				exitCode = exitErr.ExitCode()
			}
			level := slog.LevelError
			if imageInspectCommand(cmd, args) {
				level = slog.LevelDebug
			}
			if contextStopped(ctx) && level == slog.LevelError {
				e.Logger.Error("Command context ended", "cmd", cmdDisplay, "context_err", ctx.Err())
			}
			e.Logger.Log(context.Background(), level,
				"Command failed",
				"cmd", cmdDisplay,
				"dir", workDir,
				"exit_code", exitCode,
				"elapsed_ms", time.Since(start).Milliseconds(),
			)
		}
		return redact.String(output), fmt.Errorf("command failed: %w", waitErr)
	}

	e.logCommand(cmd, args,
		"Command succeeded",
		"cmd", cmdDisplay,
		"elapsed_ms", time.Since(start).Milliseconds(),
	)

	return redact.String(output), nil
}

func (e *ComposeExecutor) listContainerIDsForCleanup(ctx context.Context, projectName, workingDir string) ([]string, error) {
	idSet := make(map[string]struct{})
	workDir := e.runtimeWorkDir()

	byProject, err := e.listContainerIDsByFilter(ctx, []string{fmt.Sprintf("label=com.docker.compose.project=%s", projectName)}, workDir)
	if err != nil {
		return nil, err
	}
	for _, id := range byProject {
		idSet[id] = struct{}{}
	}

	if strings.TrimSpace(workingDir) != "" {
		byWorkingDir, err := e.listContainerIDsByFilter(ctx, []string{fmt.Sprintf("label=com.docker.compose.project.working_dir=%s", workingDir)}, workDir)
		if err != nil {
			return nil, err
		}
		for _, id := range byWorkingDir {
			idSet[id] = struct{}{}
		}
	}

	ids := make([]string, 0, len(idSet))
	for id := range idSet {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}

func (e *ComposeExecutor) runtimeWorkDir() string {
	workDir := strings.TrimSpace(e.WorkDir)
	if workDir == "" {
		return "."
	}
	if _, err := os.Stat(workDir); err != nil {
		return "."
	}
	return workDir
}

func (e *ComposeExecutor) listContainerIDsByFilter(ctx context.Context, filters []string, workDir string) ([]string, error) {
	args := []string{"ps", "-aq"}
	for _, filter := range filters {
		args = append(args, "--filter", filter)
	}

	output, err := e.runCommand(ctx, "docker", args, workDir, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("docker ps failed: %w", err)
	}

	lines := strings.Split(strings.TrimSpace(output), "\n")
	ids := make([]string, 0, len(lines))
	for _, line := range lines {
		id := strings.TrimSpace(line)
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func composeProjectName(appID string) string {
	const fallback = "tide-app"
	raw := strings.ToLower(strings.TrimSpace(appID))
	if raw == "" {
		return fallback
	}

	var b strings.Builder
	lastDash := false
	for _, r := range raw {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			lastDash = false
		case r == '-' || r == '_':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteRune('-')
				lastDash = true
			}
		}
	}

	project := strings.Trim(b.String(), "-_")
	if project == "" {
		project = fallback
	}
	if !startsWithAlphaNum(project) {
		project = "app-" + project
	}
	if len(project) > 63 {
		project = project[:63]
		project = strings.Trim(project, "-_")
	}
	if project == "" {
		return fallback
	}
	return project
}

// ServiceContainer represents runtime details for one container in a compose project.
type ServiceContainer struct {
	Service string
	Name    string
	Image   string
	Status  string // "running" or "exited"
	Health  string // "healthy", "unhealthy", "starting", or "" (no healthcheck)
	Ports   string
}

// InspectProjectContainers returns detailed container information for a compose project.
func (e *ComposeExecutor) InspectProjectContainers(ctx context.Context, projectName string) ([]ServiceContainer, error) {
	if strings.TrimSpace(projectName) == "" {
		return nil, nil
	}

	output, err := e.runCommand(
		ctx,
		"docker",
		[]string{
			"ps", "-a",
			"--filter", fmt.Sprintf("label=com.docker.compose.project=%s", projectName),
			"--filter", "label=com.docker.compose.oneoff=False",
			"--format", `{{.Label "com.docker.compose.service"}}|{{.Image}}|{{.Status}}|{{.Ports}}|{{.Names}}`,
		},
		e.runtimeWorkDir(),
		nil,
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("docker ps failed: %w", err)
	}

	var containers []ServiceContainer
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 5)
		if len(parts) != 5 {
			continue
		}

		rawStatus := strings.TrimSpace(parts[2])
		health := ""
		lowerStatus := strings.ToLower(rawStatus)
		if strings.Contains(lowerStatus, "(healthy)") {
			health = "healthy"
		} else if strings.Contains(lowerStatus, "(unhealthy)") {
			health = "unhealthy"
		} else if strings.Contains(lowerStatus, "(health: starting)") {
			health = "starting"
		}

		state := "exited"
		if dockerStatusIsRunning(rawStatus) {
			state = "running"
		}

		containers = append(containers, ServiceContainer{
			Service: strings.TrimSpace(parts[0]),
			Image:   strings.TrimSpace(parts[1]),
			Status:  state,
			Health:  health,
			Ports:   strings.TrimSpace(parts[3]),
			Name:    strings.TrimSpace(parts[4]),
		})
	}

	slices.SortFunc(containers, func(a, b ServiceContainer) int {
		return strings.Compare(a.Service, b.Service)
	})

	return containers, nil
}

// ProjectNameForApp returns the deterministic compose project name for an app ID.
func ProjectNameForApp(appID string) string {
	return composeProjectName(appID)
}

func (e *ComposeExecutor) oneshotFailure(ctx context.Context, project string) string {
	obs, err := e.observeContainers(ctx)
	if err != nil {
		return ""
	}
	reason := foldObservations(obs, time.Now())[project].Failure
	if strings.HasPrefix(reason, "oneshot_failed:") {
		return withPreviousRevision(obs, project, reason)
	}
	return ""
}

func imageRefs(obs []containerObs) []string {
	seen := map[string]struct{}{}
	var refs []string
	for _, c := range obs {
		ref := strings.TrimSpace(c.ImageID)
		if ref == "" {
			ref = strings.TrimSpace(c.Image)
		}
		if ref == "" {
			continue
		}
		if _, ok := seen[ref]; ok {
			continue
		}
		seen[ref] = struct{}{}
		refs = append(refs, ref)
	}
	return refs
}

func containerKey(id string) string {
	id = strings.TrimSpace(id)
	id = strings.TrimPrefix(id, "sha256:")
	return id
}

func dockerStatusIsRunning(status string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(status)), "up ")
}

func quietCommandOutput(cmd string, args []string) bool {
	if filepath.Base(cmd) != "docker" || len(args) == 0 {
		return false
	}
	switch args[0] {
	case "ps", "inspect":
		return true
	case "image":
		return len(args) > 1 && args[1] == "inspect"
	case "compose":
		return composeSubcommand(args) == "config"
	default:
		return false
	}
}

func composeConfigCommand(cmd string, args []string) bool {
	return filepath.Base(cmd) == "docker" && len(args) > 0 && args[0] == "compose" && composeSubcommand(args) == "config"
}

func imageInspectCommand(cmd string, args []string) bool {
	return filepath.Base(cmd) == "docker" && len(args) > 1 && args[0] == "image" && args[1] == "inspect"
}

// composeSubcommand returns the compose verb after global flags.
func composeSubcommand(args []string) string {
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if i+1 < len(args) {
				return args[i+1]
			}
			return ""
		}
		if strings.HasPrefix(arg, "-") {
			switch arg {
			case "-p", "-f", "--project-name", "--file", "--profile", "--env-file", "--project-directory", "--parallel":
				i++
			default:
				if !strings.Contains(arg, "=") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") && len(arg) == 2 {
					i++
				}
			}
			continue
		}
		return arg
	}
	return ""
}

func contextStopped(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	return errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.Canceled)
}

func (e *ComposeExecutor) logCommand(cmd string, args []string, msg string, keysAndValues ...any) {
	if e == nil || e.Logger == nil {
		return
	}
	if quietCommandOutput(cmd, args) {
		e.Logger.Debug(msg, keysAndValues...)
		return
	}
	e.Logger.Info(msg, keysAndValues...)
}

func startsWithAlphaNum(value string) bool {
	if value == "" {
		return false
	}
	for _, first := range value {
		return unicode.IsLetter(first) || unicode.IsDigit(first)
	}
	return false
}

func sortedKeys(values map[string]string) []string {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func truncateOutput(value string) string {
	const maxLen = 2000
	if len(value) <= maxLen {
		return value
	}
	return value[:maxLen] + "...(truncated)"
}

// beginPull waits for a pull slot, then starts the idle clock.
// Queue time does not count as pull silence.
func (e *ComposeExecutor) beginPull(ctx context.Context, idle time.Duration) (context.Context, func(), func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if e != nil && e.PullGate != nil {
		if err := e.PullGate.Acquire(ctx); err != nil {
			return nil, func() {}, func() {}, err
		}
	}
	pullCtx, cancel, bump := idleContext(context.Background(), idle)
	release := func() {
		cancel()
		if e != nil && e.PullGate != nil {
			e.PullGate.Release()
		}
	}
	return pullCtx, release, bump, nil
}

// ReleasePorts drops published-port claims for a compose project that is gone.
func (e *ComposeExecutor) ReleasePorts(project string) {
	if e == nil {
		return
	}
	project = strings.TrimSpace(project)
	e.portsMu.Lock()
	defer e.portsMu.Unlock()
	for port, owner := range e.portOwner {
		if owner == project {
			delete(e.portOwner, port)
		}
	}
}

func idleContext(parent context.Context, idle time.Duration) (context.Context, context.CancelFunc, func()) {
	if idle <= 0 {
		if parent == nil {
			parent = context.Background()
		}
		return parent, func() {}, func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(idle, cancel)
	var mu sync.Mutex
	return ctx, func() {
			timer.Stop()
			cancel()
		}, func() {
			mu.Lock()
			timer.Reset(idle)
			mu.Unlock()
		}
}

func (e *ComposeExecutor) claimPorts(app string, ports []int, foreign map[int]string) error {
	live := e.liveForeignPorts(app)
	e.portsMu.Lock()
	defer e.portsMu.Unlock()
	if e.portOwner == nil {
		e.portOwner = map[int]string{}
	}
	for _, port := range ports {
		if owner := foreign[port]; owner != "" && owner != app {
			return syncerr.New(syncerr.CodePortConflict, syncerr.StageValidate, fleetcheck.PortConflict(app, port, owner).Message)
		}
		if owner := live[port]; owner != "" && owner != app {
			return syncerr.New(syncerr.CodePortConflict, syncerr.StageValidate, fleetcheck.PortConflict(app, port, owner).Message)
		}
		if owner := e.portOwner[port]; owner != "" && owner != app {
			return syncerr.New(syncerr.CodePortConflict, syncerr.StageValidate, fleetcheck.PortConflict(app, port, owner).Message)
		}
	}
	for port, owner := range e.portOwner {
		if owner == app {
			delete(e.portOwner, port)
		}
	}
	for _, port := range ports {
		e.portOwner[port] = app
	}
	return nil
}

func (e *ComposeExecutor) liveForeignPorts(self string) map[int]string {
	out := map[int]string{}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw, err := e.runCommand(ctx, "docker", []string{"ps", "--format", `{{.Label "com.docker.compose.project"}}|{{.Names}}|{{.Ports}}`}, e.runtimeWorkDir(), nil, nil)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(raw, "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), "|", 3)
		if len(parts) < 3 {
			continue
		}
		owner := strings.TrimSpace(parts[0])
		if owner == "" {
			owner = strings.TrimSpace(parts[1])
		}
		if owner == "" || owner == self {
			continue
		}
		for _, port := range hostPorts(parts[2]) {
			out[port] = owner
		}
	}
	return out
}

func hostPorts(field string) []int {
	var ports []int
	for _, match := range regexp.MustCompile(`:(\d+)->`).FindAllStringSubmatch(field, -1) {
		if len(match) == 2 {
			n, err := strconv.Atoi(match[1])
			if err == nil && n > 0 {
				ports = append(ports, n)
			}
		}
	}
	return ports
}

func (e *ComposeExecutor) volumeExists(ctx context.Context, name string) bool {
	_, err := e.runCommand(ctx, "docker", []string{"volume", "inspect", name}, e.runtimeWorkDir(), nil, nil)
	return err == nil
}

func (e *ComposeExecutor) waitOneshots(ctx context.Context, project string, timeout time.Duration, names []string) error {
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	for {
		obs, err := e.observeContainers(ctx)
		if err != nil {
			if len(names) > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				pending := names[0]
				e.stopServiceContainer(context.Background(), project, pending)
				return syncerr.New(syncerr.CodeOneshotTimeout, syncerr.StageCompose, "oneshot_timeout: "+pending)
			}
			return err
		}
		mine := filterProject(obs, project)
		if len(names) == 0 {
			state := foldObservations(mine, time.Now())[project]
			if strings.HasPrefix(state.Failure, "oneshot_failed:") {
				return syncerr.New(syncerr.CodeOneshotFailed, syncerr.StageCompose, withPreviousRevision(mine, project, state.Failure))
			}
			if runningOneshot(mine) == "" {
				return nil
			}
		} else {
			pending, failed := namedOneshotState(mine, names)
			if failed != "" {
				return syncerr.New(syncerr.CodeOneshotFailed, syncerr.StageCompose, withPreviousRevision(mine, project, failed))
			}
			if pending == "" {
				return nil
			}
			if time.Now().After(deadline) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				e.stopServiceContainer(context.Background(), project, pending)
				return syncerr.New(syncerr.CodeOneshotTimeout, syncerr.StageCompose, "oneshot_timeout: "+pending)
			}
			timer := time.NewTimer(2 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				e.stopServiceContainer(context.Background(), project, pending)
				return syncerr.New(syncerr.CodeOneshotTimeout, syncerr.StageCompose, "oneshot_timeout: "+pending)
			case <-timer.C:
			}
			continue
		}
		pending := runningOneshot(mine)
		if time.Now().After(deadline) {
			e.stopServiceContainer(ctx, project, pending)
			return syncerr.New(syncerr.CodeOneshotTimeout, syncerr.StageCompose, "oneshot_timeout: "+pending)
		}
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			if pending != "" && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				e.stopServiceContainer(context.Background(), project, pending)
				return syncerr.New(syncerr.CodeOneshotTimeout, syncerr.StageCompose, "oneshot_timeout: "+pending)
			}
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func namedOneshotState(obs []containerObs, names []string) (pending, failed string) {
	byService := map[string]containerObs{}
	for _, c := range obs {
		byService[c.Service] = c
	}
	for _, name := range names {
		c, ok := byService[name]
		if !ok || c.Running || c.State == "created" || c.State == "restarting" {
			return name, ""
		}
		exited := c.State == "exited" || strings.HasPrefix(strings.ToLower(c.PSStatus), "exited")
		if exited && c.ExitCode == 0 {
			continue
		}
		if c.HasInspect && c.ExitCode != 0 {
			return "", fmt.Sprintf("oneshot_failed: %s exit %d", name, c.ExitCode)
		}
		return name, ""
	}
	return "", ""
}

func filterProject(obs []containerObs, project string) []containerObs {
	var mine []containerObs
	for _, c := range obs {
		if c.Project == project {
			mine = append(mine, c)
		}
	}
	return mine
}

func oneshotPending(obs []containerObs, project string) bool {
	return runningOneshot(filterProject(obs, project)) != ""
}

func runningOneshot(obs []containerObs) string {
	oneshot := oneshotServices(obs)
	for _, c := range obs {
		if _, ok := oneshot[c.Service]; !ok || !c.Running {
			continue
		}
		return c.Service
	}
	return ""
}

func withPreviousRevision(obs []containerObs, project, reason string) string {
	if strings.Contains(reason, "previous revision still running") {
		return reason
	}
	oneshot := oneshotServices(obs)
	for _, c := range obs {
		if c.Project != "" && c.Project != project {
			continue
		}
		if _, ok := oneshot[c.Service]; ok || !c.Running {
			continue
		}
		return reason + "; previous revision still running"
	}
	return reason
}

func (e *ComposeExecutor) stopServiceContainer(ctx context.Context, project, service string) {
	obs, err := e.observeContainers(ctx)
	if err != nil {
		return
	}
	for _, c := range obs {
		if c.Project == project && c.Service == service && c.Name != "" {
			_, _ = e.runCommand(ctx, "docker", []string{"stop", c.Name}, e.runtimeWorkDir(), nil, nil)
		}
	}
}

func (e *ComposeExecutor) pinnedDigestsLocal(ctx context.Context, images []string) bool {
	if len(images) == 0 {
		return false
	}
	for _, image := range images {
		if !strings.Contains(image, "@sha256:") {
			return false
		}
		if _, err := e.runCommand(ctx, "docker", []string{"image", "inspect", image}, e.runtimeWorkDir(), nil, nil); err != nil {
			return false
		}
	}
	return true
}

func (e *ComposeExecutor) rememberDigests(project string, images map[string]string) {
	if e == nil {
		return
	}
	kept := map[string]string{}
	full := map[string]string{}
	for svc, ref := range images {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		full[svc] = ref
		if digest := fleetcheck.ImageDigest(ref); digest != "" {
			kept[svc] = digest
		}
	}
	e.digestMu.Lock()
	defer e.digestMu.Unlock()
	if e.expected == nil {
		e.expected = map[string]map[string]string{}
	}
	if e.refs == nil {
		e.refs = map[string]map[string]string{}
	}
	e.expected[project] = kept
	e.refs[project] = full
}

// ExpectedDigests returns pinned digests from the last compose config for a project.
func (e *ComposeExecutor) ExpectedDigests(project string) map[string]string {
	if e == nil {
		return nil
	}
	e.digestMu.Lock()
	defer e.digestMu.Unlock()
	src := e.expected[project]
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// ExpectedRefs returns the image references from the last compose config.
func (e *ComposeExecutor) ExpectedRefs(project string) map[string]string {
	if e == nil {
		return nil
	}
	e.digestMu.Lock()
	defer e.digestMu.Unlock()
	src := e.refs[project]
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// ProjectVolumes lists named volumes labeled for a compose project.
func (e *ComposeExecutor) ProjectVolumes(ctx context.Context, project string) ([]VolumeInfo, error) {
	raw, err := e.runCommand(ctx, "docker", []string{"volume", "ls", "--filter", "label=com.docker.compose.project=" + project, "--format", "{{.Name}}"}, e.runtimeWorkDir(), nil, nil)
	if err != nil {
		return nil, err
	}
	var out []VolumeInfo
	for _, line := range strings.Split(raw, "\n") {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		out = append(out, VolumeInfo{Name: name})
	}
	return out, nil
}

// VolumeInfo is one named volume belonging to a compose project.
type VolumeInfo struct {
	Name       string
	Containers string
}

func policyMode() string {
	switch strings.ToLower(envcompat.Getenv("TIDE_POLICY_MODE")) {
	case "warn":
		return "warn"
	case "enforce":
		return "enforce"
	default:
		return "off"
	}
}

func (e *ComposeExecutor) RefreshCheckout(
	ctx context.Context,
	appID, repoURL, branch, commitHash string,
	repoAuthMethod string,
	repoSecret []byte,
) (string, error) {
	appDirAbs, err := filepath.Abs(filepath.Join(e.WorkDir, appID))
	if err != nil {
		return "", fmt.Errorf("resolve app dir failed: %w", err)
	}
	if err := fsperm.EnsureSharedDir(appDirAbs); err != nil {
		return "", fmt.Errorf("failed to create app dir: %w", err)
	}
	if strings.TrimSpace(branch) == "" {
		branch = "main"
	}
	repoLog, err := e.prepareRepo(ctx, appDirAbs, filepath.Join(appDirAbs, "repo"), repoURL, branch, commitHash, repoAuthMethod, repoSecret)
	if err != nil {
		return repoLog, syncerr.Wrap(syncerr.CodeGitFetch, syncerr.StageFetch, fmt.Errorf("prepare repo failed: %w", err))
	}
	return repoLog, nil
}
