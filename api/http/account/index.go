package account

import (
	"context"
	"fmt"
	"net/http"
	"sync"

	"github.com/lengzhao/GoChainKit/api"
	wire "github.com/lengzhao/GoChainKit/api/http"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/core"
)

type indexBlock struct {
	parent  core.ID
	entries map[[32]byte]query.MessageLocation
}

// Rebuilt on first use. Stage a changed suffix before replacing any canonical
// entries, so interrupted reads never publish a partially updated index.
type messageIndex struct {
	mu        sync.Mutex
	head      core.ID
	blocks    map[core.ID]indexBlock
	locations map[[32]byte]query.MessageLocation
}

func (idx *messageIndex) lookup(ctx context.Context, h api.ReceiptHistory, decoder query.MessageIndexer, key [32]byte) (query.MessageLocation, bool, error) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	var zero query.MessageLocation
	head, err := h.HeadID(ctx)
	if err != nil {
		return zero, false, err
	}
	if idx.blocks == nil {
		idx.blocks = make(map[core.ID]indexBlock)
		idx.locations = make(map[[32]byte]query.MessageLocation)
	}
	cursor := head
	suffix := make(map[core.ID]indexBlock)
	for cursor != "" {
		if _, ok := idx.blocks[cursor]; ok {
			break
		}
		if _, ok := suffix[cursor]; ok {
			return zero, false, fmt.Errorf("cyclic block history")
		}
		if err := ctx.Err(); err != nil {
			return zero, false, err
		}
		parent, rs, err := h.ReceiptBlock(ctx, cursor)
		if err != nil {
			return zero, false, err
		}
		entries, err := decoder.IndexMessages(cursor, rs)
		if err != nil {
			return zero, false, err
		}
		suffix[cursor] = indexBlock{parent, entries}
		cursor = parent
	}
	for id := idx.head; id != cursor; {
		old := idx.blocks[id]
		for mid := range old.entries {
			delete(idx.locations, mid)
		}
		delete(idx.blocks, id)
		id = old.parent
	}
	for id, b := range suffix {
		idx.blocks[id] = b
		for mid, loc := range b.entries {
			idx.locations[mid] = loc
		}
	}
	idx.head = head
	loc, ok := idx.locations[key]
	return loc, ok, nil
}
func (r *Routes) source(w http.ResponseWriter, req *http.Request) {
	id, err := wire.ParseID(req.PathValue("id"), 32)
	if err != nil || len(id) != 32 {
		wire.WriteError(w, api.ErrInvalidInput)
		return
	}
	loc, found, err := r.index.lookup(req.Context(), r.history, r.engine.(query.MessageIndexer), [32]byte([]byte(id)))
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	result := map[string]any{"found": found, "id": wire.Hex(id), "block": wire.Hex(loc.Block), "index": loc.Index, "tx": wire.Hex(loc.Tx), "seq": loc.Seq, "origin": loc.Origin}
	if found && loc.Derived {
		_, records, err := r.history.ReceiptBlock(req.Context(), loc.Block)
		if err != nil {
			wire.WriteError(w, err)
			return
		}
		if loc.Index >= uint64(len(records)) {
			wire.WriteError(w, fmt.Errorf("missing derived receipt"))
			return
		}
		result["parentMessage"] = wire.Hex(loc.Tx)
		result["data"] = records[loc.Index].Data
	}
	wire.WriteJSON(w, 200, result)
}
