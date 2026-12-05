# PostgreSQL replica for sandbox tests

This image runs PostgreSQL 18.7 on Debian trixie with pgvector 0.8.7 and
pg_textsearch 1.6.0. The pgvector base image is pinned by digest in the
Dockerfile. PostgreSQL contrib supplies `pg_trgm`, `unaccent`, and `btree_gin`.
The container starts with `shared_preload_libraries=pg_textsearch`.

The pg_textsearch source is upstream tag `v1.6.0`, commit
`8827063c73f53fd90433dd6371db53c13d0a9c59`. Its codeload tarball has
SHA-256 `fea329410b7e3cb99b65375c418b9b88ac0e45f2b1f8dbd6500a77a0b7a24668`.
The Dockerfile checks this digest before building the extension from source.

```sh
docker build -t ragflow-pg-replica:18 test/replica
openssl rand -hex 24 > /tmp/ragflow-pg-password
chmod 0444 /tmp/ragflow-pg-password
docker run -d --name ragflow-pg-replica \
  -e POSTGRES_PASSWORD_FILE=/run/secrets/db_password \
  -v /tmp/ragflow-pg-password:/run/secrets/db_password:ro \
  -p 5432:5432 ragflow-pg-replica:18
sh test/replica/smoke.sh ragflow-pg-replica
```

The PostgreSQL build image has no CA bundle. If HTTPS apt cannot verify its
package servers, pass a public CA bundle as an optional BuildKit secret. In this
sandbox, verify the approved Debian bundle before each build:

```sh
printf '%s  %s\n' \
  94a252b7cb961ebd226a564421211c05b5a93db5116f9622d6f73daae1dbf8a8 \
  /etc/ssl/certs/ca-certificates.crt | sha256sum -c
docker build --secret id=ca_bundle,src=/etc/ssl/certs/ca-certificates.crt \
  -t ragflow-pg-replica:18 test/replica
```

The secret is mounted only for build-stage apt commands. The build installs its
own `ca-certificates` package for later HTTPS use. The bundle is never copied
into either image stage.

The password file is for this disposable sandbox instance; remove it when the
container is removed. To test TLS 1.3, mount a server certificate and a private
key readable by the container's postgres user, then run a fresh container:

```sh
docker run -d --name ragflow-pg-replica-tls \
  -e POSTGRES_PASSWORD_FILE=/run/secrets/db_password \
  -v /tmp/ragflow-pg-password:/run/secrets/db_password:ro \
  -v "$PWD/certs:/certs:ro" -p 5433:5432 ragflow-pg-replica:18 \
  -c shared_preload_libraries=pg_textsearch -c ssl=on \
  -c ssl_cert_file=/certs/server.crt -c ssl_key_file=/certs/server.key \
  -c ssl_min_protocol_version=TLSv1.3 -c ssl_max_protocol_version=TLSv1.3
```

Use this replica for the RSI-222 metadata database and RSI-223 document
engine tests. The smoke script creates all five extensions, a cosine HNSW
index and a BM25 index with `text_config='simple'`, then queries both.
