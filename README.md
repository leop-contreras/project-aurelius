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
| 3 | Removes old instances (`kubectl delete pod,svc -l aurelius.instance`) and loads `hashicorp/http-echo` into minikube (`docker pull` + `minikube image load`). |
| 4 | Runs `certs.sh` if `certs/ca.crt` does not exist, and creates the Secrets `grpc-server-secret` and `grpc-client-secret` from `certs/` (see [mTLS](#mtls)). |
| 5 | Builds the 5 images inside minikube (`minikube image build`). |
| 6 | Creates the Secret `db-secret` and the ConfigMap `db-schema` (from `schema.sql`). |
| 7 | Applies `k8s/db.yaml` and `k8s/kafka.yaml` and waits for them. |
| 8 | Applies `k8s/`, restarts the 8 Deployments built from this repo (the images are `:latest` with `imagePullPolicy: Never`, so a rebuild needs a restart) and waits for each. |
| 9 | Smoke test: `/status` and `/instances` through the gateway. |

- From scratch (no cluster, no images) it took 2m44s. With the cluster and the images already there it took 22.7s, and 19.5s once the instance image step was added. With the certificate step it took 19.8s, creating `certs/` from nothing.
- `certs/` holds the CA and the private keys. It is in `.gitignore` and is never committed. Each machine generates its own.
- The published ports are fixed when the cluster is created. To change them: `minikube delete`, edit the `minikube start` command in `setup.sh`, run it again.
- Port 9000 is blocked on this Windows host, so gRPC is not published. See [grpcurl tests](#grpcurl-tests).
- `schema.sql` only runs on an empty database volume. After changing it, delete the volume (see [How to kill it](#how-to-kill-it)).
- Right after the script, the smoke test's `/instances` call can answer `504` once (seen on the from-scratch run and on the 19.5s run): nginx still holds the addresses of pods that were replaced in the same restart. Repeating the call answers `[]`. The same happens to the first create after a backend rollout: it can answer `502` once.
- The instance image is loaded with `minikube image load` because the minikube node could not reach Docker Hub on 2026-12-01 (`minikube image pull` left nothing in the node). It reached it again later that day (`curl` to `auth.docker.io` from `minikube ssh`: `200` in 0.17s).
- After `minikube stop` and `minikube start` the pods come back by themselves: `start` returned after 43s and all 18 pods were Ready 74s later. Backends, events and nginx restart about 3 times meanwhile, because they start before the database and Kafka.

## How to kill it
Take the app down and keep the cluster (this also deletes the database volume, so the data is gone). Instances are not in `k8s/`, so delete them first:

```bash
kubectl delete pod,svc -l aurelius.instance
kubectl delete -f k8s/
kubectl delete secret db-secret grpc-server-secret grpc-client-secret
kubectl delete configmap db-schema
```

Pause the whole cluster, or delete it with everything in it:

```bash
minikube stop
minikube delete
```

Checked with 2 live instances: the first command deleted both pods and both Services. It does not touch the database, so the rows stay `active` (and count towards the maximum of 5) until they expire or you destroy them in the UI.

`certs/` stays on disk, and `setup.sh` reuses it (delete the folder to get new certificates).

`minikube start` brings a stopped cluster back with its ports. `bash setup.sh` after a `minikube delete` creates it again.

## Architecture

```
 browser --> localhost:8080 --> frontend              NodePort 8080, static pages
         --> localhost:8000 --> nginx-gateway         NodePort 8000, reverse proxy, CORS (HTTP, no TLS)
                                      |
                                      v
                                api-service:8080      REST -> gRPC
                                      |  gRPC, mTLS (1)
                                      v
                                nginx-gateway:9000    mTLS in, grpc_pass grpcs://, 1s connect timeout
                                      |  mTLS (2), headless Services, resolved with `resolve`
        +-----------------------------+-----------------------------+
        v                             v                             v
  backend-get  x3 pods         backend-post x3 pods          backend-put x3 pods     :50051 (mTLS)
        |                             |  (publish)                  |  (publish)     :50052 (health, plain)
        |                             |        (put calls get through :9000, mTLS (3))
        v                             v                             v
  db:5432 (PVC db-data)         kafka:9092  (instances.created, instances.status-updated)
        ^                             |
        |                             +--> events-history x2 pods (group history-service)
        +-----------------------------+--> events-audit   x2 pods (group audit-service)

  backend-post / backend-put --> Kubernetes API (ServiceAccount instance-manager)
                                      |  create / delete
                                      v
  aurelius-instance-<id>: Pod (http-echo :5678) + Service LoadBalancer, nodePort <port> in 10000-10100
        ^
        +-- browser --> localhost:<port>   (published by minikube --ports)

 mTLS (TLS 1.3, client certificate required): (1) api-service -> nginx :9000, (2) nginx -> backends :50051,
 (3) backend-put -> nginx :9000. Everything else (HTTP on :8000, Postgres, Kafka) is plain text.
 pods Ready = readiness probe gRPC 5s/2s on port 50052 of the 3 backends (plain-text health server). No Consul, no Docker socket.
```

10 Deployments, 18 pods, 8 images (5 built from this repo, plus `postgres:16-alpine`, `apache/kafka:3.8.0` and `hashicorp/http-echo` for the instances). Each live instance adds 1 Pod and 1 Service (up to 5), created at runtime and not part of `k8s/`.

## Modules

| Module | Kubernetes object(s) | Notes |
|---|---|---|
| Frontend | Deployment `frontend` (1 pod), NodePort 8080 | Static HTML + nginx, two pages: challenges (`/`) and admin (`/admin.html`). See [Frontend](#frontend). |
| Gateway + load balancer | Deployment `nginx-gateway` (1 pod), NodePort 8000 (HTTP) and 30900 (gRPC, not published) | Plain nginx with `nginx-gateway/nginx.conf`. Port 8000 serves the REST API (HTTP), port 9000 balances gRPC and needs a client certificate. |
| API service | Deployment `api-service` (1 pod), ClusterIP 8080 | Receives the frontend's REST calls and calls the backends over gRPC (mTLS) through `nginx-gateway:9000`. MVC. |
| Backends | Deployments `backend-get`, `backend-post`, `backend-put` (3 pods each), headless Services of the same name | gRPC with mTLS on port 50051, plain-text health on 50052. One image, role set by `ROLE`, worker id set to the pod name. post and put publish events to Kafka. post and put also call the Kubernetes API through `backend/kubex` (ServiceAccount `instance-manager`). MVC. |
| Message broker | Deployment `kafka` (1 pod), ClusterIP 9092 | Apache Kafka 3.8, single node, KRaft (no Zookeeper). No volume. Only reachable inside the cluster, as `kafka:9092`. |
| Events service | Deployments `events-audit` and `events-history` (2 pods each) | Kafka consumers. One image, role set by `ROLE`: `audit` logs every event, `history` writes it to `instance_history`. MVC. |
| Database | Deployment `db` (1 pod), PVC `db-data` (1Gi), ClusterIP 5432 | Tables created from `schema.sql` (ConfigMap `db-schema`) on first start. Credentials in the Secret `db-secret`. Seeds 6 challenges, no instances. |
| Certificates | `certs.sh`, Secrets `grpc-server-secret` and `grpc-client-secret` | Generates `certs/` (CA, server and client certificates). `setup.sh` runs it and creates the Secrets. See [mTLS](#mtls). |
| Manifests | `k8s/` | One YAML per component: `db`, `kafka`, `backend`, `events`, `api-service`, `nginx-gateway`, `frontend`, plus `rbac` (ServiceAccount, Role and RoleBinding `instance-manager`). |
| Instances | One Pod + one Service `aurelius-instance-<id>` each, created at runtime | See [Instances](#instances). |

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

Each backend only registers the RPC of its role. nginx routes by RPC path (`location /aurelius.InstanceService/GetInstance` -> `get_pool`) with `grpc_pass`. The answering worker comes back in the `x-worker-id` response header. All of it travels over mTLS, see [mTLS](#mtls).

Communication between services: before updating, `UpdateStatus` and `RenewInstance` call `GetInstance` on the get service through `nginx-gateway:9000` to check the instance exists. If it doesn't, it returns `NotFound` without touching the database.

Generated code lives in `backend/proto_gen` and `api-service/proto_gen`. To regenerate it you need `protoc`, `protoc-gen-go` and `protoc-gen-go-grpc`, then run `make generate_proto_code_grpc`. Without installing anything:

```bash
MSYS_NO_PATHCONV=1 docker run --rm -v "$PWD:/src" -w /src golang:1.27-alpine sh -c "apk add -q protobuf protobuf-dev make && go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12 && go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest && make generate_proto_code_grpc"
```

## mTLS

The three gRPC connections use mTLS (TLS 1.3, both sides present a certificate), like `K8_Lab` in the class repo. One CA signs one server certificate and one client certificate.

| Connection | Client | Server | How |
|---|---|---|---|
| (1) api-service -> nginx :9000 | api-service (`grpc.NewClient` with `loadClientTLSCredentials()`) | nginx-gateway | `listen 9000 ssl`, `ssl_verify_client on`, `ssl_protocols TLSv1.3`. |
| (2) nginx :9000 -> backend pods :50051 | nginx-gateway | the backends (`loadServerTLSCredentials()`, `RequireAndVerifyClientCert`) | `grpc_pass grpcs://<pool>`, `grpc_ssl_verify on`, `grpc_ssl_protocols TLSv1.3`, and `grpc_ssl_name backend-<role>` in each `location`. |
| (3) backend-put -> nginx :9000 | backend-put (the check of `UpdateStatus` and `RenewInstance`) | nginx-gateway | Same as (1). |

Not encrypted, on purpose (same scope as the class, which only covers gRPC):

| Hop | Why it stays plain |
|---|---|
| browser -> nginx :8000 -> api-service:8080 (HTTP) | Out of scope. The browser keeps using `http://localhost:8000`. |
| backends and history -> Postgres, post / put / events -> Kafka | Out of scope (`sslmode=disable`, `PLAINTEXT` listener). |
| post and put -> Kubernetes API | Already HTTPS (ServiceAccount token and CA), it is not mTLS. |
| kubelet -> backends :50052 | The health port. See below. |

nginx ends the mTLS of the client and starts a new one towards the pod: two TLS connections per request. That keeps the `location` per RPC, so the routing to `get_pool`, `post_pool` and `put_pool` did not change. `grpc_ssl_name` is needed because nginx connects to pod IPs and would otherwise verify the certificate against the upstream name (`get_pool`), which is not in the SANs.

| File in `certs/` | CN | SANs | Used by | Secret (keys `tls.crt`, `tls.key`, `ca.crt`) | Mounted at |
|---|---|---|---|---|---|
| `ca.crt`, `ca.key` | `MyK8sCA` | | Signs the other two. `ca.crt` is in both Secrets. `ca.key` stays on disk and is in no Secret. | | |
| `server.crt`, `server.key` | `grpc-server-service` | `nginx-gateway`, `backend-get`, `backend-post`, `backend-put` (each short and `.default.svc.cluster.local`), `localhost`, `host.docker.internal`, `127.0.0.1` | the 3 backends and nginx-gateway (as server) | `grpc-server-secret` | `/etc/ssl/certs/grpc` |
| `client.crt`, `client.key` | `grpc-client` | none | api-service, backend-put and nginx-gateway (as client) | `grpc-client-secret` | `/etc/ssl/certs/grpc-client` |

- RSA 4096 / 3650 days for the CA, RSA 2048 / 365 days for the other two (the class values). No rotation.
- Only that the client certificate is signed by the CA is checked. There is no list of allowed CNs, and the three clients share one certificate: anything with a certificate signed by the CA can call any server, including a backend directly.
- `grpc.NewClient` does not connect when it is created. A wrong client certificate does not stop the pod at start, it fails at the first RPC. The pods exit at start if a certificate file cannot be read (`log.Fatalf` in the code, not tested).
- The kubelet cannot present a client certificate in a probe, so with `RequireAndVerifyClientCert` a probe on 50051 would never pass. Each backend runs a second gRPC server on `:50052`, without TLS, that only serves `grpc.health.v1` (the same health server as 50051). The readiness probe points to it. The `Service`s only expose 50051.
- Changed Secrets do not restart pods. To make new certificates (the CA changes too, so all of them must be replaced) run, from the root of the project:

```bash
bash certs.sh
kubectl create secret generic grpc-server-secret --from-file=tls.crt=certs/server.crt --from-file=tls.key=certs/server.key --from-file=ca.crt=certs/ca.crt --dry-run=client -o yaml | kubectl apply -f -
kubectl create secret generic grpc-client-secret --from-file=tls.crt=certs/client.crt --from-file=tls.key=certs/client.key --from-file=ca.crt=certs/ca.crt --dry-run=client -o yaml | kubectl apply -f -
for deploy in backend-get backend-post backend-put api-service nginx-gateway; do kubectl rollout restart deploy/$deploy; done
for deploy in backend-get backend-post backend-put api-service nginx-gateway; do kubectl rollout status deploy/$deploy; done
```

Measured: that took 9s, and `/challenges` and `/instances` answered `200` 15s later. `setup.sh` does the same, because it restarts everything.

### Demo: without a certificate, and with one

Keep the port-forward of [grpcurl tests](#grpcurl-tests) running (`kubectl port-forward svc/nginx-gateway 19000:9000`). `host.docker.internal` is one of the SANs, so grpcurl verifies the server without `-insecure`.

Without a client certificate (only the CA to verify the server):

```bash
MSYS_NO_PATHCONV=1 docker run --rm -v "$PWD/proto:/proto" -v "$PWD/certs:/certs" fullstorydev/grpcurl -cacert /certs/ca.crt -import-path /proto -proto instance.proto host.docker.internal:19000 aurelius.InstanceService/ListChallenges
```
```
ERROR:
  Code: Internal
  Message: unexpected HTTP status code received from server: 400 (Bad Request); transport: received unexpected content-type "text/html"
```

nginx finishes the TLS 1.3 handshake and then refuses the request with `400` (`ssl_verify_client on`), which is why the client sees an HTTP error and not a TLS one. The access log shows `"POST /aurelius.InstanceService/ListChallenges HTTP/2.0" 400`.

Without TLS at all:

```bash
MSYS_NO_PATHCONV=1 docker run --rm -v "$PWD/proto:/proto" fullstorydev/grpcurl -plaintext -import-path /proto -proto instance.proto host.docker.internal:19000 aurelius.InstanceService/ListChallenges
```
```
Failed to dial target host "host.docker.internal:19000": context deadline exceeded
```

It takes about 10s, because grpcurl keeps retrying. To see the real reason, add `-e GRPC_GO_LOG_SEVERITY_LEVEL=info` to `docker run` (it prints a lot, the line is `grpc: addrConn.createTransport failed to connect ... error reading server preface: http2: frame too large`).

With the client certificate:

```bash
MSYS_NO_PATHCONV=1 docker run --rm -v "$PWD/proto:/proto" -v "$PWD/certs:/certs" fullstorydev/grpcurl -cacert /certs/ca.crt -cert /certs/client.crt -key /certs/client.key -import-path /proto -proto instance.proto host.docker.internal:19000 aurelius.InstanceService/ListChallenges
```
```
{
  "challenges": [
    {
      "id": 1,
      "name": "Echo Chamber",
      "description": "The server only repeats what it was told. Launch it and see what it says."
    },
    ...
  ]
}
```

Cut after 1 of the 6 challenges. The three commands ran one after the other on the same port-forward, which survived the rejected ones.

Measured when it was added (one run each):

| What | Result |
|---|---|
| A backend pod directly (port-forward to `deploy/backend-get` 50051), `-cacert` only | Rejected in the handshake: `error reading server preface: remote error: tls: certificate required` (with `GRPC_GO_LOG_SEVERITY_LEVEL=info`; without it, `context deadline exceeded`). With the client certificate: `NotFound` for a missing id. That port-forward died with `broken pipe` after a rejected connection, so restart it for each test. |
| 50 `GET /challenges` through `localhost:8000`, 3 runs, before (only nginx -> backends encrypted) and after (all 3 connections) | Medians 210.8 / 211.0 / 211.0 ms, max 216.6 ms, before. Medians 209.8 / 210.4 / 210.3 ms, max 220.2 ms, after. |
| The same 50 calls from inside the cluster (`curl` in the nginx pod to `api-service:8080`), 3 runs, after | Medians 26.8 / 27.1 / 27.0 ms, max 27.9 ms. Before the change the same measure gave 26.8 / 27.2 / 27.3 ms. The ~210 ms of the first rows is the way into minikube from Windows, it is the same before and after. |
| Switching on the certificates under load (nginx, api-service and put restarted together, a round of `GET /challenges` and `PUT /instance/update-status` on an active instance, 175 rounds in 100s) | `GET /challenges`: `200` every time. `update-status` (it goes through connection (3)): 3 of the 175 failed, one with no answer and two `502`, between 10:54:42 and 10:54:51. The nginx log shows `upstream timed out ... while connecting` to the IPs of the old put pods, no TLS errors. The manifests were applied and then restarted, so nginx rolled twice. |

## Instances

post and put create and delete instances by calling the Kubernetes API with raw HTTP (`backend/kubex`, no client-go), authenticated with the token of the ServiceAccount `instance-manager`. The token is read from its file on every request (it rotates) and TLS is checked against the ServiceAccount's CA.

Per instance (namespace `default`):

| Object | Name | What it is |
|---|---|---|
| Pod | `aurelius-instance-<id>` | `hashicorp/http-echo:latest`, `-text=Hello from <challenge name>`, port 5678, `imagePullPolicy: IfNotPresent`, label `aurelius.instance=<id>`. |
| Service | `aurelius-instance-<id>` | `type: LoadBalancer`, `port` = `nodePort` = the instance's port (10000-10100), `targetPort: 5678`, same label as selector. |

Inspect them: `kubectl get pod,svc -l aurelius.instance`. `EXTERNAL-IP` stays `<pending>` forever because there is no `minikube tunnel`. That is normal: traffic enters through the `nodePort`, and `minikube start --ports` publishes 10000-10100 on `localhost`.

| Action | What happens | Measured |
|---|---|---|
| Create | The database picks the lowest free port in 10000-10100. The post pod creates the Pod and the Service and polls the Pod every 500 ms until it is Ready (30s timeout). Then it publishes `instances.created`. If anything fails, or the 30s pass, it deletes the Pod and the Service and the row and answers `500 Failed to start container`. | 792, 796, 1282, 1289 and 1296 ms (5 creates). |
| Link answers | The create answers when the Pod is Ready, not when the port is open. | First `200` on the port 370, 385 and 668 ms after the create answered. In one other run `curl` right after the answer got nothing. |
| Renew | `expires_at = now + 3600s`, only active, at most 5 times. The Pod is not touched. | |
| Inactive / Destroy | Deletes the Service, then the Pod (`gracePeriodSeconds=5`), then sets the row inactive and publishes `instances.status-updated`. A `404` from Kubernetes counts as success. Inactive is final. | The API answered in 273-316 ms. The Pod and the Service were gone 0.9-1.2s after the request (measured by polling `kubectl`, so an upper bound). For a moment the Pod shows `Error` while it terminates. |
| Auto-clean | Every 10s each of the 3 put pods looks for expired active instances and removes them like Inactive, without publishing an event. | 1s, 2.3s and 6s after forcing `expires_at` (at most 10s). |
| Maximum | 5 active instances, counted in the database. The 6th answers `500 Max container count exceeded`. | |
| Ports | After destroying the instance on 10000, the next create got 10000 again. | |

Permissions (`k8s/rbac.yaml`, Role `instance-manager`, only post and put use the ServiceAccount):

| Resource | Verbs granted | Used by `kubex` for |
|---|---|---|
| `pods` | `create`, `get`, `delete`, `list` | `create` the Pod, `get` to poll Ready, `delete` it. |
| `services` | `create`, `get`, `delete`, `list` | `create` and `delete` the Service. |

`list` on both and `get` on `services` are granted but the code does not call them. `kubectl auth can-i create deployments --as=system:serviceaccount:default:instance-manager` answers `no`.

Failure tests (one run each):

| Test | Result |
|---|---|
| `kubectl delete rolebinding instance-manager`, then create | `500 Failed to start container` in 260 ms. The logs show `403 ... cannot create resource "pods"`, and then another `403` when the rollback tried to delete the Service. The row was removed and the number of active rows did not change. |
| Same, then set an active instance inactive | `500 Failed to remove container`, the row stays `active`. |
| Same, then force an instance to expire | The 3 put pods each logged `Failed to remove container ... 403` every 10s (10 lines in 34s) and the row stayed `active`. After `kubectl apply -f k8s/rbac.yaml` it became `inactive` 5s later, and a create answered `200` again. |
| `kubectl delete pod aurelius-instance-N` by hand | The link stops answering (`curl` exit 52), the Service stays and the row stays `active`. Destroy in the UI then works (the `404` of the Pod counts as success): the Service is deleted and the row is `inactive`. |
| 3 instances forced to expire at once | All 3 were cleaned in the same tick, logged by one put pod. In the 3 forced expiries only one put pod ever logged each instance, so no duplicate removal was seen. With the Docker version the second pod logged `409`. That can still happen if two pods tick close together, because the 3 tickers are not synchronized. |
| 5 active + a 6th | `500 Max container count exceeded`, in `curl` and in the modal. |

Not tested: the 30s Ready timeout (it needs the image missing from the node), and a Pod whose container dies by itself (`restartPolicy: Always`, so Kubernetes restarts it, which Docker did not).

Limits:

- Rows and Pods are not reconciled. Deleting a Pod by hand, or `kubectl delete pod,svc -l aurelius.instance`, leaves the row `active` until it expires or is destroyed.
- The maximum of 5 is a count followed by an insert, not atomic. Not reproduced.
- Failed creates leave gaps in the id sequence.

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
| `instances.created` | post backends, after `CreateInstance` and its Pod is Ready | 3 | instance id | `InstanceEvent` (JSON) |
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

Creating or destroying an instance in the UI produces events by itself. To produce one by hand (the key is the instance id, before the first `:`):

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
| Health | The readiness probe is a gRPC health check (`grpc.health.v1`) on port 50052, the plain-text health port (50051 needs a client certificate, which a probe cannot send), every 5s with a 2s timeout. Only Ready pods are listed in the Service's EndpointSlice (`kubectl get endpointslices -l kubernetes.io/service-name=backend-get`). |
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

The two rows about deleted pods were measured with `grpc_connect_timeout 1s`. The other rows were measured before it was added and not repeated. None of the rows were repeated after mTLS, except the Demo steps 10, 11 and 12 below.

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

gRPC is not published (port 9000 is blocked on this host) and it needs a client certificate. Open it with `kubectl port-forward svc/nginx-gateway 19000:9000`, call it with the certificates in `certs/` (see [mTLS](#mtls) and [grpcurl tests](#grpcurl-tests)), and see [gRPC](#grpc) for the contract.

## grpcurl tests

The gateway's gRPC port is not published to Windows (9000 is blocked), so forward it. Keep this running in a second terminal while you test:

```bash
kubectl port-forward svc/nginx-gateway 19000:9000
```

Run from the root of the project, in Git Bash, after `setup.sh` (it creates `certs/`). `grpcurl` runs from its Docker image and reaches the forwarded port through `host.docker.internal`. Define it once in the terminal you test from. It mounts `certs/` and presents the client certificate on every call:

```bash
grpcurl() { MSYS_NO_PATHCONV=1 docker run --rm -v "$PWD/proto:/proto" -v "$PWD/certs:/certs" fullstorydev/grpcurl -cacert /certs/ca.crt -cert /certs/client.crt -key /certs/client.key "$@"; }
```

The server has no reflection, so every call passes the proto file. Without the certificates every call is rejected, see [mTLS](#demo-without-a-certificate-and-with-one).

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

This one reads the proto file and does not connect to the server.

### 2. ListChallenges

```bash
grpcurl -import-path /proto -proto instance.proto host.docker.internal:19000 aurelius.InstanceService/ListChallenges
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

Tests 3 to 9 need a live instance, so run them in order on a database without instances: the commands use `"id": 1`.

### 3. CreateInstance

```bash
grpcurl -import-path /proto -proto instance.proto -d '{"challenge_id": 1}' host.docker.internal:19000 aurelius.InstanceService/CreateInstance
```
```
{
  "id": 1,
  "name": "Echo Chamber",
  "status": "active",
  "port": 10000,
  "expiresAt": "2026-12-01T18:08:00Z",
  "challengeId": 1
}
```

`curl -s localhost:10000` answers `Hello from Echo Chamber` (1s after the create in this run). A `curl` sent right after the create can answer nothing: the port opens about half a second after the Pod is Ready. grpcurl hides fields with their zero value, like `renewCount: 0`.

### 4. GetInstance, showing the worker that answered

```bash
grpcurl -v -import-path /proto -proto instance.proto -d '{"id": 1}' host.docker.internal:19000 aurelius.InstanceService/GetInstance
```
```
Response headers received:
content-type: application/grpc
date: Tue, 01 Dec 2026 17:08:03 GMT
server: nginx/1.31.10
x-worker-id: backend-get-59b7449b46-sqq7j

Response contents:
{
  "id": 1,
  "name": "Echo Chamber",
  "status": "active",
  "port": 10000,
  "expiresAt": "2026-12-01T18:08:00Z",
  "challengeId": 1
}
```

Run it again and `x-worker-id` changes between the 3 get pods (the next two runs answered `backend-get-59b7449b46-8xh2h` and `backend-get-59b7449b46-9frqk`). The header crosses both TLS connections of nginx.

### 5. ListInstances

```bash
grpcurl -import-path /proto -proto instance.proto host.docker.internal:19000 aurelius.InstanceService/ListInstances
```
```
{
  "instances": [
    {
      "id": 1,
      "name": "Echo Chamber",
      "status": "active",
      "port": 10000,
      "expiresAt": "2026-12-01T18:08:00Z",
      "challengeId": 1
    }
  ]
}
```

### 6. RenewInstance

```bash
grpcurl -import-path /proto -proto instance.proto -d '{"id": 1}' host.docker.internal:19000 aurelius.InstanceService/RenewInstance
```
```
{
  "id": 1,
  "name": "Echo Chamber",
  "status": "active",
  "port": 10000,
  "expiresAt": "2026-12-01T18:08:05Z",
  "renewCount": 1,
  "challengeId": 1
}
```

### 7. UpdateStatus to inactive (put calls get, then removes the Service and the Pod)

```bash
grpcurl -import-path /proto -proto instance.proto -d '{"id": 1, "status": "inactive"}' host.docker.internal:19000 aurelius.InstanceService/UpdateStatus
```
```
{
  "id": 1,
  "name": "Echo Chamber",
  "status": "inactive",
  "port": 10000,
  "expiresAt": "2026-12-01T18:08:05Z",
  "renewCount": 1,
  "challengeId": 1
}
```

The put pod that answered logs `Instance 1 exists, checked by read worker [backend-get-59b7449b46-9frqk]` and `Instance 1 inactive, container removed` (`kubectl logs -l app=backend-put --prefix`). That check is connection (3). `kubectl get pod,svc -l aurelius.instance=1` is empty about a second later (right after the answer the Pod can still show `Error` while it terminates).

### 8. Reactivating or renewing an inactive instance

```bash
grpcurl -import-path /proto -proto instance.proto -d '{"id": 1, "status": "active"}' host.docker.internal:19000 aurelius.InstanceService/UpdateStatus
grpcurl -import-path /proto -proto instance.proto -d '{"id": 1}' host.docker.internal:19000 aurelius.InstanceService/RenewInstance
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
grpcurl -import-path /proto -proto instance.proto -d '{"id": 1, "status": "x"}' host.docker.internal:19000 aurelius.InstanceService/UpdateStatus
```
```
ERROR:
  Code: InvalidArgument
  Message: Invalid status
```

### 10. CreateInstance for a missing challenge

```bash
grpcurl -import-path /proto -proto instance.proto -d '{"challenge_id": 99}' host.docker.internal:19000 aurelius.InstanceService/CreateInstance
```
```
ERROR:
  Code: NotFound
  Message: Challenge not found
```

### 11. GetInstance on a missing instance

```bash
grpcurl -import-path /proto -proto instance.proto -d '{"id": 999999}' host.docker.internal:19000 aurelius.InstanceService/GetInstance
```
```
ERROR:
  Code: NotFound
  Message: Instance not found
```

### 12. UpdateStatus on a missing instance

The `NotFound` comes from the get service, the put service never touches the database or Kubernetes.

```bash
grpcurl -import-path /proto -proto instance.proto -d '{"id": 999999, "status": "inactive"}' host.docker.internal:19000 aurelius.InstanceService/UpdateStatus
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
grpcurl -import-path /proto -proto instance.proto -d '{"id": 1}' host.docker.internal:19000 aurelius.InstanceService/GetInstance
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
grpcurl host.docker.internal:19000 list
```
```
Failed to list services: server does not support the reflection API
```

The call is authenticated (it carries the certificates through the function above), so this is the server's answer and not a TLS error.

## Demo

Timings were measured on this cluster, one run each unless said otherwise. The commands run from the root of the project in Git Bash.

1. Open <http://localhost:8080>. There are 6 challenge cards.
2. Click **Echo Chamber**, then **Launch an instance**. The modal shows the id, the link, the port, the time left and `0/5`. Creating took 0.8-1.3s (5 creates).
3. `curl -s localhost:10000` answers `Hello from Echo Chamber`. Right after the create answered, the first `200` came 0.4-0.7s later.
4. Open **Admin**. The instance is listed with its link, and "Workers that answered" shows pod names (`backend-post-...`, `backend-get-...`).
5. `kubectl get pod,svc -l aurelius.instance -o wide` shows the Pod `Running 1/1` and the Service `LoadBalancer` with `EXTERNAL-IP <pending>` and `10000:10000/TCP`.
6. Click **Renew this instance**. It shows `1/5` and the time goes back to 59m.
7. Click **Destroy this instance**. The modal goes back to "Launch an instance". The API answered in 280 ms, the Pod and the Service were gone 1.2s later and `curl -s localhost:10000` fails (exit 52).
8. Launch 5 different challenges, then a 6th: the modal shows `500 Max container count exceeded`. `kubectl get svc -l aurelius.instance` lists the 5 Services, on ports 10000-10004.
9. Force an expiry, using the id of one of your instances:
   ```bash
   MSYS_NO_PATHCONV=1 kubectl exec deploy/db -- psql -U adm1n -d aurelius -c "UPDATE instances SET expires_at = now() WHERE id = 3"
   ```
   The row became `inactive` and its Pod and Service were gone 2.3s later (1s and 6s in two other runs, at most 10s). One put pod logged `Instance 3 expired, container removed`.
10. Delete a get pod while something keeps calling the API:
    ```bash
    POD=$(kubectl get pods -l app=backend-get -o jsonpath='{.items[0].metadata.name}')
    kubectl delete pod $POD --wait=false
    kubectl get pods -l app=backend-get
    ```
    The 3 pods were Ready again after 1.8s. In a loop of 100 `curl /instances` calls every 0.2s (run with mTLS), 99 answered `200` and 1 answered `502` after 1.2s: the call that landed on the dead address, cut by `grpc_connect_timeout 1s`. Nothing hung. An earlier run, before mTLS, gave 100 `200` with 3 of them taking 1.2s: it varies from run to run.
11. Scale get to 0 and back:
    ```bash
    kubectl scale deploy/backend-get --replicas=0
    sleep 12
    curl -s -o /dev/null -w "%{http_code} in %{time_total}s\n" localhost:8000/instances
    kubectl scale deploy/backend-get --replicas=3
    ```
    With get at 0, `/instances` answered `502` in 0.21s. After scaling back, the first `200` came 5.9s later (4.4s before mTLS, one run each).
12. Scale api-service to 0 and back:
    ```bash
    kubectl scale deploy/api-service --replicas=0
    curl -s -o /dev/null -w "%{http_code} in %{time_total}s\n" localhost:8000/instances
    kubectl scale deploy/api-service --replicas=1
    ```
    `502` in 0.21s. After scaling back, the first `200` came 1.1s later (0.7s before mTLS, one run each).
13. mTLS, rejected and accepted. With `kubectl port-forward svc/nginx-gateway 19000:9000` running, run the three commands of [Demo: without a certificate, and with one](#demo-without-a-certificate-and-with-one). Without the client certificate nginx answers `400 (Bad Request)`, with `-plaintext` the call times out after about 10s, and with the certificate `ListChallenges` returns the 6 challenges. The frontend keeps working over plain HTTP at the same time (steps 1-9).
14. Where the certificates are:
    ```bash
    kubectl get secret grpc-server-secret grpc-client-secret
    MSYS_NO_PATHCONV=1 kubectl exec deploy/backend-get -- ls /etc/ssl/certs/grpc
    kubectl get deploy backend-get -o jsonpath='{.spec.template.spec.containers[0].readinessProbe.grpc.port}'
    ```
    Both Secrets have 3 keys, the pod lists `ca.crt`, `tls.crt` and `tls.key`, and the readiness probe is on `50052`.
15. `kubectl logs -l app=events-audit --prefix --tail=3`. Each event shows up in one of the two audit pods, for example `[audit] instances.created instance=4 name="Port Hopper" status=active by worker backend-post-644dd7f8b4-cd7qz (partition=1 offset=6)`.
16. Query `instance_history` (see [Inspecting it](#inspecting-it)). The same events are there (13 rows in this run): created and inactive events, with the pod name as `worker_id`. Auto-clean (step 9) publishes nothing.
17. Stop history, create instances, bring it back:
    ```bash
    kubectl scale deploy/events-history --replicas=0
    for ch in 1 2 3; do curl -s -X POST localhost:8000/instance/create -H 'Content-Type: application/json' -d "{\"challenge_id\":$ch}"; done
    kubectl scale deploy/events-history --replicas=2
    ```
    With history at 0 and 3 instances created, `instance_history` stayed at 13 rows. Once it was back at 2 pods it reached 16 rows in 0.65s.
18. Clean up: `kubectl delete pod,svc -l aurelius.instance` removes the Pods and Services and leaves their rows `active` until they expire, so destroy them in the UI first (see [How to kill it](#how-to-kill-it)).
