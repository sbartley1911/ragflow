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

## Document engine pgvector

Set `DOC_ENGINE=pgvector`. The `pgvector` block in
`docker/service_conf.yaml.template` takes `host`, `port`, `user`, `password`,
`db_name`, and `ssl_mode`. Supply the password through the environment. The
engine starts only when PostgreSQL has both `vector` and `pg_textsearch`
installed. The server must preload `pg_textsearch` with
`shared_preload_libraries=pg_textsearch` before `CREATE EXTENSION`.
`PGVECTOR_POOL_SIZE` and `PGVECTOR_MAX_OVERFLOW` control the document engine's
connection pool (defaults: 50 and 100).

Chunk embedding columns use `vector(N)` through 2,000 dimensions and
`halfvec(N)` through 4,000, with cosine HNSW indexes. Larger vectors are
rejected. The house embedding model uses 1,536 dimensions. The engine sets
`hnsw.iterative_scan=strict_order` with `SET LOCAL` inside each read
transaction, so a pooled connection cannot lose the setting for filtered KNN.
It also sets `default_text_search_config=simple` in that transaction. KNN
queries set `enable_seqscan=off` locally so a selective `kb_id` predicate
does not replace HNSW with a sequential scan; the setting ends with the
transaction.

Each of the seven tokenized chunk text fields has a separate BM25 index with
`text_config='simple'`. Queries name their indexes with
`to_bm25query(text, index_name)` and negate the `<@>` result to produce a
positive score for the existing weighted fusion. The memory-table text path
continues to use PostgreSQL `to_tsquery('simple', ...)` and `ts_rank`.
See pg_textsearch v1.6.0 README sections [Querying], [Boolean Filtering],
[Pre-filtering and Post-filtering], [Indexing], [Explicit Queries], and
[Limitations] for the operator and index requirements.

On the RSI-219 replica, set `RAGFLOW_TEST_PGVECTOR_HOST` (and optionally
`RAGFLOW_TEST_PGVECTOR_PORT`, `_USER`, `_PASSWORD`, `_DBNAME`) and run
`./build.sh --test-integration ./internal/engine/pgvector`. The integration
test uses the PostgreSQL 18 replica, creates a temporary chunk table, and
checks BM25, vector, fusion, metadata, update, delete and pagination paths.
A local 50,000-row synthetic insert of 1,536-dimensional vectors took 19.981 s
(about 2,502 rows/s). The HNSW build took 20.869 s; seven BM25 builds
took 2.621 s total. The relation including TOAST and indexes was 560 MB
(about 11.5 KB per row); HNSW occupied 132 MB and the seven BM25 indexes
about 24 MB. The test text was only two to three tokens per field, so this
understates storage for the planned 30 KB/chunk corpus. The 10-of-50,000
filtered engine searches returned all ten rows: vector 26 ms and BM25 55 ms
in the latest local sandbox run. Parameterized
EXPLAIN showed HNSW for filtered and unfiltered vector scans and BM25 for
the filtered text scan; output is in the RSI-223 evidence.
The replica also created `pg_trgm` and ran `similarity('ragflow', 'ragflows')`;
the engine adds no trigram search path. The p2 REST suite used placeholder
model keys and the same offline model setup plugin as the Elasticsearch
baseline. It recorded 197 passed, 4 failed, 5 errors, 30 skipped, 80
deselected and 2 xfailed; the per-case outcome list matched Elasticsearch
exactly. Failures and errors were the same model and ingestion cases as the
baseline.

[Querying]: https://github.com/timescale/pg_textsearch/tree/v1.6.0#querying
[Boolean Filtering]: https://github.com/timescale/pg_textsearch/tree/v1.6.0#boolean-filtering
[Pre-filtering and Post-filtering]: https://github.com/timescale/pg_textsearch/tree/v1.6.0#pre-filtering-and-post-filtering
[Indexing]: https://github.com/timescale/pg_textsearch/tree/v1.6.0#indexing
[Explicit Queries]: https://github.com/timescale/pg_textsearch/tree/v1.6.0#explicit-queries
[Limitations]: https://github.com/timescale/pg_textsearch/tree/v1.6.0#limitations

## S3 storage on Garage

Configure the `s3` backend with one pre-created bucket and a `prefix_path`.
Garage v2.6.0 does not support object versioning. Dataset deletes list the
dataset prefix with `ListObjectsV2` and delete keys in batches of up to 1,000;
folder deletes use `ListObjectsV2` to check whether the folder prefix is empty.
The S3 backend deletes current keys only; it does not purge version history on
versioned S3 buckets. The separate MinIO backend retains version-aware deletion
where supported and falls back to current keys if version listing returns
`501 NotImplemented`.

`addressing_style` is applied to the Go AWS SDK client (`UsePathStyle`).
Values are trimmed and compared case-insensitively.
[`UsePathStyle` true](https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/service/s3@v1.96.4#Options.UsePathStyle)
forces path style. `UsePathStyle` false *permits* virtual hosting where the
bucket and endpoint are eligible; it does not guarantee it.

House parsing uses Viper's YAML codec
([viper v1.18.2 `IsSet`](https://github.com/spf13/viper/blob/v1.18.2/viper.go#L1507),
[YAML codec](https://github.com/spf13/viper/blob/v1.18.2/internal/encoding/yaml/codec.go#L12)).
A bare key decodes to null, and `IsSet` treats nil as unset.

- **Omitted key:** parsed as `path` (the default in
  `internal/server/config/storage_engine_config.go` before `IsSet`).
- **Bare YAML null** (`addressing_style:` with no value): decodes to nil.
  `IsSet` treats it as unset, so the value stays `path`. Only a quoted empty
  string (`addressing_style: ""`) reaches the SDK default.
- **Quoted empty** (`addressing_style: ""`) or **`auto`:** the SDK default
  resolver is left unset (`UsePathStyle` is not forced). Virtual hosting is
  used only when the bucket and endpoint are eligible.
- **`path`:** path-style requests to the endpoint (`UsePathStyle` true).
- **`virtual`:** `UsePathStyle` false. Permits virtual-hosted
  `<bucket>.<endpoint>` when eligible. The SDK still uses a bucket path when
  virtual hosting is ineligible (a non-DNS-compatible bucket name or an
  IP-literal endpoint).
- Any other value is a configuration error. Startup stops with a non-zero
  exit. The log names the field `addressing_style` and the allowed values
  (`path`, `virtual`, `auto`, empty) and does not echo the supplied string.

**Migration:** a virtual-only AWS or MinIO-through-S3 deployment must set
`addressing_style: virtual` explicitly. Omitting the key, or a bare
`addressing_style:`, is `path`. Parent
`c287f14d89bea2c4061a10bbfe3c588e9e33895e` already applied that parser
default through `UsePathStyle`; this change does not migrate addressing
from that parent.

Garage requires `path`: it has no wildcard DNS or `root_domain` in the house
deploy, so virtual-hosted calls to `<bucket>.<garage-endpoint>` do not
resolve.

**Python/botocore difference:** at a custom endpoint, botocore empty/`auto`
can mean path style. The Go SDK with empty/`auto`/`virtual` at a custom
`endpoint_url` *permits* virtual hosting when the bucket and endpoint are
eligible; it does not force it. House keeps that Go SDK rule; empty/`auto`
on Go is not botocore path-style.

## RAGFlow house image

The root `Dockerfile` builds the patched `house` tree. Its base inputs are
`ubuntu@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391`,
`infiniflow/ragflow_deps@sha256:89a97c2786eea30a8ee72ac6a21ba33118e76d8e35c6dcf85e09761a0b743ca5`,
and `infiniflow/github_action_runner@sha256:1ac3980a915be9dc9cb51e97dac1864e2d1690dc426b1149d94e2b5edf5157e7`.
The final stage copies only the listed model and tokenizer files from the
dependency image. The font is pinned to `noto-cjk` commit
`f8d157532fbfaeda587e826d4cd5b21a49186f7c` and SHA-256
`990c807e79c25662a5a9ecf7f971baeb2bf2eab9a559e5ecf15cdfdb8561d21f`;
the tokenizer resource tree is checked out at commit
`0937399b60f1949267388548e33ea0d5c0cc25f7`.
The minimal Ubuntu base receives the CA bundle from
`ghcr.io/osscontainertools/kaniko@sha256:2fa20b0a4b40c7db72b479d57e55c2cf79f2178533b2d3bcbd129d6bd3c087ed`
(bundle SHA-256
`714d457d580922dbf1d0be8bd35ba236a842b50b0072ae791582a19adef772a5`)
before its apt sources switch to HTTPS.
The Go build defaults to `proxy.golang.org`; the former first mirror
`goproxy.cn` returned a proxy 502 in this sandbox.
The Go stage installs Go 1.27.4 from the upstream Linux amd64 archive and
checks SHA-256 `7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840`
before building `ragflow_server`. RSI-237 raises `excelize/v2` to 2.11.1,
`x/net` to 0.62.0, `x/mod` to 0.41.0, `x/crypto` to 0.58.0,
`grpc` to 1.83.2, `thrift` to 0.24.0, `go-jose/v4` to 4.1.6,
`gomarkdown` to the 2026-12-03 commit, and `klauspost/compress` to 1.18.7.
The Go stage fetches `office_oxide` v0.1.12, `pdf_oxide` v0.3.73,
PDFium chromium/7809, and the `infiniflow/ragflow-build` ONNX Runtime 1.29.0
static release archives. It verifies
their SHA-256 values before extraction. The archives are build inputs only:

| Archive | SHA-256 |
| --- | --- |
| `office_oxide` `native-linux-x86_64.tar.gz` | `492c48d8fc11f37588d5014e352f920c3f25743300a447d8b113c0bfa52ca087` |
| `pdf_oxide` `pdf_oxide-go-ffi-linux-amd64.tar.gz` | `5114f6cea60caec0f3d7c0f408a805f55a3c6c05cedcc70cebd8ae4d0621ae2d` |
| PDFium `pdfium-linux-x64-static.tgz` | `13908bb2d40a6e017c4c5a6a7baecc6efd7b1c30392c8a79e80072d2b48b18eb` |
| ONNX Runtime `onnxruntime-v1.29.0-linux-x86_64.zip` | `439308c93822d26cf04341cab3e77c595bbe88a12b54043210d14a0ca5574bd1` |

`HF_ENDPOINT` is set to `https://huggingface.co`, and `TZ` defaults to
`America/Chicago`. A separate build stage removes the upstream static
service config and password fallbacks from the copied template before either
enters the final image. Database, object storage, and provider credentials
remain runtime inputs.

DeepDoc files come from `InfiniFlow/deepdoc` revision
`9c7aa2c730d7a242d7f04cf6109a6a239aefc717`. Each file's source URL is
`https://huggingface.co/InfiniFlow/deepdoc/resolve/9c7aa2c730d7a242d7f04cf6109a6a239aefc717/<file>`.
Five files are copied from
the pinned dependency image; `layout.onnx` is fetched from that exact
Hugging Face revision by the Dockerfile's `ADD` and checked with
`sha256sum -c` in the same stage. No other model replaces the shipped
layout model.

| File | Bytes | SHA-256 |
| --- | ---: | --- |
| `det.ort` | 4,885,936 | `fd62614cbae0b073aa203b2393081e641826ecfc85414669458506d91e23c095` |
| `layout.ort` | 75,986,208 | `55e3e5743ba2f2a03879578ac818089afa32bdedda51159d340bc2eec968b030` |
| `ocr.res` | 26,249 | `28b2362ad4ab2dc38769aa72feb535e3a9ddb3fd2a7585a05920e6393b1dc7f7` |
| `rec.ort` | 10,959,944 | `a6eb83a8943d2dca6de8e1393420904bddd4dded455d72ca177ade63b56533d0` |
| `tsr.ort` | 12,343,760 | `24930ee6d025dc8e5c17587713d74a7d665d3ca8a464df015afb6e939af0d2f7` |
| `layout.onnx` | 75,726,930 | `de401c03ee30b1c120416dc06f0705237f0c36d3cdb692c9bfefe8a8f98a4b70` |

The production Job is in the Kubernetes repository at
`talos/registry/65-kaniko-ragflow-job.yaml`. It clones an exact public fork
commit into an `emptyDir`, checks the commit and Dockerfile checksum, and
preserves `.git` for the web build's version stamp. The Job is committed for
review and is not run here. The Dockerfile marks `/ragflow` as a Git safe
directory before `git describe` reads the mounted checkout. Registry namespace
build-pod access to `github.com` and `huggingface.co` is checked in RSI-232.
