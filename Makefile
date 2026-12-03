REGISTRY := ghcr.io/jtackaberry
PROJECT := stagehand
REPO := $(PROJECT)
TAG := $(or $(shell git describe --tags --match 'v*' 2>/dev/null), $(shell echo v0.0.1))
# If the branch has commits based the last tag, git describe will append a -<n>-g<ref>
# suffix. This isn't compliant with semver, so we replace it with .<n>+g<ref>.
VERSION := $(shell echo $(TAG) | sed 's/^v//' | sed 's/\(.\+\)-\([[:digit:]]\+\)-\(g.*\)/\1.\2+\3/g')
OUT ?= $(PROJECT)

$(OUT): cmd/*.go internal/*/*.go internal/*/*/*.go internal/*/*.yaml internal/*/*/migrations/*.sql \
		assets/*.go assets/js/* assets/css/*
	#go tool templ generate
	#tailwindcss -i ./assets/css/input.css -o ./assets/css/output.css
	CGO_ENABLED=0 go build -ldflags="-s -w -X 'go.urandom.ca/$(PROJECT)/cmd.versionString=$(VERSION)' -X 'go.urandom.ca/$(PROJECT)/cmd.versionBuildDate=$(shell date -Iseconds -u)'" -o $(OUT) main.go

.PHONY: init
init: update-tools
	go tool templui init


.PHONY: clean
clean:
	rm -f $(OUT)

.PHONY: live
live:
	go tool air -c .air.toml -build.args_bin="run --port 7088"

.PHONY: image
image:
	$(eval image := $(or $(IMAGE), $(REGISTRY)/$(REPO):$(VERSION)))
	# Docker tags not actually compatible with semver, so replace + which prefixes build
	# metadata with - instead.
	$(eval image := $(shell echo $(image) | tr + -))
	echo "Building image: $(image)"
	docker buildx use $(REPO) 2>/dev/null || docker buildx create --use --driver-opt network=host --name $(REPO)
	docker buildx build --builder $(REPO) --provenance=false --push -t $(image) --platform linux/amd64 .


.PHONY: update-tools
update-tools:
	go get -tool github.com/air-verse/air@latest
	go get -tool github.com/a-h/templ/cmd/templ@latest
	go get -tool github.com/axadrn/shadcn-templ/v2/cmd/shadcn-templ@latest

.PHONY: test
test:
	go test -race ./...
