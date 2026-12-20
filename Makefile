.PHONY: generate check-generated test coverage
generate:
	buf generate

check-generated:
	buf lint proto
	buf format --diff --exit-code proto
	@set -eu; out=$$(mktemp -d); trap 'rm -rf "$$out"' EXIT; \
		buf generate --output "$$out"; diff -ru gen "$$out/gen"

test:
	go vet ./...
	go test -race ./...

coverage:
	scripts/coverage.sh
