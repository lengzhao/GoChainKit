package storage

import (
	"testing"

	"github.com/lengzhao/GoChainKit/core"
)

type blockRecordProtocol struct{ core.LedgerProtocol }

func (blockRecordProtocol) IsBlockReceipt(r core.Receipt) bool {
	return r.TransactionID == "block-record"
}

func TestBlockOnlyReceipts(t *testing.T) {
	r := core.Receipt{TransactionID: "block-record"}
	p := blockRecordProtocol{}
	txs, rs, err := blockRecords(p, nil, nil, []core.Receipt{r}, true)
	if err != nil || len(txs) != 0 || len(rs) != 0 {
		t.Fatalf("record leaked into indexes: %v %v %v", txs, rs, err)
	}
	for _, records := range [][]core.Receipt{{r, r}, {{TransactionID: "orphan"}}} {
		if _, _, err := blockRecords(p, nil, nil, records, true); err == nil {
			t.Fatalf("accepted invalid records: %+v", records)
		}
	}
	if _, _, err := blockRecords(nil, nil, nil, []core.Receipt{r}, true); err == nil {
		t.Fatal("accepted record without protocol support")
	}
}
