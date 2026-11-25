# syntax=docker/dockerfile:1
# Multi-stage build: static Go binary on distroless (no shell, nonroot, ~10 MB).

FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/kachabazar ./cmd/kachabazar

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/kachabazar /kachabazar
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/kachabazar"]
