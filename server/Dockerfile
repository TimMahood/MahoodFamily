# Multi-arch image: builds natively on the build machine and cross-compiles
# for the target (Raspberry Pi arm64 / armv7, or amd64), so no emulation needed.
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
ARG TARGETOS TARGETARCH TARGETVARIANT
ARG VERSION=dev
WORKDIR /src
COPY . .
RUN GOARM=${TARGETVARIANT#v} CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/familysync . \
 && mkdir -p /out/data

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /out/familysync /familysync
COPY --from=build --chown=65532:65532 /out/data /data
USER 65532:65532
ENV FAMILYSYNC_DATA=/data FAMILYSYNC_ADDR=:8080
VOLUME /data
EXPOSE 8080
HEALTHCHECK --interval=1m --timeout=5s CMD ["/familysync", "check-health"]
ENTRYPOINT ["/familysync"]
CMD ["serve"]
LABEL org.opencontainers.image.title="Mahood family sync server" \
      org.opencontainers.image.source="https://github.com/timmahood/mahoodfamily" \
      org.opencontainers.image.description="Encrypted mailbox for the Mahood family app"
