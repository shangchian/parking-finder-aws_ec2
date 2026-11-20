# ---------- Builder ----------
FROM golang:1.26.9 AS builder
WORKDIR /app

# 先複製 go module 定義，利用快取層
COPY go.mod go.sum ./
RUN go mod download

# 複製專案所有檔案
COPY . .

# 建置 API 伺服器
RUN CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /api ./cmd/api
RUN CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /healthcheck ./cmd/healthcheck

# ---------- Runtime ----------
FROM gcr.io/distroless/base-debian12
WORKDIR /app
COPY --from=builder /api /app/api
COPY --from=builder /healthcheck /app/healthcheck

# 可加上環境變數統一管理設定檔掛載位置（非必要）
ENV CONFIG_PATH=/secrets

EXPOSE 8080
ENTRYPOINT ["/app/api"]
