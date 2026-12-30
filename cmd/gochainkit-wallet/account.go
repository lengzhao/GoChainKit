package main

// Account wallet for a sharded platform (docs/sharding/wallet.md).
//
// Every shard is an independent chain and one key holds an independent
// account (balance, nonce, contracts) on each (protocol.md D4). The user names
// the executing chain of every transaction with --shard, and the destination
// chain of a cross-shard transfer with --dst-shard; nothing is derived from
// addresses and a missing shard is an error, never 0. The wallet signs inside
// the process with the encrypted keystore (keystore/signer): the private key
// is decrypted for one signature and never printed, exported or sent. The
// signature covers Shard and DstShard under the executing chain's
// ShardChainID, and the gateway routes by the signed Shard. Platform identity
// (shard count, networks, chains) comes from the gateway or, for offline
// signing, from a saved platform file.

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	keycap "github.com/lengzhao/GoChainKit/cap/keystore"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	accountclient "github.com/lengzhao/GoChainKit/client/account"
	"github.com/lengzhao/GoChainKit/client/gateway"
	"github.com/lengzhao/GoChainKit/cmd/amountcli"
	asset "github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/contract/compiler"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/keystore"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	secret "github.com/lengzhao/GoChainKit/keystore/secret"
	signer "github.com/lengzhao/GoChainKit/keystore/signer"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	accountwallet "github.com/lengzhao/GoChainKit/wallet/account"
)

const accountUsage = `usage: gochainkit-wallet account <command> [flags]

  create     new key in the keystore; prints its address
  address    address of the key (the same on every chain)
  platform   shard count, networks and chains from the gateway (--out saves it for offline signing)
  balance    balance and nonce of the key (or --address) on --shard k, or on every chain with --all
  fees       fee table entry of --shard k, or of every chain with --all
  transfer   sign and submit a transfer on --shard (--to --amount-gck DECIMAL or --amount UNITS [--fee] [--dst-shard d for cross-shard])
  preview    preview local ABI (--source [--out])
  contract | contract-source | export-abi  online --shard --contract [--at] [--out]
  view       --shard --contract --function --gas [--params JSON-array] [--at]
  export-abi offline Active CBOR (--record --out)
  compile    compile Go contract source into a package (--source --out)
  deploy     sign and submit a contract deployment on --shard (--package --gas [--fee])
  call       sign and submit a contract call on --shard (--contract --function [--arg type:value]... [--allowance amount] --gas [--fee])
  bump       replace a queued transaction (--outbox DIR --shard k --nonce n --fee NEW_CAP)
  pending    list local queued transactions (--outbox DIR --shard k)
  replay     rebroadcast missing queued transactions (--outbox DIR --shard k [--watch])
  submit     submit saved signed JSON (--file, - for stdin)
  tx         transaction status (--id [--shard])
  finality   canonical block and installed checkpoint (--shard k --height h)
  track      cross-shard transfer by origin chain and transaction ID, hop by hop
             (--origin k --id tx [--wait --until included|arrived|final])
  receipt    receipt of a confirmed transaction (--id --shard)

  candidate  register locally or on adjacent --dst-shard with a
             self-stake (--member-id --member-keystore dir --amount): the
             member's block-signing key in that keystore (--member-key,
             default "consensus"; password from --member-password-env) signs
             its consent to this account, shard and nonce; --signer-key hex,
             when given, must be that key
  delegate   stake --amount into --candidate's vault on --shard, or from a
             neighbor with --dst-shard d (the principal moves to d)
  unbond     request withdrawal of --shares from --candidate's vault on --shard;
             the shares stop voting at once and unlock one term later
  redeem     redeem matured withdrawal --ticket n of --candidate on --shard
  resign     end the key's candidacy on --shard
  election   candidates, vaults, duty and governed members of --shard
             (--term n for a locked term snapshot, --message id for a vote)
  holding    shares and withdrawal tickets of the key (or --address) in
             --candidate's vault on --shard

Fees use the executing chain's gas price. On dynamic shards the default cap
includes up to 25% headroom. An explicit --fee must cover the current gas
reservation. Actual cost follows gas used. A cross-shard transfer charges only the
executing chain and credits the full amount on --dst-shard; with --wait the
wallet tracks the transaction until arrival by default. Older gateways
without transfer tracking only report an unverified balance change.

transfer, deploy and call with --offline only sign: they need --platform and
--nonce, print the signed transaction and send nothing. --wait waits for
confirmation and prints the receipt. Online signing accepts --save-signed FILE
to save a new private JSON file before broadcasting. Reuse with submit --file FILE.
Use --outbox DIR for shared nonce allocation and durable signing instead.
pending and replay accept --address in place of --key. replay --watch runs
until --timeout, sending only missing transactions at most five times.`

// shard checks a --shard / --dst-shard value. Presence is decided by whether
// the flag was given, never by its value: an absent flag is an error, and an
// explicit negative value is rejected rather than read as "not given".
func shardFlagValue(p *query.Platform, flag string, given bool, v uint64) (uint64, error) {
	if !given {
		return 0, fmt.Errorf("--%s required: every transaction names its chain explicitly", flag)
	}
	if v == 0 {
		return 0, fmt.Errorf("--%s %d: shard numbers are positive", flag, v)
	}
	if _, ok := p.Shard(v); !ok {
		return 0, fmt.Errorf("--%s %d: platform has shards %v", flag, v, p.IDs())
	}
	return v, nil
}

// parseArg reads one typed contract argument: int64:-5, uint64:7, string:hi,
// bytes:<hex>, bool:true.
func parseArg(raw string) (any, error) {
	kind, value, ok := strings.Cut(raw, ":")
	if !ok {
		return nil, fmt.Errorf("argument %q must be type:value", raw)
	}
	switch kind {
	case "int64":
		return strconv.ParseInt(value, 10, 64)
	case "uint64":
		return strconv.ParseUint(value, 10, 64)
	case "string":
		return value, nil
	case "bool":
		return strconv.ParseBool(value)
	case "bytes":
		return hex.DecodeString(value)
	}
	return nil, fmt.Errorf("argument type %q not in int64|uint64|string|bool|bytes", kind)
}

// parseContract accepts a 32-byte hex address or a vm contract_<hex> ID.
func parseContract(raw string) (assetcap.Address, error) {
	if strings.HasPrefix(raw, "contract_") {
		return account.ContractAddress(core.ID(raw))
	}
	return asset.ParseAddress(raw)
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

var trackInterval = time.Second

func runAccount(args []string, stdout io.Writer, stdin io.Reader) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		return errors.New(accountUsage)
	}
	command := args[0]
	f := flag.NewFlagSet("account "+command, flag.ContinueOnError)
	dir := f.String("keystore", "data/wallet-keys", "encrypted keystore directory (password: GOCHAINKIT_KEYSTORE_PASSWORD)")
	keyID := f.String("key", "wallet", "key ID in the keystore")
	api := f.String("api", "http://127.0.0.1:8000", "gateway URL (gochainkit-shard gateway)")
	platformFile := f.String("platform", "", "saved platform file; required with --offline")
	outbox := f.String("outbox", "", "shared private directory for managed signing and replay")
	watch := f.Bool("watch", false, "repeat replay checks until timeout")
	saveSigned := f.String("save-signed", "", "save signed JSON to a new private file before sending")
	offline := f.Bool("offline", false, "sign only: print the signed transaction, send nothing")
	nonce := f.Uint64("nonce", 0, "nonce (default: account nonce + 1 from the gateway)")
	wait := f.Bool("wait", false, "wait for confirmation and print the receipt")
	timeout := f.Duration("timeout", 2*time.Minute, "requests and waiting for the executing chain to confirm (not cross-shard tracking)")
	observe := f.Duration("observe-timeout", 10*time.Minute, "cross-shard --wait / track --wait: tracking budget after the source block, separate from --timeout (4 hops at K=30 take 240 s before finality)")
	heightFlag := f.Uint64("height", 0, "canonical block height for finality")
	originFlag := f.Uint64("origin", 0, "origin chain of a tracked transfer (track; required)")
	until := f.String("until", "arrived", "track --wait / cross-shard --wait: stop at included, arrived or final")
	address := f.String("address", "", "account to query (balance)")
	to := f.String("to", "", "recipient address (transfer)")
	var amount, fee, allowance amountcli.Flag
	gck := f.String("amount-gck", "", "positive GCK transfer amount, up to 18 decimal places")
	f.Var(&allowance, "allowance", "maximum amount the directly called contract can collect in this transaction")
	f.Var(&amount, "amount", "amount (transfer): smallest units (10^18 per coin), or coins with the \"coin\" suffix, e.g. 1.25coin")
	f.Var(&fee, "fee", "fee in smallest units or with the \"coin\" suffix; for contracts the fee cap (default when omitted: the executing chain's quote; an explicit value below it is refused)")
	gas := f.Uint64("gas", 0, "gas limit (deploy, call)")
	pkgFile := f.String("package", "", "contract package from `compile` (deploy)")
	anchor := f.String("at", "", "hex block anchor")
	params := f.String("params", "[]", "JSON view arguments")
	record := f.String("record", "", "offline G01 Active state value")
	source := f.String("source", "", "Go contract source file, one package contract file (compile)")
	out := f.String("out", "", "output file (platform, compile)")
	contractAddr := f.String("contract", "", "contract address or contract_<hex> (call)")
	function := f.String("function", "", "contract function (call)")
	result := f.String("result", "", "decode a call's output as int64|uint64|string|bool|bytes")
	var callArgs multi
	f.Var(&callArgs, "arg", "call argument type:value, repeatable (int64|uint64|string|bool|bytes)")
	file := f.String("file", "-", "signed transaction file (submit)")
	id := f.String("id", "", "transaction ID (tx, receipt)")
	shardFlag := f.Uint64("shard", 0, "executing chain (required for balance, transfer, deploy, call, receipt; never defaults to 0)")
	dstFlag := f.Uint64("dst-shard", 0, "adjacent destination of transfer, candidate or delegate")
	all := f.Bool("all", false, "balance on every chain")
	candidateFlag := f.String("candidate", "", "candidate address (delegate, unbond, redeem, holding)")
	memberID := f.String("member-id", "", "block-signing member ID of a candidate (candidate)")
	signerKey := f.String("signer-key", "", "optional hex ed25519 public key expected in --member-keystore (candidate)")
	memberDir := f.String("member-keystore", "", "encrypted keystore holding the member's block-signing key, e.g. <node dir>/keys (candidate)")
	memberKeyID := f.String("member-key", "consensus", "key ID of the block-signing key in --member-keystore (candidate)")
	memberPassword := f.String("member-password-env", "GOCHAINKIT_KEYSTORE_PASSWORD", "environment variable with the --member-keystore password (candidate)")
	sharesFlag := f.String("shares", "", "share units to unbond (unbond)")
	ticket := f.Uint64("ticket", 0, "withdrawal ticket number (redeem)")
	term := f.Uint64("term", 0, "term snapshot to read (election)")
	message := f.String("message", "", "inbound vote message ID (election)")
	if e := f.Parse(args[1:]); e != nil {
		return e
	}
	if f.NArg() != 0 {
		return fmt.Errorf("unexpected arguments %v", f.Args())
	}
	// Chain flags count when given, whatever their value; reject bad ones
	// before any request, signature or broadcast.
	given := map[string]bool{}
	f.Visit(func(fl *flag.Flag) { given[fl.Name] = true })
	managed := *outbox != ""
	if given["watch"] && command != "replay" {
		return errors.New("--watch requires replay")
	}
	if (command == "bump" || command == "pending" || command == "replay" || given["outbox"]) && !managed {
		return errors.New("--outbox DIR required")
	}
	if managed {
		if given["address"] && (command != "pending" && command != "replay" || given["key"] || *address == "") {
			return errors.New("--address is only for pending or replay without --key")
		}
		if (command == "pending" || command == "replay") && (given["nonce"] || given["fee"] || given["wait"]) {
			return errors.New("pending and replay cover the whole account queue")
		}
		if *offline || given["save-signed"] || given["platform"] {
			return errors.New("--outbox requires online signing without --save-signed or --platform")
		}
		switch command {
		case "transfer", "deploy", "call", "candidate", "delegate", "unbond", "redeem", "resign", "replay", "pending":
		case "bump":
			if *nonce == 0 || !given["fee"] {
				return errors.New("bump requires --nonce and --fee")
			}
		default:
			return errors.New("--outbox requires signing, pending or replay")
		}
	}
	if given["save-signed"] {
		switch command {
		case "transfer", "deploy", "call", "candidate", "delegate", "unbond", "redeem", "resign":
			if *offline || *saveSigned == "" {
				return errors.New("--save-signed requires online signing and a new filename")
			}
		default:
			return errors.New("--save-signed requires a signing command")
		}
	}
	if given["amount-gck"] {
		if command != "transfer" || given["amount"] {
			return errors.New("--amount-gck requires transfer without --amount")
		}
		v, err := assetcap.ParseCoins(*gck)
		if err != nil {
			return err
		}
		if v.IsZero() {
			return errors.New("--amount-gck must be positive")
		}
		amount.Amount = v
	} else if command == "transfer" && given["amount"] {
		fmt.Fprintf(os.Stderr, "--amount: %s smallest units = %s GCK (use --amount-gck for GCK)\n", amount.String(), amount.Coins())
	}
	hasShard, hasDst := given["shard"], given["dst-shard"]
	for name, v := range map[string]uint64{"shard": *shardFlag, "dst-shard": *dstFlag, "origin": *originFlag} {
		if given[name] && v == 0 {
			return fmt.Errorf("--%s %d: shard numbers are positive", name, v)
		}
	}
	// Waiting parameters are checked before anything is signed or sent: a
	// typo must not surface only after the transfer went out.
	if !gateway.ValidStage(*until) {
		return fmt.Errorf("--until %q: want included, arrived or final", *until)
	}
	if *observe <= 0 || *timeout <= 0 {
		return errors.New("--timeout and --observe-timeout must be positive")
	}
	if hasDst && command != "transfer" && command != "delegate" && command != "candidate" {
		return errors.New("--dst-shard applies to transfers, registrations and delegations only")
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	print := func(v any) error {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	gw := &gateway.Gateway{BaseURL: *api, PollInterval: trackInterval, HTTP: &http.Client{Timeout: 30 * time.Second}}
	platform := func() (*query.Platform, error) {
		if *platformFile != "" {
			data, e := os.ReadFile(*platformFile)
			if e != nil {
				return nil, e
			}
			var p query.Platform
			if e = json.Unmarshal(data, &p); e != nil {
				return nil, e
			}
			return &p, p.Validate()
		}
		if *offline {
			return nil, errors.New("--offline needs --platform (save one with `account platform --out`)")
		}
		if hasShard && (command == "pending" || command == "bump" || command == "replay" || hasDst && (command == "candidate" || command == "delegate")) {
			return gw.SigningPlatform(ctx, *shardFlag)
		}
		return gw.Platform(ctx)
	}
	store := func() (keycap.Store, error) {
		return keystore.NewEncryptedFile(keystore.FileConfig{Directory: *dir}, secret.Default())
	}
	key := func() (*accountwallet.Wallet, error) {
		s, e := store()
		if e != nil {
			return nil, e
		}
		return openAccountWallet(ctx, s, *keyID)
	}

	switch command {
	case "contract", "contract-source", "view", "export-abi":
		if command == "export-abi" && *contractAddr == "" {
			break
		}
		if !hasShard || *offline || *source != "" || *record != "" {
			return errors.New("online contract read requires --shard and --contract without offline inputs")
		}
		a, e := parseContract(*contractAddr)
		if e != nil {
			return e
		}
		if _, e = hex.DecodeString(*anchor); e != nil {
			return e
		}
		addr := hex.EncodeToString(a[:])
		var response json.RawMessage
		if command == "view" {
			var args []json.RawMessage
			if *gas == 0 || *function == "" || json.Unmarshal([]byte(*params), &args) != nil || args == nil {
				return errors.New("view needs --gas --function and JSON array parameters")
			}
			e = gw.ContractView(ctx, *shardFlag, *anchor, map[string]any{"address": addr, "gasLimit": *gas, "method": *function, "params": args}, &response)
		} else {
			path := fmt.Sprintf("/v1/shards/%d/contracts/%s", *shardFlag, addr)
			if command == "contract-source" {
				path += "/source"
			} else if command == "export-abi" {
				path += "/abi"
			}
			if *anchor != "" {
				path += "?at=" + *anchor
			}
			e = gw.Query(ctx, path, &response)
		}
		if e != nil {
			return e
		}
		var v struct {
			At       string
			ABI      json.RawMessage
			Source   []byte
			Contract query.Source
		}
		if json.Unmarshal(response, &v) != nil || v.At == "" || (*anchor != "" && !strings.EqualFold(*anchor, v.At)) {
			return errors.New("invalid response anchor")
		}
		if command != "view" && v.Contract.Address != addr {
			return errors.New("contract address mismatch")
		}
		if command == "contract-source" || command == "export-abi" {
			data, h := v.Source, v.Contract.SourceHash
			if command == "export-abi" {
				data, h = v.ABI, v.Contract.ABIHash
				if v.Contract.Status != "Active" {
					return errors.New("ABI unavailable")
				}
			}
			if len(data) == 0 || fmt.Sprintf("%x", sha256.Sum256(data)) != h {
				return errors.New("contract digest mismatch")
			}
			if *out != "" {
				if e := writeExport(*out, data); e != nil {
					return e
				}
			}
		}
		return print(response)
	}
	switch command {
	case "create":
		s, e := store()
		if e != nil {
			return e
		}
		a, e := suite.CreateAddress(ctx, s, keycap.ID(*keyID))
		if e != nil {
			return e
		}
		return print(map[string]string{"key": *keyID, "address": hex.EncodeToString(a[:])})
	case "address":
		w, e := key()
		if e != nil {
			return e
		}
		return print(map[string]any{"key": *keyID, "address": hex.EncodeToString(w.Addr[:])})
	case "platform":
		p, e := gw.Platform(ctx)
		if e != nil {
			return e
		}
		if *out != "" {
			data, _ := json.MarshalIndent(p, "", "  ")
			if e = os.WriteFile(*out, append(data, '\n'), 0o644); e != nil {
				return e
			}
		}
		return print(p)
	case "balance":
		p, e := platform()
		if e != nil {
			return e
		}
		var a assetcap.Address
		if *address != "" {
			if a, e = asset.ParseAddress(*address); e != nil {
				return e
			}
		} else {
			w, e := key()
			if e != nil {
				return e
			}
			a = w.Addr
		}
		type balanceView struct {
			gateway.AccountState
			BalanceGCK string `json:"balanceGCK"`
		}
		if *all {
			var rows []balanceView
			for _, s := range p.IDs() {
				st, e := gw.Account(ctx, s, a)
				if e != nil {
					return fmt.Errorf("shard %d: %w", s, e)
				}
				rows = append(rows, balanceView{st, st.Balance.Coins()})
			}
			return print(rows)
		}
		s, e := shardFlagValue(p, "shard", hasShard, *shardFlag)
		if e != nil {
			return e
		}
		st, e := gw.Account(ctx, s, a)
		if e != nil {
			return e
		}
		return print(balanceView{st, st.Balance.Coins()})
	case "fees":
		p, e := platform()
		if e != nil {
			return e
		}
		if *all {
			return print(p.Shards)
		}
		s, e := shardFlagValue(p, "shard", hasShard, *shardFlag)
		if e != nil {
			return e
		}
		ps, _ := p.Shard(s)
		return print(ps)
	case "preview", "export-abi":
		path, read := *source, compiler.PreviewSource
		if command == "export-abi" {
			if *record == "" || *out == "" || *source != "" {
				return errors.New("export-abi requires --record and --out only")
			}
			path, read = *record, compiler.ReadActive
		} else if path == "" || *record != "" {
			return errors.New("preview needs --source without --record")
		}
		data, e := os.ReadFile(path)
		if e != nil {
			return e
		}
		v, e := read(data)
		if e != nil {
			return e
		}
		if *out != "" {
			if e := writeExport(*out, v.ABI); e != nil {
				return e
			}
		}
		return print(v)
	case "compile":
		if *source == "" || *out == "" {
			return errors.New("compile needs --source and --out")
		}
		work, e := os.MkdirTemp("", "gck-contract-")
		if e != nil {
			return e
		}
		defer os.RemoveAll(work)
		src, e := os.ReadFile(*source)
		if e != nil {
			return e
		}
		var warnings []string
		pkg, e := compiler.CompileWithWarnings(ctx, string(src), work, func(s string) { warnings = append(warnings, s) })
		if e != nil {
			return e
		}
		if e = os.WriteFile(*out, pkg, 0o644); e != nil {
			return e
		}
		result := map[string]any{"package": *out, "bytes": len(pkg)}
		if len(warnings) > 0 {
			result["warnings"] = warnings
		}
		return print(result)
	case "election", "holding":
		p, e := platform()
		if e != nil {
			return e
		}
		s, e := shardFlagValue(p, "shard", hasShard, *shardFlag)
		if e != nil {
			return e
		}
		path := fmt.Sprintf("/v1/shards/%d/election", s)
		switch {
		case command == "holding":
			c, e := asset.ParseAddress(*candidateFlag)
			if e != nil {
				return fmt.Errorf("--candidate: %w", e)
			}
			a := assetcap.Address{}
			if *address != "" {
				if a, e = asset.ParseAddress(*address); e != nil {
					return e
				}
			} else {
				w, e := key()
				if e != nil {
					return e
				}
				a = w.Addr
			}
			path += fmt.Sprintf("/vaults/%x/holders/%x", c[:], a[:])
		case given["term"]:
			path += fmt.Sprintf("/terms/%d", *term)
		case *message != "":
			path = strings.TrimSuffix(path, "/election") + "/messages/" + *message
		}
		var out json.RawMessage
		if e := gw.Query(ctx, path, &out); e != nil {
			return e
		}
		return print(out)
	case "transfer", "deploy", "call", "candidate", "delegate", "unbond", "redeem", "resign", "bump", "pending", "replay":
		p, e := platform()
		if e != nil {
			return e
		}
		shard, e := shardFlagValue(p, "shard", hasShard, *shardFlag)
		if e != nil {
			return e
		}
		var dst *uint64
		if hasDst {
			d, e := shardFlagValue(p, "dst-shard", true, *dstFlag)
			if e != nil {
				return e
			}
			if d == shard {
				return fmt.Errorf("--dst-shard %d equals --shard: omit --dst-shard", d)
			}
			dst = &d
		}
		if command == "pending" || command == "replay" {
			var owner assetcap.Address
			if given["address"] {
				owner, e = asset.ParseAddress(*address)
				if e != nil {
					return e
				}
			} else {
				w, err := key()
				if err != nil {
					return err
				}
				owner = w.Addr
			}
			return queuePath(*outbox, p.ChainID(shard), shard, owner).run(ctx, gw, command == "replay", *watch, print)
		}
		w, e := key()
		if e != nil {
			return e
		}
		build := func(n uint64, prior *account.Transaction) (query.Signed, error) {
			if (command == "deploy" || command == "call") && *gas == 0 {
				return query.Signed{}, errors.New("--gas required")
			}
			var t account.Transaction
			var deployed assetcap.Address
			var member *accountwallet.CandidateSigner
			switch command {
			case "bump":
				if prior == nil || !account.FeeBump(prior.MaxFee, fee.Amount) {
					return query.Signed{}, errors.New("raise fee cap by at least 10%")
				}
				t = *prior
				t.Signature = nil
			case "transfer":
				recipient, e := asset.ParseAddress(*to)
				if e != nil {
					return query.Signed{}, e
				}
				if amount.IsZero() {
					return query.Signed{}, errors.New("--amount required")
				}
				t = w.Transfer(recipient, amount.Amount, assetcap.Amount{}, n, dst)
			case "deploy":
				pkg, e := os.ReadFile(*pkgFile)
				if e != nil {
					return query.Signed{}, e
				}
				if t, deployed, e = w.Deploy(p, shard, pkg, *gas, assetcap.Amount{}, n); e != nil {
					return query.Signed{}, e
				}
			case "call":
				c, e := parseContract(*contractAddr)
				if e != nil {
					return query.Signed{}, e
				}
				values := make([]any, 0, len(callArgs))
				for _, raw := range callArgs {
					v, e := parseArg(raw)
					if e != nil {
						return query.Signed{}, e
					}
					values = append(values, v)
				}
				if t, e = w.Call(c, *function, values, *gas, assetcap.Amount{}, n); e != nil {
					return query.Signed{}, e
				}
				t.Allowance = allowance.Amount
			default:
				if command == "candidate" {
					device, e := memberSigner(ctx, *memberDir, *memberKeyID, *memberPassword, *signerKey)
					if e != nil {
						return query.Signed{}, e
					}
					member = &accountwallet.CandidateSigner{Signer: device, Verifier: suite.Verifier{}}
					pub, e := device.PublicKey(ctx)
					if e != nil {
						return query.Signed{}, e
					}
					*signerKey = hex.EncodeToString(pub.Bytes)
				}
				if t, e = stakeTransaction(command, n, dst, amount.Amount, *candidateFlag, *memberID, *signerKey, *sharesFlag, *ticket); e != nil {
					return query.Signed{}, e
				}
			}
			var override *assetcap.Amount
			if given["fee"] {
				override = &fee.Amount
			}
			signed, e := w.QuoteAndSign(ctx, p, shard, t, override, member)
			if e != nil {
				return query.Signed{}, e
			}
			if command == "transfer" {
				if _, err := amount.Add(signed.Fee); err != nil {
					return query.Signed{}, err
				}
			}
			if command == "deploy" {
				signed.Contract = hex.EncodeToString(deployed[:])
			}
			return signed, nil
		}
		var signed query.Signed
		var managedQueue *queue
		if managed {
			box := queuePath(*outbox, p.ChainID(shard), shard, w.Addr)
			managedQueue = &box
			for attempt := 0; attempt < 3; attempt++ {
				st, err := gw.Account(ctx, shard, w.Addr)
				if err != nil {
					return err
				}
				e = box.withStore(ctx, func(o accountwallet.Outbox) error {
					var err error
					signed, err = o.Prepare(ctx, st.Nonce, *nonce, command == "bump", build)
					return err
				})
				if !errors.Is(e, accountwallet.ErrStaleNonce) {
					break
				}
			}
		} else {
			n := *nonce
			if n == 0 {
				if *offline {
					return errors.New("--offline needs --nonce")
				}
				st, e := gw.Account(ctx, shard, w.Addr)
				if e != nil {
					return e
				}
				if st.Nonce == ^uint64(0) {
					return errors.New("account nonce exhausted")
				}
				n = st.Nonce + 1
			}
			signed, e = build(n, nil)
		}
		if e != nil {
			return e
		}
		if *offline {
			return print(displaySigned(signed))
		}
		if *saveSigned != "" {
			if err := saveSubmission(*saveSigned, signed); err != nil {
				return fmt.Errorf("signed transaction not sent: %w", err)
			}
		}
		err := submit(ctx, gw, managedQueue, signed, *wait, *observe, *until, *result, print)
		if err != nil && managed {
			return fmt.Errorf("queued transaction %s nonce %d: %w", signed.ID, signed.Nonce, err)
		}
		return err
	case "submit":
		var r io.Reader = stdin
		if *file != "-" {
			fh, e := os.Open(*file)
			if e != nil {
				return e
			}
			defer fh.Close()
			r = fh
		}
		var signed query.Signed
		if e := json.NewDecoder(io.LimitReader(r, 8<<20)).Decode(&signed); e != nil {
			return fmt.Errorf("signed transaction: %w", e)
		}
		return submit(ctx, gw, nil, signed, *wait, *observe, *until, *result, print)
	case "finality":
		if !hasShard || !given["height"] {
			return errors.New("--shard and --height required")
		}
		result, err := gw.Finality(ctx, *shardFlag, *heightFlag)
		if err != nil {
			return err
		}
		return print(result)
	case "track":
		if !given["origin"] {
			return errors.New("--origin required: a transfer is identified by its origin chain and transaction ID")
		}
		if _, e := hex.DecodeString(*id); e != nil || len(*id) != 64 {
			return errors.New("--id must be 64 hex characters")
		}
		mode := ""
		if *wait {
			mode = *until
		}
		// Tracking has its own budget (--observe-timeout), not --timeout.
		t, e := gw.Track(context.WithoutCancel(ctx), *originFlag, strings.ToLower(*id), mode, *observe)
		if e != nil {
			return e
		}
		return print(t)
	case "tx", "receipt":
		if _, e := hex.DecodeString(*id); e != nil || len(*id) != 64 {
			return errors.New("--id must be 64 hex characters")
		}
		if command == "tx" && !hasShard {
			var st map[string]any
			if e := gw.Query(ctx, "/v1/transactions/"+strings.ToLower(*id), &st); e != nil {
				return e
			}
			return print(st)
		}
		if !hasShard {
			return errors.New("--shard required")
		}
		if command == "tx" {
			st, e := gw.Transaction(ctx, strings.ToLower(*id), *shardFlag)
			if e != nil {
				return e
			}
			return print(st)
		}
		get := gw.Receipt
		if *wait {
			get = gw.Wait
		}
		rawReceipt, e := get(ctx, strings.ToLower(*id), *shardFlag)
		if e != nil {
			return e
		}
		r, e := accountclient.DecodeReceipt(rawReceipt)
		if e != nil {
			return e
		}
		if e = r.Decode(*result); e != nil {
			return e
		}
		return print(displayReceipt(r))
	}
	return fmt.Errorf("unknown account command %q\n%s", command, accountUsage)
}

func displaySigned(s query.Signed) any {
	return struct {
		query.Signed
		AmountGCK string `json:"amountGCK"`
		FeeGCK    string `json:"feeGCK"`
		TotalGCK  string `json:"totalGCK,omitempty"`
	}{s, s.Amount.Coins(), s.Fee.Coins(), transferTotal(s)}
}
func transferTotal(s query.Signed) string {
	if s.Kind != "transfer" {
		return ""
	}
	total, err := s.Amount.Add(s.Fee)
	if err != nil {
		return ""
	}
	return total.Coins()
}
func displayReceipt(r accountclient.Receipt) any {
	return struct {
		accountclient.Receipt
		FeeGCK string `json:"feeGCK"`
	}{r, r.Fee.Coins()}
}
func submit(ctx context.Context, gw *gateway.Gateway, box *queue, signed query.Signed, wait bool, observe time.Duration, until, result string, print func(any) error) error {
	// The signed bytes, not the summary fields, say where value goes.
	t, e := accountwallet.DecodeSigned(signed)
	if e != nil {
		return e
	}
	var dst *gateway.DestinationObservation
	call, native := t.Native()
	vote := native && (call.Method == "Delegate" || call.Method == "Register") && call.Destination() != nil
	if wait && vote {
		if id, err := hex.DecodeString(signed.MessageID); err != nil || len(id) != 32 {
			return fmt.Errorf("invalid vote message ID")
		}
	}
	if wait && t.CrossTransfer() {
		target, amount := call.Target(), call.Amount()
		st, e := gw.Account(ctx, *t.Destination(), target)
		if e != nil {
			return fmt.Errorf("destination shard %d: %w", *t.Destination(), e)
		}
		dst = gateway.NewObservation(*t.Destination(), target, amount, st.Balance)
	}
	a, e := box.send(ctx, gw, signed)
	if e != nil {
		return e
	}
	if !wait {
		return print(map[string]any{"submitted": displaySigned(signed), "admission": a})
	}
	rawReceipt, e := gw.Wait(ctx, signed.ID, signed.Shard)
	if e != nil {
		// Keep what the submission established: the nonce the wallet chose
		// and the node's admission tell a missing predecessor from a drop.
		return fmt.Errorf("%w (nonce %d, admission %q)", e, t.Nonce, a.Status)
	}
	r, e := accountclient.DecodeReceipt(rawReceipt)
	if e != nil {
		return e
	}
	if e = r.Decode(result); e != nil {
		return e
	}
	out := map[string]any{"submitted": displaySigned(signed), "receipt": displayReceipt(r)}
	if vote {
		vctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), observe)
		defer cancel()
		v, err := accountclient.WaitVote(vctx, gw, signed.MessageID, call)
		if err != nil {
			return fmt.Errorf("source confirmed on shard %d, check message %s on shard %d: %w", signed.Shard, signed.MessageID, *call.Destination(), err)
		}
		out["vote"] = v
	}
	if dst != nil {
		// S6: follow the transfer by origin and transaction ID. A gateway
		// without the endpoint gets the unverified balance observation.
		// The source confirmation used --timeout; tracking gets its own
		// budget so a multi-hop route (i×K per hop) is not cut short.
		tctx := context.WithoutCancel(ctx)
		t, e := gw.Track(tctx, signed.Shard, signed.ID, until, observe)
		switch {
		case errors.Is(e, gateway.ErrNoTransferQuery):
			gw.ObserveDestination(tctx, dst, observe)
			out["destination"] = dst
		case e != nil:
			return fmt.Errorf("track transfer: %w", e)
		default:
			out["transfer"] = t
		}
	}
	return print(out)
}

// memberSigner opens the candidate member's block-signing key in its own
// keystore (a node's keys directory), separate from the paying account key.
func memberSigner(ctx context.Context, dir, keyID, passwordEnv, want string) (signcap.Signer, error) {
	if dir == "" {
		return nil, errors.New("candidate needs --member-keystore: the member's block-signing key must sign its registration")
	}
	source, e := secret.NewEnvironment(secret.Config{Environment: passwordEnv}, struct{}{})
	if e != nil {
		return nil, e
	}
	store, e := keystore.NewEncryptedFile(keystore.FileConfig{Directory: dir}, source)
	if e != nil {
		return nil, e
	}
	s, e := signer.New(signer.Config{KeyID: keycap.ID(keyID)}, signer.Deps{Store: store})
	if e != nil {
		return nil, e
	}
	pub, e := s.PublicKey(ctx)
	if e != nil {
		return nil, fmt.Errorf("member key %s in %s: %w", keyID, dir, e)
	}
	if pub.Algorithm != suite.Algorithm || len(pub.Bytes) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("member key %s is not a %s key", keyID, suite.Algorithm)
	}
	if want != "" && !strings.EqualFold(want, hex.EncodeToString(pub.Bytes)) {
		return nil, fmt.Errorf("--signer-key %s is not the key %s in --member-keystore", want, hex.EncodeToString(pub.Bytes))
	}
	return s, nil
}

// stakeTransaction builds a vault transaction (validator-election.md).
func stakeTransaction(command string, nonce uint64, dst *uint64, amount assetcap.Amount, candidate, memberID, signerKey, shares string, ticket uint64) (account.Transaction, error) {
	t := account.Transaction{Nonce: nonce}
	var target assetcap.Address
	if command == "delegate" || command == "unbond" || command == "redeem" {
		var err error
		if target, err = asset.ParseAddress(candidate); err != nil {
			return t, fmt.Errorf("--candidate: %w", err)
		}
	}
	var args any
	method := strings.ToUpper(command[:1]) + command[1:]
	switch command {
	case "candidate":
		key, e := hex.DecodeString(signerKey)
		if e != nil || len(key) != ed25519.PublicKeySize || memberID == "" || amount.IsZero() {
			return t, errors.New("candidate needs --member-id, --signer-key (hex ed25519 public key) and --amount")
		}
		method = "Register"
		args = system.CandidatePayload{ToShard: dst, Stake: amount, Candidate: &system.Candidate{Member: valcap.Member{ID: core.ID(memberID), Key: signcap.PublicKey{Algorithm: suite.Algorithm, Bytes: key}}}}
	case "delegate":
		if amount.IsZero() {
			return t, errors.New("--amount required")
		}
		args = system.DelegatePayload{Amount: amount, ToShard: dst, Candidate: target}

	case "unbond":
		q, e := assetcap.ParseAmount(shares)
		if e != nil || q.IsZero() {
			return t, errors.New("--shares must be a positive count of share units")
		}
		s := assetcap.SharesOf(q)
		args = system.UnbondPayload{Shares: &s, Candidate: target}

	case "redeem":
		if ticket == 0 {
			return t, errors.New("--ticket required")
		}
		args = system.RedeemPayload{TicketID: ticket, Candidate: target}

	case "resign":
		args = struct{}{}
	}
	p, err := system.Election.Call(method, args)
	t.Call = p
	if err == nil && (command == "candidate" || command == "delegate") {
		t.Allowance = amount
	}
	return t, err
}

func openAccountWallet(ctx context.Context, store keycap.Store, id string) (*accountwallet.Wallet, error) {
	s, err := signer.New(signer.Config{KeyID: keycap.ID(id)}, signer.Deps{Store: store})
	if err != nil {
		return nil, err
	}
	return accountwallet.New(ctx, s)
}

func writeExport(path string, data []byte) error {
	file, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if e != nil {
		return e
	}
	_, e = file.Write(data)
	return errors.Join(e, file.Close())
}

func saveSubmission(path string, s query.Signed) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if err = json.NewEncoder(f).Encode(s); err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}
