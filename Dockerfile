# syntax=docker/dockerfile:1.7

FROM golang:1.26-bookworm AS go-build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY internal/ ./internal/
COPY web/ ./web/
COPY main.go ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/saver .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=go-build /out/saver /saver
USER nonroot:nonroot
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=4s --start-period=5s --retries=3 CMD ["/saver", "healthcheck"]
ENTRYPOINT ["/saver"]
