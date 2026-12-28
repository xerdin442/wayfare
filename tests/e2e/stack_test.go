//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/xerdin442/wayfare/shared/messaging"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	repoRoot = "../.."

	rootUser       = "e2e"
	rootPassword   = "e2e-password"
	paystackSecret = "e2e-paystack-secret"

	flutterwaveSecret = "e2e-flutterwave-secret"
	flutterwaveHash   = "e2e-flutterwave-hash"
)

// stack is the full set of services, running in its own compose project.
type stack struct {
	t         *testing.T
	env       []string
	mongoURI  string
	amqpURI   string
	gateway   string // host:port
	db        *mongo.Database
	broker    *amqp.Connection
	analytics clickhouse.Conn
}

// startStack builds and starts the services, with every outside API replaced by the
// fake providers. The stack and its volumes are removed when the test ends.
func startStack(t *testing.T, providersPort int) *stack {
	t.Helper()

	providersURL := fmt.Sprintf("http://host.docker.internal:%d", providersPort)
	vars := []string{
		"GATEWAY_PORT=8080",
		"SERVICE_PORT=50051",
		"ENVIRONMENT=development",
		"ROOT_USERNAME=" + rootUser,
		"ROOT_PASSWORD=" + rootPassword,
		"REDIS_URI=redis://:" + rootPassword + "@redis:6379",
		"MONGO_URI=mongodb://" + rootUser + ":" + rootPassword + "@mongodb:27017",
		"AMQP_URI=amqp://" + rootUser + ":" + rootPassword + "@rabbitmq:5672",
		"CLICKHOUSE_URI=clickhouse:9000",
		"TRACE_COLLECTOR_ENDPOINT=localhost:4318",
		"JWT_SECRET=e2e-jwt-secret",
		"FRONTEND_URL=localhost",
		"CLOUDINARY_NAME=unused",
		"CLOUDINARY_SECRET=unused",
		"CLOUDINARY_API_KEY=unused",
		"PAYSTACK_SECRET_KEY=" + paystackSecret,
		"PAYSTACK_API_URL=" + providersURL,
		"FLUTTERWAVE_VERIF_HASH=" + flutterwaveHash,
		"FLUTTERWAVE_SECRET_KEY=" + flutterwaveSecret,
		"FLUTTERWAVE_API_URL=" + providersURL,
		"OPENWEATHER_API_KEY=unused",
		"OPENWEATHER_API_URL=" + providersURL,
		"OSRM_API_URL=" + providersURL,
	}

	envFile := filepath.Join(t.TempDir(), "e2e.env")
	if err := os.WriteFile(envFile, []byte(strings.Join(vars, "\n")), 0o600); err != nil {
		t.Fatalf("failed to write env file: %v", err)
	}

	// Compose prefers the shell's variables over the env file, so set them there too
	s := &stack{t: t, env: append(append(os.Environ(), vars...), "E2E_ENV_FILE="+envFile)}

	s.compose("down", "--volumes", "--remove-orphans")
	t.Cleanup(func() {
		if t.Failed() {
			logs, _ := s.command("logs", "--no-color", "--tail", "40",
				"api-gateway", "trip-service", "driver-service", "rider-service", "payment-service").CombinedOutput()
			t.Logf("service logs:\n%s", logs)
		}
		s.compose("down", "--volumes", "--remove-orphans")
	})

	// The gateway waits for everything the test needs. Jaeger and Prometheus stay off
	s.compose("up", "--detach", "--build", "--wait", "api-gateway")

	s.gateway = s.address("api-gateway", "8080")
	s.mongoURI = fmt.Sprintf("mongodb://%s:%s@%s", rootUser, rootPassword, s.address("mongodb", "27017"))
	s.amqpURI = fmt.Sprintf("amqp://%s:%s@%s", rootUser, rootPassword, s.address("rabbitmq", "5672"))

	client, err := mongo.Connect(options.Client().ApplyURI(s.mongoURI))
	if err != nil {
		t.Fatalf("failed to connect to MongoDB: %v", err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	s.db = client.Database("wayfare")

	s.broker, err = amqp.Dial(s.amqpURI)
	if err != nil {
		t.Fatalf("failed to connect to RabbitMQ: %v", err)
	}
	t.Cleanup(func() { _ = s.broker.Close() })

	s.analytics, err = clickhouse.Open(&clickhouse.Options{
		Addr: []string{s.address("clickhouse", "9000")},
		Auth: clickhouse.Auth{Database: "wayfare", Username: rootUser, Password: rootPassword},
	})
	if err != nil {
		t.Fatalf("failed to connect to ClickHouse: %v", err)
	}
	t.Cleanup(func() { _ = s.analytics.Close() })

	return s
}

func (s *stack) command(args ...string) *exec.Cmd {
	cmd := exec.Command("docker", append([]string{
		"compose", "--project-name", "wayfare-e2e",
		"--file", "docker-compose.yml", "--file", "tests/e2e/docker-compose.yml",
	}, args...)...)
	cmd.Dir, cmd.Env = repoRoot, s.env
	return cmd
}

func (s *stack) compose(args ...string) string {
	s.t.Helper()

	cmd := s.command(args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		s.t.Fatalf("docker compose %s failed: %v\n%s", args[0], err, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

func (s *stack) address(service, port string) string {
	s.t.Helper()
	return s.compose("port", service, port)
}

// runJob runs one of the driver service's nightly jobs now.
func (s *stack) runJob(name string) {
	s.t.Helper()

	cmd := exec.Command("go", "run", "./services/driver/cmd/run-job", name)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "MONGO_URI="+s.mongoURI, "AMQP_URI="+s.amqpURI)
	if out, err := cmd.CombinedOutput(); err != nil {
		s.t.Fatalf("%s job failed: %v\n%s", name, err, out)
	}
}

// publish sends a message to the services the way one of them would.
func (s *stack) publish(event messaging.AmqpEvent, payload any) {
	s.t.Helper()

	data, err := json.Marshal(payload)
	if err != nil {
		s.t.Fatalf("failed to marshal payload: %v", err)
	}
	body, err := json.Marshal(messaging.AmqpMessage{Data: data})
	if err != nil {
		s.t.Fatalf("failed to marshal message: %v", err)
	}
	ch, err := s.broker.Channel()
	if err != nil {
		s.t.Fatalf("failed to open channel: %v", err)
	}
	defer ch.Close()

	if err := ch.Publish(string(messaging.ServicesExchange), string(event), true, false, amqp.Publishing{
		ContentType: "application/json", Body: body,
	}); err != nil {
		s.t.Fatalf("failed to publish %s: %v", event, err)
	}
}

// requireNoDeadLetters fails if a service gave up on any message.
func (s *stack) requireNoDeadLetters() {
	s.t.Helper()

	ch, err := s.broker.Channel()
	if err != nil {
		s.t.Fatalf("failed to open channel: %v", err)
	}
	defer ch.Close()

	for {
		msg, ok, err := ch.Get(string(messaging.DeadLetterQueue), true)
		if err != nil {
			s.t.Fatalf("failed to read the dead-letter queue: %v", err)
		}
		if !ok {
			return
		}
		s.t.Errorf("dead-lettered %s: %v", msg.RoutingKey, msg.Headers["x-death-reason"])
	}
}

// eventually polls until check succeeds, because services update each other through queues.
func eventually(t *testing.T, what string, check func() error) {
	t.Helper()

	var err error
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if err = check(); err == nil {
			return
		}
	}
	t.Fatalf("timed out waiting for %s: %v", what, err)
}
