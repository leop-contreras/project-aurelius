package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log"
	"net/http"
	"os"

	"main/controllers"
	"main/otelx"
	"main/proto_gen"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

func loadClientTLSCredentials() (credentials.TransportCredentials, error) {
	pemServerCA, err := os.ReadFile("/etc/ssl/certs/grpc-client/ca.crt")
	if err != nil {
		return nil, err
	}
	certPool := x509.NewCertPool()
	if !certPool.AppendCertsFromPEM(pemServerCA) {
		return nil, fmt.Errorf("failed to add server CA certificate")
	}

	clientCert, err := tls.LoadX509KeyPair("/etc/ssl/certs/grpc-client/tls.crt", "/etc/ssl/certs/grpc-client/tls.key")
	if err != nil {
		return nil, err
	}

	config := &tls.Config{
		Certificates: []tls.Certificate{clientCert},
		RootCAs:      certPool,
		ServerName:   "nginx-gateway",
		MinVersion:   tls.VersionTLS13,
	}

	return credentials.NewTLS(config), nil
}

func traceIDHeader(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Trace-ID", trace.SpanContextFromContext(r.Context()).TraceID().String())
		next.ServeHTTP(w, r)
	})
}

func main() {
	shutdown := otelx.Setup(context.Background())
	defer shutdown(context.Background())

	creds, err := loadClientTLSCredentials()
	if err != nil {
		log.Fatalf("Failed to load client TLS credentials: %v", err)
	}

	conn, err := grpc.NewClient(os.Getenv("GATEWAY_GRPC_ADDR"), grpc.WithTransportCredentials(creds), grpc.WithStatsHandler(otelgrpc.NewClientHandler()))
	if err != nil {
		log.Fatalf("Failed to create grpc client: %v", err)
	}
	defer conn.Close()

	instanceController := &controllers.InstanceController{Client: proto_gen.NewInstanceServiceClient(conn)}

	http.HandleFunc("GET /instance", instanceController.GetInstanceHandler)
	http.HandleFunc("GET /instances", instanceController.ListInstancesHandler)
	http.HandleFunc("POST /instance/create", instanceController.CreateInstanceHandler)
	http.HandleFunc("PUT /instance/update-status", instanceController.UpdateStatusHandler)
	http.HandleFunc("PUT /instance/renew", instanceController.RenewInstanceHandler)
	http.HandleFunc("GET /challenges", instanceController.ListChallengesHandler)

	log.Println("Server is running on port 8080...")
	log.Fatal(http.ListenAndServe(":8080", otelhttp.NewHandler(traceIDHeader(http.DefaultServeMux), "api-service")))
}
