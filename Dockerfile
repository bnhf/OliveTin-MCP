# Compiles on the build machine's own architecture, for the one the image is for
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /olivetin-mcp .

# The starter mcp-actions.yaml is part of the program
FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /olivetin-mcp /olivetin-mcp
EXPOSE 1341
ENTRYPOINT ["/olivetin-mcp"]
