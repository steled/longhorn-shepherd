# longhorn-shepherd
Kubernetes operator that keeps Longhorn replicas evenly spread across nodes

When a node is gone for longer than Longhorn's `replica-replenishment-wait-interval`, its replicas
are rebuilt on the remaining nodes. After it returns it stays empty: `replica-auto-balance` works
per volume, not across the cluster. longhorn-shepherd looks at the whole cluster.

> [!NOTE]
> The current version only **observes**. It reports the distribution and the next move it would make,
> and has no permission to change any Longhorn object.

## Install

```bash
helm install longhorn-shepherd oci://ghcr.io/steled/charts/longhorn-shepherd --version 0.2.0 \
  --namespace longhorn-shepherd --create-namespace
```

This also creates the policy below. See the [chart](helm/longhorn-shepherd/README.md) for its values.

## ReplicaBalancePolicy

A cluster-scoped resource; the only allowed name is `default`.

```yaml
apiVersion: shepherd.steled.github.io/v1alpha1
kind: ReplicaBalancePolicy
metadata:
  name: default
spec:
  dryRun: true              # only true is supported so far
  stabilizationWindow: 30m  # all nodes Ready and schedulable for this long
  maxSkew: 1                # tolerated difference in replica count between nodes
  maxConcurrentMoves: 1     # only 1 is supported so far
```

`status.nodes` holds the replica count per node and `status.plannedMove` the next move, which is also
reported as an Event. The reason of the `MovePlanned` condition says why nothing is planned:

| Reason | Meaning |
|--------|---------|
| `Balanced` | the difference between nodes is within `maxSkew` |
| `NodeNotReady` | a node is not Ready, cordoned or not schedulable |
| `Stabilizing` | all nodes are fine, but not yet for `stabilizationWindow` |
| `RebuildInProgress` | a replica is being rebuilt |
| `VolumeNotHealthy` | a volume that is not detached is not `healthy` |
| `MoveInProgress` | a volume is marked as being moved by the operator |
| `NoCandidate` | unbalanced, but no volume can be moved |
| `TargetDiskNotSchedulable` | unbalanced, but no least loaded node has a schedulable disk |

A move takes a volume with two replicas from a most loaded node to a least loaded node. Detached
volumes and their replicas are ignored.

## Metrics

The chart serves Prometheus metrics on port 8080 (`metrics.enabled`, on by default) over plain HTTP
without authentication. Besides the controller-runtime metrics there are:

| Metric | Meaning |
|--------|---------|
| `longhorn_shepherd_node_replicas{node}` | replicas of attached volumes running on the node |
| `longhorn_shepherd_replica_skew` | difference between the most and the least loaded node |
| `longhorn_shepherd_plan_reason{reason}` | 1 for the current reason (see above, or `MovePlanned`), 0 for all others |

With the VictoriaMetrics operator, `metrics.vmServiceScrape.enabled` creates the scrape config and
`metrics.vmRule.enabled` an alert that fires while the skew stays above `policy.maxSkew`.

## Requirements and limitations

- Developed against Longhorn v1.13.0.
- Longhorn's `disable-scheduling-on-cordoned-node` has to be `true` (the default). Kubernetes does
  not record when a node was uncordoned, so the stabilization window relies on Longhorn's node
  condition.
- Re-enabling `allowScheduling` on a Longhorn node does not restart the stabilization window.
- Longhorn chooses where a new replica is built. The planned target is certain only with three nodes.
- Only the target of a move needs a disk that Longhorn reports as schedulable, so that replicas can
  be moved away from a full node.
- The size of a volume is not compared with the free space on the target. Node and disk selectors and
  data locality are not taken into account.

## Development

Requires Go 1.26.7 or newer. The tests use envtest and need no cluster.

```bash
make test
make lint
```

To try it against a cluster, install the CRD (`make install`), apply
`config/samples/shepherd_v1alpha1_replicabalancepolicy.yaml` and run the operator with your current
kubeconfig (`make run`).

Longhorn is expected in the namespace `longhorn`. With the chart, set `longhornNamespace`. With
`config/`, change `LONGHORN_NAMESPACE` in
`config/manager/manager.yaml`: the operator is started with it, and `config/default` puts the Role
for Longhorn's objects there. When running locally, pass `--longhorn-namespace`.

`make manifests generate` also copies the CRD and the RBAC rules into the chart, so run it after
changing the API or a `+kubebuilder:rbac` marker.

## CI/CD

| Workflow | What it does |
|----------|--------------|
| Test | lint, tests, chart lint and an image build on pull requests and `main` |
| Commitlint | checks that commits follow [Conventional Commits](https://www.conventionalcommits.org/) |
| Auto Release | tags a new version when code, image or chart change on `main` (not for documentation, tests or workflows alone); `feat` raises the minor version, `!` the major, anything else the patch |
| Release | pushes image and chart to GHCR and creates the GitHub release |
| Renovate | weekly dependency updates |
| Renovate Manifests | adds regenerated files to Renovate's pull requests |

## License

[Apache License 2.0](LICENSE)
