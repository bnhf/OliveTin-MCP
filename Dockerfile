# Compiles on the build machine's own architecture, for the one the image is for
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /olivetin-mcp .

# Only for the Claude Desktop bundle: docker build --target bundle -o . .
FROM build AS zip
# llvm-lipo puts the Intel and Apple silicon programs in one file, and macOS picks the right one
RUN apk add --no-cache zip llvm
RUN mkdir -p bundle/server \
    && CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bundle/server/olivetin-mcp.exe . \
    && for arch in amd64 arm64; do CGO_ENABLED=0 GOOS=darwin GOARCH=$arch go build -trimpath -ldflags="-s -w" -o /tmp/$arch . || exit 1; done \
    && $(ls /usr/lib/llvm*/bin/llvm-lipo) -create /tmp/amd64 /tmp/arm64 -output bundle/server/olivetin-mcp \
    && chmod 755 bundle/server/* \
    && cd bundle && zip -MM -rX /olivetin.mcpb manifest.json icon.png server
FROM scratch AS bundle
COPY --from=zip /olivetin.mcpb /

# The starter mcp-actions.yaml is part of the program
FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /olivetin-mcp /olivetin-mcp
EXPOSE 1341
ENTRYPOINT ["/olivetin-mcp"]
