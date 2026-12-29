# Scheduler image. Agent images can copy the in-container tools from it:
#   COPY --from=ghcr.io/mesak/wakron /schedule-bin /schedule-bin
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY build.sh ./
COPY cmd cmd
COPY internal internal
COPY examples examples
ARG TARGETOS TARGETARCH
RUN GOOS=$TARGETOS GOARCH=$TARGETARCH ./build.sh

FROM scratch
COPY --from=build /src/bin/ /schedule-bin/
ENV WAKRON_DIR=/data PATH=/schedule-bin
HEALTHCHECK --interval=10s --timeout=5s --start-period=30s --start-interval=1s CMD ["wakron", "agents.list"]
ENTRYPOINT ["wakron"]
CMD ["serve"]
