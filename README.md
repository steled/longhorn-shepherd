# longhorn-shepherd
Kubernetes operator that keeps Longhorn replicas evenly spread across nodes

When a node is gone for longer than Longhorn's `replica-replenishment-wait-interval`, its replicas
are rebuilt on the remaining nodes. After it returns it stays empty: `replica-auto-balance` works
per volume, not across the cluster. longhorn-shepherd looks at the whole cluster.

> [!NOTE]
> By default the operator only **reports** the distribution and the next move it would make
> (`dryRun: true`). With `dryRun: false` it moves replicas. Its only write permissions on Longhorn
> objects are patching volumes and deleting replicas.

## Install

```bash
helm install longhorn-shepherd oci://ghcr.io/steled/charts/longhorn-shepherd --version 0.5.0 \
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
  dryRun: true              # false: move replicas
  stabilizationWindow: 30m  # nodes Ready and schedulable, and the imbalance present, for this long
  maxSkew: 1                # tolerated difference in replica count between nodes
  maxConcurrentMoves: 1     # only 1 is supported so far
```

`status.nodes` holds the replica count per node and `status.plannedMove` the next move, which is also
reported as an Event. The reason of the `MovePlanned` condition says why nothing is planned:

| Reason | Meaning |
|--------|---------|
| `Balanced` | the difference between nodes is within `maxSkew` |
| `NodeNotReady` | a node is not Ready, cordoned or not schedulable |
| `Stabilizing` | the nodes have not been fine, or the imbalance has not lasted, for `stabilizationWindow` |
| `RebuildInProgress` | a replica is being rebuilt |
| `VolumeNotHealthy` | a volume that is not detached is not `healthy` |
| `MoveInProgress` | a volume is marked as being moved; the message says what it is waiting for |
| `NoCandidate` | unbalanced, but no volume can be moved |
| `TargetDiskNotSchedulable` | unbalanced, but no least loaded node has a schedulable disk |
| `UnsafeLonghornSetting` | unbalanced, but a global Longhorn setting does not allow moving; the message names it |

A move takes a volume with two replicas from a most loaded node to a least loaded node. Detached
volumes and their replicas are ignored. A move starts only after the imbalance has lasted for
`stabilizationWindow`, so that restarting a workload does not start one. The operator keeps that time
in memory: after a restart it waits again.

## Moving replicas

With `dryRun: false` the operator moves one volume at a time:

1. It sets `numberOfReplicas` to 3 and marks the volume with the annotation
   `shepherd.steled.github.io/move-from`, in one write. Longhorn builds the third replica.
2. Once all three replicas are healthy, it sets `numberOfReplicas` back to 2.
3. It deletes the replica on the source node, only if two healthy replicas remain on other nodes.
4. It removes the annotation.

Each step follows from the objects, so a restarted operator continues where it was. Volumes without
the annotation that have three replicas are left alone.

- While a node is not Ready or not schedulable, or the volume is detached, the move waits.
- The move is aborted if Longhorn finds no place for the third replica, or if the new replica is
  lost after the volume is back at two replicas. The volume then has two replicas again, and the next
  attempt is made after `stabilizationWindow`.
- If building the third replica fails again and again, Longhorn keeps retrying and the move does not
  end; the `LonghornReplicaMoveStuck` alert reports it.
- If somebody else changes the replica count to anything but 2 or 3, the move is aborted and their
  count stays. A change to 2 lets the move continue.
- `status.plannedMove` is empty while a move runs; the condition's message says what it is doing.
- Setting `dryRun: true` pauses a running move. The volume may keep three replicas until it is set to
  `false` again. If a GitOps tool manages the policy, change the value there.

The moves are reported as Events `MoveStarted`, `ReplicaRemoved`, `MoveFinished` and `MoveAborted`.

## Metrics

The chart serves Prometheus metrics on port 8080 (`metrics.enabled`, on by default) over plain HTTP
without authentication; `metrics.networkPolicyFrom` limits who may reach them. Besides the controller-runtime metrics there are:

| Metric | Meaning |
|--------|---------|
| `longhorn_shepherd_node_replicas{node}` | replicas of attached volumes running on the node |
| `longhorn_shepherd_replica_skew` | difference between the most and the least loaded node |
| `longhorn_shepherd_move_in_progress{volume}` | 1 while a replica of the volume is being moved |
| `longhorn_shepherd_plan_reason{reason}` | 1 for the current reason (see above, or `MovePlanned`), 0 for all others |

With the VictoriaMetrics operator, `metrics.vmServiceScrape.enabled` creates the scrape config and
`metrics.vmRule.enabled` two alerts: `LonghornReplicasUnbalanced` while the skew stays above
`policy.maxSkew`, and `LonghornReplicaMoveStuck` when one move takes longer than
`metrics.vmRule.moveFor`.

## Requirements and limitations

- Developed against Longhorn v1.13.0.
- Moving requires Longhorn's global settings `replica-auto-balance` to be `disabled` and
  `replica-soft-anti-affinity` to be `false`. Otherwise nothing is moved and a running move waits,
  also for volumes that override the setting.
- Not moved are volumes with data locality, volumes that enable auto-balance or replica soft
  anti-affinity themselves, and volumes in an engine upgrade.
- Longhorn's `disable-scheduling-on-cordoned-node` has to be `true` (the default). Kubernetes does
  not record when a node was uncordoned, so the stabilization window relies on Longhorn's node
  condition.
- Re-enabling `allowScheduling` on a Longhorn node does not restart the stabilization window.
- Longhorn chooses where a new replica is built. The planned target is certain only with three nodes.
- Only the target of a move needs a disk that Longhorn reports as schedulable, so that replicas can
  be moved away from a full node.
- The size of a volume is not compared with the free space on the target, and node and disk selectors
  are not taken into account. If Longhorn then cannot place the replica, the move is aborted. After
  `stabilizationWindow` another volume is tried first; the operator keeps this in memory, so after a
  restart it may pick the same one again.

## Development

Requires Go 1.26.7 or newer. The tests use envtest and need no cluster.

```bash
make test
make lint
```

To try it against a cluster, install the CRD (`make install`), apply
`config/samples/shepherd_v1alpha1_replicabalancepolicy.yaml` and run the operator with your current
kubeconfig (`make run`).

Longhorn is expected in the namespace `longhorn`. With the chart, set `longhornNamespace`; when
running locally, pass `--longhorn-namespace`.

`make manifests generate` also copies the CRD and the RBAC rules into the chart, so run it after
changing the API or a `+kubebuilder:rbac` marker.

## CI/CD

| Workflow | What it does |
|----------|--------------|
| Test | lint, tests, chart lint and an image build on pull requests and `main` |
| Commitlint | checks that commits follow [Conventional Commits](https://www.conventionalcommits.org/) |
| Auto Release | runs the tests and then tags a new version when code, image or chart change on `main` (not for documentation, tests or workflows alone); `feat` raises the minor version, `!` the major, anything else the patch |
| Release | pushes image and chart to GHCR and creates the GitHub release |
| Renovate | weekly dependency updates |
| Renovate Manifests | adds regenerated files to Renovate's pull requests |

## License

[Apache License 2.0](LICENSE)
