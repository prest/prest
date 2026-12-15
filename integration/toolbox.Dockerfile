# Go toolchain plus psql for the integration db-init and tests containers, so
# they do not run apt-get at every start. Built locally by docker compose.
FROM golang:1.27-bookworm
RUN apt-get update \
    && apt-get install -y --no-install-recommends postgresql-client \
    && rm -rf /var/lib/apt/lists/*
