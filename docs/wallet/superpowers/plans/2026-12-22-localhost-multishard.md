# Localhost multishard Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [x]`) syntax for tracking.

**Goal:** Connect the SPC drill to a real localhost shard gateway with explicit shard selection and reproducible evidence.
**Architecture:** Extend the existing server with optional online configuration and a Gateway. Keep ceremony transactions immutable and queries explicitly scoped; retain the offline drill.
**Tech Stack:** Go, embedded HTML/JavaScript, existing GoChainKit Gateway/keystore, WebAuthn SPC.
**Spec:** docs/superpowers/specs/2026-12-22-localhost-multishard-design.md (approved in Taskloom).

## Global Constraints

- No signing protocol changes or silent SPC downgrade; no private keys in browser responses.
- Decimal strings for uint64 displays; offline/online and executing shard explicit.
- Separate software-authenticator, real-node and human native-dialog evidence.

## Review Focus

- An unavailable gateway must clear account state and identify the requested shard.
- A late account response must not replace the selected shard's state.
- Editing/switching during authorization must prevent stale submission from this page.
- A submission timeout must preserve the signed transaction ID without claiming rejection.
- Concurrent/repeated ceremonies must not submit twice; nonce is read from the executing shard.

### Task 1: Online server and configuration

**Files:** Create examples/passkey/online.go, online_test.go; modify main.go.
**Interfaces:** newConfiguredServer(ctx context.Context, rpID, origin string, cfg *onlineConfig) (http.Handler,error); existing newServer delegates with nil config. GET /api/account?shard=N, GET /api/transaction?id=HEX&shard=N. Config contains gateway, keystore, key and passwordEnv only.

- [x] Add failing HTTP tests: discover two shards, query independent balance/nonce, prepare/approve SPC per shard, observe only corresponding gateway submit, cancellation never submits, offline gateway gives 502, repeated finish never resubmits.
- [x] Run `go test -run TestOnline -count=1 .` from examples/passkey; expect missing constructor/types first.
- [x] Implement JSON config loading, loopback-only gateway validation, encrypted keystore loading, per-request account/fee refresh, immutable ceremony platform snapshot, submit and explicit status query. For ambiguous submit return ID/shard with submissionUnknown.
- [x] Run the online tests and existing example suite; expect PASS. Commit server feature.

### Task 2: Page integration

**Files:** Modify examples/passkey/index.html; create online-ui.test.cjs.
**Interfaces:** consume Task 1 JSON; keep existing prepare/confirm workflow. New account panel and transaction lookup use explicit shard. Operation identity guards protect responses and authorization continuation.

- [x] Add failing Node tests using page script and a minimal DOM fixture for late account responses and stale approval continuation.
- [x] Run `node --test online-ui.test.cjs`; expect FAIL before implementation.
- [x] Add mode/connection panel, dynamic shard choices, account refresh, transaction status/receipt view. On shard change invalidate operation and prepared transaction. Recheck operation immediately after native authentication before finish.
- [x] Run Node tests and Go example suite; expect PASS. Commit page integration.

### Task 3: Real node evidence and handoff

**Files:** Add docs/localhost-wallet.md, examples/passkey/localhost.example.json, scripts/localhost-wallet-e2e.sh; extend online_test.go for optional live gateway exercise.
**Interfaces:** WALLETKIT_GCK_GATEWAY/KEYSTORE/KEY plus existing password env; GoChainKit pinned module revision.

- [x] Start isolated two-shard nodes and gateway, run per-shard SPC through the HTTP wallet using software authenticator, compare direct node/account and gateway responses, submit and query confirmation/receipt; capture JSON evidence.
- [x] Document startup, browser requirements, cancellation and unavailable node behavior, software vs manual evidence and known limitations.
- [x] Run root and nested module Go tests/race/vet plus Node page tests; arrange fresh independent review and fix material findings. Commit tested final delivery.

Execution: implement inline under the user's authorization to autonomously resolve technical details. A fresh reviewer handles the whole branch before delivery.
