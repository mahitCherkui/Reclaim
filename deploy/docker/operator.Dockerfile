ARG GO_VERSION GO_DIGEST
FROM golang:${GO_VERSION}@${GO_DIGEST} AS build
WORKDIR /src
COPY operator/go.mod operator/go.sum ./
RUN go mod download
COPY operator .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/...

FROM scratch
# To verify an https Prometheus.
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /out/operator /out/reclaimctl /
USER 65532:65532
ENTRYPOINT ["/operator"]
