package secrets

import (
	"os"
	"strconv"

	_ "github.com/joho/godotenv/autoload"
	"github.com/rs/zerolog/log"
)

type Secrets struct {
	ServicePort            int
	Environment            string
	MongoUri               string
	RedisUri               string
	AmqpUri                string
	TraceCollectorEndpoint string
	OpenweatherApiKey      string
	OpenweatherApiUrl      string
	OsrmApiUrl             string
	GrpcTLSCertFile        string
	GrpcTLSKeyFile         string
}

func Load() *Secrets {
	return &Secrets{
		ServicePort:            getInt("SERVICE_PORT"),
		Environment:            getStr("ENVIRONMENT"),
		MongoUri:               getStr("MONGO_URI"),
		RedisUri:               getStr("REDIS_URI"),
		AmqpUri:                getStr("AMQP_URI"),
		TraceCollectorEndpoint: getStr("TRACE_COLLECTOR_ENDPOINT"),
		OpenweatherApiKey:      getStr("OPENWEATHER_API_KEY"),
		OpenweatherApiUrl:      getStrOr("OPENWEATHER_API_URL", "https://api.openweathermap.org"),
		OsrmApiUrl:             getStrOr("OSRM_API_URL", "https://router.project-osrm.org"),
		GrpcTLSCertFile:        os.Getenv("GRPC_TLS_CERT_FILE"),
		GrpcTLSKeyFile:         os.Getenv("GRPC_TLS_KEY_FILE"),
	}
}

func getStr(key string) string {
	value, ok := os.LookupEnv(key)

	if !ok {
		log.Fatal().Msgf("Missing environment variable: %s", key)
	}

	return value
}

func getStrOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func getInt(key string) int {
	strValue := getStr(key)

	intValue, err := strconv.Atoi(strValue)
	if err != nil {
		log.Fatal().Err(err).Msg("Invalid string value")
	}

	return int(intValue)
}
