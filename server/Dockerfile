# Stage 1: Build all 3 binaries
FROM golang:1.27-alpine AS builder

WORKDIR /build

# Копируем go.mod сначала (кэш слоёв)
COPY go.mod go.sum ./
RUN go mod download

# Копируем весь исходник
COPY . .

ENV CGO_ENABLED=0
ENV GOOS=linux
ARG VERSION=2.3.0

RUN go build -ldflags="-s -w -X main.Version=${VERSION}" -o /out/sirind ./cmd/sirind
RUN go build -ldflags="-s -w -X main.Version=${VERSION}" -o /out/sirinapi ./cmd/sirinapi
RUN go build -ldflags="-s -w -X main.Version=${VERSION}" -o /out/sirinbot ./cmd/sirinbot

# Stage 2: Runtime
FROM alpine:3.20

RUN apk add --no-cache ca-certificates tzdata iproute2

COPY --from=builder /out/sirind /usr/local/bin/sirind
COPY --from=builder /out/sirinapi /usr/local/bin/sirinapi
COPY --from=builder /out/sirinbot /usr/local/bin/sirinbot

# Фиксированный UID/GID 10001 (совпадает с deploy-gateway.sh на хосте)
RUN addgroup -g 10001 -S sirin && adduser -u 10001 -S sirin -G sirin \
    && mkdir -p /var/log/sirin /etc/sirin \
    && chown -R sirin:sirin /var/log/sirin /etc/sirin

# Метка сервиса будет задана в compose (command)
WORKDIR /opt/sirin

# По умолчанию — показать справку (command переопределяется в compose)
CMD ["sirind", "--help"]
