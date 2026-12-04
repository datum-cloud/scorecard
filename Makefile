IMAGE ?= ghcr.io/datum-cloud/scorecard
TAG ?= dev
BIN := scorecard

.PHONY: build test image run-dev css

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o $(BIN) .

test:
	go test ./...

image:
	docker build -t $(IMAGE):$(TAG) .

run-dev: build
	LITESTREAM_DISABLED=1 SCORECARD_AUTH_DISABLED=1 SCORECARD_LISTEN=127.0.0.1:8080 ./$(BIN) serve

css:
	bin/vendor-assets
