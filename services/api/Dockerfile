# syntax=docker/dockerfile:1
FROM golang:1.27.5-alpine3.25 AS builder
WORKDIR /app

# An older image would fetch a second Go toolchain before resolving modules.
ENV GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN go mod download && go mod verify

COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -mod=readonly -trimpath -ldflags="-s -w" -o /server .

FROM alpine:3.25
RUN apk add --no-cache ca-certificates tzdata
COPY --from=builder /server /server
USER nobody
EXPOSE 8080
CMD ["/server"]
