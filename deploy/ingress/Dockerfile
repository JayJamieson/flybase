# Ingress / control-plane image. Build context is the repo root:
#   fly deploy -c deploy/ingress/fly.toml --dockerfile deploy/ingress/Dockerfile
FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /ingress ./cmd/ingress

FROM alpine:latest
RUN apk add --no-cache ca-certificates
COPY --from=build /ingress /ingress
# 8080: public ingress + control-plane API (mapped by [http_service]).
# 8082: private operator admin console — reachable only over 6PN via
#       `fly proxy 8082:8082 -a <app>`; deliberately NOT a Fly service.
EXPOSE 8080 8082
CMD ["/ingress"]
