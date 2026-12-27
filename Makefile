.PHONY: verify verify-go verify-web

verify: verify-go verify-web

verify-go:
	@cd apps/api && unformatted="$$(gofmt -l .)" && if [ -n "$$unformatted" ]; then echo "gofmt diff found:"; echo "$$unformatted"; exit 1; fi
	cd apps/api && golangci-lint run ./...
	cd apps/api && go test -race -count=1 ./...
	cd apps/api && go build ./...

verify-web:
	pnpm --dir apps/web run lint
	pnpm --dir apps/web run typecheck
	pnpm --dir apps/web run typecheck:domain
	pnpm --dir apps/web run test
	pnpm --dir apps/web run build
	pnpm --dir apps/web run verify:guards
