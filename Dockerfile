FROM golang:1.26-alpine AS builder

RUN apk add --no-cache git

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/gophprofile-server ./cmd/gophprofile
RUN CGO_ENABLED=0 go build -trimpath -o /out/gophprofile-worker ./cmd/worker

RUN CGO_ENABLED=0 go build -trimpath -o /out/gophprofile-migrate ./cmd/migrate

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata
RUN addgroup -g 10001 app && adduser -D -H -u 10001 -G app app

COPY --from=builder /out/gophprofile-server /usr/local/bin/gophprofile-server
COPY --from=builder /out/gophprofile-worker /usr/local/bin/gophprofile-worker

COPY --from=builder /out/gophprofile-migrate /usr/local/bin/gophprofile-migrate

USER 10001:10001
EXPOSE 3200 9090
ENTRYPOINT ["gophprofile-server"]
