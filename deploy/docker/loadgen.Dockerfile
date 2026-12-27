ARG GO_VERSION GO_DIGEST
FROM golang:${GO_VERSION}@${GO_DIGEST} AS build
WORKDIR /src
COPY loadgen .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /loadgen .

FROM scratch
COPY --from=build /loadgen /loadgen
USER 65532:65532
ENTRYPOINT ["/loadgen"]
