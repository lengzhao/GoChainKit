package composed

import (
	"encoding/binary"
	"encoding/json"
	"fmt"

	"github.com/lengzhao/GoChainKit/common/wirecodec"

	shard "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/common/jsoncodec"
)

const ShardHeaderVersion = shard.HeaderVersion

// ShardHeader is the public JSON representation used by rotating shard producers.
// Zero hashes denote absent and warming edges.
type ShardHeader struct {
	Type                                      BlockType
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

func (h Header) ValidFormat() bool {
	return h.Type == GenericBlockType && h.Version == GenericHeaderVersion || h.Type == ShardBlockType && h.Version == ShardHeaderVersion
}

func (h Header) MarshalJSON() ([]byte, error) {
	if !h.ValidFormat() {
		return nil, fmt.Errorf("unsupported block type %d version %d", h.Type, h.Version)
	}
	if h.Type != ShardBlockType {
		return json.Marshal(genericHeader(h))
	}
	w, err := h.shardWire()
	if err != nil {
		return nil, err
	}
	return json.Marshal(w)
}

func (h Header) shardWire() (ShardHeader, error) {
	w := ShardHeader{Type: h.Type, Version: h.Version, ChainID: h.Binding, Height: h.Height, ParentHash: h.Parent, TransactionsRoot: h.TransactionsRoot, StateRoot: h.StateRoot, ReceiptsRoot: h.ReceiptsRoot, Committee: h.Consensus}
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
	var tag struct {
		Type    *BlockType
		Version uint32
	}
	if e := json.Unmarshal(data, &tag); e != nil {
		return e
	}
	if tag.Type == nil {
		return fmt.Errorf("missing block type")
	}
	if *tag.Type != ShardBlockType {
		if *tag.Type != GenericBlockType || tag.Version != GenericHeaderVersion {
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
	if w.Type != ShardBlockType || w.Version != ShardHeaderVersion {
		return fmt.Errorf("unexpected shard header version %d", w.Version)
	}
	v := Header{Type: w.Type, Version: w.Version, Binding: w.ChainID, Height: w.Height, Parent: w.ParentHash, TransactionsRoot: w.TransactionsRoot, StateRoot: w.StateRoot, ReceiptsRoot: w.ReceiptsRoot, Consensus: w.Committee}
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

// SlotClock reconstructs time omitted from a sharded header.
type SlotClock interface{ Timestamp(uint64) (int64, error) }

// RestoreTime fills the execution view only. The fixed-slot rule validates it.
func (h *Header) RestoreTime(clock SlotClock) error {
	if h.Type != ShardBlockType {
		return nil
	}
	ts, e := clock.Timestamp(h.Height)
	h.Timestamp = ts
	return e
}

func (p *Protocol) restoreShard(h *Header) error {
	if h.Type != p.genesis.Header.Type || h.Version != p.genesis.Header.Version {
		return fmt.Errorf("unexpected header version %d", h.Version)
	}
	if h.Type != ShardBlockType {
		return nil
	}
	clock, ok := p.rule.(SlotClock)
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
	if e.Header.Type != ShardBlockType {
		return json.Marshal(genericEnvelope(e))
	}
	if e.References != nil {
		return nil, fmt.Errorf("shard block needs full transaction bodies")
	}
	return json.Marshal(ShardBlock{Header: e.Header, Transactions: e.Transactions, Signature: e.Proof})
}

func (e *Envelope) UnmarshalJSON(data []byte) error {
	var tag struct{ Header struct{ Type BlockType } }
	if err := json.Unmarshal(data, &tag); err != nil {
		return err
	}
	if tag.Header.Type != ShardBlockType {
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
	if !h.ValidFormat() {
		return nil, fmt.Errorf("unsupported block type %d version %d", h.Type, h.Version)
	}
	if h.Type != ShardBlockType {
		if h.NeighborRefs != (NeighborRefs{}) {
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

// headerFields is decode-only. Shared fields are decoded once, and the
// canonical comparison rejects any mixture of generic and shard-only keys.
type headerFields struct {
	genericHeader
	ChainID, ParentHash, Committee []byte
	ProducerIndex                  *uint16
	NeighborRefs                   [][]byte
}

func (f *headerFields) header() (Header, error) {
	switch f.Type {
	case GenericBlockType:
		if f.Version != GenericHeaderVersion {
			return Header{}, fmt.Errorf("unknown generic version %d", f.Version)
		}
		return Header(f.genericHeader), nil
	case ShardBlockType:
		var h Header
		err := h.fromShardWire(ShardHeader{
			Type: f.Type, Version: f.Version, ChainID: f.ChainID, Height: f.Height, ParentHash: f.ParentHash,
			TransactionsRoot: f.TransactionsRoot, StateRoot: f.StateRoot, ReceiptsRoot: f.ReceiptsRoot,
			ProducerIndex: f.ProducerIndex, NeighborRefs: f.NeighborRefs, Committee: f.Committee,
		})
		return h, err
	default:
		return Header{}, fmt.Errorf("unknown block type %d", f.Type)
	}
}

func (h *Header) UnmarshalCBOR(data []byte) error { return h.UnmarshalCanonicalCBOR(data) }

func (h *Header) UnmarshalCanonicalCBOR(data []byte) error {
	var fields headerFields
	return wirecodec.UnmarshalVariant(data, &fields, h, fields.header)
}

func (e Envelope) MarshalCBOR() ([]byte, error) {
	if e.Header.Type != ShardBlockType {
		return wirecodec.Marshal(genericEnvelope(e))
	}
	if e.References != nil {
		return nil, fmt.Errorf("shard block needs full transaction bodies")
	}
	return wirecodec.Marshal(ShardBlock{Header: e.Header, Transactions: e.Transactions, Signature: e.Proof})
}

func (e *Envelope) UnmarshalCBOR(data []byte) error { return e.UnmarshalCanonicalCBOR(data) }

func (e *Envelope) UnmarshalCanonicalCBOR(data []byte) error {
	var fields struct {
		Header                   headerFields
		Transactions, References [][]byte
		Proof, Signature         []byte
	}
	return wirecodec.UnmarshalVariant(data, &fields, e, func() (Envelope, error) {
		h, err := fields.Header.header()
		if err != nil {
			return Envelope{}, err
		}
		proof := fields.Proof
		if h.Type == ShardBlockType {
			proof = fields.Signature
		}
		return Envelope{Header: h, Transactions: fields.Transactions, References: fields.References, Proof: proof}, nil
	})
}
