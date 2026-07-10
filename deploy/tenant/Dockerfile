# Tenant image: stock PocketBase binary supervised by our tiny Go init. One
# image is reused by every tenant; bump PB_VERSION to upgrade PocketBase.
# Build context is the repo root:
#   fly deploy -c deploy/tenant/fly.toml --dockerfile deploy/tenant/Dockerfile --build-only --push
FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /supervisor ./cmd/tenant-supervisor

FROM alpine:latest
ARG PB_VERSION=0.39.5
RUN apk add --no-cache unzip ca-certificates
ADD https://github.com/pocketbase/pocketbase/releases/download/v${PB_VERSION}/pocketbase_${PB_VERSION}_linux_amd64.zip /tmp/pb.zip
RUN unzip /tmp/pb.zip -d /pb/ && rm /tmp/pb.zip
COPY --from=build /supervisor /pb/supervisor
# Operator-baked platform hooks/migrations, re-seeded onto the volume each boot.
COPY deploy/tenant/pb_hooks /pb/seed/pb_hooks
COPY deploy/tenant/pb_migrations /pb/seed/pb_migrations
# PocketBase (8080) + supervisor admin listener for hook pushes (8091).
EXPOSE 8080 8091
CMD ["/pb/supervisor"]
