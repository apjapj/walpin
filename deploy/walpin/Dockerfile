# The walpin binary on a small base. Build from the repository root:
#   docker build -f deploy/walpin/Dockerfile -t walpin .
# CGO is required: the proxy's SQL parser is C.
FROM golang:1.26.12-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=1 go build -trimpath -ldflags='-s -w' -o /out/walpin ./cmd/walpin

FROM debian:trixie-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --system --uid 10001 --no-create-home walpin \
 && install -d -o walpin -g walpin -m 700 /var/lib/walpin
COPY --from=build /out/walpin /usr/local/bin/walpin
COPY --from=build /src/LICENSE /src/NOTICE /usr/share/doc/walpin/
USER walpin
ENTRYPOINT ["walpin"]
