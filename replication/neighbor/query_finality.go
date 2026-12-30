package neighbor

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/query/transferapi"
	"github.com/lengzhao/GoChainKit/core"
)

type canonicalFinality interface {
	CanonicalFinality(context.Context, uint64) (chaincap.Point, chaincap.Point, error)
}

func (s *Server) finality(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	height, e := strconv.ParseUint(r.PathValue("height"), 10, 64)
	if e != nil {
		http.Error(w, "invalid height", 400)
		return
	}
	reader, ok := s.d.Ledger.(canonicalFinality)
	if !ok {
		http.Error(w, "finality unavailable", 501)
		return
	}
	b, f, e := reader.CanonicalFinality(r.Context(), height)
	if errors.Is(e, core.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if e != nil {
		http.Error(w, "cannot read finality", 503)
		return
	}
	out := transferapi.Finality{Shard: s.cfg.Shard, Height: b.Height, Block: hex.EncodeToString([]byte(b.ID)), CheckpointHeight: f.Height, Checkpoint: hex.EncodeToString([]byte(f.ID)), Final: f.ID != "" && height <= f.Height}
	if !out.Matches(s.cfg.Shard, height, out.Block) {
		http.Error(w, "inconsistent finality", 503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}
