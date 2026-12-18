# base stage
FROM ubuntu@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391 AS base
USER root
SHELL ["/bin/bash", "-c"]

# The minimal Ubuntu base has no CA bundle; use the pinned kaniko bundle
# before switching its package sources to HTTPS.
COPY --from=ghcr.io/osscontainertools/kaniko@sha256:2fa20b0a4b40c7db72b479d57e55c2cf79f2178533b2d3bcbd129d6bd3c087ed /kaniko/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
RUN sed -i 's|http://|https://|g' /etc/apt/sources.list.d/ubuntu.sources

ARG NEED_MIRROR=0

#Optional parameter
#If set NEED_MIRROR=1, and set GITEE_TOKEN="xxxxx" , donwload source from gitee.
#If don't set GITEE_TOKEN , download from github
ARG GITEE_TOKEN

WORKDIR /ragflow

# DeepDoc assets from the pinned dependency image. Copy only files used at runtime.
RUN mkdir -p /ragflow/internal/rag/res/deepdoc /root/.ragflow
COPY --from=infiniflow/ragflow_deps@sha256:89a97c2786eea30a8ee72ac6a21ba33118e76d8e35c6dcf85e09761a0b743ca5 /huggingface.co/InfiniFlow/deepdoc/det.ort /ragflow/internal/rag/res/deepdoc/det.ort
COPY --from=infiniflow/ragflow_deps@sha256:89a97c2786eea30a8ee72ac6a21ba33118e76d8e35c6dcf85e09761a0b743ca5 /huggingface.co/InfiniFlow/deepdoc/layout.ort /ragflow/internal/rag/res/deepdoc/layout.ort
COPY --from=infiniflow/ragflow_deps@sha256:89a97c2786eea30a8ee72ac6a21ba33118e76d8e35c6dcf85e09761a0b743ca5 /huggingface.co/InfiniFlow/deepdoc/ocr.res /ragflow/internal/rag/res/deepdoc/ocr.res
COPY --from=infiniflow/ragflow_deps@sha256:89a97c2786eea30a8ee72ac6a21ba33118e76d8e35c6dcf85e09761a0b743ca5 /huggingface.co/InfiniFlow/deepdoc/rec.ort /ragflow/internal/rag/res/deepdoc/rec.ort
COPY --from=infiniflow/ragflow_deps@sha256:89a97c2786eea30a8ee72ac6a21ba33118e76d8e35c6dcf85e09761a0b743ca5 /huggingface.co/InfiniFlow/deepdoc/tsr.ort /ragflow/internal/rag/res/deepdoc/tsr.ort
ADD https://huggingface.co/InfiniFlow/deepdoc/resolve/9c7aa2c730d7a242d7f04cf6109a6a239aefc717/layout.onnx /ragflow/internal/rag/res/deepdoc/layout.onnx
RUN echo 'de401c03ee30b1c120416dc06f0705237f0c36d3cdb692c9bfefe8a8f98a4b70  /ragflow/internal/rag/res/deepdoc/layout.onnx' | sha256sum -c - && \
    ln -s layout.ort /ragflow/internal/rag/res/deepdoc/layout.laws.ort && \
    ln -s layout.ort /ragflow/internal/rag/res/deepdoc/layout.manual.ort && \
    ln -s layout.ort /ragflow/internal/rag/res/deepdoc/layout.paper.ort

# Go tokenizer assets from the pinned dependency image.
RUN mkdir -p /ragflow/ragflow_deps
COPY --from=infiniflow/ragflow_deps@sha256:89a97c2786eea30a8ee72ac6a21ba33118e76d8e35c6dcf85e09761a0b743ca5 /cl100k_base.tiktoken /ragflow/ragflow_deps/cl100k_base.tiktoken
COPY --from=infiniflow/ragflow_deps@sha256:89a97c2786eea30a8ee72ac6a21ba33118e76d8e35c6dcf85e09761a0b743ca5 /huggingface.co/BAAI/bge-m3/sentencepiece.bpe.model /ragflow/ragflow_deps/huggingface.co/BAAI/bge-m3/sentencepiece.bpe.model
COPY --from=infiniflow/ragflow_deps@sha256:89a97c2786eea30a8ee72ac6a21ba33118e76d8e35c6dcf85e09761a0b743ca5 /huggingface.co/BAAI/bge-large-en-v1.5/vocab.txt /ragflow/ragflow_deps/huggingface.co/BAAI/bge-large-en-v1.5/vocab.txt
COPY --from=infiniflow/ragflow_deps@sha256:89a97c2786eea30a8ee72ac6a21ba33118e76d8e35c6dcf85e09761a0b743ca5 /huggingface.co/Qwen/Qwen3-Embedding-0.6B/tokenizer.json /ragflow/ragflow_deps/huggingface.co/Qwen/Qwen3-Embedding-0.6B/tokenizer.json
COPY --from=infiniflow/ragflow_deps@sha256:89a97c2786eea30a8ee72ac6a21ba33118e76d8e35c6dcf85e09761a0b743ca5 /huggingface.co/intfloat/e5-mistral-7b-instruct/tokenizer.json /ragflow/ragflow_deps/huggingface.co/intfloat/e5-mistral-7b-instruct/tokenizer.json

ENV DEBIAN_FRONTEND=noninteractive

# Setup apt
RUN --mount=type=cache,id=ragflow_apt,target=/var/cache/apt,sharing=locked \
    set -e; \
    if [ "$NEED_MIRROR" == "1" ]; then \
        sed -i 's|https://archive.ubuntu.com/ubuntu|https://mirrors.aliyun.com/ubuntu|g' /etc/apt/sources.list.d/ubuntu.sources; \
        sed -i 's|https://security.ubuntu.com/ubuntu|https://mirrors.aliyun.com/ubuntu|g' /etc/apt/sources.list.d/ubuntu.sources; \
    fi; \
    rm -f /etc/apt/apt.conf.d/docker-clean && \
    echo 'Binary::apt::APT::Keep-Downloaded-Packages "true";' > /etc/apt/apt.conf.d/keep-cache && \
    chmod 1777 /tmp && \
    apt-get -o Acquire::Retries=5 -o APT::Update::Error-Mode=any update && \
    apt-get -o Acquire::Retries=5 install -y --only-upgrade --no-install-recommends libc6 libc-bin login passwd && \
    libc6_ver="$(dpkg-query -W -f='${Version}' libc6)" && \
    libc_bin_ver="$(dpkg-query -W -f='${Version}' libc-bin)" && \
    login_ver="$(dpkg-query -W -f='${Version}' login)" && \
    passwd_ver="$(dpkg-query -W -f='${Version}' passwd)" && \
    { dpkg --compare-versions "$libc6_ver" ge 2.39-0ubuntu8.13 || { echo "BUG-267: libc6 $libc6_ver is below floor 2.39-0ubuntu8.13" >&2; exit 1; }; } && \
    { dpkg --compare-versions "$libc_bin_ver" ge 2.39-0ubuntu8.13 || { echo "BUG-267: libc-bin $libc_bin_ver is below floor 2.39-0ubuntu8.13" >&2; exit 1; }; } && \
    { dpkg --compare-versions "$login_ver" ge 1:4.13+dfsg1-4ubuntu3.4 || { echo "BUG-267: login $login_ver is below floor 1:4.13+dfsg1-4ubuntu3.4" >&2; exit 1; }; } && \
    { dpkg --compare-versions "$passwd_ver" ge 1:4.13+dfsg1-4ubuntu3.4 || { echo "BUG-267: passwd $passwd_ver is below floor 1:4.13+dfsg1-4ubuntu3.4" >&2; exit 1; }; } && \
    apt --no-install-recommends install -y ca-certificates curl vim unzip iproute2 fonts-dejavu fontconfig && \
    mkdir -p /usr/local/share/fonts/truetype/noto && \
    curl --retry 5 --retry-delay 2 --retry-all-errors -fsSL \
        -o /usr/local/share/fonts/truetype/noto/NotoSansCJKsc-VF.ttf \
        https://raw.githubusercontent.com/notofonts/noto-cjk/f8d157532fbfaeda587e826d4cd5b21a49186f7c/Sans/Variable/TTF/NotoSansCJKsc-VF.ttf && \
    echo '990c807e79c25662a5a9ecf7f971baeb2bf2eab9a559e5ecf15cdfdb8561d21f  /usr/local/share/fonts/truetype/noto/NotoSansCJKsc-VF.ttf' | sha256sum -c - && \
    fc-cache -f && \
    rm -rf /var/lib/apt/lists/*

# Download resource from GitHub to /usr/share/infinity
# Ship only the directories required by the runtime tokenizer:
#   rag     - base analyzer dictionaries (mandatory)
#   opencc  - Traditional/Simplified Chinese conversion
#   wordnet - WordNet resources
ARG RESOURCE_COMMIT=0937399b60f1949267388548e33ea0d5c0cc25f7
RUN --mount=type=cache,id=ragflow_apt,target=/var/cache/apt,sharing=locked \
    apt-get update && \
    apt-get install -y --no-install-recommends git && \
    mkdir -p /usr/share/infinity/resource && \
    if [ "$NEED_MIRROR" == "1" ]; then \
        if [ -n "$GITEE_TOKEN" ]; then \
            git clone --depth 1 --single-branch "https://oauth2:${GITEE_TOKEN}@gitee.com/infiniflow/resource" /tmp/resource; \
        else \
            git clone --depth 1 --single-branch https://github.com/infiniflow/resource.git /tmp/resource; \
        fi; \
    else \
        git clone --depth 1 --single-branch https://github.com/infiniflow/resource.git /tmp/resource; \
    fi && \
    git -C /tmp/resource fetch --depth 1 origin "${RESOURCE_COMMIT}" && \
    git -C /tmp/resource checkout --detach "${RESOURCE_COMMIT}" && \
    for d in rag opencc wordnet; do \
        cp -r "/tmp/resource/$d" /usr/share/infinity/resource/; \
    done && \
    rm -rf /tmp/resource && \
    apt-get purge -y git && \
    apt-get autoremove -y && \
    rm -rf /var/lib/apt/lists/*

ARG NGINX_VERSION=1.31.3-1~noble
RUN --mount=type=cache,id=ragflow_apt,target=/var/cache/apt,sharing=locked \
    apt -o Acquire::Retries=5 update && \
    apt -o Acquire::Retries=5 install -y --no-install-recommends gnupg && \
    mkdir -p /etc/apt/keyrings && \
    curl --retry 5 --retry-delay 2 --retry-all-errors -fsSL https://nginx.org/keys/nginx_signing.key | gpg --dearmor -o /etc/apt/keyrings/nginx-archive-keyring.gpg && \
    echo "deb [signed-by=/etc/apt/keyrings/nginx-archive-keyring.gpg] https://nginx.org/packages/mainline/ubuntu/ noble nginx" > /etc/apt/sources.list.d/nginx.list && \
    apt -o Acquire::Retries=5 update && \
    apt -o Acquire::Retries=5 install -y --no-install-recommends nginx=${NGINX_VERSION} && \
    apt-mark hold nginx && \
    apt-get purge -y gnupg && \
    apt-get autoremove -y && \
    rm -rf /var/lib/apt/lists/*


# ── web-builder stage ──

FROM infiniflow/github_action_runner@sha256:1ac3980a915be9dc9cb51e97dac1864e2d1690dc426b1149d94e2b5edf5157e7 AS web-builder
USER root

WORKDIR /ragflow


# Install frontend dependencies — depends only on package manifests so
# web source / docs changes don't invalidate this layer.
COPY web/package.json web/package-lock.json web/.npmrc ./web/
RUN --mount=type=cache,id=ragflow_npm,target=/root/.npm,sharing=locked \
    cd web && NODE_OPTIONS="--max-old-space-size=8192" npm install

# Copy full web source and docs for the frontend build.
COPY web web
COPY docs docs
RUN --mount=type=cache,id=ragflow_npm,target=/root/.npm,sharing=locked \
    cd web && NODE_OPTIONS="--max-old-space-size=8192" VITE_BUILD_SOURCEMAP=false VITE_MINIFY=esbuild npm run build

# Stamp the build version into /ragflow/VERSION. Requires git, which must be
# preinstalled in the github_action_runner base image (the former apt-get install
# git step was removed), and the host .git tree bound in at build time.
RUN --mount=type=bind,source=.git,target=/ragflow/.git \
    git config --global --add safe.directory /ragflow && \
    version_info=$(git describe --tags --match=v* --first-parent --always) && \
    echo "$version_info" > /ragflow/VERSION



# ── go-builder stage ──
FROM infiniflow/github_action_runner@sha256:1ac3980a915be9dc9cb51e97dac1864e2d1690dc426b1149d94e2b5edf5157e7 AS go-builder
USER root
SHELL ["/bin/bash", "-c"]
WORKDIR /ragflow

# Pin GOMODCACHE/GOCACHE to the BuildKit cache-mount paths for the whole stage.
# Without this, the `GOMODCACHE=... GOCACHE=...` prefix on the RUN lines below only
# applies to the command before `&&`, so `./build.sh --go` (the command after `&&`)
# falls back to the default /root/go/pkg/mod and re-downloads every module that
# `go mod download` already fetched. Exporting them as ENV makes every go command in
# this stage — including the `go build` inside build.sh — share the same persistent
# cache mount, so the download happens once and is reused across builds (the CI
# runner shares the host Docker daemon, so the mount persists across jobs/replicas).
ENV GOMODCACHE=/root/.cache/gomod GOCACHE=/root/.cache/gobuild

# Use the current Go 1.27 patch for the server binary. Verify upstream bytes.
ADD https://go.dev/dl/go1.27.5.linux-amd64.tar.gz /tmp/go1.27.5.linux-amd64.tar.gz
RUN echo '174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91  /tmp/go1.27.5.linux-amd64.tar.gz' | sha256sum -c - && \
    rm -rf /usr/local/go && tar -xzf /tmp/go1.27.5.linux-amd64.tar.gz -C /usr/local && \
    rm /tmp/go1.27.5.linux-amd64.tar.gz && /usr/local/go/bin/go version
ENV PATH=/usr/local/go/bin:$PATH

# Cache Go modules BEFORE copying source (mirrors the Dockerfile_ci fix):
# copy only the manifests, download the full module graph into a persistent
# BuildKit cache mount, then bring in source. GOMODCACHE/GOCACHE are pinned to the
# mounted paths so `go mod download` and `build.sh --go` share the same cache and
# dependencies are never re-fetched when only source changes.
COPY go.mod go.sum ./
RUN --mount=type=cache,id=ragflow_gomod,target=/root/.cache/gomod,sharing=locked \
    --mount=type=cache,id=ragflow_gobuild,target=/root/.cache/gobuild \
    GOMODCACHE=/root/.cache/gomod GOCACHE=/root/.cache/gobuild \
    GOPROXY=${GOPROXY:-https://proxy.golang.org,direct} \
    go mod download

COPY internal internal
COPY cmd cmd
COPY build.sh ./
# build.sh's check_ort_version_consistency (run via `./build.sh --go`) greps the
# ORT version pin from this file; without it the --go build fails with
# "could not parse the ONNX Runtime version from one of the pinned locations".
COPY ragflow_deps/download_deps.py ./ragflow_deps/
COPY Dockerfile ./

# The pinned runner omits these native archives. Fetch fixed upstream releases
# and verify the recorded bytes before extracting them for build.sh.
ADD https://github.com/yfedoseev/office_oxide/releases/download/v0.1.12/native-linux-x86_64.tar.gz /tmp/office_oxide.tar.gz
ADD https://github.com/yfedoseev/pdf_oxide/releases/download/v0.3.73/pdf_oxide-go-ffi-linux-amd64.tar.gz /tmp/pdf_oxide.tar.gz
ADD https://github.com/kognitos/pdfium-static/releases/download/chromium%2F7809/pdfium-linux-x64-static.tgz /tmp/pdfium-static.tgz
RUN echo '492c48d8fc11f37588d5014e352f920c3f25743300a447d8b113c0bfa52ca087  /tmp/office_oxide.tar.gz' | sha256sum -c - && \
    echo '5114f6cea60caec0f3d7c0f408a805f55a3c6c05cedcc70cebd8ae4d0621ae2d  /tmp/pdf_oxide.tar.gz' | sha256sum -c - && \
    echo '13908bb2d40a6e017c4c5a6a7baecc6efd7b1c30392c8a79e80072d2b48b18eb  /tmp/pdfium-static.tgz' | sha256sum -c - && \
    mkdir -p "${HOME}/ragflow-native-libs/office_oxide" "${HOME}/ragflow-native-libs/pdf_oxide" "${HOME}/ragflow-native-libs/pdfium-static" && \
    tar -xzf /tmp/office_oxide.tar.gz -C "${HOME}/ragflow-native-libs/office_oxide" && \
    tar -xzf /tmp/pdf_oxide.tar.gz -C "${HOME}/ragflow-native-libs/pdf_oxide" && \
    tar -xzf /tmp/pdfium-static.tgz -C "${HOME}/ragflow-native-libs/pdfium-static" && \
    rm /tmp/office_oxide.tar.gz /tmp/pdf_oxide.tar.gz /tmp/pdfium-static.tgz

# The runner carries ONNX Runtime 1.23.2; Go DeepDoc requires 1.29.0.
# Verify the published archive and place only its static build inputs in the
# Go stage. They do not enter the final image except through the linked binary.
ARG ORT_VERSION=1.29.0
ADD https://github.com/infiniflow/ragflow-build/releases/download/onnxruntime-v1.29.0/onnxruntime-v1.29.0-linux-x86_64.zip /ragflow/ragflow_deps/onnxruntime-v1.29.0-linux-x86_64.zip
RUN echo '439308c93822d26cf04341cab3e77c595bbe88a12b54043210d14a0ca5574bd1  /ragflow/ragflow_deps/onnxruntime-v1.29.0-linux-x86_64.zip' | sha256sum -c - && \
    mkdir -p "${HOME}/ragflow-native-libs/onnxruntime/static_lib" && \
    unzip -q /ragflow/ragflow_deps/onnxruntime-v1.29.0-linux-x86_64.zip -d "${HOME}/ragflow-native-libs/onnxruntime/static_lib" && \
    mv "${HOME}/ragflow-native-libs/onnxruntime/static_lib/onnxruntime-v1.29.0-linux-x86_64" \
       "${HOME}/ragflow-native-libs/onnxruntime/static_lib/onnxruntime-linux-x64-static_lib-1.29.0-glibc2_28"

RUN git config --global safe.directory "*" && \
    cd /ragflow && ./build.sh --cpp

RUN --mount=type=cache,id=ragflow_gomod,target=/root/.cache/gomod,sharing=locked \
    --mount=type=cache,id=ragflow_gobuild,target=/root/.cache/gobuild \
    GOMODCACHE=/root/.cache/gomod GOCACHE=/root/.cache/gobuild \
    git config --global safe.directory "*" && \
    ./build.sh --go


# Keep upstream sample passwords out of the production image layers.
FROM ubuntu@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391 AS runtime-conf
COPY conf /conf
COPY docker/service_conf.yaml.template /conf/service_conf.yaml.template
RUN rm /conf/service_conf.yaml && \
    sed -i -E '/^[[:space:]]*password:/ s/:-[^}]*//g' /conf/service_conf.yaml.template


##### production stage
FROM base AS production
USER root

WORKDIR /ragflow

# Copy the compiled Go backend binaries (set exec bits at copy time to avoid a redundant chmod layer)
COPY --from=go-builder --chmod=755 /ragflow/bin/ragflow_server /ragflow/bin/ragflow_server

ENV PYTHONPATH=/ragflow/

COPY --chmod=755 docker/entrypoint*.sh ./

# Copy nginx configuration for frontend serving
RUN mkdir -p /etc/nginx/conf.d /var/log/nginx

COPY docker/nginx/nginx.conf docker/nginx/proxy.conf /etc/nginx/
COPY docker/nginx/ragflow.conf /etc/nginx/conf.d/

RUN rm -f /etc/nginx/sites-enabled/default


COPY --from=runtime-conf /conf /ragflow/conf
COPY internal/agent/templates agent/templates
COPY rag/prompts rag/prompts

# Wiki page-structure presets read at runtime by the Go backend
# (CompilationTemplateService.LoadWikiPresets).
COPY internal/ingestion/knowledge_compile/templates ./internal/ingestion/knowledge_compile/templates


# Copy compiled web pages
COPY --from=web-builder /ragflow/web/dist /ragflow/web/dist

# Copy version info
COPY --from=web-builder /ragflow/VERSION /ragflow/VERSION

# Set environment variables
ENV HF_ENDPOINT=https://huggingface.co
ENV TZ=America/Chicago

ENTRYPOINT ["./entrypoint.sh"]
