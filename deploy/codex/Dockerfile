# Forge codegen image: headless Codex CLI + curated stock assets, offline-ready.
# Build context = deploy/codex/ :
#   docker build -t forge/codex:latest .
# Inputs not in git: vendor/codex (linux-musl binary, PINNED to rust-v0.80.0 —
# newer Codex dropped wire_api="chat", which the MOST gateway needs; its
# /v1/responses is not offered). assets/ are curated Unsplash photos baked
# into the image so the sandbox needs no internet to produce rich pages.
FROM debian:bookworm-slim

RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates git \
 && rm -rf /var/lib/apt/lists/*

COPY vendor/codex /usr/local/bin/codex
RUN chmod 0755 /usr/local/bin/codex && codex --version

# Stock-photo library available to the agent at build/edit time.
COPY assets/ /opt/assets/

# Codex CLI runs as the numeric user the runner passes (--user 10000:10000).
RUN useradd -u 10000 -m forge || true
USER 10000:10000
WORKDIR /work
