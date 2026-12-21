## Formats the code.
format: fix-format fix-imports

# The repository's Go modules.
MODULES := . transport/grpc cmd/fw adapters/chi adapters/gin

## Formats the code.
fix-format:
	${call colored,formatting is running...}
	for module in $(MODULES); do \
		(cd $$module && GOTOOLCHAIN=auto go vet ./... && GOTOOLCHAIN=auto go fmt ./...) || exit 1; \
	done

## Fix-imports order.
fix-imports:
	${call colored,fixing imports...}
	./scripts/fix-imports-order.sh

.PHONY: \
	format \
	fix-format \
	fix-imports \
