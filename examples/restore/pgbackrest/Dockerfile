# An image for `pgb source add --via restore` with pgBackRest: the stock
# Postgres image plus the tool. The seed helper and every branch run it, so it
# must also carry the source's extensions. Put no credentials in it.
#
#   docker build -t pg17-pgbackrest examples/restore/pgbackrest
ARG PG_MAJOR=17
FROM postgres:${PG_MAJOR}

# The postgres image already has the PostgreSQL project's apt repository,
# which packages current pgBackRest releases. Its sample configuration names a
# repository on this machine's disk; settings come from the environment here.
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates pgbackrest \
 && rm -rf /var/lib/apt/lists/* /etc/pgbackrest.conf
# The source's extensions, for example:
# RUN apt-get update && apt-get install -y postgresql-17-pgvector
