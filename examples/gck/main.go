package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	query "github.com/lengzhao/GoChainKit/cap/query/account"
	accountclient "github.com/lengzhao/GoChainKit/client/account"
	"github.com/lengzhao/GoChainKit/client/gateway"
	"github.com/lengzhao/GoChainKit/client/httpapi"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/model/system"
	wallet "github.com/lengzhao/GoChainKit/wallet/account"
	native "github.com/lengzhao/GoChainKit/wallet/account/webauthn"
	"slices"
	"strconv"
)

const origin = "http://localhost:18725"

//go:embed index.html app.mjs explorer.mjs counter.contract
var files embed.FS

type metadata = native.Credential

type pending struct {
	expires      time.Time
	meta         metadata
	registration *native.Registration
	payment      wallet.SPCPayment
}
type server struct {
	deployments []query.Signed
	gw          *gateway.Gateway
	mu          sync.Mutex
	requests    map[string]pending
	next        time.Time
	claims      map[string]time.Time
}
type object map[string]any
type request struct {
	Contract       *contractInput
	Shard          uint64
	Token          string
	Meta           metadata
	ID, To, Amount string
	Credential     json.RawMessage
}

func (s *server) save(id string, p pending) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.requests {
		if time.Now().After(v.expires) {
			delete(s.requests, k)
		}
	}
	s.requests[id] = p
}
func (s *server) take(id string) (pending, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.requests[id]
	delete(s.requests, id)
	if !ok || time.Now().After(p.expires) {
		return pending{}, errors.New("unknown, used or expired request")
	}
	return p, nil
}
func (s *server) call(ctx context.Context, op string, q request) (any, error) {
	switch op {
	case "receipt":
		if q.Shard == 0 {
			q.Shard = 1
		}
		if _, e := asset.ParseAddress(q.ID); e != nil {
			return nil, errors.New("invalid transaction ID")
		}
		st, e := s.gw.Transaction(ctx, q.ID, q.Shard)
		if e != nil || st.Status != "confirmed" {
			return st, e
		}
		raw, e := s.gw.Wait(ctx, q.ID, q.Shard)
		if e != nil {
			return nil, e
		}
		receipt, e := accountclient.DecodeReceipt(raw)
		if e != nil {
			return nil, e
		}
		out := object{"transaction": st, "receipt": receipt}
		if target, err := asset.ParseAddress(strings.TrimPrefix(receipt.Contract, "contract_")); err == nil && system.Reserved(target) {
			out["systemContract"] = true
		}
		if receipt.Status == "success" && receipt.Contract != "" && s.deployment(receipt.ID).Shard == q.Shard {
			out["localDeploy"] = true
		}
		return out, e
	case "register":
		registration, opts, err := native.BeginRegistration(ctx)
		if err != nil {
			return nil, err
		}
		s.save(registration.ID(), pending{expires: time.Now().Add(3 * time.Minute), registration: registration})
		return object{"id": registration.ID(), "options": opts}, nil
	case "registered", "open":
		// Public metadata selects an account. It never proves ownership.
		// Every submission still requires the device's transaction-specific SPC proof.
		m := q.Meta
		if op == "registered" {
			p, e := s.take(q.ID)
			if e != nil || p.registration == nil {
				return nil, errors.New("invalid registration")
			}
			m, e = p.registration.Finish(ctx, q.Credential)
			if e != nil {
				return nil, e
			}

		}
		pub, e := m.PublicKey()
		if e != nil {
			return nil, e
		}
		a, _ := wallet.SPCAddress(pub)
		token := "session/" + rand.Text()
		s.save(token, pending{expires: time.Now().Add(8 * time.Hour), meta: m})
		return object{"meta": m, "address": hex.EncodeToString(a[:]), "token": token}, nil
	case "cancel", "submit":
		if !strings.HasPrefix(q.ID, "pay/") {
			return nil, errors.New("invalid payment")
		}
		p, e := s.take(q.ID)
		if e != nil {
			return nil, e
		}
		if op == "cancel" {
			return object{"cancelled": true}, nil
		}
		tx, e := native.Finish(p.payment, p.meta.ID, q.Credential)
		if e != nil {
			return nil, e
		}
		admission, e := s.gw.SubmitWithLookup(ctx, tx)
		if e != nil {
			return nil, fmt.Errorf("check %s before retry: %w", tx.ID, e)
		}
		if tx.Kind == "deploy" {
			s.rememberDeploy(tx)
		}
		return admission, nil
	}
	s.mu.Lock()
	session, ok := s.requests[q.Token]
	s.mu.Unlock()
	if !ok || !strings.HasPrefix(q.Token, "session/") || time.Now().After(session.expires) {
		return nil, errors.New("请刷新后重新打开钱包")
	}
	pub, e := session.meta.PublicKey()
	if e != nil {
		return nil, e
	}
	addr, _ := wallet.SPCAddress(pub)
	if q.Shard == 0 {
		q.Shard = 1
	}
	switch op {
	case "bond":
		if q.Contract == nil || q.Contract.Shard == 0 {
			return nil, errors.New("请选择目标分片")
		}
		amount, err := s.bond(ctx, q.Contract.Shard)
		if err != nil {
			return nil, err
		}
		return object{"value": amount.Coins()}, nil
	case "estimate":
		if q.Contract == nil || q.Contract.Op != "PUBLISH" || !enabled(q.Contract.Shard, "PUBLISH") {
			return nil, errors.New("请选择已启用源码发布的分片")
		}
		return s.estimatePublish(ctx, pub, *q.Contract)
	case "electionOptions":
		return s.electionOptions(ctx, pub, q.Contract)
	case "inspect", "view":
		return s.inspect(ctx, op, pub, q.Contract)
	case "faucet":
		return s.fund(ctx, hex.EncodeToString(addr[:]), q.Shard)
	case "balance":
		return s.gw.Account(ctx, q.Shard, addr)
	case "prepare":
		if q.Contract != nil {
			return s.contract(ctx, session.meta, pub, *q.Contract)
		}
		prepared, e := native.PrepareTransfer(ctx, s.gw, q.Shard, pub, q.To, q.Amount)
		if e != nil {
			return nil, e
		}
		return s.savePayment(session.meta, prepared.Payment, object{"fee": prepared.Payment.Fee.String(), "nonce": fmt.Sprint(prepared.Nonce), "chain": prepared.Chain, "shard": q.Shard}), nil
	}
	return nil, errors.New("unknown action")
}

type faucetCooldown int

func (f faucetCooldown) Error() string {
	return fmt.Sprintf("请在 %d 秒后再领取测试币。", f)
}

func (s *server) fund(ctx context.Context, addr string, shard uint64) (any, error) {
	script := os.Getenv("GCK_SCRIPT")
	if script == "" {
		return nil, errors.New("本地测试网尚未配置水龙头")
	}
	s.mu.Lock()
	now := time.Now()
	if remaining := max(s.next.Sub(now), s.claims[addr].Sub(now)); remaining > 0 {
		s.mu.Unlock()
		return nil, faucetCooldown((remaining + time.Second - 1) / time.Second)
	}
	s.next = now.Add(10 * time.Second)
	s.claims[addr] = now.Add(time.Minute)
	s.mu.Unlock()
	out, e := exec.CommandContext(ctx, "bash", script, "wallet", "transfer", "--key", "account-000", "--shard", fmt.Sprint(shard), "--to", addr, "--amount-gck", "10000").Output()
	if e != nil {
		return nil, fmt.Errorf("faucet CLI: %w", e)
	}
	var result struct{ Admission gateway.Admission }
	if json.Unmarshal(out, &result) != nil || result.Admission.ID == "" {
		return nil, errors.New("check balance before retry")
	}
	return result.Admission, nil
}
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
func newServer() *server {
	url := "http://127.0.0.1:31900"
	return &server{gw: &gateway.Gateway{BaseURL: url, HTTP: &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, requests: make(map[string]pending), claims: make(map[string]time.Time)}
}

// Only expose reachable IDs. A missing peer must not hide the rest of the network.
func (s *server) shards(w http.ResponseWriter, r *http.Request) {
	client := httpapi.Client{BaseURL: s.gw.BaseURL, HTTP: s.gw.HTTP}
	var network struct {
		Shards []query.ShardStatus `json:"shards"`
	}
	if err := client.Request(r.Context(), http.MethodGet, "/v1/shards", nil, &network); err != nil {
		http.Error(w, "gateway unavailable", http.StatusBadGateway)
		return
	}
	var ids []uint64
	for _, sh := range network.Shards {
		if sh.Reachable && sh.ID > 0 && sh.ID <= 1<<53-1 {
			ids = append(ids, sh.ID)
		}
	}
	slices.Sort(ids)
	out := make([]string, 0, len(ids))
	for _, id := range slices.Compact(ids) {
		out = append(out, strconv.FormatUint(id, 10))
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; frame-src 'none'; frame-ancestors 'none'; base-uri 'none'")
	if r.Host != "localhost:18725" {
		http.Error(w, "host", 421)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/explorer/") {
		serveExplorer(w, r)
		return
	}
	if r.Method == "GET" {
		if r.URL.Path == "/shards" {
			s.shards(w, r)
			return
		}
		if r.URL.Path == "/icon.png" {
			w.Header().Set("Content-Type", "image/png")
			w.Write(iconPNG())
			return
		}
		http.FileServer(http.FS(files)).ServeHTTP(w, r)
		return
	}
	if r.Method != "POST" || r.Header.Get("Origin") != origin || r.Header.Get("Content-Type") != "application/json" {
		http.Error(w, "origin or type", http.StatusForbidden)
		return
	}
	limit := defaultBodyBytes
	if r.URL.Path == "/prepare" || r.URL.Path == "/estimate" {
		limit = prepareBodyBytes
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(limit)))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		http.Error(w, fmt.Sprintf("request exceeds %d bytes", limit), http.StatusRequestEntityTooLarge)
		return
	}
	var q request
	if err != nil || json.Unmarshal(raw, &q) != nil {
		http.Error(w, "invalid JSON", 400)
		return
	}
	if len(raw) > defaultBodyBytes && q.Contract == nil {
		http.Error(w, "transfer request exceeds 65536 bytes", http.StatusRequestEntityTooLarge)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	out, e := s.call(ctx, r.URL.Path[1:], q)
	if wait, ok := e.(faucetCooldown); ok {
		w.Header().Set("Retry-After", fmt.Sprint(int(wait)))
		http.Error(w, wait.Error(), http.StatusTooManyRequests)
		return
	}
	if e != nil {
		http.Error(w, e.Error(), 400)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}
func main() {
	srv := http.Server{Addr: "127.0.0.1:18725", Handler: newServer(), ReadTimeout: 10 * time.Second, WriteTimeout: 20 * time.Second}
	log.Print(origin)
	log.Fatal(srv.ListenAndServe())
}

func (s *server) savePayment(m metadata, pay wallet.SPCPayment, out object) object {
	id := "pay/" + rand.Text()
	s.save(id, pending{expires: time.Now().Add(2 * time.Minute), meta: m, payment: pay})
	out["id"], out["payment"] = id, native.PaymentRequest(pay, m.ID)
	return out
}
