# One image for both sides and for the proxy.
ARG GO_VERSION=1.26.12
FROM golang:${GO_VERSION}-alpine3.24

# procps: Draoi needs a ps that knows -A and lstart. util-linux-misc: script, which makes
# the terminal that draoi plan needs.
RUN apk add --no-cache bash curl git procps-ng tinyproxy util-linux-misc

ARG TARGETARCH
ARG CLAUDE_VERSION=2.1.358
ARG DRAOI_VERSION=v0.1.0
RUN set -e; \
	case $TARGETARCH in \
	arm64) platform=linux-arm64-musl; \
		claude=a2230d0f55f27861ab333ed08f6ca78b995e67e7834e4de0f19c07c3f909ae96; \
		draoi=1efc4a3decef27559bd47bda49250e273cf6355a51ca532bf10ae9d378ee6b78 ;; \
	amd64) platform=linux-x64-musl; \
		claude=ef4c574a90b1cfe128cd39f4a607567fad10312e130db64057e9a60ed3c4c3ac; \
		draoi=0f0739b2fd5d7ebd6cc12f4bebbca29efe3ddd87d0a88b6225366954ea8d427b ;; \
	*) echo "no checksums for $TARGETARCH" >&2; exit 1 ;; \
	esac; \
	cd /tmp; \
	curl -fsSL -o claude "https://downloads.claude.ai/claude-code-releases/$CLAUDE_VERSION/$platform/claude"; \
	curl -fsSL -o draoi.tar.gz "https://github.com/jjarrett21/draoi/releases/download/$DRAOI_VERSION/draoi_${DRAOI_VERSION}_linux_$TARGETARCH.tar.gz"; \
	echo "$claude  claude" | sha256sum -c -; \
	echo "$draoi  draoi.tar.gz" | sha256sum -c -; \
	chmod 755 claude; \
	mv claude /usr/local/bin/; \
	tar -xzf draoi.tar.gz -C /usr/local/bin draoi; \
	rm draoi.tar.gz

COPY <<EOT /etc/tinyproxy/measure.conf
Port 8888
Timeout 600
FilterDefaultDeny Yes
FilterType ere
Filter "/etc/tinyproxy/allow"
ConnectPort 443
EOT
COPY <<'EOT' /etc/tinyproxy/allow
^api\.anthropic\.com$
EOT

# Holds for every Claude Code in the box, on both sides, whatever the repo's own settings
# allow. Anthropic runs web search itself, so the proxy cannot stop it.
COPY <<'EOT' /etc/claude-code/managed-settings.json
{
  "permissions": {"deny": ["WebSearch", "WebFetch"]},
  "env": {
    "CLAUDE_CODE_SUBAGENT_MODEL": "claude-haiku-5-5",
    "CLAUDE_CODE_SUBAGENT_MODEL_FORCE": "1",
    "ANTHROPIC_DEFAULT_HAIKU_MODEL": "claude-haiku-5-5",
    "ANTHROPIC_DEFAULT_SONNET_MODEL": "claude-haiku-5-5",
    "ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-haiku-5-5",
    "ANTHROPIC_DEFAULT_FABLE_MODEL": "claude-haiku-5-5"
  }
}
EOT

RUN adduser -D agent && mkdir /work && chown agent /work
USER agent
WORKDIR /work
ENV DISABLE_AUTOUPDATER=1
