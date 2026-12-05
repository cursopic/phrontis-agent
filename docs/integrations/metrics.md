# Metrics for Prometheus, Grafana and Datadog

The agent can serve read-only Prometheus gauges. They are off by default. Nothing leaves the cluster because of them: the agent serves the figures from its own latest sample, and the ClusterIP Service is reachable inside the cluster only. There is no Ingress.

## Resource figures, not money

The agent holds no price list. The hosted API prices the samples. So the agent exposes resource figures: cores and bytes. Money figures (monthly cost, idle cost, saving in currency) stay in the Phrontis report and API. We did not add a pricing path to the agent for this.

| Metric | Labels | Meaning |
|---|---|---|
| `phrontis_cluster_capacity_cores` / `_bytes` | cluster | Capacity of all nodes |
| `phrontis_cluster_requested_cores` / `_bytes` | cluster | Requested by pods |
| `phrontis_cluster_idle_cores` / `_bytes` | cluster | Node capacity no pod requests or bursts into |
| `phrontis_namespace_requested_cores` / `_bytes` | cluster, namespace | Requested by a namespace |
| `phrontis_namespace_used_cores` / `_bytes` | cluster, namespace | Usage of a namespace in the current sample |
| `phrontis_recommendation_saving_cores` / `_bytes` | cluster, namespace | Requests the rightsizing recommendations would free |

All metrics are gauges. Labels are `cluster` and `namespace` only (no pod or workload). At most 100 namespaces keep their name (the busiest by requested CPU); the rest are summed into `namespace="_other"` (a name no namespace can have). The format is the Prometheus text format 0.0.4: <https://prometheus.io/docs/instrumenting/exposition_formats/>.

## Enable

```sh
helm upgrade --install phrontis-agent deploy/helm/phrontis-agent \
  --set api.url=... --set metrics.enabled=true --set metrics.cluster=prod-eu
```

The agent listens on `<pod IP>:9464` (`metrics.port`). The Service is `<release>-metrics`. The ClusterRole does not change. Outside Helm: `--metrics-host=<ip> --metrics-port=9464 --metrics-cluster=name` (IPv4 or IPv6; the port 0 default means off).

## Who can read it

`/metrics` has no authentication, and namespace names appear in it. Any pod that can reach the agent pod's IP can read them. Restrict the port with a NetworkPolicy that admits only your Prometheus (or Datadog Agent). The endpoint answers GET and HEAD only (405 for other methods). Minimal example, with the labels of your scraper:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: phrontis-agent-metrics
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: phrontis-agent
  policyTypes: [Ingress]
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: monitoring
          podSelector:
            matchLabels:
              app.kubernetes.io/name: prometheus
      ports:
        - port: 9464
```

The policy only restricts ingress; the agent's calls to the API are not affected. It needs a CNI that enforces NetworkPolicy.

## Prometheus

Plain scrape config:

```yaml
scrape_configs:
  - job_name: phrontis
    static_configs:
      - targets: ["phrontis-agent-metrics.<namespace>.svc:9464"]
```

Prometheus Operator (optional):

```yaml
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: phrontis-agent
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: phrontis-agent
  endpoints:
    - port: metrics
```

## Grafana

Import `grafana-dashboard.json` (Dashboards, New, Import). It has a Prometheus data source variable, a cluster variable, cluster capacity, requested and idle cores, top namespaces by requested CPU, requested versus used per namespace, and the recommended saving.

## Datadog

Use the Datadog Agent's OpenMetrics check. Docs: <https://docs.datadoghq.com/integrations/openmetrics/> and Autodiscovery <https://docs.datadoghq.com/agent/kubernetes/integrations/> (read 2026-11-28). The page asks for `openmetrics_endpoint`, `namespace` and a `metrics` list of names (regular expressions).

`conf.d/openmetrics.d/conf.yaml`:

```yaml
init_config:

instances:
  - openmetrics_endpoint: http://phrontis-agent-metrics.<namespace>.svc:9464/metrics
    namespace: phrontis
    metrics:
      - phrontis_.*
```

Datadog names the metrics `phrontis.<name>` (for example `phrontis.phrontis_cluster_idle_cores`). Check the names in the Metrics Explorer after the first run.
