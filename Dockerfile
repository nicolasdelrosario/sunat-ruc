FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -o /sunat-ruc .

FROM alpine:3.23
RUN apk add --no-cache ca-certificates \
    && addgroup -S app && adduser -S -G app app \
    && mkdir /data && chown app:app /data
COPY --from=build /sunat-ruc /usr/local/bin/sunat-ruc
USER app
ENV DATA_DIR=/data LISTEN_HOST=0.0.0.0
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/sunat-ruc"]
