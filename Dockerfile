# syntax=docker/dockerfile:1.7
ARG VERSION=1.0.0

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS api
ARG TARGETOS TARGETARCH VERSION
WORKDIR /src
COPY backend/go.mod backend/go.sum ./
RUN go mod download
COPY backend/ ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/kasten-file-recovery-ui .

FROM alpine:3.22
ARG VERSION
# Pull the latest security fixes for the base image packages. tar is also
# used by the temporary restore pod, which runs this same image.
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates tar
LABEL org.opencontainers.image.title="kasten-file-recovery-ui" \
      org.opencontainers.image.description="Web UI to browse Veeam Kasten exports and restore individual files to a PVC with File Recovery Sessions" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.source="https://github.com/cpouthier/kasten-file-recovery-ui"
WORKDIR /app
COPY --from=api /out/kasten-file-recovery-ui /app/kasten-file-recovery-ui
COPY frontend/ /app/web/
ENV STATIC_DIR=/app/web LISTEN_ADDR=:8080
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/app/kasten-file-recovery-ui"]
