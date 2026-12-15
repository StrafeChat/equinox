FROM golang:1.26.12-alpine3.24 AS build

# go.mod pins the language version; if it moves ahead of this image, fetch the
# toolchain it asks for rather than failing an operator's first build outright.
ENV GOTOOLCHAIN=auto

ARG VCS_REF

WORKDIR /app

RUN apk add --no-cache ca-certificates git

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build -ldflags "-X github.com/StrafeChat/equinox/internal/buildinfo.Revision=$VCS_REF" -o api ./cmd/api
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags "-X github.com/StrafeChat/equinox/internal/buildinfo.Revision=$VCS_REF" -o stargate ./cmd/stargate
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags "-X github.com/StrafeChat/equinox/internal/buildinfo.Revision=$VCS_REF" -o migrate ./cmd/migrate
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags "-X github.com/StrafeChat/equinox/internal/buildinfo.Revision=$VCS_REF" -o pushgateway ./cmd/pushgateway

FROM alpine:3.24

WORKDIR /app

# A new value (deploy's update.sh sets one each run) re-applies Alpine's package updates
# instead of reusing the layer from the first build.
ARG OS_PACKAGES_REFRESH=
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates && update-ca-certificates

COPY --from=build /app/api /app/stargate /app/migrate /app/pushgateway /app/
COPY --from=build /app/migrations /app/migrations

# Default command runs the HTTP API; override to "./stargate" for Stargate,
# "./migrate -create-keyspace" to apply pending schema migrations, or "./pushgateway" for
# the push gateway (the Apple/Google relay run by whoever publishes an app build - an
# instance does not need it; see internal/pushgateway).
CMD ["./api"]

