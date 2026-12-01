.PHONY: build test run docker lint token

VERSION ?= 1.0.0

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/corelink ./cmd/corelink

test:
	go test ./... -count=1

lint:
	gofmt -l . && go vet ./...

run:
	go run ./cmd/corelink

docker:
	docker build --build-arg VERSION=$(VERSION) -t corelink:$(VERSION) .

# print a random token
token:
	@openssl rand -base64 36 | tr '+/' '-_' | tr -d '='
