# Observability

## Metrics and profiling

| Endpoint | What to look for |
| --- | --- |
| [LoadGen `/metrics`](http://127.0.0.1:8080/metrics) | Prometheus exposition of the [LoadGen metrics](#loadgen-metrics). |
| [LoadGen `/debug/pprof/`](http://127.0.0.1:8080/debug/pprof/) | Go profiling, including goroutine, heap, CPU, and trace endpoints. |
| [Receiver `/status`](http://127.0.0.1:8081/status) | Accepted batches and transactions at the local target. |

The React UI and CLI read the [control API](api.md). `reader_source_failed` logs the failing path as `path`. The `runtime_summary` log runs once a minute, includes cumulative queue totals and configured queue capacities, and reports the configured worker target and live worker count for each pool. It uses `source_error_path` for a source failure in the summary.

## LoadGen metrics

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `loadgen_target_tps` | gauge | | Configured transaction rate. It applies while the throttler is installed. |
| `loadgen_transactions_total` | counter | | Confirmed transactions: rows of batches answered with `204`. |
| `loadgen_reader_transactions_total` | counter | | Rows read by the Reader. |
| `loadgen_delivery_attempt_duration_seconds` | histogram | `outcome` | Duration of one delivery attempt, including JSON encoding. `_count` counts finished attempts by outcome. |
| `loadgen_delivery_retries_total` | counter | | Finished attempts after the first one for the same batch. |
| `loadgen_reader_workers` | gauge | `state`: `idle`, `reading`, `blocked` | Live Reader workers, including draining ones. `blocked` waits for space in the Reader queue. |
| `loadgen_sender_workers` | gauge | `state`: `idle`, `in_flight`, `backoff` | Live Sender workers, including draining ones. `backoff` waits before a retry. |
| `loadgen_queue_depth_batches` | gauge | `queue`: `reader`, `sender` | Batches in the queue. |
| `loadgen_queue_capacity_batches` | gauge | `queue` | Configured capacity. |
| `loadgen_queue_blocked_producers` | gauge | `queue` | Producers waiting for space: Reader workers for `reader`, the Throttler for `sender`. |
| `loadgen_queue_blocked_seconds_total` | counter | `queue` | Time producers have waited for space, summed over producers, including waits still in progress. |

The `outcome` label takes these values:

| Outcome | Attempt result |
| --- | --- |
| `accepted` | `204 No Content`. |
| `http_4xx`, `http_5xx` | A status in that class. |
| `http_other` | Any other status except `204`. |
| `timeout` | The request timeout or a network timeout. |
| `canceled` | Canceled by shutdown. This happens at its very end, so a scrape usually misses it. |
| `error` | Network and other failures. |

If reading the response body fails, the outcome is `timeout` or `error` whatever the status was, or `canceled` when shutdown interrupts the read.

Worker and queue values are read at scrape time without pausing the pipeline, so they are approximate relative to each other. All series exist from startup and are zero until the run starts, except the target and capacities.

## Prometheus and Grafana

Set up `infra/.env` as described in [Local infrastructure](../readme.md#local-infrastructure). From the repository root, start the monitoring services:

```bash
docker compose --env-file infra/.env -f infra/docker-compose.yml up -d --wait prometheus grafana
```

The stack runs Prometheus at [localhost:9090](http://localhost:9090/) and Grafana at [localhost:3000](http://localhost:3000/), with a provisioned Prometheus data source and the [LoadGen delivery dashboard](../infra/dashboards/loadgen.json). Start the Go services separately using the [quick start](../readme.md#quick-start). The bundled [scrape config](../infra/prometheus.yml) reads `/metrics` from `host.docker.internal:8080` every two seconds. If that address does not reach LoadGen from the container on your host, use a container-reachable scrape target and set `http.addr` to listen on the corresponding host interface in your [local LoadGen config](configuration.md#loadgen).

Open the [LoadGen delivery dashboard](http://localhost:3000/d/loadgen-delivery) after signing in to Grafana. It is loaded from the repository at startup, so no import is needed. It shows target, read and confirmed throughput, attempts by outcome, attempt duration quantiles, retries, worker states, queue occupancy and the share of time producers are blocked. To change it, edit the JSON file; edits made in the Grafana UI cannot be saved over it.

Duration quantiles are estimated by interpolating within histogram buckets, so they can differ noticeably from the observed latencies. For an exact average duration, divide the increase of `loadgen_delivery_attempt_duration_seconds_sum` by the increase of `_count` over the same period.

To find where backpressure starts, read the queues from the Sender backwards. A full Sender queue with a blocked Throttler points at delivery: check the attempt duration, outcomes and `backoff` workers. A full Reader queue with an empty Sender queue points at the throttler rate.

Stop the monitoring services with `docker compose --env-file infra/.env -f infra/docker-compose.yml stop prometheus grafana`.
