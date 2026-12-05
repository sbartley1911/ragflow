# syntax=docker/dockerfile:1.7
FROM postgres:18.7-trixie@sha256:64c8b0d31e4ab6ea665e8426ea406a94bf52de3c05b3a4a8bf713704eefa9328 AS build

RUN --mount=type=secret,id=ca_bundle,required=false,mode=0444 \
    sed -i 's|http://|https://|g' \
      /etc/apt/sources.list.d/debian.sources /etc/apt/sources.list.d/pgdg.list \
    && if [ -f /run/secrets/ca_bundle ]; then \
      apt-get -o Acquire::https::CAInfo=/run/secrets/ca_bundle update \
      && apt-get -o Acquire::https::CAInfo=/run/secrets/ca_bundle install --no-install-recommends -y ca-certificates build-essential postgresql-server-dev-18; \
    else \
      apt-get update \
      && apt-get install --no-install-recommends -y ca-certificates build-essential postgresql-server-dev-18; \
    fi \
    && rm -rf /var/lib/apt/lists/*

# v1.6.0 resolves to 8827063c73f53fd90433dd6371db53c13d0a9c59.
ADD --checksum=sha256:fea329410b7e3cb99b65375c418b9b88ac0e45f2b1f8dbd6500a77a0b7a24668 \
    https://codeload.github.com/timescale/pg_textsearch/tar.gz/8827063c73f53fd90433dd6371db53c13d0a9c59 /tmp/pg_textsearch.tar.gz

RUN mkdir /tmp/pg_textsearch \
    && tar -xzf /tmp/pg_textsearch.tar.gz -C /tmp/pg_textsearch --strip-components=1 \
    && make -C /tmp/pg_textsearch USE_PGXS=1 \
    && make -C /tmp/pg_textsearch USE_PGXS=1 install DESTDIR=/stage

FROM dhi.io/pgvector:0.8.7-pg18-debian13@sha256:1b6cc19e78221449696802a5000285c6f0ce5a4c8fddcac449b45e055e94cd1e

COPY --from=build /stage/usr/lib/postgresql/18/lib/pg_textsearch.so /usr/lib/postgresql/18/lib/pg_textsearch.so
COPY --from=build /stage/usr/share/postgresql/18/extension/ /usr/share/postgresql/18/extension/

CMD ["-c", "shared_preload_libraries=pg_textsearch"]
