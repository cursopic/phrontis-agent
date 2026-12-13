# Phrontis

Phrontis shows what a Kubernetes cluster costs per namespace and workload, how much of it sits idle, and which container requests to change.
It is read-only: it only lists and reads cluster objects (nodes, pods, persistent volumes, services, limit ranges, resource quotas, deployments, replicasets, statefulsets, daemonsets, jobs, pod disruption budgets, horizontal pod autoscalers, storage classes and pod metrics). Of namespaces it reads only `kube-system`, to get the cluster UID. It does not change anything in your cluster.

## Install

```bash
git clone https://github.com/cursopic/phrontis-agent && cd phrontis-agent
go build -o phrontis ./cmd/phrontis
```

Or build release binaries for darwin and linux with `scripts/release-build.sh <version>`.

## Use

```bash
phrontis --context my-cluster          # cost report from the live cluster
phrontis --context my-cluster --json   # the same report as JSON
phrontis --help                        # all flags
```

The CLI reads the cluster through your kubeconfig. Node prices come from public AWS, Azure, Google Cloud and Oracle Cloud list prices; switch that off with `--cloud-prices=false` to use flat `--cpu-hour` and `--gib-hour` prices.

Without metrics-server history, point it at Prometheus (or Thanos, VictoriaMetrics, Mimir) for p95 CPU and peak memory over a longer span:

```bash
phrontis --context my-cluster --prometheus http://prometheus:9090 --history 14d
```

`phrontis predict -f app.yaml` prints what the workloads in a manifest would cost each month. It needs no cluster and sends nothing.

`phrontis mcp` starts a read-only MCP server, so an AI assistant can ask for the same report. It changes nothing in the cluster.

## Agent (Helm)

The agent runs in your cluster and sends a sample every `every` (default 60s) to the Phrontis API URL you give it. The API is the hosted Phrontis service; the CLI report above works without it.

```bash
helm install phrontis-agent deploy/helm/phrontis-agent \
  --namespace phrontis --create-namespace \
  --set api.url=<your Phrontis API URL> \
  --set api.existingSecret=<secret that holds the cluster key>
```

The chart runs `ghcr.io/cursopic/phrontis-agent-public:0.3.1` (linux/amd64, linux/arm64). To pin it by digest, add `--set image.tag=0.3.1@sha256:2125deeb8418637cc0dc328fea5c70ac2dbfc54ee1f61b73a9a728c7fbcf9acf`. The image is signed with keyless cosign; verify it before you deploy:

```bash
cosign verify ghcr.io/cursopic/phrontis-agent-public@sha256:2125deeb8418637cc0dc328fea5c70ac2dbfc54ee1f61b73a9a728c7fbcf9acf \
  --certificate-identity "https://github.com/cursopic/phrontis-agent/.github/workflows/release.yml@refs/tags/v0.3.1" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

The chart's ClusterRole only has `get`, `list` and `watch`. The agent reads no Secrets, ConfigMaps or logs. It sends nothing except its samples to the API URL you set.

## Optional, off by default

**Cloud account reading.** With the `cloud.aws`, `cloud.azure`, `cloud.gcp` or `cloud.oci` chart values the agent also reads your cloud account through workload identity (no stored keys), only with read calls, and adds the result to its samples. The values are documented in `deploy/helm/phrontis-agent/values.yaml`; grant only read permissions (`phrontis permissions --aws-json`, `--azure-json`, `--gcp-json`, `--oci-json`). The role templates named in the chart comments are not in this repository.

**Prometheus metrics.** `--set metrics.enabled=true` (flags `--metrics-port`, `--metrics-host`, `--metrics-cluster`) serves read-only gauges inside the cluster. See [docs/integrations/metrics.md](docs/integrations/metrics.md).

## License

Proprietary. All rights reserved. See `LICENSE` and `NOTICE`.

Versions published before 13 December 2026 remain available under the Apache License 2.0.
