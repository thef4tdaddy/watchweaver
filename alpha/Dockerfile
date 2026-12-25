FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY alpha/*.go ./alpha/
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/watchweaver-alpha ./alpha

FROM alpine:3.22
ARG REVISION=unknown
LABEL org.opencontainers.image.version="0.2.0-alpha.1" \
      org.opencontainers.image.revision="$REVISION" \
      org.opencontainers.image.source="https://github.com/thef4tdaddy/watchweaver"
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates tzdata && addgroup -S -g 10001 ww && adduser -S -D -H -u 10001 -G ww ww && mkdir /data && chown ww:ww /data
COPY --from=build /out/watchweaver-alpha /usr/local/bin/watchweaver-alpha
USER 10001:10001
ENV WATCHWEAVER_ALPHA_LISTEN=:8080 WATCHWEAVER_ALPHA_DATABASE=/data/watchweaver-alpha.db
VOLUME ["/data"]
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --retries=3 CMD wget -qO- http://127.0.0.1:8080/readyz >/dev/null || exit 1
ENTRYPOINT ["/usr/local/bin/watchweaver-alpha"]
