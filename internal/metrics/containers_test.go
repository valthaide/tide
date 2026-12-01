package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func gatherContainerValues(t *testing.T, reg *prometheus.Registry) map[string]float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, fam := range families {
		for _, m := range fam.GetMetric() {
			key := fam.GetName()
			for _, lp := range m.GetLabel() {
				key += "|" + lp.GetName() + "=" + lp.GetValue()
			}
			if m.GetGauge() != nil {
				out[key] = m.GetGauge().GetValue()
			} else if m.GetCounter() != nil {
				out[key] = m.GetCounter().GetValue()
			}
		}
	}
	return out
}

func TestContainersCollector(t *testing.T) {
	reg := prometheus.NewRegistry()
	if err := reg.Register(newContainersCollector()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { SetContainerMetrics(nil) })

	SetContainerMetrics([]ContainerMetric{
		{Tenant: "t1", App: "backend", Service: "php", Container: "crm-php-1", State: "running", Restarts: 4},
		{Tenant: "", App: "backend", Service: "db", Container: "crm-db-1", State: "restarting", Restarts: 9, OOMKilled: true},
	})

	got := gatherContainerValues(t, reg)
	restartKey := func(container string) string {
		return "tide_container_restarts_total|app=backend|container=" + container
	}
	php := got[restartKey("crm-php-1")+"|service=php|tenant=t1"]
	if php != 4 {
		t.Fatalf("php restarts = %v, want 4 (keys: %v)", php, got)
	}
	if v := got[restartKey("crm-db-1")+"|service=db|tenant=_"]; v != 9 {
		t.Fatalf("db restarts = %v, want 9", v)
	}
	if v := got["tide_container_oom_killed|app=backend|container=crm-db-1|service=db|tenant=_"]; v != 1 {
		t.Fatalf("db oom = %v, want 1", v)
	}
	if v := got["tide_container_oom_killed|app=backend|container=crm-php-1|service=php|tenant=t1"]; v != 0 {
		t.Fatalf("php oom = %v, want 0", v)
	}
	if v := got["tide_container_state|app=backend|container=crm-php-1|service=php|state=running|tenant=t1"]; v != 1 {
		t.Fatalf("php state = %v, want 1", v)
	}
	if v := got["tide_container_state|app=backend|container=crm-db-1|service=db|state=restarting|tenant=_"]; v != 1 {
		t.Fatalf("db state = %v, want 1", v)
	}

	// Wholesale replacement drops series of vanished containers.
	SetContainerMetrics([]ContainerMetric{
		{Tenant: "t1", App: "backend", Service: "php", Container: "crm-php-1", State: "exited", Restarts: 5},
	})
	got = gatherContainerValues(t, reg)
	if _, ok := got[restartKey("crm-db-1")+"|service=db|tenant=_"]; ok {
		t.Fatal("vanished container must lose its series")
	}
	if v := got[restartKey("crm-php-1")+"|service=php|tenant=t1"]; v != 5 {
		t.Fatalf("php restarts after update = %v, want 5", v)
	}
	if v := got["tide_container_state|app=backend|container=crm-php-1|service=php|state=exited|tenant=t1"]; v != 1 {
		t.Fatalf("php state after update = %v, want exited=1", v)
	}
	if _, ok := got["tide_container_state|app=backend|container=crm-php-1|service=php|state=running|tenant=t1"]; ok {
		t.Fatal("old state row must disappear")
	}
}
