ARG GO_VERSION
FROM golang:${GO_VERSION} AS build
WORKDIR /src
COPY operator/go.mod operator/go.sum ./
RUN go mod download
COPY operator .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/...

FROM scratch
COPY --from=build /out/operator /out/reclaimctl /
USER 65532:65532
ENTRYPOINT ["/operator"]
