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
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	keycap "github.com/lengzhao/GoChainKit/cap/keystore"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	"github.com/lengzhao/GoChainKit/keystore"
	signer "github.com/lengzhao/GoChainKit/keystore/signer"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/utxo/wallet"
)

const accountUsage = `usage: gochainkit-wallet account <command> [flags]

  create     new key in the keystore; prints its address
  address    address of the key (the same on every chain)
  platform   shard count, networks and chains from the gateway (--out saves it for offline signing)
  balance    balance and nonce of the key (or --address) on --shard k, or on every chain with --all
  transfer   sign and submit a transfer on --shard (--to --amount [--fee] [--dst-shard d for cross-shard])
  compile    compile Go contract source into a package (--source --out)
  deploy     sign and submit a contract deployment on --shard (--package --gas [--fee] [--salt hex])
  call       sign and submit a contract call on --shard (--contract --function [--arg type:value]... --gas [--fee])
  submit     submit a transaction signed with --offline (--file, - for stdin)
  tx         transaction status (--id [--shard])
  receipt    receipt of a confirmed transaction (--id --shard)

transfer, deploy and call with --offline only sign: they need --platform and
--nonce, print the signed transaction and send nothing. --wait waits for
confirmation and prints the receipt.`

// Platform is what a wallet needs to sign for and route to every shard.
type Platform struct {
	Platform   string          `json:"platform"`
	ShardCount uint32          `json:"shardCount"`
	Shards     []PlatformShard `json:"shards"`
}

type PlatformShard struct {
	ID      uint32 `json:"id"`
	Network string `json:"network"`
	Chain   string `json:"chain"` // hex ShardChainID, the signing domain
}

func (p *Platform) check() error {
	if p.ShardCount == 0 || int(p.ShardCount) != len(p.Shards) {
		return fmt.Errorf("platform: shardCount %d with %d shards", p.ShardCount, len(p.Shards))
	}
	for i, s := range p.Shards {
		if s.ID != uint32(i) || s.Network == "" {
			return fmt.Errorf("platform: shard %d incomplete", i)
		}
		if c, e := hex.DecodeString(s.Chain); e != nil || len(c) == 0 {
			return fmt.Errorf("platform: shard %d chain unknown (unreachable when saved?)", i)
		}
	}
	return nil
}

// shard checks a --shard / --dst-shard value. Presence is decided by whether
// the flag was given, never by its value: an absent flag is an error, and an
// explicit negative value is rejected rather than read as "not given".
func (p *Platform) shard(flag string, given bool, v int) (uint32, error) {
	if !given {
		return 0, fmt.Errorf("--%s required: every transaction names its chain explicitly", flag)
	}
	if v < 0 {
		return 0, fmt.Errorf("--%s %d: shard numbers are non-negative", flag, v)
	}
	if v >= int(p.ShardCount) {
		return 0, fmt.Errorf("--%s %d: platform has shards 0..%d", flag, v, p.ShardCount-1)
	}
	return uint32(v), nil
}

func (p *Platform) chain(s uint32) core.ID {
	c, _ := hex.DecodeString(p.Shards[s].Chain)
	return core.ID(c)
}

// Signed is a signed transaction ready for submission.
type Signed struct {
	ID       string  `json:"id"`
	Shard    uint32  `json:"shard"`
	DstShard *uint32 `json:"dstShard,omitempty"`
	Kind     string  `json:"kind"`
	Nonce    uint64  `json:"nonce"`
	Contract string  `json:"contract,omitempty"` // deploy: the contract's 32-byte address
	Data     string  `json:"data"`               // base64 canonical transaction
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
		ShardCount uint32 `json:"shardCount"`
		Shards     []struct {
			ID        uint32 `json:"id"`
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
		p.Shards = append(p.Shards, PlatformShard{ID: s.ID, Network: s.Network, Chain: s.Chain})
	}
	return p, p.check()
}

// AccountState is one chain's GET /v1/accounts/{address}.
type AccountState struct {
	Address string `json:"address"`
	Shard   uint32 `json:"shard"`
	Balance uint64 `json:"balance,string"`
	Nonce   uint64 `json:"nonce,string"`
	At      string `json:"at"`
}

// Account reads a's account on shard s through the gateway's per-shard API.
func (g *Gateway) Account(ctx context.Context, s uint32, a assetcap.Address) (AccountState, error) {
	var out AccountState
	e := g.do(ctx, "GET", fmt.Sprintf("/v1/shards/%d/accounts/%s", s, hex.EncodeToString(a[:])), nil, &out)
	out.Shard = s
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

func (g *Gateway) Transaction(ctx context.Context, id string, s uint32) (TxStatus, error) {
	var out TxStatus
	e := g.do(ctx, "GET", "/v1/transactions/"+id+"?shard="+strconv.FormatUint(uint64(s), 10), nil, &out)
	return out, e
}

// Receipt is a confirmed transaction's receipt; Contract is set for deploy
// and call transactions.
type Receipt struct {
	ID       string           `json:"id"`
	Shard    uint32           `json:"shard"`
	BlockID  string           `json:"blockId"`
	Index    uint64           `json:"index,string"`
	Transfer bool             `json:"transfer,omitempty"`
	Contract *account.Receipt `json:"contract,omitempty"`
	Raw      []byte           `json:"raw,omitempty"`
	Result   any              `json:"result,omitempty"` // decoded call output (--result)
}

// decode sets Result from a successful call's output as type kind.
func (r *Receipt) decode(kind string) error {
	if kind == "" || r.Contract == nil || r.Contract.Status != account.StatusSuccess || r.Contract.Output == nil {
		return nil
	}
	var e error
	switch kind {
	case "int64":
		var v int64
		e = contract.DecodeOutput(r.Contract.Output, &v)
		r.Result = v
	case "uint64":
		var v uint64
		e = contract.DecodeOutput(r.Contract.Output, &v)
		r.Result = v
	case "string":
		var v string
		e = contract.DecodeOutput(r.Contract.Output, &v)
		r.Result = v
	case "bool":
		var v bool
		e = contract.DecodeOutput(r.Contract.Output, &v)
		r.Result = v
	case "bytes":
		var v []byte
		e = contract.DecodeOutput(r.Contract.Output, &v)
		r.Result = hex.EncodeToString(v)
	default:
		return fmt.Errorf("--result %q not in int64|uint64|string|bool|bytes", kind)
	}
	return e
}

func (g *Gateway) Receipt(ctx context.Context, id string, s uint32) (Receipt, error) {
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
	if bytes.Equal(in.Data, account.TransferReceipt) {
		out.Transfer = true
	} else if r, e := account.DecodeReceipt(in.Data); e == nil {
		out.Contract = &r
	} else {
		out.Raw = in.Data
	}
	return out, nil
}

// Wait polls until id is confirmed on shard s, then returns its receipt.
func (g *Gateway) Wait(ctx context.Context, id string, s uint32) (Receipt, error) {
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
func (w *Wallet) Sign(ctx context.Context, p *Platform, shard uint32, t account.Transaction) (Signed, error) {
	if shard >= p.ShardCount {
		return Signed{}, fmt.Errorf("shard %d not in platform", shard)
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
	kinds := map[uint8]string{account.KindTransfer: "transfer", account.KindXTransfer: "xtransfer", account.KindDeploy: "deploy", account.KindCall: "call"}
	return Signed{ID: hex.EncodeToString([]byte(tx.ID())), Shard: shard, DstShard: t.DstShard, Kind: kinds[t.Kind], Nonce: t.Nonce, Data: base64.StdEncoding.EncodeToString(data)}, nil
}

// Transfer builds a transfer on the executing chain, or a cross-shard one
// credited on chain dst when dst is set; to may be the sender itself.
func (w *Wallet) Transfer(to assetcap.Address, amount, fee, nonce uint64, dst *uint32) account.Transaction {
	if dst == nil {
		return account.Transaction{Kind: account.KindTransfer, Nonce: nonce, To: to, Amount: amount, Fee: fee}
	}
	return account.Transaction{Kind: account.KindXTransfer, DstShard: account.ShardID(*dst), Nonce: nonce, To: to, Amount: amount, Fee: fee}
}

// Deploy builds a deployment of pkg on chain shard and returns the contract
// address that chain derives (vm deployment v1 over the chain's network,
// sender, nonce, salt and package digest). Addresses carry no shard: the
// same package deployed on two chains yields two independent contracts.
func (w *Wallet) Deploy(p *Platform, shard uint32, pkg []byte, salt []byte, gas, fee, nonce uint64) (account.Transaction, assetcap.Address, error) {
	if len(salt) != 0 && len(salt) != 32 {
		return account.Transaction{}, assetcap.Address{}, errors.New("--salt must be 32 bytes")
	}
	code, e := account.CompressCode(pkg)
	if e != nil {
		return account.Transaction{}, assetcap.Address{}, e
	}
	var s32 [32]byte
	copy(s32[:], salt)
	id, e := contract.Address(pkg, account.Deployment(p.Shards[shard].Network, w.Addr, nonce, s32))
	if e != nil {
		return account.Transaction{}, assetcap.Address{}, e
	}
	addr, e := account.ContractAddress(id)
	if e != nil {
		return account.Transaction{}, assetcap.Address{}, e
	}
	return account.Transaction{Kind: account.KindDeploy, Nonce: nonce, Code: code, Salt: bytes.Clone(salt), GasLimit: gas, Fee: fee}, addr, nil
}

// Call builds a call of function on contract with typed args.
func (w *Wallet) Call(c assetcap.Address, function string, args []any, gas, fee, nonce uint64) (account.Transaction, error) {
	in, e := contract.EncodeCall(function, args...)
	if e != nil {
		return account.Transaction{}, e
	}
	return account.Transaction{Kind: account.KindCall, Nonce: nonce, To: c, Input: in, GasLimit: gas, Fee: fee}, nil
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
	timeout := f.Duration("timeout", 2*time.Minute, "overall timeout")
	address := f.String("address", "", "account to query (balance)")
	to := f.String("to", "", "recipient address (transfer)")
	amount := f.Uint64("amount", 0, "amount in base units (transfer)")
	fee := f.Uint64("fee", 0, "transfer fee; for contracts the fee cap (default: gas × 1)")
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
	shardFlag := f.Int("shard", 0, "executing chain (required for balance, transfer, deploy, call, receipt; never defaults to 0)")
	dstFlag := f.Int("dst-shard", 0, "destination chain of a cross-shard transfer (only when given)")
	all := f.Bool("all", false, "balance on every chain")
	saltHex := f.String("salt", "", "32-byte hex deployment salt (deploy; default none)")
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
	for name, v := range map[string]int{"shard": *shardFlag, "dst-shard": *dstFlag} {
		if given[name] && v < 0 {
			return fmt.Errorf("--%s %d: shard numbers are non-negative", name, v)
		}
	}
	if hasDst && command != "transfer" {
		return errors.New("--dst-shard applies to transfers only")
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
			for s := range p.ShardCount {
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
	case "transfer", "deploy", "call":
		p, e := platform()
		if e != nil {
			return e
		}
		shard, e := p.shard("shard", hasShard, *shardFlag)
		if e != nil {
			return e
		}
		var dst *uint32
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
		capFee := *fee
		if command != "transfer" {
			if *gas == 0 {
				return errors.New("--gas required")
			}
			if capFee == 0 {
				capFee = *gas
			}
		}
		var t account.Transaction
		var deployed assetcap.Address
		switch command {
		case "transfer":
			recipient, e := wallet.ParseAddress(*to)
			if e != nil {
				return e
			}
			if *amount == 0 {
				return errors.New("--amount required")
			}
			t = w.Transfer(recipient, *amount, *fee, n, dst)
		case "deploy":
			pkg, e := os.ReadFile(*pkgFile)
			if e != nil {
				return e
			}
			salt, e := hex.DecodeString(*saltHex)
			if e != nil {
				return fmt.Errorf("--salt: %w", e)
			}
			if t, deployed, e = w.Deploy(p, shard, pkg, salt, *gas, capFee, n); e != nil {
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
			if t, e = w.Call(c, *function, values, *gas, capFee, n); e != nil {
				return e
			}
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
		return submit(ctx, gw, signed, *wait, *result, print)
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
		return submit(ctx, gw, signed, *wait, *result, print)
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
			st, e := gw.Transaction(ctx, strings.ToLower(*id), uint32(*shardFlag))
			if e != nil {
				return e
			}
			return print(st)
		}
		get := gw.Receipt
		if *wait {
			get = gw.Wait
		}
		r, e := get(ctx, strings.ToLower(*id), uint32(*shardFlag))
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

func submit(ctx context.Context, gw *Gateway, signed Signed, wait bool, result string, print func(any) error) error {
	a, e := gw.Submit(ctx, signed)
	if e != nil {
		return e
	}
	if !wait {
		return print(map[string]any{"submitted": signed, "admission": a})
	}
	r, e := gw.Wait(ctx, signed.ID, signed.Shard)
	if e != nil {
		return e
	}
	if e = r.decode(result); e != nil {
		return e
	}
	return print(map[string]any{"submitted": signed, "receipt": r})
}
