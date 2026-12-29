FROM golang:1.25-alpine AS builder
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/fbackup ./cmd/fbackup
RUN mkdir -m 1777 /empty-tmp

FROM scratch
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder /out/fbackup /fbackup
ENV TMPDIR=/tmp
COPY --from=builder /empty-tmp /tmp
ENTRYPOINT ["/fbackup"]
