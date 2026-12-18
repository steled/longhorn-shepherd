# longhorn-shepherd

![Version: 0.8.1](https://img.shields.io/badge/Version-0.8.1-informational?style=flat-square) ![Type: application](https://img.shields.io/badge/Type-application-informational?style=flat-square) ![AppVersion: v0.8.1](https://img.shields.io/badge/AppVersion-v0.8.1-informational?style=flat-square)

Kubernetes operator that keeps Longhorn replicas evenly spread across nodes

**Homepage:** <https://github.com/steled/longhorn-shepherd>

## Maintainers

| Name | Email | URL |
| ---- | ------ | --- |
| steled |  | <https://github.com/steled> |

## Source Code

* <https://github.com/steled/longhorn-shepherd>

## Requirements

Kubernetes: `>=1.29.0-0`

## Install

```bash
helm install longhorn-shepherd oci://ghcr.io/steled/charts/longhorn-shepherd \
  --namespace longhorn-shepherd --create-namespace
```

Set `longhornNamespace` if Longhorn is not installed in `longhorn`.

By default the operator only reports what it would do. With `policy.dryRun=false` it moves replicas;
see the [project README](https://github.com/steled/longhorn-shepherd#moving-replicas) for how, and
for what Longhorn's settings have to be.

The CRD is in `crds/`: Helm installs it, but does not update it on `helm upgrade`. Apply it by hand
after an upgrade that changes it.

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| affinity | object | `{}` | Affinity rules for pod scheduling |
| fullnameOverride | string | `""` | Full name override for all resources |
| image.pullPolicy | string | `"IfNotPresent"` | Image pull policy |
| image.repository | string | `"ghcr.io/steled/longhorn-shepherd"` | Image repository |
| image.tag | string | `""` | Overrides the image tag whose default is the chart AppVersion |
| imagePullSecrets | list | `[]` | Image pull secrets for private registries (e.g. `[{name: my-pull-secret}]`) |
| longhornNamespace | string | `"longhorn"` | Namespace Longhorn is installed in. The operator reads Longhorn's objects there and gets a Role in that namespace only. |
| metrics.enabled | bool | `true` | Serve Prometheus metrics over plain HTTP on port 8080 and create a Service for it |
| metrics.networkPolicyFrom | list | `[]` | Who may reach the metrics port, as `from` of a NetworkPolicy, e.g. `[{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: monitoring}}}]`. Empty creates no NetworkPolicy. A mesh that tunnels traffic, such as Istio ambient, needs its own port allowed, which this does not do. |
| metrics.vmRule.enabled | bool | `false` | Create a VMRule that alerts on a lasting skew and on a stuck move (needs the VictoriaMetrics operator) |
| metrics.vmRule.for | string | `"2h"` | How long the skew must exceed `policy.maxSkew` before the alert fires |
| metrics.vmRule.moveFor | string | `"1h"` | How long one volume must be moving before the alert fires |
| metrics.vmServiceScrape.enabled | bool | `false` | Create a VMServiceScrape (needs the VictoriaMetrics operator) |
| nameOverride | string | `""` | Partial name override for all resources |
| nodeSelector | object | `{}` | Node selector for pod scheduling |
| podAnnotations | object | `{}` | Annotations to add to the pod |
| podLabels | object | `{}` | Labels to add to the pod |
| podSecurityContext | object | `{"runAsNonRoot":true,"seccompProfile":{"type":"RuntimeDefault"}}` | Pod-level security context |
| policy.dryRun | bool | `true` | Only report the next move. Set to `false` to let the operator move replicas |
| policy.enabled | bool | `true` | Create the ReplicaBalancePolicy `default` |
| policy.maintenance.enabled | bool | `false` | Let Longhorn wait longer while a node is cordoned (writes only with `dryRun: false`) |
| policy.maintenance.maxDuration | string | `"4h"` | How long after the cordon Longhorn's values are restored even if the node has not returned |
| policy.maintenance.replenishmentWaitInterval | string | `"1h"` | How long Longhorn waits for a lost replica before it builds a new one, while a node is cordoned |
| policy.maxSkew | int | `1` | Tolerated difference in replica count between nodes |
| policy.moveTimeout | string | `"4h"` | How long after its start a move is given up if the new replica is still not healthy, `0s` for no limit |
| policy.stabilizationWindow | string | `"30m"` | How long all nodes must have been Ready and schedulable, and how long the imbalance must have lasted |
| replicaCount | int | `1` | Number of pod replicas; only the elected leader is active |
| resources | object | `{"limits":{"cpu":"500m","memory":"128Mi"},"requests":{"cpu":"10m","memory":"64Mi"}}` | CPU/memory resource requests and limits |
| securityContext | object | `{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]},"readOnlyRootFilesystem":true}` | Container-level security context |
| serviceAccount.annotations | object | `{}` | Annotations to add to the service account |
| tolerations | list | `[]` | Tolerations for pod scheduling |
