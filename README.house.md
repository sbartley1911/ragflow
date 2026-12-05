# RAGFlow house fork

`house` starts at upstream pin `ebb71552a2653d5c9719d1348037e15efe853b80`.
The fork's `main` stays at that pin; house changes arrive by PR against `house`.

## Metadata database on PostgreSQL

Set `DB_TYPE=postgres` and supply the `postgres` block in
`docker/service_conf.yaml.template`: `name`, `user`, `password`, `host`,
`port`, `ssl_mode`, and `max_connections`. The house cluster requires TLS 1.3;
use `ssl_mode=verify-full` with the cluster CA and a host name matching its
certificate. The sandbox replica defaults to plaintext, so use
`ssl_mode=disable` only in a disposable local test config. The template reads
`POSTGRES_PASSWORD` from the environment and does not contain a credential.

`bin/ragflow_server --migrate -f <rendered-config.yaml>` creates the schema.
Run it again to check idempotence. The Docker entrypoint and
`launch_backend_service.sh` already invoke `--migrate` for `postgres` because
they exclude only `gaussdb`. The replica image and its build and smoke commands
are in [test/replica/README.md](test/replica/README.md).

For Go tests, set `RAGFLOW_TEST_PG_DSN` to a local PostgreSQL 18 DSN and
`RAGFLOW_TEST_MYSQL_DSN` to a local MySQL 8.0.40 DSN. Run
`./build.sh --test ./internal/dao ./internal/server/config ./internal/admin ./internal/service`
for the affected Go packages. The API tests are in `test/testcases/restful_api`.
The MySQL comparison uses
`mysql:8.0.40@sha256:d58ac93387f644e4e040c636b8f50494e78e5afc27ca0a87348b2f577da2b7ff`
in a disposable local container. Run `./build.sh --test-integration -run
TestMetadataRoundTrip ./internal/dao` with both DSNs set to exercise the real
database round trips and grouped queries. The repository Go lint hook checks
`gofmt`; `go vet` uses the native CGO flags prepared by `build.sh`.

For the local API suite, use the upstream services in
`docker/docker-compose-base.yml`. `docker compose -p preflight images` reported
these image digests:

| Service | Image digest |
| --- | --- |
| es01 | `elasticsearch:8.11.3@sha256:58a3a280935d830215802322e9a0373faaacdfd646477aa7e718939c2f29292a` |
| minio | `pgsty/silo:RELEASE.2026-08-06T00-00-00Z@sha256:29a498b24669cae1fed11c1a2fb2b3d73c68829a0a9c0b14e71b386671d38fac` |
| kvrocks | `apache/kvrocks:2.16.0@sha256:9e632c317c83c80d92f1c9d22ac6aa9f64d149e1f04ff2af5f15a5768a01c4b7` |
| nats | `nats:2.14.2@sha256:bbfbb6c4cdaeb8a2e3ca57d3de30463a66a6c5181f324f3b680bcf858833d377` |

Claudius will remove these preflight services after review.
Set `node.name=es01`, `ELASTIC_PASSWORD` from the local `docker/.env`,
`bootstrap.memory_lock=false`, `discovery.type=single-node`,
`xpack.security.enabled=true`, both `xpack.security.http.ssl.enabled=false`
and `xpack.security.transport.ssl.enabled=false`, and upstream's disk watermarks
(`low=5gb`, `high=3gb`, `flood_stage=2gb`). Mount `/tmp` as tmpfs with mode
`1777` and size `512m`, publish `127.0.0.1:1200:9200`, and set
`ES_JAVA_OPTS=-Xms1g -Xmx1g` with a 3 GiB memory limit.

The API server also needs the tokenizer dictionaries from upstream's
`infiniflow/resource` repository. The sandbox test used revision
`0937399b60f1949267388548e33ea0d5c0cc25f7`; the SHA-256 of the sorted
`sha256sum` manifest for its tracked `rag`, `opencc`, and `wordnet` files was
`1c780686740669b5d828ce61927a07f0234e6c374aef9b6972fc788fadcd7afb`.
Set `RAGFLOW_DICT_PATH` to that local checkout. Upstream's runtime image copies
the same three directories from that repository.

Upstream's p2 REST suite requires `ZHIPU_AI_API_KEY` and
`SILICONFLOW_API_KEY` at import time. The sandbox comparison sets both to
`house-no-key`. A temporary, uncommitted pytest plugin bypasses only the
session-scoped `set_tenant_info` fixture, which registers live model providers;
the test bodies run at `--level=p2`. Tests requiring a live model are reported
separately. No model provider credential is used.

PostgreSQL compares text case-sensitively by default. The house migration adds
expression indexes on lowercased dataset names, canvas titles and user email
so their uniqueness matches the MySQL default collation. Raw SQL names the
reserved `"user"` table with PostgreSQL identifier quotes.

### Native Go build

Build the C++ tokenizer as upstream CI does with the pinned
`infiniflow/infinity_builder:ubuntu22_clang20` image, then run
`./build.sh --go`. Clang emits empty `.linker-options` sections in
`librag_tokenizer_c_api.a`. Go 1.27.4 rejects those sections in archives used
by `#cgo LDFLAGS` (`cmd/go/internal/work/security.go:1204`). `build.sh`
checks that every such section is empty, removes it with `objcopy`, and then
performs the existing re2 symbol rename. It refuses to remove a section with
content. The downloaded native libraries and tokenizer assets remain local
build inputs and are not committed.
