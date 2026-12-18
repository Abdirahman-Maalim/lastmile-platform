# syntax=docker/dockerfile:1

ARG GO_VERSION=1.27

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-bookworm AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download && go mod verify

COPY . .

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath \
      -ldflags "-s -w -X github.com/Abdirahman-Maalim/lastmile-platform/internal/app.Version=${VERSION}" \
      -o /out/lastmile ./cmd/lastmile

FROM gcr.io/distroless/static-debian12:nonroot

ARG VERSION=dev
LABEL org.opencontainers.image.title="lastmile" \
      org.opencontainers.image.source="https://github.com/Abdirahman-Maalim/lastmile-platform" \
      org.opencontainers.image.version="${VERSION}"

COPY --from=build /out/lastmile /usr/local/bin/lastmile

USER 65532:65532
EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/lastmile"]
CMD ["serve"]