# Multi-stage build: build Go binary, then run in a slim image

# --- Build stage ---
# Use Go 1.24 to match go.mod requirement
FROM golang:1.24 AS builder
WORKDIR /app

# Set Go proxy for faster downloads in China
ENV GOPROXY=https://goproxy.cn,direct

# Enable Go modules and cache dependencies
COPY go.mod go.sum* ./
RUN go mod download

# Copy source
COPY . ./

# Build static binary
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o aiproxy ./main.go

# --- Runtime stage ---
FROM alpine:3.20
WORKDIR /app

# Seed CA bundle from builder stage to avoid APK repo connectivity issues during build
RUN mkdir -p /etc/ssl/certs
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt

# Create data dir for persisted config
RUN mkdir -p /data

# Copy binary
COPY --from=builder /app/aiproxy /app/aiproxy

# Set default envs
ENV PORT=8080 \
    CONFIG_PATH=/data/config.json

# Declare volume for persistence
VOLUME ["/data"]

# Expose the HTTP port
EXPOSE 8080

# Run the server
ENTRYPOINT ["/app/aiproxy"]
