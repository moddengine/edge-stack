FROM golang:1.24-alpine AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
RUN CGO_ENABLED=0 go build -o /usr/local/bin/edge-agent main.go

FROM alpine:3.22
RUN apk add --no-cache ca-certificates
COPY --from=builder /usr/local/bin/edge-agent /usr/local/bin/edge-agent
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/edge-agent"]
