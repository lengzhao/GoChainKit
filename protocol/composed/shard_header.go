package composed

import (
	"encoding/binary"
	"encoding/json"
	"fmt"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	shard "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/internal/jsoncodec"
)

const ShardHeaderVersion = shard.HeaderVersion

// ShardHeader is the public JSON representation used by rotating shard producers.
// Zero hashes denote absent and warming edges.
type ShardHeader struct {
	Version                                   uint32
	ChainID                                   []byte
	Height                                    uint64
	ParentHash                                []byte
	TransactionsRoot, StateRoot, ReceiptsRoot []byte
	ProducerIndex                             *uint16
	NeighborRefs                              [][]byte
	// Committee is the member set ID followed by an optional change announcement.
	Committee []byte
}

type genericHeader Header

func (h Header) MarshalJSON() ([]byte, error) {
	if h.Version != ShardHeaderVersion {
		return json.Marshal(genericHeader(h))
	}
	w, err := h.shardWire()
	if err != nil {
		return nil, err
	}
	return json.Marshal(w)
}

func (h Header) shardWire() (ShardHeader, error) {
	w := ShardHeader{Version: h.Version, ChainID: h.Binding, Height: h.Height, ParentHash: h.Parent, TransactionsRoot: h.TransactionsRoot, StateRoot: h.StateRoot, ReceiptsRoot: h.ReceiptsRoot, Committee: h.Consensus}
	if len(h.Producer) != 0 {
		if len(h.Producer) != 2 {
			return ShardHeader{}, fmt.Errorf("invalid shard producer index")
		}
		i := binary.BigEndian.Uint16(h.Producer)
		w.ProducerIndex = &i
	}
	if h.View != 0 || len(h.Timeout)+len(h.Finality) != 0 {
		return ShardHeader{}, fmt.Errorf("invalid shard header fields")
	}
	for i := range h.NeighborRefs {
		w.NeighborRefs = append(w.NeighborRefs, h.NeighborRefs[i][:])
	}
	return w, nil
}

func (h *Header) UnmarshalJSON(data []byte) error {
	var tag struct{ Version uint32 }
	if e := json.Unmarshal(data, &tag); e != nil {
		return e
	}
	if tag.Version != ShardHeaderVersion {
		if tag.Version != 1 {
			return fmt.Errorf("unknown block version %d", tag.Version)
		}
		return jsoncodec.Strict(data, (*genericHeader)(h))
	}
	var w ShardHeader
	if e := jsoncodec.Strict(data, &w); e != nil {
		return e
	}
	return h.fromShardWire(w)
}

func (h *Header) fromShardWire(w ShardHeader) error {
	if w.Version != ShardHeaderVersion {
		return fmt.Errorf("unexpected shard header version %d", w.Version)
	}
	v := Header{Version: w.Version, Binding: w.ChainID, Height: w.Height, Parent: w.ParentHash, TransactionsRoot: w.TransactionsRoot, StateRoot: w.StateRoot, ReceiptsRoot: w.ReceiptsRoot, Consensus: w.Committee}
	if w.ProducerIndex != nil {
		v.Producer = binary.BigEndian.AppendUint16(nil, *w.ProducerIndex)
	}
	if len(w.NeighborRefs) != len(v.NeighborRefs) {
		return fmt.Errorf("expected three neighbor hashes")
	}
	for i, ref := range w.NeighborRefs {
		if len(ref) != 32 {
			return fmt.Errorf("invalid neighbor hash %d", i)
		}
		copy(v.NeighborRefs[i][:], ref)
	}
	*h = v
	return nil
}

// RestoreTime fills the execution view only. The fixed-slot rule validates it.
func (h *Header) RestoreTime(clock interface{ Timestamp(uint64) (int64, error) }) error {
	if h.Version != ShardHeaderVersion {
		return nil
	}
	ts, e := clock.Timestamp(h.Height)
	h.Timestamp = ts
	return e
}

func (p *Protocol) restoreShard(h *Header) error {
	if h.Version != p.genesis.Header.Version {
		return fmt.Errorf("unexpected header version %d", h.Version)
	}
	if h.Version != ShardHeaderVersion {
		return nil
	}
	clock, ok := p.rule.(interface{ Timestamp(uint64) (int64, error) })
	if !ok {
		return fmt.Errorf("shard rule needs a slot clock")
	}
	return h.RestoreTime(clock)
}

// ShardBlock is the stored and broadcast body. Neighbor header exchange
// deliberately uses NeighborEnvelope, which never includes transactions.
type ShardBlock struct {
	Header       Header
	Transactions [][]byte
	Signature    []byte
}

type genericEnvelope Envelope

func (e Envelope) MarshalJSON() ([]byte, error) {
	if e.Header.Version != ShardHeaderVersion {
		return json.Marshal(genericEnvelope(e))
	}
	if e.References != nil {
		return nil, fmt.Errorf("shard block needs full transaction bodies")
	}
	return json.Marshal(ShardBlock{Header: e.Header, Transactions: e.Transactions, Signature: e.Proof})
}

func (e *Envelope) UnmarshalJSON(data []byte) error {
	var tag struct{ Header struct{ Version uint32 } }
	if err := json.Unmarshal(data, &tag); err != nil {
		return err
	}
	if tag.Header.Version != ShardHeaderVersion {
		return jsoncodec.Strict(data, (*genericEnvelope)(e))
	}
	var block ShardBlock
	if err := jsoncodec.Strict(data, &block); err != nil {
		return err
	}
	*e = Envelope{Header: block.Header, Transactions: block.Transactions, Proof: block.Signature}
	return nil
}

// Shard time is derived from the slot, never chosen by a producer. Keep the
// execution-only timestamp out of the bytes used for IDs and signatures.
func (h Header) MarshalCBOR() ([]byte, error) {
	if h.Version != ShardHeaderVersion {
		if h.Version != 1 || h.NeighborRefs != (NeighborRefs{}) {
			return nil, fmt.Errorf("invalid generic header")
		}
		return wirecodec.Marshal(genericHeader(h))
	}
	w, err := h.shardWire()
	if err != nil {
		return nil, err
	}
	return wirecodec.Marshal(w)
}
func (h *Header) UnmarshalCBOR(data []byte) error {
	var w ShardHeader
	if err := wirecodec.Unmarshal(data, &w); err == nil {
		return h.fromShardWire(w)
	}
	var v genericHeader
	if err := wirecodec.Unmarshal(data, &v); err != nil {
		return err
	}
	if v.Version != 1 {
		return fmt.Errorf("unexpected generic header version %d", v.Version)
	}
	*h = Header(v)
	return nil
}
func (e Envelope) MarshalCBOR() ([]byte, error) {
	if e.Header.Version != ShardHeaderVersion {
		return wirecodec.Marshal(genericEnvelope(e))
	}
	if e.References != nil {
		return nil, fmt.Errorf("shard block needs full transaction bodies")
	}
	return wirecodec.Marshal(ShardBlock{Header: e.Header, Transactions: e.Transactions, Signature: e.Proof})
}
func (e *Envelope) UnmarshalCBOR(data []byte) error {
	var b ShardBlock
	if err := wirecodec.Unmarshal(data, &b); err == nil {
		if b.Header.Version != ShardHeaderVersion {
			return fmt.Errorf("shard block needs shard header")
		}
		*e = Envelope{Header: b.Header, Transactions: b.Transactions, Proof: b.Signature}
		return nil
	}
	var v genericEnvelope
	if err := wirecodec.Unmarshal(data, &v); err != nil {
		return err
	}
	if v.Header.Version != 1 {
		return fmt.Errorf("generic block needs generic header")
	}
	*e = Envelope(v)
	return nil
}
