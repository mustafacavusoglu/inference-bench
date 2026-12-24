VERSION ?= 0.4.2
LDFLAGS  = -s -w -X main.version=$(VERSION)

ibench: *.go web/* assets/*
	go build -ldflags "$(LDFLAGS)" -o ibench .

test:
	go test ./...

# Static Linux binaries committed under bin/ so a pod can use them straight from a git clone.
dist:
	for a in amd64 arm64; do \
		CGO_ENABLED=0 GOOS=linux GOARCH=$$a go build -trimpath -ldflags "$(LDFLAGS)" -o bin/ibench-linux-$$a . || exit 1; \
	done

.PHONY: test dist
