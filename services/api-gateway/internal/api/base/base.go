package base

import (
	"net/http"

	"github.com/redis/go-redis/v9"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/client"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/secrets"
	"github.com/xerdin442/wayfare/services/api-gateway/internal/ws"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/storage"
	"go.opentelemetry.io/otel/trace"
)

type Config struct {
	Env         *secrets.Secrets
	Cache       *redis.Client
	Connections *ws.Hub
	Clients     *client.Registry
	Queue       messaging.MessageBus
	Uploader    *storage.FileUploadConfig
	Tracer      trace.Tracer
	HttpClient  *http.Client
}
