# 2026-12-22 localhost wallet validation

Environment: macOS arm64, Go 1.26.1, Node 22.17.1, Chrome 159.0.8154.108; GoChainKit 3e05f53d53b4 (adapter's pinned revision), isolated 2 shards × 1 PoA node. Base WalletKit bc5d634. No real funds or personal browser profile used.

## Results

| Check | Result |
|---|---|
| Root `go test -race ./...` | PASS (root, transfer, passkey) |
| `wallet/account` `go test -race ./...` | PASS |
| `examples/passkey` `go test -race ./...` | PASS, including online wallet, validation, unknown submission and result recovery |
| Root/adapter/example `go vet ./...` | PASS in each module |
| `node --test examples/passkey/online-ui.test.cjs` | 7/7 PASS |
| `bash -n` new shell scripts; `node --check` Chrome driver; `git diff --check` | PASS |
| Existing `scripts/spc-e2e.sh` offline Chrome drill | all passed |
| New `scripts/localhost-wallet-e2e.sh` | PASS: wallet HTTP API + software SPC authenticator + real nodes |
| `BROWSER=1 scripts/localhost-wallet-e2e.sh` | PASS: real Chrome, virtual platform authenticator, native SPC autoReject/autoAccept, both shards |

Go commands used the installed Go 1.26.1 binary with `GOTOOLCHAIN=local` and writable temporary `GOCACHE` to avoid sandbox toolchain/cache configuration. Local HTTP tests and network/browser runs needed loopback permission. No dependency or cryptographic protocol changes were made.

See `http-evidence.jsonl` for 14 records: discovery; 0→1→0 account queries compared to each corresponding node's native API; no state change from abandoned preparations; shard-specific nonce/fee; SPC submissions; confirmed transaction/receipts; post-submit balances. Per transfer of 10, shard 0 debits 11 and shard 1 debits 12; only the executing shard changes.

See `browser-evidence.jsonl` for browser-originated `payment.get` authorizations. In each shard, autoReject returned `AbortError: User closed the Payment Request UI.`, with unchanged balance/nonce; autoAccept submitted and the wallet queried the correct shard to confirmed + transfer receipt. Credential IDs were removed from the copied browser records. No private keys, passwords, assertions or browser profiles are included.

The initial direct-node comparison failed because a gateway path was used against a node; the test was corrected to the documented node `/v1/accounts/{address}` path. A separate browser attempt failed to start because a gateway belonged to an already-ended tool process. The final combined HTTP/browser run keeps all required processes in one lifecycle and passed. These environment/test harness failures were not counted as successful validations.

## Independent review and fixes

A fresh read-only reviewer inspected the branch diff, online server, page, tests and launch scripts against the approved design. No Critical findings; two Important findings:

1. `PaymentResponse.complete()` could reject after server submission and hide the transaction ID. Regression test `payment complete failure preserves submitted ID and successful outcome` first failed with `dialog expired`, then passed after preserving results before best-effort browser completion.
2. Losing the finish HTTP response left no way to recover a possibly submitted ID and incorrectly claimed no signature. Regression test `lost finish response recovers transaction by ceremony and reports unknown` first failed without an ID; the Go recovery lookup test first returned 404. Server now saves immutable ID/shard snapshots before submission and final results afterward; `/api/operation` recovers them. Both regressions pass and full example race suite remains green.

The review fixes were completed in one pass. There are no unaddressed reported Critical/Important findings. GitHub CI is configured to run the page tests and localhost Chrome/two-node drill, but remote CI has not run for this local branch.

## Limits and acceptance boundary

- Chrome used virtual credentials and auto-answers. No human Touch ID/Windows Hello or native-text legibility acceptance was performed. Address truncation remains explicitly warned; these results cannot prove all address/amount characters were visible.
- One local user, in-memory passkeys/ceremonies/results. Result recovery expires after 10 minutes and does not survive wallet restart. Keystore stays encrypted on disk, password comes from an environment source.
- Same-shard parallel preparations can use the same nonce; the node arbitrates conflicts. No automatic transaction changes or retries.
- Online gateway discovery currently requires every configured shard reachable. The test exercises explicit gateway/node errors via the HTTP test backend; no production outage or deployment is claimed.
- Source-shard receipts do not establish cross-shard destination credit or finality.
- No push, PR, merge, release or deployment is claimed. Committed source and reproducible evidence are delivered for manual task acceptance.
