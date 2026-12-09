FROM golang:1.27.5-alpine3.24@sha256:b06f2e2c1335c73a9a528db388690cf5190e2d93d1352bfe962ddd2cfc21b968 AS builder
# CGO for go-sqlite3
RUN apk add --no-cache build-base
WORKDIR /api
COPY ./server/go.mod ./server/go.sum ./
RUN go mod download
COPY ./server .
RUN CGO_ENABLED=1 go test ./... && CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o ./app ./main.go

FROM node:26.14.0-alpine3.24@sha256:0b8e30cad39525bc7475b098af04fae90f37a981945a51bc129288087ec9129f AS build-stage
WORKDIR /app
COPY ./ui/package.json ./ui/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY ./ui .
COPY ./VERSION /VERSION
RUN VUE_APP_VERSION="$(cat /VERSION)" npm run build

FROM alpine:3.25.0@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
LABEL org.opencontainers.image.source="https://github.com/nenchi/hammond"
ENV CONFIG=/config \
    DATA=/assets \
    GIN_MODE=release
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates tzdata curl \
 && mkdir -p /config /assets /api && chmod 777 /config /assets
VOLUME ["/config", "/assets"]
WORKDIR /api
COPY --from=builder /api/app .
COPY --from=build-stage /app/dist ./dist
EXPOSE 3000
ENTRYPOINT ["./app"]
