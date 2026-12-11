# Fault validation

The regular `make ci` race suite includes:

- `TestPoWThreeNodesReorgRestartAndPagedCatchup`: independently advancing disconnected nodes, reconnecting them, and checking head, state, transaction indexes, detached fork and catch-up.
- `TestPoWNodeKillAndRestart`: kill an actual node process after a committed transaction and verify its head, transaction index and readable state after restart.
- `TestBoltKillDuringUpdate`: kill during a database transaction and check the committed and interrupted writes after reopening.
- `TestBoltWriteLimitRecovery` (Unix): use a child-only file-size limit to provoke a real `EFBIG` during a Bolt commit, check the unknown-commit error and reopen/recovery. This is not an `ENOSPC` filesystem test.
- `TestConcurrentFloodRespectsCapacityAndRecovers`: concurrently overflow the transaction pool, verify its bound and then free capacity. `TestFloodIsBoundedAndOtherPeerRecovers` exercises concurrent per-peer router requests through the loopback test transport.

For periodic storage soak outside CI:

```sh
GCK_SOAK_ITERATIONS=10000 go test ./storage/backend -run '^TestBoltSoak$' -count=1 -timeout 1h -v
```

The soak repeatedly opens and closes Bolt and rewrites a fixed working set. It compares heap and database size after warm-up with the final sample; on Linux it also compares `/proc/self/fd` counts. It is a storage lifecycle check, not a full node or network soak. Thresholds are intentionally generous and detect large sustained growth rather than proving no leak.

For a periodic node soak (requires loopback networking):

```sh
GCK_NODE_SOAK_BLOCKS=1000 go test ./tests/integration -run '^TestPoWNodeSoak$' -count=1 -timeout 1h -v
```

This compares heap, disk growth per block, and (on Linux) file descriptors after warm-up and at the end. It runs a single node without transaction traffic; it is a bounded regression check, not proof that a production deployment has no leak.

For a real disk-full check using an isolated 16 MiB tmpfs and a pre-populated Go module cache:

```sh
docker run --rm --network none --tmpfs /fault:size=16m \
  -v "$PWD:/src:ro" -v "$(go env GOMODCACHE):/go/pkg/mod:ro" -w /src \
  -e GCK_ENOSPC_DIR=/fault -e GOPROXY=off -e GOSUMDB=off -e GOTOOLCHAIN=local \
  golang:1.26 go test ./storage/backend -run '^TestBoltENOSPCRecovery$' -count=1 -v
```

The test fills only the specified disposable filesystem (up to 128 MiB), checks a failed database write, frees space and verifies recovery. Do not point `GCK_ENOSPC_DIR` at a normal filesystem; use the isolated tmpfs above.
