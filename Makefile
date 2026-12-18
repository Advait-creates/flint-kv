.PHONY: test vet fmt bench

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

# Put and Get run for about a second. Compact and reopen run three times.
# The table is written to docs/bench.md. Nothing here uses the network.
bench:
	mkdir -p docs
	rm -f bench-put.out bench-reopen.out
	@echo "bench: put and get"
	go test -count=1 -benchmem -timeout 30m -run '^$$' \
		-bench 'BenchmarkPut|BenchmarkGet' -benchtime 1s \
		./internal/store >bench-put.out || { cat bench-put.out; rm -f bench-put.out; exit 1; }
	cat bench-put.out
	@echo "bench: compact and reopen"
	go test -count=1 -benchmem -timeout 30m -run '^$$' \
		-bench 'BenchmarkCompact|BenchmarkReopen' -benchtime 3x \
		./internal/store >bench-reopen.out || { cat bench-reopen.out; rm -f bench-put.out bench-reopen.out; exit 1; }
	cat bench-reopen.out
	cat bench-put.out bench-reopen.out >bench-all.out
	go run ./cmd/benchmd -in bench-all.out -out docs/bench.md
	rm -f bench-put.out bench-reopen.out bench-all.out
