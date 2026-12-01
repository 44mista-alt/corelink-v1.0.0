# syntax=docker/dockerfile:1
FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG VERSION=1.0.0
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/corelink ./cmd/corelink

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/corelink /corelink
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/corelink"]
