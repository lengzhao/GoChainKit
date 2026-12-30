package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	q "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/model/account"
)

type listing struct {
	Package, Callable                   bool
	Address, ID, Publisher, Kind, State string
	Height, Due                         uint64
}
type catalogPage struct {
	At                      string
	Height, Low             uint64
	Total, Page, Prev, Next int
	Rows                    []listing
	Partial                 bool
}

// Index successful publish/deploy receipts only. No source, ABI or wallet data
// is retained. New entries are joined to the prior chain only by block hash.
type catalog struct {
	sync.Mutex
	head, parent string
	high, low    uint64
	rows         []listing
}

func (rd reader) catalogForShard(ctx context.Context, n int) (catalogPage, error) {
	key := rd.path
	if existing, ok := rd.catalogs.Load(key); ok {
		return existing.(*catalog).page(ctx, n, rd)
	}
	// Only retain an index after the gateway has supplied a valid head.
	c := new(catalog)
	page, err := c.page(ctx, n, rd)
	if err == nil {
		rd.catalogs.LoadOrStore(key, c)
	}
	return page, err
}

func (rd reader) deployments(ctx context.Context, b block) ([]listing, error) {
	var rows []listing
	for i := len(b.Txs) - 1; i >= 0; i-- {
		t := b.Txs[i]
		if t.Kind == "" {
			continue
		}
		var w wire
		if rd.get(ctx, "receipts/"+t.ID, &w) != nil || w.ID != t.ID || w.BlockID != b.ID {
			return nil, fmt.Errorf("回执尚未同步")
		}
		r, err := account.DecodeReceipt(w.Data)
		if err != nil {
			return nil, err
		}
		if r.Status != account.StatusSuccess {
			continue
		}
		address, ok := strings.CutPrefix(r.Contract, "contract_")
		if !ok || !validHash(address) {
			return nil, fmt.Errorf("合约地址无效")
		}
		rows = append(rows, listing{ID: t.ID, Address: address, Publisher: t.From, Kind: t.Kind, Height: b.Height})
	}
	return rows, nil
}

type catalogReader interface {
	read(context.Context, string) (block, error)
	deployments(context.Context, block) ([]listing, error)
}

func (c *catalog) page(ctx context.Context, n int, rd catalogReader) (catalogPage, error) {
	c.Lock()
	defer c.Unlock()
	var p catalogPage
	head, err := rd.read(ctx, "")
	if err != nil || !validHash(head.ID) {
		return p, fmt.Errorf("无法读取链头")
	}
	// On a fork or long gap restart at the new head. Never retain orphan rows.
	if c.head != head.ID {
		b := head
		var fresh []listing
		for {
			rows, e := rd.deployments(ctx, b)
			if e != nil {
				return p, e
			}
			fresh = append(fresh, rows...)
			if b.Height == c.high+1 && b.Parent == c.head && c.head != "" {
				if len(fresh) > 0 {
					c.rows = append(fresh, c.rows...)
				}
				break
			}
			if c.head == "" || b.Height <= c.high+1 || head.Height-b.Height >= 64 || b.Height <= 1 {
				c.rows, c.low, c.parent = fresh, b.Height, b.Parent
				break
			}
			parent, e := rd.read(ctx, b.Parent)
			if e != nil || parent.ID != b.Parent || parent.Height != b.Height-1 {
				return p, fmt.Errorf("新区块尚未同步")
			}
			b = parent
		}
		c.high, c.head = head.Height, head.ID
	}
	// Amortize the historical walk across requests, including long empty runs.
	scan, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for i := 0; c.low > 1 && i < 2048 && scan.Err() == nil; i++ {
		if !validHash(c.parent) {
			break
		}
		b, e := rd.read(scan, c.parent)
		if e != nil || b.ID != c.parent || b.Height != c.low-1 {
			break
		}
		rows, e := rd.deployments(scan, b)
		if e != nil {
			break
		}
		c.rows = append(c.rows, rows...)
		c.low, c.parent = b.Height, b.Parent
	}
	p.At = c.head
	p.Height, p.Low, p.Partial, p.Total = c.high, c.low, c.low > 1, len(c.rows)
	const size = 10
	p.Page = min(max(1, n), max(1, (p.Total+size-1)/size))
	start := (p.Page - 1) * size
	p.Rows = append([]listing(nil), c.rows[start:min(start+size, p.Total)]...)
	if start > 0 {
		p.Prev = p.Page - 1
	}
	if start+size < p.Total {
		p.Next = p.Page + 1
	}
	return p, nil
}

func (p *catalogPage) statuses(ctx context.Context, rd reader) {
	for i := range p.Rows {
		row := &p.Rows[i]
		if row.Kind == "合约包" {
			row.Package = true
			row.State = "已部署"
			continue
		}
		var data struct {
			At       string
			Contract *q.Source
		}
		row.State = "状态暂不可用"
		if rd.get(ctx, "contracts/"+row.Address+"?at="+p.At, &data) != nil || data.At != p.At {
			continue
		}
		m := data.Contract
		if m == nil || m.Address != row.Address || m.Transaction != row.ID || m.Published != row.Height {
			continue
		}
		switch m.Status {
		case "Active":
			row.Callable = true
			row.State = "已激活"
		case "Pending":
			row.State = "等待激活"
			row.Due = m.Due
		case "Rejected":
			row.State = "已拒绝"
		}
	}
}
