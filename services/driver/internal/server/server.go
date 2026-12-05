package server

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/xerdin442/wayfare/services/driver/internal/service"
	pb "github.com/xerdin442/wayfare/shared/pkg"
	"github.com/xerdin442/wayfare/shared/tracing"
	"google.golang.org/grpc"
)

type Server struct {
	grpcServer *grpc.Server
}

func New(opts ...grpc.ServerOption) *Server {
	return &Server{
		grpcServer: grpc.NewServer(append(tracing.WithTracingInterceptors(), opts...)...),
	}
}

func (s *Server) Start(ctx context.Context, svc *service.DriverService, port int) error {
	// Create listener
	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return fmt.Errorf("Failed to listen: %w", err)
	}

	// Register service
	pb.RegisterDriverServiceServer(s.grpcServer, svc)

	log.Info().Msg("Starting gRPC server...")

	// Start server
	errChan := make(chan error, 1)
	go func() {
		if err := s.grpcServer.Serve(lis); err != nil {
			errChan <- err
		}
	}()

	// Shut down when the root context is cancelled
	select {
	case <-ctx.Done():
		s.Shutdown()
		return nil
	case err := <-errChan:
		return fmt.Errorf("Server error: %w", err)
	}
}

func (s *Server) Shutdown() {
	log.Info().Msg("Graceful shutdown initiated")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Graceful stop
	stopped := make(chan struct{})
	go func() {
		s.grpcServer.GracefulStop()
		close(stopped)
	}()

	select {
	case <-ctx.Done():
		log.Warn().Msg("Shutdown timeout, forcing stop...")
		s.grpcServer.Stop()
	case <-stopped:
		log.Info().Msg("Server stopped gracefully")
	}
}
