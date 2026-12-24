package nodeapi

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

type Header struct {
	ID          string
	Height      uint64
	Parent      string
	Timestamp   int64
	Producer    string
	StateRoot   string
	Placeholder bool `json:"Placeholder"`
	Signed      bool // carries a producer proof
}

func DecodeHeader(id string, data []byte) (Header, error) {
	var env composed.Envelope
	if e := wirecodec.Unmarshal(data, &env); e != nil {
		return Header{}, e
	}
	h := env.Header
	if h.Type != composed.ShardBlockType {
		return Header{}, fmt.Errorf("expected shard header")
	}
	return Header{ID: id, Height: h.Height, Parent: hex.EncodeToString(h.Parent), Timestamp: h.Timestamp, Producer: string(h.Producer), StateRoot: hex.EncodeToString(h.StateRoot), Placeholder: composed.IsPlaceholder(env), Signed: len(env.Proof) > 0}, nil
}

type Client struct{ HTTP *http.Client }

func (c Client) Get(ctx context.Context, url string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, e := http.NewRequestWithContext(ctx, "GET", url, nil)
	if e != nil {
		return e
	}
	r, e := c.HTTP.Do(req)
	if e != nil {
		return e
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(r.Body, 512))
		return fmt.Errorf("GET %s: %d %s", url, r.StatusCode, b)
	}
	return json.NewDecoder(r.Body).Decode(out)
}

// chain reads a node's genesis binding (ShardChainID), the signing domain of
// account transactions, from /v1/node: composed protocols publish version
// "1/<hex binding>". The node must serve network.
func (c Client) Chain(ctx context.Context, api, network string) (core.ID, error) {
	var r struct {
		Protocol struct{ Name, Version, Network string } `json:"protocol"`
	}
	if e := c.Get(ctx, api+"/v1/node", &r); e != nil {
		return "", e
	}
	if r.Protocol.Network != network {
		return "", fmt.Errorf("%s serves network %q, want %q", api, r.Protocol.Network, network)
	}
	return ParseChain(r.Protocol.Version)
}

func ParseChain(version string) (core.ID, error) {
	raw, ok := strings.CutPrefix(version, "1/")
	b, e := hex.DecodeString(raw)
	if !ok || e != nil || len(b) != 32 {
		return "", fmt.Errorf("protocol version %q carries no chain binding", version)
	}
	return core.ID(string(b)), nil
}

type HeadReply struct {
	ID        string `json:"id"`
	Data      []byte `json:"data"`
	StateRoot string `json:"stateRoot"`
}

func (c Client) Head(ctx context.Context, api string) (Header, string, error) {
	var r HeadReply
	if e := c.Get(ctx, api+"/v1/chain/head", &r); e != nil {
		return Header{}, "", e
	}
	h, e := DecodeHeader(r.ID, r.Data)
	return h, r.StateRoot, e
}

func (c Client) Block(ctx context.Context, api, id string) (Header, error) {
	var r HeadReply
	if e := c.Get(ctx, api+"/v1/blocks/"+id, &r); e != nil {
		return Header{}, e
	}
	return DecodeHeader(r.ID, r.Data)
}
