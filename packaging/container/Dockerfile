# Built by goreleaser, which puts the binary for each platform beside this.
FROM scratch
ARG TARGETPLATFORM
COPY $TARGETPLATFORM/svc /svc
COPY LICENSE packaging/THIRD_PARTY_LICENSES /licenses/
# There is no shell to make the directory with. A new volume takes its owner.
COPY --chown=65532:65532 packaging/container/state /var/lib/svc
USER 65532:65532
EXPOSE 8500
VOLUME /var/lib/svc
ENTRYPOINT ["/svc"]
CMD ["server", "-config", "/etc/svc/server.yaml"]
