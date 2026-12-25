# --- Stage 1: Build ---
FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS builder

# Set by BuildKit, so the binary matches the platform the image is built for
ARG TARGETOS TARGETARCH

WORKDIR /app

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod,sharing=locked \
    go mod download

COPY shared ./shared
COPY services/payment ./services/payment

RUN --mount=type=cache,target=/go/pkg/mod,sharing=locked \
    --mount=type=cache,target=/root/.cache/go-build,sharing=locked \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -o /app/build/payment-service ./services/payment/cmd/main.go

# --- Stage 2: Final Runtime ---
FROM alpine:3.25.1

RUN apk add --no-cache ca-certificates tzdata && \
    adduser -D -H -u 10001 wayfare

WORKDIR /app

COPY --from=builder /app/build ./build

USER wayfare

CMD ["/app/build/payment-service"]
