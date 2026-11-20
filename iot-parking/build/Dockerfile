# -------- Build Stage --------
FROM golang:1.26.9 AS builder
WORKDIR /app

# 下載模組
COPY go.mod go.sum ./
RUN go mod download

# 複製原始碼
COPY . .

# 分別編譯 worker 與 gateway
RUN CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /out/worker ./cmd/worker
RUN CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /out/gateway ./cmd/gateway
RUN CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /out/webhook ./cmd/webhook
RUN CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /out/send-sd123 ./cmd/tools/send-sd123

FROM builder AS verify
RUN test -z "$(gofmt -l cmd/healthcheck internal/sd123/sd123_decoder_test.go)" && go vet ./... && go test ./...

# -------- Runtime Stage --------
FROM gcr.io/distroless/base-debian12
WORKDIR /app

# 複製兩個執行檔
COPY --from=builder /out/worker /app/worker
COPY --from=builder /out/gateway /app/gateway
COPY --from=builder /out/webhook /app/webhook
COPY --from=builder /out/send-sd123 /app/send-sd123

# 預設執行 worker，但可由 docker-compose 覆寫 command
ENTRYPOINT []
