FROM debian:bookworm-slim

ENV DEBIAN_FRONTEND=noninteractive \
    NODE_VERSION=22.22.0 \
    DISABLE_AUTOUPDATER=1 \
    PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin

RUN apt-get update && apt-get install -y --no-install-recommends \
        bash bubblewrap ca-certificates curl gh git jq less openssh-client procps python3 ripgrep socat \
        unzip xz-utils zip && \
    rm -rf /var/lib/apt/lists/*

RUN curl -fsSL "https://nodejs.org/dist/v${NODE_VERSION}/node-v${NODE_VERSION}-linux-x64.tar.xz" \
        | tar -xJ -C /usr/local --strip-components=1 --exclude CHANGELOG.md --exclude LICENSE --exclude README.md && \
    node --version

RUN id -u user >/dev/null 2>&1 || useradd -m -s /bin/bash user

COPY posix-profile.sh /tmp/posix-profile.sh
RUN sh /tmp/posix-profile.sh /etc/profile /etc/profile.d/prompt.sh && rm /tmp/posix-profile.sh

COPY harness-versions.json /opt/paddock/harness-versions.json
RUN claude="$(node -p "require('/opt/paddock/harness-versions.json').claude")" && \
    codex="$(node -p "require('/opt/paddock/harness-versions.json').codex")" && \
    pi="$(node -p "require('/opt/paddock/harness-versions.json').pi")" && \
    npm install -g --no-fund --no-audit "@anthropic-ai/claude-code@${claude}" "@openai/codex@${codex}" "@earendil-works/pi-coding-agent@${pi}" && \
    npm cache clean --force && \
    claude --version | grep -qw -- "${claude}" && \
    codex --version | grep -qw -- "${codex}" && \
    PI_OFFLINE=1 PI_SKIP_VERSION_CHECK=1 pi --version | grep -qw -- "${pi}"

COPY paddockd /opt/paddock/paddockd.new
RUN version="$(/opt/paddock/paddockd.new version)" && \
    mkdir -p "/opt/paddock/bin/${version}" && \
    mv /opt/paddock/paddockd.new "/opt/paddock/bin/${version}/paddockd" && \
    chmod 0755 "/opt/paddock/bin/${version}/paddockd" && \
    ln -sfn "${version}" /opt/paddock/bin/current && \
    mkdir -p /home/user/workspace /home/user/.paddock/sessions \
        /var/lib/paddock/log /var/lib/paddock/run /etc/paddock && \
    chown -R root:root /opt/paddock /var/lib/paddock /etc/paddock && \
    chmod -R go-w /opt/paddock /var/lib/paddock /etc/paddock && \
    chown -R user:user /home/user && \
    /opt/paddock/bin/current/paddockd version

USER user
WORKDIR /home/user
