package fleet

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"github.com/valthaide/tide/internal/api"
	"github.com/valthaide/tide/internal/deploypolicy"
	"github.com/valthaide/tide/internal/envcompat"
	"github.com/valthaide/tide/internal/fleetcheck"
	"github.com/valthaide/tide/internal/gitremote"
	"github.com/valthaide/tide/internal/gitrev"
	"github.com/valthaide/tide/internal/metrics"
	"github.com/valthaide/tide/internal/pollinterval"
	"github.com/valthaide/tide/internal/repoauth"
	"github.com/valthaide/tide/internal/syncerr"
)

// AppManager applies fleet desired state to the local app registry.
type AppManager interface {
	List() []*api.App
	FindByName(name string) *api.App
	AddWithDeployKeyAndEnvs(app *api.App, secret string, serviceEnvs map[string]string) error
	UpdateApp(id, name, branch, composePath, pollInterval string, serviceEnvs map[string]string) error
	UpdateDeployPolicy(id, policyJSON string) error
	UpdateRepoSecret(id, secret string) error
	ClearRepoSecret(id string) error
	GetRepoSecret(id string) ([]byte, error)
	SetSuspended(id string, suspended bool) error
	SetRevision(id, revision string) error
	MarkPending(id string) error
	// MarkFailed records a per-registration failure without changing the
	// applied compose source or touching running containers.
	MarkFailed(id, code, stage, message string) error
	Delete(id string) error
}

// RuntimeCleaner destroys compose runtime for a deleted app.
// pruneVolumes removes named volumes declared by that app only.
type RuntimeCleaner interface {
	Destroy(ctx context.Context, appID, composePath string, envVars map[string]string, pruneVolumes bool) (string, error)
}

// RepoMigrator executes a production-safe repository URL / auth migration without data loss.
type RepoMigrator interface {
	MigrateRepoFromFleet(ctx context.Context, existing *api.App, req api.RepoMigrationRequest, nextPolicyJSON string) error
}

// Reconciler syncs the local registry from a fleet git repository.
type Reconciler struct {
	Config        Config
	Apps          AppManager
	Cleaner       RuntimeCleaner
	RepoMigrator  RepoMigrator
	Logger        *slog.Logger
	OnHost        func(*HostDocument)
	missingStreak int
	// fleetRoot is the current fleet checkout (holds templates/<name>/).
	fleetRoot string
	// templateHashes remembers the last seen content hash per template so a
	// fleet commit that only changes templates/<template>/ requeues exactly
	// the apps using that template.
	templateHashes map[string]string
	// registrationIssues maps app name → validation messages that disable
	// only that registration for the current host-file cycle.
	registrationIssues map[string]string
}

// NewReconciler creates a fleet reconciler.
func NewReconciler(cfg Config, apps AppManager, cleaner RuntimeCleaner, logger *slog.Logger) *Reconciler {
	return &Reconciler{Config: cfg, Apps: apps, Cleaner: cleaner, Logger: logger}
}

// Run polls the fleet repo until ctx is cancelled.
func (r *Reconciler) Run(ctx context.Context) {
	if !r.Config.Enabled() {
		return
	}
	r.syncOnce(ctx)

	for {
		delay := pollinterval.WithJitter(r.Config.Interval)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			if r.Logger != nil {
				r.Logger.Info("Fleet reconciler stopped")
			}
			return
		case <-timer.C:
			r.syncOnce(ctx)
		}
	}
}

func (r *Reconciler) syncOnce(ctx context.Context) {
	doc, err := r.loadDesired(ctx)
	if err != nil {
		if IsHostFileMissing(err) {
			metrics.SetFleetHostFileMissing(true)
			r.logMissingHostFile(err)
			return
		}
		r.missingStreak = 0
		se := syncerr.Classify(err)
		metrics.ObserveFleetError(se.GetCode())
		if r.Logger != nil {
			r.Logger.Error("Fleet sync failed", "code", se.GetCode(), "error", err)
		}
		return
	}
	r.missingStreak = 0
	metrics.SetFleetHostFileMissing(false)
	if err := r.applyDesired(ctx, doc); err != nil {
		se := syncerr.Classify(err)
		metrics.ObserveFleetError(se.GetCode())
		if r.Logger != nil {
			r.Logger.Error("Fleet apply failed", "code", se.GetCode(), "error", err)
		}
		return
	}
	metrics.ObserveFleetSuccess()
	if r.OnHost != nil {
		r.OnHost(doc)
	}
}

// logMissingHostFile counts consecutive misses. Cycle N logs one WARN and
// later misses stay at DEBUG. N is TIDE_FLEET_MISSING_CYCLES (default 3).
func (r *Reconciler) logMissingHostFile(err error) {
	r.missingStreak++
	level, announce := missingHostLog(r.missingStreak, r.Config.MissingCycles)
	if r.Logger == nil {
		return
	}
	if announce {
		r.Logger.Log(context.Background(), level, "fleet host file missing, waiting", "cycles", r.missingStreak, "error", err)
		return
	}
	r.Logger.Log(context.Background(), level, "fleet host file not found", "cycle", r.missingStreak, "error", err)
}

func missingHostLog(streak, threshold int) (slog.Level, bool) {
	if threshold < 1 {
		threshold = 3
	}
	if streak == threshold {
		return slog.LevelWarn, true
	}
	return slog.LevelDebug, false
}

func (r *Reconciler) loadDesired(ctx context.Context) (*HostDocument, error) {
	root, err := r.ensureFleetCheckout(ctx)
	if err != nil {
		return nil, err
	}
	path, err := FindHostFile(root, r.Config.Host)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// The controller validates a host file exactly like `tide validate`
	// does offline (ValidateDocument: generated schema + cross-field
	// rules). A file that passed offline validation cannot be rejected
	// here for format.
	mode := StrictMode(envcompat.Getenv("TIDE_FLEET_STRICT"))
	report, doc, validateErr := ValidateDocument(data, ValidateOptions{FleetDir: root, Strict: mode})
	if validateErr != nil {
		return nil, validateErr
	}
	if len(report.Unknown) > 0 && r.Logger != nil {
		r.Logger.Warn("Unknown fleet fields ignored", "fields", strings.Join(report.Unknown, ","))
	}
	hostIssues, byApp := PartitionIssues(report.Issues)
	if len(hostIssues) > 0 {
		parts := make([]string, 0, len(hostIssues))
		for _, issue := range hostIssues {
			where := issue.Path
			if where == "" {
				where = "(document)"
			}
			parts = append(parts, where+": "+issue.Message)
		}
		r.registrationIssues = nil
		return nil, fmt.Errorf("fleet validation failed for %s: %s", path, strings.Join(parts, "; "))
	}
	r.registrationIssues = map[string]string{}
	for name, issues := range byApp {
		r.registrationIssues[name] = FirstIssueMessage(issues)
		if r.Logger != nil {
			r.Logger.Error("Fleet registration invalid; leaving other apps alone",
				"app", name, "error", r.registrationIssues[name])
		}
	}
	if doc.Host == "" {
		doc.Host = r.Config.Host
	}
	r.fleetRoot = root
	return doc, nil
}

func (r *Reconciler) ensureFleetCheckout(ctx context.Context) (string, error) {
	dir, err := r.checkoutFleet(ctx)
	metrics.ObserveGitFetch(r.Config.RepoURL, err)
	return dir, err
}

func (r *Reconciler) checkoutFleet(ctx context.Context) (string, error) {
	_ = ctx
	if err := os.MkdirAll(r.Config.CacheDir, 0700); err != nil {
		return "", err
	}
	repoDir := filepath.Join(r.Config.CacheDir, "repo")
	auth, err := r.gitAuth()
	if err != nil {
		return "", err
	}

	cloneURL := repoauth.CleanHTTPSURL(r.Config.RepoURL)

	refs, listErr := gitremote.List(cloneURL, auth)
	if listErr != nil {
		return "", fmt.Errorf("fleet ls-remote: %w", listErr)
	}
	tip, tipErr := gitrev.Resolve("", r.Config.Branch, refs)
	if tipErr != nil {
		return "", tipErr
	}
	metrics.SetFleetRevision(tip.SHA)
	if head, headErr := localGitHEAD(repoDir); headErr == nil && strings.EqualFold(head, tip.SHA) {
		return repoDir, nil
	}

	if _, err := os.Stat(filepath.Join(repoDir, ".git")); os.IsNotExist(err) {
		_, err = git.PlainClone(repoDir, false, &git.CloneOptions{
			URL:           cloneURL,
			ReferenceName: plumbing.NewBranchReferenceName(r.Config.Branch),
			SingleBranch:  true,
			Auth:          auth,
		})
		if err != nil {
			return "", fmt.Errorf("clone fleet repo: %w", err)
		}
		return repoDir, nil
	}

	repo, err := git.PlainOpen(repoDir)
	if err != nil {
		return "", err
	}
	err = repo.Fetch(&git.FetchOptions{
		RemoteName: "origin",
		Auth:       auth,
		Force:      true,
	})
	if err != nil && err != git.NoErrAlreadyUpToDate {
		// Recover by re-clone
		_ = os.RemoveAll(repoDir)
		_, err = git.PlainClone(repoDir, false, &git.CloneOptions{
			URL:           cloneURL,
			ReferenceName: plumbing.NewBranchReferenceName(r.Config.Branch),
			SingleBranch:  true,
			Auth:          auth,
		})
		if err != nil {
			return "", fmt.Errorf("re-clone fleet repo: %w", err)
		}
		return repoDir, nil
	}
	remoteRef, err := repo.Reference(plumbing.NewRemoteReferenceName("origin", r.Config.Branch), true)
	if err != nil {
		return "", fmt.Errorf("fleet remote ref: %w", err)
	}
	commit, err := repo.CommitObject(remoteRef.Hash())
	if err != nil {
		return "", fmt.Errorf("fleet commit: %w", err)
	}
	// Sync the worktree in place: bind-mounted template files keep their inode
	// so containers observe new content after a reload instead of a recreate.
	if err := syncFleetWorktreeInPlace(repoDir, commit); err != nil {
		return "", fmt.Errorf("fleet checkout sync: %w", err)
	}
	headRef := plumbing.NewHashReference(plumbing.NewBranchReferenceName(r.Config.Branch), commit.Hash)
	if err := repo.Storer.SetReference(headRef); err != nil {
		return "", fmt.Errorf("fleet head: %w", err)
	}
	return repoDir, nil
}

// syncFleetWorktreeInPlace makes repoDir match the commit tree, rewriting
// changed files in place (open + truncate keeps the inode) and removing files
// that disappeared upstream. .git is never touched.
func syncFleetWorktreeInPlace(repoDir string, commit *object.Commit) error {
	tree, err := commit.Tree()
	if err != nil {
		return err
	}
	want := map[string]struct{}{}
	files := tree.Files()
	defer files.Close()
	err = files.ForEach(func(f *object.File) error {
		rel := filepath.FromSlash(f.Name)
		if rel == "" || strings.HasPrefix(rel, "..") {
			return nil
		}
		want[rel] = struct{}{}
		dest := filepath.Join(repoDir, rel)
		reader, err := f.Blob.Reader()
		if err != nil {
			return err
		}
		content, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil {
			return err
		}
		if f.Mode == filemode.Symlink {
			if target, readErr := os.Readlink(dest); readErr == nil && target == string(content) {
				return nil
			}
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				return err
			}
			_ = os.Remove(dest)
			return os.Symlink(string(content), dest)
		}
		if existing, readErr := os.ReadFile(dest); readErr == nil && bytes.Equal(existing, content) {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		perm := os.FileMode(0o644)
		if f.Mode == filemode.Executable {
			perm = 0o755
		}
		return writeFileInPlace(dest, content, perm)
	})
	if err != nil {
		return err
	}
	var staleDirs []string
	walkErr := filepath.WalkDir(repoDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == repoDir {
			return nil
		}
		rel, relErr := filepath.Rel(repoDir, path)
		if relErr != nil {
			return relErr
		}
		if rel == ".git" {
			return filepath.SkipDir
		}
		if d.IsDir() {
			staleDirs = append(staleDirs, path)
			return nil
		}
		if _, ok := want[rel]; !ok {
			return os.Remove(path)
		}
		return nil
	})
	if walkErr != nil {
		return walkErr
	}
	for i := len(staleDirs) - 1; i >= 0; i-- {
		_ = os.Remove(staleDirs[i])
	}
	return nil
}

// writeFileInPlace truncates and rewrites an existing file, keeping its inode
// so single-file bind mounts observe the new content.
func writeFileInPlace(path string, content []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func localGitHEAD(repoDir string) (string, error) {
	repo, err := git.PlainOpen(repoDir)
	if err != nil {
		return "", err
	}
	ref, err := repo.Head()
	if err != nil {
		return "", err
	}
	return ref.Hash().String(), nil
}

func (r *Reconciler) gitAuth() (transport.AuthMethod, error) {
	method := repoauth.NormalizeMethod(r.Config.AuthMethod)
	switch method {
	case repoauth.MethodPublic, "":
		return nil, nil
	case repoauth.MethodToken:
		token := repoauth.ResolveGitToken(r.Config.Token)
		if token == "" {
			return nil, fmt.Errorf("fleet git token is empty")
		}
		return repoauth.HTTPBasicAuth(token), nil
	case repoauth.MethodDeployKey:
		keyPath := strings.TrimSpace(r.Config.KeyFile)
		if keyPath == "" {
			return nil, fmt.Errorf("fleet deploy key file is empty")
		}
		data, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, err
		}
		key := []byte(repoauth.NormalizeDeployKey(string(data)))
		knownHostsPath, err := repoauth.ResolveKnownHostsForRepo(r.Config.RepoURL)
		if err != nil {
			return nil, err
		}
		callback, err := repoauth.NewHostKeyCallback(knownHostsPath)
		if err != nil {
			return nil, err
		}
		auth, err := gitssh.NewPublicKeys("git", key, "")
		if err != nil {
			return nil, err
		}
		auth.HostKeyCallbackHelper = gitssh.HostKeyCallbackHelper{HostKeyCallback: callback}
		return auth, nil
	default:
		return nil, fmt.Errorf("unsupported fleet auth method %q", r.Config.AuthMethod)
	}
}

func (r *Reconciler) applyDesired(ctx context.Context, doc *HostDocument) error {
	desiredNames := make(map[string]struct{}, len(doc.Apps))
	var regFailures int
	for _, spec := range doc.Apps {
		if strings.TrimSpace(spec.Name) == "" || strings.TrimSpace(spec.RepoURL) == "" {
			continue
		}
		desiredNames[spec.Name] = struct{}{}
		if msg := strings.TrimSpace(r.registrationIssues[spec.Name]); msg != "" {
			r.disableRegistration(spec.Name, msg)
			regFailures++
			continue
		}
		if err := r.upsertApp(ctx, spec, doc); err != nil {
			regFailures++
			se := syncerr.Classify(err)
			metrics.ObserveFleetError(se.GetCode())
			if r.Logger != nil {
				r.Logger.Error("Fleet registration upsert failed; continuing with other apps",
					"app", spec.Name, "code", se.GetCode(), "error", err)
			}
			r.disableRegistration(spec.Name, se.Message)
			continue
		}
	}

	r.enqueueTemplateChanges(doc)

	for _, app := range r.Apps.List() {
		if app == nil {
			continue
		}
		if _, ok := desiredNames[app.Name]; ok {
			continue
		}
		if r.Logger != nil {
			r.Logger.Info("Fleet removing app not in desired state", "name", app.Name, "id", app.ID)
		}
		if r.Cleaner != nil {
			rememberProject(r.Cleaner, app)
			if _, err := r.Cleaner.Destroy(ctx, app.ID, app.ComposePath, nil, app.Policy().PruneVolumes); err != nil {
				se := syncerr.Classify(err)
				metrics.ObserveFleetError(se.GetCode())
				if r.Logger != nil {
					r.Logger.Error("Fleet destroy failed; continuing with other removals",
						"app", app.Name, "code", se.GetCode(), "error", err)
				}
				regFailures++
				continue
			}
		}
		if err := r.Apps.Delete(app.ID); err != nil {
			se := syncerr.Classify(err)
			metrics.ObserveFleetError(se.GetCode())
			if r.Logger != nil {
				r.Logger.Error("Fleet delete failed; continuing with other removals",
					"app", app.Name, "code", se.GetCode(), "error", err)
			}
			regFailures++
			continue
		}
	}
	if regFailures > 0 && r.Logger != nil {
		r.Logger.Warn("Fleet host reconcile finished with per-registration failures", "failures", regFailures)
	}
	return nil
}

// disableRegistration marks one registration failed without mutating its
// last-applied source. Unknown apps are skipped so a bad new registration
// never creates a half-applied row.
func (r *Reconciler) disableRegistration(name, message string) {
	name = strings.TrimSpace(name)
	message = strings.TrimSpace(message)
	if name == "" || message == "" || r.Apps == nil {
		return
	}
	existing := r.Apps.FindByName(name)
	if existing == nil {
		return
	}
	if err := r.Apps.MarkFailed(existing.ID, syncerr.CodeRegistration, syncerr.StageValidate, message); err != nil && r.Logger != nil {
		r.Logger.Error("Failed to mark registration failed", "app", name, "error", err)
	}
}

func (r *Reconciler) upsertApp(ctx context.Context, spec AppSpec, doc *HostDocument) error {
	method := repoauth.NormalizeMethod(spec.RepoAuthMethod)
	if method == "" {
		method = repoauth.MethodPublic
	}
	secret, err := r.resolveAppSecret(spec, method)
	if err != nil {
		return err
	}

	if strings.TrimSpace(spec.Template) != "" && strings.TrimSpace(spec.ComposePath) != "" {
		return fmt.Errorf("template_compose_path_conflict: app %s sets both template and compose_path; set only one", spec.Name)
	}
	if issue := fleetcheck.CheckTemplateName(spec.Template); issue != nil {
		return fmt.Errorf("%s (app %s)", issue.Message, spec.Name)
	}
	if issue := fleetcheck.CheckAppDir(spec.AppDir); issue != nil {
		return fmt.Errorf("%s (app %s)", issue.Message, spec.Name)
	}
	if strings.TrimSpace(spec.AppDir) != "" && strings.TrimSpace(spec.Template) == "" {
		return fmt.Errorf("app_dir_requires_template: app %s sets app_dir without template", spec.Name)
	}

	existing := r.Apps.FindByName(spec.Name)
	if existing == nil {
		app := &api.App{
			Name:           spec.Name,
			RepoURL:        spec.RepoURL,
			RepoAuthMethod: method,
			Branch:         spec.Branch,
			Revision:       spec.Revision,
			ComposePath:    spec.ComposePath,
			Template:       spec.Template,
			AppDir:         spec.AppDir,
			PollInterval:   spec.PollInterval,
			Suspended:      spec.Suspended,
		}
		if err := r.Apps.AddWithDeployKeyAndEnvs(app, secret, nil); err != nil {
			return err
		}
		if err := r.Apps.SetRevision(app.ID, spec.Revision); err != nil {
			return err
		}
		if err := r.Apps.UpdateDeployPolicy(app.ID, policyJSONFromSpec(spec, doc)); err != nil {
			return err
		}
		if spec.Suspended {
			_ = r.Apps.SetSuspended(app.ID, true)
		}
		if r.Logger != nil {
			r.Logger.Info("Fleet registered app", "name", spec.Name, "id", app.ID)
		}
		return nil
	}

	// Source change (`repo_url`, `repo_auth_method`, `branch`, or `compose_path`) ->
	// zero-downtime / production-safe in-place migration (preserves app ID, compose project, volumes, and env_file;
	// skips container restart when rendered configuration is identical, and leaves old source untouched on error).
	repoChanged := !strings.EqualFold(strings.TrimSpace(existing.RepoURL), strings.TrimSpace(spec.RepoURL)) ||
		repoauth.NormalizeMethod(existing.RepoAuthMethod) != method
	templateChanged := strings.TrimSpace(existing.Template) != strings.TrimSpace(spec.Template)
	appDirChanged := fleetcheck.NormalizeAppDir(existing.AppDir) != fleetcheck.NormalizeAppDir(spec.AppDir)
	sourceLocChanged := strings.TrimSpace(existing.Branch) != strings.TrimSpace(spec.Branch) ||
		strings.TrimSpace(existing.ComposePath) != strings.TrimSpace(spec.ComposePath) ||
		templateChanged || appDirChanged

	if repoChanged || (sourceLocChanged && r.RepoMigrator != nil) {
		nextPolicy := policyJSONFromSpec(spec, doc)
		if r.RepoMigrator != nil {
			migReason := "fleet source updated"
			switch {
			case !strings.EqualFold(strings.TrimSpace(existing.RepoURL), strings.TrimSpace(spec.RepoURL)):
				migReason = "fleet repo_url updated"
			case strings.TrimSpace(existing.Branch) != strings.TrimSpace(spec.Branch):
				migReason = "fleet branch updated"
			case templateChanged:
				migReason = "fleet template updated"
			case appDirChanged:
				migReason = "fleet app_dir updated"
			case strings.TrimSpace(existing.ComposePath) != strings.TrimSpace(spec.ComposePath):
				migReason = "fleet compose_path updated"
			}
			migReq := api.RepoMigrationRequest{
				RepoURL:        spec.RepoURL,
				RepoAuthMethod: method,
				DeployKey:      secret,
				Branch:         spec.Branch,
				Revision:       spec.Revision,
				ComposePath:    spec.ComposePath,
				Template:       spec.Template,
				AppDir:         spec.AppDir,
				PollInterval:   spec.PollInterval,
				Vars:           spec.Vars,
				Reason:         migReason,
				Actor:          "fleet",
				FromFleet:      true,
			}
			if err := r.RepoMigrator.MigrateRepoFromFleet(ctx, existing, migReq, nextPolicy); err != nil {
				return err
			}
			if existing.FleetSuspended != spec.Suspended {
				_ = r.Apps.SetSuspended(existing.ID, spec.Suspended)
			}
			return nil
		}

		// Unit-test fallback when RepoMigrator is not wired: preserve app ID, compose project, and running containers.
		if updater, ok := r.Apps.(interface {
			UpdateRepository(id, repoURL, repoAuthMethod, branch, revision, composePath, template, appDir string) error
		}); ok {
			if err := updater.UpdateRepository(existing.ID, spec.RepoURL, method, spec.Branch, spec.Revision, spec.ComposePath, spec.Template, spec.AppDir); err != nil {
				return err
			}
			if err := r.Apps.UpdateDeployPolicy(existing.ID, nextPolicy); err != nil {
				return err
			}
			if err := r.syncFleetSecret(existing.ID, method, secret, spec); err != nil {
				return err
			}
			if existing.FleetSuspended != spec.Suspended {
				_ = r.Apps.SetSuspended(existing.ID, spec.Suspended)
			}
			_ = r.Apps.MarkPending(existing.ID)
			return nil
		}
		existing.RepoURL = spec.RepoURL
		existing.RepoAuthMethod = method
		existing.Branch = spec.Branch
		existing.Revision = spec.Revision
		existing.ComposePath = spec.ComposePath
		existing.Template = spec.Template
		existing.AppDir = spec.AppDir
		_ = r.Apps.UpdateApp(existing.ID, spec.Name, spec.Branch, spec.ComposePath, spec.PollInterval, nil)
		_ = r.Apps.SetRevision(existing.ID, spec.Revision)
		_ = r.Apps.UpdateDeployPolicy(existing.ID, nextPolicy)
		_ = r.syncFleetSecret(existing.ID, method, secret, spec)
		_ = r.Apps.MarkPending(existing.ID)
		return nil
	}

	if err := r.Apps.UpdateApp(existing.ID, spec.Name, spec.Branch, spec.ComposePath, spec.PollInterval, nil); err != nil {
		return err
	}
	if templateChanged || appDirChanged {
		// No RepoMigrator wired: switch the stored source and requeue. The
		// apply itself still renders template + override through preflight
		// and `compose up` recreates only services whose config changed.
		if setter, ok := r.Apps.(interface {
			SetSource(id, template, appDir string) error
		}); ok {
			if err := setter.SetSource(existing.ID, spec.Template, spec.AppDir); err != nil {
				return err
			}
		} else if setter, ok := r.Apps.(interface {
			SetTemplate(id, template string) error
		}); ok {
			if err := setter.SetTemplate(existing.ID, spec.Template); err != nil {
				return err
			}
			existing.AppDir = spec.AppDir
		} else {
			existing.Template = spec.Template
			existing.AppDir = spec.AppDir
		}
		if err := r.Apps.MarkPending(existing.ID); err != nil {
			return err
		}
		if r.Logger != nil {
			r.Logger.Info("Fleet template updated", "name", spec.Name, "template", spec.Template)
		}
	}
	varsChanged := !deploypolicy.VarsEqual(existing.Policy().Vars, spec.Vars)
	if err := r.Apps.UpdateDeployPolicy(existing.ID, policyJSONFromSpec(spec, doc)); err != nil {
		return err
	}
	if varsChanged {
		if err := r.Apps.MarkPending(existing.ID); err != nil {
			return err
		}
		if r.Logger != nil {
			r.Logger.Info("Fleet vars changed", "name", spec.Name)
		}
	}
	if err := r.syncFleetSecret(existing.ID, method, secret, spec); err != nil {
		return err
	}
	if existing.Revision != spec.Revision {
		if err := r.Apps.SetRevision(existing.ID, spec.Revision); err != nil {
			return err
		}
		if r.Logger != nil {
			r.Logger.Info("Fleet revision updated", "name", spec.Name, "revision", spec.Revision, "branch", spec.Branch)
		}
	}
	// Fleet owns only the git suspend flag. An operator pause (tidectl suspend) is a
	// separate column and must survive this reconcile.
	if existing.FleetSuspended != spec.Suspended {
		if err := r.Apps.SetSuspended(existing.ID, spec.Suspended); err != nil {
			return err
		}
	}
	return nil
}

// syncFleetSecret keeps deploy_key_file contents up to date and clears stored
// tokens for fleet token apps (env is the source of truth).
func (r *Reconciler) syncFleetSecret(appID, method, secret string, spec AppSpec) error {
	switch method {
	case repoauth.MethodToken:
		if strings.TrimSpace(spec.DeployKeyFile) == "" {
			// Prefer TIDE_GIT_TOKEN from process env; do not keep a DB copy.
			return r.Apps.ClearRepoSecret(appID)
		}
		return r.Apps.UpdateRepoSecret(appID, secret)
	case repoauth.MethodDeployKey:
		current, err := r.Apps.GetRepoSecret(appID)
		if err != nil {
			return err
		}
		defer func() {
			for i := range current {
				current[i] = 0
			}
		}()
		if string(current) == secret {
			return nil
		}
		return r.Apps.UpdateRepoSecret(appID, secret)
	default:
		return nil
	}
}

func rememberProject(cleaner RuntimeCleaner, app *api.App) {
	if cleaner == nil || app == nil {
		return
	}
	namer, ok := cleaner.(interface{ RememberProject(appID, project string) })
	if !ok {
		return
	}
	namer.RememberProject(app.ID, app.ComposeProject())
}

func hostInterval(doc *HostDocument) string {
	if doc == nil {
		return ""
	}
	return doc.ReconcileInterval
}

func hostRetry(doc *HostDocument) string {
	if doc == nil {
		return ""
	}
	return doc.RetryRejected
}

func inherited(app, host string) string {
	if strings.TrimSpace(app) != "" {
		return strings.TrimSpace(app)
	}
	return strings.TrimSpace(host)
}

func hostVolumePattern(doc *HostDocument) string {
	if doc == nil {
		return ""
	}
	return strings.TrimSpace(doc.VolumeNamePattern)
}

func pipelineSources(app []string, doc *HostDocument) []string {
	if len(app) > 0 {
		return app
	}
	if doc == nil {
		return nil
	}
	return doc.RequirePipelineSources
}

func inheritedPriority(app *int, doc *HostDocument) *int {
	if app != nil {
		return app
	}
	if doc == nil {
		return nil
	}
	return doc.Priority
}

func convertTrustedWeb(spec *TrustedWebSpec) *deploypolicy.TrustedWebPolicy {
	if spec == nil {
		return nil
	}
	return &deploypolicy.TrustedWebPolicy{
		Enabled:          spec.Enabled,
		AllowedUsers:     append([]string(nil), spec.AllowedUsers...),
		AllowedVariables: append([]string(nil), spec.AllowedVariables...),
		RequiredJobs:     append([]string(nil), spec.RequiredJobs...),
	}
}

func policyJSONFromSpec(spec AppSpec, doc *HostDocument) string {
	hostBuild := ""
	var hostDigest *bool
	var hostStrictGate *bool
	var hostRegs []string
	var hostSharedJobs []string
	var hostTrustedWeb *TrustedWebSpec
	var tenantSpec TenantSpec
	hasTenant := false

	if doc != nil {
		hostBuild = doc.Build
		hostDigest = doc.RequireDigest
		hostStrictGate = doc.StrictPipelineGate
		hostRegs = doc.AllowedRegistries
		hostSharedJobs = doc.SharedRequiredJobs
		hostTrustedWeb = doc.TrustedWebPipelines
		if tName := strings.TrimSpace(spec.Tenant); tName != "" && doc.Tenants != nil {
			if ts, ok := doc.Tenants[tName]; ok {
				tenantSpec = ts
				hasTenant = true
			}
		}
	}
	build := spec.Build
	if build == "" {
		build = deploypolicy.NormalizeBuild(hostBuild)
	}
	regs := spec.AllowedRegistries
	if len(regs) == 0 {
		regs = hostRegs
	}

	var reqJobs []string
	if hasTenant {
		reqJobs = append(reqJobs, tenantSpec.RequiredJobs...)
	}
	reqJobs = append(reqJobs, spec.RequiredJobs...)

	var sharedJobs []string
	sharedJobs = append(sharedJobs, hostSharedJobs...)
	if hasTenant {
		sharedJobs = append(sharedJobs, tenantSpec.SharedRequiredJobs...)
	}
	sharedJobs = append(sharedJobs, spec.SharedRequiredJobs...)

	trustedWeb := spec.TrustedWebPipelines
	if trustedWeb == nil && hasTenant {
		trustedWeb = tenantSpec.TrustedWebPipelines
	}
	if trustedWeb == nil {
		trustedWeb = hostTrustedWeb
	}

	tenantFailure := ""
	tenantCPU, tenantMem, tenantGrace := "", "", ""
	if hasTenant {
		tenantFailure = strings.TrimSpace(tenantSpec.FailurePolicy)
		tenantCPU = strings.TrimSpace(tenantSpec.CPULimit)
		tenantMem = strings.TrimSpace(tenantSpec.MemoryLimit)
		tenantGrace = strings.TrimSpace(tenantSpec.CriticalGrace)
	}
	secretsProvider := deploypolicy.NormalizeSecretsProvider(spec.SecretsProvider)
	if secretsProvider == "" && hasTenant {
		secretsProvider = deploypolicy.NormalizeSecretsProvider(tenantSpec.SecretsProvider)
	}
	if secretsProvider == "" && doc != nil {
		secretsProvider = deploypolicy.NormalizeSecretsProvider(doc.SecretsProvider)
	}
	secretFrom := map[string]deploypolicy.SecretFrom{}
	for key, from := range spec.SecretFrom {
		secretFrom[strings.TrimSpace(key)] = deploypolicy.SecretFrom{
			Path: strings.TrimSpace(from.Path),
			Key:  strings.TrimSpace(from.Key),
		}
	}
	p := deploypolicy.Policy{
		Tenant:                 spec.Tenant,
		RequirePipelineSuccess: spec.RequirePipelineSuccess,
		RequirePipelineSources: pipelineSources(spec.RequirePipelineSources, doc),
		StrictPipelineGate:     effectiveBool(spec.StrictPipelineGate, hostStrictGate),
		PipelineRef:            spec.PipelineRef,
		RequiredJobs:           reqJobs,
		SharedRequiredJobs:     sharedJobs,
		TrustedWebPipelines:    convertTrustedWeb(trustedWeb),
		PruneVolumes:           spec.PruneVolumes,
		HealthTimeout:          spec.HealthTimeout,
		Build:                  build,
		Vars:                   spec.Vars,
		Project:                spec.Project,
		SyncTimeout:            spec.SyncTimeout,
		PullTimeout:            spec.PullTimeout,
		OneshotTimeout:         spec.OneshotTimeout,
		RequireDigest:          effectiveBool(spec.RequireDigest, hostDigest),
		PublicVars:             spec.PublicVars,
		AllowedRegistries:      regs,
		EnvFiles:               mergeStringLists(hostEnvFiles(doc), tenantEnvFiles(hasTenant, tenantSpec), spec.EnvFiles),
		RequiredEnv:            mergeStringLists(hostRequiredEnv(doc), tenantRequiredEnv(hasTenant, tenantSpec), spec.RequiredEnv),
		EnvDebounce:            inherited(spec.EnvDebounce, inherited(tenantEnvDebounce(hasTenant, tenantSpec), hostEnvDebounce(doc))),
		EnvDebounceMax:         inherited(spec.EnvDebounceMax, inherited(tenantEnvDebounceMax(hasTenant, tenantSpec), hostEnvDebounceMax(doc))),
		CreateVolumes:          doc != nil && doc.CreateVolumes,
		VolumeNamePattern:      hostVolumePattern(doc),
		ReconcileInterval:      inherited(spec.ReconcileInterval, hostInterval(doc)),
		RetryRejected:          inherited(spec.RetryRejected, hostRetry(doc)),
		Priority:               inheritedPriority(spec.Priority, doc),
		Critical:               spec.Critical,
		FailurePolicy:          strings.TrimSpace(spec.FailurePolicy),
		DependsOn:              append([]string(nil), spec.DependsOn...),
		CPULimit:               strings.TrimSpace(spec.CPULimit),
		MemoryLimit:            strings.TrimSpace(spec.MemoryLimit),
		TenantFailurePolicy:    tenantFailure,
		TenantCPULimit:         tenantCPU,
		TenantMemoryLimit:      tenantMem,
		TenantCriticalGrace:    tenantGrace,
		SecretsProvider:        secretsProvider,
		SecretPaths:            append([]string(nil), spec.SecretPaths...),
		SecretKeys:             append([]string(nil), spec.SecretKeys...),
		SecretFrom:             secretFrom,
		SecretFile:             strings.TrimSpace(spec.SecretFile),
	}
	if p.EffectiveSecretsProvider() == deploypolicy.SecretsProviderOpenBao {
		p.RequiredEnv = mergeStringLists(p.RequiredEnv, p.SecretKeys)
		p.EnvFiles = mergeStringLists(p.EnvFiles, []string{p.EffectiveSecretFile(spec.Name)})
	}
	if doc != nil {
		applyRolloutPolicy(&p, spec, doc)
	}
	for _, ex := range spec.PolicyExceptions {
		p.PolicyExceptions = append(p.PolicyExceptions, deploypolicy.PolicyException{
			Service: ex.Service,
			Rule:    ex.Rule,
			Reason:  ex.Reason,
		})
	}
	for _, w := range spec.WatchFiles {
		p.WatchFiles = append(p.WatchFiles, deploypolicy.WatchFile{
			Path:          w.Path,
			Action:        w.Action,
			Service:       w.Service,
			ReloadURL:     w.ReloadURL,
			ReloadCommand: w.ReloadCommand,
		})
	}
	return deploypolicy.Encode(p)
}

func applyRolloutPolicy(p *deploypolicy.Policy, spec AppSpec, doc *HostDocument) {
	rollout := doc.Rollout
	if rollout == nil {
		if templateShared(doc, spec.Template) {
			p.Rollout = deploypolicy.RolloutCanary
			p.RolloutCanary = templateCanaryName(doc, spec.Template) == spec.Name
		}
		return
	}
	p.Rollout = deploypolicy.NormalizeRollout(rollout.Strategy)
	p.RolloutSoak = strings.TrimSpace(rollout.Soak)
	if p.Rollout != deploypolicy.RolloutCanary {
		return
	}
	for _, name := range rollout.CanaryApps {
		if strings.TrimSpace(name) == spec.Name {
			p.RolloutCanary = true
			return
		}
	}
	if len(rollout.CanaryApps) == 0 {
		p.RolloutCanary = templateCanaryName(doc, spec.Template) == spec.Name
	}
}

func templateShared(doc *HostDocument, template string) bool {
	template = strings.TrimSpace(template)
	if template == "" {
		return false
	}
	count := 0
	for _, app := range doc.Apps {
		if strings.TrimSpace(app.Template) == template {
			count++
		}
	}
	return count >= 2
}

func templateCanaryName(doc *HostDocument, template string) string {
	template = strings.TrimSpace(template)
	name := ""
	for _, app := range doc.Apps {
		if strings.TrimSpace(app.Template) != template || strings.TrimSpace(app.Name) == "" {
			continue
		}
		if name == "" || app.Name < name {
			name = app.Name
		}
	}
	return name
}

func effectiveBool(app, host *bool) bool {
	if app != nil {
		return *app
	}
	if host != nil {
		return *host
	}
	return false
}

func mergeStringLists(parts ...[]string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, part := range parts {
		for _, item := range part {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			if _, ok := seen[item]; ok {
				continue
			}
			seen[item] = struct{}{}
			out = append(out, item)
		}
	}
	return out
}

func hostEnvFiles(doc *HostDocument) []string {
	if doc == nil {
		return nil
	}
	return doc.EnvFiles
}

func hostRequiredEnv(doc *HostDocument) []string {
	if doc == nil {
		return nil
	}
	return doc.RequiredEnv
}

func hostEnvDebounce(doc *HostDocument) string {
	if doc == nil {
		return ""
	}
	return doc.EnvDebounce
}

func hostEnvDebounceMax(doc *HostDocument) string {
	if doc == nil {
		return ""
	}
	return doc.EnvDebounceMax
}

func tenantEnvFiles(ok bool, t TenantSpec) []string {
	if !ok {
		return nil
	}
	return t.EnvFiles
}

func tenantRequiredEnv(ok bool, t TenantSpec) []string {
	if !ok {
		return nil
	}
	return t.RequiredEnv
}

func tenantEnvDebounce(ok bool, t TenantSpec) string {
	if !ok {
		return ""
	}
	return t.EnvDebounce
}

func tenantEnvDebounceMax(ok bool, t TenantSpec) string {
	if !ok {
		return ""
	}
	return t.EnvDebounceMax
}

func (r *Reconciler) resolveAppSecret(spec AppSpec, method string) (string, error) {
	switch method {
	case repoauth.MethodDeployKey, repoauth.MethodToken:
		if path := strings.TrimSpace(spec.DeployKeyFile); path != "" {
			data, err := os.ReadFile(path)
			if err != nil {
				return "", fmt.Errorf("read secret file: %w", err)
			}
			if method == repoauth.MethodDeployKey {
				return repoauth.NormalizeDeployKey(string(data)), nil
			}
			return strings.TrimSpace(string(data)), nil
		}
		if method == repoauth.MethodToken {
			// Empty secret -> ResolveGitToken("") reads TIDE_GIT_TOKEN on each use.
			if t := repoauth.ResolveGitToken(""); t == "" {
				return "", fmt.Errorf("TIDE_GIT_TOKEN is empty")
			}
			return "", nil
		}
		return "", fmt.Errorf("deploy_key_file is required for deploy_key auth")
	default:
		return "", nil
	}
}
