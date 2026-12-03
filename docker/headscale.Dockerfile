# Backend image: headscale with the headscale-plane web console patches.
# Build context: repository root.
FROM --platform=$BUILDPLATFORM golang:1.27.3 AS build
WORKDIR /src
COPY headscale/go.mod headscale/go.sum ./
RUN go mod download
COPY headscale/ ./
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w -X github.com/juanfont/headscale/hscontrol/types.ReleaseVersion=${VERSION}" \
      -o /out/headscale ./cmd/headscale

# Same base and layout as the upstream ko image (ghcr.io/juanfont/headscale).
FROM gcr.io/distroless/base-debian13
COPY --from=build /out/headscale /ko-app/headscale
ENV PATH=/ko-app:/usr/local/bin:/usr/bin:/bin
ENTRYPOINT ["/ko-app/headscale"]
CMD ["serve"]
