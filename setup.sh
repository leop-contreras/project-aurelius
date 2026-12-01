#!/bin/bash

if ! command -v docker > /dev/null 2>&1; then
  echo "docker not found"
  exit 1
fi

if ! docker info > /dev/null 2>&1; then
  echo "docker is installed but not running"
  exit 1
fi

if ! command -v minikube > /dev/null 2>&1; then
  echo "minikube not found"
  exit 1
fi

if ! command -v kubectl > /dev/null 2>&1; then
  echo "kubectl not found"
  exit 1
fi

if ! minikube status > /dev/null 2>&1; then
  echo "Creating the cluster..."
  minikube start --driver=docker --memory=6g --cpus=4 \
    --extra-config=apiserver.service-node-port-range=3000-32767 \
    --ports=127.0.0.1:3000:3000,127.0.0.1:8000:8000,127.0.0.1:8080:8080,127.0.0.1:10000-10100:10000-10100
fi

echo "Removing old instances..."
kubectl delete pod,svc -l aurelius.instance

echo "Loading instance image..."
docker pull hashicorp/http-echo:latest
minikube image load hashicorp/http-echo:latest

echo "Loading observability images..."
docker pull grafana/otel-lgtm:0.41.2
minikube image load grafana/otel-lgtm:0.41.2
docker pull grafana/alloy:v1.22.0
minikube image load grafana/alloy:v1.22.0

echo "Creating the certificates..."
if [ ! -f certs/ca.crt ]; then
  bash certs.sh
fi
kubectl create secret generic grpc-server-secret --from-file=tls.crt=certs/server.crt --from-file=tls.key=certs/server.key --from-file=ca.crt=certs/ca.crt --dry-run=client -o yaml | kubectl apply -f -
kubectl create secret generic grpc-client-secret --from-file=tls.crt=certs/client.crt --from-file=tls.key=certs/client.key --from-file=ca.crt=certs/ca.crt --dry-run=client -o yaml | kubectl apply -f -

echo "Building images..."
for image in backend api-service events-service nginx-gateway frontend; do
  minikube image build -t aurelius-$image:latest ./$image
done

echo "Creating the secret, the schema and the dashboards..."
kubectl create secret generic db-secret --from-literal=POSTGRES_USER=adm1n --from-literal=POSTGRES_PASSWORD=adm1n --from-literal=POSTGRES_DB=aurelius --dry-run=client -o yaml | kubectl apply -f -
kubectl create configmap db-schema --from-file=schema.sql --dry-run=client -o yaml | kubectl apply -f -
kubectl create configmap grafana-dashboards --from-file=k8s/dashboards/ --dry-run=client -o yaml | kubectl apply -f -

echo "Starting postgres and kafka..."
kubectl apply -f k8s/db.yaml -f k8s/kafka.yaml
kubectl rollout status deploy/db deploy/kafka --timeout=300s

echo "Starting the services..."
kubectl apply -f k8s/
for deploy in backend-get backend-post backend-put events-audit events-history api-service nginx-gateway frontend; do
  kubectl rollout restart deploy/$deploy
done
for deploy in backend-get backend-post backend-put events-audit events-history api-service nginx-gateway frontend otel-lgtm; do
  kubectl rollout status deploy/$deploy --timeout=300s
done

echo ""
echo "Checking middleware..."
curl -s http://localhost:8000/status
echo ""

echo ""
echo "Testing endpoints..."
curl -s "http://localhost:8000/instances"
echo ""

echo ""
echo "Done. Open http://localhost:8080"
