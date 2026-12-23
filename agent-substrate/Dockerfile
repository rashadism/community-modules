# Copyright 2026 The OpenRiti Authors
# SPDX-License-Identifier: Apache-2.0

FROM golang:1.27.4-alpine AS builder

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -o /out/ ./cmd/...

FROM alpine:3.24

RUN apk --no-cache add ca-certificates && \
    addgroup -g 10500 appuser && \
    adduser -D -u 10500 -G appuser appuser

COPY --from=builder --chmod=0555 /out/ /usr/local/bin/

USER appuser
