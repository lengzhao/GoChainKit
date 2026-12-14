package main

// Account wallet for a sharded platform (docs/sharding/wallet.md).
//
// The wallet signs account transactions v2 inside the process with the
// encrypted keystore (keystore/signer): the private key is decrypted for one
// signature and never printed, exported or sent. A transaction is signed once
// under the ShardChainID of the sender's home shard and submitted through the
// gateway, which routes it by its Shard field. Platform identity (shard count,
// networks, chains) comes from the gateway or, for offline signing, from a
// saved platform file.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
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
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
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
  address    address and home shard of the key
  platform   shard count, networks and chains from the gateway (--out saves it for offline signing)
  balance    balance and nonce of the key (or --address) on its home shard
  transfer   sign and submit a transfer (--to --amount [--fee])
  compile    compile Go contract source into a package (--source --out)
  deploy     sign and submit a contract deployment (--package --gas [--fee])
  call       sign and submit a contract call (--contract --function [--arg type:value]... --gas [--fee])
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

func (p *Platform) Home(a assetcap.Address) uint32 { return shardcap.Home(a, p.ShardCount) }

func (p *Platform) chain(s uint32) core.ID {
	c, _ := hex.DecodeString(p.Shards[s].Chain)
	return core.ID(c)
}

// Signed is a signed transaction ready for submission.
type Signed struct {
	ID       string `json:"id"`
	Shard    uint32 `json:"shard"`
	Kind     string `json:"kind"`
	Nonce    uint64 `json:"nonce"`
	Contract string `json:"contract,omitempty"` // deploy: the contract's 32-byte address
	Data     string `json:"data"`               // base64 canonical transaction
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

// AccountState is GET /v1/accounts/{address} plus the answering shard.
type AccountState struct {
	Address string `json:"address"`
	Shard   uint32 `json:"shard"`
	Balance uint64 `json:"balance,string"`
	Nonce   uint64 `json:"nonce,string"`
	At      string `json:"at"`
}

func (g *Gateway) Account(ctx context.Context, p *Platform, a assetcap.Address) (AccountState, error) {
	var out AccountState
	e := g.do(ctx, "GET", "/v1/accounts/"+hex.EncodeToString(a[:]), nil, &out)
	out.Shard = p.Home(a)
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

// Sign fills Shard with the sender's home shard and signs t under that
// shard's chain.
func (w *Wallet) Sign(ctx context.Context, p *Platform, t account.Transaction) (Signed, error) {
	t.Shard = p.Home(w.Addr)
	chain := p.chain(t.Shard)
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
	return Signed{ID: hex.EncodeToString([]byte(tx.ID())), Shard: t.Shard, Kind: kinds[t.Kind], Nonce: t.Nonce, Data: base64.StdEncoding.EncodeToString(data)}, nil
}

// Transfer builds a same-shard transfer, or a cross-shard one when to lives
// on another shard.
func (w *Wallet) Transfer(p *Platform, to assetcap.Address, amount, fee, nonce uint64) account.Transaction {
	kind := account.KindTransfer
	if p.Home(to) != p.Home(w.Addr) {
		kind = account.KindXTransfer
	}
	return account.Transaction{Kind: kind, Nonce: nonce, To: to, Amount: amount, Fee: fee}
}

// maxSaltTries bounds the salt search; each try has probability 1/N.
const maxSaltTries = 1 << 16

// Deploy builds a deployment of pkg whose contract address belongs to the
// sender's home shard (protocol.md D7): the salt is searched from a random
// start so repeated deployments of one package get distinct salts.
func (w *Wallet) Deploy(p *Platform, pkg []byte, gas, fee, nonce uint64) (account.Transaction, assetcap.Address, error) {
	code, e := account.CompressCode(pkg)
	if e != nil {
		return account.Transaction{}, assetcap.Address{}, e
	}
	home := p.Home(w.Addr)
	var salt [32]byte
	if _, e = rand.Read(salt[:]); e != nil {
		return account.Transaction{}, assetcap.Address{}, e
	}
	for range maxSaltTries {
		id, e := contract.Address(pkg, account.Deployment(p.Shards[home].Network, w.Addr, nonce, salt))
		if e != nil {
			return account.Transaction{}, assetcap.Address{}, e
		}
		addr, e := account.ContractAddress(id)
		if e != nil {
			return account.Transaction{}, assetcap.Address{}, e
		}
		if p.Home(addr) == home {
			return account.Transaction{Kind: account.KindDeploy, Nonce: nonce, Code: code, Salt: bytes.Clone(salt[:]), GasLimit: gas, Fee: fee}, addr, nil
		}
		for i := range salt { // increment
			salt[i]++
			if salt[i] != 0 {
				break
			}
		}
	}
	return account.Transaction{}, assetcap.Address{}, fmt.Errorf("no salt places the contract on shard %d", home)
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
	shardFlag := f.Int("shard", -1, "shard of the transaction (tx, receipt; default: search / home of the key)")
	if e := f.Parse(args[1:]); e != nil {
		return e
	}
	if f.NArg() != 0 {
		return fmt.Errorf("unexpected arguments %v", f.Args())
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
		res := map[string]any{"key": *keyID, "address": hex.EncodeToString(w.Addr[:])}
		if *platformFile != "" || !*offline {
			if p, e := platform(); e == nil {
				res["shard"] = p.Home(w.Addr)
			}
		}
		return print(res)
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
		st, e := gw.Account(ctx, p, a)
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
		w, e := key()
		if e != nil {
			return e
		}
		n := *nonce
		if n == 0 {
			if *offline {
				return errors.New("--offline needs --nonce")
			}
			st, e := gw.Account(ctx, p, w.Addr)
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
			t = w.Transfer(p, recipient, *amount, *fee, n)
		case "deploy":
			pkg, e := os.ReadFile(*pkgFile)
			if e != nil {
				return e
			}
			if t, deployed, e = w.Deploy(p, pkg, *gas, capFee, n); e != nil {
				return e
			}
		case "call":
			c, e := parseContract(*contractAddr)
			if e != nil {
				return e
			}
			if h, own := p.Home(c), p.Home(w.Addr); h != own {
				return fmt.Errorf("contract belongs to shard %d and the key to shard %d: calls run on the caller's shard, use a key of shard %d", h, own, h)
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
		signed, e := w.Sign(ctx, p, t)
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
		if command == "tx" && *shardFlag < 0 {
			var st map[string]any
			if e := gw.do(ctx, "GET", "/v1/transactions/"+strings.ToLower(*id), nil, &st); e != nil {
				return e
			}
			return print(st)
		}
		if *shardFlag < 0 {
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
