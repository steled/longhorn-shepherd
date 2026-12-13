package controller

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/steled/longhorn-shepherd/internal/balance"
)

var (
	nodeReplicasDesc = prometheus.NewDesc("longhorn_shepherd_node_replicas",
		"Replicas of attached volumes running on a node.", []string{"node"}, nil)
	skewDesc = prometheus.NewDesc("longhorn_shepherd_replica_skew",
		"Difference in replica count between the most and the least loaded node.", nil, nil)
	movingDesc = prometheus.NewDesc("longhorn_shepherd_move_in_progress",
		"1 while a replica of the volume is being moved.", []string{"volume"}, nil)
	reasonDesc = prometheus.NewDesc("longhorn_shepherd_plan_reason",
		"1 for the reason of the last plan, 0 for all others.", []string{"reason"}, nil)

	planMetrics = &planCollector{}

	maintenanceExpired = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "longhorn_shepherd_maintenance_expired",
		Help: "1 while a node stays cordoned longer than maintenance.maxDuration.",
	})
)

func setMaintenanceMetric(m balance.MaintenanceResult) {
	value := 0.0
	if m.Phase == balance.PhaseExpired {
		value = 1
	}
	maintenanceExpired.Set(value)
}

func init() {
	metrics.Registry.MustRegister(planMetrics, maintenanceExpired)
}

// planCollector exposes the last plan. It reports nothing until there is one,
// so a starting operator or a standby does not look balanced.
type planCollector struct {
	mu   sync.Mutex
	plan *balance.Result
}

func (c *planCollector) set(plan *balance.Result) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.plan = plan
}

// Describe implements prometheus.Collector.
func (c *planCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- nodeReplicasDesc
	ch <- skewDesc
	ch <- reasonDesc
	ch <- movingDesc
}

// Collect implements prometheus.Collector.
func (c *planCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.plan == nil {
		return
	}

	gauge := func(desc *prometheus.Desc, value int, labels ...string) {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, float64(value), labels...)
	}
	for _, n := range c.plan.Counts {
		gauge(nodeReplicasDesc, n.Replicas, n.Node)
	}
	if len(c.plan.Counts) > 0 {
		lowest, highest := c.plan.Counts[0].Replicas, c.plan.Counts[0].Replicas
		for _, n := range c.plan.Counts {
			lowest, highest = min(lowest, n.Replicas), max(highest, n.Replicas)
		}
		gauge(skewDesc, highest-lowest)
	}
	if c.plan.Moving != "" {
		gauge(movingDesc, 1, c.plan.Moving)
	}
	for _, reason := range balance.Reasons {
		value := 0
		if reason == c.plan.Reason {
			value = 1
		}
		gauge(reasonDesc, value, string(reason))
	}
}
