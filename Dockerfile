# The binary needs Stockfish next to it at runtime, so the final stage is a
# distribution image with the engine installed rather than a scratch image.
FROM golang:1.22-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/chessrepeat-tool-call ./cmd/chessrepeat-tool-call

FROM debian:bookworm-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends stockfish ca-certificates \
 && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/chessrepeat-tool-call /usr/local/bin/chessrepeat-tool-call

ENV ADDR=:8081 \
    STOCKFISH_PATH=/usr/games/stockfish
EXPOSE 8081
USER nobody
ENTRYPOINT ["/usr/local/bin/chessrepeat-tool-call"]
