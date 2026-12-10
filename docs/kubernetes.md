# Running in Kubernetes

Manifests: [`examples/kubernetes/replaymap.yaml`](../examples/kubernetes/replaymap.yaml) — a ConfigMap with the topology, a
StatefulSet with one replica and a volume for history, a Service. They are an example to adapt (namespace, image,
storage class). Checked on a single-node cluster (Docker Desktop, Kubernetes 1.34): replica counts through a headless Service follow
scaling, history on the volume survives a pod restart. Not checked: NetworkPolicies, Ingress, multi-node clusters.

```bash
kubectl create namespace monitoring
kubectl -n monitoring apply -f examples/kubernetes/replaymap.yaml
kubectl -n monitoring port-forward svc/replaymap 9120:9120      # http://localhost:9120
```

The manifests use the published image `ethi0/replaymap` (linux/amd64 and linux/arm64). To run your own build, push it
to a registry the cluster can pull from and set it in the StatefulSet:

```bash
docker build -t registry.example.com/tools/replaymap:0.1.0 . && docker push registry.example.com/tools/replaymap:0.1.0
```

## What to prepare in the cluster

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

**Metrics endpoints.** They must answer plain HTTP without authentication inside the cluster. In a mesh with strict
mTLS, exclude the metrics port from it or put replaymap into the mesh.

**Access to the UI.** replaymap has no login. Keep the Service `ClusterIP` and publish it through an Ingress with
authentication (oauth2-proxy, the ingress controller's basic auth) or use `port-forward`. It must be served from
the root of a host name: a path prefix (`/replaymap/`) is not supported yet. SSE needs response buffering off — for
ingress-nginx: `nginx.ingress.kubernetes.io/proxy-buffering: "off"`.

**Storage.** One replica, `ReadWriteOnce`, 2 Gi is plenty for a week of a system with tens of nodes. Without a
volume replaymap works, but history and known links are lost on restart.

**Config changes.** replaymap reads the config at startup:
`kubectl -n monitoring rollout restart statefulset/replaymap` after editing the ConfigMap.

**Traces.** To build the map from traces, run an OpenTelemetry Collector (contrib) in the cluster with the config
from [`examples/otel/otel-collector.yml`](../examples/otel/otel-collector.yml) and probe its metrics port — see
[opentelemetry.md](opentelemetry.md).
