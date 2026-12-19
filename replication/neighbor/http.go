package neighbor

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	storagecap "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
)

// Serving is the read side one node exposes for one shard: its own chain, or
// an archive of a neighbor's verified data.
type Serving interface {
	Height(ctx context.Context, height uint64) (Candidate, error)
	Block(ctx context.Context, id core.ID) ([]byte, error)
	// Outbox returns the complete list block id sends to nextHop. It wraps
	// storagecap.ErrNotFound for unknown blocks or directions.
	Outbox(ctx context.Context, id core.ID, nextHop uint64) ([][]byte, error)
}

// DefaultPageItems is the server page size.
const DefaultPageItems = 256

// MaxResponseBytes bounds one decoded response.
const MaxResponseBytes = 8 << 20

// Sources resolves the Serving of one shard.
type Sources func(shard uint64) (Serving, bool)

// Static serves a fixed set of shards.
func Static(m map[uint64]Serving) Sources {
	return func(s uint64) (Serving, bool) { v, ok := m[s]; return v, ok }
}

// Handler serves cross-shard.md D10 for the shards in sources:
//
//	GET /v1/shards/{shard}/heights/{height}
//	GET /v1/shards/{shard}/blocks/{hash}
//	GET /v1/shards/{shard}/blocks/{hash}/outbox/{nextHop}?page=N
//
// Hashes are lowercase hex. Block bodies are {"shard","hash","raw"} with raw
// base64. An empty list is one page with count 0.
func Handler(sources Sources, pageItems int) http.Handler {
	if pageItems <= 0 {
		pageItems = DefaultPageItems
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) < 5 || parts[0] != "v1" || parts[1] != "shards" {
			http.NotFound(w, r)
			return
		}
		shard, e := strconv.ParseUint(parts[2], 10, 64)
		src, ok := sources(shard)
		if e != nil || !ok {
			http.Error(w, "unknown shard", http.StatusNotFound)
			return
		}
		ctx := r.Context()
		switch {
		case len(parts) == 5 && parts[3] == "heights":
			h, e := strconv.ParseUint(parts[4], 10, 64)
			if e != nil {
				http.Error(w, "bad height", http.StatusBadRequest)
				return
			}
			c, e := src.Height(ctx, h)
			reply(w, r, c, e)
		case len(parts) == 5 && parts[3] == "blocks":
			id, e := parseID(parts[4])
			if e != nil {
				http.Error(w, e.Error(), http.StatusBadRequest)
				return
			}
			raw, e := src.Block(ctx, id)
			reply(w, r, blockBody{Shard: shard, Hash: parts[4], Raw: raw}, e)
		case len(parts) == 7 && parts[3] == "blocks" && parts[5] == "outbox":
			id, e := parseID(parts[4])
			hop, e2 := strconv.ParseUint(parts[6], 10, 64)
			page, e3 := strconv.ParseUint(cmpString(r.URL.Query().Get("page"), "0"), 10, 32)
			if e != nil || e2 != nil || e3 != nil {
				http.Error(w, "bad outbox request", http.StatusBadRequest)
				return
			}
			items, e := src.Outbox(ctx, id, hop)
			if e != nil {
				reply(w, r, nil, e)
				return
			}
			pages := max(1, (len(items)+pageItems-1)/pageItems)
			if int(page) >= pages {
				http.Error(w, "page out of range", http.StatusNotFound)
				return
			}
			lo := int(page) * pageItems
			reply(w, r, Page{Block: id, NextHop: hop, Index: uint32(page), Pages: uint32(pages), Count: uint32(len(items)), Items: items[lo:min(lo+pageItems, len(items))]}, nil)
		default:
			http.NotFound(w, r)
		}
	})
}

func cmpString(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

type blockBody struct {
	Shard uint64 `json:"shard"`
	Hash  string `json:"hash"`
	Raw   []byte `json:"raw"`
}

func parseID(s string) (core.ID, error) {
	b, e := hex.DecodeString(s)
	if e != nil || len(b) == 0 || len(b) > 64 {
		return "", fmt.Errorf("bad block hash")
	}
	return core.ID(b), nil
}

func reply(w http.ResponseWriter, r *http.Request, v any, e error) {
	w.Header().Add("Vary", "Accept")
	switch {
	case errors.Is(e, storagecap.ErrNotFound) || errors.Is(e, ErrUnavailable):
		http.Error(w, e.Error(), http.StatusNotFound)
	case e != nil:
		http.Error(w, e.Error(), http.StatusInternalServerError)
	case r.Header.Get("Accept") == "application/cbor":
		data, err := wirecodec.Marshal(v)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "application/cbor")
		_, _ = w.Write(data)
	default:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
}

// Client is a Provider over the D10 HTTP paths of one node.
type Client struct {
	base string
	http *http.Client
}

// NewClient returns a provider for base (e.g. http://10.0.0.5:8080). A nil
// client uses http.DefaultClient; Sync bounds every request by its timeout.
func NewClient(base string, c *http.Client) (*Client, error) {
	u, e := url.Parse(base)
	if e != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("neighbor client: invalid base %q", base)
	}
	if c == nil {
		c = http.DefaultClient
	}
	return &Client{base: strings.TrimRight(base, "/"), http: c}, nil
}

func (c *Client) Name() string { return c.base }

func (c *Client) get(ctx context.Context, path string, out any) error {
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if e != nil {
		return e
	}
	req.Header.Set("Accept", "application/cbor")
	resp, e := c.http.Do(req)
	if e != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, e)
	}
	defer resp.Body.Close()
	body, e := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if e != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, e)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: %s %s", ErrUnavailable, path, resp.Status)
	}
	if len(body) > MaxResponseBytes {
		return fmt.Errorf("%w: %s response exceeds %d bytes", ErrProvider, path, MaxResponseBytes)
	}
	if e := wirecodec.Unmarshal(body, out); e != nil {
		return fmt.Errorf("%w: %s: %v", ErrProvider, path, e)
	}
	return nil
}

func (c *Client) Height(ctx context.Context, shard uint64, height uint64) (Candidate, error) {
	var out Candidate
	return out, c.get(ctx, fmt.Sprintf("/v1/shards/%d/heights/%d", shard, height), &out)
}

func (c *Client) Block(ctx context.Context, shard uint64, id core.ID) ([]byte, error) {
	var out blockBody
	if e := c.get(ctx, fmt.Sprintf("/v1/shards/%d/blocks/%x", shard, id), &out); e != nil {
		return nil, e
	}
	if out.Shard != shard || out.Hash != hex.EncodeToString([]byte(id)) {
		return nil, fmt.Errorf("%w: block response for another shard or hash", ErrProvider)
	}
	return out.Raw, nil
}

func (c *Client) Outbox(ctx context.Context, shard uint64, id core.ID, nextHop uint64, page uint32) (Page, error) {
	var out Page
	return out, c.get(ctx, fmt.Sprintf("/v1/shards/%d/blocks/%x/outbox/%d?page=%d", shard, id, nextHop, page), &out)
}

// Serving exposes the verified, archived data of one neighbor, so an archive
// node can be a provider for nodes that are catching up.
func (s *Sync) Serving(shard uint64) (Serving, error) {
	if _, _, e := s.chain(shard); e != nil {
		return nil, e
	}
	return archive{s, shard}, nil
}

type archive struct {
	s     *Sync
	shard uint64
}

func (a archive) Height(_ context.Context, height uint64) (Candidate, error) {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	c := a.s.set().chains[a.shard]
	head := c.head()
	out := Candidate{Height: height, Head: head.ID, HeadHeight: head.Height, Finalized: c.final.Height}
	if id, ok := c.canonical(height); ok {
		out.IDs = append(out.IDs, id)
	}
	for id, h := range c.headers {
		if h.Height == height && (len(out.IDs) == 0 || id != out.IDs[0]) {
			out.IDs = append(out.IDs, id)
		}
	}
	return out, nil
}

func (a archive) Block(_ context.Context, id core.ID) ([]byte, error) {
	h, ok := a.s.header(a.shard, id)
	if !ok {
		return nil, storagecap.ErrNotFound
	}
	return h.Raw, nil
}

// Outbox serves only the list toward the archive owner, the one it verified.
func (a archive) Outbox(ctx context.Context, id core.ID, nextHop uint64) ([][]byte, error) {
	if nextHop != a.s.c.Self {
		return nil, storagecap.ErrNotFound
	}
	h, ok := a.s.header(a.shard, id)
	if !ok {
		return nil, storagecap.ErrNotFound
	}
	if !h.Live[nextHop] {
		return nil, storagecap.ErrNotFound
	}
	return a.s.List(ctx, a.shard, id)
}

// hexID is a block ID on the wire: lowercase hex.
type hexID core.ID

func (h hexID) MarshalText() ([]byte, error) { return []byte(hex.EncodeToString([]byte(h))), nil }

func (h *hexID) UnmarshalText(b []byte) error {
	v, e := hex.DecodeString(string(b))
	if e != nil || len(v) > 64 {
		return fmt.Errorf("bad block hash")
	}
	*h = hexID(v)
	return nil
}

type candidateWire struct {
	Height     uint64  `json:"height"`
	IDs        []hexID `json:"ids"`
	Head       hexID   `json:"head"`
	HeadHeight uint64  `json:"headHeight"`
	Finalized  uint64  `json:"finalized"`
}

func (c Candidate) MarshalJSON() ([]byte, error) {
	w := candidateWire{Height: c.Height, IDs: []hexID{}, Head: hexID(c.Head), HeadHeight: c.HeadHeight, Finalized: c.Finalized}
	for _, id := range c.IDs {
		w.IDs = append(w.IDs, hexID(id))
	}
	return json.Marshal(w)
}

func (c *Candidate) UnmarshalJSON(b []byte) error {
	var w candidateWire
	if e := json.Unmarshal(b, &w); e != nil {
		return e
	}
	*c = Candidate{Height: w.Height, Head: core.ID(w.Head), HeadHeight: w.HeadHeight, Finalized: w.Finalized}
	for _, id := range w.IDs {
		c.IDs = append(c.IDs, core.ID(id))
	}
	return nil
}

type pageWire struct {
	Block   hexID    `json:"block"`
	NextHop uint64   `json:"nextHop"`
	Index   uint32   `json:"index"`
	Pages   uint32   `json:"pages"`
	Count   uint32   `json:"count"`
	Items   [][]byte `json:"items"`
}

func (p Page) MarshalJSON() ([]byte, error) {
	items := p.Items
	if items == nil {
		items = [][]byte{}
	}
	return json.Marshal(pageWire{hexID(p.Block), p.NextHop, p.Index, p.Pages, p.Count, items})
}

func (p *Page) UnmarshalJSON(b []byte) error {
	var w pageWire
	if e := json.Unmarshal(b, &w); e != nil {
		return e
	}
	*p = Page{Block: core.ID(w.Block), NextHop: w.NextHop, Index: w.Index, Pages: w.Pages, Count: w.Count, Items: w.Items}
	return nil
}
