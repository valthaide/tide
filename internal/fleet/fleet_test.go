package fleet

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/valthaide/tide/internal/api"
	"github.com/valthaide/tide/internal/deploypolicy"
)

func TestParseHostDocument(t *testing.T) {
	doc, err := ParseHostDocument([]byte(`
host: mon.example
apps:
  - name: monitoring
    repo_url: https://git.example/org/monitoring.git
    repo_auth_method: token
    poll_interval: 60s
`))
	if err != nil {
		t.Fatal(err)
	}
	if doc.Host != "mon.example" || len(doc.Apps) != 1 {
		t.Fatalf("unexpected doc: %+v", doc)
	}
	if doc.Apps[0].ComposePath != "docker-compose.yml" {
		t.Fatalf("default compose_path: %q", doc.Apps[0].ComposePath)
	}
}

func TestFindHostFile(t *testing.T) {
	root := t.TempDir()
	hosts := filepath.Join(root, "hosts")
	if err := os.MkdirAll(hosts, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(hosts, "mon.yaml")
	if err := os.WriteFile(path, []byte("host: mon\napps: []\n"), 0644); err != nil {
		t.Fatal(err)
	}
	got, err := FindHostFile(root, "mon")
	if err != nil {
		t.Fatal(err)
	}
	if got != path {
		t.Fatalf("got %s want %s", got, path)
	}
}

func TestParseRevision(t *testing.T) {
	doc, err := ParseHostDocument([]byte(`
host: club.example
apps:
  - name: hello
    repo_url: https://git.example/org/hello.git
    revision: v1.2.3
`))
	if err != nil {
		t.Fatal(err)
	}
	if doc.Apps[0].Revision != "v1.2.3" || doc.Apps[0].Branch != "main" {
		t.Fatalf("%+v", doc.Apps[0])
	}
	if doc.Apps[0].PollInterval != "30s" {
		t.Fatalf("poll %s", doc.Apps[0].PollInterval)
	}
}

func TestParsePruneAndHealthTimeout(t *testing.T) {
	doc, err := ParseHostDocument([]byte(`
host: club.example
apps:
  - name: web
    repo_url: https://git.example/org/web.git
    prune_volumes: true
    health_timeout: 45s
`))
	if err != nil {
		t.Fatal(err)
	}
	if !doc.Apps[0].PruneVolumes || doc.Apps[0].HealthTimeout != "45s" {
		t.Fatalf("%+v", doc.Apps[0])
	}
	app := &api.App{DeployPolicyJSON: policyJSONFromSpec(doc.Apps[0], doc)}
	if d := app.HealthTimeoutDuration(); d.String() != "45s" {
		t.Fatalf("timeout %s", d)
	}
	if (&api.App{}).HealthTimeoutDuration() != api.DefaultHealthTimeout {
		t.Fatal("default health timeout")
	}
}

func TestParseProjectAdoptsExistingStack(t *testing.T) {
	doc, err := ParseHostDocument([]byte(`
host: dev.example
apps:
  - name: crm
    repo_url: https://git.example/org/crm.git
    project: crm-backend
`))
	if err != nil {
		t.Fatal(err)
	}
	if doc.Apps[0].Project != "crm-backend" {
		t.Fatalf("project %q", doc.Apps[0].Project)
	}
	app := &api.App{ID: "11111111-2222-3333-4444-555555555555", DeployPolicyJSON: policyJSONFromSpec(doc.Apps[0], doc)}
	if app.ComposeProject() != "crm-backend" {
		t.Fatalf("compose project %s", app.ComposeProject())
	}
	bare := &api.App{ID: "app-1"}
	if bare.ComposeProject() != "app-1" {
		t.Fatalf("default project %s", bare.ComposeProject())
	}
}

func TestParseVarsAndBuild(t *testing.T) {
	doc, err := ParseHostDocument([]byte(`
host: club.example
build: forbidden
apps:
  - name: php
    repo_url: https://git.example/org/php.git
    vars:
      APP_TAG: "1.2.3"
    build: allowed
`))
	if err != nil {
		t.Fatal(err)
	}
	if doc.Build != "forbidden" || doc.Apps[0].Build != "allowed" || doc.Apps[0].Vars["APP_TAG"] != "1.2.3" {
		t.Fatalf("%+v", doc)
	}
	raw := policyJSONFromSpec(doc.Apps[0], doc)
	policy := deploypolicy.Decode(raw)
	if policy.Build != "allowed" || policy.Vars["APP_TAG"] != "1.2.3" {
		t.Fatalf("policy %+v", policy)
	}
	inherited := policyJSONFromSpec(AppSpec{Name: "php"}, &HostDocument{Build: "forbidden"})
	if deploypolicy.Decode(inherited).EffectiveBuild() != "forbidden" {
		t.Fatalf("inherited: %s", inherited)
	}
}

func TestVarsChangeMarksPending(t *testing.T) {
	app := &api.App{
		ID: "web", Name: "web", RepoURL: "https://git.example/web.git",
		Branch: "main", ComposePath: "docker-compose.yml", RepoAuthMethod: "public", Status: "synced",
		DeployPolicyJSON: deploypolicy.Encode(deploypolicy.Policy{Vars: map[string]string{"APP_TAG": "1"}}),
	}
	apps := &fakeApps{list: []*api.App{app}}
	r := &Reconciler{Apps: apps, Cleaner: &fakeCleaner{}}
	spec := AppSpec{
		Name: "web", RepoURL: app.RepoURL, Branch: "main", ComposePath: "docker-compose.yml",
		Vars: map[string]string{"APP_TAG": "2"},
	}
	if err := r.applyDesired(context.Background(), &HostDocument{Apps: []AppSpec{spec}}); err != nil {
		t.Fatal(err)
	}
	if app.Status != "pending" {
		t.Fatalf("status %s, want pending", app.Status)
	}
	app.Status = "synced"
	if err := r.applyDesired(context.Background(), &HostDocument{Apps: []AppSpec{spec}}); err != nil {
		t.Fatal(err)
	}
	if app.Status != "synced" {
		t.Fatalf("unchanged vars set status %s", app.Status)
	}
}

func TestMissingHostLogQuietsAfterThreshold(t *testing.T) {
	for streak := 1; streak <= 5; streak++ {
		level, announce := missingHostLog(streak, 3)
		if streak == 3 {
			if level != slog.LevelWarn || !announce {
				t.Fatalf("cycle 3: level=%v announce=%v", level, announce)
			}
			continue
		}
		if level != slog.LevelDebug || announce {
			t.Fatalf("cycle %d: level=%v announce=%v", streak, level, announce)
		}
	}
}

func TestIsHostFileMissing(t *testing.T) {
	_, err := FindHostFile(t.TempDir(), "club.example")
	if !IsHostFileMissing(err) {
		t.Fatalf("missing file: %v", err)
	}
	if IsHostFileMissing(nil) {
		t.Fatal("nil is not missing")
	}
}

type fakeApps struct {
	list         []*api.App
	suspendCalls []bool
	deleted      []string
}

func (f *fakeApps) List() []*api.App { return f.list }
func (f *fakeApps) FindByName(name string) *api.App {
	for _, app := range f.list {
		if app != nil && app.Name == name {
			return app
		}
	}
	return nil
}
func (f *fakeApps) AddWithDeployKeyAndEnvs(app *api.App, _ string, _ map[string]string) error {
	f.list = append(f.list, app)
	return nil
}
func (f *fakeApps) UpdateApp(string, string, string, string, string, map[string]string) error {
	return nil
}
func (f *fakeApps) UpdateDeployPolicy(id, policyJSON string) error {
	if app := f.byID(id); app != nil {
		app.DeployPolicyJSON = policyJSON
		app.ApplyPolicy()
	}
	return nil
}
func (f *fakeApps) UpdateRepoSecret(string, string) error { return nil }
func (f *fakeApps) ClearRepoSecret(string) error          { return nil }
func (f *fakeApps) GetRepoSecret(string) ([]byte, error)  { return nil, nil }
func (f *fakeApps) SetRevision(id, revision string) error {
	if app := f.byID(id); app != nil {
		app.Revision = revision
	}
	return nil
}
func (f *fakeApps) MarkPending(id string) error {
	if app := f.byID(id); app != nil {
		app.Status = "pending"
	}
	return nil
}
func (f *fakeApps) MarkFailed(id, code, stage, message string) error {
	if app := f.byID(id); app != nil {
		app.Status = "failed"
		app.LastSyncErrorCode = code
		app.LastSyncErrorStage = stage
		app.LastSyncError = message
	}
	return nil
}
func (f *fakeApps) SetSuspended(id string, suspended bool) error {
	f.suspendCalls = append(f.suspendCalls, suspended)
	if app := f.byID(id); app != nil {
		app.FleetSuspended = suspended
		app.Suspended = app.FleetSuspended || app.OperatorSuspended
	}
	return nil
}
func (f *fakeApps) Delete(id string) error {
	f.deleted = append(f.deleted, id)
	return nil
}
func (f *fakeApps) byID(id string) *api.App {
	for _, app := range f.list {
		if app != nil && app.ID == id {
			return app
		}
	}
	return nil
}

type fakeCleaner struct {
	ids   []string
	prune []bool
}

func (f *fakeCleaner) Destroy(_ context.Context, appID, _ string, _ map[string]string, pruneVolumes bool) (string, error) {
	f.ids = append(f.ids, appID)
	f.prune = append(f.prune, pruneVolumes)
	return "", nil
}

func TestRemoveAppPrunesImagesNotVolumesUnlessFlag(t *testing.T) {
	gone := &api.App{
		ID: "gone", Name: "gone", RepoURL: "https://git.example/gone.git",
		ComposePath:      "docker-compose.yml",
		DeployPolicyJSON: deploypolicy.Encode(deploypolicy.Policy{PruneVolumes: false}),
	}
	keep := &api.App{
		ID: "keep", Name: "keep", RepoURL: "https://git.example/keep.git",
		Branch: "main", ComposePath: "docker-compose.yml", RepoAuthMethod: "public",
	}
	apps := &fakeApps{list: []*api.App{gone, keep}}
	cleaner := &fakeCleaner{}
	r := &Reconciler{Apps: apps, Cleaner: cleaner}
	doc := &HostDocument{Host: "club", Apps: []AppSpec{{
		Name: "keep", RepoURL: "https://git.example/keep.git", Branch: "main", ComposePath: "docker-compose.yml",
	}}}
	if err := r.applyDesired(context.Background(), doc); err != nil {
		t.Fatal(err)
	}
	if len(cleaner.ids) != 1 || cleaner.ids[0] != "gone" || cleaner.prune[0] {
		t.Fatalf("destroy ids=%v prune=%v", cleaner.ids, cleaner.prune)
	}
	if len(apps.deleted) != 1 || apps.deleted[0] != "gone" {
		t.Fatalf("deleted %v", apps.deleted)
	}

	gone.DeployPolicyJSON = deploypolicy.Encode(deploypolicy.Policy{PruneVolumes: true})
	apps.list = []*api.App{gone, keep}
	apps.deleted = nil
	cleaner.ids, cleaner.prune = nil, nil
	if err := r.applyDesired(context.Background(), doc); err != nil {
		t.Fatal(err)
	}
	if len(cleaner.prune) != 1 || !cleaner.prune[0] {
		t.Fatalf("prune volumes: %v", cleaner.prune)
	}
}

func TestFleetReconcileDoesNotClearOperatorSuspend(t *testing.T) {
	app := &api.App{
		ID: "web", Name: "web", RepoURL: "https://git.example/web.git",
		Branch: "main", ComposePath: "docker-compose.yml", RepoAuthMethod: "public",
		OperatorSuspended: true, Suspended: true,
	}
	apps := &fakeApps{list: []*api.App{app}}
	r := &Reconciler{Apps: apps, Cleaner: &fakeCleaner{}}
	doc := &HostDocument{Apps: []AppSpec{{
		Name: "web", RepoURL: "https://git.example/web.git", Branch: "main",
		ComposePath: "docker-compose.yml", Suspended: false,
	}}}
	if err := r.applyDesired(context.Background(), doc); err != nil {
		t.Fatal(err)
	}
	if len(apps.suspendCalls) != 0 {
		t.Fatalf("fleet wrote suspend flag: %v", apps.suspendCalls)
	}
	if !app.OperatorSuspended {
		t.Fatal("operator pause cleared")
	}
}

type fakeRepoMigrator struct {
	calls []api.RepoMigrationRequest
	err   error
	apps  *fakeApps
}

func (m *fakeRepoMigrator) MigrateRepoFromFleet(_ context.Context, existing *api.App, req api.RepoMigrationRequest, nextPolicyJSON string) error {
	m.calls = append(m.calls, req)
	if m.err != nil {
		return m.err
	}
	existing.RepoURL = req.RepoURL
	existing.Branch = req.Branch
	existing.ComposePath = req.ComposePath
	existing.Revision = req.Revision
	existing.DeployPolicyJSON = nextPolicyJSON
	existing.ApplyPolicy()
	return nil
}

func TestFleetSourceChangesRouteThroughMigratorAndKeepOldSourceOnError(t *testing.T) {
	app := &api.App{
		ID:             "tenko-dev1",
		Name:           "tenko-dev1",
		RepoURL:        "https://git.example/tenko/monorepo.git",
		Branch:         "main",
		ComposePath:    "tenants/dev1/docker-compose.yml",
		RepoAuthMethod: "public",
		Status:         "synced",
	}
	apps := &fakeApps{list: []*api.App{app}}
	cleaner := &fakeCleaner{}
	mig := &fakeRepoMigrator{apps: apps}
	r := &Reconciler{Apps: apps, Cleaner: cleaner, RepoMigrator: mig}

	// 1. Changing branch or compose_path in fleet routes through RepoMigrator (NOT UpdateApp + blind redeploy, NOT Cleaner.Destroy).
	docBranch := &HostDocument{Apps: []AppSpec{{
		Name:        "tenko-dev1",
		RepoURL:     "https://git.example/tenko/monorepo.git",
		Branch:      "release",
		ComposePath: "tenants/dev1/docker-compose.yml",
	}}}
	if err := r.applyDesired(context.Background(), docBranch); err != nil {
		t.Fatalf("branch migration failed: %v", err)
	}
	if len(mig.calls) != 1 || mig.calls[0].Branch != "release" || mig.calls[0].Reason != "fleet branch updated" {
		t.Fatalf("expected fleet branch change to invoke RepoMigrator, got %+v", mig.calls)
	}
	if len(cleaner.ids) != 0 {
		t.Fatalf("Cleaner.Destroy must never be called during source migration: %v", cleaner.ids)
	}

	// 2. Changing compose_path also routes through RepoMigrator.
	docPath := &HostDocument{Apps: []AppSpec{{
		Name:        "tenko-dev1",
		RepoURL:     "https://git.example/tenko/monorepo.git",
		Branch:      "release",
		ComposePath: "compose.prod.yml",
	}}}
	if err := r.applyDesired(context.Background(), docPath); err != nil {
		t.Fatalf("compose_path migration failed: %v", err)
	}
	if len(mig.calls) != 2 || mig.calls[1].ComposePath != "compose.prod.yml" || mig.calls[1].Reason != "fleet compose_path updated" {
		t.Fatalf("expected fleet compose_path change to invoke RepoMigrator, got %+v", mig.calls)
	}

	// 3. Failed migration to a new repo_url leaves old source intact and never calls Cleaner.Destroy.
	// Per-registration isolation: the host cycle still succeeds so sibling apps can apply.
	mig.err = os.ErrNotExist
	docBrokenRepo := &HostDocument{Apps: []AppSpec{{
		Name:        "tenko-dev1",
		RepoURL:     "https://git.example/tenko/dev1-dedicated.git",
		Branch:      "main",
		ComposePath: "docker-compose.yml",
	}}}
	if err := r.applyDesired(context.Background(), docBrokenRepo); err != nil {
		t.Fatalf("per-registration failure must not fail the host cycle: %v", err)
	}
	if app.RepoURL != "https://git.example/tenko/monorepo.git" || app.Branch != "release" || app.ComposePath != "compose.prod.yml" {
		t.Fatalf("failed fleet migration mutated existing source: %+v", app)
	}
	if app.Status != "failed" || app.LastSyncErrorCode == "" {
		t.Fatalf("expected registration marked failed, got status=%s code=%s", app.Status, app.LastSyncErrorCode)
	}
	if len(cleaner.ids) != 0 {
		t.Fatalf("Cleaner.Destroy called on failed migration: %v", cleaner.ids)
	}
}

func TestApplyDesiredIsolatesRegistrationFailures(t *testing.T) {
	good := &api.App{
		ID: "good", Name: "good", RepoURL: "https://git.example/good.git",
		Branch: "main", ComposePath: "docker-compose.yml", RepoAuthMethod: "public", Status: "synced",
	}
	bad := &api.App{
		ID: "bad", Name: "bad", RepoURL: "https://git.example/bad.git",
		Branch: "main", ComposePath: "docker-compose.yml", RepoAuthMethod: "public", Status: "synced",
		DeployPolicyJSON: deploypolicy.Encode(deploypolicy.Policy{Vars: map[string]string{"TAG": "1"}}),
	}
	apps := &fakeApps{list: []*api.App{good, bad}}
	mig := &fakeRepoMigrator{err: os.ErrNotExist, apps: apps}
	r := &Reconciler{Apps: apps, Cleaner: &fakeCleaner{}, RepoMigrator: mig}
	doc := &HostDocument{Apps: []AppSpec{
		{Name: "good", RepoURL: good.RepoURL, Branch: "main", ComposePath: "docker-compose.yml", Vars: map[string]string{"TAG": "2"}},
		{Name: "bad", RepoURL: "https://git.example/bad-new.git", Branch: "main", ComposePath: "docker-compose.yml"},
	}}
	if err := r.applyDesired(context.Background(), doc); err != nil {
		t.Fatalf("host cycle must continue: %v", err)
	}
	if good.Status != "pending" {
		t.Fatalf("good app should still receive vars update, status=%s", good.Status)
	}
	if bad.RepoURL != "https://git.example/bad.git" {
		t.Fatalf("bad app source changed despite failed migration: %s", bad.RepoURL)
	}
	if bad.Status != "failed" {
		t.Fatalf("bad app status=%s", bad.Status)
	}
}

func TestPolicyJSONFromSpecRollout(t *testing.T) {
	doc := &HostDocument{
		Rollout: &RolloutSpec{Strategy: "canary", CanaryApps: []string{"a"}},
		Apps: []AppSpec{
			{Name: "a", RepoURL: "https://example.test/a.git"},
			{Name: "b", RepoURL: "https://example.test/b.git"},
		},
	}
	canary := deploypolicy.Decode(policyJSONFromSpec(doc.Apps[0], doc))
	if canary.Rollout != deploypolicy.RolloutCanary || !canary.RolloutCanary {
		t.Fatalf("canary app policy: %+v", canary)
	}
	rest := deploypolicy.Decode(policyJSONFromSpec(doc.Apps[1], doc))
	if rest.Rollout != deploypolicy.RolloutCanary || rest.RolloutCanary {
		t.Fatalf("non-canary app policy: %+v", rest)
	}
	noRollout := &HostDocument{Apps: doc.Apps}
	plain := deploypolicy.Decode(policyJSONFromSpec(noRollout.Apps[0], noRollout))
	if plain.Rollout != "" || plain.RolloutCanary {
		t.Fatalf("policy without rollout section: %+v", plain)
	}
}

func TestPolicyJSONFromSpecDefaultCanary(t *testing.T) {
	doc := &HostDocument{
		Apps: []AppSpec{
			{Name: "b-app", RepoURL: "https://example.test/b.git", Template: "backend"},
			{Name: "a-app", RepoURL: "https://example.test/a.git", Template: "backend"},
			{Name: "solo", RepoURL: "https://example.test/s.git", Template: "web"},
			{Name: "plain", RepoURL: "https://example.test/p.git"},
		},
	}
	first := deploypolicy.Decode(policyJSONFromSpec(doc.Apps[1], doc))
	if first.Rollout != deploypolicy.RolloutCanary || !first.RolloutCanary {
		t.Fatalf("first app by name should be the default canary: %+v", first)
	}
	second := deploypolicy.Decode(policyJSONFromSpec(doc.Apps[0], doc))
	if second.Rollout != deploypolicy.RolloutCanary || second.RolloutCanary {
		t.Fatalf("second app should wait behind the canary gate: %+v", second)
	}
	if second.RolloutSoakDuration() != deploypolicy.DefaultRolloutSoak {
		t.Fatalf("default soak: %v", second.RolloutSoakDuration())
	}
	solo := deploypolicy.Decode(policyJSONFromSpec(doc.Apps[2], doc))
	if solo.Rollout != "" {
		t.Fatalf("single-app template should not be gated: %+v", solo)
	}
	plain := deploypolicy.Decode(policyJSONFromSpec(doc.Apps[3], doc))
	if plain.Rollout != "" {
		t.Fatalf("app without template should not be gated: %+v", plain)
	}
}

func TestPolicyJSONFromSpecRolloutOptOut(t *testing.T) {
	doc := &HostDocument{
		Rollout: &RolloutSpec{Strategy: "all"},
		Apps: []AppSpec{
			{Name: "a", RepoURL: "https://example.test/a.git", Template: "backend"},
			{Name: "b", RepoURL: "https://example.test/b.git", Template: "backend"},
		},
	}
	for _, spec := range doc.Apps {
		p := deploypolicy.Decode(policyJSONFromSpec(spec, doc))
		if p.Rollout != "" || p.RolloutCanary {
			t.Fatalf("strategy all should opt out of the gate: %+v", p)
		}
	}
}

func TestPolicyJSONFromSpecCanaryAutoPickAndSoak(t *testing.T) {
	doc := &HostDocument{
		Rollout: &RolloutSpec{Strategy: "canary", Soak: "3m"},
		Apps: []AppSpec{
			{Name: "beta", RepoURL: "https://example.test/b.git", Template: "backend"},
			{Name: "alpha", RepoURL: "https://example.test/a.git", Template: "backend"},
		},
	}
	picked := deploypolicy.Decode(policyJSONFromSpec(doc.Apps[1], doc))
	if picked.Rollout != deploypolicy.RolloutCanary || !picked.RolloutCanary {
		t.Fatalf("alpha should be auto-picked as canary: %+v", picked)
	}
	waiting := deploypolicy.Decode(policyJSONFromSpec(doc.Apps[0], doc))
	if waiting.Rollout != deploypolicy.RolloutCanary || waiting.RolloutCanary {
		t.Fatalf("beta should wait: %+v", waiting)
	}
	if waiting.RolloutSoakDuration() != 3*time.Minute {
		t.Fatalf("soak: %v", waiting.RolloutSoakDuration())
	}
}
