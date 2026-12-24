# syntax=docker/dockerfile:1
# Multi-stage build of a single Forge binary. FORGE_CMD selects cmd/<name>.
FROM golang:1.27-alpine AS build
ARG FORGE_CMD=worker
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/app ./cmd/${FORGE_CMD}

FROM alpine:3.21
RUN adduser -D -u 10001 forge
COPY --from=build /out/app /usr/local/bin/forge-app
USER forge
ENTRYPOINT ["/usr/local/bin/forge-app"]
