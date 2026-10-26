FROM golang:1.26.10-alpine3.24 AS builder

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o /app/manager ./cmd/manager

FROM alpine:3.24.3

WORKDIR /app
COPY --from=builder /app/manager .

EXPOSE 8080

USER 65532:65532
CMD ["./manager"]
