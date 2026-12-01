package compose

import "testing"

func TestContainerObservationsCache(t *testing.T) {
	e := &ComposeExecutor{}
	e.noteContainerObservations("", []containerObs{
		{Project: "crm", Service: "php", Name: "crm-php-1", State: "running", RestartCount: 4, HasInspect: true},
		{Project: "crm", Service: "db", Name: "crm-db-1", State: "restarting", RestartCount: 9, OOMKilled: true, HasInspect: true},
		{Project: "crm", Service: "migrate", Name: "crm-migrate-run-x1", OneOff: true, State: "exited", HasInspect: true},
	})

	obs := e.ContainerObservations()
	if len(obs) != 2 {
		t.Fatalf("one-off containers must be skipped: %+v", obs)
	}
	byContainer := map[string]ContainerObservation{}
	for _, o := range obs {
		byContainer[o.Container] = o
	}
	php := byContainer["crm-php-1"]
	if php.Project != "crm" || php.Service != "php" || php.RestartCount != 4 || php.OOMKilled {
		t.Fatalf("php: %+v", php)
	}
	db := byContainer["crm-db-1"]
	if db.State != "restarting" || db.RestartCount != 9 || !db.OOMKilled {
		t.Fatalf("db: %+v", db)
	}

	// A per-project observe replaces only that project.
	e.noteContainerObservations("crm", []containerObs{
		{Project: "crm", Name: "crm-php-1", State: "running", RestartCount: 5, HasInspect: true},
	})
	obs = e.ContainerObservations()
	if len(obs) != 1 {
		t.Fatalf("project replace: %+v", obs)
	}
	if obs[0].RestartCount != 5 || obs[0].Service != "crm-php-1" {
		t.Fatalf("service falls back to container name: %+v", obs[0])
	}

	// An unfiltered observe replaces everything.
	e.noteContainerObservations("", []containerObs{
		{Project: "shop", Service: "web", Name: "shop-web-1", State: "running", HasInspect: true},
	})
	obs = e.ContainerObservations()
	if len(obs) != 1 || obs[0].Project != "shop" {
		t.Fatalf("unfiltered replace: %+v", obs)
	}
}

func TestContainerInspectParsesOOMKilled(t *testing.T) {
	raw := []byte(`[
	  {"Id":"deadbeef01","Image":"sha256:img1","RestartCount":7,
	   "State":{"Status":"restarting","Running":false,"OOMKilled":true,"ExitCode":137,"StartedAt":"2026-12-01T06:00:00Z"}}
	]`)
	obs := []containerObs{{ID: "deadbeef01", Project: "crm", Service: "php", PSStatus: "Restarting (137)"}}
	if err := applyContainerInspectJSON(obs, raw); err != nil {
		t.Fatal(err)
	}
	if !obs[0].OOMKilled || obs[0].RestartCount != 7 || obs[0].State != "restarting" {
		t.Fatalf("oom inspect: %+v", obs[0])
	}
}
