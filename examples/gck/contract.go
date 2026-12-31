package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"strings"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	wallet "github.com/lengzhao/GoChainKit/wallet/account"
	gckgw "github.com/lengzhao/GoChainKit/wallet/account/gateway"
	native "github.com/lengzhao/GoChainKit/wallet/account/webauthn"
)

// Deploy hex uses two bytes per code byte. Publish source can expand to
// six bytes per byte in JSON (Unicode escapes). Reserve room for the envelope.
const (
	defaultBodyBytes = 64 << 10
	prepareBodyBytes = 6*account.MaxCodeBytes + defaultBodyBytes
)

type contractInput struct {
	At, ABIHash                                                    string
	RawDeployID                                                    string
	Shard                                                          uint64
	Op, Target, Method, Allowance, Source, Compiler, Runtime, Code string
	Gas                                                            uint64
	Params                                                         []json.RawMessage
}

func enabled(shard uint64, op string) bool {
	if shard == 0 || (op != "CALL" && op != "DEPLOY" && op != "PUBLISH") {
		return false
	}
	for _, key := range strings.Split(os.Getenv("GCK_DEV_SPC"), ",") {
		if key == fmt.Sprintf("%d/%s", shard, op) {
			return true
		}
	}
	return false
}

func checkSource(src string) error {
	f, err := parser.ParseFile(token.NewFileSet(), "contract.go", src, parser.SkipObjectResolution)
	if err != nil {
		return fmt.Errorf("Go 源码语法错误: %w", err)
	}
	if f.Name.Name != "contract" {
		return errors.New("源码需使用 package contract")
	}
	return nil
}

func (s *server) contract(ctx context.Context, m metadata, pub []byte, q contractInput) (any, error) {
	if (q.RawDeployID != "" && (q.Op != "CALL" || q.Source != "" || q.Compiler != "" || q.Runtime != "")) || (q.Op == "CALL" && q.Code != "") {
		return nil, errors.New("raw calls require CALL and a local deployment ID only")
	}
	if !enabled(q.Shard, q.Op) {
		return nil, errors.New("contract SPC disabled on this shard")
	}
	if (q.Op == "DEPLOY" && len(q.Code) > 2*account.MaxCodeBytes) || (q.Op == "PUBLISH" && len(q.Source) > account.MaxCodeBytes) {
		return nil, fmt.Errorf("%s payload exceeds %d bytes", q.Op, account.MaxCodeBytes)
	}
	prep, e := native.PrepareAccount(ctx, s.gw, q.Shard, pub)
	if e != nil {
		return nil, e
	}
	p, tx := prep.Platform, &prep.Tx
	sh, _ := p.Shard(q.Shard)
	var snapshot *wallet.Contract
	var raw *rawSnapshot
	if q.Allowance != "" {
		tx.Allowance, e = asset.ParseCoins(q.Allowance)
		if e != nil {
			return nil, e
		}
	}
	switch q.Op {
	case "CALL":
		target, err := wallet.ParseAddress(q.Target)
		if err != nil {
			return nil, err
		}
		if system.Reserved(target) {
			abi := wallet.NativeABI(target)
			if q.ABIHash != abi.Hash() || q.RawDeployID != "" || !tx.Allowance.IsZero() {
				return nil, errors.New("系统合约接口或授权额不匹配，请重新加载")
			}
			state := s.systemState(ctx, q.Shard, pub)
			var quote asset.Amount
			for _, f := range abi.Functions {
				if f.Name == q.Method {
					if len(q.Params) != len(f.Inputs) {
						return nil, errors.New("系统方法参数数量不匹配")
					}
					if why := state.Reason(f); why != "" {
						return nil, errors.New(why)
					}
					quote, err = s.systemQuote(ctx, state, f, q.Params)
					if err != nil {
						return nil, err
					}
				}
			}
			tx.Call, tx.Allowance, err = wallet.BuildSystemCall(q.Shard, target, q.Method, q.Params, quote)
			if err != nil {
				return nil, err
			}
			if tx.GasLimit != q.Gas || tx.IsTransfer() {
				return nil, errors.New("请使用合约指定的 Gas 或钱包转账入口")
			}
			break
		}
		if q.RawDeployID != "" {
			raw, err = s.rawCall(ctx, p, pub, q, target)
			if err != nil {
				return nil, err
			}
			tx.Call = raw.call
			break
		}
		gw := gckgw.Gateway{Base: s.gw.BaseURL, HTTP: s.gw.HTTP}
		c, err := gw.Contract(ctx, q.Shard, target, "")
		if err != nil {
			return nil, err
		}
		if q.ABIHash != "" && q.ABIHash != c.Meta.ABIHash {
			return nil, errors.New("合约接口已更新，请重新导入")
		}
		snapshot = &c
		platform := wallet.Platform{Platform: p.Platform, Shards: []wallet.Shard{wallet.Shard(*sh)}}
		call, err := platform.BuildCall(c, tx.Nonce, q.Gas, q.Method, q.Params...)
		if err != nil {
			return nil, err
		}
		tx.Call = account.Call{Contract: target, Method: call.Method, Args: call.Args, GasLimit: call.GasLimit}
	case "PUBLISH":
		if err := checkSource(q.Source); err != nil {
			return nil, err
		}
		cfg, err := account.PublicationConfig(sh.Publication)
		if err != nil {
			return nil, err
		}
		if (q.Compiler != "" && q.Compiler != fmt.Sprintf("%x", cfg.Compiler)) || (q.Runtime != "" && q.Runtime != fmt.Sprintf("%x", cfg.Runtime)) {
			return nil, errors.New("publication profile mismatch")
		}
		minimum, err := cfg.PublishGas(uint64(len(q.Source)))
		if q.Gas == 0 {
			q.Gas = minimum
		}
		if err != nil || q.Gas < minimum {
			return nil, errors.New("invalid source size or insufficient publish gas")
		}
		tx.Call, e = account.PublishCall([]byte(q.Source), cfg.Compiler, cfg.Runtime, q.Gas)
		if e != nil {
			return nil, e
		}
	case "DEPLOY":
		code, err := hex.DecodeString(q.Code)
		if err != nil {
			return nil, err
		}
		tx.Call = account.DeployCall(code, q.Gas)
	}
	pay, review, e := quoteSnapshot(prep, snapshot, raw)
	if e != nil {
		return nil, e
	}
	return s.savePayment(m, pay, object{"review": review}), nil
}

func quoteSnapshot(prep native.Preparation, c *wallet.Contract, raw *rawSnapshot) (wallet.SPCPayment, string, error) {
	p := prep.Platform
	pay, e := prep.Freeze()
	if e != nil {
		return wallet.SPCPayment{}, "", e
	}

	final := pay.Transaction()
	var review string
	if raw != nil {
		if c != nil {
			return wallet.SPCPayment{}, "", errors.New("ambiguous contract")
		}
		review, e = raw.review(p, final)
	} else {
		review, e = wallet.ReviewSPCContract(final, c)
	}
	if e != nil {
		return wallet.SPCPayment{}, "", e
	}
	sh, _ := p.Shard(*final.Shard)
	return pay, fmt.Sprintf("%s\nNetwork %q\nPlatform %s\nGenesis %s\n%s", pay.PayeeName, sh.Network, p.Platform, sh.Chain, review), nil
}

// Estimation does not create a pending payment or publish any source.
func (s *server) estimatePublish(ctx context.Context, pub []byte, q contractInput) (any, error) {
	if len(q.Source) > account.MaxCodeBytes {
		return nil, errors.New("源码过大")
	}
	if err := checkSource(q.Source); err != nil {
		return nil, err
	}
	prep, err := native.PrepareAccount(ctx, s.gw, q.Shard, pub)
	if err != nil {
		return nil, err
	}
	sh, ok := prep.Platform.Shard(q.Shard)
	if !ok {
		return nil, errors.New("分片不可用")
	}
	cfg, err := account.PublicationConfig(sh.Publication)
	if err != nil {
		return nil, err
	}
	gas, err := cfg.PublishGas(uint64(len(q.Source)))
	if err != nil {
		return nil, err
	}
	prep.Tx.Call, err = account.PublishCall([]byte(q.Source), cfg.Compiler, cfg.Runtime, gas)
	if err != nil {
		return nil, err
	}
	fee, err := wallet.Quote(prep.Platform, q.Shard, prep.Tx)
	if err != nil {
		return nil, err
	}
	return object{"bytes": len(q.Source), "gas": gas, "fee": fee.Coins()}, nil
}
