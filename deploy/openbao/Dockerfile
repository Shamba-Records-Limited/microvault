# OpenBao with the platform's config, policies, scripts and openbao-import.
# Build from the repository root:
#   docker build -f deploy/openbao/Dockerfile .
ARG OPENBAO_VERSION=2.7.4

FROM golang:1.27.5-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/openbao-import ./cmd/openbao-import
COPY pkg/errors ./pkg/errors
COPY pkg/keys ./pkg/keys
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/openbao-import ./cmd/openbao-import

FROM openbao/openbao:${OPENBAO_VERSION}
COPY --chown=0:0 deploy/openbao/config/server.hcl /openbao/config/server.hcl
COPY --chown=0:0 deploy/openbao/policies/ /openbao/policies/
COPY --chown=0:0 deploy/openbao/secrets.d/ /openbao/secrets.d/
COPY --chown=0:0 deploy/openbao/scripts/snapshot.sh deploy/openbao/scripts/import-keys.sh \
     deploy/openbao/scripts/put-secrets.sh deploy/openbao/scripts/apply-config.sh \
     deploy/openbao/scripts/rotate-secret-id.sh /usr/local/bin/
COPY --chown=0:0 --from=build /out/openbao-import /usr/local/bin/openbao-import
RUN --mount=type=bind,source=deploy/openbao,target=/tmp/src \
    sh /tmp/src/scripts/assemble-init.sh /tmp/src/init /openbao/config/initialize.hcl
CMD ["server"]
