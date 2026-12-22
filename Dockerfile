# Build: compila um binário estático. O toolchain do Go não vai para a imagem final.
FROM golang:1.22-alpine AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/main .

# Runtime: só o binário e o ffmpeg. Mesma versão do Alpine da imagem
# golang:1.22-alpine, para não mudar a versão do ffmpeg.
FROM alpine:3.21

RUN apk add --no-cache ffmpeg ca-certificates \
    && adduser -D -H -u 10001 app

WORKDIR /app
COPY --from=build /out/main /app/main

ENV PORT=4040 \
    GIN_MODE=release

USER app

EXPOSE ${PORT}

CMD ["./main"]
