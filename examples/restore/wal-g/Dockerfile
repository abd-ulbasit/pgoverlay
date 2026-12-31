# An image for `pgb source add --via restore` with WAL-G: the stock Postgres
# image plus the tool. The seed helper and every branch run it, so it must
# also carry the source's extensions. Put no credentials in it.
#
#   docker build -t pg17-wal-g examples/restore/wal-g
ARG PG_MAJOR=17
FROM postgres:${PG_MAJOR}

ARG TARGETARCH
ARG WALG_VERSION=v3.0.10
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) file=wal-g-pg-22.04-amd64 sum=5dac31ca337fda10a0e22cf722ee751cd64d4b972fb99fe3cedac1f73f5a2fa4 ;; \
      arm64) file=wal-g-pg-22.04-aarch64 sum=d1b720fc1f6f716939fbf29c32b755994dd96a9b374de03cdab607d036bfaea7 ;; \
      *) echo "no WAL-G release for $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates curl; \
    curl -fsSL --retry 5 -o /tmp/wal-g.tar.gz "https://github.com/wal-g/wal-g/releases/download/$WALG_VERSION/$file.tar.gz"; \
    echo "$sum  /tmp/wal-g.tar.gz" | sha256sum -c -; \
    tar -xzf /tmp/wal-g.tar.gz -C /tmp; \
    install -m 0755 "/tmp/$file" /usr/local/bin/wal-g; \
    apt-get purge -y --auto-remove curl; \
    rm -rf /tmp/wal-g.tar.gz "/tmp/$file" /var/lib/apt/lists/*
# The source's extensions, for example:
# RUN apt-get update && apt-get install -y postgresql-17-pgvector
