package main

import (
	"errors"
	"net/http"
	"strings"

	"github.com/lengzhao/GoChainKit/model/account"
	gochainkit "github.com/lengzhao/GoChainKit/wallet/account"
)

func (s *server) publicationStatus(r *http.Request, shard uint64, id string, receipt gochainkit.Receipt, out map[string]any) error {
	rec := receipt.Contract
	if rec == nil || rec.Status != account.StatusSuccess {
		return nil
	}
	a, e := gochainkit.ParseAddress(strings.TrimPrefix(rec.Contract, "contract_"))
	if e != nil {
		return e
	}
	c, e := s.gateway.Contract(r.Context(), shard, a, "")
	if e != nil {
		return remoteError("publication", shard, e)
	}
	if c.Meta.Transaction != id {
		return errors.New("publication transaction mismatch")
	}
	out["publication"] = c.Meta
	out["height"] = c.Height
	return nil
}
