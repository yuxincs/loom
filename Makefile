.DEFAULT_GOAL := build

.PHONY: help setup build backend release api frontend ios run dev models search-models
.PHONY: check fmt lint lint-fix lint-go lint-ts typecheck check-api privacy clean
.PHONY: test e2e test-http test-web test-ios test-list test-search

E2E := go run ./e2e
DIR := .

help: ## List commands
	@awk -F ':[^#]*## ' '/^[a-z][a-z-]*:.*## / {printf "  make %-15s %s\n", $$1, $$2}' Makefile
	@echo '  Pass driver options with ARGS, e.g. make test ARGS="--http --web --scenario find-hotel"'

setup: ## Install Go modules, golangci-lint and locked npm dependencies
	go mod download
	sh script/lint-go.sh --install
	npm ci --prefix api
	npm ci --prefix frontend
	npm ci --prefix e2e/web

build: frontend ## Build Loom with the web app and public docs embedded (default)
	go build -mod=readonly -tags loomembed $(BUILD_FLAGS) -o backend/bin/loom ./backend

backend: ## Build just the Go server with disk-backed development assets
	go build -mod=readonly $(BUILD_FLAGS) -o backend/bin/loom ./backend

release: BUILD_FLAGS := -trimpath -ldflags="-s -w"
release: build ## Build a stripped Loom binary with embedded web assets

api: ## Generate the TypeScript client, JavaScript module, Swift client and public docs
	npm --prefix api run build

frontend: api ## Build the React app
	npm --prefix frontend run bundle

ios: api ## Build the unsigned iPhone and iPad app with Xcode
	xcodebuild -project ios/Loom.xcodeproj -scheme Loom -configuration Release \
		-destination 'generic/platform=iOS' -derivedDataPath ios/build/DerivedData \
		CODE_SIGNING_ALLOWED=NO build

run: ## Start the development server with DIR/config.yaml (DIR defaults to the current directory)
	umask 077 && go run ./backend --dir "$(DIR)"

dev: ## Start Vite with the local API proxy
	npm --prefix frontend run dev

models: ## Install or verify scan models and ONNX Runtime in DIR/models
	sh backend/fetch-models.sh "$(DIR)/models"
	sh backend/fetch-runtime.sh "$(DIR)/models"

search-models: ## Install or verify the optional local search weights
	sh backend/fetch-models.sh --search

check: lint check-api ## Verify code, modules, the provider contract and both scenario lists
	go mod verify
	$(E2E) --list
	$(E2E) --search-corpus --list

fmt: ## Format Go sources for all platforms and build modes
	sh script/lint-go.sh --format

lint: lint-go lint-ts typecheck ## Lint Go and TypeScript and check types

lint-fix: ## Apply automatic Go fixes and recheck Go and TypeScript
	sh script/lint-go.sh --fix
	$(MAKE) lint-ts typecheck

lint-go: ## Check formatting and run golangci-lint on both Go build modes
	sh script/lint-go.sh

lint-ts: ## Reject explicit any types across the repository
	frontend/node_modules/.bin/oxlint --config .oxlintrc.json .

typecheck: ## Check the generated client, React frontend and Playwright adapter
	npm --prefix api run typecheck
	npm --prefix frontend run typecheck
	npm --prefix e2e/web run typecheck

check-api: ## Validate the private provider contract and examples
	npm --prefix api run check:private

privacy: ## Check Git-eligible files before staging
	node script/check-privacy.mjs --worktree

# The Go harness owns builds, temporary libraries, concurrency and cleanup.
test: ## Run all E2E clients or select clients and scenarios with ARGS
	$(E2E) $(ARGS)

e2e: test

test-http: ## Run HTTP scenarios and regressions
	$(E2E) --http $(ARGS)

test-web: ## Run Chrome scenarios and regressions
	$(E2E) --web $(ARGS)

test-ios: ## Run disposable iPhone and iPad simulators
	$(E2E) --ios $(ARGS)

test-list: ## Validate and list scenarios without starting clients
	$(E2E) --list $(ARGS)

test-search: ## Run the synthetic search corpus on the selected clients
	$(E2E) --search-corpus $(ARGS)

clean: ## Remove build products and keep libraries, models and dependencies
	rm -f backend/bin/loom backend/bin/loom-fixtures backend/bin/loom-e2e
	rm -rf api/dist frontend/dist ios/build/DerivedData
