package controller

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/steled/longhorn-shepherd/internal/balance"
)

var _ = Describe("metrics", func() {
	It("exposes the last plan", func() {
		collector := &planCollector{}
		Expect(testutil.CollectAndCount(collector)).To(BeZero())

		collector.set(&balance.Result{
			Reason: balance.ReasonMovePlanned,
			Counts: []balance.NodeCount{{Node: "node-1", Replicas: 3}, {Node: "node-2"}},
		})
		Expect(testutil.CollectAndCompare(collector, strings.NewReader(`
# HELP longhorn_shepherd_node_replicas Replicas of attached volumes running on a node.
# TYPE longhorn_shepherd_node_replicas gauge
longhorn_shepherd_node_replicas{node="node-1"} 3
longhorn_shepherd_node_replicas{node="node-2"} 0
# HELP longhorn_shepherd_replica_skew Difference in replica count between the most and the least loaded node.
# TYPE longhorn_shepherd_replica_skew gauge
longhorn_shepherd_replica_skew 3
`), "longhorn_shepherd_node_replicas", "longhorn_shepherd_replica_skew")).To(Succeed())
		Expect(testutil.CollectAndCount(collector, "longhorn_shepherd_plan_reason")).To(Equal(len(balance.Reasons)))

		Expect(testutil.CollectAndCount(collector, "longhorn_shepherd_move_in_progress")).To(BeZero())
		collector.set(&balance.Result{Reason: balance.ReasonMoveInProgress, Moving: "vol-a"})
		Expect(testutil.CollectAndCompare(collector, strings.NewReader(`
# HELP longhorn_shepherd_move_in_progress 1 while a replica of the volume is being moved.
# TYPE longhorn_shepherd_move_in_progress gauge
longhorn_shepherd_move_in_progress{volume="vol-a"} 1
`), "longhorn_shepherd_move_in_progress")).To(Succeed())

		// No Longhorn nodes: no counts and no skew, but the reason is still reported.
		collector.set(&balance.Result{Reason: balance.ReasonNodeNotReady})
		Expect(testutil.CollectAndCount(collector, "longhorn_shepherd_node_replicas", "longhorn_shepherd_replica_skew")).To(BeZero())
		Expect(testutil.CollectAndCount(collector, "longhorn_shepherd_plan_reason")).To(Equal(len(balance.Reasons)))
	})
})
