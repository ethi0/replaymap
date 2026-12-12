# replaymap Helm chart

[replaymap](https://github.com/ethi0/replaymap) is a live map of calls between services and stores, with seven days
of replayable history. The chart installs one instance: a StatefulSet with a volume for history, a ConfigMap with
the topology, a Service and, optionally, an Ingress, a `ServiceMonitor` and a `PrometheusRule`. It needs
Kubernetes 1.23 or newer and creates no RBAC: replaymap does not talk to the Kubernetes API.

## Install

Look at the map with made-up traffic first:

```bash
helm install replaymap oci://ghcr.io/ethi0/charts/replaymap -n monitoring --create-namespace --set demo=true
kubectl -n monitoring port-forward svc/replaymap 9120:9120      # http://localhost:9120
```

Then write your topology ([configuration reference](https://github.com/ethi0/replaymap/blob/master/docs/configuration.md))
and install with it:

```bash
helm upgrade --install replaymap oci://ghcr.io/ethi0/charts/replaymap -n monitoring --create-namespace \
  --set-file config=replaymap.yml
```

Check the file before installing: `docker run --rm -v "$PWD/replaymap.yml:/replaymap.yml:ro" ethi0/replaymap -config /replaymap.yml -check`.
A mistake in it is a startup error on the first install: the pod does not start and `kubectl logs` names the
line. A running replaymap keeps the previous config instead and says so in the log.

With a Prometheus in the cluster there may be no topology to write at all — see `prometheus` and `discover` in the
configuration reference.

What the cluster has to provide — headless Services for replica counts, reachable metrics ports — is described in
[docs/kubernetes.md](https://github.com/ethi0/replaymap/blob/master/docs/kubernetes.md).

## Values

| Value | Default | |
|---|---|---|
| `config` | a small example | contents of `replaymap.yml` as a string (`--set-file config=...`); a change is picked up without a restart |
| `existingConfigMap` | `""` | use a ConfigMap you manage yourself (key `replaymap.yml`) instead of `config` |
| `basePath` | `""` | path prefix when the map shares a host name with other things: `/replaymap` |
| `demo` | `false` | made-up traffic instead of polling |
| `retention` | `168h` | how long history is kept |
| `forget` | `24h` | silence after which a link disappears from the graph |
| `grafanaUrl` | `""` | "Grafana ↗" link in the page header |
| `frameAncestors` | `""` | who may embed the page in an iframe (CSP `frame-ancestors`); empty — the same origin only |
| `extraArgs`, `extraEnv` | `[]` | extra command-line arguments and environment variables |
| `extraVolumes`, `extraVolumeMounts` | `[]` | files for the `auth` profiles of the config: tokens, CA and client certificates |
| `serviceAccountName` | `""` | an existing service account, when its token is the credential for fetching metrics |
| `automountServiceAccountToken` | `false` | mount that token into the pod |
| `image.repository` | `docker.io/ethi0/replaymap` | |
| `image.tag` | chart's `appVersion` | |
| `image.digest` | `""` | pin the image by digest; the tag is ignored then |
| `image.pullPolicy` | `IfNotPresent` | |
| `imagePullSecrets` | `[]` | |
| `persistence.enabled` | `true` | keep history on a volume; `false` — `emptyDir`, history is lost on restart |
| `persistence.size` | `2Gi` | plenty for a week of a system with tens of nodes |
| `persistence.storageClass` | `""` | empty — the cluster's default |
| `persistence.accessModes` | `[ReadWriteOnce]` | |
| `persistence.annotations` | `{}` | |
| `persistence.existingClaim` | `""` | use an existing PersistentVolumeClaim |
| `service.type` | `ClusterIP` | |
| `service.port` | `9120` | |
| `service.annotations` | `{}` | |
| `ingress.enabled` | `false` | |
| `ingress.className` | `""` | |
| `ingress.annotations` | `{}` | |
| `ingress.hosts` | `[]` | host names; replaymap is served from the root of each, or under `basePath` |
| `ingress.tls` | `[]` | |
| `metrics.serviceMonitor.enabled` | `false` | a `ServiceMonitor` for the Prometheus Operator: scrape replaymap's own `/metrics` |
| `metrics.serviceMonitor.interval` | `30s` | |
| `metrics.serviceMonitor.labels` | `{}` | labels your Prometheus selects ServiceMonitors by |
| `metrics.prometheusRule.enabled` | `false` | a `PrometheusRule` with alerts about replaymap itself |
| `metrics.prometheusRule.labels` | `{}` | labels your Prometheus selects rules by |
| `metrics.prometheusRule.alertLabels` | `{}` | labels added to every alert |
| `resources` | 50m / 64Mi requested, 256Mi limit | |
| `podSecurityContext`, `securityContext` | non-root 65534, read-only root filesystem, no capabilities | |
| `podAnnotations`, `podLabels`, `nodeSelector`, `tolerations`, `affinity`, `priorityClassName` | empty | |
| `nameOverride`, `fullnameOverride` | `""` | |

## Good to know

- **No login.** Keep the Service `ClusterIP` and publish the map only behind authentication (oauth2-proxy, the
  ingress controller's basic auth), or use `port-forward`.
- **Config changes need no restart.** replaymap re-reads the file when it changes; in Kubernetes that is a minute
  or two after the ConfigMap was updated. A config that does not parse is reported in the log and the running one
  stays — check it first with `-check`.
- **Its own metrics and alerts.** `/metrics` is always served. With the Prometheus Operator, turn on
  `metrics.serviceMonitor` and `metrics.prometheusRule`; both usually need the label your Prometheus selects by.
  The pod is ready while frames are being built — a source or a disk that fails raises an alert and does not take
  the map away. Details: [docs/monitoring.md](https://github.com/ethi0/replaymap/blob/master/docs/monitoring.md).
- **Under a path.** `basePath: /replaymap` serves the map at `https://host/replaymap/`. The proxy has to pass the
  prefix on; the chart's Ingress does. `/healthz`, `/readyz` and `/metrics` stay at the root of the Service.
- **The live stream is SSE** and needs response buffering off. For ingress-nginx:

  ```yaml
  ingress:
    enabled: true
    className: nginx
    annotations:
      nginx.ingress.kubernetes.io/proxy-buffering: "off"
    hosts: [replaymap.example.com]
  ```

- **One instance.** History lives on its disk, so the chart has no `replicaCount`. An upgrade to a new version
  restarts the pod: the map is away for 10–20 seconds and the history has a hole of that length, marked on the
  page.
- **The header shows both versions** — of replaymap and of this chart — in its corner.
- **The volume outlives the release.** `helm uninstall` leaves the PersistentVolumeClaim `data-<name>-0`; delete it
  yourself if the history is not needed.
- **Versions.** The chart is released together with replaymap: chart version = application version.
