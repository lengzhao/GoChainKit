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
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/lengzhao/GoChainKit/model/system"

	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	keycap "github.com/lengzhao/GoChainKit/cap/keystore"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	"github.com/lengzhao/GoChainKit/keystore"
	secret "github.com/lengzhao/GoChainKit/keystore/secret"
	signer "github.com/lengzhao/GoChainKit/keystore/signer"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/utxo/wallet"
	"github.com/lengzhao/GoChainKit/shard"
)

const accountUsage = `usage: gochainkit-wallet account <command> [flags]

  create     new key in the keystore; prints its address
  address    address of the key (the same on every chain)
  platform   shard count, networks and chains from the gateway (--out saves it for offline signing)
  balance    balance and nonce of the key (or --address) on --shard k, or on every chain with --all
  fees       fee table entry of --shard k, or of every chain with --all
  transfer   sign and submit a transfer on --shard (--to --amount [--fee] [--dst-shard d for cross-shard])
  compile    compile Go contract source into a package (--source --out)
  deploy     sign and submit a contract deployment on --shard (--package --gas [--fee])
  call       sign and submit a contract call on --shard (--contract --function [--arg type:value]... --gas [--fee])
  submit     submit a transaction signed with --offline (--file, - for stdin)
  tx         transaction status (--id [--shard])
  track      cross-shard transfer by origin chain and transaction ID, hop by hop
             (--origin k --id tx [--wait --until included|arrived|final])
  receipt    receipt of a confirmed transaction (--id --shard)

  candidate  register the key as a block-producer candidate on --shard with a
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

Fees are quoted by the executing chain: without --fee the wallet pays the
chain's minimum (contracts: gas × the chain's gas price); an explicit --fee
below it is refused before signing. A cross-shard transfer charges only the
executing chain and credits the full amount on --dst-shard; with --wait the
wallet tracks the transaction until arrival by default. Older gateways
without transfer tracking only report an unverified balance change.

transfer, deploy and call with --offline only sign: they need --platform and
--nonce, print the signed transaction and send nothing. --wait waits for
confirmation and prints the receipt.`

// Platform is what a wallet needs to sign for and route to every shard.
type Platform struct {
	Platform   string          `json:"platform"`
	ShardCount uint64          `json:"shardCount"`
	Shards     []PlatformShard `json:"shards"`
}

type PlatformShard struct {
	ID      uint64    `json:"id"`
	Network string    `json:"network"`
	Chain   string    `json:"chain"` // hex ShardChainID, the signing domain
	Fees    ChainFees `json:"fees"`
}

// ChainFees is one chain's fee table entry (protocol.md 各链独立定价): the
// minimum Fee of a local and a cross-shard transfer and the contract gas
// price, in force from local height From. Only the executing chain charges.
type ChainFees struct {
	From          uint64          `json:"from"`
	Transfer      assetcap.Amount `json:"transfer"`
	CrossTransfer assetcap.Amount `json:"crossTransfer"`
	GasPrice      assetcap.Amount `json:"gasPrice"`
}

// gasPrice is the chain's contract gas price; zero keeps the default
// schedule's price.
func (f ChainFees) gasPrice() assetcap.Amount {
	if f.GasPrice.IsZero() {
		return account.DefaultGasSchedule.GasPrice
	}
	return f.GasPrice
}

// Quote is the minimum Fee of t on chain shard: the chain's transfer or
// cross-shard minimum, or GasLimit × gas price for contracts.
func (p *Platform) Quote(shard uint64, t account.Transaction) (assetcap.Amount, error) {
	ps, ok := p.get(shard)
	if !ok {
		return assetcap.Amount{}, fmt.Errorf("shard %d not in platform (shards %v)", shard, p.ids())
	}
	f := ps.Fees
	if t.CrossTransfer() {
		return f.CrossTransfer, nil
	}
	if call, ok := t.Native(); ok {
		if call.Method == "Delegate" && call.Destination() != nil {
			return f.CrossTransfer, nil
		}
		return f.Transfer, nil
	}
	switch t.Kind {
	case account.KindTransfer:
		return f.Transfer, nil
	case account.KindDeploy, account.KindCall:
		q, err := f.gasPrice().MulUint64(t.Gas())
		if err != nil {
			return assetcap.Amount{}, errors.New("gas × gas price overflows")
		}
		return q, nil
	}
	return assetcap.Amount{}, fmt.Errorf("no quote for kind %d", t.Kind)
}

func (p *Platform) check() error {
	if p.ShardCount == 0 || int(p.ShardCount) != len(p.Shards) {
		return fmt.Errorf("platform: shardCount %d with %d shards", p.ShardCount, len(p.Shards))
	}
	for i, s := range p.Shards {
		if s.ID == 0 || i > 0 && s.ID <= p.Shards[i-1].ID || s.Network == "" {
			return fmt.Errorf("platform: shard %d incomplete or out of order", s.ID)
		}
		if c, e := hex.DecodeString(s.Chain); e != nil || len(c) == 0 {
			return fmt.Errorf("platform: shard %d chain unknown (unreachable when saved?)", s.ID)
		}
	}
	return nil
}

// get returns shard id; IDs are sparse once the root creates shards.
func (p *Platform) get(id uint64) (*PlatformShard, bool) {
	for i := range p.Shards {
		if p.Shards[i].ID == id {
			return &p.Shards[i], true
		}
	}
	return nil, false
}

func (p *Platform) ids() []uint64 {
	out := make([]uint64, len(p.Shards))
	for i, s := range p.Shards {
		out[i] = s.ID
	}
	return out
}

// shard checks a --shard / --dst-shard value. Presence is decided by whether
// the flag was given, never by its value: an absent flag is an error, and an
// explicit negative value is rejected rather than read as "not given".
func (p *Platform) shard(flag string, given bool, v uint64) (uint64, error) {
	if !given {
		return 0, fmt.Errorf("--%s required: every transaction names its chain explicitly", flag)
	}
	if v == 0 {
		return 0, fmt.Errorf("--%s %d: shard numbers are positive", flag, v)
	}
	if _, ok := p.get(v); !ok {
		return 0, fmt.Errorf("--%s %d: platform has shards %v", flag, v, p.ids())
	}
	return v, nil
}

func (p *Platform) chain(s uint64) core.ID {
	ps, _ := p.get(s)
	c, _ := hex.DecodeString(ps.Chain)
	return core.ID(c)
}

// Signed is a signed transaction ready for submission.
type Signed struct {
	MessageID string          `json:"messageID,omitempty"`
	ID        string          `json:"id"`
	Shard     uint64          `json:"shard"`
	DstShard  *uint64         `json:"dstShard,omitempty"`
	Kind      string          `json:"kind"`
	Operation string          `json:"operation"`
	Fee       assetcap.Amount `json:"fee"`             // charged on Shard only (cap for contracts)
	Amount    assetcap.Amount `json:"amount,omitzero"` // credited in full on DstShard for xtransfer
	Nonce     uint64          `json:"nonce"`
	Contract  string          `json:"contract,omitempty"` // deploy: the contract's 32-byte address
	Data      string          `json:"data"`               // base64 canonical transaction
}

// Gateway is a minimal client of `gochainkit-shard gateway`.
type Gateway struct {
	base string
	http *http.Client
}

// APIError is a non-2xx gateway or node answer.
type APIError struct {
	Status int
	Code   string
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("HTTP %d %s: %s", e.Status, e.Code, strings.TrimSpace(e.Body))
}

func (g *Gateway) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, e := json.Marshal(in)
		if e != nil {
			return e
		}
		body = bytes.NewReader(data)
	}
	req, e := http.NewRequestWithContext(ctx, method, strings.TrimRight(g.base, "/")+path, body)
	if e != nil {
		return e
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, e := g.http.Do(req)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	data, e := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if e != nil {
		return e
	}
	if resp.StatusCode/100 != 2 {
		var wire struct {
			Error struct{ Code string } `json:"error"`
		}
		_ = json.Unmarshal(data, &wire)
		return &APIError{Status: resp.StatusCode, Code: wire.Error.Code, Body: string(data)}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

func (g *Gateway) Platform(ctx context.Context) (*Platform, error) {
	var in struct {
		Platform   string `json:"platform"`
		ShardCount uint64 `json:"shardCount"`
		Shards     []struct {
			ID        uint64 `json:"id"`
			Network   string `json:"network"`
			Chain     string `json:"chain"`
			Reachable bool   `json:"reachable"`
			Error     string `json:"error"`
		} `json:"shards"`
	}
	if e := g.do(ctx, "GET", "/v1/shards", nil, &in); e != nil {
		return nil, e
	}
	p := &Platform{Platform: in.Platform, ShardCount: in.ShardCount}
	for _, s := range in.Shards {
		if !s.Reachable {
			return nil, fmt.Errorf("shard %d unreachable: %s", s.ID, s.Error)
		}
		var fees struct {
			From uint64    `json:"from"`
			Fees ChainFees `json:"fees"`
		}
		if e := g.do(ctx, "GET", fmt.Sprintf("/v1/fees?shard=%d", s.ID), nil, &fees); e != nil {
			return nil, fmt.Errorf("shard %d fees: %w", s.ID, e)
		}
		fees.Fees.From = fees.From
		p.Shards = append(p.Shards, PlatformShard{ID: s.ID, Network: s.Network, Chain: s.Chain, Fees: fees.Fees})
	}
	return p, p.check()
}

// AccountState is one chain's GET /v1/accounts/{address}.
type AccountState struct {
	Address string          `json:"address"`
	Shard   uint64          `json:"shard"`
	Balance assetcap.Amount `json:"balance"`
	// Coins is Balance in coins (10^18 smallest units each), for display.
	Coins string `json:"balanceCoins,omitempty"`
	Nonce uint64 `json:"nonce,string"`
	At    string `json:"at"`
}

// Account reads a's account on shard s through the gateway's per-shard API.
func (g *Gateway) Account(ctx context.Context, s uint64, a assetcap.Address) (AccountState, error) {
	var out AccountState
	e := g.do(ctx, "GET", fmt.Sprintf("/v1/shards/%d/accounts/%s", s, hex.EncodeToString(a[:])), nil, &out)
	out.Shard, out.Coins = s, out.Balance.Coins()
	return out, e
}

// Admission is the node's answer to a submission.
type Admission struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	BlockID string `json:"blockId,omitempty"`
}

// ErrDuplicate reports a submission of an already confirmed transaction: the
// node answers idempotently and the transaction is not executed again.
var ErrDuplicate = errors.New("duplicate transaction")

func (g *Gateway) Submit(ctx context.Context, s Signed) (Admission, error) {
	var a Admission
	if e := g.do(ctx, "POST", "/v1/transactions", map[string]string{"data": s.Data}, &a); e != nil {
		return a, e
	}
	if a.Status == "confirmed" {
		return a, fmt.Errorf("%w: %s already confirmed in block %s on shard %d; not executed again", ErrDuplicate, a.ID, a.BlockID, s.Shard)
	}
	return a, nil
}

// TxStatus is GET /v1/transactions/{id} on one shard.
type TxStatus struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	BlockID string `json:"blockId,omitempty"`
	Index   uint64 `json:"index,string"`
	Head    string `json:"head,omitempty"`
}

func (g *Gateway) Transaction(ctx context.Context, id string, s uint64) (TxStatus, error) {
	var out TxStatus
	e := g.do(ctx, "GET", "/v1/transactions/"+id+"?shard="+strconv.FormatUint(s, 10), nil, &out)
	return out, e
}

// Receipt adds the canonical transaction location to the common execution receipt.
type Receipt struct {
	ID      string `json:"id"`
	Shard   uint64 `json:"shard"`
	BlockID string `json:"blockId"`
	Index   uint64 `json:"index,string"`
	account.Receipt
	Result any `json:"result,omitempty"` // decoded call output (--result)
}

// decode sets Result from a successful call's output as type kind.
func (r *Receipt) decode(kind string) error {
	if kind == "" || r.Status != account.StatusSuccess || r.Output == nil {
		return nil
	}
	var e error
	switch kind {
	case "int64":
		var v int64
		e = contract.DecodeOutput(r.Output, &v)
		r.Result = v
	case "uint64":
		var v uint64
		e = contract.DecodeOutput(r.Output, &v)
		r.Result = v
	case "string":
		var v string
		e = contract.DecodeOutput(r.Output, &v)
		r.Result = v
	case "bool":
		var v bool
		e = contract.DecodeOutput(r.Output, &v)
		r.Result = v
	case "bytes":
		var v []byte
		e = contract.DecodeOutput(r.Output, &v)
		r.Result = hex.EncodeToString(v)
	default:
		return fmt.Errorf("--result %q not in int64|uint64|string|bool|bytes", kind)
	}
	return e
}

func (g *Gateway) Receipt(ctx context.Context, id string, s uint64) (Receipt, error) {
	var in struct {
		ID      string `json:"id"`
		Data    []byte `json:"data"`
		BlockID string `json:"blockId"`
		Index   uint64 `json:"index,string"`
	}
	if e := g.do(ctx, "GET", fmt.Sprintf("/v1/shards/%d/receipts/%s", s, id), nil, &in); e != nil {
		return Receipt{}, e
	}
	out := Receipt{ID: in.ID, Shard: s, BlockID: in.BlockID, Index: in.Index}
	r, err := account.DecodeReceipt(in.Data)
	if err != nil {
		return Receipt{}, err
	}
	out.Receipt = r
	return out, nil
}

// Wait polls until id is confirmed on shard s, then returns its receipt.
func (g *Gateway) Wait(ctx context.Context, id string, s uint64) (Receipt, error) {
	for {
		st, e := g.Transaction(ctx, id, s)
		if e == nil && st.Status == "confirmed" {
			return g.Receipt(ctx, id, s)
		}
		var api *APIError
		if e != nil && !(errors.As(e, &api) && api.Status == http.StatusNotFound) {
			return Receipt{}, e
		}
		select {
		case <-ctx.Done():
			return Receipt{}, fmt.Errorf("transaction %s not confirmed on shard %d: %w", id, s, ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// Wallet signs with one keystore key.
type Wallet struct {
	signer *signer.Signer
	Key    ed25519.PublicKey
	Addr   assetcap.Address
}

func openWallet(ctx context.Context, store keycap.Store, id string) (*Wallet, error) {
	s, e := signer.New(signer.Config{KeyID: keycap.ID(id)}, signer.Deps{Store: store})
	if e != nil {
		return nil, e
	}
	pub, e := s.PublicKey(ctx)
	if e != nil {
		return nil, e
	}
	if pub.Algorithm != account.KeyAlgorithm || len(pub.Bytes) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("key %s is not an account key", id)
	}
	return &Wallet{signer: s, Key: ed25519.PublicKey(pub.Bytes), Addr: asset.AddressOf(pub.Bytes)}, nil
}

// Sign sets the executing chain and signs t under that chain's ID; the
// signature covers Shard and DstShard.
func (w *Wallet) Sign(ctx context.Context, p *Platform, shard uint64, t account.Transaction) (Signed, error) {
	if _, ok := p.get(shard); !ok {
		return Signed{}, fmt.Errorf("shard %d not in platform", shard)
	}
	if _, ok := p.get(deref(t.Destination())); t.Destination() != nil && !ok {
		return Signed{}, fmt.Errorf("destination shard %d not in platform", *t.Destination())
	}
	if t.CrossTransfer() && (t.Destination() == nil || !shardcap.Adjacent(shard, *t.Destination())) {
		return Signed{}, fmt.Errorf("cross-shard transfer requires a destination adjacent to shard %d", shard)
	}
	t.Shard = account.ShardID(shard)
	chain := p.chain(shard)
	if e := t.Sign(ctx, w.signer, chain); e != nil {
		return Signed{}, e
	}
	tx, e := account.Wrap(t, chain)
	if e != nil {
		return Signed{}, e
	}
	data, e := json.Marshal(t)
	if e != nil {
		return Signed{}, e
	}
	if call, ok := t.Native(); ok && call.Method == "Delegate" && t.Destination() != nil && !shardcap.Adjacent(shard, *t.Destination()) {
		return Signed{}, fmt.Errorf("cross-shard delegation requires a destination adjacent to shard %d", shard)
	}
	kind := map[uint8]string{account.KindTransfer: "transfer", account.KindDeploy: "deploy", account.KindCall: "call"}[t.Kind]
	operation := kind
	var amount assetcap.Amount
	if p, ok := t.Payload.(*account.TransferPayload); ok {
		amount = p.Amount

	}
	if call, ok := t.Native(); ok {
		operation = strings.ToLower(call.Method[:1]) + call.Method[1:]
		if call.Method == "Transfer" {
			operation = "xtransfer"
		}
		if call.Method == "RegisterCandidate" {
			operation = "candidate"
		}
		amount = call.Amount()
	}
	var messageID string
	if operation == "xtransfer" || operation == "delegate" && t.Destination() != nil {
		if platform, err := hex.DecodeString(p.Platform); err == nil && len(platform) == 32 {
			id := shardcap.MessageID([32]byte(platform), shard, [32]byte([]byte(tx.ID())), 0)
			messageID = hex.EncodeToString(id[:])
		}
	}
	return Signed{MessageID: messageID, ID: hex.EncodeToString([]byte(tx.ID())), Shard: shard, DstShard: t.Destination(), Kind: kind, Operation: operation, Nonce: t.Nonce, Fee: t.Fee, Amount: amount, Data: base64.StdEncoding.EncodeToString(data)}, nil
}

// Transfer builds a transfer on the executing chain, or a cross-shard one
// credited on chain dst when dst is set; to may be the sender itself.
func (w *Wallet) Transfer(to assetcap.Address, amount, fee assetcap.Amount, nonce uint64, dst *uint64) account.Transaction {
	if dst == nil {
		return account.Transaction{Kind: account.KindTransfer, Nonce: nonce, Fee: fee, Payload: &account.TransferPayload{To: to, Amount: amount}}
	}
	return account.Transaction{Kind: account.KindCall, Nonce: nonce, Fee: fee, Payload: system.CrossShard.MustCall("Transfer", system.TransferArgs{DstShard: *dst, To: to, Amount: amount})}
}

// Deploy builds a deployment of pkg on chain shard and returns its code
// address: it depends on the package alone, so the same package has the same
// address on every chain, each chain with its own state, and deploys once
// per chain.
func (w *Wallet) Deploy(p *Platform, shard uint64, pkg []byte, gas uint64, fee assetcap.Amount, nonce uint64) (account.Transaction, assetcap.Address, error) {
	if _, ok := p.get(shard); !ok {
		return account.Transaction{}, assetcap.Address{}, fmt.Errorf("shard %d not in platform", shard)
	}
	code, e := account.CompressCode(pkg)
	if e != nil {
		return account.Transaction{}, assetcap.Address{}, e
	}
	id, e := contract.Address(pkg)
	if e != nil {
		return account.Transaction{}, assetcap.Address{}, e
	}
	addr, e := account.ContractAddress(id)
	if e != nil {
		return account.Transaction{}, assetcap.Address{}, e
	}
	return account.Transaction{Kind: account.KindDeploy, Nonce: nonce, Fee: fee, Payload: &account.DeployPayload{Code: code, GasLimit: gas}}, addr, nil
}

// Call builds a call of function on contract with typed args.
func (w *Wallet) Call(c assetcap.Address, function string, args []any, gas uint64, fee assetcap.Amount, nonce uint64) (account.Transaction, error) {
	in, e := contract.EncodeCall(function, args...)
	if e != nil {
		return account.Transaction{}, e
	}
	return account.Transaction{Kind: account.KindCall, Nonce: nonce, Fee: fee, Payload: &account.CallPayload{Contract: c, Input: in, GasLimit: gas}}, nil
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
	return wallet.ParseAddress(raw)
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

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
	offline := f.Bool("offline", false, "sign only: print the signed transaction, send nothing")
	nonce := f.Uint64("nonce", 0, "nonce (default: account nonce + 1 from the gateway)")
	wait := f.Bool("wait", false, "wait for confirmation and print the receipt")
	timeout := f.Duration("timeout", 2*time.Minute, "requests and waiting for the executing chain to confirm (not cross-shard tracking)")
	observe := f.Duration("observe-timeout", 10*time.Minute, "cross-shard --wait / track --wait: tracking budget after the source block, separate from --timeout (4 hops at K=30 take 240 s before finality)")
	originFlag := f.Uint64("origin", 0, "origin chain of a tracked transfer (track; required)")
	until := f.String("until", "arrived", "track --wait / cross-shard --wait: stop at included, arrived or final")
	address := f.String("address", "", "account to query (balance)")
	to := f.String("to", "", "recipient address (transfer)")
	var amount, fee asset.Flag
	f.Var(&amount, "amount", "amount (transfer): smallest units (10^18 per coin), or coins with the \"coin\" suffix, e.g. 1.25coin")
	f.Var(&fee, "fee", "fee in smallest units or with the \"coin\" suffix; for contracts the fee cap (default when omitted: the executing chain's quote; an explicit value below it is refused)")
	gas := f.Uint64("gas", 0, "gas limit (deploy, call)")
	pkgFile := f.String("package", "", "contract package from `compile` (deploy)")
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
	dstFlag := f.Uint64("dst-shard", 0, "destination chain of a cross-shard transfer (only when given)")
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
	hasShard, hasDst := given["shard"], given["dst-shard"]
	for name, v := range map[string]uint64{"shard": *shardFlag, "dst-shard": *dstFlag, "origin": *originFlag} {
		if given[name] && v == 0 {
			return fmt.Errorf("--%s %d: shard numbers are positive", name, v)
		}
	}
	// Waiting parameters are checked before anything is signed or sent: a
	// typo must not surface only after the transfer went out.
	if stageRank[*until] == 0 {
		return fmt.Errorf("--until %q: want included, arrived or final", *until)
	}
	if *observe <= 0 || *timeout <= 0 {
		return errors.New("--timeout and --observe-timeout must be positive")
	}
	if hasDst && command != "transfer" && command != "delegate" {
		return errors.New("--dst-shard applies to transfers and delegations only")
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	print := func(v any) error {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	gw := &Gateway{base: *api, http: &http.Client{Timeout: 30 * time.Second}}
	platform := func() (*Platform, error) {
		if *platformFile != "" {
			data, e := os.ReadFile(*platformFile)
			if e != nil {
				return nil, e
			}
			var p Platform
			if e = json.Unmarshal(data, &p); e != nil {
				return nil, e
			}
			return &p, p.check()
		}
		if *offline {
			return nil, errors.New("--offline needs --platform (save one with `account platform --out`)")
		}
		return gw.Platform(ctx)
	}
	store := func() (keycap.Store, error) {
		return keystore.NewEncryptedFile(keystore.FileConfig{Directory: *dir}, wallet.EnvironmentSecret{})
	}
	key := func() (*Wallet, error) {
		s, e := store()
		if e != nil {
			return nil, e
		}
		return openWallet(ctx, s, *keyID)
	}

	switch command {
	case "create":
		s, e := store()
		if e != nil {
			return e
		}
		a, e := wallet.Create(ctx, s, keycap.ID(*keyID))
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
			if a, e = wallet.ParseAddress(*address); e != nil {
				return e
			}
		} else {
			w, e := key()
			if e != nil {
				return e
			}
			a = w.Addr
		}
		if *all {
			var rows []AccountState
			for _, s := range p.ids() {
				st, e := gw.Account(ctx, s, a)
				if e != nil {
					return fmt.Errorf("shard %d: %w", s, e)
				}
				rows = append(rows, st)
			}
			return print(rows)
		}
		s, e := p.shard("shard", hasShard, *shardFlag)
		if e != nil {
			return e
		}
		st, e := gw.Account(ctx, s, a)
		if e != nil {
			return e
		}
		return print(st)
	case "fees":
		p, e := platform()
		if e != nil {
			return e
		}
		if *all {
			return print(p.Shards)
		}
		s, e := p.shard("shard", hasShard, *shardFlag)
		if e != nil {
			return e
		}
		ps, _ := p.get(s)
		return print(ps)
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
		pkg, e := contract.Compile(ctx, string(src), work)
		if e != nil {
			return e
		}
		if e = os.WriteFile(*out, pkg, 0o644); e != nil {
			return e
		}
		return print(map[string]any{"package": *out, "bytes": len(pkg)})
	case "election", "holding":
		p, e := platform()
		if e != nil {
			return e
		}
		s, e := p.shard("shard", hasShard, *shardFlag)
		if e != nil {
			return e
		}
		path := fmt.Sprintf("/v1/shards/%d/election", s)
		switch {
		case command == "holding":
			c, e := wallet.ParseAddress(*candidateFlag)
			if e != nil {
				return fmt.Errorf("--candidate: %w", e)
			}
			a := assetcap.Address{}
			if *address != "" {
				if a, e = wallet.ParseAddress(*address); e != nil {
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
		if e := gw.do(ctx, "GET", path, nil, &out); e != nil {
			return e
		}
		return print(out)
	case "transfer", "deploy", "call", "candidate", "delegate", "unbond", "redeem", "resign":
		p, e := platform()
		if e != nil {
			return e
		}
		shard, e := p.shard("shard", hasShard, *shardFlag)
		if e != nil {
			return e
		}
		var dst *uint64
		if hasDst {
			d, e := p.shard("dst-shard", true, *dstFlag)
			if e != nil {
				return e
			}
			if d == shard {
				return fmt.Errorf("--dst-shard %d equals --shard: use a plain transfer", d)
			}
			dst = &d
		}
		w, e := key()
		if e != nil {
			return e
		}
		n := *nonce
		if n == 0 {
			if *offline {
				return errors.New("--offline needs --nonce")
			}
			st, e := gw.Account(ctx, shard, w.Addr)
			if e != nil {
				return e
			}
			n = st.Nonce + 1
		}
		if (command == "deploy" || command == "call") && *gas == 0 {
			return errors.New("--gas required")
		}
		var t account.Transaction
		var deployed assetcap.Address
		var member signcap.Signer
		switch command {
		case "transfer":
			recipient, e := wallet.ParseAddress(*to)
			if e != nil {
				return e
			}
			if amount.IsZero() {
				return errors.New("--amount required")
			}
			t = w.Transfer(recipient, amount.Amount, assetcap.Amount{}, n, dst)
		case "deploy":
			pkg, e := os.ReadFile(*pkgFile)
			if e != nil {
				return e
			}
			if t, deployed, e = w.Deploy(p, shard, pkg, *gas, assetcap.Amount{}, n); e != nil {
				return e
			}
		case "call":
			c, e := parseContract(*contractAddr)
			if e != nil {
				return e
			}
			values := make([]any, 0, len(callArgs))
			for _, raw := range callArgs {
				v, e := parseArg(raw)
				if e != nil {
					return e
				}
				values = append(values, v)
			}
			if t, e = w.Call(c, *function, values, *gas, assetcap.Amount{}, n); e != nil {
				return e
			}
		default:
			if command == "candidate" {
				if member, e = memberSigner(ctx, *memberDir, *memberKeyID, *memberPassword, *signerKey); e != nil {
					return e
				}
				pub, e := member.PublicKey(ctx)
				if e != nil {
					return e
				}
				*signerKey = hex.EncodeToString(pub.Bytes)
			}
			if t, e = stakeTransaction(command, n, dst, amount.Amount, *candidateFlag, *memberID, *signerKey, *sharesFlag, *ticket); e != nil {
				return e
			}
		}
		// Price on the executing chain: the quote unless --fee was given, and
		// never below it (the chain would refuse the transaction).
		quote, e := p.Quote(shard, t)
		if e != nil {
			return e
		}
		t.Fee = quote
		if given["fee"] {
			if fee.Less(quote) {
				return fmt.Errorf("--fee %s below chain %d's minimum %s for this transaction", fee.Amount, shard, quote)
			}
			t.Fee = fee.Amount
		}
		if member != nil {
			// The member's proof binds the final shard, nonce and account;
			// the account signature then covers it.
			t.Shard, t.PublicKey = account.ShardID(shard), w.Key
			call, ok := t.Native()
			if !ok {
				return fmt.Errorf("invalid candidate call")
			}
			if e := call.SignCandidate(ctx, member, p.chain(shard)); e != nil {
				return e
			}
			payload, e := call.Encode()
			if e != nil {
				return e
			}
			t.Payload = &payload
		}
		signed, e := w.Sign(ctx, p, shard, t)
		if e != nil {
			return e
		}
		if command == "deploy" {
			signed.Contract = hex.EncodeToString(deployed[:])
		}
		if *offline {
			return print(signed)
		}
		return submit(ctx, gw, signed, *wait, *observe, *until, *result, print)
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
		var signed Signed
		if e := json.NewDecoder(io.LimitReader(r, 8<<20)).Decode(&signed); e != nil {
			return fmt.Errorf("signed transaction: %w", e)
		}
		return submit(ctx, gw, signed, *wait, *observe, *until, *result, print)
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
			if e := gw.do(ctx, "GET", "/v1/transactions/"+strings.ToLower(*id), nil, &st); e != nil {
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
		r, e := get(ctx, strings.ToLower(*id), *shardFlag)
		if e != nil {
			return e
		}
		if e = r.decode(*result); e != nil {
			return e
		}
		return print(r)
	}
	return fmt.Errorf("unknown account command %q\n%s", command, accountUsage)
}

func submit(ctx context.Context, gw *Gateway, signed Signed, wait bool, observe time.Duration, until, result string, print func(any) error) error {
	// The signed bytes, not the summary fields, say where value goes.
	t, e := signed.transaction()
	if e != nil {
		return e
	}
	var dst *DestinationObservation
	call, native := t.Native()
	vote := native && call.Method == "Delegate" && call.Destination() != nil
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
		dst = newObservation(*t.Destination(), target, amount, st.Balance)
	}
	a, e := gw.Submit(ctx, signed)
	if e != nil {
		return e
	}
	if !wait {
		return print(map[string]any{"submitted": signed, "admission": a})
	}
	r, e := gw.Wait(ctx, signed.ID, signed.Shard)
	if e != nil {
		// Keep what the submission established: the nonce the wallet chose
		// and the node's admission tell a missing predecessor from a drop.
		return fmt.Errorf("%w (nonce %d, admission %q)", e, signed.Nonce, a.Status)
	}
	if e = r.decode(result); e != nil {
		return e
	}
	out := map[string]any{"submitted": signed, "receipt": r}
	if vote {
		vctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), observe)
		defer cancel()
		v, err := gw.waitVote(vctx, signed.MessageID, call)
		if err != nil {
			return err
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
		case errors.Is(e, ErrNoTransferQuery):
			gw.observeDestination(tctx, dst, observe)
			out["destination"] = dst
		case e != nil:
			return fmt.Errorf("track transfer: %w", e)
		default:
			out["transfer"] = t
		}
	}
	return print(out)
}

// A delegation can mint shares or return principal to the voter. Neither
// outcome is a transfer to the candidate account.
func (g *Gateway) waitVote(ctx context.Context, id string, call system.Invocation) (system.StakeResult, error) {
	path := fmt.Sprintf("/v1/shards/%d/messages/%s", *call.Destination(), id)
	for {
		var v struct {
			Found  bool
			Output []byte
		}
		if err := g.do(ctx, "GET", path, nil, &v); err != nil {
			return system.StakeResult{}, err
		}
		if v.Found {
			var r system.StakeResult
			if err := json.Unmarshal(v.Output, &r); err != nil {
				return r, err
			}
			if r.Origin != *call.Shard || r.Voter != call.Sender() || r.Candidate != call.Target() || r.Amount != call.Amount() || (r.Status != system.StakeMinted && r.Status != system.StakeCredited) {
				return system.StakeResult{}, fmt.Errorf("inconsistent vote result for %s", id)
			}
			return r, nil
		}
		select {
		case <-ctx.Done():
			return system.StakeResult{}, fmt.Errorf("vote %s: %w", id, ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// Observation values of a DestinationObservation. Neither says the transfer
// arrived: a balance is not bound to a transaction.
const (
	BalanceIncreaseObserved = "balance_increase_observed"
	NoIncreaseObserved      = "no_increase_observed"
)

// DestinationObservation is what the wallet can see of a cross-shard
// transfer's destination before S6: the recipient's balance on the
// destination chain, sampled before submission and after the source block.
// It is never a verdict on this transaction (Verified is always false): an
// unrelated credit of the same amount can raise the balance while this
// transfer is still in flight or was rolled back, and a spend right after the
// credit can hide it. Per-transaction arrival comes with S6, bound by
// transaction ID to a canonical destination block.
type DestinationObservation struct {
	Shard  uint64          `json:"shard"`
	To     string          `json:"to"`
	Amount assetcap.Amount `json:"amount"` // credited in full when it arrives: only the source chain charges
	// BalanceBefore and BalanceAfter are the recipient's balance before
	// submission and at the last sample; Increase is their difference
	// (negative when the balance fell).
	BalanceBefore assetcap.Amount `json:"balanceBefore"`
	BalanceAfter  assetcap.Amount `json:"balanceAfter"`
	Increase      string          `json:"increase"`
	Observation   string          `json:"observation"`
	Verified      bool            `json:"verified"`
	Note          string          `json:"note"`
}

const observationNote = "unverified balance change, not bound to this transaction; per-transaction arrival needs S6"

func newObservation(shard uint64, to assetcap.Address, amount, before assetcap.Amount) *DestinationObservation {
	return &DestinationObservation{Shard: shard, To: hex.EncodeToString(to[:]), Amount: amount, BalanceBefore: before, BalanceAfter: before, Increase: "0", Observation: NoIncreaseObserved, Note: observationNote}
}

// sample records balance as the latest observation.
func (o *DestinationObservation) sample(balance assetcap.Amount) {
	o.BalanceAfter = balance
	o.Observation = NoIncreaseObserved
	if up, err := balance.Sub(o.BalanceBefore); err == nil {
		o.Increase = up.String()
		if !up.Less(o.Amount) {
			o.Observation = BalanceIncreaseObserved
		}
	} else {
		down, _ := o.BalanceBefore.Sub(balance)
		o.Increase = "-" + down.String()
	}
}

// observeDestination samples the recipient's destination balance until it
// has grown by at least Amount or window ends.
func (g *Gateway) observeDestination(ctx context.Context, o *DestinationObservation, window time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	to, _ := wallet.ParseAddress(o.To)
	for {
		if st, e := g.Account(ctx, o.Shard, to); e == nil {
			o.sample(st.Balance)
			if o.Observation == BalanceIncreaseObserved {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(observeInterval):
		}
	}
}

// observeInterval is the destination sampling period.
var observeInterval = time.Second

// transaction decodes the signed transaction.
func (s Signed) transaction() (account.Transaction, error) {
	data, e := base64.StdEncoding.DecodeString(s.Data)
	if e != nil {
		return account.Transaction{}, fmt.Errorf("signed transaction data: %w", e)
	}
	var t account.Transaction
	if e = json.Unmarshal(data, &t); e != nil {
		return account.Transaction{}, fmt.Errorf("signed transaction data: %w", e)
	}
	if s.Shard == 0 || t.Shard == nil || *t.Shard != s.Shard {
		return account.Transaction{}, errors.New("signed transaction: shard does not match its data")
	}
	return t, nil
}

func deref(v *uint64) uint64 {
	if v == nil {
		return 0
	}
	return *v
}

func (p *Platform) network(s uint64) string {
	if ps, ok := p.get(s); ok {
		return ps.Network
	}
	return ""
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
	if pub.Algorithm != shard.KeyAlgorithm || len(pub.Bytes) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("member key %s is not a %s key", keyID, shard.KeyAlgorithm)
	}
	if want != "" && !strings.EqualFold(want, hex.EncodeToString(pub.Bytes)) {
		return nil, fmt.Errorf("--signer-key %s is not the key %s in --member-keystore", want, hex.EncodeToString(pub.Bytes))
	}
	return s, nil
}

// stakeTransaction builds a vault transaction (validator-election.md).
func stakeTransaction(command string, nonce uint64, dst *uint64, amount assetcap.Amount, candidate, memberID, signerKey, shares string, ticket uint64) (account.Transaction, error) {
	t := account.Transaction{Kind: account.KindCall, Nonce: nonce}
	var target assetcap.Address
	if command == "delegate" || command == "unbond" || command == "redeem" {
		var err error
		if target, err = wallet.ParseAddress(candidate); err != nil {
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
		method = "RegisterCandidate"
		args = system.CandidatePayload{Stake: amount, Candidate: &system.Candidate{Member: valcap.Member{ID: core.ID(memberID), Key: signcap.PublicKey{Algorithm: shard.KeyAlgorithm, Bytes: key}}}}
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
	t.Payload = &p
	return t, err
}
