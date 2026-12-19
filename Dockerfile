FROM golang:1.26-alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /mylive-web .

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -u 10001 -H -s /sbin/nologin mylive \
 && mkdir -p /data \
 && chown 10001:10001 /data

COPY --from=builder /mylive-web /mylive-web

USER 10001:10001
VOLUME /data
ENV ADDR=0.0.0.0:8080 \
    DATA_DIR=/data \
    TZ=Asia/Shanghai

EXPOSE 8080
ENTRYPOINT ["/mylive-web"]
