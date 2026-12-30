// Command passkey is a local demo for real-device drills: register passkeys,
// approve a GoChainKit account v1 transfer either with an ordinary WebAuthn
// passkey prompt or with the browser's native Secure Payment Confirmation
// (SPC) dialog, sign it with a guarded GoChainKit keystore key, and observe
// that tampering, replay, substitution, wrong origins and revoked passkeys
// are rejected. The platform (two shards) and its account engines run in
// memory by default. With -config, the wallet connects to a localhost shard
// gateway and submits approved transactions using an encrypted test key.
//
//	cd examples/passkey && go run .              # http://localhost:8080
//	go run . -addr localhost:8790 -origin http://localhost:8790
//	go run . -rpid demo.example.com -origin https://demo.example.com
//
// Phones need HTTPS on a real domain; put the demo behind a TLS tunnel and pass
// its host as -rpid and its URL as -origin. Keys live in memory only.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	keycap "github.com/lengzhao/GoChainKit/cap/keystore"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/keystore"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	kssigner "github.com/lengzhao/GoChainKit/keystore/signer"
	"github.com/lengzhao/GoChainKit/model/account"
	gochainkit "github.com/lengzhao/GoChainKit/wallet/account"
	gckgw "github.com/lengzhao/GoChainKit/wallet/account/gateway"
	gckks "github.com/lengzhao/GoChainKit/wallet/account/keystore"
	gckpass "github.com/lengzhao/GoChainKit/wallet/account/passkey"
	walletkit "github.com/lengzhao/WalletKit"
	"github.com/lengzhao/WalletKit/passkey"
)

//go:embed index.html
var page []byte

// unit is the code shown for amounts: GoChainKit base units, unscaled. It is
// not a fiat currency and has no fiat equivalent.
const unit = "GCK"

type server struct {
	publishMu    sync.Mutex
	publications map[string]string
	gateway      *gckgw.Gateway

	svc     *passkey.Service
	store   *passkey.MemStore
	origin  string
	p       *gochainkit.Platform
	engines []*account.Engine
	signer  gckks.Signer
	account gochainkit.Account
	userID  []byte
	icon    []byte

	mu       sync.Mutex
	nonce    uint64
	spcCreds map[string]bool     // credentials registered for SPC
	spcUsed  map[string]bool     // credentials that completed a verified payment.get
	pending  map[string]ceremony // authorization ceremony -> what it approves
	approval *passkey.Authorization
}

// ceremony is what an open authorization ceremony approves. Entries outlive
// the ceremony briefly so a replayed request reaches FinishAuthorization and
// is rejected there, then they are swept.
type ceremony struct {
	contract *gochainkit.Contract
	result   map[string]any // immutable snapshot for recovering a lost finish response

	platform   *gochainkit.Platform
	purpose    string // "tx" | "add-passkey" | "revoke"
	spc        bool
	tx         gochainkit.Tx
	payeeTail  int    // recipient tail repeated in the SPC instrument line
	credential []byte // for "revoke"
	created    time.Time
}

const (
	ceremonyRetention = 10 * time.Minute
	maxCeremonies     = 1000
)

func main() {
	addr := flag.String("addr", "localhost:8080", "listen address")
	rpID := flag.String("rpid", "localhost", "WebAuthn relying party ID")
	origin := flag.String("origin", "http://localhost:8080", "allowed browser origin")
	configPath := flag.String("config", "", "online localhost wallet JSON configuration (otherwise offline drill)")
	flag.Parse()

	var cfg *onlineConfig
	var err error
	if *configPath != "" {
		cfg, err = readOnlineConfig(*configPath)
		if err != nil {
			log.Fatal(err)
		}
	}
	if cfg != nil {
		host, _, e := net.SplitHostPort(*addr)
		ip := net.ParseIP(host)
		if e != nil || (host != "localhost" && (ip == nil || !ip.IsLoopback())) {
			log.Fatal("online wallet must listen on a loopback address")
		}
	}
	h, err := newConfiguredServer(context.Background(), *rpID, *origin, cfg)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("WalletKit passkey/SPC demo on http://%s (rpID=%s origin=%s)", *addr, *rpID, *origin)
	srv := &http.Server{Addr: *addr, Handler: logRequests(h), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute}
	log.Fatal(srv.ListenAndServe())
}

// newPlatform builds a two-shard in-memory GoChainKit platform and the
// account engine (the node's transaction rules) of each shard.
func newPlatform() (*gochainkit.Platform, []*account.Engine, error) {
	pid := sha256.Sum256([]byte("walletkit-passkey-demo"))
	p := &gochainkit.Platform{Platform: hex.EncodeToString(pid[:])}
	fees := []account.FeeRule{{GasPrice: assetcap.Units(5)}, {GasPrice: assetcap.Units(3)}}
	var engines []*account.Engine
	for i := uint64(1); i <= 2; i++ {
		network := account.ShardNetwork(pid[:], i)
		e, err := account.New(account.Config{Network: network, Signatures: gcked.Verifier{},
			Shard: &account.ShardConfig{Platform: pid[:], ID: i}, Fees: account.FeeTable{fees[i-1]}})
		if err != nil {
			return nil, nil, err
		}
		chain := sha256.Sum256([]byte("chain/" + network))
		if err := e.BindChain(core.ID(chain[:])); err != nil {
			return nil, nil, err
		}
		engines = append(engines, e)
		p.Shards = append(p.Shards, gochainkit.Shard{ID: i, Network: network, Chain: hex.EncodeToString(chain[:]), Fees: fees[i-1]})
	}
	return p, engines, nil
}

func newServer(rpID, origin string) (http.Handler, error) {
	return newConfiguredServer(context.Background(), rpID, origin, nil)
}

func newConfiguredServer(ctx context.Context, rpID, origin string, cfg *onlineConfig) (http.Handler, error) {
	if cfg != nil {
		u, e := url.Parse(origin)
		if e != nil || u.Scheme != "http" || u.Hostname() != "localhost" || rpID != "localhost" {
			return nil, errors.New("online wallet requires http://localhost origin and localhost RP ID")
		}
	}
	store := passkey.NewMemStore()
	svc, err := passkey.New(passkey.Config{RPID: rpID, RPDisplayName: "WalletKit demo", RPOrigins: []string{origin}}, store)
	if err != nil {
		return nil, err
	}
	var p *gochainkit.Platform
	var engines []*account.Engine
	var gs *kssigner.Signer
	var gw *gckgw.Gateway
	if cfg != nil {
		gw, p, gs, err = cfg.connect(ctx)
		if err != nil {
			return nil, err
		}
	} else {
		p, engines, err = newPlatform()
		if err != nil {
			return nil, err
		}
		_, priv, e := ed25519.GenerateKey(nil)
		if e != nil {
			return nil, e
		}
		ks := keystore.NewMemory()
		if err := ks.Create(ctx, keycap.ID("demo"), priv); err != nil {
			return nil, err
		}
		gs, err = kssigner.New(kssigner.Config{KeyID: "demo"}, kssigner.Deps{Store: ks})
		if err != nil {
			return nil, err
		}
	}
	acct, err := gckks.Account(context.Background(), p, gs)
	if err != nil {
		return nil, err
	}
	s := &server{
		publications: map[string]string{}, gateway: gw, svc: svc, store: store, origin: origin, p: p, engines: engines, signer: gckks.Signer{S: gs},
		account: acct, userID: []byte("demo-user"), icon: iconPNG(),
		spcCreds: map[string]bool{}, spcUsed: map[string]bool{}, pending: map[string]ceremony{},
	}
	store.PutUser(passkey.User{ID: s.userID, Name: "demo", DisplayName: "WalletKit demo user"})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(page)
	})
	mux.HandleFunc("GET /spc-icon.png", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(s.icon)
	})
	mux.HandleFunc("GET /api/state", s.state)
	mux.HandleFunc("GET /api/account", s.accountState)
	mux.HandleFunc("GET /api/contract", s.contractDetail)
	mux.HandleFunc("POST /api/contract", s.contractDetail)
	mux.HandleFunc("GET /api/transaction", s.transactionState)
	mux.HandleFunc("GET /api/operation", s.operationState)
	mux.HandleFunc("POST /api/register/begin", s.registerBegin)
	mux.HandleFunc("POST /api/register/finish", s.registerFinish)
	mux.HandleFunc("POST /api/authorize/begin", s.authorizeBegin)
	mux.HandleFunc("POST /api/authorize/finish", s.authorizeFinish)
	return sameOrigin(origin, mux)
}

// iconPNG is the SPC instrument icon: browsers require one and refuse the
// dialog when it cannot be fetched (iconMustBeShown).
func iconPNG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for y := range 32 {
		for x := range 32 {
			img.Set(x, y, color.RGBA{0x1f, 0x6f, 0xeb, 0xff})
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}

// sameOrigin rejects cross-site and DNS-rebinding requests: POSTs must be
// JSON from the configured origin, and Host must match it. The demo has a
// single user and no login; a real service also needs per-user sessions.
func sameOrigin(origin string, next http.Handler) (http.Handler, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid origin %q", origin)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Allow loopback names too: tunnels may forward with a local Host.
		if h := hostOnly(r.Host); r.Host != u.Host && h != "localhost" && h != "127.0.0.1" && h != "::1" {
			http.Error(w, "unexpected Host", http.StatusMisdirectedRequest)
			return
		}
		if r.Method == http.MethodPost {
			if o := r.Header.Get("Origin"); o != "" && o != origin {
				http.Error(w, "cross-origin request", http.StatusForbidden)
				return
			}
			if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct != "application/json" {
				http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
				return
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	}), nil
}

func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return hostport
}

func (s *server) user(ctx context.Context) *passkey.User {
	u, _ := s.store.User(ctx, s.userID)
	return u
}

func (s *server) state(w http.ResponseWriter, r *http.Request) {
	type cred struct {
		ID         string `json:"id"`
		SignCount  uint32 `json:"signCount"`
		Backup     bool   `json:"backupEligible"`
		SPC        bool   `json:"spc"`        // registered with the payment extension
		PaymentGet bool   `json:"paymentGet"` // completed a verified SPC (payment.get)
	}
	var creds []cred
	s.mu.Lock()
	for _, c := range s.user(r.Context()).Credentials {
		id := base64.RawURLEncoding.EncodeToString(c.ID)
		creds = append(creds, cred{id, c.Authenticator.SignCount, c.Flags.BackupEligible, s.spcCreds[id], s.spcUsed[id]})
	}
	s.mu.Unlock()
	mode, gateway := "offline", ""
	if s.gateway != nil {
		mode, gateway = "online", s.gateway.Base
	}
	reply(w, map[string]any{"mode": mode, "gateway": gateway, "account": s.account.Address, "chain": s.account.ChainID, "credentials": creds, "unit": unit,
		"shards": s.p.Shards})
}

// registerBegin starts a registration; {"spc":true} requests an SPC-capable
// passkey (payment extension, platform authenticator, discoverable).
func (s *server) registerBegin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SPC bool `json:"spc"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil {
		fail(w, err)
		return
	}
	s.mu.Lock()
	approval := s.approval
	s.approval = nil
	s.mu.Unlock()
	begin := s.svc.BeginRegistration
	if req.SPC {
		begin = s.svc.BeginPaymentRegistration
	}
	id, opts, err := begin(r.Context(), s.userID, approval)
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, map[string]any{"ceremony": id, "options": opts, "spc": req.SPC})
}

func (s *server) registerFinish(w http.ResponseWriter, r *http.Request) {
	body, err := passkey.ResponseBody(r)
	if err != nil {
		fail(w, err)
		return
	}
	cred, err := s.svc.FinishRegistration(r.Context(), r.URL.Query().Get("ceremony"), body)
	if err != nil {
		fail(w, err)
		return
	}
	id := base64.RawURLEncoding.EncodeToString(cred.ID)
	if r.URL.Query().Get("spc") == "1" {
		s.mu.Lock()
		s.spcCreds[id] = true
		s.mu.Unlock()
	}
	reply(w, map[string]any{"registered": id})
}

func (s *server) display(payeeTail int) gckpass.Display {
	return gckpass.Display{Unit: unit, Icon: s.origin + "/spc-icon.png", PayeeTail: payeeTail}
}

// txRequest is the transfer the page asks for. Shard and DstShard are
// explicit; the fee is the executing shard's quote and the nonce is assigned
// by the server.
type txRequest struct {
	Method   string
	Gas      uint64
	Params   []json.RawMessage
	snapshot *gochainkit.Contract
	Source   string  `json:"source"`
	To       string  `json:"to"` // 64 hex characters
	Amount   uint64  `json:"amount"`
	Shard    uint64  `json:"shard"`
	Dst      *uint64 `json:"dst"`
	// PayeeTail repeats the recipient's last characters in the SPC
	// instrument line (0 = off); see gckpass.Display.PayeeTail.
	PayeeTail int `json:"payeeTail"`
}

func (s *server) buildTx(req txRequest) (gochainkit.Tx, error) {
	t, err := s.p.BuildTransfer(req.Shard, req.Dst, req.To, req.Amount)
	if err != nil {
		return t, err
	}
	s.mu.Lock()
	s.nonce++
	t.Nonce = s.nonce
	s.mu.Unlock()
	return t, nil
}

// authorizeBegin starts a transaction, "add passkey" or "revoke passkey"
// approval. Transactions use {"mode":"spc"} for the native dialog, otherwise
// an ordinary passkey prompt. An SPC ceremony never accepts an ordinary
// assertion: there is no silent fallback.
func (s *server) authorizeBegin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Shard      *uint64 `json:"shard"`
		Purpose    string  `json:"purpose"`
		Mode       string  `json:"mode"`
		Credential string  `json:"credential"`
		txRequest
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536)).Decode(&req); err != nil {
		fail(w, err)
		return
	}
	c := ceremony{purpose: req.Purpose, spc: req.Mode == "spc", created: time.Now()}
	switch req.Purpose {
	case "add-passkey", "revoke":
		c.spc = false
	case "write":
		if s.gateway == nil || req.Shard == nil || req.Mode != "webauthn" || req.Source != "" || req.Gas == 0 {
			fail(w, errors.New("online write requires shard, gas and passkey"))
			return
		}
		addr, err := gochainkit.ParseAddress(req.To)
		if err != nil {
			fail(w, err)
			return
		}
		snap, err := s.gateway.Contract(r.Context(), *req.Shard, addr, "")
		if err != nil {
			fail(w, err)
			return
		}
		c.contract = &snap
		req.snapshot = c.contract
		req.txRequest.Shard = *req.Shard
		c.tx, c.platform, err = s.prepareOnline(r.Context(), req.txRequest)
		if err != nil {
			fail(w, err)
			return
		}
	case "publish":
		if s.gateway == nil || req.Shard == nil || req.Source == "" || req.Mode != "webauthn" {
			fail(w, errors.New("online publication requires source, shard and passkey"))
			return
		}
		req.txRequest.Shard = *req.Shard
		var err error
		c.tx, c.platform, err = s.prepareOnline(r.Context(), req.txRequest)
		if err != nil {
			fail(w, err)
			return
		}
	case "tx":
		req.Source = ""
		if req.Shard == nil {
			fail(w, errors.New("explicit executing shard required"))
			return
		}
		req.txRequest.Shard = *req.Shard
		if s.gateway != nil && !c.spc {
			fail(w, errors.New("online transactions require SPC"))
			return
		}
		var err error
		if s.gateway != nil {
			c.tx, c.platform, err = s.prepareOnline(r.Context(), req.txRequest)
		} else {
			c.tx, err = s.buildTx(req.txRequest)
		}
		if err != nil {
			fail(w, err)
			return
		}
		c.payeeTail = req.PayeeTail
	default:
		fail(w, fmt.Errorf("unknown purpose %q", req.Purpose))
		return
	}
	if req.Purpose == "revoke" {
		var err error
		if c.credential, err = base64.RawURLEncoding.DecodeString(req.Credential); err != nil || len(c.credential) == 0 {
			fail(w, errors.New("credential id required"))
			return
		}
	}
	intent, err := s.intentFor(c, "")
	if err != nil {
		fail(w, err)
		return
	}
	out := map[string]any{"summary": intent.Summary}
	var id string
	if c.spc {
		var spc *passkey.PaymentRequest
		id, spc, err = s.svc.BeginPaymentConfirmation(r.Context(), s.user(r.Context()), intent)
		out["spc"] = spc
	} else {
		var opts any
		id, opts, err = s.svc.BeginAuthorization(r.Context(), s.user(r.Context()), intent)
		out["options"] = opts
	}
	if err != nil {
		fail(w, err)
		return
	}
	if c.purpose == "tx" {
		out["tx"] = s.view(c.tx, intent)
	}
	s.mu.Lock()
	for k, v := range s.pending {
		if time.Since(v.created) > ceremonyRetention {
			delete(s.pending, k)
		}
	}
	full := len(s.pending) >= maxCeremonies
	if !full {
		s.pending[id] = c
	}
	s.mu.Unlock()
	if full {
		fail(w, errors.New("too many open ceremonies"))
		return
	}
	out["ceremony"] = id
	reply(w, out)
}

// view is what the page shows before approval, with the values the SPC
// dialog is asked to show natively; the rest is bound by the signature only.
// Integers go out as decimal strings: the page's JSON.parse turns numbers
// above 2^53 into the nearest double (2^53+1 would read …992).
func (s *server) view(t gochainkit.Tx, intent passkey.Intent) map[string]any {
	dst := *t.Shard
	if t.DstShard != nil {
		dst = *t.DstShard
	}
	chain, _ := s.p.Chain(*t.Shard)
	h := sha256.Sum256(intent.Payload)
	return map[string]any{
		"from": s.account.Address, "to": hex.EncodeToString(t.To[:]), "amount": strconv.FormatUint(t.Amount, 10), "unit": unit,
		"fee": strconv.FormatUint(t.Fee, 10), "shard": *t.Shard, "dst": dst, "nonce": strconv.FormatUint(t.Nonce, 10),
		"chain": hex.EncodeToString([]byte(chain)), "payloadSHA256": hex.EncodeToString(h[:]),
		"native": map[string]string{
			"payeeName": intent.Payment.PayeeName, "total": intent.Payment.Value + " " + intent.Payment.Currency,
			"instrument": intent.Payment.InstrumentName,
		},
	}
}

// authorizeFinish verifies the assertion. With tamper=amount or tamper=payee
// the server changes the transaction after approval to demonstrate that the
// approval does not carry over.
func (s *server) authorizeFinish(w http.ResponseWriter, r *http.Request) {
	body, err := passkey.ResponseBody(r)
	if err != nil {
		fail(w, err)
		return
	}
	id := r.URL.Query().Get("ceremony")
	s.mu.Lock()
	c, ok := s.pending[id]
	s.mu.Unlock()
	if !ok {
		fail(w, fmt.Errorf("%w: unknown or used ceremony", walletkit.ErrUnauthorized))
		return
	}
	intent, err := s.intentFor(c, r.URL.Query().Get("tamper"))
	if err != nil {
		fail(w, err)
		return
	}
	auth, err := s.svc.FinishAuthorization(r.Context(), id, intent, body)
	if err != nil {
		fail(w, err)
		return
	}
	if auth.SPC {
		s.mu.Lock()
		s.spcUsed[base64.RawURLEncoding.EncodeToString(auth.CredentialID)] = true
		s.mu.Unlock()
	}
	switch c.purpose {
	case "revoke":
		if err := s.svc.Revoke(r.Context(), s.userID, c.credential, auth); err != nil {
			fail(w, err)
			return
		}
		reply(w, map[string]any{"revoked": base64.RawURLEncoding.EncodeToString(c.credential)})
		return
	case "add-passkey":
		s.mu.Lock()
		s.approval = auth
		s.mu.Unlock()
		reply(w, map[string]any{"approved": "add-passkey", "next": "register the new passkey now"})
		return
	}
	p := c.platform
	if p == nil {
		p = s.p
	}
	var signed gochainkit.Signed
	var key string
	if c.purpose == "publish" {
		s.publishMu.Lock()
		defer s.publishMu.Unlock()
		key = fmt.Sprintf("%d/%x", *c.tx.Shard, sha256.Sum256(c.tx.Args))
		if prior := s.publications[key]; prior != "" {
			fail(w, fmt.Errorf("请先查询已有发布交易 %s", prior))
			return
		}
		if err = s.gateway.CheckPublication(r.Context(), c.tx); err != nil {
			fail(w, err)
			return
		}
	}
	if c.purpose == "publish" || c.purpose == "write" {
		signed, err = gckpass.SignReviewed(r.Context(), gochainkit.Adapter{P: p}, s.account, c.tx, c.contract, s.signer, auth)
		if c.purpose == "publish" && err == nil {
			s.publications[key] = signed.ID
		}
	} else {
		signed, err = gochainkit.Sign(r.Context(), p, s.account, c.tx, passkey.Guard[[]byte](s.signer, auth))
	}
	if err != nil {
		fail(w, err)
		return
	}
	data, _ := base64.StdEncoding.DecodeString(signed.Data)
	if s.gateway == nil {
		if _, err := s.engines[signed.Shard-1].DecodeTransaction(data); err != nil {
			fail(w, fmt.Errorf("node rejected the signed transaction: %w", err))
			return
		}
	}
	out := map[string]any{
		"signed": intent.Summary, "spc": auth.SPC, "credential": base64.RawURLEncoding.EncodeToString(auth.CredentialID),
		"payloadSHA256": hex.EncodeToString(auth.PayloadHash[:]), "txID": signed.ID, "nodeAccepted": s.gateway == nil, "shard": signed.Shard, "submitted": false,
		// The canonical transaction the key signed, from the server's own
		// state; never from the page or the browser.
		"canonical": map[string]string{"to": hex.EncodeToString(c.tx.To[:]), "amount": strconv.FormatUint(c.tx.Amount, 10),
			"unit": unit, "fee": strconv.FormatUint(c.tx.Fee, 10), "nonce": strconv.FormatUint(c.tx.Nonce, 10)},
	}
	if s.gateway != nil {
		s.saveResult(id, map[string]any{"txID": signed.ID, "shard": signed.Shard, "submitted": false, "submissionUnknown": true, "submissionError": "submission in progress or outcome unknown"})
		adm, err := s.gateway.Submit(r.Context(), signed)
		if err != nil {
			// The node may have accepted the transaction before the connection failed.
			// Keep the signed ID and shard available for status lookup, never auto-retry.
			out["submissionUnknown"] = true
			out["submissionError"] = remoteError("submit", signed.Shard, err).Error()
		} else {
			out["submitted"] = true
			out["admission"] = adm
			out["nodeAccepted"] = true
		}
	}
	if auth.SPC {
		// What the browser reported it displayed, from the verified
		// clientDataJSON. It equals the request byte for byte (verified
		// above), but it is the browser's claim, not evidence of what was
		// legible on screen: a truncated payee line reports the full
		// address all the same.
		out["signedClientData"] = signedPayment(body)
	}
	if s.gateway != nil {
		s.saveResult(id, out)
	}
	reply(w, out)
}

// signedPayment extracts the display fields from the "payment" member of a
// verified SPC assertion's clientDataJSON. Credentials and signatures are not
// returned.
func signedPayment(body []byte) map[string]string {
	var resp struct {
		Response struct {
			ClientDataJSON string `json:"clientDataJSON"`
		} `json:"response"`
	}
	var cd struct {
		Payment struct {
			PayeeName  string                    `json:"payeeName"`
			Total      passkey.PaymentAmount     `json:"total"`
			Instrument passkey.PaymentInstrument `json:"instrument"`
		} `json:"payment"`
	}
	if json.Unmarshal(body, &resp) != nil {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(resp.Response.ClientDataJSON, "="))
	if err != nil || json.Unmarshal(raw, &cd) != nil {
		return nil
	}
	p := cd.Payment
	return map[string]string{"payeeName": p.PayeeName, "amount": p.Total.Value, "unit": p.Total.Currency, "instrument": p.Instrument.DisplayName}
}

// intentFor rebuilds what c approves. With tamper the amount or recipient is
// changed, to show that an approval does not carry over.
func (s *server) intentFor(c ceremony, tamper string) (passkey.Intent, error) {
	switch c.purpose {
	case "add-passkey":
		return passkey.RegistrationIntent(s.userID), nil
	case "revoke":
		return passkey.RevokeIntent(s.userID, c.credential), nil
	}
	tx := c.tx
	switch tamper {
	case "", "0":
	case "1", "amount":
		tx.Amount *= 100
	case "payee":
		tx.To = assetcap.Address(sha256.Sum256([]byte("mallory")))
	default:
		return passkey.Intent{}, fmt.Errorf("unknown tamper %q", tamper)
	}
	p := c.platform
	if p == nil {
		p = s.p
	}
	ad := gochainkit.Adapter{P: p}
	if c.purpose == "publish" || c.purpose == "write" {
		if (c.purpose == "publish" && tx.Kind != gochainkit.KindPublish) || (c.purpose == "write" && tx.Kind != gochainkit.KindCall) {
			return passkey.Intent{}, walletkit.ErrUnauthorized
		}
		return gckpass.ContractIntent(ad, s.account, tx, c.contract)
	}
	return gckpass.PaymentIntent(ad, s.account, tx, s.display(c.payeeTail))
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	code := http.StatusBadRequest
	if errors.Is(err, walletkit.ErrUnauthorized) || errors.Is(err, walletkit.ErrInvalidProof) {
		code = http.StatusForbidden
	}
	var upstream *upstreamError
	if errors.As(err, &upstream) {
		code = http.StatusBadGateway
	}
	log.Printf("rejected: %v", err)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s", r.Method, r.URL.Path)
		h.ServeHTTP(w, r)
	})
}
