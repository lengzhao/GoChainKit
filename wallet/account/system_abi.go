package accountwallet

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
)

// SystemFunction is the form ABI for a native method. Decimal and byte
// strings stay lossless across JSON; the native registry owns wire encoding.
type SystemFunction struct {
	Action   string `json:",omitempty"`
	Name     string
	View     bool
	Gas      uint64
	Inputs   []SystemInput
	RootOnly bool              `json:",omitempty"`
	Requires string            `json:",omitempty"`
	Quote    string            `json:",omitempty"`
	Output   map[string]string `json:",omitempty"`
	Hint     string            `json:",omitempty"`
	Disabled string            `json:",omitempty"`
}
type SystemInput struct{ Name, Type, Format string }
type SystemABI struct {
	Version   int
	Address   string
	Functions []SystemFunction
}

func (a SystemABI) Hash() string { data, _ := json.Marshal(a); return digest(data) }

func NativeABI(target asset.Address) SystemABI {
	a := SystemABI{Version: 4, Address: fmt.Sprintf("%x", target)}
	if target == system.ContractManager.Address() {
		a.Functions = []SystemFunction{{Name: "Publish", Requires: "publication", Action: "publish", Inputs: []SystemInput{{"Go 源码", "string", "go-source"}}}}
		return a
	}
	system.VisitMethods(func(id system.SystemContract, name string, gas uint64, p system.Policy) {
		if id.Address() != target || p.Has(system.NestedOnly|system.Deployment) {
			return
		}
		f := SystemFunction{Name: name, View: p.Has(system.View), Gas: gas}
		f.RootOnly = id == system.ShardManager || id == system.Governance
		if id == system.CrossShard {
			f.Requires = "cross"
		}
		if id == system.Election {
			f.Requires = "election"
		}
		if p.Has(system.GovernorOnly) {
			f.Requires = "governor"
		}
		input := func(label, typ, format string) { f.Inputs = append(f.Inputs, SystemInput{label, typ, format}) }
		text := func(label, format string) { input(label, "string", format) }
		number := func(label, format string) { input(label, "uint64", format) }
		switch name {
		case "GetCreateFee":
			f.Output = map[string]string{"$": "amount"}
		case "GetParameters":
			f.Output = map[string]string{"CreateFee": "amount", "Governor": "address", "PublicitySlots": "slots"}
		case "GetElection", "GetTopN":
			f.Output = map[string]string{"minSelfStake": "amount", "reward": "amount", "stake": "amount", "balance": "amount", "vaultTotal": "amount", "effective": "amount", "selfStake": "amount", "rewarded": "amount", "slashed": "amount", "In": "inflow", "Out": "outflow", "Burned": "burned", "candidate": "address", "address": "address"}
		case "GetSupply":
			f.Output = map[string]string{"In": "inflow", "Out": "outflow", "Burned": "burned"}
		case "GetShard":
			number("分片编号", "shard-id")
		case "BalanceOf":
			f.Output = map[string]string{"$": "amount"}
			text("账户地址", "address")
		case "CreateShard":
			number("新分片编号（父片 × 2 或 × 2 + 1）", "new-shard")
			f.Quote = "GetCreateFee"
			f.Hint = "根片自动计算激活时隙。请在签名前核对建片费。"
		case "SetCreateFee":
			text("新建片费 GCK", "amount")
		case "Transfer":
			if id == system.Asset {
				f.Action = "transfer"
				f.Requires = "transfer"
			}
			if id == system.CrossShard {
				number("目标分片", "other-shard")
			}
			text("收款地址", "address")
			text("金额 GCK", "amount")
		case "Register":
			f.Hint = "成员须对当前链、账户、片号和下一笔 nonce 签署授权。仅填写公钥和证明，切勿输入私钥。"
			text("成员 ID", "member")
			text("成员公钥 Hex", "public-key")
			text("成员授权证明 Hex", "proof")
			f.Quote = "GetElection.config.minSelfStake"
			number("目标分片（0 为本片）", "destination")
		case "Delegate":
			text("候选人地址", "candidate")
			text("委托金额 GCK", "amount")
			number("目标分片（0 为本片）", "destination")
		case "Unbond":
			text("候选人地址", "position")
			text("解除份额（整数）", "shares")
		case "Redeem":
			text("候选人地址", "position")
			number("赎回票号", "ticket")
		case "Resign":
		default:
			if !f.View {
				return
			}
		}
		a.Functions = append(a.Functions, f)
	})
	slices.SortFunc(a.Functions, func(x, y SystemFunction) int { return strings.Compare(x.Name, y.Name) })
	return a
}

// BuildSystemCall converts form parameters into the existing native call.
// No caller-supplied allowance, target redirection or gas override is used.
func BuildSystemCall(shard uint64, target asset.Address, method string, params []json.RawMessage, quote asset.Amount) (account.Call, asset.Amount, error) {
	var zero account.Call
	var none asset.Amount
	abi := NativeABI(target)
	i := slices.IndexFunc(abi.Functions, func(f SystemFunction) bool { return f.Name == method && !f.View })
	if i < 0 || len(abi.Functions[i].Inputs) != len(params) || shard == 0 {
		return zero, none, fmt.Errorf("系统方法或参数不匹配")
	}
	id := system.SystemContract(target[31])
	if abi.Functions[i].RootOnly && shard != system.RootShard {
		return zero, none, fmt.Errorf("请在根片调用该方法")
	}
	v := make([]string, len(params))
	n := make([]uint64, len(params))
	for j, p := range params {
		in := abi.Functions[i].Inputs[j]
		if in.Type == "uint64" {
			if json.Unmarshal(p, &v[j]) != nil {
				v[j] = string(p)
			}
			x, e := strconv.ParseUint(v[j], 10, 64)
			if e != nil {
				return zero, none, fmt.Errorf("无效参数 %s", in.Name)
			}
			n[j] = x
		} else if json.Unmarshal(p, &v[j]) != nil || v[j] == "" {
			return zero, none, fmt.Errorf("无效参数 %s", in.Name)
		}
	}
	dest := func(i int) *uint64 {
		if n[i] == 0 {
			return nil
		}
		return &n[i]
	}
	var args any
	var err error
	switch method {
	case "CreateShard":
		if quote.IsZero() {
			return zero, none, fmt.Errorf("请重新获取建片费")
		}
		args = system.CreatePayload{ID: n[0], Burn: quote}
	case "SetCreateFee":
		fee, e := asset.ParseCoins(v[0])
		err = e
		args = system.SetCreateFeeArgs{CreateFee: fee}
	case "Transfer":
		to, e := ParseAddress(v[len(v)-2])
		if e != nil {
			return zero, none, e
		}
		amount, e := asset.ParseCoins(v[len(v)-1])
		err = e
		if id == system.Asset {
			args = system.Transfer{To: to, Amount: amount}
		} else {
			args = system.TransferArgs{DstShard: n[0], To: to, Amount: amount}
		}
	case "Register":
		key, e := hex.DecodeString(v[1])
		if e != nil || len(key) != 32 {
			return zero, none, fmt.Errorf("成员公钥应为 32 字节")
		}
		proof, e := hex.DecodeString(v[2])
		if e != nil || len(proof) != 64 {
			return zero, none, fmt.Errorf("需要成员的 Ed25519 授权证明")
		}
		if quote.IsZero() {
			return zero, none, fmt.Errorf("请重新获取注册质押额")
		}
		args = system.CandidatePayload{ToShard: dest(3), Stake: quote, Candidate: &system.Candidate{Member: validator.Member{ID: core.ID(v[0]), Key: signer.PublicKey{Algorithm: account.KeyAlgorithm, Bytes: key}}, Proof: proof}}
	case "Delegate", "Unbond", "Redeem":
		addr, e := ParseAddress(v[0])
		if e != nil {
			return zero, none, e
		}
		switch method {
		case "Delegate":
			amount, e := asset.ParseCoins(v[1])
			err = e
			args = system.DelegatePayload{Candidate: addr, Amount: amount, ToShard: dest(2)}
		case "Unbond":
			units, e := asset.ParseAmount(v[1])
			err = e
			shares := asset.SharesOf(units)
			args = system.UnbondPayload{Candidate: addr, Shares: &shares}
		case "Redeem":
			args = system.RedeemPayload{Candidate: addr, TicketID: n[1]}
		}
	case "Resign":
		args = struct{}{}
	default:
		return zero, none, fmt.Errorf("unsupported system method")
	}
	if err != nil {
		return zero, none, err
	}
	call, err := id.Call(method, args)
	if err != nil {
		return zero, none, err
	}
	tx := account.Transaction{Shard: account.ShardID(shard), Call: call}
	if tx.IsTransfer() {
		return call, none, nil
	}
	invocation, ok := tx.Native()
	if !ok {
		return zero, none, fmt.Errorf("invalid native ABI")
	}
	if err = invocation.Validate(); err != nil {
		return zero, none, err
	}
	return call, invocation.Principal(), nil
}

func reviewSystem(tx account.Transaction, v system.Invocation, header string) (string, error) {
	call, err := v.Encode()
	if err != nil || v.Readable() || v.Validate() != nil || call.Contract != tx.Contract || call.Method != tx.Method || !bytes.Equal(call.Args, tx.Args) || v.Principal() != tx.Allowance || tx.GasLimit != call.GasLimit {
		return "", fmt.Errorf("系统合约参数与交易不一致")
	}
	var details string
	switch a := v.Args.(type) {
	case *system.CreatePayload:
		details = fmt.Sprintf("父片 %d · 新分片 %d · 激活时隙由根片计算\n销毁 %s GCK", a.ID>>1, a.ID, a.Burn.Coins())
	case *system.SetCreateFeeArgs:
		details = "新建片费 " + a.CreateFee.Coins() + " GCK"
	case *system.TransferArgs:
		details = fmt.Sprintf("目标分片 %d · 收款地址 %x\n金额 %s GCK", a.DstShard, a.To, a.Amount.Coins())
	case *system.CandidatePayload:
		details = fmt.Sprintf("成员 %q · 公钥 %x · 授权证明 %x\n自质押 %s GCK", a.Candidate.Member.ID, a.Candidate.Member.Key.Bytes, a.Candidate.Proof, a.Stake.Coins())
	case *system.DelegatePayload:
		details = fmt.Sprintf("候选人 %x · 委托 %s GCK", a.Candidate, a.Amount.Coins())
	case *system.UnbondPayload:
		details = fmt.Sprintf("候选人 %x · 解除份额 %s", a.Candidate, a.Shares.String())
	case *system.RedeemPayload:
		details = fmt.Sprintf("候选人 %x · 赎回票号 %d", a.Candidate, a.TicketID)
	case *struct{}:
		details = "退出候选人资格"
	default:
		return "", fmt.Errorf("无法核对系统方法")
	}
	if dst := v.Destination(); dst != nil && v.Method != "Transfer" {
		details += fmt.Sprintf("\n目标分片 %d", *dst)
	}
	return fmt.Sprintf("系统合约 %d · %s\n%s\n%sABI SHA256 %s", tx.Contract[31], tx.Method, details, header, NativeABI(tx.Contract).Hash()), nil
}
