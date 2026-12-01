# Project Aurelius

## How to run it

### Prerequisites
- Docker Desktop (minikube runs on top of it, with the docker driver).
- `minikube` (on Windows: `winget install Kubernetes.minikube`) and `kubectl` (Docker Desktop includes it). Open a new terminal after installing so the PATH sees them.
- Tested on Windows 11 with Git Bash. Nothing else was tested.

Run the following command at the root of the project:
```bash
bash setup.sh
```

Then open <http://localhost:8080>.

| Step | What `setup.sh` does |
|---|---|
| 1 | Checks that `docker`, `minikube` and `kubectl` exist and docker is running. |
| 2 | If `minikube status` fails, creates the cluster (6 GB, 4 CPUs) and publishes ports 3000, 8000, 8080 and 10000-10100 to `localhost`. |
| 3 | Builds the 5 images inside minikube (`minikube image build`). |
| 4 | Creates the Secret `db-secret` and the ConfigMap `db-schema` (from `schema.sql`). |
| 5 | Applies `k8s/db.yaml` and `k8s/kafka.yaml` and waits for them. |
| 6 | Applies `k8s/`, restarts the 8 Deployments built from this repo (the images are `:latest` with `imagePullPolicy: Never`, so a rebuild needs a restart) and waits for each. |
| 7 | Smoke test: `/status` and `/instances` through the gateway. |

- From scratch (no cluster, no images) it took 2m44s. With the cluster and the images already there it took 22.7s.
- The published ports are fixed when the cluster is created. To change them: `minikube delete`, edit the `minikube start` command in `setup.sh`, run it again.
- Port 9000 is blocked on this Windows host, so gRPC is not published. See [grpcurl tests](#grpcurl-tests).
- `schema.sql` only runs on an empty database volume. After changing it, delete the volume (see [How to kill it](#how-to-kill-it)).
- Right after the script, the smoke test's `/instances` call can answer `504` once (seen on the from-scratch run): nginx still holds the addresses of pods that were replaced in the same restart. Repeating the call answers `[]`.
- After `minikube stop` and `minikube start` the pods come back by themselves: `start` returned after 43s and all 18 pods were Ready 74s later. Backends, events and nginx restart about 3 times meanwhile, because they start before the database and Kafka.

## How to kill it
Take the app down and keep the cluster (this also deletes the database volume, so the data is gone):

```bash
kubectl delete -f k8s/
kubectl delete secret db-secret
kubectl delete configmap db-schema
```

Pause the whole cluster, or delete it with everything in it:

```bash
minikube stop
minikube delete
```

`minikube start` brings a stopped cluster back with its ports. `bash setup.sh` after a `minikube delete` creates it again.

## Architecture

```
 browser --> localhost:8080 --> frontend              NodePort 8080, static pages
         --> localhost:8000 --> nginx-gateway         NodePort 8000, reverse proxy, CORS
                                      |
                                      v
                                api-service:8080      REST -> gRPC
                                      |  gRPC
                                      v
                                nginx-gateway:9000    grpc_pass, 1s connect timeout
                                      |  headless Services, resolved with `resolve`
        +-----------------------------+-----------------------------+
        v                             v                             v
  backend-get  x3 pods         backend-post x3 pods          backend-put x3 pods     :50051
        |                             |  (publish)                  |  (publish)
        |                             |        (put calls get through :9000)
        v                             v                             v
  db:5432 (PVC db-data)         kafka:9092  (instances.created, instances.status-updated)
        ^                             |
        |                             +--> events-history x2 pods (group history-service)
        +-----------------------------+--> events-audit   x2 pods (group audit-service)

 pods Ready = readiness probe gRPC 5s/2s on the 3 backends. No Consul, no Docker socket.
```

10 Deployments, 18 pods, 7 images (5 built from this repo, plus `postgres:16-alpine` and `apache/kafka:3.8.0`).

## Modules

| Module | Kubernetes object(s) | Notes |
|---|---|---|
| Frontend | Deployment `frontend` (1 pod), NodePort 8080 | Static HTML + nginx, two pages: challenges (`/`) and admin (`/admin.html`). See [Frontend](#frontend). |
| Gateway + load balancer | Deployment `nginx-gateway` (1 pod), NodePort 8000 (HTTP) and 30900 (gRPC, not published) | Plain nginx with `nginx-gateway/nginx.conf`. Port 8000 serves the REST API, port 9000 balances gRPC. |
| API service | Deployment `api-service` (1 pod), ClusterIP 8080 | Receives the frontend's REST calls and calls the backends over gRPC through `nginx-gateway:9000`. MVC. |
| Backends | Deployments `backend-get`, `backend-post`, `backend-put` (3 pods each), headless Services of the same name | gRPC on port 50051. One image, role set by `ROLE`, worker id set to the pod name. post and put publish events to Kafka. MVC. |
| Message broker | Deployment `kafka` (1 pod), ClusterIP 9092 | Apache Kafka 3.8, single node, KRaft (no Zookeeper). No volume. Only reachable inside the cluster, as `kafka:9092`. |
| Events service | Deployments `events-audit` and `events-history` (2 pods each) | Kafka consumers. One image, role set by `ROLE`: `audit` logs every event, `history` writes it to `instance_history`. MVC. |
| Database | Deployment `db` (1 pod), PVC `db-data` (1Gi), ClusterIP 5432 | Tables created from `schema.sql` (ConfigMap `db-schema`) on first start. Credentials in the Secret `db-secret`. Seeds 6 challenges, no instances. |
| Manifests | `k8s/` | One YAML per component: `db`, `kafka`, `backend`, `events`, `api-service`, `nginx-gateway`, `frontend`. |
| Instances | (none yet) | See [Instances](#instances). |

## gRPC

Contract is `proto/instance.proto`, service `aurelius.InstanceService`:

| RPC | Served by | Request | Returns |
|---|---|---|---|
| `GetInstance` | get backends | `{"id": 1}` | `Instance` |
| `ListInstances` | get backends | `{}` | `InstanceList` |
| `ListChallenges` | get backends | `{}` | `ChallengeList` |
| `CreateInstance` | post backends | `{"challenge_id": 1}` | `Instance` |
| `UpdateStatus` | put backends | `{"id": 1, "status": "inactive"}` | `Instance` |
| `RenewInstance` | put backends | `{"id": 1}` | `Instance` |

`Instance` is `{id, name, status, port, expires_at, renew_count, challenge_id}`. `Challenge` is `{id, name, description}`.

Each backend only registers the RPC of its role. nginx routes by RPC path (`location /aurelius.InstanceService/GetInstance` -> `get_pool`) with `grpc_pass`. The answering worker comes back in the `x-worker-id` response header.

Communication between services: before updating, `UpdateStatus` and `RenewInstance` call `GetInstance` on the get service through `nginx-gateway:9000` to check the instance exists. If it doesn't, it returns `NotFound` without touching the database.

Generated code lives in `backend/proto_gen` and `api-service/proto_gen`. To regenerate it you need `protoc`, `protoc-gen-go` and `protoc-gen-go-grpc`, then run `make generate_proto_code_grpc`. Without installing anything:

```bash
MSYS_NO_PATHCONV=1 docker run --rm -v "$PWD:/src" -w /src golang:1.27-alpine sh -c "apk add -q protobuf protobuf-dev make && go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12 && go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest && make generate_proto_code_grpc"
```

## Instances

In this version creating an instance answers `500 Failed to start container` and the row is rolled back (`SELECT count(*) FROM instances` stays `0`): the backends no longer have a Docker socket. Instances move to Kubernetes in the next version, and this section is rewritten then.

## Frontend

Static pages in `frontend/` (`index.html`, `admin.html`, shared `app.js`), styled like CTFd + ctfd-whale. Tailwind v4 (browser build), lucide icons and Google Fonts load from CDNs, so the browser needs internet.

| Page | What it does |
|---|---|
| Challenges (`/`) | One card per challenge from `GET /challenges`. Clicking one opens a modal with the description and the challenge's instance: Launch, or the id, link, port, time left, renews, Renew and Destroy (= set inactive). |
| Admin (`/admin.html`) | Every instance (All / Active / Inactive) with link, port, time left, renews, and Renew/Destroy per row. Gateway status (`/status`) and the workers that answered the last 20 requests. |

- There's no login. Each challenge has at most one active instance, shared by everyone. That limit is only checked in the page (Launch is hidden while one is active), the API doesn't enforce it.
- After every action a toast shows the worker that answered (`X-Worker-ID`), the request and its status code. Errors show `?`, because the backends only send the worker id on success.
- Errors are shown as the API returned them, in the modal or under the admin table.
- Both pages poll every 2s. The countdowns update every second.

## Kafka

Writes stay synchronous over gRPC. After the database write succeeds, the backend publishes an event and answers without waiting for Kafka.

| Topic | Published by | Partitions | Key | Payload |
|---|---|---|---|---|
| `instances.created` | post backends, after `CreateInstance` and its container is running | 3 | instance id | `InstanceEvent` (JSON) |
| `instances.status-updated` | put backends, after `UpdateStatus` set an instance inactive | 3 | instance id | `InstanceEvent` (JSON) |

Same key, same partition, so all events of one instance are consumed in order. Reads don't publish anything, and a failed write (e.g. `NotFound`) doesn't either.

| Consumer group | Pods | Does |
|---|---|---|
| `audit-service` | `events-audit` (2 pods) | Logs every event (`kubectl logs -l app=events-audit --prefix`). |
| `history-service` | `events-history` (2 pods) | Inserts every event in the `instance_history` table. |

- Fan-out: both groups subscribe to both topics, so every event reaches audit and history.
- Queue: inside a group, the 3 partitions of each topic are split between its 2 instances (2 + 1). If one pod stops, the other takes all of them.
- At-least-once: offsets are committed only after the event is handled, with 3 retries. `instance_history.event_id` is `UNIQUE`, so a redelivered event is ignored (`[history] duplicate event ... ignored`). Audit logs it again.
- Topics are created by the events service on start (`EnsureTopic`), with 3 partitions.
- If Kafka is down when a backend publishes, the write still answers OK, the error is logged (`Failed to publish ...`) and the event is lost.
- If Kafka goes down, the consumers stay up and reconnect, waiting 1s, 2s, 4s... up to 30s between attempts (`Consumer stopped: ..., reconnecting in ...`). Events published after Kafka is back are consumed normally, but see the next point.
- Kafka has no volume. When its pod is recreated all topics are lost (measured: `kubectl scale deploy/kafka --replicas=0` for 40s, then back to `1`). The consumers recreate them with Kafka's default of **1 partition**, and the `audit-service` group came back `Stable` with 2 members and 0 partitions assigned, so it consumed nothing while its pods showed `Running` and 0 restarts. This is a known limit, not fixed. To get the 3 partitions and the 2 + 1 split back:

```bash
kubectl scale deploy/events-audit deploy/events-history --replicas=0
kubectl rollout restart deploy/kafka
kubectl rollout status deploy/kafka
kubectl scale deploy/events-audit deploy/events-history --replicas=2
```

`InstanceEvent`:

```json
{"event_id": "uuid", "type": "instances.created", "instance_id": 3, "name": "x", "status": "active", "worker_id": "backend-post-5bb7f4d7c4-ctc2j", "occurred_at": "2026-10-24T00:58:02Z"}
```

`worker_id` is the name of the pod that published the event, which is why the column is `VARCHAR(64)`. `instance_history` is created by `schema.sql`, which only runs on an empty volume: after changing it, delete the PVC (see [How to kill it](#how-to-kill-it)).

### Inspecting it

In Git Bash prefix the commands that pass a path with `MSYS_NO_PATHCONV=1`, otherwise it rewrites `/opt/kafka/bin`.

```bash
# topics and partitions
MSYS_NO_PATHCONV=1 kubectl exec deploy/kafka -- /opt/kafka/bin/kafka-topics.sh --bootstrap-server localhost:9092 --describe

# which pod holds which partition, offsets and lag
MSYS_NO_PATHCONV=1 kubectl exec deploy/kafka -- /opt/kafka/bin/kafka-consumer-groups.sh --bootstrap-server localhost:9092 --describe --group audit-service --members --verbose
MSYS_NO_PATHCONV=1 kubectl exec deploy/kafka -- /opt/kafka/bin/kafka-consumer-groups.sh --bootstrap-server localhost:9092 --describe --group history-service --members --verbose

# raw events, with their key (stops after 5s without messages, and then prints a TimeoutException: that is just the timeout)
MSYS_NO_PATHCONV=1 kubectl exec deploy/kafka -- /opt/kafka/bin/kafka-console-consumer.sh --bootstrap-server localhost:9092 --topic instances.created --from-beginning --property print.key=true --timeout-ms 5000

# history
kubectl exec deploy/db -- psql -U adm1n -d aurelius -c "SELECT instance_id, event_type, status, worker_id, occurred_at FROM instance_history ORDER BY occurred_at"
```

Since creating instances doesn't work yet, produce an event by hand (the key is the instance id, before the first `:`):

```bash
WORKER=$(kubectl get pods -l app=backend-post -o jsonpath='{.items[0].metadata.name}')
echo "77:{\"event_id\":\"manual-1\",\"type\":\"instance.created\",\"instance_id\":77,\"name\":\"Manual Test\",\"status\":\"active\",\"worker_id\":\"$WORKER\",\"occurred_at\":\"2026-12-01T00:00:00Z\"}" | MSYS_NO_PATHCONV=1 kubectl exec -i deploy/kafka -- /opt/kafka/bin/kafka-console-producer.sh --bootstrap-server localhost:9092 --topic instances.created --property parse.key=true --property key.separator=:
kubectl logs -l app=events-audit --prefix --tail=3
```

It shows up in one `events-audit` pod and in `instance_history`. Delete the row afterwards:

```bash
kubectl exec deploy/db -- psql -U adm1n -d aurelius -c "DELETE FROM instance_history WHERE event_id = 'manual-1'"
```

## Service discovery

Kubernetes replaces Consul. Nothing registers itself, and nothing renders the nginx config.

| Piece | What happens |
|---|---|
| Pods | A Deployment creates a ReplicaSet, which keeps 3 pods per role (`kubectl get deploy,rs,pods`). |
| Health | The readiness probe is a gRPC health check (`grpc.health.v1`, the same server the backends already registered) on port 50051, every 5s with a 2s timeout. Only Ready pods are listed in the Service's EndpointSlice (`kubectl get endpointslices -l kubernetes.io/service-name=backend-get`). |
| Registration | The Services `backend-get`, `backend-post` and `backend-put` are headless (`clusterIP: None`): their DNS name returns one A record per Ready pod. |
| Discovery | nginx uses `resolver kube-dns.kube-system.svc.cluster.local valid=10s` and `resolve` on each `server backend-<role>.default.svc.cluster.local:50051` line, with a shared `zone`. It re-resolves by itself, so there is no template and no reload. |
| Dead pod | nginx can keep the address of a pod that is gone for up to 10s (`valid=10s`). `grpc_connect_timeout 1s` makes a request that lands on it fail over to the next pod after about 1.2s. Without it, nginx waited its default 60s and the client gave up first. |
| Empty pool | The Service has no records, nginx answers `502` in about 0.2s (an HTML body inside the gRPC error). nginx still starts with all pools empty, it logs `could not be resolved`. |

Failure tests, one run each, with a loop of `curl` calls (about 2.3 requests per second) through `localhost:8000`:

| Test | Measured |
|---|---|
| `kubectl delete pod` of one get, post or put pod | The new pod is Ready in 1-2s. With `grpc_connect_timeout 1s`, 3 runs (get twice, put once) gave 5 requests of about 1.2s that still answered and 1 `502` of 1.2s. Before the timeout each delete left 2 requests hanging until curl's 5s limit. |
| The new get pod's first answer | 12.0s after the delete (8.3s in another run). |
| `kubectl delete pod --force --grace-period=0` of a get pod | 3 requests of about 1.2s and 1 `502`. The new pod answered after 5.8s. |
| get at 0 replicas (`kubectl scale deploy/backend-get --replicas=0`) | `502` in 0.2s. Back to 3: first `200` after 8.8s. |
| api-service at 0 replicas | `502` in 0.2s (the Service has no endpoints, so the connection is refused at once and `proxy_connect_timeout 1s` is never reached). Back to 1: first `200` after 0.9s. |
| `kubectl rollout restart deploy/nginx-gateway` under load | 1 failed request. |
| `kubectl delete pod -l app=db` under load | 2 failed requests (a `500` and a 5s hang), no restarts. The data is still there. |
| Kafka at 0 replicas for 40s | The 4 consumers stay `Running` with 0 restarts and retry after 1s, 2s, 4s, 8s... See [Kafka](#kafka) for what happens when it comes back. |
| 200 requests, 20 in parallel | All `200` in 2.9s, 66 / 67 / 67 across the 3 get pods. |
| `minikube stop` / `minikube start` | stop 24s, start 43s, then 74s until all 18 pods are Ready. |

The two rows about deleted pods were measured with `grpc_connect_timeout 1s`. The other rows were measured before it was added and not repeated.

## Endpoints

| Method | Path | Goes to |
|---|---|---|
| GET | `/instance?id=1` | read service |
| GET | `/instances` | read service |
| GET | `/challenges` | read service |
| POST | `/instance/create` `{"challenge_id"}` | write service |
| PUT | `/instance/update-status` `{"id", "status"}` | update service |
| PUT | `/instance/renew` `{"id"}` | update service |
| GET | `/health` | nginx liveness, answered by nginx |
| GET | `/status` | nginx connection stats |

gRPC is not published (port 9000 is blocked on this host). Open it with `kubectl port-forward svc/nginx-gateway 19000:9000`, see [grpcurl tests](#grpcurl-tests), and see [gRPC](#grpc) for the contract.

## grpcurl tests

The gateway's gRPC port is not published to Windows (9000 is blocked), so forward it. Keep this running in a second terminal while you test:

```bash
kubectl port-forward svc/nginx-gateway 19000:9000
```

Run from the root of the project, in Git Bash. `grpcurl` runs from its Docker image and reaches the forwarded port through `host.docker.internal`. Define it once in the terminal you test from:

```bash
grpcurl() { MSYS_NO_PATHCONV=1 docker run --rm -v "$PWD/proto:/proto" fullstorydev/grpcurl "$@"; }
```

The server has no reflection, so every call passes the proto file.

### 1. Describe the service

```bash
grpcurl -import-path /proto -proto instance.proto describe aurelius.InstanceService
```
```
aurelius.InstanceService is a service:
service InstanceService {
  rpc CreateInstance ( .aurelius.CreateInstanceRequest ) returns ( .aurelius.Instance );
  rpc GetInstance ( .aurelius.GetInstanceRequest ) returns ( .aurelius.Instance );
  rpc ListChallenges ( .aurelius.ListChallengesRequest ) returns ( .aurelius.ChallengeList );
  rpc ListInstances ( .aurelius.ListInstancesRequest ) returns ( .aurelius.InstanceList );
  rpc RenewInstance ( .aurelius.RenewInstanceRequest ) returns ( .aurelius.Instance );
  rpc UpdateStatus ( .aurelius.UpdateStatusRequest ) returns ( .aurelius.Instance );
}
```

### 2. ListChallenges

```bash
grpcurl -plaintext -import-path /proto -proto instance.proto host.docker.internal:19000 aurelius.InstanceService/ListChallenges
```
```
{
  "challenges": [
    {
      "id": 1,
      "name": "Echo Chamber",
      "description": "The server only repeats what it was told. Launch it and see what it says."
    },
    {
      "id": 2,
      "name": "Port Hopper",
      "description": "Every instance gets its own port. Find yours and connect to it."
    },
    ...
  ]
}
```

Cut after 2 of the 6 challenges.

Tests 3 to 9 need a live instance, which this version can't create. Their outputs are from the previous version (instances as Docker containers, workers 1 and 2) and were not rerun. They are redone in the next version.

### 3. CreateInstance

```bash
grpcurl -plaintext -import-path /proto -proto instance.proto -d '{"challenge_id": 1}' host.docker.internal:19000 aurelius.InstanceService/CreateInstance
```
```
{
  "id": 1,
  "name": "Echo Chamber",
  "status": "active",
  "port": 10000,
  "expiresAt": "2026-10-30T03:04:55Z",
  "challengeId": 1
}
```

`curl -s localhost:10000` answers `Hello from Echo Chamber`. grpcurl hides fields with their zero value, like `renewCount: 0`.

### 4. GetInstance, showing the worker that answered

```bash
grpcurl -plaintext -v -import-path /proto -proto instance.proto -d '{"id": 1}' host.docker.internal:19000 aurelius.InstanceService/GetInstance
```
```
Response headers received:
content-type: application/grpc
date: Fri, 30 Oct 2026 02:04:57 GMT
server: nginx/1.31.6
x-worker-id: 2

Response contents:
{
  "id": 1,
  "name": "Echo Chamber",
  "status": "active",
  "port": 10000,
  "expiresAt": "2026-10-30T03:04:55Z",
  "challengeId": 1
}
```

Run it again and `x-worker-id` alternates between 1 and 2.

### 5. ListInstances

```bash
grpcurl -plaintext -import-path /proto -proto instance.proto host.docker.internal:19000 aurelius.InstanceService/ListInstances
```
```
{
  "instances": [
    {
      "id": 1,
      "name": "Echo Chamber",
      "status": "active",
      "port": 10000,
      "expiresAt": "2026-10-30T03:04:55Z",
      "challengeId": 1
    }
  ]
}
```

### 6. RenewInstance

```bash
grpcurl -plaintext -import-path /proto -proto instance.proto -d '{"id": 1}' host.docker.internal:19000 aurelius.InstanceService/RenewInstance
```
```
{
  "id": 1,
  "name": "Echo Chamber",
  "status": "active",
  "port": 10000,
  "expiresAt": "2026-10-30T03:04:58Z",
  "renewCount": 1,
  "challengeId": 1
}
```

### 7. UpdateStatus to inactive (put calls get, then removes the container)

```bash
grpcurl -plaintext -import-path /proto -proto instance.proto -d '{"id": 1, "status": "inactive"}' host.docker.internal:19000 aurelius.InstanceService/UpdateStatus
```
```
{
  "id": 1,
  "name": "Echo Chamber",
  "status": "inactive",
  "port": 10000,
  "expiresAt": "2026-10-30T03:04:58Z",
  "renewCount": 1,
  "challengeId": 1
}
```

The put backend that answered logs `Instance 1 exists, checked by read worker [2]` and `Instance 1 inactive, container removed` (`docker logs backend-put-2`). `aurelius-instance-1` is gone from `docker ps -a`.

### 8. Reactivating or renewing an inactive instance

```bash
grpcurl -plaintext -import-path /proto -proto instance.proto -d '{"id": 1, "status": "active"}' host.docker.internal:19000 aurelius.InstanceService/UpdateStatus
grpcurl -plaintext -import-path /proto -proto instance.proto -d '{"id": 1}' host.docker.internal:19000 aurelius.InstanceService/RenewInstance
```
```
ERROR:
  Code: FailedPrecondition
  Message: Inactive instances cannot be reactivated
ERROR:
  Code: FailedPrecondition
  Message: Inactive instances cannot be renewed
```

### 9. Unknown status

```bash
grpcurl -plaintext -import-path /proto -proto instance.proto -d '{"id": 1, "status": "x"}' host.docker.internal:19000 aurelius.InstanceService/UpdateStatus
```
```
ERROR:
  Code: InvalidArgument
  Message: Invalid status
```

### 10. CreateInstance for a missing challenge

```bash
grpcurl -plaintext -import-path /proto -proto instance.proto -d '{"challenge_id": 99}' host.docker.internal:19000 aurelius.InstanceService/CreateInstance
```
```
ERROR:
  Code: NotFound
  Message: Challenge not found
```

### 11. GetInstance on a missing instance

```bash
grpcurl -plaintext -import-path /proto -proto instance.proto -d '{"id": 999999}' host.docker.internal:19000 aurelius.InstanceService/GetInstance
```
```
ERROR:
  Code: NotFound
  Message: Instance not found
```

### 12. UpdateStatus on a missing instance

The `NotFound` comes from the get service, the put service never touches the database or Docker.

```bash
grpcurl -plaintext -import-path /proto -proto instance.proto -d '{"id": 999999, "status": "inactive"}' host.docker.internal:19000 aurelius.InstanceService/UpdateStatus
```
```
ERROR:
  Code: NotFound
  Message: Instance not found
```

### 13. No healthy backends

```bash
kubectl scale deploy/backend-get --replicas=0
sleep 12
grpcurl -plaintext -import-path /proto -proto instance.proto -d '{"id": 1}' host.docker.internal:19000 aurelius.InstanceService/GetInstance
kubectl scale deploy/backend-get --replicas=3
```
```
ERROR:
  Code: Unavailable
  Message: unexpected HTTP status code received from server: 502 (Bad Gateway); transport: received unexpected content-type "text/html"
```

The `sleep` lets nginx drop the old addresses (`valid=10s`). `kubectl rollout status deploy/backend-get` waits for the pods to be back.

### 14. Without the proto file

```bash
grpcurl -plaintext host.docker.internal:19000 list
```
```
Failed to list services: server does not support the reflection API
```

## Demo

The demo is rewritten in the next version, when instances move to Kubernetes.
