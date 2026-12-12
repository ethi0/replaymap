# Running in Kubernetes

## Helm chart

The chart [`charts/replaymap`](../charts/replaymap) installs a ConfigMap with the topology, a StatefulSet with one
replica and a volume for history, a Service and, optionally, an Ingress, a `ServiceMonitor` and a `PrometheusRule`.
Its values are listed in the [chart's README](../charts/replaymap/README.md). The chart is published as an OCI
artifact; its version equals the version of replaymap.

```bash
# made-up traffic, to look at the map
helm install replaymap oci://ghcr.io/ethi0/charts/replaymap -n monitoring --create-namespace --set demo=true
kubectl -n monitoring port-forward svc/replaymap 9120:9120      # http://localhost:9120

# your topology
helm upgrade --install replaymap oci://ghcr.io/ethi0/charts/replaymap -n monitoring --create-namespace \
  --set-file config=replaymap.yml
```

What has been checked, all on a single-node cluster (Docker Desktop, Kubernetes 1.34 to 1.36): replica counts
through a headless Service follow scaling, history on the volume survives a pod restart, a changed config is picked
up without one, the map works under `basePath`. The chart's `ServiceMonitor` and `PrometheusRule` are accepted by
the Prometheus Operator API; the same scrape and rules run on a real stand from hand-written objects. Not checked:
a real Ingress controller, NetworkPolicies, multi-node and dual-stack clusters, metrics endpoints behind
kube-rbac-proxy or a mesh with mTLS — those parts are covered by tests only.

## Plain manifests

Without Helm: [`examples/kubernetes/replaymap.yaml`](../examples/kubernetes/replaymap.yaml) — the same objects as an
example to adapt (namespace, image, storage class).

```bash
kubectl create namespace monitoring
kubectl -n monitoring apply -f examples/kubernetes/replaymap.yaml
```

Both use the published image `ethi0/replaymap` (linux/amd64 and linux/arm64). To run your own build, push it to a
registry the cluster can pull from and set it in `image.repository` and `image.tag` (or in the StatefulSet):

```bash
docker build --build-arg VERSION=0.10.2 -t registry.example.com/tools/replaymap:0.10.2 . \
  && docker push registry.example.com/tools/replaymap:0.10.2
```

`VERSION` is what the page header and `-version` show; without it the build calls itself `dev`.

## What to prepare in the cluster

With a Prometheus in the cluster the shortest way is to read from it: add the `prometheus` section
([configuration.md](configuration.md)) and select targets by labels — no headless Services and no open metrics
ports are needed, only access to the Prometheus API. The rest of this section is about scraping the services
directly, which gives exact numbers every second.

**Headless Services for replica counts.** replaymap counts replicas by resolving a DNS name to IPs. A regular Service
resolves to one cluster IP, so the node would always show `1/1` and only one pod (a random one per connection)
would be scraped — counters would jump. For every service on the map create a headless twin and probe it:

```yaml
apiVersion: v1
kind: Service
metadata: { name: api-pods, namespace: shop }
spec:
  clusterIP: None
  selector: { app: api }
  ports: [{ name: metrics, port: 8080 }]
```

```yaml
# replaymap.yml
- { id: api, kind: service, replicas: 3, probe: { http: ["api-pods.shop.svc:8080/metrics"] } }
```

Only ready pods are listed, so a pod failing its readiness probe disappears from the count, as it should.
`replicas` is the expected number; with an autoscaler set it to the minimum — more pods than expected is not an
error (`5/3`).

**Stores.** For a database inside the cluster use its headless Service the same way; for a managed one outside the
cluster give its host name: `tcp: ["db.example.internal:5432"]`.

**NetworkPolicies.** If the cluster restricts traffic, allow replaymap's pod to reach the metrics ports of the services
and the ports of the stores (egress from the `monitoring` namespace, ingress in the target namespaces).

**Metrics endpoints.** Plain HTTP needs nothing. For endpoints behind TLS or authentication (kube-rbac-proxy, a
mesh with strict mTLS) describe the credentials in an `auth` profile ([configuration.md](configuration.md)) and give
the pod the files it names. With the chart: a service account token —

```yaml
serviceAccountName: replaymap          # an account you created, allowed to GET /metrics
automountServiceAccountToken: true
```

— or a Secret with a client certificate:

```yaml
extraVolumes:
  - { name: mesh, secret: { secretName: replaymap-mesh-client } }
extraVolumeMounts:
  - { name: mesh, mountPath: /etc/replaymap/mesh, readOnly: true }
```

**Access to the UI.** replaymap has no login. Keep the Service `ClusterIP` and publish it through an Ingress with
authentication (oauth2-proxy, the ingress controller's basic auth) or use `port-forward`. To put it under a path
of a shared host name start it with `-base-path /replaymap` (`basePath` in the chart) and let the proxy pass the
prefix on. SSE needs response buffering off — for
ingress-nginx: `nginx.ingress.kubernetes.io/proxy-buffering: "off"`.

**Storage.** One replica, `ReadWriteOnce`; the default 2 Gi is a wide margin — a 41-node system with light
traffic takes 7 MB for five days. Without a volume replaymap works, but history and known links are lost on
restart. `helm uninstall` leaves the PersistentVolumeClaim in place.

**Upgrades.** `helm upgrade` to a new version restarts the only pod: the map is away for 10–20 seconds and the
history has a hole of that length, marked on the page. A change of the config alone restarts nothing.

**Replica counts and autoscaling.** replaymap does not talk to the Kubernetes API (the chart creates no RBAC): it
sees as many replicas as the headless Service has ready addresses, and expects as many as `replicas` says. In a
dual-stack cluster a name gives two addresses per pod; the IPv4 ones are used.

**Config changes.** replaymap re-reads its config when the file changes, without a restart: edit the ConfigMap (or
run `helm upgrade`) and wait a minute or two — that is how long Kubernetes takes to refresh the file in the pod.
Open pages reload themselves. A config that does not parse is reported in the log and the running one stays.

**Monitoring.** replaymap serves its own metrics on `/metrics` and a readiness check on `/readyz`. With the
Prometheus Operator in the cluster, `metrics.serviceMonitor.enabled` and `metrics.prometheusRule.enabled` of the
chart add the scrape and the alerts — see [monitoring.md](monitoring.md).

**Traces.** To build the map from traces, run an OpenTelemetry Collector (contrib) in the cluster with the config
from [`examples/otel/otel-collector.yml`](../examples/otel/otel-collector.yml) and probe its metrics port — see
[opentelemetry.md](opentelemetry.md).
