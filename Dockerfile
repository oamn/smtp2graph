# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS builder
ARG REVISION
ENV CGO_ENABLED=0
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY *.go README.md LICENSE ./
RUN update-ca-certificates --verbose
ARG TARGETARCH
RUN GOARCH=$TARGETARCH go build -trimpath -ldflags="-w -s -X main.revision=$REVISION" -o smtp2graph .

FROM registry.access.redhat.com/ubi9/ubi-micro:latest@sha256:1e9b608b3cc00106edbb51b396c9cc4abd7f390b1bec3dbff769afd14ec12d03
ARG REVISION
WORKDIR /app
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder /app/smtp2graph /app/smtp2graph
COPY --from=builder /app/README.md /app/README.md
COPY --from=builder /app/LICENSE /app/LICENSE

USER 65532:65532
EXPOSE 1025
ENTRYPOINT ["/app/smtp2graph"]
