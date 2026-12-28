.PHONY: verify verify-go verify-web verify-ci-scripts build-lambda build-killswitch

verify: verify-go verify-web verify-ci-scripts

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

verify-ci-scripts:
	node --test scripts/ci/check-auto-merge-gate.test.mjs

build-lambda:
	mkdir -p dist/lambda && cd apps/api && GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -tags lambda.norpc -trimpath -ldflags="-s -w" -o ../../dist/lambda/bootstrap ./cmd/lambda

build-killswitch:
	mkdir -p dist/killswitch && cd apps/api && GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -tags lambda.norpc -trimpath -ldflags="-s -w" -o ../../dist/killswitch/bootstrap ./cmd/killswitch
