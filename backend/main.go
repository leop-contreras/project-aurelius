package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"main/controllers"
	"main/events"
	"main/kafkax"
	"main/kubex"
	"main/models"
	"main/otelx"
	"main/proto_gen"

	_ "github.com/lib/pq"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

func loadServerTLSCredentials() (credentials.TransportCredentials, error) {
	pemClientCA, err := os.ReadFile("/etc/ssl/certs/grpc/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("failed to read CA cert: %w", err)
	}
	certPool := x509.NewCertPool()
	if !certPool.AppendCertsFromPEM(pemClientCA) {
		return nil, fmt.Errorf("failed to add client CA certificate")
	}

	serverCert, err := tls.LoadX509KeyPair("/etc/ssl/certs/grpc/tls.crt", "/etc/ssl/certs/grpc/tls.key")
	if err != nil {
		return nil, fmt.Errorf("failed to load server key pair: %w", err)
	}

	config := &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    certPool,
		MinVersion:   tls.VersionTLS13,
	}

	return credentials.NewTLS(config), nil
}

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

func main() {
	shutdown := otelx.Setup(context.Background())

	dbHost := os.Getenv("DB_HOST")
	dbUser := os.Getenv("DB_USER")
	dbPass := os.Getenv("DB_PASSWORD")
	dbName := os.Getenv("DB_NAME")
	dbPort := os.Getenv("DB_PORT")

	debugWorkerID := os.Getenv("DEBUG_WORKER_ID")

	connStr := fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=disable",
		dbHost, dbPort, dbUser, dbPass, dbName)

	db, err := sql.Open("postgres", connStr)
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}

	defer db.Close()

	if err := db.Ping(); err != nil {
		log.Fatalf("Failed to ping database: %v", err)
	}

	instanceModel := &models.InstanceModel{DB: db}
	challengeModel := &models.ChallengeModel{DB: db}
	kubeClient := kubex.NewClient()

	log.Printf("Starting worker %v", debugWorkerID)

	creds, err := loadServerTLSCredentials()
	if err != nil {
		log.Fatalf("TLS setup failed: %v", err)
	}

	grpcServer := grpc.NewServer(grpc.Creds(creds), grpc.StatsHandler(otelgrpc.NewServerHandler()))
	healthServer := health.NewServer()
	healthpb.RegisterHealthServer(grpcServer, healthServer)
	plainServer := grpc.NewServer()
	healthpb.RegisterHealthServer(plainServer, healthServer)

	role := os.Getenv("ROLE")
	switch role {
	case "get":
		proto_gen.RegisterInstanceServiceServer(grpcServer, &controllers.ReadController{InstanceModel: instanceModel, ChallengeModel: challengeModel})
	case "post":
		maxContainers, err := strconv.Atoi(os.Getenv("MAX_CONTAINERS"))
		if err != nil {
			log.Fatalf("Invalid max containers: %v", err)
		}
		writer := kafkax.NewWriter([]string{os.Getenv("KAFKA_BROKER")}, events.TopicInstanceCreated)
		defer writer.Close()
		proto_gen.RegisterInstanceServiceServer(grpcServer, &controllers.WriteController{
			InstanceModel:  instanceModel,
			ChallengeModel: challengeModel,
			Kube:           kubeClient,
			MaxContainers:  maxContainers,
			Events:         writer,
		})
	case "put":
		clientCreds, err := loadClientTLSCredentials()
		if err != nil {
			log.Fatalf("Failed to load client TLS credentials: %v", err)
		}
		conn, err := grpc.NewClient(os.Getenv("GATEWAY_GRPC_ADDR"), grpc.WithTransportCredentials(clientCreds), grpc.WithStatsHandler(otelgrpc.NewClientHandler()))
		if err != nil {
			log.Fatalf("Failed to create grpc client: %v", err)
		}
		defer conn.Close()
		writer := kafkax.NewWriter([]string{os.Getenv("KAFKA_BROKER")}, events.TopicInstanceStatusUpdated)
		defer writer.Close()
		updateController := &controllers.UpdateController{
			InstanceModel: instanceModel,
			Kube:          kubeClient,
			ReadClient:    proto_gen.NewInstanceServiceClient(conn),
			Events:        writer,
		}
		proto_gen.RegisterInstanceServiceServer(grpcServer, updateController)
		_, err = otel.Meter("aurelius").Int64ObservableGauge("aurelius.instances.active",
			metric.WithInt64Callback(func(ctx context.Context, o metric.Int64Observer) error {
				active, err := instanceModel.CountActive()
				if err != nil {
					return err
				}
				o.Observe(int64(active))
				return nil
			}))
		if err != nil {
			log.Printf("Failed to create active instances gauge: %v", err)
		}
		go updateController.AutoClean()
	default:
		log.Fatalf("Unknown role: %s", role)
	}

	lis, err := net.Listen("tcp", ":50051")
	if err != nil {
		log.Fatalf("Failed to listen: %v", err)
	}

	healthLis, err := net.Listen("tcp", ":50052")
	if err != nil {
		log.Fatalf("Failed to listen: %v", err)
	}

	go func() {
		log.Println("Health server is running on port 50052...")
		if err := plainServer.Serve(healthLis); err != nil {
			log.Fatal(err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		log.Printf("Shutting down worker %v", debugWorkerID)
		plainServer.Stop()
		shutdown(context.Background())
		grpcServer.GracefulStop()
	}()

	log.Println("Server is running on port 50051...")
	if err := grpcServer.Serve(lis); err != nil {
		log.Fatal(err)
	}
}
