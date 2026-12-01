package metrics

import (
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

// ContainerMetric is one managed container's inspect-derived snapshot for
// the container-level metrics. Restarts is the absolute Docker RestartCount
// of the container, so a Tide restart does not reset the series and rate()
// keeps working; a container recreate starts a new count, which rate()
// treats as a counter reset.
type ContainerMetric struct {
	Tenant    string
	App       string
	Service   string
	Container string
	State     string
	Restarts  int
	OOMKilled bool
}

var containerSnapshots = struct {
	sync.Mutex
	items []ContainerMetric
}{}

// SetContainerMetrics replaces the container metrics snapshot. Callers pass
// the full set of currently managed containers each observe cycle, so series
// of vanished containers disappear and every container yields exactly one
// row.
func SetContainerMetrics(items []ContainerMetric) {
	containerSnapshots.Lock()
	containerSnapshots.items = append([]ContainerMetric(nil), items...)
	containerSnapshots.Unlock()
}

type containersCollector struct {
	restartsDesc *prometheus.Desc
	oomDesc      *prometheus.Desc
	stateDesc    *prometheus.Desc
}

func newContainersCollector() *containersCollector {
	labels := []string{"tenant", "app", "service", "container"}
	return &containersCollector{
		restartsDesc: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "container_restarts_total"),
			"Absolute Docker RestartCount of the container.",
			labels,
			nil,
		),
		oomDesc: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "container_oom_killed"),
			"Whether the container's last stop or restart was an OOM kill (1=yes, 0=no).",
			labels,
			nil,
		),
		stateDesc: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "container_state"),
			"Current container state (running, restarting, exited, dead, ...); exactly one state row per container carries 1.",
			append(append([]string{}, labels...), "state"),
			nil,
		),
	}
}

func (c *containersCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.restartsDesc
	ch <- c.oomDesc
	ch <- c.stateDesc
}

func (c *containersCollector) Collect(ch chan<- prometheus.Metric) {
	containerSnapshots.Lock()
	items := append([]ContainerMetric(nil), containerSnapshots.items...)
	containerSnapshots.Unlock()

	for _, it := range items {
		tenant := strings.TrimSpace(it.Tenant)
		if tenant == "" {
			tenant = "_"
		}
		labels := []string{tenant, it.App, it.Service, it.Container}
		ch <- prometheus.MustNewConstMetric(c.restartsDesc, prometheus.CounterValue, float64(it.Restarts), labels...)
		oom := 0.0
		if it.OOMKilled {
			oom = 1
		}
		ch <- prometheus.MustNewConstMetric(c.oomDesc, prometheus.GaugeValue, oom, labels...)
		state := strings.ToLower(strings.TrimSpace(it.State))
		if state == "" {
			state = "unknown"
		}
		ch <- prometheus.MustNewConstMetric(c.stateDesc, prometheus.GaugeValue, 1, tenant, it.App, it.Service, it.Container, state)
	}
}
