package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var ErrSubmissionUnknown = errors.New("submission outcome unknown")

// Ambiguous reports failures where a node may already have accepted the POST.
func Ambiguous(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var api *APIError
	if errors.As(err, &api) {
		return api.Status == http.StatusRequestTimeout || api.Status >= 500
	}
	var transport net.Error
	var syntax *json.SyntaxError
	return errors.As(err, &transport) || errors.As(err, &syntax) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// Reconcile performs one independent read. Shard zero selects a standalone node.
func (c *Client) Reconcile(ctx context.Context, id, data string, shard uint64, cause error) (status, block string, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	path := "/v1/transactions/" + url.PathEscape(id)
	route := ""
	if shard != 0 {
		route = strconv.FormatUint(shard, 10)
		path += "?shard=" + route
	}
	var reply struct{ ID, Status, BlockID, Data string }
	if id == "" || id == "." || id == ".." {
		err = errors.New("invalid transaction ID")
	} else {
		err = c.RequestChecked(ctx, "GET", path, nil, &reply, func(h http.Header) error {
			if v := h.Values("X-Shard"); route != "" && len(v) > 0 && (len(v) != 1 || v[0] != route) {
				return errors.New("transaction shard mismatch")
			}
			return nil
		})
	}
	if err == nil && strings.EqualFold(reply.ID, id) && (reply.Data == "" || reply.Data == data) && (reply.Status == "pending" || reply.Status == "confirmed") {
		return reply.Status, reply.BlockID, nil
	}
	return "", "", fmt.Errorf("%w for %s: %w", ErrSubmissionUnknown, path, errors.Join(cause, err))
}
