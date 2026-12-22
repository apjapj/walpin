# Development tools for walpin: Go, a C compiler, git and PostgreSQL clients.
FROM golang:1.26.12 AS go

FROM postgres:18
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates gcc libc6-dev git \
 && rm -rf /var/lib/apt/lists/*
COPY --from=go /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:$PATH
WORKDIR /src
ENTRYPOINT []
