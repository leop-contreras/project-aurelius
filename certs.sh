export MSYS_NO_PATHCONV=1

mkdir -p certs

# 1. Certificate Authority (CA)
openssl genrsa -out certs/ca.key 4096
openssl req -new -x509 -days 3650 -key certs/ca.key -out certs/ca.crt -subj "/CN=MyK8sCA"

# 2. Server Key & Cert (with K8s Service DNS in SAN)
openssl genrsa -out certs/server.key 2048
openssl req -new -key certs/server.key -out certs/server.csr -subj "/CN=grpc-server-service"
printf "subjectAltName=DNS:nginx-gateway,DNS:nginx-gateway.default.svc.cluster.local,DNS:backend-get,DNS:backend-get.default.svc.cluster.local,DNS:backend-post,DNS:backend-post.default.svc.cluster.local,DNS:backend-put,DNS:backend-put.default.svc.cluster.local,DNS:localhost,DNS:host.docker.internal,IP:127.0.0.1" > certs/server.ext
openssl x509 -req -days 365 -in certs/server.csr \
  -CA certs/ca.crt -CAkey certs/ca.key -CAcreateserial -out certs/server.crt \
  -extfile certs/server.ext

# 3. Client Key & Cert
openssl genrsa -out certs/client.key 2048
openssl req -new -key certs/client.key -out certs/client.csr -subj "/CN=grpc-client"
openssl x509 -req -days 365 -in certs/client.csr \
  -CA certs/ca.crt -CAkey certs/ca.key -CAcreateserial -out certs/client.crt

rm certs/*.csr certs/*.srl certs/*.ext
