FROM golang:1.27.5-alpine AS caps
RUN apk add --no-cache libcap
COPY bin/sylph-agent bin/agent.test /out/sylph/
RUN chown -R 65532:65532 /out \
	&& setcap cap_kill,cap_net_admin+ep /out/sylph/sylph-agent \
	&& setcap cap_kill,cap_net_admin+ep /out/sylph/agent.test

FROM ghcr.io/xtls/xray-core:26.11.9
COPY --from=caps /out/sylph/ /sylph/
COPY --chown=65532:65532 bin/xray/ /etc/xray/
COPY --chown=65532:65532 bin/xray/ /usr/local/share/xray/sylph/
ENTRYPOINT []
