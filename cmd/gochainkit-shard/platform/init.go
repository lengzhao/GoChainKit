package platform

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	shardaccount "github.com/lengzhao/GoChainKit/shard/account"
	"github.com/lengzhao/GoChainKit/shard/accountbatchbft"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cmd/amountcli"
	shardkeys "github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/keys"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/workspace"
	secret "github.com/lengzhao/GoChainKit/keystore/secret"
	identity "github.com/lengzhao/GoChainKit/network/identity"
	"github.com/lengzhao/GoChainKit/shard"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
)

func requirePassword(ctx context.Context) error {
	source, e := secret.NewEnvironment(secret.Config{Environment: shardkeys.PasswordEnv}, struct{}{})
	if e != nil {
		return e
	}
	p, e := source.Secret(ctx)
	clear(p)
	return e
}

// identityOf creates (or reads) a member's consensus and p2p keys in dir/keys.
func identityOf(ctx context.Context, dir string, create bool) (shard.Key, string, error) {
	store, e := shardkeys.OpenStore(dir)
	if e != nil {
		return shard.Key{}, "", e
	}
	var pub ed25519.PublicKey
	if create {
		p, key, e := ed25519.GenerateKey(rand.Reader)
		if e != nil {
			return shard.Key{}, "", e
		}
		e = store.Create(ctx, shard.ConsensusKey, key)
		clear(key)
		if e != nil {
			return shard.Key{}, "", e
		}
		pub = p
	} else {
		key, e := store.Get(ctx, shard.ConsensusKey)
		if e != nil {
			return shard.Key{}, "", fmt.Errorf("read consensus key: %w", e)
		}
		if len(key) != ed25519.PrivateKeySize || !bytes.Equal(ed25519.NewKeyFromSeed(key[:32]), key) {
			clear(key)
			return shard.Key{}, "", fmt.Errorf("stored consensus key is not ed25519")
		}
		pub = bytes.Clone(key[32:])
		clear(key)
	}
	provider, e := identity.New(identity.Config{KeyID: shard.P2PKey}, identity.Deps{Store: store})
	if e != nil {
		return shard.Key{}, "", e
	}
	raw, e := provider.PrivateKey(ctx) // creates the p2p key when absent
	if e != nil {
		return shard.Key{}, "", e
	}
	pk, e := crypto.UnmarshalPrivateKey(raw)
	clear(raw)
	if e != nil {
		return shard.Key{}, "", e
	}
	id, e := peer.IDFromPrivateKey(pk)
	if e != nil {
		return shard.Key{}, "", e
	}
	return shard.Key{Algorithm: shard.KeyAlgorithm, Bytes: shard.Bytes(pub)}, id.String(), nil
}

func writeExclusive(path string, data []byte) error {
	f, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_, we := f.Write(data)
	return errors.Join(we, f.Sync(), f.Close())
}

func newDir(path string) error {
	if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		return e
	}
	return os.Mkdir(path, 0700) // refuses existing paths, including symlinks
}

func runInit(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("init", flag.ContinueOnError)
	out := f.String("out", "data/shardnet", "new output directory (must not exist)")
	profile := f.String("profile", "", "optional new chain profile account-batchbft")
	name := f.String("name", "gck-local", "platform name")
	shards := f.Uint("shards", 1, "number of shards")
	validators := f.Int("validators", 3, "members per shard (BatchBFT requires 21)")
	slot := f.Int64("slot-seconds", shard.DefaultSlotSeconds, "slot length")
	checkpoint := f.Uint64("checkpoint-slots", 0, "BatchBFT finality batch size in slots (default 24)")
	refDelay := f.Int64("delay-seconds", shard.DefaultDelaySeconds, "neighbor reference delay D, a multiple of slot-seconds (account-batchbft default 300)")
	genesis := f.Int64("genesis-time", 0, "genesis Unix time (default: now + genesis-delay)")
	delay := f.Duration("genesis-delay", 30*time.Second, "genesis offset from now when genesis-time is 0")
	host := f.String("host", "127.0.0.1", "IPv4 address the nodes listen and dial on")
	p2pBase := f.Int("p2p-port", 19600, "first P2P port; shard s member i uses base+100*(s-1)+i")
	apiBase := f.Int("api-port", 18600, "first API port; shard s member i uses base+100*(s-1)+i")
	accounts := f.Int("accounts", 32, "funded test accounts per shard (0: none)")
	balance := amountcli.Flag{Amount: assetcap.Units(1_000_000_000_000)}
	f.Var(&balance, "balance", "genesis balance of each test account: smallest units (10^18 per coin) or coins with the \"coin\" suffix")
	source := f.Bool("source", false, "enable source v1 on a new contract network")
	window := f.Uint64("source-window", 30, "source settlement window in blocks")
	crossSendGas := f.Uint64("cross-send-gas", 0, "fixed VM Send gas per message, excluding destination budget (default 20000)")
	crossByteGas := f.Uint64("cross-byte-gas", 0, "VM Send gas per encoded input byte")
	crossMaxInput := f.Uint64("cross-max-input", 0, "VM Send encoded input limit in bytes (default 768, maximum 952)")
	contracts := f.Bool("contracts", false, "enable Go contract transactions (contract/vm) on every shard")
	transfers := map[uint64]bool{}
	f.Func("spc-transfer-shard", "enable local SPC transfers on a child shard (repeatable)", func(v string) error {
		id, err := strconv.ParseUint(v, 10, 64)
		if err != nil || id <= 1 || transfers[id] {
			return fmt.Errorf("expected a unique child shard ID, got %q", v)
		}
		transfers[id] = true
		return nil
	})
	spcShards := map[uint64]bool{}
	f.Func("spc-contract-shard", "enable native SPC contract signing on this local development shard (repeatable)", func(v string) error {
		id, err := strconv.ParseUint(v, 10, 64)
		if err != nil || id == 0 || spcShards[id] {
			return fmt.Errorf("expected a unique positive shard ID, got %q", v)
		}
		spcShards[id] = true
		return nil
	})
	locals := f.Int("local", 0, "members per shard (the last ones) running local verification against the full members; the rest verify every shard")
	followP2P := f.Int("follow-p2p-port", 29600, "first P2P port of followed shards on full nodes")
	followAPI := f.Int("follow-api-port", 28600, "first API port of followed shards on full nodes")
	expandPort := f.Int("expand-port", 40000, fmt.Sprintf("first port for shards registered at run time: full node n serves the k-th registration on P2P base+%d·n+k and API base+%d·n+%d+k (0: none)", 2*workspace.ExpandStride, 2*workspace.ExpandStride, workspace.ExpandStride))
	elect := f.String("election", "", "BatchBFT accepts default for termSlots (480); enable candidate vaults and term elections as termSlots:seats:minSelfStake:rootMinSelfStake[:reward] (stakes and reward in smallest units or with the \"coin\" suffix; termSlots/2 > K)")
	penalty := f.Uint64("absence-ppm", 100, "parts per million of the entire elected vault deducted per missed slot")
	createFee := amountcli.Flag{Amount: assetcap.Units(shard.DefaultCreateFee)}
	f.Var(&createFee, "create-fee", "amount a root shard-creation request burns: smallest units or coins with the \"coin\" suffix")
	publicity := f.Uint64("publicity-slots", 0, "minimum notice in slots between registering a shard and its activation (default 24 h)")
	var fees feeFlags
	dynamic := map[uint64]*shard.FeeBounds{}
	f.Func("dynamic-fee", "per-shard adaptive pricing shard:initial:min:max, repeatable", func(raw string) error {
		parts := strings.Split(raw, ":")
		if len(parts) != 4 {
			return fmt.Errorf("--dynamic-fee requires shard:initial:min:max")
		}
		lo, err := amountcli.ParseQuantity(parts[2])
		if err != nil {
			return err
		}
		hi, err := amountcli.ParseQuantity(parts[3])
		if err != nil {
			return err
		}
		if err = fees.Set(strings.Join(parts[:2], ":")); err != nil {
			return err
		}
		id, _ := strconv.ParseUint(parts[0], 10, 64)
		if lo.IsZero() || !lo.Less(hi) || fees[id].GasPrice.Less(lo) || hi.Less(fees[id].GasPrice) {
			return fmt.Errorf("invalid dynamic fee range for shard %d", id)
		}
		dynamic[id] = &shard.FeeBounds{Min: lo, Max: hi}
		return nil
	})
	f.Var(&fees, "fee", "initial fees of one chain as shard:gasPrice, repeatable (default: model gas price)")
	if e := f.Parse(args); e != nil {
		return e
	}
	if (*crossSendGas != 0 || *crossByteGas != 0 || *crossMaxInput != 0) && !*contracts && !*source {
		return fmt.Errorf("--cross-send-gas, --cross-byte-gas and --cross-max-input require --contracts or --source")
	}
	for id := range transfers {
		if id > uint64(*shards) {
			return fmt.Errorf("--spc-transfer-shard %d exceeds shard count %d", id, *shards)
		}
	}
	for id := range spcShards {
		if !*contracts && !*source {
			return fmt.Errorf("--spc-contract-shard requires --contracts or --source")
		}
		if id > uint64(*shards) {
			return fmt.Errorf("--spc-contract-shard %d exceeds shard count %d", id, *shards)
		}
	}
	if *profile == shard.DefaultProfile {
		*profile = ""
	}
	batchBFT := *profile == accountbatchbft.Name
	if *profile != "" && !batchBFT {
		return fmt.Errorf("unknown profile %q", *profile)
	}
	defaultTerm := false
	if batchBFT {
		// Preserve explicit flags so an incompatible choice fails validation.
		supplied := map[string]bool{}
		f.Visit(func(flag *flag.Flag) { supplied[flag.Name] = true })
		if !supplied["validators"] {
			*validators = accountbatchbft.Seats
		}
		if *locals != 0 || *validators != accountbatchbft.Seats {
			return fmt.Errorf("account-batchbft requires full verification, 21 validators")
		}
		if supplied["delay-seconds"] && *refDelay <= 0 || supplied["checkpoint-slots"] && *checkpoint == 0 || supplied["publicity-slots"] && *publicity == 0 {
			return fmt.Errorf("BatchBFT delay, checkpoint and publicity must be positive")
		}
		if !supplied["delay-seconds"] {
			*refDelay = 0
		}
		if !supplied["absence-ppm"] {
			*penalty = 0
		}
		defaultTerm = strings.HasPrefix(*elect, "default:")
		if defaultTerm {
			*elect = "0" + strings.TrimPrefix(*elect, "default")
		}
		if *elect == "" {
			return fmt.Errorf("account-batchbft requires --election default:21:minStake:rootMinStake")
		}
	}
	if !batchBFT && *checkpoint != 0 {
		return fmt.Errorf("--checkpoint-slots requires account-batchbft")
	}
	if *shards == 0 || *shards > 64 || *validators < 1 || *validators > 100 {
		return fmt.Errorf("shards must be 1..64 and validators 1..100")
	}
	if *locals < 0 || *locals > 0 && *validators-*locals < 1 {
		return fmt.Errorf("--local needs one full member per shard")
	}
	if *shards > 1 && max(*followP2P, *followAPI)+*validators*int(*shards)*int(*shards) > 65535 {
		return fmt.Errorf("follow ports exceed 65535; lower --follow-p2p-port/--follow-api-port or the network size")
	}
	if *genesis == 0 {
		*genesis = time.Now().Add(*delay).Unix()
	}
	for s := range fees {
		if s == 0 || s > uint64(*shards) {
			return fmt.Errorf("--fee for shard %d: platform has %d shards", s, *shards)
		}
	}
	var election *shard.Election
	if *elect != "" {
		el, e := parseElection(*elect)
		if e != nil {
			return e
		}
		el.AbsencePPM = *penalty
		if *slot <= 0 || *refDelay < 0 {
			return fmt.Errorf("invalid slot or reference delay")
		}
		if el.TermSlots == 0 && !defaultTerm {
			return fmt.Errorf("term slots must be positive")
		}
		election = &el
	} else if *penalty != 100 {
		return fmt.Errorf("--absence-ppm needs --election")
	}
	mf := shard.Manifest{Profile: *profile, Version: shard.Version, Name: *name, GenesisTime: *genesis, SlotSeconds: *slot, DelaySeconds: *refDelay, CheckpointSlots: *checkpoint, Election: election}
	mf.Management.CreateFee, mf.Management.PublicitySlots = createFee.Amount, *publicity
	if batchBFT {
		if err := mf.Normalize(); err != nil {
			return err
		}
		if err := accountbatchbft.ValidateTiming(&mf); err != nil {
			return err
		}
	} else if *publicity != 0 {
		if err := shardaccount.ValidatePoAPublicity(*validators, *publicity); err != nil {
			return err
		}
	}
	if election != nil {
		if err := election.Validate(mf.Delay(), *validators); err != nil {
			return err
		}
	}
	if e := requirePassword(ctx); e != nil {
		return e
	}
	root, e := filepath.Abs(*out)
	if e != nil {
		return e
	}
	if e = newDir(root); e != nil {
		return e
	}

	if *source {
		if *window == 0 {
			return fmt.Errorf("source-window must be positive")
		}
		mf.Contracts.SourceWindow = *window
	}
	if *contracts || *source {
		mf.Contracts.Runtime = shard.ContractRuntime
		mf.Contracts.CrossSendGas = *crossSendGas
		mf.Contracts.CrossByteGas = *crossByteGas
		mf.Contracts.CrossMaxInput = *crossMaxInput
	}

	layout := workspace.Layout{Manifest: filepath.Join(root, "platform.yaml")}
	faucetDir := filepath.Join(root, "faucet")
	if *accounts < 0 || *accounts > 4096 || *accounts > 0 && balance.IsZero() {
		return fmt.Errorf("accounts must be 0..4096 with a positive balance")
	}
	if *accounts > 0 {
		if e = newDir(faucetDir); e != nil {
			return e
		}
	}
	var faucet [][32]byte
	for s := uint64(1); s <= uint64(*shards); s++ {
		sh := shard.Shard{ID: s, Fees: fees[s], Dynamic: dynamic[s], SPCTransfers: transfers[s], SPCContracts: spcShards[s]}
		sl := workspace.ShardLayout{ID: s}
		for i := 0; i < *validators; i++ {
			id := fmt.Sprintf("s%d-v%02d", s, i)
			dir := filepath.Join(root, "nodes", id)
			if e = newDir(dir); e != nil {
				return e
			}
			key, pid, e := identityOf(ctx, dir, true)
			if e != nil {
				return fmt.Errorf("%s: %w", id, e)
			}
			sh.Members = append(sh.Members, shard.Member{ID: id, Key: key})
			port := 100*int(s-1) + i
			sl.Nodes = append(sl.Nodes, workspace.NodeLayout{
				Member: id, PeerID: pid, Directory: dir, Config: filepath.Join(dir, "node.yaml"),
				P2P: fmt.Sprintf("/ip4/%s/tcp/%d", *host, *p2pBase+port),
				API: fmt.Sprintf("%s:%d", *host, *apiBase+port),
			})
		}
		if *accounts > 0 {
			sl.Faucet = workspace.Faucet{Keystore: faucetDir, Amount: balance.Amount}
			// Accounts are per chain (protocol.md D4): the same keys are
			// funded independently on every shard.
			for k := 0; k < *accounts; k++ {
				name := fmt.Sprintf("account-%03d", k)
				if s == 1 {
					address, e := shardkeys.AccountKey(ctx, faucetDir, name)
					if e != nil {
						return e
					}
					faucet = append(faucet, address)
				}
				address := faucet[k]
				sh.Allocations = append(sh.Allocations, shard.Allocation{Address: shard.HexAddress(address), Amount: balance.Amount})
				sl.Faucet.Accounts = append(sl.Faucet.Accounts, workspace.Account{Key: name, Address: fmt.Sprintf("%x", address[:])})
			}
		}
		mf.Shards = append(mf.Shards, sh)
		layout.Shards = append(layout.Shards, sl)
	}
	if e = mf.NormalizeAndValidate(); e != nil {
		return e
	}
	data, e := mf.Marshal()
	if e != nil {
		return e
	}
	if e = writeExclusive(layout.Manifest, data); e != nil {
		return e
	}
	layout.PlatformID = shard.PlatformHex(&mf)
	for s := range layout.Shards {
		for i := range layout.Shards[s].Nodes {
			n := &layout.Shards[s].Nodes[i]
			n.API = "http://" + n.API
		}
	}
	layout.Locals = *locals
	layout.FollowP2P, layout.FollowAPI = *followP2P, *followAPI
	layout.ExpandPort = *expandPort
	if e = writeConfigs(&mf, &layout, writeNew); e != nil {
		return e
	}
	data, e = json.MarshalIndent(layout, "", "  ")
	if e != nil {
		return e
	}
	if e = writeExclusive(filepath.Join(root, "network.json"), append(data, '\n')); e != nil {
		return e
	}
	fmt.Printf("platform %s: %d shard(s) × %d members, genesis %s (slot %ds)\n", layout.PlatformID, len(mf.Shards), *validators, time.Unix(mf.GenesisTime, 0).Format(time.RFC3339), mf.SlotSeconds)
	fmt.Println("manifest:", layout.Manifest)
	fmt.Println("layout:  ", filepath.Join(root, "network.json"))
	return nil
}

// accountKey creates a new account key in the faucet keystore.
func runKeygen(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("keygen", flag.ContinueOnError)
	dir := f.String("dir", "", "new member directory (keys/ is created inside)")
	if e := f.Parse(args); e != nil {
		return e
	}
	if *dir == "" {
		return fmt.Errorf("--dir required")
	}
	if e := requirePassword(ctx); e != nil {
		return e
	}
	if e := newDir(*dir); e != nil {
		return e
	}
	key, pid, e := identityOf(ctx, *dir, true)
	if e != nil {
		return e
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"key": key, "peerId": pid})
}

type multi []string

func (v *multi) String() string     { return fmt.Sprint(*v) }
func (v *multi) Set(s string) error { *v = append(*v, s); return nil }

func runConfig(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("config", flag.ContinueOnError)
	manifest := f.String("manifest", "platform.yaml", "platform manifest")
	id := f.Uint64("shard", 1, "shard ID")
	member := f.String("member", "", "member ID in the manifest")
	dir := f.String("dir", "", "member directory holding keys/ (from keygen)")
	p2p := f.String("p2p", "/ip4/0.0.0.0/tcp/19600", "libp2p listen multiaddr")
	api := f.String("api", "127.0.0.1:8080", "HTTP API listen address")
	out := f.String("out", "", "node configuration path (default <dir>/node.yaml; must not exist)")
	verify := f.String("verify", shard.VerifyFull, "full: execute every shard, sign only this one; local: execute this shard, check neighbors with --trusted full nodes")
	var seeds, neighbor, trusted, follow, followSeed multi
	f.Var(&seeds, "seed", "peer multiaddr with /p2p/<id> (repeatable)")
	f.Var(&neighbor, "neighbor", "local: neighbor member API as <shard>=http://host:port (repeatable; every neighbor shard needs one)")
	f.Var(&trusted, "trusted", "local: trusted full node API for a neighbor as <shard>=http://host:port (repeatable; every neighbor shard needs one)")
	f.Var(&follow, "follow", "full: listen addresses of another shard as <shard>=<p2p multiaddr>,<api host:port> (every other shard needs one)")
	f.Var(&followSeed, "follow-seed", "full: peer of another shard as <shard>=<multiaddr>/p2p/<id> (repeatable)")
	if e := f.Parse(args); e != nil {
		return e
	}
	if *member == "" || *dir == "" {
		return fmt.Errorf("--member and --dir required")
	}
	mf, e := shard.Load(*manifest)
	if e != nil {
		return e
	}
	s, e := mf.Shard(*id)
	if e != nil {
		return e
	}
	if e = shard.Signs(mf, s, *member); e != nil {
		return e
	}
	abs, e := filepath.Abs(*dir)
	if e != nil {
		return e
	}
	key, _, e := identityOf(ctx, abs, false)
	if e != nil {
		return e
	}
	// A genesis member's key is fixed by the manifest. Any other ID on a
	// governed shard is a candidate: the chain decides when its key signs,
	// and a key that differs from the registered one never does.
	if i, e := s.Member(*member); e == nil && !bytes.Equal(key.Bytes, s.Members[i].Key.Bytes) {
		return fmt.Errorf("keystore consensus key does not match manifest member %s", *member)
	}
	byShard := func(name string, vs multi) (map[uint64][]string, error) {
		out := map[uint64][]string{}
		for _, v := range vs {
			k, u, ok := strings.Cut(v, "=")
			id, e := strconv.ParseUint(k, 10, 64)
			if !ok || e != nil || id == 0 || u == "" {
				return nil, fmt.Errorf("--%s %q: want <shard>=<value>", name, v)
			}
			out[id] = append(out[id], u)
		}
		return out, nil
	}
	node := shard.Node{Directory: abs, P2P: *p2p, API: *api, Seeds: seeds, Verify: *verify, Follow: map[uint64]shard.Endpoint{}}
	if node.Neighbors, e = byShard("neighbor", neighbor); e != nil {
		return e
	}
	if node.Trusted, e = byShard("trusted", trusted); e != nil {
		return e
	}
	fs, e := byShard("follow", follow)
	if e != nil {
		return e
	}
	fseeds, e := byShard("follow-seed", followSeed)
	if e != nil {
		return e
	}
	for j, v := range fs {
		p2p, api, ok := strings.Cut(v[0], ",")
		if len(v) != 1 || !ok {
			return fmt.Errorf("--follow for shard %d: want one <p2p>,<api>", j)
		}
		node.Follow[j] = shard.Endpoint{P2P: p2p, API: api, Seeds: fseeds[j]}
	}
	cfg, e := shard.GraphYAML(mf, s.ID, *member, node)
	if e != nil {
		return e
	}
	if *out == "" {
		*out = filepath.Join(abs, "node.yaml")
	}
	if e = writeExclusive(*out, cfg); e != nil {
		return e
	}
	fmt.Println("Configuration:", *out)
	return nil
}

// feeFlags collects --fee shard:gasPrice values.
type feeFlags map[uint64]shard.Fees

func (f *feeFlags) String() string { return fmt.Sprint(map[uint64]shard.Fees(*f)) }

func (f *feeFlags) Set(v string) error {
	bad := fmt.Errorf("--fee %q: want shard:gasPrice (amounts in smallest units or with the \"coin\" suffix)", v)
	parts := strings.Split(v, ":")
	if len(parts) != 2 {
		return bad
	}
	s, e := strconv.ParseUint(parts[0], 10, 64)
	if e != nil || strconv.FormatUint(s, 10) != parts[0] {
		return bad
	}
	var fee shard.Fees
	fee.GasPrice, e = amountcli.ParseQuantity(parts[1])
	if e != nil {
		return fmt.Errorf("%w: %v", bad, e)
	}
	if *f == nil {
		*f = feeFlags{}
	}
	if _, dup := (*f)[s]; dup {
		return fmt.Errorf("--fee for shard %d given twice", s)
	}
	(*f)[s] = fee
	return nil
}

// writeConfigs renders every member's node graph from mf and the layout.
// With several shards the first members of each shard are full nodes, which
// also execute every other shard on follow ports allocated once and kept in
// the layout; the last Locals members verify locally against the neighbors'
// members and two full nodes of their own shard. Seeds are the other members
// of the shard, plus a share of its followers. overwrite replaces
// existing configs (expand).
//
// Every full node also gets an expansion port block (Layout.ExpandPort)
// where it runs the shards the root registers while it runs, seeded with
// the other full nodes' bases.
func writeConfigs(mf *shard.Manifest, layout *workspace.Layout, mode writeMode) error {
	plan, err := shard.BuildPlatformPlan(mf)
	if err != nil {
		return err
	}
	host := "127.0.0.1"
	if _, _, h, e := portBases(layout); e == nil {
		host = h
	}
	apis := map[uint64][]string{}
	for _, sl := range layout.Shards {
		apis[sl.ID] = layout.APIs(sl.ID)
	}
	multi := len(mf.Shards) > 1
	full := func(i, members int) bool { return i < members-layout.Locals }
	// Expansion bases, allocated once per full node and kept on growth.
	var expandSeeds []string
	for s := range layout.Shards {
		sl := &layout.Shards[s]
		for i := range sl.Nodes {
			n := &sl.Nodes[i]
			if !full(i, len(sl.Nodes)) || layout.ExpandPort == 0 {
				continue
			}
			if n.Expand == nil {
				base := layout.ExpandPort + 2*workspace.ExpandStride*layout.NextExpand
				if base+2*workspace.ExpandStride > 65536 {
					return fmt.Errorf("expansion ports exceed 65535; lower --expand-port")
				}
				layout.NextExpand++
				n.Expand = &workspace.FollowLayout{P2P: fmt.Sprintf("/ip4/%s/tcp/%d", host, base), API: fmt.Sprintf("http://%s:%d", host, base+workspace.ExpandStride)}
			}
			expandSeeds = append(expandSeeds, n.Expand.P2P+"/p2p/"+n.PeerID)
		}
	}
	for s := range layout.Shards {
		sl := &layout.Shards[s]
		for i := range sl.Nodes {
			n := &sl.Nodes[i]
			n.Verify = shard.VerifyLocal
			if !full(i, len(sl.Nodes)) {
				n.Follow = nil
				continue
			}
			n.Verify = shard.VerifyFull
			if !multi {
				continue
			}
			for _, j := range mf.IDs() {
				if j == sl.ID || slices.ContainsFunc(n.Follow, func(f workspace.FollowLayout) bool { return f.Shard == j }) {
					continue
				}
				port := layout.NextFollow
				if layout.FollowP2P+port > 65535 || layout.FollowAPI+port > 65535 {
					return fmt.Errorf("follow ports exceed 65535; lower --follow-p2p-port/--follow-api-port or the network size")
				}
				layout.NextFollow++
				n.Follow = append(n.Follow, workspace.FollowLayout{Shard: j, P2P: fmt.Sprintf("/ip4/%s/tcp/%d", host, layout.FollowP2P+port), API: fmt.Sprintf("http://%s:%d", host, layout.FollowAPI+port)})
			}
			slices.SortFunc(n.Follow, func(a, b workspace.FollowLayout) int { return cmp.Compare(a.Shard, b.Shard) })
		}
	}
	// Followers can start before any member is listening. If every outbound
	// dial then backs off together, they can build a competing empty chain.
	// Also dial each follower from one member, spreading the work evenly.
	// Always use the listener for this shard, not the follower's own chain.
	followers := make(map[uint64][]string)
	for _, group := range layout.Shards {
		for _, peer := range group.Nodes {
			for _, f := range peer.Follow {
				followers[f.Shard] = append(followers[f.Shard], f.P2P+"/p2p/"+peer.PeerID)
			}
		}
	}
	for s := range layout.Shards {
		sl := &layout.Shards[s]
		sl.Network = mf.Network(sl.ID)
		for i, n := range sl.Nodes {
			var seeds []string
			for j, peer := range sl.Nodes {
				if j != i {
					seeds = append(seeds, peer.P2P+"/p2p/"+peer.PeerID)
				}
			}
			// Preserve the transport's 64-seed limit and all member seeds.
			for j := i; j < len(followers[sl.ID]) && len(seeds) < 64; j += len(sl.Nodes) {
				seeds = append(seeds, followers[sl.ID][j])
			}
			node := shard.Node{Directory: n.Directory, P2P: n.P2P, API: strings.TrimPrefix(n.API, "http://"), Seeds: seeds, Verify: n.Verify}
			if n.Expand != nil {
				node.Expand = shard.Expand{P2P: n.Expand.P2P, API: strings.TrimPrefix(n.Expand.API, "http://"), Seeds: []string{}}
				for _, sd := range expandSeeds {
					if !strings.HasSuffix(sd, "/p2p/"+n.PeerID) && len(node.Expand.Seeds) < 64 {
						node.Expand.Seeds = append(node.Expand.Seeds, sd)
					}
				}
			}
			switch {
			case !multi:
			case n.Verify == shard.VerifyLocal:
				node.Neighbors, node.Trusted = map[uint64][]string{}, map[uint64][]string{}
				for _, nb := range mf.Neighbors(sl.ID) {
					node.Neighbors[nb] = apis[nb]
					// Trust the first two full nodes of this shard, which
					// execute the neighbor too.
					var own []string
					for _, peer := range sl.Nodes {
						for _, f := range peer.Follow {
							if peer.Verify == shard.VerifyFull && f.Shard == nb && len(own) < 2 {
								own = append(own, f.API)
							}
						}
					}
					node.Trusted[nb] = own
				}
			default:
				node.Follow = map[uint64]shard.Endpoint{}
				for _, f := range n.Follow {
					var fs []string
					if other := layout.Shard(f.Shard); other != nil {
						for _, peer := range other.Nodes {
							fs = append(fs, peer.P2P+"/p2p/"+peer.PeerID)
						}
					}
					if len(fs) == 0 {
						for _, addr := range followers[f.Shard] {
							if !strings.HasSuffix(addr, "/p2p/"+n.PeerID) && len(fs) < 64 {
								fs = append(fs, addr)
							}
						}
					}
					node.Follow[f.Shard] = shard.Endpoint{P2P: f.P2P, API: strings.TrimPrefix(f.API, "http://"), Seeds: fs}
				}
			}
			cfg, e := plan.GraphYAML(sl.ID, n.Member, node)
			if e != nil {
				return e
			}
			switch _, statErr := os.Stat(n.Config); {
			case mode == writeAll:
				e = os.WriteFile(n.Config, cfg, 0o600)
			case mode == writeMissing && statErr == nil:
				continue
			default:
				e = writeExclusive(n.Config, cfg)
			}
			if e != nil {
				return e
			}
		}
	}
	return nil
}

type writeMode int

const (
	writeNew     writeMode = iota // every config is new (init)
	writeMissing                  // only members without a config (expand)
	writeAll                      // rewrite every config (expand --rewrite)
)

// parseElection reads termSlots:seats:minSelfStake:rootMinSelfStake[:reward]

func parseElection(v string) (shard.Election, error) {
	var el shard.Election
	bad := fmt.Errorf("--election must be termSlots:seats:minSelfStake:rootMinSelfStake[:reward]")
	parts := strings.Split(v, ":")
	if len(parts) != 4 && len(parts) != 5 {
		return el, bad
	}
	var e error
	if el.TermSlots, e = strconv.ParseUint(parts[0], 10, 64); e != nil {
		return el, bad
	}
	if el.Seats, e = strconv.ParseUint(parts[1], 10, 64); e != nil {
		return el, bad
	}
	if el.MinSelfStake, e = amountcli.ParseQuantity(parts[2]); e != nil {
		return el, fmt.Errorf("%w: %v", bad, e)
	}
	if el.RootMinSelfStake, e = amountcli.ParseQuantity(parts[3]); e != nil {
		return el, fmt.Errorf("%w: %v", bad, e)
	}
	if len(parts) == 5 {
		if el.Reward, e = amountcli.ParseQuantity(parts[4]); e != nil {
			return el, fmt.Errorf("%w: %v", bad, e)
		}
	}
	return el, nil
}
