FROM golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868 AS builder
# CGO for go-sqlite3
RUN apk add --no-cache build-base
WORKDIR /api
COPY ./server/go.mod ./server/go.sum ./
RUN go mod download
COPY ./server .
RUN CGO_ENABLED=1 go test ./... && CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o ./app ./main.go

FROM node:26.15.1-alpine3.24@sha256:dd6f241b9c59c6b93629e3b597f4581a834bce342b9834a68cd6cb264abe113f AS build-stage
WORKDIR /app
COPY ./ui/package.json ./ui/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY ./ui .
COPY ./VERSION /VERSION
RUN VUE_APP_VERSION="$(cat /VERSION)" npm run build

FROM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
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
