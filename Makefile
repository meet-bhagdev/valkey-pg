# valkey-pg PoC: Valkey read replica for PostgreSQL
ZIGCC := zig cc -target aarch64-linux-gnu.2.34

.PHONY: build dist test image base base-delete site-feed validate-plugin

build:            ## local binary (macOS)
	go build -o bin/valkey-pg ./cmd/valkey-pg

dist:             ## linux/arm64 binary for the proxy and bench hosts (cgo for libpg_query)
	CGO_ENABLED=1 GOOS=linux GOARCH=arm64 CC="$(ZIGCC)" go build -trimpath -ldflags="-s -w" -o dist/valkey-pg-linux-arm64 ./cmd/valkey-pg

test:
	go vet ./... && go test ./...

image:            ## the valkey-pg image for this machine's platform (version dev)
	docker build -t valkey-pg:dev .

STACK ?= valkey-pg-demo
NAME_PREFIX ?= valkey-pg-demo

base:             ## demo environment: VPC, RDS primary + read replica, bench host (create only)
	@if aws cloudformation describe-stacks --stack-name $(STACK) >/dev/null 2>&1 && [ -z "$(FORCE)" ]; then \
	  echo "stack $(STACK) exists. Updating it can replace its security groups and parameter group,"; \
	  echo "which breaks an attached replica and turns logical replication off. Set FORCE=1 to update anyway."; exit 1; fi
	aws cloudformation deploy --stack-name $(STACK) --template-file infra/base.yaml --capabilities CAPABILITY_IAM \
	  --parameter-overrides NamePrefix=$(NAME_PREFIX) --tags project=valkey-pg

base-delete:      ## remove the demo environment (run `valkey-pg remove` first)
	aws cloudformation delete-stack --stack-name $(STACK)

SITE_STACK ?= valkey-pg-demo-site

site-feed:        ## private bucket for the demo site's live feed, writable by the bench host only
	aws cloudformation deploy --stack-name $(SITE_STACK) --template-file infra/site.yaml --capabilities CAPABILITY_IAM --tags project=valkey-pg \
	  --parameter-overrides BenchRoleName=$(shell aws cloudformation describe-stack-resources --stack-name $(STACK) --logical-resource-id BenchRole --query 'StackResources[0].PhysicalResourceId' --output text)

validate-plugin:  ## check the Claude Code plugin + marketplace manifests
	claude plugin validate ./
