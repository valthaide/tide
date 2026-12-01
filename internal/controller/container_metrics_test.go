package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/valthaide/tide/internal/compose"
	"github.com/valthaide/tide/internal/metrics"
)

type containerObsRuntime struct {
	obs []compose.ContainerObservation
}

func (f *containerObsRuntime) Apply(context.Context, string, string, map[string]string, string, string, string, string, string, []byte, func(string)) (string, error) {
	return "", nil
}

func (f *containerObsRuntime) SnapshotProjects(context.Context) (map[string]compose.ProjectRuntimeState, error) {
	return nil, nil
}

func (f *containerObsRuntime) ContainerObservations() []compose.ContainerObservation {
	return f.obs
}

type emptyAppLister struct{}

func (emptyAppLister) ListAppSnapshots() []metrics.AppSnapshot { return nil }

func TestPublishContainerMetrics(t *testing.T) {
	app := &App{ID: "crm-app", Name: "crm", Tenant: "tenant-a"}
	project := app.ComposeProject()

	r := &Reconciler{Executor: &containerObsRuntime{obs: []compose.ContainerObservation{
		{Project: project, Service: "php", Container: "crm-php-1", State: "running", RestartCount: 3},
		{Project: project, Service: "db", Container: "crm-db-1", State: "restarting", RestartCount: 11, OOMKilled: true},
		{Project: "foreign-project", Service: "web", Container: "other-web-1", State: "running"},
	}}}

	reg := prometheus.NewRegistry()
	if err := metrics.Register(reg, emptyAppLister{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { metrics.SetContainerMetrics(nil) })

	r.publishContainerMetrics([]*App{app})

	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var dump strings.Builder
	for _, fam := range families {
		if !strings.HasPrefix(fam.GetName(), "tide_container_") {
			continue
		}
		for _, m := range fam.GetMetric() {
			dump.WriteString(fam.GetName())
			for _, lp := range m.GetLabel() {
				dump.WriteString(" " + lp.GetName() + "=" + lp.GetValue())
			}
			dump.WriteString("\n")
		}
	}
	out := dump.String()
	for _, want := range []string{
		"container=crm-php-1", "container=crm-db-1",
		"tenant=tenant-a", "app=crm", "service=php", "state=restarting",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "foreign-project") || strings.Contains(out, "other-web-1") {
		t.Fatalf("containers of unmanaged projects must not be exported:\n%s", out)
	}

	// Without the optional executor capability nothing is published.
	metrics.SetContainerMetrics(nil)
	r2 := &Reconciler{Executor: &fakeRuntime{}}
	r2.publishContainerMetrics([]*App{app})
	families, err = reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, fam := range families {
		if strings.HasPrefix(fam.GetName(), "tide_container_") && len(fam.GetMetric()) > 0 {
			t.Fatalf("no executor observations must yield no rows, got %s", fam.GetName())
		}
	}
}
