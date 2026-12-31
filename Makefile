REGISTRY := ghcr.io/jtackaberry
PROJECT := stagehand
REPO := $(PROJECT)
TAG := $(or $(shell git describe --tags --match 'v*' 2>/dev/null), $(shell echo v0.0.1))
# If there are commits since the last tag, git describe appends a -<n>-g<ref>
# suffix, which semver would read as part of the prerelease. We turn it into
# +<n>-g<ref> (build metadata), which is valid after any version.
VERSION := $(shell echo $(TAG) | sed 's/^v//' | sed 's/\(.\+\)-\([[:digit:]]\+\)-\(g.*\)/\1+\2-\3/')
OUT ?= $(PROJECT)

# Extra environment for the final compile only, such as GOOS and GOARCH when
# cross-compiling. The code generators run via go tool don't see this, since they run on
# the build host platform.
BUILD_ENV ?=

# Everything the binary is built from, other than what the recipe generates. Generated files
# are left out so a regeneration that changes nothing doesn't count as a change, and tests are
# left out because they aren't part of the binary (air doesn't rebuild for them either, which
# wait-live relies on).
SOURCES := main.go go.mod go.sum components.json $(shell find cmd internal assets -type f \
	\( -name '*.go' -o -name '*.templ' -o -name '*.sql' -o -name '*.yaml' \
	   -o -name '*.js' -o -name '*.css' -o -name '*.png' -o -name '*.ico' -o -name '*.svg' \) \
	-not -name '*_templ.go' -not -name '*_test.go' -not -name 'scripts_bundle.go' \
	-not -path 'assets/css/output.css' -not -path 'assets/js/shadcn-templ-*.js')

# Generation runs in dependency order: templ turns templates into Go, the component bundle is
# rebuilt from the components' scripts, and Tailwind scans the templates for the classes
# output.css needs. Then Go embeds the results.
$(OUT): $(SOURCES)
	go tool templ generate
	go tool shadcn-templ bundle --silent
	tailwindcss --minify -i assets/css/globals.css -o assets/css/output.css
	CGO_ENABLED=0 $(BUILD_ENV) go build -ldflags="-s -w -X 'go.urandom.ca/$(PROJECT)/cmd.versionString=$(VERSION)' -X 'go.urandom.ca/$(PROJECT)/cmd.versionBuildDate=$(shell date -Iseconds -u)'" -o $(OUT) main.go

# Updates the tools, then refreshes shadcn-templ's base files (the theme CSS, utils, and its
# part of globals.css) for the configuration in components.json. Stagehand's own rules in
# globals.css survive it, but review the diff all the same.
.PHONY: init
init: update-tools
	go tool shadcn-templ init --force


.PHONY: clean
clean:
	rm -f $(OUT)

.PHONY: live
live:
	go tool air -c .air.toml -build.args_bin="run --port 8088"

# Waits until the app make live runs is on a build at least as new as SOURCES. It builds
# first, so a compile error stops it at once with the compiler's message, where waiting would
# only time out: air can't finish a build that doesn't compile either.
LIVE_URL ?= http://localhost:8088
LIVE_TIMEOUT ?= 45
.PHONY: wait-live
wait-live: $(OUT)
	@LIVE_URL="$(LIVE_URL)" LIVE_TIMEOUT="$(LIVE_TIMEOUT)" scripts/wait-live.sh $(SOURCES)

# The container builds all go through one builder, which lets them share cached layers (so the
# released binaries are the very ones in the image). VERSION is passed in because deriving it
# again inside the container could pick a different tag when a commit has more than one.
PLATFORMS ?= linux/amd64,linux/arm64
BUILDX = docker buildx build --builder $(REPO) --provenance=false --progress=plain \
	--build-arg VERSION=$(VERSION)

.PHONY: builder
builder:
	docker buildx inspect $(REPO) >/dev/null 2>&1 || docker buildx create --name $(REPO)

# Tags to push along with the version, such as EXTRA_TAGS="latest".
EXTRA_TAGS ?=
.PHONY: image
image: builder
	$(eval image := $(or $(IMAGE), $(REGISTRY)/$(REPO):$(VERSION)))
	# Docker tags not actually compatible with semver, so replace + which prefixes build
	# metadata with - instead.
	$(eval image := $(shell echo $(image) | tr + -))
	echo "Building image: $(image)"
	$(BUILDX) --push -t $(image) $(foreach t,$(EXTRA_TAGS),-t $(REGISTRY)/$(REPO):$(t)) --platform $(PLATFORMS) .

# Builds the release binaries as dist/stagehand-<os>-<arch>, with the Dockerfile's toolchain.
.PHONY: binaries
binaries: builder
	rm -rf dist
	$(BUILDX) --target binary --output type=local,dest=dist,platform-split=false --platform $(PLATFORMS) .


.PHONY: update-tools
update-tools:
	go get -tool github.com/air-verse/air@latest
	go get -tool github.com/a-h/templ/cmd/templ@latest
	go get -tool github.com/axadrn/shadcn-templ/v2/cmd/shadcn-templ@latest

.PHONY: test
test:
	go test -race ./...


.PHONY: lint
lint:
	npx tsc
